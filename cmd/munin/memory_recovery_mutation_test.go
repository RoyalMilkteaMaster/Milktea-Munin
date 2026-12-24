package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
)

// 復原紀錄的變異測試。由正常操作產生的紀錄出發，對每一個欄位與陣列元素各施加一種變異並重算摘要，
// 在原處未變與已變時各執行復原、列出與徹底刪除。結果只能與未變異時完全相同，或拒絕且所有檔案逐位元組不變。
// 缺少、改名、重複或型別不同一律拒絕，即使那一處這次用不到、結果剛好相同。
//
// 摘要有兩種重算方式：
//   - 只重算整次的 sum，沒有例外。
//   - 各項的 sum 也重算，這時只有結構檢查能發現。改寫後沒有任何矛盾的紀錄（otherRecord）無法與真的紀錄區分，
//     只要求依紀錄所寫的內容放回。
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
				for _, name := range []string{strings.ToUpper(kid.name), strings.ToUpper(kid.name[:1]) + kid.name[1:], strings.Replace(kid.name, "s", "ſ", 1), kid.name + "x"} {
					if name != kid.name {
						change("改名", func(p *jnode, i int) { p.kids[i].name = name })
						insert("以另一個名稱複製", name)
					}
				}
			}
			insert("複製", kid.name)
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
				for _, n := range []int{number + 1, number - 1, number + 10, -number - 1, 0, 1 << 20} {
					if n < 0 {
						replace("改為負數", fmt.Sprint(n))
					} else if n != number {
						replace("改數字", fmt.Sprint(n))
					}
				}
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

const recordName = ".munin/forgotten.json"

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
	batchOnly = regexp.MustCompile(`^\[#\] (刪除|複製|對調順序)$`)                                           // 整批都在或不在，各批本身沒有改變
	unused    = regexp.MustCompile(`^\[#\]\.(items\[#\]\..*at 改(數字|型別)|(excluded|beside)\[#\] 複製)$`) // 原處已變時用不到的位置，以及重複列出的識別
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

	unowned := strings.Contains(record, `"cuts":[{`) && !strings.Contains(record, `},{"at":`) // 只有失效的標記，沒有對應的一行，無從核對原條目
	tried, refused, same, other, seen := 0, 0, 0, map[string]int{}, map[string]bool{record: true}
	check := func(m mutant, each bool, text string) {
		for _, s := range trials {
			for _, what := range doing {
				tried++
				before, got := try(s, text, what)
				want := s.want[what]
				kind := m.where + " " + m.how
				plain := batchOnly.MatchString(kind) || each && (unused.MatchString(kind) || otherRecord.MatchString(kind) || unowned && strings.HasPrefix(kind, "[#].items[#].from 改"))
				switch {
				case got.code == -1:
				case what == "列出":
					if !onlyExpired(before, got.files, text) {
						break
					}
					switch {
					case got.code != exitOK, strings.Contains(got.out, "已損壞"):
						refused++
						continue
					case plain && (kind == "[#] 刪除" || got.code == want.code && got.out == want.out):
						same++
						continue
					case plain:
						other[kind]++
						continue
					}
				case got.code == want.code && got.out == want.out && maps.Equal(got.files, want.files):
					if plain {
						same++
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
				case plain:
					if what != "復原" || asWritten(t, got, text) {
						other[kind]++
						continue
					}
				}
				t.Errorf("%s，%s，%s（各項的摘要重算 %v）：結束碼 %d\n%s\n紀錄 %s", s.name, what, kind, each, got.code, got.out, text)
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
	t.Logf("%d 次：拒絕 %d，與未變異相同 %d", tried, refused, same)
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

// asWritten 表示復原的結果與紀錄所寫的一致：每一筆整筆的內容都完整出現，移出的一行也在。
func asWritten(t *testing.T, got result, record string) bool {
	t.Helper()
	var stored []lifeStored
	if json.Unmarshal([]byte(record), &stored) != nil || got.code != exitOK {
		return false
	}
	for _, item := range stored[len(stored)-1].Items {
		text := got.files["agents-memory/"+filepath.ToSlash(item.Path)]
		if item.From != "" {
			found, _ := parseSections(item.Path, item.Text)
			item.Text = textLines(found[0].body)[0]
		}
		if !strings.Contains(strings.ReplaceAll(text, "\r\n", "\n"), strings.TrimRight(strings.ReplaceAll(item.Text, "\r\n", "\n"), "\n")) {
			return false
		}
	}
	return true
}
