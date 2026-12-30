package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"milktea-munin/keeper"
	"milktea-munin/memory"
)

// fakeSchedule 記錄排程項目，不碰系統排程。
type fakeSchedule struct {
	noScheduler
	installed bool
}

func (f *fakeSchedule) Install(keeper.Entry) error     { f.installed = true; return nil }
func (f *fakeSchedule) Remove(string) error            { f.installed = false; return nil }
func (f *fakeSchedule) Installed(string) (bool, error) { return f.installed, nil }

// settingsUser 建立隔離的使用者，排程以替代品取代，維護工作由各測試以 provideJob 登記。
func settingsUser(t *testing.T) (home string, schedule *fakeSchedule) {
	t.Helper()
	home, schedule = newUser(t), &fakeSchedule{}
	t.Setenv("MUNIN_EPHEMERAL", "0")
	t.Chdir(home)
	original := keeperSchedulers
	keeperSchedulers = func() []keeper.Scheduler { return []keeper.Scheduler{schedule} }
	jobs := keeperJobs
	keeperJobs = map[string]keeper.Job{}
	t.Cleanup(func() { keeperSchedulers, keeperJobs = original, jobs })
	return home, schedule
}

func settings(t *testing.T, wantCode int, args ...string) string {
	t.Helper()
	return munin(t, wantCode, append([]string{"settings"}, args...)...)
}

func set(pairs ...string) (args []string) {
	for _, pair := range pairs {
		args = append(args, "--set", pair)
	}
	return args
}

func wantMissing(t *testing.T, out string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if strings.Contains(slashed(out), slashed(part)) {
			t.Errorf("輸出不應包含 %q：\n%s", part, out)
		}
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// taskState 直接寫入 Keeper 狀態檔，模擬先前喚醒的結果。
func taskState(t *testing.T, home, tasks string) {
	t.Helper()
	write(t, filepath.Join(home, ".munin", "keeper", "state.json"), `{"last_wake":"2026-01-05T09:00:00Z","tasks":{`+tasks+`}}`)
}

func provideJob(t *testing.T, name string) {
	t.Helper()
	real, registered := keeperJobs[name]
	keeperJobs[name] = keeper.Job{
		Check: func(context.Context) (bool, error) { return false, nil },
		Run:   func(context.Context) (keeper.Outcome, error) { return keeper.Outcome{}, nil },
	}
	t.Cleanup(func() {
		if delete(keeperJobs, name); registered {
			keeperJobs[name] = real
		}
	})
}

func TestSettingsShowEveryArea(t *testing.T) {
	_, schedule := settingsUser(t)
	memoryInit(t, exitOK)
	out := settings(t, exitOK)
	wantContains(t, out, "memory_sources = both（產品預設）", "write_strategy = mixed", "write_density = minimal", "history_import = index",
		"conflict_handling = evidence", "forget_action = forget", "sync_storage = git", "sync_content = standard", "sync_timing = auto",
		"notify_mode = important", "隨拋聊天：read-only", "尚未使用環境備份", "Keeper：未啟用", "update.mode = confirm",
		"功能尚未提供", "本機保存：記憶庫可寫入", "遠端同步：純本機，未跨設備同步", "維護工作：Keeper 未啟用", "不檢查更新", "待處理：無")
	wantMissing(t, out, "已同步", "已完成")
	if schedule.installed {
		t.Error("查看設定不應建立排程")
	}

	// 功能登記後不再標示尚未提供。
	provideJob(t, "history-index")
	before := strings.Count(out, "功能尚未提供")
	if after := strings.Count(settings(t, exitOK), "功能尚未提供"); after != before-1 {
		t.Errorf("登記 history-index 後尚未提供的數量為 %d，原本 %d", after, before)
	}
}

// 每項設定套用後重讀一致，且不啟用其他功能。
func TestSettingsApplyAndReadBack(t *testing.T) {
	home, schedule := settingsUser(t)
	settings(t, exitOK, set("notify_mode=quiet", "keeper.frequency=active", "update.mode=manual")...)
	config := readFile(t, filepath.Join(home, ".munin", "config.json"))
	wantContains(t, config, `"notify_mode": "quiet"`, `"frequency": "active"`, `"mode": "manual"`)
	wantMissing(t, config, "memory_enabled", "data_root", `"environment"`, `"enabled": true`)
	if _, err := os.Stat(filepath.Join(home, "agents-memory")); err == nil || schedule.installed {
		t.Error("修改設定不應建立記憶庫或排程")
	}

	memoryInit(t, exitOK)
	pairs := []string{"memory_sources=daily", "write_strategy=manual", "write_density=balanced", "history_import=off", "conflict_handling=ask",
		"forget_action=archive", "sync_storage=local", "sync_content=memory-only", "sync_timing=manual", "notify_mode=instant",
		"keeper.sync=3h", "keeper.tasks=tool-inventory, git-sync", "update.auto_allow=minor"}
	out := settings(t, exitOK, set(pairs...)...)
	shown := settings(t, exitOK)
	for _, pair := range pairs {
		key, value, _ := strings.Cut(pair, "=")
		wantContains(t, strings.ReplaceAll(out, ",", ", "), key+" = "+value)
		if !strings.HasPrefix(key, "keeper.") && key != "notify_mode" {
			wantContains(t, shown, key+" = "+value)
		}
	}
	wantContains(t, shown, "全域設定", "Keeper：未啟用")
	wantContains(t, readFile(t, filepath.Join(home, "agents-memory", "settings.json")), `"write_density": "balanced"`)
	wantContains(t, readFile(t, filepath.Join(home, ".munin", "config.json")), `"frequency": "active"`, `"mode": "manual"`)

	// 本機值優先於全域值，如實說明目前採用哪一層。先前的本機 quiet 仍有效。
	wantContains(t, out, "已保存於全域設定，目前對話採用優先的本機設定")
	wantContains(t, settings(t, exitOK, append(set("notify_mode="), "--layer", "local")...), "notify_mode = instant（全域設定）")

	// 專案設定只影響該專案。
	settings(t, exitOK, append(set("write_density=full"), "--layer", "project", "--project", "p-a")...)
	wantContains(t, settings(t, exitOK, "--project", "p-a"), "write_density = full（專案設定）")
	wantContains(t, settings(t, exitOK, "--project", "p-b"), "write_density = balanced（全域設定）")
}

func TestSettingsRejectedWithoutChanges(t *testing.T) {
	home, _ := settingsUser(t)
	memoryInit(t, exitOK)
	settings(t, exitOK, set("notify_mode=important")...)
	before := snapshot(t, home)
	for _, args := range [][]string{
		set("unknown=1"), set("write_density"), set("write_density=huge"), set("keeper=maybe"), set("keeper.manager=d-0000000000000000"),
		set("write_density=full", "write_density=minimal"), set("write_density=full", "unknown=1"), {"--confirm"}, {"--layer", "local"}, {"extra"},
		append(set("write_density=full"), "--layer", "default"), append(set("sync_content=memory-only"), "--layer", "project", "--project", "p-a"),
	} {
		settings(t, exitUsage, args...)
	}
	// 擴大同步與分析範圍，或更換執行檔來源，須由本人確認。
	for _, pair := range []string{"sync_content=with-history", "history_import=full", "update.source=https://example.invalid/munin"} {
		wantContains(t, settings(t, exitNeedsConfirm, set("write_density=full", pair)...), "尚未變更任何設定", "--confirm")
	}
	settings(t, exitFailed, set("environment.mode=single")...)
	wantSame(t, before, snapshot(t, home))
	settings(t, exitOK, append(set("sync_content=with-history"), "--confirm")...)
	settings(t, exitOK, set("sync_content=with-history")...) // 重複套用不必再確認
	settings(t, exitOK, set("sync_content=memory-only")...)
	settings(t, exitNeedsConfirm, set("sync_content=")...)
	settings(t, exitOK, set("sync_storage=git")...) // 與預設相同
	settings(t, exitOK, set("sync_storage=local")...)
	settings(t, exitNeedsConfirm, set("sync_storage=git")...) // 會恢復同步
	settings(t, exitNeedsConfirm, set("sync_storage=")...)

	settings(t, exitFailed, append(set("update.source=http://example.invalid"), "--confirm")...)
	out := settings(t, exitFailed, set("keeper.frequency=hourly", "update.mode=manual", "write_density=full")...)
	wantContains(t, out, "未完成：keeper.frequency", "另有 2 項尚未處理")
	wantContains(t, settings(t, exitOK), "write_density = minimal", "update.mode = confirm", "keeper.frequency = balanced")

	// 唯讀的對話不能改寫偏好。
	t.Setenv("MUNIN_EPHEMERAL", "1")
	wantContains(t, settings(t, exitFailed, set("write_density=full")...), "受限")
}

func TestSettingsControlKeeper(t *testing.T) {
	home, schedule := settingsUser(t)
	memoryInit(t, exitOK)
	out := settings(t, exitOK, set("keeper=on")...)
	wantContains(t, out, "keeper = on")
	if !schedule.installed {
		t.Fatal("啟用後沒有排程")
	}
	wantContains(t, settings(t, exitOK), "Keeper：已啟用，排程 orca（已登記），頻率 balanced", "沒有排入的工作")
	settings(t, exitOK, set("keeper.manager=this")...)
	settings(t, exitOK, set("keeper.manager=this")...)

	// 取代既有的管理電腦前先確認。
	manager := filepath.Join(home, "agents-memory", "keeper.json")
	write(t, manager, `{"manager":"d-0123456789abcdef"}`)
	wantContains(t, settings(t, exitNeedsConfirm, set("keeper.manager=this", "keeper=off")...), "d-0123456789abcdef", "尚未變更任何設定")
	wantContains(t, readFile(t, manager), "d-0123456789abcdef")
	wantContains(t, settings(t, exitOK), "keeper.manager = d-0123456789abcdef")
	if !schedule.installed {
		t.Error("確認前不應停用 Keeper")
	}
	wantContains(t, settings(t, exitOK, append(set("keeper.manager=this"), "--confirm")...), "keeper.manager = this")
	wantMissing(t, readFile(t, manager), "d-0123456789abcdef")

	settings(t, exitOK, set("keeper=off")...)
	if schedule.installed {
		t.Error("停用後仍有排程")
	}
}

func TestSettingsChangeEnvironmentMode(t *testing.T) {
	m := newMachine(t, apt("ripgrep", "14"))
	settingsSchedulers := keeperSchedulers
	keeperSchedulers = func() []keeper.Scheduler { return nil }
	t.Cleanup(func() { keeperSchedulers = settingsSchedulers })
	m.apply(exitOK, "items:\n  - {id: 'apt:ripgrep', purpose: 搜尋, category: required}\n")
	common := m.read("agents-memory", "environment", "common", "requirements.yaml")
	wantContains(t, settings(t, exitNeedsConfirm, set("environment.mode=independent", "notify_mode=quiet")...), "名稱", "environment.profile", "另有 1 項尚未處理")
	wantContains(t, settings(t, exitOK, set("environment.mode=independent", "environment.profile=laptop")...), "environment.mode = independent")
	wantContains(t, settings(t, exitOK), "environment.profile = laptop", "Memory：未啟用", "notify_mode = important")
	wantContains(t, m.read("agents-memory", "environment", "profiles", "laptop.yaml"), "apt:ripgrep")
	if m.read("agents-memory", "environment", "common", "requirements.yaml") != common {
		t.Error("改為獨立清單不應改動共用需求")
	}
}

// 本機、遠端、更新與無待辦各自顯示，不合併成完成。
func TestHealthKeepsEachResultApart(t *testing.T) {
	home, _ := settingsUser(t)
	memoryInit(t, exitOK)
	library := filepath.Join(home, "agents-memory")
	gitIn(t, library, "init", "-q")
	gitIn(t, library, "remote", "add", "origin", filepath.Join(home, "synthetic.git"))
	for _, name := range []string{"git-sync", "tool-inventory", "orca-config-check"} {
		provideJob(t, name)
	}
	settings(t, exitOK, set("keeper=on")...)

	idle := `{"last_run":"2026-01-05T09:00:00Z","result":"idle"}`
	taskState(t, home, `"git-sync":`+idle+`,"tool-inventory":`+idle+`,"orca-config-check":`+idle)
	out := settings(t, exitOK)
	wantContains(t, out, "本次未執行同步，無法確認是否最新", "維護工作：無待辦 3 項", "待處理：無")
	if told := munin(t, exitOK, "notices"); told != "" {
		t.Errorf("無待辦時不應通知：%s", told)
	}

	taskState(t, home, `"git-sync":{"result":"failed","error":"offline"},"tool-inventory":{"result":"failed","error":"storage"},"orca-config-check":`+idle)
	write(t, filepath.Join(home, ".munin", "update", "state.json"),
		`{"checked_at":"2026-01-05T09:00:00Z","current":"dev","latest":"v1.1.0","result":"restored"}`)
	out = settings(t, exitOK)
	wantContains(t, out, "本機保存：記憶庫可寫入", "最近一次補同步：未完成（offline），本機內容仍保留", "維護工作：未完成 2 項、無待辦 1 項",
		"遠端：尚未同步（offline）", "本機：tool-inventory 無法儲存", "版本：更新失敗，已恢復 dev")
	wantMissing(t, out, "已完成", "待處理：無")
}

func TestLibraryFailureIsNeverHealthy(t *testing.T) {
	home, _ := settingsUser(t)
	memoryInit(t, exitOK)
	library := filepath.Join(home, "agents-memory")
	if err := os.Rename(library, library+"-moved"); err != nil {
		t.Fatal(err)
	}
	wantContains(t, settings(t, exitOK), "本機保存：記憶庫目前無法寫入", "遠端同步：無法確認")
	wantContains(t, munin(t, exitOK, "notices"), "本機：記憶庫目前無法寫入")
	settings(t, exitFailed, set("write_density=full")...)
	if _, err := os.Stat(library); err == nil {
		t.Error("不應另建記憶庫")
	}

	write(t, filepath.Join(home, ".munin", "config.json"), "損壞")
	wantContains(t, settings(t, exitFailed), "無法確認記憶授權")
	wantContains(t, munin(t, exitFailed, "notices"), "無法確認記憶授權")
	settings(t, exitFailed, set("notify_mode=quiet")...)
	if got := readFile(t, filepath.Join(home, ".munin", "config.json")); got != "損壞" {
		t.Errorf("損壞的設定被覆寫：%s", got)
	}
}

// 預設集中待決與失敗，安靜只留重大風險，即時另含例行成功。相同狀態只告知一次。
func TestNoticeModes(t *testing.T) {
	home, _ := settingsUser(t)
	memoryInit(t, exitOK)
	for _, name := range []string{"skills-update-check", "tool-inventory", "orca-config-check", "progress-summary"} {
		provideJob(t, name)
	}
	settings(t, exitOK, set("keeper=on")...)
	tasks := func(decisions int) {
		taskState(t, home, fmt.Sprintf(`"tool-inventory":{"last_run":"2026-01-05T09:00:00Z","result":"pending","decisions":%d},
			"orca-config-check":{"last_run":"2026-01-05T09:00:00Z","result":"done"},
			"skills-update-check":{"result":"failed","error":"offline"},"progress-summary":{"result":"failed","error":"storage"}`, decisions))
	}
	tasks(2)
	risk, failure, pending, success := "progress-summary 無法儲存", "skills-update-check 未完成（offline）", "待決：tool-inventory 2 項", "orca-config-check 已完成"
	reset := func(mode string) {
		os.Remove(filepath.Join(home, ".munin", "notices.json"))
		settings(t, exitOK, set("notify_mode="+mode)...)
	}

	reset("quiet")
	out := munin(t, exitOK, "notices")
	wantContains(t, out, risk)
	wantMissing(t, out, failure, pending, success)
	wantContains(t, munin(t, exitOK, "keeper-status"), "通知模式：安靜")

	reset("instant")
	wantContains(t, munin(t, exitOK, "notices"), risk, failure, pending, success)

	reset("important")
	out = munin(t, exitOK, "notices")
	wantContains(t, out, risk, failure, pending)
	wantMissing(t, out, success)
	quiet := func(what string) {
		t.Helper()
		if out := munin(t, exitOK, "notices"); out != "" {
			t.Errorf("%s 不應重複通知：%s", what, out)
		}
	}
	quiet("相同狀態")
	tasks(1)
	quiet("待決減少")
	tasks(3)
	out = munin(t, exitOK, "notices")
	wantContains(t, out, "待決：tool-inventory 3 項")
	wantMissing(t, out, risk)

	// 解決後再次發生時重新告知。
	taskState(t, home, `"skills-update-check":{"last_run":"2026-01-05T09:00:00Z","result":"idle"}`)
	quiet("已解決")
	tasks(1)
	wantContains(t, munin(t, exitOK, "notices"), risk, failure, "tool-inventory 1 項")
}

func TestNoticesHideRestrictedContent(t *testing.T) {
	home, _ := settingsUser(t)
	memoryInit(t, exitOK)
	library := filepath.Join(home, "agents-memory")
	write(t, filepath.Join(library, "private", "synthetic-secret.md"), "synthetic-body\n")
	gitIn(t, library, "init", "-q")
	gitIn(t, library, "add", "-f", "private")
	munin(t, exitOK, "memory-access", "--limit", "project:p-hidden=isolated")
	settings(t, exitOK, append(set("notify_mode=quiet"), "--project", "none")...)

	// 隔離的對話得不到任何狀態，也不會把通知標成已告知。
	if out := munin(t, exitOK, "notices", "--project", "p-hidden"); out != "" {
		t.Errorf("隔離的對話不應取得通知：%s", out)
	}
	out := munin(t, exitOK, "notices", "--project", "none")
	wantContains(t, out, "本機限定內容已被 Git 追蹤")
	wantMissing(t, out+readFile(t, filepath.Join(home, ".munin", "notices.json")), "synthetic", "p-hidden", home)
}

func TestNoticesLeaveNewUsersAlone(t *testing.T) {
	home, _ := settingsUser(t)
	if out := munin(t, exitOK, "notices"); out != "" {
		t.Errorf("尚未使用時不應通知：%s", out)
	}
	if files := snapshot(t, home); len(files) > 0 {
		t.Errorf("尚未使用時不應建立檔案：%v", names(files))
	}
}

// 設定入口觸發有節流的版本檢查，失敗時照實顯示且不影響設定。
func TestSettingsCheckForUpdates(t *testing.T) {
	home, _ := settingsUser(t)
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
	version, updateSource = "v1.0.0", server.URL
	t.Cleanup(func() { version, updateSource = oldVersion, oldSource })

	settings(t, exitOK, set("update.mode=manual")...)
	wantContains(t, settings(t, exitOK), "版本更新：尚未檢查")
	if requests != 0 {
		t.Fatal("手動模式不應連線")
	}
	settings(t, exitOK, set("update.mode=")...)
	wantContains(t, settings(t, exitOK), "版本更新：無法檢查新版本，仍使用 v1.0.0", "本次檢查或更新未完成", "notify_mode = important")
	wantContains(t, munin(t, exitOK, "notices"), "無法檢查新版本")
	settings(t, exitOK)
	if requests != 1 {
		t.Errorf("一小時內重複檢查：%d 次", requests)
	}

	online = true
	state := filepath.Join(home, ".munin", "update", "state.json")
	write(t, state, strings.Replace(readFile(t, state), time.Now().UTC().Format("2006-"), "2020-", 1))
	wantContains(t, settings(t, exitOK), "有新版本 v1.1.0 待確認，尚未變更")
	wantContains(t, munin(t, exitOK, "notices"), "待決：有新版本 v1.1.0")

	// 使用者已自行換成新版，舊紀錄不再列為待決。
	version = "v1.1.0"
	out := settings(t, exitOK)
	wantContains(t, out, "尚未以目前版本檢查", "待處理：無")
}

// 明確要求且保存成功才回覆已記住，例行保存依模式決定，沒有保存時不給任何通知。
func TestSavedNotice(t *testing.T) {
	home, _ := settingsUser(t)
	runtimeRoot := filepath.Join(home, ".munin")
	for _, test := range []struct{ mode, requested, routine string }{
		{noticeImportant, "已記在共同記憶庫", "不需告知"}, {noticeQuiet, "已記在共同記憶庫", "不需告知"}, {noticeInstant, "已記在共同記憶庫", "已保存於本機"},
	} {
		settings(t, exitOK, set("notify_mode="+test.mode)...)
		notice := func(requested, saved bool) string {
			var out strings.Builder
			printSavedNotice(&out, runtimeRoot, memory.Context{Project: memory.None}, requested, saved)
			return out.String()
		}
		wantContains(t, notice(true, true), test.requested)
		wantContains(t, notice(false, true), test.routine)
		if out := notice(true, false) + notice(false, false); out != "" {
			t.Errorf("%s：沒有保存時不應通知：%s", test.mode, out)
		}
	}
	settings(t, exitOK, append(set("notify_mode="), "--layer", "local")...)
	memoryInit(t, exitOK)
	project := newProject(t, filepath.Join(home, "demo"), "合成")
	wantContains(t, munin(t, exitOK, "project-update", "--dir", project, "--progress", "第一步"), "不需告知使用者")
	settings(t, exitOK, set("notify_mode=instant")...)
	seen := versionID.FindString(munin(t, exitOK, "project-show", "--dir", project))
	wantContains(t, munin(t, exitOK, "project-update", "--dir", project, "--seen", seen, "--progress", "第二步"), "告知使用者已保存於本機")
	wantMissing(t, munin(t, exitNeedsConfirm, "project-update", "--dir", project, "--seen", seen, "--progress", "第三步"), "通知：")
}

// noticeLines 回傳輸出中指示如何告知使用者的行。
func noticeLines(out string) (lines []string) {
	for line := range strings.Lines(out) {
		if strings.HasPrefix(line, "通知：") {
			lines = append(lines, strings.TrimSpace(line))
		}
	}
	return lines
}

func wantNotice(t *testing.T, what, out string, want ...string) {
	t.Helper()
	if got := noticeLines(out); !slices.Equal(got, want) {
		t.Errorf("%s：通知為 %q，預期 %q\n%s", what, got, want, out)
	}
}

const rememberedNotice = "通知：回覆使用者「已記在共同記憶庫」"

// 只有實際存入新內容才指示告知，明確要求者一律回覆，例行保存依通知模式。
func TestMemoryWriteNoticeFollowsResult(t *testing.T) {
	routine := map[string]string{
		noticeImportant: "通知：例行保存，不需告知使用者", noticeQuiet: "通知：例行保存，不需告知使用者", noticeInstant: "通知：告知使用者已保存於本機",
	}
	for mode, routineNotice := range routine {
		for basis, saved := range map[string]string{"requested": rememberedNotice, "confirmed": routineNotice, "handoff": routineNotice} {
			t.Run(mode+"/"+basis, func(t *testing.T) {
				library := newMemory(t)
				settings(t, exitOK, set("notify_mode="+mode)...)
				save := func(wantCode int, title, body string, more ...string) string {
					t.Helper()
					return remember(t, wantCode, append([]string{"--basis", basis, "--kind", "daily", "--scope", "domain:docs", "--title", title, "--body", body}, more...)...)
				}
				out := save(exitOK, "主題", "合成內容。")
				wantContains(t, out, "本機：已保存")
				wantNotice(t, "已保存", out, saved)
				first := only(t, stored(t, library, "active"))

				before := snapshot(t, library)
				out = save(exitOK, "主題", "合成內容。")
				wantContains(t, out, "本機：無變化")
				wantNotice(t, "重複內容", out)
				out = save(exitUsage, "", "合成內容。")
				wantContains(t, out, "本機：未保存")
				wantNotice(t, "缺少標題", out)
				out = save(exitUsage, "憑證", "password: synthetic-value-1")
				wantContains(t, out, "本機：未保存")
				wantNotice(t, "明確憑證", out)
				out = save(exitNeedsConfirm, "提示詞", "密碼存在管理員")
				wantContains(t, out, "本機：未保存")
				wantNotice(t, "提到標示詞", out)
				wantSame(t, before, snapshot(t, library))

				folder := filepath.Join(library, "daily")
				if err := os.Chmod(folder, 0o500); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { os.Chmod(folder, 0o700) })
				if f, err := os.Create(filepath.Join(folder, "probe")); err == nil {
					f.Close()
					t.Skip("目前帳號不受目錄權限限制")
				}
				out = save(exitFailed, "另一主題", "無法寫入。")
				wantContains(t, out, "本機：未保存")
				wantNotice(t, "無法寫入", out)
				if err := os.Chmod(folder, 0o700); err != nil {
					t.Fatal(err)
				}
				wantSame(t, before, snapshot(t, library))

				out = save(exitNeedsConfirm, "主題", "不同的內容。")
				wantContains(t, out, "已另存為待確認")
				wantNotice(t, "待確認", out)
				if e := only(t, stored(t, library, "active")); e.Version() != first.Version() {
					t.Errorf("待確認時改動了有效內容：%+v", e)
				}
			})
		}
	}
}

// 採用是使用者本人決定保存，與明確要求記住相同。捨棄與未執行的決定不確認已記住。
func TestPendingNoticeFollowsDecision(t *testing.T) {
	for _, mode := range []string{noticeImportant, noticeQuiet, noticeInstant} {
		library := newMemory(t)
		settings(t, exitOK, set("notify_mode="+mode)...)
		remember(t, exitOK, preference("語言", "中文。")...)
		out := remember(t, exitNeedsConfirm, preference("語言", "英文。")...)
		wantNotice(t, mode+" 列出待確認", munin(t, exitOK, "memory-pending"))
		discarded := decide(t, exitOK, out, "捨棄")
		wantContains(t, discarded, "已捨棄待確認內容")
		wantNotice(t, mode+" 捨棄", discarded)

		out = remember(t, exitNeedsConfirm, preference("語言", "日文。")...)
		active := only(t, stored(t, library, "active"))
		remember(t, exitOK, "--basis", "requested", "--id", active.ID, "--seen", active.Version(), "--body", "法文。")
		out = decide(t, exitNeedsConfirm, out, "採用")
		wantNotice(t, mode+" 現值已改變", out)
		accepted := decide(t, exitOK, out, "採用")
		wantContains(t, accepted, "本機：已保存")
		wantNotice(t, mode+" 採用", accepted, rememberedNotice)
	}
}

// pendingLine 是集中清單中代表記憶待確認內容的一行。
func pendingLine(count int) string {
	return fmt.Sprintf("  - 待決：記憶待確認 %d 項，執行 munin memory-pending 查看並決定\n", count)
}

// candidate 保存同主題的兩份內容，後者成為待確認，回傳含決定命令的輸出。
func candidate(t *testing.T, title, scope string) string {
	t.Helper()
	args := []string{"--basis", "requested", "--kind", "daily", "--scope", scope, "--title", title, "--body"}
	remember(t, exitOK, append(args, title+"的內容。")...)
	return remember(t, exitNeedsConfirm, append(args, title+"的新內容。")...)
}

// 設定中心一律列出記憶的待確認內容，notices 依通知模式，兩者的數量都與同一個對話執行 memory-pending 的結果相同。
func TestPendingMemoryIsListed(t *testing.T) {
	for _, mode := range []string{noticeImportant, noticeQuiet, noticeInstant} {
		for _, content := range []string{"沒有候選", "只有隔離專案的候選", "有候選"} {
			t.Run(mode+"/"+content, func(t *testing.T) {
				settingsUser(t)
				memoryInit(t, exitOK)
				library, _ := filepath.Abs("agents-memory")
				register := func(name string) string {
					return idIn(t, munin(t, exitOK, "project-update", "--dir", newProject(t, filepath.Join(t.TempDir(), name), name), "--summary", "合成專案"))
				}
				hidden, view := register("hidden"), register("view")
				settings(t, exitOK, set("notify_mode="+mode)...)
				count := 0
				if content != "沒有候選" {
					candidate(t, "合成隱藏主題", "project:"+hidden)
				}
				if content == "有候選" {
					candidate(t, "合成主題甲", "global")
					candidate(t, "合成主題乙", "project:"+view)
					// 標記之後可能還有候選，memory-pending 每個檔案列為一項。
					write(t, filepath.Join(library, "daily", "2026-01-04.md"), "# 合成筆記\n-----BEGIN "+"PRIVATE KEY-----\n")
					count = 3
				}
				munin(t, exitOK, "memory-access", "--limit", "project:"+hidden+"=isolated", "--limit", "project:"+view+"=read-only")
				record := filepath.Join(filepath.Dir(library), ".munin", "notices.json")
				for _, c := range []struct {
					name, project, ephemeral, claude string
					settings, pending                int
				}{
					{"一般", "none", "0", "", exitOK, exitOK},
					{"唯讀專案", view, "0", "", exitOK, exitOK},
					{"隨拋", "none", "1", "", exitOK, exitOK},
					{"隔離專案", hidden, "0", "", exitFailed, exitFailed},
					{"未接入的帳號", "none", "0", "1", exitOK, exitFailed},
				} {
					t.Setenv("MUNIN_EPHEMERAL", c.ephemeral)
					t.Setenv("CLAUDECODE", c.claude)
					os.Remove(record)
					shown := settings(t, c.settings, "--project", c.project)
					told := munin(t, exitOK, "notices", "--project", c.project)
					pending := munin(t, c.pending, "memory-pending", "--project", c.project)
					_, attention, _ := strings.Cut(shown, "待處理：")
					wantMissing(t, attention+told, "合成", "daily", library, hidden, view)
					switch {
					case c.pending != exitOK:
						wantMissing(t, shown+told, "待決：")
						if c.settings == exitOK {
							wantContains(t, shown, "待處理：無（不含記憶的待確認內容，這次對話無權查看）")
						}
						if _, err := os.Stat(record); err == nil {
							t.Errorf("%s：無權查看時不應記下已告知", c.name)
						}
					case count == 0:
						wantContains(t, pending, "待確認：0 項")
						wantContains(t, shown, "待處理：無\n")
						if told != "" {
							t.Errorf("%s：沒有待確認內容卻通知：%s", c.name, told)
						}
					default:
						wantContains(t, pending, fmt.Sprintf("待確認：%d 項", count))
						if strings.Count(shown, pendingLine(count)) != 1 || strings.Contains(shown, "待處理：無") {
							t.Errorf("%s：設定中心應列出一行 %d 項：\n%s", c.name, count, shown)
						}
						want := "需要告知使用者：\n" + pendingLine(count) + "詳情可執行 munin settings 查看。\n"
						if mode == noticeQuiet {
							want = ""
						}
						if told != want {
							t.Errorf("%s：通知為 %q，預期 %q", c.name, told, want)
						}
					}
				}
			})
		}
	}
}

// 每項待確認內容各告知一次，解決後移除，再次發生時重新告知。看不到的對話不影響紀錄。
func TestPendingMemoryIsToldOnce(t *testing.T) {
	home, _ := settingsUser(t)
	memoryInit(t, exitOK)
	onDay(t, "2026-01-05")
	record := filepath.Join(home, ".munin", "notices.json")
	day := filepath.Join(home, "agents-memory", "daily", "2026-01-05.md")
	quiet := func(what string) {
		t.Helper()
		if out := munin(t, exitOK, "notices"); out != "" {
			t.Errorf("%s 不應通知：%s", what, out)
		}
	}
	tells := func(count int) {
		t.Helper()
		wantContains(t, munin(t, exitOK, "notices"), pendingLine(count))
		quiet("相同狀態")
	}

	settings(t, exitOK, set("notify_mode=quiet")...)
	first := candidate(t, "合成主題甲", "global")
	quiet("安靜模式")
	settings(t, exitOK, set("notify_mode=important")...)
	tells(1) // 安靜期間沒有標成已告知
	second := candidate(t, "合成主題乙", "global")
	tells(2)

	t.Setenv("CLAUDECODE", "1")
	quiet("未接入的帳號")
	t.Setenv("CLAUDECODE", "")
	quiet("其他對話看不到之後")

	decide(t, exitOK, first, "捨棄")
	quiet("解決一項")
	candidate(t, "合成主題丙", "global")
	tells(2) // 數量與上次告知相同，但有一項是新的
	wantMissing(t, readFile(t, record), "合成", "daily", "m-")

	before := readFile(t, day)
	decide(t, exitOK, second, "採用")
	quiet("採用一項")
	write(t, day, before)
	tells(2) // 已解決的一項再次出現

	if err := os.Chmod(day, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(day, 0o600) })
	if _, err := os.ReadFile(day); err == nil {
		t.Skip("目前帳號不受檔案權限限制")
	}
	munin(t, exitFailed, "memory-pending")
	unknown := "記憶：無法確認有沒有待確認內容，執行 munin memory-pending 查看原因"
	shown := settings(t, exitOK)
	wantContains(t, shown, unknown)
	wantMissing(t, shown, "待處理：無", filepath.Base(day))
	wantContains(t, munin(t, exitOK, "notices"), unknown)
	quiet("相同的讀取失敗")
	if err := os.Chmod(day, 0o600); err != nil {
		t.Fatal(err)
	}
	quiet("恢復讀取後的既有事項")
	wantMissing(t, readFile(t, record), "error")
}

// 隔離的對話不能經設定入口查看或修改共用狀態，唯讀的對話只能查看。
func TestSettingsRespectAccess(t *testing.T) {
	home, _ := settingsUser(t)
	memoryInit(t, exitOK)
	munin(t, exitOK, "memory-access", "--limit", "project:p-hidden=isolated", "--limit", "project:p-other=isolated", "--limit", "project:p-view=read-only")
	write(t, filepath.Join(home, "agents-memory", "keeper.json"), `{"manager":"d-0123456789abcdef"}`)
	before := snapshot(t, home)
	for _, args := range [][]string{nil, set("update.mode=manual"), set("keeper.manager=this"), append(set("keeper.frequency=low"), "--confirm")} {
		// 沒有提供專案時套用最嚴的限制。
		for _, project := range [][]string{{"--project", "p-hidden"}, nil} {
			out := settings(t, exitFailed, append(project, args...)...)
			wantContains(t, out, "受限")
			wantMissing(t, out, home, "p-other", "p-hidden", "d-0123456789abcdef", "本機保存", "memory_sources")
		}
	}
	for _, pair := range []string{"update.mode=manual", "keeper.frequency=low", "notify_mode=quiet"} {
		wantContains(t, settings(t, exitFailed, append(set(pair), "--project", "p-view")...), "受限")
	}
	wantSame(t, before, snapshot(t, home))
	wantContains(t, settings(t, exitOK, "--project", "p-view"), "update.mode = confirm", "project:p-other=isolated")
	settings(t, exitOK, append(set("update.mode=manual"), "--project", "none")...)
}

// 授權無法讀取時停止提供與消耗通知，修復後獲授權的對話仍會收到。
func TestUnreadableAccessStopsNoticesAndSettings(t *testing.T) {
	home, _ := settingsUser(t)
	memoryInit(t, exitOK)
	library := filepath.Join(home, "agents-memory")
	write(t, filepath.Join(library, "private", "note.md"), "synthetic-body\n")
	gitIn(t, library, "init", "-q")
	gitIn(t, library, "add", "-f", "private")
	config := filepath.Join(home, ".munin", "config.json")
	valid := readFile(t, config)
	for _, broken := range []string{`"ephemeral_access": "bad"`, `"access_limits": {"projct:p-hidden": "isolated"}`} {
		write(t, config, strings.Replace(valid, "{", "{"+broken+",", 1))
		for _, project := range []string{"p-hidden", "none"} {
			out := munin(t, exitFailed, "notices", "--project", project)
			wantContains(t, out, "無法確認記憶授權")
			wantMissing(t, out, "Git", "p-hidden", home)
			out = settings(t, exitFailed, "--project", project)
			wantContains(t, out, "無法確認記憶授權")
			wantMissing(t, out, "Git", "p-hidden", home, "memory_sources")
		}
		settings(t, exitFailed, set("update.mode=manual")...)
	}
	if _, err := os.Stat(filepath.Join(home, ".munin", "notices.json")); err == nil {
		t.Error("無法確認授權時不應記下已告知")
	}
	write(t, config, valid)
	wantContains(t, munin(t, exitOK, "notices"), "本機限定內容已被 Git 追蹤")
}

// 已告知的失敗惡化為重大風險時，各模式都要重新告知。
func TestWorseFailureIsToldAgain(t *testing.T) {
	home, _ := settingsUser(t)
	memoryInit(t, exitOK)
	provideJob(t, "tool-inventory")
	settings(t, exitOK, set("keeper=on")...)
	fail := func(kind string) string {
		taskState(t, home, `"tool-inventory":{"result":"failed","error":"`+kind+`"}`)
		return munin(t, exitOK, "notices")
	}
	for _, mode := range []string{"important", "quiet", "instant"} {
		settings(t, exitOK, set("notify_mode=important")...)
		wantContains(t, fail("offline"), "未完成（offline）")
		settings(t, exitOK, set("notify_mode="+mode)...)
		wantContains(t, fail("storage"), "tool-inventory 無法儲存")
		if out := fail("storage"); out != "" {
			t.Errorf("%s：相同的重大風險不應重複告知：%s", mode, out)
		}
	}
}

// 連帶改變的設定也要顯示，不能說成未變更。
func TestSettingsReportLinkedChanges(t *testing.T) {
	m := newMachine(t, apt("ripgrep", "14"))
	schedule := &fakeSchedule{}
	original := keeperSchedulers
	keeperSchedulers = func() []keeper.Scheduler { return []keeper.Scheduler{schedule} }
	t.Cleanup(func() { keeperSchedulers = original })
	m.apply(exitOK, "items:\n  - {id: 'apt:ripgrep', purpose: 搜尋, category: required}\n")
	settings(t, exitOK, set("environment.mode=independent", "environment.profile=laptop")...)
	settings(t, exitOK, set("environment.mode=layered", "environment.profile=desk")...)

	wantContains(t, settings(t, exitOK, set("environment.profile=laptop")...), "environment.profile = laptop", "environment.mode = independent（隨之改變，原為 layered）")
	wantContains(t, settings(t, exitOK, set("environment.mode=single")...), "environment.mode = single", "environment.profile = （未指定）（隨之改變，原為 laptop）")
	wantContains(t, settings(t, exitOK, set("keeper=on")...), "keeper = on", "keeper.scheduler = orca（隨之改變，原為 （未指定））")
	wantMissing(t, settings(t, exitOK, set("keeper=on")...), "隨之改變")
}

func TestSettingsTaskListIgnoresEmptyItems(t *testing.T) {
	settingsUser(t)
	for _, list := range []string{"git-sync,", ",git-sync", "git-sync,, "} {
		out := settings(t, exitOK, set("keeper.tasks="+list, "update.mode=manual")...)
		wantContains(t, out, "keeper.tasks = git-sync\n", "update.mode = manual")
	}
	wantContains(t, settings(t, exitOK, set("keeper.tasks=git-sync, tool-inventory")...), "keeper.tasks = git-sync,tool-inventory")
	wantContains(t, settings(t, exitOK, set("keeper.tasks=,")...), "keeper.tasks = （未指定）")
}

// Keeper 啟動的 AI 沒有使用者可告知，不取用也不標記通知，留給下一個對話。
func TestUnattendedConversationLeavesNotices(t *testing.T) {
	home := newUser(t)
	memoryInit(t, exitOK)
	taskState(t, home, `"tool-inventory":{"result":"pending","decisions":1}`)
	t.Setenv("MUNIN_UNATTENDED", "1")
	if out := munin(t, exitOK, "notices"); out != "" {
		t.Errorf("無人值守的對話取用了通知：%s", out)
	}
	t.Setenv("MUNIN_UNATTENDED", "")
	wantContains(t, munin(t, exitOK, "notices"), "tool-inventory 1 項")
}
