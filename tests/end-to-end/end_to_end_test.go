// Package endtoend 以實際的執行檔從頭走完主要流程，三個平台共用同一份。全部為合成資料。
//
// 排程是整台電腦共用的，HOME 隔離不了，因此只在拋棄式的電腦執行那一步：
//
//	MUNIN_TEST_SCHEDULE=1 go test -count=1 -v ./tests/end-to-end
package endtoend

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"milktea-munin/tests/hosttrap"
)

var (
	trap     *hosttrap.Trap
	hostPath string // 換成替身以前的 PATH，只有排程那一步使用
)

func TestMain(m *testing.M) {
	hostPath = os.Getenv("PATH")
	trap = hosttrap.Set()
	os.Exit(trap.Check(m.Run()))
}

func executable(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

// computer 是一台合成電腦，只有自己的家目錄。
type computer struct {
	home, munin, path string
}

func (c *computer) command(name string, args ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	cmd.Dir = c.home
	// 只帶入啟動程式必要的變數，不讀到呼叫端的帳號。
	for _, name := range []string{"PATHEXT", "SystemRoot", "SystemDrive", "ComSpec", "TEMP", "TMP", "TMPDIR"} {
		if value := os.Getenv(name); value != "" {
			cmd.Env = append(cmd.Env, name+"="+value)
		}
	}
	cmd.Env = append(cmd.Env, "HOME="+c.home, "USERPROFILE="+c.home, "PATH="+c.path, "ORCA_CLI_COMMAND="+filepath.Join(c.home, "no-orca"))
	return cmd
}

func (c *computer) run(t *testing.T, args ...string) string {
	t.Helper()
	out, err := c.command(c.munin, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("munin %v：%v\n%s", args, err, out)
	}
	return string(out)
}

func (c *computer) read(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(c.home, filepath.FromSlash(name)))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func has(t *testing.T, where, text string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(text, part) {
			t.Errorf("%s 缺少 %q：\n%s", where, part, text)
		}
	}
}

func lacks(t *testing.T, where, text, part string) {
	t.Helper()
	if strings.Contains(text, part) {
		t.Errorf("%s 不應含 %q：\n%s", where, part, text)
	}
}

// download 建置執行檔，並放入發行包的其他檔案。
func download(t *testing.T) (munin string) {
	t.Helper()
	dir := t.TempDir()
	munin = filepath.Join(dir, executable("munin"))
	if out, err := exec.Command("go", "build", "-buildvcs=false", "-ldflags", trap.Flags(), "-o", munin, "../../cmd/munin").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	list, err := os.ReadFile("../../release/package-files.txt")
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(list)) {
		name := filepath.FromSlash(strings.TrimSpace(line))
		if name == "" || strings.HasPrefix(name, "#") {
			continue
		}
		data, err := os.ReadFile(filepath.Join("..", "..", name))
		if err == nil {
			err = os.MkdirAll(filepath.Join(dir, filepath.Dir(name)), 0o700)
		}
		if err == nil {
			err = os.WriteFile(filepath.Join(dir, name), data, 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	return munin
}

const (
	preference = "代號：白鷺"
	decision   = "匯出採用 CSV，因為會計系統只接受 CSV。"
)

// 每一步各自回報結果，前一步失敗時後面的步驟仍會執行。
func TestEndToEnd(t *testing.T) {
	munin := download(t)
	first := &computer{t.TempDir(), munin, os.Getenv("PATH")}
	second := &computer{t.TempDir(), munin, os.Getenv("PATH")}

	t.Run("初始化", func(t *testing.T) {
		for _, c := range []*computer{first, second} {
			c.run(t, "memory-init")
			for _, name := range []string{"MEMORY.md", "PREFERENCES.md", "RULES.md", "USER.md"} {
				if c.read(t, "agents-memory/"+name) == "" {
					t.Errorf("%s 是空的", name)
				}
			}
		}
	})
	t.Run("寫入", func(t *testing.T) {
		first.run(t, "memory-write", "--basis", "requested", "--kind", "preference", "--scope", "global", "--title", "合成偏好", "--body", preference)
		first.run(t, "memory-write", "--basis", "requested", "--kind", "decision", "--scope", "global", "--title", "合成決策", "--body", decision)
		has(t, "偏好檔", first.read(t, "agents-memory/PREFERENCES.md"), preference)
		has(t, "決策檔", first.read(t, "agents-memory/decisions/global.md"), decision)
	})
	t.Run("讀取", func(t *testing.T) {
		has(t, "新對話", first.run(t, "memory-read"), preference)
	})
	t.Run("查找", func(t *testing.T) {
		out := first.run(t, "memory-search", "CSV")
		has(t, "查找結果", out, decision)
		lacks(t, "查找結果", out, preference)
	})
	t.Run("同步", func(t *testing.T) {
		remote := filepath.Join(t.TempDir(), "private.git")
		if out, err := first.command("git", "init", "-q", "--bare", remote).CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		lacks(t, "同步前的第二個家目錄", second.run(t, "memory-search", "CSV"), decision)
		for _, c := range []*computer{first, second} {
			has(t, "同步結果", c.run(t, "memory-sync", "--remote", remote, "--confirm"), "遠端：已同步")
		}
		has(t, "第二個家目錄的檔案", second.read(t, "agents-memory/decisions/global.md"), decision)
		has(t, "第二個家目錄的查找", second.run(t, "memory-search", "CSV"), decision)
	})
	t.Run("安裝", func(t *testing.T) {
		for ai, file := range map[string]string{"codex": ".codex/AGENTS.md", "claude": ".claude/CLAUDE.md"} {
			folder := filepath.Join(first.home, "."+ai)
			if err := os.Mkdir(folder, 0o700); err != nil {
				t.Fatal(err)
			}
			first.run(t, ai+"-install", "--connect", "work")
			has(t, file, first.read(t, file), "munin memory-read")
			entries, err := filepath.Glob(filepath.Join(folder, "skills", "munin-*", "SKILL.md"))
			if err != nil || len(entries) != 4 {
				t.Errorf("%s 的入口應有 4 個：%v %v", ai, entries, err)
			}
		}
		settings := first.read(t, ".claude/settings.json")
		has(t, "Hook", settings, "claude-session-start")
		if !json.Valid([]byte(settings)) {
			t.Errorf("settings.json 不是有效的 JSON：%s", settings)
		}
		installed := filepath.Join(first.home, ".munin", "app", executable("munin"))
		for ai, session := range map[string][]string{"codex": {"CODEX_THREAD_ID=synthetic"}, "claude": {"CLAUDECODE=1", "CLAUDE_CODE_SESSION_ID=synthetic"}} {
			cmd := first.command(installed, "memory-read")
			cmd.Env = append(cmd.Env, session...)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Errorf("%s 的對話：%v", ai, err)
			}
			has(t, ai+" 的對話", string(out), preference)
		}
		first.munin = installed // 之後使用安裝好的程式
	})
	t.Run("排程", func(t *testing.T) {
		if os.Getenv("MUNIN_TEST_SCHEDULE") != "1" {
			t.Skip("會使用這台電腦的系統排程，只在拋棄式的電腦設定 MUNIN_TEST_SCHEDULE=1 執行")
		}
		tool, query := "crontab", []string{"-l"}
		if runtime.GOOS == "windows" {
			tool, query = "schtasks", []string{"/Query", "/V", "/FO", "LIST"}
		}
		c := *first
		c.path = hostPath
		t.Setenv("PATH", hostPath) // exec.Command 以測試程序的 PATH 尋找程式
		// table 直接詢問系統排程，不採用 munin 的說法。
		table := func() string {
			t.Helper()
			out, err := c.command(tool, query...).Output()
			var exit *exec.ExitError
			if err != nil && !(errors.As(err, &exit) && strings.Contains(string(exit.Stderr), "no crontab for")) {
				t.Fatalf("%s %v：%v", tool, query, err)
			}
			return string(out)
		}
		before := table()
		t.Cleanup(func() { c.command(c.munin, "settings", "--set", "keeper=off").Run() })
		has(t, "啟用結果", c.run(t, "settings", "--set", "keeper=on"), "keeper.scheduler = "+tool)
		var device struct{ ID string }
		if err := json.Unmarshal([]byte(c.read(t, ".munin/device.json")), &device); err != nil || device.ID == "" {
			t.Fatalf("沒有設備識別：%v", err)
		}
		lacks(t, "啟用前的排程", before, device.ID)
		has(t, "啟用後的排程", table(), device.ID, "keeper-run")
		c.run(t, "settings", "--set", "keeper=off")
		lacks(t, "停用後的排程", table(), device.ID)
	})
}
