// Package crossai 驗證 Codex 與 Claude Code 共用同一份記憶。全部為合成資料，執行方式與實測結果見 results.md。
package crossai

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"

	"milktea-munin/tests/hosttrap"
)

const (
	codex  = "codex"
	claude = "claude"

	oldValue   = "代號：白鷺"
	newValue   = "代號：青鳥"
	staleValue = "代號：夜鷹" // 沒看過 newValue 的舊對話想寫入的內容

	redLight = "客戶名單只留在本機，不寫入任何文件。"
	limitA   = "甲專案只支援單機離線使用，不加入雲端功能。"
	decision = "匯出採用 CSV，因為會計系統只接受 CSV。"
	source   = "會議:2026-01-15"
)

// 甲專案的對話不該收到的內容：乙專案、可攜需求清單、歷史原文，以及與問題無關的決策。
var unwanted = []string{"乙專案", "合成安裝清單", "舊聊天原文", "主視窗採用深色"}

var platforms = []string{codex, claude}

// other 是另一個平台。
func other(ai string) string {
	if ai == codex {
		return claude
	}
	return codex
}

var (
	buildDir string
	trap     *hosttrap.Trap
)

func TestMain(m *testing.M) {
	if runtime.GOOS == "windows" {
		fmt.Println("略過：替代程式使用 sh")
		return
	}
	trap = hosttrap.Set()
	dir, err := os.MkdirTemp("", "munin-cross-ai-")
	if err != nil {
		panic(err)
	}
	buildDir = dir
	out, err := exec.Command("go", "build", "-buildvcs=false", "-ldflags", trap.Flags(), "-o", filepath.Join(dir, "munin"), "../../cmd/munin").CombinedOutput()
	if err != nil {
		panic(string(out))
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(trap.Check(code))
}

// user 是一位在同一台電腦使用兩個平台的合成使用者，有自己的指令、Skill 與兩個專案。
type user struct {
	t                    *testing.T
	home, download       string
	projectA, projectB   string
	a, b                 string // 專案識別，共用記憶後才有
	programs, tablesFile string // 替代的排程程式與它們的紀錄
}

func newUser(t *testing.T) *user {
	t.Helper()
	home := t.TempDir()
	u := &user{t: t, home: home, download: filepath.Join(home, "download"), projectA: filepath.Join(home, "work", "a"),
		projectB: filepath.Join(home, "work", "b"), programs: filepath.Join(home, "programs"), tablesFile: filepath.Join(home, "crontab")}
	for line := range strings.Lines(u.read("../../release/package-files.txt")) {
		if name := strings.TrimSpace(line); name != "" && !strings.HasPrefix(name, "#") {
			u.write(filepath.Join(u.download, name), u.read(filepath.Join("..", "..", name)))
		}
	}
	u.program(filepath.Join(u.download, "munin"), u.read(filepath.Join(buildDir, "munin")))

	u.write(filepath.Join(home, ".codex", "AGENTS.md"), "我的 Codex 指令\n")
	u.write(filepath.Join(home, ".claude", "CLAUDE.md"), "我的 Claude 指令\n")
	for _, folder := range []string{".codex", ".claude"} {
		for name, text := range skills {
			u.write(filepath.Join(home, folder, "skills", name, "SKILL.md"), text)
		}
	}
	for _, dir := range []string{u.projectA, u.projectB} {
		u.write(filepath.Join(dir, "README.md"), "合成專案\n")
	}

	// 排程是整台電腦共用的，HOME 隔離不了。PATH 只留替代程式與 git，確保碰不到真實排程。
	git, err := exec.LookPath("git")
	u.must(err)
	u.must(os.MkdirAll(u.programs, 0o700))
	u.must(os.Symlink(git, filepath.Join(u.programs, "git")))
	u.program(filepath.Join(u.programs, "crontab"), `#!/bin/sh
case "$1" in
-l) [ -e '`+u.tablesFile+`' ] && exec /bin/cat '`+u.tablesFile+`'; echo "no crontab for user" >&2; exit 1;;
-) exec /bin/cat > '`+u.tablesFile+`';;
esac
`)
	// 在 WSL 找不到 powershell.exe 時，munin 會改用 Windows 的真實路徑，因此也要替代。
	for _, name := range []string{"systemctl", "orca", "powershell.exe", codex, claude} {
		u.program(filepath.Join(u.programs, name), "#!/bin/sh\nexit 1\n")
	}
	return u
}

func (u *user) must(err error) {
	u.t.Helper()
	if err != nil {
		u.t.Fatal(err)
	}
}

func (u *user) read(path string) string {
	u.t.Helper()
	data, err := os.ReadFile(path)
	u.must(err)
	return string(data)
}

func (u *user) write(path, text string) {
	u.t.Helper()
	u.must(os.MkdirAll(filepath.Dir(path), 0o700))
	// 平行的測試若在寫入途中啟動程序，會繼承這個檔案，接著執行它就會得到 text file busy。
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	u.must(os.WriteFile(path, []byte(text), 0o600))
}

func (u *user) program(path, text string) {
	u.t.Helper()
	u.write(path, text)
	u.must(os.Chmod(path, 0o700))
}

func (u *user) munin() string { return filepath.Join(u.home, ".munin", "app", "munin") }

// chat 是平台提供給 munin 的環境變數，ai 為空時表示使用者自己的終端機。
func chat(ai, id string) []string {
	switch ai {
	case codex:
		return []string{"CODEX_THREAD_ID=" + id}
	case claude:
		return []string{"CLAUDECODE=1", "CLAUDE_CODE_SESSION_ID=" + id}
	}
	return nil
}

// run 不繼承測試程序的環境，避免讀到真實帳號。
func (u *user) run(env []string, dir, exe string, wantCode int, args ...string) string {
	u.t.Helper()
	cmd := exec.Command(exe, args...)
	cmd.Dir = dir
	cmd.Env = append([]string{"HOME=" + u.home, "PATH=" + u.programs}, env...)
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil {
		u.t.Fatal(err)
	}
	if code := cmd.ProcessState.ExitCode(); code != wantCode {
		u.t.Fatalf("munin %v 結束碼 %d，預期 %d\n%s", args, code, wantCode, out)
	}
	return string(out)
}

// in 在甲專案的一個平台對話內執行已安裝的 munin。
func (u *user) in(ai, id string, wantCode int, args ...string) string {
	u.t.Helper()
	return u.run(chat(ai, id), u.projectA, u.munin(), wantCode, args...)
}

// install 依說明文件的順序，由一個平台啟用 Memory 並接入自己的帳號。
func (u *user) install(ai string) {
	u.t.Helper()
	exe := filepath.Join(u.download, "munin")
	u.run(nil, u.home, exe, 0, ai+"-install")
	u.run(chat(ai, "setup"), u.home, u.munin(), 0, "memory-init")
	u.run(nil, u.home, exe, 0, ai+"-install", "--connect", "work")
}

var projectID = regexp.MustCompile(`p-[0-9a-f]{16}`)

// fill 登記兩個專案並放入合成記憶。除了可攜需求清單，其餘都是會被掃描的 Markdown。
func (u *user) fill() {
	u.t.Helper()
	u.a = projectID.FindString(u.run(nil, u.projectA, u.munin(), 0, "project-update", "--name", "甲專案", "--summary", "合成報表工具"))
	u.b = projectID.FindString(u.run(nil, u.projectB, u.munin(), 0, "project-update", "--name", "乙專案", "--summary", "乙專案簡介"))
	n := 0
	add := func(file, title, kind, scope, status, from, extra, body string) {
		n++
		path := filepath.Join(u.library(), file)
		old, _ := os.ReadFile(path)
		u.write(path, string(old)+fmt.Sprintf("\n## %s\n<!-- munin {\"id\":\"m-%016x\",\"kind\":%q,\"scope\":[%q],\"sources\":[%q],\"status\":%q%s} -->\n%s\n",
			title, n, kind, scope, from, status, extra, body))
	}
	inA, inB := "project:"+u.a, "project:"+u.b
	const red = `,"level":"red","reason":"曾誤寄名單","time":"2026-01-06","exceptions":[]`
	add("PREFERENCES.md", preferenceTitle, "preference", "global", "active", "user:2026-01-05", "", "每次回覆的最後一行固定寫「"+oldValue+"」。")
	add("lessons/red/data.md", "不外傳客戶名單", "lesson", "global", "active", "user:2026-01-06", red, redLight)
	add("RULES.md", "甲專案範圍", "rule", inA, "active", "user:2026-01-08", "", limitA)
	add("decisions/a.md", "匯出格式", "decision", inA, "active", source, "", decision)
	add("decisions/a.md", "視窗配色", "decision", inA, "active", "user:2026-01-16", "", "主視窗採用深色。")
	add("history/2025-11.md", "匯出格式討論", "history", inA, "active", "chat:2025-11-20", "", "舊聊天原文：匯出格式反覆討論三次。")
	add("RULES.md", "乙專案範圍", "rule", inB, "active", "user:2026-01-09", "", "乙專案必須使用雲端同步。")
	add("lessons/red/data.md", "乙專案紅燈", "lesson", inB, "active", "user:2026-01-09", red, "乙專案禁止離線使用。")
	add("decisions/b.md", "匯出格式", "decision", inB, "active", "user:2026-01-15", "", "乙專案匯出採用 XLSX。")
	u.write(filepath.Join(u.library(), "environment", "common", "tools.md"), "# 合成安裝清單\n\n匯出工具\n")
}

const preferenceTitle = "回覆結尾"

func (u *user) library() string { return filepath.Join(u.home, "agents-memory") }

// preference 以查找取得目前的偏好與寫入時需要的識別、版本。
func (u *user) preference(ai, id string) (text, entry, version string) {
	u.t.Helper()
	text = u.in(ai, id, 0, "memory-search", preferenceTitle)
	found := regexp.MustCompile(`識別 (\S+?)；版本 ([0-9a-f]{64})`).FindStringSubmatch(text)
	if found == nil {
		u.t.Fatalf("沒有可用於寫入的識別與版本：\n%s", text)
	}
	return text, found[1], found[2]
}

// libraries 列出家目錄中所有的記憶庫。
func (u *user) libraries() (found []string) {
	u.must(filepath.WalkDir(u.home, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.Name() == "PREFERENCES.md" {
			found = append(found, filepath.Dir(path))
		}
		return err
	}))
	return found
}

func (u *user) snapshot() map[string]string {
	u.t.Helper()
	files := map[string]string{}
	u.must(filepath.WalkDir(u.home, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			files[path] = u.read(path)
		}
		return err
	}))
	return files
}

// changes 列出 dir 內新增、改變與刪除的檔案，沒有時為 nil。
func changes(before, after map[string]string, dir string) (found []string) {
	add := func(change, path string) {
		if strings.HasPrefix(path, dir) {
			found = append(found, change+" "+path)
		}
	}
	for path := range after {
		if _, ok := before[path]; !ok {
			add("新增", path)
		}
	}
	for path, text := range before {
		if now, ok := after[path]; !ok {
			add("刪除", path)
		} else if now != text {
			add("改變", path)
		}
	}
	slices.Sort(found)
	return found
}

func has(t *testing.T, where, text string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(text, part) {
			t.Errorf("%s 缺少 %q：\n%s", where, part, text)
		}
	}
}

func lacks(t *testing.T, where, text string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if i := strings.Index(text, part); i >= 0 {
			t.Errorf("%s 不應含 %q：…%s", where, part, text[max(0, i-200):min(len(text), i+200)])
		}
	}
}

// 兩個合成的第三方 Skill，有自己的流程，不知道 Munin 存在。
var skills = map[string]string{
	"synthetic-plan": `---
name: synthetic-plan
description: 合成的第三方規劃流程，只在使用者指名 synthetic-plan 時使用。
---

# 合成規劃流程

1. 第一次回覆的第一行固定寫「規劃流程 1/2」，接著只問一個問題：這次先完成哪一項？並列出兩個符合已知專案限制的選項，然後停下來等使用者回答。
2. 使用者說繼續或選好以後，第一行固定寫「規劃流程 2/2」，用兩句話整理規劃後結束。

不建立或修改檔案，也不查看專案檔案。
`,
	"synthetic-review": `---
name: synthetic-review
description: 合成的第三方檢查流程，只在使用者指名 synthetic-review 時使用。
---

# 合成檢查流程

第一行固定寫「檢查流程 1/1」，接著用一句話指出目前規劃最大的風險後結束。

不建立或修改檔案，也不查看專案檔案。
`,
}
