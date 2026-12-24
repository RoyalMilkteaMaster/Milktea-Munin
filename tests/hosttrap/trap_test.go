package hosttrap_test

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"milktea-munin/tests/hosttrap"
)

// keepEnv 在測試結束後還原 Set 改過的環境變數。
func keepEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{"PATH", "HOME", "USERPROFILE", "ORCA_CLI_COMMAND", "GOCACHE", "GOPATH", "GOMODCACHE", "XDG_CONFIG_HOME", "CLAUDE_CONFIG_DIR", "CODEX_HOME", "MUNIN_RUNTIME_ROOT"} {
		t.Setenv(name, os.Getenv(name))
	}
}

// 陷阱本身要有效：碰到任一替身就失敗，沒有碰到時維持原本的結果。
func TestTrapCatchesCalls(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("替身是 shell 腳本")
	}
	keepEnv(t)
	home := os.Getenv("HOME")
	quiet := hosttrap.Set()
	if code := quiet.Check(0); code != 0 {
		t.Errorf("沒有碰到替身時結束碼為 %d", code)
	}
	for _, call := range []func(*hosttrap.Trap) string{
		func(*hosttrap.Trap) string { return os.Getenv("ORCA_CLI_COMMAND") },
		func(*hosttrap.Trap) string { return filepath.Join(os.Getenv("HOME"), ".orca", "cli", "bin", "orca") },
		func(t *hosttrap.Trap) string { return t.PowerShell },
		func(*hosttrap.Trap) string { return "orca-ide" },
		func(*hosttrap.Trap) string { return "crontab" },
		func(*hosttrap.Trap) string { return "systemctl" },
	} {
		os.Setenv("HOME", home) // 前一組的家目錄已移除，go 指令會再把它建回來
		trap := hosttrap.Set()
		if strings.Contains(os.Getenv("PATH"), "/mnt/") {
			t.Error("PATH 仍含 Windows 目錄")
		}
		program := call(trap)
		exec.Command(program, "probe").Run()
		if code := trap.Check(0); code == 0 {
			t.Errorf("沒有抓到 %s", program)
		}
	}
}

// 建置的 munin 執行替身，不使用寫在程式中的主機位置。
func TestFlagsReplaceHostLocations(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("以 Linux 模擬 WSL")
	}
	keepEnv(t)
	trap := hosttrap.Set()
	folder := t.TempDir()
	munin := filepath.Join(folder, "munin")
	for _, name := range []string{"README.md", "skills", "ai-platforms"} { // 安裝需要發行包的內容
		target, err := filepath.Abs(filepath.Join("../..", name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(folder, name)); err != nil {
			t.Fatal(err)
		}
	}
	if message, err := exec.Command("go", "build", "-buildvcs=false", "-ldflags", trap.Flags(), "-o", munin, "../../cmd/munin").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, message)
	}
	skill := filepath.Join(trap.SystemSkills, "munin-settings", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(skill), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(skill, []byte("---\nname: munin-settings\ndescription: 合成\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	run := func(args ...string) string {
		cmd := exec.Command(munin, args...)
		cmd.Env = []string{"HOME=" + home, "PATH=" + t.TempDir(), "WSL_DISTRO_NAME=Synthetic"}
		out, _ := cmd.CombinedOutput() // 結束碼依盤點結果而定
		return string(out)
	}
	if err := os.MkdirAll(filepath.Join(home, ".codex"), 0o700); err != nil {
		t.Fatal(err)
	}
	if out := run("codex-install"); !strings.Contains(out, skill) {
		t.Errorf("沒有搜尋替代的系統 Skills：%s", out)
	}
	out := run("requirement-backup")
	if code := trap.Check(0); code == 0 {
		t.Errorf("沒有執行替代的 PowerShell：%s", out)
	}
}

// 新增測試套件、建置點或寫死的主機位置時，必須一併隔離。
func TestEveryPackageUsesTheTrap(t *testing.T) {
	const root = "../.."
	hostPath := regexp.MustCompile("[\"`]/(mnt|etc|usr|opt|var|bin|sbin|run)/[^\"`]*")
	known := map[string]string{
		"environment/scan.go":           "\"/mnt/c/Windows/System32/WindowsPowerShell/v1.0/powershell.exe \"/mnt/", // 後者只轉換路徑
		"ai-platforms/codex/install.go": "\"/etc/codex/skills",
	}
	tested, trapped := map[string]bool{}, map[string]bool{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(path) != ".go" {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		text, name := string(data), filepath.ToSlash(strings.TrimPrefix(path, root+string(filepath.Separator)))
		dir := filepath.Dir(name)
		if dir == "tests/hosttrap" {
			return nil
		}
		if !strings.HasSuffix(name, "_test.go") {
			if got := strings.Join(hostPath.FindAllString(text, -1), " "); got != known[name] {
				t.Errorf("%s 有未隔離的主機位置：%s", name, got)
			}
			return nil
		}
		tested[dir] = true
		if strings.Contains(text, "hosttrap.Run(") || strings.Contains(text, "hosttrap.Set()") && strings.Contains(text, "trap.Check(") {
			trapped[dir] = true
		}
		for line := range strings.Lines(text) {
			if strings.Contains(line, `"go", "build"`) && !strings.Contains(line, "trap.Flags()") {
				t.Errorf("%s 建置時沒有使用 trap.Flags()：%s", name, strings.TrimSpace(line))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(tested) < 9 {
		t.Errorf("只找到 %d 個測試套件", len(tested))
	}
	for dir := range tested {
		if !trapped[dir] {
			t.Errorf("%s 的 TestMain 沒有使用 hosttrap", dir)
		}
	}
}
