//go:build unix

package offline

import (
	"cmp"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"milktea-munin/environment"
	"milktea-munin/memory"
)

const secret = "ghp_" + "Synthetic0000000000000000000000000000"

var versions = regexp.MustCompile(`版本：([0-9a-f]{64})`)

func pair(t *testing.T) (a, b *device, remote string) {
	t.Helper()
	remote = bareRemote(t)
	return newDevice(t, "agents-memory", remote), newDevice(t, "somewhere/else/memory", remote), remote
}

func (d *device) gitAt(dir string, args ...string) {
	d.t.Helper()
	d.run(0, filepath.Join(d.bin, "git"), append([]string{"-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid", "-C", dir}, args...)...)
}

// shareProject 讓兩台在不同路徑各有同一個專案的副本，遠端網址的寫法也不同。
func shareProject(a, b *device) {
	a.t.Helper()
	a.dir, b.dir = filepath.Join(a.home, "work", "app"), filepath.Join(b.home, "elsewhere", "renamed")
	a.write(filepath.Join(a.dir, "README.md"), "合成專案\n")
	a.gitAt(a.dir, "init", "-q")
	a.gitAt(a.dir, "add", ".")
	a.gitAt(a.dir, "commit", "-qm", "synthetic")
	a.gitAt(a.dir, "remote", "add", "origin", "https://git.example.invalid/team/app.git")
	a.gitAt(a.home, "clone", "-q", a.dir, b.dir)
	a.gitAt(b.dir, "remote", "set-url", "origin", "git@git.example.invalid:team/app.git")
}

// correct 更正一筆，內容以這台目前的版本為準。
func (d *device) correct(e memory.Entry, body string) string {
	d.t.Helper()
	return d.munin(0, "memory-write", "--basis", "requested", "--id", e.ID, "--seen", e.Version(), "--body", body)
}

func (d *device) on(command string, e memory.Entry) string {
	d.t.Helper()
	return d.munin(0, command, "--id", e.ID, "--seen", e.Version())
}

// published 是遠端全部歷史的路徑與內容，包含提交訊息。
func published(d *device, remote string) string {
	d.t.Helper()
	git := filepath.Join(d.bin, "git")
	var all strings.Builder
	for line := range strings.Lines(d.run(0, git, "-C", remote, "rev-list", "--all", "--objects")) {
		id, path, _ := strings.Cut(strings.TrimSpace(line), " ")
		all.WriteString(path + "\n" + d.run(0, git, "-C", remote, "cat-file", "-p", id) + "\n")
	}
	return all.String()
}

func unplug(t *testing.T, remote string) (plug func()) {
	t.Helper()
	if err := os.Rename(remote, remote+"-offline"); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := os.Rename(remote+"-offline", remote); err != nil {
			t.Fatal(err)
		}
	}
}

// A09：路徑不同的兩台認得同一專案，獨立修改都生效，矛盾保留雙方，路徑與憑證不進 Git。
func TestOfflineEditsMeetWithoutLeaks(t *testing.T) {
	t.Parallel()
	a, b, remote := pair(t)
	shareProject(a, b)
	project := regexp.MustCompile(`p-[0-9a-f]{16}`).FindString(a.munin(0, "project-update", "--name", "合成專案", "--progress", "共同起點"))
	a.prefer("回覆語言", "使用繁體中文回覆。")
	a.prefer("只留甲機", "合成私事。", "--private")
	a.sync()
	b.sync()
	has(t, "乙機的專案", b.munin(0, "project-show"), "合成專案（"+project+"）", b.dir, "共同起點")

	plug := unplug(t, remote)
	language := a.titled("回覆語言")
	decision := []string{"memory-write", "--basis", "requested", "--kind", "decision", "--scope", "project:" + project}
	a.correct(language, "使用英文回覆。")
	a.munin(0, append(decision, "--title", "甲機決定", "--body", "甲的獨立決定。")...)
	b.correct(language, "使用日文回覆。")
	b.munin(0, append(decision, "--title", "乙機決定", "--body", "乙的獨立決定。")...)
	// 憑證由命令擋下。使用者手動寫入的，留在這台並說明原因。
	b.munin(2, "memory-write", "--basis", "requested", "--kind", "preference", "--scope", "global", "--title", "代碼", "--body", secret)
	b.write(filepath.Join(b.library, "topics", "credential.md"), "手寫內容 "+secret+"\n")
	b.write(filepath.Join(b.library, "topics", "place.md"), "手寫內容位於 "+b.dir+"\n")
	plug()

	a.sync()
	out := b.sync()
	has(t, "乙機重連", out, "遠端：已同步", "待確認：1 項", "未納入同步：topics/credential.md", "未納入同步：topics/place.md")
	lacks(t, "乙機重連", out, secret)
	a.sync()

	for name, d := range map[string]*device{"甲機": a, "乙機": b} {
		has(t, name+"的讀取", d.munin(0, "memory-search", "獨立決定"), "甲的獨立決定。", "乙的獨立決定。")
		if e := d.titled("回覆語言"); e.Body != "使用英文回覆。" {
			t.Errorf("%s 的現值應是先到遠端的一方：%+v", name, e)
		}
		pending := d.entries("pending")
		if len(pending) != 1 || pending[0].Body != "使用日文回覆。" || pending[0].Replaces != language.ID {
			t.Errorf("%s 應保留另一方待確認：%+v", name, pending)
		}
	}
	for name, text := range map[string]string{"遠端歷史": published(a, remote), "甲機的副本": a.texts(), "追蹤清單": a.git("ls-files") + b.git("ls-files")} {
		lacks(t, name, text, b.home, secret, "credential.md", "place.md")
		if name != "甲機的副本" { // 它的檔案路徑就在甲機的家目錄
			lacks(t, name, text, a.home, "合成私事")
		}
	}
	lacks(t, "追蹤清單", a.git("ls-files")+b.git("ls-files"), "private/")
	lacks(t, "乙機的副本", b.texts(), a.home, "合成私事")

	// 使用者在乙機決定，甲機取得同一個結果。
	pending, current := b.entries("pending")[0], b.titled("回覆語言")
	b.munin(0, "memory-pending", "--id", pending.ID, "--seen", pending.Version(), "--current", current.Version(), "--accept")
	a.sync()
	if e := a.titled("回覆語言"); e.Body != "使用日文回覆。" || len(a.entries("pending")) != 0 {
		t.Errorf("甲機應採用使用者的決定：%+v", e)
	}
}

// readOnly 讓目錄與其下的目錄暫時不能寫入，模擬儲存中斷。只鎖住最上層時，Git 仍可能寫進既有的子目錄。
func readOnly(t *testing.T, dir string) (restore func()) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root 不受檔案權限限制，無法模擬儲存失敗")
	}
	chmod := func(mode os.FileMode) error {
		return filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
			if err == nil && entry.IsDir() {
				err = os.Chmod(path, mode)
			}
			return err
		})
	}
	restore = func() { _ = chmod(0o700) }
	t.Cleanup(restore)
	if err := chmod(0o500); err != nil {
		t.Fatal(err)
	}
	return restore
}

// A14：本機儲存中斷時不回報保存成功，既有內容、復原內容與另一台的副本都保留，恢復後重做即可。
func TestInterruptedStorageIsReportedAndResumed(t *testing.T) {
	t.Parallel()
	a, b, _ := pair(t)
	a.prefer("回覆語言", "使用繁體中文回覆。")
	a.sync()
	b.sync()
	e := a.titled("回覆語言")
	before := a.texts()

	// 記憶檔案不能寫入。
	restore := readOnly(t, a.library)
	out := a.munin(1, "memory-write", "--basis", "requested", "--id", e.ID, "--seen", e.Version(), "--body", "使用英文回覆。")
	has(t, "更正失敗", out, "失敗", "本機：未保存")
	lacks(t, "更正失敗", out, "已保存（", "已記在")
	out = a.munin(1, "memory-forget", "--id", e.ID, "--seen", e.Version())
	lacks(t, "遺忘失敗", out, "已停止使用")
	has(t, "遺忘失敗後的復原清單", a.munin(0, "memory-restore"), "可復原：0 筆")
	restore()
	if a.texts() != before {
		t.Error("失敗後記憶庫應不變")
	}

	// 檔案可以寫入，Git 不能。
	restore = readOnly(t, filepath.Join(a.library, ".git", "objects"))
	out = a.correct(e, "使用英文回覆。")
	has(t, "只有檔案保存", out, "本機：已保存", "遠端：尚未同步", "本機 Git 尚未提交")
	out = a.munin(1, "memory-sync")
	has(t, "Git 失敗", out, "本機 Git：未完成", "遠端：尚未同步")
	lacks(t, "Git 失敗", out, "已同步", "已提交")
	b.sync()
	if got := b.titled("回覆語言").Body; got != "使用繁體中文回覆。" {
		t.Errorf("乙機應維持原有內容：%s", got)
	}
	restore()
	has(t, "恢復後", a.sync(), "本機 Git：已提交", "遠端：已同步")
	b.sync()
	if got := b.titled("回覆語言").Body; got != "使用英文回覆。" {
		t.Errorf("乙機應取得更正：%s", got)
	}
}

// A14：遠端連不上、拒絕或推送途中強制結束，都分開回報本機與遠端，恢復後續做。
func TestInterruptedRemoteIsReportedAndResumed(t *testing.T) {
	t.Parallel()
	a, b, remote := pair(t)
	a.prefer("起點", "合成起點。")
	a.sync()
	b.sync()
	hook := filepath.Join(remote, "hooks", "pre-receive")
	setHook := func(script string) {
		a.write(hook, "#!/bin/sh\n"+script+"\n")
		a.must(os.Chmod(hook, 0o700))
	}
	started := filepath.Join(t.TempDir(), "started")

	for _, c := range []struct {
		name, body string
		stop       func() (resume func())
	}{
		{"連不上", "離線時保存。", func() func() { return unplug(t, remote) }},
		{"拒絕", "被拒時保存。", func() func() { setHook("exit 1"); return func() { a.must(os.Remove(hook)) } }},
	} {
		resume := c.stop()
		has(t, c.name, a.prefer(c.name, c.body), "本機：已保存", "同步：遠端尚未同步")
		out := a.munin(1, "memory-sync")
		has(t, c.name, out, "遠端：尚未同步", "本機內容仍保留")
		lacks(t, c.name, out, "遠端：已同步")
		has(t, c.name+"的設定中心", a.munin(0, "settings"), "尚未同步")
		has(t, c.name+"的本機提交", a.git("show", "HEAD:PREFERENCES.md"), c.body)
		resume()
		has(t, c.name+"恢復後", a.sync(), "遠端：已同步")
		b.sync()
		if got := b.titled(c.name).Body; got != c.body {
			t.Errorf("%s：乙機沒有取得內容：%s", c.name, got)
		}
	}

	a.write(filepath.Join(a.library, "topics", "killed.md"), "強制結束前手寫的內容。\n")
	setHook(": > '" + started + "'; exec /bin/sleep 60")
	cmd := a.command(program, "memory-sync")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // 連同 Git 一起結束，如同斷電
	a.must(cmd.Start())
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(end) {
			t.Fatal("推送沒有開始")
		}
	}
	a.must(syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL))
	_ = cmd.Wait()
	a.must(os.Remove(hook))
	lacks(t, "強制結束後的遠端", published(a, remote), "強制結束前")
	has(t, "強制結束後續做", a.sync(), "遠端：已同步")
	b.sync()
	has(t, "乙機", b.texts(), "強制結束前手寫的內容。")
}

const (
	chatEditor = "00000000-0000-4000-8000-000000000001"
	chatTheme  = "00000000-0000-4000-8000-000000000002"
	chatLater  = "00000000-0000-4000-8000-000000000003"
)

func chat(id, name string, texts ...string) string {
	var said []string
	for i, text := range texts {
		said = append(said, `{"sender":"human","text":"`+text+`","created_at":"2026-01-0`+string(rune('2'+i))+`T12:00:00Z"}`)
	}
	return `{"uuid":"` + id + `","name":"` + name + `","chat_messages":[` + strings.Join(said, ",") + `]}`
}

// export 寫入這台下載的匯出檔。兩台的位置不同，對話識別相同。
func (d *device) export(chats ...string) {
	d.t.Helper()
	d.write(filepath.Join(d.home, "downloads", "claude.json"), "["+strings.Join(chats, ",")+"]")
}

func (d *device) allowExport() {
	d.t.Helper()
	d.munin(0, "settings", "--set", "history_import=full", "--layer", "local", "--confirm")
	d.munin(0, "memory-import-source", "--allow", "claude-export", "--path", filepath.Join(d.home, "downloads", "claude.json"), "--confirm")
}

// allowNote 授權這台自己的一份指定文件。
func (d *device) allowNote() {
	d.t.Helper()
	path := filepath.Join(d.home, "notes", "habits.md")
	d.write(path, "# 習慣\n- 我偏好合成編輯器。\n- 我偏好合成主題。\n")
	d.munin(0, "memory-import-source", "--allow", "document", "--path", path, "--confirm")
}

// allowMemory 授權這台自己的 Claude Code 原生記憶，兩台的內容相同。
func (d *device) allowMemory() {
	d.t.Helper()
	root := filepath.Join(d.home, ".claude", "projects")
	d.write(filepath.Join(root, "synthetic", "memory", "MEMORY.md"), "# 習慣\n- 我偏好合成編輯器。\n- 我偏好合成主題。\n")
	d.munin(0, "memory-import-source", "--allow", "claude-memory", "--path", root, "--confirm")
}

// save 把待分類中含 text 的一項保存為偏好，沒有另外指定範圍等欄位時為全域。
func (d *device) save(text, title, body string, more ...string) memory.Entry {
	d.t.Helper()
	if len(more) == 0 {
		more = []string{"--scope", "global"}
	}
	out := d.munin(0, "memory-import")
	for _, item := range strings.Split(out, "\n代號：")[1:] {
		if ref, rest, _ := strings.Cut(item, "\n"); strings.Contains(strings.Split(rest, "\n\n")[0], text) {
			d.munin(0, append([]string{"memory-import-apply", "--item", ref, "--kind", "preference", "--title", title, "--body", body}, more...)...)
			return d.titled(title)
		}
	}
	d.t.Fatalf("待分類中沒有 %q：\n%s", text, out)
	return memory.Entry{}
}

var (
	editor = chat(chatEditor, "合成編輯器對話", "我偏好合成編輯器。")
	theme  = chat(chatTheme, "合成主題對話", "我偏好合成主題。")
	later  = chat(chatLater, "合成字型對話", "我偏好合成字型。")
)

// importedPair 的甲機已由同一份匯出檔保存兩筆並同步，乙機授權了自己下載的同一份匯出檔。
func importedPair(t *testing.T) (a, b *device, forgotten memory.Entry) {
	t.Helper()
	a, b, _ = pair(t)
	for _, d := range []*device{a, b} {
		d.export(editor, theme)
		d.allowExport()
	}
	forgotten = a.save("合成編輯器", "編輯器", "使用合成編輯器。")
	a.save("合成主題", "主題", "使用合成主題。")
	a.sync()
	return a, b, forgotten
}

// wantGone 確認遺忘的對話沒有回來：Keeper 的 history-index 與使用者的匯入都不列出也不重建索引，查找與讀取都不供應。
// 另一台沒有排除紀錄，只在對話沒有新內容、也沒有自己的索引時成立，見 TestTheOtherDeviceDecidesForItself。
func (d *device) wantGone(where string) {
	d.t.Helper()
	none := memory.Context{AI: memory.None, Account: memory.None, Project: memory.None, Environment: environment.Current(), Ephemeral: "0"}
	report, err := memory.Import(memory.ImportRequest{RuntimeRoot: d.runtimeRoot(), Context: none, Here: none.Environment, Kind: memory.ImportChats}) // 與 Keeper 相同
	d.must(err)
	for _, c := range report.Candidates {
		lacks(d.t, where+"的 Keeper 匯入", c.Text, "合成編輯器")
	}
	lacks(d.t, where+"的記憶庫", d.texts(), "使用合成編輯器。")
	lacks(d.t, where+"的查找", d.munin(0, "memory-search", "--deep", "合成", "編輯器"), "合成編輯器", d.chatRef())
	lacks(d.t, where+"的讀取", d.munin(0, "memory-read"), "合成編輯器")
	out := d.munin(0, "memory-import")
	lacks(d.t, where+"的重匯", out, "合成編輯器", d.chatRef())
	for _, e := range d.entries("") {
		if slices.ContainsFunc(e.Sources, func(s string) bool { return strings.HasPrefix(s, d.chatRef()) }) {
			d.t.Errorf("%s不應再有這個對話的條目：%+v", where, e)
		}
	}
}

// chatRef 是遺忘的對話在條目來源中的識別，各設備相同。
func (d *device) chatRef() string { return "claude-chat:11e594f481958c10" }

// A07：更正只用新值，封存可追溯，遺忘不經重匯、摘要或另一台復活，同源的其他資料仍可匯入，30 天內可復原、期滿移除。
func TestLifecycleSurvivesSyncAndReimport(t *testing.T) {
	t.Parallel()
	a, b, editorEntry := importedPair(t)
	a.prefer("回覆語言", "使用繁體中文回覆。")
	a.prefer("舊流程", "合成舊流程。")
	a.sync()
	b.sync()
	b.munin(0, "memory-import") // 遺忘以前匯入過，沒有匯入過的情況見 TestTheOtherDeviceDecidesForItself

	a.correct(a.titled("回覆語言"), "使用英文回覆。")
	a.on("memory-archive", a.titled("舊流程"))
	has(t, "遺忘", a.on("memory-forget", editorEntry), "已停止使用", "歷史索引 1 筆", "1 個來源項目不再匯入", "遠端：尚未同步")
	a.sync()
	b.sync()

	for round := range 2 { // 重複匯入與同步，結果不變
		for name, d := range map[string]*device{"甲機": a, "乙機": b} {
			d.wantGone(name)
			has(t, name+"的更正", d.munin(0, "memory-read"), "使用英文回覆。")
			lacks(t, name+"的更正", d.munin(0, "memory-search", "--deep", "回覆"), "使用繁體中文回覆。")
			lacks(t, name+"的封存", d.munin(0, "memory-read")+d.munin(0, "memory-search", "流程"), "合成舊流程。")
			has(t, name+"的封存", d.munin(0, "memory-search", "--deep", "流程"), "合成舊流程。", "已封存")
			has(t, name+"的同源資料", d.munin(0, "memory-search", "--deep", "主題"), "使用合成主題。")
		}
		if round == 0 { // 同一份來源之後新增的資料照常匯入
			for _, d := range []*device{a, b} {
				d.export(editor, theme, later)
			}
			b.save("合成字型", "字型", "使用合成字型。")
		}
		b.sync()
		a.sync()
	}
	a.titled("字型")

	// 復原內容只在執行遺忘的甲機。
	has(t, "乙機的復原清單", b.munin(0, "memory-restore"), "可復原：0 筆")
	b.munin(2, "memory-restore", "--id", editorEntry.ID)
	a.munin(0, "memory-restore", "--id", editorEntry.ID)
	a.sync()
	b.sync()
	for _, d := range []*device{a, b} {
		if e := d.titled("編輯器"); e.Version() != editorEntry.Version() {
			t.Errorf("復原後應與遺忘前相同：%+v", e)
		}
		has(t, "復原後的索引", d.munin(0, "memory-search", "--deep", "編輯器"), d.chatRef())
	}

	// 以指定的時間核對期限，只在甲機的本機狀態，不改變記憶庫。
	out := a.on("memory-forget", editorEntry)
	at := time.Now()
	context := memory.Context{AI: memory.None, Account: memory.None, Project: memory.None, Environment: memory.None, Ephemeral: "0"}
	recoverable := func(now time.Time) int {
		list, damaged, err := memory.Recoverables(a.runtimeRoot(), context, now)
		if err != nil || len(damaged) > 0 {
			t.Fatal(err, damaged)
		}
		return len(list)
	}
	early, late := at.Add(memory.RecoveryPeriod-time.Minute), at.Add(memory.RecoveryPeriod+time.Minute)
	a.must(memory.RemoveExpired(a.runtimeRoot(), early))
	if n := recoverable(early); n != 1 {
		t.Errorf("期限前應可復原，實際 %d 筆：\n%s", n, out)
	}
	a.must(memory.RemoveExpired(a.runtimeRoot(), late))
	if n := recoverable(late); n != 0 {
		t.Errorf("期滿後不應可復原，實際 %d 筆", n)
	}
	for _, name := range []string{"forgotten.json", "forgotten.key"} {
		if _, err := os.Stat(filepath.Join(a.runtimeRoot(), name)); !os.IsNotExist(err) {
			t.Errorf("期滿後應移除 %s：%v", name, err)
		}
	}
	a.sync()
	b.sync()
	a.wantGone("期滿後的甲機")
	has(t, "期滿後仍排除", a.munin(2, "memory-history", a.chatRef()), "這個項目已排除")
	b.wantGone("期滿後的乙機")
}

// 一台遺忘、另一台離線修改：修改不遺失，但只是待確認，日常讀取不供應。只改標題時，待確認內容仍含遺忘的正文。
func TestForgetMeetsAnOfflineCorrection(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ field, value, title, body string }{
		{"--body", "使用英文回覆。", "回覆語言", "使用英文回覆。"},
		{"--title", "對話語言", "對話語言", "使用繁體中文回覆。"},
	} {
		t.Run(c.field, func(t *testing.T) {
			a, b, remote := pair(t)
			a.prefer("回覆語言", "使用繁體中文回覆。")
			a.sync()
			b.sync()
			e := a.titled("回覆語言")
			plug := unplug(t, remote)
			a.on("memory-forget", e)
			b.munin(0, "memory-write", "--basis", "requested", "--id", e.ID, "--seen", e.Version(), c.field, c.value)
			plug()
			a.sync()
			has(t, "乙機", b.sync(), "待確認：1 項")
			a.sync()
			for name, d := range map[string]*device{"甲機": a, "乙機": b} {
				lacks(t, name+"的日常讀取", d.munin(0, "memory-read"), "回覆。")
				if p := d.entries(""); len(p) != 1 || p[0].Status != "pending" || p[0].Title != c.title || p[0].Body != c.body {
					t.Errorf("%s 應只有待確認的修改：%+v", name, p)
				}
			}
		})
	}
}

// 兩台同一天各自更新進度，合併後的摘要視為使用者的內容：遺忘概覽時不移出，但會列出位置與處理命令，照做後兩台都清除。
// 進度的時間由測試指定，因此不受執行當天與跨日影響。
func TestForgettingAnOverviewListsTheMergedDaily(t *testing.T) {
	t.Parallel()
	for _, day := range []string{"2026-12-31", "2027-01-01"} {
		t.Run(day, func(t *testing.T) {
			a, b, remote := pair(t)
			shareProject(a, b)
			now, err := time.ParseInLocation(time.DateTime, day+" 23:59:30", time.Local)
			a.must(err)
			progress := func(d *device, name, text string) {
				t.Helper()
				context := memory.Context{AI: memory.None, Account: memory.None, Environment: environment.Current(), Dir: d.dir, Ephemeral: "0"}
				u := memory.ProjectUpdate{RuntimeRoot: d.runtimeRoot(), Context: context, Dir: d.dir, Name: name, Progress: text, Now: now}
				if name == "" {
					u.Seen = versions.FindStringSubmatch(d.munin(0, "project-show"))[1]
				}
				_, _, err := memory.UpdateProject(u)
				d.must(err)
			}
			progress(a, "合成專案", "共同起點")
			a.sync()
			b.sync()
			plug := unplug(t, remote)
			progress(a, "", "甲機完成檢查")
			progress(b, "", "乙機完成測試")
			plug()
			a.sync()
			b.sync()
			a.sync()
			var overview, daily memory.Entry
			for _, e := range a.entries("active") {
				switch e.Kind {
				case "overview":
					overview = e
				case "daily":
					daily = e
				}
			}
			if _, err := os.Stat(filepath.Join(a.library, "daily", day+".md")); err != nil {
				t.Error("摘要應在指定的日期：", err)
			}
			has(t, "合併的摘要", daily.Body, "共同起點", "甲機完成檢查", "乙機完成測試")
			has(t, "遺忘概覽", a.on("memory-forget", overview), "仍讀得到這份進度", daily.ID, daily.Version())
			a.on("memory-forget", daily)
			a.sync()
			b.sync()
			for name, d := range map[string]*device{"甲機": a, "乙機": b} {
				lacks(t, name, d.texts(), "共同起點", "甲機完成檢查", "乙機完成測試")
			}
		})
	}
}

var newMessage = chat(chatEditor, "合成編輯器對話", "我偏好合成編輯器。", "合成編輯器改用新版。")

func (d *device) purge(e memory.Entry) {
	d.t.Helper()
	code := regexp.MustCompile(`範圍代碼：(\S+)`).FindStringSubmatch(d.munin(3, "memory-purge", "--id", e.ID))[1]
	has(d.t, "徹底刪除", d.munin(0, "memory-purge", "--id", e.ID, "--confirm", code), "已清除，無法復原", "遠端已同步")
}

// 防止重匯的紀錄只在執行遺忘或徹底刪除的那個環境。乙機以 history_import=full 匯入同一來源時會再列為待分類，由乙機排除或遺忘。
// 還沒有保存決定時只有索引，保存之後見 TestSavingAgainBringsItBack。
func TestTheOtherDeviceDecidesForItself(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(a *device, e memory.Entry){
		"遺忘":   func(a *device, e memory.Entry) { a.on("memory-forget", e) },
		"徹底刪除": (*device).purge,
	} {
		for _, c := range []struct {
			name          string
			before, after func(b *device)
			indexed       bool // 遺忘以前乙機就有自己的索引
		}{
			{"乙機第一次匯入", func(b *device) { b.sync() }, func(b *device) { // 沒有匯入過時還不能排除
				has(b.t, "預先排除", b.munin(2, "memory-import-apply", "--item", b.chatRef(), "--exclude"), "沒有這個對話的匯入紀錄")
			}, false},
			{"乙機匯入過而對話有新訊息", func(b *device) { b.sync(); b.munin(0, "memory-import") }, func(b *device) { b.export(newMessage, theme) }, false},
			{"乙機已離線建了自己的索引", func(b *device) {
				b.munin(0, "settings", "--set", "sync_timing=manual", "--layer", "local")
				b.munin(0, "memory-import")
			}, func(*device) {}, true},
		} {
			t.Run(name+"，"+c.name, func(t *testing.T) {
				t.Parallel()
				a, b, e := importedPair(t)
				c.before(b)
				end(a, e)
				b.sync()
				if got := b.hasIndex(); got != c.indexed {
					t.Errorf("同步後乙機有索引為 %v，應為 %v", got, c.indexed)
				}
				c.after(b)
				ref := regexp.MustCompile(`代號：(` + b.chatRef() + `\S*)`).FindStringSubmatch(b.munin(0, "memory-import"))
				if ref == nil || !b.hasIndex() {
					t.Fatal("乙機應列為待分類，並有自己的索引")
				}
				for range 2 {
					b.sync()
					a.sync()
				}
				for who, d := range map[string]*device{"甲機": a, "乙機": b} { // 還沒有保存決定時，只有索引的來源與日期
					lacks(t, who+"的記憶庫", d.texts(), "合成編輯器")
				}
				lacks(t, "甲機的重匯", a.munin(0, "memory-import"), "合成編輯器")
				lacks(t, "甲機的查找", a.munin(0, "memory-search", "--deep", a.chatRef()), "合成編輯器")
				has(t, "甲機的原文", a.munin(2, "memory-history", a.chatRef()), "這個項目已排除")
				has(t, "乙機的原文", b.munin(0, "memory-history", b.chatRef()), "合成編輯器")
				has(t, "乙機的查找另有本機的主題", b.munin(0, "memory-search", "--deep", b.chatRef()), "合成編輯器對話")
				has(t, "同步的索引", a.texts(), "- 來源：Claude 匯出檔", "- 期間：", "則訊息", `"scope":["global"]`, "munin memory-history "+a.chatRef())

				index := ""
				latest := chat(chatEditor, "合成編輯器對話", "我偏好合成編輯器。", "合成編輯器改用新版。", "合成編輯器再改用另一版。")
				if c.indexed { // 遺忘索引會一併排除對話
					for _, e := range b.entries("") {
						if slices.Equal(e.Sources, []string{b.chatRef()}) {
							if name == "徹底刪除" { // 偏好以封存代替遺忘時，索引不能封存，要指定這次的動作
								b.munin(0, "settings", "--set", "forget_action=archive", "--layer", "local")
								b.munin(2, "memory-forget", "--id", e.ID, "--seen", e.Version())
								b.munin(0, "memory-history", b.chatRef()) // 也沒有排除
							}
							has(t, "乙機遺忘索引", b.munin(0, "memory-forget", "--id", e.ID, "--seen", e.Version(), "--action", "forget"), "1 個來源項目不再匯入")
							index = e.ID
						}
					}
				} else {
					item := map[string]string{"遺忘": ref[1], "徹底刪除": b.chatRef()}[name] // 列出的代號或對話識別都可以
					has(t, "乙機排除", b.munin(0, "memory-import-apply", "--item", item, "--exclude"), "已排除")
				}
				if b.hasIndex() == c.indexed {
					t.Error("排除時保留索引，遺忘索引時移除")
				}
				b.export(latest, theme)
				lacks(t, "乙機處理後的重匯", b.munin(0, "memory-import"), "合成編輯器")
				has(t, "乙機處理後的原文", b.munin(2, "memory-history", b.chatRef()), "這個項目已排除")
				b.sync()
				a.sync()
				if a.hasIndex() == c.indexed {
					t.Error("乙機遺忘索引後，甲機的索引隨同步移除")
				}
				if c.indexed {
					b.munin(0, "memory-restore", "--id", index)
					has(t, "乙機復原索引之後", b.munin(0, "memory-import"), "合成編輯器")
				}
			})
		}
	}
}

// 乙機的 AI 照匯入的輸出保存時，預設的寫入策略直接生效，遺忘的內容回到兩台的日常讀取，清單也沒有提示曾經遺忘。
// 寫入策略設為 manual 時只是待確認。策略在甲機設定，隨同步到乙機。
func TestSavingAgainBringsItBack(t *testing.T) {
	t.Parallel()
	forget := func(a *device, e memory.Entry) { a.on("memory-forget", e) }
	for _, c := range []struct {
		name  string
		allow func(d *device)
		end   func(a *device, e memory.Entry)
	}{
		{"匯出檔，遺忘", (*device).allowExport, forget},
		{"匯出檔，徹底刪除", (*device).allowExport, (*device).purge},
		{"指定文件，遺忘", (*device).allowNote, forget},
		{"指定文件，徹底刪除", (*device).allowNote, (*device).purge},
		{"原生記憶，遺忘", (*device).allowMemory, forget},
		{"原生記憶，徹底刪除", (*device).allowMemory, (*device).purge},
	} {
		for _, manual := range []bool{false, true} {
			t.Run(c.name+map[bool]string{false: "，預設策略", true: "，手動策略"}[manual], func(t *testing.T) {
				t.Parallel()
				a, b, _ := pair(t)
				for _, d := range []*device{a, b} {
					d.export(editor)
					c.allow(d)
				}
				e := a.save("合成編輯器", "編輯器", "使用合成編輯器。")
				c.end(a, e)
				if manual {
					a.munin(0, "memory-policy", "--strategy", "manual")
				}
				a.sync()
				b.sync()
				lacks(t, "保存以前", a.munin(0, "memory-read")+b.munin(0, "memory-read"), "使用合成編輯器。")
				b.saveAgain(map[bool]int{false: 0, true: 3}[manual])
				b.sync()
				a.sync()
				for who, d := range map[string]*device{"甲機": a, "乙機": b} {
					if got := strings.Contains(d.munin(0, "memory-read"), "使用合成編輯器。"); got == manual {
						t.Errorf("%s的日常讀取含有遺忘的內容為 %v", who, got)
					}
					if n := len(d.entries("pending")); n != 0 != manual {
						t.Errorf("%s的待確認有 %d 筆", who, n)
					}
				}
			})
		}
	}
}

// saveAgain 照匯入的輸出保存第一項，清單沒有提到它曾被遺忘。
func (d *device) saveAgain(wantCode int) {
	d.t.Helper()
	out := d.munin(0, "memory-import")
	lacks(d.t, "待分類清單", strings.ReplaceAll(out, d.home, ""), "遺忘", "忘記", "刪除")
	ref := regexp.MustCompile(`代號：(\S+)`).FindStringSubmatch(out[strings.Index(out, "待分類："):])[1]
	d.munin(wantCode, "memory-import-apply", "--item", ref, "--kind", "preference", "--scope", "global", "--title", "編輯器", "--body", "使用合成編輯器。")
}

// 在甲機設定 manual 不等於乙機已生效：要先完成同步，乙機的本機與專案設定也優先於它。以乙機的 memory-policy 確認。
func TestManualMustBeInEffectWhereItIsSaved(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		synced bool
		own    []string // 乙機自己的設定
		shown  string
		code   int
	}{
		{"甲機設定後還沒同步", false, nil, "mixed（default）", 0},
		{"完成同步", true, nil, "manual（global）", 3},
		{"乙機另有本機設定", true, []string{"--strategy", "mixed", "--layer", "local"}, "mixed（local）", 0},
		{"乙機另有專案設定", true, []string{"--strategy", "mixed", "--layer", "project"}, "mixed（project）", 0},
		{"只同步正式記憶", true, nil, "mixed（default）", 0},
		{"沒有同步，但乙機自己設定", false, []string{"--strategy", "manual", "--layer", "local"}, "manual（local）", 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			a, b, _ := pair(t)
			shareProject(a, b)
			a.munin(0, "project-update", "--name", "合成專案")
			for _, d := range []*device{a, b} {
				d.export(editor)
				d.allowExport()
				if c.name == "只同步正式記憶" { // 這個模式不同步設定
					d.munin(0, "settings", "--set", "sync_content=memory-only", "--layer", "local", "--confirm")
				}
			}
			a.on("memory-forget", a.save("合成編輯器", "編輯器", "使用合成編輯器。"))
			b.sync()
			a.munin(0, "memory-policy", "--strategy", "manual")
			if c.synced {
				a.sync()
			}
			b.sync()
			if c.own != nil {
				b.munin(0, append([]string{"memory-policy"}, c.own...)...)
			}
			has(t, "乙機生效的策略", b.munin(0, "memory-policy"), "目前生效的寫入策略："+c.shown)
			b.saveAgain(c.code)
			b.sync()
			a.sync()
			for who, d := range map[string]*device{"甲機": a, "乙機": b} {
				if got := strings.Contains(d.munin(0, "memory-read"), "使用合成編輯器。"); got != (c.code == 0) {
					t.Errorf("%s的日常讀取含有遺忘的內容為 %v", who, got)
				}
			}
		})
	}
}

// 乙機離線時已從同一來源自行保存相同的內容：那是另一筆條目，甲機的遺忘不移除它，排除也不移除，要在任一台遺忘那一筆。
func TestTheOtherDevicesOwnEntryStays(t *testing.T) {
	t.Parallel()
	for _, exclude := range []bool{true, false} {
		a, b, e := importedPair(t)
		b.munin(0, "settings", "--set", "sync_timing=manual", "--layer", "local")
		own := b.save("合成編輯器", "編輯器", "使用合成編輯器。")
		a.on("memory-forget", e)
		lacks(t, "乙機的同步", b.sync(), "待確認")
		a.sync()
		supplied := func(want bool) {
			t.Helper()
			for who, d := range map[string]*device{"甲機": a, "乙機": b} {
				if got := strings.Contains(d.munin(0, "memory-read"), "使用合成編輯器。"); got != want {
					t.Errorf("%s的日常讀取含有這項內容為 %v", who, got)
				}
				if n := len(d.entries("pending")); n != 0 {
					t.Errorf("%s不應有待確認：%d 筆", who, n)
				}
			}
		}
		supplied(true)
		if exclude {
			b.munin(0, "memory-import-apply", "--item", b.chatRef(), "--exclude")
			b.sync()
			a.sync()
			supplied(true)
		}
		b.on("memory-forget", own)
		b.sync()
		a.sync()
		supplied(false)
		has(t, "遺忘那一筆也會排除", b.munin(2, "memory-history", b.chatRef()), "這個項目已排除")
	}
}

// 乙機已略過時不再列出，但索引與原文都還在，仍可排除或遺忘索引。
func TestSkippingIsNotExcluding(t *testing.T) {
	t.Parallel()
	for _, forgetIndex := range []bool{false, true} {
		a, b, e := importedPair(t)
		b.munin(0, "settings", "--set", "sync_timing=manual", "--layer", "local")
		ref := regexp.MustCompile(`代號：(` + b.chatRef() + `\S*)`).FindStringSubmatch(b.munin(0, "memory-import"))[1]
		b.munin(0, "memory-import-apply", "--item", ref, "--skip")
		a.on("memory-forget", e)
		b.sync()
		lacks(t, "略過之後", b.munin(0, "memory-import"), "合成編輯器")
		has(t, "略過之後的原文", b.munin(0, "memory-history", b.chatRef()), "合成編輯器")
		if !b.hasIndex() {
			t.Error("略過之後索引應還在")
		}
		if forgetIndex {
			for _, e := range b.entries("") {
				if slices.Equal(e.Sources, []string{b.chatRef()}) {
					b.munin(0, "memory-forget", "--id", e.ID, "--seen", e.Version(), "--action", "forget")
				}
			}
		} else {
			b.munin(0, "memory-import-apply", "--item", b.chatRef(), "--exclude")
		}
		b.munin(2, "memory-history", b.chatRef())
	}
}

// 乙機匯入過、對話也沒有新訊息時，沒有待分類，索引也隨遺忘移除，但原文仍讀得到。以對話識別就能排除，
// 識別可由遺忘以前的來源、復原期限內的徹底刪除預覽，或 Git 歷史取得。
func TestNothingToExcludeStillReadsTheOriginal(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"full", "index"} {
		a, b, e := importedPair(t)
		b.munin(0, "settings", "--set", "history_import="+mode, "--layer", "local", "--confirm")
		b.sync()
		b.munin(0, "memory-import")
		if id, _, _ := strings.Cut(e.Sources[0], "@"); id != a.chatRef() || !strings.Contains(a.munin(0, "memory-read"), id+"@") {
			t.Errorf("遺忘以前可由條目的來源得知對話識別：%v", e.Sources)
		}
		a.on("memory-forget", e)
		b.sync()
		b.wantGone("乙機")
		has(t, "甲機的復原清單", a.munin(0, "memory-restore"), e.ID)
		has(t, "甲機的徹底刪除預覽", a.munin(3, "memory-purge", "--id", e.ID), a.chatRef())
		has(t, "預覽不變更資料", a.munin(0, "memory-restore"), "可復原：1 筆")
		has(t, "乙機的 Git 歷史", b.git("log", "-p", "--all"), b.chatRef())
		has(t, "乙機的原文", b.munin(0, "memory-history", b.chatRef()), "合成編輯器")
		b.munin(0, "memory-import-apply", "--item", b.chatRef(), "--exclude")
		has(t, "排除後的原文", b.munin(2, "memory-history", b.chatRef()), "這個項目已排除")
		b.export(newMessage, theme)
		lacks(t, "排除後的重匯", b.munin(0, "memory-import"), "合成編輯器")
		if b.hasIndex() {
			t.Error("排除後不應再建立索引")
		}
	}
}

// history_import 為預設的 index 時，匯入與 Keeper 都只建立索引，不列為待分類，原文仍讀得到。
func TestIndexOnlyImportListsNothing(t *testing.T) {
	t.Parallel()
	for _, keeper := range []bool{false, true} {
		index := ""
		a, b, _ := pair(t)
		a.export(editor)
		a.allowExport()
		a.on("memory-forget", a.save("合成編輯器", "編輯器", "使用合成編輯器。"))
		b.sync()
		b.export(newMessage)
		b.munin(0, "memory-import-source", "--allow", "claude-export", "--path", filepath.Join(b.home, "downloads", "claude.json"), "--confirm")
		if keeper {
			none := memory.Context{AI: memory.None, Account: memory.None, Project: memory.None, Environment: environment.Current(), Ephemeral: "0"}
			report, err := memory.Import(memory.ImportRequest{RuntimeRoot: b.runtimeRoot(), Context: none, Here: none.Environment, Kind: memory.ImportChats})
			if b.must(err); len(report.Candidates) != 0 {
				t.Errorf("Keeper 不應列出待分類：%+v", report.Candidates)
			}
		} else {
			has(t, "乙機的匯入", b.munin(0, "memory-import"), "新增或更新 1 個對話", "待分類：0 項")
		}
		if !b.hasIndex() {
			t.Error("乙機應有索引")
		}
		has(t, "乙機的原文", b.munin(0, "memory-history", b.chatRef()), "合成編輯器")
		if keeper {
			b.munin(0, "memory-import-apply", "--item", b.chatRef(), "--exclude")
		} else {
			for _, e := range b.entries("") {
				b.munin(0, "memory-forget", "--id", e.ID, "--seen", e.Version(), "--action", "forget")
				index = e.ID
			}
		}
		has(t, "處理後的原文", b.munin(2, "memory-history", b.chatRef()), "這個項目已排除")
		if !keeper { // 復原只解除這次的排除，是否列為待分類仍依匯入設定
			b.munin(0, "memory-restore", "--id", index)
			has(t, "復原後的原文", b.munin(0, "memory-history", b.chatRef()), "合成編輯器")
			has(t, "復原後的匯入", b.munin(0, "memory-import"), "待分類：0 項")
		}
	}
}

// 排除紀錄屬於各自的本機狀態目錄。同一台電腦的兩個環境（例如 Windows 與 WSL）共用記憶庫時也要各自排除。
func TestEachEnvironmentExcludesForItself(t *testing.T) {
	t.Parallel()
	a, _, e := importedPair(t)
	other := &device{t: t, home: t.TempDir(), bin: a.bin, library: a.library}
	other.dir = other.home
	other.munin(0, "memory-init", "--data-root", a.library, "--confirm")
	other.export(newMessage, theme)
	other.allowExport()
	a.on("memory-forget", e)
	a.munin(2, "memory-history", a.chatRef())
	has(t, "另一個環境的復原清單", other.munin(0, "memory-restore"), "可復原：0 筆")
	has(t, "另一個環境的原文", other.munin(0, "memory-history", a.chatRef()), "合成編輯器")
	has(t, "另一個環境的匯入", other.munin(0, "memory-import"), "合成編輯器改用新版。")
	other.munin(0, "memory-import-apply", "--item", a.chatRef(), "--exclude")
	other.munin(2, "memory-history", a.chatRef())
	lacks(t, "排除之後", other.munin(0, "memory-import"), "合成編輯器")
}

// hasIndex 表示查找會提供這個對話的歷史索引。
func (d *device) hasIndex() bool {
	d.t.Helper()
	return strings.Contains(d.munin(0, "memory-search", "--deep", d.chatRef()), "memory-history "+d.chatRef())
}

// 兩台都遺忘同一筆時不衝突。一台復原，內容回到兩台，但另一台自己的排除不變，直到它也復原。
func TestBothForgetAndOneRestores(t *testing.T) {
	t.Parallel()
	a, b, e := importedPair(t)
	b.sync()
	plug := unplug(t, strings.TrimSpace(b.git("remote", "get-url", "origin")))
	a.on("memory-forget", e)
	b.on("memory-forget", e)
	plug()
	for _, d := range []*device{a, b, a} {
		d.sync()
	}
	if n := len(a.entries("pending")) + len(b.entries("pending")); n != 0 {
		t.Errorf("相同的遺忘不應成為待確認：%d 筆", n)
	}
	a.munin(0, "memory-restore", "--id", e.ID)
	b.sync()
	if a.titled("編輯器").Version() != e.Version() || b.titled("編輯器").Version() != e.Version() {
		t.Error("復原後兩台都應與遺忘前相同")
	}
	for _, d := range []*device{a, b} {
		d.export(newMessage, theme)
	}
	has(t, "復原的甲機", a.munin(0, "memory-import"), "合成編輯器改用新版。")
	lacks(t, "乙機", b.munin(0, "memory-import"), "合成編輯器改用新版。")
	b.munin(0, "memory-restore", "--id", e.ID)
	has(t, "也復原的乙機", b.munin(0, "memory-import"), "合成編輯器改用新版。")
}

// 遺忘的條目本身沒有同步時，遺忘不會把它帶進 Git。只同步正式記憶時，對話識別也不在 Git。
// 預設的同步內容包含歷史索引，匯入時就帶著對話識別進 Git，遺忘後仍在歷史中，但沒有原文、主題與保存的正文。
func TestForgettingLeavesNothingNewInGit(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		save func(a *device) memory.Entry
	}{
		{"本機限定", func(a *device) memory.Entry {
			return a.save("合成編輯器", "編輯器", "使用合成編輯器。", "--scope", "global", "--private")
		}},
		{"所屬專案隔離", func(a *device) memory.Entry {
			project := regexp.MustCompile(`p-[0-9a-f]{16}`).FindString(a.munin(0, "project-update", "--dir", a.home+"/work/app", "--name", "合成專案"))
			a.munin(0, "settings", "--set", "sync_timing=manual", "--layer", "local")
			e := a.save("合成編輯器", "編輯器", "使用合成編輯器。", "--scope", "project:"+project)
			a.munin(0, "memory-access", "--limit", "project:"+project+"=isolated", "--confirm")
			has(a.t, "隔離期間", a.sync(), "受授權限制")
			a.munin(0, "memory-access", "--limit", "project:"+project+"=read-write", "--confirm")
			return e
		}},
		{"檔案另有不能同步的內容", func(a *device) memory.Entry {
			a.write(filepath.Join(a.library, "PREFERENCES.md"), "# 偏好\n位於 "+a.home+"/work\n")
			return a.save("合成編輯器", "編輯器", "使用合成編輯器。")
		}},
	} {
		for _, content := range []string{"memory-only", ""} {
			t.Run(c.name+"，"+cmp.Or(content, "預設"), func(t *testing.T) {
				a, b, remote := pair(t)
				if content != "" {
					a.munin(0, "settings", "--set", "sync_content="+content, "--confirm")
				}
				a.sync()
				b.sync()
				for _, d := range []*device{a, b} {
					d.write(filepath.Join(d.home, "work", "app", "README.md"), "合成專案\n")
					d.export(editor)
					d.allowExport()
				}
				e := c.save(a)
				a.on("memory-forget", e)
				a.munin(0, "memory-sync")
				history := published(a, remote)
				lacks(t, "遠端歷史", history, "合成編輯器")
				if got := strings.Contains(history, a.chatRef()); got != (content == "") {
					t.Errorf("遠端歷史含有對話識別為 %v", got)
				}
				lacks(t, "甲機的重匯", a.munin(0, "memory-import"), "合成編輯器")
				b.sync()
				has(t, "乙機的重匯", b.munin(0, "memory-import"), "合成編輯器")
			})
		}
	}
}

// narrow 由使用者直接在檔案改適用範圍，命令不提供這項更正。
func (d *device) narrow(e memory.Entry) {
	d.t.Helper()
	path := filepath.Join(d.library, "PREFERENCES.md")
	text, err := os.ReadFile(path)
	d.must(err)
	d.write(path, strings.Replace(string(text), `"scope":["global"]`, `"scope":["domain:synthetic"]`, 1))
}

// 甲機遺忘、乙機離線只封存或搬移同一筆：以遺忘為準，原文不留在封存，甲機仍可復原。改了適用範圍是實質修改，保留為待確認。
func TestForgetMeetsAnOfflineArchive(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		change func(b *device, e memory.Entry)
		kept   string // 保留的狀態，空字串表示不保留
	}{
		{"封存", func(b *device, e memory.Entry) { b.on("memory-archive", e) }, ""},
		{"搬到其他檔案", func(b *device, e memory.Entry) {
			text, err := os.ReadFile(filepath.Join(b.library, "PREFERENCES.md"))
			b.must(err)
			at := strings.Index(string(text), "## 回覆語言")
			b.write(filepath.Join(b.library, "preferences", "language.md"), string(text[at:]))
			b.write(filepath.Join(b.library, "PREFERENCES.md"), string(text[:at]))
		}, ""},
		{"改適用範圍", (*device).narrow, "pending"},
		{"改適用範圍後封存", func(b *device, e memory.Entry) {
			b.narrow(e)
			b.on("memory-archive", b.titled("回覆語言"))
		}, "archived"},
	} {
		for _, first := range []string{"遺忘先到遠端", "修改先到遠端"} {
			t.Run(c.name+"，"+first, func(t *testing.T) {
				a, b, remote := pair(t)
				a.prefer("回覆語言", "使用繁體中文回覆。")
				b.sync()
				e := a.titled("回覆語言")
				plug := unplug(t, remote)
				a.on("memory-forget", e)
				c.change(b, e)
				plug()
				order := []*device{a, b, a}
				if first == "修改先到遠端" {
					order = []*device{b, a, b}
				}
				for _, d := range order {
					d.sync()
				}
				for name, d := range map[string]*device{"甲機": a, "乙機": b} {
					lacks(t, name+"的日常讀取", d.munin(0, "memory-read"), "使用繁體中文回覆。")
					found := d.entries("")
					if c.kept == "" && len(found) != 0 || c.kept != "" && (len(found) != 1 || found[0].Status != c.kept || !slices.Equal(found[0].Scope, []string{"domain:synthetic"})) {
						t.Errorf("%s 應保留的狀態為 %q，實際為 %+v", name, c.kept, found)
					}
				}
				if c.kept == "" {
					a.munin(0, "memory-restore", "--id", e.ID)
					b.sync()
					if got := b.titled("回覆語言"); got.Version() != e.Version() {
						t.Errorf("復原後應與遺忘前相同：%+v", got)
					}
				}
			})
		}
	}
}

// 封存、遺忘、復原、徹底刪除與匯入成功後和保存記憶一樣觸發同步，本機與遠端分開回報。
func TestLifecycleCommandsSyncAfterSuccess(t *testing.T) {
	t.Parallel()
	a, b, remote := pair(t)
	a.export(editor)
	a.allowExport()
	const synced = "同步：本機 Git 已提交，遠端已同步"
	both := func(where, out string, want bool, title string) {
		t.Helper()
		has(t, where, out, synced)
		b.sync()
		if got := strings.Contains(b.munin(0, "memory-read"), title); got != want {
			t.Errorf("%s 之後乙機的日常讀取有「%s」為 %v", where, title, got)
		}
	}
	has(t, "匯入", a.munin(0, "memory-import"), synced)
	lacks(t, "沒有變更的匯入", a.munin(0, "memory-import"), "同步：")
	item := regexp.MustCompile(`代號：(\S+)`).FindStringSubmatch(a.munin(0, "memory-import"))[1]
	both("保存匯入", a.munin(0, "memory-import-apply", "--item", item, "--kind", "preference", "--scope", "global", "--title", "編輯器", "--body", "使用合成編輯器。"), true, "使用合成編輯器。")
	has(t, "調整範圍", a.munin(0, "memory-import-apply", "--item", a.chatRef(), "--scope", "domain:synthetic", "--confirm"), synced)
	for name, archive := range map[string]func(e memory.Entry) string{
		"封存": func(e memory.Entry) string { return a.on("memory-archive", e) },
		"改為封存的遺忘": func(e memory.Entry) string {
			return a.munin(0, "memory-forget", "--id", e.ID, "--seen", e.Version(), "--action", "archive")
		},
	} {
		both(name, archive(a.titled("編輯器")), false, "使用合成編輯器。")
		archived := a.entries("archived")[0]
		both("恢復使用", a.munin(0, "memory-archive", "--id", archived.ID, "--seen", archived.Version(), "--undo"), true, "使用合成編輯器。")
	}
	e := a.titled("編輯器")
	both("遺忘", a.on("memory-forget", e), false, "使用合成編輯器。")
	lacks(t, "只列出復原清單", a.munin(0, "memory-restore"), "同步：")
	both("復原", a.munin(0, "memory-restore", "--id", e.ID), true, "使用合成編輯器。")
	preview := a.munin(3, "memory-purge", "--id", e.ID)
	lacks(t, "徹底刪除的預覽", preview, "同步：")
	lacks(t, "失敗的遺忘", a.munin(3, "memory-forget", "--id", e.ID, "--seen", strings.Repeat("0", 64)), "同步：", "已停止使用")

	plug := unplug(t, remote)
	out := a.on("memory-forget", e)
	has(t, "離線遺忘", out, "本機：已停止使用", "同步：遠端尚未同步", "本機內容仍保留")
	lacks(t, "離線遺忘", out, "遠端已同步")
	plug()
	a.sync()
	b.sync()
	lacks(t, "重連後的乙機", b.texts(), "使用合成編輯器。")

	a.munin(0, "memory-restore", "--id", e.ID)
	restore := readOnly(t, filepath.Join(a.library, ".git", "objects"))
	out = a.on("memory-forget", e)
	has(t, "Git 不能寫入", out, "本機：已停止使用", "本機 Git 尚未提交")
	lacks(t, "Git 不能寫入", out, "遠端已同步")
	restore()
	a.sync()
	b.sync()
	b.wantGoneText()

	code := regexp.MustCompile(`範圍代碼：(\S+)`).FindStringSubmatch(a.munin(3, "memory-purge", "--id", e.ID))[1]
	has(t, "徹底刪除", a.munin(0, "memory-purge", "--id", e.ID, "--confirm", code), "已清除")
}

func (d *device) wantGoneText() {
	d.t.Helper()
	lacks(d.t, "記憶庫", d.texts(), "使用合成編輯器。")
}

// 指定文件與原生記憶的識別含檔案位置，在另一台是另一個項目：只列為待分類，沒有人決定就不保存。
func TestForgottenNoteIsOnlyOfferedOnTheOtherDevice(t *testing.T) {
	t.Parallel()
	for _, allow := range []func(*device){(*device).allowNote, (*device).allowMemory} {
		a, b, _ := pair(t)
		for _, d := range []*device{a, b} {
			allow(d)
		}
		e := a.save("合成編輯器", "編輯器", "使用合成編輯器。")
		a.on("memory-forget", e)
		b.sync()
		has(t, "甲機的同源資料", a.munin(0, "memory-import"), "合成主題")
		lacks(t, "甲機的重匯", a.munin(0, "memory-import"), "合成編輯器")
		has(t, "乙機的重匯", b.munin(0, "memory-import"), "合成編輯器")
		b.sync()
		if found := b.entries(""); len(found) != 0 {
			t.Errorf("還沒有保存決定時不應有條目，也沒有索引：%+v", found)
		}
		out := b.munin(0, "memory-import")
		ref := regexp.MustCompile(`代號：(\S+)`).FindStringSubmatch(out[:strings.Index(out, "我偏好合成編輯器。")])
		b.munin(0, "memory-import-apply", "--item", ref[1], "--exclude")
		out = b.munin(0, "memory-import")
		lacks(t, "乙機排除後的重匯", out, "合成編輯器")
		has(t, "乙機的同源資料", out, "合成主題")
	}
}

// 遺忘之後、同步以前中斷時，Keeper 仍知道有內容要同步。
func TestInterruptedForgetIsSyncedByKeeper(t *testing.T) {
	t.Parallel()
	a, b, e := importedPair(t)
	b.sync()
	none := memory.Context{AI: memory.None, Account: memory.None, Project: memory.None, Environment: environment.Current(), Ephemeral: "0"}
	_, err := memory.Forget(memory.LifecycleRequest{RuntimeRoot: a.runtimeRoot(), Context: none, ID: e.ID, Seen: e.Version(), Now: time.Now()}, memory.ForgetEntry)
	a.must(err)
	device, err := os.ReadFile(filepath.Join(a.library, ".git", "munin-executor"))
	a.must(err)
	needed, err := memory.SyncNeeded(t.Context(), memory.SyncRequest{RuntimeRoot: a.runtimeRoot(), Context: none, Device: strings.TrimSpace(string(device)), Timeout: 20 * time.Second, Now: time.Now()})
	if a.must(err); !needed {
		t.Error("應需要同步")
	}
	a.sync()
	b.sync()
	b.wantGoneText()
}
