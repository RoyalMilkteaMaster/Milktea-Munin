package main

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
	for _, e := range stored(t, f.library, "active") {
		if e.ID == pending.Replaces {
			wantContains(t, lifecycle(t, exitOK, "memory-archive", []string{"--id", e.ID, "--seen", e.Version()}), "還有 1 筆待確認內容")
			munin(t, exitOK, "memory-pending", "--id", pending.ID, "--seen", pending.Version(), "--discard")
			munin(t, exitOK, "memory-archive", "--undo", "--id", e.ID, "--seen", only(t, stored(t, f.library, "archived")).Version())
		}
	}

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
	wantContains(t, lifecycle(t, exitNeedsConfirm, "memory-forget", target, "--confirm"), "無法復原")
	wantLacks(t, snapshot(t, filepath.Dir(library))[".munin/forgotten.json"], "hunter2")
	out := lifecycle(t, exitNeedsConfirm, "memory-purge", target[:2])
	out += lifecycle(t, exitOK, "memory-purge", target[:2], "--confirm", field(t, out, "範圍代碼："))
	wantContains(t, out, "已清除", "待確認內容")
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

// overviewOf 回傳專案概覽的識別與版本參數。
func overviewOf(t *testing.T, f importFixture, id string) []string {
	t.Helper()
	for _, e := range stored(t, f.library, "active") {
		if e.Kind == "overview" && slices.Contains(e.Scope, "project:"+id) {
			return []string{"--id", e.ID, "--seen", e.Version()}
		}
	}
	t.Fatal("沒有概覽")
	return nil
}

func progress(t *testing.T, f importFixture, text string) {
	t.Helper()
	version := versionOf(t, munin(t, exitOK, "project-show", "--dir", f.a))
	munin(t, exitOK, "project-update", "--dir", f.a, "--seen", version, "--progress", text)
}

// 進度會自動寫入每日摘要。遺忘概覽時停用相同的進度，其他進度保留並列出，復原時放回。
func TestForgettingAnOverviewStopsTheProgressInDailySummaries(t *testing.T) {
	setup := func(t *testing.T) (f importFixture, target []string, daily string) {
		f = newImport(t)
		progress(t, f, "完成合成模組甲")
		progress(t, f, "完成合成模組乙")
		return f, overviewOf(t, f, f.idA), filepath.Join(f.library, "daily", "2026-01-05.md")
	}
	t.Run("遺忘與復原", func(t *testing.T) {
		f, target, daily := setup(t)
		out := lifecycle(t, exitOK, "memory-forget", target)
		wantContains(t, out, "相同進度的每日摘要 1 筆", "仍可能含相同資訊", filepath.Join("daily", "2026-01-05.md"))
		wantLacks(t, munin(t, exitOK, "memory-search", "--project", f.idA, "合成模組"), "合成模組乙")
		wantContains(t, readFile(t, daily), "- 完成合成模組甲")
		wantLacks(t, readFile(t, daily), "合成模組乙")
		for _, e := range stored(t, f.library, "active") {
			if e.Kind == "daily" {
				wantContains(t, out, "--id "+e.ID+" --seen "+e.Version()) // 改寫後的版本
			}
		}

		remember(t, exitOK, "--basis", "requested", "--kind", "daily", "--scope", "project:"+f.idB, "--title", "乙的摘要", "--body", "其他摘要")
		munin(t, exitOK, "memory-restore", "--id", target[1])
		if n := strings.Count(readFile(t, daily), "- 完成合成模組乙\n"); n != 1 {
			t.Errorf("復原後應有一行進度，實際 %d：%s", n, readFile(t, daily))
		}
		wantContains(t, readFile(t, daily), "- 完成合成模組甲", "其他摘要")
	})
	t.Run("只有這一行", func(t *testing.T) {
		f := newImport(t)
		progress(t, f, "完成合成模組甲")
		target := overviewOf(t, f, f.idA)
		lifecycle(t, exitOK, "memory-forget", target)
		for name, text := range snapshot(t, f.library) {
			wantLacks(t, name+text, "合成模組甲")
		}
		munin(t, exitOK, "memory-restore", "--id", target[1])
		wantContains(t, munin(t, exitOK, "memory-search", "--project", f.idA, "合成模組甲"), "daily")
	})
	t.Run("徹底刪除", func(t *testing.T) {
		f, target, daily := setup(t)
		out := lifecycle(t, exitNeedsConfirm, "memory-purge", target[:2])
		wantContains(t, out, "每日摘要", filepath.Join("daily", "2026-01-05.md"))
		lifecycle(t, exitOK, "memory-purge", target[:2], "--confirm", field(t, out, "範圍代碼："))
		for name, text := range snapshot(t, f.home) {
			wantLacks(t, name+text, "合成模組乙")
		}
		wantContains(t, readFile(t, daily), "合成模組甲")
	})
	t.Run("期間另有變動", func(t *testing.T) {
		f, target, _ := setup(t)
		lifecycle(t, exitOK, "memory-forget", target)
		for _, e := range stored(t, f.library, "active") {
			if e.Kind == "daily" {
				lifecycle(t, exitOK, "memory-archive", []string{"--id", e.ID, "--seen", e.Version()})
			}
		}
		munin(t, exitOK, "memory-restore", "--id", target[1]) // 併入已封存的同一筆
		wantContains(t, readFile(t, filepath.Join(f.library, "archive", "daily", "2026-01-05.md")), "合成模組甲", "合成模組乙")

		// 遺忘期間為同一天新建的摘要，復原後仍只有一筆。
		f, _, daily := setup(t)
		for _, e := range stored(t, f.library, "active") {
			if e.Kind == "daily" {
				lifecycle(t, exitOK, "memory-forget", []string{"--id", e.ID, "--seen", e.Version()})
				progress(t, f, "完成合成模組丙")
				wantContains(t, munin(t, exitOK, "memory-restore", "--id", e.ID), "已復原")
			}
		}
		if n := strings.Count(readFile(t, daily), "<!-- munin"); n != 1 {
			t.Errorf("同專案同一天應只有一筆摘要，實際 %d", n)
		}
		wantContains(t, readFile(t, daily), "合成模組甲", "合成模組乙", "合成模組丙")
	})
	// 摘要先被遺忘時，仍在遺忘中的概覽進度不能經由摘要回來。
	t.Run("先遺忘摘要", func(t *testing.T) {
		f, target, daily := setup(t)
		for _, e := range stored(t, f.library, "active") {
			if e.Kind == "daily" {
				lifecycle(t, exitOK, "memory-forget", []string{"--id", e.ID, "--seen", e.Version()})
				lifecycle(t, exitOK, "memory-forget", target)
				wantContains(t, munin(t, exitUsage, "memory-restore", "--id", e.ID), "先復原", target[1])
				munin(t, exitOK, "memory-restore", "--id", target[1])
				munin(t, exitOK, "memory-restore", "--id", e.ID)
			}
		}
		wantContains(t, readFile(t, daily), "合成模組甲", "合成模組乙")
	})
}

// 不可逆的清除只接受確認當下的完整範圍，包含隔離中的內容與授權。
func TestPurgeStopsWhenAnythingInTheScopeChanged(t *testing.T) {
	t.Run("新增候選", func(t *testing.T) {
		library := newMemory(t)
		target := saved(t, "回覆語言", "使用繁體中文回覆。")
		lifecycle(t, exitOK, "memory-forget", target)
		code := field(t, lifecycle(t, exitNeedsConfirm, "memory-purge", target[:2]), "範圍代碼：")
		munin(t, exitOK, "memory-restore", "--id", target[1])
		remember(t, exitNeedsConfirm, preference("回覆語言", "使用英文回覆。")...)
		proposal := only(t, stored(t, library, "pending"))
		lifecycle(t, exitOK, "memory-forget", target)
		before := snapshot(t, filepath.Dir(library))
		out := lifecycle(t, exitNeedsConfirm, "memory-purge", target[:2], "--confirm", code)
		wantContains(t, out, "範圍已改變", proposal.ID, "待確認內容")
		wantSame(t, before, snapshot(t, filepath.Dir(library)))
		lifecycle(t, exitOK, "memory-purge", target[:2], "--confirm", field(t, out, "範圍代碼："))
		for name, text := range snapshot(t, filepath.Dir(library)) {
			wantLacks(t, name+text, "英文回覆", "繁體中文回覆")
		}
	})
	t.Run("授權改變", func(t *testing.T) {
		f, target := chatDecision(t)
		lifecycle(t, exitOK, "memory-forget", target[:4])
		code := field(t, lifecycle(t, exitNeedsConfirm, "memory-purge", target[:2]), "範圍代碼：")
		munin(t, exitOK, "memory-access", "--limit", "project:"+f.idA+"=isolated")
		before := snapshot(t, f.home)
		for _, more := range [][]string{nil, {"--confirm", code}} {
			wantContains(t, lifecycle(t, exitFailed, "memory-purge", target[:2], more...), "受限")
		}
		wantSame(t, before, snapshot(t, f.home))
		// 與這次內容無關的授權變更也要重新確認。
		munin(t, exitOK, "memory-access", "--limit", "project:"+f.idA+"=read-write", "--limit", "project:"+f.idB+"=read-only", "--confirm")
		wantContains(t, lifecycle(t, exitNeedsConfirm, "memory-purge", target[:2], "--confirm", code), "範圍已改變")
	})
	// 另一筆遺忘持有共用的索引時，清除它也須先列出。
	t.Run("其他遺忘的索引", func(t *testing.T) {
		f, target := chatDecision(t)
		index := only(t, historyIndexes(t, f))
		second := remember(t, exitOK, "--basis", "requested", "--kind", "decision", "--scope", "global", "--title", "備援", "--body", "每天備援一次。", "--source", target[4])
		lifecycle(t, exitOK, "memory-forget", target[:4])
		wantContains(t, lifecycle(t, exitNeedsConfirm, "memory-purge", []string{"--id", idOf(t, second)}), "隔離中", index.ID)
	})
}

// chatDecision 由甲專案的對話匯入一筆全域決策，回傳識別、版本與來源代號。
func chatDecision(t *testing.T) (f importFixture, target []string) {
	t.Helper()
	f = newImport(t)
	prefer(t, "history_import=full")
	root := f.path(".claude", "projects")
	claudeChat(t, root, 1, f.a, said{"user", "2026-01-02", "選用單檔資料庫"})
	allow(t, "claude-sessions", root)
	_, items := wantWaiting(t, 1)
	out := apply(t, exitOK, items[0], "--kind", "decision", "--scope", "global", "--title", "資料庫", "--body", "選用單檔資料庫。")
	return f, []string{"--id", idOf(t, out), "--seen", versionOf(t, out), items[0][0]}
}

func historyIndexes(t *testing.T, f importFixture) []memory.Entry {
	t.Helper()
	return slices.DeleteFunc(stored(t, f.library, "active"), func(e memory.Entry) bool { return e.Kind != "history" })
}

// 候選來自另一個對話時，那個對話的索引也一併停用。
func TestForgettingRemovesTheIndexOfItsProposals(t *testing.T) {
	f := newImport(t)
	prefer(t, "history_import=full")
	target := saved(t, "資料庫", "選用單檔資料庫。")
	root := f.path(".claude", "projects")
	claudeChat(t, root, 1, f.a, said{"user", "2026-01-02", "改用合成雲端資料庫"})
	allow(t, "claude-sessions", root)
	_, items := wantWaiting(t, 1)
	apply(t, exitNeedsConfirm, items[0], "--into", target[1], "--seen", target[3], "--body", "改用合成雲端資料庫。")

	wantContains(t, lifecycle(t, exitOK, "memory-forget", target), "待確認內容 1 筆、歷史索引 1 筆")
	wantWaiting(t, 0)
	for name, text := range snapshot(t, f.library) {
		wantLacks(t, name+text, "合成雲端資料庫")
	}
	munin(t, exitOK, "memory-restore", "--id", target[1])
	wantContains(t, munin(t, exitOK, "memory-pending"), "改用合成雲端資料庫。")
	only(t, historyIndexes(t, f))
}

// 已在遺忘中的內容不能只復原它的索引而重新出現。
func TestRestoringAnIndexWaitsForItsForgottenEntries(t *testing.T) {
	f, target := chatDecision(t)
	index := only(t, historyIndexes(t, f))
	lifecycle(t, exitOK, "memory-forget", []string{"--id", index.ID, "--seen", index.Version()})
	lifecycle(t, exitOK, "memory-forget", target[:4])
	before := snapshot(t, f.home)
	wantContains(t, munin(t, exitUsage, "memory-restore", "--id", index.ID), "先復原", target[1])
	wantSame(t, before, snapshot(t, f.home))

	munin(t, exitOK, "memory-restore", "--id", target[1])
	wantContains(t, readFile(t, f.path(".munin", "import-record.json")), `"excluded":true`) // 索引仍在遺忘中
	munin(t, exitOK, "memory-restore", "--id", index.ID)
	wantLacks(t, readFile(t, f.path(".munin", "import-record.json")), `"excluded"`)
	only(t, historyIndexes(t, f))
}

// 使用者先前自行排除來源時，索引同樣不能早於仍在遺忘中的內容回來。
func TestSharedIndexStaysAwayEvenIfTheSourceWasAlreadyExcluded(t *testing.T) {
	f, target := chatDecision(t)
	out := remember(t, exitOK, "--basis", "requested", "--kind", "decision", "--scope", "global", "--title", "備援", "--body", "每天備援一次。", "--source", target[4])
	second := []string{"--id", idOf(t, out), "--seen", versionOf(t, out)}
	record := f.path(".munin", "import-record.json")
	write(t, record, strings.Replace(readFile(t, record), `"seen"`, `"excluded":true,"seen"`, 1))
	lifecycle(t, exitOK, "memory-forget", target[:4])
	lifecycle(t, exitOK, "memory-forget", second)
	wantContains(t, munin(t, exitOK, "memory-restore", "--id", target[1]), "那一筆也復原")
	if found := historyIndexes(t, f); len(found) > 0 {
		t.Errorf("索引提早回來：%+v", found)
	}
	munin(t, exitOK, "memory-restore", "--id", second[1])
	only(t, historyIndexes(t, f))
	wantContains(t, readFile(t, record), `"excluded":true`)
}

func TestRestoredOverviewNeverDuplicatesTheCurrentOne(t *testing.T) {
	f := newImport(t)
	target := overviewOf(t, f, f.idA)
	lifecycle(t, exitOK, "memory-forget", target)
	munin(t, exitOK, "project-update", "--dir", f.a, "--name", "新名稱")
	before := snapshot(t, f.home)
	wantContains(t, munin(t, exitUsage, "memory-restore", "--id", target[1]), "已有另一份概覽")
	wantSame(t, before, snapshot(t, f.home))
	lifecycle(t, exitOK, "memory-forget", overviewOf(t, f, f.idA))
	munin(t, exitOK, "memory-restore", "--id", target[1])
	munin(t, exitOK, "project-update", "--dir", f.a)
}

// 解除紅燈的確認不能放行沒有告知的永久移除，無法保留復原的內容只能走徹底刪除。
func TestForgetNeverRemovesForGood(t *testing.T) {
	library := newMemory(t)
	out := remember(t, exitOK, "--basis", "requested", "--confirm", "--kind", "lesson", "--level", "red", "--scope", "global",
		"--title", "正式庫", "--body", "不直接刪除正式庫。", "--reason", "曾遺失資料")
	file := filepath.Join("lessons", "red", "global.md")
	replaceBody(t, library, file, "不直接刪除正式庫。", "pass"+"word: hunter2")
	target := []string{"--id", idOf(t, out), "--seen", only(t, storedRed(t, library)).Version()}
	before := snapshot(t, filepath.Dir(library))
	for _, more := range [][]string{nil, {"--confirm"}} {
		out := lifecycle(t, exitNeedsConfirm, "memory-forget", target, more...)
		wantContains(t, out, "無法復原", "memory-purge --id "+target[1])
		wantLacks(t, out, "hunter2")
	}
	wantSame(t, before, snapshot(t, filepath.Dir(library)))
	out = lifecycle(t, exitNeedsConfirm, "memory-purge", target[:2])
	wantContains(t, out, "紅燈")
	wantLacks(t, out, "hunter2")
	lifecycle(t, exitOK, "memory-purge", target[:2], "--confirm", field(t, out, "範圍代碼："))
	for name, text := range snapshot(t, filepath.Dir(library)) {
		wantLacks(t, name+text, "hunter2")
	}
}

// 重新出現的同一筆再次遺忘時，先前隔離的不同版本不會被靜默丟棄。
func TestForgettingAgainKeepsTheEarlierVersion(t *testing.T) {
	library := newMemory(t)
	path := filepath.Join(library, "PREFERENCES.md")
	target := saved(t, "編輯器", "使用甲編輯器。")
	before := readFile(t, path)
	lifecycle(t, exitOK, "memory-forget", target)
	write(t, path, before) // 例如由其他設備同步回來
	lifecycle(t, exitOK, "memory-forget", target)
	wantContains(t, munin(t, exitOK, "memory-restore"), "可復原：1 筆")
	write(t, path, strings.Replace(before, "甲編輯器", "乙編輯器", 1))
	target[3] = only(t, stored(t, library, "active")).Version()
	remember(t, exitNeedsConfirm, preference("編輯器", "使用丙工具。")...)
	lifecycle(t, exitOK, "memory-forget", target)
	wantContains(t, readFile(t, forgottenFile(library)), "甲編輯器", "乙編輯器")
	munin(t, exitOK, "memory-restore", "--id", target[1])
	wantContains(t, munin(t, exitOK, "memory-pending"), "使用丙工具。") // 不受同一筆較早的版本限制
	wantContains(t, readFile(t, path), "乙編輯器")
	out := lifecycle(t, exitNeedsConfirm, "memory-purge", target[:2])
	lifecycle(t, exitOK, "memory-purge", target[:2], "--confirm", field(t, out, "範圍代碼："))
	for name, text := range snapshot(t, filepath.Dir(library)) {
		wantLacks(t, name+text, "甲編輯器", "乙編輯器")
	}
}

// 正文不得出現在任何程序的參數中。以包裝程式記錄實際傳給 Git 的參數。
func TestPurgeNeverPassesContentToOtherPrograms(t *testing.T) {
	library := newMemory(t)
	gitIn(t, library, "init", "-q")
	real, _ := exec.LookPath("git")
	target := saved(t, "編輯器", "使用合成編輯器設定。")
	gitIn(t, library, "add", ".")
	gitIn(t, library, "commit", "-qm", "synthetic")
	bin, log := t.TempDir(), filepath.Join(t.TempDir(), "args")
	write(t, filepath.Join(bin, "git"), "#!/bin/sh\nprintf '%s\\n' \"$@\" >> '"+log+"'\nexec '"+real+"' \"$@\"\n")
	if os.Chmod(filepath.Join(bin, "git"), 0o700) != nil || runtime.GOOS == "windows" {
		t.Skip("需要可執行的包裝程式")
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	wantContains(t, lifecycle(t, exitNeedsConfirm, "memory-purge", target[:2]), "Git 歷史：1 個提交")
	wantLacks(t, readFile(t, log), "合成編輯器")

	// 使用者的 Git 設定不影響結果，沒有變更這筆內容的提交也不計入。
	gitIn(t, library, "config", "log.showRoot", "false")
	gitIn(t, library, "config", "diff.interHunkContext", "99")
	second := saved(t, "Next", "Synthetic body line.")
	gitIn(t, library, "commit", "-qam", "second")
	saved(t, "Third", "Another line.")
	gitIn(t, library, "commit", "-qam", "third")
	// 兩處相近的變更之間，沒有變更的內容不計入。
	write(t, filepath.Join(library, "PREFERENCES.md"), "合成前言\n\n"+readFile(t, filepath.Join(library, "PREFERENCES.md"))+"\n合成後記\n")
	gitIn(t, library, "commit", "-qam", "around")
	for _, id := range [][]string{target[:2], second[:2]} {
		wantContains(t, lifecycle(t, exitNeedsConfirm, "memory-purge", id), "Git 歷史：1 個提交")
	}
}

// 匯入等待鎖的期間完成的遺忘，不能經由匯入的輸出再出現。
func TestImportInProgressDoesNotShowForgottenContent(t *testing.T) {
	during := func(t *testing.T, f importFixture, change func()) string {
		t.Helper()
		unlock, err := memory.Lock(f.path(".munin", "library.lock"))
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan string)
		go func() {
			var out bytes.Buffer
			code := run([]string{"memory-import"}, &out, &out)
			done <- fmt.Sprintf("結束碼 %d\n%s", code, out.String())
		}()
		time.Sleep(time.Second)
		change()
		unlock()
		return <-done
	}
	forgotten := func(t *testing.T, f importFixture, item string) {
		t.Helper()
		record := f.path(".munin", "import-record.json")
		id, _, _ := strings.Cut(item, "@")
		text := readFile(t, record)
		if !strings.Contains(text, `"`+id+`":{`) {
			t.Fatal("沒有紀錄", id)
		}
		write(t, record, strings.Replace(text, `"`+id+`":{`, `"`+id+`":{"excluded":true,`, 1))
	}
	t.Run("對話", func(t *testing.T) {
		f, target := chatDecision(t)
		path := f.path(".claude", "projects", "synthetic", conversation(1)+".jsonl")
		write(t, path, readFile(t, path)+claudeLines(f.a, said{"user", "2026-01-04", "仍用單檔資料庫"}))
		out := during(t, f, func() {
			forgotten(t, f, target[4])
			write(t, filepath.Join(f.library, "decisions", "global.md"), "")
			write(t, filepath.Join(f.library, "history", "2026-01.md"), "")
		})
		wantContains(t, out, "結束碼 0", "待分類：0 項", "新增或更新 0 個對話")
		wantLacks(t, out, "單檔資料庫")
		wantLacks(t, snapshot(t, f.library)["history/2026-01.md"], "單檔資料庫")
	})
	// 沒有任何要寫入的變更時，輸出同樣須以鎖內的狀態為準。
	t.Run("文件", func(t *testing.T) {
		f := newImport(t)
		f.document(t, "notes.md", "2026-01-02", "- 偏好深色主題\n- 偏好合成字型\n")
		_, items := wantWaiting(t, 2)
		out := apply(t, exitOK, items[0], asPreference("global", "主題", "偏好深色主題")...)
		f.document(t, "other.md", "2026-01-04", "- 偏好深色主題與合成字型\n")
		out = during(t, f, func() {
			forgotten(t, f, items[0][0])
			record := f.path(".munin", "import-record.json")
			id, _, _ := strings.Cut(items[1][0], "@")
			write(t, record, strings.Replace(readFile(t, record), "{", `{"`+id+`":{"excluded":true},`, 1))
			replaceBody(t, f.library, "PREFERENCES.md", "偏好深色主題", "")
			write(t, filepath.Join(f.library, "PREFERENCES.md"), "")
		})
		wantContains(t, out, "結束碼 0", "待分類：1 項", "偏好深色主題與合成字型")
		wantLacks(t, out, "可能相關的既有內容", "| 偏好合成字型")
	})
}
