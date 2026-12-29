// Package syncforms 讓解析結果與雙設備同步的測試使用完全相同的合成檔案。
package syncforms

import (
	"maps"
	"path/filepath"
	"slices"
	"strings"
)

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
	Unsure        bool // 有段落帶著條目註解，卻無法確定它是哪一筆：放在工作檔時整個同步停止
}

// Link 是記憶庫中有符號連結的一種情形。Links 是同一個版本中每個連結的路徑與內容，Files 是其中的一般檔案。
// Cite 是另一筆條目的來源，空字串表示 file:decisions/b.md；Blocked 表示那一筆條目不同步。
// Isolated 表示其中有隔離專案的檔案，沒有設定隔離時不適用。
// 連結的內容可以含三個記號，由 At 換成實際的值：<庫> 是記憶庫的絕對路徑，<別名> 是記憶庫以外、指向記憶庫的連結，
// <庫名> 是記憶庫目錄的名稱。Written 不是空字串時，這一種屬於「寫法 × 目標」的整張表。
type Link struct {
	Name     string
	Links    map[string]string
	Files    map[string]string
	Cite     string
	Written  string
	Isolated bool
	Blocked  bool
}

// At 把連結內容中的記號換成這台的實際位置。
func (l Link) At(root, alias string) Link {
	links := map[string]string{}
	for name, target := range l.Links {
		links[name] = strings.NewReplacer("<庫>", filepath.ToSlash(root), "<別名>", filepath.ToSlash(alias), "<庫名>", filepath.Base(root)).Replace(target)
	}
	l.Links = links
	return l
}

// Written 是連結內容的每一種寫法，值是由 decisions/ 或 topics/ 之下的連結到達記憶庫根目錄的開頭。
// 只有相對的寫法留在記憶庫之內。其餘三種是絕對路徑或往上離開了記憶庫，一律視為指向記憶庫以外，
// 不論它在這台電腦上最後是否繞回庫內，引用它的內容都不同步。
var Written = map[string]string{"相對": "../", "絕對": "<庫>/", "經別名": "<別名>/", "離開再繞回": "../../<庫名>/"}

// table 是整張表中一種寫法的每一種目標。連結取名 b.txt，不是 Markdown，讀取記憶庫時不會另外列到它。
func table(written, to string) []Link {
	held, free := LinkEntry("m-0c20", Project, "SYNTHETIC_REAL"), LinkEntry("m-0c21", "global", "SYNTHETIC_PLAIN")
	keep := LinkEntry("m-0c22", "global", "SYNTHETIC_KEEP")
	one := func(name, target string, files map[string]string, blocked bool) Link {
		return Link{Name: written + "：" + name, Written: written, Links: map[string]string{"decisions/b.txt": to + target}, Files: files, Cite: "file:decisions/b.txt",
			Isolated: slices.Contains(slices.Collect(maps.Values(files)), held), Blocked: blocked || written != "相對"}
	}
	plain := map[string]string{"topics/plain.md": free}
	both := map[string]string{"topics/real.md": held, "topics/plain.md": free}
	jumpHeld := map[string]string{"other/nested/keep.md": keep, "other/real.md": held, "topics/real.md": free}
	jumpFree := map[string]string{"other/nested/keep.md": keep, "other/real.md": free, "topics/real.md": held}
	list := []Link{
		one("直接指向受限的檔案", "topics/real.md", both, true),
		one("直接指向一般的檔案", "topics/plain.md", both, false),
		one("經過連結再往上一層，到達受限的檔案", "topics/jump/../real.md", jumpHeld, true),
		one("經過連結再往上一層，到達一般的檔案", "topics/jump/../real.md", jumpFree, false),
		one("失效", "topics/none.md", plain, true),
		one("中間目錄不存在", "topics/none/../plain.md", plain, true),
		one("經過一般檔案再往上一層", "topics/plain.md/../plain.md", plain, true),
		one("記憶庫以外", "../outside.md", plain, true),
		one("目錄的連結，引用其中受限的檔案", "topics", both, true),
		one("目錄的連結，引用其中一般的檔案", "topics", both, false),
		// Reviewer B 的重現：目錄連結之下的連結以這種寫法經過另一個連結再往上一層
		one("目錄連結之下的連結，經過連結再往上一層，到達受限的檔案", "topics/jump/../real.md", jumpHeld, true),
	}
	for i := range list {
		switch links := list[i].Links; {
		case i == 2 || i == 3:
			links["topics/jump"] = "../other/nested"
		case i == 8 || i == 9:
			links["decisions/dir"], list[i].Cite = links["decisions/b.txt"], "file:decisions/dir/"+map[bool]string{true: "real.md", false: "plain.md"}[i == 8]
			delete(links, "decisions/b.txt")
		case i == 10:
			links["topics/jump"], links["decisions/dir"], links["topics/l.txt"] = "../other/nested", "../topics", links["decisions/b.txt"]
			delete(links, "decisions/b.txt")
			list[i].Cite = "file:decisions/dir/l.txt"
		}
	}
	return list
}

func LinkEntry(id, scope, body string) string {
	return "## 目標\n" + `<!-- munin {"id":"` + id + `","kind":"decision","scope":["` + scope + `"],"sources":["user:2026-01-05"],"status":"active"} -->` + "\n" + body + "\n"
}

func Links() []Link {
	list := links()
	for _, written := range slices.Sorted(maps.Keys(Written)) {
		list = append(list, table(written, Written[written])...)
	}
	return list
}

func links() []Link {
	held, free := LinkEntry("m-0c20", Project, "SYNTHETIC_REAL"), LinkEntry("m-0c21", "global", "SYNTHETIC_PLAIN")
	real := map[string]string{"topics/real.md": held}
	plain := map[string]string{"topics/plain.md": free}
	both := map[string]string{"topics/real.md": held, "topics/plain.md": free}
	// 連結的目標先經過另一個連結再往上一層：實際到達的是 other/real.md，不是字面上的 topics/real.md
	jump := map[string]string{"topics/jump": "../other/nested", "decisions/b.md": "../topics/jump/../real.md"}
	dir := map[string]string{"decisions/dir": "../topics"}
	return []Link{
		{Name: "指向庫內受限的檔案", Links: map[string]string{"decisions/b.md": "../topics/real.md"}, Files: real, Isolated: true, Blocked: true},
		{Name: "指向庫內一般的檔案", Links: map[string]string{"decisions/b.md": "../topics/plain.md"}, Files: plain},
		{Name: "連結鏈", Links: map[string]string{"decisions/b.md": "mid.md", "decisions/mid.md": "../topics/real.md"}, Files: real, Isolated: true, Blocked: true},
		{Name: "連結鏈指向一般的檔案", Links: map[string]string{"decisions/b.md": "mid.md", "decisions/mid.md": "../topics/plain.md"}, Files: plain},
		{Name: "失效的連結", Links: map[string]string{"decisions/b.md": "../topics/none.md"}, Blocked: true},
		{Name: "指向庫外", Links: map[string]string{"decisions/b.md": "../../outside.md"}, Blocked: true},

		{Name: "經過連結再往上一層，到達受限的檔案", Links: jump, Isolated: true, Blocked: true,
			Files: map[string]string{"other/nested/keep.md": LinkEntry("m-0c22", "global", "SYNTHETIC_KEEP"), "other/real.md": held, "topics/real.md": free}},
		{Name: "經過連結再往上一層，到達一般的檔案", Links: jump, Isolated: true,
			Files: map[string]string{"other/nested/keep.md": LinkEntry("m-0c22", "global", "SYNTHETIC_KEEP"), "other/real.md": free, "topics/real.md": held}},
		{Name: "經過一般檔案再往上一層", Links: map[string]string{"decisions/b.md": "../topics/plain.md/../plain.md"}, Files: plain, Blocked: true},
		{Name: "經過不存在的目錄再往上一層", Links: map[string]string{"decisions/b.md": "../topics/none/../plain.md"}, Files: plain, Blocked: true},
		{Name: "目標多寫了斜線與目前目錄", Links: map[string]string{"decisions/b.md": ".././topics//plain.md"}, Files: plain},
		{Name: "目錄的連結，引用其中受限的檔案", Links: dir, Files: both, Cite: "file:decisions/dir/real.md", Isolated: true, Blocked: true},
		{Name: "目錄的連結，引用其中一般的檔案", Links: dir, Files: both, Cite: "file:decisions/dir/plain.md", Isolated: true},
		{Name: "指向記憶庫的根目錄", Links: map[string]string{"decisions/root": ".."}, Files: both, Cite: "file:decisions/root/topics/real.md", Isolated: true, Blocked: true},

		{Name: "目錄的連結之下另有連結，指向受限的檔案", Links: map[string]string{"decisions/dir": "../topics", "topics/l.md": "real.md"}, Files: both,
			Cite: "file:decisions/dir/l.md", Isolated: true, Blocked: true},
		{Name: "目錄的連結之下另有連結，指向一般的檔案", Links: map[string]string{"decisions/dir": "../topics", "topics/l.md": "plain.md"}, Files: both,
			Cite: "file:decisions/dir/l.md", Isolated: true},
		{Name: "目錄的連結之下另有目錄的連結", Links: map[string]string{"decisions/dir": "../topics", "topics/sub": "../other"},
			Files: map[string]string{"topics/plain.md": free, "other/real.md": held}, Cite: "file:decisions/dir/sub/real.md", Isolated: true, Blocked: true},
		{Name: "目錄的連結之下有繞回上層的連結", Links: map[string]string{"decisions/dir": "../topics", "topics/back": "../decisions"},
			Files: map[string]string{"topics/plain.md": free, "decisions/held.md": held}, Cite: "file:decisions/dir/back/held.md", Isolated: true, Blocked: true},
		// 繞回已經走過的目錄之後，路徑可以一直重複下去：繞回的那個名稱視為本機限定，不論最後指到什麼
		{Name: "繞回上層之後再回到原來的目錄，到達受限的檔案", Links: map[string]string{"decisions/dir": "../topics", "topics/back": "../decisions"}, Files: both,
			Cite: "file:decisions/dir/back/dir/real.md", Isolated: true, Blocked: true},
		{Name: "繞回上層之後再繞一圈，到達受限的檔案", Links: map[string]string{"decisions/dir": "../topics", "topics/back": "../decisions"}, Files: both,
			Cite: "file:decisions/dir/back/dir/back/dir/real.md", Isolated: true, Blocked: true},
		{Name: "繞回上層之後再回到原來的目錄，到達一般的檔案", Links: map[string]string{"decisions/dir": "../topics", "topics/back": "../decisions"}, Files: plain,
			Cite: "file:decisions/dir/back/dir/plain.md", Blocked: true},
		{Name: "目錄的連結之下有失效的連結", Links: map[string]string{"decisions/dir": "../topics", "topics/gone.md": "none.md"}, Files: plain,
			Cite: "file:decisions/dir/gone.md", Blocked: true},
		{Name: "目錄的連結之下有不是 Markdown 的連結", Links: map[string]string{"decisions/dir": "../topics", "topics/l.txt": "real.md"}, Files: both,
			Cite: "file:decisions/dir/l.txt", Isolated: true, Blocked: true},
		{Name: "目錄的連結之下有不是 Markdown 的連結，指向另一個目錄的受限檔案", Links: map[string]string{"decisions/dir": "../topics", "topics/l.txt": "../other/real.md"},
			Files: map[string]string{"topics/plain.md": free, "other/real.md": held}, Cite: "file:decisions/dir/l.txt", Isolated: true, Blocked: true},
		{Name: "目錄的連結之下有不是 Markdown 的連結，指向一般的檔案", Links: map[string]string{"decisions/dir": "../topics", "topics/l.txt": "plain.md"}, Files: both,
			Cite: "file:decisions/dir/l.txt", Isolated: true},
		{Name: "目錄的連結之下另有目錄的連結，引用其中不是 Markdown 的受限檔案", Links: map[string]string{"decisions/dir": "../topics", "topics/sub": "../other"},
			Files: map[string]string{"topics/plain.md": free, "other/r.txt": "SYNTHETIC_TEXT 屬於 " + Project + "\n"}, Cite: "file:decisions/dir/sub/r.txt", Isolated: true, Blocked: true},
		{Name: "目錄的連結之下另有目錄的連結，引用其中不是 Markdown 的一般檔案", Links: map[string]string{"decisions/dir": "../topics", "topics/sub": "../other"},
			Files: map[string]string{"topics/plain.md": free, "other/r.txt": "SYNTHETIC_TEXT\n", "other/real.md": held}, Cite: "file:decisions/dir/sub/r.txt", Isolated: true},
		{Name: "目錄的連結指向自己的上層", Links: map[string]string{"decisions/self": "../decisions"}, Files: map[string]string{"decisions/real.md": held},
			Cite: "file:decisions/self/real.md", Isolated: true, Blocked: true},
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

		{Name: "註解跨空標題", Version: base + CrossComment("##"), Stray: true, FileOnly: true, Unsure: true},
		{Name: "註解跨Tab標題", Version: base + CrossComment("##\tSPLIT"), Stray: true, FileOnly: true, Unsure: true},
		{Name: "註解跨文字標題", Version: base + CrossComment("## SPLIT"), Stray: true, FileOnly: true, Unsure: true},
		{Name: "註解未關閉", Version: base + "<!-- munin {\n## SPLIT\n" + Project, Stray: true, FileOnly: true},
		{Name: "圍欄內的隔離註解", Version: entry("```\n" + comment + "\n## ALPHA\nSYNTHETIC_M\n```"), Stray: true, FileOnly: true},
		{Name: "兩個註解之間有標題", Version: comment + "\n" + base, Stray: true, FileOnly: true, Unsure: true},
		{Name: "PEM 之後的識別註解", Version: "-----BEGIN SYNTHETIC-----\n" + isolated, Isolated: true},
		{Name: "來源含隔離專案", Version: strings.Replace(base, "user:2026-01-05", Project+"/doc.md", 1), Isolated: true},
		{Name: "整份本機限定副本", Version: base + "## 手寫\n另一段\n", PrivateCopy: true},
		{Name: "多條目，其中一個受限", Version: base + strings.NewReplacer("m-0c01", "m-0c12", "SYNTHETIC_M", "SYNTHETIC_OTHER").Replace(isolated), Second: true},
	}
}
