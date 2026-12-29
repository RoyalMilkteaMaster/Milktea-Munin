package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"

	"milktea-munin/memory"
)

// 復原紀錄的變異測試。由正常操作產生的紀錄出發，對每一個欄位與陣列元素各施加一種變異並重算鑑別碼，
// 在原處未變與已變時各執行復原、列出與徹底刪除。分成兩組：
//   - 不持有金鑰：以另一把金鑰重算。內容改寫過的一批一律拒絕，與變異的種類無關。
//   - 持有金鑰：這在防護的界線以外（見 docs/memory-lifecycle.md），用來測試第二層：由紀錄重建原文再移出一次。結果只能是拒絕，或接受。
//     接受時每一項都要能由 memory-forget 再寫出相同的內容（見 rewritten），復原的結果也須與紀錄所寫的完全相同
//     （見 expected）。原處未變時，復原後再遺忘一次要得到相同的紀錄。
//
// 拒絕時，紀錄與整個家目錄都逐位元組不變。
//
// 預設在每段文字的開頭、中間與結尾變異。全部位置與字元：MUNIN_MUTATIONS=all go test ./cmd/munin -run TestMutated。

// jnode 是保留順序與寫法的 JSON，可以表示重複、改名或順序不同的欄位。
type jnode struct {
	name string // 物件中的欄位名稱
	text string // 純量的原文
	open string // 物件為 {，陣列為 [，純量為空字串
	kids []*jnode
	kept bool // 鑑別碼本身受到變異，不重算
}

func parseNode(d *json.Decoder) *jnode {
	d.UseNumber() // 很大的數字也維持原文
	token, err := d.Token()
	if err != nil {
		panic(err)
	}
	open, nested := token.(json.Delim)
	if !nested {
		return &jnode{text: quoted(token)}
	}
	n := &jnode{open: open.String()}
	for d.More() {
		name := ""
		if n.open == "{" {
			key, _ := d.Token()
			name = key.(string)
		}
		kid := parseNode(d)
		kid.name = name
		n.kids = append(n.kids, kid)
	}
	_, _ = d.Token()
	return n
}

// rawBatches 是各次遺忘的原始位元組。重新編碼會改變非規範的跳脫，代號、長度與保留的內容都要以原文核對。
func rawBatches(record string) (list []string) {
	var batches []json.RawMessage
	_ = json.Unmarshal([]byte(record), &batches)
	for _, batch := range batches {
		list = append(list, string(batch))
	}
	return list
}

func quoted(value any) string {
	data, _ := json.Marshal(value)
	return string(data)
}

func (n *jnode) String() string {
	if n.open == "" {
		return n.text
	}
	var parts []string
	for _, kid := range n.kids {
		if n.open == "{" {
			parts = append(parts, quoted(kid.name)+":"+kid.String())
		} else {
			parts = append(parts, kid.String())
		}
	}
	return n.open + strings.Join(parts, ",") + map[string]string{"{": "}", "[": "]"}[n.open]
}

func (n *jnode) clone() *jnode {
	c := *n
	c.kids = nil
	for _, kid := range n.kids {
		c.kids = append(c.kids, kid.clone())
	}
	return &c
}

func (n *jnode) all(name string) (found []*jnode) {
	for _, kid := range n.kids {
		if n.open == "{" && kid.name == name {
			found = append(found, kid)
		}
	}
	return found
}

// sign 以 key 重算各次遺忘的鑑別碼。
func (n *jnode) sign(key []byte) {
	for _, batch := range n.kids {
		for _, text := range []func() string{func() string { return "" }, func() string { return macOf(key, batch.String()) }} {
			text := text()
			for _, mac := range batch.all("mac") {
				if !mac.kept {
					mac.text = quoted(text)
				}
			}
		}
	}
}

type mutant struct {
	where, how string // 位置以 # 代替序號
	root       *jnode
}

// blanks 是 ASCII 的控制字元與空白，以及 Unicode 的空白與零寬字元。
var blanks = func() (list []rune) {
	for c := rune(0); c <= unicode.MaxRune; c++ {
		if c <= 0x7f && unicode.IsControl(c) || unicode.IsSpace(c) || slices.Contains([]rune{0x180e, 0x200b, 0x200c, 0x200d, 0x2060, 0xfeff}, c) {
			list = append(list, c)
		}
	}
	return list
}()

// mutants 列出 root 的每一種變異，一次只變異一處。
func mutants(root *jnode) (list []mutant) {
	places, extra := 2, []string{"0"}
	if os.Getenv("MUNIN_MUTATIONS") == "all" {
		places, extra = 24, []string{"0", "x", " ", ",", "\n", "\r", "\"", "- "}
	}
	var visit func(n *jnode, path []int, where string)
	visit = func(n *jnode, path []int, where string) {
		for i, kid := range n.kids {
			at, name := append(slices.Clone(path), i), where+"[#]"
			if n.open == "{" {
				name = where + "." + kid.name
			}
			change := func(how string, edit func(parent *jnode, i int)) {
				copied := root.clone()
				parent := copied
				for _, step := range path {
					parent = parent.kids[step]
				}
				if kid.name == "mac" {
					parent.kids[i].kept = true
				}
				edit(parent, i)
				list = append(list, mutant{name, how, copied})
			}
			replace := func(how, text string) {
				change(how, func(p *jnode, i int) { p.kids[i] = &jnode{name: kid.name, text: text, kept: true} })
			}
			insert := func(how, name string) {
				change(how, func(p *jnode, i int) {
					again := p.kids[i].clone()
					again.name = name
					p.kids = slices.Insert(p.kids, i, again)
				})
			}
			change("刪除", func(p *jnode, i int) { p.kids = slices.Delete(p.kids, i, i+1) })
			replace("設為 null", "null")
			for _, text := range []string{"{}", "[]", "1", "1.5", "true", `"x"`, `""`} {
				replace("改型別", text)
			}
			change("包成陣列", func(p *jnode, i int) {
				p.kids[i] = &jnode{name: kid.name, open: "[", kids: []*jnode{p.kids[i]}}
			})
			if n.open == "{" {
				for _, name := range []string{strings.ToUpper(kid.name), strings.ToUpper(kid.name[:1]) + kid.name[1:], strings.Replace(kid.name, "s", "ſ", 1), kid.name + "x", "", " ", strings.Repeat("長", 300)} {
					if name != kid.name {
						change("改名", func(p *jnode, i int) { p.kids[i].name = name })
						insert("以另一個名稱複製", name)
						change("以另一個名稱複製三次", func(p *jnode, i int) {
							for range 3 {
								again := p.kids[i].clone()
								again.name = name
								p.kids = append(p.kids, again)
							}
						})
					}
				}
			}
			insert("複製", kid.name)
			if kid.name == "rest" {
				replace("剩下的內容改為空", quoted(shortSum("")))
			}
			if items := kid.all("text"); len(items) > 0 && strings.Contains(items[0].text, "progress_sum") { // 每日摘要換掉識別。原本相符的 progress_sum 隨之重算
				renamed := func(id string) *jnode {
					again := kid.clone()
					node := again.all("text")[0]
					var text string
					_ = json.Unmarshal([]byte(node.text), &text)
					old, _ := parseSections("", text)
					text = itemID.ReplaceAllString(text, `"id":"`+id+`"`)
					if found, _ := parseSections("", text); old[0].text("progress_sum") == old[0].sum() {
						text = strings.Replace(text, old[0].sum(), found[0].sum(), 1)
					}
					node.text = quoted(text)
					return again
				}
				for _, id := range []string{"x", "m-1", "m-ABCDEF0123456789", "m-1234567890abcdef"} {
					change("換識別", func(p *jnode, i int) { p.kids[i] = renamed(id) })
					change("以另一個識別複製", func(p *jnode, i int) { p.kids = append(p.kids, renamed(id)) })
				}
			}
			change("複製三次", func(p *jnode, i int) {
				p.kids = slices.Insert(p.kids, i, p.kids[i].clone(), p.kids[i].clone(), p.kids[i].clone())
			})
			if i > 0 {
				change("對調順序", func(p *jnode, i int) { p.kids[i-1], p.kids[i] = p.kids[i], p.kids[i-1] })
			}
			var text string
			var number int
			switch {
			case kid.open != "":
				visit(kid, at, name)
			case json.Unmarshal([]byte(kid.text), &text) == nil:
				runes := []rune(text)
				for place := range places + 1 {
					at := len(runes) * place / places
					for _, more := range extra {
						replace("改文字", quoted(string(runes[:at])+more+string(runes[at:])))
					}
					if at = min(at, len(runes)-1); at >= 0 {
						replace("改文字", quoted(string(runes[:at])+string(runes[at+1:])))
						replace("改文字", quoted(string(runes[:at])+string(runes[at:at+1])+string(runes[at:])))
					}
				}
				replace("改文字", quoted(text+text))
				replace("加入 BOM 的跳脫", `"\uFEFF`+kid.text[1:])
				if len(runes) > 0 && runes[0] < 0x80 {
					replace("值相同的跳脫", fmt.Sprintf(`"\u%04X`, runes[0])+quoted(string(runes[1:]))[1:])
				}
				for _, edge := range []string{"\n" + text, "\r\n" + text, text + "\n", text + "\r\n", strings.TrimLeft(text, "\r\n"), strings.TrimRight(text, "\r\n")} {
					replace("增刪換行", quoted(edge))
				}
				left := 1 // 替換幾個空白
				if os.Getenv("MUNIN_MUTATIONS") == "all" {
					left = len(runes)
					for _, c := range blanks {
						replace("加入空白或控制字元", quoted(string(c)+text))
					}
				}
				for at, old := range runes {
					if left > 0 && (unicode.IsSpace(old) || unicode.IsControl(old)) {
						left--
						for _, c := range blanks {
							replace("替換空白或控制字元", quoted(string(runes[:at])+string(c)+string(runes[at+1:])))
						}
					}
				}
			case json.Unmarshal([]byte(kid.text), &number) == nil:
				size := 0 // 內容的長度，加上位置後剛好到上限
				for _, near := range n.all("text") {
					_ = json.Unmarshal([]byte(near.text), &text)
					size = len(text)
				}
				for _, n := range []int{number + 1, number - 1, number + 2, number - 2, number + 3, number - 3, number + 4, number - 4, number + 5, number - 5, number + 10, -number - 1, 0, -1, 1 << 20, maxPlace, maxPlace + 1, 1 << 31, 1 << 40, 1 << 62,
					math.MaxInt64 - size - 1, math.MaxInt64 - size, math.MaxInt64 - size + 1, math.MaxInt64 - 1, math.MaxInt64, math.MinInt64, math.MinInt64 + 1} {
					if n < 0 {
						replace("改為負數", fmt.Sprint(n))
					} else if n != number {
						replace("改數字", fmt.Sprint(n))
					}
				}
				replace("改型別", "9223372036854775808") // 超出 int64
				replace("改型別", "-9223372036854775809")
			}
		}
	}
	visit(root, nil, "")
	return list
}

// trial 是一種起始狀態與它的正常結果。
type trial struct {
	name  string
	files map[string]string // 整個家目錄，不含復原紀錄
	want  map[string]acted
}

type acted struct {
	code  int
	out   string
	files map[string]string
}

const (
	recordName = ".munin/forgotten.json"
	keyName    = ".munin/forgotten.key" // 隨最後一批一併移除
	importName = ".munin/import-record.json"
	libraryDir = "agents-memory/"
	maxPlace   = 1 << 30 // 位置的合理上限，遠大於任何記憶檔案
)

// putHome 讓家目錄由 now 變成 files。
func putHome(t *testing.T, home string, now, files map[string]string) {
	t.Helper()
	for _, name := range slices.Backward(names(now)) {
		if _, ok := files[name]; !ok {
			if err := os.Remove(filepath.Join(home, filepath.FromSlash(name))); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, text := range files {
		if old, ok := now[name]; (!ok || old != text) && !strings.HasSuffix(name, "/") {
			write(t, filepath.Join(home, filepath.FromSlash(name)), text)
		}
	}
}

func safely(args ...string) (code int, out string) {
	defer func() {
		if r := recover(); r != nil {
			code, out = -1, fmt.Sprintf("panic：%v\n%s", r, debug.Stack())
		}
	}()
	var text strings.Builder
	return run(args, &text, &text), text.String()
}

// whyDamaged 是讀不懂的原因，由 TestRemovingOneUnreadableRecord 驗證。
var whyDamaged = regexp.MustCompile(`(  - 代號 \d+-[0-9a-f]{16}（\d+ 位元組，)(?:較舊版本的格式|與鑑別碼不符，金鑰遺失或換過，或內容已改動|損壞，[^\n]*)）`)

var rangeCode = regexp.MustCompile(`範圍代碼：(\w+)`)

// act 執行一種操作，徹底刪除包含預覽與確認。輸出不含隨時間或內容計算的代碼。
func act(t *testing.T, home, what, id string) acted {
	t.Helper()
	code, out := 0, ""
	switch what {
	case "復原":
		code, out = safely("memory-restore", "--id", id)
	case "列出":
		code, out = safely("memory-restore")
	case "徹底刪除":
		code, out = safely("memory-purge", "--id", id)
		if m := rangeCode.FindStringSubmatch(out); code == exitNeedsConfirm && m != nil {
			code, out = safely("memory-purge", "--id", id, "--confirm", m[1])
		}
	}
	return acted{code, whyDamaged.ReplaceAllString(rangeCode.ReplaceAllString(out, ""), "$1）"), snapshot(t, home)}
}

func TestMutatedRecoveryRecordsAreRefusedOrMeanTheSame(t *testing.T) {
	mixed := func(t *testing.T, f importFixture) string {
		progress(t, f, "已完成")
		daily := filepath.Join(f.library, "daily", "2026-01-05.md")
		write(t, daily, "手寫前言\n\n"+readFile(t, daily))
		return daily
	}
	forget := func(t *testing.T, f importFixture) (importFixture, string) {
		target := overviewOf(t, f, f.idA)
		wantContains(t, lifecycle(t, exitOK, "memory-forget", target), "含目前進度的每日摘要")
		return f, target[1]
	}
	for _, c := range []struct {
		name  string
		build func(t *testing.T) (f importFixture, id string)
		more  func(record string) string
	}{
		{"整筆", func(t *testing.T) (importFixture, string) {
			f := newImport(t)
			target := saved(t, "無關的偏好", "無關的正文。")
			saved(t, "留下的偏好", "留下的正文。")
			lifecycle(t, exitOK, "memory-forget", target)
			return f, target[1]
		}, nil},
		{"每日摘要", func(t *testing.T) (importFixture, string) {
			f := newImport(t)
			mixed(t, f)
			return forget(t, f)
		}, nil},
		{"多筆每日摘要，含較早的進度與 CRLF", func(t *testing.T) (importFixture, string) {
			f := newImport(t)
			onDay(t, "2026-01-04")
			progress(t, f, "已完成")
			onDay(t, "2026-01-05")
			progress(t, f, "進行中")
			daily := mixed(t, f)
			write(t, daily, strings.ReplaceAll(readFile(t, daily), "\n", "\r\n"))
			return forget(t, f)
		}, nil},
		{"失效的摘要", func(t *testing.T) (importFixture, string) {
			f := newImport(t)
			daily := mixed(t, f)
			write(t, daily, strings.Replace(readFile(t, daily), "- 已完成\n", "  - 已完成\n", 1))
			target := dailies(t, f)[0]
			lifecycle(t, exitOK, "memory-forget", []string{"--id", target.ID, "--seen", target.Version()})
			return f, target.ID
		}, nil},
		{"註解有空白", func(t *testing.T) (importFixture, string) {
			f := newImport(t)
			daily := mixed(t, f)
			write(t, daily, strings.Replace(readFile(t, daily), `,"progress_sum":`, ` , "progress_sum" : `, 1))
			return forget(t, f)
		}, nil},
		{"檔尾沒有換行，欄名有跳脫", func(t *testing.T) (importFixture, string) {
			f := newImport(t)
			progress(t, f, "已完成")
			daily := filepath.Join(f.library, "daily", "2026-01-05.md")
			write(t, daily, strings.TrimSpace(strings.Replace(readFile(t, daily), `"progress_sum"`, `"progress\u005fsum"`, 1)))
			return forget(t, f)
		}, nil},
		{"來源、索引與並存的同名內容", func(t *testing.T) (importFixture, string) {
			f, target := chatDecision(t)
			decisions := filepath.Join(f.library, "decisions", "global.md")
			write(t, decisions, readFile(t, decisions)+"\n"+item(0xe1, "資料庫", "decision", `"global"`, "active", "", "另一個決定"))
			lifecycle(t, exitOK, "memory-forget", target[:4])
			return f, target[1]
		}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			onDay(t, "2026-01-05")
			f, id := c.build(t)
			munin(t, exitOK, "memory-restore")
			mutateRecord(t, f, id, "", readFile(t, forgottenFile(f.library)))
		})
	}
	t.Run("期滿的另一批", func(t *testing.T) {
		f := newImport(t)
		onDay(t, "2025-10-01")
		lifecycle(t, exitOK, "memory-forget", saved(t, "期滿的偏好", "期滿的正文。"))
		expired := strings.TrimSuffix(readFile(t, forgottenFile(f.library)), "]\n")
		if err := os.Remove(forgottenFile(f.library)); err != nil {
			t.Fatal(err)
		}
		onDay(t, "2026-01-05")
		mixed(t, f)
		target := overviewOf(t, f, f.idA)
		lifecycle(t, exitOK, "memory-forget", target)
		expired = strings.TrimPrefix(expired, "[") + ","
		mutateRecord(t, f, target[1], expired, "["+expired+strings.TrimPrefix(readFile(t, forgottenFile(f.library)), "["))
	})
}

func mutateRecord(t *testing.T, f importFixture, id, expired, record string) {
	root := parseNode(json.NewDecoder(strings.NewReader(record)))
	if again := root.String() + "\n"; again != record {
		t.Fatalf("測試的 JSON 與實際不同：\n%s\n%s", again, record)
	}
	key := recoveryKey(t, f.library)
	copied := root.clone()
	if copied.sign(key); copied.String()+"\n" != record {
		t.Fatalf("測試的鑑別碼與實際不同：\n%s\n%s", copied, record)
	}
	var stored []lifeStored
	if err := json.Unmarshal([]byte(record), &stored); err != nil {
		t.Fatal(err)
	}

	var base map[string]string // 沒有任何記憶條目的家目錄
	originals := map[string]bool{}
	for _, batch := range root.kids {
		originals[batch.String()] = true
	}

	still := trial{name: "原處未變", files: snapshot(t, f.home)}
	delete(still.files, recordName)
	moved := trial{name: "原處已變", files: maps.Clone(still.files)}
	base = maps.Clone(still.files)
	maps.DeleteFunc(base, func(name, _ string) bool {
		return strings.HasPrefix(name, libraryDir) && strings.HasSuffix(name, ".md")
	})
	for _, batch := range stored {
		for _, item := range batch.Items {
			name := "agents-memory/" + filepath.ToSlash(item.Path)
			if !strings.HasPrefix(moved.files[name], "期間的手寫內容") {
				moved.files[name] = "期間的手寫內容\n\n" + moved.files[name]
			}
			for dir := filepath.ToSlash(filepath.Dir(name)); dir != "."; dir = filepath.ToSlash(filepath.Dir(dir)) {
				moved.files[dir+"/"] = ""
			}
		}
	}
	doing := []string{"復原", "列出", "徹底刪除"}
	at := snapshot(t, f.home) // 目前的檔案
	try := func(s *trial, record, what string) (before map[string]string, got acted) {
		before = maps.Clone(s.files)
		before[recordName] = record
		putHome(t, f.home, at, before)
		got = act(t, f.home, what, id)
		at = maps.Clone(got.files)
		return before, got
	}
	// again 以 files 為家目錄執行一次遺忘，回傳寫出的紀錄。
	again := func(files map[string]string, id string) (batch recovery, ok bool) {
		for _, name := range names(files) {
			for dir := path.Dir(strings.TrimSuffix(name, "/")); dir != "."; dir = path.Dir(dir) {
				files[dir+"/"] = ""
			}
		}
		putHome(t, f.home, at, files)
		at = snapshot(t, f.home)
		e, found := entryIn(files, id)
		if !found {
			return batch, false
		}
		code, _ := safely("memory-forget", "--id", id, "--seen", e.Version(), "--confirm")
		at = snapshot(t, f.home)
		var batches []recovery
		if code != exitOK || json.Unmarshal([]byte(at[recordName]), &batches) != nil || len(batches) == 0 {
			return batch, false
		}
		return batches[len(batches)-1], true
	}
	known := map[string]string{}
	reason := func(batch string) string { // 不可能由程式寫出的原因，沒有時為空字串
		if _, ok := known[batch]; !ok {
			known[batch] = rewritten(t, batch, key, func(files map[string]string, id string) (recovery, bool) {
				lab := maps.Clone(base)
				maps.Copy(lab, files)
				return again(lab, id)
			})
		}
		return known[batch]
	}
	for batch := range originals {
		if why := reason(batch); why != "" {
			t.Fatalf("正常操作的紀錄應能重新寫出：%s\n%s", why, batch)
		}
	}
	trials := []*trial{&still, &moved}
	for _, s := range trials {
		s.want = map[string]acted{}
		for _, what := range doing {
			if _, s.want[what] = try(s, record, what); s.want[what].code != exitOK {
				t.Fatalf("%s時%s：%+v", s.name, what, s.want[what])
			}
		}
	}

	for _, s := range trials { // 先確認模型與正常操作的結果一致
		for _, what := range []string{"復原", "徹底刪除"} {
			before := maps.Clone(s.files)
			before[recordName] = record
			if want := shouldLeave(before, record, id, what, s.want[what], func(string) bool { return true }); !maps.Equal(want, tidy(s.want[what].files)) {
				t.Fatalf("%s時%s，測試的模型與實際不同：%s", s.name, what, firstDifference(want, tidy(s.want[what].files)))
			}
		}
		if want := listing(record, nil); s.want["列出"].out != want {
			t.Fatalf("測試預期的清單與實際不同：\n%s\n%s", want, s.want["列出"].out)
		}
	}

	refused, other, seen := map[bool]int{}, map[string]int{}, map[string]bool{record: true}
	tried, untouched, same, round := map[bool]int{}, 0, 0, 0
	check := func(m mutant, owned bool, text string) {
		reason := reason
		if !owned { // 沒有金鑰時，只接受逐位元組不變的一批
			reason = func(batch string) string {
				if originals[batch] {
					return ""
				}
				return "沒有金鑰，內容已改寫"
			}
		}
		kind := m.where + " " + m.how
		var target string // 對象所在的一批
		good, copies := map[string]bool{}, map[string]int{}
		if json.Valid([]byte(text)) {
			for _, raw := range rawBatches(text) {
				copies[raw]++
				var one recovery
				if json.Unmarshal([]byte(raw), &one) == nil && one.ID == id {
					target = raw
				}
			}
		}
		for _, s := range trials {
			for _, what := range doing {
				tried[owned]++
				before, got := try(s, text, what)
				want, why := s.want[what], ""
				switch {
				case got.code == -1:
				case what == "列出":
					if !onlyExpired(before, got.files, text) {
						why = "列出時改變了檔案"
						break
					}
					if got.code != exitOK && strings.Contains(got.out, "無法讀取") && strings.Contains(got.out, "較舊版本") {
						refused[owned]++
						continue
					}
					for raw := range copies { // 列出的只能是程式寫得出來的
						good[raw] = originals[raw]
					}
					if got.code == exitOK && got.out == listing(text, good) {
						refused[owned]++
						continue
					}
					for raw := range copies {
						good[raw] = reason(raw) == ""
					}
					if got.code == exitOK && got.out == listing(text, good) {
						if owned {
							other[kind]++
						} else {
							untouched++
						}
						continue
					}
					why = "應列出：" + listing(text, good)
				case got.code != exitOK && maps.Equal(got.files, before):
					refused[owned]++
					continue
				case got.code == exitOK:
					if why = reason(target); copies[target] > 1 {
						why = "同一次遺忘有兩份"
					}
					if why != "" {
						break
					}
					model := shouldLeave(before, text, id, what, want, func(raw string) bool { return reason(raw) == "" })
					if why = firstDifference(model, tidy(got.files)); why != "" {
						break
					}
					if what == "復原" && s == &still { // 復原後再遺忘一次，寫出的每一項都要與原本相同
						var old recovery
						_ = json.Unmarshal([]byte(target), &old)
						files := maps.Clone(got.files)
						delete(files, recordName)
						fresh, ok := again(files, id)
						moved, now := map[string]bool{}, maps.Clone(before) // 有一項不能放回原處，加在結尾時，同一個檔案的位置本來就不同
						for _, x := range slices.Backward(old.Items) {
							text := now[libraryDir+x.Path]
							if shortSum(text) != x.Rest {
								moved[x.Path] = true
							} else {
								now[libraryDir+x.Path] = text[:x.At] + x.Text + text[x.At:]
							}
						}
						for _, item := range fresh.Items {
							ok = ok && slices.ContainsFunc(old.Items, func(x recoveryItem) bool {
								if moved[x.Path] { // 之後另有內容時，結尾也會補上空行
									x.At, x.Rest, x.Text = item.At, item.Rest, strings.TrimRight(x.Text, "\r\n")+item.Text[len(strings.TrimRight(item.Text, "\r\n")):]
								}
								return x == item
							})
						}
						if round++; !ok {
							why = fmt.Sprintf("復原後再遺忘一次，紀錄不同：%+v", fresh.Items)
							break
						}
					}
					if !owned {
						untouched++
					} else if other[kind]++; got.out == want.out && maps.Equal(got.files, want.files) {
						other[kind]--
						same++
					}
					continue
				}
				t.Errorf("%s，%s，%s（持有金鑰 %v）：結束碼 %d，%s\n%s\n紀錄 %s", s.name, what, kind, owned, got.code, why, got.out, text)
			}
		}
	}
	for _, text := range []string{"null", "{}", "1", `"x"`, "true", "", "[", "[null]", "[[]]", "[1]", strings.Trim(record, "[]\n"), "[" + record + "]", record[:len(record)/2]} {
		check(mutant{"", "頂層改型別", nil}, false, text)
	}
	for _, m := range mutants(root) {
		for _, owned := range []bool{true, false} {
			with := otherKey
			if owned {
				with = key
			}
			if m.root.sign(with); !seen[m.root.String()+"\n"] {
				seen[m.root.String()+"\n"] = true
				check(m, owned, m.root.String()+"\n")
			}
		}
	}
	t.Logf("不持有金鑰 %d 次：拒絕 %d，這一批沒有改寫 %d", tried[false], refused[false], untouched)
	t.Logf("持有金鑰 %d 次：拒絕 %d，與未變異相同 %d，復原後再遺忘 %d", tried[true], refused[true], same, round)
	for kind, n := range other {
		if n == 0 {
			delete(other, kind)
		}
	}
	for _, kind := range slices.Sorted(maps.Keys(other)) {
		t.Logf("接受，程式也寫得出來：%s，%d 次", kind, other[kind])
	}
}

// onlyExpired 表示列出時最多只移除期滿的批次，其他批次與檔案都逐位元組不變。
func onlyExpired(before, after map[string]string, record string) bool {
	rest := maps.Clone(after)
	_, stored := after[recordName]
	if _, left := after[keyName]; left != stored {
		return false
	}
	if rest[recordName], rest[keyName] = record, before[keyName]; !maps.Equal(rest, before) {
		return false
	}
	if after[recordName] == record {
		return true
	}
	kept := []string{}
	for _, batch := range rawBatches(record) {
		if at := parseNode(json.NewDecoder(strings.NewReader(batch))).all("at"); len(at) == 0 || !strings.HasPrefix(at[0].text, `"2025-`) || strings.Contains(after[recordName], batch) {
			kept = append(kept, batch)
		}
	}
	return len(kept) == 0 && after[recordName] == "" || after[recordName] == "["+strings.Join(kept, ",")+"]\n"
}

// entryIn 找出 files 中識別為 id 的條目。
func entryIn(files map[string]string, id string) (memory.Entry, bool) {
	for _, name := range names(files) {
		if strings.HasPrefix(name, libraryDir) && strings.HasSuffix(name, ".md") {
			for _, e := range memory.ParseDocument([]byte(files[name])).Entries() {
				if e.ID == id {
					return e, true
				}
			}
		}
	}
	return memory.Entry{}, false
}

var itemID = regexp.MustCompile(`"id":"[^"]*"`)

// sum 依 docs/memory-format.md 的說明計算 progress_sum。
func (s lifeSection) sum() string {
	var scope []string
	_ = json.Unmarshal(s.fields["scope"], &scope)
	return shortSum(strings.Join(slices.Concat([]string{s.id}, scope, []string{s.title, strings.Join(textLines(s.body), "\n")}), "\n"))
}

// rewritten 回傳這一批不可能由程式寫出的原因，沒有時為空字串。每一項都放回一份原文，再以 forget 實際遺忘一次來比較。
// 紀錄只有剩下內容的摘要，原文的其他部分由測試補上，因此不比較 rest，只有「沒有剩下任何內容」可以核對。
func rewritten(t *testing.T, batch string, key []byte, forget func(files map[string]string, id string) (recovery, bool)) string {
	t.Helper()
	var r recovery
	if json.Unmarshal([]byte(batch), &r) != nil || r.signed(t, key) != batch {
		return "重新編碼後不同"
	}
	var at time.Time
	if json.Unmarshal(r.At, &at) != nil || quoted(at.UTC()) != string(r.At) {
		return "時間不是 UTC"
	}
	if len(r.Items) == 0 {
		return "沒有任何一項"
	}
	ids, sources := map[string]bool{}, []string{}
	for i, item := range r.Items {
		found, hand := parseSections(item.Path, strings.TrimPrefix(item.Text, "\ufeff"))
		if len(found) != 1 || hand != "" || ids[found[0].id] || i == 0 && found[0].id != r.ID {
			return "識別或內容的筆數不符"
		}
		ids[found[0].id] = true
		var own []string
		_ = json.Unmarshal(found[0].fields["sources"], &own)
		for _, source := range own {
			source, _, _ = strings.Cut(source, "@")
			sources = append(sources, source)
		}
		if strings.Contains(item.Path, "\x00") {
			return "檔名不可能存在"
		}
		if !hexSum.MatchString(item.Rest) {
			return "剩下部分的摘要格式不符"
		}
		if item.At < 0 || item.At > maxPlace || item.At > 0 && item.Rest == shortSum("") {
			return "整筆的位置不可能"
		}
		item.At, item.Rest = min(item.At, 1<<21), "" // 前面只是空行，再多也相同
		fresh, ok := forget(map[string]string{libraryDir + item.Path: strings.Repeat("\n", item.At) + item.Text}, found[0].id)
		if ok {
			fresh.Items[0].Rest = ""
		}
		if !ok || item != fresh.Items[0] {
			return fmt.Sprintf("整筆重新遺忘後不同：%+v", fresh.Items)
		}
		if i > 0 && !follows(item, found[0], own, forget) {
			return "不會隨另一筆一併移出"
		}
	}
	for i, id := range r.Excluded {
		if !slices.Contains(sources, id) || slices.Contains(r.Excluded[:i], id) {
			return "排除的來源不屬於這些內容，或重複"
		}
	}
	return ""
}

// follows 另造一筆內容並遺忘它，確認 item 會一併移出。每日摘要以其中任一行作為概覽的進度。
func follows(item recoveryItem, own lifeSection, sources []string, forget func(files map[string]string, id string) (recovery, bool)) bool {
	id, kind, name, scope, bodies := "m-0000000000000abc", "decision", "decisions/x.md", `["global"]`, []string{"正文"}
	if text := strings.Trim(string(own.fields["replaces"]), `"`); text != "" {
		id = text
	} else if own.fields["progress_sum"] != nil {
		kind, name, scope, bodies = "overview", "project-overviews/x.md", string(own.fields["scope"]), nil
		for _, line := range textLines(own.body) {
			bodies = append(bodies, "- 進度："+strings.TrimPrefix(line, "- "))
		}
	}
	return slices.ContainsFunc(bodies, func(body string) bool {
		seed := "## 另一筆\n<!-- munin {\"id\":" + quoted(id) + ",\"kind\":" + quoted(kind) + ",\"scope\":" + scope + ",\"sources\":" + quoted(append([]string{"user:2026-01-05"}, sources...)) + ",\"status\":\"active\"} -->\n" + body + "\n"
		fresh, ok := forget(map[string]string{libraryDir + name: seed, libraryDir + item.Path: item.Text}, id)
		return ok && slices.ContainsFunc(fresh.Items, func(x recoveryItem) bool { return x.Path == item.Path && x.Text == item.Text })
	})
}

var hexSum = regexp.MustCompile(`^[0-9a-f]{16}$`)

// listing 是列出時應有的完整輸出。good 不為 nil 時，不在其中或重複的批次都已損壞。
// 有損壞的批次時，含有來源、索引、候選或 Munin 的摘要的，以及最近一份已損壞的，都不能復原。
func listing(record string, good map[string]bool) string {
	type shown struct {
		id, line string
		alone    bool
	}
	var intact []shown
	latest := map[string]bool{} // 同一識別最近的一份是否完好
	batches := rawBatches(record)
	damaged, at, codes := 0, 0, ""
	for _, text := range batches {
		copies := 0
		for _, x := range batches {
			if x == text {
				copies++
			}
		}
		var one lifeStored
		broken := good != nil && !good[text] || json.Unmarshal([]byte(text), &one) != nil
		until := one.At.Add(30 * 24 * time.Hour)
		if !broken && !now().Before(until) {
			continue // 期滿的會先移除，重複也一樣
		}
		if at++; broken || copies > 1 {
			damaged++
			codes += fmt.Sprintf("  - 代號 %d-%s（%d 位元組，）\n", at, shortSum(text), len(text))
			var known struct{ ID string }
			_ = json.Unmarshal([]byte(text), &known)
			latest[known.ID] = false
			continue
		}
		found, _ := parseSections("", one.Items[0].Text)
		e := found[0]
		alone := len(one.Items) == 1 && len(one.Excluded) == 0 && e.text("kind") != "history" && e.text("replaces") == "" && (e.text("progress_sum") == "" || e.text("progress_sum") != e.sum())
		latest[one.ID] = true
		intact = append(intact, shown{one.ID, fmt.Sprintf("  - %s（%s）：--id %s，%s 期滿\n", visible(found[0].title, false), visible(one.Items[0].Path, false), one.ID, until.Local().Format("2006-01-02 15:04")), alone})
	}
	count, blocked := [2]int{}, [2]string{}
	for _, s := range intact {
		at := 0
		if damaged > 0 && (!s.alone || !latest[s.id]) {
			at = 1
		}
		count[at]++
		blocked[at] += s.line
	}
	lines := fmt.Sprintf("可復原：%d 筆\n", count[0]) + blocked[0]
	if count[1] > 0 {
		lines += fmt.Sprintf("因為另有損壞的復原紀錄，目前不能復原：%d 筆\n", count[1]) + blocked[1]
	}
	if damaged > 0 {
		lines += fmt.Sprintf("另有 %d 筆的復原紀錄已損壞，不能復原也不會自動移除。%s\n", damaged, memory.DamagedHelp) + codes
	}
	return lines
}

// tidy 把匯入紀錄改為固定的寫法，其他檔案不變。
func tidy(files map[string]string) map[string]string {
	files = maps.Clone(files)
	var record map[string]map[string]any
	if json.Unmarshal([]byte(files[importName]), &record) == nil {
		files[importName] = quoted(record)
	}
	return files
}

func firstDifference(want, got map[string]string) string {
	for _, name := range names(want) {
		if text, ok := got[name]; !ok || text != want[name] {
			return fmt.Sprintf("%s\n應為 %q\n實際 %q（存在 %v）", name, want[name], text, ok)
		}
	}
	for _, name := range names(got) {
		if _, ok := want[name]; !ok {
			return fmt.Sprintf("多出 %s：%q", name, got[name])
		}
	}
	return ""
}

// storedChat 是匯入來源中一個對話的寫法。
var storedChat = regexp.MustCompile(`^[a-z-]+-chat:[0-9a-f]{16}$`)

// expected 依紀錄的原文，由操作前的家目錄 before 算出操作後整個家目錄應有的內容。
// 徹底刪除時，記憶庫的部分與未變異時相同，只有紀錄由此算出。
func shouldLeave(before map[string]string, record, id, what string, normal acted, sound func(batch string) bool) map[string]string {
	files := maps.Clone(before)
	if what == "徹底刪除" {
		files = maps.Clone(normal.files)
	}
	delete(files, recordName)
	delete(files, keyName)
	var kept []string
	var batch lifeStored
	for _, raw := range rawBatches(record) {
		var one lifeStored
		_ = json.Unmarshal([]byte(raw), &one)
		if one.ID == id {
			batch = one
		} else if !sound(raw) || now().Before(one.At.Add(30*24*time.Hour)) {
			kept = append(kept, raw)
		}
	}
	if len(kept) > 0 {
		files[recordName], files[keyName] = "["+strings.Join(kept, ",")+"]\n", before[keyName]
	}
	if what == "徹底刪除" {
		var imports map[string]map[string]any // 清除的對話不再匯入，以紀錄中的來源為準
		if json.Unmarshal([]byte(before[importName]), &imports) == nil {
			for _, item := range batch.Items {
				found, _ := parseSections("", item.Text)
				var id string
				var sources []string
				_, _ = json.Unmarshal(found[0].fields["id"], &id), json.Unmarshal(found[0].fields["sources"], &sources)
				for _, source := range sources {
					source, _, _ = strings.Cut(source, "@") // 索引的來源另記讀到的位置
					if storedChat.MatchString(source) {
						if imports[source] == nil {
							imports[source] = map[string]any{}
						}
						imports[source]["excluded"] = true
						if gone, _ := imports[source]["gone"].([]any); !slices.Contains(gone, any(id)) {
							imports[source]["gone"] = append(gone, id)
						}
					}
				}
			}
			files[importName] = quoted(imports)
		}
		return tidy(files)
	}

	splice := func(text string, at int, part string) string {
		if at > len(text) {
			return "位置超出內容"
		}
		return text[:at] + part + text[at:]
	}
	for _, item := range slices.Backward(batch.Items) { // 與移出的順序相反
		place := libraryDir + filepath.ToSlash(item.Path)
		if text := files[place]; shortSum(text) == item.Rest {
			files[place] = splice(text, item.At, item.Text)
		} else { // 原處已變，以一行空行隔開加在檔案結尾
			newline := "\n"
			if strings.Contains(text, "\r\n") {
				newline = "\r\n"
			}
			for text != "" && !strings.HasSuffix(strings.ReplaceAll(text, "\r\n", "\n"), "\n\n") {
				text += newline
			}
			files[place] = text + item.Text
		}
		for dir := path.Dir(place); dir != "."; dir = path.Dir(dir) {
			files[dir+"/"] = ""
		}
	}

	var imports map[string]map[string]any // 解除因這次遺忘而設定的排除
	if json.Unmarshal([]byte(files[importName]), &imports) == nil {
		for _, item := range batch.Items { // 放回的條目不再算是由這台移出的
			found, _ := parseSections("", item.Text)
			var id string
			var sources []string
			_, _ = json.Unmarshal(found[0].fields["id"], &id), json.Unmarshal(found[0].fields["sources"], &sources)
			for _, source := range sources {
				source, _, _ = strings.Cut(source, "@")
				gone, _ := imports[source]["gone"].([]any)
				if gone = slices.DeleteFunc(gone, func(one any) bool { return one == id }); len(gone) > 0 {
					imports[source]["gone"] = gone
				} else {
					delete(imports[source], "gone")
				}
			}
		}
		for _, source := range batch.Excluded {
			if delete(imports[source], "excluded"); len(imports[source]) == 0 {
				delete(imports, source)
			}
		}
		files[importName] = quoted(imports)
	}
	return tidy(files)
}
