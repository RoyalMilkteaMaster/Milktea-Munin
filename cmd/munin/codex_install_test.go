package main

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

var entries = []string{"munin-make-a-requirement-backup", "munin-memory-init", "munin-newpc-requirement-setup", "munin-settings"}

// codexUser 是一位下載了發行包、已使用 Codex 且有自己指令與 Skill 的使用者。
type codexUser struct {
	t                     *testing.T
	home, download, codex string
}

func newCodexUser(t *testing.T) *codexUser {
	t.Helper()
	home := t.TempDir()
	u := &codexUser{t, home, filepath.Join(home, "下載 munin"), filepath.Join(home, ".codex")}
	for line := range strings.Lines(readFile(t, "../../release/package-files.txt")) {
		if name := strings.TrimSpace(line); name != "" && !strings.HasPrefix(name, "#") {
			write(t, filepath.Join(u.download, name), readFile(t, filepath.Join("..", "..", name)))
		}
	}
	if out, err := exec.Command("go", "build", "-buildvcs=false", "-o", filepath.Join(u.download, exeFile()), ".").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	u.account(u.codex)
	return u
}

// account 建立一個已有使用者內容的 Codex 設定目錄。
func (u *codexUser) account(folder string) {
	write(u.t, filepath.Join(folder, "AGENTS.md"), "我的既有指令\r\n沒有結尾換行")
	write(u.t, filepath.Join(folder, "config.toml"), "model = \"synthetic\"\n")
	write(u.t, filepath.Join(folder, "skills", "my-skill", "SKILL.md"), "我的 Skill\n")
}

func (u *codexUser) app() string { return filepath.Join(u.home, ".munin", "app", exeFile()) }

// run 以隔離環境執行指定的 munin，不繼承真實的 HOME 與平台設定目錄。
func (u *codexUser) run(exe string, wantCode int, args ...string) string {
	u.t.Helper()
	cmd := exec.Command(exe, args...)
	cmd.Dir = u.home
	cmd.Env = []string{"HOME=" + u.home, "USERPROFILE=" + u.home, "PATH=" + os.Getenv("PATH")}
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil {
		u.t.Fatal(err)
	}
	if code := cmd.ProcessState.ExitCode(); code != wantCode {
		u.t.Fatalf("munin %v\n結束碼 %d，預期 %d\n%s", args, code, wantCode, out)
	}
	return string(out)
}

func (u *codexUser) install(wantCode int, args ...string) string {
	u.t.Helper()
	return u.run(filepath.Join(u.download, exeFile()), wantCode, append([]string{"codex-install"}, args...)...)
}

func exeFile() string {
	if runtime.GOOS == "windows" {
		return "munin.exe"
	}
	return "munin"
}

func TestCodexInstallAddsOnlyFourManualEntries(t *testing.T) {
	u := newCodexUser(t)
	before := snapshot(t, u.codex)
	out := u.install(exitOK)
	wantContains(t, out, "$munin-memory-init", "尚未接入")

	after := snapshot(t, u.codex)
	for name, content := range before {
		if after[name] != content {
			t.Errorf("既有的 %s 被改變", name)
		}
	}
	var added []string
	for name := range after {
		if _, existed := before[name]; !existed && strings.HasSuffix(name, "/SKILL.md") {
			added = append(added, strings.TrimSuffix(strings.TrimPrefix(name, "skills/"), "/SKILL.md"))
		}
	}
	slices.Sort(added)
	if !slices.Equal(added, entries) {
		t.Fatalf("安裝的入口 %v，預期 %v", added, entries)
	}
	for _, name := range entries {
		wantContains(t, after["skills/"+name+"/agents/openai.yaml"], "allow_implicit_invocation: false")
		wantContains(t, after["skills/"+name+"/SKILL.md"], "name: "+name+"\n", u.app(), "尚未接入")
	}
	// 首次安裝只放程式，不啟用任何模組。
	if got := names(snapshot(t, filepath.Join(u.home, ".munin"))); slices.ContainsFunc(got, func(name string) bool { return !strings.HasPrefix(name, "app/") }) {
		t.Errorf("首次安裝建立了程式以外的狀態：%v", got)
	}
	if _, err := os.Stat(filepath.Join(u.home, "agents-memory")); err == nil {
		t.Error("首次安裝建立了記憶庫")
	}
}

func TestCodexEntriesWorkAfterDownloadIsRemoved(t *testing.T) {
	u := newCodexUser(t)
	u.install(exitOK)
	if err := os.RemoveAll(u.download); err != nil {
		t.Fatal(err)
	}
	for _, name := range entries {
		skill := readFile(t, filepath.Join(u.codex, "skills", name, "SKILL.md"))
		flow := filepath.Join(u.home, ".munin", "app", "skills", name, "SKILL.md")
		wantContains(t, skill, flow)
		if readFile(t, flow) != readFile(t, filepath.Join("..", "..", "skills", name, "SKILL.md")) {
			t.Errorf("%s 指向的流程與共用內容不同", name)
		}
	}
	// 由已安裝的程式重跑，補回遺失的入口，其他檔案不變。
	before := snapshot(t, u.home)
	if err := os.RemoveAll(filepath.Join(u.codex, "skills", entries[0])); err != nil {
		t.Fatal(err)
	}
	u.run(u.app(), exitOK, "codex-install")
	wantSame(t, before, snapshot(t, u.home))
}

func TestCodexConnectAddsOneSectionPerAccount(t *testing.T) {
	u := newCodexUser(t)
	second := filepath.Join(u.home, "codex 第二帳號")
	u.account(second)
	original := readFile(t, filepath.Join(u.codex, "AGENTS.md"))

	// 沒有啟用 Memory 就不能接入，也不代為啟用。
	wantContains(t, u.install(exitNeedsConfirm, "--connect", "work"), "munin-memory-init", "尚未變更")
	if got := readFile(t, filepath.Join(u.codex, "AGENTS.md")); got != original {
		t.Fatalf("拒絕接入卻改了指令：%q", got)
	}
	u.run(filepath.Join(u.download, exeFile()), exitOK, "memory-init")

	u.install(exitOK, "--connect", "work")
	guidance := readFile(t, filepath.Join(u.codex, "AGENTS.md"))
	if !strings.HasPrefix(guidance, original) {
		t.Errorf("既有指令未完整保留：%q", guidance)
	}
	wantContains(t, guidance, "--ai codex --account codex/work --environment ", u.app(), "memory-read", "memory-write", "notices", "update --auto")
	wantContains(t, readFile(t, filepath.Join(u.codex, "skills", "munin-settings", "SKILL.md")), "--account codex/work")

	// 只有接入的帳號列為已接入。
	out := u.run(u.app(), exitOK, "memory-init")
	wantContains(t, out, "已接入 AI：Codex（"+u.codex+"）")
	if got := readFile(t, filepath.Join(second, "AGENTS.md")); got != original {
		t.Errorf("未接入的帳號被改變：%q", got)
	}
	u.install(exitOK, "--codex-home", second, "--connect", "home")
	wantContains(t, readFile(t, filepath.Join(second, "AGENTS.md")), "--account codex/home")

	// 重複安裝不產生第二份，不需重新指定帳號，區段後方的使用者內容也保留。
	write(t, filepath.Join(u.codex, "AGENTS.md"), guidance+"後來加的指令\n")
	before := snapshot(t, u.home)
	u.install(exitOK)
	u.install(exitOK, "--connect", "work")
	wantSame(t, before, snapshot(t, u.home))
	if n := strings.Count(readFile(t, filepath.Join(u.codex, "AGENTS.md")), "munin:begin"); n != 1 {
		t.Errorf("Munin 區段有 %d 個", n)
	}

	// 改名會讓原帳號的授權限制失效，不能只靠重跑完成。
	wantContains(t, u.install(exitNeedsConfirm, "--connect", "other"), "codex/work")
	wantSame(t, before, snapshot(t, u.home))
}

func TestCodexInstallRefreshesOutdatedSection(t *testing.T) {
	u := newCodexUser(t)
	u.install(exitOK)
	u.run(u.app(), exitOK, "memory-init")
	u.install(exitOK, "--connect", "work")
	path := filepath.Join(u.codex, "AGENTS.md")
	want := readFile(t, path)
	write(t, path, strings.Replace(want, "memory-search", "舊命令", 1))
	u.install(exitOK)
	if got := readFile(t, path); got != want {
		t.Errorf("舊版區段未更新：%q", got)
	}
}

func TestCodexInstallRefusesToTouchUnclearContent(t *testing.T) {
	const begin, end = "<!-- munin:begin -->\n", "<!-- munin:end -->\n"
	for name, tc := range map[string]struct {
		path, content, want string
		args                []string
		code                int
	}{
		"同名但不是 Munin 安裝的 Skill": {"skills/munin-settings/SKILL.md", "使用者自己的同名 Skill\n", "munin-settings", nil, exitFailed},
		"缺少結束標記":                {"AGENTS.md", "甲\n" + begin + "乙\n", "標記", nil, exitFailed},
		"結束標記在前":                {"AGENTS.md", end + begin, "標記", nil, exitFailed},
		"兩個區段":                  {"AGENTS.md", begin + end + begin + end, "標記", nil, exitFailed},
		"指令由 override 取代":       {"AGENTS.override.md", "覆寫\n", "AGENTS.override.md", []string{"--connect", "work"}, exitNeedsConfirm},
		"帳號名稱無效":                {"AGENTS.md", "甲\n", "帳號名稱", []string{"--connect", "a b"}, exitUsage},
	} {
		t.Run(name, func(t *testing.T) {
			u := newCodexUser(t)
			u.run(filepath.Join(u.download, exeFile()), exitOK, "memory-init")
			write(t, filepath.Join(u.codex, filepath.FromSlash(tc.path)), tc.content)
			before := snapshot(t, u.codex)
			wantContains(t, u.install(tc.code, tc.args...), tc.want)
			wantSame(t, before, snapshot(t, u.codex))
		})
	}
	u := newCodexUser(t)
	wantContains(t, u.install(exitFailed, "--codex-home", filepath.Join(u.home, "打錯")), "找不到")
}

func TestCodexInstallKeepsLinkAndPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("符號連結與權限位元")
	}
	u := newCodexUser(t)
	u.run(filepath.Join(u.download, exeFile()), exitOK, "memory-init")
	real, link := filepath.Join(u.home, "dotfiles", "AGENTS.md"), filepath.Join(u.codex, "AGENTS.md")
	write(t, real, "由 dotfiles 管理\n")
	if err := os.Chmod(real, 0o644); err != nil {
		t.Fatal(err)
	}
	os.Remove(link)
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	u.install(exitOK, "--connect", "work")
	if info, err := os.Lstat(link); err != nil || info.Mode()&fs.ModeSymlink == 0 {
		t.Error("符號連結被換成一般檔案")
	}
	if info, err := os.Stat(real); err != nil || info.Mode().Perm() != 0o644 {
		t.Errorf("權限改變：%v %v", info.Mode(), err)
	}
	wantContains(t, readFile(t, real), "由 dotfiles 管理", "codex/work")
}

func TestCodexInstallWarnsAboutShadowedSetup(t *testing.T) {
	u := newCodexUser(t)
	u.install(exitOK)
	u.run(u.app(), exitOK, "memory-init")
	u.install(exitOK, "--connect", "work")
	write(t, filepath.Join(u.codex, "AGENTS.override.md"), "覆寫\n")
	write(t, filepath.Join(u.home, ".agents", "skills", "munin-settings", "SKILL.md"), "另一份\n")
	wantContains(t, u.install(exitOK), "AGENTS.override.md", filepath.Join(".agents", "skills", "munin-settings"))
}

// Codex 以環境變數提供對話識別，隨拋對話因此不需另外指定就能留下紀錄。
func TestCodexConversationComesFromEnvironment(t *testing.T) {
	home := newUser(t)
	memoryInit(t, exitOK)
	t.Setenv("MUNIN_EPHEMERAL", "1")
	t.Setenv("CODEX_THREAD_ID", "synthetic-thread")
	records := func() int {
		entries, _ := os.ReadDir(filepath.Join(home, ".munin", "ephemeral-chats"))
		return len(entries)
	}
	// 其他平台可能由 Codex 啟動而繼承同一變數，不得採用。
	wantContains(t, munin(t, exitOK, "memory-access", "--ai", "claude"), "平台未提供對話識別")
	if n := records(); n != 0 {
		t.Errorf("其他平台採用了 Codex 的對話識別：%d", n)
	}
	wantLacks(t, munin(t, exitOK, "memory-access", "--ai", "codex"), "平台未提供對話識別")
	munin(t, exitOK, "memory-access", "--conversation", "synthetic-thread", "--ai", "codex")
	if n := records(); n != 1 {
		t.Errorf("同一對話應只有一筆紀錄，實際 %d", n)
	}
	munin(t, exitOK, "memory-access", "--conversation", "explicit", "--ai", "codex")
	if n := records(); n != 2 {
		t.Errorf("明確指定的識別應優先，紀錄數 %d", n)
	}
}
