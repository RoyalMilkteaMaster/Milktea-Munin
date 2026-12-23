package memory_test

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"milktea-munin/memory"
)

// library 建立隔離的記憶庫與本機狀態，回傳兩者的位置。
func library(t *testing.T) (runtimeRoot, dataRoot string) {
	t.Helper()
	home := t.TempDir()
	for _, name := range []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR"} {
		t.Setenv(name, "")
	}
	runtimeRoot = filepath.Join(home, ".munin")
	report, err := memory.Init(memory.InitOptions{Home: home, RuntimeRoot: runtimeRoot})
	if err != nil {
		t.Fatal(err)
	}
	return runtimeRoot, report.DataRoot
}

func configure(t *testing.T, runtimeRoot string, change func(*memory.AccessSettings)) {
	t.Helper()
	if err := memory.UpdateAccessSettings(runtimeRoot, true, change); err != nil {
		t.Fatal(err)
	}
}

func limit(target string, level memory.Level) func(*memory.AccessSettings) {
	return func(s *memory.AccessSettings) { s.SetLimit(target, level) }
}

func open(t *testing.T, runtimeRoot string, c memory.Context) *memory.Access {
	t.Helper()
	a, err := memory.OpenAccess(runtimeRoot, c)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	err := os.Symlink(target, link)
	if err != nil && runtime.GOOS == "windows" {
		t.Skip("目前帳號無法建立符號連結")
	}
	if err != nil {
		t.Fatal(err)
	}
}

// want 核對讀取、寫入與同步是否如預期允許。
func want(t *testing.T, a *memory.Access, r memory.Resource, read, write, sync bool) {
	t.Helper()
	for _, c := range []struct {
		name    string
		op      memory.Operation
		allowed bool
	}{{"讀取", memory.Read, read}, {"寫入", memory.Write, write}, {"同步", memory.Sync, sync}} {
		err := a.Check(c.op, r)
		var restricted *memory.Restricted
		if err != nil && !errors.As(err, &restricted) {
			t.Fatalf("%s：非預期錯誤 %v", c.name, err)
		}
		if (err == nil) != c.allowed {
			t.Errorf("%s：允許=%v，預期 %v（%v）", c.name, err == nil, c.allowed, err)
		}
	}
}

var (
	work     = memory.Context{AI: "codex", Account: "codex/work", Project: "p-a", Environment: "wsl"}
	personal = memory.Context{AI: "claude", Account: "claude/personal", Project: "p-b", Environment: "wsl"}
	shared   = memory.Resource{Path: "PREFERENCES.md", Scope: []string{"global"}}
	entryA   = memory.Resource{Path: "project-overviews/a.md", Scope: []string{"project:p-a"}}
	entryB   = memory.Resource{Path: "project-overviews/b.md", Scope: []string{"project:p-b"}}
)

func TestAccountsAndProjectsShareUntilLimited(t *testing.T) {
	root, _ := library(t)
	for _, c := range []memory.Context{work, personal} {
		for _, r := range []memory.Resource{shared, entryA, entryB} {
			want(t, open(t, root, c), r, true, true, true)
		}
	}

	// 限制帳號只影響該帳號。
	configure(t, root, limit("account:claude/personal", memory.ReadOnly))
	want(t, open(t, root, personal), shared, true, false, false)
	want(t, open(t, root, work), shared, true, true, true)

	// 隔離專案後，專案內的對話與其他專案都不能取用它的內容。
	configure(t, root, limit("project:p-b", memory.Isolated))
	want(t, open(t, root, personal), shared, false, false, false)
	want(t, open(t, root, work), entryB, false, false, false)
	want(t, open(t, root, work), entryA, true, true, true)
	handEdited := entryB
	handEdited.Scope = []string{"Project: P-B "}
	want(t, open(t, root, work), handEdited, false, false, false)

	// 切換到未受限的專案，帳號限制仍然有效。
	switched := personal
	switched.Project = "p-a"
	want(t, open(t, root, switched), entryA, true, false, false)

	configure(t, root, limit("environment:windows", memory.Isolated))
	want(t, open(t, root, work), shared, true, true, true)
	windows := work
	windows.Environment = "windows"
	want(t, open(t, root, windows), shared, false, false, false)
}

func TestUnidentifiedContextGetsStrictestLimit(t *testing.T) {
	root, _ := library(t)
	unknown := work
	unknown.Account = ""
	want(t, open(t, root, unknown), shared, true, true, true)

	configure(t, root, limit("account:claude/personal", memory.ReadOnly))
	a := open(t, root, unknown)
	want(t, a, shared, true, false, false)
	if !strings.Contains(strings.Join(a.Gaps, ""), "帳號") {
		t.Errorf("未回報無法辨識帳號：%v", a.Gaps)
	}

	configure(t, root, limit("project:p-b", memory.Isolated))
	unknown = work
	unknown.Project = ""
	want(t, open(t, root, unknown), shared, false, false, false)
	unknown.Project = memory.None
	want(t, open(t, root, unknown), shared, true, true, true)
}

func TestAccessSettingsFailClosed(t *testing.T) {
	root, _ := library(t)
	config := filepath.Join(root, "config.json")
	valid, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		`{"access_limits": {"project:p-a": "readonly"}}`,
		`{"access_limits": {"projct:p-a": "isolated"}}`,
		`{"access_limits": {"project:": "isolated"}}`,
		`{"access_limits": ["project:p-a"]}`,
		`{壞掉`,
	} {
		if err := os.WriteFile(config, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := memory.OpenAccess(root, work); err == nil {
			t.Errorf("無效的設定應回報錯誤：%s", bad)
		}
	}
	if err := os.WriteFile(config, valid, 0o600); err != nil {
		t.Fatal(err)
	}

	// 收緊立即生效，放寬須由使用者確認。
	if err := memory.UpdateAccessSettings(root, false, limit("account:codex/work", memory.ReadOnly)); err != nil {
		t.Fatal(err)
	}
	var question *memory.NeedsConfirmation
	if err := memory.UpdateAccessSettings(root, false, limit("account:codex/work", memory.ReadWrite)); !errors.As(err, &question) {
		t.Errorf("放寬限制應先確認：%v", err)
	}
	want(t, open(t, root, work), shared, true, false, false)
	if err := memory.UpdateAccessSettings(root, true, limit("acount:x", memory.Isolated)); err == nil {
		t.Error("不認得的限制對象應拒絕保存")
	}
}

func ephemeral(level memory.Level) func(*memory.AccessSettings) {
	return func(s *memory.AccessSettings) { s.Ephemeral = level }
}

func TestEphemeralChatFollowsEnvironmentMarker(t *testing.T) {
	root, _ := library(t)
	chat := work
	chat.Ephemeral, chat.Conversation = "1", "chat-default"
	want(t, open(t, root, chat), shared, true, false, false)

	configure(t, root, ephemeral(memory.Isolated))
	chat.Conversation = "chat-isolated"
	want(t, open(t, root, chat), shared, false, false, false)
	want(t, open(t, root, work), shared, true, true, true)

	// 正常模式仍受帳號與專案限制。
	configure(t, root, ephemeral(memory.ReadWrite))
	chat.Conversation = "chat-normal"
	want(t, open(t, root, chat), shared, true, true, true)
	configure(t, root, limit("project:p-a", memory.ReadOnly))
	want(t, open(t, root, chat), shared, true, false, false)
	configure(t, root, func(s *memory.AccessSettings) { delete(s.Limits, "project:p-a") })

	// 對話開始後才放寬，不影響已在唯讀或隔離下進行的對話，即使後來遺失標識。
	for id, read := range map[string]bool{"chat-default": true, "chat-isolated": false} {
		chat.Conversation = id
		want(t, open(t, root, chat), shared, read, false, false)
		resumed := work
		resumed.Conversation = id
		want(t, open(t, root, resumed), shared, read, false, false)
	}
}

func TestEphemeralMarkerSources(t *testing.T) {
	root, _ := library(t)
	scratch := t.TempDir()
	configure(t, root, func(s *memory.AccessSettings) { s.EphemeralDirs = []string{scratch} })
	link := filepath.Join(t.TempDir(), "link")
	symlink(t, scratch, link)
	for _, c := range []struct {
		dir, marker string
		writable    bool
	}{
		{filepath.Dir(scratch), "", true},
		{filepath.Dir(scratch), "0", true},
		{scratch + "-other", "false", true},
		{filepath.Dir(scratch), "true", false},
		{filepath.Dir(scratch), "看不懂的值", false},
		{scratch, "", false},
		{filepath.Join(scratch, "deleted", "chat"), "", false},
		{filepath.Join(link, "chat"), "0", false},
		{"", "", false}, // 已指定隨拋目錄卻不知道位置時從嚴
		{"relative", "", false},
		{"", "0", true},
	} {
		chat := work
		chat.Dir, chat.Ephemeral = c.dir, c.marker
		a := open(t, root, chat)
		if got := a.Check(memory.Write, shared) == nil; got != c.writable {
			t.Errorf("目錄 %q、標識 %q：可寫=%v，預期 %v", c.dir, c.marker, got, c.writable)
		}
	}

	if a := open(t, root, memory.Context{Dir: filepath.Dir(scratch)}); !strings.Contains(strings.Join(a.Gaps, ""), "隨拋標識") {
		t.Errorf("未提供標識時應回報能力限制：%v", a.Gaps)
	}
	if a := open(t, root, memory.Context{Ephemeral: "1"}); !strings.Contains(strings.Join(a.Gaps, ""), "對話識別") {
		t.Errorf("無法記錄對話時應回報限制：%v", a.Gaps)
	}
}

// 匯入由一般對話或 Keeper 執行，來源限制仍以原對話為準。
func TestReadOnlyChatCannotBeImportedLater(t *testing.T) {
	root, _ := library(t)
	scratch := t.TempDir()
	configure(t, root, func(s *memory.AccessSettings) { s.EphemeralDirs = []string{scratch} })
	start := func(id string) {
		chat := personal
		chat.Conversation, chat.Ephemeral = id, "1"
		open(t, root, chat)
	}
	keeper := memory.Context{AI: memory.None, Account: memory.None, Project: memory.None, Environment: "wsl", Ephemeral: "0"}
	from := func(id, dir string) memory.Resource {
		origin := personal // 原生紀錄通常不含標識
		origin.Conversation, origin.Dir = id, dir
		return memory.Resource{Path: "history/2026-01.md", Scope: []string{"global"}, Origins: []memory.Context{origin}}
	}
	elsewhere := filepath.Dir(scratch)

	start("read-only")
	configure(t, root, ephemeral(memory.Isolated))
	start("isolated")
	configure(t, root, ephemeral(memory.ReadWrite))
	start("normal")

	a := open(t, root, keeper)
	want(t, a, from("read-only", elsewhere), true, false, false)
	want(t, a, from("isolated", elsewhere), false, false, false)
	want(t, a, from("normal", elsewhere), true, true, true)
	want(t, a, from("ordinary", elsewhere), true, true, true)
	// 從未接入 Munin 的隨拋對話沒有紀錄，仍由工作目錄辨識。
	want(t, a, from("never-seen", scratch), true, false, false)
	want(t, a, from("normal", scratch), true, true, true)

	// 混合來源取最嚴的一項，帳號後來受限時也停止匯入。
	mixed := from("normal", elsewhere)
	mixed.Origins = append(mixed.Origins, from("read-only", elsewhere).Origins...)
	want(t, a, mixed, true, false, false)
	configure(t, root, limit("account:claude/personal", memory.Isolated))
	want(t, open(t, root, keeper), from("ordinary", elsewhere), false, false, false)
}

func TestUnrecordableEphemeralChatIsRefused(t *testing.T) {
	root, _ := library(t)
	if err := os.WriteFile(filepath.Join(root, "ephemeral-chats"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	chat := work
	chat.Conversation, chat.Ephemeral = "chat", "1"
	if _, err := memory.OpenAccess(root, chat); err == nil {
		t.Error("無法記錄隨拋對話時不應開放存取，否則稍後匯入無從辨識")
	}
}

func derived(path string, scope []string, from ...memory.Resource) memory.Resource {
	return memory.Resource{Path: path, Scope: scope, From: from}
}

func TestLocalOnlyContentStaysOnDevice(t *testing.T) {
	root, data := library(t)
	a := open(t, root, work)
	global := []string{"global"}
	private := memory.Resource{Path: "private/note.md", Scope: global}
	want(t, a, private, true, true, false)
	for _, path := range []string{"notes/../private/note.md", "Private/note.md", "private"} {
		if a.Check(memory.Sync, memory.Resource{Path: path}) == nil {
			t.Errorf("%s 不應可同步", path)
		}
	}

	// 摘要與索引只能留在 private/ 或本機狀態，經過多層衍生也一樣。
	want(t, a, derived("MEMORY.md", global, shared, private), true, false, false)
	want(t, a, derived("private/summary.md", global, shared, private), true, true, false)
	want(t, a, derived(memory.LocalState, global, private), true, true, false)
	want(t, a, derived("daily/2026-01-06.md", global, derived(memory.LocalState, global, private)), true, false, false)
	want(t, a, derived("daily/2026-01-06.md", global, derived("", global, private)), true, false, false)
	want(t, a, derived("daily/2026-01-06.md", global, shared), true, true, true)
	want(t, a, derived("Private/summary.md", global, private), true, false, false) // .gitignore 不排除此寫法

	// 位置不明或超出記憶庫時不寫入也不同步。
	want(t, a, memory.Resource{Scope: global}, true, false, false)
	for _, path := range []string{"../outside.md", data} {
		want(t, a, memory.Resource{Path: path}, false, false, false)
	}

	// 符號連結不能改變內容的限制。
	outside := t.TempDir()
	if err := os.Mkdir(filepath.Join(data, "private"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{
		"alias": filepath.Join(data, "private"), "outside": outside, "private/shared": filepath.Join(data, "daily"),
	} {
		if err := os.MkdirAll(target, 0o700); err != nil {
			t.Fatal(err)
		}
		symlink(t, target, filepath.Join(data, name))
	}
	alias := memory.Resource{Path: "alias/note.md", Scope: global}
	want(t, a, alias, true, true, false)
	want(t, a, derived("MEMORY.md", global, alias), true, false, false)
	want(t, a, memory.Resource{Path: "outside/note.md"}, true, false, false)
	want(t, a, derived("private/shared/note.md", global, private), true, false, false)
	want(t, a, memory.Resource{Path: "private/shared/note.md"}, true, false, false)
}

func TestDerivedContentKeepsSourceLimits(t *testing.T) {
	root, _ := library(t)
	a := open(t, root, work)
	projectA, both := []string{"project:p-a"}, []string{"project:p-a", "project:p-b"}

	// 專案內容的摘要不能標成全域，也不能改掛到另一個專案。
	want(t, a, derived("MEMORY.md", []string{"global"}, entryA), false, false, false)
	want(t, a, derived("MEMORY.md", nil, entryA), false, false, false)
	want(t, a, derived("MEMORY.md", []string{"project:p-b"}, entryA), false, false, false)
	want(t, a, derived("MEMORY.md", projectA, entryA, shared), true, true, true)
	want(t, a, derived("MEMORY.md", projectA, entryA, entryB), false, false, false)
	want(t, a, derived("MEMORY.md", both, entryA, entryB), true, true, true)

	// 唯讀專案的既有內容可以同步，但不能再寫入衍生內容。
	configure(t, root, limit("project:p-b", memory.ReadOnly))
	a = open(t, root, work)
	want(t, a, entryB, true, false, true)
	want(t, a, derived("MEMORY.md", both, entryB), true, false, true)

	// 隔離後，任何位置的衍生內容都不能讀取、保存或同步，Keeper 也一樣。
	configure(t, root, limit("project:p-b", memory.Isolated))
	keeper := memory.Context{AI: memory.None, Account: memory.None, Project: memory.None, Environment: "wsl", Ephemeral: "0"}
	for _, c := range []memory.Context{work, keeper} {
		a = open(t, root, c)
		for _, path := range []string{"MEMORY.md", "private/index.md", memory.LocalState} {
			want(t, a, derived(path, both, entryB), false, false, false)
		}
		want(t, a, derived(memory.LocalState, []string{"global"}, derived("", both, entryB)), false, false, false)
		err := a.Check(memory.Read, entryB)
		if err == nil || strings.Contains(err.Error(), "p-b") {
			t.Errorf("受限訊息不應透露隔離對象：%v", err)
		}
	}

	// 唯讀聊天的摘要不能改由其他對話保存。
	chat := memory.Context{AI: "codex", Account: "codex/work", Project: "p-a", Environment: "wsl", Conversation: "chat", Ephemeral: "1"}
	open(t, root, chat)
	chat.Ephemeral = ""
	summary := derived("daily/2026-01-06.md", projectA, memory.Resource{Scope: projectA, Origins: []memory.Context{chat}})
	want(t, open(t, root, keeper), summary, true, false, false)
}

// 紀錄的是實際生效的等級，包含當時的帳號與專案限制。
func TestEphemeralChatRecordsEffectiveLevel(t *testing.T) {
	root, _ := library(t)
	configure(t, root, ephemeral(memory.ReadWrite))
	keeper := memory.Context{AI: memory.None, Account: memory.None, Project: memory.None, Environment: "wsl", Ephemeral: "0"}
	imported := func(chat memory.Context) memory.Resource {
		chat.Ephemeral = "" // 原生紀錄通常不含標識
		return memory.Resource{Path: "history/2026-01.md", Scope: []string{"global"}, Origins: []memory.Context{chat}}
	}

	first, later := work, work
	first.Conversation, first.Ephemeral = "limited-from-start", "1"
	later.Conversation, later.Ephemeral = "limited-later", "1"
	open(t, root, later)
	want(t, open(t, root, keeper), imported(later), true, true, true)

	configure(t, root, limit("project:p-a", memory.ReadOnly))
	open(t, root, first)
	later.Ephemeral = "" // 已記錄的對話遺失標識後仍要補記
	open(t, root, later)
	configure(t, root, func(s *memory.AccessSettings) { delete(s.Limits, "project:p-a") })
	want(t, open(t, root, keeper), imported(first), true, false, false)
	want(t, open(t, root, keeper), imported(later), true, false, false)
}

func TestLocalOnlyWritesCannotBeRedirected(t *testing.T) {
	global := []string{"global"}
	source := memory.Resource{Path: "private/source.md", Scope: global}

	root, data := library(t)
	if err := os.MkdirAll(filepath.Join(data, "private"), 0o700); err != nil {
		t.Fatal(err)
	}
	symlink(t, filepath.Join("..", "daily", "nonexistent.md"), filepath.Join(data, "private", "x.md"))
	symlink(t, "missing", filepath.Join(data, "private", "dir"))
	symlink(t, filepath.Join("private", "nonexistent.md"), filepath.Join(data, "alias.md"))
	symlink(t, "loop.md", filepath.Join(data, "loop.md"))
	a := open(t, root, work)
	want(t, a, derived("private/x.md", global, source), true, false, false)
	want(t, a, derived("private/dir/note.md", global, source), true, false, false)
	want(t, a, memory.Resource{Path: "alias.md", Scope: global}, true, false, false)
	want(t, a, memory.Resource{Path: "loop.md", Scope: global}, true, false, false)
	want(t, a, derived("private/new/note.md", global, source), true, true, false)

	// private/ 本身被導向庫內或庫外的其他位置。
	for _, target := range []string{"daily", t.TempDir()} {
		root, data = library(t)
		if err := os.Mkdir(filepath.Join(data, "daily"), 0o700); err != nil {
			t.Fatal(err)
		}
		symlink(t, target, filepath.Join(data, "private"))
		want(t, open(t, root, work), derived("private/note.md", global, source), true, false, false)
	}
}
