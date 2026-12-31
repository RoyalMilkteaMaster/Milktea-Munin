package main

import (
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"milktea-munin/environment"
	"milktea-munin/keeper"
	"milktea-munin/memory"
)

// keeperFixture 是一台啟用 Keeper 的電腦，使用替代排程與真正的維護工作。
type keeperFixture struct {
	t             *testing.T
	home, library string
	failing       bool // 預期有工作失敗
}

func newKeeperFixture(t *testing.T, tasks ...string) *keeperFixture {
	t.Helper()
	jobs := keeperJobs
	home, _ := settingsUser(t)
	keeperJobs = jobs // settingsUser 結束時還原
	memoryInit(t, exitOK)
	settings(t, exitOK, append(set("keeper.manager=this"), "--confirm")...)
	bin := t.TempDir()
	write(t, filepath.Join(bin, "codex"+filepath.Ext(exeFile())), "#!/bin/sh\nexit 9\n") // 只需找得到，ORCA 排程不由 Keeper 啟動 AI
	if err := os.Chmod(filepath.Join(bin, "codex"+filepath.Ext(exeFile())), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	settings(t, exitOK, set("keeper=on", "keeper.agent=codex", "keeper.tidy=1h", "keeper.import=1h", "keeper.tasks="+strings.Join(tasks, ","))...)
	return &keeperFixture{t: t, home: home, library: filepath.Join(home, "agents-memory")}
}

// wake 模擬下次到期的喚醒，回傳是否需要 AI。
func (f *keeperFixture) wake() bool {
	f.t.Helper()
	path := filepath.Join(f.home, ".munin", "keeper", "state.json")
	if data, err := os.ReadFile(path); err == nil {
		write(f.t, path, regexp.MustCompile(`("(?:last_run|ai_requested)": )"[^"]+"`).ReplaceAllString(string(data), `$1"2026-01-05T09:00:00Z"`))
	}
	code, out := call("keeper-run", "--scheduler", "orca") // ORCA 的預檢只回報需不需要 AI，不在這裡啟動
	if out != "" && !f.failing {
		f.t.Errorf("排程不應有輸出：%s", out)
	}
	return code == exitOK
}

func (f *keeperFixture) add(name, text string) {
	f.t.Helper()
	readFixture{library: f.library}.add(f.t, name, text)
}

func (f *keeperFixture) task(name string) keeper.TaskState {
	f.t.Helper()
	state, err := lastTask(name)
	if err != nil {
		f.t.Fatal(err)
	}
	return state
}

var tidyCode = regexp.MustCompile(`代號 ([0-9a-f]{16})`)

func codes(text string) (found []string) {
	for _, m := range tidyCode.FindAllStringSubmatch(text, -1) {
		found = append(found, m[1])
	}
	return found
}

// 新的候選才請 AI 判斷。AI 標明不需處理的不再詢問，其餘成為待決。使用者永久忽略後，換成等量的新事項仍會告知。
func TestTidyAsksOnceAboutEachItem(t *testing.T) {
	const name = memory.TidyConflicts
	f := newKeeperFixture(t, name)
	if f.wake() || f.task(name).Result != keeper.Idle {
		t.Fatalf("沒有內容時應無待辦：%+v", f.task(name))
	}
	pair := func(id int, title string) {
		f.add("PREFERENCES.md", item(id, title, "preference", `"global"`, "active", "", title+"甲"))
		f.add("PREFERENCES.md", item(id+1, title, "preference", `"global"`, "active", "", title+"乙"))
	}
	pair(1, "瀏覽器")
	pair(3, "編輯器")
	if !f.wake() {
		t.Fatal("新的候選應請 AI 判斷")
	}
	if out := munin(t, exitOK, "notices"); out != "" {
		t.Errorf("AI 判斷以前不通知：%s", out)
	}
	status := munin(t, exitOK, "keeper-status")
	wantContains(t, status, "待 AI 判斷：memory-conflicts 2 項", "瀏覽器甲", "瀏覽器乙", "編輯器甲")
	found := codes(status)
	munin(t, exitFailed, "keeper-done", "--ignore", "0000000000000000", name)
	munin(t, exitUsage, "keeper-done", "--ignore", found[0], "history-index")
	munin(t, exitOK, "keeper-done", "--ignore", found[0], name)
	status = munin(t, exitOK, "keeper-status", "--pending")
	wantContains(t, status, "待決：memory-conflicts 1 項", "由使用者決定", "編輯器甲")
	wantMissing(t, status, "瀏覽器甲", "待 AI 判斷：")
	status = munin(t, exitOK, "keeper-status")
	wantContains(t, status, "待決：memory-conflicts 1 項", "keeper-status --pending")
	wantMissing(t, status, "編輯器甲")
	wantContains(t, munin(t, exitOK, "notices"), "待決：memory-conflicts 1 項")
	if f.wake() || munin(t, exitOK, "notices") != "" {
		t.Error("沒有新的候選時不叫 AI 也不重複通知")
	}

	// 忽略一項，同時出現一項新的。
	munin(t, exitOK, "keeper-done", "--ignore", found[1], name)
	if state := f.task(name); state.Result != keeper.Done || state.Decisions != 0 {
		t.Errorf("全部忽略後應已完成：%+v", state)
	}
	preferences := filepath.Join(f.library, "PREFERENCES.md")
	write(t, preferences, strings.ReplaceAll(readFile(t, preferences), `"sources":["user:2026-01-05"]`, `"sources":["user:2026-01-05","document:synthetic"]`))
	if f.wake() || munin(t, exitOK, "notices") != "" || f.task(name).Decisions != 0 {
		t.Errorf("只補上來源時，已忽略的事項不應再詢問：%+v", f.task(name))
	}
	pair(5, "終端機")
	if !f.wake() {
		t.Fatal("新的候選應請 AI 判斷")
	}
	status = munin(t, exitOK, "keeper-status")
	wantContains(t, status, "待 AI 判斷：memory-conflicts 1 項", "終端機甲")
	wantMissing(t, status, "瀏覽器甲", "編輯器甲")
	munin(t, exitOK, "keeper-done", name)
	wantContains(t, munin(t, exitOK, "notices"), "待決：memory-conflicts 1 項")

	// 使用者封存其中一筆後，回報時由程式重新計算。
	entry := stored(t, f.library, "active")[5]
	munin(t, exitOK, "memory-archive", "--id", entry.ID, "--seen", entry.Version())
	munin(t, exitOK, "keeper-done", name)
	if state := f.task(name); state.Decisions != 0 || len(state.Items) != 0 {
		t.Errorf("處理後仍待決：%+v", state)
	}
	wantLacks(t, readFile(t, filepath.Join(f.home, ".munin", "logs", "keeper.jsonl")), "瀏覽器", "甲", found[0], f.home)
}

// 候選太多時分批判斷。AI 只取得並回報這一批，其餘不會當成已判斷，也不會消失。已判斷過的不論有多少都不重送。
func TestTidyJudgesInBatches(t *testing.T) {
	const name = memory.TidyConflicts
	f := newKeeperFixture(t, name)
	for i := range judgedAtOnce + 3 {
		title := fmt.Sprintf("主題%02d", i)
		f.add("PREFERENCES.md", item(2*i+1, title, "preference", `"global"`, "active", "", "甲"+title))
		f.add("PREFERENCES.md", item(2*i+2, title, "preference", `"global"`, "active", "", "乙"+title))
	}
	for _, want := range []int{judgedAtOnce, 3} {
		if !f.wake() {
			t.Fatal("還有候選時應請 AI 判斷")
		}
		out := munin(t, exitOK, "keeper-status") // 完整的輸出，不只是待判斷的部分
		if got, bodies := codes(out), strings.Count(out, "甲主題")+strings.Count(out, "乙主題"); len(got) != want || bodies != 2*want {
			t.Fatalf("這次交給 AI %d 項、%d 筆正文，預期 %d 項：\n%s", len(got), bodies, want, out)
		}
		munin(t, exitOK, "keeper-done", name)
	}
	if state := f.task(name); state.Result != keeper.Pending || state.Decisions != judgedAtOnce+3 {
		t.Errorf("全部判斷後應有 %d 項待決：%+v", judgedAtOnce+3, state)
	}
}

// 查詢以後才出現的候選沒有交付給 AI，回報完成時不算已判斷，之後仍交給 AI。
func TestTidySettlesOnlyWhatWasHandedOver(t *testing.T) {
	const name = memory.TidyConflicts
	f := newKeeperFixture(t, name)
	pair := func(id int, title string) {
		f.add("PREFERENCES.md", item(id, title, "preference", `"global"`, "active", "", title+"甲"))
		f.add("PREFERENCES.md", item(id+1, title, "preference", `"global"`, "active", "", title+"乙"))
	}
	pair(1, "瀏覽器")
	f.wake()
	first := codes(munin(t, exitOK, "keeper-status"))
	pair(3, "編輯器")
	out := munin(t, exitOK, "keeper-status")
	wantContains(t, out, "瀏覽器甲", "另有 1 項由之後的喚醒處理")
	wantMissing(t, out, "編輯器")
	munin(t, exitOK, "keeper-done", name)
	if state := f.task(name); state.Result != keeper.NeedsAI || !slices.Equal(state.Items, first) || state.Decisions != 1 {
		t.Fatalf("只應結算交付的一項 %v：%+v", first, state)
	}
	if !f.wake() {
		t.Fatal("沒有交付過的候選應請 AI 判斷")
	}
	out = munin(t, exitOK, "keeper-status")
	wantContains(t, out, "待 AI 判斷：memory-conflicts 1 項", "編輯器甲")
	wantMissing(t, out, "瀏覽器")
	munin(t, exitOK, "keeper-done", name)
	if state := f.task(name); state.Result != keeper.Pending || state.Decisions != 2 {
		t.Errorf("全部判斷後應待決：%+v", state)
	}
}

// 失敗的工作不列出尚未交付的一批，使用者處理看得到的舊待決時也不結算它，恢復後仍交給 AI。
func TestFailedWorkKeepsTheUndeliveredBatch(t *testing.T) {
	const name = memory.TidyConflicts
	f := newKeeperFixture(t, name)
	pair := func(id int, title string) {
		f.add("PREFERENCES.md", item(id, title, "preference", `"global"`, "active", "", title+"甲"))
		f.add("PREFERENCES.md", item(id+1, title, "preference", `"global"`, "active", "", title+"乙"))
	}
	pair(1, "瀏覽器")
	f.wake()
	munin(t, exitOK, "keeper-done", name)
	old := f.task(name).Items
	pair(3, "編輯器")
	setLimits(t, f.home, limitTo("ai:codex", memory.Isolated))
	if f.wake() {
		t.Fatal("AI 沒有權限時不應啟動")
	}
	batch := f.task(name).Judging
	record := filepath.Join(f.home, ".munin", "import-record.json")
	write(t, record, "壞")
	f.failing = true
	f.wake()
	f.failing = false
	if err := os.Remove(record); err != nil {
		t.Fatal(err)
	}
	if state := f.task(name); state.Result != keeper.Failed || len(batch) != 1 || !slices.Equal(state.Judging, batch) {
		t.Fatalf("失敗時應保留這一批 %v：%+v", batch, state)
	}

	me := []string{"--ai", "claude", "--account", "claude/x"}
	out := munin(t, exitOK, append([]string{"keeper-status", "--pending"}, me...)...)
	wantContains(t, out, "瀏覽器甲", "另有 1 項由之後的喚醒處理")
	wantMissing(t, out, "編輯器")
	munin(t, exitFailed, slices.Concat([]string{"keeper-done", "--ignore", batch[0]}, me, []string{name})...) // 沒有列出的不能忽略
	munin(t, exitOK, slices.Concat([]string{"keeper-done", "--ignore", old[0]}, me, []string{name})...)
	if state := f.task(name); state.Result != keeper.Failed || state.Decisions != 0 || !slices.Equal(state.Judging, batch) {
		t.Errorf("只應處理舊的待決：%+v", state)
	}
	setLimits(t, f.home, func(*memory.AccessSettings) {})
	if !f.wake() {
		t.Fatal("恢復後應請 AI 判斷")
	}
	out = munin(t, exitOK, "keeper-status")
	wantContains(t, out, "待 AI 判斷：memory-conflicts 1 項", "編輯器甲")
	wantMissing(t, out, "瀏覽器")
}

// 隔離的對話看不到狀態也不能回報，唯讀的對話只能查看。Keeper 啟動、偵測不到平台的 AI 以設定中的 AI 核對，宣告的識別照常採用。
func TestKeeperCommandsFollowAccess(t *testing.T) {
	const name = memory.TidyConflicts
	f := newKeeperFixture(t, name)
	f.add("PREFERENCES.md", item(1, "瀏覽器", "preference", `"global"`, "active", "", "甲的正文"))
	f.add("PREFERENCES.md", item(2, "瀏覽器", "preference", `"global"`, "active", "", "乙的正文"))
	f.wake()
	before := f.task(name)
	device, err := keeper.LocalDevice(filepath.Join(f.home, ".munin"))
	if err != nil {
		t.Fatal(err)
	}
	claude := []string{"--ai", "claude", "--account", "claude/x"}
	for _, c := range []struct {
		level        memory.Level
		status, done int
	}{{memory.Isolated, exitFailed, exitFailed}, {memory.ReadOnly, exitOK, exitFailed}} {
		setLimits(t, f.home, limitTo("ai:claude", c.level))
		out := munin(t, c.status, append([]string{"keeper-status"}, claude...)...)
		if c.status == exitFailed {
			wantContains(t, out, "受限")
			wantLacks(t, out, device.Name, device.ID, "正文", name)
		} else {
			wantContains(t, out, "甲的正文")
		}
		wantContains(t, munin(t, c.done, slices.Concat([]string{"keeper-done"}, claude, []string{name})...), "受限")
		if after := f.task(name); after.Result != before.Result {
			t.Errorf("受限的對話改變了狀態：%+v", after)
		}
	}
	setLimits(t, f.home, limitTo("ai:claude", memory.Isolated))
	munin(t, exitFailed, "keeper-status") // 平台不明時套用最嚴的限制

	t.Setenv(keeper.UnattendedEnv, "1")
	refused := func(args ...string) {
		t.Helper()
		out := munin(t, exitFailed, append([]string{"keeper-status"}, args...)...)
		wantContains(t, out, "受限")
		wantLacks(t, out, device.Name, device.ID, "正文", name)
		wantContains(t, munin(t, exitFailed, slices.Concat([]string{"keeper-done"}, args, []string{name})...), "受限")
		if after := f.task(name); after.Result != before.Result {
			t.Errorf("受限的 AI 改變了狀態：%+v", after)
		}
	}
	wantMissing(t, munin(t, exitOK, "keeper-status"), "正文") // 設定中的 AI 帳號還沒有接入，只能查看本機狀態
	connectPlatforms(t, f.home)
	refused("--ai", "claude")
	setLimits(t, f.home, limitTo("account:claude/work", memory.Isolated))
	refused("--account", "claude/work")
	setLimits(t, f.home, limitTo("account:codex/work", memory.Isolated))
	refused()
	setLimits(t, f.home, limitTo("ai:codex", memory.Isolated))
	refused()
	refused("--ai", "none", "--account", "none")
	setLimits(t, f.home, limitTo("ai:claude", memory.Isolated))
	wantContains(t, munin(t, exitOK, "keeper-status"), "甲的正文")
	munin(t, exitOK, "keeper-done", name)
}

// 指定的 AI 沒有權限時不啟動，列為缺口。恢復權限後才啟動。
func TestKeeperStartsOnlyAnAllowedAgent(t *testing.T) {
	const name = memory.TidyConflicts
	f := newKeeperFixture(t, name)
	f.add("PREFERENCES.md", item(1, "瀏覽器", "preference", `"global"`, "active", "", "甲的正文"))
	f.add("PREFERENCES.md", item(2, "瀏覽器", "preference", `"global"`, "active", "", "乙的正文"))
	for _, limit := range []struct {
		target string
		level  memory.Level
	}{{"ai:codex", memory.Isolated}, {"ai:codex", memory.ReadOnly}, {"account:codex/work", memory.Isolated}} {
		setLimits(t, f.home, limitTo(limit.target, limit.level))
		for range 2 {
			if f.wake() {
				t.Errorf("%s=%s 時不應啟動 AI", limit.target, limit.level)
			}
		}
		if state := f.task(name); state.Result != keeper.NeedsAI {
			t.Errorf("工作應維持待判斷：%+v", state)
		}
		out := munin(t, exitOK, "keeper-status", "--ai", "claude", "--account", "claude/x")
		wantContains(t, out, "缺口：最近一次喚醒時 codex 無權處理維護工作，沒有啟動")
		wantMissing(t, out, "已請求 AI")
	}
	setLimits(t, f.home, func(s *memory.AccessSettings) {
		s.SetLimit("ai:claude", memory.Isolated)
		s.EphemeralDirs = []string{filepath.Join(f.home, "隨拋")} // ORCA 的工作目錄在這裡無從得知，不當成隨拋對話
	})
	if !f.wake() {
		t.Error("有權限時應啟動 AI")
	}
}

// 喚醒途中改變授權時，以啟動 AI 以前重新核對的結果為準，並保存這次的結果。
func TestAccessIsCheckedAgainBeforeStartingTheAgent(t *testing.T) {
	const name = memory.TidyConflicts
	part := scanPart
	t.Cleanup(func() { scanPart = part })
	for _, c := range []struct {
		what         string
		before, then memory.Level
	}{{"途中收緊", memory.ReadWrite, memory.Isolated}, {"途中放寬", memory.Isolated, memory.ReadWrite}} {
		t.Run(c.what, func(t *testing.T) {
			f := newKeeperFixture(t, name, orcaJob) // 盤點在整理之後執行
			f.add("PREFERENCES.md", item(1, "瀏覽器", "preference", `"global"`, "active", "", "甲的正文"))
			f.add("PREFERENCES.md", item(2, "瀏覽器", "preference", `"global"`, "active", "", "乙的正文"))
			config := filepath.Join(f.home, ".munin", "config.json")
			setLimits(t, f.home, limitTo("ai:codex", c.then))
			changed := readFile(t, config)
			setLimits(t, f.home, limitTo("ai:codex", c.before))
			scans := 0
			scanPart = func(bool) environment.Inventory {
				scans++
				if f.task(name).Result != keeper.NeedsAI {
					t.Error("盤點以前應已找到待判斷的內容")
				}
				write(t, config, changed) // 由另一個程序改寫，喚醒中的命令沒有直接得知
				return environment.Inventory{Sources: []environment.SourceStatus{{Environment: "wsl", Source: "orca-setting", Status: environment.Scanned}}}
			}
			allowed := c.then == memory.ReadWrite
			if started := f.wake(); started != allowed || scans != 1 {
				t.Errorf("允許啟動 %v，預期 %v，盤點 %d 次", started, allowed, scans)
			}
			out := munin(t, exitOK, "keeper-status", "--ai", "claude", "--account", "claude/x")
			if strings.Contains(out, "codex 無權處理維護工作") == allowed {
				t.Errorf("沒有保存最後核對的結果：%s", out)
			}
		})
	}
}

// 恢復授權時，只有因授權不足而沒有交付的一批立即補做。已請求過 AI 的仍等重試間隔。
func TestRestoredAccessDoesNotRepeatARequest(t *testing.T) {
	const name = memory.TidyConflicts
	f := newKeeperFixture(t, name)
	f.add("PREFERENCES.md", item(1, "瀏覽器", "preference", `"global"`, "active", "", "甲的正文"))
	f.add("PREFERENCES.md", item(2, "瀏覽器", "preference", `"global"`, "active", "", "乙的正文"))
	settings(t, exitOK, set("keeper.tidy=")...) // 使用預設頻率，重試間隔為 24 小時
	soon := func(want int, what string) {       // 時間沒有前進的喚醒
		t.Helper()
		if code, _ := call("keeper-run", "--scheduler", "orca"); code != want {
			t.Errorf("%s：結束碼 %d，預期 %d", what, code, want)
		}
	}
	isolate := func() { t.Helper(); setLimits(t, f.home, limitTo("ai:codex", memory.Isolated)) }
	restore := func() { t.Helper(); setLimits(t, f.home, func(*memory.AccessSettings) {}) }
	soon(exitOK, "首次")
	batch := f.task(name).Judging
	soon(exitFailed, "立即再次喚醒")
	isolate()
	soon(exitFailed, "收緊後")
	restore()
	soon(exitFailed, "恢復後，已請求過的一批")

	isolate()
	if f.wake() { // 到期後要重試，但沒有交付
		t.Error("收緊時不應啟動")
	}
	soon(exitFailed, "仍未恢復")
	restore()
	soon(exitOK, "恢復後，沒有交付的一批")
	soon(exitFailed, "補做以後")
	if state := f.task(name); !slices.Equal(state.Judging, batch) {
		t.Errorf("應為同一批 %v：%+v", batch, state)
	}
}

// 環境不能讀取記憶時，整理工作不排入，不會每次喚醒都失敗並留下紀錄。
func TestTidyIsNotScheduledWithoutAccess(t *testing.T) {
	f := newKeeperFixture(t, tidyJobs...)
	setLimits(t, f.home, limitTo("environment:"+environment.Current(), memory.Isolated))
	for range 3 {
		f.wake()
	}
	for _, name := range tidyJobs {
		if state := f.task(name); state.Result != "" {
			t.Errorf("%s 不應執行：%+v", name, state)
		}
	}
	if log, err := os.ReadFile(filepath.Join(f.home, ".munin", "logs", "keeper.jsonl")); err == nil && strings.Contains(string(log), "auth") {
		t.Errorf("留下失敗紀錄：%s", log)
	}
	setLimits(t, f.home, func(*memory.AccessSettings) {})
	f.wake()
	if state := f.task(tidyJobs[0]); state.Result != keeper.Idle {
		t.Errorf("恢復權限後應照常執行：%+v", state)
	}
}

// 只能讀取的對話查詢狀態時不改變任何檔案，也不移除停用後留下的啟用紀錄。可以變更的對話照常整理。
func TestReadOnlyQueriesChangeNothing(t *testing.T) {
	home, _ := settingsUser(t)
	memoryInit(t, exitOK)
	runtimeRoot := filepath.Join(home, ".munin")
	queries := [][]string{{"keeper-status"}, {"settings"}, {"notices"}}
	files := func() map[string]string {
		found := snapshot(t, home)
		maps.DeleteFunc(found, func(path, _ string) bool { // 隨拋對話的紀錄與已告知的內容有各自的用途
			return strings.HasPrefix(path, ".munin/notices.json") || strings.HasPrefix(path, ".munin/ephemeral-chats")
		})
		return found
	}
	quiet := func(query []string) {
		t.Helper()
		t.Setenv("MUNIN_EPHEMERAL", "1")
		before := files()
		munin(t, exitOK, query...)
		wantSame(t, before, files())
		t.Setenv("MUNIN_EPHEMERAL", "0")
	}
	for _, query := range queries {
		quiet(query)
	}
	wantContains(t, settings(t, exitOK), "管理電腦")
	device, err := keeper.LocalDevice(runtimeRoot)
	if err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(home, "agents-memory", "keeper-devices", device.ID+".json")
	for _, query := range queries {
		write(t, record, `{"enabled":true,"frequency":"low"}`)
		quiet(query)
		munin(t, exitOK, query...)
		if _, err := os.Stat(record); !os.IsNotExist(err) {
			t.Errorf("%v 可以變更時應移除啟用紀錄：%v", query, err)
		}
	}
}

// 盤點只比對，不改寫需求。待決事項沒有改變時不再告知，永久忽略與已決定的不再列出，只有版本改變時更新本機基準。
func TestInventoryReportsOnlyNewChanges(t *testing.T) {
	f := newKeeperFixture(t, toolJob, orcaJob)
	tool := func(id, version string) environment.Item {
		return environment.Item{ID: id, Name: id, Kind: "software", Environment: "wsl", Version: version, Source: id}
	}
	items, scans := []environment.Item{tool("npm:a", "1.0"), tool("orca-setting:theme", "")}, 0
	npm, orca := environment.Scanned, environment.Scanned
	part := scanPart
	t.Cleanup(func() { scanPart = part })
	scan := func(source, status string) (found environment.Inventory) {
		if status == environment.Scanned {
			for _, i := range items {
				if strings.HasPrefix(i.ID, source+":") {
					found.Items = append(found.Items, i)
				}
			}
		}
		found.Sources = []environment.SourceStatus{{Environment: "wsl", Source: source, Status: status}}
		return found
	}
	scanPart = func(ofOrca bool) environment.Inventory {
		scans++
		if ofOrca {
			return scan("orca-setting", orca)
		}
		return scan("npm", npm)
	}
	full := scanEnvironment // 環境備份盤點所有來源
	t.Cleanup(func() { scanEnvironment = full })
	scanEnvironment = func() environment.Inventory {
		a, b := scan("npm", npm), scan("orca-setting", orca)
		return environment.Inventory{Items: append(a.Items, b.Items...), Sources: append(a.Sources, b.Sources...)}
	}
	want := func(tools, orca int, told string) {
		t.Helper()
		scans = 0
		before := snapshot(t, f.library)
		if f.wake() {
			t.Error("盤點不需要 AI")
		}
		wantSame(t, before, snapshot(t, f.library))
		if scans != 2 {
			t.Errorf("兩項工作共盤點 %d 次，預期各一次", scans)
		}
		if a, b := f.task(toolJob).Decisions, f.task(orcaJob).Decisions; a != tools || b != orca {
			t.Errorf("待決 %d、%d，預期 %d、%d", a, b, tools, orca)
		}
		out := munin(t, exitOK, "notices")
		if told == "" && out != "" || !strings.Contains(out, told) {
			t.Errorf("通知應含 %q：%s", told, out)
		}
	}
	decide := func(text string) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "決定.yaml")
		write(t, path, text)
		munin(t, exitOK, "requirement-backup", "--apply", path)
	}
	want(1, 1, "待決：tool-inventory 1 項")
	want(1, 1, "")
	items[0].Version = "1.1"
	want(1, 1, "") // 尚未決定的工具更新版本不是新的事項

	// 來源暫時無法盤點時沿用先前的待決，恢復後也不重複告知。
	for _, status := range []string{environment.Failed, environment.Absent} {
		f.failing = status == environment.Failed
		npm, orca = environment.Scanned, status
		want(1, 1, map[string]string{environment.Failed: "orca-config-check"}[status])
		npm, orca = status, environment.Scanned
		want(1, 1, map[string]string{environment.Failed: "tool-inventory"}[status])
		npm, f.failing = environment.Scanned, false
		want(1, 1, "")
	}
	decide("ignore: [npm:a, orca-setting:theme]\n")
	if a, b := f.task(toolJob), f.task(orcaJob); a.Decisions+b.Decisions != 0 {
		t.Errorf("備份處理後仍待決：%+v %+v", a, b)
	}
	want(0, 0, "")

	items = append(items, tool("npm:b", "1.0"))
	want(1, 0, "待決：tool-inventory 1 項")
	decide("items:\n  - {id: \"npm:b\", name: b, kind: package, purpose: 合成, category: required}\n")
	baseline := filepath.Join(f.home, ".munin", "environment", "baseline.json")
	items[2].Version = "2.0"
	want(0, 0, "")
	wantContains(t, readFile(t, baseline), `"version": "2.0"`)
	items = items[:2]
	want(1, 0, "待決：tool-inventory 1 項") // 曾確認的工具不見了，需求不變
	npm, orca, items = environment.Absent, environment.Absent, nil
	want(1, 0, "") // 來源不見了，無法確認先前的事項
}

// 完成環境備份後，不存在的來源不再沿用待決，查詢失敗的仍沿用。從 WSL 找不到 Windows 時，屬於 Windows 的都算不存在。
func TestSettledBackupClearsOnlyAbsentSources(t *testing.T) {
	last := []string{"aaaa wsl/orca-automation/1", "bbbb windows/orca-bot/2", "cccc windows/orca-automation/3 wsl/orca-bot/4"}
	source := func(env, name, status string) environment.SourceStatus {
		return environment.SourceStatus{Environment: env, Source: name, Status: status}
	}
	gone := []environment.SourceStatus{source("wsl", "orca-automation", environment.Absent), source("wsl", "orca-bot", environment.Absent)}
	for name, c := range map[string]struct {
		windows string
		settled bool
		want    []string
	}{
		"喚醒時都沿用":     {environment.Absent, false, last},
		"備份後都清除":     {environment.Absent, true, []string{}},
		"備份時查詢失敗的沿用": {environment.Failed, true, []string{"bbbb windows/orca-bot/2", "cccc windows/orca-automation/3"}},
	} {
		report := &environment.Report{Sources: append(slices.Clone(gone), source("windows", "windows", c.windows))}
		if got := inventoryItems(report, orcaJob, last, c.settled); !slices.Equal(got, slices.Sorted(slices.Values(c.want))) {
			t.Errorf("%s：得到 %v，預期 %v", name, got, c.want)
		}
	}
}

// 沒有使用環境備份，也沒有指定盤點時不執行。
func TestInventoryNeedsAnEnabledFeature(t *testing.T) {
	newKeeperFixture(t)
	wantContains(t, munin(t, exitOK, "keeper-status"), "tool-inventory         不排入：尚未使用環境備份", "orca-config-check      不排入：尚未使用環境備份")
}

// 版本檢查沿用更新設定與節流。有新版本時只由版本狀態告知一次，離線時稍後重試，不改變安裝的程式。
func TestVersionCheckFollowsUpdateSettings(t *testing.T) {
	f := newKeeperFixture(t, updateJob)
	requests, online := 0, false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		if !online {
			http.Error(w, "synthetic", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprintf(w, "%064d  munin_v1.1.0_%s_%s.zip\n", 0, runtime.GOOS, runtime.GOARCH)
	}))
	defer server.Close()
	oldVersion, oldSource := version, updateSource
	t.Cleanup(func() { version, updateSource = oldVersion, oldSource })
	updateSource = server.URL
	wantContains(t, munin(t, exitOK, "keeper-status"), "自行建置的版本")
	version = "v1.0.0"
	settings(t, exitOK, set("update.mode=manual")...)
	wantContains(t, munin(t, exitOK, "keeper-status"), "更新方式設為手動")
	f.wake()
	if requests != 0 {
		t.Fatal("手動模式不應連線")
	}
	settings(t, exitOK, set("update.mode=")...)

	wake := func() {
		code, _ := call("keeper-run", "--scheduler", "orca")
		if code == exitOK {
			t.Error("版本檢查不需要 AI")
		}
	}
	wake()
	if state := f.task(updateJob); state.Result != keeper.Failed || state.Error != "offline" {
		t.Errorf("離線應記為未完成：%+v", state)
	}
	out := munin(t, exitOK, "notices")
	wantContains(t, out, "無法檢查新版本")
	wantMissing(t, out, updateJob)
	online = true
	path := filepath.Join(f.home, ".munin", "update", "state.json")
	write(t, path, strings.Replace(readFile(t, path), time.Now().UTC().Format("2006-"), "2020-", 1))
	wake()
	if state := f.task(updateJob); state.Result != keeper.Pending || state.Decisions != 1 {
		t.Errorf("有新版本應待決：%+v", state)
	}
	out = munin(t, exitOK, "notices")
	wantContains(t, out, "待決：有新版本 v1.1.0")
	wantMissing(t, out, updateJob)
	wake()
	if requests != 2 || munin(t, exitOK, "notices") != "" {
		t.Errorf("未到期不應再檢查或告知：%d 次", requests)
	}
}
