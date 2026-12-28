// Package syncforms 讓解析結果與雙設備同步的測試使用完全相同的合成檔案。
package syncforms

import "strings"

const Project = "project:p-00000000000000aa"

func CrossComment(heading string) string {
	return "## damaged\n<!-- munin {\n" + heading + "\n\"scope\":[\"" + Project + "\"]} -->\nSYNTHETIC_CROSS\n"
}

type Form struct {
	Name, Version string
	Stray         bool // 整份檔案有無法對應的識別註解
	FileOnly      bool // 隔離範圍只在無法對應的註解，條目本身可引用
	Isolated      bool // 條目本身的範圍或來源受限
	PrivateCopy   bool // 整份檔案與 private/ 的非 Markdown 檔相同
	Second        bool // 同一個檔案的第二筆條目 m-0c12 受限，第一筆可引用
}

// Link 是 decisions/b.md 為符號連結的一種情形。Links 是同一個版本中每個連結的路徑與內容，Files 是其中的一般檔案。
// Target 是解開之後的實際位置，空字串表示它視為本機限定；Blocked 表示以 file:decisions/b.md 為來源的內容不同步。
type Link struct {
	Name    string
	Links   map[string]string
	Files   map[string]string
	Target  string
	Blocked bool
}

func Links() []Link {
	entry := func(id, scope, body string) string {
		return "## 目標\n" + `<!-- munin {"id":"` + id + `","kind":"decision","scope":["` + scope + `"],"sources":["user:2026-01-05"],"status":"active"} -->` + "\n" + body + "\n"
	}
	real := map[string]string{"topics/real.md": entry("m-0c20", Project, "SYNTHETIC_REAL")}
	plain := map[string]string{"topics/plain.md": entry("m-0c21", "global", "SYNTHETIC_PLAIN")}
	return []Link{
		{Name: "指向庫內受限的檔案", Links: map[string]string{"decisions/b.md": "../topics/real.md"}, Files: real, Target: "topics/real.md", Blocked: true},
		{Name: "指向庫內一般的檔案", Links: map[string]string{"decisions/b.md": "../topics/plain.md"}, Files: plain, Target: "topics/plain.md"},
		{Name: "連結鏈", Links: map[string]string{"decisions/b.md": "mid.md", "decisions/mid.md": "../topics/real.md"}, Files: real, Target: "topics/real.md", Blocked: true},
		{Name: "連結鏈指向一般的檔案", Links: map[string]string{"decisions/b.md": "mid.md", "decisions/mid.md": "../topics/plain.md"}, Files: plain, Target: "topics/plain.md"},
		{Name: "失效的連結", Links: map[string]string{"decisions/b.md": "../topics/none.md"}, Blocked: true},
		{Name: "指向庫外", Links: map[string]string{"decisions/b.md": "../../outside.md"}, Blocked: true},
	}
}

func All() []Form {
	entry := func(body string) string {
		return "## 乙\n" + `<!-- munin {"id":"m-0c01","kind":"decision","scope":["global"],"sources":["user:2026-01-05"],"status":"active"} -->` + "\n" + body + "\n"
	}
	base := entry("SYNTHETIC_M")
	fence := entry("```md\n## ALPHA\nSYNTHETIC_M\n```")
	comment := `<!-- munin {"scope":["` + Project + `"]} -->`
	isolated := strings.Replace(base, "global", Project, 1)
	return []Form{
		{Name: "一般段落", Version: entry("SYNTHETIC_M\n第二行")},
		{Name: "反引號圍欄，有語言，裡面有標題行", Version: fence},
		{Name: "反引號圍欄，沒有語言", Version: entry("```\n## ALPHA\nSYNTHETIC_M\n```")},
		{Name: "圍欄裡有識別註解的樣子", Version: entry("```md\n<!-- munin {\"id\":\"m-0c99\"} -->\n## ALPHA\nSYNTHETIC_M\n```"), Stray: true},
		{Name: "圍欄沒有關閉", Version: entry("```md\n## ALPHA\nSYNTHETIC_M")},
		{Name: "波浪號圍欄", Version: entry("~~~\n## ALPHA\nSYNTHETIC_M\n~~~")},
		{Name: "縮排的程式碼", Version: entry("說明\n\n    ## ALPHA\n    SYNTHETIC_M")},
		{Name: "圍欄巢狀", Version: entry("````md\n```\n## ALPHA\n```\n## BETA\nSYNTHETIC_M\n````")},
		{Name: "段落前後有空行", Version: entry("\n\nSYNTHETIC_M\n\n第二段\n\n")},
		{Name: "檔尾沒有換行", Version: strings.TrimRight(fence, "\n")},
		{Name: "CRLF", Version: strings.ReplaceAll(fence, "\n", "\r\n")},

		{Name: "五反引號", Version: entry("`````md\n## ALPHA\nSYNTHETIC_M\n`````")},
		{Name: "內部短圍欄", Version: entry("~~~~~\n~~~\n## ALPHA\nSYNTHETIC_M\n~~~~~")},
		{Name: "Setext", Version: entry("標題\n------\nSYNTHETIC_M")},
		{Name: "空白前綴", Version: entry(" ## ALPHA\nSYNTHETIC_M")},
		{Name: "Tab 前綴", Version: entry("\t## ALPHA\nSYNTHETIC_M")},
		{Name: "全形井號", Version: entry("＃＃ ALPHA\nSYNTHETIC_M")},
		{Name: "普通 HTML 跨段註解", Version: entry("SYNTHETIC_M\n<!-- ordinary\n## ALPHA\n-->")},
		{Name: "BOM", Version: "\ufeff" + fence},
		{Name: "檔首圍欄", Version: "```md\n## ALPHA\n```\n" + base},
		{Name: "檔首圍欄未閉合", Version: "~~~\n## ALPHA\n" + base},

		{Name: "註解跨空標題", Version: base + CrossComment("##"), Stray: true, FileOnly: true},
		{Name: "註解跨Tab標題", Version: base + CrossComment("##\tSPLIT"), Stray: true, FileOnly: true},
		{Name: "註解跨文字標題", Version: base + CrossComment("## SPLIT"), Stray: true, FileOnly: true},
		{Name: "註解未關閉", Version: base + "<!-- munin {\n## SPLIT\n" + Project, Stray: true, FileOnly: true},
		{Name: "圍欄內的隔離註解", Version: entry("```\n" + comment + "\n## ALPHA\nSYNTHETIC_M\n```"), Stray: true, FileOnly: true},
		{Name: "兩個註解之間有標題", Version: comment + "\n" + base, Stray: true, FileOnly: true},
		{Name: "PEM 之後的識別註解", Version: "-----BEGIN SYNTHETIC-----\n" + isolated, Isolated: true},
		{Name: "來源含隔離專案", Version: strings.Replace(base, "user:2026-01-05", Project+"/doc.md", 1), Isolated: true},
		{Name: "整份本機限定副本", Version: base + "## 手寫\n另一段\n", PrivateCopy: true},
		{Name: "多條目，其中一個受限", Version: base + strings.NewReplacer("m-0c01", "m-0c12", "SYNTHETIC_M", "SYNTHETIC_OTHER").Replace(isolated), Second: true},
	}
}
