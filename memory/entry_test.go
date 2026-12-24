package memory_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"milktea-munin/memory"
)

const handEdited = "# 我的筆記\r\n手寫前言\r\n\r\n" +
	"## 手寫段落\r\n沒有註解，不得變更。\r\n\r\n" +
	"## 回覆語言\r\n<!-- munin {\"id\":\"m-5f0c2a9e71b34d68\",\"kind\":\"preference\",\"scope\":[\"global\"],\"sources\":[\"user:2026-01-05\"],\"status\":\"active\",\"future\":{\"a\":\"<b>\"}} -->\r\n使用繁體中文回覆。\r\n\r\n" +
	"## 範例\r\n<!-- munin {\"id\":\"m-91d7e3b05ac2486f\",\"kind\":\"rule\",\"scope\":[\"global\"],\"sources\":[],\"status\":\"active\"} -->\r\n```sh\r\n## 程式碼中的註解\r\n```\r\n結尾"

func newLibrary(t *testing.T) (runtimeRoot, library string) {
	t.Helper()
	home := t.TempDir()
	for _, name := range []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR"} {
		t.Setenv(name, "")
	}
	runtimeRoot = filepath.Join(home, ".munin")
	report, err := memory.Init(memory.InitOptions{Home: home, RuntimeRoot: runtimeRoot})
	if err != nil {
		t.Fatal(err)
	}
	return runtimeRoot, report.DataRoot
}

func TestEntriesKeepHandwrittenContentAndUnknownFields(t *testing.T) {
	runtimeRoot, library := newLibrary(t)
	path := filepath.Join(library, "notes.md")
	if err := os.WriteFile(path, []byte(handEdited), 0o640); err != nil {
		t.Fatal(err)
	}
	doc := memory.ParseDocument([]byte(handEdited))
	if string(doc.Bytes()) != handEdited {
		t.Fatal("未修改的文件應逐位元組相同")
	}
	entries := doc.Entries()
	if len(entries) != 2 {
		t.Fatalf("應有兩筆條目，實際 %d", len(entries))
	}
	if want := "```sh\n## 程式碼中的註解\n```\n結尾"; entries[1].Body != want {
		t.Errorf("程式碼區塊內的 ## 不是新條目：%q", entries[1].Body)
	}

	seen := entries[0].Version()
	entries[0].Body = "使用英文回覆。"
	if err := memory.SaveEntry(runtimeRoot, path, seen, entries[0]); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	got := string(data)
	before, rest, _ := strings.Cut(handEdited, "## 回覆語言")
	_, after, _ := strings.Cut(rest, "使用繁體中文回覆。")
	if !strings.HasPrefix(got, before) || !strings.HasSuffix(got, "使用英文回覆。"+after) {
		t.Errorf("其他內容或換行被改動：\n%q", got)
	}
	reread := memory.ParseDocument(data).Entries()[0]
	if reread.ID != "m-5f0c2a9e71b34d68" || !strings.Contains(got, `"future":{"a":"\u003cb\u003e"}`) {
		t.Errorf("識別或不認得的欄位未保留：\n%s", got)
	}

	// 以舊版本再寫一次，不得覆蓋。
	if err := memory.SaveEntry(runtimeRoot, path, seen, entries[0]); !errors.Is(err, memory.ErrVersionChanged) {
		t.Errorf("舊版本寫入應被拒絕，實際 %v", err)
	}
	if now, _ := os.ReadFile(path); string(now) != got {
		t.Error("被拒絕的寫入改變了檔案")
	}
}

// 版本依 docs/memory-format.md：LF、去除結尾空白後的 SHA-256。預期值由 sha256sum 獨立算出。
func TestVersionIgnoresNewlineStyleButNotManualEdits(t *testing.T) {
	const text = "## 標題\n<!-- munin {\"id\":\"m-0000000000000001\",\"kind\":\"rule\",\"scope\":[\"global\"],\"sources\":[],\"status\":\"active\"} -->\n正文"
	version := func(s string) string { return memory.ParseDocument([]byte(s)).Entries()[0].Version() }
	const want = "0434f0898ef1f17a9dd0fb343676887a24afcecbe22d380c53b88ae2ff694bb8"
	for _, same := range []string{text, text + "\n\n", strings.ReplaceAll(text, "\n", "\r\n"), text + "\n\n## 下一段\n"} {
		if got := version(same); got != want {
			t.Errorf("版本 %s，預期 %s：%q", got, want, same)
		}
	}
	if version(text+"改") == want || version("## 新"+text[len("## "):]) == want {
		t.Error("手動修改後版本應改變")
	}
}

func TestSaveEntryRejectsContentThatWouldSwallowNeighbours(t *testing.T) {
	runtimeRoot, library := newLibrary(t)
	path := filepath.Join(library, "notes", "a.md")
	entry := memory.Entry{Title: "合成", ID: "m-0000000000000001", Kind: "rule", Scope: []string{"global"}, Status: "active"}
	for _, body := range []string{"一\n## 二", "```\n未關閉", "一\n<!-- munin {\"id\":\"m-0000000000000002\"} -->\n二"} {
		entry.Body = body
		if err := memory.SaveEntry(runtimeRoot, path, "", entry); err == nil {
			t.Errorf("應拒絕 %q", body)
		}
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("被拒絕時不應建立檔案")
	}
	entry.Body = "含 --> 的正文\n### 小標題"
	entry.Reason = "含 --> 的原因"
	if err := memory.SaveEntry(runtimeRoot, path, "", entry); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	got := memory.ParseDocument(data).Entries()
	if len(got) != 1 || got[0].Reason != entry.Reason || got[0].Body != entry.Body {
		t.Errorf("存取後不一致：%+v", got)
	}
}

func TestNewEntryIsAppendedAfterUnterminatedText(t *testing.T) {
	runtimeRoot, library := newLibrary(t)
	path := filepath.Join(library, "a.md")
	const existing = "\ufeff## 手寫\r\n沒有結尾換行"
	if err := os.WriteFile(path, []byte(existing), 0o600); err != nil {
		t.Fatal(err)
	}
	entry := memory.Entry{Title: "新增", ID: "m-0000000000000001", Kind: "rule", Scope: []string{"global"}, Status: "active", Body: "正文"}
	if err := memory.SaveEntry(runtimeRoot, path, "", entry); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	if !strings.HasPrefix(string(data), existing+"\r\n\r\n## 新增\r\n") || !strings.HasSuffix(string(data), "\r\n正文\r\n") {
		t.Errorf("新增位置或換行錯誤：%q", data)
	}
	if err := memory.SaveEntry(runtimeRoot, path, "", entry); !errors.Is(err, memory.ErrVersionChanged) {
		t.Errorf("同一識別重複新增應被拒絕，實際 %v", err)
	}
}

// 三種寫法各自足以認出條目註解。其中一種寫壞時，由另外兩種擋下，因此分開測試。
func TestEntryCommentIsRecognizedByEachPart(t *testing.T) {
	broken := func(text string) bool { return memory.ParseDocument([]byte("前言\n" + text + "\n")).Broken() }
	for _, text := range []string{
		"<!-- munin {}", "<!--munin{", "<!-\tMunin\u3000:\n{", "＜！－－　ＭＵＮＩＮ｛", "<!-- mu\u200bnin\u00a0{", "<!--\u3164munin\u115f{", "<!-- mun\u034fin {", `<!-- munin "id":"x"`,
		`"scope":["project:p-0123456789abcdef"]`, `'範圍' : ['global', ' Project ： p-0123456789ABCDEF']`, `{"a":"\u0070roject\u003ap-0123456789abcdef"}`, // 專案的正式識別
		`以 project:p-0123456789abcdef 表示`, "project:\n\n\np-01234567\n\n89abcdef", `"project": "p-0123456789abcdef"`, `{\"scope\":[\"\\u0070roject:p-0123456789abcdef\"]}`, "project:p–0123456789abcdef", // 不需要結構
		"project:p-0123456789abcdef0", "project:p-0123456789abcdef-example", // 高度相似的字串同樣停供
		"\"id\":\"m-0123456789abcdef\",\n\n\n\"status\"\n\n:\"a\"", "\"id\":\"x\",\"kind\":\"rule\"\n\n\"status\":\"a\",\"scope\":[\"ai:x\"]", // 不看怎麼分段
		`{id:m-0123456789abcdef,scop:[account:x]}`,
		`"id":"m-0123456789abcdef","scop":["account:x"],"kind":"x"`, `“id”：“m-0123456789abcdef”，“status”：“active”`, // 條目的正式識別與另一個欄位
		`"id":"x","kind":"Rule","status":"a","scop":["ai:x"]`, `munin {"id":"x","kind":"lesson","sources":[]}`, // 種類與三個欄位，另有範圍或 munin
	} {
		if !broken(text) {
			t.Errorf("沒有認出 %q", text)
		}
	}
	for _, text := range []string{
		"<!-- munin 請勿刪除 -->", "<!-- munin:begin -->", "<!-- munin:end --> {}", "munin {", `munin "說明"：`, `"scope":["global"]`, `"scope" 以 project:x 表示`,
		`munin {"id":`, `munin "Sources" :`, `"scope":["project:x"]`, `"scop":["domain:x"]`, `"id":"m-0123456789abcdef"`,
		"project:p-0123456789abcde", "munin memory-read --project p-0123456789abcdef", "見 project-overviews/p-0123456789abcdef.md", "條目 m-0123456789abcdef 的 domain 說明",
		`&lt;!-- munin {&quot;id&quot;:`, "[munin](https://example.invalid/{id})",
	} {
		if broken(text) {
			t.Errorf("誤認 %q", text)
		}
	}
}

// 位置正確的註解寫了範圍但沒有生效時，不能當成全域的條目。
func TestScopeThatDoesNotTakeEffectIsDamage(t *testing.T) {
	broken := func(scope string) bool {
		return memory.ParseDocument([]byte("## 標題\n<!-- munin {\"id\":\"m-1\",\"kind\":\"rule\"," + scope + `"status":"active"} -->` + "\n正文\n")).Broken()
	}
	for _, scope := range []string{
		`"scope":["account:x"],"scope":["global"],`, `"scope":["account:x"],"Scope":["global"],`, `"\u0073cope":["account:x"],"scope":[],`,
		`"scop":["account:x"],`, `"scop":[" account:x"],`, `"scop":["\u0061ccount\u003ax"],`, `"scop":"account:x",`,
		`"scop":["acc\u0000ount:x"],`, `"scop":["account\u001b:x"],`, `"scop":["proj\bect:p-0123456789abcdef"],`, `"scop":["project:p-0123\f4567\r89ab\tcd\nef"],`, // 夾了控制字元
		`"scop":["acc\nount:x"],`, `"scop":["acc\u000aount:x"],`, `"scop":["envir\tonment:x"],`, `"scop":["a\ri:x"],`, `"scop":"dom\fain\b:x",`, `"scop":["acc\/ount:x"],`, `"scop":["environme\nt:x"],`, // 短跳脫
		`"scop":["account:x"],"scop":[],`, `"scop":["project:p-0123456789abcdef"],"scop":[],`, `"scop":[],"scop":["account:x"],"scop":[],"scope":[],`, // 每一次出現都要看
		`"scop":["project:p-0123456789abcdef"],"scope":["global"],`, `"sources":["project:p-0123456789abcdef"],`, // 沒有生效的專案識別
	} {
		if !broken(scope) {
			t.Errorf("當成有效條目：%s", scope)
		}
	}
	for _, scope := range []string{`"scope":["global"],"note":"account:x",`, `"scope":["account:x"],"link":"\/scope",`, `"note":"說明",`,
		`"scope":["global"],"sources":["project:p-0123456789abcdef/a.md"],`, `"scope":["project:p-0123456789abcdef"],"note":"project:p-0123456789abcdef",`,
		`"scope":["project:p-0123456789abcdef"],"note":"project:p-0123.4567.89ab.cdef",`} {
		if broken(scope) {
			t.Errorf("誤認為損壞：%s", scope)
		}
	}
}

// JSON 的短跳脫與等價的 \uXXXX 夾在任何名稱中，結果都相同：控制字元與標點略過，反斜線後的字母也可能屬於名稱。
func TestShortEscapesReadTheSameAsUnicodeEscapes(t *testing.T) {
	pairs := [][2]string{{`\b`, `\u0008`}, {`\f`, `\u000c`}, {`\n`, `\u000a`}, {`\r`, `\u000d`}, {`\t`, `\u0009`}, {`\/`, `\u002f`}, {`\\`, `\u005c`}, {`\"`, `\u0022`}}
	broken := func(text string) bool { return memory.ParseDocument([]byte(text)).Broken() }
	// 範圍名稱的每一個字元之間與冒號前後。外層分別只能靠自訂欄位、條目識別、三個欄位認出。
	for _, scope := range []string{"account:codex/x", "environment:x", "ai:x", "domain:x", "project:p-0123456789abcdef"} {
		for name, outer := range map[string]string{
			"有效的註解": "## 標題\n<!-- munin {\"id\":\"m-1\",\"kind\":\"rule\",\"scop\":[\"%s\"],\"status\":\"active\"} -->\n正文\n",
			"條目識別":  "{\"id\":\"m-0123456789abcdef\",\"scop\":[\"%s\"]}\n",
			"三個欄位":  "{\"id\":\"x\",\"kind\":\"rule\",\"status\":\"active\",\"scop\":[\"%s\"]}\n",
		} {
			for at := 0; at <= strings.Index(scope, ":")+1; at++ {
				for _, pair := range pairs {
					for _, c := range pair {
						if text := scope[:at] + c + scope[at:]; !broken(fmt.Sprintf(outer, text)) {
							t.Errorf("%s沒有認出 %s", name, text)
						}
					}
				}
				if strings.ContainsRune("bfnrt", rune(scope[at])) { // 反斜線接著名稱自己的字母，前面另有控制字元時各自解讀
					for _, text := range []string{scope[:at] + `\` + scope[at:], scope[:1] + `\n` + scope[1:at] + `\` + scope[at:]} {
						if at > 0 && !broken(fmt.Sprintf(outer, text)) {
							t.Errorf("%s沒有認出 %s", name, text)
						}
					}
				}
			}
		}
	}
	// 欄位、種類與 munin 只略過控制字元與反斜線。
	for _, c := range []struct{ word, text string }{
		{"id", `{"@":"x","kind":"rule","status":"a","x":["ai:x"]}`}, {"kind", `{"id":"x","@":"rule","status":"a","x":["ai:x"]}`},
		{"scope", `{"id":"m-0123456789abcdef","@":[]}`}, {"sources", `{"id":"m-0123456789abcdef","@":[]}`}, {"status", `{"id":"m-0123456789abcdef","@":"a"}`},
		{"preference", `{"id":"x","kind":"@","status":"a","x":["ai:x"]}`}, {"lesson", `{"id":"x","kind":"@","status":"a","x":["ai:x"]}`},
		{"munin", `<!-- @ {"x":1}`}, {"munin", `@ {"id":"x","kind":"rule","status":"a"}`}, {"scope", `<!-- munin "@":[]`},
	} {
		for at := 1; at < len(c.word); at++ {
			for _, pair := range pairs {
				if pair[0] == `\/` || pair[0] == `\"` {
					continue
				}
				for _, escape := range pair {
					if text := strings.Replace(c.text, "@", c.word[:at]+escape+c.word[at:], 1); !broken("前言\n" + text + "\n") {
						t.Errorf("沒有認出 %s", text)
					}
				}
			}
			if text := strings.Replace(c.text, "@", c.word[:at]+`\`+c.word[at:], 1); !broken("前言\n" + text + "\n") {
				t.Errorf("沒有認出 %s", text)
			}
		}
	}
	// 冒號與逗號隔開不同的字串，不能合成一個名稱。
	for _, text := range []string{`{"id":1,"kind":"rule","status":"on","a":{"i":1}}`, `{"id":1,"kind":"rule","status":"on","grade":"a","i":3}`, `{"id":1,"kind":"daily","status":"on","log":"第一行\n第二行\taccount 說明"}`} {
		if broken("## 說明\n" + text + "\n") {
			t.Errorf("誤認 %s", text)
		}
	}
}

// 條目的內容可以提到自己的專案，提到其他專案時無法分辨是說明還是另一筆壞掉的條目。
func TestEntriesMayMentionOnlyTheirOwnProject(t *testing.T) {
	runtimeRoot, library := newLibrary(t)
	const own, other = "project:p-0123456789abcdef", "project:p-fedcba9876543210"
	for i, c := range []struct {
		scope, body string
		ok          bool
	}{{own, "見 " + own + "/docs/a.md", true}, {own, "見 " + other, false}, {"global", "見 " + own, false}, {"global", "見 project:<識別>", true}} {
		path := filepath.Join(library, fmt.Sprintf("%d.md", i))
		err := memory.SaveEntry(runtimeRoot, path, "", memory.Entry{Title: "標題", ID: "m-0000000000000001", Kind: "decision", Scope: []string{c.scope}, Status: "active", Body: c.body})
		if (err == nil) != c.ok || err != nil && !strings.Contains(err.Error(), "專案識別") {
			t.Errorf("%s 的條目寫入 %q：%v", c.scope, c.body, err)
		}
	}
}

// 欄位名稱的大小寫與解碼的規則相同，改寫後只留一份。重複的欄位只能由使用者決定保留哪一個。
func TestRewritingKeepsOneCopyOfEachField(t *testing.T) {
	runtimeRoot, library := newLibrary(t)
	path := filepath.Join(library, "a.md")
	save := func(fields string) (string, error) {
		before := "## 標題\n<!-- munin {" + fields + "} -->\n舊值\n"
		if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
			t.Fatal(err)
		}
		entries := memory.ParseDocument([]byte(before)).Entries()
		if len(entries) != 1 {
			t.Fatalf("讀不到條目：%s", fields)
		}
		e := entries[0]
		e.Body = "新值"
		err := memory.SaveEntry(runtimeRoot, path, e.Version(), e)
		after, _ := os.ReadFile(path)
		if err != nil && string(after) != before {
			t.Errorf("拒絕時改變了檔案：%s", after)
		}
		return string(after), err
	}
	const rest = `,"sources":["user:2026-01-05"],"status":"active"`
	for _, fields := range []string{
		`"id":"m-0000000000000077","kind":"rule","Scope":["global"]` + rest, `"ID":"m-0000000000000077","KIND":"rule","\u0053cope":["global"]` + rest,
		`"id":"m-0000000000000077","kind":"rule","\u017fcope":["global"]` + rest,
	} {
		got, err := save(fields + `,"Note":1,"note":2`)
		if err != nil {
			t.Errorf("%s：%v", fields, err)
			continue
		}
		var meta map[string]any
		_, text, _ := strings.Cut(got, "munin ")
		text, _, _ = strings.Cut(text, " -->")
		if err := json.Unmarshal([]byte(text), &meta); err != nil || len(meta) != 7 || meta["scope"] == nil || meta["Note"] != 1.0 || meta["note"] != 2.0 || strings.Count(strings.ToLower(text), `scope"`) != 1 {
			t.Errorf("%s 改寫成 %s", fields, text)
		}
	}
	if _, err := save(`"id":"p-0123456789abcdef","kind":"rule","scope":["global"]` + rest + `,"note":1,"note":2`); err == nil || !strings.HasPrefix(err.Error(), "這筆條目的註解有重複的自訂欄位") {
		t.Errorf("識別不是正式的寫法時不應顯示：%v", err)
	}
	for twice, want := range map[string]string{`,"Status":"active"`: "有不只一個 status 欄位", `,"sources":[]`: "有不只一個 sources 欄位", `,"note":1,"note":2`: "有重複的自訂欄位", `,"":1,"":2`: "有重複的自訂欄位"} {
		if _, err := save(`"id":"m-0000000000000077","kind":"rule","scope":["global"]` + rest + twice); err == nil || !strings.Contains(err.Error(), "條目 m-0000000000000077 的註解"+want) || !strings.Contains(err.Error(), "只保留要使用的一個") {
			t.Errorf("重複的欄位 %s：%v", twice, err)
		}
	}
}
