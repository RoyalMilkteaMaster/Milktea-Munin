package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"milktea-munin/memory"
)

var entryID = regexp.MustCompile(`m-[0-9a-f]{16}`)

// newMemory 建立已初始化的合成使用者，回傳記憶庫位置。
func newMemory(t *testing.T) string {
	t.Helper()
	home := newUser(t)
	t.Setenv("MUNIN_EPHEMERAL", "0")
	memoryInit(t, exitOK)
	onDay(t, "2026-01-05")
	return filepath.Join(home, "agents-memory")
}

func remember(t *testing.T, wantCode int, args ...string) string {
	t.Helper()
	return munin(t, wantCode, append([]string{"memory-write"}, args...)...)
}

func preference(title, body string, more ...string) []string {
	return append([]string{"--basis", "requested", "--kind", "preference", "--scope", "global", "--title", title, "--body", body}, more...)
}

// stored 回傳記憶庫中指定狀態的條目，依檔案順序。
func stored(t *testing.T, library, status string) []memory.Entry {
	t.Helper()
	files := snapshot(t, library)
	var entries []memory.Entry
	for _, name := range names(files) {
		if strings.HasSuffix(name, ".md") {
			entries = append(entries, memory.ParseDocument([]byte(files[name])).Entries()...)
		}
	}
	return slices.DeleteFunc(entries, func(e memory.Entry) bool { return e.Status != status })
}

func only(t *testing.T, entries []memory.Entry) memory.Entry {
	t.Helper()
	if len(entries) != 1 {
		t.Fatalf("應只有一筆，實際為 %+v", entries)
	}
	return entries[0]
}

func TestCorrectionKeepsIdentityAndReplacesTheValue(t *testing.T) {
	library := newMemory(t)
	out := remember(t, exitOK, preference("回覆語言", "使用繁體中文回覆。")...)
	wantContains(t, out, "本機：已保存（PREFERENCES.md）", "遠端：未設定遠端，未跨設備同步", "通知：回覆使用者「已記在共同記憶庫」")
	first := only(t, stored(t, library, "active"))
	if first.Kind != "preference" || !slices.Equal(first.Scope, []string{"global"}) || !slices.Equal(first.Sources, []string{"user:2026-01-05"}) {
		t.Errorf("條目欄位不符：%+v", first)
	}
	wantContains(t, out, first.ID, first.Version())

	// 重複內容不另建一筆，也不改寫檔案。
	before := snapshot(t, library)
	wantContains(t, remember(t, exitOK, preference("回覆語言", " 使用繁體中文回覆。\n")...), "本機：無變化", first.ID)
	wantContains(t, remember(t, exitNeedsConfirm, preference("語言", "使用繁體中文回覆。")...), "正文相同但標題不同", first.ID)
	wantSame(t, before, snapshot(t, library))

	onDay(t, "2026-01-09")
	out = remember(t, exitOK, "--basis", "requested", "--id", first.ID, "--seen", first.Version(), "--body", "使用英文回覆。")
	second := only(t, stored(t, library, "active"))
	if second.ID != first.ID || second.Title != "回覆語言" || second.Body != "使用英文回覆。" || !slices.Equal(second.Scope, first.Scope) ||
		!slices.Equal(second.Sources, []string{"user:2026-01-05", "user:2026-01-09"}) || second.Version() == first.Version() {
		t.Errorf("更正結果不符：%+v", second)
	}
	wantContains(t, out, second.Version())
	if data, _ := os.ReadFile(filepath.Join(library, "PREFERENCES.md")); strings.Contains(string(data), "繁體中文") {
		t.Errorf("舊值仍有效：\n%s", data)
	}
}

// decide 執行輸出中列出的採用或捨棄命令。
func decide(t *testing.T, wantCode int, out, choice string) string {
	t.Helper()
	for line := range strings.Lines(out) {
		if _, args, ok := strings.Cut(line, choice+"：munin "); ok {
			return munin(t, wantCode, strings.Fields(args)...)
		}
	}
	t.Fatalf("輸出沒有可執行的%s命令：\n%s", choice, out)
	return ""
}

func TestBasisDecidesWhatIsSavedByDefault(t *testing.T) {
	library := newMemory(t)
	before := snapshot(t, library)
	fields := []string{"--kind", "preference", "--scope", "global", "--title", "編輯器", "--body", "偏好深色主題。"}

	// 沒有依據的寒暄與推測都不寫入。
	wantContains(t, remember(t, exitUsage, fields...), "必須標明寫入依據", "本機：未保存")
	wantContains(t, remember(t, exitUsage, append(fields, "--basis", "chat")...), "寒暄")
	out := remember(t, exitNeedsConfirm, append(fields, "--basis", "inferred")...)
	wantContains(t, out, "待確認：推測須由使用者確認", "本機：未保存", "偏好深色主題。", "--confirm")
	wantContains(t, remember(t, exitNeedsConfirm, append(fields, "--basis", "handoff")...), "交接只能直接保存")
	wantSame(t, before, snapshot(t, library))

	out = remember(t, exitOK, append(fields, "--basis", "confirmed")...)
	wantContains(t, out, "本機：已保存", "通知：例行保存，不需告知使用者")
	out = remember(t, exitOK, "--basis", "handoff", "--kind", "daily", "--scope", "domain:docs", "--title", "文件整理", "--body", "已完成目錄，下一步補範例。")
	wantContains(t, out, filepath.Join("daily", "2026-01-05.md"))
	entries := stored(t, library, "active")
	if len(entries) != 2 || !slices.Equal(entries[1].Sources, []string{"assistant:2026-01-05"}) {
		t.Errorf("保存結果不符：%+v", entries)
	}
	if len(stored(t, library, "pending")) != 0 {
		t.Error("極簡密度不應累積候選")
	}
}

func TestStrategiesAndDensities(t *testing.T) {
	long := strings.Repeat("字", 301)
	inferred := []string{"--basis", "inferred", "--kind", "preference", "--scope", "global", "--title", "推測", "--body", "可能偏好短句。"}
	sourced := append(slices.Clone(inferred), "--source", "chat:synthetic-1")
	confirmed := []string{"--basis", "confirmed", "--kind", "preference", "--scope", "global", "--title", "已確認", "--body", "短句。"}
	handoff := func(body string) []string {
		return []string{"--basis", "handoff", "--kind", "daily", "--scope", "global", "--title", "交接", "--body", body}
	}
	red := []string{"--basis", "requested", "--kind", "lesson", "--scope", "global", "--title", "禁止", "--body", "不直接改正式資料。", "--level", "red", "--reason", "曾遺失資料"}
	for _, c := range []struct {
		name            string
		policy          []string
		args            []string
		code            int
		active, pending int
	}{
		{"預設保存已確認", nil, confirmed, exitOK, 1, 0},
		{"手動不保存已確認", []string{"--strategy", "manual"}, confirmed, exitNeedsConfirm, 0, 0},
		{"手動不保存交接", []string{"--strategy", "manual"}, handoff("進度"), exitNeedsConfirm, 0, 0},
		{"手動保存明確要求", []string{"--strategy", "manual"}, preference("明確", "內容"), exitOK, 1, 0},
		{"手動經本人確認", []string{"--strategy", "manual"}, append(slices.Clone(confirmed), "--confirm"), exitOK, 1, 0},
		{"預設不保存有來源的推測", nil, sourced, exitNeedsConfirm, 0, 0},
		{"自動保存有來源的推測", []string{"--strategy", "auto"}, sourced, exitOK, 1, 0},
		{"自動不保存無來源的推測", []string{"--strategy", "auto"}, inferred, exitNeedsConfirm, 0, 0},
		{"自動仍須確認重大禁止", []string{"--strategy", "auto"}, red, exitNeedsConfirm, 0, 0},
		{"極簡限制篇幅", nil, handoff(long), exitNeedsConfirm, 0, 0},
		{"極簡不限制明確要求", nil, preference("長文", long), exitOK, 1, 0},
		{"平衡放寬篇幅", []string{"--density", "balanced"}, handoff(long), exitOK, 1, 0},
		{"平衡仍有上限", []string{"--density", "balanced"}, handoff(strings.Repeat("字", 1001)), exitNeedsConfirm, 0, 1},
		{"平衡集中保留候選", []string{"--density", "balanced"}, inferred, exitNeedsConfirm, 0, 1},
		{"完整不限篇幅", []string{"--density", "full"}, handoff(strings.Repeat("字", 1001)), exitOK, 1, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			library := newMemory(t)
			if c.policy != nil {
				munin(t, exitOK, append([]string{"memory-policy"}, c.policy...)...)
			}
			remember(t, c.code, c.args...)
			active, pending := stored(t, library, "active"), stored(t, library, "pending")
			if len(active) != c.active || len(pending) != c.pending {
				t.Errorf("使用中 %d、待確認 %d，預期 %d、%d", len(active), len(pending), c.active, c.pending)
			}
		})
	}
}

func TestPolicySettings(t *testing.T) {
	newMemory(t)
	wantContains(t, munin(t, exitOK, "memory-policy"), "寫入策略：mixed（default）", "保存密度：minimal（default）")
	munin(t, exitUsage, "memory-policy", "--strategy", "always")
	munin(t, exitUsage, "memory-policy", "--strategy", "auto", "--density", "huge")
	munin(t, exitOK, "memory-policy", "--strategy", "manual")
	out := munin(t, exitOK, "memory-policy", "--density", "full", "--layer", "project", "--project", "p-a")
	wantContains(t, out, "manual（global）", "full（project）")
	wantContains(t, munin(t, exitOK, "memory-policy", "--project", "p-b"), "manual（global）", "minimal（default）")
}

func TestMajorProhibitionsNeedConfirmation(t *testing.T) {
	library := newMemory(t)
	before := snapshot(t, library)
	red := []string{"--basis", "requested", "--kind", "lesson", "--scope", "domain:database", "--title", "不直接改正式資料庫", "--body", "先在副本驗證。",
		"--level", "red", "--reason", "曾造成資料遺失", "--exception", "使用者當次同意"}
	wantContains(t, remember(t, exitNeedsConfirm, red...), "重大禁止", "本機：未保存")
	wantSame(t, before, snapshot(t, library))
	wantContains(t, remember(t, exitOK, append(red, "--confirm")...), filepath.Join("lessons", "red", "domain-database.md"))
	e := only(t, stored(t, library, "active"))
	if e.Level != "red" || e.Reason != "曾造成資料遺失" || e.Time != "2026-01-05" || !slices.Equal(e.Exceptions, []string{"使用者當次同意"}) {
		t.Errorf("教訓欄位不完整：%+v", e)
	}

	// 解除或改寫既有紅燈，以及把其他教訓升為紅燈，同樣須確認。
	lower := []string{"--basis", "requested", "--id", e.ID, "--seen", e.Version(), "--level", "yellow"}
	remember(t, exitNeedsConfirm, lower...)
	remember(t, exitOK, append(lower, "--confirm")...)
	moved := only(t, stored(t, library, "active"))
	files := snapshot(t, library)
	if moved.ID != e.ID || moved.Level != "yellow" || files["lessons/yellow/domain-database.md"] == "" {
		t.Errorf("等級改變後應保留識別並移到對應目錄：%+v\n%v", moved, names(files))
	}
	if _, ok := files["lessons/red/domain-database.md"]; ok {
		t.Error("舊目錄不應留下檔案")
	}
	remember(t, exitNeedsConfirm, "--basis", "requested", "--id", moved.ID, "--seen", moved.Version(), "--level", "red")
}

// A03：兩個對話各自讀到同一版本後先後寫入。
func TestStaleWriteKeepsBothSides(t *testing.T) {
	library := newMemory(t)
	remember(t, exitOK, preference("回覆語言", "繁體中文")...)
	e := only(t, stored(t, library, "active"))
	update := func(ai, body string) []string {
		return []string{"--ai", ai, "--basis", "requested", "--id", e.ID, "--seen", e.Version(), "--body", body}
	}
	remember(t, exitOK, update("claude", "英文")...)
	out := remember(t, exitNeedsConfirm, update("codex", "日文")...)
	wantContains(t, out, "與所見的版本不同，未覆蓋", "英文", "日文", "既有內容未變更")
	current, proposal := only(t, stored(t, library, "active")), only(t, stored(t, library, "pending"))
	if current.Body != "英文" || proposal.Body != "日文" || proposal.Replaces != e.ID || proposal.ID == e.ID {
		t.Fatalf("應保留雙方：%+v\n%+v", current, proposal)
	}
	// 重試不會累積相同候選，與現值相同時則無變化。
	before := snapshot(t, library)
	remember(t, exitNeedsConfirm, update("codex", "日文")...)
	remember(t, exitOK, update("codex", "英文")...)
	wantSame(t, before, snapshot(t, library))
	wantContains(t, munin(t, exitOK, "memory-pending"), "待確認：1 項", "英文", "日文")

	// 決定前現值又變更時，不依舊的比較結果執行。
	remember(t, exitOK, "--basis", "requested", "--id", e.ID, "--seen", current.Version(), "--body", "法文")
	latest := decide(t, exitNeedsConfirm, out, "採用")
	wantContains(t, latest, "法文", "日文", "尚未執行決定")
	wantContains(t, decide(t, exitOK, latest, "採用"), "本機：已保存")
	final := only(t, stored(t, library, "active"))
	if final.ID != e.ID || final.Body != "日文" || len(stored(t, library, "pending")) != 0 {
		t.Errorf("採用後應沿用原識別且不留候選：%+v", final)
	}
}

func TestManualEditsAreNotOverwritten(t *testing.T) {
	library := newMemory(t)
	path := filepath.Join(library, "PREFERENCES.md")
	remember(t, exitOK, preference("回覆語言", "繁體中文")...)
	e := only(t, stored(t, library, "active"))
	data, _ := os.ReadFile(path)
	write(t, path, strings.Replace(string(data), "繁體中文", "手動改成的英文", 1)+"\n## 編輯器\n手寫段落\n")

	out := remember(t, exitNeedsConfirm, "--basis", "requested", "--id", e.ID, "--seen", e.Version(), "--body", "日文")
	wantContains(t, out, "手動改成的英文", "日文")
	if got := only(t, stored(t, library, "active")); got.Body != "手動改成的英文" {
		t.Errorf("手動修改被覆蓋：%+v", got)
	}
	wantContains(t, decide(t, exitOK, out, "捨棄"), "已捨棄", "有效內容未變更")
	data, _ = os.ReadFile(path)
	wantContains(t, string(data), "手動改成的英文", "## 編輯器\n手寫段落\n")
	if strings.Contains(string(data), "日文") {
		t.Errorf("捨棄後仍留有候選：\n%s", data)
	}

	// 手寫的同名內容沒有識別，不改寫也不靜默另存。
	before := snapshot(t, library)
	wantContains(t, remember(t, exitNeedsConfirm, preference("編輯器", "深色主題")...), "同名的手寫內容")
	wantSame(t, before, snapshot(t, library))

	// 條目被手動刪除後，不以更正重新建立。
	write(t, path, "# 長期偏好\n")
	before = snapshot(t, library)
	remember(t, exitUsage, "--basis", "requested", "--id", e.ID, "--seen", e.Version(), "--body", "日文")
	wantSame(t, before, snapshot(t, library))
}

func TestSameTopicWithoutSeenVersionIsNotOverwritten(t *testing.T) {
	library := newMemory(t)
	remember(t, exitOK, preference("回覆語言", "繁體中文")...)
	out := remember(t, exitNeedsConfirm, preference("回覆語言", "英文")...)
	wantContains(t, out, "同主題已有內容", "繁體中文", "英文")
	if e := only(t, stored(t, library, "active")); e.Body != "繁體中文" {
		t.Errorf("既有內容被改變：%+v", e)
	}
	decide(t, exitOK, out, "採用")
	if e := only(t, stored(t, library, "active")); e.Body != "英文" {
		t.Errorf("採用後只應有新值：%+v", e)
	}

	// 不同情境可有不同偏好，各自保存。
	remember(t, exitOK, "--basis", "requested", "--kind", "preference", "--scope", "domain:email", "--title", "回覆語言", "--body", "日文")
	if entries := stored(t, library, "active"); len(entries) != 2 {
		t.Errorf("不同情境應並存：%+v", entries)
	}
}

func TestConcurrentCorrectionsKeepEverySide(t *testing.T) {
	library := newMemory(t)
	remember(t, exitOK, preference("主題", "原值")...)
	e := only(t, stored(t, library, "active"))
	var wait sync.WaitGroup
	codes := make([]int, 8)
	for i := range codes {
		wait.Go(func() {
			var out bytes.Buffer
			codes[i] = run([]string{"memory-write", "--basis", "requested", "--id", e.ID, "--seen", e.Version(), "--body", fmt.Sprintf("新值 %d", i)}, &out, &out)
		})
	}
	wait.Wait()
	slices.Sort(codes)
	if codes[0] != exitOK || codes[1] != exitNeedsConfirm || codes[7] != exitNeedsConfirm {
		t.Errorf("只應有一筆成功，其餘待確認：%v", codes)
	}
	if active, pending := stored(t, library, "active"), stored(t, library, "pending"); len(active) != 1 || len(pending) != 7 {
		t.Errorf("應保留每一方：使用中 %d、待確認 %d", len(active), len(pending))
	}
}

// A14：儲存失敗時保留舊值，不回報成功。
func TestStorageFailureKeepsOldValue(t *testing.T) {
	library := newMemory(t)
	remember(t, exitOK, preference("回覆語言", "繁體中文")...)
	e := only(t, stored(t, library, "active"))
	if err := os.Chmod(library, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(library, 0o700) })
	if f, err := os.Create(filepath.Join(library, "probe")); err == nil {
		f.Close()
		t.Skip("目前帳號不受目錄權限限制")
	}
	before := snapshot(t, library)
	for _, args := range [][]string{
		{"--basis", "requested", "--id", e.ID, "--seen", e.Version(), "--body", "英文"},
		{"--basis", "requested", "--id", e.ID, "--seen", "stale", "--body", "英文"},
		preference("新主題", "內容"),
	} {
		out := remember(t, exitFailed, args...)
		wantContains(t, out, "失敗：", "本機：未保存，既有內容未變更", "遠端：本次未執行同步")
		if strings.Contains(out, "已保存") || strings.Contains(out, "已另存") {
			t.Errorf("儲存失敗卻回報成功：\n%s", out)
		}
	}
	wantSame(t, before, snapshot(t, library))
}

func TestRemoteStateIsReportedSeparately(t *testing.T) {
	library := newMemory(t)
	gitIn(t, library, "init", "-q")
	wantContains(t, remember(t, exitOK, preference("甲", "內容甲")...), "本機：已保存", "遠端：未設定遠端")
	remote := t.TempDir()
	gitIn(t, remote, "init", "-q", "--bare")
	gitIn(t, library, "remote", "add", "origin", remote)
	wantContains(t, remember(t, exitOK, preference("乙", "內容乙")...), "本機：已保存", "遠端：尚未同步")
	wantContains(t, remember(t, exitOK, preference("乙", "內容乙")...), "本機：無變化", "遠端：本次未執行同步")
	wantContains(t, remember(t, exitOK, preference("乙", "內容乙", "--private")...), filepath.Join("private", "PREFERENCES.md"), "遠端：本機限定，不同步", "注意：相同內容另存在可同步的位置")
	if refs := gitIn(t, remote, "for-each-ref"); refs != "" {
		t.Errorf("寫入不應推送：%s", refs)
	}
}

func TestRestrictedChatsCannotWriteOrSeeIsolatedEntries(t *testing.T) {
	library := newMemory(t)
	project := idIn(t, munin(t, exitOK, "project-update", "--dir", newProject(t, filepath.Join(filepath.Dir(library), "甲"), "甲")))
	scoped := []string{"--basis", "requested", "--kind", "preference", "--scope", "project:" + project, "--title", "甲偏好", "--body", "合成機密"}
	remember(t, exitOK, scoped...)
	var e memory.Entry
	for _, e = range stored(t, library, "active") {
		if e.Kind == "preference" {
			break
		}
	}
	memoryAccess(t, exitOK, "--limit", "project:"+project+"=isolated", "--limit", "account:codex/temp=read-only")
	before := snapshot(t, library)
	for _, args := range [][]string{
		scoped,
		{"--basis", "requested", "--id", e.ID, "--seen", "stale", "--body", "改寫"},
		append([]string{"--account", "codex/temp"}, preference("一般", "內容")...),
	} {
		out := remember(t, exitFailed, args...)
		wantContains(t, out, "受限：", "本機：未保存")
		if strings.Contains(out, "合成機密") {
			t.Errorf("受限結果洩露內容：\n%s", out)
		}
	}
	wantSame(t, before, snapshot(t, library))
	remember(t, exitUsage, "--basis", "requested", "--kind", "preference", "--scope", "project:p-0000000000000000", "--title", "不明", "--body", "內容", "--project", "none", "--account", "codex/work")
}

func TestUnsafeContentIsRejected(t *testing.T) {
	library := newMemory(t)
	before := snapshot(t, library)
	path := filepath.Join(filepath.Dir(library), "work")
	for _, args := range [][]string{
		preference("登入", "password: synthetic-secret"),
		preference("登入", "synthetic ghp_abcdefghijklmnop1234", "--private"),
		preference("位置", "專案在 "+path),
		preference("結構", "一\n## 二"),
		preference("範圍", "內容", "--scope", "domain:x"),
		{"--basis", "requested", "--kind", "preference", "--title", "沒有範圍", "--body", "內容"},
		{"--basis", "requested", "--kind", "lesson", "--scope", "global", "--title", "沒有原因", "--body", "內容", "--level", "yellow"},
	} {
		remember(t, exitUsage, args...)
	}
	wantSame(t, before, snapshot(t, library))
	remember(t, exitOK, preference("位置", "專案在 "+path, "--private")...)
}

func TestIsolatedProposalsAreNotListedOrDecided(t *testing.T) {
	library := newMemory(t)
	project := idIn(t, munin(t, exitOK, "project-update", "--dir", newProject(t, filepath.Join(filepath.Dir(library), "甲"), "甲")))
	scoped := []string{"--basis", "requested", "--kind", "decision", "--scope", "project:" + project, "--title", "甲決策"}
	remember(t, exitOK, append(scoped, "--body", "舊機密")...)
	out := remember(t, exitNeedsConfirm, append(scoped, "--body", "新機密")...)
	memoryAccess(t, exitOK, "--limit", "project:"+project+"=isolated")
	before := snapshot(t, library)
	list := munin(t, exitOK, "memory-pending", "--project", "none")
	wantContains(t, list, "待確認：0 項")
	wantContains(t, decide(t, exitFailed, out, "採用"), "受限：")
	wantSame(t, before, snapshot(t, library))
	memoryAccess(t, exitOK, "--limit", "project:"+project+"=read-only", "--confirm")
	wantContains(t, munin(t, exitOK, "memory-pending", "--project", "none"), "待確認：1 項", "舊機密", "新機密")
	wantContains(t, decide(t, exitFailed, out, "捨棄"), "受限：")
	wantSame(t, before, snapshot(t, library))
}

// 等級改變要改寫兩個檔案，後一步失敗時還原，不留下兩筆相同識別。
func TestFailedMoveIsUndone(t *testing.T) {
	library := newMemory(t)
	remember(t, exitOK, "--basis", "requested", "--kind", "lesson", "--scope", "global", "--title", "檢查", "--body", "操作前先備份。", "--level", "yellow", "--reason", "合成原因")
	e := only(t, stored(t, library, "active"))
	old := filepath.Join(library, "lessons", "yellow")
	if err := os.Chmod(old, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(old, 0o700) })
	if f, err := os.Create(filepath.Join(old, "probe")); err == nil {
		f.Close()
		t.Skip("目前帳號不受目錄權限限制")
	}
	wantContains(t, remember(t, exitFailed, "--basis", "requested", "--id", e.ID, "--seen", e.Version(), "--level", "orange"), "失敗：", "本機：未保存")
	if got := only(t, stored(t, library, "active")); got.Version() != e.Version() {
		t.Errorf("失敗後應保留原內容：%+v", got)
	}
}

// --- Review r1 的回歸測試 ---

// 依序保存兩筆，第二筆須為指定範圍。
func scopedPreference(scope, title, body string, more ...string) []string {
	return append([]string{"--basis", "requested", "--kind", "preference", "--scope", scope, "--title", title, "--body", body}, more...)
}

func bodies(entries []memory.Entry) []string {
	var list []string
	for _, e := range entries {
		list = append(list, e.Body)
	}
	slices.Sort(list)
	return list
}

// F1、B06：較廣範圍的同值內容不能遮蔽同範圍的現值。
func TestWiderDuplicateDoesNotHideNarrowerValue(t *testing.T) {
	library := newMemory(t)
	remember(t, exitOK, scopedPreference("global", "回覆語言", "中文")...)
	wantContains(t, remember(t, exitOK, scopedPreference("domain:docs", "回覆語言", "中文")...), "本機：無變化")
	remember(t, exitOK, scopedPreference("domain:email", "回覆語言", "英文")...)
	out := remember(t, exitNeedsConfirm, scopedPreference("domain:email", "回覆語言", "中文")...)
	wantContains(t, out, "同主題已有內容", "英文", "中文")
	decide(t, exitOK, out, "採用")
	if got := bodies(stored(t, library, "active")); !slices.Equal(got, []string{"中文", "中文"}) {
		t.Errorf("採用後不應留下舊值：%v", got)
	}
	// 更窄的範圍若另有不同的較廣現值，也不能只憑全域相同就略過。
	remember(t, exitOK, scopedPreference("domain:chat", "回覆語言", "日文")...)
	wantContains(t, remember(t, exitOK, scopedPreference("domain:chat", "回覆語言", "中文", "--scope", "ai:codex")...), "本機：已保存")
}

// F2：可見內容不同就不是重複，沒有加入的來源要告知。
func TestUnchangedMeansVisiblyIdentical(t *testing.T) {
	library := newMemory(t)
	lesson := func(reason string, more ...string) []string {
		return append([]string{"--basis", "requested", "--kind", "lesson", "--scope", "global", "--title", "備份", "--body", "先備份。", "--level", "yellow", "--reason", reason}, more...)
	}
	remember(t, exitOK, lesson("舊原因")...)
	onDay(t, "2026-01-06") // 沒有指明日期時，預設日期不同不算變更
	wantContains(t, remember(t, exitOK, lesson("舊原因")...), "本機：無變化")
	wantContains(t, remember(t, exitOK, lesson("舊原因", "--source", "chat:s1")...), "本機：無變化", "注意：", "chat:s1")
	wantContains(t, remember(t, exitNeedsConfirm, lesson("新原因")...), "舊原因", "新原因")
	remember(t, exitNeedsConfirm, lesson("舊原因", "--time", "2025-12-01")...)
	remember(t, exitOK, preference("分支前綴", "Feature/")...)
	wantContains(t, remember(t, exitNeedsConfirm, preference("分支前綴", "feature/")...), "Feature/", "feature/")
	if got := len(stored(t, library, "pending")); got != 3 {
		t.Errorf("三次衝突都應保留新內容，實際 %d", got)
	}
}

// F3：可同步與本機限定的同主題矛盾值，不能不提示就並存。
func TestPrivateAndSharedValuesDoNotSilentlyDisagree(t *testing.T) {
	for _, first := range [][]string{nil, {"--private"}} {
		second := []string{"--private"}
		if first != nil {
			second = nil
		}
		library := newMemory(t)
		remember(t, exitOK, preference("縮排", "兩格", first...)...)
		before := snapshot(t, library)
		wantContains(t, remember(t, exitNeedsConfirm, preference("縮排", "四格", second...)...), "另一個保存位置", "兩格", "四格")
		wantSame(t, before, snapshot(t, library))
		wantContains(t, remember(t, exitOK, preference("縮排", "四格", append(second, "--confirm")...)...), "本機：已保存", "注意：", "本機限定的內容在這台電腦優先")
		wantContains(t, remember(t, exitOK, preference("縮排", "兩格", first...)...), "本機：無變化", "本機限定的內容在這台電腦優先")
		private := second != nil
		shared, _ := os.ReadFile(filepath.Join(library, "PREFERENCES.md"))
		if private == strings.Contains(string(shared), "四格") {
			t.Errorf("內容寫到錯誤的位置：\n%s", shared)
		}
	}
}

// F4、B05：改標題或採用候選都不能產生兩筆同主題的有效內容。
func TestRenameOntoExistingTopicIsRefused(t *testing.T) {
	library := newMemory(t)
	remember(t, exitOK, preference("甲", "值甲")...)
	remember(t, exitOK, preference("乙", "值乙")...)
	e := stored(t, library, "active")[1]
	before := snapshot(t, library)
	for _, more := range [][]string{nil, {"--confirm"}} {
		out := remember(t, exitUsage, append([]string{"--basis", "requested", "--id", e.ID, "--seen", e.Version(), "--title", "甲"}, more...)...)
		wantContains(t, out, "同主題", stored(t, library, "active")[0].ID)
	}
	wantSame(t, before, snapshot(t, library))
	remember(t, exitOK, "--basis", "requested", "--id", e.ID, "--seen", e.Version(), "--title", "丙")

	out := remember(t, exitNeedsConfirm, "--basis", "requested", "--id", e.ID, "--seen", "stale", "--title", "甲")
	before = snapshot(t, library)
	decide(t, exitUsage, out, "採用")
	wantSame(t, before, snapshot(t, library))
}

// F5：空白例外表示清空，不存入空字串。
func TestBlankExceptionClearsExceptions(t *testing.T) {
	library := newMemory(t)
	remember(t, exitOK, "--basis", "requested", "--kind", "lesson", "--scope", "global", "--title", "部署", "--body", "先通知。", "--level", "yellow", "--reason", "合成", "--exception", "週末", "--exception", " ")
	e := only(t, stored(t, library, "active"))
	if !slices.Equal(e.Exceptions, []string{"週末"}) {
		t.Errorf("不應存入空白例外：%q", e.Exceptions)
	}
	remember(t, exitOK, "--basis", "requested", "--id", e.ID, "--seen", e.Version(), "--exception", "")
	if e = only(t, stored(t, library, "active")); len(e.Exceptions) != 0 {
		t.Errorf("例外應已清空：%q", e.Exceptions)
	}
}

// B01：跨檔搬移失敗時，目的檔原有的候選也要保留。
func TestFailedMoveKeepsProposals(t *testing.T) {
	library := newMemory(t)
	munin(t, exitOK, "memory-policy", "--density", "balanced")
	lesson := []string{"--basis", "requested", "--kind", "lesson", "--scope", "global", "--title", "檢查", "--body", "先備份。", "--reason", "合成原因", "--level"}
	remember(t, exitNeedsConfirm, append(lesson, "red")...)
	path := filepath.Join(library, "lessons", "red", "global.md")
	data, _ := os.ReadFile(path)
	write(t, path, string(data))
	remember(t, exitOK, append(lesson, "yellow")...)
	e, proposal := only(t, stored(t, library, "active")), only(t, stored(t, library, "pending"))
	yellow := filepath.Join(library, "lessons", "yellow")
	if err := os.Chmod(yellow, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(yellow, 0o700) })
	if f, err := os.Create(filepath.Join(yellow, "probe")); err == nil {
		f.Close()
		t.Skip("目前帳號不受目錄權限限制")
	}
	raise := []string{"--basis", "requested", "--id", e.ID, "--seen", e.Version(), "--level", "red", "--confirm"}
	remember(t, exitFailed, raise...)
	if a, p := only(t, stored(t, library, "active")), only(t, stored(t, library, "pending")); a.Version() != e.Version() || p.Version() != proposal.Version() {
		t.Errorf("失敗後雙方都應保留：%+v\n%+v", a, p)
	}
	// 排除問題後重試成功，已有結論的候選才移除。
	os.Chmod(yellow, 0o700)
	remember(t, exitOK, raise...)
	if a := only(t, stored(t, library, "active")); a.Level != "red" || len(stored(t, library, "pending")) != 0 {
		t.Errorf("重試結果不符：%+v", a)
	}
}

// B02：庫內連結不能帶入記憶庫以外的內容。
func TestLinkedFilesOutsideLibraryAreNotRead(t *testing.T) {
	library := newMemory(t)
	munin(t, exitOK, "memory-policy", "--density", "balanced")
	remember(t, exitNeedsConfirm, "--basis", "inferred", "--kind", "decision", "--scope", "global", "--title", "庫外", "--body", "outside-data")
	pending := only(t, stored(t, library, "pending"))
	inside, outside := filepath.Join(library, "decisions", "global.md"), filepath.Join(t.TempDir(), "outside.md")
	if err := os.Rename(inside, outside); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(library, "alias.md")); err != nil {
		t.Skip("無法建立符號連結")
	}
	out := munin(t, exitOK, "memory-pending")
	if strings.Contains(out, "outside-data") || !strings.Contains(out, "待確認：0 項") {
		t.Errorf("讀到記憶庫以外的內容：\n%s", out)
	}
	out = munin(t, exitUsage, "memory-pending", "--id", pending.ID, "--seen", pending.Version(), "--accept")
	wantContains(t, out, "找不到條目", "alias.md")

	// 指向庫內的連結仍可使用，且同一檔案只讀一次。
	remember(t, exitOK, preference("甲", "值甲")...)
	real := filepath.Join(library, "preferences", "main.md")
	os.MkdirAll(filepath.Dir(real), 0o700)
	os.Rename(filepath.Join(library, "PREFERENCES.md"), real)
	os.Symlink(real, filepath.Join(library, "PREFERENCES.md"))
	wantContains(t, remember(t, exitOK, preference("甲", "值甲")...), "本機：無變化")
}

// B03：憑證規則由標示詞、分隔方式、值的形態與欄位組合驗證，規則見 docs/memory-write.md。
// 每一種組合都不得保存，也不得把值輸出到命令結果。
func TestLabelledCredentialsAreNeverSavedOrShown(t *testing.T) {
	labels := []string{
		"password", "PASSWORD", "Passwd", "passphrase", "pass code", "pwd", "PIN", "OTP", "secret", "client_secret", "DB_PASSWORD", "dbPassword",
		"token", "access tokens", "API key", "api_key", "private-key", "credentials", "recovery code", "verification code", "session id", "cookie", "Authorization", "ｐａｓｓｗｏｒｄ", "pass\u200bword",
		"密碼", "密码", "登入密碼", "口令", "帳密", "驗證碼", "验证码", "授權碼", "復原碼", "金鑰", "私鑰", "密钥", "權杖", "令牌", "憑證", "存取代碼", "PIN 碼",
	}
	assignments := []string{"=", ":", "：", "＝", " = ", " : ", ":\n", "=>", " -> ", "→", "\": \"", "**：", "` = `", "（正式環境）：", " 2: ", " := "}
	others := []string{" ", "", "\n", " | ", "是", " is ", "為", "設為", "「", "(", "，", " - ", "/", "_prod=", "管理員："} // 不是明確指定，至少須待確認
	values := []string{"7", "123", "hunter", "Zx9!qw", "１２３４５６", "合成測試", "合成測試123456", "「四五六」", "'q w e'", "日本語パス", "ñandú", "🔑🔑"}

	library := newMemory(t)
	before := snapshot(t, library)
	check := func(text, value string, codes ...int) {
		t.Helper()
		var out bytes.Buffer
		code := run(append([]string{"memory-write"}, preference("登入", text)...), &out, &out)
		if !slices.Contains(codes, code) {
			t.Errorf("%q 結束碼 %d，預期 %v", text, code, codes)
		}
		if len(value) > 1 && strings.Contains(out.String(), value) {
			t.Errorf("%q 的值出現在輸出：\n%s", text, out.String())
		}
	}
	for _, label := range labels {
		for _, value := range values {
			for _, separator := range assignments {
				check("測試機 "+label+separator+value, value, exitUsage)
			}
			for _, separator := range others {
				if separator == "" && (label == "PIN" || label == "OTP") && regexp.MustCompile(`^[A-Za-z]`).MatchString(value) {
					continue // 短詞與英文字母相連時無法與一般單字區分，列為不涵蓋
				}
				check("測試機 "+label+separator+value, value, exitNeedsConfirm, exitUsage)
			}
		}
	}
	for _, text := range []string{"密碼是 123456", "password is a1", "密碼為「四五六」"} { // 以文字連接且值含數字或引號
		check(text, "", exitUsage)
	}
	for _, text := range []string{"pass: abc", "key = abc", "auth: abc", "code: 482913", "代碼：482913", "loginPin: 1234", "userKey=abc"} { // 意義不明的標示詞
		check(text, "", exitNeedsConfirm)
	}
	for _, text := range []string{
		// 拆開字面值，發行檢查才不會把這份測試判為含憑證。
		"-----BEGIN " + "OPENSSH PRIVATE KEY-----", "ghp_abcdefghijklmnop1234", "sk-abcdefghijklmnop1234", "AKIA" + "ABCDEFGHIJKLMNOP", "eyJhbGciOiJIUzI1NiJ9.e30.x", "https://user:pw@example.invalid/x",
	} { // 沒有標示詞的固定格式
		check(text, text, exitUsage)
	}
	if t.Failed() {
		t.FailNow()
	}
	wantSame(t, before, snapshot(t, library))

	// 不含標示詞的內容照常保存。
	for i, text := range []string{"使用繁體中文回覆。", "VS Code：深色主題", "Tests must pass before commit", "快捷鍵 Ctrl+K", "字型大小：14", "main 分支"} {
		remember(t, exitOK, preference(fmt.Sprintf("一般說明 %d", i), text)...)
	}
}

// 每個欄位、每條寫入路徑與錯誤訊息都用同一套規則。
func TestCredentialRuleCoversEveryFieldAndPath(t *testing.T) {
	library := newMemory(t)
	munin(t, exitOK, "memory-policy", "--density", "balanced")
	lesson := func(more ...string) []string {
		return append([]string{"--basis", "requested", "--kind", "lesson", "--scope", "global", "--title", "檢查", "--body", "先備份。", "--level", "yellow", "--reason", "合成"}, more...)
	}
	remember(t, exitOK, lesson()...)
	e := only(t, stored(t, library, "active"))
	correct := []string{"--basis", "requested", "--id", e.ID, "--seen", e.Version()}
	before := snapshot(t, library)
	const secret = "synthetic-value"
	for _, field := range []string{"--title", "--body", "--reason", "--exception", "--source", "--scope", "--time", "--id", "--seen", "--kind", "--level", "--basis"} {
		for _, text := range []string{"chat:password=" + secret, "password=" + secret, "chat:密碼 " + secret} {
			for _, base := range [][]string{lesson(), correct, append(slices.Clone(correct), "--seen", "stale"), {}} {
				var out bytes.Buffer
				code := run(append(append([]string{"memory-write"}, base...), field, text), &out, &out)
				if code != exitUsage && code != exitNeedsConfirm || strings.Contains(out.String(), secret) {
					t.Errorf("%s %q 結束碼 %d：\n%s", field, text, code, out.String())
				}
			}
		}
	}
	for _, args := range [][]string{
		{"memory-pending", "--id", "password=" + secret, "--seen", "x", "--discard"},
		{"memory-policy", "--strategy", "password=" + secret},
		{"memory-policy", "--density", "password=" + secret},
		{"memory-write", "--confirm=password=" + secret},
		{"memory-write", "--password=" + secret},
	} {
		if out := munin(t, exitUsage, args...); strings.Contains(out, secret) {
			t.Errorf("%v 輸出了憑證：\n%s", args, out)
		}
	}
	if out := munin(t, exitFailed, "memory-policy", "--strategy", "auto", "--layer", "password="+secret); strings.Contains(out, secret) {
		t.Errorf("輸出了憑證：\n%s", out)
	}
	// 標題是標示詞、正文是值。
	remember(t, exitNeedsConfirm, preference("密碼", secret)...)
	wantSame(t, before, snapshot(t, library))
}

// 無法判斷的內容由使用者決定，--confirm 不等於確認不是憑證，明確的憑證則不能放行。
func TestUncertainCredentialsNeedTheirOwnConfirmation(t *testing.T) {
	library := newMemory(t)
	note := preference("登入方式", "密碼一律存在密碼管理員")
	before := snapshot(t, library)
	out := remember(t, exitNeedsConfirm, append(note, "--confirm")...)
	wantContains(t, out, "無法確認", "--not-secret", "本機：未保存")
	remember(t, exitUsage, preference("登入方式", "密碼：123", "--not-secret", "--confirm")...)
	wantSame(t, before, snapshot(t, library))
	wantContains(t, remember(t, exitOK, append(note, "--not-secret")...), "本機：已保存", "密碼一律存在密碼管理員")
}

// 手動改檔後才出現的憑證，列出、比對與採用時都不輸出，也不能成為有效內容，但可以捨棄。
func TestHandEditedCredentialsAreHiddenAndNotAccepted(t *testing.T) {
	for _, text := range []string{"password: synthetic-value", "密碼 synthetic-value"} {
		library := newMemory(t)
		munin(t, exitOK, "memory-policy", "--density", "balanced")
		remember(t, exitNeedsConfirm, "--basis", "inferred", "--kind", "preference", "--scope", "global", "--title", "候選", "--body", "合成候選")
		path := filepath.Join(library, "PREFERENCES.md")
		data, _ := os.ReadFile(path)
		write(t, path, strings.Replace(string(data), "合成候選", text, 1))
		before := snapshot(t, library)
		list := munin(t, exitOK, "memory-pending")
		wantContains(t, list, "待確認：1 項", "未顯示", only(t, stored(t, library, "pending")).ID)
		out := list + decide(t, map[bool]int{true: exitUsage, false: exitNeedsConfirm}[strings.Contains(text, ":")], list, "採用")
		out += remember(t, exitOK, preference("其他", "內容")...)
		remember(t, exitOK, preference("候選", "新值")...)
		out += munin(t, exitOK, "memory-pending")
		if strings.Contains(out, "synthetic-value") {
			t.Errorf("輸出了憑證：\n%s", out)
		}
		write(t, path, before["PREFERENCES.md"])
		decide(t, exitOK, list, "捨棄")
	}
}

// B09：重複內容的來源提示不輸出憑證。
func TestDuplicateSourceNoteHidesCredentials(t *testing.T) {
	library := newMemory(t)
	remember(t, exitOK, preference("e", "ok")...)
	before := snapshot(t, library)
	if out := remember(t, exitUsage, preference("e", "ok", "--source", "chat:password=synthetic-secret")...); strings.Contains(out, "synthetic-secret") {
		t.Errorf("輸出了憑證：\n%s", out)
	}
	wantSame(t, before, snapshot(t, library))
	wantContains(t, remember(t, exitOK, preference("e", "ok", "--source", "chat:s2")...), "chat:s2")
}

// B10：採用或直接保存一筆後，來源未被涵蓋的其他候選要留到決定為止。
func TestAcceptingKeepsProposalsWithOtherSources(t *testing.T) {
	library := newMemory(t)
	munin(t, exitOK, "memory-policy", "--density", "balanced")
	draft := func(source string) string {
		return remember(t, exitNeedsConfirm, "--basis", "inferred", "--kind", "preference", "--scope", "global", "--title", "note", "--body", "hello", "--source", source)
	}
	first := draft("chat:one")
	draft("chat:two")
	draft("user:interview") // 自訂識別不是只記日期的預設來源
	decide(t, exitOK, first, "採用")
	left := stored(t, library, "pending")
	if len(left) != 2 {
		t.Fatalf("應留下兩筆未決候選：%+v", left)
	}
	for range left {
		decide(t, exitOK, munin(t, exitOK, "memory-pending"), "採用")
	}
	e := only(t, stored(t, library, "active"))
	for _, source := range []string{"chat:one", "chat:two", "user:interview"} {
		if !slices.Contains(e.Sources, source) {
			t.Errorf("來源 %s 遺失：%v", source, e.Sources)
		}
	}
	if len(stored(t, library, "pending")) != 0 {
		t.Error("全部採用後不應留下候選")
	}
}

// B04：只追加來源也是變更，須依策略與紅燈規則確認。
func TestSourceOnlyChangeFollowsPolicy(t *testing.T) {
	library := newMemory(t)
	remember(t, exitOK, "--basis", "requested", "--confirm", "--kind", "lesson", "--scope", "global", "--title", "禁止", "--body", "先備份。", "--level", "red", "--reason", "合成")
	remember(t, exitOK, preference("甲", "值甲")...)
	red := only(t, slices.DeleteFunc(stored(t, library, "active"), func(e memory.Entry) bool { return e.Kind != "lesson" }))
	normal := only(t, slices.DeleteFunc(stored(t, library, "active"), func(e memory.Entry) bool { return e.Kind == "lesson" }))
	munin(t, exitOK, "memory-policy", "--strategy", "manual")
	before := snapshot(t, library)
	source := func(e memory.Entry, basis string, more ...string) []string {
		return append([]string{"--basis", basis, "--id", e.ID, "--seen", e.Version(), "--source", "chat:unverified"}, more...)
	}
	remember(t, exitNeedsConfirm, source(red, "inferred")...)
	remember(t, exitNeedsConfirm, source(red, "requested")...)
	remember(t, exitNeedsConfirm, source(normal, "confirmed")...)
	wantSame(t, before, snapshot(t, library))
	remember(t, exitOK, source(normal, "requested")...)
	remember(t, exitOK, source(red, "requested", "--confirm")...)

	// 只有來源不同的候選也要保留到決定為止。
	munin(t, exitOK, "memory-policy", "--density", "balanced")
	normal = only(t, slices.DeleteFunc(stored(t, library, "active"), func(e memory.Entry) bool { return e.Kind == "lesson" }))
	add := func(source string) string {
		return remember(t, exitNeedsConfirm, "--basis", "confirmed", "--id", normal.ID, "--seen", normal.Version(), "--source", source)
	}
	out := add("chat:one")
	add("chat:two")
	if got := len(stored(t, library, "pending")); got != 2 {
		t.Errorf("來源不同的候選應分別保留，實際 %d", got)
	}
	decide(t, exitOK, out, "採用")
	if pending := only(t, stored(t, library, "pending")); !slices.Contains(pending.Sources, "chat:two") {
		t.Errorf("尚未決定的來源遺失：%+v", pending)
	}
}

// B07：專案進度只併入同範圍的有效摘要。
func TestProjectProgressIsNotAddedToOtherDailyEntries(t *testing.T) {
	library := newMemory(t)
	project := newProject(t, filepath.Join(filepath.Dir(library), "甲"), "甲")
	id := idIn(t, munin(t, exitOK, "project-update", "--dir", project))
	munin(t, exitOK, "memory-policy", "--density", "balanced")
	draft := remember(t, exitNeedsConfirm, "--basis", "inferred", "--kind", "daily", "--scope", "project:"+id, "--title", "草稿", "--body", "draft")
	remember(t, exitOK, "--basis", "handoff", "--kind", "daily", "--scope", "project:"+id, "--scope", "domain:docs", "--title", "文件", "--body", "docs")
	munin(t, exitOK, "project-update", "--dir", project, "--progress", "done", "--seen", seen(t, project))
	if p := only(t, stored(t, library, "pending")); p.Body != "draft" {
		t.Errorf("進度被加到候選：%+v", p)
	}
	decide(t, exitOK, draft, "捨棄")
	var daily []memory.Entry
	for _, e := range stored(t, library, "active") {
		if e.Kind == "daily" {
			daily = append(daily, e)
		}
	}
	if got := bodies(daily); !slices.Equal(got, []string{"- done", "docs"}) {
		t.Errorf("捨棄候選後進度應完整保留：%q", got)
	}
}

// B08：每日摘要候選只與同一天的候選去重。
func TestDailyProposalsAreKeptPerDay(t *testing.T) {
	library := newMemory(t)
	munin(t, exitOK, "memory-policy", "--density", "balanced")
	draft := []string{"--basis", "inferred", "--kind", "daily", "--scope", "global", "--title", "草稿", "--body", "同一句"}
	remember(t, exitNeedsConfirm, draft...)
	onDay(t, "2026-01-06")
	wantContains(t, remember(t, exitNeedsConfirm, draft...), filepath.Join("daily", "2026-01-06.md"))
	remember(t, exitNeedsConfirm, draft...)
	files := snapshot(t, library)
	if len(stored(t, library, "pending")) != 2 || files["daily/2026-01-05.md"] == "" || files["daily/2026-01-06.md"] == "" {
		t.Errorf("兩天應各有一筆候選：%v", names(files))
	}
}

// 只記錄記憶庫位置、尚未啟用 Memory 時，記憶功能不可用。
func TestWritesNeedMemoryEnabled(t *testing.T) {
	library := newMemory(t)
	write(t, filepath.Join(filepath.Dir(library), ".munin", "config.json"), fmt.Sprintf(`{"data_root": %q}`, library))
	before := snapshot(t, library)
	wantContains(t, remember(t, exitFailed, preference("甲", "值甲")...), "尚未啟用 Memory", "本機：未保存")
	wantContains(t, munin(t, exitFailed, "memory-pending"), "尚未啟用 Memory")
	wantContains(t, munin(t, exitFailed, "memory-policy", "--strategy", "auto"), "尚未啟用 Memory")
	wantSame(t, before, snapshot(t, library))
}

// --- 拒絕與待確認的界線，見 docs/memory-write.md 的「憑證規則」 ---

const bearer = "Bearer abcdefghijklmnop1234"

// replaceBody 模擬使用者直接改檔，回傳改完後的那一筆。
func replaceBody(t *testing.T, library, path, from, to string) {
	t.Helper()
	path = filepath.Join(library, path)
	data, err := os.ReadFile(path)
	if err != nil || strings.Count(string(data), from) != 1 {
		t.Fatalf("%s 應只有一處 %q：%v", path, from, err)
	}
	write(t, path, strings.Replace(string(data), from, to, 1))
}

// B11：一律拒絕的內容在每條路徑都不能以任何旗標放行、另存或輸出，包含既有內容與候選。
func TestNoFlagReleasesExplicitCredentials(t *testing.T) {
	flags := []string{"--not-secret", "--confirm"}
	for _, secret := range []string{
		bearer, "bearer Zx9!qw", "密碼：hunter", "token=合成測試", "secret → hunter", "密碼是 abc123", "PIN is 「四五」", "-----BEGIN " + "PRIVATE KEY-----",
		"ghp_abcdefghijklmnop1234", "eyJhbGciOiJIUzI1NiJ9.e30.x", "https://user:pw@example.invalid/x",
	} {
		library := newMemory(t)
		munin(t, exitOK, "memory-policy", "--density", "balanced")
		remember(t, exitOK, preference("甲", "原值甲")...)
		old := only(t, stored(t, library, "active"))
		reject := func(args ...string) {
			t.Helper()
			before := snapshot(t, library)
			var out bytes.Buffer
			if code := run(args, &out, &out); code != exitUsage {
				t.Errorf("%q %v 結束碼 %d，預期 %d", secret, args, code, exitUsage)
			}
			wantContains(t, out.String(), "任何參數都不能放行")
			if strings.Contains(out.String(), secret) {
				t.Errorf("%q 出現在輸出：\n%s", secret, out.String())
			}
			wantSame(t, before, snapshot(t, library))
		}
		correct := func(version string, more ...string) []string {
			return slices.Concat([]string{"memory-write", "--basis", "requested", "--id", old.ID, "--seen", version}, more, flags)
		}
		reject(slices.Concat([]string{"memory-write"}, preference("乙", secret), flags)...)
		reject(correct(old.Version(), "--body", secret)...)

		// 既有內容被手動改成憑證後，只更正標題，不論版本是否相符。
		replaceBody(t, library, "PREFERENCES.md", "原值甲", secret)
		now := only(t, stored(t, library, "active"))
		reject(correct(old.Version(), "--title", "控制回覆 tokens")...)
		reject(correct(now.Version(), "--title", "控制回覆 tokens")...)
		// 訊息提供的做法可行：以新內容取代含憑證的欄位。PEM 的範圍到檔案結尾，只能由使用者開啟檔案移除整段。
		pem := strings.HasPrefix(secret, "-----BEGIN")
		if pem {
			before := snapshot(t, library)
			wantContains(t, remember(t, exitFailed, correct(now.Version(), "--body", "新值甲")[1:]...), "移除整個 PEM 區塊")
			wantSame(t, before, snapshot(t, library))
			replaceBody(t, library, "PREFERENCES.md", secret, "原值甲")
			now = only(t, stored(t, library, "active"))
		}
		remember(t, exitOK, correct(now.Version(), "--body", "新值甲")[1:]...)

		// 候選被手動改成憑證。
		remember(t, exitNeedsConfirm, "--basis", "inferred", "--kind", "preference", "--scope", "global", "--title", "丙", "--body", "候選丙")
		replaceBody(t, library, "PREFERENCES.md", "候選丙", secret)
		p := only(t, stored(t, library, "pending"))
		show := []string{"memory-pending", "--id", p.ID, "--seen", p.Version(), "--not-secret"}
		reject(append(slices.Clone(show), "--accept")...)
		out := munin(t, exitOK, show...) + munin(t, exitOK, "memory-pending")
		wantContains(t, out, "未顯示", "任何參數都不能放行")
		if strings.Contains(out, secret) {
			t.Errorf("候選中的憑證出現在輸出：\n%s", out)
		}
		if pem {
			munin(t, exitFailed, "memory-pending", "--id", p.ID, "--seen", p.Version(), "--discard")
			replaceBody(t, library, "PREFERENCES.md", secret, "候選丙")
			p = only(t, stored(t, library, "pending"))
		}
		munin(t, exitOK, "memory-pending", "--id", p.ID, "--seen", p.Version(), "--discard")
	}
}

// B11：--not-secret 只對使用者看過的版本有效，沒看過的既有內容不輸出也不另存。
func TestNotSecretCoversOnlyReviewedContent(t *testing.T) {
	library := newMemory(t)
	remember(t, exitOK, preference("甲", "原值")...)
	old := only(t, stored(t, library, "active"))
	replaceBody(t, library, "PREFERENCES.md", "原值", "密碼 synthetic-value")
	current := only(t, stored(t, library, "active"))
	before := snapshot(t, library)
	title := func(version string, more ...string) []string {
		return append([]string{"--basis", "requested", "--id", old.ID, "--seen", version, "--title", "控制回覆 tokens"}, more...)
	}
	for _, more := range [][]string{nil, {"--not-secret"}, {"--not-secret", "--confirm"}} {
		out := remember(t, exitNeedsConfirm, title(old.Version(), more...)...)
		wantContains(t, out, "「密碼」", "--seen "+current.Version(), "--not-secret", "本機：未保存")
		if strings.Contains(out, "synthetic-value") {
			t.Errorf("輸出了使用者沒看過的內容：\n%s", out)
		}
	}
	// 版本相符時，一次指出輸入與既有內容的標示詞，確認的範圍才完整。
	wantContains(t, remember(t, exitNeedsConfirm, title(current.Version())...), "「token」", "「密碼」", old.ID)
	wantSame(t, before, snapshot(t, library))
	remember(t, exitOK, title(current.Version(), "--not-secret")...)

	// 衝突仍保留雙方。沒看過的現值不顯示，輸出的查看命令可行，且只對當時的版本有效。
	out := remember(t, exitNeedsConfirm, preference("控制回覆 tokens", "新值 300", "--not-secret")...)
	wantContains(t, out, "新值 300", "未顯示", "「密碼」")
	if strings.Contains(out, "synthetic-value") {
		t.Errorf("輸出了使用者沒看過的現值：\n%s", out)
	}
	wantContains(t, decide(t, exitOK, out, "查看"), "新值 300", "synthetic-value")
	replaceBody(t, library, "PREFERENCES.md", "密碼 synthetic-value", "密碼 changed-value")
	for _, choice := range []string{"查看", "採用"} {
		code := map[string]int{"查看": exitOK, "採用": exitNeedsConfirm}[choice]
		if again := decide(t, code, strings.ReplaceAll(out, " --accept", " --not-secret --accept"), choice); strings.Contains(again, "changed-value") {
			t.Errorf("%s輸出了新改動的內容：\n%s", choice, again)
		}
	}
	munin(t, exitUsage, "memory-pending", "--not-secret")
}

// F6：拒絕的訊息指出觸發原因，照著改寫後會進入待確認，再以 --not-secret 保存。
func TestRefusalAdviceWorks(t *testing.T) {
	newMemory(t)
	for i, label := range []string{"password", "secret", "Token", "API key", "session id", "cookie", "PIN", "密碼", "驗證碼", "憑證", "存取代碼", "权杖"} {
		for _, link := range []string{"：", " = ", "→", "是", " 為 ", " is "} {
			out := remember(t, exitUsage, preference("用量", label+link+"300 以內", "--not-secret")...)
			wantContains(t, out, "「"+label+"」", "任何參數都不能放行", "冒號、等號、箭頭", "是、為、is", "--not-secret")
		}
		title, text := fmt.Sprintf("用量 %d", i), label+" 300 以內"
		wantContains(t, remember(t, exitNeedsConfirm, preference(title, text)...), "「"+label+"」", "--not-secret")
		wantContains(t, remember(t, exitOK, preference(title, text, "--not-secret")...), text)
	}
	// 固定格式無法改寫，訊息不提供改寫建議。
	for _, text := range []string{bearer, "Bearer: abc123", "bearer 是 500", "Bearer = `abcdefghijklmnop`", "ghp_abcdefghijklmnop1234"} {
		if out := remember(t, exitUsage, preference("用量", text)...); strings.Contains(out, "冒號") || !strings.Contains(out, "移除") {
			t.Errorf("固定格式的建議不適用：\n%s", out)
		}
	}
	// 拿掉 Bearer 後面的符號若不成為固定格式，仍可改寫。
	wantContains(t, remember(t, exitUsage, preference("驗證", "Bearer：用於驗證", "--not-secret")...), "冒號")
	remember(t, exitOK, preference("驗證", "Bearer 用於驗證", "--not-secret")...)
	// 「是否」不是指定值。
	remember(t, exitOK, preference("檢查", "先確認 Cookie 是否在30天內過期", "--not-secret")...)
}

// F7：待確認時指出觸發的詞，只列標示詞，不含相鄰的值。
func TestQuestionNamesTheTrigger(t *testing.T) {
	newMemory(t)
	for text, word := range map[string]string{"hotkey: Ctrl+K": "key", "feat(auth): 說明": "auth", "Claude Code：縮排2格": "Code", "pin7 碼": "pin", "DB_PIN 7788": "PIN"} {
		out := remember(t, exitNeedsConfirm, preference("說明", text)...)
		wantContains(t, out, "「"+word+"」")
		if strings.Contains(out, "7") || strings.Contains(out, "Ctrl") {
			t.Errorf("訊息含標示詞以外的內容：\n%s", out)
		}
	}
}

// 寫入認定的現值須與讀取供應的內容一致，否則會回報已記住，對話卻讀不到。
func TestWritingAndReadingAgreeOnWhatIsCurrent(t *testing.T) {
	for _, dir := range []string{"archive", "history", "environment", ".trash"} {
		t.Run(dir, func(t *testing.T) {
			library := newMemory(t)
			remember(t, exitOK, preference("縮排", "縮排四格")...)
			old := only(t, stored(t, library, "active"))
			moved := filepath.Join(library, dir, "old.md")
			if err := os.MkdirAll(filepath.Dir(moved), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(filepath.Join(library, "PREFERENCES.md"), moved); err != nil {
				t.Fatal(err)
			}
			remember(t, exitUsage, "--basis", "requested", "--id", old.ID, "--seen", old.Version(), "--body", "縮排兩格")
			wantContains(t, remember(t, exitOK, preference("縮排", "縮排四格")...), "已保存（PREFERENCES.md）")
			wantContains(t, munin(t, exitOK, "memory-read"), "縮排四格")
		})
	}
	t.Run("封存目錄內的連結不影響原檔", func(t *testing.T) {
		library := newMemory(t)
		remember(t, exitOK, preference("縮排", "縮排四格")...)
		if err := os.MkdirAll(filepath.Join(library, "archive"), 0o700); err != nil {
			t.Fatal(err)
		}
		moved := filepath.Join(library, "z.md") // 走訪順序在 archive/ 之後
		if err := os.Rename(filepath.Join(library, "PREFERENCES.md"), moved); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(moved, filepath.Join(library, "archive", "old.md")); err != nil {
			t.Skip("無法建立符號連結")
		}
		wantContains(t, munin(t, exitOK, "memory-read"), "縮排四格")
		wantContains(t, remember(t, exitOK, preference("縮排", "縮排四格")...), "無變化")
	})
	t.Run("標題只差大小寫", func(t *testing.T) { // 希臘文字尾 sigma 轉小寫後仍與大寫不同
		newMemory(t)
		remember(t, exitOK, preference("ΟΔΟΣ", "可同步值")...)
		wantContains(t, remember(t, exitNeedsConfirm, preference("οδος", "本機值", "--private")...), "同主題")
		remember(t, exitOK, preference("οδος", "本機值", "--private", "--confirm")...)
		if out := munin(t, exitOK, "memory-read"); !strings.Contains(out, "本機值") || strings.Contains(out, "可同步值") {
			t.Errorf("本機限定的內容應優先：\n%s", out)
		}
	})
	t.Run("手動改了欄位與副檔名的大小寫", func(t *testing.T) {
		library := newMemory(t)
		remember(t, exitOK, "--basis", "requested", "--kind", "lesson", "--level", "red", "--reason", "會遺失", "--scope", "global", "--title", "不可強推", "--body", "主線不可強推", "--confirm")
		path := filepath.Join(library, "lessons", "red", "global.md")
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		edited := strings.NewReplacer(`"active"`, `"Active"`, `"red"`, `"Red"`, `"lesson"`, `"Lesson"`).Replace(string(data))
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(library, "lessons", "red", "global.MD"), edited)
		wantContains(t, munin(t, exitOK, "memory-read"), "主線不可強推")
		e := memory.ParseDocument([]byte(edited)).Entries()[0]
		// 紅燈仍須本人確認才能變更。
		remember(t, exitNeedsConfirm, "--basis", "confirmed", "--id", e.ID, "--seen", e.Version(), "--body", "可以強推")
	})
}
