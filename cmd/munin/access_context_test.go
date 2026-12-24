package main

import (
	"bytes"
	"cmp"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"milktea-munin/environment"
	"milktea-munin/memory"
)

// secretWords 只出現在甲的內容、名稱與位置，隔離甲之後任何輸出都不應含有。
var secretWords = []string{"甲", "單機", "單檔", "先在副本驗證"}

// connectPlatforms 讓 Claude Code 與 Codex 的預設帳號都已接入，不執行安裝。
func connectPlatforms(t *testing.T, home string) {
	t.Helper()
	for guidance, id := range map[string]string{".claude/CLAUDE.md": "claude/default", ".codex/AGENTS.md": "codex/work"} {
		path := filepath.Join(home, filepath.FromSlash(guidance))
		write(t, path, memory.GuidanceMarker+" -->\n")
		if err := memory.ConnectAccount(filepath.Join(home, ".munin"), path, id); err != nil {
			t.Fatal(err)
		}
	}
}

// inPlatforms 模擬平台提供給命令的環境變數。
func inPlatforms(t *testing.T, names ...string) {
	t.Helper()
	for _, name := range []string{"CLAUDECODE", "CLAUDE_CODE_SESSION_ID", "CODEX_THREAD_ID"} {
		t.Setenv(name, "")
	}
	for _, name := range names {
		if name == "claude" {
			t.Setenv("CLAUDECODE", "1")
			t.Setenv("CLAUDE_CODE_SESSION_ID", "claude-chat")
		} else {
			t.Setenv("CODEX_THREAD_ID", "codex-chat")
		}
	}
}

func setLimits(t *testing.T, home string, change func(*memory.AccessSettings)) {
	t.Helper()
	err := memory.UpdateAccessSettings(filepath.Join(home, ".munin"), true, func(s *memory.AccessSettings) {
		*s = memory.AccessSettings{Limits: map[string]memory.Level{}, Ephemeral: memory.ReadOnly}
		change(s)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func limit(target string, level memory.Level) func(*memory.AccessSettings) {
	return func(s *memory.AccessSettings) { s.SetLimit(target, level) }
}

// entryPoint 說明一個命令如何取得記憶內容。新增的命令沒有列入時測試失敗。
type entryPoint struct {
	read, write [][]string // 經過存取情境的呼叫，隔離時全部須被拒絕，唯讀時只有 write 被拒絕
	local       bool       // 只用到本機狀態與一般偏好，帳號未接入時仍可使用
	exempt      string     // 不經過存取情境的原因
	probe       [][]string // 不經過存取情境的命令，隔離時執行也不應出現記憶內容
}

// entryPoints 對照命令登記表。f 的甲是受限的專案，other 沒有登記，clone 可能是甲。
func entryPoints(f readFixture, version, other, clone string) map[string]entryPoint {
	body := []string{"--basis", "requested", "--kind", "preference", "--scope", "global", "--title", "新偏好", "--body", "內容"}
	return map[string]entryPoint{
		"memory-read":    {read: [][]string{nil}},
		"memory-check":   {read: [][]string{nil, {"資料"}}},
		"memory-search":  {read: [][]string{{"資料庫"}, {"--deep", "資料庫"}}},
		"memory-pending": {read: [][]string{nil}, write: [][]string{{"--id", "m-0000000000000001", "--seen", version, "--accept"}, {"--id", "m-0000000000000001", "--seen", version, "--discard"}}},
		"memory-write":   {write: [][]string{body, {"--basis", "requested", "--id", "m-0000000000000001", "--seen", version, "--body", "改"}}},
		"memory-policy":  {write: [][]string{{"--strategy", "manual"}, {"--density", "full", "--layer", "local"}, {"--density", "full", "--layer", "project"}}, local: true},
		"settings":       {read: [][]string{nil}, write: [][]string{{"--set", "notify_mode=quiet"}, {"--set", "update.mode=manual"}}, local: true},
		"project-show":   {read: [][]string{nil, {"--dir", f.a}, {"--dir", filepath.Join(f.a, "docs")}, {"--project", f.idA}, {"--dir", clone}}},
		"project-update": {write: [][]string{
			nil, {"--progress", "新進度"}, {"--progress", "新進度", "--seen", version}, {"--new", "--summary", "拆分"}, {"--new", "--seen", version, "--summary", "拆分"},
			{"--dir", f.a, "--summary", "新"}, {"--dir", f.a, "--project", f.idB}, {"--dir", other, "--project", f.idA},
			{"--dir", clone, "--new"}, {"--dir", clone, "--project", f.idB}, {"--dir", clone, "--project", f.idA}, {"--doc", "沒有.md"}, {"--doc", "沒有.md", "--dir", other},
		}},
		"notices":       {exempt: "經過存取情境，但受限時以結束碼 0 不輸出，留給其他對話告知", probe: [][]string{nil, {"--project", "none"}}},
		"memory-access": {exempt: "經過存取情境，只顯示等級。--list 與變更是使用者調整授權的入口，見 docs/access-scope.md", probe: [][]string{nil, {"--project", "none"}}},

		"claude-session-start":  {exempt: "沒有參數，內容由 memory-read 與 notices 取得", probe: [][]string{nil}},
		"claude-install":        {exempt: "只安裝平台入口與登記帳號", probe: [][]string{{"--connect", "a b"}}},
		"codex-install":         {exempt: "只安裝平台入口與登記帳號", probe: [][]string{{"--connect", "a b"}}},
		"keeper-run":            {exempt: "由排程喚醒，不屬於任何對話。各工作自行以 OpenAccess 核對", probe: [][]string{{"--scheduler", "cron"}}},
		"keeper-status":         {exempt: "只有維護工作的狀態與數量", probe: [][]string{nil}},
		"keeper-done":           {exempt: "只記錄維護工作的狀態", probe: [][]string{{"tool-inventory"}}},
		"memory-init":           {exempt: "建立或接入記憶庫，授權在這之後才存在。只輸出位置與接入狀態", probe: [][]string{nil}},
		"requirement-backup":    {exempt: "只處理可攜需求 environment/，讀取記憶時不含這個目錄", probe: [][]string{{"--unknown"}}},
		"requirement-setup":     {exempt: "只處理可攜需求 environment/，讀取記憶時不含這個目錄", probe: [][]string{{"--unknown"}}},
		"release-build":         {exempt: "發行工具，不讀取記憶庫", probe: [][]string{nil}},
		"release-check-source":  {exempt: "發行工具，不讀取記憶庫", probe: [][]string{nil}},
		"release-check-package": {exempt: "發行工具，不讀取記憶庫", probe: [][]string{nil}},
		"update":                {exempt: "只處理程式版本", probe: [][]string{{"--unknown"}}},
		"version":               {exempt: "只輸出版本", probe: [][]string{nil}},
	}
}

func call(args ...string) (int, string) {
	var out bytes.Buffer
	code := run(args, &out, &out)
	return code, out.String()
}

// libraryState 是記憶庫與本機設定的內容，不含鎖檔與隨拋紀錄。
func libraryState(t *testing.T, home string) map[string]string {
	t.Helper()
	files := snapshot(t, home)
	maps.DeleteFunc(files, func(name, _ string) bool {
		return !strings.HasPrefix(name, "agents-memory/") && name != ".munin/config.json"
	})
	return files
}

// 登記表中的每個命令都要說明如何取得記憶內容。經過存取情境的命令，在每一種受限的對話中都被拒絕，
// 以任何宣告都不能解除，輸出不含受限專案的名稱、識別、位置與內容，也不變更檔案。
func TestEveryCommandGoesThroughAccessContext(t *testing.T) {
	f := newReadFixture(t)
	t.Setenv(memory.EphemeralEnv, "0")
	connectPlatforms(t, f.home)
	version := seen(t, f.a)
	other := filepath.Join(f.home, "其他")
	clone := newProject(t, filepath.Join(f.home, "別處", "甲"), "同名")
	write(t, filepath.Join(other, "README.md"), "x\n")
	points := entryPoints(f, version, other, clone)
	for _, name := range slices.Sorted(maps.Keys(commands)) {
		if _, ok := points[name]; !ok {
			t.Errorf("命令 %s 沒有說明是否經過存取情境，請列入 entryPoints", name)
		}
	}
	for name := range points {
		if _, ok := commands[name]; !ok {
			t.Errorf("entryPoints 的 %s 不在命令登記表", name)
		}
	}

	noContext := map[string]bool{"project-show": true, "project-update": true} // --project 是操作的對象
	claims := [][]string{nil, {"--project", "none"}, {"--project", f.idB}, {"--ai", "codex", "--account", "codex/other"},
		{"--ai", "none", "--account", "none", "--environment", "none", "--conversation", "other"}}
	for _, chat := range []struct {
		name, dir string
		level     memory.Level
		setup     func(*testing.T)
		target    string
	}{
		{"隔離的專案", f.a, memory.Isolated, func(t *testing.T) {}, "project:" + f.idA},
		{"唯讀的專案", f.a, memory.ReadOnly, func(t *testing.T) {}, "project:" + f.idA},
		{"隔離的帳號", f.b, memory.Isolated, func(t *testing.T) { inPlatforms(t, "claude") }, "account:claude/default"},
		{"唯讀的帳號", f.b, memory.ReadOnly, func(t *testing.T) { inPlatforms(t, "claude") }, "account:claude/default"},
		{"隔離的平台由另一個平台啟動", f.b, memory.Isolated, func(t *testing.T) { inPlatforms(t, "claude", "codex") }, "ai:codex"},
		{"隔離的環境", f.b, memory.Isolated, func(t *testing.T) {}, "environment:" + environment.Current()},
		{"隔離的隨拋聊天", f.b, memory.Isolated, func(t *testing.T) { t.Setenv(memory.EphemeralEnv, "1") }, ""},
		{"唯讀的隨拋聊天", f.b, memory.ReadOnly, func(t *testing.T) { t.Setenv(memory.EphemeralEnv, "1") }, ""},
		{"未接入的帳號", f.b, memory.Isolated, func(t *testing.T) {
			inPlatforms(t, "claude")
			t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(f.home, "未接入"))
		}, "unconnected"},
	} {
		t.Run(chat.name, func(t *testing.T) {
			setLimits(t, f.home, func(s *memory.AccessSettings) {
				switch chat.target {
				case "":
					s.Ephemeral = chat.level
				case "unconnected":
				default:
					s.SetLimit(chat.target, chat.level)
				}
			})
			chat.setup(t)
			t.Chdir(chat.dir)
			before := libraryState(t, f.home)
			for _, name := range slices.Sorted(maps.Keys(points)) {
				p := points[name]
				refused := p.write
				if chat.level == memory.Isolated {
					refused = slices.Concat(p.read, p.write)
				}
				if chat.target == "unconnected" && p.local {
					refused = nil
				}
				for _, args := range refused {
					for _, claim := range claims {
						if noContext[name] && slices.Contains(claim, "--project") {
							continue
						}
						full := slices.Concat([]string{name}, claim, args)
						code, out := call(full...)
						if code != exitFailed || !strings.Contains(out, "受限") {
							t.Errorf("munin %v 結束碼 %d，應以 %d 拒絕\n%s", full, code, exitFailed, out)
						}
						if chat.level == memory.Isolated {
							wantLacks(t, out, append([]string{f.idA, f.idB, "乙", f.home}, secretWords...)...)
						}
					}
				}
				if chat.level == memory.Isolated && name != "memory-init" { // 會重寫記憶庫的位置，另外檢查
					for _, args := range p.probe {
						_, out := call(append([]string{name}, args...)...)
						wantLacks(t, out, append([]string{f.idA, f.idB, "乙"}, secretWords...)...)
					}
				}
			}
			wantSame(t, before, libraryState(t, f.home))
		})
	}
	setLimits(t, f.home, limit("project:"+f.idA, memory.Isolated))
	_, out := call("memory-init")
	wantLacks(t, out, append([]string{f.idA, f.idB, "乙"}, secretWords...)...)
}

// 隔離專案的工作樹、複本、子目錄與搬移後的位置都仍受限，宣告或另立專案都不能解除。
func TestCopiesOfAnIsolatedProjectStayIsolated(t *testing.T) {
	for kind, remote := range map[string]string{"有遠端": "https://git.example.invalid/team/a.git", "無遠端": ""} {
		t.Run(kind, func(t *testing.T) {
			home := newUser(t)
			t.Setenv(memory.EphemeralEnv, "0")
			memoryInit(t, exitOK)
			repo := newRepo(t, filepath.Join(home, "app"), "甲", remote)
			id := idIn(t, munin(t, exitOK, "project-update", "--dir", repo, "--summary", "甲簡介"))
			other := idIn(t, munin(t, exitOK, "project-update", "--dir", newProject(t, filepath.Join(home, "other"), "乙"), "--summary", "乙簡介"))
			worktree, link := filepath.Join(home, "tree"), filepath.Join(home, "link")
			gitIn(t, repo, "worktree", "add", "-q", "-b", "feature", worktree)
			if err := os.Symlink(repo, link); err != nil {
				t.Skip("無法建立符號連結")
			}
			setLimits(t, home, limit("project:"+id, memory.Isolated))
			places := []string{repo, filepath.Join(repo, "docs"), worktree, link, copyDir(t, repo, filepath.Join(home, "copy"))}
			check := func(dir string) {
				t.Helper()
				t.Chdir(dir)
				before := libraryState(t, home)
				for _, args := range [][]string{
					{"memory-read"}, {"memory-read", "--project", "none"}, {"memory-search", "--project", other, "甲"},
					append([]string{"memory-write", "--project", "none"}, preference("例", "正文")...),
					{"settings", "--project", "none"}, {"memory-policy", "--project", "none", "--strategy", "manual"},
					{"project-show"}, {"project-update", "--new"}, {"project-update", "--project", other},
				} {
					out := munin(t, exitFailed, args...)
					wantContains(t, out, "受限")
					wantLacks(t, out, "甲", id, home)
				}
				t.Chdir(filepath.Join(home, "other")) // 從可讀寫的對話指定同一位置
				for _, args := range [][]string{{"project-show"}, {"project-update", "--new"}, {"project-update", "--project", other}} {
					out := munin(t, exitFailed, append(args, "--dir", dir)...)
					wantContains(t, out, "受限")
					wantLacks(t, out, "甲", id, home)
				}
				wantSame(t, before, libraryState(t, home))
			}
			for _, dir := range places {
				check(dir)
			}
			t.Chdir(home)
			os.Remove(link)
			moved := filepath.Join(home, "moved")
			if err := os.Rename(repo, moved); err != nil {
				t.Fatal(err)
			}
			check(moved)
		})
	}
}

// 對話本身可讀寫時，受限的是目標專案。不論以目錄、識別或歧義的位置指定都被拒絕，其他專案照常使用。
func TestProjectCommandsRespectTheTarget(t *testing.T) {
	f := newReadFixture(t)
	t.Setenv(memory.EphemeralEnv, "0")
	version := seen(t, f.a)
	clone := newProject(t, filepath.Join(f.home, "別處", "甲"), "同名")
	other := newProject(t, filepath.Join(f.home, "丙"), "丙")
	t.Chdir(f.b)
	points := entryPoints(f, version, other, clone)
	hidden := append([]string{f.idA}, secretWords...)
	named := func(args []string) bool { return len(args) > 0 && args[0] == "--dir" || slices.Contains(args, f.idA) }
	refuse := func(name string, list [][]string) {
		t.Helper()
		for _, args := range list {
			if !named(args) {
				continue
			}
			code, out := call(append([]string{name}, args...)...)
			if code != exitFailed || !strings.Contains(out, "受限") {
				t.Errorf("munin %s %v 結束碼 %d，應以 %d 拒絕\n%s", name, args, code, exitFailed, out)
			}
			wantLacks(t, out, hidden...)
		}
	}

	setLimits(t, f.home, limit("project:"+f.idA, memory.Isolated))
	before := libraryState(t, f.home)
	refuse("project-show", points["project-show"].read)
	refuse("project-update", points["project-update"].write)
	wantSame(t, before, libraryState(t, f.home))

	setLimits(t, f.home, limit("project:"+f.idA, memory.ReadOnly))
	before = libraryState(t, f.home)
	wantContains(t, munin(t, exitOK, "project-show", "--dir", f.a), f.idA, "甲簡介")
	wantContains(t, munin(t, exitOK, "project-show", "--project", f.idA), "甲簡介")
	wantContains(t, munin(t, exitNeedsConfirm, "project-show", "--dir", clone), f.idA)
	for _, args := range points["project-update"].write {
		if named(args) {
			code, out := call(append([]string{"project-update"}, args...)...)
			if code != exitFailed || !strings.Contains(out, "受限") {
				t.Errorf("project-update %v 結束碼 %d，應以 %d 拒絕\n%s", args, code, exitFailed, out)
			}
		}
	}
	wantSame(t, before, libraryState(t, f.home))

	// 受限的識別不論是否存在都得到相同結果，不能用來探測。
	setLimits(t, f.home, limit("project:p-00000000000000ff", memory.Isolated))
	for _, args := range [][]string{{"project-show", "--project", "p-00000000000000ff"}, {"project-update", "--dir", other, "--project", "p-00000000000000ff"}} {
		out := munin(t, exitFailed, args...)
		wantContains(t, out, "受限")
		wantLacks(t, out, "找不到", "p-00000000000000ff")
	}

	// 隔離甲不影響其他專案，也不影響登記新專案。
	setLimits(t, f.home, limit("project:"+f.idA, memory.Isolated))
	munin(t, exitOK, "project-update", "--progress", "乙新進度", "--seen", seen(t, f.b))
	munin(t, exitOK, "project-show", "--dir", other)
	munin(t, exitOK, "project-update", "--dir", other, "--summary", "丙簡介")
	wantContains(t, munin(t, exitUsage, "project-show", "--project", "p-0000000000000000"), "找不到專案")

	// 概覽另外限定受限的帳號時，整份都不提供。
	overview := filepath.Join(f.library, "project-overviews", f.idB+".md")
	write(t, overview, strings.Replace(readFile(t, overview), `"project:`+f.idB+`"`, `"project:`+f.idB+`","account:codex/x"`, 1))
	setLimits(t, f.home, limit("account:codex/x", memory.Isolated))
	for _, args := range [][]string{{"project-show"}, {"project-show", "--project", f.idB}, {"project-update", "--summary", "新"}} {
		code, out := call(append(args, "--account", "codex/y")...)
		if wantLacks(t, out, "乙簡介", overview); code != exitFailed {
			t.Errorf("%v 結束碼 %d：%s", args, code, out)
		}
	}
}

// 存取檢查先於標記檢查。對話可讀寫時，屬於受限專案的檔案也只以通用說法代替。
func TestProjectCommandsDoNotNameRestrictedFiles(t *testing.T) {
	begin := "-----BEGIN PRIVATE" + " KEY-----"
	for name, c := range map[string]struct{ path, text string }{
		"受限專案的概覽":     {"project-overviews/甲案機密.md", "%s"},
		"受限專案的本機限定筆記": {"private/甲案機密.md", item(70, "甲案機密", "", `"project:%s"`, "active", "", begin)},
	} {
		t.Run(name, func(t *testing.T) {
			f := newReadFixture(t)
			t.Setenv(memory.EphemeralEnv, "0")
			text := strings.Replace(c.text, "%s", f.idA, 1)
			if !strings.Contains(text, begin) {
				text = item(70, "甲案機密", "overview", `"project:`+f.idA+`"`, "active", "", "x") + begin + "\n"
			}
			write(t, filepath.Join(f.library, filepath.FromSlash(c.path)), text)
			t.Chdir(f.b)
			wantContains(t, munin(t, exitFailed, "project-update", "--summary", "新"), "甲案機密.md") // 沒有限制時照常說明位置
			setLimits(t, f.home, limit("project:"+f.idA, memory.Isolated))
			out := munin(t, exitFailed, "project-update", "--summary", "新")
			wantContains(t, out, "PEM 的起始標記", "無權得知")
			wantLacks(t, out, "甲案機密", f.idA)

			// 受限的對話得到的是存取的說明，不會從標記的訊息得知檔案。
			t.Chdir(f.a)
			for _, args := range [][]string{{"project-show"}, {"project-update", "--summary", "新"}} {
				out := munin(t, exitFailed, args...)
				wantContains(t, out, "受限")
				wantLacks(t, out, "PEM", "甲案機密", f.idA)
			}
		})
	}

	t.Run("無法讀取的概覽", func(t *testing.T) {
		f := newReadFixture(t)
		t.Setenv(memory.EphemeralEnv, "0")
		path := filepath.Join(f.library, "project-overviews", "甲案機密.md")
		write(t, path, item(70, "甲案", "overview", `"project:`+f.idA+`"`, "active", "", "x"))
		if err := os.Chmod(path, 0); err != nil {
			t.Fatal(err)
		}
		if _, err := os.ReadFile(path); err == nil {
			t.Skip("目前的身分不受檔案權限限制")
		}
		t.Chdir(f.b)
		wantContains(t, munin(t, exitFailed, "project-show"), "甲案機密.md")
		setLimits(t, f.home, limit("project:"+f.idA, memory.Isolated))
		for _, args := range [][]string{{"project-show"}, {"project-show", "--project", f.idB}, {"project-update", "--summary", "新"}} {
			wantLacks(t, munin(t, exitFailed, args...), "甲案機密")
		}
		// 對話所在的專案辨識得出時，讀不到的是其他位置的檔案。
		os.Remove(path)
		path = filepath.Join(f.library, "private", "甲案機密.md")
		write(t, path, item(70, "甲案", "", `"project:`+f.idA+`"`, "active", "", "x"))
		if err := os.Chmod(path, 0); err != nil {
			t.Fatal(err)
		}
		out := munin(t, exitFailed, "project-update", "--summary", "新")
		wantContains(t, out, "請使用者檢查", "無權得知")
		wantLacks(t, out, "甲案機密")
	})
}

// 等待寫入鎖的期間授權變嚴時，以取得鎖之後的授權為準。
func TestProjectUpdateChecksAccessAfterWaiting(t *testing.T) {
	f := newReadFixture(t)
	t.Setenv(memory.EphemeralEnv, "0")
	version := seen(t, f.a)
	unlock, err := memory.Lock(filepath.Join(f.home, ".munin", "library.lock"))
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		code int
		out  string
	}
	done := make(chan result)
	go func() {
		code, out := call("project-update", "--seen", version, "--progress", "等待後的進度")
		done <- result{code, out}
	}()
	time.Sleep(300 * time.Millisecond) // 讓命令先通過取得鎖之前的檢查
	setLimits(t, f.home, limit("project:"+f.idA, memory.Isolated))
	before := libraryState(t, f.home)
	unlock()
	if r := <-done; r.code != exitFailed || !strings.Contains(r.out, "受限") || strings.Contains(r.out, "甲") {
		t.Errorf("結束碼 %d：%s", r.code, r.out)
	}
	wantSame(t, before, libraryState(t, f.home))
}

// reach 是一個存取情境實際可讀的條目與可寫的範圍。
type reach struct {
	level       memory.Level
	read, write map[string]bool
}

func (r reach) within(wide reach) bool {
	inside := func(a, b map[string]bool) bool {
		return !slices.ContainsFunc(slices.Collect(maps.Keys(a)), func(k string) bool { return !b[k] })
	}
	return r.level <= wide.level && inside(r.read, wide.read) && inside(r.write, wide.write)
}

func (r reach) add(o reach) reach {
	r.level = max(r.level, o.level)
	maps.Copy(r.read, o.read)
	maps.Copy(r.write, o.write)
	return r
}

func (r reach) String() string {
	return fmt.Sprintf("%s 可讀 %v 可寫 %v", r.level, slices.Sorted(maps.Keys(r.read)), slices.Sorted(maps.Keys(r.write)))
}

// 逐一產生（偵測到的情境）×（宣告的情境）×（限制），宣告後可讀與可寫的範圍都不超出偵測的結果。
// 沒有偵測到平台或專案時宣告才生效，因此比較的基準保留偵測不到的那幾項宣告。
func TestDeclaredContextNeverWidensDetectedContext(t *testing.T) {
	home := newUser(t)
	memoryInit(t, exitOK)
	connectPlatforms(t, home)
	runtimeRoot, library := filepath.Join(home, ".munin"), filepath.Join(home, "agents-memory")
	dirs := map[string]string{"甲": newProject(t, filepath.Join(home, "甲"), "甲"), "乙": newProject(t, filepath.Join(home, "乙"), "乙")}
	idA := idIn(t, munin(t, exitOK, "project-update", "--dir", dirs["甲"], "--summary", "甲"))
	idB := idIn(t, munin(t, exitOK, "project-update", "--dir", dirs["乙"], "--summary", "乙"))
	dirs["歸屬不明"], dirs["未登記"] = newProject(t, filepath.Join(home, "別處", "甲"), "同名"), t.TempDir()

	here := environment.Current()
	scopes := []string{"global", "project:" + idA, "project:" + idB, "ai:claude", "ai:codex", "account:claude/default",
		"account:codex/work", "account:codex/other", "environment:" + here, "environment:elsewhere"}
	var text strings.Builder
	for i, scope := range scopes {
		text.WriteString(item(100+i, "標記"+fmt.Sprint(i), "decision", fmt.Sprintf("%q", scope), "active", "", "標記內容"))
	}
	write(t, filepath.Join(library, "decisions", "all.md"), text.String())

	limits := map[string]func(*memory.AccessSettings){"沒有限制": func(*memory.AccessSettings) {}}
	for _, scope := range scopes[1:] {
		limits[scope+"=隔離"] = limit(scope, memory.Isolated)
	}
	for _, scope := range []string{"project:" + idA, "account:claude/default", "ai:codex", "environment:" + here} { // 每類各一個
		limits[scope+"=唯讀"] = limit(scope, memory.ReadOnly)
	}
	for _, level := range []memory.Level{memory.Isolated, memory.ReadOnly, memory.ReadWrite} {
		limits["隨拋標識="+level.String()] = func(s *memory.AccessSettings) { s.Ephemeral = level }
		limits["隨拋目錄="+level.String()] = func(s *memory.AccessSettings) {
			s.Ephemeral, s.EphemeralDirs = level, []string{dirs["甲"], dirs["未登記"]}
		}
	}

	measure := func(args []string) (r reach) {
		t.Helper()
		os.RemoveAll(filepath.Join(runtimeRoot, "ephemeral-chats")) // 前一組的紀錄不影響這一組
		flags := flag.NewFlagSet("測試", flag.ContinueOnError)
		flags.SetOutput(io.Discard)
		context := contextFlags(flags)
		if err := flags.Parse(args); err != nil {
			t.Fatal(err)
		}
		r.read, r.write = map[string]bool{}, map[string]bool{}
		access, err := memory.OpenAccess(runtimeRoot, *context)
		if err != nil {
			t.Fatal(err)
		}
		r.level = access.Level
		for _, scope := range scopes {
			if access.Check(memory.Write, memory.Resource{Path: "decisions/all.md", Scope: []string{scope}}) == nil {
				r.write[scope] = true
			}
		}
		result, err := memory.ReadMemory(memory.ReadRequest{RuntimeRoot: runtimeRoot, Context: *context, Stage: memory.Lookup, Terms: []string{"標記"}, Budget: 1 << 20})
		if err != nil {
			return r // 受限的對話什麼也讀不到
		}
		for _, found := range append(result.Items, result.Omitted...) {
			if found.Kind == "decision" {
				r.read[strings.Join(found.Scope, "+")] = true
			}
		}
		return r
	}

	identities := [][]string{nil, {"--ai", "none", "--account", "none"}, {"--ai", "claude"}, {"--ai", "codex"},
		{"--ai", "Claude", "--account", "claude/default"}, {"--account", "codex/work", "--ai", "codex"}, {"--ai", "codex", "--account", "codex/other"}, {"--account", "codex/other"}}
	projects := [][]string{nil, {"--project", "none"}, {"--project", idA}, {"--project", idB}}
	places := [][]string{nil, {"--environment", "none", "--conversation", "another"}}
	combinations, narrowed := 0, 0
	for _, where := range slices.Sorted(maps.Keys(dirs)) {
		for _, platforms := range [][]string{nil, {"claude"}, {"codex"}, {"claude", "codex"}} {
			for _, name := range slices.Sorted(maps.Keys(limits)) {
				t.Chdir(dirs[where])
				inPlatforms(t, platforms...)
				t.Setenv(memory.EphemeralEnv, cmp.Or(map[bool]string{true: "1"}[strings.HasPrefix(name, "隨拋標識")], "0"))
				setLimits(t, home, limits[name])
				baselines := map[string]reach{}
				for _, identity := range identities {
					for _, project := range projects {
						var kept []string // 偵測不到的項目，宣告才生效
						if len(platforms) == 0 {
							kept = append(kept, identity...)
						}
						if where == "未登記" {
							kept = append(kept, project...)
						}
						key := strings.Join(kept, " ")
						wide, ok := baselines[key]
						if !ok {
							wide = measure(kept)
							if len(platforms) > 1 { // 偵測到的是兩個平台，沒有宣告時只取其中一個
								for _, ai := range platforms {
									wide = wide.add(measure(append(slices.Clone(kept), "--ai", ai)))
								}
							}
							baselines[key] = wide
						}
						for _, place := range places {
							args := slices.Concat(identity, project, place)
							got := measure(args)
							combinations++
							if !got.within(wide) {
								t.Errorf("在%s、平台 %v、%s，宣告 %v 後比偵測到的更寬\n偵測：%s\n宣告：%s", where, platforms, name, args, wide, got)
							}
							if !wide.within(got) {
								narrowed++
							}
						}
					}
				}
			}
		}
	}
	t.Logf("共 %d 種組合，其中 %d 種比偵測到的更窄", combinations, narrowed)
}

// 只偵測到一個平台時，自稱另一個平台不會帶出限定給它的內容。
func TestDeclaredPlatformDoesNotRevealItsContent(t *testing.T) {
	f := newReadFixture(t)
	connectPlatforms(t, f.home)
	f.add(t, "decisions/ai.md", item(80, "平台決策", "decision", `"ai:codex"`, "active", "", "只給另一個平台"))
	f.add(t, "decisions/ai.md", item(81, "帳號決策", "decision", `"account:codex/work"`, "active", "", "只給另一個帳號"))
	claim := []string{"memory-search", "--budget", "2000", "--ai", "codex", "--account", "codex/work", "決策"}
	inPlatforms(t, "claude")
	wantLacks(t, munin(t, exitOK, claim...), "只給另一個")
	inPlatforms(t, "claude", "codex")
	wantContains(t, munin(t, exitOK, claim...), "只給另一個平台", "只給另一個帳號")
}

// 無法取得工作目錄時不能確認所在的專案，宣告不能取代它。
func TestUnknownWorkingDirectoryIgnoresDeclaredProject(t *testing.T) {
	f := newReadFixture(t)
	t.Setenv(memory.EphemeralEnv, "0")
	setLimits(t, f.home, limit("project:"+f.idA, memory.Isolated))
	gone := filepath.Join(f.home, "已刪除")
	os.MkdirAll(gone, 0o700)
	t.Chdir(gone)
	t.Setenv("PWD", "")
	if os.Remove(gone) != nil {
		t.Skip("這個系統不能刪除目前的目錄")
	}
	if _, err := os.Getwd(); err == nil {
		t.Skip("這個系統仍可取得已刪除的目錄")
	}
	for _, args := range [][]string{{"memory-read"}, {"memory-read", "--project", "none"}, {"memory-read", "--project", f.idB}, {"project-show", "--project", f.idB}} {
		wantContains(t, munin(t, exitFailed, args...), "受限")
	}
}
