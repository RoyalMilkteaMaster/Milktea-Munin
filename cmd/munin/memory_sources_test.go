package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"milktea-munin/memory"
)

// cites 讓 item 產生的條目以 sources 為來源。
func cites(text string, sources ...string) string {
	quoted := make([]string, len(sources))
	for i, source := range sources {
		quoted[i] = fmt.Sprintf("%q", source)
	}
	return strings.Replace(text, `"user:2026-01-05"`, strings.Join(quoted, ","), 1)
}

// sourceForms 是引用甲專案、codex、帳號或環境的各種寫法，都已隔離。relay 是引用甲的條目，但自己標為全域的一筆。
func restrictedSources(f readFixture) map[string]string {
	red := fmt.Sprintf("m-%016x", 4)
	return map[string]string{
		"條目識別":      "memory:" + red,
		"全形與大寫":     "MEMORY:" + strings.Replace(red, "m-", "Ｍ-", 1),
		"識別加上片段":    "memory:" + red + "#1",
		"沒有 memory": "見:" + red,
		"檔案":        "file:lessons/red/data.md",
		"檔案的其他寫法":   `file:.\lessons\\red\x\..\data.md`,
		"概覽檔案":      "file:project-overviews/" + f.idA + ".md",
		"專案":        "project:" + f.idA,
		"專案內的文件":    "project:" + f.idA + "/docs/x.md",
		"內含專案識別":    "wiki:notes/" + f.idA,
		"平台":        "ai:codex",
		"平台的對話":     "codex:" + conversation(7),
		"帳號":        "account:codex/work",
		"環境":        "environment:elsewhere",
		"轉一手":       "memory:m-00000000000000f0",
		"轉一手的檔案":    "file:decisions/relay.md",
	}
}

// asClaude 說明目前的對話不在隔離的平台與帳號中，沒有說明時從嚴視為受限。
var asClaude = []string{"--ai", "claude", "--account", "claude/home"}

func isolateSources(s *memory.AccessSettings, f readFixture) {
	for _, target := range []string{"project:" + f.idA, "ai:codex", "account:codex/work", "environment:elsewhere"} {
		s.SetLimit(target, memory.Isolated)
	}
}

// 來源受限時，把文字寫成條目的每一條路都拒絕，檔案不變。解除之後同樣的命令成功，因此拒絕的原因就是來源。
func TestRestrictedSourcesAreNotSaved(t *testing.T) {
	for name, source := range restrictedSources(readFixture{idA: "p-00000000000000aa"}) {
		t.Run(name, func(t *testing.T) {
			f := newReadFixture(t)
			t.Setenv(memory.EphemeralEnv, "0")
			source = strings.ReplaceAll(source, "p-00000000000000aa", f.idA)
			f.add(t, "decisions/relay.md", cites(item(0xf0, "轉述", "decision", `"global"`, "active", "", "轉述正文"), "memory:m-0000000000000004"))
			f.add(t, "decisions/mine.md", item(0xf1, "既有決策", "decision", `"global"`, "active", "", "既有正文"))
			f.add(t, "decisions/cited.md", cites(item(0xf2, "已引用", "decision", `"global"`, "active", "", "已引用正文"), source))
			f.add(t, "decisions/cited.md", cites(item(0xf3, "候選", "decision", `"global"`, "pending", "", "候選正文"), source))
			f.add(t, "decisions/cited.md", cites(item(0xf4, "既有決策", "decision", `"global"`, "pending", `,"replaces":"m-00000000000000f1"`, "更正候選"), source))
			t.Chdir(f.b)
			if name == "平台的對話" { // 寫出完整的對話識別時一律核對那個對話，解除之後要讀得到才能引用
				root := filepath.Join(f.home, "codex-chats")
				codexChat(t, root, 7, f.b, said{"user", "2026-01-02", "合成的對話"})
				allow(t, "codex-sessions", root, "--source-account", "codex/work")
			}
			versions := map[string]string{}
			for _, status := range []string{"active", "pending"} {
				for _, e := range stored(t, f.library, status) {
					versions[e.ID] = e.Version()
				}
			}
			at := func(n int) []string {
				id := fmt.Sprintf("m-%016x", n)
				return []string{"--id", id, "--seen", versions[id]}
			}
			with := func(command string, args ...[]string) []string {
				return append(append([]string{command}, asClaude...), slices.Concat(args...)...)
			}
			calls := [][]string{
				with("memory-write", []string{"--basis", "requested", "--kind", "decision", "--scope", "global", "--title", "衍生", "--body", "DERIVED", "--source", source}),
				with("memory-write", []string{"--basis", "handoff", "--kind", "daily", "--scope", "global", "--title", "交接", "--body", "DERIVED", "--source", source}),
				with("memory-write", []string{"--basis", "inferred", "--kind", "rule", "--scope", "global", "--title", "推測", "--body", "DERIVED", "--source", source, "--private"}),
				with("memory-write", []string{"--basis", "requested", "--body", "DERIVED", "--source", source}, at(0xf1)),
				with("memory-write", []string{"--basis", "requested", "--source", source}, at(0xf1)),
				with("memory-write", []string{"--basis", "requested", "--body", "DERIVED"}, at(0xf2)),
				with("memory-pending", at(0xf3), []string{"--accept"}),
				with("memory-pending", at(0xf4), []string{"--accept", "--current", versions["m-00000000000000f1"]}),
			}
			setLimits(t, f.home, func(s *memory.AccessSettings) { isolateSources(s, f) })
			before := libraryState(t, f.home)
			for _, args := range calls {
				code, out := call(args...)
				if code != exitFailed || !strings.Contains(out, "受限") {
					t.Errorf("munin %v 結束碼 %d，應拒絕：\n%s", args, code, out)
				}
			}
			wantSame(t, before, libraryState(t, f.home))

			setLimits(t, f.home, func(*memory.AccessSettings) {})
			for _, args := range calls {
				if code, out := call(args...); code != exitOK && code != exitNeedsConfirm {
					t.Errorf("解除之後 munin %v 結束碼 %d：\n%s", args, code, out)
				}
			}
		})
	}
}

// 唯讀的來源可以讀取引用它的內容，但不能再寫成新的條目。
func TestReadOnlySourcesCanBeReadButNotSaved(t *testing.T) {
	f := newReadFixture(t)
	t.Setenv(memory.EphemeralEnv, "0")
	f.add(t, "decisions/cited.md", cites(item(0xf2, "已引用", "decision", `"global"`, "active", "", "已引用正文"), "memory:m-0000000000000004"))
	t.Chdir(f.b)
	setLimits(t, f.home, limitTo("project:"+f.idA, memory.ReadOnly))
	wantContains(t, munin(t, exitOK, "memory-search", "已引用"), "已引用正文")
	wantContains(t, remember(t, exitFailed, preference("衍生", "DERIVED", "--source", "memory:m-0000000000000004")...), "受限")
	remember(t, exitOK, preference("一般", "正文", "--source", "memory:m-0000000000000001")...)
}

// 已經存在、來源受限的條目，任何提供內容的命令都不說出來。解除之後才提供。
func TestRestrictedSourcesAreNotOffered(t *testing.T) {
	for name, source := range restrictedSources(readFixture{idA: "p-00000000000000aa"}) {
		t.Run(name, func(t *testing.T) {
			f := newReadFixture(t)
			t.Setenv(memory.EphemeralEnv, "0")
			source = strings.ReplaceAll(source, "p-00000000000000aa", f.idA)
			// 引用在被引用的以前與以後都要成立，因此放在列舉順序最前面的檔案。
			f.add(t, "archive/old.md", cites(item(0xe1, "衍生封存", "decision", `"global"`, "active", "", "DERIVED"), source))
			f.add(t, "PREFERENCES.md", cites(item(0xe2, "衍生偏好", "preference", `"global"`, "active", "", "DERIVED"), source))
			f.add(t, "RULES.md", cites(item(0xe3, "衍生規則", "rule", `"global"`, "active", "", "DERIVED"), source))
			f.add(t, "decisions/relay.md", cites(item(0xf0, "轉述", "decision", `"global"`, "active", "", "DERIVED"), "memory:m-0000000000000004"))
			f.add(t, "decisions/cited.md", cites(item(0xe4, "衍生候選", "decision", `"global"`, "pending", "", "DERIVED"), source))
			f.add(t, "lessons/red/wide.md", cites(lesson(0xe5, "red", "衍生紅燈", `"global"`, "DERIVED"), source))
			f.add(t, "private/PREFERENCES.md", cites(item(0xe6, "衍生本機", "preference", `"global"`, "active", "", "DERIVED"), source))
			t.Chdir(f.b)
			version := ""
			for _, e := range stored(t, f.library, "active") {
				if e.Title == "衍生偏好" {
					version = e.Version()
				}
			}
			calls := [][]string{{"memory-read", "--budget", "4000"}, {"memory-check", "--budget", "4000", "衍生"}, {"memory-search", "--budget", "4000", "衍生"}, {"memory-search", "--deep", "--budget", "4000", "衍生"},
				{"memory-search", "--continue", version[:8] + ":0"}, {"memory-pending"}}
			for i, args := range calls {
				calls[i] = append([]string{args[0]}, append(slices.Clone(asClaude), args[1:]...)...)
				wantContains(t, munin(t, exitOK, calls[i]...), "DERIVED")
			}
			setLimits(t, f.home, func(s *memory.AccessSettings) { isolateSources(s, f) })
			for _, args := range calls {
				wantLacks(t, munin(t, exitOK, args...), "DERIVED", "衍生偏好", "衍生候選", "衍生規則", "衍生紅燈", f.idA)
			}
			for _, args := range [][]string{{"memory-archive"}, {"memory-forget"}} {
				wantContains(t, munin(t, exitFailed, append(append(args, asClaude...), "--id", "m-00000000000000e2", "--seen", version)...), "受限")
			}
			wantContains(t, munin(t, exitOK, append(append([]string{"memory-search"}, asClaude...), "回覆語言")...), "使用繁體中文回覆。") // 其他內容照常提供
		})
	}
}

// 概覽的來源受限時，查詢與更新專案都拒絕。
func TestOverviewWithRestrictedSource(t *testing.T) {
	f := newReadFixture(t)
	t.Setenv(memory.EphemeralEnv, "0")
	path := filepath.Join(f.library, "project-overviews", f.idB+".md")
	version := seen(t, f.b)
	write(t, path, strings.Replace(readFile(t, path), `"sources":[`, `"sources":["memory:m-0000000000000004",`, 1))
	t.Chdir(f.b)
	version = seen(t, f.b)
	wantContains(t, munin(t, exitOK, "project-show"), "乙簡介")
	setLimits(t, f.home, limitTo("project:"+f.idA, memory.Isolated))
	before := libraryState(t, f.home)
	for _, args := range [][]string{{"project-show"}, {"project-show", "--project", f.idB}, {"project-update", "--seen", version, "--progress", "新進度"}} {
		out := munin(t, exitFailed, args...)
		wantContains(t, out, "受限")
		wantLacks(t, out, "乙簡介", "乙進度")
	}
	wantSame(t, before, libraryState(t, f.home))
}

// 已刪除的隔離來源，同步記下過它時仍然算數，與同步不送出的判定相同。
func TestDeletedRestrictedSourceStillCounts(t *testing.T) {
	f := newReadFixture(t)
	t.Setenv(memory.EphemeralEnv, "0")
	f.add(t, "decisions/cited.md", cites(item(0xf2, "已引用", "decision", `"global"`, "active", "", "DERIVED"), "memory:m-0000000000000004"))
	t.Chdir(f.b)
	setLimits(t, f.home, limitTo("project:"+f.idA, memory.Isolated))
	write(t, filepath.Join(f.home, ".munin", "sync-limits.json"), `[{"path":"lessons/red/data.md","id":"m-0000000000000004","owners":["project:`+f.idA+`"]}]`)
	os.Remove(filepath.Join(f.library, "lessons", "red", "data.md"))
	wantLacks(t, munin(t, exitOK, "memory-search", "已引用"), "DERIVED")
	wantContains(t, remember(t, exitFailed, preference("衍生", "x", "--source", "memory:m-0000000000000004")...), "受限")

	write(t, filepath.Join(f.home, ".munin", "sync-limits.json"), `{`) // 讀不出來時不能當成沒有限制
	munin(t, exitFailed, "memory-search", "已引用")
	setLimits(t, f.home, func(*memory.AccessSettings) {})
	wantContains(t, munin(t, exitOK, "memory-search", "已引用"), "DERIVED")
}

// sourceChats 是甲、乙專案各自的對話，來源都已授權。
func sourceChats(t *testing.T) (f importFixture, save func(source string, more ...string) (int, string)) {
	f = newImport(t)
	t.Setenv(memory.EphemeralEnv, "0")
	root := f.path("chats")
	claudeChat(t, root, 1, f.a, said{"user", "2026-01-02", "甲的對話"})
	claudeChat(t, root, 2, f.b, said{"user", "2026-01-02", "乙的對話"})
	allow(t, "claude-sessions", root)
	n := 0
	return f, func(source string, more ...string) (int, string) {
		n++
		return call(append([]string{"memory-write", "--project", "none", "--basis", "handoff", "--kind", "daily", "--scope", "global", "--title", fmt.Sprint("交接", n), "--body", fmt.Sprint("正文", n), "--source", source}, more...)...)
	}
}

// 以對話為來源時，與 memory-history 對同一個對話的判定相同，另含受限的期間。
func TestRestrictedChatIsNotASource(t *testing.T) {
	forms := func(n int) []string {
		id := chatItem("claude", conversation(n))
		return []string{id, id + "@1-2", strings.ToUpper(id), "對話:" + id, "claude:" + conversation(n), "claude-chat:" + strings.ToUpper(conversation(n)), "claude-sessions:" + conversation(n), "file:chats/" + conversation(n) + ".jsonl", "claude:" + strings.TrimPrefix(id, "claude-chat:")}
	}
	want := func(t *testing.T, code int, got int, source, out string) {
		t.Helper()
		if got != code || code == exitFailed && !strings.Contains(out, "受限") {
			t.Errorf("來源 %s 結束碼 %d，預期 %d：\n%s", source, got, code, out)
		}
	}
	for _, level := range []memory.Level{memory.Isolated, memory.ReadOnly} {
		t.Run(level.String(), func(t *testing.T) {
			f, save := sourceChats(t)
			f.now(t, 1, f.a) // 訊息在受限的期間內
			memoryAccess(t, exitOK, "--limit", "project:"+f.idA+"="+level.String())
			f.now(t, 1, f.a)
			before := snapshot(t, f.library) // 本機設定會記下讀過的對話位置，與 memory-history 相同
			for _, source := range forms(1) {
				code, out := save(source)
				want(t, exitFailed, code, source, out)
			}
			wantSame(t, before, snapshot(t, f.library))
			for _, source := range forms(2) {
				code, out := save(source)
				want(t, exitOK, code, source, out)
			}
			// 解除之後，整個對話都在期間內的仍然拒絕。
			memoryAccess(t, exitOK, "--limit", "project:"+f.idA+"=read-write", "--confirm")
			munin(t, exitOK, "memory-history", forms(1)[0])
			before = snapshot(t, f.library)
			for _, source := range forms(1) {
				code, out := save(source)
				want(t, exitFailed, code, source, out)
			}
			code, out := save(forms(1)[0], "--conversation", conversation(1)) // 在原本的對話
			want(t, exitFailed, code, "原本的對話", out)
			wantSame(t, before, snapshot(t, f.library))
			// 另有期間以外的訊息時可以。
			claudeChat(t, f.path("chats"), 1, f.a, said{"user", "2026-01-02", "限制以前"}, said{"user", time.Now().Add(time.Hour).UTC().Format(time.DateOnly), "之後"})
			code, out = save(forms(1)[0])
			want(t, exitOK, code, "部分在期間以外", out)
		})
	}
}

// now 讓第 n 個對話只有一則現在的訊息。
func (f importFixture) now(t *testing.T, n int, dir string) {
	t.Helper()
	write(t, filepath.Join(f.path("chats"), "synthetic", conversation(n)+".jsonl"), jsonLine(map[string]any{"type": "user", "cwd": dir, "timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		"message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "受限的對話"}}}}))
}

// 更正、採用與合併都保留既有的來源，因此同樣核對。
func TestRestrictedChatInExistingEntry(t *testing.T) {
	f, _ := sourceChats(t)
	mine, theirs := chatItem("claude", conversation(1)), chatItem("claude", conversation(2))
	prefer(t, "history_import=full")
	_, items := waiting(t)
	file := func(id int, title, status, extra, source string) {
		path := filepath.Join(f.library, "decisions", "global.md")
		old, _ := os.ReadFile(path)
		write(t, path, string(old)+cites(item(id, title, "decision", `"global"`, status, extra, title+"正文"), source))
	}
	file(1, "由甲", "active", "", mine)
	file(2, "由乙", "active", "", theirs)
	file(3, "候選甲", "pending", "", mine)
	file(4, "候選乙", "pending", "", theirs)
	file(5, "由乙", "pending", `,"replaces":"m-0000000000000001"`, theirs) // 現值的來源也要核對
	at := func(n int) []string {
		id := fmt.Sprintf("m-%016x", n)
		for _, e := range append(stored(t, f.library, "active"), stored(t, f.library, "pending")...) {
			if e.ID == id {
				return []string{"--project", "none", "--id", id, "--seen", e.Version()}
			}
		}
		t.Fatal("找不到", id)
		return nil
	}
	setLimits(t, f.home, limitTo("project:"+f.idA, memory.Isolated))
	var ref []string
	for _, one := range items {
		if strings.HasPrefix(one[0], theirs) {
			ref = one
		}
	}
	before := snapshot(t, f.library)
	for _, args := range [][]string{
		append([]string{"memory-write", "--basis", "requested", "--body", "新"}, at(1)...),
		append([]string{"memory-pending", "--accept"}, at(3)...),
		append([]string{"memory-pending", "--accept", "--current", at(1)[5]}, at(5)...),
		{"memory-import-apply", "--project", "none", "--item", ref[0], "--into", "m-0000000000000001", "--seen", at(1)[5], "--body", "新", "--correction"},
	} {
		if code, out := call(args...); code != exitFailed || !strings.Contains(out, "受限") {
			t.Errorf("munin %v 結束碼 %d：\n%s", args, code, out)
		}
	}
	wantSame(t, before, snapshot(t, f.library))
	munin(t, exitOK, append([]string{"memory-write", "--basis", "requested", "--body", "新"}, at(2)...)...)
	munin(t, exitOK, append([]string{"memory-pending", "--accept"}, at(4)...)...)
}

// 判定不出來的對話：設有限制時不能新加為來源，與 memory-history 相同。只有原本就引用它的那一筆可以更正。
func TestUnreadableChatAsSource(t *testing.T) {
	f, save := sourceChats(t)
	gone := chatItem("claude", conversation(9))
	if code, out := save(gone); code != exitOK { // 沒有任何限制時不必核對
		t.Fatalf("結束碼 %d：%s", code, out)
	}
	first := stored(t, f.library, "active")[0] // daily 檔案排在最前面
	setLimits(t, f.home, limitTo("project:"+f.idA, memory.Isolated))
	refused := func(source string, more ...string) {
		t.Helper()
		before := snapshot(t, f.library)
		if code, out := save(source, more...); code == exitOK || code == exitNeedsConfirm {
			t.Errorf("無法核對的對話 %s 不應成為來源：%s", source, out)
		}
		wantSame(t, before, snapshot(t, f.library))
	}
	for _, source := range []string{gone, "claude:" + conversation(9), "claude-sessions:" + conversation(9), "claude:/合成/" + conversation(9) + ".jsonl", chatItem("claude", conversation(8))} {
		refused(source) // 另一筆已引用它，也不能替新的條目加上
	}
	remember(t, exitOK, "--project", "none", "--basis", "requested", "--id", first.ID, "--seen", first.Version(), "--body", "更正")
	for _, source := range []string{"claude:2026-review", "chat:synthetic-1"} { // 不是 Munin 認得的對話
		if code, out := save(source); code != exitOK {
			t.Errorf("%s 結束碼 %d：%s", source, code, out)
		}
	}

	// 來源檔案已被平台清除，但匯入紀錄記得它屬於甲。
	setLimits(t, f.home, func(*memory.AccessSettings) {})
	munin(t, exitOK, "memory-import")
	os.Remove(filepath.Join(f.path("chats"), "synthetic", conversation(1)+".jsonl"))
	setLimits(t, f.home, limitTo("project:"+f.idA, memory.Isolated))
	if code, out := save(chatItem("claude", conversation(1))); code != exitFailed || !strings.Contains(out, "受限") {
		t.Errorf("匯入紀錄中的受限對話，結束碼 %d：%s", code, out)
	}
}

// 記為唯讀的隨拋對話沒有其他限制，也不能成為來源。
func TestEphemeralChatIsNotASource(t *testing.T) {
	_, save := sourceChats(t)
	t.Setenv(memory.EphemeralEnv, "1")
	munin(t, exitOK, "memory-read", "--conversation", conversation(5))
	t.Setenv(memory.EphemeralEnv, "0")
	for _, source := range []string{chatItem("claude", conversation(5)), "claude:" + conversation(5)} {
		if code, out := save(source); code != exitFailed || !strings.Contains(out, "受限") {
			t.Errorf("%s 結束碼 %d：%s", source, code, out)
		}
	}
	if code, out := save("claude:" + conversation(6)); code != exitOK {
		t.Errorf("結束碼 %d：%s", code, out)
	}
}

// 原生記憶的識別也核對目前的授權。
func TestRestrictedNoteIsNotASource(t *testing.T) {
	f, save := sourceChats(t)
	for name, dir := range map[string]string{"甲": f.a, "乙": f.b} {
		root := f.path("notes", name)
		write(t, filepath.Join(root, regexp.MustCompile(`[^A-Za-z0-9]`).ReplaceAllString(dir, "-"), "memory", "note.md"), "NOTE"+name+"\n") // 平台以專案的路徑命名資料夾
		allow(t, "claude-memory", root)
	}
	_, items := waiting(t, "--from", "claude-memory")
	if len(items) != 2 {
		t.Fatal("應有兩份原生記憶", items)
	}
	setLimits(t, f.home, limitTo("project:"+f.idA, memory.Isolated))
	refused := 0
	for _, one := range items {
		if code, out := save(one[0]); code == exitFailed && strings.Contains(out, "受限") {
			refused++
			t.Log(out)
		} else if code != exitOK {
			t.Errorf("結束碼 %d：%s", code, out)
		}
	}
	if refused != 1 {
		t.Errorf("應只拒絕甲的一份，拒絕了 %d 份", refused)
	}
}

// 載入條目之後、寫入以前收緊授權時，以收緊後的為準，檔案不變。
func TestWriteChecksAccessAfterWaiting(t *testing.T) {
	for _, target := range []string{"scope", "source"} {
		for _, name := range []string{"新增", "更正", "採用", "捨棄", "匯入", "匯入更正"} {
			t.Run(target+"/"+name, func(t *testing.T) {
				f := newReadFixture(t)
				t.Setenv(memory.EphemeralEnv, "0")
				chat := importChat(t, t.TempDir(), 1, f.b, "乙的對話")
				scope, source := "global", "memory:m-0000000000000004"
				if target == "scope" {
					scope, source = "project:"+f.idA, "wiki:x"
				}
				f.add(t, "decisions/a.md", cites(item(0xf1, "既有", "decision", `"`+scope+`"`, "active", "", "既有正文"), source))
				f.add(t, "decisions/a.md", cites(item(0xf2, "候選", "decision", `"`+scope+`"`, "pending", "", "候選正文"), source))
				t.Chdir(f.b)
				version := func(status, title string) []string {
					for _, e := range stored(t, f.library, status) {
						if e.Title == title {
							return []string{"--id", e.ID, "--seen", e.Version()}
						}
					}
					t.Fatal("找不到", title)
					return nil
				}
				old, pending := version("active", "既有"), version("pending", "候選")
				args := map[string][]string{
					"新增":   {"memory-write", "--basis", "requested", "--kind", "decision", "--scope", scope, "--title", "新", "--body", "新正文", "--source", source},
					"更正":   append([]string{"memory-write", "--basis", "requested", "--body", "新正文"}, old...),
					"採用":   append([]string{"memory-pending", "--accept"}, pending...),
					"捨棄":   append([]string{"memory-pending", "--discard"}, pending...),
					"匯入":   {"memory-import-apply", "--item", chat.ref, "--kind", "decision", "--scope", scope, "--title", "新", "--body", "新正文"},
					"匯入更正": {"memory-import-apply", "--item", chat.ref, "--into", old[1], "--seen", old[3], "--body", "新正文", "--correction"},
				}[name]
				if name == "匯入" && target == "source" {
					t.Skip("匯入的新增只以對話為來源")
				}
				listing := memory.AfterListing
				defer func() { memory.AfterListing = listing }()
				tightened := false
				memory.AfterListing = func(root string) { // 命令已持有記憶庫的鎖，還沒有取得本機設定的鎖
					if held, err := filepath.Glob(filepath.Join(f.home, ".munin", "library.lock")); tightened || err != nil || len(held) == 0 || !libraryHeld(t, f.home) {
						return
					}
					tightened = true
					setLimits(t, f.home, limitTo("project:"+f.idA, memory.Isolated))
				}
				before := snapshot(t, f.library)
				code, out := call(args...)
				memory.AfterListing = listing
				if !tightened {
					t.Fatal("沒有經過收緊的時點")
				}
				t.Log(out)
				if code != exitFailed || !strings.Contains(out, "受限") {
					t.Errorf("結束碼 %d：\n%s", code, out)
				}
				wantSame(t, before, snapshot(t, f.library))
			})
		}
	}
}

// libraryHeld 表示有命令正持有記憶庫的寫入鎖。
func libraryHeld(t *testing.T, home string) bool {
	t.Helper()
	unlock, err := memory.TryLock(filepath.Join(home, ".munin", "library.lock"))
	if err != nil {
		return true
	}
	unlock()
	return false
}

// 其他會說出既有條目的地方：復原清單、整理、匯入時的相關內容，以及同主題的比對與候選的合併。
func TestRestrictedSourcesElsewhere(t *testing.T) {
	const text = "發布以前先在測試環境完整演練一次並記錄結果"
	red := "memory:m-0000000000000004"
	setup := func(t *testing.T) readFixture {
		f := newReadFixture(t)
		t.Setenv(memory.EphemeralEnv, "0")
		f.add(t, "decisions/cited.md", cites(item(0xf1, "衍生甲", "decision", `"global"`, "active", "", text), red))
		t.Chdir(f.b)
		return f
	}
	version := func(t *testing.T, f readFixture, id string) string {
		for _, status := range []string{"active", "pending"} {
			for _, e := range stored(t, f.library, status) {
				if e.ID == id {
					return e.Version()
				}
			}
		}
		t.Fatal("找不到", id)
		return ""
	}
	isolate := func(t *testing.T, f readFixture) { setLimits(t, f.home, limitTo("project:"+f.idA, memory.Isolated)) }

	t.Run("復原", func(t *testing.T) {
		f := setup(t)
		id := "m-00000000000000f1"
		munin(t, exitOK, "memory-forget", "--id", id, "--seen", version(t, f, id))
		wantContains(t, munin(t, exitOK, "memory-restore"), "衍生甲")
		isolate(t, f)
		wantLacks(t, munin(t, exitOK, "memory-restore"), text, "衍生甲", id)
		before := snapshot(t, f.library)
		wantContains(t, munin(t, exitFailed, "memory-restore", "--id", id), "受限")
		wantSame(t, before, snapshot(t, f.library))
		setLimits(t, f.home, func(*memory.AccessSettings) {})
		munin(t, exitOK, "memory-restore", "--id", id)
	})
	t.Run("整理", func(t *testing.T) {
		f := setup(t)
		f.add(t, "decisions/cited.md", item(0xf2, "一般", "decision", `"global"`, "active", "", text))
		tidy := func() []memory.TidyItem {
			items, err := memory.Tidy(filepath.Join(f.home, ".munin"), memory.TidyDuplicates, memory.Context{Project: memory.None})
			if err != nil {
				t.Fatal(err)
			}
			return items
		}
		if len(tidy()) != 1 {
			t.Error("沒有列出重複的兩筆")
		}
		isolate(t, f)
		if items := tidy(); len(items) != 0 {
			t.Error("列出來源受限的內容", items)
		}
	})
	t.Run("匯入的相關內容", func(t *testing.T) {
		f := setup(t)
		importChat(t, t.TempDir(), 1, f.b, text)
		out, _ := waiting(t)
		wantContains(t, out, "衍生甲")
		isolate(t, f)
		out, _ = waiting(t)
		wantContains(t, out, text)
		wantLacks(t, out, "衍生甲", "m-00000000000000f1")
	})
	t.Run("同主題的現值", func(t *testing.T) {
		f := setup(t)
		isolate(t, f)
		out := remember(t, exitOK, "--basis", "requested", "--kind", "decision", "--scope", "global", "--title", "衍生甲", "--body", "使用者自己的內容")
		wantLacks(t, out, text, "m-00000000000000f1")
		// 相同內容的候選來源受限時，不併入也不移除。
		f.add(t, "decisions/cited.md", cites(item(0xf3, "新決策", "decision", `"global"`, "pending", "", "新內容"), red))
		out = remember(t, exitOK, "--basis", "requested", "--kind", "decision", "--scope", "global", "--title", "新決策", "--body", "新內容")
		wantLacks(t, out, red)
		version(t, f, "m-00000000000000f3")
		for _, e := range stored(t, f.library, "active") {
			if e.Title == "新決策" && slices.Contains(e.Sources, red) {
				t.Error("併入了受限的來源", e.Sources)
			}
		}
	})
}
