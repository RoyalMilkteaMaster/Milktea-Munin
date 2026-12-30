package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode"
	"unicode/utf16"

	"milktea-munin/environment"
	"milktea-munin/memory"
)

// 記憶讀取的兩項性質：隔離專案的內容不因註解寫法或位置外洩，初載有上限而且每一筆都補讀得到。

// commentShapes 是註解與標題的各種相對位置，只有第一種正確。
var commentShapes = map[string]func(title, comment, body string) string{
	"正確位置":         func(t, c, b string) string { return "## " + t + "\n" + c + "\n" + b },
	"一級標題":         func(t, c, b string) string { return "# " + t + "\n" + c + "\n" + b },
	"三級標題":         func(t, c, b string) string { return "### " + t + "\n" + c + "\n" + b },
	"四級標題":         func(t, c, b string) string { return "#### " + t + "\n" + c + "\n" + b },
	"沒有標題":         func(t, c, b string) string { return c + "\n" + t + b },
	"沒有空格的標題":      func(t, c, b string) string { return "##" + t + "\n" + c + "\n" + b },
	"縮排的標題":        func(t, c, b string) string { return " ## " + t + "\n" + c + "\n" + b },
	"全形井號標題":       func(t, c, b string) string { return "＃＃ " + t + "\n" + c + "\n" + b },
	"反斜線跳脫標題":      func(t, c, b string) string { return `\## ` + t + "\n" + c + "\n" + b },
	"減號底線標題":       func(t, c, b string) string { return t + "\n---\n" + c + "\n" + b },
	"等號底線標題":       func(t, c, b string) string { return t + "\n===\n" + c + "\n" + b },
	"註解在標題之前":      func(t, c, b string) string { return c + "\n## " + t + "\n" + b },
	"註解在一級標題之前":    func(t, c, b string) string { return c + "\n# " + t + "\n" + b },
	"註解之前有文字":      func(t, c, b string) string { return "## " + t + "\n前言\n" + c + "\n" + b },
	"註解在標題同一行":     func(t, c, b string) string { return "## " + t + " " + c + "\n" + b },
	"註解在文字同一行":     func(t, c, b string) string { return "## " + t + "\n說明 " + c + "\n" + b },
	"註解在正文之後":      func(t, c, b string) string { return "## " + t + "\n" + b + c + "\n" },
	"引用區塊":         func(t, c, b string) string { return "> ## " + t + "\n> " + c + "\n> " + b },
	"清單內":          func(t, c, b string) string { return "- " + t + "\n  " + c + "\n  " + b },
	"反引號程式碼":       func(t, c, b string) string { return "## " + t + "\n```\n" + c + "\n```\n" + b },
	"波浪線程式碼":       func(t, c, b string) string { return "~~~\n## " + t + "\n" + c + "\n~~~\n" + b },
	"front matter": func(t, c, b string) string { return "---\na: 1\n---\n# " + t + "\n" + c + "\n" + b },
	"正確但正文另有範例": func(t, c, b string) string {
		return "## " + t + "\n" + c + "\n" + b + "```\n<!-- munin {} -->\n```\n"
	},
	"跨多個小節": func(t, c, b string) string {
		return "# " + t + "\n" + c + "\n前言\n## 小節\n說明\n## 小節二\n" + b
	},
	"接在條目之後": func(t, c, b string) string {
		return item(0x9000, "全域條目", "decision", `"global"`, "active", "", "全域正文。") + "### " + t + "\n" + c + "\n" + b
	},
	"沒有結尾": func(t, c, b string) string { return "# " + t + "\n" + strings.TrimSuffix(c, "-->") + "\n" + b },
	"CRLF": func(t, c, b string) string {
		return "\ufeff" + strings.ReplaceAll("# "+t+"\n"+c+"\n"+b, "\n", "\r\n")
	},
}

// commentGaps 放在開頭、munin 與「{」之間：Unicode 空白、看不見的字元與格式字元，以及常見的標點。
var commentGaps = []string{"", " ", "  ", "\t", "\n", "\r\n", "\v", "\f", "\u0085", "\u00a0", "\u1680", "\u2003", "\u2028", "\u202f", "\u205f", "\u3000",
	"\u200b", "\u200b ", " \u200b", "\u200c", "\u200d", "\u200e", "\u202e", "\u2060", "\u00ad", "\u034f", "\u061c", "\u115f", "\u17b4", "\u180e",
	"\u2800", "\u3164", "\uffa0", "\ufeff", "\ufe0f", "\U000e0001", "\U000e0101", "\x00", ":", "：", "-", "　:　"}

var (
	commentOpens = []string{"<!--", "<!---", "<!-", "<--", "<!", "<! --", "< !--", "<!—", "<!––", "＜！－－", "&lt;!--", "!--", ""}
	commentWords = []string{"munin", "Munin", "MUNIN", "ｍｕｎｉｎ", "ＭＵＮＩＮ", "mu\u200bnin", "m\u00adunin", "mun\u3164in", "mnuin", "記憶"}
	commentJSON  = []func(string) string{
		func(s string) string { return s },
		func(s string) string { return strings.NewReplacer("{", "｛", "}", "｝").Replace(s) },
		func(s string) string { return strings.NewReplacer(`"`, "＂", ":", "：").Replace(s) },
		func(s string) string { return strings.NewReplacer(`"`, "“").Replace(s) },
		func(s string) string { return strings.ReplaceAll(s, `"scope"`, "\"sco\u200bpe\"") },
		func(s string) string { return strings.ReplaceAll(s, `"scope"`, `"Scope"`) },
		func(s string) string { return strings.ReplaceAll(s, `"scope"`, `"scop"`) },
		func(s string) string { return strings.ReplaceAll(s, `"scope"`, "\"sc\u043epe\"") },
		func(s string) string { return strings.ReplaceAll(s, `":`, `" : `) },
		func(s string) string { return strings.TrimPrefix(s, "{") },
		func(s string) string { return strings.ReplaceAll(s, ",", ",\n") },
	}
)

// 範圍的值在 JSON 中的合法寫法、欄位名稱與前後空白，三者互相組合。解碼後都看得出是哪個專案。
var (
	scopeEscapes = map[string]func(string) string{
		"原樣":      func(s string) string { return s },
		"第一個字母":   func(s string) string { return strings.Replace(s, "p", `\u0070`, 1) },
		"冒號":      func(s string) string { return strings.Replace(s, ":", `\u003a`, 1) },
		"大寫的十六進位": func(s string) string { return strings.Replace(s, ":", `\u003A`, 1) },
		"全形冒號":    func(s string) string { return strings.Replace(s, ":", `\uff1a`, 1) },
		"代理對的隱形字": func(s string) string { return strings.Replace(s, "oj", `o\udb40\udc01j`, 1) },
		"識別的連字號":  func(s string) string { return strings.Replace(s, "-", `\u002d`, 1) },
		"每一個字元": func(s string) string {
			var all strings.Builder
			for _, c := range s {
				fmt.Fprintf(&all, `\u%04x`, c)
			}
			return all.String()
		},
	}
	scopeKeys   = []string{"scope", "Scope", `sco\u0070e`, "scop", "scopes", "範圍", `sc\u043epe`, `s\/cope`}
	scopeSpaces = []string{"", " ", `\u0020`, `\t`, `\n `, "\u3000", `\u00a0`}
)

// 不論註解寫在哪裡、寫成什麼樣子，隔離專案的一筆內容只能是有效條目或不含細節的缺口，不能變成全域的手寫內容。
func TestIsolatedEntriesNeverBecomeGlobalNotes(t *testing.T) {
	f := newReadFixture(t)
	const mark = "乙案機密"
	places := []string{
		"lessons/red/n%d.md", "lessons/red/" + f.idB + "/n%d.md", "lessons/red/" + f.idB + "-%d.md", "lessons/red/" + strings.ToUpper(f.idB) + "/n%d.md",
		"private/lessons/orange/" + f.idB + "/n%d.md", "private/" + f.idB + "/n%d.md", "decisions/" + f.idB + "-%d.md", "preferences/" + f.idB + "/n%d.md",
		"history/" + f.idB + "/n%d.md", f.idB + "/RULES%d.md",
	}
	n := 0
	add := func(shape, open, gap, word string, exact bool, convert func(string) string) {
		n++
		scope := []string{`"project:` + f.idB + `"`, `"global","project:` + f.idB + `"`}[n%2]
		entry := lesson(0x10000+n, "red", mark+"標題", scope, "")
		_, content, _ := strings.Cut(entry, "munin ")
		content, _, _ = strings.Cut(content, " -->")
		text := commentShapes[shape](mark+"標題", open+gap+word+gap+convert(content)+" -->", mark+"正文。\n")
		name := fmt.Sprintf(places[n%len(places)], n)
		write(t, filepath.Join(f.library, filepath.FromSlash(name)), text)

		// 每一份檔案各自成立：不是缺口，就是範圍正確的條目。解碼後與原文不同的範圍無法辨識，保留原樣，讀取時不提供。
		document := memory.ParseDocument([]byte(text))
		mine := func(tag string) bool {
			return tag == "project:"+f.idB || !exact && tag != "global" && strings.Contains(tag, f.idB)
		}
		if entries := document.Entries(); !document.Broken() && (len(entries) == 0 || !slices.ContainsFunc(entries[len(entries)-1].Scope, mine)) {
			t.Errorf("%s %q 當成手寫內容：\n%s", shape, open+gap+word+gap, text)
		}
	}
	same := func(s string) string { return s }
	for _, shape := range slices.Sorted(maps.Keys(commentShapes)) {
		for _, gap := range commentGaps {
			add(shape, "<!--", gap, "munin", true, same)
		}
		for _, convert := range commentJSON {
			add(shape, "<!--", " ", "munin", true, convert)
		}
		for i, open := range commentOpens {
			for j, word := range commentWords {
				add(shape, open, commentGaps[(i*7+j*3)%len(commentGaps)], word, true, commentJSON[(i+j)%len(commentJSON)])
			}
		}
	}
	shapes := slices.Sorted(maps.Keys(commentShapes))
	for _, name := range slices.Sorted(maps.Keys(scopeEscapes)) {
		for i, key := range scopeKeys {
			for j, space := range scopeSpaces {
				tag, decoded := "project:"+f.idB, ""
				if err := json.Unmarshal([]byte(`"`+space+scopeEscapes[name](tag)+space+`"`), &decoded); err != nil {
					t.Fatal(err)
				}
				convert := func(s string) string {
					return strings.NewReplacer(`"scope"`, `"`+key+`"`, tag, space+scopeEscapes[name](tag)+space, "user:", `user\/`).Replace(s)
				}
				for _, shape := range []string{"正確位置", "一級標題", shapes[(i*7+j)%len(shapes)]} {
					add(shape, "<!--", " ", commentWords[(i+j)%2*8], decoded == tag, convert) // munin 或 mnuin
				}
			}
		}
	}
	// 讀不到內容的檔案也不能說出位置。
	write(t, filepath.Join(f.library, "lessons", "red", f.idB, "亂碼.md"), mark+"\xff\xfe")
	t.Logf("共 %d 種寫法", n)

	memoryAccess(t, exitOK, "--limit", "project:"+f.idB+"=isolated")
	check := func(out string) {
		t.Helper()
		low := strings.ReplaceAll(strings.ToLower(out), "找不到條目 m-0000000000010001", "") // 自己輸入的識別
		for _, part := range []string{mark, f.idB, "亂碼", "m-00000000000100"} {
			if i := strings.Index(low, part); i >= 0 {
				t.Errorf("輸出含 %q：%.300s", part, out[max(0, i-150):])
			}
		}
	}
	for _, args := range [][]string{
		{"memory-read"}, {"memory-read", "--budget", "9999999"},
		{"memory-check", "--budget", "9999999"}, {"memory-check", "--budget", "9999999", mark},
		{"memory-search", "--budget", "9999999", mark}, {"memory-search", "--budget", "9999999", "--deep", mark},
	} {
		out := munin(t, exitOK, args...)
		check(out)
		if args[0] != "memory-search" {
			wantContains(t, out, "缺口", "必要規則不完整", "先在副本驗證。")
		}
	}

	try := func(args ...string) string { // 結果由內容決定，只檢查文字
		var out bytes.Buffer
		run(args, &out, &out)
		return out.String()
	}

	// 寫入的錯誤訊息與讀取使用同一判定，而且不變更任何檔案。
	mine := []string{"--project", f.idA, "--basis", "requested"}
	zero := strings.Repeat("0", 64)
	for _, args := range [][]string{
		{"--id", "m-00000000000000ff", "--seen", zero, "--body", "新值"},
		{"--id", "m-0000000000010001", "--seen", zero, "--body", "新值"},
		{"--id", "m-0000000000009000", "--seen", zero, "--body", "新值"},
	} {
		check(remember(t, exitUsage, append(slices.Clone(mine), args...)...))
	}
	for _, args := range [][]string{nil, {"--id", "m-0000000000010001", "--seen", zero, "--discard"}, {"--id", "m-0000000000010001", "--seen", zero, "--accept"}} {
		check(try(append([]string{"memory-pending", "--project", f.idA}, args...)...))
	}
	for _, kind := range []string{"rule", "decision"} { // 同主題的新增：可以保存，但不能提到乙的檔案
		check(try(append([]string{"memory-write", "--kind", kind, "--title", "甲的新主題", "--body", "內容", "--source", "user:2026-01-06"}, mine...)...))
	}
}

// damaged 隨機寫壞一筆條目：在 JSON 的任意位置插入換行或空白行、欄位重複且其中一次為空、欄名打錯，以及引號換成全形或省略。
func damaged(r *rand.Rand, tag, title, body string) string {
	keys := []string{"id", "kind", "scope", "sources", "status", "level", "reason", "time"}
	values := map[string]string{"id": fmt.Sprintf(`"m-%016x"`, r.Uint64()), "kind": `"lesson"`, "scope": `["` + tag + `"]`, "sources": `["user:2026-01-05"]`,
		"status": `"active"`, "level": `"red"`, "reason": `"原因"`, "time": `"2026-01-06"`}
	var fields []string
	misspell := []float64{0, 0.2, 1}[r.IntN(3)]
	for _, key := range keys {
		name := key
		if r.Float64() < misspell {
			switch at := r.IntN(len(key)); r.IntN(4) {
			case 0:
				name = key[:at] + key[at+1:]
			case 1:
				name = key[:at] + "x" + key[at:]
			case 2:
				name = strings.ToUpper(key)
			default:
				name = "欄位"
			}
		}
		copies := 1
		if r.IntN(3) == 0 || key == "scope" && r.IntN(2) == 0 {
			copies = 2 + r.IntN(2)
		}
		empty := r.IntN(copies)
		for i := range copies {
			value := values[key]
			if copies > 1 && i == empty {
				value = map[byte]string{'[': "[]", '"': `""`}[value[0]]
			}
			fields = append(fields, `"`+name+`":`+value)
		}
	}
	text := "{" + strings.Join(fields, ",") + "}"
	switch r.IntN(4) {
	case 0:
		text = strings.ReplaceAll(text, `"`, "＂")
	case 1:
		text = strings.ReplaceAll(text, `"`, "")
	}
	runes := []rune(text)
	for range r.IntN(4) {
		at := 1 + r.IntN(len(runes)-1)
		gap := strings.Repeat([]string{"\n", "\r\n", "\n \t"}[r.IntN(3)], 1+r.IntN(3)) // 兩個以上就是空白行
		runes = slices.Insert(runes, at, []rune(gap)...)
	}
	shapes := slices.Sorted(maps.Keys(commentShapes))
	shape := commentShapes[shapes[r.IntN(len(shapes))]]
	if r.IntN(2) == 0 {
		shape = commentShapes["正確位置"]
	}
	return shape(title, "<!-- "+[]string{"munin", "munin", "mnuin", "記憶"}[r.IntN(4)]+" "+string(runes)+" -->", body+"\n")
}

// 限定範圍的條目不論怎麼寫壞，只能是範圍正確的條目或缺口。帳號、環境、AI 與領域靠條目的正式識別辨認。
func TestDamagedEntriesAreNeverServedAsGlobal(t *testing.T) {
	const seed, cases = 4, 20000
	f := newReadFixture(t)
	r := rand.New(rand.NewPCG(seed, 0))
	kept := 0
	for i := range cases {
		tag := []string{"project:" + f.idB, "project:" + f.idB, "account:" + f.idB, "environment:staging", "ai:other", "domain:video"}[i%6]
		text := damaged(r, tag, "乙案機密標題", "乙案機密正文。")
		document := memory.ParseDocument([]byte(text))
		entries := document.Entries()
		if !document.Broken() {
			kept++
			if len(entries) == 0 || !slices.Contains(entries[len(entries)-1].Scope, tag) {
				t.Fatalf("第 %d 種（%s）當成全域的內容：\n%s", i, tag, text)
			}
		}
		if i%6 == 0 && i < 3000 { // 其中 500 份經過實際的命令
			write(t, filepath.Join(f.library, "lessons", "red", "damaged", fmt.Sprintf("%d.md", i)), text)
		}
	}
	if kept == 0 || kept > cases/2 {
		t.Errorf("%d 種中有 %d 種仍是有效的條目，生成的範圍不對", cases, kept)
	}
	memoryAccess(t, exitOK, "--limit", "project:"+f.idB+"=isolated")
	for _, args := range [][]string{{"memory-read"}, {"memory-check", "--budget", "9999999", "乙案"}, {"memory-search", "--budget", "9999999", "--deep", "乙案機密"}} {
		wantLacks(t, munin(t, exitOK, args...), "乙案機密", f.idB)
	}
}

// 沒有被解析成有效條目的文字，正規化後含完整的正式專案識別時，從該專案之外一律讀不到，與其他文字、位置及寫法無關。
func TestTextNamingAProjectIsNeverServedElsewhere(t *testing.T) {
	const seed, cases = 4, 20000
	f := newReadFixture(t)
	r := rand.New(rand.NewPCG(seed, 1))
	pick := func(from ...string) string { return from[r.IntN(len(from))] }
	filler := func() string {
		var text strings.Builder
		for range r.IntN(6) {
			text.WriteString(pick("說明", "scope", "{", "}", "[", `"`, "'", ":", ",", "\n", "\n\n", "- ", "> ", "```\n", "# 標題\n", "### 標題\n", "<!-- ", " -->", "munin ", `\`, "|", "p-", "project", "0123", "&quot;", " "))
		}
		return text.String()
	}
	files := []string{"RULES.md", "MEMORY.md", "USER.md", "PREFERENCES.md", "lessons/red/x%d.md", "decisions/x%d.md", "preferences/x%d.md"}
	for i := range cases {
		var identity strings.Builder
		wide := r.IntN(4) == 0
		for _, c := range "project:" + f.idB {
			switch {
			case r.IntN(12) == 0:
				identity.WriteString(strings.Repeat(pick("\n", " ", "\r\n", "\u3000", "\u200b", "\t"), 1+r.IntN(3)))
			case c == ':' && r.IntN(3) == 0:
				identity.WriteString(pick(`"`, "'", " ", `\"`))
			}
			switch {
			case r.IntN(8) == 0:
				fmt.Fprintf(&identity, pick(`\u%04x`, `\u%04X`), c)
			case wide:
				identity.WriteRune(c - '!' + '！')
			case r.IntN(4) == 0:
				identity.WriteString(strings.ToUpper(string(c)))
			default:
				identity.WriteRune(c)
			}
		}
		text := "# 標題\n乙案機密。" + filler() + "\n" + identity.String() + filler() + "\n乙案機密。\n"
		if document := memory.ParseDocument([]byte(text)); !document.Broken() {
			t.Fatalf("第 %d 種當成手寫內容：\n%q", i, text)
		}
		if i < 500 {
			name := files[i%len(files)]
			if strings.Contains(name, "%d") {
				name = fmt.Sprintf(name, i)
			}
			f.add(t, name, "\n"+text)
		}
	}
	for _, args := range [][]string{{"memory-read", "--budget", "9999999"}, {"memory-check", "--budget", "9999999", "乙案"}, {"memory-search", "--budget", "9999999", "--deep", "乙案機密"}} {
		wantLacks(t, munin(t, exitOK, args...), "乙案機密", f.idB)
	}
}

// insertions 是可以夾在識別中的字元：每一個 Unicode 一般類別各取 n 個，另含未指定的碼位、未配對的代理碼位與常見的控制字元。
// 英數字會改變識別，因此除外，包含視為英數字的全形字元。
func insertions(r *rand.Rand, n int) map[string][]rune {
	all := map[string][]rune{"常見": []rune("\x00\b\t\n\x1b\x7f\u0081\\\"'/:-–#.漢\u0130\u212a\u200b\u3164\ufffd")}
	alike := func(c rune) bool {
		if c >= '！' && c <= '～' {
			c -= '！' - '!'
		}
		return c < 0x80 && (unicode.IsLetter(c) || unicode.IsDigit(c))
	}
	for _, name := range slices.Sorted(maps.Keys(unicode.Categories)) { // 固定順序，同一個種子才會得到同一批字元
		table := unicode.Categories[name]
		if len(name) != 2 || name == "LC" {
			continue
		}
		var in []rune
		for _, span := range table.R16 {
			for c := rune(span.Lo); c <= rune(span.Hi); c += rune(span.Stride) {
				in = append(in, c)
			}
		}
		for _, span := range table.R32 {
			for range n { // 範圍可能很大，只取樣
				in = append(in, rune(span.Lo)+rune(r.IntN(int((span.Hi-span.Lo)/span.Stride+1)))*rune(span.Stride))
			}
		}
		in = slices.DeleteFunc(in, alike)
		for range n {
			all[name] = append(all[name], in[r.IntN(len(in))])
		}
	}
	return all
}

// shortEscapes 是 JSON 的短跳脫。寫法不同但與 \uXXXX 等價，兩者的結果必須相同。
var shortEscapes = map[rune]string{'\b': `\b`, '\f': `\f`, '\n': `\n`, '\r': `\r`, '\t': `\t`, '/': `\/`, '\\': `\\`, '"': `\"`}

// 識別的任何一個位置夾入任何字元，直接寫出或以 JSON 跳脫，都仍認得出來。
func TestAnyCharacterInsideAnIdentityIsIgnored(t *testing.T) {
	f := newReadFixture(t)
	memoryAccess(t, exitOK, "--limit", "project:"+f.idB+"=isolated")
	r := rand.New(rand.NewPCG(4, 3))
	kinds := insertions(r, 4)
	if again := insertions(rand.New(rand.NewPCG(4, 3)), 4); !reflect.DeepEqual(kinds, again) {
		t.Fatal("同一個種子得到不同的字元")
	}
	for _, name := range []string{"Cc", "Cf", "Cn", "Co", "Cs", "Lu", "Mn", "Nd", "Pd", "Po", "So", "Zs"} {
		if len(kinds[name]) == 0 {
			t.Fatalf("沒有取到 %s", name)
		}
	}
	entry := func(id, scope string) string {
		return "\"id\":\"" + id + "\",\"knd\":\"lesson\",\"scop\":[\"" + scope + "\"],\"scop\":[],\"status\":\"active\",\"level\":\"red\"} -->\n乙案機密正文。\n"
	}
	forms := map[string]func(rune) string{
		"直接寫出": func(c rune) string { return string(c) },
		"跳脫": func(c rune) string {
			if c > 0xffff {
				high, low := utf16.EncodeRune(c)
				return fmt.Sprintf(`\u%04x\u%04x`, high, low)
			}
			return fmt.Sprintf(`\u%04x`, c)
		},
		"重複跳脫": func(c rune) string { return fmt.Sprintf(`\\u%04x`, c&0xffff) },
		"短跳脫":  func(c rune) string { return shortEscapes[c] },
	}
	n := 0
	for _, kind := range slices.Sorted(maps.Keys(kinds)) {
		for _, c := range kinds[kind] {
			for _, form := range slices.Sorted(maps.Keys(forms)) {
				write := forms[form]
				if kind == "Cs" && form == "直接寫出" || c > 0xffff && form == "重複跳脫" || write(c) == "" { // 前兩項不是有效的文字，或會變成別的字元
					continue
				}
				project, id := "project:"+f.idB, "m-0123456789abcdef"
				put := func(s string, at int) string { return s[:at] + write(c) + s[at:] }
				for at := 1; at < len(project); at++ {
					texts := map[string]string{
						"條目":  "## 乙案機密標題\n<!-- munin {" + entry(id, put(project, at)),
						"壞標題": "# 乙案機密標題\n<!-- mnuin {" + entry("x", put(project, at)),
						"文字":  "乙案機密 " + put(project, at) + "\n",
					}
					for _, place := range slices.Sorted(maps.Keys(texts)) {
						text := texts[place]
						n++
						if !memory.ParseDocument([]byte(text)).Broken() {
							t.Errorf("%s U+%04X %s，在第 %d 個字元之前（%s）沒有認出", kind, c, form, at, place)
						}
						if at%8 == 1 && place != "文字" {
							name := fmt.Sprintf("lessons/red/%d.md", n)
							if err := os.WriteFile(filepath.Join(f.library, filepath.FromSlash(name)), []byte(text), 0o600); err != nil {
								t.Fatal(err)
							}
						}
					}
				}
				for at := 1; at < len(id); at++ {
					n++
					if !memory.ParseDocument([]byte("# 標題\n<!-- mnuin {" + entry(put(id, at), "account:x"))).Broken() {
						t.Errorf("%s U+%04X %s，條目識別第 %d 個字元之前沒有認出", kind, c, form, at)
					}
				}
				if strings.ContainsRune(":,：，﹕︰∶꞉", c) { // 隔開 JSON 的不同字串，見 anyScope
					continue
				}
				for _, scope := range []string{"account:x", "environment:x", "ai:x", "domain:x"} {
					first, last := 0, strings.Index(scope, ":")+1
					if unicode.IsLetter(c) || unicode.IsNumber(c) { // 名稱前後接文字時是另一個詞
						first, last = 1, last-2
					}
					for at := first; at <= last; at++ { // 只有這一個範圍可以辨認
						n++
						if !memory.ParseDocument([]byte("# 標題\n{\"id\":\"" + id + "\",\"scop\":[\"" + put(scope, at) + "\"]}\n")).Broken() {
							t.Errorf("%s U+%04X %s，%s 的第 %d 個字元之前沒有認出", kind, c, form, scope, at)
						}
					}
				}
			}
		}
	}
	t.Logf("%d 個類別，共 %d 種", len(kinds), n)
	for _, args := range [][]string{{"memory-read"}, {"memory-check", "--budget", "9999999", "乙案"}, {"memory-search", "--budget", "9999999", "--deep", "乙案機密"}} {
		wantLacks(t, munin(t, exitOK, args...), "乙案機密", f.idB)
	}
}

// 限定範圍的紅燈寫壞欄名，範圍名稱又夾了 JSON 的跳脫時，不提供給範圍以外的對話。短跳脫與等價的 \uXXXX 成對測試。
func TestEscapesInScopeNamesNeverMakeAnEntryGlobal(t *testing.T) {
	f := newReadFixture(t)
	memoryAccess(t, exitOK, "--limit", "account:codex/x=isolated", "--limit", "project:"+f.idB+"=isolated")
	context := []string{"--account", "codex/y", "--ai", "claude", "--environment", environment.Current(), "--domain", "web", "--budget", "9999999"}
	n := 0
	add := func(key, scope, body string) {
		text := strings.Replace(lesson(0x1000+n, "red", "合成測項", scope, "受限測項 "+body), `"scope":`, `"`+key+`":`, 1)
		write(t, filepath.Join(f.library, "lessons", "red", fmt.Sprintf("x%d.md", n)), text)
	}
	add("scope", `"account:codex/y","ai:claude","environment:`+environment.Current()+`","domain:web"`, "對照")
	for _, scope := range []string{"account:codex/x", "environment:staging", "ai:other", "domain:video", "project:" + f.idB} {
		for _, key := range []string{"scope", "scop"} {
			for _, c := range slices.Sorted(maps.Keys(shortEscapes)) {
				for _, escape := range []string{shortEscapes[c], fmt.Sprintf(`\u%04x`, c)} {
					for at := 0; at <= strings.Index(scope, ":")+1; at++ {
						n++
						text := scope[:at] + escape + scope[at:]
						add(key, `"`+text+`"`, key+" "+text)
					}
				}
			}
		}
	}
	for _, args := range [][]string{append([]string{"memory-read"}, context...), append(append([]string{"memory-search"}, context...), "受限測項")} {
		var lines []string
		for _, line := range strings.Split(munin(t, exitOK, args...), "\n") {
			if strings.HasPrefix(line, "受限測項 ") {
				lines = append(lines, line)
			}
		}
		if len(lines) != 1 || !strings.HasSuffix(lines[0], "對照") { // 只有適用的那一筆
			t.Errorf("%s：%d 種寫法中提供了 %d 筆：\n%s", args[0], n, len(lines), strings.Join(lines[:min(len(lines), 20)], "\n"))
		}
	}
	t.Logf("%d 種寫法", n)
}

// 只是日期或編號時也會停供，缺口與拒絕寫入的訊息說明原因。照提示改寫後恢復，一般寫壞的條目不提。
func TestDatesTakenForIdentitiesAreExplained(t *testing.T) {
	const hint = "後面是日期或編號"
	for text, fixed := range map[string]string{
		`{"project":"p-2026-01-05 至 2026-01-06"}`:          `{"project":"p 2026-01-05 至 2026-01-06"}`,
		`{"id":"m-2026-01-05 至 2026-01-06","status":"ok"}`: `{"id":"m 2026-01-05 至 2026-01-06","status":"ok"}`,
		"Project: P-工單 2026/01/05 至 2026/01/06":            "Project: P 工單 2026/01/05 至 2026/01/06",
	} {
		f := newReadFixture(t)
		rules := func(text string) string {
			write(t, filepath.Join(f.library, "RULES.md"), "## 設定\n"+text+"\n\n## 部署\n部署前先備份\n")
			return munin(t, exitOK, "memory-read", "--budget", "2000")
		}
		save := func(code int, title, text string) string {
			return remember(t, code, append(preference(title, text), "--project", f.idA)...)
		}
		out := rules(text)
		wantContains(t, out, hint)
		wantLacks(t, out, "部署前先備份", text)
		wantContains(t, save(exitUsage, "設定範例", text), hint)
		out = rules(fixed)
		wantContains(t, out, "部署前先備份", fixed)
		wantLacks(t, out, "缺口")
		save(exitOK, "設定範例", fixed)
		wantLacks(t, rules("project:p-0123456789abcdef"), hint)
		wantLacks(t, save(exitUsage, "另一範例", "project:p-0123456789abcdef"), hint)
	}
}

// 條目的識別必須從 m 開始，名稱以 m 結尾而接上日期的一般 JSON 不算。
func TestOrdinaryNamesAreNotEntryIdentities(t *testing.T) {
	for _, text := range []string{
		`{"id":"item-20260105-20260106","status":"ok","tags":["domain:web"]}`, `{"id":"system-0123456789abcdef","kind":"job","status":"ok"}`,
		"狀態見 item-2026-01-05、2026-01-06，scope: a，status: b", "project: 甲，2026-01-05 至 2026-01-06", "執行 munin project-show 後使用 --project p-0123456789abcdef",
	} {
		if memory.ParseDocument([]byte("## 說明\n" + text + "\n")).Broken() {
			t.Errorf("誤認 %q", text)
		}
	}
}

// 與正式識別高度相似的字串：含有完整的識別就停供，也不能寫入；不完整或不是範圍的寫法照常提供。
func TestTextResemblingAProjectIdentity(t *testing.T) {
	for text, served := range map[string]bool{
		`{"scope":["project:p-0123456789abcdefa"]}`: false, `{"tags":["project:p-0123456789abcdef-example"]}`: false, "見 project:p-0123456789abcdef/docs/a.md": false,
		`{"scope":["project:p-0123456789abcde"]}`: true, `{"tags":["project:x-0123456789abcdef"]}`: true, `{"id":"p-0123456789abcdef"}`: true,
		"執行 munin memory-read --project p-0123456789abcdef": true, "見 project-overviews/p-0123456789abcdef.md": true, "project:p-x": true,
	} {
		f := newReadFixture(t)
		write(t, filepath.Join(f.library, "RULES.md"), "## 範例\n"+text+"\n\n## 部署\n部署前先備份\n")
		out := munin(t, exitOK, "memory-read", "--budget", "2000")
		if strings.Contains(out, "部署前先備份") != served || strings.Contains(out, text) != served || strings.Contains(out, "內容含專案的正式識別") == served {
			t.Errorf("%s：預期提供 %v：\n%s", text, served, out)
		}
		if !served { // 沒有註解可以移動，直接說明怎麼記錄識別
			wantContains(t, out, "只要記錄專案識別時，省略 project:，只寫 p- 開頭的部分", "project:p-x")
			wantLacks(t, out, "將註解移到")
		}
		args := append(preference("設定範例", text), "--project", f.idA)
		if served {
			remember(t, exitOK, args...)
		} else {
			wantContains(t, remember(t, exitUsage, args...), "適用範圍以外的專案識別", "請省略 project:，只寫 p- 開頭的部分")
		}
	}
}

// 界線之外：文字中已沒有可辨識的範圍，與使用者手寫的內容無從分辨，因此照常提供。
func TestTextWithoutEntryFieldsIsHandwritten(t *testing.T) {
	for name, comment := range map[string]string{
		"整個註解已刪除":   "",
		"說明文字":      "<!-- munin 共同規則，請勿刪除 -->",
		"平台標記":      "<!-- munin:begin -->",
		"含冒號的說明":    "<!-- munin: 使用說明 -->",
		"其他工具的註解":   `<!-- prettier {"id":"x"} -->`,
		"提到欄位名稱":    "<!-- munin 的 scope 與 kind 說明見文件 -->",
		"形似字母而沒有欄位": "<!-- mun\u0456n -->",
		"連結與清單":     `[說明](project:x) - ["a", "b"]`,
		"跳脫後的範例":    `&lt;!-- munin {&quot;id&quot;:&quot;m-1&quot;,&quot;scope&quot;:[&quot;project:x&quot;]} -->`,
	} {
		for position, text := range map[string]string{
			"檔案開頭": "# 共同規則\n" + comment + "\n先說結論\n\n## 部署\n部署前先備份\n",
			"標題之下": "## 共同規則\n" + comment + "\n先說結論\n\n## 部署\n部署前先備份\n",
		} {
			t.Run(name+"／"+position, func(t *testing.T) {
				f := newReadFixture(t)
				write(t, filepath.Join(f.library, "RULES.md"), text)
				out := munin(t, exitOK, "memory-read")
				wantContains(t, out, "先說結論", "部署前先備份")
				wantLacks(t, out, "缺口")
			})
		}
	}
}

// 缺口要讓使用者知道哪裡錯、影響多少與怎麼改，但不引用原文。
func TestCommentGapsExplainHowToFix(t *testing.T) {
	example := "<!-- munin {\"id\":\"m-1\",\"scope\":[\"project:x\"]} -->"
	escape := strings.NewReplacer("<", "&lt;", `"`, "&quot;").Replace
	good := item(0x61, "合法條目", "rule", `"global"`, "active", "", "合法正文。")
	for _, c := range []struct {
		name, text string
		want       []string
		lacks      []string
		fixed      string
	}{
		{"格式無法解析", "## 甲乙丙\n<!-- munin {\"id\":} -->\n壞掉的正文\n",
			[]string{"條目註解無法解析，內容未提供"}, []string{"不在二級標題", "範例還是", "段內容"}, ""},
		{"位置不對且影響後續", "前言\n" + example + "\n\n" + good + "## 無關規則\n無關正文\n\n## 無關規則二\n無關正文\n",
			[]string{"條目註解不在二級標題的下一行，內容未提供", "之後沒有註解的 2 段內容", "合法正文。"}, []string{"無關正文", "範例還是"},
			"前言\n" + escape(example) + "\n\n" + good + "## 無關規則\n無關正文\n"},
		{"正文引用範例", strings.TrimSpace(good) + "\n```\n" + example + "\n```\n",
			[]string{"條目自己的註解正確，但標題或正文另有條目註解", "&lt;", "&quot;"}, []string{"不在二級標題", "無法解析", "合法正文。"},
			strings.TrimSpace(good) + "\n```\n" + escape(example) + "\n```\n無關正文\n"},
		{"多處", "# 甲乙丙\n" + example + "\n\n# 丁\n\n## 壞一\n<!-- munin {\"id\":} -->\n\n## 壞二\n<!-- munin {\"id\":} -->\n",
			[]string{"條目註解無法解析（2 段）", "不在二級標題的下一行"}, nil, ""},
		{"同一段有兩個", "## 甲乙丙\n正文\n" + example + "\n說明\n" + example + "\n",
			[]string{"條目註解不在二級標題的下一行，內容未提供"}, []string{"（2 段）"}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newReadFixture(t)
			write(t, filepath.Join(f.library, "RULES.md"), c.text)
			out := munin(t, exitOK, "memory-read", "--budget", "2000")
			wantContains(t, out, append(c.want, "RULES.md：", "請使用者開啟檔案")...)
			wantLacks(t, out, append(c.lacks, "project:x", "甲乙丙", "m-1")...)
			if c.fixed != "" { // 照提示改寫範例後恢復
				write(t, filepath.Join(f.library, "RULES.md"), c.fixed)
				out = munin(t, exitOK, "memory-read", "--budget", "2000")
				wantContains(t, out, "合法正文。", "無關正文")
				wantLacks(t, out, "缺口")
			}
		})
	}
}

// 範例用任何一種引號時，照提示改寫 <、所有引號與專案識別之後都恢復提供。
func TestEscapedExamplesAreServedAgain(t *testing.T) {
	escape := strings.NewReplacer("<", "&lt;", `"`, "&quot;", "'", "&#39;", "“", "&ldquo;", "”", "&rdquo;", "‘", "&lsquo;", "’", "&rsquo;", "＂", "&quot;", "＇", "&#39;", "p-0123456789abcdef", "p-x").Replace
	for _, quotes := range []string{`""`, "''", "“”", "‘’", "＂＂", "＇＇"} {
		open, end, _ := strings.Cut(quotes, string([]rune(quotes)[1]))
		if end == "" {
			end = string([]rune(quotes)[1])
		}
		if open == "" {
			open = end
		}
		q := func(s string) string { return open + s + end }
		example := "<!-- munin {" + q("id") + ":" + q("m-0123456789abcdef") + "," + q("kind") + ":" + q("rule") + "," + q("scope") + ":[" + q("project:p-0123456789abcdef") + "]} -->"
		f := newReadFixture(t)
		text := func(example string) string {
			return "## 格式說明\n範例如下\n" + example + "\n\n## 部署\n部署前先備份\n"
		}
		write(t, filepath.Join(f.library, "RULES.md"), text(example))
		out := munin(t, exitOK, "memory-read", "--budget", "2000")
		wantContains(t, out, "缺口", "所有引號", "單引號與彎引號", "專案識別改成 project:p-x")
		wantLacks(t, out, "部署前先備份")
		write(t, filepath.Join(f.library, "RULES.md"), text(escape(example)))
		out = munin(t, exitOK, "memory-read", "--budget", "2000")
		wantContains(t, out, "範例如下", "部署前先備份")
		wantLacks(t, out, "缺口")
	}
}

var titleList = regexp.MustCompile(`munin memory-search --continue ([g-v]{8}:\d+)`)

// 一般 JSON 與設定片段。它們也有 scope、id 這類欄位或以 project: 開頭的文字，但不是條目，不能停供。
var ordinaryJSON = map[string]string{
	"建置腳本":           `{"scripts":["project:build","test"]}`,
	"標籤":             `{"tags":["domain:example"]}`,
	"權限範圍":           `{"scopes": ["project:read"]}`,
	"權限動作":           `{"Action": ["account:GetContactInformation"]}`,
	"環境標籤":           `{"tags": ["environment:prod"]}`,
	"名為 munin 的服務":   `{"name":"munin","status":"ok"}`,
	"munin 的服務清單":    `{"services":{"munin":{"id":"munin","status":"up","scope":["account:read"]}}}`,
	"package.json":   "{\n  \"name\": \"munin\",\n  \"version\": \"1.0.0\",\n  \"scripts\": {\n    \"project:build\": \"tsc -p .\",\n    \"ai:eval\": \"node eval.js\"\n  },\n  \"keywords\": [\"domain:web\", \"ai:agent\"]\n}",
	"雲端權限政策":         "{\n  \"Version\": \"2012-10-17\",\n  \"Statement\": [{\n    \"Sid\": \"ReadAccount\",\n    \"Effect\": \"Allow\",\n    \"Action\": [\"account:GetAccountInformation\", \"project:ListProjects\"],\n    \"Resource\": \"*\"\n  }]\n}",
	"授權回應":           `{"id": 42, "scope": ["project:read", "account:write"], "status": "active"}`,
	"權杖的範圍字串":        `{"scope":"project:read account:write","expires_in":3600}`,
	"議題標籤":           `{"id":17,"labels":["project:munin","environment:staging","domain:auth"],"status":"open"}`,
	"監控標籤":           `{"tags":["project:web","env:prod","ai:claude"],"status":"ok","sources":["statsd"]}`,
	"資料來源":           `{"id":"feed","sources":["domain:example.com"],"status":"ok"}`,
	"叢集資源":           `{"kind":"ClusterRole","metadata":{"id":"viewer","scope":"project:read"},"status":"active"}`,
	"安全性規則":          `{"kind":"rule","id":"no-eval","status":"enabled","sources":["eslint"]}`,
	"YAML 的 CI 設定":   "jobs:\n  build:\n    environment: {name: \"prod\", url: \"https://example.invalid\"}\n    tags: [\"project:web\", 'environment:ci']\n    if: \"github.ref == 'main'\"",
	"GitHub Actions": "on: {push: {branches: [\"main\"]}}\npermissions: {\"contents\": \"read\"}\nenv: {\"scope\": \"project:deploy\"}",
	"TOML 設定":        "[munin]\nid = \"local\"\nscope = [\"project:read\"]",
	"元件標記":           `<Munin {...{"id":"x","status":"ok"}} />`,
	"JSON 的跳脫":       `{"path":"lib\\\\project\\\\ai","text":"\u0070roject:build","glob":"src\/**"}`,
	"單引號":            `{'tags': ['domain:example'], 'scope': ['project:read']}`,
	"多行的陣列":          "{\n  \"projects\": [\n    \"project:alpha\",\n    \"project:beta\"\n  ]\n}",
	"事件紀錄":           `{"kind":"history","items":["project:created","account:closed"]}`,
	"專案的正式識別不完整":     `{"scope":["project:p-1234"],"id":"m-12"}`,
}

// 一般 JSON 不論放在哪裡都照常提供，不影響後面的內容，也能寫進記憶。
func TestOrdinaryJSONIsNotAnEntryComment(t *testing.T) {
	for _, name := range slices.Sorted(maps.Keys(ordinaryJSON)) {
		sample := ordinaryJSON[name]
		for position, format := range map[string]string{
			"程式碼區塊": "## 範例\n```json\n%s\n```\n", "一級標題下": "# 範例\n%s\n\n", "標題的下一行": "## 範例\n%s\n", "檔案開頭": "%s\n\n",
			"引用": "## 範例\n> %s\n", "一般註解": "## 範例\n<!-- %s -->\n", "條目的正文": strings.TrimSpace(item(0x70, "範例", "rule", `"global"`, "active", "", "")) + "\n%s\n",
		} {
			t.Run(name+"／"+position, func(t *testing.T) {
				f := newReadFixture(t)
				write(t, filepath.Join(f.library, "RULES.md"), fmt.Sprintf(format, sample)+"\n## 部署\n部署前先備份\n")
				out := munin(t, exitOK, "memory-read", "--budget", "2000")
				wantContains(t, out, strings.Split(sample, "\n")[0], "部署前先備份")
				wantLacks(t, out, "缺口")
			})
		}
		t.Run(name+"／寫入", func(t *testing.T) {
			f := newReadFixture(t)
			out := remember(t, exitOK, append(preference("設定範例", "說明：\n"+sample), "--project", f.idA)...)
			wantContains(t, out, "已保存")
			wantContains(t, munin(t, exitOK, "memory-search", "設定範例"), strings.Split(sample, "\n")[0])
		})
	}
}

var omitted = regexp.MustCompile(`另有 \d+ 筆未載入，`)

// untitled 是同樣筆數、但一個標題都沒有列出時的補讀說明。
func untitled(out string) string {
	count := omitted.FindString(out)
	if count == "" {
		return ""
	}
	when := "需要時"
	if strings.Contains(out, "其中含共同規則") {
		when = "其中含共同規則，高風險操作前先"
	}
	return "\n" + count + when + "以 munin memory-search --continue ghijklmn:0 列出標題\n"
}

// followTitles 照輸出的命令續讀標題清單到沒有提示為止，args 為初載使用的參數。
func followTitles(t *testing.T, out string, args ...string) string {
	t.Helper()
	all := []string{out}
	for {
		next := titleList.FindStringSubmatch(out)
		if next == nil {
			return strings.Join(all, "")
		}
		if len(all) > 200 {
			t.Fatal("標題清單沒有結束")
		}
		out = munin(t, exitOK, append(append([]string{"memory-search"}, args...), "--continue", next[1])...)
		if !slices.Contains(args, "--budget") && memory.EstimateTokens(out) > memory.LookupBudget {
			t.Fatalf("標題清單估算 %d", memory.EstimateTokens(out))
		}
		wantContains(t, out, "常駐內容的標題")
		all = append(all, out)
	}
}

// 常駐內容再多、標題再長，初載都不超過額度加上紅燈，概覽與規則的正文不讓位，而且照提示能取得每一個標題。
func TestBackgroundIsBoundedAndComplete(t *testing.T) {
	f := newReadFixture(t)
	const project = fixedProject
	f.fixedOverview(t, project, "甲簡介", "甲進度")
	inside := `"project:` + project + `"`
	write(t, filepath.Join(f.library, "RULES.md"), item(2, "甲的限制", "rule", inside, "active", "", "甲只支援單機。"))
	t.Chdir(f.home)
	reds := filepath.Join(f.library, "lessons", "red", "data.md")
	red := lesson(4, "red", "不改正式資料", `"global"`, "先在副本驗證。")
	read := func(project string) string { return munin(t, exitOK, "memory-read", "--project", project) }

	const none = ""
	many := red
	for i := range 6 {
		many += lesson(0x40+i, "red", fmt.Sprintf("紅燈%d號", i), `"global"`, strings.Repeat("禁止直接覆寫正式資料。", 12))
	}

	for _, n := range []int{0, 5, 20, 30, 100, 1000, 10000} {
		for _, length := range []int{0, 40, 200} {
			if n*length > 400000 { // 200 字的標題測到 1,000 筆，10,000 筆測到 40 字
				continue
			}
			titles := []string{"回覆語言"}
			var text strings.Builder
			for i := range n { // 日期較新，都排在回覆語言之前
				title := fmt.Sprintf("偏好%d號%s", i, strings.Repeat("長", length))
				titles = append(titles, title)
				if i%2 == 0 {
					text.WriteString(strings.Replace(item(0x1000+i, title, "preference", `"global"`, "active", "", strings.Repeat("內容", 15)), "2026-01-05", "2026-02-05", 1))
				} else {
					fmt.Fprintf(&text, "## %s\n手寫內容\n\n", title)
				}
			}
			write(t, filepath.Join(f.library, "PREFERENCES.md"), item(1, "回覆語言", "preference", `"global"`, "active", "", "使用繁體中文回覆。")+text.String())
			for _, c := range []struct {
				name, reds, project string
			}{
				{"沒有紅燈", none, project}, {"有紅燈", red, project},
				{"沒有紅燈、規則與概覽", none, "none"}, {"有紅燈，沒有規則與概覽", red, "none"}, {"很多紅燈", many, project}, {"很多紅燈，沒有規則與概覽", many, "none"},
			} {
				if c.reds == many && n > 100 {
					continue
				}
				if n == 10000 && (c.reds == red) == (c.project == "none") { // 筆數最多時只測兩種組合，紅燈、規則與概覽的有無各一次
					continue
				}
				write(t, reds, c.reds)
				out := read(c.project)
				// 正式的上限：日常額度，或沒有標題時的標頭與補讀說明、紅燈、再加上 60，取較大者。
				parts := strings.Split(out, "\n\n")
				frame := parts[0] + "\n" + untitled(out)
				for _, part := range parts {
					if strings.HasPrefix(part, "[紅燈] ") {
						frame += "\n" + part + "\n"
					}
				}
				limit := max(memory.BackgroundBudget, memory.EstimateTokens(frame)+60)
				if got := memory.EstimateTokens(out); got > limit {
					t.Errorf("%d 筆、標題加長 %d、%s：初載估算 %d，超過 %d：\n%.1500s", n, length, c.name, got, limit, out)
				}
				if c.reds != none {
					wantContains(t, out, "先在副本驗證。")
				}
				if c.project == project && c.reds != many { // 紅燈用完額度時，規則改由補讀說明指出
					wantContains(t, out, "甲只支援單機。", "甲簡介", "甲進度")
				}
				args := []string{"--project", c.project}
				if n*(length+6) > 25000 { // 只為縮短測試，分頁方式與日常額度相同
					args = append(args, "--budget", "500000")
				}
				listed := map[string]bool{}
				for _, line := range strings.FieldsFunc(followTitles(t, out, args...), func(c rune) bool { return strings.ContainsRune("\n、：", c) }) {
					listed[strings.TrimPrefix(line, "[偏好] ")] = true
				}
				missing := slices.DeleteFunc(slices.Clone(titles), func(title string) bool { return listed[title] })
				if len(missing) > 0 {
					t.Errorf("%d 筆、標題加長 %d、%s：補讀後仍缺 %d 個標題，例如 %.60s", n, length, c.name, len(missing), missing[0])
				}
			}
		}
	}
}

// 前面的規則放不下全文時，不可用標題讓出的額度節錄它，而擠掉原本放得下的規則。
func TestShortRuleIsNotDisplacedByALongerOne(t *testing.T) {
	f := newReadFixture(t)
	t.Chdir(f.home) // 專案識別隨機，會影響估算
	f.add(t, "lessons/red/data.md", lesson(5, "red", "不刪除備份", `"global"`, strings.Repeat("刪除前先詢問。", 8)))
	write(t, filepath.Join(f.library, "RULES.md"), item(0x20, "長規則", "rule", `"global"`, "active", "", strings.Repeat("規", 700))+item(0x21, "短規則", "rule", `"global"`, "active", "", "短規則正文。"))
	for i := range 40 {
		f.add(t, "PREFERENCES.md", item(100+i, fmt.Sprintf("偏好%d號有很長的常駐標題", i), "preference", `"global"`, "active", "", "內容"))
	}
	wantContains(t, munin(t, exitOK, "memory-read", "--project", "none"), "短規則正文。", "其中含共同規則")
}

// 訊息提到的其他檔案都經過同一判定：內容屬於甲或全域、但檔名含乙識別時，只說固定的分類。
func TestMessagesNeverNameIsolatedProjects(t *testing.T) {
	f := newReadFixture(t)
	const pem = "-----BEGIN " + "RSA PRIVATE KEY-----\n合成\n"
	inA := `"project:` + f.idA + `"`
	dir := "decisions/" + f.idB + "/"
	f.add(t, dir+"a.md", item(0x31, "共用決策", "decision", inA, "active", "", "原本的內容。"))
	f.add(t, dir+"b.md", item(0x32, "候選決策", "decision", inA, "pending", "", "候選的內容。"))
	f.add(t, dir+"c.md", item(0x33, "重複識別", "decision", inA, "active", "", "第一份。"))
	f.add(t, dir+"d.md", item(0x33, "重複識別二", "decision", inA, "active", "", "第二份。"))
	f.add(t, "private/"+dir+"e.md", item(0x34, "本機決策", "decision", inA, "active", "", "本機的內容。"))
	f.add(t, dir+"f.md", "沒有標題的手寫內容\n")
	f.add(t, dir+"g.md", item(0x35, "含標記", "decision", inA, "active", "", "正文\n"+pem))
	f.add(t, dir+"h.md", item(0x36, "含標記的候選", "decision", inA, "pending", "", "正文\n"+pem))
	f.add(t, dir+"i.md", item(0x37, "壞掉的註解", "decision", inA, "active", "", "正文\n<!-- munin {} -->"))
	f.add(t, dir+"j.md", item(0x38, "含憑證", "rule", inA, "active", "", "password=Synth3tic-Value-998877"))
	f.add(t, "history/"+f.idB+".md", item(0x39, "舊決策", "history", inA, "active", "", "舊的內容。"))
	memoryAccess(t, exitOK, "--limit", "project:"+f.idB+"=isolated")
	zero := strings.Repeat("0", 64)
	write := func(args ...string) []string {
		return append([]string{"memory-write", "--project", f.idA, "--basis", "requested"}, args...)
	}
	add := func(title, body string, args ...string) []string {
		return write(append([]string{"--kind", "decision", "--scope", "project:" + f.idA, "--source", "user:2026-01-06", "--title", title, "--body", body}, args...)...)
	}
	pending := func(args ...string) []string { return append([]string{"memory-pending", "--project", f.idA}, args...) }
	version := regexp.MustCompile(`[0-9a-f]{64}`).FindString(munin(t, exitOK, "memory-search", "共用決策"))
	seen := map[string]bool{}
	for _, args := range [][]string{
		{"memory-read", "--budget", "5000"}, {"memory-check", "--budget", "5000", "決策"}, {"memory-search", "--budget", "5000", "決策"},
		{"memory-search", "--budget", "5000", "手寫內容"}, {"memory-search", "--budget", "5000", "--deep", "決策"},
		pending(), pending("--id", "m-0000000000000032", "--seen", zero, "--accept"), pending("--id", "m-0000000000000036", "--seen", zero, "--accept"),
		pending("--id", "m-0000000000000036", "--seen", zero, "--discard"), pending("--id", "m-0000000000000033", "--seen", zero, "--discard"),
		add("共用決策", "不同的內容。"), add("共用決策", "原本的內容。"), add("本機決策", "不同的內容。"), add("另一個標題", "原本的內容。"),
		add("本機決策", "不同的內容。", "--confirm"), add("共用決策", "原本的內容。", "--private", "--confirm"),
		write("--id", "m-0000000000000031", "--seen", zero, "--body", "新值"), write("--id", "m-0000000000000031", "--seen", version, "--title", "本機決策"),
		write("--id", "m-0000000000000033", "--seen", zero, "--body", "新值"), write("--id", "m-0000000000000035", "--seen", zero, "--body", "新值"),
		write("--id", "m-0000000000000037", "--seen", zero, "--body", "新值"), write("--id", "m-0000000000000038", "--seen", zero, "--title", "新值"),
		write("--id", "m-00000000000000ff", "--seen", zero, "--body", "新值"),
		{"project-show"}, {"project-update", "--progress", "新進度"},
	} {
		var out bytes.Buffer
		run(args, &out, &out)
		if strings.Contains(strings.ToLower(out.String()), f.idB) {
			t.Errorf("munin %v 列出乙的識別：\n%s", args, out.String())
		}
		for _, part := range []string{"（decisions）", "檔案 decisions", "：decisions", "private/decisions", "檔案 history", "沒有標題的手寫內容"} {
			seen[part] = seen[part] || strings.Contains(out.String(), part)
		}
	}
	for part, ok := range seen { // 確認真的走到會列出位置的訊息
		if !ok {
			t.Errorf("沒有任何輸出含 %q", part)
		}
	}
}

// 續讀標題清單時重新套用授權與適用範圍，內容或參數不同時不接續舊的位置。
func TestTitleListFollowsAccessAndChanges(t *testing.T) {
	f := newReadFixture(t)
	for i := range 80 {
		scope := []string{`"global"`, `"project:` + f.idA + `"`, `"project:` + f.idB + `"`}[i%3]
		f.add(t, "PREFERENCES.md", item(100+i, fmt.Sprintf("%s偏好%d號的標題"+strings.Repeat("長", 12), []string{"共同", "甲案", "乙案"}[i%3], i), "preference", scope, "active", "", "內容"))
	}
	start := func(out string) string {
		t.Helper()
		next := titleList.FindStringSubmatch(out)
		if next == nil {
			t.Fatalf("沒有續讀命令：\n%s", out)
		}
		return strings.Split(next[1], ":")[0] + ":0"
	}
	next := start(munin(t, exitOK, "memory-read"))
	wantContains(t, munin(t, exitOK, "memory-search", "--continue", next), "共同偏好0號", "甲案偏好1號")
	all := followTitles(t, munin(t, exitOK, "memory-read"))
	wantContains(t, all, "共同偏好78號", "甲案偏好79號")
	wantLacks(t, all, "乙案")

	const restart = "沒有可續讀的標題"
	t.Chdir(f.b) // 同一個命令在另一個專案不能取得甲的標題
	out := munin(t, exitOK, "memory-search", "--continue", next)
	wantContains(t, out, restart, "memory-read")
	wantLacks(t, out, "甲案", "共同偏好")
	t.Chdir(f.a)
	f.add(t, "PREFERENCES.md", item(300, "新增的標題", "preference", `"global"`, "active", "", "內容"))
	wantContains(t, munin(t, exitOK, "memory-search", "--continue", next), restart)
	next = start(munin(t, exitOK, "memory-read"))
	wantContains(t, munin(t, exitOK, "memory-search", "--budget", "1", "--continue", next), "（第 1–1 筆，共 58 筆）", "其餘 57 筆的標題") // 額度再小也有進展
	wantContains(t, munin(t, exitOK, "memory-search", "--continue", strings.TrimSuffix(next, "0")+"9999"), restart)
	memoryAccess(t, exitOK, "--limit", "project:"+f.idA+"=isolated")
	t.Chdir(f.b)
	wantLacks(t, followTitles(t, munin(t, exitOK, "memory-read")), "甲案")
}

// 無法讀取的檔案沒有內容可以核對範圍，錯誤訊息只能依位置與授權決定說到哪一層。
func TestUnreadableFilesDoNotNameIsolatedProjects(t *testing.T) {
	f := newReadFixture(t)
	commands := func() [][]string {
		return [][]string{
			{"memory-read"}, {"memory-search", "內容"}, {"memory-pending", "--project", f.idA}, {"project-show"}, {"project-update", "--progress", "新進度"},
			append([]string{"memory-write", "--project", f.idA}, preference("新主題", "內容")...),
		}
	}
	for _, name := range []string{"project-overviews/" + f.idB + ".md", "lessons/red/" + f.idB + "/a.md"} {
		path := filepath.Join(f.library, filepath.FromSlash(name))
		f.add(t, name, "## 標題\n內容\n")
		if err := os.Chmod(path, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(path, 0o600) })
		if _, err := os.ReadFile(path); err == nil {
			t.Skip("這個環境的權限設定擋不住讀取")
		}
		all := ""
		for _, args := range commands() {
			var out bytes.Buffer
			run(args, &out, &out)
			all += out.String()
		}
		wantContains(t, all, "無法讀取", filepath.Base(path)) // 沒有隔離對象時說出檔案，方便修正
		memoryAccess(t, exitOK, "--limit", "project:"+f.idB+"=isolated")
		all = ""
		for _, args := range commands() {
			var out bytes.Buffer
			run(args, &out, &out)
			all += out.String()
		}
		if strings.HasPrefix(name, "project-overviews/") {
			// 概覽讀不到時無法辨識這次對話的專案，設有隔離對象就整個拒絕（存取範圍的規則），訊息只有固定文字。
			wantContains(t, all, "無法辨識這次對話的專案")
		} else {
			wantContains(t, all, "無法讀取")
		}
		wantLacks(t, all, f.idB)
		memoryAccess(t, exitOK, "--limit", "project:"+f.idB+"=read-write", "--confirm")
		os.Chmod(path, 0o600)
		os.Remove(path)
	}
}
