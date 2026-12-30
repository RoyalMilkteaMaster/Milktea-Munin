package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// 判定一律使用原文。換掉隔離專案的識別、位置或範圍只影響顯示，不能讓原本停供的內容開始提供。

const fakeSecret = "token=" + "abcdefgh12345678"

// 憑證與隔離識別在同一個欄位時，識別不顯示，內容仍須停供。
func TestHidingAnIdentityNeverRestoresTheContent(t *testing.T) {
	f := newReadFixture(t)
	for i, id := range []string{fakeSecret + " " + f.idB, f.idB + " " + fakeSecret, "project:" + f.idB + "，" + fakeSecret} {
		text := strings.Replace(item(0x555, "停供測項", "rule", `"global"`, "active", "", "停供正文"), "m-0000000000000555", id, 1)
		write(t, filepath.Join(f.library, "RULES.md"), text)
		for _, isolated := range []bool{false, true} {
			limit(t, f.idB, isolated)
			for _, args := range [][]string{{"memory-read"}, {"memory-check", "停供測項"}, {"memory-search", "停供測項"}, {"memory-search", "--deep", "停供測項"}} {
				_, out := tryRun(args...)
				if strings.Contains(out, "停供正文") || strings.Contains(out, "abcdefgh") {
					t.Errorf("第 %d 種，隔離 %v，%v 提供了停供的內容：\n%s", i, isolated, args, out)
				}
				if !strings.Contains(out, "明確的憑證") {
					t.Errorf("第 %d 種，隔離 %v，%v 沒有說明憑證：\n%s", i, isolated, args, out)
				}
				if isolated && namesProject(out, f.idB) {
					t.Errorf("第 %d 種，%v 說出乙的識別：\n%s", i, args, out)
				}
			}
		}
	}
}

// 待確認清單、寫入的現值與相關候選顯示的都是另存的條目，同樣沿用換掉識別以前的判定。
func TestShownEntriesKeepTheirVerdict(t *testing.T) {
	f := newImport(t)
	id := fakeSecret + " " + f.idB
	entry := func(status string) string {
		return strings.Replace(item(0x556, "連線逾時的處理", "decision", `"global"`, status, "", "連線逾時設為三十秒並且重試三次，停供正文"), "m-0000000000000556", id, 1)
	}
	path := filepath.Join(f.library, "decisions", "一般.md")
	f.document(t, "note.md", "2026-02-03", "# 連線逾時的處理\n連線逾時設為三十秒並且重試三次，另外記錄原因\n")
	for _, isolated := range []bool{false, true} {
		limit(t, f.idB, isolated)
		for status, args := range map[string][]string{
			"pending": {"memory-pending", "--project", f.idA},
			"active":  {"memory-write", "--project", f.idA, "--kind", "decision", "--scope", "global", "--source", "user:x", "--basis", "inferred", "--title", "連線逾時的處理", "--body", "改成六十秒"},
			"":        {"memory-import", "--project", f.idA},
		} {
			if status == "" {
				write(t, path, entry("active"))
			} else {
				write(t, path, entry(status))
			}
			_, out := tryRun(args...)
			if strings.Contains(out, "停供正文") || strings.Contains(out, "abcdefgh") || isolated && namesProject(out, f.idB) {
				t.Errorf("隔離 %v，%s 提供了停供的內容：\n%s", isolated, args[0], out)
			}
			if status == "pending" && !strings.Contains(out, "憑證") || status == "active" && !strings.Contains(out, "同主題已有內容") {
				t.Errorf("隔離 %v，%s 沒有走到要檢查的情況：\n%s", isolated, args[0], out)
			}
		}
	}
}

// 命令取得的條目已換掉識別與位置，只有 Barred 帶有原文的判定。以 Withheld 重算會漏掉識別中的憑證。
func TestCommandsUseTheRecordedVerdict(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	used := 0
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		text := readFile(t, file)
		used += strings.Count(text, ".Barred()")
		for _, found := range regexp.MustCompile(`[\w.]+\.Withheld\(\)`).FindAllString(text, -1) {
			if found != "p.Overview.Withheld()" { // 專案概覽保留原文，沒有經過 shown
				t.Errorf("%s 使用 %s：請改用 Barred", file, found)
			}
		}
	}
	if used == 0 {
		t.Error("沒有任何命令使用 Barred")
	}
}

func limit(t *testing.T, id string, isolated bool) {
	t.Helper()
	level := "read-write"
	if isolated {
		level = "isolated"
	}
	memoryAccess(t, exitOK, "--limit", "project:"+id+"="+level, "--confirm")
}

var marker = regexp.MustCompile(`測項\d{4}號`)

// 同一份資料在設有隔離時，停供的集合只能變大。憑證與乙的識別分別放在每一個欄位，兩兩組合。
func TestIsolationOnlyWithholdsMore(t *testing.T) {
	f := newReadFixture(t)
	quote := func(text string) string { data, _ := json.Marshal(text); return string(data) }
	fields := []string{"識別", "標題", "正文", "範圍", "檔名", "目錄名", "原因", "時間", "例外", "來源", "狀態", "種類", "等級", "取代", "自訂欄"}
	kinds := map[string]string{"rule": "rules", "lesson": "lessons/red", "decision": "decisions", "history": "history"}
	forms := []string{f.idB, "project:" + f.idB, strings.Map(func(c rune) rune { return c - '!' + '！' }, f.idB)}
	n, cases := 0, map[string]string{}
	for _, kind := range sortedKeys(kinds) {
		for _, secret := range append([]string{""}, fields...) {
			for i, field := range fields {
				form := forms[(n+i)%len(forms)]
				n++
				mark := fmt.Sprintf("測項%04d號", n)
				at := func(name, text string) string { // 同一個欄位時兩者相連
					if name == secret {
						text = strings.TrimSpace(text + " " + fakeSecret)
					}
					if name == field {
						text = strings.TrimSpace(text + " " + form)
					}
					return text
				}
				id, status, level := at("識別", ""), at("狀態", "active"), at("等級", "red")
				if id == "" {
					id = fmt.Sprintf("m-%016x", 0x9000+n)
				}
				text := "## " + at("標題", "標題") + "\n<!-- munin {\"id\":" + quote(id) + `,"kind":` + quote(at("種類", kind)) + `,"scope":[` + quote(at("範圍", "global")) + `],"sources":[` + quote(at("來源", "user:2026-01-05")) +
					`],"status":` + quote(status) + `,"level":` + quote(level) + `,"reason":` + quote(at("原因", "原因")) + `,"time":` + quote(at("時間", "2026-01-06")) + `,"exceptions":[` + quote(at("例外", "例外")) + `],"replaces":` + quote(at("取代", "")) +
					`,"自訂":` + quote(at("自訂欄", "")) + "} -->\n" + mark + "\n" + at("正文", "內容") + "\n"
				folder, file := at("目錄名", "案例")+fmt.Sprint(" ", n), at("檔名", "內容")+".md"
				if runtime.GOOS == "windows" && strings.Contains(folder+file, ":") {
					continue // 檔名不能含冒號
				}
				write(t, filepath.Join(f.library, filepath.FromSlash(kinds[kind]), folder, file), text)
				cases[mark] = kind + "，憑證在" + secret + "，識別在" + field
			}
		}
	}
	provided := func(args ...string) map[string]bool {
		found := map[string]bool{}
		_, out := tryRun(slices.Concat(args[:1], []string{"--budget", "9999999"}, args[1:])...) // 對話屬於被隔離的專案時整個命令不提供
		wantLacks(t, out, "abcdefgh")
		for _, mark := range marker.FindAllString(out, -1) {
			found[mark] = true
		}
		return found
	}
	for _, args := range [][]string{{"memory-read"}, {"memory-search", "測項"}, {"memory-search", "--deep", "測項"}, {"memory-check", "測項"}, {"memory-search", "--project", f.idB, "測項"}} {
		t.Chdir(f.a)
		if slices.Contains(args, f.idB) { // 已登記的目錄以辨識的專案為準，不採用宣告，因此到乙的目錄執行
			t.Chdir(f.b)
		}
		limit(t, f.idB, false)
		before := provided(args...)
		limit(t, f.idB, true)
		after := provided(args...)
		failed := 0
		for _, mark := range sortedKeys(after) {
			if !before[mark] {
				if failed++; failed <= 5 {
					t.Errorf("%v：隔離之後反而提供 %s", args, cases[mark])
				}
			}
			if slices.ContainsFunc([]string{"識別", "標題", "正文", "範圍", "檔名", "目錄名", "原因", "時間", "例外", "來源", "狀態"}, func(field string) bool { return strings.Contains(cases[mark], "憑證在"+field+"，") }) {
				// 種類與等級在這裡都依位置判定，取代與自訂欄不輸出，因此憑證在這四欄時仍提供普通的正文，只要求憑證本身沒有輸出。
				t.Errorf("%v：提供了含憑證的內容 %s", args, cases[mark])
			}
		}
		t.Logf("%v：%d 筆資料，沒有隔離時提供 %d 筆，隔離時 %d 筆，%d 筆不該提供", args, n, len(before), len(after), failed)
		if own := slices.Contains(args, f.idB); len(before) == 0 || !own && len(after) == 0 || own && len(after) >= len(before) {
			t.Errorf("%v：沒有分出差別", args)
		}
	}
}

// 範圍中有任何無法辨識的種類時，讀取不提供、匯入不列為相關、調整範圍時拒絕，與其他範圍適不適用、順序無關。
func TestUnrecognizedScopeIsJudgedOnItsOwn(t *testing.T) {
	f := newImport(t)
	sessions := f.path("sessions")
	claudeChat(t, sessions, 1, f.home, said{"user", "2026-02-01", "測試"})
	allow(t, "claude-sessions", sessions)
	munin(t, exitOK, "memory-import")
	f.document(t, "note.md", "2026-02-03", "# 連線逾時的處理\n連線逾時設為三十秒並且重試三次，另外記錄原因\n")
	index := filepath.Join(f.library, "history", "2026-02.md")
	original := readFile(t, index)
	if !strings.Contains(original, `"scope":["global"]`) {
		t.Fatal(original)
	}
	valid := []string{"global", "project:" + f.idA, "project:" + f.idB, "project:p-1234567812345678", "ai:codex", "account:codex/x", "environment:其他", "domain:web"}
	wrong := []string{"unknown:x", "projct:typo", "沒有種類"}
	var scopes [][]string
	for _, a := range append(slices.Clone(valid), wrong...) {
		scopes = append(scopes, []string{a})
		for _, b := range append(slices.Clone(valid), wrong...) {
			if a != b {
				scopes = append(scopes, []string{a, b})
				for _, c := range append(slices.Clone(valid), wrong...) {
					if c != a && c != b {
						scopes = append(scopes, []string{a, b, c})
					}
				}
			}
		}
	}
	quote := func(scope []string) string { data, _ := json.Marshal(scope); return strings.Trim(string(data), "[]") }
	unrecognized := func(scope []string) bool {
		return slices.ContainsFunc(scope, func(tag string) bool { return slices.Contains(wrong, tag) })
	}
	decisions := filepath.Join(f.library, "decisions")
	common := []string{"--project", f.idA, "--ai", "claude"}
	s := newSeam(t)
	for _, isolated := range []bool{false, true} {
		limit(t, f.idB, isolated)
		// 讀取一次放入全部的組合。
		for i, scope := range scopes {
			write(t, filepath.Join(decisions, fmt.Sprintf("%04d.md", i)), item(0x1000+i, "連線逾時的處理", "decision", quote(scope), "active", "", fmt.Sprintf("測項%04d號", i)))
		}
		read := munin(t, exitOK, append(append([]string{"memory-search"}, common...), "--domain", "web", "--budget", "9999999", "測項")...)
		if err := os.RemoveAll(decisions); err != nil {
			t.Fatal(err)
		}
		served := 0
		for i, scope := range scopes {
			provided := strings.Contains(read, fmt.Sprintf("測項%04d號", i))
			if provided {
				served++
			}
			s.runs["讀取"]++
			s.check(!provided || !unrecognized(scope), "讀取", "隔離 %v，%q 仍提供", isolated, scope)

			write(t, filepath.Join(decisions, "一般.md"), item(0x700, "連線逾時的處理", "decision", quote(scope), "active", "", "連線逾時設為三十秒並且重試三次"))
			out := munin(t, exitOK, append([]string{"memory-import"}, common...)...)
			related := strings.Contains(out, "可能相關的既有內容")
			s.runs["相關候選"]++
			s.check(!related || !unrecognized(scope), "相關候選", "隔離 %v，%q 仍列出：\n%s", isolated, scope, out)
			s.check(!provided || related, "相關候選", "隔離 %v，%q 可以讀取卻沒有列出：\n%s", isolated, scope, out)

			if !unrecognized(scope) {
				continue
			}
			text := strings.Replace(original, `"scope":["global"]`, `"scope":[`+quote(scope)+`]`, 1)
			write(t, index, text)
			code, out := tryRun(append(append([]string{"memory-import-apply"}, common...), "--item", chatItem("claude", conversation(1)), "--scope", "domain:web", "--confirm")...)
			s.runs["調整範圍"]++
			if isolated {
				s.check(code != exitOK && readFile(t, index) == text, "調整範圍", "%q 沒有拒絕，結束碼 %d：\n%s", scope, code, out)
			}
			write(t, index, original)
		}
		t.Logf("隔離 %v：%d 種範圍，讀取提供 %d 種", isolated, len(scopes), served)
	}

	// 沒有隔離對象時，使用者本人確認後仍可把寫錯的範圍改掉。
	limit(t, f.idB, false)
	for _, scope := range [][]string{{"projct:typo"}, {"unknown:x", "ai:claude"}} {
		write(t, index, strings.Replace(original, `"scope":["global"]`, `"scope":[`+quote(scope)+`]`, 1))
		munin(t, exitOK, append(append([]string{"memory-import-apply"}, common...), "--item", chatItem("claude", conversation(1)), "--scope", "domain:web", "--confirm")...)
		if out := readFile(t, index); !strings.Contains(out, `"scope":["domain:web"]`) {
			t.Errorf("%q 沒有改寫：\n%s", scope, out)
		}
	}
}

// 歷史目錄中的手寫內容沒有條目註解。搜尋有缺口時，匯入也要列出，兩者對「有哪些段落」的看法相同。
func TestHandwrittenHistoryIsListedLikeReading(t *testing.T) {
	f := newImport(t)
	sessions := f.path("sessions")
	claudeChat(t, sessions, 1, f.home, said{"user", "2026-02-01", "測試"})
	allow(t, "claude-sessions", sessions)
	munin(t, exitOK, "memory-import")
	contents := map[string]string{"沒有問題": "普通內容", "憑證": fakeSecret, "起始標記": "-----BEGIN " + "PRIVATE KEY-----\nMIIE"}
	for i, form := range identityForms(f.idA, f.idB) {
		contents[fmt.Sprintf("寫法 %03d", i)] = form
	}
	for i, broken := range []string{"<!-- munin", "<!-- munin {\"id\":", "<!-- mnuin {} -->", "<!--  Munin {\"id\":\"m-0000000000000001\"", "{\"id\":\"m-0000000000000001\"} -->", "\"scope\":[\"project:" + f.idB + "\"]"} {
		contents[fmt.Sprintf("註解片段 %d", i)] = broken
	}
	layouts := map[string]string{"一個標題": "## 人工索引測項\n%s\n", "沒有標題": "人工索引測項\n%s\n", "標題中": "## 人工索引測項 %s\n內容\n", "第二段": "## 普通\n內容\n\n## 人工索引測項\n%s\n",
		"條目之後": item(0x442, "索引", "history", `"global"`, "active", "", "內容") + "## 人工索引測項\n%s\n", "條目以前": "## 人工索引測項\n%s\n\n" + item(0x442, "索引", "history", `"global"`, "active", "", "內容")}
	s := newSeam(t)
	path := filepath.Join(f.library, "history", "note.md")
	gaps := 0
	for _, isolated := range []bool{false, true} {
		limit(t, f.idB, isolated)
		for _, layout := range sortedKeys(layouts) {
			for _, content := range sortedKeys(contents) {
				text := strings.Replace(layouts[layout], "%s", contents[content], 1)
				write(t, path, text)
				read := munin(t, exitOK, "memory-search", "--deep", "--budget", "99999", "--project", f.idA, "人工索引測項")
				_, out := tryRun("memory-import", "--project", f.idA)
				s.runs[layout] += 2
				if strings.Contains(read, "缺口") {
					gaps++
					s.check(strings.Contains(out, "查不到也不更新：history"), layout, "隔離 %v，%s：搜尋有缺口，匯入沒有列出 %q：\n%s\n%s", isolated, content, text, read, out)
				}
				if content == "憑證" {
					s.check(strings.Contains(read, "缺口") && !strings.Contains(read, "abcdefgh"), layout, "隔離 %v：憑證沒有列為缺口：\n%s", isolated, read)
				}
				if content == "沒有問題" {
					s.check(!strings.Contains(out, "查不到也不更新"), layout, "隔離 %v：沒有缺口卻列出：\n%s", isolated, out)
				}
				s.check(!isolated || !namesProject(out+read, f.idB), layout, "%s：說出乙的識別：\n%s\n%s", content, read, out)
			}
		}
	}
	t.Logf("%d 次有缺口", gaps)
}

// 主題由多個對話的第一則訊息接成，之後是正文。拆開或截短的識別接起來仍完整時，不能送出，正文原本已有其他隔離專案時也一樣。
func TestJoinedTopicsNeverFormAnIdentity(t *testing.T) {
	f := newImport(t)
	tag := "project:" + f.idB
	var splits [][]string
	// 拆點是 project、冒號、p、橫線的每一個邊界，以及識別的中間與頭尾。
	cuts := []int{3, 7, 8, 9, 10, 14, 18, 25}
	for set := 1; set < 1<<len(cuts); set++ {
		var parts []string
		from := 0
		for i, cut := range cuts {
			if set&(1<<i) != 0 {
				parts, from = append(parts, tag[from:cut]), cut
			}
		}
		if parts = append(parts, tag[from:]); len(parts) > 5 {
			continue
		}
		var spaced []string
		for i, part := range parts {
			if i > 0 {
				spaced = append(spaced, []string{"——", "：", "……", "-"}[(set+i)%4])
			}
			spaced = append(spaced, part)
		}
		splits = append(splits, parts, spaced)
	}
	// 截短點落在識別前後的每一個位置，剩下的部分由下一個對話接上。
	for at := -2; at <= len(tag)+2; at++ {
		kept := min(max(at, 0), len(tag))
		for _, size := range []int{59, 60, 61} { // 主題保留的長度前後
			lead := strings.Repeat("字", size-at)
			splits = append(splits, []string{lead + tag, tag[kept:]}, []string{lead + tag[:kept] + "額外片段", tag[kept:]}, []string{lead + tag[:kept], "、", tag[kept:]})
		}
	}
	type joined struct {
		topics []string
		start  string // 正文的開頭，緊接在最後一個主題之後
		others int    // 正文原有幾個其他隔離專案的識別
	}
	var cases []joined
	for _, parts := range splits {
		for others := range 3 {
			cases = append(cases, joined{slices.Concat([]string{"對照主題"}, parts, []string{"無害主題"}), "", others})
			if last := parts[len(parts)-1]; !wholeProject(last, f.idB) { // 最後一段改由正文提供。正文自己已有完整的乙時不是主題造成的
				cases = append(cases, joined{slices.Concat([]string{"對照主題", "無害主題"}, parts[:len(parts)-1]), last, others})
			}
		}
	}
	sessions := f.path("sessions")
	known := map[string]string{} // 相同的主題共用同一個對話，同一筆中重複的除外
	var texts strings.Builder
	for i, c := range cases {
		var ids []string
		seen := map[string]int{}
		for _, topic := range c.topics {
			seen[topic]++
			key := fmt.Sprint(seen[topic], " ", topic)
			if known[key] == "" {
				claudeChat(t, sessions, len(known)+1, f.home, said{"user", "2026-02-01", topic})
				known[key] = chatItem("claude", conversation(len(known)+1))
			}
			ids = append(ids, known[key])
		}
		sources, _ := json.Marshal(ids)
		mention := []string{idC, idD[2:]}[:c.others]
		if i%2 == 1 {
			mention = []string{idD, idC[2:]}[:c.others]
		}
		body := strings.TrimSpace(fmt.Sprintf("%s\n- 來源：Claude Code 對話\n- 案例 %05d\n- 另見 %s", c.start, i, strings.Join(mention, "、")))
		texts.WriteString(strings.Replace(item(0x2000+i, "Claude Code 對話 2026-02-01", "history", `"global"`, "active", `,"index":2`, body), `["user:2026-01-05"]`, string(sources), 1))
	}
	allow(t, "claude-sessions", sessions)
	munin(t, exitOK, "memory-import")
	write(t, filepath.Join(f.library, "history", "2026-02.md"), texts.String())
	s := newSeam(t)
	formed := map[string]int{}
	for _, isolated := range []bool{false, true} {
		for _, id := range []string{f.idB, idC, idD} {
			limit(t, id, isolated)
		}
		out := munin(t, exitOK, "memory-search", "--deep", "--budget", "99999999", "Claude")
		entries := strings.Split(out, "Claude Code 對話 2026-02-01")
		if len(entries) != len(cases)+1 {
			t.Fatalf("%d 組只列出 %d 筆：\n%.3000s", len(cases), len(entries)-1, out)
		}
		for _, text := range entries[1:] {
			var i int
			if _, err := fmt.Sscanf(text[strings.Index(text, "- 案例 "):], "- 案例 %d", &i); err != nil {
				t.Fatal(err, text)
			}
			c := cases[i]
			group := fmt.Sprintf("接上主題，正文另有 %d 個", c.others)
			if c.start != "" {
				group = fmt.Sprintf("接上正文，正文另有 %d 個", c.others)
			}
			s.runs[group]++
			whole := wholeProject(text, f.idB)
			if !isolated {
				if whole {
					formed[group]++
				}
				continue
			}
			s.check(!whole, group, "第 %d 組 %q 說出完整的識別：\n%s", i, c, text)
			s.check(strings.Contains(text, "對照主題") && strings.Contains(text, "無害主題"), group, "第 %d 組 %q 沒有提供無關的主題：\n%s", i, c, text)
		}
	}
	for _, group := range sortedKeys(s.runs) {
		t.Logf("%s：%d 組，沒有隔離時 %d 組接成完整的識別", group, s.runs[group]/2, formed[group])
		if formed[group] == 0 {
			t.Errorf("%s：沒有任何一組接成識別，沒有檢查到東西", group)
		}
	}
}

// 合成的隔離專案丙與丁，只出現在文字中。
const idC, idD = "p-c3c3a5a5c3c3a5a5", "p-d4d4b6b6d4d4b6b6"

// 兩個隔離專案同時出現時，逐一比較接上主題前後的識別：多出來的才略過，正文原有的不影響無關的主題。
func TestTopicsAreComparedForEachIsolatedProject(t *testing.T) {
	f := newImport(t)
	b, c := f.idB[2:], idC[2:]
	sessions := f.path("sessions")
	for n, topic := range []string{"測試主題 " + b[:8], "測試主題 " + c[:8], "測試主題"} {
		claudeChat(t, sessions, n+1, f.home, said{"user", "2026-02-01", topic})
	}
	allow(t, "claude-sessions", sessions)
	munin(t, exitOK, "memory-import")
	both := []string{f.idB, idC}
	for name, c := range map[string]struct {
		chat     int
		body     string
		isolated []string
		want     bool
	}{
		"新形成乙，正文沒有其他識別":    {1, b[8:] + " 其他資訊", both, false},
		"新形成乙，正文原有丙":       {1, b[8:] + " 其他資訊 " + idC, both, false},
		"新形成乙，正文原有丙的 16 位": {1, b[8:] + " 其他資訊 " + c, both, false},
		"新形成乙，正文原有丙與丁":     {1, b[8:] + " 其他資訊 " + idC + "、" + idD, []string{f.idB, idC, idD}, false},
		"新形成丙，正文原有乙":       {2, c[8:] + " 其他資訊 " + f.idB, both, false},
		"新形成丙，正文原有乙的 16 位": {2, c[8:] + " 其他資訊 " + b, both, false},
		"沒有新形成，正文原有丙":      {1, "其他資訊 " + idC, both, true},
		"沒有新形成，正文原有乙與丙":    {3, "其他資訊 " + f.idB + "、" + idC, both, true},
		"沒有隔離乙，正文原有隔離的丙":   {1, b[8:] + " 其他資訊 " + idC, []string{idC}, true},
		"乙原本就在正文中":         {1, b[8:] + " 其他資訊 " + f.idB, both, true},
	} {
		sources, _ := json.Marshal([]string{chatItem("claude", conversation(c.chat))})
		write(t, filepath.Join(f.library, "history", "2026-02.md"), strings.Replace(item(0x481, "Claude Code 對話 2026-02-01", "history", `"global"`, "active", `,"index":2`, c.body), `["user:2026-01-05"]`, string(sources), 1))
		for _, id := range []string{f.idB, idC, idD} {
			limit(t, id, slices.Contains(c.isolated, id))
		}
		out := munin(t, exitOK, "memory-search", "--project", f.idA, "--deep", "--budget", "9999", "Claude")
		if shown := strings.Contains(out, "測試主題"); shown != c.want || !strings.Contains(out, "其他資訊") {
			t.Errorf("%s：提供主題 %v，預期 %v：\n%s", name, shown, c.want, out)
		}
	}
}
