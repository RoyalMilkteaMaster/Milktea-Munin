package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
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
// 兩次遺忘各有一份不同版本的索引時，復原其中一次不會丟掉它的版本。
func TestAnotherVersionOfTheIndexKeepsItsOwnRecord(t *testing.T) {
	f, target := chatDecision(t)
	out := remember(t, exitOK, "--basis", "requested", "--kind", "decision", "--scope", "global", "--title", "備援", "--body", "每天備援一次。", "--source", target[4])
	second := []string{"--id", idOf(t, out), "--seen", versionOf(t, out)}
	index := filepath.Join(f.library, "history", "2026-01.md")
	text := readFile(t, index)
	lifecycle(t, exitOK, "memory-forget", target[:4])
	write(t, index, strings.Replace(text, "單檔資料庫", "單檔資料庫（使用者改過）", 1))
	lifecycle(t, exitOK, "memory-forget", second)
	munin(t, exitOK, "memory-restore", "--id", second[1])
	wantContains(t, readFile(t, forgottenFile(f.library)), "單檔資料庫（使用者改過）")
	munin(t, exitOK, "memory-restore", "--id", target[1])
	wantText(t, text, readFile(t, index))
	wantContains(t, readFile(t, forgottenFile(f.library)), "單檔資料庫（使用者改過）")
}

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
	write(t, keyFile(f.library), strings.Repeat("0f", 32)+"\n") // 紀錄不在而留下的金鑰
	locked(func() { lifecycle(t, exitFailed, "memory-forget", target) })
	if err := os.Remove(keyFile(f.library)); err != nil {
		t.Fatal(err)
	}

	// 復原內容損壞時停止，不覆寫其他可復原的內容。
	write(t, forgottenFile(f.library), "損壞")
	before := snapshot(t, f.home)
	wantContains(t, lifecycle(t, exitFailed, "memory-forget", target), "~/.munin", "forgotten.json", "可自行刪除")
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
		archived := readFile(t, filepath.Join(f.library, "archive", "daily", "2026-01-05.md"))
		munin(t, exitOK, "memory-restore", "--id", target[1]) // 摘要已封存，進度自成一筆，不改寫封存的內容
		wantContains(t, archived, "合成模組甲")
		wantText(t, archived, readFile(t, filepath.Join(f.library, "archive", "daily", "2026-01-05.md")))
		wantContains(t, readFile(t, filepath.Join(f.library, "daily", "2026-01-05.md")), "- 完成合成模組乙\n")

		// 遺忘期間為同一天新建的摘要，復原後兩筆並存，不合併文字。
		f, _, daily := setup(t)
		for _, e := range stored(t, f.library, "active") {
			if e.Kind == "daily" {
				lifecycle(t, exitOK, "memory-forget", []string{"--id", e.ID, "--seen", e.Version()})
				progress(t, f, "完成合成模組丙")
				wantContains(t, munin(t, exitOK, "memory-restore", "--id", e.ID), "已復原")
			}
		}
		if n := strings.Count(readFile(t, daily), "<!-- munin"); n != 2 {
			t.Errorf("復原的一筆與期間新建的一筆應並存，實際 %d", n)
		}
		wantContains(t, readFile(t, daily), "- 完成合成模組甲\n- 完成合成模組乙\n", "- 完成合成模組丙\n")
		progress(t, f, "完成合成模組丁") // 之後的進度仍只加在其中一筆
		if n := strings.Count(readFile(t, daily), "<!-- munin"); n != 2 {
			t.Errorf("不應再另建一筆，實際 %d", n)
		}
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

// 使用者先建立自己的當日摘要時，進度另成一筆，使用者的條目逐位元組不變。遺忘與清除只處理進度那一筆。
func TestProgressInTheUsersOwnDailySummaryIsDerived(t *testing.T) {
	setup := func(t *testing.T) (f importFixture, target []string, daily, own string) {
		f = newImport(t)
		remember(t, exitOK, "--basis", "requested", "--kind", "daily", "--scope", "project:"+f.idA, "--title", "甲", "--body", "使用者的合成記錄")
		daily = filepath.Join(f.library, "daily", "2026-01-05.md")
		own = readFile(t, daily)
		progress(t, f, "完成合成模組甲")
		wantText(t, own, strings.TrimSuffix(readFile(t, daily)[:len(own)+1], "\n"))
		// 讀取仍能一次取得同一天的兩筆。
		wantContains(t, munin(t, exitOK, "memory-search", "--project", f.idA, "甲"), "使用者的合成記錄", "- 完成合成模組甲")
		return f, overviewOf(t, f, f.idA), daily, own
	}
	f, target, daily, own := setup(t)
	all := snapshot(t, f.library)
	wantContains(t, lifecycle(t, exitOK, "memory-forget", target), "相同進度的每日摘要 1 筆", "仍可能含相同資訊")
	wantLacks(t, munin(t, exitOK, "memory-search", "--deep", "--project", f.idA, "合成模組甲"), "- 完成合成模組甲")
	wantText(t, own+"\n", readFile(t, daily))
	munin(t, exitOK, "memory-restore", "--id", target[1])
	wantSame(t, all, snapshot(t, f.library))

	f, target, daily, own = setup(t)
	out := lifecycle(t, exitNeedsConfirm, "memory-purge", target[:2])
	lifecycle(t, exitOK, "memory-purge", target[:2], "--confirm", field(t, out, "範圍代碼："))
	for name, text := range snapshot(t, f.home) {
		wantLacks(t, name+text, "合成模組甲")
	}
	wantText(t, own+"\n", readFile(t, daily))

	// 使用者同一天的另一份摘要主題不同，復原時不併在一起。
	f, _, daily, _ = setup(t)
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

// 使用者的摘要與 Munin 的進度在同一個檔案，也可能由使用者寫進同一筆。以「清單形狀 × 換行 × 檔案中的位置 × 操作」驗證：
// 只移出 Munin 寫入的一筆或一行，不能確定的保留並告知，復原後逐位元組相同。
// 預期的整個檔案由文字組成，連同註解都逐位元組比較，不使用被測的程式。
func TestOnlyAppendedProgressLeavesTheUsersDailySummary(t *testing.T) {
	const done = "- 已完成"
	type shape struct {
		name     string
		own      string   // 使用者在更新進度以前寫的摘要
		progress []string // 依序執行的 project-update，最後一次是概覽目前的進度
		mixed    string   // 之後使用者把進度那一筆的正文改成這樣，空字串表示沒有修改
		left     string   // 停用後那一筆的正文，空字串表示整筆移出
		mark     int      // 目前進度的標記是第幾個，-1 表示沒有寫入進度
	}
	shapes := []shape{
		{name: "平面清單", own: "- 接口\n- 介面", progress: []string{"已完成"}},
		{name: "分組的縮排清單", own: "- 接口\n  - 已完成\n- 介面\n\t- 已完成\n- 文件待確認", progress: []string{"已完成"}},
		{name: "只有縮排的相同文字", own: "- 接口\n  - 已完成", progress: []string{"已完成"}},
		{name: "行尾空白與其他符號", own: "- 已完成  \n* 已完成\n已完成", progress: []string{"已完成"}},
		{name: "自寫相同的一行在中間", own: "- 接口\n" + done + "\n- 介面", progress: []string{"已完成"}, mark: -1},
		{name: "自寫相同的一行在結尾", own: "- 接口\n" + done, progress: []string{"已完成"}, mark: -1},
		{name: "之後又自寫相同的一行", own: "- 接口", progress: []string{"已完成"}, mixed: done + "\n### 介面\n" + done, left: done + "\n### 介面\n" + done},
		{name: "之後改成縮排", own: "- 接口", progress: []string{"已完成"}, mixed: "- 介面\n  " + done, left: "- 介面\n  " + done},
		{name: "之後在後面記錄", own: "- 接口", progress: []string{"已完成"}, mixed: done + "\n- 介面\n  - 已完成", left: "- 介面\n  - 已完成"},
		{name: "之後在前面記錄", own: "- 接口", progress: []string{"已完成"}, mixed: "- 介面\n\n\t- 已完成\n" + done, left: "- 介面\n\n\t- 已完成"},
		{name: "之後在下一層記錄", own: "- 接口", progress: []string{"已完成"}, mixed: done + "\n  - 細項", left: "  - 細項"},
		{name: "先後兩種進度", own: "- 接口", progress: []string{"進行中", "已完成"}, left: "- 進行中", mark: 1},
		{name: "同一進度多次", own: "- 接口\n  - 已完成", progress: []string{"已完成", "進行中", "已完成"}, left: "- 進行中"},
		{name: "多種進度與記錄", own: "- 接口", progress: []string{"進行中", "已完成", "收尾"}, mixed: "- 進行中\n- 收尾\n- 介面\n- 已完成", left: "- 進行中\n- 介面\n- 已完成", mark: 2},
	}
	marks := regexp.MustCompile(`,"progress_marks":\[([^\]]*)\]`)
	for _, s := range shapes {
		for _, newline := range []string{"\n", "\r\n"} {
			for _, place := range []string{"單獨", "夾在其他內容之間", "結尾沒有換行"} {
				setup := func(t *testing.T) (f importFixture, target []string, daily, before, expect string) {
					f = newImport(t)
					progress(t, f, "初始") // 先建立概覽，不影響下面的檔案
					daily = filepath.Join(f.library, "daily", "2026-01-05.md")
					own := item(0xd1, "自訂摘要", "daily", `"project:`+f.idA+`"`, "active", "", s.own)
					if place == "夾在其他內容之間" {
						own = "手寫前言\n\n## 手寫\n- 已完成\n\n" + own
					}
					own = strings.ReplaceAll(own, "\n", newline)
					write(t, daily, own)
					for _, text := range s.progress {
						progress(t, f, text)
					}
					file, ours := readFile(t, daily), ""
					if file, ours = file[:len(own)], file[len(own):]; file != own || (s.mark < 0) != (ours == "") {
						t.Fatalf("使用者的部分應不變，進度另成一筆：%q", file+ours)
					}
					tail := newline
					switch place {
					case "夾在其他內容之間":
						tail += newline + strings.ReplaceAll(item(0xd2, "其他", "daily", `"project:`+f.idB+`"`, "active", "", done), "\n", newline)
					case "結尾沒有換行":
						tail = ""
					}
					if s.mark < 0 {
						return f, overviewOf(t, f, f.idA), daily, own, own
					}
					head, body, _ := strings.Cut(ours, " -->"+newline)
					head += " -->" + newline
					if body = strings.TrimRight(body, "\r\n"); s.mixed != "" {
						body = strings.ReplaceAll(s.mixed, "\n", newline)
					}
					if before = own + head + body + tail; s.left == "" {
						expect = own + strings.TrimLeft(tail, "\r\n")
					} else { // 註解只少了目前進度的標記
						listed := strings.Split(marks.FindStringSubmatch(head)[1], ",")
						kept := ""
						if listed = slices.Delete(listed, s.mark, s.mark+1); len(listed) > 0 {
							kept = `,"progress_marks":[` + strings.Join(listed, ",") + `]`
						}
						expect = own + marks.ReplaceAllLiteralString(head, kept) + strings.ReplaceAll(s.left, "\n", newline) + tail
					}
					write(t, daily, before)
					return f, overviewOf(t, f, f.idA), daily, before, expect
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
					wantText(t, expect, readFile(t, daily))
					munin(t, exitOK, "memory-restore", "--id", target[1])
					wantSame(t, all, snapshot(t, f.library))
					if data, err := os.ReadFile(forgottenFile(f.library)); err == nil {
						t.Errorf("復原後不應留下復原內容：%s", data)
					}
					lifecycle(t, exitOK, "memory-forget", target) // 復原後仍認得同一行
					wantText(t, expect, readFile(t, daily))
				})
				t.Run(name+"/徹底刪除", func(t *testing.T) {
					f, target, daily, before, expect := setup(t)
					all := snapshot(t, f.library)
					out := lifecycle(t, exitNeedsConfirm, "memory-purge", target[:2])
					told(t, out)
					wantSame(t, all, snapshot(t, f.library))
					clear, _, _ := strings.Cut(out, "仍可能含相同資訊")
					want := "" // 預覽須說明那一筆實際移除的部分
					switch {
					case before == expect:
					case s.left == "":
						want = "：每日摘要，" + filepath.Join("daily", "2026-01-05.md")
					case strings.Count(before, "已完成")+strings.Count(before, "收尾") == strings.Count(expect, "已完成")+strings.Count(expect, "收尾"):
						want = "：每日摘要中失效的進度標記，正文不變，" + filepath.Join("daily", "2026-01-05.md")
					default:
						want = "：每日摘要中由 project-update 追加的一行，" + filepath.Join("daily", "2026-01-05.md")
					}
					if listed := strings.Count(clear, filepath.Join("daily", "2026-01-05.md")); want == "" && listed != 0 || want != "" && (listed != 1 || !strings.Contains(clear, want)) {
						t.Errorf("預覽與實際移除不同，應列出 %q\n%s", want, out)
					}
					lifecycle(t, exitOK, "memory-purge", target[:2], "--confirm", field(t, out, "範圍代碼："))
					wantText(t, expect, readFile(t, daily))
				})
				t.Run(name+"/遺忘後徹底刪除", func(t *testing.T) {
					f, target, daily, _, expect := setup(t)
					lifecycle(t, exitOK, "memory-forget", target)
					out := lifecycle(t, exitNeedsConfirm, "memory-purge", target[:2])
					lifecycle(t, exitOK, "memory-purge", target[:2], "--confirm", field(t, out, "範圍代碼："))
					wantText(t, expect, readFile(t, daily))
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
					sections, want := parseSections("", text)
					for _, s := range sections { // 只少了這一筆與它的候選，其他部分逐位元組不變
						if s.id != id && s.text("replaces") != id {
							want += s.raw
						}
					}
					left, _ := os.ReadFile(filepath.Join(library, "PREFERENCES.md")) // 沒有剩下內容時移除檔案
					wantText(t, want, strings.TrimPrefix(string(left), "\ufeff"))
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
	const notes = "### API\n- 進行中\n### UI\n- 進行中\n  - 細項\n"
	t.Run("同一天另有新建的摘要", func(t *testing.T) {
		f := newImport(t)
		progress(t, f, "進行中")
		write(t, daily(f), readFile(t, daily(f))+notes)
		old := dailyOf(t, f)
		before := readFile(t, daily(f))
		lifecycle(t, exitOK, "memory-forget", old)
		progress(t, f, "已完成")
		progress(t, f, "進行中")
		during := readFile(t, daily(f))
		munin(t, exitOK, "memory-restore", "--id", old[1])
		wantText(t, during+"\n"+before, readFile(t, daily(f))) // 雙方都逐位元組保留，兩次寫入不合併
	})
	t.Run("摘要另有新的記錄", func(t *testing.T) {
		f := newImport(t)
		progress(t, f, "進行中")
		progress(t, f, "已完成")
		target, id := overviewOf(t, f, f.idA), dailyOf(t, f)[1]
		lifecycle(t, exitOK, "memory-forget", target)
		write(t, daily(f), readFile(t, daily(f))+"- 接口\n  - 已完成\n")
		during := readFile(t, daily(f))
		munin(t, exitOK, "memory-restore", "--id", target[1])
		// 進度自成一筆加在最後，不插進使用者改過的內容，前面逐位元組不變。
		own, ok := strings.CutPrefix(readFile(t, daily(f)), during+"\n")
		if !ok || !regexp.MustCompile(`^## 甲\n<!-- munin \{"id":"m-[0-9a-f]{16}",[^\n]*\} -->\n- 已完成\n$`).MatchString(own) || strings.Contains(own, id) { // 甲是專案的名稱
			t.Errorf("期間的內容應逐位元組不變，進度另成一筆：\n%q", readFile(t, daily(f)))
		}
		wantContains(t, munin(t, exitOK, "memory-search", "--project", f.idA, "已完成"), "- 已完成")
		lifecycle(t, exitOK, "memory-forget", target) // 放回的仍是 Munin 的進度
		wantText(t, during+"\n", readFile(t, daily(f)))
	})
}

// 沒有追加紀錄的一行分不出是誰寫的，保留並指出檔案。
func TestProgressWithoutARecordIsKeptAndReported(t *testing.T) {
	f := newImport(t)
	progress(t, f, "已完成")
	daily := filepath.Join(f.library, "daily", "2026-01-05.md")
	write(t, daily, regexp.MustCompile(`,"progress_marks":\[[^\]]*\]`).ReplaceAllString(readFile(t, daily), ""))
	before := readFile(t, daily)
	target := overviewOf(t, f, f.idA)
	for _, out := range []string{lifecycle(t, exitNeedsConfirm, "memory-purge", target[:2]), lifecycle(t, exitOK, "memory-forget", target)} {
		wantContains(t, out, "仍可能含相同資訊", filepath.Join("daily", "2026-01-05.md"))
		wantLacks(t, out, "每日摘要中由", "相同進度的每日摘要 1 筆")
	}
	wantText(t, before, readFile(t, daily))
}

// 整份摘要先在隔離中時，徹底刪除概覽只清除其中的進度，使用者的記錄復原後逐位元組不變。
func TestPurgeTakesOnlyTheAppendedLineFromAQuarantinedSummary(t *testing.T) {
	f := newImport(t)
	progress(t, f, "已完成")
	daily := filepath.Join(f.library, "daily", "2026-01-05.md")
	const notes = "- 接口\n  - 已完成\n"
	head, _, _ := strings.Cut(readFile(t, daily), "- 已完成")
	write(t, daily, head+"- 已完成\n"+notes)
	target, summary := overviewOf(t, f, f.idA), ""
	for _, e := range stored(t, f.library, "active") {
		if e.Kind == "daily" {
			summary = e.ID
			lifecycle(t, exitOK, "memory-forget", []string{"--id", e.ID, "--seen", e.Version()})
		}
	}
	out := lifecycle(t, exitNeedsConfirm, "memory-purge", target[:2])
	wantContains(t, out, "隔離中的復原內容：每日摘要中由 project-update 追加的一行")
	lifecycle(t, exitOK, "memory-purge", target[:2], "--confirm", field(t, out, "範圍代碼："))
	munin(t, exitOK, "memory-restore", "--id", summary)
	wantText(t, regexp.MustCompile(`,"progress_marks":\[[^\]]*\]`).ReplaceAllString(head, "")+notes, readFile(t, daily))
}

// dailies 是使用中的每日摘要，依檔案順序。
func dailies(t *testing.T, f importFixture) []memory.Entry {
	t.Helper()
	return slices.DeleteFunc(stored(t, f.library, "active"), func(e memory.Entry) bool { return e.Kind != "daily" })
}

// 遺忘概覽時由摘要與它的候選移出的一行，也是那一筆的一部分。徹底刪除摘要後復原概覽，不能讓它們再出現，候選先決定了也一樣。
func TestPurgingASummaryAlsoClearsItsLinesInQuarantine(t *testing.T) {
	for _, decision := range []string{"", "--discard", "--accept"} {
		t.Run("候選"+decision, func(t *testing.T) {
			f := newImport(t)
			progress(t, f, "已完成")
			daily := filepath.Join(f.library, "daily", "2026-01-05.md")
			write(t, daily, readFile(t, daily)+"- 手寫\n")
			id := only(t, dailies(t, f)).ID
			remember(t, exitNeedsConfirm, "--id", id, "--seen", "舊版本", "--basis", "requested", "--confirm", "--body", "- 接口改名\n- 已完成")
			overview := overviewOf(t, f, f.idA)
			page := filepath.Join(f.library, "project-overviews", f.idA+".md")
			before := readFile(t, page)
			lifecycle(t, exitOK, "memory-forget", overview)
			if p := only(t, stored(t, f.library, "pending")); decision != "" {
				args := []string{"memory-pending", "--id", p.ID, "--seen", p.Version(), decision}
				if decision == "--accept" {
					args = append(args, "--current", only(t, dailies(t, f)).Version())
				}
				munin(t, exitOK, args...)
			}
			out := lifecycle(t, exitNeedsConfirm, "memory-purge", []string{"--id", id})
			if n := strings.Count(out, "隔離中的復原內容："); n != 2 {
				t.Errorf("預覽應列出隔離中的 2 行，實際 %d：\n%s", n, out)
			}
			lifecycle(t, exitOK, "memory-purge", []string{"--id", id}, "--confirm", field(t, out, "範圍代碼："))
			munin(t, exitOK, "memory-restore", "--id", overview[1])
			wantText(t, before, readFile(t, page))
			if _, err := os.Stat(daily); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("摘要、候選與由它們移出的一行都不應再出現：\n%s", readFile(t, daily))
			}
		})
	}
}

// 摘要仍在遺忘中時復原概覽，由它的候選移出的一行也要等摘要復原，而且不再是能取代摘要的更正。
func TestLinesFromAProposalWaitForItsSummary(t *testing.T) {
	f := newImport(t)
	progress(t, f, "已完成")
	daily := filepath.Join(f.library, "daily", "2026-01-05.md")
	write(t, daily, readFile(t, daily)+"- 手寫\n")
	id := only(t, dailies(t, f)).ID
	remember(t, exitNeedsConfirm, "--id", id, "--seen", "舊版本", "--basis", "requested", "--confirm", "--body", "- 接口改名\n- 已完成")
	overview := overviewOf(t, f, f.idA)
	lifecycle(t, exitOK, "memory-forget", overview)
	munin(t, exitOK, "memory-pending", "--id", only(t, stored(t, f.library, "pending")).ID, "--seen", only(t, stored(t, f.library, "pending")).Version(), "--discard")
	lifecycle(t, exitOK, "memory-forget", []string{"--id", id, "--seen", only(t, dailies(t, f)).Version()})
	wantContains(t, munin(t, exitOK, "memory-restore", "--id", overview[1]), "到那一筆也復原時才放回")
	if got := stored(t, f.library, "pending"); len(got) != 0 {
		t.Errorf("摘要仍在遺忘中，它的候選不應出現：%+v", got)
	}
	munin(t, exitOK, "memory-restore", "--id", id)
	back := only(t, stored(t, f.library, "pending"))
	wantText(t, "- 已完成", back.Body)
	wantText(t, "", back.Replaces)
}

// 摘要的待確認更正是使用者另寫的內容。遺忘或徹底刪除概覽時只移出其中的進度，不論摘要是移出一行還是整筆，更正都留著。
func TestPurgeKeepsProposalsForASummaryThatOnlyLostALine(t *testing.T) {
	for _, steps := range [][]string{{"已完成"}, {"進行中", "已完成"}} {
		for _, forget := range []bool{false, true} {
			f := newImport(t)
			for _, text := range steps {
				progress(t, f, text)
			}
			daily := filepath.Join(f.library, "daily", "2026-01-05.md")
			for _, e := range stored(t, f.library, "active") {
				if e.Kind == "daily" {
					remember(t, exitNeedsConfirm, "--id", e.ID, "--seen", "舊版本", "--basis", "requested", "--confirm", "--body", "- 接口改名\n- 已完成\n  - 細項")
				}
			}
			target := overviewOf(t, f, f.idA)
			kept := func() {
				t.Helper()
				e := only(t, stored(t, f.library, "pending"))
				wantText(t, "- 接口改名\n  - 細項", e.Body)
				wantContains(t, munin(t, exitOK, "memory-pending"), "接口改名")
			}
			if forget {
				all := snapshot(t, f.library)
				lifecycle(t, exitOK, "memory-forget", target)
				kept()
				munin(t, exitOK, "memory-restore", "--id", target[1])
				wantSame(t, all, snapshot(t, f.library))
				lifecycle(t, exitOK, "memory-forget", target)
				if len(steps) > 1 { // 摘要仍在使用，它的更正可以單獨遺忘與復原
					e := only(t, stored(t, f.library, "pending"))
					lifecycle(t, exitOK, "memory-forget", []string{"--id", e.ID, "--seen", e.Version()})
					munin(t, exitOK, "memory-restore", "--id", e.ID)
				}
			}
			out := lifecycle(t, exitNeedsConfirm, "memory-purge", target[:2])
			lifecycle(t, exitOK, "memory-purge", target[:2], "--confirm", field(t, out, "範圍代碼："))
			kept()
			wantLacks(t, readFile(t, daily), "\n- 已完成")
		}
	}
}

// 註解是合法的 JSON 即可，空白、欄位順序與自訂欄位都不影響判定，而且只改動 progress_marks 欄位中目前進度的標記。
func TestProgressIsFoundInAnyValidComment(t *testing.T) {
	for _, c := range []struct{ name, before, after string }{
		{"符號前後有空白", `{ "id" : "@", "kind":"daily", "scope":[ "project:#" ], "sources":[], "status":"active" , "progress_marks" : [ "1" , "2" ] }`,
			`{ "id" : "@", "kind":"daily", "scope":[ "project:#" ], "sources":[], "status":"active" , "progress_marks" : [ "1" ] }`},
		{"標記在第一個", `{"id":"@","progress_marks":[ "2", "1"],"kind":"daily","scope":["project:#"],"sources":[],"status":"active"}`,
			`{"id":"@","progress_marks":[ "1"],"kind":"daily","scope":["project:#"],"sources":[],"status":"active"}`},
		{"唯一的標記在第一個欄位", `{ "progress_marks": ["2"], "id":"@","kind":"daily","scope":["project:#"],"sources":[],"status":"active"}`,
			`{ "id":"@","kind":"daily","scope":["project:#"],"sources":[],"status":"active"}`},
		{"唯一的標記在最後", `{"id":"@","kind":"daily","scope":["project:#"],"sources":[],"status":"active", "progress_marks": [ "2" ] }`,
			`{"id":"@","kind":"daily","scope":["project:#"],"sources":[],"status":"active" }`},
		{"自訂欄位有相同的值", `{"custom":["2"],"note":"\"progress_marks\":[\"2\"]","id":"@","kind":"daily","scope":["project:#"],"sources":[],"status":"active","more":{"progress_marks":["2"],"appended":["2"]}, "progress_marks": ["2"]}`,
			`{"custom":["2"],"note":"\"progress_marks\":[\"2\"]","id":"@","kind":"daily","scope":["project:#"],"sources":[],"status":"active","more":{"progress_marks":["2"],"appended":["2"]}}`},
		{"之後的自訂欄位有相同的值", `{"id":"@","kind":"daily","scope":["project:#"],"sources":[],"status":"active","progress_marks":["1","2"],"custom":["x","2"]}`,
			`{"id":"@","kind":"daily","scope":["project:#"],"sources":[],"status":"active","progress_marks":["1"],"custom":["x","2"]}`},
		{"跳脫的字元", `{"id":"@","kind":"daily","scope":["project:#"],"sources":[],"status":"active","progr\u0065ss_marks":["1","2"],"note":"}] \\\" 說明"}`,
			`{"id":"@","kind":"daily","scope":["project:#"],"sources":[],"status":"active","progr\u0065ss_marks":["1"],"note":"}] \\\" 說明"}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newImport(t)
			progress(t, f, "進行中")
			progress(t, f, "已完成")
			daily := filepath.Join(f.library, "daily", "2026-01-05.md")
			id := ""
			for _, e := range stored(t, f.library, "active") {
				if e.Kind == "daily" {
					id = e.ID
				}
			}
			listed := strings.Split(strings.Trim(regexp.MustCompile(`"progress_marks":(\[[^\]]*\])`).FindStringSubmatch(readFile(t, daily))[1], `[]"`), `","`)
			file := func(comment string) string {
				return "## 甲 \"progress_marks\":[]\n<!-- munin " + strings.NewReplacer("@", id, "#", f.idA, `"1`, `"`+listed[0], `"2`, `"`+listed[1]).Replace(comment) + " -->\n記錄 \"" + listed[1] + "\"\n- 已完成\n"
			}
			write(t, daily, file(c.before))
			want := strings.Replace(file(c.after), "- 已完成\n", "", 1)
			target := overviewOf(t, f, f.idA)
			all := snapshot(t, f.library)
			lifecycle(t, exitOK, "memory-forget", target)
			wantText(t, want, readFile(t, daily))
			wantLacks(t, munin(t, exitOK, "memory-search", "--deep", "--project", f.idA, "已完成"), "- 已完成")
			munin(t, exitOK, "memory-restore", "--id", target[1])
			wantSame(t, all, snapshot(t, f.library))
			out := lifecycle(t, exitNeedsConfirm, "memory-purge", target[:2])
			lifecycle(t, exitOK, "memory-purge", target[:2], "--confirm", field(t, out, "範圍代碼："))
			wantText(t, want, readFile(t, daily))
		})
	}
}

// 正常命令改寫正文時同步歸屬：保留的進度仍會停用，消失後再寫的相同文字是使用者的。
func TestOwnershipFollowsCorrectionsAndAcceptedProposals(t *testing.T) {
	const line = "- 已完成"
	correct := func(t *testing.T, f importFixture, body string) {
		t.Helper()
		e := only(t, dailies(t, f))
		remember(t, exitOK, "--id", e.ID, "--seen", e.Version(), "--basis", "requested", "--confirm", "--body", body)
	}
	accept := func(t *testing.T, f importFixture, body string) {
		t.Helper()
		remember(t, exitNeedsConfirm, "--id", only(t, dailies(t, f)).ID, "--seen", "舊版本", "--basis", "requested", "--confirm", "--body", body)
		p := only(t, stored(t, f.library, "pending"))
		munin(t, exitOK, "memory-pending", "--id", p.ID, "--seen", p.Version(), "--current", only(t, dailies(t, f)).Version(), "--accept")
	}
	for name, change := range map[string]func(t *testing.T, f importFixture, body string){"更正": correct, "採用候選": accept} {
		for _, c := range []struct {
			name   string
			bodies []string
			want   string // 遺忘概覽之後的正文
		}{
			{"保留進度並補充", []string{line + "\n- 補充"}, "- 補充"},
			{"在前面補充", []string{"- 補充\n  - 細項\n" + line}, "- 補充\n  - 細項"},
			{"進度消失", []string{"- 記錄"}, "- 記錄"},
			{"消失後自己寫相同的文字", []string{"- 記錄", line + "\n  - 細項\n- 記錄"}, line + "\n  - 細項\n- 記錄"},
			{"變成兩行後又刪除一行", []string{line + "\n### 介面\n" + line, "### 介面\n" + line}, "### 介面\n" + line},
		} {
			t.Run(name+"/"+c.name, func(t *testing.T) {
				f := newImport(t)
				progress(t, f, "已完成")
				for _, body := range c.bodies {
					change(t, f, body)
				}
				target := overviewOf(t, f, f.idA)
				if owned := strings.Contains(readFile(t, filepath.Join(f.library, "daily", "2026-01-05.md")), `"progress_marks"`); owned != (only(t, dailies(t, f)).Body != c.want) {
					t.Errorf("進度消失後不應留下標記，仍在時不應丟棄：%s", readFile(t, filepath.Join(f.library, "daily", "2026-01-05.md")))
				}
				all := snapshot(t, f.library)
				lifecycle(t, exitOK, "memory-forget", target)
				wantText(t, c.want, only(t, dailies(t, f)).Body)
				munin(t, exitOK, "memory-restore", "--id", target[1])
				wantSame(t, all, snapshot(t, f.library))
				out := lifecycle(t, exitNeedsConfirm, "memory-purge", target[:2])
				lifecycle(t, exitOK, "memory-purge", target[:2], "--confirm", field(t, out, "範圍代碼："))
				wantText(t, c.want, only(t, dailies(t, f)).Body)
				correct(t, f, only(t, dailies(t, f)).Body+"\n- 之後的記錄") // 首行的縮排不因改寫而消失
				wantText(t, strings.TrimSpace(c.want)+"\n- 之後的記錄", only(t, dailies(t, f)).Body)
			})
		}
	}
}

// 候選提出後摘要又改過，採用時以候選的歸屬為準：候選保留的進度仍會停用，候選自己寫的不會。
func TestAcceptingAnOlderProposalKeepsItsOwnership(t *testing.T) {
	for _, owned := range []bool{true, false} {
		f := newImport(t)
		progress(t, f, map[bool]string{true: "已完成", false: "進行中"}[owned])
		remember(t, exitNeedsConfirm, "--id", only(t, dailies(t, f)).ID, "--seen", "舊版本", "--basis", "requested", "--confirm", "--body", "- 補充\n- 已完成")
		if owned {
			e := only(t, dailies(t, f))
			remember(t, exitOK, "--id", e.ID, "--seen", e.Version(), "--basis", "requested", "--confirm", "--body", "- 記錄")
		} else {
			progress(t, f, "已完成")
		}
		p := only(t, stored(t, f.library, "pending"))
		munin(t, exitOK, "memory-pending", "--id", p.ID, "--seen", p.Version(), "--current", only(t, dailies(t, f)).Version(), "--accept")
		wantText(t, "- 補充\n- 已完成", only(t, dailies(t, f)).Body)
		lifecycle(t, exitOK, "memory-forget", overviewOf(t, f, f.idA))
		wantText(t, map[bool]string{true: "- 補充", false: "- 補充\n- 已完成"}[owned], only(t, dailies(t, f)).Body)
	}
}

// 使用者手動改寫進度後，那一筆已是使用者的內容，之後的進度另成一筆。
func TestProgressIsNotAddedToARewrittenSummary(t *testing.T) {
	f := newImport(t)
	progress(t, f, "進行中")
	daily := filepath.Join(f.library, "daily", "2026-01-05.md")
	mine := strings.Replace(readFile(t, daily), "- 進行中", "- 使用者改寫", 1)
	write(t, daily, mine)
	progress(t, f, "已完成")
	if text := readFile(t, daily); !strings.HasPrefix(text, strings.TrimRight(mine, "\n")+"\n\n## ") {
		t.Errorf("使用者改寫的一筆應維持原文：\n%s", text)
	}
	wantText(t, "- 已完成", dailies(t, f)[1].Body)
}

// 移出第一行後，留下的第一行可能有縮排，之後封存與恢復都不改變正文。
func TestIndentedFirstLineSurvivesRewriting(t *testing.T) {
	f := newImport(t)
	progress(t, f, "已完成")
	daily := filepath.Join(f.library, "daily", "2026-01-05.md")
	write(t, daily, readFile(t, daily)+"  - 細項\n")
	lifecycle(t, exitOK, "memory-forget", overviewOf(t, f, f.idA))
	left := readFile(t, daily)
	wantContains(t, left, "-->\n  - 細項\n")
	for _, e := range stored(t, f.library, "active") {
		if e.Kind == "daily" {
			out := lifecycle(t, exitOK, "memory-archive", []string{"--id", e.ID, "--seen", e.Version()})
			lifecycle(t, exitOK, "memory-archive", []string{"--id", e.ID, "--seen", versionOf(t, out)}, "--undo")
		}
	}
	wantText(t, left, readFile(t, daily))
}

// 遺忘以前就並存的同主題內容或概覽，不會讓立即復原被拒絕。之後才出現的仍須由使用者決定。
func TestRestoringBesideAnExistingTwin(t *testing.T) {
	library := newMemory(t)
	path := filepath.Join(library, "PREFERENCES.md")
	twin := func(id int) string {
		return item(id, "語言", "preference", `"global"`, "active", "", fmt.Sprintf("說法%d。", id))
	}
	write(t, path, twin(1)+twin(2))
	first := stored(t, library, "active")[0]
	target := []string{"--id", first.ID, "--seen", first.Version()}
	lifecycle(t, exitOK, "memory-forget", target)
	munin(t, exitOK, "memory-restore", "--id", first.ID)
	wantText(t, twin(1)+twin(2), readFile(t, path))

	lifecycle(t, exitOK, "memory-forget", target)
	write(t, path, twin(3))
	wantContains(t, munin(t, exitUsage, "memory-restore", "--id", first.ID), "同主題已有使用中的內容", "m-0000000000000003")
	wantText(t, twin(3), readFile(t, path))

	f := newImport(t)
	overview := overviewOf(t, f, f.idA)
	other := filepath.Join(f.library, "project-overviews", "copy.md")
	write(t, other, strings.Replace(readFile(t, filepath.Join(f.library, "project-overviews", f.idA+".md")), overview[1], "m-00000000000000cc", 1))
	all := snapshot(t, f.library)
	lifecycle(t, exitOK, "memory-forget", overview)
	munin(t, exitOK, "memory-restore", "--id", overview[1])
	wantSame(t, all, snapshot(t, f.library))
}

// 同一天有幾筆同名的摘要是正常情況，遺忘期間其中一筆改成沒有進度的內容，也不會讓另一筆不能復原。
func TestRestoringBesideAnotherDailySummary(t *testing.T) {
	for _, both := range []bool{false, true} {
		f := newImport(t)
		progress(t, f, "進行中")
		first := only(t, dailies(t, f)).ID
		rewrite := func(id, body string) {
			for _, e := range dailies(t, f) {
				if e.ID == id { // 同名而都成為使用者的內容時，memory-write 會要求另取標題
					daily := filepath.Join(f.library, "daily", "2026-01-05.md")
					write(t, daily, strings.Replace(readFile(t, daily), e.Body, body, 1))
				}
			}
		}
		rewrite(first, "- 使用者的記錄")
		progress(t, f, "已完成")
		second := dailies(t, f)[1].ID
		forget := func(id string) {
			for _, e := range dailies(t, f) {
				if e.ID == id {
					lifecycle(t, exitOK, "memory-forget", []string{"--id", id, "--seen", e.Version()})
				}
			}
		}
		if both { // 兩筆都遺忘再依序復原
			rewrite(second, "- 另一筆記錄")
			forget(first)
			forget(second)
			munin(t, exitOK, "memory-restore", "--id", first)
			munin(t, exitOK, "memory-restore", "--id", second)
		} else { // 期間改寫另一筆
			forget(first)
			rewrite(second, "- 另一筆記錄")
			munin(t, exitOK, "memory-restore", "--id", first)
		}
		got := map[string]string{}
		for _, e := range dailies(t, f) {
			got[e.ID] = e.Body
		}
		if want := map[string]string{first: "- 使用者的記錄", second: "- 另一筆記錄"}; !maps.Equal(want, got) {
			t.Errorf("兩筆應各自保留：\n預期 %v\n實際 %v", want, got)
		}
	}
}

// 已知限制：手動刪除進度後又寫回完全相同的一行，檔案與沒有動過時相同，會視為 Munin 寫入的。
// 期間有命令改寫過這一筆就不會誤認。遺忘後仍可原樣復原，徹底刪除會先列出。
func TestALineWrittenBackByHandCannotBeToldApart(t *testing.T) {
	for _, rewritten := range []bool{false, true} {
		f := newImport(t)
		progress(t, f, "已完成")
		daily := filepath.Join(f.library, "daily", "2026-01-05.md")
		write(t, daily, strings.Replace(readFile(t, daily), "- 已完成", "- 手寫", 1))
		if rewritten {
			e := only(t, dailies(t, f))
			remember(t, exitOK, "--id", e.ID, "--seen", e.Version(), "--basis", "requested", "--confirm", "--body", "- 手寫二")
		}
		write(t, daily, readFile(t, daily)+"- 已完成\n")
		all := snapshot(t, f.library)
		target := overviewOf(t, f, f.idA)
		lifecycle(t, exitOK, "memory-forget", target)
		if kept := strings.Contains(only(t, dailies(t, f)).Body, "- 已完成"); kept != rewritten {
			t.Errorf("期間以命令改寫 %v，遺忘概覽後保留 %v", rewritten, kept)
		}
		munin(t, exitOK, "memory-restore", "--id", target[1])
		wantSame(t, all, snapshot(t, f.library))
		out := lifecycle(t, exitNeedsConfirm, "memory-purge", target[:2])
		if listed := strings.Contains(out, "由 project-update 追加的一行"); listed == rewritten {
			t.Errorf("期間以命令改寫 %v，徹底刪除的預覽：\n%s", rewritten, out)
		}
	}
}

// 標記所指的一行已不在正文時，摘要不含另一筆遺忘的內容，不需等它復原。
func TestStaleMarksDoNotHoldASummaryBack(t *testing.T) {
	f := newImport(t)
	progress(t, f, "已完成")
	lifecycle(t, exitOK, "memory-forget", overviewOf(t, f, f.idA))
	munin(t, exitOK, "project-update", "--dir", f.a, "--progress", "已完成")
	progress(t, f, "進行中")
	daily := filepath.Join(f.library, "daily", "2026-01-05.md")
	write(t, daily, strings.Replace(readFile(t, daily), "- 已完成\n", "", 1))
	all := snapshot(t, f.library)
	target := overviewOf(t, f, f.idA)
	lifecycle(t, exitOK, "memory-forget", target)
	wantLacks(t, munin(t, exitOK, "memory-restore", "--id", target[1]), "才放回")
	wantSame(t, all, snapshot(t, f.library))
}

// 概覽與每日摘要在不同檔案。其中一個檔案或復原紀錄寫入失敗時，先寫好的也要還原。
func TestFailedWritesAcrossFilesChangeNothing(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root 不受目錄權限限制")
	}
	f := newImport(t)
	progress(t, f, "已完成")
	lifecycle(t, exitOK, "memory-forget", saved(t, "無關的偏好", "無關的正文。")) // 復原紀錄不是空的，每次都須改寫
	target := overviewOf(t, f, f.idA)
	fails := func(args ...string) {
		t.Helper()
		for _, dir := range []string{filepath.Join(f.library, "daily"), filepath.Join(f.library, "project-overviews"), f.path(".munin")} {
			if err := os.MkdirAll(dir, 0o700); err != nil { // 移出最後一筆時可能已移除
				t.Fatal(err)
			}
			before := snapshot(t, f.home)
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) // 測試失敗時也能清除暫存目錄
			if err := os.Chmod(dir, 0o500); err != nil {
				t.Fatal(err)
			}
			out := munin(t, exitFailed, args...)
			if err := os.Chmod(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			wantLacks(t, out, "已停止使用", "已復原", "已清除")
			wantSame(t, before, snapshot(t, f.home))
		}
	}
	all := snapshot(t, f.library)
	fails(append([]string{"memory-forget"}, target...)...)
	fails("memory-purge", "--id", target[1], "--confirm", field(t, lifecycle(t, exitNeedsConfirm, "memory-purge", target[:2]), "範圍代碼："))
	lifecycle(t, exitOK, "memory-forget", target)
	fails("memory-restore", "--id", target[1])
	munin(t, exitOK, "memory-restore", "--id", target[1])
	wantSame(t, all, snapshot(t, f.library))
}

// 使用者複製整筆摘要時分不出哪一份才是，遺忘與徹底刪除都先請使用者整理。
func TestCopiedSummariesNeedTheUserFirst(t *testing.T) {
	for _, elsewhere := range []bool{false, true} {
		f := newImport(t)
		progress(t, f, "已完成")
		daily := filepath.Join(f.library, "daily", "2026-01-05.md")
		text := readFile(t, daily)
		if elsewhere {
			write(t, filepath.Join(f.library, "daily", "2026-01-04.md"), text)
		} else {
			write(t, daily, text+"\n"+text)
		}
		target := overviewOf(t, f, f.idA)
		before := snapshot(t, f.home)
		wantContains(t, lifecycle(t, exitUsage, "memory-forget", target), "多筆條目使用識別")
		wantContains(t, lifecycle(t, exitUsage, "memory-purge", target[:2]), "多筆條目使用識別")
		wantSame(t, before, snapshot(t, f.home))
	}
}

// recovery 是復原內容的格式，由測試自行讀寫，用來製造損壞。
type recovery struct {
	ID       string          `json:"id"`
	At       json.RawMessage `json:"at"`
	Items    []recoveryItem  `json:"items"`
	Excluded []string        `json:"excluded,omitempty"`
	Beside   []string        `json:"beside,omitempty"`
	MAC      string          `json:"mac"`
}

type recoveryItem struct {
	Path string        `json:"path"`
	Text string        `json:"text"`
	Rest string        `json:"rest"`
	At   int           `json:"at"`
	From string        `json:"from,omitempty"`
	Cuts []recoveryCut `json:"cuts,omitempty"`
}

type recoveryCut struct {
	At   int    `json:"at"`
	Text string `json:"text"`
}

// signed 以 key 重新計算鑑別碼，key 為測試中當場產生的金鑰。
func (r recovery) signed(t *testing.T, key []byte) string {
	t.Helper()
	r.MAC = ""
	r.MAC = macOf(key, quoted(r))
	return quoted(r)
}

func macOf(key []byte, text string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(text))
	return hex.EncodeToString(mac.Sum(nil))
}

// recoveryKey 是這個暫存家目錄第一次遺忘時產生的金鑰。
func recoveryKey(t *testing.T, library string) []byte {
	t.Helper()
	key, err := hex.DecodeString(strings.TrimSpace(readFile(t, keyFile(library))))
	if err != nil || len(key) != sha256.Size {
		t.Fatal("金鑰的格式不符", err)
	}
	return key
}

func keyFile(library string) string {
	return filepath.Join(filepath.Dir(forgottenFile(library)), "forgotten.key")
}

// otherKey 不是任何一台設備的金鑰，用來代表沒有金鑰卻重算過的鑑別碼。
var otherKey = []byte("合成的另一把金鑰，只供測試使用")

func shortSum(text string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(text)))[:16] }

// 復原內容損壞時拒絕整次復原：不當機、不寫入任何檔案、不消耗紀錄。修好後仍可完整復原，無關的一筆不受影響。
func TestDamagedRecoveryRecordsChangeNothing(t *testing.T) {
	// 一次遺忘同時有整筆概覽、另一天整筆的進度、由混合的摘要移出的一行，以及候選中的一行。
	f, imported := chatDecision(t)
	at := func(day string) { onDay(t, day) }
	at("2026-01-04")
	progress(t, f, "已完成")
	yesterday := filepath.Join(f.library, "daily", "2026-01-04.md")
	write(t, yesterday, "前一天的手寫內容\n\n"+readFile(t, yesterday))
	at("2026-01-05")
	progress(t, f, "進行中")
	progress(t, f, "已完成")
	daily := filepath.Join(f.library, "daily", "2026-01-05.md")
	write(t, daily, "手寫前言，不屬於任何條目\n\n"+readFile(t, daily)+"### 介面\n- 使用者的記錄\n\n"+item(0xd2, "其他摘要", "daily", `"project:`+f.idB+`"`, "active", "", "KEEP"))
	for _, e := range stored(t, f.library, "active") {
		if e.Kind == "daily" && strings.Contains(e.Body, "使用者的記錄") {
			remember(t, exitNeedsConfirm, "--id", e.ID, "--seen", "舊版本", "--basis", "requested", "--confirm", "--body", "- 補充\n- 已完成\n- 使用者的更正")
		}
	}
	other := saved(t, "無關的偏好", "無關的正文。")
	original := snapshot(t, f.library)
	target := overviewOf(t, f, f.idA)
	lifecycle(t, exitOK, "memory-forget", other)
	lifecycle(t, exitOK, "memory-forget", imported[:4])
	lifecycle(t, exitOK, "memory-forget", target)
	good := readFile(t, forgottenFile(f.library))
	var batches []json.RawMessage
	var batch recovery
	if err := json.Unmarshal([]byte(good), &batches); err != nil || json.Unmarshal(batches[2], &batch) != nil || len(batches) != 3 {
		t.Fatal("無法讀取復原內容", err)
	}
	key := recoveryKey(t, f.library)
	if again := batch.signed(t, key); again != string(batches[2]) {
		t.Fatalf("測試的格式與實際不同：\n%s\n%s", again, batches[2])
	}
	line := slices.IndexFunc(batch.Items, func(i recoveryItem) bool { return i.From != "" && strings.Contains(i.Text, `"active"`) })
	whole := slices.IndexFunc(batch.Items, func(i recoveryItem) bool { return i.From == "" && strings.Contains(i.Text, `"daily"`) })
	if len(batch.Items) != 4 || line < 0 || whole < 0 || len(batch.Items[line].Cuts) != 2 {
		t.Fatalf("預期四個部分：%+v", batch.Items)
	}

	refused := func(t *testing.T, content, id string) {
		t.Helper()
		write(t, forgottenFile(f.library), content)
		before := snapshot(t, f.home)
		out := munin(t, exitFailed, "memory-restore", "--id", id)
		wantLacks(t, out, "已復原", "已完成", "KEEP")
		wantContains(t, out, "紀錄已損壞", "~/.munin", "forgotten.json", "可自行刪除", "較舊版本") // 在哪裡與下一步
		wantSame(t, before, snapshot(t, f.home))
		if out := munin(t, exitOK, "memory-restore"); strings.Contains(out, "已損壞") { // 有些矛盾要對照檔案才能發現，列出時還看不出來
			wantContains(t, out, "較舊版本")
		}
		wantSame(t, before, snapshot(t, f.home))
	}
	with := func(third string) string {
		return "[" + string(batches[0]) + "," + string(batches[1]) + "," + third + "]\n"
	}
	clone := func() (r recovery) {
		_ = json.Unmarshal(batches[2], &r)
		return r
	}

	edits := map[string]func(r *recovery){
		"識別不同": func(r *recovery) {
			r.Items[0].Text = strings.Replace(r.Items[0].Text, target[1], "m-00000000000000ee", 1)
		},
		"時間不同":     func(r *recovery) { r.At = json.RawMessage(`"2026-01-05T00:00:01Z"`) },
		"缺少一項":     func(r *recovery) { r.Items = r.Items[:3] },
		"沒有任何一項":   func(r *recovery) { r.Items = nil },
		"重複一項":     func(r *recovery) { r.Items = append(r.Items, r.Items[line]) },
		"檔案位置不同":   func(r *recovery) { r.Items[line].Path = "daily/2026-01-06.md" },
		"剩餘的驗證值不同": func(r *recovery) { r.Items[line].Rest = "0000000000000000" },
		"缺少剩餘的驗證值": func(r *recovery) { r.Items[whole].Rest = "" },
		"內容被改寫": func(r *recovery) {
			r.Items[line].Text = strings.Replace(r.Items[line].Text, "- 已完成", "- 已取消", 1)
		},
		"原條目不同":    func(r *recovery) { r.Items[line].From = "m-00000000000000d2" },
		"切除位置在另一行": func(r *recovery) { r.Items[line].Cuts[0].At += len("### 介面\n") },
	}
	// 即使持有金鑰、重新計算過鑑別碼，只要重建結果與紀錄矛盾也要發現。
	stale := func(r *recovery) *recoveryItem { // 改成只移出失效的標記，沒有正文
		i := &r.Items[line]
		i.Cuts, i.Text = i.Cuts[1:], regexp.MustCompile(`,"progress_marks":\["\w+"\]`).ReplaceAllString(strings.Replace(i.Text, "- 已完成\n", "", 1), "")
		return i
	}
	renamed := func(i *recoveryItem, id string) { // 標記隨識別換算
		i.Text = itemID.ReplaceAllString(markSum.ReplaceAllString(i.Text, `"`+shortSum(id+"\n- 已完成")+`"`), `"id":"`+id+`"`)
	}
	structural := map[string]func(r *recovery){
		"失效的標記格式不符": func(r *recovery) {
			i := stale(r)
			i.Cuts[0].Text = regexp.MustCompile(`"\w{16}"`).ReplaceAllString(i.Cuts[0].Text, `"不是摘要"`)
		},
		"失效的標記有兩份": func(r *recovery) { i := stale(r); i.Cuts = append(i.Cuts, i.Cuts[0]) },
		"標記與片段各多一份": func(r *recovery) {
			i := &r.Items[line]
			i.Text = regexp.MustCompile(`\[("\w{16}")\]`).ReplaceAllString(i.Text, "[$1,$1]")
			i.Cuts = append(i.Cuts, i.Cuts[1])
		},
		"片段是其他欄位": func(r *recovery) {
			c := &r.Items[line].Cuts[1]
			c.Text = `,"custom":[` + strings.Trim(c.Text, ",") + `]`
		},
		"片段多一個標記": func(r *recovery) {
			c := &r.Items[line].Cuts[1]
			c.At, c.Text = 40, `,"progress_marks":[`+strings.Trim(c.Text, ",")+`,"0000000000000001"]`
		},
		"改為切除前面的換行": func(r *recovery) { // 放回的結果相同，但再移出一次會得到不同的紀錄
			c := &r.Items[line].Cuts[0]
			c.At, c.Text = c.At-1, "\n"+strings.TrimSuffix(c.Text, "\n")
		},
		"路徑寫法不整齊":   func(r *recovery) { r.Items[whole].Path = "daily/../" + r.Items[whole].Path },
		"切除位置為零":    func(r *recovery) { r.Items[line].Cuts[0].At = 0 },
		"切除位置為負":    func(r *recovery) { r.Items[line].Cuts[0].At = -1 },
		"切除位置越界":    func(r *recovery) { r.Items[line].Cuts[0].At = 9999 },
		"切除位置在字元中間": func(r *recovery) { r.Items[line].Cuts[0].At = 4 },
		"切除位置差一":    func(r *recovery) { r.Items[line].Cuts[0].At-- },
		"標記位置為零":    func(r *recovery) { r.Items[line].Cuts[1].At = 0 },
		"標記位置在正文":   func(r *recovery) { r.Items[line].Cuts[1].At = r.Items[line].Cuts[0].At },
		"片段少一個":     func(r *recovery) { r.Items[line].Cuts = r.Items[line].Cuts[:1] },
		"只有標記的片段":   func(r *recovery) { r.Items[line].Cuts = r.Items[line].Cuts[1:] },
		"片段重複":      func(r *recovery) { c := r.Items[line].Cuts; r.Items[line].Cuts = append(c, c[0]) },
		"標記片段重複":    func(r *recovery) { c := r.Items[line].Cuts; r.Items[line].Cuts = append(c, c[1]) },
		"標記片段多逗號":   func(r *recovery) { r.Items[line].Cuts[1].Text += ",," },
		"標記片段沒有逗號":  func(r *recovery) { c := &r.Items[line].Cuts[1]; c.Text = strings.Trim(c.Text, ",") },
		"標記與那一行相接":  func(r *recovery) { c := r.Items[line].Cuts; c[1].At = c[0].At - len(c[1].Text) },
		"片段順序相反":    func(r *recovery) { slices.Reverse(r.Items[line].Cuts) },
		"片段重疊":      func(r *recovery) { r.Items[line].Cuts[1].At = r.Items[line].Cuts[0].At + 1 },
		"片段文字不同":    func(r *recovery) { r.Items[line].Cuts[0].Text = "- 已取消\n" },
		"片段是標題":     func(r *recovery) { r.Items[line].Cuts[0].Text = "## 新的一筆\n" },
		"標記不同":      func(r *recovery) { r.Items[line].Cuts[1].Text = `,"0000000000000000"` },
		"標記破壞註解":    func(r *recovery) { r.Items[line].Cuts[1].Text = `]` },
		"片段多一個換行":   func(r *recovery) { r.Items[line].Cuts[0].Text += "\n" },
		"片段多一個欄位":   func(r *recovery) { r.Items[line].Cuts[1].Text += `,"level":"red"` },
		"內容不是條目":    func(r *recovery) { r.Items[whole].Text = "手寫內容" },
		"內容有兩筆條目":   func(r *recovery) { r.Items[whole].Text += r.Items[0].Text },
		"缺少原條目":     func(r *recovery) { r.Items[line].From = "" },
		"缺少切除片段":    func(r *recovery) { r.Items[line].Cuts = nil },
		"整筆位置為零":    func(r *recovery) { r.Items[whole].At = 0 },
		"整筆位置差一":    func(r *recovery) { r.Items[whole].At-- },
		"整筆位置為負":    func(r *recovery) { r.Items[whole].At = -1 },
		"片段的整筆位置":   func(r *recovery) { r.Items[line].At = 1 },
		"沒有剩餘的驗證值":  func(r *recovery) { r.Items[line].Rest = "" },
		"整筆沒有驗證值":   func(r *recovery) { r.Items[whole].Rest = "" },
		"同一項有兩份":    func(r *recovery) { r.Items = append(r.Items, r.Items[line]) },
		"位置在記憶庫以外":  func(r *recovery) { r.Items[whole].Path = "../" + r.Items[whole].Path },
		"不是記憶檔案":    func(r *recovery) { r.Items[whole].Path += "x" },
		"排除其他來源":    func(r *recovery) { r.Excluded = append(r.Excluded, imported[4]) },
		"片段多出等級": func(r *recovery) {
			r.Items[line].Text = strings.Replace(r.Items[line].Text, `"status"`, `"level":"red","status"`, 1)
		},
		"整筆位置越界":  func(r *recovery) { r.Items[whole].At = 9999 },
		"標記片段含換行": func(r *recovery) { c := &r.Items[line].Cuts[1]; c.Text = "\n" + c.Text }, // 註解只有一行
		"片段的註解有重複欄位": func(r *recovery) {
			r.Items[line].Text = strings.Replace(r.Items[line].Text, `"kind":"daily"`, `"kind":"daily","kind":"daily"`, 1)
		},
		// 加上片段的長度會溢位，或遠超過任何檔案。原處已變時用不到，仍須發現。
		"標記位置為整數上限":   func(r *recovery) { r.Items[line].Cuts[1].At = math.MaxInt },
		"標記位置相加剛好溢位":  func(r *recovery) { r.Items[line].Cuts[1].At = math.MaxInt - len(r.Items[line].Cuts[1].Text) },
		"標記位置為整數下限":   func(r *recovery) { r.Items[line].Cuts[1].At = math.MinInt },
		"切除位置為整數上限":   func(r *recovery) { r.Items[line].Cuts[0].At = math.MaxInt },
		"切除位置為整數下限":   func(r *recovery) { r.Items[line].Cuts[0].At = math.MinInt },
		"兩個位置都是整數上限":  func(r *recovery) { c := r.Items[line].Cuts; c[0].At, c[1].At = math.MaxInt, math.MaxInt },
		"整筆位置為整數上限":   func(r *recovery) { r.Items[whole].At = math.MaxInt },
		"整筆位置為整數下限":   func(r *recovery) { r.Items[whole].At = math.MinInt },
		"整筆位置超過合理範圍":  func(r *recovery) { r.Items[whole].At = 1<<30 + 1 },
		"失效的標記為整數上限":  func(r *recovery) { stale(r).Cuts[0].At = math.MaxInt },
		"失效的標記超過合理範圍": func(r *recovery) { stale(r).Cuts[0].At = 1<<30 + 1 },
		// 每一段分開看都合理，但沒有任何一份原文能切出這樣的紀錄。
		"標記與那一行之間放不下換行": func(r *recovery) { c := r.Items[line].Cuts; c[1].At = c[0].At - len(c[1].Text+"]} -->") },
		"標記片段有換頁字元":     func(r *recovery) { c := &r.Items[line].Cuts[1]; c.Text = "\f" + c.Text }, // 不是 JSON 的空白
		"標記以前放不下另一個標記":  func(r *recovery) { r.Items[line].Cuts[1].At = 30 },
		"整筆以前沒有內容":      func(r *recovery) { r.Items[whole].Rest = shortSum("") },
		"整筆的摘要另有欄位": func(r *recovery) { // 這種摘要只會移出一行
			r.Items[whole].Text = strings.Replace(r.Items[whole].Text, `"status"`, `"custom":1,"status"`, 1)
		},
		"整筆含憑證":              func(r *recovery) { r.Items[0].Text += "- token=synthetic-value\n" }, // 遺忘時就會拒絕
		"檔名含 NUL":            func(r *recovery) { r.Items[whole].Path = "daily/\x00" + filepath.Base(r.Items[whole].Path) },
		"移出一行卻沒有剩下的內容":       func(r *recovery) { r.Items[line].Rest = shortSum("") }, // 原條目的識別與註解一定留下
		"移出的一行識別不是 Munin 產生": func(r *recovery) { renamed(&r.Items[line], "x") },
		"移出的一行與原條目同一識別":      func(r *recovery) { renamed(&r.Items[line], r.Items[line].From) },
		"時間不是 UTC":           func(r *recovery) { r.At = json.RawMessage(`"2026-01-05T08:00:00+08:00"`) },
		"來源與原條目不同": func(r *recovery) {
			r.Items[line].Text = regexp.MustCompile(`"sources":\[[^\]]*\]`).ReplaceAllString(r.Items[line].Text, `"sources":[]`)
		},
		"內容與片段不同": func(r *recovery) {
			r.Items[line].Text = strings.Replace(r.Items[line].Text, "- 已完成", "- 已取消", 1)
		},
	}
	for name, edit := range structural {
		edits[name] = edit
		t.Run("自洽/"+name, func(t *testing.T) {
			r := clone()
			edit(&r)
			refused(t, with(r.signed(t, key)), target[1])
			if slices.Contains([]string{"切除位置越界", "切除位置差一", "整筆位置為零", "整筆位置差一", "整筆位置越界", "改為切除前面的換行", "來源與原條目不同"}, name) {
				return
			}
			// 原處又有改動時用不到上面這些，也沒有原文可以對照。其他矛盾仍須發現。
			after, front := readFile(t, daily), readFile(t, yesterday)
			write(t, daily, strings.Replace(after, "- 使用者的記錄", "- 使用者的新記錄", 1))
			write(t, yesterday, "期間的手寫內容\n"+front)
			refused(t, with(r.signed(t, key)), target[1])
			write(t, daily, after)
			write(t, yesterday, front)
		})
	}
	for name, edit := range edits {
		t.Run("鑑別碼不符/"+name, func(t *testing.T) {
			r := clone()
			edit(&r)
			refused(t, with(r.signed(t, otherKey)), target[1])
			data, _ := json.Marshal(r)
			refused(t, with(string(data)), target[1])
			damaged := snapshot(t, f.home)
			wantContains(t, munin(t, exitFailed, "memory-purge", "--id", target[1]), "較舊版本") // 範圍無法確認，也不清除
			wantSame(t, damaged, snapshot(t, f.home))
			// 無關的一筆仍可復原，損壞的紀錄原樣留著。有來源與索引的那一筆不能確認是否有關，不復原。
			munin(t, exitFailed, "memory-restore", "--id", imported[1])
			munin(t, exitOK, "memory-restore", "--id", other[1])
			wantContains(t, readFile(t, forgottenFile(f.library)), string(data))
			wantContains(t, munin(t, exitOK, "memory-restore"), "另有 1 筆的復原紀錄已損壞")
			out := munin(t, exitNeedsConfirm, "memory-purge", "--id", other[1]) // 不能確認的部分要說明
			wantContains(t, out, "紀錄已損壞，無法確認")
			munin(t, exitOK, "memory-purge", "--id", other[1], "--confirm", field(t, out, "範圍代碼："))
			wantContains(t, readFile(t, forgottenFile(f.library)), string(data))
			write(t, filepath.Join(f.library, "PREFERENCES.md"), original["PREFERENCES.md"]) // 還原成這一項開始以前
			write(t, forgottenFile(f.library), good)
			lifecycle(t, exitOK, "memory-restore", other[:2])
			lifecycle(t, exitOK, "memory-forget", other)
		})
	}
	for name, content := range map[string]string{
		"整個檔案截斷": good[:len(good)/2], "不是 JSON": "損壞", "空檔案": "", "不是清單": string(batches[2]), "整個檔案為 null": "null",
		"一次為 null": with("null"), "一次為數字": with("1"), "一次為空物件": with("{}"),
		"項目為 null":  with(regexp.MustCompile(`"items":\[.*\],"mac"`).ReplaceAllLiteralString(string(batches[2]), `"items":null,"mac"`)),
		"位置型別錯誤":    with(regexp.MustCompile(`"cuts":\[\{"at":\d+`).ReplaceAllLiteralString(string(batches[2]), `"cuts":[{"at":"1"`)),
		"缺少位置":      with(regexp.MustCompile(`"cuts":\[\{"at":\d+,`).ReplaceAllLiteralString(string(batches[2]), `"cuts":[{`)),
		"項目缺少位置":    with(strings.Replace(string(batches[2]), `"at":0,"from"`, `"from"`, 1)),
		"項目的位置為空值":  with(strings.Replace(string(batches[2]), `"at":0,"from"`, `"at":null,"from"`, 1)),
		"項目的位置重複":   with(strings.Replace(string(batches[2]), `"at":0,"from"`, `"at":0,"at":0,"from"`, 1)),
		"遺忘時間為空值":   with(regexp.MustCompile(`"at":"[^"]*"`).ReplaceAllLiteralString(string(batches[2]), `"at":null`)),
		"不認得的欄位":    with(strings.Replace(string(batches[2]), `"items"`, `"other":1,"items"`, 1)),
		"同一次遺忘有兩份":  with(string(batches[2]) + "," + string(batches[2])),
		"兩份只差排版":    with(string(batches[2]) + ", " + strings.Replace(string(batches[2]), `"items":`, `"items": `, 1)),
		"對象的識別不同":   with(func() string { r := clone(); r.ID = "m-00000000000000ee"; return r.signed(t, key) }()),
		"缺少鑑別碼":     with(regexp.MustCompile(`,"mac":"[0-9a-f]+"`).ReplaceAllLiteralString(string(batches[2]), "")),
		"沒有鑑別碼的舊格式": with(regexp.MustCompile(`,"mac":"[0-9a-f]+"`).ReplaceAllLiteralString(string(batches[2]), `,"sum":"0123456789abcdef"`)),
	} {
		t.Run("格式/"+name, func(t *testing.T) {
			write(t, forgottenFile(f.library), content)
			before := snapshot(t, f.home)
			var out bytes.Buffer
			if code := run([]string{"memory-restore", "--id", target[1]}, &out, &out); code != exitFailed && code != exitUsage || strings.Contains(out.String(), "已復原") {
				t.Errorf("應拒絕復原，結束碼 %d：%s", code, out.String())
			}
			wantSame(t, before, snapshot(t, f.home))
			if content == "null" { // 不能當成沒有內容，之後的遺忘會覆寫它
				left := dailies(t, f)[0]
				lifecycle(t, exitFailed, "memory-forget", []string{"--id", left.ID, "--seen", left.Version()})
				munin(t, exitFailed, "memory-restore")
				wantSame(t, before, snapshot(t, f.home))
			} else if json.Valid([]byte(content)) && content != string(batches[2]) { // 列出時也原樣保留，並說明在哪裡
				wantContains(t, munin(t, exitOK, "memory-restore"), "復原紀錄已損壞", "forgotten.json", "可自行刪除", "較舊版本")
				wantSame(t, before, snapshot(t, f.home))
			}
		})
	}

	// 以上都沒有消耗或破壞任何內容，放回原本的紀錄後仍可全部復原。
	write(t, forgottenFile(f.library), good)
	for _, id := range []string{target[1], imported[1], other[1]} {
		munin(t, exitOK, "memory-restore", "--id", id)
	}
	wantSame(t, original, snapshot(t, f.library))
}

// 依固定格式保存的紀錄，之後的版本也要能讀取。內容是第 8 輪的版本實際寫出的紀錄，換成合成的識別，
// 來源含直接寫在註解中的 U+2028。沒有鑑別碼的原格式則視為損壞並保留。
func TestStoredRecordsStayReadable(t *testing.T) {
	const (
		overview = "## 甲\n<!-- munin {\"id\":\"m-00000000000000a1\",\"kind\":\"overview\",\"scope\":[\"project:p-00000000000000aa\"],\"sources\":[],\"status\":\"active\"} -->\n- 狀態：進行中\n- 進度：Alpha\n"
		daily    = "## 甲\n<!-- munin {\"id\":\"m-00000000000000a2\",\"scope\":[\"project:p-00000000000000aa\"],\"sources\":[\"project:p-00000000000000aa/a\u2028b\"],\"status\":\"active\",\"progress_marks\":[\"c0a06d8ab9ed251d\"]} -->\n- Alpha\nNote\n"
		left     = "## 甲\n<!-- munin {\"id\":\"m-00000000000000a2\",\"scope\":[\"project:p-00000000000000aa\"],\"sources\":[\"project:p-00000000000000aa/a\u2028b\"],\"status\":\"active\"} -->\nNote\n"
		unsigned = `[{"id":"m-00000000000000a1","at":"2026-01-05T00:00:00Z","items":[{"path":"project-overviews/p-00000000000000aa.md","text":"## 甲\n\u003c!-- munin {\"id\":\"m-00000000000000a1\",\"kind\":\"overview\",\"scope\":[\"project:p-00000000000000aa\"],\"sources\":[],\"status\":\"active\"} --\u003e\n- 狀態：進行中\n- 進度：Alpha\n","rest":"e3b0c44298fc1c14","at":0,"sum":"09b0bc18f118850d"},{"path":"daily/2026-01-05.md","text":"## 甲\n\u003c!-- munin {\"id\":\"m-00000000000000a3\",\"kind\":\"daily\",\"scope\":[\"project:p-00000000000000aa\"],\"sources\":[\"project:p-00000000000000aa/a\\u2028b\"],\"status\":\"active\",\"progress_marks\":[\"7fe578fc77ed8b02\"]} --\u003e\n- Alpha\n","rest":"800fd012226b3d1f","at":0,"from":"m-00000000000000a2","cuts":[{"at":192,"text":"- Alpha\n"},{"at":148,"text":",\"progress_marks\":[\"c0a06d8ab9ed251d\"]"}],"sum":"32c9f28325461955"}],"sum":"752da20df9c342b3"}]`
		record   = `[{"id":"m-00000000000000a1","at":"2026-01-05T00:00:00Z","items":[{"path":"project-overviews/p-00000000000000aa.md","text":"## 甲\n\u003c!-- munin {\"id\":\"m-00000000000000a1\",\"kind\":\"overview\",\"scope\":[\"project:p-00000000000000aa\"],\"sources\":[],\"status\":\"active\"} --\u003e\n- 狀態：進行中\n- 進度：Alpha\n","rest":"e3b0c44298fc1c14","at":0},{"path":"daily/2026-01-05.md","text":"## 甲\n\u003c!-- munin {\"id\":\"m-00000000000000a3\",\"kind\":\"daily\",\"scope\":[\"project:p-00000000000000aa\"],\"sources\":[\"project:p-00000000000000aa/a\\u2028b\"],\"status\":\"active\",\"progress_marks\":[\"7fe578fc77ed8b02\"]} --\u003e\n- Alpha\n","rest":"800fd012226b3d1f","at":0,"from":"m-00000000000000a2","cuts":[{"at":192,"text":"- Alpha\n"},{"at":148,"text":",\"progress_marks\":[\"c0a06d8ab9ed251d\"]"}]}],"mac":"5f898d27c379a6e0eaf1a16758d0e751e60e2089d20751bc007b67f965526ebd"}]`
	)
	for name, content := range map[string]string{"有鑑別碼": record, "沒有鑑別碼": unsigned} {
		t.Run(name, func(t *testing.T) {
			library := newMemory(t)
			path := filepath.Join(library, "daily", "2026-01-05.md")
			write(t, path, left)
			write(t, keyFile(library), "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f\n")
			write(t, forgottenFile(library), content+"\n")
			if name != "有鑑別碼" {
				wantContains(t, munin(t, exitFailed, "memory-restore", "--id", "m-00000000000000a1"), "紀錄已損壞", "較舊版本")
				wantText(t, content+"\n", readFile(t, forgottenFile(library)))
				before := snapshot(t, filepath.Dir(library))
				wantContains(t, munin(t, exitOK, "memory-restore"), "可復原：0 筆", "另有 1 筆的復原紀錄已損壞")
				wantSame(t, before, snapshot(t, filepath.Dir(library)))
				return
			}
			munin(t, exitOK, "memory-restore", "--id", "m-00000000000000a1")
			wantText(t, daily, readFile(t, path))
			wantText(t, overview, readFile(t, filepath.Join(library, "project-overviews", "p-00000000000000aa.md")))
		})
	}
}

// 合法的寫法重新編碼後可能變長：U+2028、U+2029 會跳脫，狀態轉成小寫後也可能多一個位元組。沒有多餘空間的註解仍要能遺忘並逐位元組復原。
func TestSummariesThatGrowWhenReencodedCanBeForgotten(t *testing.T) {
	for name, edit := range map[string]func(text, project string) string{
		"U+2028": func(text, p string) string {
			return strings.Replace(text, `"sources":["project:`+p, `"sources":["project:`+p+"/a\u2028b", 1)
		},
		"U+2029": func(text, p string) string {
			return strings.Replace(text, `"sources":["project:`+p, `"sources":["project:`+p+"/a\u2029b", 1)
		},
		"反斜線後接 u2028": func(text, p string) string {
			return strings.Replace(text, `"sources":["project:`+p, `"sources":["project:`+p+`/a\\u2028b`, 1)
		},
		"狀態": func(text, _ string) string { return strings.Replace(text, `"status":"active"`, `"status":"Ⱥ"`, 1) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newImport(t)
			progress(t, f, "已完成")
			daily := filepath.Join(f.library, "daily", "2026-01-05.md")
			text := edit(strings.Replace(readFile(t, daily), `"kind":"daily",`, "", 1), f.idA) + "- 手寫\n"
			write(t, daily, text)
			target := overviewOf(t, f, f.idA)
			before := snapshot(t, f.library)
			lifecycle(t, exitOK, "memory-forget", target)
			wantLacks(t, readFile(t, daily), "- 已完成")
			munin(t, exitOK, "memory-restore", "--id", target[1])
			wantSame(t, before, snapshot(t, f.library))
		})
	}
}

// 每日摘要的檔案可以連結到其他位置，紀錄寫的是實際位置。沒有寫明的種類由連結的名稱補上，仍要能遺忘並逐位元組復原。
func TestLinkedSummariesCanBeForgotten(t *testing.T) {
	for name, real := range map[string]string{"封存": "archive/daily/z.md", "其他位置": "notes/z.md", "概覽": "project-overviews/x/%s.md", "概覽，另有專案": "project-overviews/x/%s.md"} {
		t.Run(name, func(t *testing.T) {
			f := newImport(t)
			progress(t, f, "已完成")
			daily := filepath.Join(f.library, "daily", "2026-01-05.md")
			text := strings.Replace(readFile(t, daily), `"kind":"daily",`, "", 1)
			for _, field := range []string{`,"status":"active"`, `,"sources":["project:` + f.idA + `"]`} {
				if !strings.Contains(text, field) {
					t.Fatalf("摘要沒有 %s：%s", field, text)
				}
				text = strings.Replace(text, field, "", 1)
			}
			if name == "概覽，另有專案" { // 自己的專案由位置補上
				text = strings.Replace(text, `"scope":["project:`+f.idA+`"]`, `"scope":["project:q"]`, 1)
			}
			real := filepath.Join(f.library, strings.Replace(real, "%s", f.idA, 1))
			write(t, real, text+"- 手寫\n")
			if err := errors.Join(os.Remove(daily), os.Symlink(real, daily)); err != nil {
				t.Skip("無法建立連結", err)
			}
			target := overviewOf(t, f, f.idA)
			before := snapshot(t, f.library)
			lifecycle(t, exitOK, "memory-forget", target)
			munin(t, exitOK, "memory-restore", "--id", target[1])
			wantSame(t, before, snapshot(t, f.library))
		})
	}
}

// 復原紀錄的金鑰在第一次遺忘時產生。遺失後原有的紀錄視為損壞並保留，放回金鑰就能復原。內容不對時停止，不自行換一把。
func TestRecoveryRecordsNeedTheKeyOfThisDevice(t *testing.T) {
	library := newMemory(t)
	home, path := filepath.Dir(library), keyFile(library)
	first, second := saved(t, "偏好甲", "內容甲"), saved(t, "偏好乙", "內容乙")
	original := snapshot(t, library)
	munin(t, exitOK, "memory-restore")
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("只讀取時不應產生金鑰", err)
	}
	lifecycle(t, exitOK, "memory-forget", first)
	key := readFile(t, path)
	recoveryKey(t, library)
	for _, name := range []string{path, forgottenFile(library)} {
		if info, err := os.Stat(name); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			t.Errorf("%s 應只有本人可以讀寫：%v %v", name, info.Mode(), err)
		}
	}
	wantLacks(t, munin(t, exitOK, "memory-restore"), strings.TrimSpace(key))
	if other := newMemory(t); true { // 每台設備各自產生
		lifecycle(t, exitOK, "memory-forget", saved(t, "偏好甲", "內容甲"))
		if readFile(t, keyFile(other)) == key {
			t.Error("兩台設備的金鑰相同")
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	for name, content := range map[string]string{"空檔案": "", "截斷": key[:20], "不是十六進位": strings.Repeat("z", 64), "太長": strings.TrimSpace(key) + "00"} {
		write(t, path, content)
		before := snapshot(t, home)
		wantContains(t, munin(t, exitFailed, "memory-restore", "--id", first[1]), "forgotten.key", "無法讀取")
		lifecycle(t, exitFailed, "memory-forget", second)
		munin(t, exitFailed, "memory-purge", "--id", second[1])
		if after := snapshot(t, home); !maps.Equal(before, after) {
			t.Errorf("%s：不應變更任何檔案", name)
		}
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, home)
	wantContains(t, munin(t, exitFailed, "memory-restore", "--id", first[1]), "紀錄已損壞")
	wantContains(t, munin(t, exitOK, "memory-restore"), "另有 1 筆的復原紀錄已損壞", "找回原本的檔案")
	wantSame(t, before, snapshot(t, home))
	text := readFile(t, filepath.Join(library, "PREFERENCES.md"))
	third := saved(t, "偏好丙", "內容丙") // 徹底刪除會改寫紀錄檔，但不能因此換一把金鑰
	out := lifecycle(t, exitNeedsConfirm, "memory-purge", third[:2])
	lifecycle(t, exitOK, "memory-purge", third[:2], "--confirm", field(t, out, "範圍代碼："))
	write(t, filepath.Join(library, "PREFERENCES.md"), text)
	wantSame(t, before, snapshot(t, home))
	write(t, path, key)
	munin(t, exitOK, "memory-restore", "--id", first[1])
	wantSame(t, original, snapshot(t, library))
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Error("最後一筆紀錄移除後不應留下金鑰", err)
	}
}

// 說到做到：隔離區與金鑰不論原本是什麼狀態，遺忘成功後緊接著復原一定成功，而且逐位元組相同。
// 不能保證時在移出以前拒絕，任何檔案都不變。照訊息處理以後，遺忘與復原都恢復正常。
func TestForgottenContentCanAlwaysComeBack(t *testing.T) {
	f, _ := chatDecision(t)
	f.document(t, "notes.md", "2026-01-02", "- 偏好深色主題\n") // 只有來源，沒有索引
	_, items := wantWaiting(t, 1)
	apply(t, exitOK, items[0], "--kind", "decision", "--scope", "global", "--title", "主題", "--body", "偏好深色主題")
	progress(t, f, "已完成")
	munin(t, exitOK, "project-update", "--dir", f.b, "--seen", overviewOf(t, f, f.idB)[3], "--progress", "進行中")
	first := saved(t, "隔離的偏好", "先遺忘的正文。")
	saved(t, "偏好", "留下的正文。")
	remember(t, exitNeedsConfirm, preference("偏好", "待確認的正文。")...)
	remember(t, exitOK, "--basis", "requested", "--confirm", "--kind", "lesson", "--level", "red", "--scope", "global", "--reason", "測試原因", "--title", "教訓", "--body", "教訓的正文。")
	daily := filepath.Join(f.library, "daily", "2026-01-05.md")
	write(t, daily, readFile(t, daily)+"- 使用者的記錄\n")
	lifecycle(t, exitOK, "memory-forget", first)
	lifecycle(t, exitOK, "memory-forget", overviewOf(t, f, f.idA))
	var records []json.RawMessage
	if err := json.Unmarshal([]byte(readFile(t, forgottenFile(f.library))), &records); err != nil || len(records) != 2 {
		t.Fatal("無法讀取復原內容", err)
	}
	key := readFile(t, keyFile(f.library))

	base := snapshot(t, f.home)
	delete(base, recordName)
	delete(base, keyName)
	var targets []memory.Entry
	kinds := map[string]bool{}
	for _, name := range names(base) {
		if strings.HasPrefix(name, libraryDir) && strings.HasSuffix(name, ".md") {
			for _, e := range memory.ParseDocument([]byte(base[name])).Entries() {
				targets = append(targets, e)
				kinds[e.Kind+" "+e.Status] = true
			}
		}
	}
	for _, kind := range []string{"preference active", "preference pending", "lesson active", "overview active", "daily active", "decision active", "history active"} {
		if !kinds[kind] {
			t.Fatalf("測試的對象缺少 %s：%v", kind, kinds)
		}
	}

	forms := map[string]func(record string) string{
		"沒有": nil,
		"正常": func(record string) string { return record },
		"舊格式": func(record string) string {
			return regexp.MustCompile(`"mac":"\w+"`).ReplaceAllString(record, `"sum":"0123456789abcdef"`)
		},
		"損壞": func(record string) string { return strings.Replace(record, `"path":"`, `"path":"x/`, 1) },
	}
	keys := map[string]string{"原本的": key, "遺失": "", "另一把": strings.Repeat("0f", 32) + "\n", "截斷": key[:20]}
	now := snapshot(t, f.home)
	to := func(files map[string]string) {
		put(t, f.home, now, files)
		now = maps.Clone(files)
	}
	act := func(args ...string) (int, string) {
		code, out := safely(append(args, "--confirm")...)
		now = snapshot(t, f.home)
		return code, out
	}
	accepted, refused := 0, 0
	for a, formA := range forms {
		for b, formB := range forms {
			for k, key := range keys {
				t.Run(a+"、"+b+"／金鑰"+k, func(t *testing.T) {
					start := maps.Clone(base)
					var kept []string
					intact, broken := 0, 0
					for i, form := range []func(string) string{formA, formB} {
						if form == nil {
							continue
						}
						record := string(records[i])
						changed := form(record)
						if kept = append(kept, changed); changed == record && k == "原本的" {
							intact++
						} else {
							broken++
						}
					}
					if len(kept) > 0 {
						start[recordName] = "[" + strings.Join(kept, ",") + "]\n"
					}
					if key != "" {
						start[keyName] = key
					}
					for _, e := range targets {
						// again 遺忘後立即復原，回傳遺忘是否接受。
						again := func(when string, start map[string]string) bool {
							t.Helper()
							to(start)
							code, out := act("memory-forget", "--id", e.ID, "--seen", e.Version())
							if code != exitOK {
								if !maps.Equal(now, start) {
									t.Errorf("%s，%s %s：拒絕時不應變更：%s", when, e.Kind, e.Status, firstDifference(start, now))
								}
								wantContains(t, out, "未變更", "forgotten.key")
								return false
							}
							if !strings.HasPrefix(now[recordName], strings.TrimSuffix(start[recordName], "]\n")) || start[keyName] != "" && now[keyName] != start[keyName] {
								t.Errorf("%s，%s %s：原有的紀錄與金鑰應原樣保留", when, e.Kind, e.Status)
							}
							if code, out := act("memory-restore", "--id", e.ID); code != exitOK {
								t.Errorf("%s，%s %s：遺忘成功後立即復原，結束碼 %d：%s", when, e.Kind, e.Status, code, out)
							}
							want, got := maps.Clone(start), maps.Clone(now)
							if start[recordName] == "" { // 沒有紀錄時金鑰一併移除
								delete(want, keyName)
							}
							if !maps.Equal(want, got) {
								t.Errorf("%s，%s %s：立即復原應逐位元組相同：%s", when, e.Kind, e.Status, firstDifference(want, got))
							}
							return true
						}
						ok := again("遺忘", start)
						if ok {
							accepted++
						} else {
							refused++
						}
						// 有損壞的紀錄時，要另有一筆能確認金鑰，而且對象沒有來源、索引、候選或進度。
						if want := k != "截斷" && (broken == 0 || intact > 0 && e.Kind == "lesson"); ok != want {
							t.Errorf("%s %s：是否接受遺忘應為 %v", e.Kind, e.Status, want)
						}
						if ok {
							continue
						}
						// 找回原本的紀錄與金鑰。
						fixed := maps.Clone(start)
						fixed[keyName] = keys["原本的"]
						fixed[recordName] = "[" + string(records[0]) + "," + string(records[1]) + "]\n"
						if !again("放回金鑰與紀錄", fixed) {
							t.Errorf("%s %s：放回以後應能遺忘", e.Kind, e.Status)
						}
						// 確定不要那些紀錄，照訊息刪除檔案。
						gone := maps.Clone(start)
						if delete(gone, recordName); k == "截斷" {
							delete(gone, keyName)
						}
						if !again("刪除紀錄", gone) {
							t.Errorf("%s %s：刪除以後應能遺忘", e.Kind, e.Status)
						}
					}
				})
			}
		}
	}
	t.Logf("對象 %d 種，接受 %d 次，拒絕 %d 次", len(targets), accepted, refused)
}

// 緊接著不能復原，或只能復原一部分時，遺忘的當下就要說明，不能只說可以復原。
func TestForgetSaysWhatMustComeBackFirst(t *testing.T) {
	f := newImport(t)
	progress(t, f, "已完成")
	first := overviewOf(t, f, f.idA)
	wantLacks(t, lifecycle(t, exitOK, "memory-forget", first), "須先復原", "才放回")
	munin(t, exitOK, "project-update", "--dir", f.a, "--progress", "已完成")
	second := overviewOf(t, f, f.idA)
	wantContains(t, lifecycle(t, exitOK, "memory-forget", second), "到那一筆也復原時才放回")
	wantContains(t, munin(t, exitOK, "memory-restore", "--id", second[1]), "到那一筆也復原時才放回")
	lifecycle(t, exitOK, "memory-forget", overviewOf(t, f, f.idA))

	munin(t, exitOK, "project-update", "--dir", f.a, "--progress", "已完成")
	daily := only(t, dailies(t, f))
	wantContains(t, munin(t, exitOK, "memory-forget", "--id", daily.ID, "--seen", daily.Version()), "須先復原那一筆", first[1])
	wantContains(t, munin(t, exitOK, "memory-restore"), "可復原：3 筆", "須先復原它所依據的另一筆")
	wantContains(t, munin(t, exitUsage, "memory-restore", "--id", daily.ID), "請先復原那一筆", first[1])
}

// 後面的檔案寫入失敗時，已放回的部分也要還原，復原內容留著。
func TestFailedRestoreOfAMixedSummaryChangesNothing(t *testing.T) {
	f := newImport(t)
	progress(t, f, "已完成")
	daily := filepath.Join(f.library, "daily", "2026-01-05.md")
	write(t, daily, readFile(t, daily)+"- 使用者的記錄\n")
	target := overviewOf(t, f, f.idA)
	lifecycle(t, exitOK, "memory-forget", target)
	overviews := filepath.Join(f.library, "project-overviews")
	outside := t.TempDir()
	for _, block := range []string{overviews, filepath.Dir(daily)} {
		moved := block + "-moved"
		if err := os.Rename(block, moved); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, block); err != nil {
			t.Skip("無法建立連結", err)
		}
		before := snapshot(t, f.home)
		if out := munin(t, exitFailed, "memory-restore", "--id", target[1]); strings.Contains(out, "已復原") {
			t.Error(out)
		}
		wantSame(t, before, snapshot(t, f.home))
		if err := errors.Join(os.Remove(block), os.Rename(moved, block)); err != nil {
			t.Fatal(err)
		}
	}
	munin(t, exitOK, "memory-restore", "--id", target[1])
	wantContains(t, readFile(t, daily), "- 已完成\n- 使用者的記錄\n")
}

// rawOf 是一筆條目在檔案中的原文，不經過程式的解析。
func rawOf(t *testing.T, path, id string) string {
	t.Helper()
	found, _ := parseSections(path, readFile(t, path))
	for _, s := range found {
		if s.id == id {
			return strings.TrimRight(s.raw, "\r\n")
		}
	}
	t.Fatalf("沒有 %s", id)
	return ""
}

// revise 以共用的寫入命令更正一筆，--seen 為 0 時另存為待確認內容。
func revise(t *testing.T, wantCode int, e memory.Entry, seen string, change ...string) string {
	t.Helper()
	return remember(t, wantCode, append([]string{"--id", e.ID, "--seen", seen, "--basis", "requested", "--confirm"}, change...)...)
}

// 進度的比對只有一種規則：內容完全相同，包含縮排與行尾空白。任何命令都不改寫沒有要改的空白。
func TestBlanksAreContentEverywhere(t *testing.T) {
	setup := func(t *testing.T, text string) (f importFixture, daily string) {
		f = newImport(t)
		progress(t, f, text)
		return f, filepath.Join(f.library, "daily", "2026-01-05.md")
	}
	gone := func(t *testing.T, f importFixture, text string) {
		t.Helper()
		wantLacks(t, munin(t, exitOK, "memory-search", "--deep", "--project", f.idA, text), "- "+text)
	}
	t.Run("行尾加空白後再更新", func(t *testing.T) {
		f, daily := setup(t, "已完成")
		write(t, daily, strings.Replace(readFile(t, daily), "- 已完成", "- 已完成  ", 1))
		mine := readFile(t, daily)
		progress(t, f, "藍色里程碑")
		if !strings.HasPrefix(readFile(t, daily), mine) {
			t.Errorf("使用者的行改變：%q", readFile(t, daily))
		}
		all, target := snapshot(t, f.library), overviewOf(t, f, f.idA)
		lifecycle(t, exitOK, "memory-forget", target)
		gone(t, f, "藍色里程碑")
		munin(t, exitOK, "memory-restore", "--id", target[1])
		wantSame(t, all, snapshot(t, f.library))
		out := lifecycle(t, exitNeedsConfirm, "memory-purge", target[:2])
		lifecycle(t, exitOK, "memory-purge", target[:2], "--confirm", field(t, out, "範圍代碼："))
		gone(t, f, "藍色里程碑")
		wantContains(t, readFile(t, daily), "- 已完成  \n")
	})
	t.Run("更正的首行有縮排", func(t *testing.T) {
		f, daily := setup(t, "已完成")
		e := only(t, dailies(t, f))
		revise(t, exitOK, e, e.Version(), "--body", "\n  - 已完成\n  - 使用者的細項  \n\n")
		wantContains(t, readFile(t, daily), "-->\n  - 已完成\n  - 使用者的細項  \n")
		mine := readFile(t, daily)
		lifecycle(t, exitOK, "memory-forget", overviewOf(t, f, f.idA))
		wantText(t, mine, readFile(t, daily))
	})
	t.Run("新增與候選的空白", func(t *testing.T) {
		library := newMemory(t)
		const body = "  縮排的第一行\n結尾  "
		target := saved(t, "空白", body)
		wantContains(t, readFile(t, filepath.Join(library, "PREFERENCES.md")), "-->\n"+body+"\n")
		wantContains(t, remember(t, exitOK, preference("空白", strings.TrimSpace(body))...), "無變化") // 只差前後空白不另存一筆
		e := only(t, stored(t, library, "active"))
		revise(t, exitNeedsConfirm, e, "0", "--body", "\t第二版\n結尾 ")
		p := only(t, stored(t, library, "pending"))
		munin(t, exitOK, "memory-pending", "--id", p.ID, "--seen", p.Version(), "--current", target[3], "--accept")
		path := filepath.Join(library, "PREFERENCES.md")
		wantContains(t, readFile(t, path), "-->\n\t第二版\n結尾 \n")
		e = only(t, stored(t, library, "active"))
		write(t, path, strings.Replace(readFile(t, path), "結尾 \n", "結尾  \n", 1)) // 只改行尾空白也是新的版本
		revise(t, exitNeedsConfirm, e, e.Version(), "--title", "新標題")
	})
	t.Run("概覽的進度行尾有空白", func(t *testing.T) {
		f, _ := setup(t, "已完成")
		path := filepath.Join(f.library, "project-overviews", f.idA+".md")
		write(t, path, strings.Replace(readFile(t, path), "進度：已完成", "進度：已完成  ", 1))
		lifecycle(t, exitOK, "memory-forget", overviewOf(t, f, f.idA))
		gone(t, f, "已完成")
	})
	t.Run("行尾單獨的 CR", func(t *testing.T) {
		f, daily := setup(t, "已完成")
		write(t, daily, strings.Replace(readFile(t, daily), "- 已完成\n", "- 已完成\n手寫\r\r\n結尾\n", 1))
		all := snapshot(t, f.library)
		e := only(t, dailies(t, f))
		wantContains(t, revise(t, exitUsage, e, e.Version(), "--title", "新標題"), "單獨的 CR")
		wantSame(t, all, snapshot(t, f.library))
		target := overviewOf(t, f, f.idA) // 只切除一行的操作不受影響
		lifecycle(t, exitOK, "memory-forget", target)
		wantContains(t, readFile(t, daily), "-->\n手寫\r\r\n結尾\n")
		munin(t, exitOK, "memory-restore", "--id", target[1])
		wantSame(t, all, snapshot(t, f.library))
	})
	t.Run("檔案結尾單獨的 CR", func(t *testing.T) {
		library := newMemory(t)
		path := filepath.Join(library, "PREFERENCES.md")
		target := saved(t, "編輯器", "使用甲編輯器。")
		lifecycle(t, exitOK, "memory-forget", target)
		write(t, path, "手寫\r")
		before := snapshot(t, filepath.Dir(library))
		wantContains(t, munin(t, exitUsage, "memory-restore", "--id", target[1]), "單獨的 CR")
		wantContains(t, remember(t, exitUsage, preference("語言", "繁體中文。")...), "單獨的 CR")
		wantSame(t, before, snapshot(t, filepath.Dir(library)))
		write(t, path, "手寫\r\n") // 依說明加上換行後即可復原
		munin(t, exitOK, "memory-restore", "--id", target[1])
		wantContains(t, readFile(t, path), "手寫\r\n\r\n## 編輯器\n")

		write(t, path, strings.TrimRight(readFile(t, path), "\r\n")+"\r") // 條目自己的最後一行
		e, mine := only(t, stored(t, library, "active")), readFile(t, path)
		wantContains(t, revise(t, exitUsage, e, e.Version(), "--title", "新標題"), "單獨的 CR")
		wantText(t, mine, readFile(t, path))
	})
}

// 更正使自動寫入的摘要成為使用者的內容後，與同一天的同名摘要就無法分辨，須另取標題。
func TestCorrectionsMayNotCollideWithTheUsersSummary(t *testing.T) {
	for name, c := range map[string]struct {
		title string // 使用者原有的摘要
		args  []string
	}{
		"同時更正標題與正文": {"原有摘要", []string{"--title", "原有摘要", "--body", "第二份"}},
		"只更正標題":     {"原有摘要", []string{"--title", "原有摘要"}},
		"只改大小寫":     {"Synth", []string{"--title", "SYNTH", "--body", "第二份"}},
		"只更正正文":     {"Synth", []string{"--body", "第二份"}},
	} {
		for _, pending := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/候選 %v", name, pending), func(t *testing.T) {
				f := newImport(t)
				munin(t, exitOK, "project-update", "--dir", f.a, "--seen", overviewOf(t, f, f.idA)[3], "--name", "Synth", "--progress", "已完成")
				remember(t, exitOK, "--basis", "requested", "--confirm", "--kind", "daily", "--scope", "project:"+f.idA, "--title", c.title, "--body", "第一份")
				e := dailies(t, f)[0]
				if pending {
					revise(t, exitNeedsConfirm, e, "0", c.args...)
				}
				before := snapshot(t, f.library)
				apply := func(want int) string {
					if !pending {
						return revise(t, want, e, e.Version(), c.args...)
					}
					p := only(t, stored(t, f.library, "pending"))
					return munin(t, want, "memory-pending", "--id", p.ID, "--seen", p.Version(), "--current", e.Version(), "--accept")
				}
				wantContains(t, apply(exitUsage), "同主題", "使用不同標題", dailies(t, f)[1].ID)
				wantSame(t, before, snapshot(t, f.library))
				if !pending { // 另取標題就能保存，兩份都在
					revise(t, exitOK, e, e.Version(), "--title", "另一份摘要", "--body", "第二份")
					wantContains(t, readFile(t, filepath.Join(f.library, "daily", "2026-01-05.md")), "第一份", "第二份")
				}
			})
		}
	}
}

// 內容相同的候選只有在沒有任何資訊會遺失時才自動結案，採用時也不遺失它的自訂欄位。
func TestProposalsAreOnlySettledWhenNothingIsLost(t *testing.T) {
	setup := func(t *testing.T, more ...string) (path string, e memory.Entry) {
		library := newMemory(t)
		saved(t, "編輯器", "使用甲編輯器。")
		e = only(t, stored(t, library, "active"))
		revise(t, exitNeedsConfirm, e, "0", append([]string{"--body", "使用乙編輯器。"}, more...)...)
		return filepath.Join(library, "PREFERENCES.md"), e
	}
	pending := func(t *testing.T, path string) []memory.Entry { return stored(t, filepath.Dir(path), "pending") }
	custom := func(t *testing.T, path, status, field string) {
		write(t, path, strings.Replace(readFile(t, path), `"status":"`+status+`"`, `"status":"`+status+`",`+field, 1))
	}
	fresh := func(t *testing.T, path string) memory.Entry { return only(t, stored(t, filepath.Dir(path), "active")) }

	t.Run("都已保存", func(t *testing.T) {
		path, e := setup(t, "--source", "user:2025-12-31")
		custom(t, path, "active", `"team":{"a":1}`)
		custom(t, path, "pending", `"team": { "a": 1 }`)
		revise(t, exitOK, e, fresh(t, path).Version(), "--body", "使用乙編輯器。")
		if left := pending(t, path); len(left) != 0 {
			t.Errorf("沒有資訊會遺失，應自動結案：%+v", left)
		}
		wantContains(t, readFile(t, path), "user:2025-12-31") // 候選指定的日期併入現值
	})
	for name, change := range map[string]func(path string){
		"自訂欄位不在現值中": func(path string) { custom(t, path, "pending", `"team":"甲組"`) },
		"自訂欄位不同": func(path string) {
			custom(t, path, "active", `"team":"乙組"`)
			custom(t, path, "pending", `"team":"甲組"`)
		},
		"來源還沒保存": func(path string) {
			text := readFile(t, path)
			at := strings.LastIndex(text, `"sources":[`) + len(`"sources":[`)
			write(t, path, text[:at]+`"wiki:page-1",`+text[at:])
		},
	} {
		t.Run(name, func(t *testing.T) {
			path, e := setup(t)
			change(path)
			p := only(t, pending(t, path))
			revise(t, exitOK, e, fresh(t, path).Version(), "--body", "使用乙編輯器。")
			if left := only(t, pending(t, path)); left.ID != p.ID || left.Version() != p.Version() {
				t.Errorf("候選應原樣保留：%+v", left)
			}
		})
	}
	t.Run("採用時一併保存自訂欄位", func(t *testing.T) {
		path, _ := setup(t)
		custom(t, path, "active", `"owner":"小組"`)
		custom(t, path, "pending", `"team":"甲組"`)
		p := only(t, pending(t, path))
		munin(t, exitOK, "memory-pending", "--id", p.ID, "--seen", p.Version(), "--current", fresh(t, path).Version(), "--accept")
		wantContains(t, readFile(t, path), `"owner":"小組"`, `"team":"甲組"`, "使用乙編輯器。")
	})
	t.Run("自訂欄位衝突時不採用", func(t *testing.T) {
		path, _ := setup(t)
		custom(t, path, "active", `"team":"乙組"`)
		custom(t, path, "pending", `"team":"甲組"`)
		p, before := only(t, pending(t, path)), readFile(t, path)
		out := munin(t, exitUsage, "memory-pending", "--id", p.ID, "--seen", p.Version(), "--current", fresh(t, path).Version(), "--accept")
		wantContains(t, out, "自訂欄位")
		wantText(t, before, readFile(t, path))
	})
	t.Run("重複提出", func(t *testing.T) { // 只忽略這次自動加入的日期
		path, e := setup(t)
		revise(t, exitNeedsConfirm, e, "0", "--body", "使用乙編輯器。")
		only(t, pending(t, path))
		revise(t, exitNeedsConfirm, e, "0", "--body", "使用乙編輯器。", "--source", "user:2025-12-31")
		if n := len(pending(t, path)); n != 2 {
			t.Errorf("明確指定的日期不同，應另存一筆，實際 %d 筆", n)
		}
	})
}

// 文字相同而由誰寫入不同的候選不能互相取代：進度停用時，使用者寫的那一份要留著。
func TestProposalsWithAnotherOwnerAreNotSettled(t *testing.T) {
	f := newImport(t)
	progress(t, f, "已完成")
	daily := filepath.Join(f.library, "daily", "2026-01-05.md")
	e := only(t, dailies(t, f))
	propose := func() {
		revise(t, exitNeedsConfirm, only(t, dailies(t, f)), "0", "--body", "- 已完成\n- 補充")
	}
	propose()
	propose()
	p := only(t, stored(t, f.library, "pending"))
	mine := regexp.MustCompile(`,"progress_marks":\["[0-9a-f]+"\]`).ReplaceAllString(rawOf(t, daily, p.ID), "")
	write(t, daily, strings.Replace(readFile(t, daily), rawOf(t, daily, p.ID), mine, 1))
	propose()
	if n := len(stored(t, f.library, "pending")); n != 2 {
		t.Errorf("由誰寫入不同，應另存一筆，實際 %d 筆", n)
	}
	revise(t, exitOK, e, e.Version(), "--body", "- 已完成\n- 補充")
	if left := only(t, stored(t, f.library, "pending")); left.ID != p.ID {
		t.Errorf("應留下使用者寫的那一份：%+v", left)
	}
	lifecycle(t, exitOK, "memory-forget", overviewOf(t, f, f.idA))
	wantContains(t, readFile(t, daily), mine)

	// 更正後變成多行的進度，兩邊都不再視為 Munin 寫入的，因此內容相同就結案。
	f = newImport(t)
	progress(t, f, "已完成")
	e = only(t, dailies(t, f))
	revise(t, exitNeedsConfirm, e, "0", "--body", "- 已完成\n### 小標題\n- 已完成")
	revise(t, exitOK, e, e.Version(), "--body", "- 已完成\n### 小標題\n- 已完成")
	if left := stored(t, f.library, "pending"); len(left) != 0 {
		t.Errorf("內容相同的候選應已結案：%+v", left)
	}
}

// 移出進度後還有使用者另外指定的來源或欄位時，不整筆移出，標題與註解留著。
func TestSummariesWithTheUsersFieldsAreNotRemovedWhole(t *testing.T) {
	for name, add := range map[string]string{
		"自訂欄位": `"team":"甲組"`, "等級": `"level":"yellow"`, "原因": `"reason":"原因"`, "時間": `"time":"2026-01-01"`,
		"例外": `"exceptions":["例外"]`, "來源": "", "多個範圍": "scope", "沒有": "none",
	} {
		t.Run(name, func(t *testing.T) {
			f := newImport(t)
			progress(t, f, "已完成")
			daily := filepath.Join(f.library, "daily", "2026-01-05.md")
			switch add {
			case "none":
			case "scope":
				add = `"project:` + f.idA + `","project:` + f.idB + `"`
				write(t, daily, strings.ReplaceAll(readFile(t, daily), `"project:`+f.idA+`"`, add))
			case "": // 以命令明確指定
				e := only(t, dailies(t, f))
				revise(t, exitOK, e, e.Version(), "--source", "wiki:page-1")
			default:
				write(t, daily, strings.Replace(readFile(t, daily), `"status"`, add+`,"status"`, 1))
			}
			all, target := snapshot(t, f.library), overviewOf(t, f, f.idA)
			for _, command := range []string{"memory-forget", "memory-purge"} {
				if command == "memory-forget" {
					lifecycle(t, exitOK, command, target)
				} else {
					out := lifecycle(t, exitNeedsConfirm, command, target[:2])
					lifecycle(t, exitOK, command, target[:2], "--confirm", field(t, out, "範圍代碼："))
				}
				if name == "沒有" { // 全部由 Munin 寫入時整筆移出
					if _, err := os.Stat(daily); !errors.Is(err, os.ErrNotExist) {
						t.Errorf("%s 應整筆移出：%v", command, err)
					}
				} else if left := readFile(t, daily); !strings.HasPrefix(left, "## 甲\n") || strings.Contains(left, "已完成") || strings.Contains(left, "progress_marks") || !strings.Contains(left, add) {
					t.Errorf("%s 後應留下標題與註解，沒有進度：\n%s", command, left)
				}
				if command == "memory-forget" {
					munin(t, exitOK, "memory-restore", "--id", target[1])
					wantSame(t, all, snapshot(t, f.library))
				}
			}
		})
	}
}

// 只改標題的更正是使用者的內容，不隨進度移出。採用時不以空的正文覆蓋現值。
func TestTitleOnlyProposalsSurviveForgettingTheOverview(t *testing.T) {
	for _, purge := range []bool{false, true} {
		f := newImport(t)
		progress(t, f, "已完成")
		daily := filepath.Join(f.library, "daily", "2026-01-05.md")
		revise(t, exitNeedsConfirm, only(t, dailies(t, f)), "0", "--title", "我的標題")
		write(t, daily, strings.Replace(readFile(t, daily), "- 已完成\n", "- 已完成\n- 使用者的記錄\n", 1))
		target := overviewOf(t, f, f.idA)
		if purge {
			out := lifecycle(t, exitNeedsConfirm, "memory-purge", target[:2])
			lifecycle(t, exitOK, "memory-purge", target[:2], "--confirm", field(t, out, "範圍代碼："))
		} else {
			lifecycle(t, exitOK, "memory-forget", target)
		}
		p := only(t, stored(t, f.library, "pending"))
		if p.Title != "我的標題" || p.Body != "" {
			t.Errorf("應留下候選的標題，不留進度：%+v", p)
		}
		wantContains(t, munin(t, exitOK, "memory-pending"), "我的標題")
		munin(t, exitOK, "memory-pending", "--id", p.ID, "--seen", p.Version(), "--current", only(t, dailies(t, f)).Version(), "--accept")
		if e := only(t, dailies(t, f)); e.Title != "我的標題" || e.Body != "- 使用者的記錄" {
			t.Errorf("採用後應只改標題：%+v", e)
		}
	}
}

// 摘要與它的更正在不同檔案，更正的內容也與進度完全無關時，遺忘與徹底刪除概覽都不動它。
func TestIndependentProposalsInOtherFilesAreUntouched(t *testing.T) {
	for _, steps := range [][]string{{"已完成"}, {"進行中", "已完成"}} {
		f := newImport(t)
		for _, text := range steps {
			progress(t, f, text)
		}
		e := only(t, dailies(t, f))
		other := filepath.Join(f.library, "daily", "2026-01-04.md")
		write(t, other, item(0xd1, "獨立的更正", "daily", `"project:`+f.idA+`"`, "pending", `,"replaces":"`+e.ID+`"`, "- 接口改名\n  - 細項"))
		want, all := readFile(t, other), snapshot(t, f.library)
		target := overviewOf(t, f, f.idA)
		lifecycle(t, exitOK, "memory-forget", target)
		wantText(t, want, readFile(t, other))
		munin(t, exitOK, "memory-restore", "--id", target[1])
		wantSame(t, all, snapshot(t, f.library))
		lifecycle(t, exitOK, "memory-forget", target)
		out := lifecycle(t, exitNeedsConfirm, "memory-purge", target[:2])
		lifecycle(t, exitOK, "memory-purge", target[:2], "--confirm", field(t, out, "範圍代碼："))
		wantText(t, want, readFile(t, other))
		wantContains(t, munin(t, exitOK, "memory-pending"), "獨立的更正")
	}
}

// 復原失敗時不順便清除期滿的內容，成功時一起完成。
func TestExpiredContentLeavesOnlyWithASuccessfulRestore(t *testing.T) {
	library := newMemory(t)
	start := time.Date(2026, 1, 5, 9, 0, 0, 0, time.Local)
	now = func() time.Time { return start }
	t.Cleanup(func() { now = time.Now })
	old := saved(t, "舊設定", "使用舊設定。")
	lifecycle(t, exitOK, "memory-forget", old)
	now = func() time.Time { return start.AddDate(0, 0, 20) }
	target := saved(t, "編輯器", "使用甲編輯器。")
	lifecycle(t, exitOK, "memory-forget", target)
	saved(t, "編輯器", "使用乙編輯器。")
	now = func() time.Time { return start.AddDate(0, 0, 31) }

	before := snapshot(t, filepath.Dir(library))
	munin(t, exitUsage, "memory-restore", "--id", target[1]) // 同主題已有使用中的內容
	wantSame(t, before, snapshot(t, filepath.Dir(library)))
	munin(t, exitUsage, "memory-restore", "--id", old[1])
	wantSame(t, before, snapshot(t, filepath.Dir(library)))
	wantContains(t, readFile(t, forgottenFile(library)), "舊設定")

	current := only(t, stored(t, library, "active"))
	lifecycle(t, exitOK, "memory-archive", []string{"--id", current.ID, "--seen", current.Version()})
	munin(t, exitOK, "memory-restore", "--id", target[1])
	if _, err := os.Stat(forgottenFile(library)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("成功後期滿的內容應一起移除：%v", err)
	}
}

// 移出記憶庫以前中斷時，紀錄已保存而內容還在。重做只併入完全相同的一次，不延長其他內容的期限。
func TestRepeatingAnInterruptedForget(t *testing.T) {
	batches := func(f importFixture) (n int) {
		var list []json.RawMessage
		if err := json.Unmarshal([]byte(readFile(t, forgottenFile(f.library))), &list); err != nil {
			t.Fatal(err)
		}
		return len(list)
	}
	for name, c := range map[string]struct {
		change func(f importFixture, daily string)
		want   int
	}{
		"沒有改變": {func(importFixture, string) {}, 1},
		"候選已捨棄": {func(f importFixture, _ string) {
			p := only(t, stored(t, f.library, "pending"))
			munin(t, exitOK, "memory-pending", "--id", p.ID, "--seen", p.Version(), "--discard")
		}, 2},
		"摘要移到另一個檔案": {func(f importFixture, daily string) {
			if err := os.Rename(daily, filepath.Join(filepath.Dir(daily), "2026-01-04.md")); err != nil {
				t.Fatal(err)
			}
		}, 2},
		"摘要的其他行改變": {func(_ importFixture, daily string) {
			write(t, daily, strings.Replace(readFile(t, daily), "- 使用者的記錄", "- 使用者的新記錄", 1))
		}, 2},
	} {
		t.Run(name, func(t *testing.T) {
			f := newImport(t)
			progress(t, f, "已完成")
			daily := filepath.Join(f.library, "daily", "2026-01-05.md")
			write(t, daily, readFile(t, daily)+"- 使用者的記錄\n")
			revise(t, exitNeedsConfirm, only(t, dailies(t, f)), "0", "--body", "- 已完成\n- 使用者的更正")
			all := snapshot(t, f.library)
			target := overviewOf(t, f, f.idA)
			lifecycle(t, exitOK, "memory-forget", target)
			for name, text := range all {
				if !strings.HasSuffix(name, "/") {
					write(t, filepath.Join(f.library, filepath.FromSlash(name)), text)
				}
			}
			c.change(f, daily)
			again := snapshot(t, f.library)
			lifecycle(t, exitOK, "memory-forget", target)
			if n := batches(f); n != c.want {
				t.Errorf("應有 %d 批復原內容，實際 %d", c.want, n)
			}
			munin(t, exitOK, "memory-restore", "--id", target[1]) // 採用最近的一次
			wantSame(t, again, snapshot(t, f.library))
		})
	}
}

// 復原寫入檔案後、移除紀錄前中斷時，再次復原會接著完成，不重複加入。位置或內容不同的另一筆則不當成已復原。
func TestRepeatingAnInterruptedRestore(t *testing.T) {
	for _, newline := range []string{"\n", "\r\n"} {
		f := newImport(t)
		progress(t, f, "已完成")
		daily := filepath.Join(f.library, "daily", "2026-01-05.md")
		write(t, daily, strings.ReplaceAll(readFile(t, daily)+"- 使用者的記錄\n", "\n", newline))
		revise(t, exitNeedsConfirm, only(t, dailies(t, f)), "0", "--body", "- 已完成\n- 使用者的更正")
		target := overviewOf(t, f, f.idA)
		lifecycle(t, exitOK, "memory-forget", target)
		write(t, daily, strings.ReplaceAll(strings.ReplaceAll(readFile(t, daily), "- 使用者的記錄", "- 使用者的新記錄"), "- 使用者的更正", "- 使用者的新更正"))
		record, key := readFile(t, forgottenFile(f.library)), readFile(t, keyFile(f.library))
		munin(t, exitOK, "memory-restore", "--id", target[1])
		done := snapshot(t, f.library)
		if n := strings.Count(done["daily/2026-01-05.md"], "- 已完成"+newline); n != 2 {
			t.Fatalf("摘要與候選的一行應各自放回，實際 %d：%q", n, done["daily/2026-01-05.md"])
		}
		write(t, keyFile(f.library), key) // 紀錄移除以後才移除金鑰，中斷時兩者都在
		write(t, forgottenFile(f.library), record)
		munin(t, exitOK, "memory-restore", "--id", target[1])
		wantSame(t, done, snapshot(t, f.library))
	}

	library := newMemory(t)
	target := saved(t, "編輯器", "使用甲編輯器。")
	path := filepath.Join(library, "PREFERENCES.md")
	text := readFile(t, path)
	lifecycle(t, exitOK, "memory-forget", target)
	left := readFile(t, path)
	for name, content := range map[string]string{"notes.md": text, "PREFERENCES.md": strings.Replace(text, `"status"`, `"team":"甲組","status"`, 1)} {
		write(t, filepath.Join(library, name), content)
		before := snapshot(t, filepath.Dir(library))
		wantContains(t, munin(t, exitUsage, "memory-restore", "--id", target[1]), "相同識別但內容不同")
		wantSame(t, before, snapshot(t, filepath.Dir(library)))
		write(t, filepath.Join(library, name), map[string]string{"PREFERENCES.md": left}[name])
	}
	munin(t, exitOK, "memory-restore", "--id", target[1])
	wantText(t, text, readFile(t, path))
}

// 註解的寫法無法確認復原後相同時，先拒絕遺忘，不留下之後無法復原的紀錄。
func TestForgetRefusesWhatItCannotRebuild(t *testing.T) {
	f := newImport(t)
	progress(t, f, "已完成")
	daily := filepath.Join(f.library, "daily", "2026-01-05.md")
	good := readFile(t, daily) + "- 使用者的記錄\n"
	write(t, daily, regexp.MustCompile(`"progress_marks":\[("[0-9a-f]+")\]`).ReplaceAllString(good, `"progress_marks":[$1,$1]`))
	target, before := overviewOf(t, f, f.idA), snapshot(t, f.home)
	wantContains(t, lifecycle(t, exitUsage, "memory-forget", target), "無法保證復原後相同", "memory-purge --id "+target[1])
	wantSame(t, before, snapshot(t, f.home))

	// 標記以跳脫字元書寫時，解碼後的值相同，可以完整復原。
	for _, more := range []bool{false, true} {
		if write(t, daily, good); more { // 有兩個標記，只切除其中一個
			munin(t, exitOK, "memory-forget", "--id", only(t, dailies(t, f)).ID, "--seen", only(t, dailies(t, f)).Version())
			progress(t, f, "進行中")
			progress(t, f, "已完成")
			target = overviewOf(t, f, f.idA)
		}
		write(t, daily, regexp.MustCompile(`"[0-9a-f]{16}"`).ReplaceAllStringFunc(readFile(t, daily), func(mark string) string {
			out := ""
			for _, c := range strings.Trim(mark, `"`) {
				out += fmt.Sprintf(`\u%04x`, c)
			}
			return `"` + out + `"`
		}))
		all := snapshot(t, f.library)
		lifecycle(t, exitOK, "memory-forget", target)
		wantLacks(t, readFile(t, daily), "- 已完成")
		munin(t, exitOK, "memory-restore", "--id", target[1])
		wantSame(t, all, snapshot(t, f.library))
	}
}

// 另一份概覽的徹底刪除只涉及隔離中一行的一部分時，那一項整項清除，不留下無法驗證的紀錄。
func TestPurgeKeepsTheRemainingRecordValid(t *testing.T) {
	f := newImport(t)
	progress(t, f, "已完成")
	daily := filepath.Join(f.library, "daily", "2026-01-05.md")
	write(t, daily, readFile(t, daily)+"- 使用者的記錄\n")
	revise(t, exitNeedsConfirm, only(t, dailies(t, f)), "0", "--body", "- 已完成\n- 使用者的更正")
	first := overviewOf(t, f, f.idA)
	lifecycle(t, exitOK, "memory-forget", first)
	munin(t, exitOK, "project-update", "--dir", f.a, "--progress", "已完成")
	second := overviewOf(t, f, f.idA)
	out := lifecycle(t, exitNeedsConfirm, "memory-purge", second[:2])
	lifecycle(t, exitOK, "memory-purge", second[:2], "--confirm", field(t, out, "範圍代碼："))
	wantLacks(t, munin(t, exitOK, "memory-restore"), "損壞")
	munin(t, exitOK, "memory-restore", "--id", first[1])
	text := readFile(t, daily)
	wantLacks(t, text, "- 已完成")
	wantContains(t, text, "- 使用者的記錄", "- 使用者的更正")
}
