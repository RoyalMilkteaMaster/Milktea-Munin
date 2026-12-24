package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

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
	add := func(shape, open, gap, word string, convert func(string) string) {
		n++
		scope := []string{`"project:` + f.idB + `"`, `"global","project:` + f.idB + `"`}[n%2]
		entry := lesson(0x10000+n, "red", mark+"標題", scope, "")
		_, content, _ := strings.Cut(entry, "munin ")
		content, _, _ = strings.Cut(content, " -->")
		text := commentShapes[shape](mark+"標題", open+gap+word+gap+convert(content)+" -->", mark+"正文。\n")
		name := fmt.Sprintf(places[n%len(places)], n)
		write(t, filepath.Join(f.library, filepath.FromSlash(name)), text)

		// 每一份檔案各自成立：不是缺口，就是範圍正確的條目。
		document := memory.ParseDocument([]byte(text))
		if entries := document.Entries(); !document.Broken() && (len(entries) == 0 || !slices.Contains(entries[len(entries)-1].Scope, "project:"+f.idB)) {
			t.Errorf("%s %q 當成手寫內容：\n%s", shape, open+gap+word+gap, text)
		}
	}
	same := func(s string) string { return s }
	for shape := range commentShapes {
		for _, gap := range commentGaps {
			add(shape, "<!--", gap, "munin", same)
		}
		for _, convert := range commentJSON {
			add(shape, "<!--", " ", "munin", convert)
		}
		for i, open := range commentOpens {
			for j, word := range commentWords {
				add(shape, open, commentGaps[(i*7+j*3)%len(commentGaps)], word, commentJSON[(i+j)%len(commentJSON)])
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
			[]string{"條目註解無法解析（2 處）", "不在二級標題的下一行"}, nil, ""},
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

var titleList = regexp.MustCompile(`munin memory-search --continue ([g-v]{8}:\d+)`)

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
	const project = "p-0123456789abcdef" // 固定識別與版本，結果每次相同
	overview := filepath.Join(f.library, "project-overviews", f.idA+".md")
	data, err := os.ReadFile(overview)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(f.library, "project-overviews", project+".md"), strings.ReplaceAll(string(data), f.idA, project))
	inside := `"project:` + project + `"`
	write(t, filepath.Join(f.library, "RULES.md"), item(2, "甲的限制", "rule", inside, "active", "", "甲只支援單機。"))
	t.Chdir(f.home)
	reds := filepath.Join(f.library, "lessons", "red", "data.md")
	red := lesson(4, "red", "不改正式資料", `"global"`, "先在副本驗證。")
	read := func(project string) string { return munin(t, exitOK, "memory-read", "--project", project) }

	const none = ""
	write(t, reds, none)
	plain := memory.EstimateTokens(read("none"))
	write(t, reds, red)
	redCost := memory.EstimateTokens(read("none")) - plain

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
				limit               int
			}{
				{"沒有紅燈", none, project, memory.BackgroundBudget}, {"有紅燈", red, project, memory.BackgroundBudget + redCost},
				{"沒有紅燈、規則與概覽", none, "none", memory.BackgroundBudget}, {"有紅燈，沒有規則與概覽", red, "none", memory.BackgroundBudget + redCost},
			} {
				if n == 10000 && (c.reds == red) == (c.project == "none") { // 筆數最多時只測兩種組合，紅燈、規則與概覽的有無各一次
					continue
				}
				write(t, reds, c.reds)
				out := read(c.project)
				if got := memory.EstimateTokens(out); got > c.limit {
					t.Errorf("%d 筆、標題加長 %d、%s：初載估算 %d，超過 %d：\n%.1500s", n, length, c.name, got, c.limit, out)
				}
				if c.reds == red {
					wantContains(t, out, "先在副本驗證。")
				}
				if c.project == project {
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
	write(t, filepath.Join(f.library, "RULES.md"), item(0x20, "長規則", "rule", `"global"`, "active", "", strings.Repeat("規", 90))+item(0x21, "短規則", "rule", `"global"`, "active", "", "短規則正文。"))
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
		f.add(t, "PREFERENCES.md", item(100+i, fmt.Sprintf("%s偏好%d號的標題", []string{"共同", "甲案", "乙案"}[i%3], i), "preference", scope, "active", "", "內容"))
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
		wantContains(t, all, "無法讀取")
		wantLacks(t, all, f.idB)
		memoryAccess(t, exitOK, "--limit", "project:"+f.idB+"=read-write", "--confirm")
		os.Chmod(path, 0o600)
		os.Remove(path)
	}
}
