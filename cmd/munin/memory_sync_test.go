package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"milktea-munin/memory"
)

// device 是一台合成電腦，各有自己的家目錄與記憶庫路徑。
type device struct {
	home, library string
}

func newDevice(t *testing.T, folder string) device {
	t.Helper()
	d := device{home: newUser(t)}
	d.library = filepath.Join(d.home, folder)
	d.use(t)
	memoryInit(t, exitOK, "--data-root", d.library, "--confirm")
	return d
}

func (d device) use(t *testing.T) {
	t.Helper()
	useHome(t, d.home)
	t.Setenv("MUNIN_EPHEMERAL", "0")
}

func (d device) read(t *testing.T, name string) string {
	t.Helper()
	return readFile(t, filepath.Join(d.library, filepath.FromSlash(name)))
}

func (d device) git(t *testing.T, args ...string) string {
	t.Helper()
	return gitIn(t, d.library, args...)
}

func bareRemote(t *testing.T) string {
	t.Helper()
	remote := filepath.Join(t.TempDir(), "private.git")
	gitIn(t, filepath.Dir(remote), "init", "-q", "--bare", remote)
	return remote
}

func syncNow(t *testing.T, wantCode int, args ...string) string {
	t.Helper()
	out := munin(t, wantCode, append([]string{"memory-sync"}, args...)...)
	// 訊息只說實際存在的事：提到標有 gone 或標為 guard 的紀錄時，sync-limits.json 真的有。這一版沒有放行，也不提它。
	var records []map[string]any
	if record, err := os.ReadFile(filepath.Join(os.Getenv("HOME"), ".munin", "sync-limits.json")); err == nil {
		json.Unmarshal(record, &records)
	}
	for phrase, has := range map[string]func(one map[string]any) bool{
		"標有 gone":  func(one map[string]any) bool { return one["gone"] == true },
		"標為 guard": func(one map[string]any) bool { return one["place"] == "guard" },
	} {
		if strings.Contains(out, phrase) && !slices.ContainsFunc(records, has) {
			t.Errorf("輸出提到「%s」，紀錄中沒有這種項目：\n%s\n%v", phrase, out, records)
		}
	}
	wantMissing(t, out, "--release", "放行")
	return out
}

func connectRemote(t *testing.T, remote string) string {
	t.Helper()
	return syncNow(t, exitOK, "--remote", remote, "--confirm")
}

// twoDevices 建立接到同一個遠端、內容相同的兩台設備。prepare 在甲機同步前執行。
func twoDevices(t *testing.T, prepare func(a device)) (a, b device, remote string) {
	t.Helper()
	remote = bareRemote(t)
	onDay(t, "2026-01-05")
	a = newDevice(t, "agents-memory")
	if prepare != nil {
		prepare(a)
	}
	connectRemote(t, remote)
	b = newDevice(t, "somewhere/else/memory")
	wantContains(t, connectRemote(t, remote), "遠端：已同步")
	return a, b, remote
}

// published 是遠端歷史中的全部內容，包含路徑與每個提交的每個檔案。
func published(t *testing.T, remote string) string {
	t.Helper()
	var all strings.Builder
	for _, line := range strings.Split(strings.TrimSpace(gitIn(t, remote, "rev-list", "--all", "--objects")), "\n") {
		id, path, _ := strings.Cut(line, " ")
		all.WriteString(path + "\n" + gitIn(t, remote, "cat-file", "-p", id) + "\n")
	}
	return all.String()
}

func commits(t *testing.T, d device) string { return d.git(t, "rev-list", "--count", "HEAD") }

func TestSyncWithoutGitStaysLocal(t *testing.T) {
	d := newDevice(t, "agents-memory")
	t.Setenv("PATH", t.TempDir())
	remember(t, exitOK, preference("回覆語言", "使用繁體中文回覆。")...)
	out := syncNow(t, exitOK)
	wantContains(t, out, "找不到 Git", "未跨設備同步")
	wantMissing(t, out, "已同步")
	if _, err := os.Stat(filepath.Join(d.library, ".git")); err == nil {
		t.Error("沒有 Git 時不應建立 .git")
	}
}

func TestLocalGitStartsAtTheFirstSyncAndSkipsEmptyCommits(t *testing.T) {
	d := newDevice(t, "agents-memory")
	remember(t, exitOK, preference("回覆語言", "使用繁體中文回覆。")...)
	remember(t, exitOK, preference("只留本機", "合成私事。", "--private")...)

	out := syncNow(t, exitOK)
	wantContains(t, out, "本機 Git：已提交", "遠端：未設定遠端，未跨設備同步")
	wantMissing(t, out, "已同步")
	tracked := d.git(t, "ls-files")
	wantContains(t, tracked, "PREFERENCES.md", ".gitignore")
	wantMissing(t, tracked, "private/")
	if status := d.git(t, "status", "--porcelain"); status != "" {
		t.Errorf("提交後索引應與內容一致：%s", status)
	}

	before := snapshot(t, d.library)
	wantContains(t, syncNow(t, exitOK), "本機 Git：無變化")
	wantSame(t, before, snapshot(t, d.library))

	// 已有本機 Git 後，保存記憶就是重要變更。
	remember(t, exitOK, preference("常用編輯器", "使用合成編輯器。")...)
	if got := strings.TrimSpace(commits(t, d)); got != "2" {
		t.Errorf("保存後應提交一次，實際共 %s 筆", got)
	}

	settings(t, exitOK, set("sync_storage=local")...)
	remember(t, exitOK, preference("純本機", "不再提交。")...)
	wantContains(t, syncNow(t, exitOK), "純本機")
	if got := strings.TrimSpace(commits(t, d)); got != "2" {
		t.Errorf("純本機仍提交了，共 %s 筆", got)
	}
}

func TestRemoteNeedsTheOwnersConfirmation(t *testing.T) {
	remote := bareRemote(t)
	d := newDevice(t, "agents-memory")
	wantContains(t, syncNow(t, exitNeedsConfirm, "--remote", remote), "私人", "--confirm")
	if _, err := os.Stat(filepath.Join(d.library, ".git")); err == nil {
		t.Error("確認前不應變更")
	}
	syncNow(t, exitUsage, "--remote", "https://user:"+"synthetic-pass@example.invalid/x.git", "--confirm")
	wantContains(t, connectRemote(t, remote), "遠端：已同步")

	other := bareRemote(t)
	wantContains(t, syncNow(t, exitNeedsConfirm, "--remote", other), "已設定")
	d.git(t, "remote", "add", "second", other)
	wantContains(t, syncNow(t, exitNeedsConfirm), "只使用一個")
}

// 兩台路徑不同的設備離線修改，獨立變更合併，同一筆的矛盾修改保留雙方。
func TestOfflineChangesFromTwoDevicesMeet(t *testing.T) {
	var project, language memory.Entry
	var repo string
	a, b, remote := twoDevices(t, func(a device) {
		repo = newRepo(t, filepath.Join(a.home, "work", "app"), "甲", "https://git.example.invalid/team/app.git")
		munin(t, exitOK, "project-update", "--dir", repo, "--name", "合成專案", "--progress", "起點")
		remember(t, exitOK, preference("回覆語言", "使用繁體中文回覆。")...)
		remember(t, exitOK, preference("只留本機", "合成私事。", "--private")...)
	})
	language = only(t, slices.DeleteFunc(stored(t, a.library, "active"), func(e memory.Entry) bool { return e.Title != "回覆語言" }))
	project = only(t, slices.DeleteFunc(stored(t, a.library, "active"), func(e memory.Entry) bool { return e.Kind != "overview" }))

	// 乙機以不同路徑取得同一專案。
	b.use(t)
	clone := filepath.Join(b.home, "elsewhere", "renamed")
	gitIn(t, filepath.Dir(repo), "clone", "-q", repo, clone)
	gitIn(t, clone, "remote", "set-url", "origin", "git@git.example.invalid:team/app.git")
	wantContains(t, munin(t, exitOK, "project-show", "--dir", clone), strings.TrimPrefix(project.Scope[0], "project:"), "合成專案")

	offline := remote + "-offline"
	if err := os.Rename(remote, offline); err != nil {
		t.Fatal(err)
	}
	a.use(t)
	remember(t, exitOK, preference("甲機新增", "甲的獨立內容。")...)
	out := remember(t, exitOK, "--basis", "requested", "--id", language.ID, "--seen", language.Version(), "--body", "使用英文回覆。")
	wantContains(t, out, "本機：已保存", "尚未同步")
	b.use(t)
	remember(t, exitOK, preference("乙機新增", "乙的獨立內容。")...)
	remember(t, exitOK, "--basis", "requested", "--id", language.ID, "--seen", language.Version(), "--body", "使用日文回覆。")
	out = syncNow(t, exitFailed)
	wantContains(t, out, "遠端：尚未同步", "offline", "本機內容仍保留")
	wantMissing(t, out, "已同步")
	if err := os.Rename(offline, remote); err != nil {
		t.Fatal(err)
	}

	a.use(t)
	wantContains(t, syncNow(t, exitOK, "--event", "reconnect"), "遠端：已同步")
	b.use(t)
	wantContains(t, syncNow(t, exitOK, "--event", "reconnect"), "遠端：已同步", "待確認：1 項", "munin memory-pending")
	a.use(t)
	wantContains(t, syncNow(t, exitOK), "遠端：已同步")

	for _, d := range []device{a, b} {
		text := d.read(t, "PREFERENCES.md")
		wantContains(t, text, "甲的獨立內容。", "乙的獨立內容。", "使用英文回覆。", "使用日文回覆。")
		pending := only(t, stored(t, d.library, "pending"))
		if pending.Replaces != language.ID || pending.Body != "使用日文回覆。" {
			t.Errorf("待確認內容不符：%+v", pending)
		}
	}
	if a.read(t, "PREFERENCES.md") != b.read(t, "PREFERENCES.md") {
		t.Error("兩台同步後應相同")
	}
	all := published(t, remote)
	wantMissing(t, all, a.home, b.home, "合成私事", "只留本機", "\nprivate/", "data_root", "synthetic@example")

	// 使用者在甲機決定後，乙機取得同一個結果。
	pending := only(t, stored(t, a.library, "pending"))
	current := only(t, slices.DeleteFunc(stored(t, a.library, "active"), func(e memory.Entry) bool { return e.ID != language.ID }))
	munin(t, exitOK, "memory-pending", "--id", pending.ID, "--seen", pending.Version(), "--current", current.Version(), "--accept")
	b.use(t)
	wantContains(t, syncNow(t, exitOK), "遠端：已同步")
	wantContains(t, b.read(t, "PREFERENCES.md"), "使用日文回覆。")
	wantMissing(t, b.read(t, "PREFERENCES.md"), "使用英文回覆。", `"pending"`)
	if _, err := exec.LookPath("git"); err == nil && b.git(t, "status", "--porcelain") != "" {
		t.Error("合併後索引應與內容一致")
	}
}
