package main

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"milktea-munin/keeper"
	"milktea-munin/memory"
)

// saved 保存一筆偏好，回傳識別與版本的參數。
func saved(t *testing.T, title, body string, more ...string) []string {
	t.Helper()
	out := remember(t, exitOK, preference(title, body, more...)...)
	return []string{"--id", idOf(t, out), "--seen", versionOf(t, out)}
}

func idOf(t *testing.T, out string) string { return field(t, out, "識別：") }

func versionOf(t *testing.T, out string) string { return field(t, out, "版本：") }

func field(t *testing.T, out, label string) string {
	t.Helper()
	for line := range strings.Lines(out) {
		if value, ok := strings.CutPrefix(line, label); ok {
			return strings.TrimSpace(value)
		}
	}
	t.Fatalf("輸出沒有%s\n%s", label, out)
	return ""
}

func lifecycle(t *testing.T, wantCode int, command string, target []string, more ...string) string {
	t.Helper()
	return munin(t, wantCode, append(append([]string{command}, target...), more...)...)
}

func TestArchivedEntriesLeaveDailyReadingAndCanComeBack(t *testing.T) {
	library := newMemory(t)
	target := saved(t, "舊編輯器", "使用舊的編輯器設定。")
	private := saved(t, "本機編輯器", "使用本機的編輯器設定。", "--private")
	wantContains(t, munin(t, exitOK, "memory-read"), "舊編輯器")

	out := lifecycle(t, exitOK, "memory-archive", target)
	wantContains(t, out, "已封存", "archive/PREFERENCES.md")
	target[3] = versionOf(t, out)
	wantContains(t, lifecycle(t, exitOK, "memory-archive", target), "無變化")
	wantContains(t, lifecycle(t, exitOK, "memory-archive", private), filepath.Join("private", "archive", "PREFERENCES.md"))
	wantLacks(t, munin(t, exitOK, "memory-read"), "編輯器")
	wantLacks(t, munin(t, exitOK, "memory-check", "編輯器"), "編輯器設定")
	wantLacks(t, munin(t, exitOK, "memory-search", "編輯器"), "編輯器設定")
	out = munin(t, exitOK, "memory-search", "--deep", "舊編輯器")
	wantContains(t, out, "狀態 已封存", "使用舊的編輯器設定。")

	wantContains(t, lifecycle(t, exitOK, "memory-archive", target, "--undo"), "已恢復使用（PREFERENCES.md）")
	wantContains(t, munin(t, exitOK, "memory-read"), "使用舊的編輯器設定。")
	if e := only(t, stored(t, library, "active")); e.ID != target[1] {
		t.Errorf("恢復後應是同一筆：%+v", e)
	}
}

// 其他功能維護或還沒決定的內容，以及使用者自行整理過的封存檔案。
func TestArchiveKeepsToWhatItCanHandle(t *testing.T) {
	f := newImport(t)
	for _, e := range stored(t, f.library, "active") { // 專案概覽
		target := []string{"--id", e.ID, "--seen", e.Version()}
		wantContains(t, lifecycle(t, exitUsage, "memory-archive", target), "project-update --state 已封存")
	}
	saved(t, "回覆語言", "使用繁體中文回覆。")
	remember(t, exitNeedsConfirm, preference("回覆語言", "使用英文回覆。")...)
	pending := only(t, stored(t, f.library, "pending"))
	wantContains(t, lifecycle(t, exitUsage, "memory-archive", []string{"--id", pending.ID, "--seen", pending.Version()}), "memory-pending")

	write(t, filepath.Join(f.library, "archive", "2025.md"), item(70, "舊快取", "decision", `"global"`, "archived", "", "舊的快取做法。"))
	old := only(t, stored(t, f.library, "archived"))
	target := []string{"--id", old.ID, "--seen", old.Version()}
	wantContains(t, lifecycle(t, exitOK, "memory-archive", target, "--undo"), filepath.Join("decisions", "global.md"))
	wantContains(t, munin(t, exitOK, "memory-search", "快取"), "舊的快取做法。")
}

// 忘記專案概覽後，專案仍可重新登記，之前的簡介不會回來。
func TestForgottenOverviewCanBeRegisteredAgain(t *testing.T) {
	f := newImport(t)
	out := munin(t, exitOK, "project-show", "--dir", f.a)
	munin(t, exitOK, "project-update", "--dir", f.a, "--seen", versionOf(t, out), "--summary", "合成的舊簡介")
	for _, e := range stored(t, f.library, "active") {
		if e.Kind == "overview" && strings.Contains(e.Body, "舊簡介") {
			lifecycle(t, exitOK, "memory-forget", []string{"--id", e.ID, "--seen", e.Version()})
		}
	}
	wantContains(t, munin(t, exitOK, "project-show", "--dir", f.a), "尚未建立")
	wantLacks(t, munin(t, exitOK, "project-update", "--dir", f.a, "--summary", "新簡介"), "舊簡介")
	wantLacks(t, readFile(t, f.path(".munin", "forgotten.json")), `"excluded"`)
}

// forgottenFile 是隔離復原內容的唯一位置。
func forgottenFile(library string) string {
	return filepath.Join(filepath.Dir(library), ".munin", "forgotten.json")
}

func TestForgottenEntriesStopAtOnceAndExpireAfterThirtyDays(t *testing.T) {
	library := newMemory(t)
	saved(t, "保留的偏好", "這筆不受影響。")
	target := saved(t, "舊編輯器", "使用舊的編輯器設定。")
	secondTarget := saved(t, "舊終端機", "使用舊的終端機設定。")
	before := readFile(t, filepath.Join(library, "PREFERENCES.md"))

	out := lifecycle(t, exitOK, "memory-forget", target)
	wantContains(t, out, "已停止使用（PREFERENCES.md）", "2026-02-04", "memory-restore --id "+target[1], "其他獨立來源", "Git 歷史")
	lifecycle(t, exitOK, "memory-forget", secondTarget)
	gone := func() {
		t.Helper()
		for _, args := range [][]string{{"memory-read"}, {"memory-check", "編輯器"}, {"memory-search", "舊編輯器"}, {"memory-search", "--deep", "舊編輯器"}, {"memory-pending"}} {
			wantLacks(t, munin(t, exitOK, args...), "編輯器設定", target[1])
		}
		for name, text := range snapshot(t, library) {
			wantLacks(t, name+text, "編輯器設定", target[1])
		}
	}
	gone()
	wantContains(t, munin(t, exitOK, "memory-read"), "這筆不受影響。")

	// 期滿前一天仍可復原，內容、識別與版本不變。
	onDay(t, "2026-02-03")
	wantContains(t, munin(t, exitOK, "memory-restore"), target[1], "舊編輯器", "舊終端機")
	wantContains(t, munin(t, exitOK, "memory-restore", "--id", target[1]), "已復原（PREFERENCES.md）")
	wantContains(t, munin(t, exitOK, "memory-search", "編輯器"), "使用舊的編輯器設定。", target[3])
	for _, line := range strings.Split(before, "\n") {
		if strings.Contains(line, target[1]) {
			wantContains(t, readFile(t, filepath.Join(library, "PREFERENCES.md")), line)
		}
	}
	wantLacks(t, readFile(t, forgottenFile(library)), "編輯器設定")

	// 期滿後不能復原，一般讀取就會移除內容，不需要排程。
	onDay(t, "2026-02-04")
	wantContains(t, readFile(t, forgottenFile(library)), "終端機設定")
	munin(t, exitOK, "memory-read")
	if text, ok := snapshot(t, filepath.Dir(library))[".munin/forgotten.json"]; ok {
		t.Errorf("期滿後仍留有復原內容：%s", text)
	}
	wantContains(t, munin(t, exitUsage, "memory-restore", "--id", secondTarget[1]), "沒有可復原")
	wantContains(t, munin(t, exitOK, "memory-restore"), "可復原：0 筆")
}

func TestForgottenSourceItemsAreNotImportedAgain(t *testing.T) {
	f := newImport(t)
	const notes = "# 個人\n- 偏好深色主題\n- 使用繁體中文\n"
	f.document(t, "notes.md", "2026-01-02", notes)
	_, items := wantWaiting(t, 2)
	out := apply(t, exitOK, items[0], asPreference("global", "主題", "偏好深色主題")...)
	target := []string{"--id", idOf(t, out), "--seen", versionOf(t, out)}

	wantContains(t, lifecycle(t, exitOK, "memory-forget", target), "1 個來源項目不再匯入")
	record := readFile(t, f.path(".munin", "import-record.json"))
	wantContains(t, record, `"excluded":true`)
	wantLacks(t, record, "深色", "主題", "notes.md", target[1])

	// 同一來源的其他項目與新增項目照常匯入。
	f.document(t, "notes.md", "2026-01-04", notes+"- 偏好簡短回覆\n")
	out, _ = wantWaiting(t, 2)
	wantContains(t, out, "使用繁體中文", "偏好簡短回覆")
	wantLacks(t, out, "深色")

	// 復原後恢復原本的匯入狀態，再次遺忘直到期滿也不回流。
	munin(t, exitOK, "memory-restore", "--id", target[1])
	wantLacks(t, readFile(t, f.path(".munin", "import-record.json")), "excluded")
	wantWaiting(t, 2)
	lifecycle(t, exitOK, "memory-forget", target)
	onDay(t, "2026-03-01")
	out, _ = wantWaiting(t, 2)
	wantLacks(t, out, "深色")
	wantLacks(t, readFile(t, f.path(".munin", "import-record.json")), "深色", "主題", target[1])

	// 另一個獨立來源記載相同資訊時，仍會列出。
	f.document(t, "other.md", "2026-01-04", "- 偏好深色主題\n")
	out, _ = wantWaiting(t, 3)
	wantContains(t, out, "深色")
}

func TestForgettingRemovesTheIndexOfItsConversation(t *testing.T) {
	f := newImport(t)
	prefer(t, "history_import=full")
	root := f.path(".claude", "projects")
	path := claudeChat(t, root, 1, f.a, said{"user", "2026-01-02", "選用單檔資料庫"})
	claudeChat(t, root, 2, f.a, said{"user", "2026-01-02", "討論快取"})
	allow(t, "claude-sessions", root)
	out, items := wantWaiting(t, 2)
	if !strings.Contains(strings.SplitN(out, "代號：", 2)[1], "單檔資料庫") {
		items[0], items[1] = items[1], items[0]
	}
	out = apply(t, exitOK, items[0], "--kind", "decision", "--scope", "project:"+f.idA, "--title", "資料庫", "--body", "選用單檔資料庫。")
	apply(t, exitOK, items[1], "--skip")
	target := []string{"--id", idOf(t, out), "--seen", versionOf(t, out)}
	index := filepath.Join(f.library, "history", "2026-01.md")
	wantContains(t, readFile(t, index), "單檔資料庫", "討論快取")

	wantContains(t, lifecycle(t, exitOK, "memory-forget", target), "歷史索引 1 筆")
	rebuilt := func() {
		t.Helper()
		wantWaiting(t, 0)
		wantLacks(t, readFile(t, index), "單檔資料庫")
		wantContains(t, readFile(t, index), "討論快取")
		wantLacks(t, munin(t, exitOK, "memory-search", "--deep", "--project", f.idA, "單檔資料庫"), "選用單檔")
	}
	rebuilt()
	// 對話續談後重建索引也不出現。
	write(t, path, readFile(t, path)+claudeLines(f.a, said{"user", "2026-01-04", "仍用單檔資料庫"}))
	rebuilt()

	munin(t, exitOK, "memory-restore", "--id", target[1])
	wantContains(t, readFile(t, index), "單檔資料庫", "討論快取")
	wantWaiting(t, 1)
}

// 全程只使用暫存的記憶庫副本與本機 bare 遠端。
func TestPurgeNeedsTheExactScopeAndListsWhatItCannotClear(t *testing.T) {
	f := newImport(t)
	f.document(t, "notes.md", "2026-01-02", "- 偏好深色主題\n- 使用繁體中文\n")
	_, items := wantWaiting(t, 2)
	out := apply(t, exitOK, items[0], asPreference("global", "主題", "偏好深色主題")...)
	target := []string{"--id", idOf(t, out), "--seen", versionOf(t, out)}
	remote := f.path("remote.git")
	gitIn(t, f.home, "init", "-q", "--bare", remote)
	gitIn(t, f.library, "init", "-q")
	gitIn(t, f.library, "remote", "add", "origin", remote)
	gitIn(t, f.library, "add", ".")
	gitIn(t, f.library, "commit", "-qm", "synthetic")
	gitIn(t, f.library, "push", "-q", "origin", "HEAD:main")
	gitIn(t, f.library, "fetch", "-q")
	write(t, filepath.Join(f.library, "PREFERENCES.md~"), "- 偏好深色主題\n")

	before := snapshot(t, f.home)
	id := target[:2]
	out = lifecycle(t, exitNeedsConfirm, "memory-purge", id)
	wantContains(t, out, "尚未變更任何資料", "記憶庫目前的內容", "Git 歷史：1 個提交", "1 個已在遠端", "其他設備", "原始來源", "指定文件", "備份", "PREFERENCES.md~", "無法清除")
	wantSame(t, before, snapshot(t, f.home))
	code := field(t, out, "範圍代碼：")

	// 沒有代碼、代碼錯誤，或範圍在確認後改變，都不執行。
	wantSame(t, before, snapshot(t, f.home))
	lifecycle(t, exitNeedsConfirm, "memory-purge", id, "--confirm", "0000000000000000")
	wantSame(t, before, snapshot(t, f.home))
	gitIn(t, f.library, "commit", "-q", "--allow-empty", "-m", "unrelated")
	replaceBody(t, f.library, "PREFERENCES.md", "偏好深色主題", "偏好深色主題。")
	gitIn(t, f.library, "commit", "-qam", "changed")
	before = snapshot(t, f.home)
	out = lifecycle(t, exitNeedsConfirm, "memory-purge", id, "--confirm", code)
	wantContains(t, out, "範圍已改變")
	wantSame(t, before, snapshot(t, f.home))

	head := gitIn(t, f.library, "rev-parse", "HEAD")
	out = lifecycle(t, exitOK, "memory-purge", id, "--confirm", field(t, out, "範圍代碼："))
	wantContains(t, out, "已清除", "無法由 Munin 清除", "Git 歷史", "其他設備", "指定文件", "PREFERENCES.md~")
	wantLacks(t, readFile(t, filepath.Join(f.library, "PREFERENCES.md")), "深色")
	wantLacks(t, munin(t, exitOK, "memory-search", "--deep", "深色"), "偏好深色主題")
	wantContains(t, munin(t, exitOK, "memory-restore"), "可復原：0 筆")
	if gitIn(t, f.library, "rev-parse", "HEAD") != head || !strings.Contains(gitIn(t, f.library, "show", "HEAD:PREFERENCES.md"), "深色") {
		t.Error("不應改寫 Git 歷史，也不應宣稱已清除")
	}
	out, _ = wantWaiting(t, 1)
	wantLacks(t, out, "深色")
}

func TestPurgeClearsQuarantinedContent(t *testing.T) {
	library := newMemory(t)
	target := saved(t, "舊編輯器", "使用舊的編輯器設定。")
	lifecycle(t, exitOK, "memory-forget", target)
	out := lifecycle(t, exitNeedsConfirm, "memory-purge", target[:2])
	wantContains(t, out, "隔離中的復原內容", "沒有 Git 歷史")
	lifecycle(t, exitOK, "memory-purge", target[:2], "--confirm", field(t, out, "範圍代碼："))
	for name, text := range snapshot(t, filepath.Dir(library)) {
		wantLacks(t, name+text, "編輯器設定", target[1])
	}
	wantContains(t, munin(t, exitUsage, "memory-purge", "--id", target[1]), "找不到")
}

// 兩筆記憶來自同一個來源項目時，只要還有一筆遺忘，就不能讓來源或索引回來。
func TestSharedSourceStaysExcludedUntilEveryEntryIsRestored(t *testing.T) {
	setup := func(t *testing.T) (f importFixture, first, second []string, check func(back bool)) {
		f = newImport(t)
		prefer(t, "history_import=full")
		root := f.path(".claude", "projects")
		path := claudeChat(t, root, 1, f.a, said{"user", "2026-01-02", "選用單檔資料庫"})
		allow(t, "claude-sessions", root)
		_, items := wantWaiting(t, 1)
		save := func(title, body string, more ...string) []string {
			out := apply(t, exitOK, items[0], append([]string{"--kind", "decision", "--scope", "global", "--title", title, "--body", body}, more...)...)
			return []string{"--id", idOf(t, out), "--seen", versionOf(t, out)}
		}
		first, second = save("資料庫", "選用單檔資料庫。", "--more"), save("備援", "每天備援一次。")
		return f, first, second, func(back bool) {
			t.Helper()
			write(t, path, readFile(t, path)+claudeLines(f.a, said{"user", "2026-01-04", "後續"}))
			want := map[bool]int{true: 1}[back]
			wantWaiting(t, want)
			if got := strings.Contains(snapshot(t, f.library)["history/2026-01.md"], "單檔資料庫"); got != back {
				t.Errorf("索引存在為 %v，預期 %v", got, back)
			}
		}
	}
	t.Run("依序復原", func(t *testing.T) {
		_, first, second, check := setup(t)
		wantContains(t, lifecycle(t, exitOK, "memory-forget", first), "仍可能含相同資訊", second[1])
		lifecycle(t, exitOK, "memory-forget", second)
		munin(t, exitOK, "memory-restore", "--id", first[1])
		check(false)
		munin(t, exitOK, "memory-restore", "--id", second[1])
		check(true)
	})
	t.Run("另一筆已徹底刪除", func(t *testing.T) {
		_, first, second, check := setup(t)
		lifecycle(t, exitOK, "memory-forget", first)
		out := lifecycle(t, exitNeedsConfirm, "memory-purge", second[:2])
		lifecycle(t, exitOK, "memory-purge", second[:2], "--confirm", field(t, out, "範圍代碼："))
		munin(t, exitOK, "memory-restore", "--id", first[1])
		check(false)
	})
	t.Run("另一筆已期滿", func(t *testing.T) {
		_, first, second, check := setup(t)
		lifecycle(t, exitOK, "memory-forget", first)
		onDay(t, "2026-01-20")
		lifecycle(t, exitOK, "memory-forget", second)
		onDay(t, "2026-02-10")
		munin(t, exitOK, "memory-restore", "--id", second[1])
		check(false)
	})
}

func TestForgettingIncludesProposalsAndNamesWhatRemains(t *testing.T) {
	library := newMemory(t)
	target := saved(t, "回覆語言", "使用繁體中文回覆。")
	remember(t, exitNeedsConfirm, preference("回覆語言", "使用英文回覆。")...)
	copied := saved(t, "摘要", "整理：使用繁體中文回覆。")
	write(t, filepath.Join(library, "MEMORY.md"), readFile(t, filepath.Join(library, "MEMORY.md"))+"\n- 回覆語言見偏好\n")
	index := readFile(t, filepath.Join(library, "MEMORY.md"))

	out := lifecycle(t, exitOK, "memory-forget", target)
	wantContains(t, out, "待確認內容 1 筆", copied[1], "MEMORY.md")
	wantContains(t, munin(t, exitOK, "memory-pending"), "待確認：0 項")
	if readFile(t, filepath.Join(library, "MEMORY.md")) != index {
		t.Error("不應改寫手寫內容")
	}

	// 之後另外保存了同主題的內容時不並存，由使用者決定。
	replaced := saved(t, "回覆語言", "使用日文回覆。")
	before := snapshot(t, filepath.Dir(library))
	wantContains(t, munin(t, exitUsage, "memory-restore", "--id", target[1]), "同主題已有使用中的內容", replaced[1])
	wantSame(t, before, snapshot(t, filepath.Dir(library)))
	lifecycle(t, exitOK, "memory-archive", replaced)
	munin(t, exitOK, "memory-restore", "--id", target[1])
	wantContains(t, munin(t, exitOK, "memory-pending"), "待確認：1 項", "使用英文回覆。", "使用繁體中文回覆。")
}

func TestLifecycleChangesNeedTheCurrentVersionAndTheUser(t *testing.T) {
	library := newMemory(t)
	home := filepath.Dir(library)
	out := remember(t, exitOK, "--basis", "requested", "--confirm", "--kind", "lesson", "--level", "red", "--scope", "global",
		"--title", "正式庫", "--body", "不直接刪除正式庫。", "--reason", "曾遺失資料")
	red := []string{"--id", idOf(t, out), "--seen", versionOf(t, out)}
	stale := saved(t, "編輯器", "使用甲編輯器。")
	replaceBody(t, library, "PREFERENCES.md", "甲編輯器", "乙編輯器")
	before := snapshot(t, home)
	for _, command := range []string{"memory-archive", "memory-forget"} {
		wantContains(t, lifecycle(t, exitNeedsConfirm, command, red), "紅燈")
		wantContains(t, lifecycle(t, exitNeedsConfirm, command, stale), "與所見的版本不同")
		lifecycle(t, exitUsage, command, []string{"--id", "m-0000000000000000", "--seen", "x"})
	}
	wantSame(t, before, snapshot(t, home))
	archived := lifecycle(t, exitOK, "memory-archive", red, "--confirm")
	red[3] = versionOf(t, archived)
	wantContains(t, lifecycle(t, exitNeedsConfirm, "memory-archive", red, "--undo"), "紅燈")
	wantContains(t, lifecycle(t, exitOK, "memory-archive", red, "--undo", "--confirm"), filepath.Join("lessons", "red", "global.md"))
	red[3] = only(t, storedRed(t, library)).Version()
	lifecycle(t, exitOK, "memory-forget", red, "--confirm")
	wantContains(t, munin(t, exitNeedsConfirm, "memory-restore", "--id", red[1]), "紅燈")
	munin(t, exitOK, "memory-restore", "--id", red[1], "--confirm")
	wantContains(t, munin(t, exitOK, "memory-read"), "不直接刪除正式庫。")
}

func storedRed(t *testing.T, library string) []memory.Entry {
	t.Helper()
	return slices.DeleteFunc(stored(t, library, "active"), func(e memory.Entry) bool { return e.Level != "red" })
}

func TestForgetSettingCanArchiveInstead(t *testing.T) {
	newMemory(t)
	target := saved(t, "編輯器", "使用甲編輯器。")
	munin(t, exitOK, append([]string{"settings"}, set("forget_action=archive")...)...)
	out := lifecycle(t, exitOK, "memory-forget", target)
	wantContains(t, out, "已封存", "--action forget")
	target[3] = versionOf(t, out)
	lifecycle(t, exitOK, "memory-forget", target, "--action", "forget")
	wantLacks(t, munin(t, exitOK, "memory-search", "--deep", "編輯器"), "使用甲編輯器")
	lifecycle(t, exitUsage, "memory-forget", target, "--action", "purge")
}

func TestLimitedChatsCannotForgetOrSeeQuarantinedContent(t *testing.T) {
	f := newImport(t)
	target := saved(t, "一般", "一般內容正文。")
	out := remember(t, exitOK, "--basis", "requested", "--kind", "decision", "--scope", "project:"+f.idA, "--title", "甲的決定", "--body", "甲的決定正文。")
	secret := []string{"--id", idOf(t, out), "--seen", versionOf(t, out)}
	lifecycle(t, exitOK, "memory-forget", secret)
	kept := saved(t, "保留", "保留內容正文。")
	munin(t, exitOK, "memory-access", "--limit", "project:"+f.idA+"=isolated")
	before := snapshot(t, f.home)
	wantContains(t, munin(t, exitOK, "memory-restore"), "可復原：0 筆")
	for _, args := range [][]string{{"memory-restore", "--id", secret[1]}, {"memory-purge", "--id", secret[1]}} {
		wantLacks(t, munin(t, exitFailed, args...), "甲的決定")
	}
	t.Setenv("MUNIN_EPHEMERAL", "1") // 隨拋聊天預設唯讀
	for _, args := range [][]string{append([]string{"memory-forget"}, target...), append([]string{"memory-archive"}, kept...), {"memory-purge", "--id", target[1]}} {
		wantContains(t, munin(t, exitFailed, append(args, "--conversation", "synthetic")...), "受限")
	}
	for name, text := range snapshot(t, f.library) {
		if before["agents-memory/"+name] != text {
			t.Errorf("%s 不應變更", name)
		}
	}
}

func TestFailedForgetOrRestoreChangesNothing(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root 不受目錄權限限制")
	}
	f := newImport(t)
	f.document(t, "notes.md", "2026-01-02", "- 偏好深色主題\n")
	_, items := wantWaiting(t, 1)
	out := apply(t, exitOK, items[0], "--kind", "decision", "--scope", "global", "--title", "主題", "--body", "偏好深色主題")
	target := []string{"--id", idOf(t, out), "--seen", versionOf(t, out)}
	dir := filepath.Join(f.library, "decisions")
	locked := func(run func()) {
		t.Helper()
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(dir, 0o700)
		before := snapshot(t, f.home)
		run()
		wantSame(t, before, snapshot(t, f.home))
	}
	locked(func() { wantContains(t, lifecycle(t, exitFailed, "memory-forget", target), "失敗") })
	write(t, filepath.Join(dir, "other.md"), "另一份手寫內容\n")
	lifecycle(t, exitOK, "memory-forget", target)
	locked(func() { wantContains(t, munin(t, exitFailed, "memory-restore", "--id", target[1]), "失敗") })
	munin(t, exitOK, "memory-restore", "--id", target[1])

	// 復原內容損壞時停止，不覆寫其他可復原的內容。
	write(t, forgottenFile(f.library), "損壞")
	before := snapshot(t, f.home)
	wantContains(t, lifecycle(t, exitFailed, "memory-forget", target), "forgotten.json")
	wantContains(t, munin(t, exitOK, "memory-read"), "期滿的復原內容未能移除")
	wantSame(t, before, snapshot(t, f.home))
}

func TestCredentialsAreNotQuarantined(t *testing.T) {
	library := newMemory(t)
	target := saved(t, "登入", "登入方式說明。")
	remember(t, exitNeedsConfirm, preference("登入", "另一種登入方式。")...)
	replaceBody(t, library, "PREFERENCES.md", "登入方式說明。", "pass"+"word: hunter2")
	target[3] = only(t, stored(t, library, "active")).Version()
	wantContains(t, lifecycle(t, exitNeedsConfirm, "memory-forget", target), "無法復原")
	out := lifecycle(t, exitOK, "memory-forget", target, "--confirm")
	wantContains(t, out, "無法復原，沒有保留內容")
	wantLacks(t, out, "hunter2")
	for name, text := range snapshot(t, filepath.Dir(library)) {
		wantLacks(t, name+text, "hunter2", "另一種登入方式")
	}
}

// 匯入先讀取來源、後取得鎖。期間遺忘的對話不能被寫回索引。
func TestImportInProgressDoesNotBringBackForgottenItems(t *testing.T) {
	f := newImport(t)
	root := f.path(".claude", "projects")
	claudeChat(t, root, 1, f.a, said{"user", "2026-01-02", "選用單檔資料庫"})
	allow(t, "claude-sessions", root)
	unlock, err := memory.Lock(f.path(".munin", "library.lock"))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan string)
	go func() {
		var out bytes.Buffer
		run([]string{"memory-import"}, &out, &out)
		done <- out.String()
	}()
	time.Sleep(time.Second) // 讀取完成，正在等待鎖
	item := "claude-chat:" + fmt.Sprintf("%x", sha256.Sum256([]byte(conversation(1))))[:16]
	write(t, f.path(".munin", "import-record.json"), `{"`+item+`":{"excluded":true}}`)
	unlock()
	<-done
	if text := snapshot(t, f.library)["history/2026-01.md"]; text != "" {
		t.Errorf("排除的對話被寫回索引：%s", text)
	}
	wantContains(t, readFile(t, f.path(".munin", "import-record.json")), `"excluded":true`)
}

// 沒有開新對話時，由 Keeper 的喚醒移除期滿內容，與管理電腦及工作選擇無關。
func TestKeeperWakeRemovesExpiredContent(t *testing.T) {
	library := newMemory(t)
	lifecycle(t, exitOK, "memory-forget", saved(t, "編輯器", "使用甲編輯器。"))
	original := keeperSchedulers
	keeperSchedulers = func() []keeper.Scheduler { return nil }
	t.Cleanup(func() { keeperSchedulers = original })
	onDay(t, "2026-02-04")
	keeperCommand(t, exitOK, "keeper-run", "--scheduler", "crontab")
	if _, ok := snapshot(t, filepath.Dir(library))[".munin/forgotten.json"]; ok {
		t.Error("期滿的復原內容仍在")
	}
}
