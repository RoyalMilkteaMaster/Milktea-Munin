// Package newpc 驗證舊電腦保存的需求能在新電腦以一次建置接回。全部為合成資料，執行方式與實測結果見 results.md。
package newpc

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

var buildDir string

func TestMain(m *testing.M) {
	if runtime.GOOS != "linux" {
		fmt.Println("略過：以 Linux 的替代程式模擬 WSL 與 Windows")
		return
	}
	trap := hosttrap.Set()
	dir, err := os.MkdirTemp("", "munin-newpc-")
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

// machine 是一台合成的 WSL 電腦，有自己的家目錄、Windows 家目錄、排程、ORCA 與已安裝軟體。
type machine struct {
	t                    *testing.T
	home, windows        string
	programs, state      string // 替代程式與它們的紀錄，每行一筆
	download, installApp string
	env                  []string // 額外的環境變數
}

// 替代程式只讀寫 $S，$S/log 記錄所有會改變電腦的操作。PATH 沒有其他程式，
// 因此碰不到真實的套件管理器、排程、ORCA 與 Windows。
var stubs = map[string]string{
	"npm": `
case "$*" in
"ls -g"*) printf '{"dependencies":{'; sep=
  while read -r n v; do printf '%s"%s":{"version":"%s"}' "$sep" "$n" "$v"; sep=,; done < "$S/npm"; echo '}}';;
*--dry-run) exit 0;;
"install -g "*) [ -e "$S/slow" ] && echo $$ > "$S/slow"
  echo "npm $3" >> "$S/log"
  [ -e "$S/slow" ] && exec /bin/sleep 60
  case "$3" in @*) n=${3#@}; n=@${n%%@*};; *) n=${3%%@*};; esac
  echo "$n 2.4.0" >> "$S/npm"
  [ "$n" = @openai/codex ] && /bin/cp "$S/codex" "$P/codex"
  exit 0;;
*) exit 9;;
esac`,
	"apt-mark":   `/usr/bin/cut -d' ' -f1 "$S/apt"`,
	"dpkg-query": `while read -r n v; do printf '%s\t%s\toptional\tno\n' "$n" "$v"; done < "$S/apt"`,
	"apt-get":    `[ "$2" = -s ] || { echo "apt-get $*" >> "$S/log"; exit 9; }`,
	"sudo":       `echo "sudo $*" >> "$S/log"; exit 9`,
	"systemctl":  `exit 1`,
	// Linux 的 orca 是螢幕閱讀器，不可執行。
	"orca": `echo "screen reader" >> "$S/log"; exit 1`,
	"orca-ide": `
[ -e "$S/orca-stopped" ] && exit 1
name= agent= rule= id= prev=
for a in "$@"; do case "$prev" in --name) name=$a;; --provider) agent=$a;; --trigger) rule=$a;; edit|remove) id=$a;; esac; prev=$a; done
case "$1 $2" in
"automations list") printf '{"ok":true,"result":{"automations":['; sep=
  while IFS='|' read -r i n a r; do printf '%s{"id":"%s","name":"%s","agentId":"%s","rrule":"%s","prompt":"synthetic-instructions","once":null}' "$sep" "$i" "$n" "$a" "$r"; sep=,; done < "$S/automations"; echo ']}}';;
"automations create") echo "a-new|$name|$agent|$rule" >> "$S/automations";;
"automations edit") ;;
"automations remove") /bin/grep -v "^$id|" "$S/automations" > "$S/next"; /bin/mv "$S/next" "$S/automations";;
"bot list") echo '{"ok":true,"result":{"bots":[]}}';;
*) exit 9;;
esac`,
	"crontab": `
case "$1" in
-l) [ -e "$S/crontab" ] && exec /bin/cat "$S/crontab"; echo "no crontab for user" >&2; exit 1;;
-) exec /bin/cat > "$S/crontab";;
esac`,
	// 使用者家目錄直接回報暫存目錄，因此不會讀取 /mnt/c。
	"powershell.exe": `
id=${*##*"'--id' '"}; id=${id%%"'"*}
case "$*" in
*USERPROFILE*) echo "$W";;
*"winget export"*) printf '{"Sources":[{"Packages":['; sep=
  while read -r n v; do printf '%s{"PackageIdentifier":"%s","Version":"%s"}' "$sep" "$n" "$v"; sep=,; done < "$S/winget"; echo ']}]}';;
*"'show' '--id'"*) exit 0;;
*"'install' '--id'"*) echo "winget $id" >> "$S/log"
  [ -e "$S/winget-broken" ] && exit 1
  echo "$id 3.0" >> "$S/winget";;
*) exit 127;;
esac`,
}

// 登入由 $S/person 代表本人在官方頁面完成，沒有本人時登入不會成功。
const codexStub = `
case "$*" in
--version) echo "codex-cli 2.4.0";;
"login status") [ -e "$S/login" ];;
login) echo "codex login" >> "$S/log"; [ -e "$S/person" ] && : > "$S/login";;
*) exit 9;;
esac`

func newMachine(t *testing.T) *machine {
	t.Helper()
	home := t.TempDir()
	m := &machine{t: t, home: home, windows: t.TempDir(), programs: t.TempDir(), state: t.TempDir(),
		download: filepath.Join(home, "download"), installApp: filepath.Join(home, ".munin", "app", "munin")}
	for _, name := range []string{"npm", "apt", "winget", "automations", "log"} {
		m.write(filepath.Join(m.state, name), "")
	}
	for name, script := range stubs {
		m.stub(filepath.Join(m.programs, name), script)
	}
	m.stub(filepath.Join(m.state, "codex"), codexStub) // 安裝 Codex 後才放進 PATH
	git, err := exec.LookPath("git")
	m.must(err)
	m.must(os.Symlink(git, filepath.Join(m.programs, "git")))

	for line := range strings.Lines(m.read("../../release/package-files.txt")) {
		if name := strings.TrimSpace(line); name != "" && !strings.HasPrefix(name, "#") {
			m.write(filepath.Join(m.download, name), m.read(filepath.Join("..", "..", name)))
		}
	}
	m.write(filepath.Join(m.download, "munin"), m.read(filepath.Join(buildDir, "munin")))
	m.must(os.Chmod(filepath.Join(m.download, "munin"), 0o700))
	m.write(m.path(".claude/CLAUDE.md"), "我的 Claude 指令\n")
	return m
}

// installMunin 依 README 取得四個入口，之後刪除下載目錄。
func (m *machine) installMunin() {
	m.t.Helper()
	m.run(filepath.Join(m.download, "munin"), 0, "claude-install")
	m.must(os.RemoveAll(m.download))
}

func (m *machine) path(name string) string { return filepath.Join(m.home, name) }
func (m *machine) library() string         { return m.path("agents-memory") }

func (m *machine) must(err error) {
	m.t.Helper()
	if err != nil {
		m.t.Fatal(err)
	}
}

func (m *machine) read(path string) string {
	m.t.Helper()
	data, err := os.ReadFile(path)
	m.must(err)
	return string(data)
}

func (m *machine) write(path, text string) {
	m.t.Helper()
	m.must(os.MkdirAll(filepath.Dir(path), 0o700))
	// 平行的測試若在寫入途中啟動程序，會繼承這個檔案，接著執行它就會得到 text file busy。
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	m.must(os.WriteFile(path, []byte(text), 0o600))
}

func (m *machine) stub(path, script string) {
	m.t.Helper()
	m.write(path, "#!/bin/sh\nS='"+m.state+"' W='"+m.windows+"' P='"+m.programs+"'\n"+script+"\n")
	m.must(os.Chmod(path, 0o700))
}

// mark 建立或移除替代程式的狀態，例如 slow。
func (m *machine) mark(name string, on bool) {
	m.t.Helper()
	if on {
		m.write(filepath.Join(m.state, name), "")
	} else {
		m.must(os.Remove(filepath.Join(m.state, name)))
	}
}

// log 回傳上次呼叫之後改變這台電腦的操作。
func (m *machine) log() []string {
	m.t.Helper()
	path := filepath.Join(m.state, "log")
	lines := strings.Split(strings.TrimSpace(m.read(path)), "\n")
	m.write(path, "")
	return slices.DeleteFunc(lines, func(l string) bool { return l == "" })
}

// schedules 回傳 Keeper 在 crontab 或 ORCA 登記的項目，每項一行。
func (m *machine) schedules(name string) (entries []string) {
	m.t.Helper()
	data, err := os.ReadFile(filepath.Join(m.state, name))
	if err != nil && !os.IsNotExist(err) {
		m.t.Fatal(err)
	}
	for line := range strings.Lines(string(data)) {
		if strings.Contains(strings.ToLower(line), "munin") {
			entries = append(entries, line)
		}
	}
	return entries
}

// command 不繼承測試程序的環境，避免讀到真實帳號。
func (m *machine) command(exe string, args ...string) *exec.Cmd {
	cmd := exec.Command(exe, args...)
	cmd.Dir = m.home
	cmd.Env = []string{"HOME=" + m.home, "PATH=" + m.programs, "WSL_DISTRO_NAME=Synthetic", "GIT_CONFIG_NOSYSTEM=1",
		"CLAUDECODE=1", "CLAUDE_CODE_SESSION_ID=synthetic"}
	cmd.Env = append(cmd.Env, m.env...)
	return cmd
}

func (m *machine) run(exe string, wantCode int, args ...string) string {
	m.t.Helper()
	cmd := m.command(exe, args...)
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil {
		m.t.Fatal(err)
	}
	if code := cmd.ProcessState.ExitCode(); code != wantCode {
		m.t.Fatalf("%v 結束碼 %d，預期 %d\n%s", args, code, wantCode, out)
	}
	return string(out)
}

// munin 在 Claude Code 對話中執行已安裝的程式。
func (m *machine) munin(wantCode int, args ...string) string {
	m.t.Helper()
	return m.run(m.installApp, wantCode, args...)
}

// apply 以使用者確認過的檔案執行備份或建置。
func (m *machine) apply(wantCode int, command, confirmed string, args ...string) string {
	m.t.Helper()
	path := filepath.Join(m.t.TempDir(), "confirmed.yaml")
	m.write(path, confirmed)
	return m.munin(wantCode, append([]string{command, "--apply", path}, args...)...)
}

func (m *machine) git(args ...string) {
	m.t.Helper()
	m.run(filepath.Join(m.programs, "git"), 0, append([]string{"-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid", "-C", m.library()}, args...)...)
}

// push 把記憶庫送到私人遠端，由使用者自己的 Git 完成，不使用 Munin 的同步功能。
func (m *machine) push() (remote string) {
	m.t.Helper()
	remote = filepath.Join(m.t.TempDir(), "private.git")
	m.git("init", "-q", "-b", "main")
	m.git("init", "-q", "--bare", "-b", "main", remote)
	m.git("add", "-A")
	m.git("commit", "-q", "-m", "synthetic")
	m.git("push", "-q", remote, "main")
	return remote
}

func (m *machine) clone(remote string) {
	m.t.Helper()
	m.must(os.MkdirAll(m.library(), 0o700))
	m.git("clone", "-q", remote, ".")
}

// at 是在新電腦首次指明私人資料位置的參數。
func (m *machine) at() []string { return []string{"--data-root", m.library(), "--confirm"} }

func (m *machine) files(dirs ...string) map[string]string {
	m.t.Helper()
	files := map[string]string{}
	for _, dir := range dirs {
		m.must(filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err == nil && d.Type().IsRegular() {
				files[path] = m.read(path)
			}
			return err
		}))
	}
	return files
}

// everything 是這台電腦的全部檔案，包含 Windows 端、已安裝軟體與排程。
func (m *machine) everything() map[string]string { return m.files(m.home, m.windows, m.state) }

func (m *machine) unchanged(what string, before map[string]string) {
	m.t.Helper()
	after := m.everything()
	for path, text := range after {
		if old, ok := before[path]; !ok || old != text {
			m.t.Errorf("%s：不應新增或改變 %s", what, path)
		}
	}
	for path := range before {
		if _, ok := after[path]; !ok {
			m.t.Errorf("%s：不應刪除 %s", what, path)
		}
	}
}

// libraries 列出家目錄中所有的記憶庫。
func (m *machine) libraries() (found []string) {
	for path := range m.files(m.home) {
		if filepath.Base(path) == "PREFERENCES.md" {
			found = append(found, filepath.Dir(path))
		}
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

func lacks(t *testing.T, where, text string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if strings.Contains(text, part) {
			t.Errorf("%s 不應含 %q：\n%s", where, part, text)
		}
	}
}

// defaults 取出清單最後的預設確認檔。
func defaults(t *testing.T, out string) string {
	t.Helper()
	_, file, ok := strings.Cut(out, "才能套用）：\n")
	if !ok {
		t.Fatalf("沒有預設確認檔：\n%s", out)
	}
	return file
}

// group 取出報告中一個分類的項目。
func group(out, title string) string {
	found := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(title) + `：\n((?:  .*\n)*)`).FindStringSubmatch(out)
	if found == nil {
		return ""
	}
	return found[1]
}
