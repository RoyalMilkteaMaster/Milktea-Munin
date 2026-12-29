//go:build unix

package offline

import (
	"os"
	"os/exec"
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
	for _, e := range d.entries("") { // 另一台自己建立的索引可以留在檔案中，只是不提供
		if e.Kind != "history" && slices.ContainsFunc(e.Sources, func(s string) bool { return strings.HasPrefix(s, d.chatRef()) }) {
			d.t.Errorf("%s不應再有這個對話的條目：%+v", where, e)
		}
	}
	has(d.t, where+"的原文", d.munin(2, "memory-history", d.chatRef()), "這個項目已排除")
}

// marks 是記憶庫中排除記號的檔案。
func (d *device) marks() (files []string) {
	d.t.Helper()
	files, err := filepath.Glob(filepath.Join(d.library, "archive", "excluded", "*"))
	d.must(err)
	return files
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
	b.munin(0, "memory-import") // 遺忘以前匯入過，之後的情況見 TestForgottenChatStaysGoneOnTheOtherDevice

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

// 遺忘的對話不經另一台復活：不再匯入的識別跟著記憶庫走。記號只有對話識別的雜湊，而且識別原本就在 Git。
func TestForgottenChatStaysGoneOnTheOtherDevice(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name          string
		before, after func(b *device)
	}{
		{"乙機第一次匯入", func(b *device) { b.sync() }, func(*device) {}},
		{"遺忘以前乙機離線建了自己的索引", func(b *device) {
			b.manual()
			b.munin(0, "memory-import")
		}, func(*device) {}},
		{"乙機匯入過而對話有新訊息", func(b *device) { b.sync(); b.munin(0, "memory-import") }, func(b *device) { b.export(newMessage, theme) }},
		{"乙機還沒取得記號就先匯入新訊息", func(b *device) { b.sync(); b.munin(0, "memory-import") }, func(b *device) {
			b.export(newMessage, theme)
			b.munin(0, "memory-import")
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			a, b, e := importedPair(t)
			c.before(b)
			a.on("memory-forget", e)
			a.sync()
			c.after(b)
			b.sync()
			b.wantGone("乙機")
			b.export(chat(chatEditor, "合成編輯器對話", "我偏好合成編輯器。", "合成代碼 "+secret), theme)
			has(t, "乙機不再讀取新訊息", b.munin(0, "memory-import"), "疑似含憑證而未提供：0 處")
			b.sync()
			a.sync()
			a.wantGone("甲機")
			has(t, "乙機的同源資料", b.munin(0, "memory-search", "--deep", "主題"), "使用合成主題。")

			third := newDevice(t, "third", strings.TrimSpace(b.git("remote", "get-url", "origin"))) // 遺忘之後才接入
			third.export(newMessage, theme)
			third.allowExport()
			third.wantGone("新接入的設備")

			marks := b.marks()
			if len(marks) != 1 {
				t.Fatalf("排除記號應為 1 個：%v", marks)
			}
			data, err := os.ReadFile(marks[0])
			b.must(err)
			id := strings.TrimSuffix(filepath.Base(marks[0]), ".json")
			if want := `{"version":1,"excluded":"` + id + `"}` + "\n"; string(data) != want {
				t.Errorf("記號只應有對話識別的雜湊：\n%s", data)
			}
			lacks(t, "記號不是記憶", b.munin(0, "memory-search", "--deep", id)+b.munin(0, "memory-search", "--deep", "excluded")+b.munin(0, "memory-read")+b.munin(0, "memory-import"), id)
			b.munin(2, "memory-forget", "--id", id, "--seen", strings.Repeat("0", 64))
		})
	}
}

// manual 讓這台只在 memory-sync 時同步，模擬離線的一段時間。
func (d *device) manual() {
	d.t.Helper()
	d.munin(0, "settings", "--set", "sync_timing=manual", "--layer", "local")
}

// offersNew 表示對話的新訊息會列為待分類。
func (d *device) offersNew() bool {
	d.t.Helper()
	d.export(newMessage, theme)
	return strings.Contains(d.munin(0, "memory-import"), "合成編輯器改用新版。")
}

// hasIndex 表示查找會提供這個對話的歷史索引。
func (d *device) hasIndex() bool {
	d.t.Helper()
	return strings.Contains(d.munin(0, "memory-search", "--deep", d.chatRef()), "memory-history "+d.chatRef())
}

// settled 由 from 開始輪流同步，直到兩台內容相同，再核對兩台的記號數量，以及是否提供索引與再匯入。
func settled(t *testing.T, where string, from, to *device, excluded bool) {
	t.Helper()
	from.sync()
	to.sync()
	from.sync()
	for name, d := range map[string]*device{"先同步的一台": from, "另一台": to} {
		if n := len(d.marks()); (n == 1) != excluded || n > 1 {
			t.Errorf("%s：%s的記號有 %d 個", where, name, n)
		}
		if d.hasIndex() == excluded {
			t.Errorf("%s：%s提供索引為 %v", where, name, !excluded)
		}
		if d.offersNew() == excluded {
			t.Errorf("%s：%s再匯入為 %v", where, name, !excluded)
		}
	}
}

// 兩台的遺忘與復原交錯時，只要還有一台沒有復原，對話就不再匯入。
func TestForgetAndRestoreOnBothDevices(t *testing.T) {
	t.Parallel()
	restore := func(d *device, id string) string {
		d.t.Helper()
		return d.munin(0, "memory-restore", "--id", id)
	}

	t.Run("一台遺忘後復原", func(t *testing.T) {
		a, b, e := importedPair(t)
		b.sync()
		a.on("memory-forget", e)
		settled(t, "遺忘", a, b, true)
		restore(a, e.ID)
		settled(t, "復原", a, b, false)
		a.titled("編輯器")
		b.titled("編輯器")
	})

	t.Run("兩台同時遺忘同一筆", func(t *testing.T) {
		a, b, e := importedPair(t)
		b.sync()
		a.on("memory-forget", e)
		b.on("memory-forget", e)
		settled(t, "都遺忘", a, b, true)
		restore(a, e.ID)
		settled(t, "甲機復原", a, b, true)
		b.titled("編輯器")
		restore(b, e.ID)
		settled(t, "都復原", b, a, false)
	})

	// 另一台復原後同一識別已有不同內容，自己的版本不能直接復原。先遺忘現在的一筆再復原它，就算處理完畢。
	t.Run("一台改了適用範圍後遺忘同一筆", func(t *testing.T) {
		a, b, e := importedPair(t)
		b.sync()
		plug := unplug(t, strings.TrimSpace(b.git("remote", "get-url", "origin")))
		b.narrow(e)
		b.munin(1, "memory-sync") // 只提交到本機
		b.on("memory-forget", b.titled("編輯器"))
		a.on("memory-forget", e)
		plug()
		settled(t, "都遺忘", a, b, true)
		if n := len(a.entries("pending")) + len(b.entries("pending")); n != 0 {
			t.Errorf("記號相同，不應成為待確認：%d 筆", n)
		}
		restore(a, e.ID)
		settled(t, "甲機復原", a, b, true)
		has(t, "乙機復原自己改過的版本", b.munin(2, "memory-restore", "--id", e.ID), "相同識別但內容不同")
		b.on("memory-forget", b.titled("編輯器"))
		restore(b, e.ID)
		settled(t, "乙機處理完畢", b, a, false)
	})

	t.Run("兩台各遺忘同一對話的不同條目", func(t *testing.T) {
		a, b, _ := pair(t)
		for _, d := range []*device{a, b} {
			d.export(editor)
			d.allowExport()
		}
		first := a.save("合成編輯器", "編輯器", "使用合成編輯器。", "--scope", "global", "--more")
		second := a.save("合成編輯器", "快捷鍵", "使用合成快捷鍵。")
		b.sync()
		a.on("memory-forget", first)
		b.on("memory-forget", second)
		settled(t, "都遺忘", a, b, true)
		restore(a, first.ID)
		settled(t, "甲機復原", a, b, true)
		restore(b, second.ID)
		settled(t, "都復原", b, a, false)
		a.titled("編輯器")
		a.titled("快捷鍵")
	})

	t.Run("同一台遺忘同一對話的兩筆，只復原一筆", func(t *testing.T) {
		a, b, _ := pair(t)
		for _, d := range []*device{a, b} {
			d.export(editor)
			d.allowExport()
		}
		first := a.save("合成編輯器", "編輯器", "使用合成編輯器。", "--scope", "global", "--more")
		second := a.save("合成編輯器", "快捷鍵", "使用合成快捷鍵。")
		b.sync()
		a.on("memory-forget", first)
		a.on("memory-forget", second)
		settled(t, "都遺忘", a, b, true)
		a.manual()
		if restore(a, second.ID); len(a.marks()) != 1 {
			t.Error("還有一筆沒有復原，記號不應移除")
		}
		settled(t, "復原一筆", a, b, true)
		restore(a, first.ID)
		settled(t, "都復原", a, b, false)
	})

	t.Run("兩台各自匯入各自遺忘再各自復原", func(t *testing.T) {
		for _, order := range []string{"甲機先復原", "乙機先復原"} {
			a, b, _ := pair(t)
			for _, d := range []*device{a, b} {
				d.manual()
				d.export(editor)
				d.allowExport()
			}
			mine := a.save("合成編輯器", "編輯器", "使用合成編輯器。")
			other := b.save("合成編輯器", "快捷鍵", "使用合成快捷鍵。")
			a.commitOnly()
			b.commitOnly()
			a.on("memory-forget", mine)
			b.on("memory-forget", other)
			settled(t, order+"，都遺忘", a, b, true)
			one, id, two, last := a, mine.ID, b, other.ID
			if order == "乙機先復原" {
				one, id, two, last = b, other.ID, a, mine.ID
			}
			lacks(t, order, restore(one, id), "沒有放回")
			settled(t, order, one, two, true)
			lacks(t, order, restore(two, last), "沒有放回")
			settled(t, order+"，都復原", two, one, false)
			a.titled("編輯器")
			a.titled("快捷鍵")
		}
	})

	// 兩台在同一秒做相同的遺忘，內容、上一個提交與時間都相同。時間由測試固定，不靠碰巧。
	t.Run("一台復原而另一台離線在同一秒遺忘", func(t *testing.T) {
		a, b, e := importedPair(t)
		b.sync()
		a.freeze()
		b.freeze()
		plug := unplug(t, strings.TrimSpace(b.git("remote", "get-url", "origin")))
		b.on("memory-forget", e)
		a.on("memory-forget", e)
		if x, y := a.git("log", "-1", "--format=%T %P %ct"), b.git("log", "-1", "--format=%T %P %ct"); x != y {
			t.Fatalf("測試須讓兩個提交的內容、上一個提交與時間都相同：%s %s", x, y)
		}
		plug()
		restore(a, e.ID)
		settled(t, "甲機復原", b, a, true)
		a.wantGone("復原的甲機")
		b.wantGone("遺忘的乙機")
		restore(b, e.ID)
		settled(t, "乙機也復原", b, a, false)
		a.titled("編輯器")
	})

	t.Run("徹底刪除", func(t *testing.T) {
		a, b, e := importedPair(t)
		b.sync()
		code := regexp.MustCompile(`範圍代碼：(\S+)`).FindStringSubmatch(a.munin(3, "memory-purge", "--id", e.ID))[1]
		has(t, "徹底刪除", a.munin(0, "memory-purge", "--id", e.ID, "--confirm", code), "已清除，無法復原", "遠端已同步")
		b.export(newMessage, theme)
		b.sync()
		b.wantGone("乙機")
	})
}

// commitOnly 在連不上遠端時同步，只提交到本機。
func (d *device) commitOnly() {
	d.t.Helper()
	plug := unplug(d.t, strings.TrimSpace(d.git("remote", "get-url", "origin")))
	defer plug()
	d.munin(1, "memory-sync")
}

// freeze 讓這台之後的 Git 提交都在同一個時間。
func (d *device) freeze() {
	d.t.Helper()
	git, err := exec.LookPath("git")
	d.must(err)
	at := filepath.Join(d.bin, "git")
	d.must(os.Remove(at))
	const now = "2027-01-01T00:00:00Z"
	d.write(at, "#!/bin/sh\nGIT_AUTHOR_DATE="+now+" GIT_COMMITTER_DATE="+now+" exec '"+git+"' \"$@\"\n")
	d.must(os.Chmod(at, 0o700))
}

// 只同步正式記憶時，歷史索引不進 Git，記號仍隨遺忘的條目同步，乙機已有自己的索引也收得到。
func TestExclusionFollowsMemoryOnly(t *testing.T) {
	t.Parallel()
	for _, imported := range []bool{false, true} {
		a, b, remote := pair(t)
		for _, d := range []*device{a, b} { // 這個模式不同步設定，因此各自選擇
			d.munin(0, "settings", "--set", "sync_content=memory-only", "--confirm")
			d.export(editor)
			d.allowExport()
		}
		e := a.save("合成編輯器", "編輯器", "使用合成編輯器。")
		b.sync()
		if imported {
			b.munin(0, "memory-import")
		}
		if b.hasIndex() != imported {
			t.Fatalf("乙機的索引應為 %v", imported)
		}
		a.on("memory-forget", e)
		b.sync()
		b.wantGone("乙機")
		if n := len(b.marks()); n != 1 || b.offersNew() {
			t.Errorf("乙機應收到記號，也不再匯入新訊息，實際 %d 個", n)
		}
		lacks(t, "遠端歷史", published(a, remote), "history/20")
		a.munin(0, "memory-restore", "--id", e.ID)
		b.sync()
		if len(b.marks()) != 0 || !b.offersNew() || !b.hasIndex() {
			t.Error("復原後乙機應可再匯入，並有自己的索引")
		}
	}
}

// A09：乙機改過的索引在記號到達時不能無聲消失。加了備註的仍查得到，只改範圍的留在檔案中，復原後恢復。
func TestEditedIndexSurvivesTheMark(t *testing.T) {
	t.Parallel()
	for _, own := range []bool{false, true} { // 乙機自己建立的索引，或由甲機同步來的
		for name, edit := range map[string]func(text string) string{
			"加備註": func(text string) string {
				return strings.Replace(text, "則訊息\n", "則訊息\n- 備註：乙機的備註。\n", 1)
			},
			"改範圍": func(text string) string {
				return strings.Replace(text, `"scope":["global"]`, `"scope":["domain:synthetic"]`, 1)
			},
		} {
			a, b, _ := pair(t)
			for _, d := range []*device{a, b} {
				d.export(editor)
				d.allowExport()
			}
			e := a.save("合成編輯器", "編輯器", "使用合成編輯器。")
			if own {
				b.manual()
				b.munin(0, "memory-import")
			} else {
				b.sync()
			}
			files, err := filepath.Glob(filepath.Join(b.library, "history", "*.md"))
			b.must(err)
			if len(files) != 1 {
				t.Fatalf("應有一個索引檔：%v", files)
			}
			text, err := os.ReadFile(files[0])
			b.must(err)
			changed := edit(string(text))
			if changed == string(text) {
				t.Fatalf("%s沒有改到索引：\n%s", name, text)
			}
			b.write(files[0], changed)
			a.on("memory-forget", e)
			b.munin(0, "memory-read") // 只取得內容時也一樣
			b.sync()
			a.sync()
			b.sync()
			mark := map[string]string{"加備註": "乙機的備註。", "改範圍": `"scope":["domain:synthetic"]`}[name]
			for who, d := range map[string]*device{"甲機": a, "乙機": b} {
				has(t, who+"的記憶庫（"+name+"）", d.texts(), mark)
				lacks(t, who+"的日常讀取", d.munin(0, "memory-read"), d.chatRef(), "乙機的備註")
				lacks(t, who+"的重匯", d.munin(0, "memory-import"), "合成編輯器")
			}
			if name == "加備註" {
				found := b.munin(0, "memory-search", "--deep", "乙機的備註")
				has(t, "乙機的查找", found, mark)
				lacks(t, "乙機的查找", found, "合成編輯器對話")
			}
		}
	}
}

// 遺忘當時已移到 private/ 的內容是本機限定，不留記號，不論移動有沒有同步過。
func TestForgettingWhatWasMovedToPrivateLeavesNoMark(t *testing.T) {
	t.Parallel()
	for _, synced := range []bool{false, true} {
		for _, content := range []string{"standard", "memory-only"} {
			a, b, remote := pair(t)
			for _, d := range []*device{a, b} {
				d.munin(0, "settings", "--set", "sync_content="+content, "--confirm")
				d.export(editor)
				d.allowExport()
			}
			a.save("合成編輯器", "編輯器", "使用合成編輯器。")
			b.sync()
			shared := filepath.Join(a.library, "PREFERENCES.md")
			text, err := os.ReadFile(shared)
			a.must(err)
			at := strings.Index(string(text), "## 編輯器")
			a.write(filepath.Join(a.library, "private", "PREFERENCES.md"), string(text[at:]))
			a.write(shared, string(text[:at]))
			if synced {
				a.sync()
			}
			a.on("memory-forget", a.titled("編輯器"))
			a.sync()
			b.sync()
			lacks(t, "遠端歷史", published(a, remote), exclusion)
			if len(a.marks())+len(b.marks()) != 0 {
				t.Errorf("不應有記號：%v %v", a.marks(), b.marks())
			}
			lacks(t, "甲機的重匯", a.munin(0, "memory-import"), "合成編輯器")
			has(t, "乙機的原文", b.munin(0, "memory-history", b.chatRef()), "我偏好合成編輯器。")
		}
	}
}

// 記號不能安全寫入時，移除也不提交、不推送並說明原因。連結的目標不讀也不寫，因此庫外的狀態不改變結果。
func TestRemovalWaitsWhenTheMarkCannotBeWritten(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, place, target string }{
		{"庫內", "archive/excluded", "../topics/elsewhere"},
		{"上一層在庫內", "archive", "topics/elsewhere"},
		{"庫外是空的", "archive/excluded", "outside"},
		{"庫外已有同名的目錄", "archive/excluded", "outside"},
		{"不能寫入", "archive/excluded", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			a, b, e := importedPair(t)
			b.sync()
			outside := filepath.Join(a.home, "outside")
			a.must(os.MkdirAll(outside, 0o700))
			a.must(os.MkdirAll(filepath.Join(a.library, "topics", "elsewhere"), 0o700))
			place := filepath.Join(a.library, filepath.FromSlash(c.place))
			a.must(os.MkdirAll(filepath.Dir(place), 0o700))
			_ = os.RemoveAll(place)
			switch c.target {
			case "":
				a.write(place, "使用者的檔案\n")
			case "outside":
				a.must(os.Symlink(outside, place))
			default:
				a.must(os.Symlink(filepath.FromSlash(c.target), place))
			}
			if c.name == "庫外已有同名的目錄" {
				a.must(os.MkdirAll(filepath.Join(outside, markName), 0o700))
			}
			listed := func() string {
				return a.run(0, "/bin/ls", "-lR", outside, filepath.Join(a.library, "topics"))
			}
			before := listed()
			head := a.git("rev-parse", "HEAD")
			has(t, "遺忘", a.on("memory-forget", e), "本機：已停止使用")
			has(t, "甲機的同步", a.sync(), "未納入同步：PREFERENCES.md", "archive/excluded 是連結或無法寫入", "沒有提交也沒有推送")
			if now := a.git("rev-parse", "HEAD"); now != head {
				t.Errorf("移除不應提交：%s", a.git("show", "--stat", "HEAD"))
			}
			if now := listed(); now != before {
				t.Errorf("連結的目標不應改變：\n%s\n%s", before, now)
			}
			a.wantGone("甲機")
			b.sync()
			b.titled("編輯器")
			a.munin(0, "memory-restore", "--id", e.ID) // 位置有問題時仍可復原
			a.on("memory-forget", a.titled("編輯器"))

			a.must(os.Remove(place))
			settled(t, "改回實際的資料夾", a, b, true)
			b.wantGone("乙機")
		})
	}
}

// markName 是 chatRef 的記號，由定義另行算出。
const markName = "0da2b7ced2644276.json"

// 一般條目的自訂欄位不是記號，同名的檔案放在其他位置或內容不完整也不是。
func TestOnlyTheExactMarkExcludes(t *testing.T) {
	t.Parallel()
	a, b, _ := pair(t)
	a.prefer("回覆語言", "使用繁體中文回覆。")
	path := filepath.Join(a.library, "PREFERENCES.md")
	text, err := os.ReadFile(path)
	a.must(err)
	a.write(path, strings.Replace(string(text), `"status":"active"`, `"status":"active","excluded":true`, 1))
	a.write(filepath.Join(a.library, "topics", markName), `{"version":1,"excluded":"`+strings.TrimSuffix(markName, ".json")+`"}`+"\n")
	a.write(filepath.Join(a.library, "archive", "excluded", markName), `{"version":1}`+"\n")
	a.export(editor)
	a.allowExport()
	has(t, "重匯", a.munin(0, "memory-import"), "合成編輯器")
	has(t, "同步", a.sync(), "不是 Munin 產生的排除記號")
	a.munin(0, "memory-access", "--limit", "project:p-0123456789abcdef=isolated", "--confirm")
	out := a.munin(0, "memory-sync", "--project", "none")
	has(t, "有隔離對象時的同步", out, "未納入同步：archive/excluded，不是 Munin")
	lacks(t, "有隔離對象時的同步", out, strings.TrimSuffix(markName, ".json"))
	a.munin(0, "memory-access", "--limit", "project:p-0123456789abcdef=read-write", "--confirm")
	b.sync()
	for _, d := range []*device{a, b} {
		has(t, "查找", d.munin(0, "memory-search", "回覆"), "使用繁體中文回覆。")
	}
	has(t, "遺忘", b.on("memory-forget", b.titled("回覆語言")), "已停止使用")
	a.sync()
	lacks(t, "甲機", a.texts(), "使用繁體中文回覆。")
}

// 匯入紀錄損壞時，只有須由它判定的移除才停止同步。
func TestDamagedImportRecordStopsOnlyWhatNeedsIt(t *testing.T) {
	t.Parallel()
	a, b, e := importedPair(t)
	b.sync()
	record := filepath.Join(a.runtimeRoot(), "import-record.json")
	good, err := os.ReadFile(record)
	a.must(err)
	a.write(record, "{")
	a.write(filepath.Join(a.library, "topics", "normal.md"), "手寫的一般內容。\n")
	a.sync()
	b.sync()
	has(t, "乙機", b.texts(), "手寫的一般內容。")
	a.write(record, string(good))

	a.manual()
	a.on("memory-forget", e)
	good, err = os.ReadFile(record)
	a.must(err)
	head := a.git("rev-parse", "HEAD")
	a.write(record, "{")
	has(t, "需要判定的移除", a.munin(1, "memory-sync"), "import-record.json")
	if a.git("rev-parse", "HEAD") != head {
		t.Error("不能判定時不應提交")
	}
	a.write(record, string(good))
	settled(t, "修好之後", a, b, true)
}

// 記號不帶範圍，因此專案隔離之後照常隨最後一台的復原移除，不碰隔離的內容。隔離的對話看不出有沒有記號。
func TestMarksSayNothingAboutOtherProjects(t *testing.T) {
	t.Parallel()
	outputs := map[bool]string{}
	for _, marked := range []bool{false, true} {
		a, b, _ := pair(t)
		for _, d := range []*device{a, b} {
			d.export(editor)
			d.allowExport()
			d.write(filepath.Join(d.home, "work", "app", "README.md"), "合成專案\n")
		}
		project := regexp.MustCompile(`p-[0-9a-f]{16}`).FindString(a.munin(0, "project-update", "--dir", a.home+"/work/app", "--name", "合成專案"))
		e := a.save("合成編輯器", "編輯器", "使用合成編輯器。", "--scope", "project:"+project)
		b.sync()
		a.on("memory-forget", e)
		b.sync()
		if len(b.marks()) != 1 {
			t.Fatal("乙機應有記號")
		}
		if !marked { // 其他內容都相同，只少了記號
			b.must(os.Remove(b.marks()[0]))
		}
		// 乙機先隔離這個平台，再隔離這個專案。讀不到原文的對話不能由訊息得知它已在另一台遺忘。
		b.manual()
		all := ""
		for _, limit := range []string{"ai:claude", "project:" + project} {
			b.munin(0, "memory-access", "--limit", limit+"=isolated", "--confirm")
			for _, args := range [][]string{{"memory-read"}, {"memory-search", "--deep", "合成"}, {"memory-history", b.chatRef()}, {"memory-import"}, {"memory-pending"}, {"memory-restore"}} {
				args = slices.Concat(args[:1], []string{"--ai", "codex", "--account", "none", "--project", "none"}, args[1:])
				out, _ := b.command(program, args...).CombinedOutput()
				all += strings.Join(args, " ") + "\n" + string(out)
			}
		}
		has(t, "輸出", all, "內容來源的授權不允許這項操作", "來自隨拋聊天 1 項")
		outputs[marked] = strings.ReplaceAll(strings.ReplaceAll(all, b.home, ""), project, "")
		lacks(t, "輸出", all, strings.TrimSuffix(markName, ".json"))
	}
	if outputs[false] != outputs[true] {
		t.Errorf("有沒有記號時的輸出應相同：\n%s\n----\n%s", outputs[false], outputs[true])
	}
}

// 識別原本沒有進 Git 時，遺忘也不會把它帶進去。另一台因此照現況列為待分類。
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
		t.Run(c.name, func(t *testing.T) {
			a, b, remote := pair(t)
			a.munin(0, "settings", "--set", "sync_content=memory-only", "--confirm")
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
			lacks(t, "遠端歷史", published(a, remote), a.chatRef(), exclusion)
			lacks(t, "甲機的重匯", a.munin(0, "memory-import"), "合成編輯器")
			b.sync()
			has(t, "乙機的重匯", b.munin(0, "memory-import"), "合成編輯器")
		})
	}
}

// 使用者自己以 --exclude 排除的只在這一台：之後手動刪除條目不是遺忘，不為另一台留下記號。
func TestOwnExclusionStaysOnThisDevice(t *testing.T) {
	t.Parallel()
	a, _, _ := importedPair(t)
	a.munin(0, "memory-import-apply", "--item", a.chatRef(), "--exclude")
	a.write(filepath.Join(a.library, "PREFERENCES.md"), "# 偏好\n")
	a.sync()
	lacks(t, "甲機的條目", a.texts(), "使用合成編輯器。")
	if n := len(a.marks()); n != 0 {
		t.Errorf("不應留下排除記號，實際 %d 個", n)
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

const exclusion = "archive/excluded"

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

// 指定文件與原生記憶的識別含檔案位置，在另一台是另一個項目：只列為待分類，沒有人決定就不保存，也不留記號。
func TestForgottenNoteIsOnlyOfferedOnTheOtherDevice(t *testing.T) {
	t.Parallel()
	a, b, _ := pair(t)
	for _, d := range []*device{a, b} {
		path := filepath.Join(d.home, "notes", "habits.md")
		d.write(path, "# 習慣\n- 我偏好合成編輯器。\n- 我偏好合成主題。\n")
		d.munin(0, "memory-import-source", "--allow", "document", "--path", path, "--confirm")
	}
	e := a.save("合成編輯器", "編輯器", "使用合成編輯器。")
	a.on("memory-forget", e)
	b.sync()
	has(t, "甲機的同源資料", a.munin(0, "memory-import"), "合成主題")
	lacks(t, "甲機的重匯", a.munin(0, "memory-import"), "合成編輯器")
	has(t, "乙機的重匯", b.munin(0, "memory-import"), "合成編輯器")
	b.sync()
	if found := b.entries(""); len(found) != 0 || len(a.marks())+len(b.marks()) != 0 {
		t.Errorf("沒有人決定時不應保存：%+v", found)
	}
}

// 乙機的位置是連結時，記號寫不進來，仍以 Git 中已取得的為準，連結的目標不影響結果。
func TestLinkedFolderStillRespectsReceivedMarks(t *testing.T) {
	t.Parallel()
	for _, place := range []string{"archive/excluded", "archive"} {
		a, b, e := importedPair(t)
		b.sync()
		outside := filepath.Join(b.home, "outside")
		b.must(os.MkdirAll(filepath.Join(outside, "excluded"), 0o700))
		link := filepath.Join(b.library, filepath.FromSlash(place))
		b.must(os.MkdirAll(filepath.Dir(link), 0o700))
		b.must(os.Symlink(outside, link))
		a.on("memory-forget", e)
		has(t, "乙機的同步", b.sync(), "這台電腦的這個位置是連結")
		b.wantGone("乙機")
		if b.offersNew() {
			t.Error("乙機不應再匯入")
		}
		if files, err := os.ReadDir(filepath.Join(outside, "excluded")); err != nil || len(files) != 0 {
			t.Errorf("不應寫入連結的目標：%v %v", files, err)
		}
	}
}

// 遺忘之後、同步以前中斷時，Keeper 仍知道有內容要同步，補同步時一起留下記號。
func TestInterruptedForgetIsSyncedByKeeper(t *testing.T) {
	t.Parallel()
	a, b, e := importedPair(t)
	b.sync()
	none := memory.Context{AI: memory.None, Account: memory.None, Project: memory.None, Environment: environment.Current(), Ephemeral: "0"}
	_, err := memory.Forget(memory.LifecycleRequest{RuntimeRoot: a.runtimeRoot(), Context: none, ID: e.ID, Seen: e.Version(), Now: time.Now()}, memory.ForgetEntry)
	a.must(err)
	if len(a.marks()) != 0 {
		t.Fatal("這時還沒有同步，不應有記號")
	}
	device, err := os.ReadFile(filepath.Join(a.library, ".git", "munin-executor"))
	a.must(err)
	needed, err := memory.SyncNeeded(t.Context(), memory.SyncRequest{RuntimeRoot: a.runtimeRoot(), Context: none, Device: strings.TrimSpace(string(device)), Timeout: 20 * time.Second, Now: time.Now()})
	if a.must(err); !needed {
		t.Error("應需要同步")
	}
	settled(t, "補同步", a, b, true)
}

// 改接另一個記憶庫後，先前記憶庫的對話識別不會進入它的 Git。
func TestMarksStayInTheirOwnLibrary(t *testing.T) {
	t.Parallel()
	a, _, e := importedPair(t)
	a.on("memory-forget", e)
	if len(a.marks()) != 1 {
		t.Fatal("原本的記憶庫應有記號")
	}
	first, other := a.library, bareRemote(t)
	a.library = newDevice(t, "another-memory", other).library
	a.munin(0, "memory-init", "--data-root", a.library, "--confirm")
	a.munin(0, "memory-sync", "--take-over")
	a.prefer("回覆語言", "使用繁體中文回覆。")
	a.sync()
	if len(a.marks()) != 0 {
		t.Errorf("不應帶到另一個記憶庫：%v", a.marks())
	}
	lacks(t, "另一個遠端", published(a, other), exclusion)
	a.library = first
	a.munin(0, "memory-init", "--data-root", a.library, "--confirm")
	a.munin(0, "memory-restore", "--id", e.ID)
	if len(a.marks()) != 0 {
		t.Error("接回之後仍可復原並移除記號")
	}
}

// 同步的範圍無法判定時照常遺忘，不留記號，並告訴使用者。
func TestForgetSaysWhenItCannotLeaveAMark(t *testing.T) {
	t.Parallel()
	a, _, e := importedPair(t)
	a.must(os.MkdirAll(filepath.Join(a.library, "private"), 0o700))
	link := filepath.Join(a.library, "private", "elsewhere")
	a.must(os.Symlink("../topics", link))
	has(t, "遺忘", a.on("memory-forget", e), "本機：已停止使用", "沒有為其他設備留下排除記號")
	a.must(os.Remove(link))
	a.sync()
	if len(a.marks()) != 0 {
		t.Errorf("判定只在遺忘的當下：%v", a.marks())
	}
}

// 一次復原多筆時移除的記號不算誤刪，不需要另外確認。
func TestRestoringManyIsNotAMassDeletion(t *testing.T) {
	t.Parallel()
	a, _, _ := pair(t)
	var chats []string
	for i := range 9 {
		chats = append(chats, chat("00000000-0000-4000-8000-00000000010"+string(rune('0'+i)), "合成對話", "我偏好合成項目"+string(rune('甲'+i))+"。"))
	}
	a.export(chats...)
	a.allowExport()
	var saved []memory.Entry
	for i := range chats {
		name := "合成項目" + string(rune('甲'+i))
		saved = append(saved, a.save(name, name, "使用"+name+"。"))
	}
	a.manual()
	a.sync()
	for _, e := range saved {
		a.on("memory-forget", e)
	}
	a.sync()
	if len(a.marks()) != len(chats) {
		t.Fatalf("每個對話應有一個記號：%v", a.marks())
	}
	for _, e := range saved {
		a.munin(0, "memory-restore", "--id", e.ID)
	}
	has(t, "同步", a.sync(), "遠端：已同步")
	if len(a.marks()) != 0 {
		t.Errorf("記號應全部移除：%v", a.marks())
	}
}
