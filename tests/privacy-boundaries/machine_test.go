// Package privacy 驗證資料經過匯入、Keeper 維護與跨設備同步之後，唯讀、隔離與本機限定仍符合原始授權。
// 執行編譯後的 munin，全部為合成資料，執行方式與結果見 results.md。
package privacy

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"milktea-munin/tests/hosttrap"
)

var program string

func TestMain(m *testing.M) {
	if runtime.GOOS == "windows" {
		fmt.Println("略過：以 sh 的替代程式模擬排程與 AI")
		return
	}
	trap := hosttrap.Set()
	dir, err := os.MkdirTemp("", "munin-privacy-")
	if err != nil {
		panic(err)
	}
	program = filepath.Join(dir, "munin")
	if out, err := exec.Command("go", "build", "-buildvcs=false", "-ldflags", trap.Flags(), "-o", program, "../../cmd/munin").CombinedOutput(); err != nil {
		panic(string(out))
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(trap.Check(code))
}

// PATH 只有 git 與這些替代程式。$S 是這台電腦的合成狀態。
var stubs = map[string]string{
	"crontab": `
case "$1" in
-l) [ -e "$S/crontab" ] && exec /bin/cat "$S/crontab"; echo "no crontab for user" >&2; exit 1;;
-) exec /bin/cat > "$S/crontab";;
esac`,
	"npm": `exit 1`, "orca-ide": `exit 1`, "orca": `exit 1`, "systemctl": `exit 1`, "powershell.exe": `exit 1`,
	// 替代的 AI 依指示查詢狀態與匯入後回報，讀到的內容留在 $S/ai-saw。
	"claude": `
[ "$1" = -p ] || exit 9
echo "$*" >> "$S/ai"
printf '%s' "$2" > "$S/ai-prompt"
export CLAUDECODE=1 CLAUDE_CODE_SESSION_ID=keeper-synthetic
munin="$HOME/.munin/app/munin"
"$munin" keeper-status --runtime-root "$HOME/.munin" > "$S/ai-now"
/bin/cat "$S/ai-now" >> "$S/ai-saw"
"$munin" memory-import --project none >> "$S/ai-saw" 2>&1
for task in $(/usr/bin/sed -n 's/^待 AI 判斷：\([a-z-]*\) .*/\1/p' "$S/ai-now"); do
  "$munin" keeper-done --runtime-root "$HOME/.munin" "$task" >> "$S/ai-saw" 2>&1
done`,
}

// computer 是一台合成的電腦，有自己的家目錄、排程與 AI。
type computer struct {
	t                 *testing.T
	home, state, path string
}

func newComputer(t *testing.T) *computer {
	t.Helper()
	c := &computer{t: t, home: t.TempDir(), state: t.TempDir(), path: t.TempDir()}
	c.write(filepath.Join(c.state, "ai"), "")
	c.write(filepath.Join(c.state, "ai-saw"), "")
	for name, script := range stubs {
		path := filepath.Join(c.path, name)
		c.write(path, "#!/bin/sh\nS='"+c.state+"'\n"+script+"\n")
		c.must(os.Chmod(path, 0o700))
	}
	git, err := exec.LookPath("git")
	c.must(err)
	c.must(os.Symlink(git, filepath.Join(c.path, "git")))
	download := filepath.Join(c.home, "download")
	for line := range strings.Lines(c.read("../../release/package-files.txt")) {
		if name := strings.TrimSpace(line); name != "" && !strings.HasPrefix(name, "#") {
			c.write(filepath.Join(download, name), c.read(filepath.Join("..", "..", name)))
		}
	}
	c.write(filepath.Join(download, "munin"), c.read(program))
	c.must(os.Chmod(filepath.Join(download, "munin"), 0o700))
	c.must(os.MkdirAll(filepath.Join(c.home, ".claude"), 0o700))
	setup := c.room("setup", c.home)
	setup.run(0, filepath.Join(download, "munin"), "claude-install")
	c.must(os.RemoveAll(download))
	setup.munin(0, "memory-init")
	setup.munin(0, "claude-install", "--connect", "main")
	return c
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

// add 模擬使用者手動加上一段內容。
func (c *computer) add(name, text string) {
	c.t.Helper()
	path := filepath.Join(c.library(), filepath.FromSlash(name))
	old, _ := os.ReadFile(path)
	c.write(path, strings.TrimLeft(strings.TrimRight(string(old), "\n")+"\n\n"+text, "\n"))
}

// chatroom 是一個聊天室：平台提供的對話識別、工作目錄與環境變數。
type chatroom struct {
	*computer
	id, dir string
	env     []string
}

func (c *computer) room(id, dir string, env ...string) chatroom {
	c.t.Helper()
	c.must(os.MkdirAll(dir, 0o700))
	return chatroom{c, id, dir, env}
}

// anyCode 用於結束碼不是重點的命令。
const anyCode = -1

// run 不繼承測試程序的環境，避免讀到真實帳號。
func (r chatroom) run(wantCode int, exe string, args ...string) string {
	r.t.Helper()
	cmd := exec.Command(exe, args...)
	cmd.Dir = r.dir
	cmd.Env = append([]string{"HOME=" + r.home, "PATH=" + r.path, "TMPDIR=" + os.TempDir(), "GIT_CONFIG_NOSYSTEM=1"}, r.env...)
	if r.id != "" { // 排程不在任何對話中
		cmd.Env = append(cmd.Env, "CLAUDECODE=1", "CLAUDE_CODE_SESSION_ID="+r.id)
	}
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil {
		r.t.Fatal(err)
	}
	if code := cmd.ProcessState.ExitCode(); wantCode != anyCode && code != wantCode {
		r.t.Fatalf("%v 結束碼 %d，預期 %d\n%s", args, code, wantCode, out)
	}
	return string(out)
}

func (r chatroom) munin(wantCode int, args ...string) string {
	r.t.Helper()
	return r.run(wantCode, filepath.Join(r.home, ".munin", "app", "munin"), args...)
}

// talk 模擬平台保存這個聊天室在某一天的對話原文。
func (r chatroom) talk(day string, texts ...string) {
	r.t.Helper()
	at, err := time.Parse(time.DateOnly, day)
	r.must(err)
	r.say(at.Add(12*time.Hour), texts...)
}

// say 與 talk 相同，但指明時間。限制依實際的時間生效，與它有關的對話須使用現在的時間。
func (r chatroom) say(at time.Time, texts ...string) {
	r.t.Helper()
	path := filepath.Join(r.platform(), r.id+".jsonl")
	old, _ := os.ReadFile(path)
	for i, text := range texts {
		line, _ := json.Marshal(map[string]any{"type": "user", "cwd": r.dir, "sessionId": r.id, "timestamp": at.Add(time.Duration(i) * time.Minute).UTC().Format(time.RFC3339Nano),
			"message": map[string]any{"role": "user", "content": text}})
		old = append(append(old, line...), '\n')
	}
	r.write(path, string(old))
}

// note 模擬平台由這個聊天室產生的原生記憶，檔案標明來源對話。
func (r chatroom) note(text string) {
	r.t.Helper()
	r.write(filepath.Join(r.platform(), "memory", r.id+".md"), "---\nname: 合成筆記\noriginSessionId: "+r.id+"\n---\n"+text+"\n")
}

var notName = regexp.MustCompile(`[^A-Za-z0-9]`)

func (r chatroom) platform() string {
	config := filepath.Join(r.home, ".claude")
	for _, pair := range r.env {
		if dir, ok := strings.CutPrefix(pair, "CLAUDE_CONFIG_DIR="); ok {
			config = dir
		}
	}
	return filepath.Join(config, "projects", notName.ReplaceAllString(r.dir, "-"))
}

var projectID = regexp.MustCompile(`p-[0-9a-f]{16}`)

// project 由 r 登記它的工作目錄。
func (r chatroom) project(summary string) (id string) {
	r.t.Helper()
	r.write(filepath.Join(r.dir, "README.md"), "# 合成專案\n")
	return projectID.FindString(r.munin(0, "project-update", "--summary", summary))
}

var times = regexp.MustCompile(`("(?:last_run|ai_requested)": )"[^"]+"`)

// wake 模擬所有工作都到期時的一次排程喚醒。
func (c *computer) wake() {
	c.t.Helper()
	state := filepath.Join(c.home, ".munin", "keeper", "state.json")
	if data, err := os.ReadFile(state); err == nil {
		c.write(state, times.ReplaceAllString(string(data), `$1"2020-01-05T09:00:00Z"`))
	}
	if out := c.room("", c.home).munin(0, "keeper-run", "--scheduler", "crontab"); out != "" {
		c.t.Errorf("排程不應有輸出：%s", out)
	}
}

const maintenance = "git-sync,native-memory-import,history-index,progress-summary,memory-dedupe,memory-conflicts,lesson-review,memory-expiry"

// enable 以替代的 crontab 啟用 Keeper，由這台負責共用整理。
func (c *computer) enable() {
	c.t.Helper()
	c.room("setup", c.home).munin(0, "settings", "--project", "none", "--confirm", "--set", "keeper.manager=this", "--set", "keeper=on",
		"--set", "keeper.scheduler=crontab", "--set", "keeper.agent=claude", "--set", "keeper.tasks="+maintenance)
}

// connect 連接替代的私人遠端並完成一次同步。
func (c *computer) connect(remote string) {
	c.t.Helper()
	c.room("setup", c.home).munin(0, "memory-sync", "--project", "none", "--remote", remote, "--confirm")
}

func (c *computer) sync() string {
	c.t.Helper()
	return c.room("setup", c.home).munin(0, "memory-sync", "--project", "none")
}

// newRemote 建立本機的替代遠端。
func newRemote(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "private.git")
	if out, err := exec.Command("git", "init", "-q", "--bare", "-b", "main", path).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	return path
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
	if err != nil {
		t.Fatalf("git %v：%v", args, err)
	}
	return string(out)
}

// objects 是儲存庫的全部物件：每一個提交、目錄與檔案，包含已經沒有分支指到的。
func objects(t *testing.T, dir string) string {
	t.Helper()
	return git(t, dir, "cat-file", "--batch-all-objects", "--batch") + git(t, dir, "for-each-ref")
}

// files 是一個目錄的所有檔案，名稱也算內容。skip 是不檢查的位置。
func files(t *testing.T, dir string, skip ...string) map[string]string {
	t.Helper()
	found := map[string]string{}
	if err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name, _ := filepath.Rel(dir, path)
		for _, s := range skip {
			if name == s {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
		}
		if d.Type().IsRegular() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			found[name] = name + "\n" + string(data)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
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

// lacks 不分大小寫，只列出含標記的行。
func lacks(t *testing.T, where, text string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if part == "" {
			t.Fatalf("%s：沒有指定標記", where)
		}
		for line := range strings.Lines(text) {
			if strings.Contains(strings.ToLower(line), strings.ToLower(part)) {
				t.Errorf("%s 不應含 %q：%s", where, part, strings.TrimSpace(line))
				break
			}
		}
	}
}
