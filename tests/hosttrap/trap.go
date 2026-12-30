// Package hosttrap 讓測試碰不到這台電腦的真實程式與設定，並抓出沒有自行隔離的測試。
// 每個測試套件都在 TestMain 使用，因此結果不受呼叫端的環境影響，例如在 ORCA 的終端機中執行。
package hosttrap

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// SkipOnWindows 略過依賴 POSIX 行為的測試。原因會列入 tests/ci 的略過清單。
func SkipOnWindows(t testing.TB, why string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Windows：" + why)
	}
}

// Trap 是只會記錄呼叫的替身，與供安裝檢查使用的空白系統位置。
type Trap struct {
	dir, log     string
	PowerShell   string // 代替 /mnt/c 的 PowerShell
	SystemSkills string // 代替 /etc/codex/skills
}

// Run 供不需建置執行檔的套件直接作為 TestMain 的內容。
func Run(m *testing.M) {
	trap := Set()
	os.Exit(trap.Check(m.Run()))
}

// Set 換掉整個測試程序的環境。各測試仍須自行設定所需的替代程式，碰到替身即視為漏了隔離。
func Set() *Trap {
	usePlainTemp()
	dir, err := os.MkdirTemp("", "munin-hosttrap-")
	must(err)
	t := &Trap{dir: dir, log: filepath.Join(dir, "calls"), PowerShell: filepath.Join(dir, "windows", "powershell.exe"), SystemSkills: filepath.Join(dir, "system-skills")}
	home := filepath.Join(dir, "home")
	bin := filepath.Join(dir, "bin")
	must(os.MkdirAll(t.SystemSkills, 0o700))
	for _, path := range []string{t.PowerShell, filepath.Join(dir, "orca-command"), filepath.Join(home, ".orca", "cli", "bin", "orca"),
		filepath.Join(bin, "orca"), filepath.Join(bin, "orca-ide"), filepath.Join(bin, "crontab"), filepath.Join(bin, "systemctl"), filepath.Join(bin, "schtasks")} {
		must(os.MkdirAll(filepath.Dir(path), 0o700))
		must(os.WriteFile(path, []byte("#!/bin/sh\necho \"$0 $*\" >> '"+t.log+"'\nexit 1\n"), 0o700))
	}

	// go 指令的遙測在背景執行，會在替身移除後把家目錄建回來。
	must(os.MkdirAll(filepath.Join(home, ".config", "go", "telemetry"), 0o700))
	must(os.WriteFile(filepath.Join(home, ".config", "go", "telemetry", "mode"), []byte("off"), 0o600))

	// 見 GoFlags。go 會先以 -V=full 查詢工具版本，此時不加參數。
	must(os.WriteFile(filepath.Join(dir, "toolexec"), []byte(`#!/bin/sh
tool=$1
shift
case "$tool $1" in
*"/link -V=full") ;;
*/link\ *) set -- `+t.Flags()+` "$@" ;;
esac
exec "$tool" "$@"
`), 0o700))

	// 換掉 HOME 後仍沿用原本的 Go 快取，測試才能建置執行檔。
	for _, name := range []string{"GOCACHE", "GOPATH", "GOMODCACHE"} {
		if value, err := exec.Command("go", "env", name).Output(); err == nil {
			must(os.Setenv(name, strings.TrimSpace(string(value))))
		}
	}
	// 帶入 WSL 的 Windows 目錄含真實的 PowerShell。
	path := slices.DeleteFunc(filepath.SplitList(os.Getenv("PATH")), func(p string) bool { return strings.HasPrefix(p, "/mnt/") })
	must(os.Setenv("PATH", strings.Join(append([]string{bin}, path...), string(os.PathListSeparator))))
	must(os.Setenv("ORCA_CLI_COMMAND", filepath.Join(dir, "orca-command")))
	for _, name := range []string{"HOME", "USERPROFILE"} {
		must(os.Setenv(name, home))
	}
	for _, name := range []string{"XDG_CONFIG_HOME", "CLAUDE_CONFIG_DIR", "CODEX_HOME", "MUNIN_RUNTIME_ROOT"} {
		must(os.Unsetenv(name))
	}
	dropOptIns()
	return t
}

// dropOptIns 移除不是啟用值的開關，因此 0、false 等停用值與沒有設定相同。
// 這些開關會使用這台電腦的排程、CLI 或本人的額度，新增時須列在這裡。
func dropOptIns() {
	one := func(value string) bool { return value == "1" }
	for name, on := range map[string]func(string) bool{
		"MUNIN_TEST_SCHEDULE": one, "MUNIN_TEST_PLATFORMS": one, "MUNIN_TEST_CODEX": one,
		"MUNIN_TEST_MODELS": filepath.IsAbs, // 保存逐字紀錄的目錄
	} {
		if value := os.Getenv(name); value != "" && !on(value) {
			fmt.Fprintf(os.Stderr, "%s=%s 不是啟用值，視為沒有設定。MUNIN_TEST_MODELS 須為絕對路徑，其他開關須為 1\n", name, value)
			must(os.Unsetenv(name))
		}
	}
}

var plainPath = regexp.MustCompile(`^/[A-Za-z0-9/._+-]*$`)

// usePlainTemp 確保暫存位置不含在 shell、GOFLAGS 與 -ldflags 中有特殊意義的字元，否則整個測試程序改用 /tmp。
// 三者的引號規則不同，各測試的替代程式也會把暫存路徑寫進腳本，因此不逐一跳脫。/tmp 不能使用時，Set 會停止測試。
func usePlainTemp() {
	if runtime.GOOS == "windows" { // 不執行腳本，路徑只用於 -ldflags 的單引號內
		if strings.Contains(os.TempDir(), "'") {
			must(fmt.Errorf("暫存目錄 %s 含單引號，請以 TMP 指定其他位置", os.TempDir()))
		}
		return
	}
	// macOS 的 /var 與 /tmp 是連結，而程式取得的工作目錄是實際位置。先解開再檢查名稱，測試比對的路徑才會相同。
	real, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil || !plainPath.MatchString(real) {
		real, err = filepath.EvalSymlinks("/tmp")
	}
	must(err)
	must(os.Setenv("TMPDIR", real))
	if dir := os.Getenv("GOTMPDIR"); !plainPath.MatchString(dir) || !isReal(dir) {
		must(os.Unsetenv("GOTMPDIR")) // t.TempDir 與 go 指令優先使用它，移除後沿用 TMPDIR
	}
}

func isReal(dir string) bool {
	real, err := filepath.EvalSymlinks(dir)
	return err == nil && real == dir
}

// Flags 是建置 munin 的參數，讓執行檔使用替身而不是寫在程式中的主機位置。
func (t *Trap) Flags() string {
	return "-X 'milktea-munin/environment.windowsPowerShell=" + t.PowerShell + "' -X 'milktea-munin/ai-platforms/codex.SystemSkills=" + t.SystemSkills + "'"
}

// GoFlags 是與 Flags 效果相同的環境變數，供不能改變建置指令的情況使用，例如依 README 或發行流程建置。
// 原生 Windows 不能執行 toolexec 腳本，也沒有這兩個主機位置，因此不替換。
func (t *Trap) GoFlags() string {
	if runtime.GOOS == "windows" {
		return "GOFLAGS="
	}
	return "GOFLAGS=-toolexec=" + filepath.Join(t.dir, "toolexec")
}

// Record 記下對程式內接縫的呼叫。
func (t *Trap) Record(call string) {
	file, err := os.OpenFile(t.log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	must(err)
	defer file.Close()
	fmt.Fprintln(file, call)
}

// Check 在有測試碰到替身時回傳失敗的結束碼，並移除替身。
func (t *Trap) Check(code int) int {
	defer os.RemoveAll(t.dir)
	calls, err := os.ReadFile(t.log)
	if err != nil {
		return code
	}
	fmt.Fprintf(os.Stderr, "有測試沒有自行隔離，會執行這台電腦的真實程式：\n%s", calls)
	return max(code, 1)
}

func must(err error) {
	if err != nil {
		panic(fmt.Sprintf("無法建立測試隔離（%s）：%v", runtime.GOOS, err))
	}
}
