package main

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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

// 確認代碼屬於特定的記憶庫、提交與遠端，等量替換也須重新確認。
func TestPurgeCodeIsBoundToTheActualCopies(t *testing.T) {
	setup := func(t *testing.T) (library string, target []string, code, refused func()) {
		library = newMemory(t)
		target = saved(t, "編輯器", "使用合成編輯器設定。")
		old := ""
		return library, target, func() {
				t.Helper()
				old = field(t, lifecycle(t, exitNeedsConfirm, "memory-purge", target[:2]), "範圍代碼：")
			}, func() {
				t.Helper()
				before := snapshot(t, filepath.Dir(library))
				wantContains(t, lifecycle(t, exitNeedsConfirm, "memory-purge", target[:2], "--confirm", old), "範圍已改變")
				wantSame(t, before, snapshot(t, filepath.Dir(library)))
			}
	}
	t.Run("另一個記憶庫", func(t *testing.T) {
		library, target, code, refused := setup(t)
		wantContains(t, lifecycle(t, exitNeedsConfirm, "memory-purge", target[:2]), "記憶庫位置："+library)
		code()
		other := filepath.Join(filepath.Dir(library), "other-memory")
		if err := os.CopyFS(other, os.DirFS(library)); err != nil {
			t.Fatal(err)
		}
		munin(t, exitOK, "memory-init", "--data-root", other, "--confirm")
		refused()
	})
	t.Run("等量替換提交", func(t *testing.T) {
		library, _, code, refused := setup(t)
		gitIn(t, library, "init", "-q")
		gitIn(t, library, "add", ".")
		tree := strings.TrimSpace(gitIn(t, library, "write-tree"))
		commit := func(message string) string {
			return strings.TrimSpace(gitIn(t, library, "commit-tree", tree, "-m", message))
		}
		gitIn(t, library, "tag", "only", commit("first"))
		code()
		gitIn(t, library, "tag", "-f", "only", commit("second"))
		refused()
	})
	t.Run("遠端歸屬", func(t *testing.T) {
		library, _, code, refused := setup(t)
		gitIn(t, library, "init", "-q")
		gitIn(t, library, "add", ".")
		gitIn(t, library, "commit", "-qm", "synthetic")
		gitIn(t, library, "remote", "add", "one", "/tmp/synthetic-one.git")
		gitIn(t, library, "remote", "add", "two", "/tmp/synthetic-two.git")
		gitIn(t, library, "update-ref", "refs/remotes/one/main", "HEAD")
		code()
		gitIn(t, library, "update-ref", "-d", "refs/remotes/one/main")
		gitIn(t, library, "update-ref", "refs/remotes/two/main", "HEAD")
		refused()
		code()
		gitIn(t, library, "remote", "set-url", "two", "/tmp/synthetic-three.git")
		refused()
	})
	t.Run("登記的設備", func(t *testing.T) {
		library, _, code, refused := setup(t)
		gitIn(t, library, "init", "-q")
		gitIn(t, library, "remote", "add", "one", "/tmp/synthetic-one.git")
		write(t, filepath.Join(library, "keeper-devices", "a.json"), "{}")
		code()
		if err := os.Rename(filepath.Join(library, "keeper-devices", "a.json"), filepath.Join(library, "keeper-devices", "b.json")); err != nil {
			t.Fatal(err)
		}
		refused()
	})
	t.Run("列出的其他檔案", func(t *testing.T) {
		library, _, code, refused := setup(t)
		write(t, filepath.Join(library, "note.txt"), "使用合成編輯器設定。甲")
		code()
		write(t, filepath.Join(library, "note.txt"), "使用合成編輯器設定。乙")
		refused()
	})
}

// pausedGit 讓第 n 次執行的 git 子命令停下來，直到呼叫 resume。
func pausedGit(t *testing.T, command string, n int) (reached func(), resume func()) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("需要 shell 包裝程式")
	}
	real, err := exec.LookPath("git")
	if err != nil {
		t.Skip("需要 git")
	}
	dir := t.TempDir()
	write(t, filepath.Join(dir, "bin", "git"), fmt.Sprintf(`#!/bin/sh
for a in "$@"; do
  if [ "$a" = %s ]; then
    echo x >> '%[2]s/count'
    if [ "$(wc -l < '%[2]s/count')" -eq %d ]; then
      : > '%[2]s/reached'
      while [ ! -e '%[2]s/resume' ]; do sleep 0.02; done
    fi
    break
  fi
done
exec '%[4]s' "$@"
`, command, dir, n, real))
	if err := os.Chmod(filepath.Join(dir, "bin", "git"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Join(dir, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
	resume = func() { write(t, filepath.Join(dir, "resume"), "") }
	t.Cleanup(resume)
	return func() {
		t.Helper()
		for range 500 {
			if _, err := os.Stat(filepath.Join(dir, "reached")); err == nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("沒有執行到 git " + command)
	}, resume
}

func background(args ...string) chan string {
	done := make(chan string, 1)
	go func() {
		var out bytes.Buffer
		code := run(args, &out, &out)
		done <- fmt.Sprintf("結束碼 %d\n%s", code, out.String())
	}()
	return done
}

// 執行途中撤回的授權對尚未發生的清除有效。最後的核對與清除之間，授權不能改變。
func TestAccessCannotChangeUnderneathAPurge(t *testing.T) {
	setup := func(t *testing.T) (f importFixture, confirmed, limit []string) {
		f, target := chatDecision(t)
		gitIn(t, f.library, "init", "-q")
		gitIn(t, f.library, "add", ".")
		gitIn(t, f.library, "commit", "-qm", "synthetic")
		lifecycle(t, exitOK, "memory-forget", target[:4])
		code := field(t, lifecycle(t, exitNeedsConfirm, "memory-purge", target[:2]), "範圍代碼：")
		return f, append([]string{"memory-purge", "--confirm", code}, target[:2]...), []string{"memory-access", "--limit", "project:" + f.idA + "=isolated"}
	}
	t.Run("盤點期間", func(t *testing.T) {
		f, confirmed, limit := setup(t)
		before := snapshot(t, f.library)
		reached, resume := pausedGit(t, "log", 1)
		done := background(confirmed...)
		reached()
		munin(t, exitOK, limit...)
		quarantined := readFile(t, forgottenFile(f.library))
		resume()
		wantContains(t, <-done, "結束碼 1", "受限")
		wantSame(t, before, snapshot(t, f.library))
		if readFile(t, forgottenFile(f.library)) != quarantined {
			t.Error("隔離內容不應變更")
		}
	})
	t.Run("最後核對之後", func(t *testing.T) {
		_, confirmed, limit := setup(t)
		reached, resume := pausedGit(t, "--reflog", 3) // 盤點用兩次，持有授權鎖後再核對一次
		done := background(confirmed...)
		reached()
		limited := background(limit...)
		select {
		case out := <-limited:
			t.Fatal("清除完成前授權已改變", out)
		case <-time.After(300 * time.Millisecond):
		}
		resume()
		wantContains(t, <-done, "結束碼 0", "已清除")
		wantContains(t, <-limited, "結束碼 0")
	})
	t.Run("提交期間改變", func(t *testing.T) {
		f, confirmed, _ := setup(t)
		reached, resume := pausedGit(t, "--reflog", 3)
		done := background(confirmed...)
		reached()
		replacement := strings.TrimSpace(gitIn(t, f.library, "commit-tree", "HEAD^{tree}", "-m", "other"))
		gitIn(t, f.library, "tag", "other", replacement)
		resume()
		wantContains(t, <-done, "結束碼 3", "範圍已改變")
	})
	// 遺忘、復原與封存等待期間撤回的授權同樣有效。
	for _, command := range []string{"memory-forget", "memory-archive", "memory-restore"} {
		t.Run(command, func(t *testing.T) {
			f := newImport(t)
			out := remember(t, exitOK, "--basis", "requested", "--kind", "decision", "--scope", "project:"+f.idA, "--title", "甲的決定", "--body", "甲的決定正文。")
			args := []string{command, "--id", idOf(t, out), "--seen", versionOf(t, out)}
			if command == "memory-restore" {
				lifecycle(t, exitOK, "memory-forget", args[1:])
				args = args[:3]
			}
			before := snapshot(t, f.library)
			config := f.path(".munin", "config.json")
			unlock, err := memory.Lock(config + ".lock")
			if err != nil {
				t.Fatal(err)
			}
			done := background(args...)
			time.Sleep(300 * time.Millisecond)
			write(t, config, strings.Replace(readFile(t, config), "{", `{"access_limits":{"project:`+f.idA+`":"isolated"},`, 1))
			unlock()
			wantContains(t, <-done, "結束碼 1", "受限")
			wantSame(t, before, snapshot(t, f.library))
		})
	}
}

// project-update 會把進度加進使用者已有的當日摘要，關聯不能只看來源。
func TestProgressInTheUsersOwnDailySummaryIsDerived(t *testing.T) {
	setup := func(t *testing.T) (f importFixture, target []string, daily string) {
		f = newImport(t)
		remember(t, exitOK, "--basis", "requested", "--kind", "daily", "--scope", "project:"+f.idA, "--title", "自訂摘要", "--body", "使用者的合成記錄")
		progress(t, f, "完成合成模組甲")
		daily = filepath.Join(f.library, "daily", "2026-01-05.md")
		wantContains(t, readFile(t, daily), "使用者的合成記錄\n- 完成合成模組甲")
		return f, overviewOf(t, f, f.idA), daily
	}
	f, target, daily := setup(t)
	wantContains(t, lifecycle(t, exitOK, "memory-forget", target), "相同進度的每日摘要 1 筆", "仍可能含相同資訊")
	wantLacks(t, munin(t, exitOK, "memory-search", "--deep", "--project", f.idA, "合成模組甲"), "- 完成合成模組甲")
	wantContains(t, readFile(t, daily), "自訂摘要", "使用者的合成記錄")
	munin(t, exitOK, "memory-restore", "--id", target[1])
	wantContains(t, readFile(t, daily), "使用者的合成記錄\n- 完成合成模組甲")

	f, target, daily = setup(t)
	out := lifecycle(t, exitNeedsConfirm, "memory-purge", target[:2])
	lifecycle(t, exitOK, "memory-purge", target[:2], "--confirm", field(t, out, "範圍代碼："))
	for name, text := range snapshot(t, f.home) {
		wantLacks(t, name+text, "合成模組甲")
	}
	wantContains(t, readFile(t, daily), "使用者的合成記錄")

	// 使用者同一天的另一份摘要主題不同，復原時不併在一起。
	f, _, daily = setup(t)
	out = remember(t, exitOK, "--basis", "requested", "--kind", "daily", "--scope", "project:"+f.idA, "--title", "另一份", "--body", "另一份合成記錄")
	other := []string{"--id", idOf(t, out), "--seen", versionOf(t, out)}
	lifecycle(t, exitOK, "memory-forget", other)
	munin(t, exitOK, "memory-restore", "--id", other[1])
	wantContains(t, readFile(t, daily), "## 另一份")
}

// 沒有讀取權的對話只得到受限，錯誤訊息不含其他內容的識別與位置。
func TestLifecycleErrorsNameNothingRestricted(t *testing.T) {
	f := newImport(t)
	old := overviewOf(t, f, f.idA)
	lifecycle(t, exitOK, "memory-forget", old)
	munin(t, exitOK, "project-update", "--dir", f.a, "--name", "新名稱")
	current := overviewOf(t, f, f.idA)

	// 同一識別重複，以及同一識別但內容不同。
	const twice = "m-00000000000000aa"
	secret := `"project:` + f.idA + `"`
	write(t, filepath.Join(f.library, "decisions", f.idA+".md"), item(0xaa, "甲一", "decision", secret, "active", "", "甲的正文一")+item(0xbb, "甲二", "decision", secret, "active", "", "甲的正文二"))
	write(t, filepath.Join(f.library, "decisions", "hidden-"+f.idA+".md"), item(0xaa, "甲三", "decision", secret, "active", "", "甲的正文三"))
	open := saved(t, "公開", "公開內容正文。")
	lifecycle(t, exitOK, "memory-forget", open)
	write(t, filepath.Join(f.library, "decisions", "taken-"+f.idA+".md"), strings.Replace(item(0xcc, "甲四", "decision", secret, "active", "", "甲的正文四"), "m-00000000000000cc", open[1], 1))
	write(t, filepath.Join(f.library, "project-overviews", "p-00000000000000dd.md"), "## 壞\n<!-- munin {\"id\": -->\n")
	munin(t, exitOK, "memory-access", "--limit", "project:"+f.idA+"=isolated", "--limit", "project:p-00000000000000dd=isolated")

	before := snapshot(t, f.home)
	for _, c := range []struct {
		code int
		args []string
	}{
		{exitFailed, []string{"memory-restore", "--id", old[1]}},
		{exitFailed, []string{"memory-purge", "--id", old[1]}},
		{exitFailed, []string{"memory-purge", "--id", twice}},
		{exitFailed, []string{"memory-forget", "--id", twice, "--seen", "x"}},
		{exitFailed, []string{"memory-archive", "--id", twice, "--seen", "x"}},
		{exitUsage, []string{"memory-restore", "--id", open[1]}},
		{exitUsage, []string{"memory-forget", "--id", "m-0000000000000000", "--seen", "x"}},
		{exitUsage, []string{"memory-purge", "--id", "m-0000000000000000"}},
	} {
		out := munin(t, c.code, append(c.args, "--project", "none")...)
		wantLacks(t, out, f.idA, current[1], "p-00000000000000dd", "甲")
	}
	wantSame(t, before, snapshot(t, f.home))
}

// 索引的標題取自對話首句，盤點、復原清單與相關內容都不顯示。
func TestLifecycleNeverPrintsTheTitleOfAnIndex(t *testing.T) {
	f, _ := chatDecision(t)
	index := only(t, historyIndexes(t, f))
	id := []string{"--id", index.ID, "--seen", index.Version()}
	out := lifecycle(t, exitNeedsConfirm, "memory-purge", id[:2])
	out += lifecycle(t, exitOK, "memory-forget", id)
	out += munin(t, exitOK, "memory-restore")
	out += munin(t, exitOK, "memory-restore", "--id", index.ID)
	wantContains(t, out, index.ID, "標題取自對話")
	wantLacks(t, out, "選用單檔")
}

// 使用者的摘要與 Munin 追加的進度在同一個檔案。以「清單形狀 × 換行 × 檔案中的位置 × 操作」驗證：
// 只移除 Munin 追加的那一行，不能確定的保留並告知，復原後逐位元組相同。
func TestOnlyAppendedProgressLeavesTheUsersDailySummary(t *testing.T) {
	const done = "- 已完成"
	type shape struct {
		name     string
		body     string                   // 使用者自己寫的正文
		progress []string                 // 依序執行的 project-update，最後一次是概覽目前的進度
		edit     func(file string) string // 之後使用者手動修改
		want     string                   // 停用後的正文，空字串表示與停用前相同
	}
	shapes := []shape{
		{name: "平面清單", body: "- 接口\n- 介面", progress: []string{"已完成"}, want: "- 接口\n- 介面"},
		{name: "分組的縮排清單", body: "- 接口\n  - 已完成\n- 介面\n\t- 已完成\n- 文件待確認", progress: []string{"已完成"}, want: "- 接口\n  - 已完成\n- 介面\n\t- 已完成\n- 文件待確認"},
		{name: "只有縮排的相同文字", body: "- 接口\n  - 已完成", progress: []string{"已完成"}, want: "- 接口\n  - 已完成"},
		{name: "行尾空白與其他符號", body: "- 已完成  \n* 已完成\n已完成", progress: []string{"已完成"}, want: "- 已完成  \n* 已完成\n已完成"},
		{name: "自寫相同的一行在中間", body: "- 接口\n" + done + "\n- 介面", progress: []string{"已完成"}},
		{name: "自寫相同的一行在結尾", body: "- 接口\n" + done, progress: []string{"已完成"}},
		{name: "追加後又自寫相同的一行", body: "- 接口", progress: []string{"已完成"}, edit: func(s string) string {
			return strings.Replace(s, "- 接口", done+"\n- 接口", 1)
		}},
		{name: "追加後改成縮排", body: "- 接口", progress: []string{"已完成"}, edit: func(s string) string {
			return strings.Replace(s, done, "  "+done, 1)
		}},
		{name: "追加後繼續記錄", body: "- 接口", progress: []string{"已完成"}, edit: func(s string) string {
			return strings.Replace(s, done, done+"~- 介面~  - 已完成", 1)
		}, want: "- 接口\n- 介面\n  - 已完成"},
		{name: "先後兩種進度", body: "- 接口", progress: []string{"進行中", "已完成"}, want: "- 接口\n- 進行中"},
		{name: "同一進度多次", body: "- 接口\n  - 已完成", progress: []string{"已完成", "進行中", "已完成"}, want: "- 接口\n  - 已完成\n- 進行中"},
	}
	const others = "手寫前言\n\n## 手寫\n- 已完成\n\n"
	for _, s := range shapes {
		for _, newline := range []string{"\n", "\r\n"} {
			for _, place := range []string{"單獨", "夾在其他內容之間", "結尾沒有換行"} {
				// setup 建立檔案並更新進度。expect 由正文組出停用後應有的整個檔案，不使用被測的程式。
				setup := func(t *testing.T) (f importFixture, target []string, daily, before, expect string) {
					f = newImport(t)
					progress(t, f, "初始") // 先建立概覽，不影響下面的檔案
					daily = filepath.Join(f.library, "daily", "2026-01-05.md")
					build := func(body string) string {
						text := item(0xd1, "自訂摘要", "daily", `"project:`+f.idA+`"`, "active", "", body)
						text = strings.TrimRight(text, "\n") + "\n"
						switch place {
						case "夾在其他內容之間":
							text = others + text + "\n" + item(0xd2, "其他", "daily", `"project:`+f.idB+`"`, "active", "", done)
						case "結尾沒有換行":
							text = strings.TrimRight(text, "\n")
						}
						return strings.ReplaceAll(text, "\n", newline)
					}
					write(t, daily, build(s.body))
					for _, text := range s.progress {
						progress(t, f, text)
					}
					if s.edit != nil {
						front, own, _ := strings.Cut(readFile(t, daily), "## 自訂摘要") // 不碰前面的手寫內容
						write(t, daily, front+"## 自訂摘要"+strings.ReplaceAll(s.edit(own), "~", newline))
					}
					before, expect = readFile(t, daily), build(s.want)
					if s.want == "" {
						expect = before
					}
					return f, overviewOf(t, f, f.idA), daily, before, expect
				}
				// 只追加一次時，連同註解中的紀錄都須與更新進度以前逐位元組相同。其他情況的註解仍有其他行的紀錄。
				visible := func(text string) string {
					if len(s.progress) == 1 && s.want != "" {
						return text
					}
					return regexp.MustCompile(`,"appended":\[[^\]]*\]`).ReplaceAllString(text, "")
				}
				name := s.name + "/" + map[string]string{"\n": "LF", "\r\n": "CRLF"}[newline] + "/" + place
				told := func(t *testing.T, out string) {
					t.Helper()
					_, listed, _ := strings.Cut(out, "仍可能含相同資訊")
					wantContains(t, listed, filepath.Join("daily", "2026-01-05.md"))
				}
				t.Run(name+"/遺忘與復原", func(t *testing.T) {
					f, target, daily, _, expect := setup(t)
					all := snapshot(t, f.library)
					told(t, lifecycle(t, exitOK, "memory-forget", target))
					wantText(t, visible(expect), visible(readFile(t, daily)))
					munin(t, exitOK, "memory-restore", "--id", target[1])
					wantSame(t, all, snapshot(t, f.library))
					lifecycle(t, exitOK, "memory-forget", target) // 復原後仍認得同一行
					wantText(t, visible(expect), visible(readFile(t, daily)))
				})
				t.Run(name+"/徹底刪除", func(t *testing.T) {
					f, target, daily, before, expect := setup(t)
					all := snapshot(t, f.library)
					out := lifecycle(t, exitNeedsConfirm, "memory-purge", target[:2])
					told(t, out)
					wantSame(t, all, snapshot(t, f.library))
					clear, _, _ := strings.Cut(out, "仍可能含相同資訊")
					if listed := strings.Contains(clear, filepath.Join("daily", "2026-01-05.md")); listed != (before != expect) {
						t.Errorf("預覽與實際移除不同：%v\n%s", listed, out)
					}
					lifecycle(t, exitOK, "memory-purge", target[:2], "--confirm", field(t, out, "範圍代碼："))
					wantText(t, visible(expect), visible(readFile(t, daily)))
				})
				t.Run(name+"/遺忘後徹底刪除", func(t *testing.T) {
					f, target, daily, _, expect := setup(t)
					lifecycle(t, exitOK, "memory-forget", target)
					out := lifecycle(t, exitNeedsConfirm, "memory-purge", target[:2])
					lifecycle(t, exitOK, "memory-purge", target[:2], "--confirm", field(t, out, "範圍代碼："))
					wantText(t, visible(expect), visible(readFile(t, daily)))
					if data, err := os.ReadFile(forgottenFile(f.library)); err == nil {
						t.Errorf("不應留下復原內容：%s", data)
					}
				})
			}
		}
	}
}

func wantText(t *testing.T, want, got string) {
	t.Helper()
	if got != want {
		t.Errorf("內容不同\n應為 %q\n實際 %q", want, got)
	}
}

// 遺忘後立即復原，不論條目在檔案的哪個位置、檔案是什麼格式，整個記憶庫都逐位元組相同。
func TestRestoringAtOnceIsByteForByte(t *testing.T) {
	entries := []string{
		item(0xe1, "甲", "preference", `"global"`, "active", "", "甲的正文。\n\n- 清單\n    - 子項"),
		item(0xe2, "乙", "preference", `"global"`, "active", "", "\n乙的正文，註解後有空行。\n\n\n"),
		item(0xe3, "乙", "preference", `"global"`, "pending", `,"replaces":"m-00000000000000e2"`, "乙的候選。"),
		item(0xe4, "丙", "preference", `"global"`, "active", `,"custom": {"b": 1,  "a": 2}`, "丙的正文。"),
	}
	for name, change := range map[string]func(string) string{
		"LF":    func(s string) string { return s },
		"CRLF":  func(s string) string { return strings.ReplaceAll(s, "\n", "\r\n") },
		"混合換行":  func(s string) string { return strings.Replace(s, "\n", "\r\n", 3) },
		"BOM":   func(s string) string { return "\ufeff" + s },
		"沒有換行":  func(s string) string { return strings.TrimRight(s, "\n") },
		"前有手寫":  func(s string) string { return "# 偏好\n前言\n\n" + s },
		"標題後空行": func(s string) string { return strings.ReplaceAll(s, "\n<!--", "\n\n<!--") },
	} {
		for _, order := range [][]int{{0, 1, 2, 3}, {2, 0, 3, 1}, {1}, {2, 1}} {
			for _, id := range []string{"m-00000000000000e1", "m-00000000000000e2", "m-00000000000000e4"} {
				text := ""
				for _, i := range order {
					text += entries[i]
				}
				if text = change(text); !strings.Contains(text, `"id":"`+id) {
					continue
				}
				t.Run(fmt.Sprint(name, order, id), func(t *testing.T) {
					library := newMemory(t)
					write(t, filepath.Join(library, "PREFERENCES.md"), text)
					var target []string
					for _, e := range stored(t, library, "active") {
						if e.ID == id {
							target = []string{"--id", e.ID, "--seen", e.Version()}
						}
					}
					before := snapshot(t, library)
					lifecycle(t, exitOK, "memory-forget", target)
					wantLacks(t, readFile(t, filepath.Join(library, "PREFERENCES.md")), id)
					munin(t, exitOK, "memory-restore", "--id", id)
					wantSame(t, before, snapshot(t, library))
				})
			}
		}
	}
}

// 期間另有變動而不能逐位元組放回時，使用者的行與縮排一行都不能少。
func TestRestoringIntoAChangedDailySummaryLosesNothing(t *testing.T) {
	daily := func(f importFixture) string { return filepath.Join(f.library, "daily", "2026-01-05.md") }
	dailyOf := func(t *testing.T, f importFixture) []string {
		t.Helper()
		for _, e := range stored(t, f.library, "active") {
			if e.Kind == "daily" {
				return []string{"--id", e.ID, "--seen", e.Version()}
			}
		}
		t.Fatal("沒有每日摘要")
		return nil
	}
	t.Run("併入同一天新建的摘要", func(t *testing.T) {
		f := newImport(t)
		progress(t, f, "進行中")
		write(t, daily(f), strings.TrimRight(readFile(t, daily(f)), "\n")+"\n- 接口\n  - 已完成\n- 介面\n  - 已完成\n")
		old := dailyOf(t, f)
		lifecycle(t, exitOK, "memory-forget", old)
		progress(t, f, "已完成")
		progress(t, f, "進行中")
		munin(t, exitOK, "memory-restore", "--id", old[1])
		wantContains(t, readFile(t, daily(f)), "- 已完成\n- 進行中\n- 接口\n  - 已完成\n- 介面\n  - 已完成\n")
		if n := strings.Count(readFile(t, daily(f)), "- 進行中"); n != 1 {
			t.Errorf("Munin 追加的同一進度不應重複，實際 %d 行", n)
		}
	})
	t.Run("摘要另有新的記錄", func(t *testing.T) {
		f := newImport(t)
		progress(t, f, "進行中")
		progress(t, f, "已完成")
		target := overviewOf(t, f, f.idA)
		lifecycle(t, exitOK, "memory-forget", target)
		write(t, daily(f), strings.TrimRight(readFile(t, daily(f)), "\n")+"\n- 接口\n  - 已完成\n")
		munin(t, exitOK, "memory-restore", "--id", target[1])
		wantContains(t, readFile(t, daily(f)), "- 進行中\n- 接口\n  - 已完成\n- 已完成\n")
		lifecycle(t, exitOK, "memory-forget", target) // 補回的行仍是 Munin 追加的
		wantContains(t, readFile(t, daily(f)), "- 進行中\n- 接口\n  - 已完成\n")
		wantLacks(t, readFile(t, daily(f)), "\n- 已完成")
	})
}

// 沒有追加紀錄的一行分不出是誰寫的，保留並指出檔案。
func TestProgressWithoutARecordIsKeptAndReported(t *testing.T) {
	f := newImport(t)
	progress(t, f, "已完成")
	daily := filepath.Join(f.library, "daily", "2026-01-05.md")
	write(t, daily, regexp.MustCompile(`,"appended":\[[^\]]*\]`).ReplaceAllString(readFile(t, daily), ""))
	before := readFile(t, daily)
	target := overviewOf(t, f, f.idA)
	for _, out := range []string{lifecycle(t, exitNeedsConfirm, "memory-purge", target[:2]), lifecycle(t, exitOK, "memory-forget", target)} {
		wantContains(t, out, "仍可能含相同資訊", filepath.Join("daily", "2026-01-05.md"))
		wantLacks(t, out, "每日摘要中由", "相同進度的每日摘要 1 筆")
	}
	wantText(t, before, readFile(t, daily))
}

// 整份摘要先在隔離中時，徹底刪除概覽只清除其中追加的一行，摘要復原後其他內容不變。
func TestPurgeTakesOnlyTheAppendedLineFromAQuarantinedSummary(t *testing.T) {
	f := newImport(t)
	progress(t, f, "初始")
	daily := filepath.Join(f.library, "daily", "2026-01-05.md")
	original := item(0xd1, "自訂摘要", "daily", `"project:`+f.idA+`"`, "active", "", "- 接口\n  - 已完成")
	write(t, daily, original)
	progress(t, f, "已完成")
	target := overviewOf(t, f, f.idA)
	for _, e := range stored(t, f.library, "active") {
		if e.Kind == "daily" {
			lifecycle(t, exitOK, "memory-forget", []string{"--id", e.ID, "--seen", e.Version()})
		}
	}
	out := lifecycle(t, exitNeedsConfirm, "memory-purge", target[:2])
	wantContains(t, out, "隔離中的復原內容：每日摘要中由 project-update 追加的一行")
	lifecycle(t, exitOK, "memory-purge", target[:2], "--confirm", field(t, out, "範圍代碼："))
	munin(t, exitOK, "memory-restore", "--id", "m-00000000000000d1")
	wantText(t, original, readFile(t, daily))
}

// 只移出一行的摘要仍是使用者的，徹底刪除概覽時，對摘要的待確認更正不算衍生內容。
func TestPurgeKeepsProposalsForASummaryThatOnlyLostALine(t *testing.T) {
	for _, forget := range []bool{false, true} {
		f := newImport(t)
		progress(t, f, "初始")
		daily := filepath.Join(f.library, "daily", "2026-01-05.md")
		write(t, daily, item(0xd1, "自訂摘要", "daily", `"project:`+f.idA+`"`, "active", "", "- 接口"))
		progress(t, f, "已完成")
		write(t, filepath.Join(f.library, "daily", "2026-01-06.md"), item(0xd3, "自訂摘要", "daily", `"project:`+f.idA+`"`, "pending", `,"replaces":"m-00000000000000d1"`, "- 接口改名"))
		target := overviewOf(t, f, f.idA)
		if forget {
			lifecycle(t, exitOK, "memory-forget", target)
			for _, e := range stored(t, f.library, "pending") { // 摘要仍在使用，它的更正可以單獨遺忘與復原
				lifecycle(t, exitOK, "memory-forget", []string{"--id", e.ID, "--seen", e.Version()})
				munin(t, exitOK, "memory-restore", "--id", e.ID)
			}
		}
		out := lifecycle(t, exitNeedsConfirm, "memory-purge", target[:2])
		lifecycle(t, exitOK, "memory-purge", target[:2], "--confirm", field(t, out, "範圍代碼："))
		wantContains(t, readFile(t, filepath.Join(f.library, "daily", "2026-01-06.md")), "接口改名")
		wantContains(t, readFile(t, daily), "- 接口")
	}
}
