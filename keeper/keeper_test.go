package keeper

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"milktea-munin/memory"
	"milktea-munin/tests/hosttrap"
)

var start = time.Date(2026, 1, 15, 8, 30, 20, 0, time.UTC)

// fakeScheduler 是替代排程器，entries 相當於作業系統中實際存在的排程項目。
type fakeScheduler struct {
	name        string
	unavailable error
	entries     map[string]Entry
}

func (f *fakeScheduler) Name() string          { return f.name }
func (f *fakeScheduler) Available(Entry) error { return f.unavailable }
func (f *fakeScheduler) Install(e Entry) error { f.entries[e.ID] = e; return f.unavailable }
func (f *fakeScheduler) Remove(id string) error {
	if f.unavailable != nil {
		return f.unavailable
	}
	delete(f.entries, id)
	return nil
}
func (f *fakeScheduler) Installed(id string) (bool, error) {
	_, ok := f.entries[id]
	return ok, f.unavailable
}

// computer 是一台使用替代排程器、合成工作與可控時間的電腦。
type computer struct {
	*Keeper
	t        *testing.T
	now      time.Time
	orca, os *fakeScheduler
	changed  map[string]bool // 有增量的工作
	outcome  Outcome
	fail     error
	ran      []string // 實際處理過增量的工作
	checked  []string
	notices  []Report
	aiCalls  string // 替代 AI 的呼叫紀錄檔
}

func newComputer(t *testing.T) *computer {
	t.Helper()
	c := &computer{t: t, now: start, changed: map[string]bool{}}
	c.orca = &fakeScheduler{name: "orca", entries: map[string]Entry{}}
	c.os = &fakeScheduler{name: "crontab", entries: map[string]Entry{}}
	c.Keeper = &Keeper{
		RuntimeRoot: t.TempDir(), Program: "/opt/munin/munin", Schedulers: []Scheduler{c.orca, c.os},
		Now: func() time.Time { return c.now }, Jobs: map[string]Job{},
		Notify: func(r Report) error { c.notices = append(c.notices, r); return nil },
	}
	for _, task := range Tasks() {
		c.Jobs[task] = Job{
			Check: func(context.Context) (bool, error) {
				c.checked = append(c.checked, task)
				return c.changed[task], c.fail
			},
			Run: func(context.Context) (Outcome, error) {
				c.ran = append(c.ran, task)
				return c.outcome, nil
			},
		}
	}
	return c
}

// connect 讓電腦接入記憶庫，remote 表示是否設定 Git 遠端。
func (c *computer) connect(library string, remote bool) {
	c.t.Helper()
	must(c.t, memory.UpdateConfig(c.RuntimeRoot, func(config map[string]json.RawMessage) error {
		config["data_root"], _ = json.Marshal(library)
		config["memory_enabled"] = json.RawMessage("true")
		return nil
	}))
	if remote {
		for _, args := range [][]string{{"init", "-q", library}, {"-C", library, "remote", "add", "origin", filepath.Join(library, "synthetic.git")}} {
			if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
				c.t.Fatalf("git：%v %s", err, out)
			}
		}
	}
}

func (c *computer) apply(s Settings) {
	c.t.Helper()
	warnings, err := c.Apply(s)
	if err != nil || len(warnings) > 0 {
		c.t.Fatalf("套用設定：%v %v", err, warnings)
	}
}

// wake 模擬排程喚醒，回傳這次檢查過的工作。
func (c *computer) wake() (Report, []string) {
	c.t.Helper()
	settings, err := c.Settings()
	must(c.t, err)
	c.checked = nil
	report, err := c.Run(context.Background(), settings.Scheduler)
	must(c.t, err)
	slices.Sort(c.checked)
	return report, c.checked
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func sorted(names ...string) []string { slices.Sort(names); return names }

func wantTasks(t *testing.T, what string, got, want []string) {
	t.Helper()
	if !slices.Equal(sorted(got...), sorted(want...)) {
		t.Errorf("%s：\n得到 %v\n預期 %v", what, got, want)
	}
}

var (
	syncTasks   = []string{"git-sync"}
	importTasks = []string{"native-memory-import", "history-index", "progress-summary"}
	sharedTasks = []string{"memory-dedupe", "memory-conflicts", "lesson-review", "memory-expiry"}
	localTidy   = []string{"tool-inventory", "orca-config-check", "skills-update-check"}
	tidyTasks   = append(slices.Clone(sharedTasks), localTidy...)
)

// 依 Spec 的頻率表，逐組確認到期前一分鐘不執行，到期當下執行。
func TestFrequencyTable(t *testing.T) {
	day := func(month time.Month, d int) time.Time { return time.Date(2026, month, d, 8, 30, 0, 0, time.UTC) }
	for name, tc := range map[string]struct {
		settings           Settings
		sync, recall, tidy time.Time
	}{
		"預設平衡": {Settings{}, start.Add(12 * time.Hour), day(1, 22), day(2, 15)},
		"低頻":   {Settings{Frequency: "low"}, day(1, 16), day(2, 15), day(4, 15)},
		"積極":   {Settings{Frequency: "active"}, start.Add(6 * time.Hour), day(1, 16), day(1, 22)},
		"自訂": {Settings{Frequency: "low", Custom: map[string]string{"sync": "3h", "import": "10d", "tidy": "2w"}},
			start.Add(3 * time.Hour), day(1, 25), day(1, 29)},
	} {
		t.Run(name, func(t *testing.T) {
			for _, group := range []struct {
				due   time.Time
				tasks []string
			}{{tc.sync, syncTasks}, {tc.recall, importTasks}, {tc.tidy, tidyTasks}} {
				c := newComputer(t)
				c.connect(t.TempDir(), true)
				must(t, c.SetManager())
				tc.settings.Enabled, tc.settings.Tasks = true, group.tasks
				c.apply(tc.settings)
				_, checked := c.wake()
				wantTasks(t, "啟用後首次喚醒", checked, group.tasks)

				due := group.due.Truncate(time.Minute)
				c.now = due.Add(-time.Second)
				_, checked = c.wake()
				wantTasks(t, "到期前", checked, nil)
				c.now = due
				_, checked = c.wake()
				wantTasks(t, "到期時", checked, group.tasks)
				_, checked = c.wake()
				wantTasks(t, "同一時間重跑", checked, nil)
			}
		})
	}
}

func TestMonthEndDoesNotDrift(t *testing.T) {
	c := newComputer(t)
	c.now = time.Date(2026, 1, 31, 9, 0, 0, 0, time.UTC)
	c.apply(Settings{Enabled: true, Tasks: []string{"tool-inventory"}})
	c.wake()
	c.now = time.Date(2026, 2, 28, 9, 0, 0, 0, time.UTC)
	_, checked := c.wake()
	wantTasks(t, "二月底", checked, []string{"tool-inventory"})
}

func TestInvalidSettingsChangeNothing(t *testing.T) {
	c := newComputer(t)
	c.apply(Settings{Enabled: true})
	before, err := c.Settings()
	must(t, err)
	for _, s := range []Settings{
		{Frequency: "sometimes"}, {Custom: map[string]string{"sync": "0h"}}, {Custom: map[string]string{"sync": "30m"}},
		{Custom: map[string]string{"other": "1d"}}, {Tasks: []string{"install-tools"}}, {Agent: "unknown"}, {Scheduler: "unknown"},
	} {
		s.Enabled = true
		if _, err := c.Apply(s); err == nil {
			t.Errorf("應拒絕 %+v", s)
		}
	}
	after, err := c.Settings()
	must(t, err)
	a, _ := json.Marshal(before)
	b, _ := json.Marshal(after)
	if string(a) != string(b) {
		t.Errorf("設定改變：%s → %s", a, b)
	}
}

// useAI 在 PATH 放入替代的 codex 與 claude，只記錄呼叫，script 是額外動作。
func (c *computer) useAI(script string) {
	c.t.Helper()
	hosttrap.SkipOnWindows(c.t, "替代的 AI 是 shell 腳本")
	dir := c.t.TempDir()
	c.aiCalls = filepath.Join(dir, "calls")
	for _, name := range []string{"codex", "claude"} {
		must(c.t, os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\necho \"$0 $*\" >> "+c.aiCalls+"\n"+script+"\n"), 0o700))
	}
	c.t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func (c *computer) aiCallCount() int {
	data, _ := os.ReadFile(c.aiCalls)
	return strings.Count(string(data), "\n")
}

func (c *computer) logFile() string {
	data, _ := os.ReadFile(filepath.Join(c.RuntimeRoot, "logs", "keeper.jsonl"))
	return string(data)
}

func (c *computer) task(name string) TaskStatus {
	c.t.Helper()
	status, err := c.Status()
	must(c.t, err)
	for _, task := range status.Tasks {
		if task.Name == name {
			return task
		}
	}
	c.t.Fatalf("沒有 %s", name)
	return TaskStatus{}
}

func TestGitSyncNeedsRemote(t *testing.T) {
	c := newComputer(t)
	library := t.TempDir()
	c.connect(library, false)
	c.apply(Settings{Enabled: true})
	_, checked := c.wake()
	if slices.Contains(checked, "git-sync") || c.task("git-sync").Blocked == "" {
		t.Errorf("未設定遠端卻排入補同步：%v", checked)
	}
	c.connect(library, true)
	_, checked = c.wake()
	wantTasks(t, "設定遠端後", checked, syncTasks)
}

// 多機同時到期：各機處理局部工作，共用整理只在管理電腦執行，離線後補做一次。
func TestManyComputersShareWorkOnce(t *testing.T) {
	library := t.TempDir()
	a, b := newComputer(t), newComputer(t)
	for _, c := range []*computer{a, b} {
		c.connect(library, c == a)
		for _, task := range Tasks() {
			c.changed[task] = true
		}
		c.apply(Settings{Enabled: true})
	}
	local := slices.Concat(syncTasks, importTasks, localTidy)

	_, checked := a.wake()
	wantTasks(t, "未指定管理電腦", checked, local)
	must(t, a.SetManager())
	a.ran, b.ran = nil, nil
	a.now, b.now = start.AddDate(0, 1, 0), start.AddDate(0, 1, 0)
	a.wake()
	b.wake()
	wantTasks(t, "管理電腦", a.ran, Tasks())
	wantTasks(t, "其他電腦", b.ran, local)

	// 管理電腦離線三個月，其他電腦不接管，恢復後每項只補做一次。
	b.ran, a.ran = nil, nil
	for range 3 {
		b.now = b.now.AddDate(0, 1, 0)
		b.wake()
	}
	for _, task := range sharedTasks {
		if slices.Contains(b.ran, task) {
			t.Errorf("其他電腦接管了 %s", task)
		}
	}
	a.now = b.now
	a.wake()
	a.wake()
	wantTasks(t, "離線後補做", a.ran, Tasks())

	// 改由另一台管理後，原管理電腦停止共用整理。
	must(t, b.SetManager())
	a.now = a.now.AddDate(0, 1, 0)
	_, checked = a.wake()
	wantTasks(t, "交出管理", checked, local)

	// 記憶庫只留下隨機識別，不含電腦名稱與本機路徑。
	data, err := os.ReadFile(filepath.Join(library, "keeper.json"))
	must(t, err)
	device, err := LocalDevice(b.RuntimeRoot)
	must(t, err)
	if string(data) != "{\"manager\": \""+device.ID+"\"}\n" {
		t.Errorf("管理電腦紀錄含多餘內容：%s", data)
	}
	// 指定結果損壞時不猜測，暫停共用整理。
	must(t, os.WriteFile(filepath.Join(library, "keeper.json"), []byte("<<<<<<< HEAD\n"), 0o600))
	b.now = b.now.AddDate(1, 0, 0)
	_, checked = b.wake()
	wantTasks(t, "指定結果衝突", checked, local)
}

// 全部工作到期但沒有增量：不呼叫模型、不通知、不寫記憶也不留執行紀錄。
func TestNothingToDoIsFree(t *testing.T) {
	c := newComputer(t)
	library := t.TempDir()
	c.connect(library, true)
	must(t, c.SetManager())
	c.useAI("")
	c.apply(Settings{Enabled: true, Agent: "codex", Scheduler: "crontab"})
	before := list(t, library)
	for range 60 {
		report, _ := c.wake()
		if len(report.NeedsAI) > 0 {
			t.Fatalf("無待辦卻要求 AI：%v", report)
		}
		c.now = c.now.Add(24 * time.Hour)
	}
	if c.aiCallCount() != 0 || len(c.notices) != 0 || len(c.ran) != 0 {
		t.Errorf("模型 %d 次、通知 %d 次、處理 %v", c.aiCallCount(), len(c.notices), c.ran)
	}
	if after := list(t, library); !slices.Equal(before, after) {
		t.Errorf("記憶庫改變：%v → %v", before, after)
	}
	if log := c.logFile(); log != "" {
		t.Errorf("留下空紀錄：%s", log)
	}
	if got := c.task("tool-inventory"); got.Result != Idle || got.LastRun.IsZero() {
		t.Errorf("狀態應顯示無待辦：%+v", got)
	}
}

func list(t *testing.T, root string) []string {
	t.Helper()
	files := []string{}
	must(t, filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			data, _ := os.ReadFile(path)
			files = append(files, path+"\n"+string(data))
		}
		return err
	}))
	return files
}

// 多項工作同時需要判斷時只呼叫一次模型、合併通知一次。
func TestAIAndNoticeAreBatched(t *testing.T) {
	c := newComputer(t)
	c.connect(t.TempDir(), false)
	must(t, c.SetManager())
	c.useAI("")
	c.apply(Settings{Enabled: true, Agent: "claude", Scheduler: "crontab"})
	c.changed["memory-dedupe"], c.changed["memory-conflicts"] = true, true
	c.outcome = Outcome{NeedsAI: true}
	report, _ := c.wake()
	wantTasks(t, "交給 AI", report.NeedsAI, []string{"memory-dedupe", "memory-conflicts"})
	if c.aiCallCount() != 1 {
		t.Fatalf("應只呼叫一次模型，實際 %d", c.aiCallCount())
	}
	// AI 沒有回報完成：不誤報完成，一天內不重複花費。
	if got := c.task("memory-dedupe").Result; got != NeedsAI {
		t.Errorf("AI 未回報卻顯示 %s", got)
	}
	for range 23 {
		c.now = c.now.Add(time.Hour)
		c.wake()
	}
	if c.aiCallCount() != 1 {
		t.Errorf("一天內重複呼叫模型 %d 次", c.aiCallCount())
	}
	c.now = c.now.Add(time.Hour)
	c.wake()
	if c.aiCallCount() != 2 {
		t.Errorf("隔天應重試一次，實際 %d", c.aiCallCount())
	}
	must(t, c.Finish("memory-dedupe", 0))
	must(t, c.Finish("memory-conflicts", 2))
	if a, b := c.task("memory-dedupe"), c.task("memory-conflicts"); a.Result != Done || b.Result != Pending || b.Decisions != 2 {
		t.Errorf("回報後的狀態：%+v %+v", a, b)
	}
	if c.Finish("memory-dedupe", 0) == nil || c.Finish("不存在", 0) == nil {
		t.Error("沒有待處理內容時不應回報完成")
	}

	c.outcome = Outcome{Decisions: 1}
	c.now = c.now.AddDate(0, 1, 0)
	c.wake()
	c.wake()
	if len(c.notices) != 1 || c.notices[0].Decisions != 2 {
		t.Errorf("待決事項應合併通知一次：%+v", c.notices)
	}
	if c.aiCallCount() != 2 {
		t.Error("程式能處理的工作不應呼叫模型")
	}
}

// 沒有使用者看得到這段對話，因此標明無人值守，通知留給下一個對話。
func TestAIIsMarkedUnattended(t *testing.T) {
	c := newComputer(t)
	seen := filepath.Join(t.TempDir(), "seen")
	c.useAI("printf %s \"$MUNIN_UNATTENDED\" > '" + seen + "'")
	c.apply(Settings{Enabled: true, Agent: "codex", Scheduler: "crontab", Tasks: []string{"tool-inventory"}})
	c.changed["tool-inventory"], c.outcome = true, Outcome{NeedsAI: true}
	c.wake()
	if data, err := os.ReadFile(seen); err != nil || string(data) != "1" {
		t.Errorf("AI 收到的標識為 %q（%v）", data, err)
	}
}

// 原生排程啟動的 AI 在喚醒期間回報，結果與待決數量計入同一次通知。
func TestAIReportsWhileWakeIsWaiting(t *testing.T) {
	c := newComputer(t)
	finished := filepath.Join(t.TempDir(), "finished")
	c.useAI("while [ ! -e '" + finished + "' ]; do sleep 0.01; done")
	c.apply(Settings{Enabled: true, Agent: "codex", Scheduler: "crontab", Tasks: []string{"tool-inventory"}})
	c.changed["tool-inventory"], c.outcome = true, Outcome{NeedsAI: true}
	go func() {
		for c.aiCallCount() == 0 {
			time.Sleep(time.Millisecond)
		}
		if err := c.Finish("tool-inventory", 2); err != nil {
			t.Error(err)
		}
		os.WriteFile(finished, nil, 0o600)
	}()
	report, _ := c.wake()
	if report.Results["tool-inventory"] != Pending || len(c.notices) != 1 || c.notices[0].Decisions != 2 {
		t.Errorf("結果 %+v，通知 %+v", report, c.notices)
	}
}

// 只盤點工具：不需要記憶庫、管理電腦或 AI。
func TestInventoryWorksAlone(t *testing.T) {
	c := newComputer(t)
	c.apply(Settings{Enabled: true, Tasks: []string{"tool-inventory"}})
	c.changed["tool-inventory"] = true
	report, checked := c.wake()
	wantTasks(t, "獨立盤點", checked, []string{"tool-inventory"})
	if report.Results["tool-inventory"] != Done {
		t.Errorf("結果：%v", report)
	}
	c = newComputer(t)
	c.apply(Settings{Enabled: true})
	_, checked = c.wake()
	wantTasks(t, "未啟用 Memory", checked, localTidy)
}

// 啟用、重跑、更換 AI 與排程、停用，始終最多一個排程項目。
func TestStartRepeatSwitchStop(t *testing.T) {
	c := newComputer(t)
	c.useAI("")
	c.orca.unavailable = errors.New("沒有 ORCA")
	warnings, err := c.Apply(Settings{Enabled: true, Agent: "codex"})
	must(t, err)
	if len(warnings) != 1 || !strings.Contains(warnings[0], "沒有 ORCA") {
		t.Errorf("應說明略過 ORCA 的原因：%v", warnings)
	}
	settings, err := c.Settings()
	must(t, err)
	c.apply(settings)
	count := func(orca, native int) {
		t.Helper()
		if len(c.orca.entries) != orca || len(c.os.entries) != native {
			t.Fatalf("排程項目 ORCA %d、原生 %d，預期 %d、%d", len(c.orca.entries), len(c.os.entries), orca, native)
		}
	}
	count(0, 1)

	settings.Agent = "claude"
	c.apply(settings)
	count(0, 1)
	c.outcome = Outcome{NeedsAI: true}
	c.changed["tool-inventory"] = true
	c.wake()
	if calls, _ := os.ReadFile(c.aiCalls); !strings.Contains(string(calls), "/claude -p") || strings.Contains(string(calls), "/codex") {
		t.Errorf("更換 AI 後的呼叫：%s", calls)
	}

	// 換到 ORCA：移除原生排程，AI 由 ORCA 啟動，殘留的舊喚醒不做事。
	c.orca.unavailable = nil
	settings.Scheduler = "orca"
	c.apply(settings)
	count(1, 0)
	c.now = c.now.AddDate(0, 1, 0)
	calls := c.aiCallCount()
	report, err := c.Run(context.Background(), "crontab")
	must(t, err)
	if len(report.Results) != 0 {
		t.Errorf("舊排程仍執行工作：%v", report)
	}
	if report, _ = c.wake(); len(report.NeedsAI) != 1 || c.aiCallCount() != calls {
		t.Errorf("ORCA 喚醒應只回報需要 AI：%v", report)
	}

	settings.Enabled = false
	c.apply(settings)
	count(0, 0)
	if status, err := c.Status(); err != nil || len(status.Gaps) != 0 {
		t.Errorf("停用後不應列出排程缺口：%v %v", status.Gaps, err)
	}
	c.now = c.now.AddDate(1, 0, 0)
	if _, checked := c.wake(); len(checked) != 0 {
		t.Errorf("停用後仍執行：%v", checked)
	}

	settings.Enabled = true
	c.apply(settings)
	clear(c.orca.entries)
	if status, err := c.Status(); err != nil || status.Installed || !strings.Contains(strings.Join(status.Gaps, ""), "需重新啟用") {
		t.Errorf("排程被外部移除時應列為缺口：%+v %v", status, err)
	}
	c.apply(settings)

	// 停用時排程移除失敗會告知，殘留項目喚醒後不做事。
	c.orca.unavailable = errors.New("ORCA 未執行")
	settings.Enabled = false
	if warnings, err = c.Apply(settings); err != nil || len(warnings) != 1 {
		t.Errorf("應告知未移除的排程：%v %v", warnings, err)
	}
	count(1, 0)
	if _, checked := c.wake(); len(checked) != 0 {
		t.Errorf("停用後仍執行：%v", checked)
	}
}

func TestScheduleFailureKeepsPreviousSettings(t *testing.T) {
	c := newComputer(t)
	c.orca.unavailable, c.os.unavailable = errors.New("沒有 ORCA"), errors.New("沒有 cron")
	if _, err := c.Apply(Settings{Enabled: true}); err == nil || !strings.Contains(err.Error(), "沒有 cron") {
		t.Errorf("應說明沒有可用排程：%v", err)
	}
	if s, err := c.Settings(); err != nil || s.Enabled {
		t.Errorf("失敗後仍應停用：%+v %v", s, err)
	}
	if _, err := c.Apply(Settings{Frequency: "low"}); err != nil {
		t.Errorf("停用時應可調整頻率：%v", err)
	}
	if s, _ := c.Settings(); s.Enabled || s.Frequency != "low" {
		t.Errorf("調整頻率不應啟用 Keeper：%+v", s)
	}
}

func TestFailureIsRetriedAndLoggedWithoutDetails(t *testing.T) {
	c := newComputer(t)
	c.apply(Settings{Enabled: true, Tasks: []string{"tool-inventory"}})
	secret := "/home/synthetic/token-123"
	for err, kind := range map[error]string{
		&Failure{Kind: "offline", Err: errors.New(secret)}: "offline",
		&Failure{Kind: secret, Err: errors.New(secret)}:    "other",
		errors.New(secret): "other",
	} {
		c.fail = err
		if _, err := c.Run(context.Background(), "orca"); err == nil {
			t.Error("失敗未回報")
		}
		if got := c.task("tool-inventory"); got.Result != Failed || got.Error != kind {
			t.Errorf("狀態：%+v，預期 %s", got, kind)
		}
	}
	c.fail = nil
	if _, checked := c.wake(); len(checked) != 1 {
		t.Error("失敗後下次喚醒應重試")
	}
	log := c.logFile()
	if strings.Count(log, "\n") != 3 || strings.Contains(log, "synthetic") || strings.Contains(log, "token") {
		t.Errorf("執行紀錄：%s", log)
	}
	state, err := os.ReadFile(filepath.Join(c.RuntimeRoot, "keeper", "state.json"))
	must(t, err)
	if strings.Contains(string(state), "synthetic") {
		t.Errorf("狀態含錯誤原文：%s", state)
	}
}

func TestLogIsBounded(t *testing.T) {
	c := newComputer(t)
	c.apply(Settings{Enabled: true, Custom: map[string]string{"tidy": "1h"}, Tasks: []string{"tool-inventory"}})
	path := filepath.Join(c.RuntimeRoot, "logs", "keeper.jsonl")
	must(t, os.MkdirAll(filepath.Dir(path), 0o700))
	line := `{"time":"2026-01-14T00:00:00Z","source":"keeper","event":"tool-inventory","result":"done"}` + "\n"
	old := strings.Replace(line, "2026-01", "2025-01", 1)
	must(t, os.WriteFile(path, []byte(old+strings.Repeat(line, 10000)), 0o600))
	c.changed["tool-inventory"] = true
	c.wake()
	log := c.logFile()
	if len(log) > 256<<10 || strings.Contains(log, "2025-01") || !strings.Contains(log, "2026-01-15T08:30:20Z") {
		t.Errorf("紀錄未限制：%d bytes", len(log))
	}
	c.now = c.now.AddDate(0, 7, 0)
	c.wake()
	if n := strings.Count(c.logFile(), "\n"); n != 1 {
		t.Errorf("過期紀錄未移除，剩 %d 筆", n)
	}
}

// 兩個喚醒同時發生時只有一個執行。
func TestOverlappingWakesRunOnce(t *testing.T) {
	c := newComputer(t)
	c.apply(Settings{Enabled: true, Tasks: []string{"tool-inventory"}})
	started, release, done := make(chan bool), make(chan bool), make(chan error)
	c.Jobs["tool-inventory"] = Job{Check: func(context.Context) (bool, error) { started <- true; <-release; return false, nil }}
	go func() { _, err := c.Run(context.Background(), "orca"); done <- err }()
	<-started
	report, err := c.Run(context.Background(), "orca")
	must(t, err)
	if len(report.Results) != 0 {
		t.Errorf("重複執行：%v", report)
	}
	close(release)
	must(t, <-done)
}

func TestClockMovedBackDoesNotBlockWork(t *testing.T) {
	c := newComputer(t)
	c.apply(Settings{Enabled: true, Tasks: []string{"tool-inventory"}})
	c.now = start.AddDate(5, 0, 0)
	c.wake()
	c.now = start
	if _, checked := c.wake(); len(checked) != 1 {
		t.Error("時鐘調回後工作被擋住")
	}
}

// A-2：未決事項在使用者決定前一直保留，不因沒有新增量或失敗而消失，也不重複通知。
func TestUndecidedItemsStayUntilDecided(t *testing.T) {
	c := newComputer(t)
	c.apply(Settings{Enabled: true, Tasks: []string{"tool-inventory"}})
	want := func(when, result string, decisions int) {
		t.Helper()
		if got := c.task("tool-inventory"); got.Result != result || got.Decisions != decisions {
			t.Errorf("%s：%s %d，預期 %s %d", when, got.Result, got.Decisions, result, decisions)
		}
	}
	c.changed["tool-inventory"], c.outcome = true, Outcome{Decisions: 3}
	c.wake()
	want("首次", Pending, 3)
	log := c.logFile()

	c.changed["tool-inventory"] = false
	c.now = c.now.AddDate(0, 1, 0)
	c.wake()
	want("一個月後沒有增量", Pending, 3)
	if len(c.notices) != 1 || c.logFile() != log {
		t.Errorf("沒有增量卻再次通知或記錄：%d 次\n%s", len(c.notices), c.logFile())
	}

	c.now, c.fail = c.now.AddDate(0, 1, 0), errors.New("合成失敗")
	c.Run(context.Background(), "orca")
	want("失敗", Failed, 3)
	c.fail = nil
	c.wake()
	want("失敗後恢復", Pending, 3)

	c.now = c.now.AddDate(0, 1, 0)
	c.changed["tool-inventory"], c.outcome = true, Outcome{NeedsAI: true}
	c.wake()
	want("交給 AI", NeedsAI, 3)
	must(t, c.Finish("tool-inventory", KeepDecisions))
	want("AI 未說明數量", Pending, 3)

	due := c.task("tool-inventory").Due
	c.now = c.now.Add(time.Hour)
	must(t, c.Finish("tool-inventory", 1))
	want("決定其中兩項", Pending, 1)
	must(t, c.Finish("tool-inventory", 0))
	want("全部決定", Done, 0)
	if got := c.task("tool-inventory").Due; !got.Equal(due) {
		t.Errorf("使用者決定不應延後下次檢查：%v → %v", due, got)
	}
}

// B2：指定結果有未解決的衝突時不得覆寫，雙方內容都要留給使用者處理。
func TestSetManagerKeepsUnresolvedConflict(t *testing.T) {
	c := newComputer(t)
	library := t.TempDir()
	c.connect(library, false)
	path := filepath.Join(library, "keeper.json")
	conflict := "<<<<<<< HEAD\n{\"manager\": \"d-1111111111111111\"}\n=======\n{\"manager\": \"d-2222222222222222\"}\n>>>>>>> other\n"
	must(t, os.WriteFile(path, []byte(conflict), 0o600))
	if c.SetManager() == nil {
		t.Error("有衝突時應回報錯誤")
	}
	if data, _ := os.ReadFile(path); string(data) != conflict {
		t.Errorf("衝突內容被覆寫：%s", data)
	}
	must(t, os.WriteFile(path, []byte("{\"manager\": \"d-1111111111111111\"}\n"), 0o600))
	must(t, c.SetManager())
}

// B3：設定存不進去時，排程回到與原設定一致的狀態。
func TestSaveFailureRestoresSchedule(t *testing.T) {
	block := func(c *computer) {
		lock := filepath.Join(c.RuntimeRoot, "config.json.lock")
		os.Remove(lock)
		must(t, os.Mkdir(lock, 0o700))
	}
	c := newComputer(t)
	c.useAI("")
	c.apply(Settings{Enabled: true, Agent: "codex", Scheduler: "crontab"})
	block(c)
	for _, s := range []Settings{{Agent: "claude", Scheduler: "crontab"}, {Agent: "claude", Scheduler: "orca"}} {
		s.Enabled = true
		if _, err := c.Apply(s); err == nil {
			t.Error("保存失敗應回報")
		}
		saved, err := c.Settings()
		must(t, err)
		if len(c.orca.entries) != 0 || len(c.os.entries) != 1 {
			t.Fatalf("排程 ORCA %v、原生 %v", c.orca.entries, c.os.entries)
		}
		for _, entry := range c.os.entries {
			if saved.Agent != "codex" || entry.Agent != saved.Agent {
				t.Errorf("設定 %s，排程 %s", saved.Agent, entry.Agent)
			}
		}
	}

	c = newComputer(t)
	block(c)
	if _, err := c.Apply(Settings{Enabled: true}); err == nil || len(c.orca.entries) != 0 {
		t.Errorf("首次啟用保存失敗後殘留排程：%v %v", err, c.orca.entries)
	}
}

// B4：只使用 Requirement 時沒有啟用 Memory，可攜需求仍要經遠端補同步，記憶工作不執行。
func TestGitSyncServesRequirementOnly(t *testing.T) {
	c := newComputer(t)
	c.connect(t.TempDir(), true)
	must(t, memory.UpdateConfig(c.RuntimeRoot, func(config map[string]json.RawMessage) error {
		delete(config, "memory_enabled")
		return nil
	}))
	c.apply(Settings{Enabled: true})
	_, checked := c.wake()
	wantTasks(t, "只用 Requirement", checked, slices.Concat(syncTasks, localTidy))
}

// A-1：AI 在唯讀環境也能查詢待辦，回報所需的權限由啟動參數明確給定。
func TestAgentCanReadAndReport(t *testing.T) {
	c := newComputer(t)
	c.useAI("")
	c.changed["tool-inventory"], c.outcome = true, Outcome{NeedsAI: true}
	for agent, want := range map[string]string{
		"codex":  "exec --skip-git-repo-check --sandbox workspace-write ",
		"claude": "--allowedTools Bash(/opt/munin/munin keeper-status --runtime-root " + c.RuntimeRoot + ") Bash(/opt/munin/munin keeper-done --runtime-root " + c.RuntimeRoot + " *)",
	} {
		c.apply(Settings{Enabled: true, Agent: agent, Scheduler: "crontab", Tasks: []string{"tool-inventory"}})
		c.now = c.now.AddDate(0, 1, 0)
		c.wake()
		if calls, _ := os.ReadFile(c.aiCalls); !strings.Contains(string(calls), want) {
			t.Errorf("%s 缺少 %q：%s", agent, want, calls)
		}
	}
	if status, err := c.Status(); err != nil || !strings.Contains(strings.Join(status.Gaps, ""), "尚未回報") {
		t.Errorf("AI 沒有回報應列為缺口：%v %v", status, err)
	}

	var paths []string
	must(t, filepath.WalkDir(c.RuntimeRoot, func(path string, _ os.DirEntry, err error) error {
		paths = append(paths, path)
		return err
	}))
	slices.Reverse(paths) // 先改內層
	for _, path := range paths {
		must(t, os.Chmod(path, 0o500))
	}
	t.Cleanup(func() {
		for _, path := range paths {
			os.Chmod(path, 0o700)
		}
	})
	if _, err := c.Status(); err != nil {
		t.Errorf("唯讀環境無法查詢：%v", err)
	}
}

// 啟用紀錄隨記憶庫帶走，只含可攜設定。啟用後才接入記憶庫時由喚醒補上，停用時移除。
func TestEnabledStateIsPortable(t *testing.T) {
	library := t.TempDir()
	c := newComputer(t)
	c.useAI("")
	c.apply(Settings{Enabled: true, Agent: "codex", Scheduler: "crontab", Workspace: "synthetic", Frequency: "low"})
	c.connect(library, false)
	if s, err := EnabledElsewhere(library); s != nil || err != nil {
		t.Fatalf("尚未記錄：%v %v", s, err)
	}
	c.wake()
	s, err := EnabledElsewhere(library)
	if err != nil || s == nil || !s.Enabled || s.Frequency != "low" || s.Agent != "codex" {
		t.Fatalf("%+v %v", s, err)
	}
	if all := strings.Join(list(t, library), "\n"); strings.Contains(all, "crontab") || strings.Contains(all, "synthetic") || strings.Contains(all, "agent_path") {
		t.Errorf("含本機設定：%s", all)
	}

	other := newComputer(t)
	other.connect(library, false)
	other.apply(Settings{Enabled: true, Frequency: "active"})
	must(t, other.SetManager())
	first := filepath.Join(library, "keeper-devices", "d-0000000000000000.json") // 排在所有設備之前
	must(t, os.WriteFile(first, []byte(`{"enabled":true,"frequency":"low"}`), 0o600))
	if s, err := EnabledElsewhere(library); err != nil || s.Frequency != "active" {
		t.Errorf("應採用管理電腦的設定：%+v %v", s, err)
	}
	must(t, os.Remove(first))
	other.apply(Settings{})
	c.apply(Settings{})
	if s, err := EnabledElsewhere(library); s != nil || err != nil {
		t.Errorf("全部停用後不應有紀錄：%+v %v", s, err)
	}

	// 記憶庫暫時不存在時告知，不另建一份。
	missing := filepath.Join(t.TempDir(), "missing")
	c.connect(missing, false)
	if warnings, err := c.Apply(Settings{Enabled: true}); err != nil || len(warnings) != 1 {
		t.Errorf("應告知未能記錄：%v %v", warnings, err)
	}
	if _, err := os.Stat(missing); err == nil {
		t.Error("不應建立記憶庫")
	}
}

// 停用後，舊喚醒、中斷或離線都不能讓啟用紀錄復活。
func TestDisabledStateIsNotRevived(t *testing.T) {
	enabled := func(library string) bool {
		t.Helper()
		s, err := EnabledElsewhere(library)
		must(t, err)
		return s != nil
	}
	setup := func() (*computer, string) {
		c, library := newComputer(t), t.TempDir()
		c.connect(library, false)
		c.apply(Settings{Enabled: true})
		return c, library
	}

	t.Run("喚醒途中停用", func(t *testing.T) {
		c, library := setup()
		c.Now = func() time.Time { // 喚醒已讀取啟用中的設定
			c.apply(Settings{})
			return c.now
		}
		c.wake()
		if enabled(library) {
			t.Error("舊喚醒寫回了啟用紀錄")
		}
	})
	t.Run("喚醒途中改設定", func(t *testing.T) {
		c, library := setup()
		c.Now = func() time.Time {
			c.apply(Settings{Enabled: true, Frequency: "low"})
			return c.now
		}
		c.wake()
		if s, err := EnabledElsewhere(library); err != nil || s.Frequency != "low" {
			t.Errorf("舊喚醒寫回了舊設定：%+v %v", s, err)
		}
	})
	t.Run("套用設定途中喚醒", func(t *testing.T) {
		c, library := setup()
		unlock, err := memory.Lock(c.statePath(applyLock))
		must(t, err)
		must(t, os.RemoveAll(filepath.Join(library, enabledDir)))
		c.wake()
		unlock()
		if enabled(library) {
			t.Error("另一個程序套用設定時不應寫入")
		}
	})
	t.Run("記憶庫離線時停用", func(t *testing.T) {
		c, library := setup()
		offline := library + "-offline"
		must(t, os.Rename(library, offline))
		if warnings, err := c.Apply(Settings{}); err != nil || len(warnings) != 1 {
			t.Errorf("應告知紀錄尚未移除：%v %v", warnings, err)
		}
		status, err := c.Status()
		must(t, err)
		if !strings.Contains(strings.Join(status.Gaps, "\n"), "啟用紀錄") {
			t.Errorf("應列為缺口：%v", status.Gaps)
		}
		must(t, os.Rename(offline, library))
		if !enabled(library) {
			t.Fatal("測試前提不成立")
		}
		_, err = c.Status()
		must(t, err)
		if enabled(library) {
			t.Error("恢復後應補做移除")
		}
	})
	t.Run("並行", func(t *testing.T) {
		c, library := setup()
		var wait sync.WaitGroup
		for range 8 {
			wait.Go(func() {
				for range 20 {
					c.Run(context.Background(), "orca")
					c.Run(context.Background(), "crontab")
				}
			})
		}
		c.apply(Settings{})
		wait.Wait()
		if enabled(library) {
			t.Error("並行喚醒寫回了啟用紀錄")
		}
	})
}
