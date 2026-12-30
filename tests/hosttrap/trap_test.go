package hosttrap_test

import (
	"cmp"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"testing/fstest"

	"milktea-munin/tests/hosttrap"
)

// keepEnv 在測試結束後還原 Set 改過的環境變數。
func keepEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{"PATH", "HOME", "USERPROFILE", "ORCA_CLI_COMMAND", "GOCACHE", "GOPATH", "GOMODCACHE", "XDG_CONFIG_HOME", "CLAUDE_CONFIG_DIR", "CODEX_HOME", "MUNIN_RUNTIME_ROOT", "TMPDIR", "GOTMPDIR"} {
		t.Setenv(name, os.Getenv(name))
	}
	for _, name := range []string{"GOCACHE", "GOPATH", "GOMODCACHE"} { // 沒有設定時由 HOME 推得，須在換掉 HOME 以前固定
		value, err := exec.Command("go", "env", name).Output()
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv(name, strings.TrimSpace(string(value)))
	}
}

// oddNames 是合法、但在 shell、GOFLAGS 或 -ldflags 中有特殊意義的資料夾名稱。
var oddNames = []string{"a b", "a'b", `a"b`, "a$HOME", `a\b`, "a `b` $(c) 'd' \"e\" \\ ; & | * ? # ! ~ : = 中"}

// oddTemp 建立名稱特殊的暫存目錄。
func oddTemp(t *testing.T, name string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// 陷阱本身要有效：碰到任一替身就失敗，沒有碰到時維持原本的結果。選用測試開啟時也一樣，不碰呼叫端的家目錄。
func TestTrapCatchesCalls(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("替身是 shell 腳本")
	}
	keepEnv(t)
	outer := t.TempDir() // 呼叫端的合成家目錄，陷阱失效時只會碰到這裡
	calls := filepath.Join(outer, "calls")
	for name, text := range map[string]string{
		".orca/cli/bin/orca":        "#!/bin/sh\necho \"$0 $*\" >> '" + calls + "'\n",
		".config/go/telemetry/mode": "off", // go 指令的背景程序會妨礙移除暫存目錄
	} {
		path := filepath.Join(outer, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	set := func() *hosttrap.Trap {
		for _, name := range []string{"HOME", "USERPROFILE", "CLAUDE_CONFIG_DIR", "CODEX_HOME"} {
			os.Setenv(name, outer)
		}
		return hosttrap.Set()
	}
	catches := func(t *testing.T) {
		if code := set().Check(0); code != 0 {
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
			trap := set()
			for _, env := range os.Environ() {
				if strings.Contains(env, outer) || strings.HasPrefix(env, "PATH=") && strings.Contains(env, "/mnt/") {
					t.Errorf("仍指向呼叫端的環境：%s", env)
				}
			}
			program := call(trap)
			exec.Command(program, "probe").Run()
			if code := trap.Check(0); code == 0 {
				t.Errorf("沒有抓到 %s", program)
			}
		}
	}
	for _, variable := range []string{"TMPDIR", "GOTMPDIR"} {
		for _, name := range oddNames {
			t.Run(variable+" "+name, func(t *testing.T) {
				t.Setenv(variable, oddTemp(t, name))
				catches(t)
			})
		}
	}
	for mode, value := range map[string]string{"MUNIN_TEST_NONE": "synthetic", "MUNIN_TEST_MODELS": t.TempDir(), "MUNIN_TEST_PLATFORMS": "1", "MUNIN_TEST_CODEX": "1", "MUNIN_TEST_SCHEDULE": "1"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv(mode, value)
			catches(t)
		})
	}
	if data, err := os.ReadFile(calls); err == nil {
		t.Errorf("執行了呼叫端的程式：%s", data)
	}
}

// 暫存位置是連結時改用實際位置，而且實際位置的名稱同樣不得有特殊意義。
func TestLinkedTempFolders(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("只有類 Unix 系統會檢查名稱")
	}
	for _, variable := range []string{"TMPDIR", "GOTMPDIR"} {
		for _, name := range []string{"real", "a'b"} {
			t.Run(variable+" "+name, func(t *testing.T) {
				keepEnv(t)
				link := filepath.Join(t.TempDir(), "link")
				if err := os.Symlink(oddTemp(t, name), link); err != nil {
					t.Fatal(err)
				}
				t.Setenv(variable, link)
				trap := hosttrap.Set()
				for _, dir := range []string{os.TempDir(), cmp.Or(os.Getenv("GOTMPDIR"), os.TempDir())} {
					if real, err := filepath.EvalSymlinks(dir); err != nil || real != dir || strings.Contains(dir, "'") {
						t.Errorf("暫存位置 %s 應為名稱沒有特殊意義的實際位置：%s %v", dir, real, err)
					}
				}
				exec.Command("orca-ide", "probe").Run()
				if trap.Check(0) == 0 {
					t.Error("替身沒有記錄呼叫")
				}
			})
		}
	}
}

// 會離開沙箱的開關只接受寫明的啟用值。以 0 或 false 停用時，不得使用真實的排程、CLI 或模型額度。
func TestOptInsNeedTheExactValue(t *testing.T) {
	folder := t.TempDir()
	for name, on := range map[string]string{"MUNIN_TEST_SCHEDULE": "1", "MUNIN_TEST_PLATFORMS": "1", "MUNIN_TEST_CODEX": "1", "MUNIN_TEST_MODELS": folder} {
		for _, value := range []string{"", "0", "false", "off", "no", " 1", "true", "relative/folder", on} {
			t.Run(name+"="+value, func(t *testing.T) {
				keepEnv(t)
				t.Setenv(name, value)
				hosttrap.Set().Check(0)
				want := ""
				if value == on {
					want = on
				}
				if got := os.Getenv(name); got != want {
					t.Errorf("設為 %q 後為 %q，預期 %q", value, got, want)
				}
			})
		}
	}
}

// 在特殊的暫存位置執行一條乾淨安裝路徑，涵蓋 GOFLAGS、-ldflags、連結與各測試自己的腳本。
func TestCleanInstallInOddTempFolders(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("乾淨安裝測試使用 sh")
	}
	program := filepath.Join(t.TempDir(), "cross-ai.test")
	if out, err := exec.Command("go", "test", "-c", "-o", program, "../cross-ai").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, name := range oddNames {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cmd := exec.Command(program, "-test.v", "-test.run", "^TestFollowingTheReadme$/^package-zip$/^codex$")
			cmd.Dir = "../cross-ai"
			cmd.Env = append(os.Environ(), "TMPDIR="+oddTemp(t, name), "GOTMPDIR=")
			out, err := cmd.CombinedOutput()
			if err != nil || !strings.Contains(string(out), "--- PASS: TestFollowingTheReadme/package-zip/codex") {
				t.Errorf("%v\n%s", err, out)
			}
		})
	}
}

// 建置的 munin 執行替身，不使用寫在程式中的主機位置。
func TestFlagsReplaceHostLocations(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("替換的主機位置只用於類 Unix 系統")
	}
	keepEnv(t)
	trap := hosttrap.Set()
	folder := t.TempDir()
	munin := filepath.Join(folder, "munin")
	for _, name := range []string{"LICENSE", "NOTICE", "README.md", "skills", "ai-platforms"} { // 安裝需要發行包的內容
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
	if runtime.GOOS != "linux" { // 只有 WSL 會查詢 Windows
		trap.Check(0)
		return
	}
	out := run("requirement-backup")
	if code := trap.Check(0); code == 0 {
		t.Errorf("沒有執行替代的 PowerShell：%s", out)
	}
}

// 新增測試套件、建置點或寫死的主機位置時，必須一併隔離。
func TestEveryPackageUsesTheTrap(t *testing.T) {
	problems, tested := unguarded(t, os.DirFS("../.."))
	for _, problem := range problems {
		t.Error(problem)
	}
	if tested < 9 {
		t.Errorf("只找到 %d 個測試套件", tested)
	}
}

var hostPath = regexp.MustCompile("[\"`]/(mnt|etc|usr|opt|var|bin|sbin|run)/[^\"`]*")

// known 是產品中寫死的主機位置。
var known = map[string]string{
	"environment/scan.go":           "\"/mnt/c/Windows/System32/WindowsPowerShell/v1.0/powershell.exe \"/mnt/", // 後者只轉換路徑
	"ai-platforms/codex/install.go": "\"/etc/codex/skills",
	"memory/import.go":              "\"/mnt/", // 只比對使用者授權的位置
}

// unguarded 列出沒有隔離的地方，以及有測試的套件數。fs.FS 的路徑在所有系統都使用斜線，不需轉換。
func unguarded(t *testing.T, source fs.FS) (problems []string, tested int) {
	t.Helper()
	report := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	product, tests := map[string]string{}, map[string]string{} // 各資料夾的程式與測試
	err := fs.WalkDir(source, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || path.Ext(name) != ".go" || path.Dir(name) == "tests/hosttrap" {
			return err
		}
		data, err := fs.ReadFile(source, name)
		if err != nil {
			return err
		}
		text := string(data)
		if !strings.HasSuffix(name, "_test.go") {
			product[path.Dir(name)] += text
			if got := strings.Join(hostPath.FindAllString(text, -1), " "); got != known[name] {
				report("%s 有未隔離的主機位置：%s", name, got)
			}
			return nil
		}
		tests[path.Dir(name)] += text
		for line := range strings.Lines(text) {
			if strings.Contains(line, `"go", "build"`) && !strings.Contains(line, "trap.Flags()") {
				report("%s 建置時沒有使用 trap.Flags()：%s", name, strings.TrimSpace(line))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for dir, text := range tests {
		if !strings.Contains(text, "hosttrap.Run(") && !(strings.Contains(text, "hosttrap.Set()") && strings.Contains(text, "trap.Check(")) {
			report("%s 的 TestMain 沒有使用 hosttrap", dir)
		}
		if strings.Contains(text, `"release-build"`) && !strings.Contains(text, "trap.GoFlags()") {
			report("%s 以發行流程建置時沒有使用 trap.GoFlags()", dir)
		}
		// 測試程序直接執行產品程式時，-ldflags 不會生效，須在 TestMain 替換變數。
		if (dir == "ai-platforms/codex" || strings.Contains(product[dir], `"milktea-munin/ai-platforms/codex"`)) && !strings.Contains(text, "SystemSkills = trap.SystemSkills") {
			report("%s 沒有替換 codex.SystemSkills", dir)
		}
		if dir == "environment" && !strings.Contains(text, "windowsPowerShell = trap.PowerShell") {
			report("%s 沒有替換 windowsPowerShell", dir)
		}
	}
	return problems, len(tests)
}

func TestUnguardedFindsGaps(t *testing.T) {
	const run, set = "hosttrap.Run(m)", "trap := hosttrap.Set(); trap.Check(0); "
	for name, c := range map[string]struct {
		file, text, want string
	}{
		"已知的主機位置":        {"ai-platforms/codex/install.go", `"/etc/codex/skills"`, ""},
		"新的主機位置":         {"keeper/new.go", `"/etc/synthetic"`, "keeper/new.go 有未隔離的主機位置"},
		"沒有陷阱":           {"keeper/a_test.go", "", "keeper 的 TestMain 沒有使用 hosttrap"},
		"有陷阱":            {"keeper/a_test.go", run, ""},
		"直接建置":           {"release/a_test.go", run + `"go", "build"`, "release/a_test.go 建置時沒有使用 trap.Flags()"},
		"發行流程":           {"release/a_test.go", run + `"release-build"`, "release 以發行流程建置時沒有使用 trap.GoFlags()"},
		"Codex 只有陷阱":     {"ai-platforms/codex/a_test.go", run, "ai-platforms/codex 沒有替換 codex.SystemSkills"},
		"Codex 已替換":      {"ai-platforms/codex/a_test.go", set + "SystemSkills = trap.SystemSkills", ""},
		"使用 Codex 的套件":   {"cmd/munin/a_test.go", set, "cmd/munin 沒有替換 codex.SystemSkills"},
		"PowerShell 未替換": {"environment/a_test.go", run, "environment 沒有替換 windowsPowerShell"},
		"守門套件自己":         {"tests/hosttrap/a_test.go", `"go", "build"`, ""},
	} {
		source := fstest.MapFS{c.file: {Data: []byte(c.text)}, "cmd/munin/codex.go": {Data: []byte(`import "milktea-munin/ai-platforms/codex"`)}}
		problems, _ := unguarded(t, source)
		if got := strings.Join(problems, "\n"); (got == "") != (c.want == "") || !strings.HasPrefix(got, c.want) {
			t.Errorf("%s：得到 %q，預期 %q", name, got, c.want)
		}
	}
}
