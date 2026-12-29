package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"milktea-munin/memory"
)

// onlyInB 只出現在乙庫的內容中。
const onlyInB = "SYNTHETIC_B_ONLY"

// pointHook 加進標準庫的 internal/testlog。os 每次開啟檔案、列出目錄或啟動程式以前都會呼叫它。
// 只計算本機設定、兩個記憶庫內的檔案與 git，第 k 次時先換掉設定，因此時機固定，不依賴時間，也不理會任何鎖。
const pointHook = `package testlog

import (
	"sync"
	"syscall"
)

var point struct {
	sync.Mutex
	count int
}

// guarded 在建立本機設定與環境清單的暫存檔時，記錄這個程序是否持有設定的鎖，並記錄每次取得鎖。
func guarded(name, config string) {
	line := ""
	if name == config+".lock" {
		line = "取得鎖"
	} else if within := func(text string) bool {
		for i := 0; i+len(text) <= len(name); i++ {
			if name[i:i+len(text)] == text {
				return true
			}
		}
		return false
	}; within(config+".") || within(".yaml.") && (within("/environment/common/") || within("/environment/profiles/")) {
		line = "沒有持有鎖 " + name
		if fd, err := syscall.Open(config+".lock", syscall.O_RDWR|syscall.O_CREAT|syscall.O_CLOEXEC, 0o600); err == nil {
			if syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB) == syscall.EWOULDBLOCK {
				line = "持有鎖 " + name
			}
			syscall.Close(fd)
		}
	}
	log, _ := syscall.Getenv("POINT_HELD")
	if line == "" || log == "" {
		return
	}
	if fd, err := syscall.Open(log, syscall.O_WRONLY|syscall.O_APPEND|syscall.O_CREAT|syscall.O_CLOEXEC, 0o600); err == nil {
		syscall.Write(fd, []byte(line+"\n"))
		syscall.Close(fd)
	}
}

func reach(name string) {
	config, _ := syscall.Getenv("POINT_CONFIG")
	if config != "" {
		guarded(name, config)
	}
	git := len(name) > 4 && name[len(name)-4:] == "/git"
	if under := func(key string) bool {
		root, _ := syscall.Getenv(key)
		return len(name) >= len(root) && name[:len(root)] == root
	}; config == "" || name != config && !git && !under("POINT_A") && !under("POINT_B") {
		return
	}
	point.Lock()
	defer point.Unlock()
	point.count++
	at, _ := syscall.Getenv("POINT_AT")
	if n := 0; at != "" {
		for _, c := range []byte(at) {
			n = n*10 + int(c-'0')
		}
		if n == point.count {
			next, _ := syscall.Getenv("POINT_NEXT")
			left, _ := syscall.Getenv("POINT_LEFT")
			if err := syscall.Link(config, left); err != nil {
				panic(err)
			}
			if err := syscall.Rename(next, config); err != nil {
				panic(err)
			}
		}
	}
	log, _ := syscall.Getenv("POINT_LOG")
	if fd, err := syscall.Open(log, syscall.O_WRONLY|syscall.O_APPEND|syscall.O_CREAT|syscall.O_CLOEXEC, 0o600); err == nil {
		syscall.Write(fd, []byte(name+"\n"))
		syscall.Close(fd)
	}
}
`

// pointSeams 讓執行檔的識別與時間固定，盤點、排程與安裝都用替代品，兩次執行的結果才能逐位元組比較。
const pointSeams = `package main

import (
	"context"
	crand "crypto/rand"
	"math/rand/v2"
	"time"

	"milktea-munin/environment"
	"milktea-munin/keeper"
)

type pointScheduler struct{}

func (pointScheduler) Name() string                   { return "cron" }
func (pointScheduler) Available(keeper.Entry) error   { return nil }
func (pointScheduler) Install(keeper.Entry) error     { return nil }
func (pointScheduler) Remove(string) error            { return nil }
func (pointScheduler) Installed(string) (bool, error) { return false, nil }

func init() {
	crand.Reader = rand.NewChaCha8([32]byte{1})
	now = func() time.Time { return time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC) }
	keeperSchedulers = func() []keeper.Scheduler { return []keeper.Scheduler{pointScheduler{}} }
	scanEnvironment = func() environment.Inventory {
		return environment.Inventory{
			Items:   []environment.Item{{ID: "npm:synthetic", Name: "synthetic", Environment: "wsl", Version: "1.0.0", Source: "npm:synthetic"}},
			Sources: []environment.SourceStatus{{Environment: "wsl", Source: "npm", Status: environment.Scanned}},
		}
	}
	scanPart = func(bool) environment.Inventory { return scanEnvironment() }
	runCommand = func(context.Context, string, []string, bool) error { return nil }
}
`

// buildPoints 建置帶有注入點的執行檔，不更動原始碼與工具鏈。
func buildPoints(t *testing.T, out string) {
	t.Helper()
	dir := t.TempDir()
	root, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		t.Fatal(err)
	}
	testlog := filepath.Join(strings.TrimSpace(string(root)), "src", "internal", "testlog")
	original := readFile(t, filepath.Join(testlog, "log.go"))
	const open = "func Open(name string) {\n"
	if strings.Count(original, open) != 1 {
		t.Fatal("標準庫的 testlog 已改變，須更新注入方式")
	}
	here, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	replace := map[string]string{}
	for path, text := range map[string]string{
		filepath.Join(testlog, "log.go"):      strings.Replace(original, open, open+"\treach(name)\n", 1),
		filepath.Join(testlog, "points.go"):   pointHook,
		filepath.Join(here, "points_seam.go"): pointSeams,
	} {
		replace[path] = filepath.Join(dir, filepath.Base(path))
		write(t, replace[path], text)
	}
	overlay, err := json.Marshal(map[string]any{"Replace": replace})
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "overlay.json"), string(overlay))
	if message, err := exec.Command("go", "build", "-buildvcs=false", "-overlay="+filepath.Join(dir, "overlay.json"), "-ldflags", trap.Flags(), "-o", out, ".").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, message)
	}
}

// pointFixture 是兩個記憶庫與各自的本機設定。乙的限制較嚴：同名專案、codex 與 claude 都已隔離。
type pointFixture struct {
	home, configA, configB string
	tightA                 string // 甲庫不變，只收緊授權
	idA, idB               string
	accept                 []string     // 採用甲庫待確認內容的參數
	active                 memory.Entry // 甲庫的一筆有效內容
	chat                   importedChat // 甲庫授權的對話，另有一個還沒有建立索引
}

func newPointFixture(t *testing.T) pointFixture {
	t.Helper()
	built := filepath.Join(t.TempDir(), "munin")
	buildPoints(t, built)
	resources := map[string]string{"munin": readFile(t, built)}
	for line := range strings.Lines(readFile(t, "../../release/package-files.txt")) {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			resources[line] = readFile(t, filepath.Join("..", "..", line))
		}
	}
	home, _ := settingsUser(t)
	f := pointFixture{home: home}
	for name, text := range resources {
		write(t, filepath.Join(home, ".munin", "app", name), text)
	}
	write(t, filepath.Join(home, ".claude", "settings.json"), "{}\n")
	write(t, filepath.Join(home, ".claude", "CLAUDE.md"), memory.GuidanceMarker+" -->\n<!-- munin:end -->\n")
	write(t, filepath.Join(home, ".codex", "config.toml"), "")
	write(t, filepath.Join(home, "決定.yaml"), "ignore: [\"npm:synthetic\"]\n")
	write(t, filepath.Join(home, "確認.yaml"), "install: {}\n")
	work := newProject(t, filepath.Join(home, "work"), "工作")
	gitIn(t, work, "init", "-q")

	config := filepath.Join(home, ".munin", "config.json")
	chats, imported := t.TempDir(), 0 // 放在家目錄以外，各次執行讀取同一份，識別與代號才會相同
	library := func(name, mark string) (id string) {
		os.Remove(config) // 已接入時不能直接改接，這裡代表使用者另行處理
		root := filepath.Join(home, name)
		memoryInit(t, exitOK, "--data-root", root, "--confirm")
		remember(t, exitOK, preference(mark+" 偏好", mark+" 正文。")...)
		candidate(t, mark+" 主題", "global")
		id = idIn(t, munin(t, exitOK, "project-update", "--dir", newProject(t, filepath.Join(home, "原處", name, "work"), mark), "--summary", mark+" 簡介"))
		munin(t, exitOK, "project-update", "--dir", newProject(t, filepath.Join(home, "原處", name, "其他"), mark), "--summary", mark+" 另一個專案")
		write(t, filepath.Join(root, "environment", "common", "requirements.yaml"), "version: 1\nitems: []\n")
		write(t, filepath.Join(root, "environment", "profiles", "pc.yaml"), "version: 1\nbase: common\nitems: []\n")
		write(t, filepath.Join(root, "environment", "profiles", "other.yaml"), "version: 1\nbase: common\nitems: []\n")
		imported += 2
		chat := importChat(t, filepath.Join(chats, name), imported, chats, mark+" 對話")
		claudeChat(t, filepath.Join(chats, name, "對話"), imported+1, chats, said{"user", "2026-01-03", mark + " 新對話"}) // 還沒有匯入
		if f.chat.id == "" {
			f.chat = chat
		}
		os.Remove(filepath.Join(root, "USER.md")) // 讓 memory-init 有缺項可補
		return id
	}
	extra := func() string {
		return strings.Replace(readFile(t, config), "{", `{
  "environment": {"mode": "layered", "profile": "pc"},
  "connected_accounts": {"`+filepath.Join(home, ".claude")+`": "claude/synthetic"},
  "keeper": {"enabled": false, "frequency": "balanced"},`, 1)
	}

	f.idA = library("記憶庫甲", "ONLY_A")
	settings(t, exitOK, set("notify_mode=instant")...)
	_, choices, _ := strings.Cut(munin(t, exitOK, "memory-pending"), "採用：munin memory-pending ")
	choice, _, _ := strings.Cut(choices, " --accept")
	f.accept = strings.Fields(choice)
	f.active = stored(t, filepath.Join(home, "記憶庫甲"), "active")[0]
	f.configA = extra()
	f.tightA = strings.Replace(f.configA, `"data_root"`, `"access_limits": {"ai:claude": "isolated", "ai:codex": "isolated"}, "data_root"`, 1)

	f.idB = library("記憶庫乙", onlyInB)
	settings(t, exitOK, set("notify_mode=quiet")...)
	munin(t, exitOK, "memory-access", "--limit", "project:"+f.idB+"=isolated", "--limit", "ai:codex=isolated", "--limit", "ai:claude=isolated")
	f.configB = extra()
	// Keeper 已停用，但兩個記憶庫都還留有這台設備啟用時的紀錄，查詢狀態會移除接入的那一份。
	munin(t, exitOK, "keeper-status", "--ai", "none", "--account", "none")
	var device struct{ ID string }
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(home, ".munin", "device.json"))), &device); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"記憶庫甲", "記憶庫乙"} {
		write(t, filepath.Join(home, name, "keeper-devices", device.ID+".json"), `{"enabled":true,"frequency":"balanced"}`)
	}
	os.Remove(filepath.Join(home, ".munin", "notices.json"))
	os.RemoveAll(filepath.Join(home, ".munin", "ephemeral-chats"))
	write(t, config, f.configA)
	return f
}

// enabled 讓 keeper-run 在甲庫啟用 Keeper，其他命令在停用時才會整理記憶庫中的啟用紀錄。
func (f pointFixture) enabled(args []string, config string) string {
	if args[0] != "keeper-run" || config == f.configB {
		return config
	}
	return strings.Replace(config, `"enabled": false`, `"enabled": true, "scheduler": "cron"`, 1)
}

// pointCommands 對照命令登記表，列出每個命令要注入的呼叫。空清單以外的命令都實際執行。
func pointCommands(f pointFixture) map[string][][]string {
	body := func(more ...string) []string {
		return append([]string{"--ai", "codex", "--project", "none", "--basis", "requested", "--kind", "preference", "--title", "新偏好", "--body", "新正文。"}, more...)
	}
	set := func(pairs ...string) []string {
		return append([]string{"--ai", "codex", "--project", "none"}, set(pairs...)...)
	}
	chat := []string{"--ai", "codex", "--project", "none"}
	with := func(more ...string) []string { return append(slices.Clone(chat), more...) }
	return map[string][][]string{
		"memory-read":    {nil, chat},
		"memory-check":   {with("偏好")},
		"memory-search":  {with("偏好"), with("--deep", "偏好")},
		"memory-pending": {chat, with(append(f.accept, "--accept")...), with(append(f.accept, "--discard")...)},
		"memory-write": {
			body("--scope", "global"), body("--scope", "project:"+f.idA),
			// 既有窗口：memory/write.go 的 add 以 FindProject 重新讀取設定，由 Ticket 04 處理。見 TestSwitchAtEveryPoint。
			body("--scope", "project:"+f.idB),
			with("--basis", "handoff", "--kind", "daily", "--scope", "global", "--title", "交接", "--body", "交接內容。"),
			with("--basis", "requested", "--id", f.active.ID, "--seen", f.active.Version(), "--body", "更正後的正文。"),
		},
		"memory-policy": {chat, with("--strategy", "manual"), with("--density", "full", "--layer", "local"), {"--ai", "codex", "--density", "full", "--layer", "project"}},
		"settings": {
			chat, set("write_density=full"), append(set("write_density=full"), "--layer", "local"),
			set("environment.mode=independent"), set("environment.mode=independent", "environment.profile=synthetic"), set("environment.profile=synthetic"),
			set("keeper=on"), set("keeper.frequency=low"), append(set("keeper.manager=this"), "--confirm"), set("update.mode=manual"),
			// 多項設定依套用的順序列出，見 stages。
			set("write_density=full", "notify_mode=quiet"),
			set("environment.mode=independent", "environment.profile=synthetic", "keeper.frequency=low", "update.mode=manual", "write_density=full", "notify_mode=quiet"),
		},
		"project-show": {{"--ai", "codex"}, {"--ai", "codex", "--project", f.idA}, {"--dir", filepath.Join(f.home, "原處", "記憶庫甲", "work")}},
		"project-update": {
			{"--ai", "codex", "--project", f.idA}, {"--project", f.idB}, {"--ai", "codex", "--new", "--summary", "新的專案"}, {"--new", "--progress", "新進度"},
			{"--ai", "codex", "--dir", filepath.Join(f.home, "原處", "記憶庫甲", "work")},
		},
		"memory-import": {chat, with("--hidden")},
		"memory-import-apply": {
			with(append([]string{"--item", f.chat.ref}, asPreference("global", "匯入的偏好", "匯入的正文。")...)...),
			with("--item", f.chat.ref, "--into", f.active.ID, "--seen", f.active.Version(), "--body", "更正後的正文。", "--correction"),
			with("--item", f.chat.ref, "--skip"), with("--item", f.chat.id, "--exclude"), with("--item", f.chat.id, "--scope", "domain:synthetic", "--confirm"),
		},
		"memory-import-source": {chat, with("--allow", "claude-sessions", "--path", f.chat.more, "--confirm"), with("--remove", f.chat.source)},
		"memory-history":       {with(f.chat.id)},
		// Ticket 07 的四個命令以同一個步驟取得鎖、授權與條目，寫入由封存與遺忘代表。復原與徹底刪除只注入查詢與預覽：
		// 實際放回需要先有復原紀錄，確認需要依家目錄計算的範圍代碼，這份固定的情境都沒有。
		"memory-archive": {with("--id", f.active.ID, "--seen", f.active.Version())},
		"memory-forget":  {with("--id", f.active.ID, "--seen", f.active.Version())},
		"memory-restore": {chat, with("--id", f.active.ID)},
		"memory-purge":   {with("--id", f.active.ID)},
		// Ticket 08：記憶庫已使用 Git、還沒有遠端，見 repository。
		"memory-sync":   {chat, with("--event", "end")},
		"notices":       {chat},
		"memory-access": {chat, {"--list"}, {"--limit", "account:codex/synthetic=isolated"}, {"--ephemeral", "read-write", "--confirm"}},

		"claude-session-start":  {nil},
		"claude-install":        {nil, {"--connect", "synthetic"}},
		"codex-install":         {nil, {"--connect", "synthetic"}},
		"keeper-run":            {{"--scheduler", "cron"}},
		"keeper-status":         {nil, chat},
		"keeper-done":           {{"tool-inventory"}, with("memory-dedupe")},
		"memory-init":           {nil},
		"requirement-backup":    {nil, {"--apply", filepath.Join(f.home, "決定.yaml")}, {"--apply", filepath.Join(f.home, "決定.yaml"), "--profile", "synthetic"}},
		"requirement-setup":     {nil, {"--apply", filepath.Join(f.home, "確認.yaml")}, {"--apply", filepath.Join(f.home, "確認.yaml"), "--profile", "other"}},
		"release-build":         {nil},
		"release-check-source":  {nil},
		"release-check-package": {nil},
		"update":                {{"--auto"}},
		"version":               {nil},
	}
}

// pointResult 是一次執行的結果。
type pointResult struct {
	code       int
	out        string
	a, b       map[string]string
	config     string
	left       string   // 切換當時的甲庫設定，沒有切換時為空字串
	told       string   // 已告知的通知與匯入紀錄
	points     []string // 依序經過的時點
	notReached bool     // 執行期間沒有切換
	held       []string // 依序取得設定的鎖與寫入設定、環境清單，見 guarded
}

// pointHome 是一個工作者自己的家目錄，每次執行前還原成 f 的內容。
type pointHome struct {
	f       pointFixture
	home    string
	git     string
	initial map[string]string
	prepare func() // 還原成初始內容以後、執行以前呼叫，可為 nil
}

// onlyGit 回傳只有 git 的目錄，作為命令的 PATH。
func onlyGit(t *testing.T) string {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("需要 git")
	}
	bin := t.TempDir()
	if err := os.Symlink(git, filepath.Join(bin, "git")); err != nil {
		t.Fatal(err)
	}
	return bin
}

// homes 回傳建立工作者家目錄的函式。命令不會變更的部分只寫入一次。
func (f pointFixture) homes(t *testing.T, bin string) func() *pointHome {
	initial := snapshot(t, f.home)
	fixed := map[string]string{}
	for name, text := range initial {
		if strings.HasPrefix(name, "work/") || strings.HasPrefix(name, ".munin/app/") || strings.HasPrefix(name, "原處/") {
			fixed[name] = text
			delete(initial, name)
		}
	}
	return func() *pointHome {
		h := &pointHome{f: f, home: t.TempDir(), git: bin, initial: initial}
		for name, text := range fixed {
			if path := filepath.Join(h.home, filepath.FromSlash(name)); strings.HasSuffix(name, "/") {
				os.MkdirAll(path, 0o700)
			} else {
				write(t, path, h.local(text))
			}
		}
		if err := os.Chmod(filepath.Join(h.home, ".munin", "app", "munin"), 0o700); err != nil {
			t.Fatal(err)
		}
		return h
	}
}

func (h *pointHome) local(text string) string { return strings.ReplaceAll(text, h.f.home, h.home) }

func (h *pointHome) run(t *testing.T, args []string, start, next string, at int) (r pointResult) {
	for _, name := range []string{"記憶庫甲", "記憶庫乙", ".claude", ".codex"} {
		os.RemoveAll(filepath.Join(h.home, name))
	}
	entries, _ := os.ReadDir(filepath.Join(h.home, ".munin"))
	for _, entry := range entries {
		if entry.Name() != "app" {
			os.RemoveAll(filepath.Join(h.home, ".munin", entry.Name()))
		}
	}
	for name, text := range h.initial {
		path := filepath.Join(h.home, filepath.FromSlash(name))
		if strings.HasSuffix(name, "/") {
			if err := os.MkdirAll(path, 0o700); err != nil {
				t.Error(err)
			}
			continue
		}
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte(h.local(text)), 0o600)); err != nil {
			t.Error(err)
		}
	}
	start, next = h.f.enabled(args, start), h.f.enabled(args, next)
	config, swap, log := filepath.Join(h.home, ".munin", "config.json"), filepath.Join(h.home, "next"), filepath.Join(h.home, "log")
	left, held := filepath.Join(h.home, "left"), filepath.Join(h.home, "held")
	os.Remove(log)
	os.Remove(left)
	os.Remove(held)
	if err := errors.Join(os.WriteFile(config, []byte(h.local(start)), 0o600), os.WriteFile(swap, []byte(h.local(next)), 0o600)); err != nil {
		t.Error(err)
	}
	if args[0] == "memory-sync" {
		h.repository(t)
	}
	if h.prepare != nil {
		h.prepare()
	}
	local := make([]string, len(args))
	for i, arg := range args {
		local[i] = h.local(arg)
	}
	cmd := exec.Command(filepath.Join(h.home, ".munin", "app", "munin"), local...)
	cmd.Dir = filepath.Join(h.home, "work")
	if slices.Contains(args, "project") { // 專案層的偏好須在甲庫已登記的專案內設定
		cmd.Dir = filepath.Join(h.home, "原處", "記憶庫甲", "work")
	}
	cmd.Env = []string{"HOME=" + h.home, "PATH=" + h.git, "TMPDIR=" + h.home, memory.EphemeralEnv + "=0", "POINT_CONFIG=" + config, "POINT_NEXT=" + swap, "POINT_LEFT=" + left, "POINT_LOG=" + log, "POINT_HELD=" + held,
		"POINT_A=" + filepath.Join(h.home, "記憶庫甲"), "POINT_B=" + filepath.Join(h.home, "記憶庫乙")}
	if at > 0 {
		cmd.Env = append(cmd.Env, "POINT_AT="+strconv.Itoa(at))
	}
	if args[0] == "claude-session-start" {
		cmd.Env = append(cmd.Env, "CLAUDECODE=1", "CLAUDE_CODE_SESSION_ID=synthetic")
	}
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil {
		t.Error(err)
		return r
	}
	r.code, r.out = cmd.ProcessState.ExitCode(), string(out)
	r.a, r.b = snapshot(t, filepath.Join(h.home, "記憶庫甲")), snapshot(t, filepath.Join(h.home, "記憶庫乙"))
	if args[0] == "memory-sync" {
		r.a = h.versions(t, r.a)
	}
	read := func(path string) string {
		data, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Error(err)
		}
		return string(data)
	}
	r.config, r.left, r.told = read(config), read(left), read(filepath.Join(h.home, ".munin", "notices.json"))+read(filepath.Join(h.home, ".munin", "import-record.json"))
	r.points = strings.Split(strings.TrimSuffix(read(log), "\n"), "\n")
	if r.points[0] == "" {
		r.points = nil
	}
	r.held = strings.Split(strings.TrimSuffix(read(held), "\n"), "\n")
	for _, line := range r.held {
		if strings.HasPrefix(line, "沒有") {
			t.Errorf("munin %v 寫入時%s", args, line)
		}
	}
	_, err = os.Stat(swap)
	r.notReached = err == nil
	return r
}

// repository 讓甲庫已由這台設備使用 Git，還沒有任何提交。
func (h *pointHome) repository(t *testing.T) {
	library := filepath.Join(h.home, "記憶庫甲")
	var device struct{ ID string }
	err := json.Unmarshal([]byte(h.initial[".munin/device.json"]), &device)
	err = errors.Join(err, os.MkdirAll(library, 0o700), exec.Command(filepath.Join(h.git, "git"), "-C", library, "-c", "init.defaultBranch=main", "init", "-q", "--template=").Run(),
		os.WriteFile(filepath.Join(library, ".git", "munin-executor"), []byte(device.ID+"\n"), 0o600))
	if err != nil {
		t.Error(err)
	}
}

// versions 把 .git 的檔案換成其中保存的版本。提交代號含有時間，每次執行都不同，因此比較各分支、每個提交的完整內容與訊息、
// 設定與執行者。沒有被任何分支引用的物件不是版本，不列入。
func (h *pointHome) versions(t *testing.T, files map[string]string) map[string]string {
	library := filepath.Join(h.home, "記憶庫甲")
	maps.DeleteFunc(files, func(name, _ string) bool {
		return strings.HasPrefix(name, ".git/") && name != ".git/config" && name != ".git/HEAD" && name != ".git/munin-executor"
	})
	log, err := exec.Command(filepath.Join(h.git, "git"), "-C", library, "log", "--all", "--format=%T %D %B").CombinedOutput()
	if err != nil {
		t.Errorf("%v\n%s", err, log)
	}
	files["版本"] = string(log)
	return files
}

// difference 找出兩份檔案第一個不同之處，相同時為空字串。
func difference(want, got map[string]string) string {
	for _, name := range slices.Sorted(maps.Keys(want)) {
		if text, ok := got[name]; !ok {
			return "少了 " + name
		} else if text != want[name] {
			return name + " 內容不同"
		}
	}
	for _, name := range slices.Sorted(maps.Keys(got)) {
		if _, ok := want[name]; !ok {
			return "多了 " + name
		}
	}
	return ""
}

// wrong 說明切換後的結果為何不成立，成立時為空字串。whole 是全程使用甲庫的結果，next 是換上的設定。
// 成立的結果只有以下幾種，每一種都逐位元組比較。乙庫與換上的設定在任何一種都不變。
//   - 與全程使用甲庫相同，切換當時的設定也已是它的最後結果。只收緊授權時另有一種，見 merging。
//   - 以非 0 停止，甲庫、切換當時的設定與通知紀錄都與執行前相同。
//   - states 中的一種，見 stages。
//
// 第一次讀取設定以前就切換時，命令從一開始就使用換上的設定，不經過這裡，結果須與全程使用它相同。
func (r pointResult) wrong(before, whole pointResult, states []pointResult, next string, hidden ...string) (problem string, partial bool) {
	if d := difference(before.b, r.b); d != "" {
		return "改變了乙庫：" + d, false
	}
	if r.config != next {
		return "改變了切換後的設定", false
	}
	for _, text := range hidden {
		if strings.Contains(r.out, text) {
			return "輸出含有乙庫的 " + text, false
		}
	}
	sameA := difference(whole.a, r.a)
	if r.code == whole.code && r.out == whole.out && sameA == "" && r.told == whole.told {
		if r.left != whole.config {
			return "結果與全程使用甲庫相同，但切換當時的甲庫設定不同", false
		}
		return "", false
	}
	for _, s := range states {
		if r.code == s.code && r.out == s.out && r.left == s.left && r.told == s.told && difference(s.a, r.a) == "" {
			return "", true
		}
	}
	if r.code == 0 {
		return "結束碼 0，但結果與全程使用甲庫不同" + sameA, false
	}
	if d := difference(before.a, r.a); d != "" {
		return fmt.Sprintf("以 %d 停止，但改變了甲庫：%s", r.code, d), false
	}
	if r.left != before.config {
		return fmt.Sprintf("以 %d 停止，但已改變甲庫的設定", r.code), false
	}
	if r.told != before.told {
		return "停止後通知或匯入紀錄已改變", false
	}
	return "", false
}

// merging 是改寫與對話無關的設定、並在鎖內依最新的一份合併的命令。收緊落在改寫以前時，
// 結果與全程使用甲庫相同，切換當時的設定仍是執行前的一份，最後的設定須逐位元組等於一開始就已收緊時的結果。
var merging = []string{"claude-install", "codex-install", "requirement-backup", "requirement-setup"}

var periodTime = regexp.MustCompile(`("(?:from|to)": )"([^"]*)"`)

// sameConfig 比較兩份設定。memory-access 在 access_periods 記下執行的時間，兩次執行可能跨秒，因此只忽略其中合法的時間值，
// 欄位名稱、有沒有這個欄位與其他位元組都須相同。
func sameConfig(a, b string) bool {
	plain := func(text string) string {
		var config struct {
			Periods json.RawMessage `json:"access_periods"`
		}
		if json.Unmarshal([]byte(text), &config) != nil || len(config.Periods) == 0 {
			return text
		}
		return strings.Replace(text, string(config.Periods), periodTime.ReplaceAllStringFunc(string(config.Periods), func(field string) string {
			m := periodTime.FindStringSubmatch(field)
			if _, err := time.Parse(time.RFC3339, m[2]); err != nil {
				return field
			}
			return m[1] + "時間"
		}), 1)
	}
	return plain(a) == plain(b)
}

func TestSameConfigIgnoresOnlyPeriodTimes(t *testing.T) {
	const config = `{
  "access_periods": [
    {
      "target": "ai:claude",
      "from": "2026-01-01T00:00:00Z"
    }
  ],
  "other": {
    "from": "2026-01-01T00:00:00Z"
  }
}`
	for change, same := range map[[2]string]bool{
		{"01T00:00:00Z\"\n    }", "02T03:04:05Z\"\n    }"}:                                         true,
		{`"from": "2026-01-01T00:00:00Z"` + "\n    }", `"to": "2026-01-01T00:00:00Z"` + "\n    }"}: false,
		{`"from": "2026-01-01T00:00:00Z"` + "\n    }", `"from": "昨天"` + "\n    }"}:                 false,
		{"\"ai:claude\",\n      \"from\": \"2026-01-01T00:00:00Z\"", `"ai:claude"`}:                false,
		{"01T00:00:00Z\"\n  }", "02T00:00:00Z\"\n  }"}:                                             false,
		{"ai:claude", "ai:codex"}: false,
	} {
		changed := strings.Replace(config, change[0], change[1], 1)
		if changed == config || sameConfig(config, changed) != same {
			t.Errorf("改為 %q 時是否相同應為 %v：\n%s", change[1], same, changed)
		}
	}
}

// temporary 是改寫記憶以前先寫好的暫存檔。
var temporary = regexp.MustCompile(`\.md\.\d+$`)

// stopReasons 是套用設定時因切換而停止的原因。
var stopReasons = []string{
	"受限：接入的記憶庫已改變，請重新執行",
	"受限：接入的記憶庫或授權設定已改變，請重新執行",
	"受限：本機設定在處理期間已被改寫，未變更，請重新執行",
}

// stages 列出由多個先後完成的操作組成的命令，停在兩個操作之間時的完整狀態，包含輸出、結束碼、甲庫、設定與通知紀錄。
//   - 啟動訊息先後執行 memory-read 與 notices。背景已完整輸出，通知沒有送出、沒有記為已告知，也沒有其他變更。
//     結束碼仍為 0，Hook 才不會讓對話失去背景，通知下次會再列出。
//   - settings 一次設定多項時，第 1 到 j 項已套用，其餘沒有，並以 1 結束說明停在哪一項與原因。
//     甲庫與設定須等於只設定前 j 項的結果，因此由實際執行取得，j 由 1 到總數減 1。都沒有套用時屬於 wrong 的停止。
//   - memory-import-apply 新增或以 --into 保存時，先保存條目，再另外取得記憶庫的鎖更新這台電腦的匯入紀錄。
//     兩者之間改接時，條目已完整保存，匯入紀錄不變，輸出必須說明紀錄未能更新。其他呼叫只有一次寫入，沒有部分完成。
//   - keeper-run 先更新這台設備的啟用紀錄，再逐項執行維護工作，每一項各自取得授權。匯入中途改變時整項不寫入，
//     以 1 結束並記為失敗，下次喚醒重做。工作摘要只比對、不寫入，在匯入完成以後才改變時，已匯入的內容保留。
func (h *pointHome) stages(t *testing.T, args []string, before, whole pointResult) (states []pointResult) {
	switch args[0] {
	case "claude-session-start":
		background, _, found := strings.Cut(whole.out, "需要告知使用者：")
		if !found {
			t.Errorf("啟動訊息沒有通知：\n%s", whole.out)
			return nil
		}
		return []pointResult{{code: exitOK, out: background, a: before.a, left: before.config, told: before.told}}
	case "memory-import-apply":
		if !slices.Contains(args, "--kind") && !slices.Contains(args, "--into") {
			return nil // 不保存條目，只有一次寫入
		}
		remote := regexp.MustCompile(`(?m)^遠端：.*\n`)
		if len(remote.FindAllString(whole.out, -1)) != 1 {
			t.Errorf("找不到加上說明的位置：\n%s", whole.out)
			return nil
		}
		out := remote.ReplaceAllString(whole.out, "${0}注意：內容已處理，但匯入紀錄未能更新，下次可能再列出這一項\n")
		return []pointResult{{code: whole.code, out: out, a: whole.a, left: whole.config, told: before.told}}
	case "keeper-run":
		recorded := maps.Clone(before.a)
		for name, text := range whole.a {
			if strings.HasPrefix(name, "keeper-devices/") {
				recorded[name] = text
			}
		}
		stopped := func(failed string, a map[string]string, told string) pointResult {
			return pointResult{code: exitFailed, out: "部分維護工作未完成（" + failed + "），請執行 munin keeper-status 查看\n", a: a, left: whole.config, told: told}
		}
		return []pointResult{
			stopped("history-index：auth", recorded, before.told),
			stopped("history-index：auth、progress-summary：auth", recorded, before.told),
			stopped("progress-summary：auth", whole.a, whole.told),
		}
	case "settings":
		first := slices.Index(args, "--set")
		if first < 0 {
			return nil
		}
		var steps [][]string // 同一個模組的設定一次套用
		module := func(pair string) string {
			key, _, _ := strings.Cut(pair, "=")
			if name, _, ok := strings.Cut(key, "."); ok {
				return name
			}
			return key
		}
		for _, pair := range args[first:] {
			if n := len(steps); !strings.Contains(pair, "=") {
				continue // --set、--layer 與 --confirm
			} else if n > 0 && module(steps[n-1][0]) == module(pair) {
				steps[n-1] = append(steps[n-1], pair)
			} else {
				steps = append(steps, []string{pair})
			}
		}
		for j := 1; j < len(steps); j++ {
			done := h.run(t, append(slices.Clone(args[:first]), set(slices.Concat(steps[:j]...)...)...), h.f.configA, h.f.configB, 0)
			head, ok := strings.CutSuffix(done.out, "以上為套用後重新讀取的結果，未列出的設定沒有變更。\n")
			if !ok || done.code != exitOK {
				t.Errorf("只設定前 %d 項時沒有完成：\n%s", j, done.out)
				return nil
			}
			var keys []string
			for _, pair := range steps[j] {
				key, _, _ := strings.Cut(pair, "=")
				keys = append(keys, key)
			}
			rest := ""
			if n := len(slices.Concat(steps[j+1:]...)); n > 0 {
				rest = fmt.Sprintf("另有 %d 項尚未處理，沒有變更\n", n)
			}
			for _, reason := range stopReasons {
				states = append(states, pointResult{code: exitFailed, a: done.a, left: done.config, told: done.told,
					out: head + "未完成：" + strings.Join(keys, "、") + "\n原因：" + reason + "\n" + rest})
			}
		}
	}
	return states
}

// knownWindows 是已確認的提交點問題，都在 memory/write.go，由 Ticket 04 處理，這裡只標明、不當成已解決。
//   - 授權以後、寫入以前收緊授權，memory-write 與 memory-pending 的 --accept、--discard 仍會寫入並以 0 結束。結果與收緊前完成時相同，逐時點測試因此不能分辨，
//     只計算收緊以後才開始寫入的次數並列在紀錄中。
//   - add 以 FindProject 重新讀取設定。命令沿用同一份設定時不受影響，所以指定乙庫專案的 memory-write 在這裡同樣要求成立，
//     直接呼叫 memory.Remember 的程式仍有這個窗口。
const knownWindows = "已知項目，由 Ticket 04 在 memory/write.go 處理"

// 判準本身：切換當時的甲庫設定不是預期的一份時，完整成功、部分完成與停止都不能接受。
func TestPointResultComparesConfig(t *testing.T) {
	const next = "乙庫的設定"
	before, whole := pointResult{config: "執行前"}, pointResult{config: "執行後", out: "完成"}
	stage := pointResult{code: exitFailed, out: "部分完成", left: "前一項"}
	for name, r := range map[string]pointResult{
		"執行後": {out: whole.out}, "前一項": {code: exitFailed, out: stage.out}, "執行前": {code: exitFailed, out: "停止"},
	} {
		for _, left := range []string{"執行前", "前一項", "執行後", "其他內容"} {
			r.left, r.config = left, next
			if problem, _ := r.wrong(before, whole, []pointResult{stage}, next); (problem == "") != (left == name || left == before.config && r.code != exitOK) {
				t.Errorf("預期 %s，實際 %s：%q", name, left, problem)
			}
		}
	}
}

// 判準本身：匯入紀錄沒有更新卻保留完整成功的輸出，不論哪一種呼叫都不能接受。
func TestPointResultComparesImportRecord(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("時點以 Unix 的系統呼叫記錄")
	}
	f := newPointFixture(t)
	h := f.homes(t, onlyGit(t))()
	calls := pointCommands(f)["memory-import-apply"]
	if len(calls) != 5 {
		t.Errorf("應涵蓋保存、--into、--skip、--exclude 與 --scope：%q", calls)
	}
	for _, args := range calls {
		args = append([]string{"memory-import-apply"}, args...)
		before := pointResult{config: h.local(f.configA), told: h.local(h.initial[".munin/import-record.json"])}
		whole := h.run(t, args, f.configA, f.configB, 0)
		before.b = whole.b
		if whole.told == before.told {
			t.Fatalf("munin %v 沒有更新匯入紀錄：\n%s", args, whole.out)
		}
		states := h.stages(t, args, before, whole)
		if saves := slices.Contains(args, "--kind") || slices.Contains(args, "--into"); saves != (len(states) == 1) {
			t.Errorf("munin %v 有 %d 種部分完成", args, len(states))
		}
		fake := whole
		fake.config, fake.left, fake.told = h.local(f.configB), whole.config, before.told
		for name, code := range map[string]int{"成功": whole.code, "結束碼 0": exitOK} {
			fake.code = code
			if problem, _ := fake.wrong(before, whole, states, fake.config); problem == "" {
				t.Errorf("munin %v 沒有更新匯入紀錄，以%s結束仍被接受：\n%s", args, name, whole.out)
			}
		}
	}
}

// 每個命令在讀取設定、開啟記憶庫內的檔案或呼叫 git 的每一個時點都可能遇到改接記憶庫。
// 逐一在第 k 個時點換成乙庫的設定，再逐一換成只收緊授權的設定，k 由 1 到命令實際經過的次數，結果都要符合 wrong 的說明。
// 尚未解決的部分見 knownWindows。
func TestSwitchAtEveryPoint(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("時點以 Unix 的系統呼叫記錄")
	}
	f := newPointFixture(t)
	bin := onlyGit(t)
	table := pointCommands(f)
	for _, name := range slices.Sorted(maps.Keys(commands)) {
		if _, ok := table[name]; !ok {
			t.Errorf("命令 %s 沒有列入 pointCommands", name)
		}
	}

	newHome := f.homes(t, bin)
	jobs := make(chan []string)
	var wait sync.WaitGroup
	var lock sync.Mutex
	total := 0
	for range 2 {
		h := newHome()
		initial := h.initial
		wait.Go(func() {
			for args := range jobs {
				before := pointResult{a: map[string]string{}, b: map[string]string{}}
				for name, text := range initial {
					if rest, ok := strings.CutPrefix(name, "記憶庫甲/"); ok && rest != "" {
						before.a[rest] = h.local(text)
					} else if rest, ok := strings.CutPrefix(name, "記憶庫乙/"); ok && rest != "" {
						before.b[rest] = h.local(text)
					}
				}
				if args[0] == "memory-sync" {
					h.repository(t)
					maps.Copy(before.a, h.versions(t, snapshot(t, filepath.Join(h.home, "記憶庫甲"))))
				}
				config := filepath.Join(h.home, ".munin", "config.json")
				before.config, before.told = h.local(f.enabled(args, f.configA)), h.local(initial[".munin/import-record.json"])
				tightA := h.local(f.enabled(args, f.tightA))
				whole, other := h.run(t, args, f.configA, f.configB, 0), h.run(t, args, f.configB, f.configB, 0)
				if d := difference(before.b, whole.b); d != "" || strings.Contains(whole.out, onlyInB) {
					t.Errorf("munin %v 全程使用甲庫時碰到乙庫：%s\n%s", args, d, whole.out)
				}
				states := h.stages(t, args, before, whole)
				var failures []string
				partial, known := 0, 0
				for k, point := range whole.points {
					r := h.run(t, args, f.configA, f.configB, k+1)
					hidden := []string{onlyInB, "記憶庫乙", f.idB}
					if slices.Contains(args, f.idB) || slices.Contains(args, "project:"+f.idB) { // 說明會引用輸入
						hidden = hidden[:2]
					}
					problem, stage := r.wrong(before, whole, states, h.local(f.configB), hidden...)
					if !slices.Contains(whole.points[:k], config) {
						problem = ""
						if d := difference(other.a, r.a) + difference(other.b, r.b); d != "" || r.code != other.code || r.out != other.out || !sameConfig(r.config, other.config) || r.told != other.told {
							problem = "一開始就接入乙庫，結果卻與全程使用乙庫不同" + d
						}
					}
					if problem == "" && stage {
						partial++
					}
					if r.notReached {
						problem = "沒有經過這個時點，兩次執行的順序不同"
					}
					if problem != "" {
						failures = append(failures, fmt.Sprintf("  第 %d 個時點（%s）%s，結束碼 %d", k+1, strings.TrimPrefix(point, h.home+"/"), problem, r.code))
						if len(failures) < 3 || len(failures)%25 == 0 {
							t.Logf("第 %d 個時點的輸出：\n%s", k+1, r.out)
						}
					}
				}
				// 只收緊授權時，同樣要沿用取得授權時的一份，或停止且沒有變更。
				tight := h.run(t, args, f.tightA, f.tightA, 0)
				if args[0] == "keeper-run" { // 收緊落在更新啟用紀錄之後、匯入開始以前時，匯入完全依收緊後的授權執行
					started := tight
					started.left = before.config
					states = append(states, started)
				}
				for k, point := range whole.points {
					r := h.run(t, args, f.configA, f.tightA, k+1)
					same := r.code == tight.code && r.out == tight.out && sameConfig(r.config, tight.config) && r.told == tight.told && difference(tight.a, r.a) == ""
					problem, stage := r.wrong(before, whole, states, tightA)
					if slices.Contains(merging, args[0]) && r.left == before.config && r.config == tight.config && tight.config != tightA {
						merged := r
						merged.left, merged.config = whole.config, tightA
						problem, stage = merged.wrong(before, whole, states, tightA)
					}
					if !slices.Contains(whole.points[:k], config) {
						if problem = ""; !same {
							problem = "一開始就已收緊，結果卻不同"
						}
					}
					if r.notReached {
						problem = "沒有經過這個時點，兩次執行的順序不同"
					}
					if problem == "" && stage {
						partial++
					}
					// 目標檔的暫存檔在切換以後才建立，表示收緊時還沒有寫入。
					if (args[0] == "memory-write" || args[0] == "memory-pending") && r.code == exitOK && slices.ContainsFunc(r.points[k:], temporary.MatchString) {
						known++
					}
					if problem != "" {
						failures = append(failures, fmt.Sprintf("  收緊授權，第 %d 個時點（%s）%s，結束碼 %d", k+1, strings.TrimPrefix(point, h.home+"/"), problem, r.code))
						if len(failures) < 3 || len(failures)%25 == 0 {
							t.Logf("第 %d 個時點的輸出：\n%s", k+1, r.out)
						}
					}
				}
				lock.Lock()
				total += len(whole.points)
				lock.Unlock()
				t.Logf("munin %v：%d 個時點，全程使用甲庫的結束碼 %d", args, len(whole.points), whole.code)
				if partial > 0 {
					t.Logf("munin %v：其中 %d 次屬於 stages 列出的部分完成", args, partial)
				}
				if known > 0 {
					t.Logf("munin %v：有 %d 個時點在收緊授權後仍寫入。%s", args, known, knownWindows)
				}
				if len(failures) > 0 {
					t.Errorf("munin %v 有 %d 個時點不成立：\n%s", args, len(failures), strings.Join(failures, "\n"))
				}
			}
		})
	}
	for _, name := range slices.Sorted(maps.Keys(table)) {
		for _, args := range table[name] {
			jobs <- append([]string{name}, args...)
		}
	}
	close(jobs)
	wait.Wait()
	t.Logf("共 %d 個時點", total)
}
