package main

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"milktea-munin/ai-platforms/codex"
	"milktea-munin/environment"
	"milktea-munin/memory"
	"milktea-munin/templates"
	"milktea-munin/tests/hosttrap"
)

var claudeEntries = []string{"munin-make-a-requirement-backup", "munin-memory-init", "munin-newpc-requirement-setup", "munin-settings"}

var buildDir string

// buildMunin 每個版本只建置一次，避免每個測試各等一次編譯。
var buildMunin = sync.OnceValues(func() (string, error) {
	dir, err := os.MkdirTemp("", "munin-claude-test-")
	if err != nil {
		return "", err
	}
	buildDir = dir
	overlay, err := newerGuidance(dir)
	if err != nil {
		return "", err
	}
	for version, overlay := range map[string]string{"v1.0.0": "", "v1.1.0": overlay} {
		out := filepath.Join(dir, version)
		if message, err := exec.Command("go", "build", "-buildvcs=false", "-overlay="+overlay, "-ldflags", "-X main.version="+version+" "+trap.Flags(), "-o", out, ".").CombinedOutput(); err != nil {
			return "", &exec.Error{Name: string(message), Err: err}
		}
	}
	return dir, nil
})

const newerMark = "合成的新版內容"

// newerGuidance 讓 v1.1.0 內嵌的入口與指引和 v1.0.0 不同，不更動原始碼。
func newerGuidance(dir string) (string, error) {
	replace := map[string]string{}
	for _, name := range []string{"entry.md", "guidance.md"} {
		source, err := filepath.Abs(filepath.Join("../../ai-platforms/claude", name))
		if err != nil {
			return "", err
		}
		text, err := os.ReadFile(source)
		if err != nil {
			return "", err
		}
		replace[source] = filepath.Join(dir, name)
		if err := os.WriteFile(replace[source], append(text, "- "+newerMark+"\n"...), 0o600); err != nil {
			return "", err
		}
	}
	data, err := json.Marshal(map[string]any{"Replace": replace})
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "overlay.json")
	return path, os.WriteFile(path, data, 0o600)
}

var trap *hosttrap.Trap

func TestMain(m *testing.M) {
	trap = hosttrap.Set()
	codex.SystemSkills = trap.SystemSkills
	// 測試須以自己的替身取代這兩個接縫，否則會盤點或安裝到真實電腦。
	scanEnvironment = func() environment.Inventory { trap.Record("ScanMachine"); return environment.Inventory{} }
	scanPart = func(bool) environment.Inventory { trap.Record("ScanPart"); return environment.Inventory{} }
	runCommand = func(_ context.Context, env string, command []string, _ bool) error {
		trap.Record("RunCommand " + env + " " + strings.Join(command, " "))
		return errors.New("測試沒有替換安裝接縫")
	}
	code := m.Run()
	if buildDir != "" {
		os.RemoveAll(buildDir)
	}
	os.Exit(trap.Check(code))
}

// claudeUser 是一位有預設 Claude Code 設定目錄的合成使用者。
type claudeUser struct {
	t    *testing.T
	home string
	env  []string // 額外的環境變數
}

func newClaudeUser(t *testing.T) *claudeUser {
	u := &claudeUser{t: t, home: t.TempDir()}
	u.mkdir(".claude")
	return u
}

func (u *claudeUser) path(name string) string { return filepath.Join(u.home, filepath.FromSlash(name)) }

func (u *claudeUser) mkdir(name string) {
	u.t.Helper()
	if err := os.MkdirAll(u.path(name), 0o700); err != nil {
		u.t.Fatal(err)
	}
}

func (u *claudeUser) read(name string) string {
	u.t.Helper()
	data, err := os.ReadFile(u.path(name))
	if err != nil {
		u.t.Fatal(err)
	}
	return string(data)
}

// download 模擬解壓後的發行包，回傳其中的執行檔。
func (u *claudeUser) download(version string) string {
	u.t.Helper()
	builds, err := buildMunin()
	if err != nil {
		u.t.Fatal(err)
	}
	dir := u.path("Downloads/munin-" + version)
	name := "munin"
	if runtime.GOOS == "windows" {
		name = "munin.exe"
	}
	list, err := os.ReadFile("../../release/package-files.txt")
	if err != nil {
		u.t.Fatal(err)
	}
	for file := range strings.Lines(string(list)) {
		if file = strings.TrimSpace(file); file == "" || strings.HasPrefix(file, "#") {
			continue
		}
		content, err := os.ReadFile(filepath.Join("../..", file))
		if err != nil {
			u.t.Fatal(err)
		}
		write(u.t, filepath.Join(dir, file), string(content))
	}
	data, err := os.ReadFile(filepath.Join(builds, version))
	if err != nil {
		u.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o755); err != nil {
		u.t.Fatal(err)
	}
	return filepath.Join(dir, name)
}

func (u *claudeUser) installed() string {
	name := "munin"
	if runtime.GOOS == "windows" {
		name = "munin.exe"
	}
	return u.path(".munin/app/" + name)
}

// run 不繼承測試程序的環境，避免讀到真實帳號。
func (u *claudeUser) run(exe string, wantCode int, args ...string) string {
	u.t.Helper()
	cmd := exec.Command(exe, args...)
	cmd.Dir = u.home
	cmd.Env = append([]string{"HOME=" + u.home, "USERPROFILE=" + u.home, "PATH=" + os.Getenv("PATH")}, u.env...)
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil {
		u.t.Fatal(err)
	}
	if code := cmd.ProcessState.ExitCode(); code != wantCode {
		u.t.Fatalf("munin %v 結束碼 %d，預期 %d\n%s", args, code, wantCode, out)
	}
	return string(out)
}

// inClaude 模擬 Claude Code 提供給 Hook 與命令的環境變數。configDir 空白時為預設帳號。
func (u *claudeUser) inClaude(configDir string) *claudeUser {
	env := []string{"CLAUDECODE=1", "CLAUDE_CODE_SESSION_ID=synthetic-session"}
	if configDir != "" {
		env = append(env, "CLAUDE_CONFIG_DIR="+u.path(configDir))
	}
	return &claudeUser{t: u.t, home: u.home, env: env}
}

func (u *claudeUser) remember(content string) {
	write(u.t, u.path("agents-memory/RULES.md"), content)
}

const syntheticRule = "## 合成紅燈\n<!-- munin {\"id\":\"m-00000000000000aa\",\"kind\":\"lesson\",\"scope\":[\"global\"],\"sources\":[\"user:2026-01-01\"],\"status\":\"active\",\"level\":\"red\"} -->\n不得刪除合成資料。\n"

// connected 回傳已啟用 Memory 並接入預設帳號的使用者與下載的執行檔。
func connected(t *testing.T) (*claudeUser, string) {
	u := newClaudeUser(t)
	munin := u.download("v1.0.0")
	u.run(munin, exitOK, "memory-init")
	u.run(munin, exitOK, "claude-install", "--connect", "default")
	return u, munin
}

func TestClaudeInstallKeepsWorkingAfterDownloadIsRemoved(t *testing.T) {
	u := newClaudeUser(t)
	download := u.download("v1.0.0")
	out := u.run(download, exitOK, "claude-install")
	wantContains(t, out, "尚未接入")
	for _, name := range claudeEntries {
		wantContains(t, out, "/"+name)
	}
	if err := os.RemoveAll(u.path("Downloads")); err != nil {
		t.Fatal(err)
	}

	for _, name := range claudeEntries {
		skill := u.read(".claude/skills/" + name + "/SKILL.md")
		header, body, _ := strings.Cut(strings.TrimPrefix(skill, "---\n"), "\n---\n")
		wantContains(t, header, "name: "+name, "disable-model-invocation: true")
		flow := u.path(".munin/app/skills/" + name + "/SKILL.md")
		wantContains(t, body, flow, filepath.ToSlash(u.installed()))
		if _, err := os.Stat(flow); err != nil {
			t.Error("入口指向的流程不存在：", err)
		}
		if strings.Contains(skill, "Downloads") {
			t.Errorf("%s 仍指向下載位置", name)
		}
	}
	// 安裝只多出四個入口，不寫入指引或 Hook，也不啟用任何模組。
	want := []string{"skills/"}
	for _, name := range claudeEntries {
		want = append(want, "skills/"+name+"/", "skills/"+name+"/SKILL.md")
	}
	slices.Sort(want)
	if got := names(snapshot(t, u.path(".claude"))); !slices.Equal(got, want) {
		t.Errorf("設定目錄為 %v，預期 %v", got, want)
	}
	if got := names(snapshot(t, u.home)); slices.Contains(got, ".munin/config.json") || slices.Contains(got, "agents-memory/") {
		t.Errorf("安裝不應啟用功能：%v", got)
	}
	// 沒有接入記憶的帳號仍可使用設定中心。
	wantContains(t, u.inClaude("").run(u.installed(), exitOK, "settings", "--set", "notify_mode=quiet"), "quiet")
}

func TestClaudeConnectNeedsEnabledMemoryAndConsent(t *testing.T) {
	u := newClaudeUser(t)
	munin := u.download("v1.0.0")
	wantContains(t, u.run(munin, exitNeedsConfirm, "claude-install", "--connect", "default"), "尚未啟用", "/munin-memory-init")
	if got := names(snapshot(t, u.path(".claude"))); len(got) != 0 {
		t.Errorf("未接入時不應寫入：%v", got)
	}
	u.run(munin, exitOK, "memory-init")
	u.remember(syntheticRule)
	// Memory 已由其他 AI 啟用時，安裝入口也不等於取得記憶授權。
	u.run(munin, exitOK, "claude-install")
	for _, args := range [][]string{{"memory-read"}, {"memory-check", "刪除"}, {"memory-search", "合成"}} {
		out := u.inClaude("").run(munin, exitFailed, args...)
		if wantContains(t, out, "尚未接入"); strings.Contains(out, "不得刪除") {
			t.Errorf("未接入的帳號取得記憶：%s", out)
		}
	}
	wantContains(t, u.run(munin, exitOK, "memory-init"), "已接入 AI：無")
	u.run(munin, exitOK, "claude-install", "--connect", "default")
	wantContains(t, u.run(munin, exitOK, "memory-init"), "已接入 AI：Claude Code")
	wantContains(t, u.inClaude("").run(munin, exitOK, "memory-read"), "不得刪除合成資料")
}

func TestClaudeInstallPreservesExistingSetupAndRepeats(t *testing.T) {
	u := newClaudeUser(t)
	const instructions = "# 我的指令\r\n\r\n- 保留這一行\r\n"
	const settings = `{"zeta":1,"permissions":{"allow":["Bash(a && b)"]},"hooks":{"Stop":[],"SessionStart":[{"matcher":"startup","hooks":[{"type":"command","command":"my-hook <x>"}]}]},"alpha":[1,2]}`
	write(t, u.path(".claude/CLAUDE.md"), instructions)
	write(t, u.path(".claude/settings.json"), settings)
	write(t, u.path(".claude/skills/mine/SKILL.md"), "我的 Skill")
	munin := u.download("v1.0.0")
	u.run(munin, exitOK, "memory-init")
	u.run(munin, exitOK, "claude-install", "--connect", "default")

	guidance := u.read(".claude/CLAUDE.md")
	if !strings.HasPrefix(guidance, instructions) || strings.Contains(strings.ReplaceAll(guidance, "\r\n", ""), "\n") {
		t.Errorf("原有指令或換行格式改變：%q", guidance)
	}
	wantContains(t, guidance, memory.GuidanceMarker, "munin memory-read")
	wantContains(t, strings.ReplaceAll(guidance, "\r\n", "\n"), strings.TrimSpace(templates.MemoryGuidance))
	changed := u.read(".claude/settings.json")
	wantContains(t, changed, `"Bash(a && b)"`, `"my-hook <x>"`, `"Stop": []`, `"claude-session-start"`)
	if strings.Index(changed, "zeta") > strings.Index(changed, "alpha") {
		t.Errorf("設定的順序改變：%s", changed)
	}
	if !json.Valid([]byte(changed)) {
		t.Fatalf("設定不是有效的 JSON：%s", changed)
	}
	if u.read(".claude/skills/mine/SKILL.md") != "我的 Skill" {
		t.Error("使用者的 Skill 改變")
	}

	// 重跑完全不變。使用者在區段後面加上的內容也保留。
	before := snapshot(t, u.home)
	u.run(munin, exitOK, "claude-install")
	u.run(u.installed(), exitOK, "claude-install")
	wantSame(t, before, snapshot(t, u.home))
	write(t, u.path(".claude/CLAUDE.md"), strings.Replace(guidance, "munin memory-read", "舊內容", 1)+"之後的指令\r\n")
	u.run(munin, exitOK, "claude-install")
	if got := u.read(".claude/CLAUDE.md"); got != guidance+"之後的指令\r\n" {
		t.Errorf("只應更新自己的區段：%q", got)
	}
}

func TestClaudeInstallRefusesBeforeChangingAnything(t *testing.T) {
	for _, c := range []struct{ name, file, content, reason string }{
		{"同名但不屬於 Munin 的 Skill", ".claude/skills/munin-settings/SKILL.md", "使用者自己的內容", "不是由 Munin 安裝"},
		{"無法解析的設定", ".claude/settings.json", `{"hooks":`, "無法解析"},
		{"形狀不符的設定", ".claude/settings.json", `{"hooks":{"SessionStart":{}}}`, "SessionStart 的格式不符"},
		{"不完整的標記", ".claude/CLAUDE.md", "<!-- munin:begin -->\n使用者內容\n", "標記不完整"},
		{"重複的標記", ".claude/CLAUDE.md", strings.Repeat("<!-- munin:begin -->\n<!-- munin:end -->\n", 2), "標記不完整或重複"},
	} {
		t.Run(c.name, func(t *testing.T) {
			u := newClaudeUser(t)
			write(t, u.path(c.file), c.content)
			before := snapshot(t, u.path(".claude"))
			munin := u.download("v1.0.0")
			u.run(munin, exitOK, "memory-init")
			wantContains(t, u.run(munin, exitFailed, "claude-install", "--connect", "default"), c.reason)
			wantSame(t, before, snapshot(t, u.path(".claude")))
			// 未完成的安裝不算接入。
			wantContains(t, u.inClaude("").run(munin, exitFailed, "memory-read"), "尚未接入")
		})
	}
	u := &claudeUser{t: t, home: t.TempDir()}
	wantContains(t, u.run(u.download("v1.0.0"), exitFailed, "claude-install"), "設定目錄")
	if _, err := os.Stat(u.path(".claude")); err == nil {
		t.Error("不應自行建立 Claude Code 設定目錄")
	}
}

func TestClaudeInstallFollowsLinkedFiles(t *testing.T) {
	u := newClaudeUser(t)
	write(t, u.path("dotfiles/CLAUDE.md"), "共用指令\n")
	write(t, u.path("dotfiles/settings.json"), "{}")
	for _, name := range []string{"CLAUDE.md", "settings.json"} {
		if err := os.Symlink(u.path("dotfiles/"+name), u.path(".claude/"+name)); err != nil {
			t.Skip("無法建立符號連結：", err)
		}
	}
	munin := u.download("v1.0.0")
	u.run(munin, exitOK, "memory-init")
	u.run(munin, exitOK, "claude-install", "--connect", "default")
	wantContains(t, u.read("dotfiles/CLAUDE.md"), "共用指令", memory.GuidanceMarker)
	wantContains(t, u.read("dotfiles/settings.json"), "claude-session-start")
	if info, err := os.Lstat(u.path(".claude/CLAUDE.md")); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Error("使用者的符號連結被取代")
	}
}

func TestClaudeAccountsConnectSeparately(t *testing.T) {
	u, munin := connected(t)
	u.mkdir("work-profile")
	u.remember(syntheticRule)

	personal, work := u.inClaude(""), u.inClaude("work-profile")
	wantContains(t, personal.run(munin, exitOK, "memory-read"), "不得刪除合成資料")
	// 另一個帳號即使載入相同的指引與 Hook，或自稱是已接入的帳號，也不能沿用授權。
	for _, name := range []string{"CLAUDE.md", "settings.json"} {
		write(t, u.path("work-profile/"+name), u.read(".claude/"+name))
	}
	for _, args := range [][]string{{"memory-read"}, {"memory-read", "--ai", "claude", "--account", "claude/default"}, {"memory-read", "--account", "claude/default", "--ai", "claude"}} {
		out := work.run(munin, exitFailed, args...)
		if wantContains(t, out, "尚未接入"); strings.Contains(out, "合成資料") {
			t.Errorf("未接入的帳號取得記憶：%s", out)
		}
	}
	if out := work.run(munin, exitOK, "claude-session-start"); out != "" {
		t.Errorf("未接入的帳號不應取得啟動訊息：%s", out)
	}

	wantContains(t, work.run(munin, exitOK, "claude-install", "--connect", "Work"), "claude/work")
	wantContains(t, work.run(munin, exitOK, "memory-read"), "不得刪除合成資料")
	u.run(munin, exitOK, "memory-access", "--limit", "account:claude/work=isolated")
	if out := work.run(munin, exitFailed, "memory-read", "--account", "claude/default"); strings.Contains(out, "合成資料") {
		t.Errorf("隔離的帳號取得記憶：%s", out)
	}
	wantContains(t, personal.run(munin, exitOK, "memory-read"), "不得刪除合成資料")
	// 改名會讓原識別的限制失效，因此不直接接受。重跑不必再次指定。
	wantContains(t, work.run(munin, exitNeedsConfirm, "claude-install", "--connect", "other"), "claude/work")
	wantContains(t, work.run(munin, exitOK, "claude-install"), "claude/work")
	u.run(munin, exitUsage, "claude-install", "--connect", "a b")

	// 使用者移除指引區段後即視為未接入。
	write(t, u.path(".claude/CLAUDE.md"), "")
	wantContains(t, personal.run(munin, exitFailed, "memory-read"), "尚未接入")
}

// 參數只能收緊授權。自稱其他平台、環境或對話，都不能擺脫已偵測到的限制。
func TestClaudeArgumentsCannotWidenAccess(t *testing.T) {
	u, munin := connected(t)
	u.mkdir("work-profile")
	u.remember(syntheticRule)
	personal, work := u.inClaude(""), u.inClaude("work-profile")
	claims := [][]string{
		{}, {"--ai", "codex"}, {"--ai", "Claude", "--account", "claude/default"}, {"--account", "codex/work", "--ai", "codex"},
		{"--ai", "none", "--account", "none"}, {"--environment", "none"}, {"--ai", "codex", "--environment", "none"},
		{"--conversation", "another"}, {"--ai", "codex", "--conversation", "another"},
	}
	refused := func(chat *claudeUser, reason string) {
		t.Helper()
		for _, claim := range claims {
			out := chat.run(munin, exitFailed, append([]string{"memory-read"}, claim...)...)
			if wantContains(t, out, reason); strings.Contains(out, "合成資料") {
				t.Errorf("%v 取得記憶：%s", claim, out)
			}
		}
	}
	refused(work, "尚未接入")
	// 沒有限制時，從已接入的對話啟動的其他 AI 可正常使用。
	wantContains(t, personal.run(munin, exitOK, "memory-read", "--ai", "codex", "--account", "codex/work"), "不得刪除合成資料")
	for _, target := range []string{"account:claude/default", "ai:claude", "environment:" + environment.Current()} {
		u.run(munin, exitOK, "memory-access", "--limit", target+"=isolated")
		refused(personal, "受限")
		u.run(munin, exitOK, "memory-access", "--limit", target+"=read-write", "--confirm")
	}
	// 其他 AI 自己的限制仍然有效，其他專案的限制不影響它。
	u.run(munin, exitOK, "memory-access", "--limit", "project:p-other=isolated", "--limit", "account:codex/work=isolated")
	personal.run(munin, exitFailed, "memory-read", "--ai", "codex", "--account", "codex/work")
	wantContains(t, personal.run(munin, exitOK, "memory-read", "--ai", "codex", "--account", "codex/home"), "不得刪除合成資料")
	// 曾是隔離的隨拋對話，遺失標識後換識別也不能恢復。
	u.run(munin, exitOK, "memory-access", "--ephemeral", "isolated")
	ephemeral := u.inClaude("")
	ephemeral.env = append(ephemeral.env, memory.EphemeralEnv+"=1")
	ephemeral.run(munin, exitFailed, "memory-read")
	refused(personal, "受限")
}

// 隨拋對話首次存取就改填識別時，仍須記在偵測到的對話，否則遺失標識後會恢復授權。
func TestClaudeEphemeralChatIsRecordedDespiteArguments(t *testing.T) {
	u, munin := connected(t)
	u.remember(syntheticRule)
	chat := func(id string, env ...string) *claudeUser {
		c := u.inClaude("")
		c.env = append(append(c.env, "CLAUDE_CODE_SESSION_ID="+id), env...)
		return c
	}
	marked := memory.EphemeralEnv + "=1"
	claims := [][]string{
		{}, {"--conversation", "another"}, {"--ai", "codex"}, {"--ai", "codex", "--conversation", "another"},
		{"--conversation", "another", "--ai", "Claude"}, {"--account", "codex/work", "--ai", "codex", "--environment", "none", "--conversation", "another"},
	}
	u.run(munin, exitOK, "memory-access", "--ephemeral", "isolated")
	for i, claim := range claims {
		id, read := "isolated-"+strconv.Itoa(i), append([]string{"memory-read"}, claim...)
		for _, out := range []string{
			chat(id, marked).run(munin, exitFailed, read...),
			chat(id).run(munin, exitFailed, "memory-read"),
			chat(id).run(munin, exitFailed, read...),
		} {
			if strings.Contains(out, "合成資料") {
				t.Errorf("%v 取得記憶：%s", claim, out)
			}
		}
	}
	// 放寬設定後，記錄過的對話維持原等級，沒有記錄的對話不受影響。
	u.run(munin, exitOK, "memory-access", "--ephemeral", "read-only", "--confirm")
	chat("isolated-3").run(munin, exitFailed, "memory-read")
	chat("fresh").run(munin, exitOK, "memory-read")

	// 首次存取改填帳號與環境，紀錄仍包含偵測到的帳號與環境限制，之後放寬也不恢復。
	forged := []string{"memory-read", "--ai", "codex", "--account", "codex/home", "--environment", "none", "--conversation", "another"}
	for i, target := range []string{"account:claude/default", "environment:" + environment.Current()} {
		id := "limited-" + strconv.Itoa(i)
		u.run(munin, exitOK, "memory-access", "--limit", target+"=isolated")
		chat(id, marked).run(munin, exitFailed, forged...)
		u.run(munin, exitOK, "memory-access", "--limit", target+"=read-write", "--confirm")
		chat(id).run(munin, exitFailed, "memory-read")
		chat(id).run(munin, exitFailed, forged...)
	}

	// 被啟動的 AI 若限制更嚴，只影響它自己，不寫到啟動它的對話。
	u.run(munin, exitOK, "memory-access", "--limit", "account:codex/work=isolated")
	nested := []string{"memory-access", "--ai", "codex", "--account", "codex/work", "--conversation", "nested"}
	wantContains(t, chat("outer", marked).run(munin, exitOK, nested...), "目前授權：isolated")
	wantContains(t, chat("outer").run(munin, exitOK, "memory-access"), "目前授權：read-only")

	// 平台沒有提供對話識別時才由參數補充。
	u.run(munin, exitOK, "memory-access", "--ephemeral", "isolated")
	unknown := []string{"memory-access", "--conversation", "supplied"}
	wantContains(t, chat("", marked).run(munin, exitOK, unknown...), "目前授權：isolated")
	wantContains(t, chat("").run(munin, exitOK, unknown...), "目前授權：isolated")
}

// 初始化、設定中心與實際授權使用同一個判斷，否則不會引導使用者接入。
func TestClaudeConnectionStatusMatchesAccess(t *testing.T) {
	u, munin := connected(t)
	write(t, u.path("copied/CLAUDE.md"), u.read(".claude/CLAUDE.md"))
	copied := u.inClaude("copied")
	for _, command := range []string{"memory-init", "settings"} {
		out := copied.run(munin, exitOK, command)
		line := out[strings.Index(out, "已接入 AI："):]
		line = line[:strings.Index(line, "\n")]
		if !strings.Contains(line, u.path(".claude")) || strings.Contains(line, u.path("copied")) {
			t.Errorf("%s 的接入狀態不符：%s", command, line)
		}
		wantContains(t, out, u.path("copied")+"）：")
	}
	// 換機時只帶回舊的 CLAUDE.md。
	other := newClaudeUser(t)
	write(t, other.path(".claude/CLAUDE.md"), u.read(".claude/CLAUDE.md"))
	wantContains(t, other.run(munin, exitOK, "memory-init"), "已接入 AI：無")
}

// 多個設定目錄可能以連結共用同一個 skills，後安裝的不能讓其他帳號讀到別人的設定目錄。
func TestClaudeEntriesFitEveryAccount(t *testing.T) {
	u, munin := connected(t)
	u.mkdir("work-profile")
	u.inClaude("work-profile").run(munin, exitOK, "claude-install", "--connect", "work")
	for _, name := range claudeEntries {
		if file := "/skills/" + name + "/SKILL.md"; u.read(".claude"+file) != u.read("work-profile"+file) {
			t.Errorf("%s 的內容因設定目錄而不同", name)
		}
	}
}

// PowerShell 的許可規則不比對以 & 開頭的命令，因此 Windows 的指引與入口要求直接以路徑開頭。
func TestClaudeCommandsMatchPowerShellRules(t *testing.T) {
	u, _ := connected(t)
	for _, file := range []string{".claude/CLAUDE.md", ".claude/skills/munin-settings/SKILL.md"} {
		text := u.read(file)
		plain := strings.Contains(text, "`"+filepath.ToSlash(u.installed())+"`") // 特殊路徑須加引號
		if got, want := strings.Contains(text, "不加 `&`"), runtime.GOOS == "windows" && plain; got != want {
			t.Errorf("%s 的 PowerShell 說明為 %v，預期 %v", file, got, want)
		}
	}
}

func TestClaudeAccountNamesAreNotShared(t *testing.T) {
	u, munin := connected(t)
	u.mkdir("work-profile")
	work := u.inClaude("work-profile")
	before := snapshot(t, u.path("work-profile"))
	wantContains(t, work.run(munin, exitNeedsConfirm, "claude-install", "--connect", "default"), "claude/default", u.path(".claude"))
	wantSame(t, before, snapshot(t, u.path("work-profile")))
	// 原設定目錄已移走時，名稱可由新位置接手。
	if err := os.Rename(u.path(".claude"), u.path("moved")); err != nil {
		t.Fatal(err)
	}
	moved := u.inClaude("moved")
	wantContains(t, moved.run(munin, exitFailed, "memory-read"), "尚未接入")
	moved.run(munin, exitOK, "claude-install", "--connect", "default")
	moved.run(munin, exitOK, "memory-read")
}

func TestClaudeInstallChecksAccountRecordsFirst(t *testing.T) {
	for value, code := range map[string]int{"null": exitOK, `"text"`: exitFailed} {
		u := newClaudeUser(t)
		munin := u.download("v1.0.0")
		u.run(munin, exitOK, "memory-init")
		write(t, u.path(".munin/config.json"), strings.Replace(u.read(".munin/config.json"), "{", `{"connected_accounts":`+value+",", 1))
		u.run(munin, code, "claude-install", "--connect", "default")
		if got := names(snapshot(t, u.path(".claude"))); code != exitOK && len(got) != 0 {
			t.Errorf("紀錄無效時不應寫入：%v", got)
		}
	}
}

func TestClaudeInstallKeepsForeignHooks(t *testing.T) {
	u := newClaudeUser(t)
	munin := u.download("v1.0.0")
	u.run(munin, exitOK, "memory-init")
	write(t, u.path(".claude/settings.json"), `{"hooks":{"SessionStart":[{"hooks":[
		{"type":"command","command":"/opt/custom","args":["claude-session-start"]},
		{"type":"command","command":"/old/place/munin","args":["claude-session-start"]}]}]}}`)
	u.run(munin, exitOK, "claude-install", "--connect", "default")
	settings := u.read(".claude/settings.json")
	if wantContains(t, settings, "/opt/custom", filepath.ToSlash(u.installed())); strings.Contains(settings, "/old/place") {
		t.Errorf("舊位置的 Munin Hook 應被取代：%s", settings)
	}
}

func TestClaudeReinstallRepairsMissingFiles(t *testing.T) {
	u := newClaudeUser(t)
	munin := u.download("v1.0.0")
	u.run(munin, exitOK, "claude-install")
	flow := u.path(".munin/app/skills/munin-settings/SKILL.md")
	if err := os.Remove(flow); err != nil {
		t.Fatal(err)
	}
	wantContains(t, u.run(u.installed(), exitFailed, "claude-install"), "重新安裝")
	u.run(munin, exitOK, "claude-install")
	if _, err := os.Stat(flow); err != nil {
		t.Error(err)
	}
}

func TestClaudeSessionStartProvidesBackgroundAndNotices(t *testing.T) {
	u, munin := connected(t)
	u.remember(syntheticRule)
	write(t, u.path(".munin/update/state.json"), `{"current":"v1.0.0","latest":"v9.0.0","result":"available"}`)
	// 無人值守的執行沒有使用者可告知，不能把通知標成已告知。
	unattended := u.inClaude("")
	unattended.env = append(unattended.env, "CLAUDE_CODE_SESSION_ATTENDED=0")
	if out := unattended.run(munin, exitOK, "claude-session-start"); strings.Contains(out, "v9.0.0") || !strings.Contains(out, "不得刪除合成資料") {
		t.Errorf("無人值守時應只提供背景：%s", out)
	}
	chat := u.inClaude("")
	wantContains(t, chat.run(munin, exitOK, "claude-session-start"), "Munin 啟動訊息", "不得刪除合成資料", "v9.0.0")
	if out := chat.run(munin, exitOK, "claude-session-start"); strings.Contains(out, "v9.0.0") {
		t.Errorf("同一事項重複告知：%s", out)
	}

	// 平台會截斷過長的 Hook 輸出，紅燈不能因此遺漏。
	u.remember(strings.Replace(syntheticRule, "不得刪除合成資料。", strings.Repeat("長內容", 5000), 1))
	out := chat.run(munin, exitOK, "claude-session-start")
	if wantContains(t, out, "munin memory-read"); strings.Contains(out, "長內容") {
		t.Error("過長的內容應改由命令完整讀取")
	}
	u.remember(syntheticRule)

	// 隨拋聊天由環境標識，沿用同一套授權，之後即使遺失標識仍依對話識別維持隔離。
	u.run(munin, exitOK, "memory-access", "--ephemeral", "isolated")
	chat.env = append(chat.env, memory.EphemeralEnv+"=1")
	if out := chat.run(munin, exitOK, "claude-session-start"); strings.Contains(out, "合成資料") {
		t.Errorf("隔離的隨拋聊天取得記憶：%s", out)
	}
	if out := u.inClaude("").run(munin, exitFailed, "memory-read"); strings.Contains(out, "合成資料") {
		t.Errorf("同一隨拋對話取得記憶：%s", out)
	}
}

func TestClaudeUpdateCheckStaysSilent(t *testing.T) {
	u, munin := connected(t)
	// 連不上的來源，失敗只留在狀態中。
	config := strings.Replace(u.read(".munin/config.json"), "{", `{"update":{"source":"http://127.0.0.1:1"},`, 1)
	write(t, u.path(".munin/config.json"), config)
	if out := u.inClaude("").run(munin, exitOK, "claude-session-start", "--check-update"); out != "" {
		t.Errorf("背景檢查不應輸出：%s", out)
	}
	wantContains(t, u.read(".munin/update/state.json"), "check_failed")
}

// 舊下載檔保留新版程式，入口與指引也須維持新版，不混用兩個版本。
func TestClaudeReinstallNeverDowngrades(t *testing.T) {
	u, old := connected(t)
	files := []string{".claude/CLAUDE.md", ".claude/skills/munin-settings/SKILL.md"}
	for _, name := range files {
		if strings.Contains(u.read(name), newerMark) {
			t.Fatalf("%s 不應已是新版", name)
		}
	}
	u.run(u.download("v1.1.0"), exitOK, "claude-install")
	wantContains(t, u.run(u.installed(), exitOK, "version"), "v1.1.0")
	for _, name := range files {
		wantContains(t, u.read(name), newerMark)
	}
	before := snapshot(t, u.path(".claude"))
	wantContains(t, u.run(old, exitOK, "claude-install"), "claude/default")
	wantContains(t, u.run(u.installed(), exitOK, "version"), "v1.1.0")
	wantSame(t, before, snapshot(t, u.path(".claude")))
	// 其他帳號由舊下載檔接入時同樣取得新版，結束碼照常傳回。
	u.mkdir("work-profile")
	work := u.inClaude("work-profile")
	work.run(old, exitNeedsConfirm, "claude-install", "--connect", "default")
	work.run(old, exitOK, "claude-install", "--connect", "work")
	wantContains(t, u.read("work-profile/CLAUDE.md"), newerMark)
}

// section 回傳指示檔中的 Munin 區段，含兩個標記。
func section(t *testing.T, text string) string {
	t.Helper()
	const end = "<!-- munin:end -->"
	from, to := strings.Index(text, memory.GuidanceMarker), strings.Index(text, end)
	if from < 0 || to < from || strings.Count(text, memory.GuidanceMarker) != 1 || strings.Count(text, end) != 1 {
		t.Fatalf("應只有一個完整的 Munin 區段：%s", text)
	}
	return text[from : to+len(end)]
}

// loaded 組合 Claude Code 會載入的內容：以一行 @路徑 引用的檔案依序展開。
func (u *claudeUser) loaded(file string) string {
	u.t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		u.t.Fatal(err)
	}
	text := string(data)
	for line := range strings.Lines(string(data)) {
		target, found := strings.CutPrefix(strings.TrimPrefix(strings.TrimSpace(line), "- "), "@")
		if !found {
			continue
		}
		if rest, home := strings.CutPrefix(target, "~/"); home {
			target = u.path(rest)
		} else if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(file), target)
		}
		text += "\n" + u.loaded(target)
	}
	return text
}

func TestClaudeConnectThroughReferenceKeepsOneGuidance(t *testing.T) {
	for name, reference := range map[string]string{
		"家目錄": "@~/.claude/CLAUDE.md", "相對路徑": "@../.claude/CLAUDE.md", "絕對路徑": "", "清單": "- @~/.claude/CLAUDE.md", "經由另一個檔案": "@shared.md", "平台載入的最後一層": "@hop1.md",
	} {
		t.Run(name, func(t *testing.T) {
			u, munin := connected(t)
			u.remember(syntheticRule)
			if reference == "" {
				reference = "@" + filepath.ToSlash(u.path(".claude/CLAUDE.md"))
			}
			original := "# 工作帳號\r\n\r\n" + reference + "\r\n\r\n- 保留這一行\r\n"
			write(t, u.path("work-profile/CLAUDE.md"), original)
			write(t, u.path("work-profile/shared.md"), "@../.claude/CLAUDE.md\n")
			write(t, u.path("work-profile/hop1.md"), "@hop2.md\n")
			write(t, u.path("work-profile/hop2.md"), "@hop3.md\n")
			write(t, u.path("work-profile/hop3.md"), "@../.claude/CLAUDE.md\n")
			work := u.inClaude("work-profile")
			work.run(munin, exitOK, "claude-install", "--connect", "work")

			full := section(t, u.read(".claude/CLAUDE.md"))
			got := u.read("work-profile/CLAUDE.md")
			if short := section(t, got); !strings.HasPrefix(got, original) || len(short) > 500 || strings.Contains(short, "memory-read") {
				t.Errorf("應保留原有內容並只加上簡短標記：%q", got)
			}
			if n := strings.Count(u.loaded(u.path("work-profile/CLAUDE.md")), full); n != 1 {
				t.Errorf("完整指引載入 %d 次", n)
			}

			// 仍是獨立接入的帳號，授權依自己的名稱判定。
			var config struct {
				Accounts map[string]string `json:"connected_accounts"`
			}
			if err := json.Unmarshal([]byte(u.read(".munin/config.json")), &config); err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(slices.Collect(maps.Values(config.Accounts)), "claude/work") {
				t.Errorf("沒有接入紀錄：%v", config.Accounts)
			}
			wantContains(t, u.read("work-profile/settings.json"), "SessionStart", "claude-session-start")
			wantContains(t, work.run(munin, exitOK, "claude-session-start"), "不得刪除合成資料")
			wantContains(t, work.run(munin, exitOK, "memory-read"), "不得刪除合成資料")
			u.run(munin, exitOK, "memory-access", "--limit", "account:claude/work=isolated")
			work.run(munin, exitFailed, "memory-read")
			u.inClaude("").run(munin, exitOK, "memory-read")
			u.run(munin, exitOK, "memory-access", "--limit", "account:claude/work=read-write", "--confirm")

			before := snapshot(t, u.home)
			work.run(munin, exitOK, "claude-install")
			wantSame(t, before, snapshot(t, u.home))

			write(t, u.path("work-profile/CLAUDE.md"), original)
			wantContains(t, work.run(munin, exitFailed, "memory-read"), "尚未接入")
		})
	}
}

// 引用沒有帶來完整指引時照常寫入，否則對話一份指引都沒有。
func TestClaudeConnectWritesGuidanceUnlessReferenceLoadsIt(t *testing.T) {
	const target = "@~/.claude/CLAUDE.md"
	for name, instructions := range map[string]string{
		"沒有引用":        "- 自己的指令\n",
		"檔案不存在":       "@~/.claude/missing.md\n",
		"檔案沒有區段":      "@plain.md\n",
		"檔案只有簡短標記":    "@short.md\n",
		"引用自己":        "@CLAUDE.md\n",
		"互相引用":        "@loop.md\n",
		"引用資料夾":       "@~/.claude\n",
		"行內程式碼":       "寫成 `" + target + "` 或 `` " + target + " ``\n",
		"程式碼區塊":       "```text\n" + target + "\n```\n",
		"較長的程式碼區塊":    "~~~~\n~~~\n```\n" + target + "\n~~~~\n",
		"區塊內的起始符號":    "```\n```go\n" + target + "\n```\n",
		"清單內的區塊":      "- ```\n  " + target + "\n  ```\n",
		"像區塊的行內程式碼":   "```a```\n\n```\n" + target + "\n```\n",
		"縮排的程式碼":      "範例：\n\n    " + target + "\n",
		"清單內縮排的結尾":    "1.  ```\n    x\n    ```\n\n```\n" + target + "\n```\n",
		"清單項結束時區塊也結束": "- ```\n  x\n\n```\n" + target + "\n```\n",
		"巢狀清單內的區塊":    "- a\n  - ```\n    " + target + "\n    ```\n",
		"區塊內縮排的符號":    "```\n    ```\n" + target + "\n```\n",
		"跨行的行內程式碼":    "見 `foo\n" + target + "\nbar` 後面\n",
		"續行內的行內程式碼":   "見 `a\n      b` c `\n" + target + " `\n",
		"雙反引號內的反引號":   "範例：``use ` " + target + " ` here``\n",
		"跳脫的反引號":      "\\` ` " + target + " `\n",
		"另一個清單項的反引號":  "- a ` b\n- `c\n  " + target + " `\n",
		"行內註解":        "見 <!-- ` --> ` " + target + " `，<!-- " + target + " -->\n",
		"引言":          "> `a\n" + target + " b`\n",
		"HTML 區塊":     "<pre>\n" + target + "\n</pre>\n",
		"跨行程式碼中的 #":   "範例 `open\n#foo\n" + target + "\nclose`\n",
		"跨行程式碼中的編號":   "範例 `open\n2. foo\n" + target + "\nclose`\n",
		"跨行程式碼中的標籤":   "範例 `open\n<foo\n" + target + "\nclose`\n",
		"跨行程式碼中的縮排符號": "範例 `open\n      ```\n  x\n      ```\n" + target + "\nclose`\n",
		"表格內的行內程式碼":   "| a | b | c |\n|---|---|---|\n| ` | x | ` " + target + " ` |\n",
		"標籤屬性內的反引號":   "見 <b a=\"`\">` " + target + " `\n",
		"清單項提早結束的區塊":  "- ```\n  x\n說明\n\n```\n" + target + "\n```\n",
		"HTML 區塊內的符號": "<div>\n```\n\n```\n" + target + "\n```\n",
		"pre 內的空白行":   "<pre>\n\n" + target + "\n</pre>\n",
		"區段沒有結束標記":    "@truncated.md\n",
		"區段標記順序相反":    "@reversed.md\n",
		"Codex 的指示檔":  "@~/.codex/AGENTS.md\n",
		"註解":          "<!--\n" + target + "\n-->\n",
		"電子郵件":        "someone" + target + "\n",
		"超過平台的引用層數":   "@hop1.md\n",
		"只在自己的區段內引用":  "<!-- munin:begin -->\n" + target + "\n<!-- munin:end -->\n",
	} {
		t.Run(name, func(t *testing.T) {
			u, munin := connected(t)
			write(t, u.path("work-profile/CLAUDE.md"), instructions)
			write(t, u.path("work-profile/plain.md"), "沒有區段\n")
			write(t, u.path("work-profile/short.md"), "<!-- munin:begin -->\n<!-- 已接入 -->\n<!-- munin:end -->\n")
			write(t, u.path("work-profile/loop.md"), "@CLAUDE.md\n")
			claude := section(t, u.read(".claude/CLAUDE.md"))
			write(t, u.path("work-profile/truncated.md"), strings.TrimSuffix(claude, "<!-- munin:end -->"))
			write(t, u.path("work-profile/reversed.md"), "<!-- munin:end -->\n"+strings.TrimSuffix(claude, "<!-- munin:end -->"))
			u.mkdir(".codex")
			u.run(munin, exitOK, "codex-install", "--connect", "default")
			for i := 1; i <= 3; i++ {
				write(t, u.path("work-profile/hop"+strconv.Itoa(i)+".md"), "@hop"+strconv.Itoa(i+1)+".md\n")
			}
			write(t, u.path("work-profile/hop4.md"), target+"\n") // 指引在第五層，平台最多載入四層
			u.inClaude("work-profile").run(munin, exitOK, "claude-install", "--connect", "work")
			if got, full := section(t, u.read("work-profile/CLAUDE.md")), section(t, u.read(".claude/CLAUDE.md")); got != full {
				t.Errorf("應寫入完整指引：%s", got)
			}
		})
	}
}

// Claude Code 會載入的引用都要認得，否則對話有兩份指引。
func TestClaudeConnectRecognizesReferences(t *testing.T) {
	const target = "@~/.claude/CLAUDE.md"
	for name, instructions := range map[string]string{
		"句中":         "共用規則見 " + target + " 與下列項目\n",
		"全形空白":       "共用規則見\u3000" + target + "\u3000與下列項目\n",
		"開頭有 BOM":    "\ufeff" + target + "\n",
		"巢狀清單":       "- a\n  - b\n    - " + target + "\n",
		"程式碼區塊之後":    "- ```\n  x\n  ```\n\n````md\n```\n````\n" + target + "\n",
		"行內程式碼之後":    "執行 `a` 與 ``b ` c``，見 " + target + "\n",
		"落單的反引號之後":   "一個 ` 符號\n\n" + target + "\n",
		"註解之後":       "<!--\n說明\n-->\n" + target + "\n",
		"先經過較長的路徑":   "@long1.md\n@shared.md\n",
		"先經過較短的路徑":   "@shared.md\n@long1.md\n",
		"標題之後":       "# 設定\n" + target + "\n",
		"編號清單":       "1. a\n2. " + target + "\n",
		"前後都有行內程式碼":  "用 `a` 或 `b`，見 " + target + " 與 `c`\n",
		"HTML 區塊之後":  "<rules>\n- `a`\n</rules>\n\n" + target + "\n",
		"表格之後":       "| a | `b` |\n|---|---|\n| `c` | d |\n\n" + target + "\n",
		"同時引用 Codex": "@~/.codex/AGENTS.md\n" + target + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			u, munin := connected(t)
			u.mkdir(".codex")
			u.run(munin, exitOK, "codex-install", "--connect", "default")
			for file, next := range map[string]string{"long1": "@long2.md", "long2": "@long3.md", "long3": "@shared.md", "shared": target} {
				write(t, u.path("work-profile/"+file+".md"), next+"\n")
			}
			write(t, u.path("work-profile/CLAUDE.md"), instructions)
			u.inClaude("work-profile").run(munin, exitOK, "claude-install", "--connect", "work")
			got := u.read("work-profile/CLAUDE.md")
			if !strings.HasPrefix(got, instructions) || strings.Contains(section(t, got), "memory-read") {
				t.Errorf("應只加上簡短標記：%q", got)
			}
		})
	}
}

// 取得 Codex 版指引會讓對話以 Codex 的身分執行命令，因此不能取代 Claude Code 版。
func TestClaudeReferenceToCodexKeepsOwnAuthorization(t *testing.T) {
	u, munin := connected(t)
	u.remember(syntheticRule)
	u.mkdir(".codex")
	u.run(munin, exitOK, "codex-install", "--connect", "default")
	codexFile := u.read(".codex/AGENTS.md")
	write(t, u.path("work-profile/CLAUDE.md"), "@~/.codex/AGENTS.md\n")
	work := u.inClaude("work-profile")
	work.run(munin, exitOK, "claude-install", "--connect", "work")
	if got := section(t, u.read("work-profile/CLAUDE.md")); got != section(t, u.read(".claude/CLAUDE.md")) {
		t.Errorf("應寫入 Claude Code 版的完整指引：%s", got)
	}
	if u.read(".codex/AGENTS.md") != codexFile {
		t.Error("Codex 的指示檔改變")
	}
	u.run(munin, exitOK, "memory-access", "--limit", "ai:codex=isolated")
	wantContains(t, work.run(munin, exitOK, "memory-read"), "不得刪除合成資料")
}

// 引用關係改變後重新安裝，指引仍恰好一份。
func TestClaudeReinstallFollowsReferenceChanges(t *testing.T) {
	u, munin := connected(t)
	full := section(t, u.read(".claude/CLAUDE.md"))
	u.mkdir("work-profile")
	work := u.inClaude("work-profile")
	once := func(when string) {
		t.Helper()
		if n := strings.Count(u.loaded(u.path("work-profile/CLAUDE.md")), full); n != 1 {
			t.Errorf("%s：完整指引載入 %d 次", when, n)
		}
	}
	work.run(munin, exitOK, "claude-install", "--connect", "work")
	once("沒有引用")
	write(t, u.path("work-profile/CLAUDE.md"), "@~/.claude/CLAUDE.md\n\n"+u.read("work-profile/CLAUDE.md"))
	work.run(munin, exitOK, "claude-install")
	once("加上引用")
	write(t, u.path(".claude/CLAUDE.md"), "移除 Munin 後的內容\n")
	work.run(munin, exitOK, "claude-install")
	once("被引用的目錄移除 Munin")
	// 反過來引用只有一份完整指引的目錄，兩邊都不重複。
	write(t, u.path(".claude/CLAUDE.md"), "@../work-profile/CLAUDE.md\n")
	write(t, u.path("work-profile/CLAUDE.md"), strings.Replace(u.read("work-profile/CLAUDE.md"), "@~/.claude/CLAUDE.md\n", "", 1))
	u.inClaude("").run(munin, exitOK, "claude-install", "--connect", "default")
	if n := strings.Count(u.loaded(u.path(".claude/CLAUDE.md")), full); n != 1 {
		t.Errorf("反向引用：完整指引載入 %d 次", n)
	}
}
