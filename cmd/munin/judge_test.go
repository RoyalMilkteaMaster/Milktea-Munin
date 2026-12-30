package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"milktea-munin/memory"
	"milktea-munin/tests/hosttrap"
)

const askFirst = "先向使用者說明"

// 紅燈在各種情況下，讀取怎麼說、寫入允不允許、需不需要本人確認，對照 docs/memory-reading.md 的表。
func TestReadingAndWritingAgreeOnRedLessons(t *testing.T) {
	const id = "m-0000000000000032"
	red := lesson(50, "red", "部署", `"global"`, "禁止部署")
	level := func(text string) string { return strings.Replace(red, `"level":"red"`, text, 1) }
	field := func(old, new string) string { return strings.Replace(red, old, new, 1) }
	const lost, typo, almost = `"level":""`, `"level":"rde"`, `"level":"redd"`
	shown, caution := []string{"[紅燈] 部署", "禁止部署"}, []string{askFirst}
	gap := append([]string{"可能是", "無法辨識"}, caution...)

	for name, c := range map[string]struct {
		file, link, text string
		read, hidden     []string // memory-check 應有與不應有的內容
		plain, confirmed int      // 更正的結束碼：未確認、已確認
		more             []string // 更正時另加的參數
		after            string   // 確認後讀到的內容
	}{
		"正常":        {file: "lessons/red/a.md", text: red, read: shown, hidden: caution, plain: exitNeedsConfirm, after: "[紅燈] 部署"},
		"等級遺失":      {file: "lessons/red/a.md", text: level(lost), read: append(shown, gap[1:]...), plain: exitNeedsConfirm, after: "[紅燈] 部署"},
		"等級打錯":      {file: "lessons/red/a.md", text: level(typo), read: append(shown, gap[1:]...), plain: exitNeedsConfirm, after: "[紅燈] 部署"},
		"等級多打一字":    {file: "lessons/red/a.md", text: level(almost), read: append(shown, gap[1:]...), plain: exitNeedsConfirm, after: "[紅燈] 部署"},
		"種類打錯":      {file: "lessons/red/a.md", text: field(`"lesson"`, `"lesso"`), read: shown, hidden: caution, plain: exitNeedsConfirm, after: "[紅燈] 部署"},
		"種類與等級都打錯":  {file: "lessons/red/a.md", text: strings.Replace(level(typo), `"lesson"`, `"lesso"`, 1), read: append(shown, gap[1:]...), plain: exitNeedsConfirm, after: "[紅燈] 部署"},
		"目錄也看不出等級":  {file: "lessons/a.md", text: level(typo), read: gap, hidden: shown, plain: exitUsage, confirmed: exitUsage},
		"由使用者指定等級":  {file: "lessons/a.md", text: level(typo), read: gap, hidden: shown, plain: exitNeedsConfirm, more: []string{"--level", "red"}, after: "[紅燈] 部署"},
		"其他種類的等級打錯": {file: "RULES.md", text: strings.Replace(level(typo), `"lesson"`, `"rule"`, 1), read: gap, plain: exitUsage, confirmed: exitUsage},
		"種類無從判斷":    {file: "notes.md", text: field(`"lesson"`, `"lesso"`), read: append(shown, gap...), plain: exitUsage, confirmed: exitUsage},
		"狀態打錯":      {file: "lessons/red/a.md", text: field(`"active"`, `"actve"`), read: gap[1:], hidden: shown, plain: exitUsage, confirmed: exitUsage},
		"已封存":       {file: "lessons/red/a.md", text: field(`"active"`, `"archived"`), hidden: append(shown, askFirst), plain: exitUsage, confirmed: exitUsage},
		"封存後等級打錯":   {file: "lessons/a.md", text: strings.Replace(level(typo), `"active"`, `"archived"`, 1), hidden: append(shown, askFirst), plain: exitUsage, confirmed: exitUsage},
		"位於封存目錄":    {file: "archive/a.md", text: level(typo), hidden: append(shown, askFirst), plain: exitUsage, confirmed: exitUsage},
		"位於歷史目錄":    {file: "history/a.md", text: level(typo), hidden: append(shown, askFirst), plain: exitUsage, confirmed: exitUsage},
		"內容被遮蔽":     {file: "lessons/red/a.md", text: field("禁止部署", "密碼：hunter"), read: append([]string{"必讀的紅燈教訓未提供"}, caution...), hidden: []string{"hunter", "[紅燈] 部署"}, plain: exitNeedsConfirm, after: "[紅燈] 部署"},
		"經檔案連結":     {file: "team/a.md", link: "lessons/red/a.md", text: strings.Replace(level(typo), `"lesson"`, `"lesso"`, 1), read: append(shown, gap[1:]...), plain: exitNeedsConfirm, after: "[紅燈] 部署"},
		"經目錄連結":     {file: "team/a.md", link: "lessons/red", text: strings.Replace(level(typo), `"lesson"`, `"lesso"`, 1), read: append(shown, gap[1:]...), plain: exitNeedsConfirm, after: "[紅燈] 部署"},
		"連結名稱才看得出":  {file: "decisions/a.md", link: "lessons/red/a.md", text: strings.Replace(level(`"note":""`), `"lesson"`, `""`, 1), read: append(shown, gap[1:]...), plain: exitNeedsConfirm, after: "[紅燈] 部署"},
		"連結到封存":     {file: "archive/a.md", link: "lessons/red/a.md", text: red, hidden: append(shown, askFirst), plain: exitUsage, confirmed: exitUsage},
		"連結到不供讀取處":  {file: "environment/a.md", link: "lessons/red/a.md", text: red, read: append([]string{"lessons/red/a.md", "連結"}, caution...), hidden: shown, plain: exitUsage, confirmed: exitUsage},
	} {
		t.Run(name, func(t *testing.T) {
			library := newMemory(t)
			f := readFixture{library: library}
			f.add(t, c.file, c.text)
			if c.link != "" {
				target, link := filepath.Join(library, filepath.FromSlash(c.file)), filepath.Join(library, filepath.FromSlash(c.link))
				if !strings.HasSuffix(c.link, ".md") {
					target = filepath.Dir(target)
				}
				os.MkdirAll(filepath.Dir(link), 0o700)
				if os.Symlink(target, link) != nil {
					t.Skip("無法建立符號連結")
				}
			}
			for _, command := range []string{"memory-check", "memory-read"} {
				out := munin(t, exitOK, command)
				if command == "memory-check" || name != "種類無從判斷" { // 初載只含背景種類
					wantContains(t, out, c.read...)
				}
				wantLacks(t, out, c.hidden...)
			}
			data, _ := os.ReadFile(filepath.Join(library, filepath.FromSlash(c.file)))
			entries := memory.ParseDocument(data).Entries()
			args := append([]string{"--basis", "requested", "--id", id, "--seen", entries[len(entries)-1].Version(), "--body", "可以部署"}, c.more...)
			before := snapshot(t, library)
			out := remember(t, c.plain, args...)
			wantLacks(t, out, "已保存", "hunter")
			wantSame(t, before, snapshot(t, library))
			out = remember(t, c.confirmed, append(args, "--confirm")...)
			if c.confirmed != exitOK {
				wantSame(t, before, snapshot(t, library))
				return
			}
			wantContains(t, out, "等級：red")
			out = munin(t, exitOK, "memory-check")
			wantContains(t, out, c.after, "可以部署")
			wantLacks(t, out, "缺口", askFirst) // 確認後寫回正確的欄位，不再有缺口
		})
	}
}

// 內容正確、只有等級打錯時，以更正指定等級即可寫回，讀取不再列缺口。
func TestLevelCanBeRepairedWithoutChangingTheText(t *testing.T) {
	f := readFixture{library: newMemory(t)}
	text := lesson(50, "rde", "部署", `"global"`, "禁止部署")
	f.add(t, "lessons/red/a.md", text)
	version := memory.ParseDocument([]byte(text)).Entries()[0].Version()
	args := []string{"--basis", "requested", "--id", "m-0000000000000032", "--seen", version, "--level", "red"}
	remember(t, exitNeedsConfirm, args...)
	wantContains(t, remember(t, exitOK, append(args, "--confirm")...), "已保存（"+filepath.Join("lessons", "red", "a.md")+"）")
	out := munin(t, exitOK, "memory-check")
	wantContains(t, out, "[紅燈] 部署", "禁止部署")
	wantLacks(t, out, "缺口")
}

// F8 情況二、B14：依位置補上的種類同樣用於判斷同主題。
func TestMistypedKindStillCountsAsTheSameTopic(t *testing.T) {
	library := newMemory(t)
	f := readFixture{library: library}
	f.add(t, "PREFERENCES.md", item(50, "回覆語言", "prefs", `"global"`, "active", "", "繁體中文"))
	wantContains(t, munin(t, exitOK, "memory-read"), "繁體中文")
	wantContains(t, remember(t, exitNeedsConfirm, preference("回覆語言", "英文")...), "同主題已有內容", "繁體中文")
	wantContains(t, remember(t, exitOK, preference("回覆語言", "繁體中文")...), "無變化")
	if out := munin(t, exitOK, "memory-read"); strings.Contains(out, "英文") {
		t.Errorf("兩筆並存：\n%s", out)
	}
}

// 候選的等級與種類也以同一個判定呈現與採用。
func TestProposalsAreJudgedLikeOtherEntries(t *testing.T) {
	pending := func(level string) string {
		return strings.NewReplacer(`"active"`, `"pending"`, `"level":"red"`, `"level":"`+level+`"`).Replace(lesson(50, "red", "部署", `"global"`, "禁止部署"))
	}
	t.Run("依目錄補上", func(t *testing.T) {
		f := readFixture{library: newMemory(t)}
		f.add(t, "lessons/red/a.md", pending("rde"))
		list := munin(t, exitOK, "memory-pending")
		wantContains(t, list, "等級：red")
		wantContains(t, decide(t, exitOK, list, "採用"), "等級：red")
		out := munin(t, exitOK, "memory-check")
		wantContains(t, out, "[紅燈] 部署")
		wantLacks(t, out, "缺口")
	})
	rule := func(text string) string { return strings.Replace(text, `"lesson"`, `"rule"`, 1) }
	for name, files := range map[string][2]string{
		"教訓":     {"lessons/a.md", pending("rde")},
		"共同規則":   {"RULES.md", rule(pending("rde"))}, // 不可採用後丟掉可能是紅燈的等級
		"更新既有規則": {"RULES.md", item(51, "部署", "rule", `"global"`, "active", "", "舊規則") + strings.Replace(rule(pending("rde")), `"status"`, `"replaces":"m-0000000000000033","status"`, 1)},
	} {
		t.Run("無從判斷時不能採用，可以捨棄："+name, func(t *testing.T) {
			f := readFixture{library: newMemory(t)}
			f.add(t, files[0], files[1])
			before := snapshot(t, f.library)
			list := munin(t, exitOK, "memory-pending")
			wantContains(t, decide(t, exitUsage, list, "採用"), "等級無法辨識")
			wantSame(t, before, snapshot(t, f.library))
			decide(t, exitOK, list, "捨棄")
		})
	}
}

// B13：識別含憑證或特殊字元時不產生引用它的命令，改由使用者修正檔案。
func TestProposalWithUnsafeIDGetsNoCommand(t *testing.T) {
	for _, id := range []string{"ghp_abcdefghijklmnop", "m-1; echo x", "$(id)"} {
		f := readFixture{library: newMemory(t)}
		f.add(t, "PREFERENCES.md", strings.Replace(item(50, "候選", "preference", `"global"`, "pending", "", "內容"), "m-0000000000000032", id, 1))
		out := munin(t, exitOK, "memory-pending")
		wantContains(t, out, "待確認：1 項", "PREFERENCES.md", "自行開啟檔案", "將識別改為")
		wantLacks(t, out, "ghp_", "--id", "--accept", "--discard")
		path := filepath.Join(f.library, "PREFERENCES.md")
		data, _ := os.ReadFile(path)
		write(t, path, strings.Replace(string(data), id, "m-0000000000000032", 1))
		decide(t, exitOK, munin(t, exitOK, "memory-pending"), "採用") // 照指示修正後即可決定
	}
}

// B15：實際位置讀不到，或會被當成另一種內容時不寫入，也不回報已保存。
func TestNothingIsSavedWhereReadingCannotFindIt(t *testing.T) {
	for name, c := range map[string]struct{ link, target string }{
		"偏好連到可攜需求":  {"PREFERENCES.md", "environment/old.md"},
		"偏好連到隔離區":   {"PREFERENCES.md", ".trash/old.md"},
		"偏好連到封存":    {"PREFERENCES.md", "archive/old.md"},
		"偏好連到歷史":    {"PREFERENCES.md", "history/old.md"},
		"偏好連到專案概覽":  {"PREFERENCES.md", "project-overviews/p-1.md"},
		"教訓目錄連到封存":  {"lessons/red", "archive/red"},
		"教訓目錄連到隔離區": {"lessons/red", ".trash/red"},
	} {
		t.Run(name, func(t *testing.T) {
			library := newMemory(t)
			munin(t, exitOK, "memory-policy", "--density", "full")
			target, link := filepath.Join(library, filepath.FromSlash(c.target)), filepath.Join(library, filepath.FromSlash(c.link))
			os.Remove(link)
			os.MkdirAll(filepath.Dir(link), 0o700)
			if strings.HasSuffix(target, ".md") {
				write(t, target, "# 舊內容\n")
			} else if err := os.MkdirAll(target, 0o700); err != nil {
				t.Fatal(err)
			}
			if os.Symlink(target, link) != nil {
				t.Skip("無法建立符號連結")
			}
			args := preference("Style", "largefont")
			if c.link != "PREFERENCES.md" {
				args = []string{"--basis", "requested", "--kind", "lesson", "--level", "red", "--reason", "合成", "--scope", "global", "--title", "Style", "--body", "largefont"}
			}
			before := snapshot(t, library)
			for _, more := range [][]string{{"--confirm"}, {"--confirm"}, {"--basis", "inferred"}} { // 重試與候選也一樣
				out := remember(t, exitFailed, append(args, more...)...)
				wantContains(t, out, "請使用者檢查連結", filepath.Base(c.link), "本機：未保存")
				wantLacks(t, out, "已保存", "已另存")
			}
			wantSame(t, before, snapshot(t, library))
		})
	}
	t.Run("概覽與每日摘要", func(t *testing.T) {
		for _, link := range []string{"project-overviews", "daily"} {
			f := newReadFixture(t)
			onDay(t, "2026-02-03")
			old, moved := filepath.Join(f.library, link), filepath.Join(f.library, "archive", link)
			os.MkdirAll(filepath.Dir(moved), 0o700)
			if err := os.Rename(old, moved); err != nil {
				t.Fatal(err)
			}
			if os.Symlink(moved, old) != nil {
				t.Skip("無法建立符號連結")
			}
			version := seen(t, f.a)
			before := snapshot(t, f.home)
			wantContains(t, munin(t, exitFailed, "project-update", "--dir", f.a, "--seen", version, "--progress", "新進度"), "請使用者檢查連結")
			wantSame(t, before, snapshot(t, f.home))
		}
	})
}

// 讀取不提供編碼錯誤的檔案，因此不能寫出或寫入這種檔案，否則同一檔案的規則會一起消失。
func TestInvalidEncodingIsNeverWritten(t *testing.T) {
	library := newMemory(t)
	remember(t, exitOK, "--basis", "requested", "--kind", "rule", "--scope", "global", "--title", "規則甲", "--body", "先備份")
	before := snapshot(t, library)
	// B20：兩個欄位各自無效、相接後才有效時，檔案仍會無法讀取。
	wantContains(t, remember(t, exitUsage, "--basis", "requested", "--kind", "rule", "--scope", "global", "--title", "second\xc3", "--body", "\xa9after"), "UTF-8")
	wantSame(t, before, snapshot(t, library))
	for _, field := range []string{"--title", "--body", "--source"} {
		args := append([]string{"--basis", "requested", "--kind", "rule", "--scope", "global", "--title", "規則乙", "--body", "內容"}, field, "user:\xff\xfe")
		if field == "--source" { // JSON 編碼會換成替代字元，檔案仍可讀取
			remember(t, exitOK, args...)
			continue
		}
		wantContains(t, remember(t, exitUsage, args...), "UTF-8")
		wantSame(t, before, snapshot(t, library))
	}
	wantContains(t, munin(t, exitOK, "memory-search", "先備份"), "規則甲")

	write(t, filepath.Join(library, "PREFERENCES.md"), "\xff\xfe\n")
	before = snapshot(t, library)
	wantContains(t, remember(t, exitFailed, preference("甲", "乙")...), "UTF-8", "PREFERENCES.md", "本機：未保存")
	wantSame(t, before, snapshot(t, library))
}

// 專案概覽與每日摘要的欄位手動改錯時，專案命令與讀取的判定相同，不另建一筆，也不回報保存了讀不到的內容。
func TestProjectCommandsJudgeEntriesLikeReading(t *testing.T) {
	f := newReadFixture(t)
	edit := func(name, old, new string) string {
		t.Helper()
		path := filepath.Join(f.library, filepath.FromSlash(name))
		data, err := os.ReadFile(path)
		if err != nil || !strings.Contains(string(data), old) {
			t.Fatalf("%s 沒有 %s：%v", name, old, err)
		}
		write(t, path, strings.Replace(string(data), old, new, 1))
		return path
	}
	count := func(path string) int {
		data, _ := os.ReadFile(path)
		return len(memory.ParseDocument(data).Entries())
	}
	overview := edit("project-overviews/"+f.idA+".md", `"overview"`, `"Overviw"`)
	wantContains(t, munin(t, exitOK, "memory-read"), "甲簡介")
	munin(t, exitOK, "project-update", "--dir", f.a, "--seen", seen(t, f.a), "--summary", "新簡介")
	if n := count(overview); n != 1 {
		t.Errorf("概覽應只有一筆，實際 %d", n)
	}
	wantContains(t, munin(t, exitOK, "memory-read"), "新簡介")

	// 測試固定了識別，原本的摘要因此算是使用者改過的，換成由 project-update 重新寫入的一筆。
	os.Remove(filepath.Join(f.library, "daily", now().Format("2006-01-02")+".md"))
	munin(t, exitOK, "project-update", "--dir", f.a, "--seen", seen(t, f.a), "--progress", "這一步")
	daily := edit("daily/"+now().Format("2006-01-02")+".md", `"daily"`, `"Daily"`)
	edit("daily/"+now().Format("2006-01-02")+".md", `"active"`, `"Active"`)
	total := count(daily)
	munin(t, exitOK, "project-update", "--dir", f.a, "--seen", seen(t, f.a), "--progress", "下一步")
	if n := count(daily); n != total {
		t.Errorf("進度應併入既有摘要，實際由 %d 筆變成 %d 筆", total, n)
	}

	edit("project-overviews/"+f.idA+".md", `"active"`, `"actve"`)
	version := seen(t, f.a)
	before := snapshot(t, f.home)
	wantContains(t, munin(t, exitUsage, "project-update", "--dir", f.a, "--seen", version, "--summary", "再改"), "狀態無法辨識")
	wantSame(t, before, snapshot(t, f.home))
	munin(t, exitOK, "project-update", "--dir", f.a, "--seen", version, "--state", "進行中") // 指定狀態後即可寫入
	wantContains(t, munin(t, exitOK, "memory-read"), "新簡介")
}

// B18：概覽與記憶使用相同的讀取範圍。連到不供讀取的位置時不顯示內容，也不另建一份可同步的概覽。
func TestProjectCommandsReadOnlyWhatMemoryCanRead(t *testing.T) {
	const outside = "ONLY-OUTSIDE"
	for name, c := range map[string]struct{ from, to string }{ // 相對於家目錄，@ 是專案識別
		"庫外檔案":     {"agents-memory/project-overviews/@.md", "外部.md"},
		"庫外檔案大寫":   {"agents-memory/project-overviews/@.MD", "外部.md"},
		"可攜需求":     {"agents-memory/project-overviews/@.md", "agents-memory/environment/x.md"},
		"點開頭的項目":   {"agents-memory/project-overviews/@.md", "agents-memory/.trash/x.md"},
		"庫外目錄":     {"agents-memory/project-overviews", "外部檔名"},
		"庫外的本機限定":  {"agents-memory/private/project-overviews", "外部檔名"},
		"整個本機限定目錄": {"agents-memory/private", "外部檔名"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newReadFixture(t)
			at := func(name string) string {
				return filepath.Join(f.home, filepath.FromSlash(strings.ReplaceAll(name, "@", f.idA)))
			}
			overview := at("agents-memory/project-overviews/@.md")
			data, _ := os.ReadFile(overview)
			from, to := at(c.from), at(c.to)
			target := to
			switch {
			case strings.HasSuffix(c.from, "/private"):
				target = filepath.Join(to, "project-overviews", "外部檔名.md")
			case !strings.Contains(c.from, "@"):
				target = filepath.Join(to, "外部檔名.md")
			}
			write(t, target, strings.Replace(string(data), "甲簡介", outside, 1))
			os.Remove(overview)
			if c.from == "agents-memory/project-overviews" {
				os.RemoveAll(from)
			}
			os.MkdirAll(filepath.Dir(from), 0o700)
			if os.Symlink(to, from) != nil {
				t.Skip("無法建立符號連結")
			}
			other := newProject(t, filepath.Join(f.home, "丙"), "丙")
			out := munin(t, exitOK, "project-show", "--project", f.idA) + munin(t, exitOK, "project-show", "--dir", f.a) + munin(t, exitOK, "memory-read")
			var asked strings.Builder
			code := run([]string{"project-show", "--dir", other}, &asked, &asked)
			wantLacks(t, out+asked.String(), outside, "外部檔名", "甲進度")
			if strings.HasSuffix(from, ".MD") {
				hosttrap.SkipOnWindows(t, "檔案系統不分大小寫，視為標準位置的概覽而拒絕")
			}
			if strings.HasSuffix(from, ".MD") { // 副檔名不是 .md 的檔案不當成概覽，但同樣不另建一份
				before, want := snapshot(t, f.home), exitNeedsConfirm
				if _, err := os.Lstat(overview); err == nil { // 不分大小寫的檔案系統中就是概覽的位置，與「庫外檔案」相同
					want = exitFailed
				}
				wantLacks(t, munin(t, want, "project-update", "--dir", f.a, "--progress", "next"), outside)
				wantSame(t, before, snapshot(t, f.home))
				return
			}
			if code != exitNeedsConfirm {
				t.Errorf("不能確認是否為既有專案時應詢問，結束碼 %d", code)
			}
			wantContains(t, asked.String(), "無法讀取", from)
			before := snapshot(t, f.home)
			for _, args := range [][]string{{"--progress", "next"}, {"--summary", "新簡介"}, {"--new", "--summary", "新簡介"}} {
				wantLacks(t, munin(t, exitFailed, append([]string{"project-update", "--dir", f.a}, args...)...), outside)
			}
			wantSame(t, before, snapshot(t, f.home))
			if strings.Contains(c.from, "private") { // 使用者指明的新專案與連結無關
				munin(t, exitOK, "project-update", "--dir", other, "--new")
			}
		})
	}
}

// B21：讀取看得到、但專案更新不會使用的既有概覽，不論位置與寫法，都不另建一份可同步的概覽。
func TestProjectUpdateNeverDuplicatesAnOverviewReadingCanSee(t *testing.T) {
	comment := regexp.MustCompile(`<!-- munin .* -->\n`)
	same := func(text string) string { return text }
	byHand := func(text string) string { return comment.ReplaceAllString(text, "") }
	for name, c := range map[string]struct {
		at    string // 相對於記憶庫，@ 是專案識別
		edit  func(string) string
		shows string // 讀取顯示的內容，看不到正文時是缺口
	}{
		"副檔名大寫":    {"private/project-overviews/@.MD", same, "甲簡介"},
		"可同步的位置":   {"project-overviews/@.MD", same, "甲簡介"},
		"目錄大小寫":    {"private/Project-Overviews/@.md", same, "甲簡介"},
		"其他目錄":     {"private/notes/x.md", same, "甲簡介"},
		"範圍大小寫":    {"private/notes/x.md", func(text string) string { return strings.Replace(text, `["project:`, `["Project: `, 1) }, "甲簡介"},
		"已封存":      {"private/archive/x.md", same, "甲簡介"},
		"手寫":       {"private/project-overviews/@.md", byHand, "甲簡介"},
		"手寫且副檔名大寫": {"private/project-overviews/@.MD", byHand, "甲簡介"},
		"註解損壞":     {"private/project-overviews/@.MD", func(text string) string { return strings.Replace(text, `"kind"`, `kind`, 1) }, "條目註解無法解析"},
		"註解位置不對":   {"private/project-overviews/@.md", func(text string) string { return strings.Replace(text, "## ", "# ", 1) }, "條目註解不在二級標題的下一行"},
		"編碼錯誤":     {"private/project-overviews/@.MD", func(text string) string { return text + "\xff\n" }, "無法讀取"},
	} {
		t.Run(name, func(t *testing.T) {
			if name == "可同步的位置" || name == "目錄大小寫" {
				hosttrap.SkipOnWindows(t, "檔案系統不分大小寫，兩者是同一個檔案")
			}
			f := newReadFixture(t)
			standard := filepath.Join(f.library, "project-overviews", f.idA+".md")
			data, err := os.ReadFile(standard)
			if err != nil {
				t.Fatal(err)
			}
			os.Remove(standard)
			moved := filepath.Join(f.library, filepath.FromSlash(strings.ReplaceAll(c.at, "@", f.idA)))
			write(t, moved, c.edit(string(data)))
			wantContains(t, munin(t, exitOK, "memory-read")+munin(t, exitOK, "memory-search", "--deep", "--budget", "2000", "甲簡介"), c.shows)

			other := newProject(t, filepath.Join(f.home, "丙"), "丙")
			before := snapshot(t, f.home)
			for _, args := range [][]string{{"--dir", f.a}, {"--dir", f.a, "--new"}, {"--dir", other, "--project", f.idA}} {
				out := munin(t, exitNeedsConfirm, append([]string{"project-update", "--progress", "只留本機"}, args...)...)
				wantContains(t, out, "尚未變更", "不另建一份", moved)
			}
			wantSame(t, before, snapshot(t, f.home))

			// 移回可使用的位置後即可更新，新專案不受影響。
			os.Remove(moved)
			os.Remove(filepath.Dir(moved)) // 只移除空的目錄，否則不分大小寫的檔案系統會沿用它的名稱
			write(t, filepath.Join(f.library, "private", "project-overviews", f.idA+".md"), string(data))
			munin(t, exitOK, "project-update", "--dir", f.a, "--seen", seen(t, f.a), "--progress", "只留本機")
			for name, content := range snapshot(t, f.library) {
				if !strings.HasPrefix(name, "private/") && strings.Contains(content, "只留本機") {
					t.Errorf("本機限定的進度出現在 %s", name)
				}
			}
			munin(t, exitOK, "project-update", "--dir", other, "--progress", "開始")
		})
	}

	// 標準位置的手寫內容就在要寫入的檔案，沒有另建一份，照常更新並保留。
	f := newReadFixture(t)
	standard := filepath.Join(f.library, "project-overviews", f.idA+".md")
	data, _ := os.ReadFile(standard)
	write(t, standard, byHand(string(data)))
	munin(t, exitOK, "project-update", "--dir", f.a, "--summary", "新簡介")
	data, _ = os.ReadFile(standard)
	wantContains(t, string(data), "甲簡介", "新簡介")
}

// B21：可同步與本機限定的概覽同時存在時，不論更新會選用哪一份，都由使用者先決定，不寫入任何檔案。
func TestProjectUpdateStopsWhenSyncedAndLocalOverviewsCoexist(t *testing.T) {
	const synced, local = "project-overviews/@.md", "private/project-overviews/@.md"
	for name, c := range map[string]struct {
		current, other string // 相對於記憶庫，@ 是專案識別
		byHand         bool   // 另一份是手寫內容
	}{
		"本機限定的副檔名大寫": {synced, "private/project-overviews/@.MD", false},
		"本機限定在其他目錄":  {synced, "private/notes/x.md", false},
		"本機限定的目錄大小寫": {synced, "Private/project-overviews/@.md", false},
		"本機限定已封存":    {synced, "private/archive/x.md", false},
		"本機限定是手寫內容":  {synced, local, true},
		"選用的是本機限定":   {local, "project-overviews/@.MD", false},
		"可同步的是手寫內容":  {local, synced, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newReadFixture(t)
			gone := newRepo(t, filepath.Join(f.home, "丁"), "丁", "https://git.example.invalid/team/d.git")
			id := idIn(t, munin(t, exitOK, "project-update", "--dir", gone, "--summary", "丁簡介"))
			clone := copyDir(t, gone, filepath.Join(f.home, "未登記")) // 由 Git 紀錄認出，本機沒有對照
			at := func(name string) string {
				return filepath.Join(f.library, filepath.FromSlash(strings.ReplaceAll(name, "@", id)))
			}
			data, err := os.ReadFile(at(synced))
			if err != nil {
				t.Fatal(err)
			}
			os.Remove(at(synced))
			write(t, at(c.current), string(data))
			if c.byHand {
				write(t, at(c.other), "丁的手寫概覽\n")
			} else {
				write(t, at(c.other), string(data))
			}
			t.Chdir(gone) // 專案由工作目錄決定，在甲宣告丁不會讀到丁的內容
			wantContains(t, munin(t, exitOK, "memory-search", "--deep", "--budget", "2000", "丁"), "本機限定")
			t.Chdir(f.a)
			wantLacks(t, munin(t, exitOK, "memory-search", "--deep", "--budget", "2000", "--project", id, "丁"), "本機限定")

			version := seen(t, gone)
			before := snapshot(t, f.home)
			for _, args := range [][]string{{"--dir", gone}, {"--dir", clone}, {"--dir", f.a, "--project", id}} {
				for _, more := range [][]string{nil, {"--seen", version}} {
					out := munin(t, exitNeedsConfirm, append(append([]string{"project-update", "--progress", "只留本機"}, args...), more...)...)
					wantContains(t, out, "尚未變更", "可同步與本機限定", "保留哪一份", at(c.current), at(c.other))
				}
			}
			wantSame(t, before, snapshot(t, f.home))

			os.Remove(at(c.other)) // 使用者決定後即可更新，進度留在保留的那一份所在的範圍
			munin(t, exitOK, "project-update", "--dir", gone, "--seen", version, "--progress", "只留本機")
			for name, content := range snapshot(t, f.library) {
				if strings.Contains(content, "只留本機") && strings.HasPrefix(name, "private/") != (c.current == local) {
					t.Errorf("進度出現在 %s", name)
				}
			}
		})
	}

	// 保存範圍相同的舊副本不會讓進度換到另一個範圍，照常更新。
	f := newReadFixture(t)
	data, _ := os.ReadFile(filepath.Join(f.library, "project-overviews", f.idA+".md"))
	write(t, filepath.Join(f.library, "archive", "x.md"), string(data))
	munin(t, exitOK, "project-update", "--dir", f.a, "--seen", seen(t, f.a), "--progress", "下一步")

	// 連到記憶庫以外或已失效的連結讀取看不到，不算另一份。經由連結才成為本機限定的仍算。
	outside, link := filepath.Join(t.TempDir(), "x.md"), filepath.Join(f.library, "private", "x.md")
	write(t, outside, string(data))
	if os.MkdirAll(filepath.Dir(link), 0o700) != nil || os.Symlink(outside, link) != nil {
		t.Skip("無法建立符號連結")
	}
	if err := os.Symlink("不存在.md", filepath.Join(f.library, "private", "y.md")); err != nil {
		t.Fatal(err)
	}
	munin(t, exitOK, "project-update", "--dir", f.a, "--seen", seen(t, f.a), "--progress", "再下一步")
	write(t, filepath.Join(f.library, "private", "x.txt"), string(data))
	for link, target := range map[string]string{"archive/y.md": "../private/x.txt", "private/z.md": "../archive/x.md"} { // 名稱或實際位置在 private/ 都是本機限定
		link := filepath.Join(f.library, filepath.FromSlash(link))
		if err := os.Symlink(filepath.FromSlash(target), link); err != nil {
			t.Fatal(err)
		}
		out := munin(t, exitNeedsConfirm, "project-update", "--dir", f.a, "--seen", seen(t, f.a), "--progress", "只留本機")
		wantContains(t, out, "保留哪一份", link)
		os.Remove(link)
	}
}

// F10：有檔案或目錄讀不到，無法確認其他位置有沒有概覽時，說明原因與下一步。與判斷無關的檔案不影響更新。
func TestProjectUpdateExplainsWhatItCannotConfirm(t *testing.T) {
	for name, c := range map[string]struct {
		unreadable string
		missing    bool // 標準位置沒有概覽
		code       int
	}{
		"沒有概覽":           {"decisions/a.md", true, exitFailed},
		"沒有概覽，整個目錄讀不到":   {"decisions", true, exitFailed},
		"可同步的概覽與本機限定的檔案": {"private/notes.md", false, exitFailed},
		"可同步的概覽與整個本機限定":  {"private", false, exitFailed},
		"可同步的概覽與可同步的檔案":  {"decisions/a.md", false, exitOK},
		"標準目錄內的其他檔案":     {"private/project-overviews/other.md", false, exitFailed}, // F12
	} {
		t.Run(name, func(t *testing.T) {
			f := newReadFixture(t)
			for _, file := range []string{"decisions/a.md", "private/notes.md", "private/project-overviews/other.md"} {
				write(t, filepath.Join(f.library, filepath.FromSlash(file)), "樣本\n")
			}
			version := seen(t, f.a)
			if c.missing {
				os.Remove(filepath.Join(f.library, "project-overviews", f.idA+".md"))
			}
			path := filepath.Join(f.library, filepath.FromSlash(c.unreadable))
			before := snapshot(t, f.home)
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			os.Chmod(path, 0)
			defer os.Chmod(path, info.Mode())
			if _, err := os.ReadFile(path); !os.IsPermission(err) {
				t.Skip("這個環境無法模擬沒有讀取權限")
			}
			out := munin(t, c.code, "project-update", "--dir", f.a, "--seen", version, "--progress", "下一步")
			if name == "標準目錄內的其他檔案" {
				wantContains(t, munin(t, exitFailed, "project-show", "--dir", f.a), "無法確認", "讀取權限", path)
			}
			os.Chmod(path, info.Mode())
			if c.code == exitOK {
				return
			}
			wantContains(t, out, "無法確認", "概覽", "未變更任何資料", "讀取權限", path)
			wantSame(t, before, snapshot(t, f.home))
		})
	}
}

// B19：概覽與每日摘要的檢查全部通過才寫入，失敗時對照、摘要與概覽都不變。
func TestProjectUpdateWritesNothingWhenAnyCheckFails(t *testing.T) {
	const overview, daily = "project-overviews/@.md", "daily/2026-02-03.md"
	broken := func(t *testing.T, path string) {
		data, _ := os.ReadFile(path)
		write(t, path, string(data)+"\n## manual\n\xff\n")
	}
	linked := func(to string) func(*testing.T, string) {
		return func(t *testing.T, path string) {
			data, _ := os.ReadFile(path)
			target := filepath.Join(filepath.Dir(path), filepath.FromSlash(to))
			write(t, target, string(data))
			os.Remove(path)
			if os.Symlink(target, path) != nil {
				t.Skip("無法建立符號連結")
			}
		}
	}
	for name, c := range map[string]struct {
		file string
		edit func(*testing.T, string)
	}{
		"概覽編碼錯誤":   {overview, broken},
		"摘要編碼錯誤":   {daily, broken},
		"概覽連到庫外":   {overview, linked("../../外部.md")},
		"摘要連到庫外":   {daily, linked("../../外部.md")},
		"概覽連到封存":   {overview, linked("../archive/x.md")},
		"摘要連到封存":   {daily, linked("../archive/x.md")},
		"摘要連到可攜需求": {daily, linked("../environment/x.md")},
	} {
		t.Run(name, func(t *testing.T) {
			onDay(t, "2026-02-03")
			f := newReadFixture(t)
			version := seen(t, f.a)
			moved := f.a + "-搬移" // 原位置改名，成功時會更新本機對照
			chdir(t, f.home)     // 使用中的目錄在 Windows 不能搬移
			if err := os.Rename(f.a, moved); err != nil {
				t.Fatal(err)
			}
			chdir(t, moved)
			c.edit(t, filepath.Join(f.library, filepath.FromSlash(strings.ReplaceAll(c.file, "@", f.idA))))
			before := snapshot(t, f.home)
			for _, id := range [][]string{{"--project", f.idA}, {"--new"}} {
				var out strings.Builder
				args := append([]string{"project-update", "--dir", moved, "--seen", version, "--progress", "next"}, id...)
				if c.file == overview && id[0] == "--new" {
					continue // 新專案不使用這份概覽
				}
				if id[0] == "--new" {
					args = append([]string{"project-update", "--dir", moved, "--progress", "next"}, id...)
				}
				if code := run(args, &out, &out); code == exitOK {
					t.Errorf("%v 應失敗：\n%s", args, out.String())
				}
				wantLacks(t, out.String(), "已保存")
				wantSame(t, before, snapshot(t, f.home))
			}
			wantLacks(t, munin(t, exitOK, "memory-search", "--project", f.idA, "next"), "- next")
			if name == "概覽編碼錯誤" { // 與 memory-read 相同，不提供其中的內容
				unknown := munin(t, exitOK, "memory-read", "--project", f.idA)
				wantLacks(t, unknown, f.idA) // 專案不明時不採用宣告，也不提其他專案的檔案
				wantContains(t, unknown, "未提供")
				wantLacks(t, munin(t, exitUsage, "project-show", "--project", f.idA), "甲簡介", "甲進度")
				chdir(t, f.home)
				if err := os.Rename(moved, f.a); err != nil { // 移回登記的位置
					t.Fatal(err)
				}
				chdir(t, f.a)
				wantContains(t, munin(t, exitOK, "memory-read", "--project", f.idA), f.idA+".md：無法讀取")
			}
		})
	}
}

// 窮舉欄位與位置的組合：讀取視為紅燈或要求先確認的內容，未經本人確認不能更正；回報已保存的內容一定讀得到。
func TestJudgementHoldsForEveryCombination(t *testing.T) {
	library := newMemory(t)
	places := []string{"lessons/red/a.md", "lessons/yellow/a.md", "lessons/a.md", "notes.md", "archive/a.md", "history/a.md", "project-overviews/p-1.md", "private/lessons/red/a.md", "team/a.md"}
	if err := os.MkdirAll(filepath.Join(library, "team"), 0o700); err != nil {
		t.Fatal(err)
	}
	if os.Symlink(filepath.Join(library, "team"), filepath.Join(library, "linked")) == nil {
		os.MkdirAll(filepath.Join(library, "lessons"), 0o700)
		os.Symlink(filepath.Join(library, "team"), filepath.Join(library, "lessons", "orange")) // team/ 也以橘燈目錄的名稱讀到
	}
	saved := 0
	for _, place := range places {
		path := filepath.Join(library, filepath.FromSlash(place))
		for _, kind := range []string{"lesson", "Lesso", "rule"} {
			for _, level := range []string{"red", "rde", "", "yellow"} {
				for _, status := range []string{"active", "actve", "archived", "pending"} {
					text := item(50, "部署", kind, `"global"`, status, `,"level":"`+level+`","reason":"原因"`, "舊內容")
					write(t, path, text)
					check, search := munin(t, exitOK, "memory-check", "--project", "p-1"), munin(t, exitOK, "memory-search", "--project", "p-1", "部署")
					guarded := strings.Contains(check+search, "[紅燈]") || strings.Contains(check+search, askFirst)
					for _, more := range [][]string{nil, {"--confirm"}, {"--confirm", "--level", "red"}} {
						args := append([]string{"memory-write", "--project", "p-1", "--basis", "requested", "--id", "m-0000000000000032", "--seen", memory.ParseDocument([]byte(text)).Entries()[0].Version(), "--body", "新內容"}, more...)
						var buffer strings.Builder
						code := run(args, &buffer, &buffer)
						name := strings.Join([]string{place, kind, level, status}, "｜") + strings.Join(more, " ")
						data, _ := os.ReadFile(path)
						switch {
						case code != exitOK:
							if place != "lessons/red/a.md" && string(data) != text {
								t.Errorf("%s 未保存卻改變檔案", name)
							}
						case more == nil && guarded:
							t.Errorf("%s 讀取要求先確認，寫入卻直接保存：\n%s\n%s", name, check, buffer.String())
						default:
							saved++
							if out := munin(t, exitOK, "memory-search", "--project", "p-1", "部署"); !strings.Contains(out, "新內容") || strings.Contains(out, "缺口") {
								t.Errorf("%s 回報已保存，讀取卻不同：\n%s", name, out)
							}
						}
						for _, moved := range []string{"lessons/red/global.md", "private/lessons/red/global.md"} { // 指定等級時移到對應目錄
							os.Remove(filepath.Join(library, filepath.FromSlash(moved)))
						}
						write(t, path, text)
					}
				}
			}
		}
		os.Remove(path)
	}
	if saved == 0 {
		t.Error("沒有任何組合可以保存，測試沒有意義")
	}
	t.Logf("可以保存的組合：%d", saved)
}
