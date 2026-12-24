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
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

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

func reach(name string) {
	config, _ := syscall.Getenv("POINT_CONFIG")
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
	f.tightA = strings.Replace(f.configA, `"data_root"`, `"access_limits": {"ai:codex": "isolated"}, "data_root"`, 1)

	f.idB = library("記憶庫乙", onlyInB)
	settings(t, exitOK, set("notify_mode=quiet")...)
	munin(t, exitOK, "memory-access", "--limit", "project:"+f.idB+"=isolated", "--limit", "ai:codex=isolated", "--limit", "ai:claude=isolated")
	f.configB = extra()
	// Keeper 已停用，但乙庫還留有這台設備啟用時的紀錄，查詢狀態會移除它。
	munin(t, exitOK, "keeper-status")
	var device struct{ ID string }
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(home, ".munin", "device.json"))), &device); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(home, "記憶庫乙", "keeper-devices", device.ID+".json"), `{"enabled":true,"frequency":"balanced"}`)
	os.Remove(filepath.Join(home, ".munin", "notices.json"))
	os.RemoveAll(filepath.Join(home, ".munin", "ephemeral-chats"))
	write(t, config, f.configA)
	return f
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
			set("write_density=full", "notify_mode=quiet"),
		},
		"project-show": {{"--ai", "codex"}, {"--ai", "codex", "--project", f.idA}, {"--dir", filepath.Join(f.home, "原處", "記憶庫甲", "work")}},
		"project-update": {
			{"--ai", "codex", "--project", f.idA}, {"--project", f.idB}, {"--ai", "codex", "--new", "--summary", "新的專案"}, {"--new", "--progress", "新進度"},
			{"--ai", "codex", "--dir", filepath.Join(f.home, "原處", "記憶庫甲", "work")},
		},
		"notices":       {chat},
		"memory-access": {chat, {"--list"}, {"--limit", "account:codex/synthetic=isolated"}, {"--ephemeral", "read-write", "--confirm"}},

		"claude-session-start":  {nil},
		"claude-install":        {nil, {"--connect", "synthetic"}},
		"codex-install":         {nil, {"--connect", "synthetic"}},
		"keeper-run":            {{"--scheduler", "cron"}},
		"keeper-status":         {nil},
		"keeper-done":           {{"tool-inventory"}},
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
	told       string   // 已告知的通知紀錄
	points     []string // 依序經過的時點
	notReached bool     // 執行期間沒有切換
}

// pointHome 是一個工作者自己的家目錄，每次執行前還原成 f 的內容。
type pointHome struct {
	f       pointFixture
	home    string
	git     string
	initial map[string]string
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
	if args[0] == "keeper-run" && start == h.f.configA { // 其他命令在停用時才會整理記憶庫中的啟用紀錄
		start = strings.Replace(start, `"enabled": false`, `"enabled": true, "scheduler": "cron"`, 1)
	}
	config, swap, log := filepath.Join(h.home, ".munin", "config.json"), filepath.Join(h.home, "next"), filepath.Join(h.home, "log")
	os.Remove(log)
	if err := errors.Join(os.WriteFile(config, []byte(h.local(start)), 0o600), os.WriteFile(swap, []byte(h.local(next)), 0o600)); err != nil {
		t.Error(err)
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
	cmd.Env = []string{"HOME=" + h.home, "PATH=" + h.git, "TMPDIR=" + h.home, memory.EphemeralEnv + "=0", "POINT_CONFIG=" + config, "POINT_NEXT=" + swap, "POINT_LOG=" + log,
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
	read := func(path string) string {
		data, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Error(err)
		}
		return string(data)
	}
	r.config, r.told = read(config), read(filepath.Join(h.home, ".munin", "notices.json"))
	r.points = strings.Split(strings.TrimSuffix(read(log), "\n"), "\n")
	if r.points[0] == "" {
		r.points = nil
	}
	_, err = os.Stat(swap)
	r.notReached = err == nil
	return r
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

// wrong 說明切換後的結果為何不成立，成立時為空字串。whole 是全程使用甲庫的結果，setB 是換上的設定。
// 只有兩種成立的結果：與全程使用甲庫相同，或以非 0 停止且兩邊都沒有變更。乙庫與它的設定在兩種結果中都不變。
// 第一次讀取設定以前就切換時，命令從一開始就接入乙庫，不經過這裡，結果須與全程使用乙庫相同。
func (r pointResult) wrong(before, whole pointResult, setB string, hidden ...string) string {
	if d := difference(before.b, r.b); d != "" {
		return "改變了乙庫：" + d
	}
	if r.config != setB {
		return "改變了切換後的設定"
	}
	for _, text := range hidden {
		if strings.Contains(r.out, text) {
			return "輸出含有乙庫的 " + text
		}
	}
	sameA := difference(whole.a, r.a)
	if r.code == whole.code && r.out == whole.out && sameA == "" && r.told == whole.told {
		return ""
	}
	if r.code == 0 {
		return "結束碼 0，但結果與全程使用甲庫不同" + sameA
	}
	if d := difference(before.a, r.a); d != "" {
		return fmt.Sprintf("以 %d 停止，但改變了甲庫：%s", r.code, d)
	}
	if r.told != before.told {
		return "停止後仍留下通知紀錄"
	}
	return ""
}

// partial 是一個命令包含多個先後完成的操作時，已知會停在兩個操作之間的兩種情況。各操作自己仍符合 wrong 的說明，乙庫與切換後的設定都不變。
//   - 啟動訊息先後執行 memory-read 與 notices。背景已完整取自甲庫、只有通知停止時，結束碼仍為 0，Hook 才不會讓對話失去背景。通知沒有記為已告知，下次會再列出。
//   - 一次以 settings 設定多項時，不經過鎖的改寫落在兩項之間。已套用的留在甲庫，其他項目不寫入，並以 1 結束說明未完成的項目。
func (r pointResult) partial(args []string, before, whole pointResult, config string) bool {
	if difference(before.b, r.b) != "" || r.config != config || r.told != before.told {
		return false
	}
	switch args[0] {
	case "claude-session-start":
		background, _, _ := strings.Cut(whole.out, "需要告知使用者：")
		return r.code == exitOK && r.out == background && difference(before.a, r.a) == ""
	case "settings":
		return r.code == exitFailed && strings.Contains(r.out, "write_density = full") && strings.Contains(r.out, "未完成：notify_mode")
	}
	return false
}

// 每個命令在讀取設定、開啟記憶庫內的檔案或呼叫 git 的每一個時點都可能遇到改接記憶庫。
// 逐一在第 k 個時點換成乙庫的設定，k 由 1 到命令實際經過的次數，結果都要符合 wrong 的說明。
//
// memory-write 指定只存在於乙庫的專案時，memory/write.go 的 add 仍會重新讀取設定（既有窗口，由 Ticket 04 處理）。
// 命令沿用同一份設定後不再受影響，因此這裡同樣要求成立。直接呼叫 memory.Remember 的程式仍有這個窗口。
func TestSwitchAtEveryPoint(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("時點以 Unix 的系統呼叫記錄")
	}
	f := newPointFixture(t)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("需要 git")
	}
	bin := t.TempDir()
	if err := os.Symlink(git, filepath.Join(bin, "git")); err != nil {
		t.Fatal(err)
	}
	table := pointCommands(f)
	for _, name := range slices.Sorted(maps.Keys(commands)) {
		if _, ok := table[name]; !ok {
			t.Errorf("命令 %s 沒有列入 pointCommands", name)
		}
	}

	initial := snapshot(t, f.home)
	fixed := map[string]string{} // 命令不會變更的部分
	for name, text := range initial {
		if strings.HasPrefix(name, "work/") || strings.HasPrefix(name, ".munin/app/") || strings.HasPrefix(name, "原處/") {
			fixed[name] = text
			delete(initial, name)
		}
	}
	jobs := make(chan []string)
	var wait sync.WaitGroup
	var lock sync.Mutex
	total := 0
	for range 2 {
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
				config := filepath.Join(h.home, ".munin", "config.json")
				whole, other := h.run(t, args, f.configA, f.configB, 0), h.run(t, args, f.configB, f.configB, 0)
				if d := difference(before.b, whole.b); d != "" || strings.Contains(whole.out, onlyInB) {
					t.Errorf("munin %v 全程使用甲庫時碰到乙庫：%s\n%s", args, d, whole.out)
				}
				var failures []string
				partial := 0
				for k, point := range whole.points {
					r := h.run(t, args, f.configA, f.configB, k+1)
					hidden := []string{onlyInB, "記憶庫乙", f.idB}
					if slices.Contains(args, f.idB) || slices.Contains(args, "project:"+f.idB) { // 說明會引用輸入
						hidden = hidden[:2]
					}
					problem := r.wrong(before, whole, h.local(f.configB), hidden...)
					if !slices.Contains(whole.points[:k], config) {
						problem = ""
						if d := difference(other.a, r.a) + difference(other.b, r.b); d != "" || r.code != other.code || r.out != other.out || r.config != other.config || r.told != other.told {
							problem = "一開始就接入乙庫，結果卻與全程使用乙庫不同" + d
						}
					}
					if problem != "" && r.partial(args, before, whole, h.local(f.configB)) {
						problem, partial = "", partial+1
					}
					if r.notReached {
						problem = "沒有經過這個時點，兩次執行的順序不同"
					}
					if problem != "" {
						failures = append(failures, fmt.Sprintf("  第 %d 個時點（%s）%s，結束碼 %d", k+1, strings.TrimPrefix(point, h.home+"/"), problem, r.code))
					}
				}
				// 只收緊授權時，屬於對話的命令同樣要沿用取得授權時的一份，或停止且沒有變更。
				tight := h.run(t, args, f.tightA, f.tightA, 0)
				for k, point := range whole.points {
					if !slices.Contains(args, "codex") {
						break
					}
					r := h.run(t, args, f.configA, f.tightA, k+1)
					problem := r.wrong(before, whole, h.local(f.tightA))
					if problem != "" && r.partial(args, before, whole, h.local(f.tightA)) {
						problem, partial = "", partial+1
					}
					if !slices.Contains(whole.points[:k], config) {
						problem = ""
						if r.code != tight.code || r.out != tight.out || r.config != tight.config || difference(tight.a, r.a) != "" {
							problem = "一開始就已收緊，結果卻不同"
						}
					}
					if problem != "" {
						failures = append(failures, fmt.Sprintf("  收緊授權，第 %d 個時點（%s）%s，結束碼 %d", k+1, strings.TrimPrefix(point, h.home+"/"), problem, r.code))
					}
				}
				lock.Lock()
				total += len(whole.points)
				lock.Unlock()
				t.Logf("munin %v：%d 個時點，全程使用甲庫的結束碼 %d", args, len(whole.points), whole.code)
				if partial > 0 {
					t.Logf("munin %v：其中 %d 次屬於 partial 說明的部分完成", args, partial)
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
