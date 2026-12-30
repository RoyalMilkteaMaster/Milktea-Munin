package keepertest

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
)

const (
	longText = "所有合成專案的版本號一律使用三段數字，發行前先更新變更紀錄"
	shared   = "memory-dedupe,memory-conflicts,lesson-review,memory-expiry"
)

var (
	projectID = regexp.MustCompile(`p-[0-9a-f]{16}`)
	code      = regexp.MustCompile(`代號 ([0-9a-f]{16})`)
)

func (c *computer) chat(n int, dir, day, text string) {
	c.t.Helper()
	line, _ := json.Marshal(map[string]any{"type": "user", "cwd": dir, "timestamp": day + "T12:00:00Z",
		"message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": text}}}})
	c.write(filepath.Join(c.home, "chats", "synthetic", fmt.Sprintf("00000000-0000-4000-8000-%012d.jsonl", n)), string(line)+"\n")
}

// project 登記一個合成專案。
func (c *computer) project(name string, args ...string) (dir, id string) {
	c.t.Helper()
	dir = filepath.Join(c.home, "projects", name)
	c.write(filepath.Join(dir, "README.md"), "# "+name+"\n")
	return dir, projectID.FindString(c.munin(0, append([]string{"project-update", "--dir", dir, "--summary", name + "簡介"}, args...)...))
}

// 逐組觸發所有維護工作。每項只處理自己的增量，AI 只啟動一次，待決合併成一次通知。沒有新的變動時，AI、通知與記憶庫都不動。
func TestEveryGroupHandlesItsOwnIncrement(t *testing.T) {
	c := newComputer(t)
	c.init()
	c.set("keeper.manager=this")
	c.munin(0, "memory-sync", "--remote", remote(t), "--confirm")
	c.write(filepath.Join(c.state, "npm"), "synthetic-tool 1.0.0\n")
	c.write(filepath.Join(c.state, "automations"), "a1|合成自動化\n")
	c.enable("")

	active, _ := c.project("進行中專案", "--progress", "合成進度")
	_, done := c.project("結束的專案")
	version := regexp.MustCompile(`[0-9a-f]{64}`).FindString(c.munin(0, "project-show", "--dir", filepath.Join(c.home, "projects", "結束的專案")))
	c.munin(0, "project-update", "--dir", filepath.Join(c.home, "projects", "結束的專案"), "--seen", version, "--state", "已完成", "--basis", "使用者確認")
	c.chat(1, active, "2099-01-02", "合成對話 SYNTHETIC_CHAT")
	c.write(filepath.Join(c.home, "notes.md"), "- 合成筆記 SYNTHETIC_NOTE\n")
	c.munin(0, "memory-import-source", "--allow", "claude-sessions", "--path", filepath.Join(c.home, "chats"), "--confirm")
	c.munin(0, "memory-import-source", "--allow", "document", "--path", filepath.Join(c.home, "notes.md"), "--confirm")
	c.add("PREFERENCES.md", entry(1, "preference", "global", "語言", "使用繁體中文", ""))
	c.add("PREFERENCES.md", entry(2, "preference", "global", "回覆語言", "使用繁體中文", ""))
	c.add("PREFERENCES.md", entry(3, "preference", "global", "版本號", longText, ""))
	c.add("PREFERENCES.md", entry(4, "preference", "global", "版號格式", longText+"與說明", ""))
	c.add("PREFERENCES.md", entry(5, "preference", "global", "瀏覽器", "Firefox", ""))
	c.add("PREFERENCES.md", entry(6, "preference", "global", "瀏覽器", "Chromium", ""))
	c.add("lessons/orange/a.md", entry(7, "lesson", "global", "部署", "先測試", `,"level":"orange","time":"2026-01-05"`))
	c.add("RULES.md", entry(8, "rule", "project:"+done, "結束專案的限制", "只支援單機", ""))
	// 盤點屬於環境備份，指定工作後才執行。
	c.set("keeper.tasks=git-sync,native-memory-import,history-index,progress-summary,tool-inventory,orca-config-check,skills-update-check," + shared)

	calls, notices := c.wake()
	if calls != 1 {
		t.Errorf("AI 啟動 %d 次，預期合併為 1 次", calls)
	}
	has(t, c.saw(), "待 AI 判斷：memory-dedupe 1 項", "待 AI 判斷：memory-conflicts 1 項", "Firefox", "Chromium", longText)
	want := map[string]task{
		"git-sync": {Result: "done"}, "native-memory-import": {Result: "pending", Decisions: 1}, "history-index": {Result: "done"},
		"progress-summary": {Result: "pending", Decisions: 1}, "memory-dedupe": {Result: "pending", Decisions: 1}, "memory-conflicts": {Result: "pending", Decisions: 1},
		"tool-inventory": {Result: "pending", Decisions: 3}, "orca-config-check": {Result: "pending", Decisions: 1},
		"lesson-review": {Result: "pending", Decisions: 1}, "memory-expiry": {Result: "pending", Decisions: 1}, "skills-update-check": {Result: "pending", Decisions: 1},
	}
	got := c.tasks()
	for name, state := range want {
		if got[name] != state {
			t.Errorf("%s：得到 %+v，預期 %+v", name, got[name], state)
		}
	}
	if len(got) != len(want) {
		t.Errorf("工作數量 %d，預期 %d", len(got), len(want))
	}
	if n := strings.Count(notices, "需要告知使用者"); n != 1 {
		t.Errorf("待決應合併成一次說明：\n%s", notices)
	}
	has(t, notices, "memory-dedupe 1 項", "tool-inventory 3 項", "orca-config-check 1 項", "有新版本 v1.1.0")
	lacks(t, notices, "SYNTHETIC", "Firefox", "結束", c.home, "skills-update-check")
	has(t, c.munin(0, "keeper-status", "--pending"), "最近一次對話是 2099-01-02", "教訓缺少原因", "專案已結束", "正文相同", "munin memory-archive", "munin requirement-backup")

	// 第二次喚醒會同步先前的索引，之後沒有任何變動。
	c.wake()
	before := files(t, c.library(), ".git")
	log := c.read(filepath.Join(c.home, ".munin", "logs", "keeper.jsonl"))
	for range 3 {
		if calls, notices := c.wake(); calls != 0 || notices != "" {
			t.Errorf("沒有變動卻啟動 AI %d 次、通知 %q", calls, notices)
		}
	}
	same(t, "沒有變動", before, files(t, c.library(), ".git"))
	// 筆記匯入還有待決時，每次到期都會重新列出並記一筆結果，其他工作不留紀錄。
	for line := range strings.Lines(strings.TrimPrefix(c.read(filepath.Join(c.home, ".munin", "logs", "keeper.jsonl")), log)) {
		if !strings.Contains(line, `"event":"native-memory-import","result":"pending"`) {
			t.Errorf("沒有變動卻留下執行紀錄：%s", line)
		}
	}

	// 永久忽略後，加上一項新的，只把新的交給 AI。
	_, waiting, _ := strings.Cut(c.munin(0, "keeper-status", "--pending"), "待決：memory-conflicts")
	found := code.FindStringSubmatch(waiting)[1]
	c.munin(0, "keeper-done", "--ignore", found, "memory-conflicts")
	c.add("PREFERENCES.md", entry(9, "preference", "global", "編輯器", "Vim", ""))
	c.add("PREFERENCES.md", entry(10, "preference", "global", "編輯器", "Emacs", ""))
	calls, notices = c.wake()
	if calls != 1 {
		t.Errorf("新的矛盾應啟動 AI 1 次，實際 %d", calls)
	}
	has(t, c.saw(), "Emacs") // AI 取得的完整內容
	lacks(t, c.saw(), "Firefox", "版號格式", "結束專案的限制", "教訓缺少原因")
	if n := len(code.FindAllString(c.saw(), -1)); n != 1 {
		t.Errorf("AI 取得 %d 項，預期只有新的 1 項：\n%s", n, c.saw())
	}
	has(t, notices, "memory-conflicts 1 項")
	lacks(t, notices, "memory-dedupe", "tool-inventory", "有新版本")
}

// 多台同時到期時，共同整理只由管理電腦做一次，各機只盤點自己。管理電腦離線時其他設備不代做，恢復後補做一次。
func TestManyComputersMaintainTogether(t *testing.T) {
	private := remote(t)
	const everything = "git-sync,tool-inventory," + shared
	var all []*computer
	for i := range 3 {
		c := newComputer(t)
		c.init()
		if i == 0 {
			c.set("keeper.manager=this")
			c.add("PREFERENCES.md", entry(1, "preference", "global", "瀏覽器", "Firefox", ""))
			c.add("PREFERENCES.md", entry(2, "preference", "global", "瀏覽器", "Chromium", ""))
		}
		c.munin(0, "memory-sync", "--remote", private, "--confirm")
		c.write(filepath.Join(c.state, "npm"), fmt.Sprintf("only-on-%d 1.0.0\n", i))
		c.enable(everything)
		all = append(all, c)
	}
	manager, others := all[0], all[1:]

	// 管理電腦離線，其他設備已到期。
	for i, c := range others {
		calls, notices := c.wake()
		if calls != 0 {
			t.Errorf("設備 %d 不應代做共同整理", i+1)
		}
		has(t, notices, "tool-inventory 3 項")
		lacks(t, notices, "memory-")
		for _, name := range strings.Split(shared, ",") {
			if state, ok := c.tasks()[name]; ok {
				t.Errorf("設備 %d 執行了 %s：%+v", i+1, name, state)
			}
		}
		has(t, c.munin(0, "keeper-status"), "由指定的管理電腦處理")
	}

	// 恢復後三台同時到期，錯過的週期只補做一次。
	done := make(chan int)
	for _, c := range all {
		go func() {
			calls, _ := c.wake()
			done <- calls
		}()
	}
	total := 0
	for range all {
		total += <-done
	}
	if total != 1 || manager.tasks()["memory-conflicts"].Decisions != 1 {
		t.Errorf("AI 共啟動 %d 次，預期 1 次；管理電腦 %+v", total, manager.tasks())
	}
	for i, c := range all {
		if calls, notices := c.wake(); calls != 0 || notices != "" {
			t.Errorf("設備 %d 再次喚醒：AI %d 次，通知 %q", i, calls, notices)
		}
	}
}

// 只啟用工具盤點時不需要記憶庫、AI 或管理電腦。新增與移除都只列為待決，不安裝、不移除，也不改寫其他設備共用的需求。
func TestInventoryWorksAlone(t *testing.T) {
	c := newComputer(t)
	c.enable("tool-inventory")
	npm := filepath.Join(c.state, "npm")
	c.write(npm, "kept 1.0.0\nnoise 1.0.0\n")
	calls, notices := c.wake()
	has(t, notices, "tool-inventory 4 項")
	lacks(t, c.munin(0, "keeper-status"), "無權") // 帳號沒有接入，但沒有工作需要 AI
	if _, err := os.Stat(c.library()); err == nil || calls != 0 {
		t.Errorf("盤點不應建立記憶庫或啟動 AI（%d 次）：%v", calls, err)
	}

	confirmed := filepath.Join(c.home, "confirmed.yaml")
	c.write(confirmed, "items:\n  - {id: \"npm:kept\", name: kept, kind: package, purpose: 合成, category: required}\nignore: [\"npm:noise\"]\n")
	c.munin(0, "requirement-backup", "--apply", confirmed)
	if _, notices := c.wake(); notices != "" {
		t.Errorf("已決定與永久忽略的項目不應再通知：%s", notices)
	}
	requirements := files(t, filepath.Join(c.library(), "environment"))

	c.write(npm, "added 1.0.0\n") // 新增一項，移除確認過的與忽略的
	calls, notices = c.wake()
	has(t, notices, "tool-inventory 4 項") // 新增的、移除的，加上尚未決定的 claude 與 git。忽略的項目被移除時不詢問
	if calls != 0 {
		t.Errorf("盤點啟動 AI %d 次", calls)
	}
	same(t, "人工增減工具", requirements, files(t, filepath.Join(c.library(), "environment")))
	if got := c.tasks(); len(got) != 1 {
		t.Errorf("執行了其他工作：%+v", got)
	}
}

// 只選用一項盤點時，不執行另一項的查詢。
func TestInventoryQueriesOnlyWhatIsSelected(t *testing.T) {
	for task, unwanted := range map[string]string{"tool-inventory": "orca ", "orca-config-check": "npm "} {
		c := newComputer(t)
		c.enable(task)
		c.write(filepath.Join(c.state, "calls"), "") // 啟用時會查詢 ORCA 的排程
		c.wake()
		calls := c.read(filepath.Join(c.state, "calls"))
		has(t, calls, map[string]string{"tool-inventory": "npm ls -g", "orca-config-check": "orca automations list"}[task])
		lacks(t, calls, unwanted)
	}
}

// ORCA 無法查詢時，其他來源成功不代表 ORCA 的待決已處理，恢復後也不重複通知。
func TestUndecidedItemsSurviveAFailedSource(t *testing.T) {
	c := newComputer(t)
	c.write(filepath.Join(c.state, "npm"), "synthetic-tool 1.0.0\n")
	c.write(filepath.Join(c.state, "automations"), "a1|合成自動化\n")
	c.enable("tool-inventory,orca-config-check")
	c.wake()
	want := c.tasks()["orca-config-check"].Decisions
	if want == 0 {
		t.Fatal("應有 ORCA 的待決")
	}
	settings, orca := filepath.Join(c.home, orcaFolder, "orca-data.json"), filepath.Join(c.path, orcaProgram)
	script := c.read(orca)
	c.write(settings, "{壞")
	c.write(orca, "#!/bin/sh\nexit 9\n")
	c.due()
	c.munin(1, "keeper-run", "--scheduler", "crontab")
	if got := c.tasks()["orca-config-check"]; got.Decisions != want || got.Result != "failed" {
		t.Errorf("ORCA 無法查詢時得到 %+v，預期保留 %d 項並標明失敗", got, want)
	}
	if got := c.tasks()["tool-inventory"]; got.Result != "pending" {
		t.Errorf("其他來源應照常：%+v", got)
	}
	c.munin(0, "notices")
	c.write(settings, "{}")
	c.write(orca, script)
	if _, notices := c.wake(); strings.Contains(notices, "待決") || c.tasks()["orca-config-check"].Decisions != want {
		t.Errorf("恢復後不應重複通知：%q %+v", notices, c.tasks())
	}
}

// 移除 ORCA 後，喚醒時沿用先前的待決，完成環境備份才清除。備份時仍無法查詢則保留。
func TestRemovedOrcaIsSettledByABackup(t *testing.T) {
	for name, c := range map[string]struct {
		removed bool
		want    int
	}{"已移除": {true, 0}, "查詢失敗": {false, 1}} {
		t.Run(name, func(t *testing.T) {
			pc := newComputer(t)
			pc.write(filepath.Join(pc.state, "automations"), "a1|合成自動化\n")
			pc.enable("orca-config-check")
			pc.wake()
			if got := pc.tasks()["orca-config-check"].Decisions; got != 1 {
				t.Fatalf("待決 %d 項，預期 1", got)
			}
			settings, orca := filepath.Join(pc.home, orcaFolder), filepath.Join(pc.path, orcaProgram)
			if c.removed {
				pc.must(os.RemoveAll(settings))
				pc.must(os.Remove(orca))
			} else {
				pc.write(orca, "#!/bin/sh\nexit 9\n")
			}
			woke := 0
			if c.removed && runtime.GOOS == "linux" { // 替代的 Windows 查詢失敗，沒有任何來源可確認。macOS 不查詢 Windows
				woke = 1
			}
			pc.due()
			pc.munin(woke, "keeper-run", "--scheduler", "crontab")
			if got := pc.tasks()["orca-config-check"].Decisions; got != 1 {
				t.Errorf("完成備份以前待決 %d 項，預期 1", got)
			}
			decided := filepath.Join(pc.home, "decided.yaml")
			pc.write(decided, "ignore: [\"command:claude\", \"command:git\"]\n")
			pc.munin(0, "requirement-backup", "--apply", decided)
			pc.due()
			pc.munin(woke, "keeper-run", "--scheduler", "crontab")
			if got := pc.tasks()["orca-config-check"].Decisions; got != c.want {
				t.Errorf("完成備份後待決 %d 項，預期 %d", got, c.want)
			}
		})
	}
}

// 排程與查詢者使用不同的帳號時，依排程喚醒時核對的結果顯示。
func TestStatusShowsWhatTheWakeFound(t *testing.T) {
	c := newComputer(t)
	c.init()
	c.set("keeper.manager=this")
	c.add("PREFERENCES.md", entry(1, "preference", "global", "瀏覽器", "Firefox", ""))
	c.add("PREFERENCES.md", entry(2, "preference", "global", "瀏覽器", "Chromium", ""))
	c.enable("memory-conflicts")
	c.write(filepath.Join(c.path, "claude"), "#!/bin/sh\nexit 0\n") // 啟動後沒有回報，工作維持待判斷
	c.account = filepath.Join(c.home, ".claude-other")              // 還沒有接入
	c.wake()
	out := c.munin(0, "keeper-status")
	has(t, out, "已請求 AI")
	lacks(t, out, "無權")
	c.write(filepath.Join(c.account, "CLAUDE.md"), "")
	c.munin(0, "claude-install", "--connect", "other")
	c.munin(0, "memory-access", "--limit", "account:claude/synthetic=isolated")
	c.wake()
	has(t, c.munin(0, "keeper-status"), "claude 無權處理維護工作") // 查詢者的帳號有權限，排程使用的沒有
}

// 指定的 AI 遭隔離時一次也不啟動，工作留在待判斷，列為缺口並告知使用者一次。放寬後的下一次喚醒就啟動，不等重試間隔。
func TestIsolatedAgentIsNeverStarted(t *testing.T) {
	c := newComputer(t)
	c.init()
	c.set("keeper.manager=this")
	c.add("PREFERENCES.md", entry(1, "preference", "global", "瀏覽器", "Firefox", ""))
	c.add("PREFERENCES.md", entry(2, "preference", "global", "瀏覽器", "Chromium", ""))
	c.enable("memory-conflicts")
	c.munin(0, "memory-access", "--limit", "ai:claude=read-only")
	for i := range 3 {
		c.due()
		c.munin(0, "keeper-run", "--scheduler", "crontab")
		if notices := c.munin(0, "notices"); strings.Contains(notices, "claude 無權處理需要判斷的工作") != (i == 0) || i > 0 && notices != "" {
			t.Errorf("第 %d 次喚醒後的通知：%q", i+1, notices)
		}
	}
	if calls := c.read(filepath.Join(c.state, "ai")); calls != "" || c.tasks()["memory-conflicts"].Result != "needs-ai" {
		t.Errorf("啟動了 AI：%q，%+v", calls, c.tasks())
	}
	c.munin(0, "memory-access", "--limit", "ai:claude=read-write", "--confirm")
	c.munin(0, "keeper-run", "--scheduler", "crontab") // 沒有讓工作到期
	if calls := strings.Count(c.read(filepath.Join(c.state, "ai")), "-p "); calls != 1 {
		t.Errorf("恢復權限後應啟動 1 次，實際 %d", calls)
	}
	lacks(t, c.munin(0, "keeper-status")+c.munin(0, "notices"), "無權")
}

// 以正式命令完成或封存專案。只有每日摘要時不列入，封存後仍有效的規則要列出。
func TestFinishedProjectsAreTidied(t *testing.T) {
	c := newComputer(t)
	c.init()
	c.set("keeper.manager=this")
	dir, id := c.project("合成專案", "--progress", "合成進度")
	c.enable("memory-expiry")
	state := func(state string) {
		t.Helper()
		seen := regexp.MustCompile(`[0-9a-f]{64}`).FindString(c.munin(0, "project-show", "--dir", dir))
		c.munin(0, "project-update", "--dir", dir, "--seen", seen, "--state", state, "--basis", "使用者確認")
	}
	for _, s := range []string{"已完成", "已封存"} {
		state(s)
		if _, notices := c.wake(); notices != "" || c.tasks()["memory-expiry"].Decisions != 0 {
			t.Errorf("%s而只有每日摘要：%+v，%q", s, c.tasks(), notices)
		}
	}
	c.add("RULES.md", entry(1, "rule", "project:"+id, "合成限制", "只支援單機", ""))
	_, notices := c.wake()
	has(t, notices, "memory-expiry 1 項")
	out := c.munin(0, "keeper-status", "--pending")
	has(t, out, "合成限制")
	lacks(t, out, "daily/")
}

// 沒有啟用、沒有授權或沒有來源的工作都不執行，也不建立任何內容。
func TestUnavailableWorkDoesNotRun(t *testing.T) {
	c := newComputer(t)
	c.enable("")
	calls, notices := c.wake()
	if calls != 0 || strings.Contains(notices, "待決：memory") {
		t.Errorf("AI %d 次，通知 %q", calls, notices)
	}
	if got := c.tasks(); len(got) != 1 || got["skills-update-check"].Result == "" {
		t.Errorf("沒有啟用 Memory 與環境備份時只檢查版本：%+v", got)
	}
	if _, err := os.Stat(c.library()); err == nil {
		t.Error("建立了記憶庫")
	}

	// 啟用 Memory，但沒有授權任何匯入來源，也沒有可整理的內容。
	c.init()
	c.set("keeper.manager=this")
	before := files(t, c.library(), ".git", "keeper-devices") // 設備的啟用紀錄不是記憶
	c.wake()
	if calls, notices := c.wake(); calls != 0 || notices != "" {
		t.Errorf("AI %d 次，通知 %q", calls, notices)
	}
	same(t, "沒有來源", before, files(t, c.library(), ".git", "keeper-devices"))
	for name, state := range c.tasks() {
		if name != "skills-update-check" && state.Result != "idle" {
			t.Errorf("%s：%+v", name, state)
		}
	}
}

// 日誌、狀態與通知不含正文、憑證、路徑、設備以外的識別與隔離專案的任何資訊，仍保留每項工作的結果。
func TestRecordsHoldOnlyResults(t *testing.T) {
	c := newComputer(t)
	c.init()
	c.set("keeper.manager=this")
	_, hidden := c.project("SYNTHETIC_ISOLATED")
	c.add("RULES.md", entry(1, "rule", "project:"+hidden, "SYNTHETIC_HIDDEN", "SYNTHETIC_HIDDEN 一", ""))
	c.add("RULES.md", entry(2, "rule", "project:"+hidden, "SYNTHETIC_HIDDEN", "SYNTHETIC_HIDDEN 二", ""))
	c.add("PREFERENCES.md", entry(3, "preference", "global", "SYNTHETIC_TITLE", "SYNTHETIC_BODY 一", ""))
	c.add("PREFERENCES.md", entry(4, "preference", "global", "SYNTHETIC_TITLE", "SYNTHETIC_BODY 二", ""))
	c.add("PREFERENCES.md", entry(5, "preference", "global", "登入", "ghp_abcdefghijklmnop", ""))
	c.add("PREFERENCES.md", entry(6, "preference", "global", "登入", "ghp_ponmlkjihgfedcba", ""))
	c.munin(0, "memory-access", "--limit", "project:"+hidden+"=isolated")
	c.write(filepath.Join(c.state, "npm"), "synthetic-secret-tool 1.0.0\n")
	c.enable("tool-inventory," + shared)

	calls, notices := c.wake()
	if calls != 1 {
		t.Errorf("AI 啟動 %d 次", calls)
	}
	has(t, c.saw(), "SYNTHETIC_BODY 一", "memory-conflicts 1 項")
	lacks(t, c.saw(), "SYNTHETIC_HIDDEN", "SYNTHETIC_ISOLATED", hidden, "ghp_")

	log := c.read(filepath.Join(c.home, ".munin", "logs", "keeper.jsonl"))
	has(t, log, `"event":"memory-conflicts","result":"needs-ai"`, `"event":"memory-conflicts","result":"pending"`, `"event":"tool-inventory","result":"pending"`)
	for line := range strings.Lines(log) {
		var fields map[string]any
		if err := json.Unmarshal([]byte(line), &fields); err != nil {
			t.Fatal(err)
		}
		for name := range fields {
			if !slices.Contains([]string{"time", "source", "event", "result", "error"}, name) {
				t.Errorf("執行紀錄含有其他欄位：%s", line)
			}
		}
	}
	for name, text := range map[string]string{"日誌": log, "狀態": c.read(filepath.Join(c.home, ".munin", "keeper", "state.json")),
		"通知": notices, "通知紀錄": c.read(filepath.Join(c.home, ".munin", "notices.json")), "交給 AI 的指示": c.read(filepath.Join(c.state, "ai"))} {
		t.Log(name)
		lacks(t, text, "SYNTHETIC", hidden, "ghp_", "synthetic-secret-tool")
		if name != "交給 AI 的指示" {
			lacks(t, text, c.home)
		}
	}
}
