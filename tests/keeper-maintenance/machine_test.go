// Package keepertest 驗證 Keeper 在多台電腦的實際維護與通知。執行編譯後的 munin，全部為合成資料，執行方式與結果見 results.md。
package keepertest

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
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

var program string

// ORCA 的指令與設定目錄依平台不同。
var orcaProgram, orcaFolder = func() (string, string) {
	if runtime.GOOS == "darwin" {
		return "orca", "Library/Application Support/orca"
	}
	return "orca-ide", ".config/orca"
}()

func TestMain(m *testing.M) {
	if runtime.GOOS == "windows" {
		fmt.Println("略過：以 sh 的替代程式模擬排程、AI 與 ORCA")
		return
	}
	trap := hosttrap.Set()
	dir, err := os.MkdirTemp("", "munin-keeper-")
	if err != nil {
		panic(err)
	}
	// 替代的版本來源，只在這台電腦的迴路位址。
	releases := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, "%064d  munin_v1.1.0_%s_%s.zip\n", 0, runtime.GOOS, runtime.GOARCH)
	}))
	program = filepath.Join(dir, "munin")
	flags := " -X main.version=v1.0.0 -X main.updateSource=" + releases.URL
	if out, err := exec.Command("go", "build", "-buildvcs=false", "-ldflags", trap.Flags()+flags, "-o", program, "../../cmd/munin").CombinedOutput(); err != nil {
		panic(string(out))
	}
	code := m.Run()
	releases.Close()
	os.RemoveAll(dir)
	os.Exit(trap.Check(code))
}

// PATH 只有 git 與這些替代程式，盤點因此固定多出 claude 與 git 兩項。$S 是這台電腦的合成狀態，$S/changed 記錄會改變電腦的操作，$S/calls 記錄盤點的呼叫。
var stubs = map[string]string{
	"npm": `
echo "npm $*" >> "$S/calls"
case "$*" in
"ls -g"*) printf '{"dependencies":{'; sep=
  while read -r n v; do printf '%s"%s":{"version":"%s"}' "$sep" "$n" "$v"; sep=,; done < "$S/npm"; echo '}}';;
*) echo "npm $*" >> "$S/changed"; exit 9;;
esac`,
	orcaProgram: `
echo "orca $*" >> "$S/calls"
case "$1 $2" in
"automations list") printf '{"ok":true,"result":{"automations":['; sep=
  while IFS='|' read -r i n; do printf '%s{"id":"%s","name":"%s","agentId":"codex","rrule":"FREQ=DAILY","prompt":"synthetic","once":null}' "$sep" "$i" "$n"; sep=,; done < "$S/automations"; echo ']}}';;
"bot list") echo '{"ok":true,"result":{"bots":[]}}';;
*) echo "orca $*" >> "$S/changed"; exit 9;;
esac`,
	"crontab": `
case "$1" in
-l) [ -e "$S/crontab" ] && exec /bin/cat "$S/crontab"; echo "no crontab for user" >&2; exit 1;;
-) exec /bin/cat > "$S/crontab";;
esac`,
	"systemctl":      `exit 1`,
	"powershell.exe": `exit 1`, // 找不到時，盤點會改用 Windows 的真實路徑
	// 替代的 AI 依指示查詢狀態，把只是文字相近的項目標為不需處理，其餘交給使用者。
	"claude": `
[ "$1" = -p ] || exit 9 # 盤點會查詢版本
echo "$*" >> "$S/ai"
export CLAUDECODE=1 CLAUDE_CODE_SESSION_ID=synthetic
munin="$HOME/.munin/app/munin"
"$munin" keeper-status --runtime-root "$HOME/.munin" > "$S/ai-saw"
for task in $(/usr/bin/sed -n 's/^待 AI 判斷：\([a-z-]*\) .*/\1/p' "$S/ai-saw"); do
  set --
  [ "$task" = memory-dedupe ] && for code in $(/usr/bin/sed -n 's/^代號 \([0-9a-f]*\)：文字相近.*/\1/p' "$S/ai-saw"); do set -- "$@" --ignore "$code"; done
  "$munin" keeper-done --runtime-root "$HOME/.munin" "$@" "$task" >> "$S/ai-saw" 2>&1
done`,
}

// computer 是一台合成的電腦，有自己的家目錄、排程、AI 與 ORCA。
type computer struct {
	t           *testing.T
	home, state string
	path        string
	account     string // 對話使用的另一個 Claude 設定目錄，排程沒有
}

func newComputer(t *testing.T) *computer {
	t.Helper()
	c := &computer{t: t, home: t.TempDir(), state: t.TempDir(), path: t.TempDir()}
	for _, name := range []string{"npm", "automations", "changed", "calls", "ai", "ai-saw"} {
		c.write(filepath.Join(c.state, name), "")
	}
	for name, script := range stubs {
		path := filepath.Join(c.path, name)
		c.write(path, "#!/bin/sh\nS='"+c.state+"'\n"+script+"\n")
		c.must(os.Chmod(path, 0o700))
	}
	git, err := exec.LookPath("git")
	c.must(err)
	c.must(os.Symlink(git, filepath.Join(c.path, "git")))
	for line := range strings.Lines(c.read("../../release/package-files.txt")) {
		if name := strings.TrimSpace(line); name != "" && !strings.HasPrefix(name, "#") {
			c.write(filepath.Join(c.home, "download", name), c.read(filepath.Join("..", "..", name)))
		}
	}
	downloaded := filepath.Join(c.home, "download", "munin")
	c.write(downloaded, c.read(program))
	c.must(os.Chmod(downloaded, 0o700))
	c.write(filepath.Join(c.home, ".claude", "CLAUDE.md"), "我的指令\n")
	c.write(filepath.Join(c.home, orcaFolder, "orca-data.json"), "{}")
	c.run(0, downloaded, "claude-install")
	return c
}

// init 建立記憶庫並接入 AI 帳號。
func (c *computer) init() {
	c.t.Helper()
	c.munin(0, "memory-init")
	c.munin(0, "claude-install", "--connect", "synthetic")
}

func (c *computer) library() string { return filepath.Join(c.home, "agents-memory") }

func (c *computer) must(err error) {
	c.t.Helper()
	if err != nil {
		c.t.Fatal(err)
	}
}

func (c *computer) read(path string) string {
	c.t.Helper()
	data, err := os.ReadFile(path)
	c.must(err)
	return string(data)
}

func (c *computer) write(path, text string) {
	c.t.Helper()
	c.must(os.MkdirAll(filepath.Dir(path), 0o700))
	syscall.ForkLock.RLock() // 寫入途中啟動的程序會繼承這個檔案，接著執行它就會得到 text file busy
	defer syscall.ForkLock.RUnlock()
	c.must(os.WriteFile(path, []byte(text), 0o600))
}

func (c *computer) add(name, text string) {
	c.t.Helper()
	path := filepath.Join(c.library(), filepath.FromSlash(name))
	old, _ := os.ReadFile(path)
	c.write(path, strings.TrimLeft(strings.TrimRight(string(old), "\n")+"\n\n"+text, "\n"))
}

// run 不繼承測試程序的環境，避免讀到真實帳號。
func (c *computer) run(wantCode int, exe string, args ...string) string {
	c.t.Helper()
	cmd := exec.Command(exe, args...)
	cmd.Dir = c.home
	cmd.Env = []string{"HOME=" + c.home, "PATH=" + c.path, "TMPDIR=" + os.TempDir(), "WSL_DISTRO_NAME=Synthetic", "GIT_CONFIG_NOSYSTEM=1"}
	if args[0] != "keeper-run" { // 排程不在任何對話中
		cmd.Env = append(cmd.Env, "CLAUDECODE=1", "CLAUDE_CODE_SESSION_ID=synthetic")
		if c.account != "" {
			cmd.Env = append(cmd.Env, "CLAUDE_CONFIG_DIR="+c.account)
		}
	}
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil {
		c.t.Fatal(err)
	}
	if code := cmd.ProcessState.ExitCode(); code != wantCode {
		c.t.Fatalf("%v 結束碼 %d，預期 %d\n%s", args, code, wantCode, out)
	}
	return string(out)
}

func (c *computer) munin(wantCode int, args ...string) string {
	c.t.Helper()
	return c.run(wantCode, filepath.Join(c.home, ".munin", "app", "munin"), append(args, map[bool][]string{true: {"--project", "none"}}[slices.Contains([]string{"notices", "settings", "keeper-status"}, args[0])]...)...)
}

func (c *computer) set(pairs ...string) {
	c.t.Helper()
	args := []string{"settings", "--confirm"}
	for _, pair := range pairs {
		args = append(args, "--set", pair)
	}
	c.munin(0, args...)
}

// enable 以替代的 crontab 啟用 Keeper。
func (c *computer) enable(tasks ...string) {
	c.t.Helper()
	c.set("keeper=on", "keeper.scheduler=crontab", "keeper.agent=claude", "keeper.tasks="+strings.Join(tasks, ","))
}

type task struct {
	Result    string
	Error     string
	Decisions int
}

func (c *computer) tasks() map[string]task {
	c.t.Helper()
	var state struct{ Tasks map[string]task }
	c.must(json.Unmarshal([]byte(c.read(filepath.Join(c.home, ".munin", "keeper", "state.json"))), &state))
	return state.Tasks
}

var times = regexp.MustCompile(`("(?:last_run|ai_requested)": )"[^"]+"`)

// due 讓所有工作都到期。
func (c *computer) due() {
	c.t.Helper()
	state := filepath.Join(c.home, ".munin", "keeper", "state.json")
	if data, err := os.ReadFile(state); err == nil {
		c.write(state, times.ReplaceAllString(string(data), `$1"2020-01-05T09:00:00Z"`))
	}
}

// wake 模擬所有工作都到期時的一次排程喚醒，回傳這次的 AI 呼叫次數與下一個對話得到的通知。
func (c *computer) wake() (calls int, notices string) {
	c.t.Helper()
	c.due()
	c.write(filepath.Join(c.state, "ai"), "")
	c.write(filepath.Join(c.state, "ai-saw"), "")
	if out := c.munin(0, "keeper-run", "--scheduler", "crontab"); out != "" {
		c.t.Errorf("排程不應有輸出：%s", out)
	}
	if changed := c.read(filepath.Join(c.state, "changed")); changed != "" {
		c.t.Errorf("維護不應改變這台電腦的軟體或 ORCA：%s", changed)
	}
	return strings.Count(c.read(filepath.Join(c.state, "ai")), "-p "), c.munin(0, "notices")
}

// saw 是替代 AI 這次查詢到的內容。
func (c *computer) saw() string { return c.read(filepath.Join(c.state, "ai-saw")) }

func files(t *testing.T, dir string, skip ...string) map[string]string {
	t.Helper()
	found := map[string]string{}
	if err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || slices.Contains(skip, d.Name()) {
			if err == nil && d.IsDir() {
				return fs.SkipDir
			}
			return err
		}
		if d.Type().IsRegular() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			name, _ := filepath.Rel(dir, path)
			found[name] = string(data)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return found
}

func same(t *testing.T, what string, before, after map[string]string) {
	t.Helper()
	for name := range maps.Keys(before) {
		if before[name] != after[name] {
			t.Errorf("%s：%s 改變或消失", what, name)
		}
	}
	for name := range after {
		if _, ok := before[name]; !ok {
			t.Errorf("%s：多了 %s", what, name)
		}
	}
}

func has(t *testing.T, text string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(text, part) {
			t.Errorf("缺少 %q：\n%s", part, text)
		}
	}
}

func lacks(t *testing.T, text string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if strings.Contains(text, part) {
			t.Errorf("不應含 %q：\n%s", part, text)
		}
	}
}

// entry 是一筆條目的原文。
func entry(id int, kind, scope, title, body, extra string) string {
	return fmt.Sprintf("## %s\n<!-- munin {\"id\":\"m-%016x\",\"kind\":%q,\"scope\":[%q],\"sources\":[\"user:2026-01-05\"],\"status\":\"active\"%s} -->\n%s\n", title, id, kind, scope, extra, body)
}

// remote 建立本機的替代遠端。
func remote(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "private.git")
	if out, err := exec.Command("git", "init", "-q", "--bare", "-b", "main", path).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	return path
}
