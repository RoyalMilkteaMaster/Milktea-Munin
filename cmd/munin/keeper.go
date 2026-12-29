package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"milktea-munin/ai-platforms/claude"
	"milktea-munin/ai-platforms/codex"
	"milktea-munin/environment"
	"milktea-munin/keeper"
	"milktea-munin/memory"
)

// keeperJobs 由各執行模組在自己的檔案以 init() 登記，工作名稱見 keeper.Tasks。
var keeperJobs = map[string]keeper.Job{}

// keeperSchedulers 供測試替換系統排程。
var keeperSchedulers = keeper.SystemSchedulers

func init() {
	commands["keeper-run"] = command{"由排程喚醒，處理到期且有變動的維護工作", runKeeperRun}
	commands["keeper-status"] = command{"查看 Keeper 的設定、排程與各項工作狀態", runKeeperStatus}
	commands["keeper-done"] = command{"回報待判斷或待決的維護工作已處理", runKeeperDone}
}

// newKeeper 組成使用系統排程的 Keeper，供設定入口與排程命令共用。
// runtimeRoot 為空字串時使用這個環境的預設位置。
func newKeeper(runtimeRoot string) (*keeper.Keeper, error) {
	_, standard, err := localRoots()
	if err != nil {
		return nil, err
	}
	if runtimeRoot == "" {
		runtimeRoot = standard
	}
	if runtimeRoot, err = filepath.Abs(runtimeRoot); err != nil {
		return nil, err
	}
	program, err := os.Executable()
	if err != nil {
		return nil, err
	}
	return &keeper.Keeper{
		RuntimeRoot: runtimeRoot, Program: program, Schedulers: keeperSchedulers(), Jobs: keeperJobs, Now: time.Now,
		Permitted: func(s keeper.Settings) error { return agentPermitted(runtimeRoot, s) },
	}, nil
}

// agentContext 是 Keeper 啟動的 AI 的身分。它沿用這個環境的變數，因此帳號與平台自己偵測的結果相同。
func agentContext(agent string) memory.Context {
	c := memory.Context{AI: agent, Environment: environment.Current()}
	if home, runtimeRoot, err := localRoots(); err == nil {
		switch agent {
		case "claude":
			c.Account = claude.Account(home, runtimeRoot)
		case "codex":
			c.Account = codex.Account(home, runtimeRoot)
		}
	}
	return c
}

// agentPermitted 在啟動 AI 以前核對它能否取得記憶並回報。由 ORCA 啟動時看不到它使用哪個帳號，視為無法辨識，套用最嚴的帳號限制；
// 也看不到它的工作目錄，目錄的限制由它自己的命令核對。
func agentPermitted(runtimeRoot string, s keeper.Settings) error {
	c := agentContext(s.Agent)
	c.Project, c.Ephemeral = memory.None, os.Getenv(memory.EphemeralEnv)
	if s.Scheduler == "orca" {
		c.Account, c.Ephemeral = "", cmp.Or(c.Ephemeral, "0")
	} else {
		c.Dir = runtimeRoot
	}
	access, err := openLocalState(runtimeRoot, c, memory.Write)
	if err == nil {
		err = access.Check(memory.Read, memory.Resource{})
	}
	return err
}

func keeperFlags(name string, stderr io.Writer) (flags *flag.FlagSet, runtimeRoot *string) {
	flags = flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(stderr)
	return flags, flags.String("runtime-root", "", "本機狀態目錄，省略時使用預設位置")
}

// runKeeperRun 平常成功時不輸出。來源為 orca 時作為預檢，只有需要 AI 才以 0 結束，其他結束碼都會讓 ORCA 略過這次執行。
func runKeeperRun(args []string, stdout, stderr io.Writer) int {
	flags, runtimeRoot := keeperFlags("keeper-run", stderr)
	scheduler := flags.String("scheduler", "", "喚醒來源")
	if err := flags.Parse(args); err != nil {
		return exitUsage
	}
	if flags.NArg() > 0 || *scheduler == "" {
		fmt.Fprintln(stderr, "用法：munin keeper-run --scheduler <名稱> [--runtime-root <路徑>]，由 Keeper 的排程項目呼叫")
		return exitUsage
	}
	k, err := newKeeper(*runtimeRoot)
	if err != nil {
		fmt.Fprintln(stderr, "失敗：", err)
		return exitFailed
	}
	// 各工作以 localRoots 取得位置，須與排程項目指定的相同。
	if err := os.Setenv("MUNIN_RUNTIME_ROOT", k.RuntimeRoot); err != nil {
		fmt.Fprintln(stderr, "失敗：", err)
		return exitFailed
	}
	removeExpired(k.RuntimeRoot, stderr)
	report, err := k.Run(withScan(context.Background()), *scheduler)
	if err != nil {
		fmt.Fprintf(stderr, "部分維護工作未完成（%v），請執行 munin keeper-status 查看\n", err)
	}
	if *scheduler == "orca" {
		if len(report.NeedsAI) > 0 {
			return exitOK
		}
		return exitFailed
	}
	if err != nil {
		return exitFailed
	}
	return exitOK
}

// openKeeper 核對目前對話能否查看或變更維護工作的狀態。規則與 settings 相同，不屬於專案的對話不套用專案限制。
// Keeper 啟動的 AI 偵測不到平台時，以設定中的 AI 作為平台身分。宣告的識別照常核對，與偵測到的相同，只能收緊。
func openKeeper(runtimeRoot string, c *memory.Context, op memory.Operation) (*keeper.Keeper, *memory.Access, error) {
	c.Project = cmp.Or(c.Project, memory.None)
	k, err := newKeeper(runtimeRoot)
	if err != nil {
		return nil, nil, err
	}
	if os.Getenv(keeper.UnattendedEnv) != "" {
		s, err := k.Settings()
		if err != nil {
			return nil, nil, err
		}
		if s.Agent != "" && !slices.ContainsFunc(c.Via, func(v memory.Context) bool { return v.AI == s.Agent }) {
			agent := agentContext(s.Agent)
			if c.AI == "" {
				c.AI, c.Account = agent.AI, cmp.Or(c.Account, agent.Account)
			}
			c.Via = append(slices.Clone(c.Via), agent)
		}
	}
	access, err := openLocalState(k.RuntimeRoot, *c, op)
	if err == nil {
		k.ReadOnly = !mayWriteState(access)
	}
	return k, access, err
}

// mayWriteState 表示這次對話可以變更本機狀態。只能讀取的查詢不順帶整理或建立任何檔案。
func mayWriteState(access *memory.Access) bool {
	return access.Check(memory.Write, memory.Resource{Path: memory.LocalState}) == nil
}

func runKeeperDone(args []string, stdout, stderr io.Writer) int {
	flags, runtimeRoot := keeperFlags("keeper-done", stderr)
	c := contextFlags(flags)
	decisions := flags.Int("decisions", keeper.KeepDecisions, "目前仍未決的總數，省略時沿用先前的數量。附有代號的工作由程式計算，不採用這個值")
	var ignored []string
	flags.Func("ignore", "不需處理、之後不再詢問的`代號`，可重複", appendTo(&ignored))
	if err := flags.Parse(args); err != nil {
		return exitUsage
	}
	name := flags.Arg(0)
	coded := slices.Contains(tidyJobs, name)
	if flags.NArg() != 1 || *decisions < keeper.KeepDecisions || len(ignored) > 0 && !coded {
		fmt.Fprintln(stderr, "用法：munin keeper-done [--decisions <數量> | --ignore <代號>...] <工作名稱>，--ignore 只用於附有代號的工作")
		return exitUsage
	}
	k, access, err := openKeeper(*runtimeRoot, c, memory.Write)
	if err != nil {
		fmt.Fprintln(stderr, "未變更：", err)
		return exitFailed
	}
	finish := func() error { return k.Finish(name, *decisions) }
	if coded {
		items, err := memory.Tidy(k.RuntimeRoot, name, *c)
		if err != nil {
			fmt.Fprintln(stderr, "未變更：", err)
			return exitFailed
		}
		finish = func() error { return finishTidy(k, name, items, ignored) }
	}
	// 等待鎖的期間可能已改接記憶庫或收緊授權。
	if err := memory.HoldConfig(k.RuntimeRoot, func() error {
		if err := access.CheckUnchanged(); err != nil {
			return err
		}
		return finish()
	}); err != nil {
		fmt.Fprintln(stderr, "失敗：", err)
		return exitFailed
	}
	fmt.Fprintf(stdout, "已記錄：%s\n", name)
	return exitOK
}

func hasItems(items []memory.TidyItem, ids []string) error {
	for _, id := range ids {
		if !slices.ContainsFunc(items, func(i memory.TidyItem) bool { return i.ID == id }) {
			return errors.New("有代號不在目前的清單，內容可能已改變，請重新執行 munin keeper-status")
		}
	}
	return nil
}

// finishTidy 將交付過而沒有標明不需處理的項目記為待決，數量由程式計算。AI 漏掉的項目因此交給使用者，不會消失。
// 沒有交付過的候選不算已判斷，工作維持待判斷，由之後的喚醒處理。
func finishTidy(k *keeper.Keeper, name string, items []memory.TidyItem, ignored []string) error {
	last, err := k.Task(name)
	if err != nil {
		return err
	}
	p := planTidy(items, last)
	if err := hasItems(slices.Concat(p.waiting, p.judge), ignored); err != nil {
		return err
	}
	left := slices.DeleteFunc(slices.Concat(p.waiting, p.judge), func(i memory.TidyItem) bool { return slices.Contains(ignored, i.ID) })
	return k.FinishItems(name, tidyIDs(left), ignored, len(p.later) > 0)
}

func runKeeperStatus(args []string, stdout, stderr io.Writer) int {
	flags, runtimeRoot := keeperFlags("keeper-status", stderr)
	c := contextFlags(flags)
	pending := flags.Bool("pending", false, "列出整理工作待使用者決定的內容。省略時只列數量，以及交給 AI 判斷的這一批")
	if err := flags.Parse(args); err != nil || flags.NArg() > 0 {
		return exitUsage
	}
	k, access, err := openKeeper(*runtimeRoot, c, memory.Read)
	if err != nil {
		fmt.Fprintln(stderr, "未提供 Keeper 狀態：", err)
		return exitFailed
	}
	status, err := k.Inspect()
	if err != nil {
		fmt.Fprintln(stderr, "無法讀取 Keeper 狀態：", err)
		return exitFailed
	}
	var details strings.Builder
	for _, t := range status.Tasks {
		if t.Blocked != "" || t.Result != keeper.NeedsAI && t.Decisions == 0 {
			continue
		}
		switch t.Name {
		case toolJob, orcaJob:
			fmt.Fprintf(&details, "\n待決：%s %d 項，由使用者以環境備份入口（munin requirement-backup）查看並決定，不安裝也不移除\n", t.Name, t.Decisions)
		case updateJob:
			fmt.Fprintf(&details, "\n待決：%s，由使用者以 munin update 查看並決定\n", t.Name)
		}
		if !slices.Contains(tidyJobs, t.Name) {
			continue
		}
		items, err := memory.Tidy(k.RuntimeRoot, t.Name, *c)
		if err != nil {
			fmt.Fprintf(&details, "\n%s 的內容未列出：%v\n", t.Name, err)
			continue
		}
		p := planTidy(items, t.TaskState)
		if t.Result != keeper.NeedsAI { // 新出現的內容由下次喚醒處理
			p.judge, p.later = nil, nil
		}
		printTidy(&details, t.Name, p, *pending)
	}
	if err := access.CheckUnchanged(); err != nil {
		fmt.Fprintln(stderr, "未提供 Keeper 狀態：", err)
		return exitFailed
	}
	k.Tidy(status)
	printKeeperStatus(stdout, status)
	io.WriteString(stdout, details.String())
	if noticeModeOf(access) == noticeQuiet {
		fmt.Fprintln(stdout, "通知模式：安靜，待決事項留在設定入口，不需另外向使用者說明")
	}
	return exitOK
}

func printKeeperStatus(w io.Writer, s *keeper.Status) {
	if s.Settings.Enabled {
		installed := "未確認存在"
		if s.Installed {
			installed = "已登記"
		}
		fmt.Fprintf(w, "Keeper：已啟用，排程 %s（%s），頻率 %s，AI %s\n", s.Settings.Scheduler, installed, s.Settings.Frequency, orNone(s.Settings.Agent))
	} else {
		fmt.Fprintln(w, "Keeper：未啟用")
	}
	role := "尚未指定"
	switch s.Manager {
	case "":
	case s.Device.ID:
		role = "這台"
	default:
		role = "其他設備 " + s.Manager
	}
	device := "尚未建立識別" // 只能讀取的查詢不建立
	if s.Device.ID != "" {
		device = fmt.Sprintf("%s（%s）", s.Device.Name, s.Device.ID)
	}
	fmt.Fprintf(w, "這台設備：%s，管理電腦：%s\n", device, role)
	fmt.Fprintf(w, "最近喚醒：%s\n", localTime(s.LastWake, "尚無紀錄"))
	fmt.Fprintln(w, "維護工作：")
	for _, t := range s.Tasks {
		if t.Blocked != "" {
			fmt.Fprintf(w, "  %-22s 不排入：%s\n", t.Name, t.Blocked)
			continue
		}
		result := keeper.ResultText(t.Result)
		if t.Decisions > 0 {
			result += fmt.Sprintf("（%d 項）", t.Decisions)
		}
		if t.Unfinished > 0 {
			result += fmt.Sprintf("（未完成安全核對 %d 項）", t.Unfinished)
		}
		if t.Error != "" {
			result += "（" + t.Error + "）"
		}
		fmt.Fprintf(w, "  %-22s %s，每 %s，下次 %s\n", t.Name, result, t.Interval, localTime(t.Due, "喚醒時"))
	}
	for _, gap := range s.Gaps {
		fmt.Fprintf(w, "缺口：%s\n", gap)
	}
}

func orNone(s string) string {
	if s == "" {
		return "無"
	}
	return s
}

func localTime(t time.Time, zero string) string {
	if t.IsZero() {
		return zero
	}
	return t.Local().Format("2006-01-02 15:04")
}
