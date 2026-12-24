package main

import (
	"bytes"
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

	"milktea-munin/memory"
)

// 復原紀錄的變異測試。由正常操作產生的紀錄出發，對每一個欄位與陣列元素各施加一種變異並重算摘要，
// 在原處未變與已變時各執行復原、列出與徹底刪除。結果只能與未變異時完全相同，或拒絕且所有檔案逐位元組不變。
// 缺少、改名、重複或型別不同一律拒絕，即使那一處這次用不到、結果剛好相同。
//
// 摘要有兩種重算方式：
//   - 只重算整次的 sum，沒有例外。
//   - 各項的 sum 也重算，這時只有結構檢查能發現。改寫後沒有任何矛盾的紀錄（otherRecord）無法與真的紀錄區分，
//     只要求依紀錄所寫的內容放回，由測試自行算出整個家目錄應有的結果，見 expected。
//     能由紀錄本身判定的矛盾（contradicts）先排除，不論屬於哪一種例外都必須拒絕。
//
// 預設在每段文字的開頭、中間與結尾變異。全部位置與字元：MUNIN_MUTATIONS=all go test ./cmd/munin -run TestMutated。

// jnode 是保留順序與寫法的 JSON，可以表示重複、改名或順序不同的欄位。
type jnode struct {
	name string // 物件中的欄位名稱
	text string // 純量的原文
	open string // 物件為 {，陣列為 [，純量為空字串
	kids []*jnode
	kept bool // 摘要本身受到變異，不重算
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

// sign 重算各次遺忘的摘要。each 為否時只重算整次的摘要，各項的摘要維持原樣。
func (n *jnode) sign(each bool) {
	set := func(sums []*jnode, text string) {
		for _, sum := range sums {
			if !sum.kept {
				sum.text = quoted(text)
			}
		}
	}
	for _, batch := range n.kids {
		var items []*jnode
		for _, list := range batch.all("items") {
			items = append(items, list.kids...)
		}
		if set(batch.all("sum"), ""); each {
			for _, item := range items {
				set(item.all("sum"), "")
			}
			all := batch.String()
			for i, item := range items {
				set(item.all("sum"), shortSum(fmt.Sprintf("%s\n%d", all, i)))
			}
		}
		set(batch.all("sum"), shortSum(batch.String()))
	}
}

type mutant struct {
	where, how string // 位置以 # 代替序號
	root       *jnode
}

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
				if kid.name == "sum" {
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
			case json.Unmarshal([]byte(kid.text), &number) == nil:
				size := 0 // 片段的長度，加上位置後剛好到上限
				for _, near := range n.all("text") {
					_ = json.Unmarshal([]byte(near.text), &text)
					size = len(text)
				}
				for _, n := range []int{number + 1, number - 1, number + 10, -number - 1, 0, -1, 1 << 20, maxPlace, maxPlace + 1, 1 << 31, 1 << 40, 1 << 62,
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
	want  map[string]result
}

type result struct {
	code  int
	out   string
	files map[string]string
}

const (
	recordName = ".munin/forgotten.json"
	importName = ".munin/import-record.json"
	libraryDir = "agents-memory/"
	maxPlace   = 1 << 30 // 位置的合理上限，遠大於任何記憶檔案
)

// put 讓家目錄由 now 變成 files。
func put(t *testing.T, home string, now, files map[string]string) {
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

var rangeCode = regexp.MustCompile(`範圍代碼：(\w+)`)

// act 執行一種操作，徹底刪除包含預覽與確認。輸出不含隨時間或內容計算的代碼。
func act(t *testing.T, home, what, id string) result {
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
	return result{code, rangeCode.ReplaceAllString(out, ""), snapshot(t, home)}
}

func TestMutatedRecoveryRecordsAreRefusedOrMeanTheSame(t *testing.T) {
	mixed := func(t *testing.T, f importFixture) string {
		progress(t, f, "已完成")
		daily := filepath.Join(f.library, "daily", "2026-01-05.md")
		write(t, daily, "手寫前言\n\n"+readFile(t, daily)+"- 使用者的記錄\n")
		return daily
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
		{"單一片段", func(t *testing.T) (importFixture, string) {
			f := newImport(t)
			mixed(t, f)
			target := overviewOf(t, f, f.idA)
			lifecycle(t, exitOK, "memory-forget", target)
			return f, target[1]
		}, nil},
		{"多個片段與整筆", func(t *testing.T) (importFixture, string) {
			f := newImport(t)
			onDay(t, "2026-01-04")
			progress(t, f, "已完成")
			onDay(t, "2026-01-05")
			progress(t, f, "進行中")
			daily := mixed(t, f)
			for _, e := range dailies(t, f) {
				if strings.Contains(e.Body, "使用者的記錄") {
					revise(t, exitNeedsConfirm, e, "0", "--body", "- 補充\n- 已完成")
				}
			}
			write(t, daily, strings.ReplaceAll(readFile(t, daily), "\n", "\r\n"))
			target := overviewOf(t, f, f.idA)
			lifecycle(t, exitOK, "memory-forget", target)
			return f, target[1]
		}, nil},
		{"只有失效的標記", func(t *testing.T) (importFixture, string) {
			f := newImport(t)
			daily := mixed(t, f)
			write(t, daily, strings.Replace(readFile(t, daily), "- 已完成\n", "  - 已完成\n", 1))
			target := overviewOf(t, f, f.idA)
			lifecycle(t, exitOK, "memory-forget", target)
			return f, target[1]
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

var (
	batchOnly = regexp.MustCompile(`^\[#\] (刪除|複製|複製三次|對調順序)$`)                                           // 整批都在或不在，各批本身沒有改變
	unused    = regexp.MustCompile(`^\[#\]\.(items\[#\]\..*at 改(數字|型別)|(excluded|beside)\[#\] 複製(三次)?)$`) // 原處已變時用不到的位置，以及重複列出的識別
)

// otherRecord 是全部摘要都重算後，內容不同但沒有任何矛盾的變異：移出的文字、位置或時間本來就是另一種寫法，
// 或少了一項、換了順序。實際的損壞不會連同摘要一起重算。
var otherRecord = regexp.MustCompile(`^\[#\]\.(items\[#\] (刪除|對調順序)|items\[#\]\.(path|text|cuts\[#\]\.text) 改文字|excluded(\[#\])? 刪除|(beside\[#\]|at) 改(文字|型別)|beside(\[#\])? 刪除)$`)

func mutateRecord(t *testing.T, f importFixture, id, expired, record string) {
	root := parseNode(json.NewDecoder(strings.NewReader(record)))
	if again := root.String() + "\n"; again != record {
		t.Fatalf("測試的 JSON 與實際不同：\n%s\n%s", again, record)
	}
	for _, each := range []bool{false, true} {
		if copied := root.clone(); true {
			if copied.sign(each); copied.String()+"\n" != record {
				t.Fatalf("測試的摘要與實際不同：\n%s\n%s", copied, record)
			}
		}
	}
	var stored []lifeStored
	if err := json.Unmarshal([]byte(record), &stored); err != nil {
		t.Fatal(err)
	}

	originals := map[string]bool{}
	for _, batch := range root.kids {
		originals[batch.String()] = true
	}

	still := trial{name: "原處未變", files: snapshot(t, f.home)}
	delete(still.files, recordName)
	moved := trial{name: "原處已變", files: maps.Clone(still.files)}
	for _, batch := range stored {
		for _, item := range batch.Items {
			name := "agents-memory/" + filepath.ToSlash(item.Path)
			moved.files[name] = strings.Replace(moved.files[name], "- 使用者的記錄", "- 使用者的新記錄", 1)
			moved.files[name] = strings.Replace(moved.files[name], "- 補充", "- 新的補充", 1)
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
	try := func(s *trial, record, what string) (before map[string]string, got result) {
		before = maps.Clone(s.files)
		before[recordName] = record
		put(t, f.home, at, before)
		got = act(t, f.home, what, id)
		at = maps.Clone(got.files)
		return before, got
	}
	trials := []*trial{&still, &moved}
	for _, s := range trials {
		s.want = map[string]result{}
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
			if want := expected(before, record, id, what, s.want[what]); !maps.Equal(want, tidy(s.want[what].files)) {
				t.Fatalf("%s時%s，測試的模型與實際不同：%s", s.name, what, firstDifference(want, tidy(s.want[what].files)))
			}
		}
		if want := listing(record, nil); s.want["列出"].out != want {
			t.Fatalf("測試預期的清單與實際不同：\n%s\n%s", want, s.want["列出"].out)
		}
	}

	unowned := strings.Contains(record, `"cuts":[{`) && !strings.Contains(record, `},{"at":`) // 只有失效的標記，沒有對應的一行，無從核對原條目
	tried, refused, same, contradicted, other, seen := 0, 0, 0, 0, map[string]int{}, map[string]bool{record: true}
	check := func(m mutant, each bool, text string) {
		kind := m.where + " " + m.how
		against := contradicts(text)
		listed := batchOnly.MatchString(kind) || each && (unused.MatchString(kind) || otherRecord.MatchString(kind) || unowned && strings.HasPrefix(kind, "[#].items[#].from 改"))
		if listed && against != "" {
			contradicted++
		}
		for _, s := range trials {
			for _, what := range doing {
				tried++
				before, got := try(s, text, what)
				want := s.want[what]
				plain := listed && against == ""
				if what == "復原" && s == &still && unused.MatchString(kind) && strings.Contains(kind, "at 改") && !strings.HasSuffix(text, stored[len(stored)-1].Sum+"\"}]\n") {
					plain = false // 原處未變時會用到位置，不同就與紀錄的驗證值矛盾
				}
				switch {
				case got.code == -1:
				case what == "列出":
					if !onlyExpired(before, got.files, text) {
						break
					}
					switch {
					case got.code != exitOK && strings.Contains(got.out, "無法讀取") && strings.Contains(got.out, "較舊版本"), got.code == exitOK && !batchOnly.MatchString(kind) && got.out == listing(text, originals):
						refused++
						continue
					case plain && got.code == exitOK && got.out == listing(text, nil):
						if other[kind]++; got.out == want.out {
							other[kind]--
							same++
						}
						continue
					}
				case got.code != exitOK && maps.Equal(got.files, before):
					refused++
					continue
				case what == "徹底刪除" && expired != "" && strings.Contains(got.out, "紀錄已損壞，無法確認"): // 清除的是另一批，損壞的一批原樣留著並說明
					left := got.files[recordName]
					delete(got.files, recordName)
					if maps.Equal(got.files, want.files) && strings.Contains(text, strings.Trim(left, "[]\n")) && !strings.Contains(left, id) {
						refused++
						continue
					}
				case plain && got.code == exitOK:
					model := expected(before, text, id, what, want)
					if !maps.Equal(tidy(got.files), model) {
						t.Errorf("與紀錄所寫的內容不同：%s", firstDifference(model, tidy(got.files)))
						break
					}
					if other[kind]++; got.out == want.out && maps.Equal(got.files, want.files) {
						other[kind]--
						same++
					}
					continue
				}
				t.Errorf("%s，%s，%s（各項的摘要重算 %v）：結束碼 %d，矛盾：%s\n%s\n紀錄 %s", s.name, what, kind, each, got.code, against, got.out, text)
			}
		}
	}
	for _, text := range []string{"null", "{}", "1", `"x"`, "true", "", "[", "[null]", "[[]]", "[1]", strings.Trim(record, "[]\n"), "[" + record + "]", record[:len(record)/2]} {
		check(mutant{"", "頂層改型別", nil}, false, text)
	}
	for _, m := range mutants(root) {
		for _, each := range []bool{false, true} {
			if m.root.sign(each); !seen[m.root.String()+"\n"] {
				seen[m.root.String()+"\n"] = true
				check(m, each, m.root.String()+"\n")
			}
		}
	}
	t.Logf("%d 次：拒絕 %d，與未變異相同 %d；屬於例外但因矛盾仍須拒絕的變異 %d 種", tried, refused, same, contradicted)
	for kind, n := range other {
		if n == 0 {
			delete(other, kind)
		}
	}
	for _, kind := range slices.Sorted(maps.Keys(other)) {
		t.Logf("摘要全部重算後是另一筆合法的紀錄：%s，%d 次", kind, other[kind])
	}
}

// onlyExpired 表示列出時最多只移除期滿的批次，其他批次與檔案都逐位元組不變。
func onlyExpired(before, after map[string]string, record string) bool {
	rest := maps.Clone(after)
	if rest[recordName] = record; !maps.Equal(rest, before) {
		return false
	}
	if after[recordName] == record {
		return true
	}
	kept := []string{}
	for _, batch := range parseNode(json.NewDecoder(strings.NewReader(record))).kids {
		if at := batch.all("at"); len(at) == 0 || !strings.HasPrefix(at[0].text, `"2025-`) || strings.Contains(after[recordName], batch.String()) {
			kept = append(kept, batch.String())
		}
	}
	return len(kept) == 0 && after[recordName] == "" || after[recordName] == "["+strings.Join(kept, ",")+"]\n"
}

// contradicts 只由紀錄本身找出不可能由正常操作產生的地方，沒有時為空字串。位置先核對範圍再相加。
func contradicts(record string) string {
	var stored []lifeStored
	if err := json.Unmarshal([]byte(record), &stored); err != nil {
		return err.Error()
	}
	outside := func(at int) bool { return at < 0 || at > maxPlace }
	for _, batch := range stored {
		if len(batch.Items) == 0 {
			return "沒有任何一項"
		}
		for i, item := range batch.Items {
			found, hand := parseSections(item.Path, item.Text)
			switch {
			case len(found) != 1 || hand != "":
				return "內容不是恰好一筆條目"
			case i == 0 && found[0].id != batch.ID:
				return "第一項不是遺忘的對象"
			case !filepath.IsLocal(item.Path) || filepath.Clean(item.Path) != item.Path || !strings.EqualFold(filepath.Ext(item.Path), ".md"):
				return "不是記憶庫內的檔案"
			case outside(item.At) || slices.ContainsFunc(item.Cuts, func(c lifeStoredCut) bool { return outside(c.At) }):
				return "位置不在合理範圍"
			case item.From == "" && item.Cuts != nil, item.From != "" && (item.At != 0 || len(item.Cuts) == 0 || len(item.Cuts) > 2):
				return "整筆與片段的欄位混用"
			case item.From == "":
				continue
			}
			mark, line := item.Cuts[len(item.Cuts)-1], textLines(found[0].body)[0]
			if mark.At < len("##\n<!-- munin {") || !storedMark.MatchString(mark.Text) || strings.Count(mark.Text, ",") != 1 || strings.Contains(mark.Text, "\n") {
				return "標記不在單行的註解中"
			}
			if len(item.Cuts) == 1 {
				if line != "" {
					return "有正文但沒有對應的片段"
				}
				continue
			}
			if text := item.Cuts[0].Text; strings.Trim(text, "\r\n") != line || strings.Count(text, "\n") != 1 {
				return "片段與內容不同"
			}
			if mark.At+len(mark.Text)+len("} -->") > item.Cuts[0].At {
				return "標記不在正文之前，或與正文重疊"
			}
			if storedMark.FindStringSubmatch(mark.Text)[1] != shortSum(item.From+"\n"+line) {
				return "標記與原條目或內容不同"
			}
		}
	}
	return ""
}

// storedChat 是匯入來源中一個對話的寫法。
var storedChat = regexp.MustCompile(`^[a-z-]+-chat:[0-9a-f]{16}$`)

// storedMark 是陣列中的一個標記，或只有一個標記的欄位，前後恰有一個逗號。JSON 允許的空白不算。
var storedMark = regexp.MustCompile(`^\s*(?:,\s*)?(?:"progress_marks"\s*:\s*\[\s*)?"([0-9a-f]{16})"\s*(?:\]\s*)?(?:,\s*)?$`)

// listing 是列出時應有的完整輸出。good 不為 nil 時，不在其中或重複的批次都已損壞。
func listing(record string, good map[string]bool) string {
	var lines string
	batches := parseNode(json.NewDecoder(strings.NewReader(record))).kids
	count, damaged := 0, 0
	for _, batch := range batches {
		text := batch.String()
		copies := 0
		for _, x := range batches {
			if x.String() == text {
				copies++
			}
		}
		var one lifeStored
		broken := good != nil && !good[text] || json.Unmarshal([]byte(text), &one) != nil
		until := one.At.Add(30 * 24 * time.Hour)
		if !broken && !now().Before(until) {
			continue // 期滿的會先移除，重複也一樣
		}
		if broken || copies > 1 {
			damaged++
			continue
		}
		count++
		found, _ := parseSections("", one.Items[0].Text)
		lines += fmt.Sprintf("  - %s（%s）：--id %s，%s 期滿\n", visible(found[0].title, false), visible(one.Items[0].Path, false), one.ID, until.Local().Format("2006-01-02 15:04"))
	}
	lines = fmt.Sprintf("可復原：%d 筆\n", count) + lines
	if damaged > 0 {
		lines += fmt.Sprintf("另有 %d 筆的復原紀錄已損壞，不能復原也不會自動移除。%s\n", damaged, memory.DamagedHelp)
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

// expected 依紀錄的原文，由操作前的家目錄 before 算出操作後整個家目錄應有的內容。
// 徹底刪除時，記憶庫的部分與未變異時相同，只有紀錄由此算出。
func expected(before map[string]string, record, id, what string, normal result) map[string]string {
	files := maps.Clone(before)
	if what == "徹底刪除" {
		files = maps.Clone(normal.files)
	}
	delete(files, recordName)
	var kept []string
	var batch lifeStored
	for _, node := range parseNode(json.NewDecoder(strings.NewReader(record))).kids {
		var one lifeStored
		_ = json.Unmarshal([]byte(node.String()), &one)
		if one.ID == id {
			batch = one
		} else if now().Before(one.At.Add(30 * 24 * time.Hour)) {
			kept = append(kept, node.String())
		}
	}
	if len(kept) > 0 {
		files[recordName] = "[" + strings.Join(kept, ",") + "]\n"
	}
	if what == "徹底刪除" {
		var imports map[string]map[string]any // 清除的對話不再匯入，以紀錄中的來源為準
		if json.Unmarshal([]byte(before[importName]), &imports) == nil {
			for _, item := range batch.Items {
				found, _ := parseSections("", item.Text)
				var sources []string
				_ = json.Unmarshal(found[0].fields["sources"], &sources)
				for _, source := range sources {
					source, _, _ = strings.Cut(source, "@") // 索引的來源另記讀到的位置
					if storedChat.MatchString(source) {
						if imports[source] == nil {
							imports[source] = map[string]any{}
						}
						imports[source]["excluded"] = true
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
		found, _ := parseSections(item.Path, item.Text)
		own, place, done := item.Text, libraryDir+filepath.ToSlash(item.Path), false
		if item.From == "" {
			if text := files[place]; shortSum(text) == item.Rest {
				files[place], done = splice(text, item.At, item.Text), true
			}
		} else {
			for _, name := range names(files) {
				sections, _ := parseSections(name, files[name])
				for _, s := range sections {
					if s.id != item.From || shortSum(s.raw) != item.Rest || !strings.HasPrefix(name, libraryDir) {
						continue
					}
					whole := s.raw
					for _, c := range slices.Backward(item.Cuts) {
						whole = splice(whole, c.At, c.Text)
					}
					files[name], done = strings.Replace(files[name], s.raw, whole, 1), true
				}
			}
			if !done && strings.TrimSpace(found[0].body) == "" {
				continue // 只有失效的標記，沒有要放回的內容
			}
			// 自成一筆的一行不能再取代整筆摘要，換行與檔案一致。
			// 重新寫入時去掉 JSON 的空白，種類與狀態去掉前後空白，不認得的種類依位置判定。
			var plain bytes.Buffer
			_ = json.Compact(&plain, []byte(found[0].comment))
			comment := regexp.MustCompile(`,"replaces":"[^"]*"`).ReplaceAllString(plain.String(), "")
			status := found[0].text("status")
			comment = strings.Replace(comment, `"status":`+quoted(status), `"status":`+quoted(strings.TrimSpace(status)), 1)
			if strings.HasPrefix(item.Path, "daily/") {
				comment = strings.Replace(comment, `"kind":`+quoted(found[0].text("kind")), `"kind":"daily"`, 1)
			}
			own = "## " + found[0].title + "\n<!-- munin " + comment + " -->\n" + strings.Join(textLines(found[0].body), "\n") + "\n"
			if strings.Contains(files[place], "\r\n") {
				own = strings.ReplaceAll(own, "\n", "\r\n")
			}
		}
		if item.From != "" && done { // 放在原條目所在的檔案
			continue
		}
		if !done { // 原處已變，以一行空行隔開加在檔案結尾
			text, newline := files[place], "\n"
			if strings.Contains(text, "\r\n") {
				newline = "\r\n"
			}
			for text != "" && !strings.HasSuffix(strings.ReplaceAll(text, "\r\n", "\n"), "\n\n") {
				text += newline
			}
			files[place] = text + own
		}
		for dir := path.Dir(place); dir != "."; dir = path.Dir(dir) {
			files[dir+"/"] = ""
		}
	}

	var imports map[string]map[string]any // 解除因這次遺忘而設定的排除
	if json.Unmarshal([]byte(files[importName]), &imports) == nil {
		for _, source := range batch.Excluded {
			if delete(imports[source], "excluded"); len(imports[source]) == 0 {
				delete(imports, source)
			}
		}
		files[importName] = quoted(imports)
	}
	return tidy(files)
}
