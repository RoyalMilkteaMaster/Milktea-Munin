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
	wantContains(t, out, "本機：已保存（PREFERENCES.md）", "遠端：未設定遠端，未跨設備同步", "已保存，可回覆使用者")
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
	wantContains(t, out, "本機：已保存", "例行保存，不需另行通知")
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
