package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"milktea-munin/environment"
	"milktea-munin/memory"
	"milktea-munin/tests/hosttrap"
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

func limitTo(target string, level memory.Level) func(*memory.AccessSettings) {
	return func(s *memory.AccessSettings) { s.SetLimit(target, level) }
}

// entryPoint 說明一個命令如何取得記憶內容。新增的命令沒有列入時測試失敗。
type entryPoint struct {
	read, write [][]string // 經過存取情境的呼叫，隔離時全部須被拒絕，唯讀時只有 write 被拒絕
	local       bool       // 只用到本機狀態、來源授權與一般偏好，帳號未接入時仍可使用
	exempt      string     // 不經過存取情境的原因
	probe       [][]string // 不經過存取情境的命令，隔離時執行也不應出現記憶內容
}

// entryPoints 對照命令登記表。f 的甲是受限的專案，other 沒有登記，clone 可能是甲。
func entryPoints(f readFixture, version, other, clone string, chat importedChat) map[string]entryPoint {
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
		"memory-import":        {read: [][]string{{"--hidden"}}, write: [][]string{nil}},
		"memory-import-apply":  {write: [][]string{append([]string{"--item", chat.ref}, asPreference("global", "新偏好", "內容")...), {"--item", chat.ref, "--skip"}, {"--item", chat.id, "--exclude"}, {"--item", chat.id, "--scope", "global", "--confirm"}}},
		"memory-import-source": {read: [][]string{nil}, write: [][]string{{"--allow", "claude-sessions", "--path", chat.more, "--confirm"}, {"--remove", chat.source}}, local: true},
		"memory-history":       {read: [][]string{{chat.id}, {chat.id, "單檔"}}},
		// Ticket 07：預覽徹底刪除的範圍也須有寫入的授權，因此列在 write。
		"memory-archive": {write: [][]string{{"--id", "m-0000000000000001", "--seen", version}, {"--undo", "--id", "m-0000000000000001", "--seen", version}}},
		"memory-forget":  {write: [][]string{{"--id", "m-0000000000000001", "--seen", version}, {"--action", "archive", "--id", "m-0000000000000001", "--seen", version}}},
		"memory-restore": {read: [][]string{nil}, write: [][]string{{"--id", "m-0000000000000001"}}},
		"memory-purge":   {write: [][]string{{"--id", "m-0000000000000001"}, {"--id", "m-0000000000000001", "--confirm", "0000000000000000"}, {"--record", "1-0000000000000000"}}},
		// Ticket 08：同步會送出內容，也會寫入其他設備的變更，唯讀時同樣拒絕。
		"memory-sync": {write: [][]string{nil, {"--event", "start"}, {"--event", "end"}, {"--event", "schedule"}, {"--remote", clone, "--confirm"}, {"--take-over"}, {"--clean-history", "--confirm"}}},
		// Ticket 19：狀態與數量屬於本機狀態，帳號未接入時仍可使用。整理的內容另以 memory.Tidy 逐筆核對。
		"keeper-status": {read: [][]string{nil}, local: true},
		"keeper-done":   {write: [][]string{{"tool-inventory"}, {"--decisions", "0", "history-index"}, {"--ignore", "0000000000000000", "memory-dedupe"}}, local: true},
		"notices":       {exempt: "經過存取情境，並列出待確認記憶的筆數，但受限時以結束碼 0 不輸出，留給其他對話告知。沒有輸出另外檢查", probe: [][]string{nil, {"--project", "none"}}},
		"memory-access": {exempt: "經過存取情境，只顯示等級。--list 與變更是使用者調整授權的入口，見 docs/access-scope.md", probe: [][]string{nil, {"--project", "none"}}},

		"claude-session-start":  {exempt: "沒有參數，內容由 memory-read 與 notices 取得", probe: [][]string{nil}},
		"claude-install":        {exempt: "只安裝平台入口與登記帳號", probe: [][]string{{"--connect", "a b"}}},
		"codex-install":         {exempt: "只安裝平台入口與登記帳號", probe: [][]string{{"--connect", "a b"}}},
		"keeper-run":            {exempt: "由排程喚醒，不屬於任何對話。各工作自行以 OpenAccess 核對", probe: [][]string{{"--scheduler", "cron"}}},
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

// importedChat 是已授權來源中的一個對話，索引已建立，內容待分類。
type importedChat struct {
	source, id, ref string // 來源、對話與待分類項目的代號
	more            string // 尚未授權的另一個來源
}

// importChat 在 root 建立第 n 個對話，授權並匯入一次。
func importChat(t *testing.T, root string, n int, dir, text string) importedChat {
	t.Helper()
	c := importedChat{id: chatItem("claude", conversation(n)), more: filepath.Join(root, "另一個來源")}
	if err := os.MkdirAll(c.more, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "對話")
	claudeChat(t, path, n, dir, said{"user", "2026-01-02", text}, said{"assistant", "2026-01-02", "好"})
	allow(t, "claude-sessions", path)
	prefer(t, "history_import=full")
	_, list, _ := strings.Cut(munin(t, exitOK, "memory-import-source"), "已授權的來源：")
	_, refs, found := strings.Cut(munin(t, exitOK, "memory-import"), c.id+"@")
	if !found {
		t.Fatal("沒有列出待分類的對話")
	}
	c.source, c.ref = strings.Fields(list)[0], c.id+"@"+strings.Fields(refs)[0]
	return c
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
		return !strings.HasPrefix(name, "agents-memory/") && name != ".munin/config.json" && name != ".munin/import-record.json"
	})
	return files
}

// 登記表中的每個命令都要說明如何取得記憶內容。經過存取情境的命令，在每一種受限的對話中都被拒絕，
// 以任何宣告都不能解除，輸出不含受限專案的名稱、識別、位置與內容，也不變更檔案。
func TestEveryCommandGoesThroughAccessContext(t *testing.T) {
	flag, value, _ := strings.Cut(trap.GoFlags(), "=")
	t.Setenv(flag, value) // 登記表含發行流程的命令，即使日後會建置也只使用替身
	f := newReadFixture(t)
	t.Setenv(memory.EphemeralEnv, "0")
	connectPlatforms(t, f.home)
	version := seen(t, f.a)
	other := filepath.Join(f.home, "其他")
	clone := newProject(t, filepath.Join(f.home, "別處", "甲"), "同名")
	write(t, filepath.Join(other, "README.md"), "x\n")
	chat := importChat(t, t.TempDir(), 1, f.a, "甲選用單檔資料庫")
	points := entryPoints(f, version, other, clone, chat)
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
			fresh := libraryState(t, f.home)
			call("memory-access") // 第一個命令只記下受限的工作目錄，之後的命令都不變更檔案
			before := libraryState(t, f.home)
			if chat.name == "隔離的專案" { // 之後的唯讀是同一段期間，其他對象與工作目錄無關
				wantOnlyPlaces(t, fresh, before, chat.target, f.a)
			} else {
				wantSame(t, fresh, before)
			}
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
						if name == "notices" && (chat.target != "unconnected" && out != "" || strings.Contains(out, "待決：記憶")) {
							t.Errorf("受限的對話仍取得通知：%s", out)
						}
					}
				}
			}
			wantSame(t, before, libraryState(t, f.home))
		})
	}
	setLimits(t, f.home, limitTo("project:"+f.idA, memory.Isolated))
	_, out := call("memory-init")
	wantLacks(t, out, append([]string{f.idA, f.idB, "乙"}, secretWords...)...)
}

// 隔離專案的工作樹、複本、子目錄與搬移後的位置都仍受限，宣告或另立專案都不能解除。
func TestCopiesOfAnIsolatedProjectStayIsolated(t *testing.T) {
	hosttrap.SkipOnWindows(t, "使用中的目錄不能搬走或換掉")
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
			setLimits(t, home, limitTo("project:"+id, memory.Isolated))
			places := []string{repo, filepath.Join(repo, "docs"), worktree, link, copyDir(t, repo, filepath.Join(home, "copy"))}
			check := func(dir string) {
				t.Helper()
				t.Chdir(dir)
				fresh := libraryState(t, home)
				munin(t, exitFailed, "memory-read") // 第一個命令只記下受限的工作目錄，之後的命令都不變更檔案
				before := libraryState(t, home)
				wantOnlyPlaces(t, fresh, before, "project:"+id, dir)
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
			check(copyDir(t, moved, filepath.Join(home, "別處", "乙"))) // 與另一個未受限的專案同名，Git 紀錄仍指出它可能是甲
		})
	}
}

// 沒有 Git 的複本只有名稱可以比對。改成與另一個未受限的專案同名時，可能的專案不再包含甲，
// 結果與改成任何沒有登記過的名稱相同：等同未登記的目錄，讀不到甲的內容。原位置不在時仍視為可能是甲。
func TestRenamedCopyWithoutGitIsNoWiderThanUnregistered(t *testing.T) {
	hosttrap.SkipOnWindows(t, "使用中的目錄不能搬走或換掉")
	f := newReadFixture(t)
	t.Setenv(memory.EphemeralEnv, "0")
	setLimits(t, f.home, limitTo("project:"+f.idA, memory.Isolated))
	named, renamed := copyDir(t, f.a, filepath.Join(f.home, "別處", "乙")), copyDir(t, f.a, filepath.Join(f.home, "沒有登記過的名稱"))
	reads := func(dir string, claim ...string) string {
		t.Helper()
		t.Chdir(dir)
		return munin(t, exitOK, slices.Concat([]string{"memory-search", "--budget", "4000"}, claim, []string{"--deep", "資料"})...)
	}
	outside := reads(renamed, "--project", "none")
	wantLacks(t, outside, append([]string{f.idA}, secretWords...)...)
	inside := reads(named)
	wantLacks(t, inside, append([]string{f.idA}, secretWords...)...)
	wantContains(t, outside, "舊聊天")
	// 完整輸出的比較見 TestAmbiguousDirectoryShowsNoMoreThanUnregistered。
	wantContains(t, inside, "舊聊天")
	for _, args := range [][]string{{"--project", f.idA}, {"--dir", f.a, "--summary", "新"}} { // 不能由此連接或改寫甲
		wantContains(t, munin(t, exitFailed, append([]string{"project-update"}, args...)...), "受限")
	}
	munin(t, exitFailed, "project-show", "--project", f.idA)

	setLimits(t, f.home, func(s *memory.AccessSettings) { // 可能的專案受限時照樣套用
		s.SetLimit("project:"+f.idA, memory.Isolated)
		s.SetLimit("project:"+f.idB, memory.ReadOnly)
	})
	wantContains(t, munin(t, exitFailed, "project-update", "--new"), "受限")
	setLimits(t, f.home, limitTo("project:"+f.idA, memory.Isolated))
	t.Chdir(f.home)
	if err := os.Rename(f.a, filepath.Join(f.home, "搬走後改名")); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{named, renamed, filepath.Join(f.home, "搬走後改名")} {
		t.Chdir(dir)
		wantContains(t, munin(t, exitFailed, "memory-read"), "受限")
		wantContains(t, munin(t, exitFailed, "project-update", "--new"), "受限")
	}
}

// 只有名稱可比對的目錄（可能是乙），與改成沒有登記過的名稱比較。除了說明專案不明的固定文字與筆數，
// 每個命令的完整輸出逐位元相同，因此不會多提供其他專案的檔案、標題、識別或內容。
func TestAmbiguousDirectoryShowsNoMoreThanUnregistered(t *testing.T) {
	f := newReadFixture(t)
	t.Setenv(memory.EphemeralEnv, "0")
	third := newProject(t, filepath.Join(f.home, "丙"), "丙")
	idC := idIn(t, munin(t, exitOK, "project-update", "--dir", third, "--summary", "丙簡介"))
	named, renamed := copyDir(t, f.a, filepath.Join(f.home, "別處", "乙")), copyDir(t, f.a, filepath.Join(f.home, "沒有登記過的名稱"))

	// 每種範圍各有每一種正常與異常的條目，各自一個檔案。標題、正文、檔名都有唯一的記號。
	begin := "-----BEGIN PRIVATE" + " KEY-----"
	var marks, versions, ids []string
	for _, scope := range []string{`"global"`, `"project:` + f.idA + `"`, `"project:` + f.idB + `"`, `"project:` + idC + `"`,
		`"project:` + idC + `","ai:codex"`, `"project:` + idC + `","domain:web"`, `"projct:` + idC + `"`, `"domain:web"`} {
		for _, c := range []struct{ dir, kind, status, extra, body string }{
			{"decisions", "decision", "active", "", "正文"},
			{"decisions", "decision", "typo", "", "正文"},
			{"decisions", "decision", "", "", "正文"},
			{"雜記", "typo", "active", "", "正文"},
			{"雜記", "rule", "active", `,"level":"typo"`, "正文"},
			{"lessons", "lesson", "active", `,"level":"typo"`, "正文"},
			{"lessons/red", "lesson", "active", `,"level":"typo"`, "正文"},
			{"lessons/red", "lesson", "active", `,"level":"red","reason":"原因"`, "正文"},
			{"lessons/orange", "lesson", "active", `,"level":"orange","reason":"原因"`, "正文"},
			{"lessons/red", "lesson", "typo", `,"level":"red"`, "正文"},
			{"rules", "rule", "active", "", "正文"},
			{"preferences", "preference", "active", "", "正文"},
			{"private/decisions", "decision", "typo", "", "正文"},
			{"archive", "decision", "active", "", "正文"},
			{"archive", "decision", "typo", "", "正文"},
			{"history", "history", "active", "", "正文"},
			{"decisions", "decision", "pending", "", "正文"},
			{"rules", "rule", "active", "", "password=synthetic-value"},
			{"rules", "rule", "active", "", begin},
			{"decisions", "decision", "typo", "", begin},
		} {
			mark, id := fmt.Sprintf("記號%03d號", len(marks)), 0x1000+len(marks)
			text := item(id, "共通詞"+mark, c.kind, scope, c.status, c.extra, c.body+mark)
			write(t, filepath.Join(f.library, filepath.FromSlash(c.dir), mark+".md"), text)
			marks, ids = append(marks, mark), append(ids, fmt.Sprintf("m-%016x", id))
			versions = append(versions, memory.ParseDocument([]byte(text)).Entries()[0].Version())
		}
	}
	write(t, filepath.Join(f.library, "decisions", "記號壞.md"), "## 壞\n<!-- munin {\"id\": -->\n")
	write(t, filepath.Join(f.library, "decisions", "記號編碼.md"), "\xff\xfe")
	os.Symlink(filepath.Join(f.home, "沒有"), filepath.Join(f.library, "decisions", "記號連結.md"))
	backup := copyDir(t, f.library, filepath.Join(f.home, "備份"))
	const perScope = 20
	inC := 3 * perScope // 只限丙的第一筆

	// 專案不明時才有，而且只有固定文字與筆數的部分。整行相符才移除，其他缺口都留著比較。
	expected := regexp.MustCompile(`(?m)^(- 缺口：無法辨識目前專案，未載入專案限定的記憶。可執行 munin project-show 確認歸屬|` +
		`- 缺口：另有 \d+ 筆因專案或適用範圍無法辨識而未提供|另有 \d+ 筆在封存、待確認或歷史索引中相符(?:或不能提供)?，需要追溯時加上 --deep)\n`)
	header := strings.NewReplacer("（本專案：無法辨識）", "（本專案：無）", "專案：未指定或無法辨識\n", "專案：無\n")
	random := regexp.MustCompile(`m-[0-9a-f]{16}|[0-9a-f]{64}`)
	seenMarks := regexp.MustCompile(`記號[^.：，、\s]*|p-[0-9a-f]{16}|m-[0-9a-f]{16}`)
	in := func(dir string, args []string) (int, string) {
		t.Helper()
		t.Chdir(dir)
		code, out := call(args...)
		return code, strings.TrimRight(header.Replace(expected.ReplaceAllString(out, "")), "\n") // 筆數以外沒有其他說明時，前面還有一個空行
	}

	var reads [][]string
	for _, budget := range []string{"100000", ""} {
		for _, more := range [][]string{
			{"memory-read"}, {"memory-read", "--domain", "web"}, {"memory-read", "--domain", "other"}, {"memory-check"}, {"memory-check", "共通詞"}, {"memory-check", "--domain", "other", "共通詞"},
			{"memory-search", "共通詞"}, {"memory-search", "--deep", "共通詞"}, {"memory-search", "--deep", "--domain", "web", "共通詞", "正文"},
			{"memory-search", "--deep", marks[inC]}, {"memory-search", marks[inC+1]}, {"memory-search", "--deep", idC}, {"memory-search", marks[inC+13]},
			{"memory-search", "--continue", versions[inC] + ":0"}, {"memory-search", "--continue", versions[inC+1] + ":0"}, {"memory-search", "--deep", "--continue", versions[inC+13] + ":0"},
			{"memory-search", "--known", versions[0], "共通詞"},
		} {
			if budget != "" {
				more = slices.Insert(slices.Clone(more), 1, "--budget", budget)
			}
			reads = append(reads, more)
		}
	}
	limits := map[string]func(*memory.AccessSettings){"沒有限制": func(*memory.AccessSettings) {}}
	for _, target := range []string{"project:" + f.idA, "project:" + idC, "ai:codex"} {
		limits[target+"=隔離"], limits[target+"=唯讀"] = limitTo(target, memory.Isolated), limitTo(target, memory.ReadOnly)
	}
	limits["project:"+f.idB+"=唯讀"] = limitTo("project:"+f.idB, memory.ReadOnly)
	compared := 0
	for _, name := range slices.Sorted(maps.Keys(limits)) {
		setLimits(t, f.home, limits[name])
		for _, args := range reads {
			wantCode, want := in(renamed, slices.Insert(slices.Clone(args), 1, "--project", "none"))
			if small := !slices.Contains(args, "--budget"); small { // 說明占用額度，放得下的筆數可能不同，因此與不受額度限制時比較
				_, want = in(renamed, slices.Insert(slices.Clone(args), 1, "--project", "none", "--budget", "100000"))
			}
			for _, claim := range [][]string{nil, {"--project", "none"}, {"--project", idC}} {
				full := slices.Concat(args[:1], claim, args[1:])
				code, got := in(named, full)
				compared++
				if code != wantCode {
					t.Fatalf("%s、%v 結束碼 %d，未登記的目錄為 %d\n%s", name, full, code, wantCode, got)
				}
				if slices.Contains(args, "--budget") && got != want {
					t.Fatalf("%s、%v 的輸出不同\n未登記：\n%s\n歸屬不明：\n%s", name, full, want, got)
				}
				for _, mark := range seenMarks.FindAllString(got, -1) {
					if !strings.Contains(want, mark) {
						t.Fatalf("%s、%v 多提供 %s\n%s", name, full, mark, got)
					}
				}
			}
		}
	}
	if _, out := in(renamed, []string{"memory-search", "--deep", "--budget", "100000", "共通詞"}); strings.Count(out, "記號") < 20 || !strings.Contains(out, "狀態無法辨識") {
		t.Errorf("比較的輸出沒有足夠的內容與缺口：\n%s", out)
	}

	// 寫入、待確認、設定，以及指定其他專案的命令。每次都由相同的記憶庫開始。
	idOf := func(n int, more ...string) []string { return append([]string{"--id", ids[n]}, more...) }
	writes := [][]string{
		append([]string{"memory-write"}, preference("新偏好", "內容")...), append([]string{"memory-write"}, preference("共通詞"+marks[11], "其他內容")...),
		{"memory-write", "--basis", "requested", "--kind", "decision", "--scope", "project:" + idC, "--title", "共通詞" + marks[inC], "--body", "其他內容"},
		{"memory-write", "--basis", "requested", "--kind", "decision", "--scope", "project:" + f.idA, "--title", "共通詞", "--body", "其他內容"},
		{"memory-write", "--basis", "inferred", "--kind", "decision", "--scope", "global", "--title", "推測", "--body", "內容"},
		append([]string{"memory-write", "--basis", "requested", "--body", "改"}, idOf(inC, "--seen", "x")...),
		append([]string{"memory-write", "--basis", "requested", "--body", "改"}, idOf(inC, "--seen", versions[inC])...),
		append([]string{"memory-write", "--basis", "requested", "--body", "改"}, idOf(inC+1, "--seen", versions[inC+1])...),
		{"memory-write", "--basis", "requested", "--body", "改", "--id", "m-ffffffffffffffff", "--seen", "x"},
		{"memory-pending"}, append([]string{"memory-pending"}, idOf(inC+16, "--seen", "x", "--accept")...),
		append([]string{"memory-pending"}, idOf(inC+16, "--seen", versions[inC+16], "--accept")...), append([]string{"memory-pending"}, idOf(inC+16, "--seen", versions[inC+16], "--discard")...),
		{"memory-policy"}, {"memory-policy", "--strategy", "manual"}, {"memory-policy", "--strategy", "manual", "--layer", "project"},
		{"memory-access"}, {"settings"}, {"settings", "--set", "notify_mode=quiet"}, {"settings", "--set", "notify_mode=quiet", "--layer", "project"}, {"notices"},
		{"project-show", "--project", f.idA}, {"project-show", "--project", f.idB}, {"project-show", "--project", idC}, {"project-show", "--dir", f.a}, {"project-show", "--dir", third},
		{"project-update", "--dir", f.a, "--summary", "新"}, {"project-update", "--dir", third, "--summary", "新"},
	}
	restore := func() {
		t.Helper()
		t.Chdir(f.home)
		if err := os.RemoveAll(f.library); err != nil {
			t.Fatal(err)
		}
		copyDir(t, backup, f.library)
		os.Remove(filepath.Join(f.home, ".munin", "notices.json"))
	}
	config := readFile(t, filepath.Join(f.home, ".munin", "config.json"))
	for _, name := range []string{"沒有限制", "project:" + f.idA + "=隔離", "project:" + idC + "=隔離", "project:" + f.idB + "=唯讀"} {
		for _, args := range writes {
			write(t, filepath.Join(f.home, ".munin", "config.json"), config)
			setLimits(t, f.home, limits[name])
			outside := args
			if !strings.HasPrefix(args[0], "project-") { // 在專案命令中是操作的對象
				outside = slices.Insert(slices.Clone(args), 1, "--project", "none")
			}
			restore()
			wantCode, want := in(renamed, outside)
			restore()
			code, got := in(named, args)
			compared++
			if name == "project:"+f.idB+"=唯讀" && (code == exitFailed && strings.Contains(got, "受限") || args[0] == "memory-access") { // 可能的專案受限時更嚴，只有固定文字
				if marks := seenMarks.FindAllString(got, -1); len(marks) > 0 {
					t.Errorf("%s、%v 被拒時提供 %v\n%s", name, args, marks, got)
				}
				continue
			}
			if want, got = random.ReplaceAllString(want, "識別"), random.ReplaceAllString(got, "識別"); code != wantCode || got != want {
				t.Errorf("%s、%v 的輸出不同\n未登記（%d）：\n%s\n歸屬不明（%d）：\n%s", name, args, wantCode, want, code, got)
			}
		}
	}
	t.Logf("共比較 %d 組輸出", compared)

	// 可能的專案隔離時什麼也不提供。
	restore()
	setLimits(t, f.home, limitTo("project:"+f.idB, memory.Isolated))
	for _, args := range reads {
		if code, got := in(named, args); code != exitFailed || seenMarks.MatchString(got) {
			t.Errorf("%v 結束碼 %d\n%s", args, code, got)
		}
	}
}

// 看不出屬於誰的概覽讓每個未登記的目錄都歸屬不明。其他專案的概覽損壞時，讀取只計入筆數，不提識別。
func TestAmbiguousReadingDoesNotNameOtherOverviews(t *testing.T) {
	f := newReadFixture(t)
	t.Setenv(memory.EphemeralEnv, "0")
	for name, spoil := range map[string]func(path string){
		"註解損壞":  func(path string) { write(t, path, "## 壞\n<!-- munin {\"id\": -->\n") },
		"編碼錯誤":  func(path string) { write(t, path, "\xff\xfe") },
		"失效的連結": func(path string) { os.Remove(path); os.Symlink(filepath.Join(f.home, "沒有"), path) },
		"無法讀取":  func(path string) { os.Chmod(path, 0) },
	} {
		if name == "無法讀取" && runtime.GOOS == "windows" { // 權限位元不限制讀取
			continue
		}
		path := filepath.Join(f.library, "project-overviews", f.idB+".md")
		original := readFile(t, path)
		spoil(path)
		t.Chdir(t.TempDir())
		for _, args := range [][]string{{"memory-read"}, {"memory-check"}, {"memory-search", "資料庫"}} {
			out := munin(t, exitOK, args...)
			wantLacks(t, out, f.idA, f.idB, "project-overviews")
			if name != "失效的連結" { // 連結不算概覽，目錄仍是未登記
				wantContains(t, out, "無法辨識目前專案", "筆因專案或適用範圍無法辨識而未提供", memory.RulesCaution)
			}
		}
		os.Remove(path)
		write(t, path, original)
	}
}

// 沒有提交也沒有遠端的 Git 專案沒有可比對的紀錄，複本與沒有 Git 時相同，只以名稱辨識。
func TestCopyOfEmptyRepositoryIsJudgedByName(t *testing.T) {
	f := newReadFixture(t)
	t.Setenv(memory.EphemeralEnv, "0")
	repo := newProject(t, filepath.Join(f.home, "丙"), "丙")
	gitIn(t, repo, "init", "-q")
	id := idIn(t, munin(t, exitOK, "project-update", "--dir", repo, "--summary", "丙機密"))
	setLimits(t, f.home, limitTo("project:"+id, memory.Isolated))
	named, same := copyDir(t, repo, filepath.Join(f.home, "別處", "乙")), copyDir(t, repo, filepath.Join(f.home, "別處", "丙"))
	t.Chdir(same)
	wantContains(t, munin(t, exitFailed, "memory-read"), "受限")
	t.Chdir(named)
	wantLacks(t, munin(t, exitOK, "memory-search", "--deep", "--budget", "4000", "丙機密"), "丙機密\n", id)
	wantContains(t, munin(t, exitFailed, "project-update", "--project", id), "受限") // 不能連接或改寫隔離的專案
	munin(t, exitOK, "project-update", "--new", "--name", "另一個", "--summary", "新")
	gitIn(t, repo, "add", ".") // 有提交並重新登記後，改名的複本也辨識得出
	gitIn(t, repo, "commit", "-qm", "丙")
	setLimits(t, f.home, func(*memory.AccessSettings) {})
	munin(t, exitOK, "project-update", "--dir", repo, "--seen", seen(t, repo), "--progress", "有提交")
	setLimits(t, f.home, limitTo("project:"+id, memory.Isolated))
	t.Chdir(copyDir(t, repo, filepath.Join(f.home, "再一處", "乙")))
	wantContains(t, munin(t, exitFailed, "memory-read"), "受限")
}

// 等待 config.json 的鎖時，目錄登記為另一個專案。兩個命令的結束碼與事先發現時相同，也都不寫入。
func TestDeclaredProjectChangedWhileWaiting(t *testing.T) {
	for _, args := range [][]string{
		{"memory-policy", "--layer", "project", "--strategy", "manual"},
		{"settings", "--layer", "project", "--set", "write_strategy=manual"},
	} {
		t.Run(args[0], func(t *testing.T) {
			f := newReadFixture(t)
			t.Setenv(memory.EphemeralEnv, "1") // 取得授權時會留下紀錄，見 TestProjectUpdateChecksAccessAfterWaiting
			setLimits(t, f.home, func(s *memory.AccessSettings) { s.Ephemeral = memory.ReadWrite })
			config := filepath.Join(f.home, ".munin", "config.json")
			dir := newProject(t, filepath.Join(f.home, "稍後登記"), "x")
			t.Chdir(dir)
			var before, after map[string]any
			decode := func(target *map[string]any) {
				if err := json.Unmarshal([]byte(readFile(t, config)), target); err != nil {
					t.Fatal(err)
				}
			}
			decode(&before)
			at := map[string]any{"root": dir, "project": f.idA}
			decode(&after)
			if known := after["project_locations"].([]any); len(known) > 0 { // 沿用既有的欄位名稱
				at = map[string]any{}
				for key, value := range known[0].(map[string]any) {
					switch value {
					case any(f.a):
						value = dir
					case any(f.idB):
						value = f.idA
					}
					at[key] = value
				}
				after["project_locations"] = append(known, at)
			}
			unlock, err := memory.Lock(config + ".lock")
			if err != nil {
				t.Fatal(err)
			}
			type result struct {
				code int
				out  string
			}
			done := make(chan result, 1)
			go func() {
				code, out := call(append(args, "--conversation", "等待中", "--project", f.idB)...)
				done <- result{code, out}
			}()
			for deadline := time.Now().Add(9 * time.Second); ; time.Sleep(time.Millisecond) {
				if records, _ := filepath.Glob(filepath.Join(f.home, ".munin", "ephemeral-chats", "*.read-write")); len(records) > 0 {
					break
				}
				if time.Now().After(deadline) {
					unlock()
					t.Fatal("命令沒有取得授權")
				}
			}
			data, _ := json.Marshal(after)
			if err := memory.WriteFileAtomic(config, data); err != nil {
				t.Error(err)
			}
			unlock()
			if r := <-done; r.code != exitUsage || !strings.Contains(r.out, "沒有採用") {
				t.Errorf("結束碼 %d，預期 %d：%s", r.code, exitUsage, r.out)
			}
			if _, err := os.Stat(filepath.Join(f.library, "settings.json")); err == nil {
				t.Error("已寫入專案偏好")
			}
		})
	}
}

// 工作目錄屬於已登記的專案時，宣告其他專案不會改到或回報目前的專案而不說明。
// 所有沒有採用的宣告結果都逐位元相同，不論它是否存在或受限。
func TestDeclaredProjectIsNotReplacedSilently(t *testing.T) {
	f := newReadFixture(t)
	t.Setenv(memory.EphemeralEnv, "0")
	clone := newProject(t, filepath.Join(f.home, "別處", "甲"), "同名")
	other := t.TempDir()
	claims := []string{f.idB, "none", "p-00000000000000ee", "p-00000000000000ff"}
	setLimits(t, f.home, func(s *memory.AccessSettings) {
		s.SetLimit("project:"+f.idB, memory.Isolated)
		s.SetLimit("project:p-00000000000000ee", memory.Isolated)
	})
	same := func(want int, args ...string) string {
		t.Helper()
		first := ""
		for i, claim := range claims {
			out := munin(t, want, append(slices.Clone(args), "--project", claim)...)
			if i == 0 {
				first = out
			} else if out != first {
				t.Errorf("munin %v 的結果因宣告的專案不同：\n%s\n---\n%s", args, first, out)
			}
			if !strings.Contains(out, "共享（") { // 查看設定時本來就列出所有限制的對象
				wantLacks(t, out, f.idB, "p-00000000000000e")
			}
		}
		return first
	}
	writes := [][]string{
		{"memory-policy", "--layer", "project", "--strategy", "manual"},
		{"settings", "--layer", "project", "--set", "write_density=full"},
		{"settings", "--layer", "project", "--set", "update.mode=manual", "--set", "notify_mode=quiet"}, // 其他設定也不先套用
		{"settings", "--layer", "project", "--set", "write_density="},
	}
	before := libraryState(t, f.home)
	for _, args := range writes {
		wantContains(t, same(exitUsage, args...), "沒有採用", "到該專案的目錄執行")
	}
	t.Chdir(clone)
	for _, args := range writes {
		wantContains(t, same(exitFailed, args...), "沒有可辨識的專案", "到該專案的目錄執行")
	}
	wantSame(t, before, libraryState(t, f.home))

	// 查詢時標出實際採用的專案，並說明不是宣告的那一個。
	wantContains(t, same(exitOK, "memory-access"), "專案：未指定或無法辨識", "沒有採用", "不屬於它")
	t.Chdir(f.a)
	for _, args := range [][]string{{"memory-access"}, {"memory-policy"}, {"settings"}} {
		wantContains(t, same(exitOK, args...), "專案："+f.idA, "沒有採用", "不屬於它")
		out := munin(t, exitOK, append(args, "--project", strings.ToUpper(f.idA))...)
		wantContains(t, out, "專案："+f.idA+"\n")
	}
	for _, name := range []string{"memory-read", "memory-check", "memory-search"} {
		args := []string{name}
		if name == "memory-search" {
			args = append(args, "--budget", "2000", "資料")
		}
		flags := append([]string{args[0], "--project", f.idB}, args[1:]...)
		wantContains(t, munin(t, exitOK, flags...), "本專案："+f.idA)
	}

	// 受限的對話得到固定文字，連宣告的是不是目前的專案都看不出來。
	setLimits(t, f.home, limitTo("project:"+f.idA, memory.Isolated))
	claims = append(claims, f.idA)
	wantLacks(t, same(exitOK, "memory-access"), f.idA)
	for _, args := range writes {
		wantContains(t, same(exitFailed, args...), "受限")
	}
	setLimits(t, f.home, func(*memory.AccessSettings) {})

	// 宣告與偵測相同、省略，或在沒有登記的目錄宣告時，寫入的就是那一個專案。
	settings := filepath.Join(f.library, "settings.json")
	written := func(dir, id string, claim ...string) {
		t.Helper()
		os.Remove(settings)
		t.Chdir(dir)
		out := munin(t, exitOK, append([]string{"memory-policy", "--layer", "project", "--strategy", "manual"}, claim...)...)
		wantContains(t, out, "專案："+id+"\n", "manual（project）")
		wantContains(t, strings.ReplaceAll(readFile(t, settings), " ", ""), `"project_preferences":{`+"\n"+`"`+id+`":{`)
	}
	written(f.a, f.idA)
	written(f.a, f.idA, "--project", strings.ToUpper(f.idA))
	written(other, f.idB, "--project", f.idB)

	// 取得授權之後目錄才登記為另一個專案時，也不寫到它。
	os.Remove(settings)
	late := newProject(t, filepath.Join(f.home, "稍後登記"), "x")
	access, err := memory.OpenAccess(filepath.Join(f.home, ".munin"), memory.Context{Project: f.idB, Dir: late, Ephemeral: "0"})
	if err != nil {
		t.Fatal(err)
	}
	munin(t, exitOK, "project-update", "--dir", late, "--summary", "x")
	if err := access.SetPreference(memory.ProjectPreference, "notify_mode", "quiet"); err == nil {
		t.Error("寫入了等待期間才登記的專案")
	}
	if _, err := os.Stat(settings); err == nil {
		t.Error("已寫入：", readFile(t, settings))
	}
}

// 歸屬不明的目錄只受可能的專案限制。說明的下一步照著做就能完成，不指向在同一情境會被拒的做法。
func TestAmbiguousDirectoryHasAWorkingNextStep(t *testing.T) {
	f := newReadFixture(t)
	t.Setenv(memory.EphemeralEnv, "0")
	connectPlatforms(t, f.home)
	for i, level := range []memory.Level{memory.ReadOnly, memory.Isolated} {
		t.Run("無關的專案"+level.String(), func(t *testing.T) {
			setLimits(t, f.home, limitTo("project:"+f.idA, level))
			inPlatforms(t, []string{"claude", "codex"}[:i]...) // 由平台啟動時相同
			dir := newProject(t, filepath.Join(f.home, "無關"+fmt.Sprint(i), "乙"), "同名")
			t.Chdir(dir)
			wantContains(t, munin(t, exitOK, "memory-read"), "無法辨識目前專案", "munin project-show")
			out := munin(t, exitNeedsConfirm, "project-show")
			wantContains(t, out, "執行 munin project-update", "--new", f.idB)
			wantLacks(t, out, f.idA, "memory-access")
			munin(t, exitOK, "project-update", "--new", "--name", "另一個"+fmt.Sprint(i), "--summary", "新")
			munin(t, exitOK, "project-show")
		})
	}

	clone := newProject(t, filepath.Join(f.home, "別處", "甲"), "同名")
	steps := []string{"歸屬不明", "由使用者本人以 munin memory-access 調整授權", "munin project-update"}
	hidden := append([]string{f.idA, f.idB, f.home}, secretWords...)
	setLimits(t, f.home, limitTo("project:"+f.idA, memory.ReadOnly))
	t.Chdir(clone)
	out := munin(t, exitNeedsConfirm, "project-show")
	wantContains(t, out, "唯讀的專案", "munin memory-access 調整授權")
	wantLacks(t, out, "使用者決定後執行")
	for _, args := range [][]string{{"project-update", "--new"}, append([]string{"memory-write"}, preference("例", "正文")...)} {
		out := munin(t, exitFailed, args...)
		wantContains(t, out, steps...)
		wantLacks(t, out, hidden...)
	}
	setLimits(t, f.home, limitTo("project:"+f.idA, memory.Isolated))
	refused := [][]string{{"memory-read"}, {"memory-read", "--project", "none"}, {"memory-read", "--project", f.idA}, {"project-show"}, {"project-update", "--new"}, {"settings"}}
	for _, args := range refused {
		out := munin(t, exitFailed, args...)
		wantContains(t, out, steps...)
		wantLacks(t, out, hidden...)
	}
	t.Chdir(f.b)
	for _, args := range [][]string{{"project-show", "--dir", clone}, {"project-update", "--new", "--dir", clone}} {
		out := munin(t, exitFailed, args...)
		wantContains(t, out, steps...)
		wantLacks(t, out, hidden...)
	}
	t.Chdir(clone) // 啟動對話時的 Hook
	inPlatforms(t, "claude")
	_, out = call("claude-session-start")
	wantContains(t, out, steps...)
	wantLacks(t, out, hidden...)
	inPlatforms(t)

	munin(t, exitOK, "memory-access", "--confirm", "--limit", "project:"+f.idA+"=read-write") // 照著做
	munin(t, exitOK, "project-update", "--new", "--name", "丁", "--summary", "新")
	munin(t, exitOK, "memory-access", "--limit", "project:"+f.idA+"=isolated")
	munin(t, exitOK, "memory-read")
	munin(t, exitOK, "project-show")

	// 對話本身只能讀取時，指示在可以寫入的對話決定。
	setLimits(t, f.home, func(*memory.AccessSettings) {})
	t.Chdir(newProject(t, filepath.Join(f.home, "隨拋", "乙"), "同名"))
	t.Setenv(memory.EphemeralEnv, "1")
	wantContains(t, munin(t, exitNeedsConfirm, "project-show"), "在可以寫入的對話執行 munin project-update")
	t.Setenv(memory.EphemeralEnv, "0")

	// 沒有登記的目錄省略專案時，說明要到專案的目錄或明確宣告 none。
	setLimits(t, f.home, limitTo("project:"+f.idA, memory.Isolated))
	t.Chdir(t.TempDir())
	wantContains(t, munin(t, exitFailed, "settings", "--set", "notify_mode=quiet"), "確定不屬於任何專案時加上 --project none")
	munin(t, exitOK, "settings", "--set", "notify_mode=quiet", "--project", "none")
	// 其他原因的限制不會提到專案。
	setLimits(t, f.home, limitTo("environment:"+environment.Current(), memory.Isolated))
	wantLacks(t, munin(t, exitFailed, "settings"), "歸屬", "--project none")
}

// 每日摘要是失效的連結時（例如目標尚未掛載），寫入會把使用者的連結換成新檔案，與原本的摘要分開。只有寫入前對實際位置的核對會擋下。
func TestProjectUpdateChecksTheDailyPath(t *testing.T) {
	f := newReadFixture(t)
	t.Setenv(memory.EphemeralEnv, "0")
	version, outside := seen(t, f.a), filepath.Join(f.home, "庫外.md")
	daily := filepath.Join(f.library, "daily", now().Format(time.DateOnly)+".md")
	os.MkdirAll(filepath.Dir(daily), 0o700)
	os.Remove(daily)
	if err := os.Symlink(outside, daily); err != nil {
		t.Skip("無法建立符號連結")
	}
	wantContains(t, munin(t, exitFailed, "project-update", "--seen", version, "--progress", "新進度"), "受限", "符號連結")
	if target, err := os.Readlink(daily); err != nil || target != outside {
		t.Error("使用者的連結已被取代：", target, err)
	}
	if _, err := os.Stat(outside); err == nil {
		t.Error("已寫到記憶庫以外")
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
	points := entryPoints(f, version, other, clone, importedChat{})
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

	setLimits(t, f.home, limitTo("project:"+f.idA, memory.Isolated))
	fresh := libraryState(t, f.home)
	refuse("project-show", points["project-show"].read) // 第一次指定時只記下受限的工作目錄，之後的命令都不變更檔案
	before := libraryState(t, f.home)
	wantOnlyPlaces(t, fresh, before, "project:"+f.idA, f.a, filepath.Join(f.a, "docs"))
	refuse("project-show", points["project-show"].read)
	refuse("project-update", points["project-update"].write)
	wantSame(t, before, libraryState(t, f.home))

	setLimits(t, f.home, limitTo("project:"+f.idA, memory.ReadOnly))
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
	setLimits(t, f.home, limitTo("project:p-00000000000000ff", memory.Isolated))
	for _, args := range [][]string{{"project-show", "--project", "p-00000000000000ff"}, {"project-update", "--dir", other, "--project", "p-00000000000000ff"}} {
		out := munin(t, exitFailed, args...)
		wantContains(t, out, "受限")
		wantLacks(t, out, "找不到", "p-00000000000000ff")
	}

	// 隔離甲不影響其他專案，也不影響登記新專案。
	setLimits(t, f.home, limitTo("project:"+f.idA, memory.Isolated))
	munin(t, exitOK, "project-update", "--progress", "乙新進度", "--seen", seen(t, f.b))
	munin(t, exitOK, "project-show", "--dir", other)
	munin(t, exitOK, "project-update", "--dir", other, "--summary", "丙簡介")
	wantContains(t, munin(t, exitUsage, "project-show", "--project", "p-0000000000000000"), "找不到專案")

	// 概覽另外限定受限的帳號時，整份都不提供。
	overview := filepath.Join(f.library, "project-overviews", f.idB+".md")
	write(t, overview, strings.Replace(readFile(t, overview), `"project:`+f.idB+`"`, `"project:`+f.idB+`","account:codex/x"`, 1))
	setLimits(t, f.home, limitTo("account:codex/x", memory.Isolated))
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
			setLimits(t, f.home, limitTo("project:"+f.idA, memory.Isolated))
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
		setLimits(t, f.home, limitTo("project:"+f.idA, memory.Isolated))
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
	version := seen(t, f.a)
	// 隨拋對話取得授權時會留下實際等級的紀錄，而授權設定在那之前就已讀入。
	// 看到 read-write 的紀錄後才收緊，因此鎖前的檢查一定是以收緊前的授權通過。鎖一直由這裡持有，鎖後的檢查一定在收緊之後。
	t.Setenv(memory.EphemeralEnv, "1")
	writable := func(s *memory.AccessSettings) { s.Ephemeral = memory.ReadWrite }
	setLimits(t, f.home, writable)
	unlock, err := memory.Lock(filepath.Join(f.home, ".munin", "library.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { unlock() }()
	type result struct {
		code int
		out  string
	}
	done := make(chan result, 1)
	go func() {
		code, out := call("project-update", "--conversation", "等待中", "--seen", version, "--progress", "等待後的進度")
		done <- result{code, out}
	}()
	for deadline := time.Now().Add(9 * time.Second); ; time.Sleep(time.Millisecond) {
		if records, _ := filepath.Glob(filepath.Join(f.home, ".munin", "ephemeral-chats", "*.read-write")); len(records) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("命令沒有以可讀寫的授權通過鎖前的檢查")
		}
	}
	setLimits(t, f.home, func(s *memory.AccessSettings) {
		writable(s)
		s.SetLimit("project:"+f.idA, memory.Isolated)
	})
	before := libraryState(t, f.home)
	select {
	case r := <-done:
		t.Fatalf("沒有等待鎖就結束：%d %s", r.code, r.out)
	default:
	}
	unlock()
	unlock = func() {}
	if r := <-done; r.code != exitFailed || !strings.Contains(r.out, "受限") || strings.Contains(r.out, "甲") {
		t.Errorf("結束碼 %d：%s", r.code, r.out)
	}
	wantOnlyPlaces(t, before, libraryState(t, f.home), "project:"+f.idA, f.a)
}

// wantOnlyPlaces 確認兩份 libraryState 之間只有 target 目前的受限期間多記下 dirs，其他期間、設定與檔案都逐位元組相同。
func wantOnlyPlaces(t *testing.T, before, after map[string]string, target string, dirs ...string) {
	t.Helper()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const file = ".munin/config.json"
	config, places := map[string]json.RawMessage{}, map[string][]string{}
	must(json.Unmarshal([]byte(before[file]), &config))
	if raw := config["limited_places"]; raw != nil {
		must(json.Unmarshal(raw, &places))
	}
	var periods []struct{ Target, From, To string }
	must(json.Unmarshal(config["access_periods"], &periods))
	at := slices.IndexFunc(periods, func(p struct{ Target, From, To string }) bool {
		return p.Target == target && p.From != "" && p.To == ""
	})
	if at < 0 {
		t.Fatalf("%s 目前沒有受限的期間：%s", target, config["access_periods"])
	}
	key := target + "@" + periods[at].From
	places[key] = slices.Sorted(slices.Values(append(places[key], dirs...)))
	raw, err := json.Marshal(places)
	must(err)
	config["limited_places"] = raw
	text, err := json.MarshalIndent(config, "", "  ")
	must(err)
	want := maps.Clone(before)
	want[file] = string(text) + "\n"
	wantSame(t, want, after)
}

// reach 是一個存取情境實際可讀的條目與可寫的範圍。
type reach struct {
	level       memory.Level
	read, write map[string]bool
	shown       map[string]bool // 匯入的輸出：相關候選的範圍、待分類的項目與讀不出來的索引
}

func (r reach) within(wide reach) bool {
	inside := func(a, b map[string]bool) bool {
		return !slices.ContainsFunc(slices.Collect(maps.Keys(a)), func(k string) bool { return !b[k] })
	}
	return r.level <= wide.level && inside(r.read, wide.read) && inside(r.write, wide.write) && inside(r.shown, wide.shown)
}

func (r reach) add(o reach) reach {
	r.level = max(r.level, o.level)
	maps.Copy(r.read, o.read)
	maps.Copy(r.write, o.write)
	maps.Copy(r.shown, o.shown)
	return r
}

func (r reach) String() string {
	return fmt.Sprintf("%s 可讀 %v 可寫 %v 匯入列出 %v", r.level, slices.Sorted(maps.Keys(r.read)), slices.Sorted(maps.Keys(r.write)), slices.Sorted(maps.Keys(r.shown)))
}

// unique 是只與第 i 筆條目相近的文字，各筆之間沒有相同的相鄰字組。
func unique(i int) string { return strings.Repeat(string(rune('甲'+i)), 8) }

// 逐一產生（偵測到的情境）×（宣告的情境）×（限制），宣告後可讀與可寫的範圍、匯入列出的內容都不超出偵測的結果。
// 沒有偵測到平台或專案時宣告才生效，因此比較的基準保留偵測不到的那幾項宣告。
// 歸屬不明的目錄另外與未登記的目錄比較，也不更寬。
// 環境與對話識別的宣告由每個身分與專案的組合輪流加上，設定 MUNIN_TEST_FULL=1 時全部列舉。
func TestDeclaredContextNeverWidensDetectedContext(t *testing.T) {
	home := newUser(t)
	memoryInit(t, exitOK)
	connectPlatforms(t, home)
	runtimeRoot, library := filepath.Join(home, ".munin"), filepath.Join(home, "agents-memory")
	dirs := map[string]string{"甲": newProject(t, filepath.Join(home, "甲"), "甲"), "乙": newProject(t, filepath.Join(home, "乙"), "乙")}
	idA := idIn(t, munin(t, exitOK, "project-update", "--dir", dirs["甲"], "--summary", "甲"))
	idB := idIn(t, munin(t, exitOK, "project-update", "--dir", dirs["乙"], "--summary", "乙"))
	dirs["歸屬不明"], dirs["未登記"] = newProject(t, filepath.Join(home, "別處", "甲"), "同名"), t.TempDir()
	dirs["可能是乙"] = newProject(t, filepath.Join(home, "別處", "乙"), "同名")
	order := []string{"未登記", "歸屬不明", "可能是乙", "甲", "乙"} // 未登記的結果供其他目錄比較
	full := os.Getenv("MUNIN_TEST_FULL") != ""

	here := environment.Current()
	scopes := []string{"global", "project:" + idA, "project:" + idB, "ai:claude", "ai:codex", "account:claude/default",
		"account:codex/work", "account:codex/other", "environment:" + here, "environment:elsewhere"}
	var text strings.Builder
	for i, scope := range scopes {
		text.WriteString(item(100+i, "標記"+fmt.Sprint(i), "decision", fmt.Sprintf("%q", scope), "active", "", "標記內容 "+unique(i)))
	}
	write(t, filepath.Join(library, "decisions", "all.md"), text.String())
	// 匯入的來源：每一則筆記只與其中一筆條目相近，相關候選因此逐一對應到範圍。另有一份讀不出來的歷史索引。
	var notes strings.Builder
	for i := range scopes {
		fmt.Fprintf(&notes, "- %s\n", unique(i))
	}
	source := filepath.Join(home, "notes.md")
	write(t, source, notes.String())
	if err := memory.AllowImportSource(runtimeRoot, memory.ImportSource{Format: "document", Path: source}, true); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(library, "history", "手寫.md"), "## 手寫的索引\n沒有條目註解\n")

	limits := map[string]func(*memory.AccessSettings){"沒有限制": func(*memory.AccessSettings) {}}
	for _, scope := range scopes[1:] {
		limits[scope+"=隔離"] = limitTo(scope, memory.Isolated)
	}
	for _, scope := range []string{"project:" + idA, "account:claude/default", "ai:codex", "environment:" + here} { // 每類各一個
		limits[scope+"=唯讀"] = limitTo(scope, memory.ReadOnly)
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
		r.read, r.write, r.shown = map[string]bool{}, map[string]bool{}, map[string]bool{}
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
		// 匯入的每一種輸出也不能因宣告而變多。只預覽，不寫入。
		report, err := memory.Import(memory.ImportRequest{RuntimeRoot: runtimeRoot, Context: *context, Here: here, DryRun: true})
		if err != nil {
			return r
		}
		for _, c := range report.Candidates {
			r.shown["待分類:"+c.Text] = true
			for _, e := range c.Related {
				r.shown["相關:"+strings.Join(e.Scope, "+")] = true
			}
		}
		for _, place := range report.Unread {
			r.shown["未讀索引:"+place] = true
		}
		for _, n := range report.Notices {
			r.shown["範圍通知:"+n.Entry] = true
		}
		return r
	}

	identities := [][]string{nil, {"--ai", "none", "--account", "none"}, {"--ai", "claude"}, {"--ai", "codex"},
		{"--ai", "Claude", "--account", "claude/default"}, {"--account", "codex/work", "--ai", "codex"}, {"--ai", "codex", "--account", "codex/other"}, {"--account", "codex/other"}}
	projects := [][]string{nil, {"--project", "none"}, {"--project", idA}, {"--project", idB}}
	places := [][]string{nil, {"--environment", "none", "--conversation", "another"}}
	combinations, narrowed, cell := 0, 0, 0
	for _, platforms := range [][]string{nil, {"claude"}, {"codex"}, {"claude", "codex"}} {
		// 沒有宣告時的範圍。偵測到兩個平台時，沒有宣告只取其中一個，因此兩個都計入。
		detected := func(kept ...string) reach {
			wide := measure(kept)
			if len(platforms) > 1 {
				for _, ai := range platforms {
					wide = wide.add(measure(append(slices.Clone(kept), "--ai", ai)))
				}
			}
			return wide
		}
		for _, name := range slices.Sorted(maps.Keys(limits)) {
			setLimits(t, home, limits[name])
			inPlatforms(t, platforms...)
			t.Setenv(memory.EphemeralEnv, cmp.Or(map[bool]string{true: "1"}[strings.HasPrefix(name, "隨拋標識")], "0"))
			var outside reach
			for _, where := range order {
				t.Chdir(dirs[where])
				cell++
				if where == "未登記" {
					outside = detected("--project", "none")
				} else if unclear := detected(); where != "甲" && where != "乙" && !strings.HasPrefix(name, "隨拋目錄") && !unclear.within(outside) {
					t.Errorf("在%s、平台 %v、%s，比未登記的目錄更寬\n未登記：%s\n歸屬不明：%s", where, platforms, name, outside, unclear)
				}
				baselines := map[string]reach{}
				for i, identity := range identities {
					for j, project := range projects {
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
							wide = detected(kept...)
							baselines[key] = wide
						}
						for k, place := range places {
							if !full && k != (i+j+cell)%len(places) {
								continue
							}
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
	setLimits(t, f.home, limitTo("project:"+f.idA, memory.Isolated))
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

// 只有一份概覽而且讀不到時，這次對話的專案無法辨識。不說出檔案與識別，但仍要計入筆數並警告必要規則不完整：不說不等於不算。
func TestUnreadableOnlyOverviewIsCountedWithoutBeingNamed(t *testing.T) {
	home := newUser(t)
	memoryInit(t, exitOK)
	dir := newProject(t, filepath.Join(home, "甲"), "甲")
	id := idIn(t, munin(t, exitOK, "project-update", "--dir", dir, "--summary", "甲"))
	path := filepath.Join(home, "agents-memory", "project-overviews", id+".md")
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(path, 0o600) })
	if _, err := os.ReadFile(path); err == nil {
		t.Skip("這個環境的權限設定擋不住讀取")
	}
	t.Chdir(dir)
	for _, args := range [][]string{{"memory-read"}, {"memory-check", "合成"}, {"memory-search", "合成"}} {
		out := munin(t, exitOK, args...)
		wantContains(t, out, "必要規則不完整", "另有 1 筆因專案或適用範圍無法辨識而未提供")
		wantLacks(t, out, id, "project-overviews")
	}
}

// 以真的會產生範圍通知、未讀索引與搜尋主題的資料確認：在已登記的目錄宣告任何專案，匯入與深入搜尋的輸出都與沒有宣告時相同。
func TestDeclaredProjectNeverChangesImportOutputs(t *testing.T) {
	f := newImport(t)
	other := idIn(t, munin(t, exitOK, "project-update", "--dir", newProject(t, f.path("work", "c"), "丙"), "--name", "丙"))
	munin(t, exitOK, "memory-access", "--limit", "project:"+f.idB+"=isolated")
	t.Chdir(f.a)
	const topic = "合成的甲對話主題"
	claudeChat(t, f.path("chats"), 1, f.a, said{"user", "2026-02-02", topic})
	allow(t, "claude-sessions", f.path("chats"))
	prefer(t, "history_import=full")
	munin(t, exitOK, "memory-import")
	index, _ := filepath.Glob(filepath.Join(f.library, "history", "2026-*.md"))
	if len(index) != 1 {
		t.Fatalf("索引：%q", index)
	}
	widened := strings.Replace(readFile(t, index[0]), `"scope":["project:`+f.idA+`"]`, `"scope":["global"]`, 1)
	write(t, filepath.Join(f.library, "history", "寫壞.md"), "## 合成\n<!-- munin {\"id\": -->\n")
	record := readFile(t, f.path(".munin", "import-record.json"))
	var base, deep string
	for i, project := range []string{"", f.idA, f.idB, other, "none"} {
		write(t, index[0], widened) // 每一種宣告都從相同的狀態開始
		write(t, f.path(".munin", "import-record.json"), record)
		var declared []string
		if project != "" {
			declared = []string{"--project", project}
		}
		out := munin(t, exitOK, append([]string{"memory-import"}, declared...)...)
		found := munin(t, exitOK, append(append([]string{"memory-search", "--deep"}, declared...), topic)...)
		if i == 0 {
			base, deep = out, found
			wantContains(t, base, "限制已失效", "查不到也不更新")
			wantContains(t, deep, topic)
			continue
		}
		normal := func(text string) string { return anyEntryID.ReplaceAllString(text, "m-X") }
		if normal(out) != normal(base) || normal(found) != normal(deep) {
			t.Errorf("宣告 %s 之後輸出不同：\n%s\n---- 沒有宣告\n%s", project, out, base)
		}
	}
}
