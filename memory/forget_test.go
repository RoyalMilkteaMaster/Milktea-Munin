package memory

import (
	"encoding/json"
	"math/rand/v2"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 遺忘以前確認紀錄能重建出原本的檔案。命令正常執行時一定相符，因此直接檢查移出後的檔案不符時會拒絕。
func TestForgetRefusesWhatItCannotRebuild(t *testing.T) {
	const text = "手寫\n\n## 甲\n<!-- munin {\"id\":\"m-1\",\"kind\":\"preference\",\"scope\":[\"global\"],\"sources\":[],\"status\":\"active\"} -->\n正文\n\n## 乙\n後面的內容\n"
	for name, c := range map[string]struct {
		change func(f *forgotten, e *fileEdit)
		ok     bool
	}{
		"相符":         {func(*forgotten, *fileEdit) {}, true},
		"移出後的檔案不同":   {func(_ *forgotten, e *fileEdit) { e.after = ParseDocument([]byte("手寫\n")) }, false},
		"位置不同":       {func(f *forgotten, _ *fileEdit) { f.Items[0].At-- }, false},
		"內容少一個換行":    {func(f *forgotten, _ *fileEdit) { f.Items[0].Text = f.Items[0].Text[:len(f.Items[0].Text)-1] }, false},
		"紀錄讀取時會視為損壞": {func(f *forgotten, _ *fileEdit) { f.ID = "m-2" }, false},
	} {
		doc := ParseDocument([]byte(text))
		item, err := takeOut(StoredEntry{doc.Entries()[0], "a.md"}, doc)
		if err != nil {
			t.Fatal(err)
		}
		root := t.TempDir()
		f, edit := forgotten{ID: "m-1", At: time.Unix(0, 0).UTC(), Items: []setAside{item}}, &fileEdit{real: realPath(filepath.Join(root, "a.md")), before: []byte(text), after: doc}
		c.change(&f, edit)
		if ok := f.check(root, []*fileEdit{edit}); ok != c.ok {
			t.Errorf("%s：應通過 %v，實際 %v", name, c.ok, ok)
		}
	}
}

// 手寫的空白、欄位順序、跳脫、換行與標題寫法都不影響：能移出的一筆，保存的紀錄讀取時都不會視為損壞，也放得回原處。
func TestEveryRemovedEntryIsReadable(t *testing.T) {
	munins, users, root := 0, 0, t.TempDir()
	for seed := range 2000 {
		r := rand.New(rand.NewPCG(uint64(seed), 9))
		pick := func(options ...string) string { return options[r.IntN(len(options))] }
		changed := func(options ...string) string { // 一半的種子不含使用者的改動
			if seed%2 == 0 {
				return options[0]
			}
			return pick(options...)
		}
		space := func() string { return pick("", "", "", " ", "\t", "\r", "  \t ") }
		newline := pick("\n", "\n", "\r\n")
		e := Entry{ID: pick("m-0123456789abcdef", "手寫的識別"), Kind: "daily", Status: "active", Title: "甲 <b>", Body: "- 已完成 <A&B>", Scope: []string{"project:<&>"}}
		e.Sources = e.Scope
		text := func(v any) string { data, _ := json.Marshal(v); return string(data) }
		fields := []string{`"id":` + text(e.ID), pick(`"kind":"daily"`, `"KIND":"Daily"`), pick(`"status":"active"`, `"status":"\u0061ctive"`), pick(`"scope":["project:<&>"]`, `"scope":["project:\u003c&>"]`), `"sources":["project:<&>"]`, `"progress_sum":"` + changed(e.sum(), "0123456789abcdef") + `"`}
		for _, more := range []string{`"replaces":"m-1"`, `"":0`, `"note":{"a":["} -"]}`, `"level":"red"`, `"ID":"m-0123456789abcdef"`} {
			if seed%2 > 0 && r.IntN(8) == 0 {
				fields = append(fields, more)
			}
		}
		r.Shuffle(len(fields), func(i, j int) { fields[i], fields[j] = fields[j], fields[i] })
		for i, field := range fields {
			fields[i] = space() + field + space()
		}
		before, after := pick("", "手寫"+newline, "手寫"+newline+newline), pick("", "## 後面"+newline+"內容")
		raw := changed("## ", "##\t", "##  ") + e.Title + changed("", " ", "　") + newline + pick("", newline) + "<!-- munin {" + strings.Join(fields, ",") + "} -->" + newline + e.Body + changed("", "  ", newline+"- 其他") + newline + pick("", newline)

		doc := ParseDocument([]byte(before + raw + after))
		name := pick("daily/2026-01-05.md", "private/daily/2026-01-05.md", "archive/daily/2026-01-05.md")
		x := StoredEntry{judge(markdown{name: name, real: name}, doc.Entries()[0]), filepath.FromSlash(name)}
		if _, err := x.markdown(); err != nil { // 遺忘以前就拒絕
			continue
		}
		item, err := takeOut(x, doc)
		if err != nil {
			t.Fatalf("種子 %d：%v", seed, err)
		}
		f := forgotten{ID: x.ID, At: time.Unix(0, 0).UTC(), Items: []setAside{item}}
		if !f.check(root, []*fileEdit{{real: realPath(filepath.Join(root, name)), before: []byte(before + raw + after), after: doc}}) {
			t.Fatalf("種子 %d 不應拒絕\n%q", seed, before+raw+after)
		}
		if x.automatic() {
			munins++
		} else {
			users++
		}
	}
	if munins < 500 || users < 500 {
		t.Errorf("樣本不足：屬於 Munin %d 筆，屬於使用者 %d 筆", munins, users)
	}
}

// scopeWraps 是一段文字在紀錄中可能的位置：獨立的字串、註解的欄位，以及再包上幾層 JSON 字串。
func scopeWraps(text string) map[string]string {
	quote := func(s string) string { data, _ := json.Marshal(s); return string(data) }
	comment := func(value string) string { return "## 甲\n<!-- munin {\"id\":\"m-1\",\"scope\":[" + value }
	wraps := map[string]string{"獨立的字串": quote(text), "註解": quote(comment(quote(text)) + "]} -->\n正文")}
	for _, name := range []string{"獨立的字串", "註解"} {
		wraps[name+"，多一層"] = quote(`{"items":[{"text":` + wraps[name] + `}]}`)
		wraps[name+"，多兩層"] = quote(`[` + wraps[name+"，多一層"] + `]`)
	}
	return wraps
}

// allowed 是把 limit 隔離以後，對含有 record 的紀錄的權限。
func allowed(limit, record string) Level {
	a := Access{settings: AccessSettings{Limits: map[string]Level{limit: Isolated}}}
	return a.scopeLevel(scopesIn(json.RawMessage(record)))
}

const (
	oneProject    = "p-0123456789abcdef"
	secondProject = "p-fedcba9876543210"
)

// splitTag 認得的範圍，scopesIn 一定認得。看得出類型而看不出完整的識別時，同一類的任何限制都適用。
func TestScopesInCoversTheSharedRules(t *testing.T) {
	if id := NewID("p-"); !projectForm(id) || !projectForm(oneProject) {
		t.Fatal("專案識別的格式已改變", id)
	}
	tags := []string{"project:" + oneProject, "account:claude/work", "ai:codex", "environment:windows"}
	covers := func(t *testing.T, tag string) {
		t.Helper()
		kind, id := splitTag(tag)
		if !strings.Contains(" account ai environment project ", " "+kind+" ") {
			return
		}
		limits := []string{kind + ":" + id}
		if rest, ok := strings.CutPrefix(id, oneProject); kind == "project" && ok && strings.Trim(rest, ":/, \u200b\ufeff") == "" {
			limits = append(limits, "project:"+oneProject) // 完整的識別後面只有標點或空白
		} else if id == "" || kind == "project" && !projectForm(id) {
			limits = append(limits, kind+":別的對象")
		}
		for name, record := range scopeWraps(tag) {
			for _, limit := range limits {
				if limit != kind+":" && allowed(limit, record) != Isolated {
					t.Errorf("%s：%q 應受 %s 的限制\n%s", name, tag, limit, record)
				}
			}
		}
	}

	t.Run("既有的寫法", func(t *testing.T) {
		for _, tag := range append([]string{"Project: P-A", "PROJECT:p-a", "project:p-b", "account:claude/personal", "account:codex/work", " AI : Codex ", "project", "project:", "account:none", "environment:my pc", "aİ:codex"}, tags...) {
			covers(t, tag)
		}
	})

	t.Run("隨機的變形", func(t *testing.T) {
		inserts := []string{" ", "　", "\u00a0", "\u2003", "\u0085", "\t", "\n", "\r\n", "\u200b", "\ufeff", "\u2028", ":", "/", "-", ",", "甲"}
		known := 0
		for seed := range 4000 {
			r := rand.New(rand.NewPCG(uint64(seed), 16))
			tag := []rune(tags[r.IntN(len(tags))])
			for range r.IntN(4) {
				at := r.IntN(len(tag) + 1)
				if colon := strings.IndexRune(string(tag), ':'); r.IntN(2) == 0 && colon >= 0 { // 一半在冒號兩側
					at = min(colon+r.IntN(2), len(tag))
				}
				tag = append(tag[:at:at], append([]rune(inserts[r.IntN(len(inserts))]), tag[at:]...)...)
			}
			for i, c := range tag {
				if r.IntN(3) == 0 {
					tag[i] = []rune(strings.ToUpper(string(c)))[0]
				}
			}
			if kind, _ := splitTag(string(tag)); kind == "project" || kind == "account" || kind == "ai" || kind == "environment" {
				known++
			}
			covers(t, string(tag))
		}
		if known < 1500 {
			t.Errorf("splitTag 認得的樣本不足：%d", known)
		}
	})

	t.Run("截斷在每一個位置", func(t *testing.T) {
		for _, tag := range append(tags, "project-overviews/"+oneProject+".md", `private\project-overviews\`+oneProject+".md") {
			kind, _, found := strings.Cut(tag, ":")
			start := len(kind)
			if !found {
				kind, start = "project", strings.Index(tag, "overviews")+len("overviews")
			}
			for name, record := range scopeWraps(tag) {
				var text string
				if err := json.Unmarshal([]byte(record), &text); err != nil {
					t.Fatal(err)
				}
				first := strings.Index(text, tag[:start])
				if first < 0 { // 反斜線在內層有跳脫
					first = strings.Index(text, "project-overviews") - (start - len("project-overviews"))
				}
				for end := first + start; end < len(text); end++ {
					cut, _ := json.Marshal(text[:end])
					again, _ := json.Marshal(`{"text":` + string(cut) + `}`)
					for _, record := range []string{string(cut), string(again)} {
						if strings.Contains(text[:end], oneProject) { // 專案的識別已完整
							if allowed("project:"+oneProject, record) != Isolated {
								t.Errorf("%s：應認得完整的識別：%s", name, record)
							}
						} else if whole := kind != "project" && strings.Contains(text[:end], tag+`"`) || kind != "project" && strings.Contains(text[:end], tag+`\`); !whole && allowed(kind+":別的對象", record) != Isolated {
							t.Errorf("%s：截斷後應受這一類的限制：%s", name, record)
						}
					}
				}
			}
		}
	})

	t.Run("沒有引號或停在跳脫中間", func(t *testing.T) {
		for _, kind := range []string{"project", "account", "ai", "environment"} {
			for _, text := range []string{
				"scope: [" + kind, "scope: [" + kind + " \n", "\"" + kind + "\nKEEP", `["` + kind + `\`, `["` + kind + `\u`, `["` + kind + `\u003`,
				`[\"` + kind + `\\u00"}`, `KEEP\b` + kind + ":p-0123", `KEEP\f` + kind + ":", kind + "：",
			} {
				record, _ := json.Marshal(text)
				if allowed(kind+":別的對象", string(record)) != Isolated {
					t.Errorf("應受這一類的限制：%s", record)
				}
			}
		}
	})

	t.Run("識別完整時不受別的對象影響", func(t *testing.T) { // 否則任何一個限制都會擋住所有紀錄
		for _, tag := range tags {
			kind, _ := splitTag(tag)
			for name, record := range scopeWraps(tag) {
				if kind != "project" && strings.HasPrefix(name, "獨立") { // 沒有引號界定，看不出是否截斷
					continue
				}
				if allowed(kind+":別的對象", record) != ReadWrite {
					t.Errorf("%s：%s 不應受別的對象影響：%s", name, tag, record)
				}
			}
		}
		for _, text := range []string{"使用 AI 工具更新 project 的環境", "https://claude.ai 與 my-project 的說明", "project-update 更新進度", ""} {
			for _, record := range scopeWraps(text + "。") {
				for _, kind := range []string{"project", "ai", "account", "environment"} {
					if allowed(kind+":別的對象", record) != ReadWrite {
						t.Errorf("一般文字不應視為範圍：%s", record)
					}
				}
			}
		}
	})

	// 複驗時使用的 28 種寫法。full 是應認得的專案，其他須套用專案這一類的限制，none 是無法辨識的編碼。
	tag, path := "project:"+oneProject, "project-overviews/"+oneProject+".md"
	quote := func(s string) string { data, _ := json.Marshal(s); return string(data) }
	for name, c := range map[string]struct{ record, want string }{
		"路徑": {quote(path), "full"}, "Windows 路徑": {quote(`private\` + strings.ReplaceAll(path, "/", `\`)), "full"},
		"上層路徑": {quote("private/../" + path), "full"}, "大寫路徑": {quote(strings.ToUpper(path)), "full"},
		"大小寫混用": {quote("PrOjEcT:" + strings.ToUpper(oneProject)), "full"}, "空白": {quote("Project : " + oneProject), "full"},
		"引號": {quote(quote(tag)), "full"}, "重複的欄位": {`{"scope":[],"scope":["` + tag + `"]}`, "full"},
		"兩個專案": {`["project:` + secondProject + `","` + tag + `"]`, "full"}, "多層引號": {quote(quote(quote(tag))), "full"},
		"路徑與範圍": {`["` + path + `","project:` + secondProject + `"]`, "full"}, "冒號後換行": {quote("project:\n" + oneProject), "full"},
		"識別中間換行": {quote(`"` + tag[:15] + "\n" + tag[15:] + `"`), "kind"}, "識別中間空白": {quote(`"` + tag[:15] + " " + tag[15:] + `"`), "kind"},
		"全形的類型": {quote("ｐｒｏｊｅｃｔ：別的對象"), "none"}, "全形空白": {quote("project　:　" + oneProject), "full"},
		"Base64": {quote("cHJvamVjdDpwLTAxMjM0NTY3ODlhYmNkZWY="), "none"}, "空字串": {quote("  "), "none"},
		"百分比編碼": {quote("project%3Ap-012345"), "none"}, "二進位": {string([]byte{0, 255, 23}), "none"},
		"截斷的路徑": {quote("project-overviews/p-0123"), "kind"}, "只剩目錄": {quote("project-overviews/"), "kind"},
		"引號內截斷": {quote(`"project:p-0123`), "kind"}, "字串截斷": {quote("project:p-0123"), "kind"},
		"跳脫的冒號": {quote(`project\u003a` + oneProject), "full"}, "同一段的兩個專案": {quote("project:" + secondProject + ", " + tag), "full"},
		"正文提到": {quote("mention " + tag + " in prose"), "full"}, "後接檔案位置": {quote(tag + "/docs/README.md"), "full"},
	} {
		t.Run("複驗的寫法／"+name, func(t *testing.T) {
			full, kind := allowed("project:"+oneProject, c.record) == Isolated, allowed("project:別的對象", c.record) == Isolated
			if full != (c.want != "none") || c.want == "kind" && !kind || c.want == "none" && kind {
				t.Errorf("應為 %s，完整的識別 %v，這一類 %v：%s", c.want, full, kind, c.record)
			}
		})
	}
}

// projectForm 是 NewID 產生的專案識別。
func projectForm(id string) bool {
	return strings.HasPrefix(id, "p-") && len(id) == 18 && strings.Trim(id[2:], "0123456789abcdef") == ""
}
