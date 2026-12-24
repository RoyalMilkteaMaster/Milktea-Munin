package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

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
	}, nil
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
	report, err := k.Run(context.Background(), *scheduler)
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

func runKeeperDone(args []string, stdout, stderr io.Writer) int {
	flags, runtimeRoot := keeperFlags("keeper-done", stderr)
	decisions := flags.Int("decisions", keeper.KeepDecisions, "目前仍未決的總數，省略時沿用先前的數量")
	if err := flags.Parse(args); err != nil {
		return exitUsage
	}
	if flags.NArg() != 1 || *decisions < keeper.KeepDecisions {
		fmt.Fprintln(stderr, "用法：munin keeper-done [--decisions <數量>] <工作名稱>")
		return exitUsage
	}
	k, err := newKeeper(*runtimeRoot)
	if err == nil {
		err = k.Finish(flags.Arg(0), *decisions)
	}
	if err != nil {
		fmt.Fprintln(stderr, "失敗：", err)
		return exitFailed
	}
	fmt.Fprintf(stdout, "已記錄：%s\n", flags.Arg(0))
	return exitOK
}

func runKeeperStatus(args []string, stdout, stderr io.Writer) int {
	flags, runtimeRoot := keeperFlags("keeper-status", stderr)
	if err := flags.Parse(args); err != nil || flags.NArg() > 0 {
		return exitUsage
	}
	k, err := newKeeper(*runtimeRoot)
	if err != nil {
		fmt.Fprintln(stderr, "失敗：", err)
		return exitFailed
	}
	status, err := k.Status()
	if err != nil {
		fmt.Fprintln(stderr, "無法讀取 Keeper 狀態：", err)
		return exitFailed
	}
	printKeeperStatus(stdout, status)
	if noticeMode(k.RuntimeRoot, memory.Context{Project: memory.None}) == noticeQuiet {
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
	fmt.Fprintf(w, "這台設備：%s（%s），管理電腦：%s\n", s.Device.Name, s.Device.ID, role)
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
