package main

import (
	"fmt"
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
}

func newKeeperFixture(t *testing.T, tasks ...string) *keeperFixture {
	t.Helper()
	jobs := keeperJobs
	home, _ := settingsUser(t)
	keeperJobs = jobs // settingsUser 結束時還原
	memoryInit(t, exitOK)
	settings(t, exitOK, append(set("keeper.manager=this"), "--confirm")...)
	bin := t.TempDir()
	write(t, filepath.Join(bin, "codex"), "#!/bin/sh\nexit 9\n") // 只需找得到，ORCA 排程不由 Keeper 啟動 AI
	if err := os.Chmod(filepath.Join(bin, "codex"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	settings(t, exitOK, set("keeper=on", "keeper.agent=codex", "keeper.tidy=1h", "keeper.import=1h", "keeper.tasks="+strings.Join(tasks, ","))...)
	return &keeperFixture{t, home, filepath.Join(home, "agents-memory")}
}

// wake 模擬下次到期的喚醒，回傳是否需要 AI。
func (f *keeperFixture) wake() bool {
	f.t.Helper()
	path := filepath.Join(f.home, ".munin", "keeper", "state.json")
	if data, err := os.ReadFile(path); err == nil {
		write(f.t, path, regexp.MustCompile(`("(?:last_run|ai_requested)": )"[^"]+"`).ReplaceAllString(string(data), `$1"2026-01-05T09:00:00Z"`))
	}
	code, out := call("keeper-run", "--scheduler", "orca") // ORCA 的預檢只回報需不需要 AI，不在這裡啟動
	if out != "" {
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
	status = munin(t, exitOK, "keeper-status")
	wantContains(t, status, "待決：memory-conflicts 1 項", "由使用者決定", "編輯器甲")
	wantMissing(t, status, "瀏覽器甲", "待 AI 判斷：")
	wantContains(t, munin(t, exitOK, "notices"), "待決：memory-conflicts 1 項")
	if f.wake() || munin(t, exitOK, "notices") != "" {
		t.Error("沒有新的候選時不叫 AI 也不重複通知")
	}

	// 忽略一項，同時出現一項新的。
	munin(t, exitOK, "keeper-done", "--ignore", found[1], name)
	if state := f.task(name); state.Result != keeper.Done || state.Decisions != 0 {
		t.Errorf("全部忽略後應已完成：%+v", state)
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

// 候選太多時分批判斷。AI 只回報這一批，其餘不會當成已判斷，也不會消失。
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
		first, _, _ := strings.Cut(munin(t, exitOK, "keeper-status"), "待決：memory-conflicts")
		if got := codes(first); len(got) != want {
			t.Fatalf("這次交給 AI %d 項，預期 %d", len(got), want)
		}
		munin(t, exitOK, "keeper-done", name)
	}
	if state := f.task(name); state.Result != keeper.Pending || state.Decisions != judgedAtOnce+3 {
		t.Errorf("全部判斷後應有 %d 項待決：%+v", judgedAtOnce+3, state)
	}
}

// 隔離的對話看不到狀態也不能回報，唯讀的對話只能查看。Keeper 啟動、偵測不到平台的 AI 照常使用。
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
	wantContains(t, munin(t, exitOK, "keeper-status"), "甲的正文")
	munin(t, exitOK, "keeper-done", name)
}

// 盤點只比對，不改寫需求。待決事項沒有改變時不再告知，永久忽略與已決定的不再列出，只有版本改變時更新本機基準。
func TestInventoryReportsOnlyNewChanges(t *testing.T) {
	f := newKeeperFixture(t, toolJob, orcaJob)
	tool := func(id, version string) environment.Item {
		return environment.Item{ID: id, Name: id, Kind: "software", Environment: "wsl", Version: version, Source: id}
	}
	items, status, scans := []environment.Item{tool("npm:a", "1.0"), tool("orca-setting:theme", "")}, environment.Scanned, 0
	scan := scanEnvironment
	t.Cleanup(func() { scanEnvironment = scan })
	scanEnvironment = func() environment.Inventory {
		scans++
		return environment.Inventory{Items: slices.Clone(items), Sources: []environment.SourceStatus{
			{Environment: "wsl", Source: "npm", Status: status}, {Environment: "wsl", Source: "orca-setting", Status: status}}}
	}
	want := func(tools, orca int, told string) {
		t.Helper()
		scans = 0
		before := snapshot(t, f.library)
		if f.wake() {
			t.Error("盤點不需要 AI")
		}
		wantSame(t, before, snapshot(t, f.library))
		if scans != 1 {
			t.Errorf("同一次喚醒盤點 %d 次", scans)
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
	status = environment.Absent
	items = nil
	want(0, 0, "")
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
