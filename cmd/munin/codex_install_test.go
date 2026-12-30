package main

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"milktea-munin/environment"
	"milktea-munin/memory"
	"milktea-munin/templates"
)

var entries = []string{"munin-make-a-requirement-backup", "munin-memory-init", "munin-newpc-requirement-setup", "munin-settings"}

// codexUser 是一位下載了發行包、已使用 Codex 且有自己指令與 Skill 的使用者。
type codexUser struct {
	t                     *testing.T
	home, download, codex string
	env                   []string // 例如模擬在某個帳號的 Codex 對話內執行
}

func newCodexUser(t *testing.T) *codexUser {
	t.Helper()
	home := t.TempDir()
	u := &codexUser{t: t, home: home, download: filepath.Join(home, "下載 munin"), codex: filepath.Join(home, ".codex")}
	for line := range strings.Lines(readFile(t, "../../release/package-files.txt")) {
		if name := strings.TrimSpace(line); name != "" && !strings.HasPrefix(name, "#") {
			write(t, filepath.Join(u.download, name), readFile(t, filepath.Join("..", "..", name)))
		}
	}
	if out, err := exec.Command("go", "build", "-buildvcs=false", "-ldflags", trap.Flags(), "-o", filepath.Join(u.download, exeFile()), ".").CombinedOutput(); err != nil {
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
	cmd.Env = append([]string{"HOME=" + u.home, "USERPROFILE=" + u.home, "PATH=" + os.Getenv("PATH")}, u.env...)
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil {
		u.t.Fatal(err)
	}
	if code := cmd.ProcessState.ExitCode(); code != wantCode {
		u.t.Fatalf("munin %v\n結束碼 %d，預期 %d\n%s", args, code, wantCode, out)
	}
	return string(out)
}

// inCodex 模擬 Codex 執行工具時提供的環境。
func (u *codexUser) inCodex(folder string, wantCode int, args ...string) string {
	u.t.Helper()
	u.env = []string{"CODEX_THREAD_ID=synthetic-thread", "CODEX_HOME=" + folder}
	defer func() { u.env = nil }()
	return u.run(u.app(), wantCode, args...)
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
		wantContains(t, after["skills/"+name+"/SKILL.md"], "name: "+name+"\n", u.app())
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
	wantContains(t, guidance, strings.TrimSpace(templates.MemoryGuidance), "--ai codex", u.app(), "memory-read", "memory-write", "notices", "update --auto")
	// 識別由程式依環境判斷，不寫進可能與其他帳號共用的指引。
	wantLacks(t, guidance, "codex/work")

	// 只有接入的帳號列為已接入。
	out := u.run(u.app(), exitOK, "memory-init")
	wantContains(t, out, "已接入 AI：Codex（"+u.codex+"）")
	if got := readFile(t, filepath.Join(second, "AGENTS.md")); got != original {
		t.Errorf("未接入的帳號被改變：%q", got)
	}
	u.install(exitOK, "--codex-home", second, "--connect", "home")
	wantContains(t, u.inCodex(second, exitOK, "memory-access"), "read-write")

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

	u.run(u.app(), exitOK, "memory-init")
	os.Remove(filepath.Join(u.codex, "AGENTS.md"))
	if err := os.Symlink(filepath.Join(u.home, "不存在"), filepath.Join(u.codex, "AGENTS.md")); err != nil {
		t.Skip("無法建立符號連結")
	}
	wantContains(t, u.install(exitFailed, "--connect", "work"), "不存在")
	if _, err := os.Stat(filepath.Join(u.codex, "skills", "munin-settings")); err == nil {
		t.Error("檢查未通過卻已寫入入口")
	}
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
	wantContains(t, readFile(t, real), "由 dotfiles 管理", "munin:begin")
}

func TestCodexInstallWarnsAboutShadowedSetup(t *testing.T) {
	u := newCodexUser(t)
	u.install(exitOK)
	u.run(u.app(), exitOK, "memory-init")
	u.install(exitOK, "--connect", "work")
	write(t, filepath.Join(u.codex, "AGENTS.override.md"), "覆寫\n")
	wantContains(t, u.install(exitOK), "AGENTS.override.md")

	// Codex 不傳 CODEX_HOME 給工具時，非預設帳號會被當成預設帳號。
	second := filepath.Join(u.home, "codex2")
	write(t, filepath.Join(second, "config.toml"), "[shell_environment_policy]\ninherit = \"core\"\n")
	wantContains(t, u.install(exitOK, "--codex-home", second), "CODEX_HOME")
	write(t, filepath.Join(second, "config.toml"), "[shell_environment_policy]\ninherit = \"core\"\nset = { CODEX_HOME = \"x\" }\n")
	wantLacks(t, u.install(exitOK, "--codex-home", second), "CODEX_HOME")
}

// 兩個帳號共用同一份指引檔時，只有本人接入的帳號取得授權，參數不能改用別人的識別。
func TestCodexSharedGuidanceDoesNotShareAuthorization(t *testing.T) {
	u := newCodexUser(t)
	second := filepath.Join(u.home, "codex2")
	u.account(second)
	shared := filepath.Join(u.home, "dotfiles", "AGENTS.md")
	write(t, shared, "共用指令\n")
	for _, folder := range []string{u.codex, second} {
		os.Remove(filepath.Join(folder, "AGENTS.md"))
		if err := os.Symlink(shared, filepath.Join(folder, "AGENTS.md")); err != nil {
			t.Skip("無法建立符號連結")
		}
	}
	u.install(exitOK)
	u.run(u.app(), exitOK, "memory-init")
	write(t, filepath.Join(u.home, "agents-memory", "PREFERENCES.md"), item(1, "回覆語言", "preference", `"global"`, "active", "", "合成偏好"))
	u.install(exitOK, "--connect", "work")

	wantContains(t, u.install(exitOK, "--codex-home", second), "尚未接入", "AGENTS.md")
	wantContains(t, u.inCodex(u.codex, exitOK, "memory-read", "--ai", "codex"), "合成偏好")
	for _, claim := range [][]string{nil, {"--ai", "codex"}, {"--ai", "codex", "--account", "codex/work"}, {"--account", "codex/work", "--ai", "codex"}, {"--ai", "claude", "--account", "claude/work"}} {
		wantLacks(t, u.inCodex(second, exitFailed, append([]string{"memory-read"}, claim...)...), "合成偏好")
	}
	out := u.run(u.app(), exitOK, "memory-init")
	wantContains(t, out, "已接入 AI：Codex（"+u.codex+"）")
	wantLacks(t, out, second+"）、", "、Codex（"+second)

	// 各自接入後分別限制。同一識別不能給兩個帳號。
	wantContains(t, u.install(exitNeedsConfirm, "--codex-home", second, "--connect", "WORK"), "codex/work")
	u.install(exitOK, "--codex-home", second, "--connect", "home")
	u.run(u.app(), exitOK, "memory-access", "--limit", "account:codex/home=isolated")
	u.inCodex(second, exitFailed, "memory-read", "--ai", "codex", "--account", "codex/work")
	u.inCodex(u.codex, exitOK, "memory-read", "--ai", "codex")
}

// 參數只能收緊授權，與 Claude Code 端相同。自稱其他平台、環境或對話，都不能擺脫已偵測到的限制。
func TestCodexArgumentsCannotWidenAccess(t *testing.T) {
	u := newCodexUser(t)
	second := filepath.Join(u.home, "codex2")
	u.account(second)
	write(t, filepath.Join(u.home, ".claude", "settings.json"), "{}")
	u.install(exitOK)
	munin := u.app()
	u.run(munin, exitOK, "memory-init")
	write(t, filepath.Join(u.home, "agents-memory", "RULES.md"), syntheticRule)
	u.install(exitOK, "--connect", "work")

	// Codex 只提供對話識別與設定目錄，其餘由程式判斷。
	chat := func(folder, id string, env ...string) func(int, ...string) string {
		return func(wantCode int, args ...string) string {
			t.Helper()
			u.env = append([]string{"CODEX_HOME=" + folder, "CODEX_THREAD_ID=" + id}, env...)
			defer func() { u.env = nil }()
			return u.run(munin, wantCode, args...)
		}
	}
	claims := [][]string{
		{}, {"--ai", "codex"}, {"--ai", "claude"}, {"--ai", "Codex", "--account", "codex/work"}, {"--account", "claude/work", "--ai", "claude"},
		{"--ai", "none", "--account", "none"}, {"--environment", "none"}, {"--ai", "claude", "--environment", "none"},
		{"--conversation", "another"}, {"--ai", "claude", "--conversation", "another"},
	}
	refused := func(run func(int, ...string) string, reason string) {
		t.Helper()
		for _, claim := range claims {
			out := run(exitFailed, append([]string{"memory-read"}, claim...)...)
			wantContains(t, out, reason)
			wantLacks(t, out, "合成資料")
		}
	}
	allowed := func(run func(int, ...string) string, args ...string) {
		t.Helper()
		wantContains(t, run(exitOK, append([]string{"memory-read"}, args...)...), "不得刪除合成資料")
	}
	work, other := chat(u.codex, "work-chat"), chat(second, "other-chat")
	refused(other, "尚未接入")
	allowed(work)
	allowed(work, "--ai", "claude", "--account", "claude/default")
	for _, target := range []string{"account:codex/work", "ai:codex", "environment:" + environment.Current()} {
		u.run(munin, exitOK, "memory-access", "--limit", target+"=isolated")
		refused(work, "受限")
		u.run(munin, exitOK, "memory-access", "--limit", target+"=read-write", "--confirm")
	}

	// 與 Claude Code 互相啟動時兩者的環境變數並存，任一方未接入或受限都不能讀取。
	inClaude := []string{"CLAUDECODE=1", "CLAUDE_CODE_SESSION_ID=claude-chat"}
	both := chat(u.codex, "work-chat", inClaude...)
	refused(both, "尚未接入")
	u.run(munin, exitOK, "claude-install", "--connect", "default")
	allowed(both)
	allowed(both, "--ai", "codex")
	refused(chat(second, "other-chat", inClaude...), "尚未接入")
	for _, target := range []string{"account:codex/work", "account:claude/default"} {
		u.run(munin, exitOK, "memory-access", "--limit", target+"=isolated")
		refused(both, "受限")
		u.run(munin, exitOK, "memory-access", "--limit", target+"=read-write", "--confirm")
	}

	// 隨拋對話首次存取就改填識別，遺失標識後也不能恢復。放寬設定後仍維持原等級。
	u.run(munin, exitOK, "memory-access", "--ephemeral", "isolated")
	for i, claim := range claims {
		id := fmt.Sprintf("ephemeral-%d", i)
		chat(u.codex, id, memory.EphemeralEnv+"=1")(exitFailed, append([]string{"memory-read"}, claim...)...)
		refused(chat(u.codex, id), "受限")
	}
	u.run(munin, exitOK, "memory-access", "--ephemeral", "read-only", "--confirm")
	refused(chat(u.codex, "ephemeral-1"), "受限")
	allowed(chat(u.codex, "fresh"))
}

// 帳號登記無效或名稱已被使用時，在變更設定目錄前停止。
func TestCodexInstallChecksAccountRecordsFirst(t *testing.T) {
	u := newCodexUser(t)
	u.install(exitOK)
	u.run(u.app(), exitOK, "memory-init")
	config, before := filepath.Join(u.home, ".munin", "config.json"), snapshot(t, u.codex)
	original := readFile(t, config)
	for value, code := range map[string]int{`"text"`: exitFailed, `{"` + filepath.ToSlash(u.home) + `":"codex/work"}`: exitNeedsConfirm} {
		write(t, filepath.Join(u.home, "AGENTS.md"), memory.GuidanceMarker+" -->\n")
		write(t, config, strings.Replace(original, "{", `{"connected_accounts":`+value+",", 1))
		u.install(code, "--connect", "work")
		wantSame(t, before, snapshot(t, u.codex))
	}
	write(t, config, strings.Replace(original, "{", `{"connected_accounts":null,`, 1))
	u.install(exitOK, "--connect", "work")
}

// Codex 不合併同名 Skill，已有同名全域入口時不建立第二份。範圍與名稱規則依 Codex CLI 0.179.0 的 skills/list 實測。
func TestCodexInstallDoesNotDuplicateExistingEntries(t *testing.T) {
	const named, unnamed = "---\nname: munin-settings\ndescription: 合成\n---\n", "---\ndescription: 合成\n---\n"
	u := newCodexUser(t)
	shared := filepath.Join(u.home, ".agents", "skills")
	for _, c := range []struct{ name, path, content string }{
		{"第一層", ".agents/skills/munin-settings", named},
		{"資料夾名稱不同", ".agents/skills/other", named},
		{"分組資料夾", ".agents/skills/group/munin-settings", named},
		{"最深的第六層", ".agents/skills/1/2/3/4/5/6", named},
		{"其他 Skill 之內", ".agents/skills/other/inner", named},
		{"根目錄本身", ".agents/skills", named},
		{"同一帳號的分組資料夾", ".codex/skills/group/other", named},
		{"沒有名稱時用資料夾名稱", ".agents/skills/group/munin-settings", unnamed},
		{"加引號的鍵", ".agents/skills/group/other", "---\n\"name\": munin-settings\ndescription: 合成\n---\n"},
		{"Codex 會自行修補的說明", ".agents/skills/other", "---\nname: \"munin\\x2dsettings\"\ndescription: 用途: 說明\n---\n"},
		{"加引號與註解", ".agents/skills/other", "---\r\ndescription: 合成\r\nname : \"munin-settings\" # 註解\r\n---"},
		{"多行寫法", ".agents/skills/other", "---\nname: >-\n  munin-settings\ndescription: 合成\n---\n"},
	} {
		path := filepath.Join(u.home, filepath.FromSlash(c.path), "SKILL.md")
		write(t, path, c.content)
		before := snapshot(t, u.codex)
		t.Log(c.name)
		wantContains(t, u.install(exitNeedsConfirm), path, "尚未變更")
		wantSame(t, before, snapshot(t, u.codex))
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	// Codex 不會載入的位置與寫法不阻擋安裝。
	for _, folder := range []string{"1/2/3/4/5/6/7", ".hidden/munin-settings"} {
		write(t, filepath.Join(shared, filepath.FromSlash(folder), "SKILL.md"), named)
	}
	write(t, filepath.Join(shared, "body", "SKILL.md"), unnamed+"name: munin-settings\n")
	elsewhere := filepath.Join(u.home, "dotfiles", "munin-settings")
	write(t, filepath.Join(elsewhere, "SKILL.md"), unnamed)
	write(t, filepath.Join(u.home, "dotfiles", "named.md"), named)
	write(t, filepath.Join(shared, "linked-file", "notes.md"), "")
	if err := os.Symlink(filepath.Join(u.home, "dotfiles", "named.md"), filepath.Join(shared, "linked-file", "SKILL.md")); err != nil {
		t.Skip("無法建立符號連結")
	}
	// 循環連結夠多，重複走訪同一目錄時會逾時。
	for i := range 30 {
		os.Symlink(shared, filepath.Join(shared, fmt.Sprintf("loop-%d", i)))
	}
	u.install(exitOK)
	// 跟隨目錄連結，名稱取自實際的資料夾。
	os.Symlink(elsewhere, filepath.Join(shared, "link"))
	wantContains(t, u.install(exitNeedsConfirm), filepath.Join(shared, "link", "SKILL.md"))

	// skills 整個連到共用位置時是同一份，不算重複。
	u = newCodexUser(t)
	if err := os.Rename(filepath.Join(u.codex, "skills"), filepath.Join(u.home, "skills")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(u.home, ".agents"), 0o755); err != nil {
		t.Fatal(err)
	}
	if os.Rename(filepath.Join(u.home, "skills"), filepath.Join(u.home, ".agents", "skills")) != nil ||
		os.Symlink(filepath.Join(u.home, ".agents", "skills"), filepath.Join(u.codex, "skills")) != nil {
		t.Skip("無法建立符號連結")
	}
	u.install(exitOK)
	u.install(exitOK)
}

// 無法記錄隨拋對話時維持停止存取，一般對話不受影響。
func TestCodexEphemeralChatNeedsWritableState(t *testing.T) {
	home := newUser(t)
	memoryInit(t, exitOK)
	t.Setenv("CODEX_THREAD_ID", "synthetic-thread")
	write(t, filepath.Join(home, ".codex", "AGENTS.md"), "<!-- munin:begin -->\n<!-- munin:end -->\n")
	if err := memory.ConnectAccount(filepath.Join(home, ".munin"), filepath.Join(home, ".codex", "AGENTS.md"), "codex/work"); err != nil {
		t.Fatal(err)
	}
	// 等同唯讀沙箱：讀得到狀態，但不能建立紀錄。
	state := filepath.Join(home, ".munin")
	if err := os.Chmod(state, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(state, 0o700) })
	if os.WriteFile(filepath.Join(state, "probe"), nil, 0o600) == nil {
		t.Skip("目前的身分不受目錄權限限制")
	}
	munin(t, exitOK, "memory-read", "--ai", "codex")
	t.Setenv("MUNIN_EPHEMERAL", "1")
	wantContains(t, munin(t, exitFailed, "memory-read", "--ai", "codex"), "無法記錄隨拋對話")
}

// Codex 以環境變數提供對話識別，隨拋對話因此不需另外指定就能留下紀錄。
func TestCodexConversationComesFromEnvironment(t *testing.T) {
	home := newUser(t)
	memoryInit(t, exitOK)
	t.Setenv("MUNIN_EPHEMERAL", "1")
	records := func() int {
		entries, _ := os.ReadDir(filepath.Join(home, ".munin", "ephemeral-chats"))
		return len(entries)
	}
	wantContains(t, munin(t, exitOK, "memory-access", "--ai", "codex"), "平台未提供對話識別")
	t.Setenv("CODEX_THREAD_ID", "synthetic-thread")
	wantLacks(t, munin(t, exitOK, "memory-access"), "平台未提供對話識別")
	// 參數不能換掉偵測到的識別，否則可以避開這個對話的紀錄。
	munin(t, exitOK, "memory-access", "--conversation", "other", "--ai", "codex")
	if n := records(); n != 1 {
		t.Errorf("同一對話應只有一筆紀錄，實際 %d", n)
	}
	// 首次存取就改填其他平台時，除了自稱的對話，實際對話也要留下紀錄。
	t.Setenv("CODEX_THREAD_ID", "second-thread")
	munin(t, exitOK, "memory-access", "--ai", "claude", "--conversation", "other")
	if n := records(); n != 3 {
		t.Errorf("應另有自稱與實際對話各一筆，共 3 筆，實際 %d", n)
	}
}
