package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"milktea-munin/environment"
	"milktea-munin/memory"
)

// 盤點來源與時間可在測試中替換。
var (
	scanEnvironment = environment.ScanMachine
	currentTime     = time.Now
)

func init() {
	commands["requirement-backup"] = command{"盤點工作環境，保存確認過的可攜需求", runRequirementBackup}
}

func runRequirementBackup(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("requirement-backup", flag.ContinueOnError)
	flags.SetOutput(stderr)
	list := flags.String("list", "", "本人清單 YAML，與盤點結果合併")
	apply := flags.String("apply", "", "使用者本人已確認的決定檔 YAML，省略時只盤點比對")
	mode := flags.String("mode", "", "清單模式：layered（共用加差異，預設）、single（單一共用）、independent（完全獨立）")
	profile := flags.String("profile", "", "這台電腦的個別清單名稱，會隨可攜需求同步")
	dataRoot := flags.String("data-root", "", "私人資料位置，省略時沿用已接入的位置，首次使用為家目錄下的 agents-memory")
	confirm := flags.Bool("confirm", false, "使用者本人已確認使用 --data-root 指定的位置")
	if err := flags.Parse(args); err != nil {
		return exitUsage
	}
	if flags.NArg() > 0 || (*confirm && *dataRoot == "") || strings.HasPrefix(*dataRoot, "~") {
		fmt.Fprintln(stderr, "用法：munin requirement-backup [--list <檔案>] [--apply <檔案>] [--mode <模式>] [--profile <名稱>] [--data-root <完整路徑> [--confirm]]")
		return exitUsage
	}

	report, err := func() (*environment.Report, error) {
		home, runtimeRoot, err := localRoots()
		if err != nil {
			return nil, err
		}
		o := environment.Options{
			Location: memory.InitOptions{Home: home, RuntimeRoot: runtimeRoot, Confirmed: *confirm},
			Now:      currentTime(), Scan: scanEnvironment, Mode: *mode, Profile: *profile,
		}
		if *dataRoot != "" {
			if o.Location.DataRoot, err = filepath.Abs(*dataRoot); err != nil {
				return nil, err
			}
		}
		if *list != "" {
			if o.UserList, err = os.ReadFile(*list); err != nil {
				return nil, err
			}
		}
		if *apply != "" {
			if o.Decisions, err = os.ReadFile(*apply); err != nil {
				return nil, err
			}
		}
		return environment.Backup(o)
	}()
	var question *memory.NeedsConfirmation
	if errors.As(err, &question) {
		fmt.Fprintf(stdout, "需要確認，尚未變更任何資料\n%s\n", question.Question)
		return exitNeedsConfirm
	}
	if err != nil {
		fmt.Fprintf(stderr, "環境備份未完成：%v\n排除問題後可重新執行，會重新比對。\n", err)
		return exitFailed
	}
	printBackupReport(stdout, report)
	if !report.Saved {
		return exitNeedsConfirm
	}
	return exitOK
}

var pendingTitles = []struct{ reason, title string }{
	{environment.NewItem, "新發現，尚未分類"},
	{environment.NewEnvironment, "已確認的需求，出現在未列入的環境"},
	{environment.RemovedItem, "上次基準有、這次未偵測到，需求未變更"},
	{environment.ChangedValue, "設定值與需求不同，需求未變更"},
	{environment.Unrecognized, "本人清單中未能對應到盤點結果"},
}

func printBackupReport(w io.Writer, r *environment.Report) {
	if r.Saved {
		fmt.Fprintf(w, "已保存本機基準：%s\n", currentTime().Format(time.DateOnly))
	} else {
		fmt.Fprintf(w, "盤點完成，有 %d 項待決，尚未變更任何資料\n", len(r.Pending))
	}
	if r.Previous.IsZero() {
		fmt.Fprintln(w, "上次基準：無，這是首次盤點")
	} else {
		fmt.Fprintf(w, "上次基準：%s\n", r.Previous.Format(time.DateOnly))
	}
	fmt.Fprintf(w, "清單模式：%s", r.Settings.Mode)
	if r.Settings.Profile != "" {
		fmt.Fprintf(w, "，個別清單 %s", r.Settings.Profile)
	}
	count := map[string]int{}
	for _, item := range r.Requirements {
		count[item.Category]++
	}
	fmt.Fprintf(w, "\n可攜需求：必要 %d、選用 %d、專案限定 %d、忽略 %d\n",
		count[environment.Required], count[environment.Optional], count[environment.Project], count[environment.Ignored])
	if r.Saved {
		fmt.Fprintf(w, "本次改寫：%s\n", listOrNone(r.Written))
	}

	for _, group := range pendingTitles {
		printed := false
		for _, p := range r.Pending {
			if p.Reason != group.reason {
				continue
			}
			if !printed {
				fmt.Fprintf(w, "待決｜%s：\n", group.title)
				printed = true
			}
			printPending(w, p)
		}
	}
	section := func(title string, lines []string) {
		if len(lines) > 0 {
			fmt.Fprintf(w, "%s：\n  - %s\n", title, strings.Join(lines, "\n  - "))
		}
	}
	section("版本有變，不影響需求", r.Updated)
	var missing, gaps []string
	for _, item := range r.Missing {
		missing = append(missing, item.ID)
	}
	section("需求中有、本機未偵測到（未安裝，或不在自動盤點範圍）", missing)
	section("來源無法盤點，不能判斷是否已移除", r.Unjudged)
	for _, s := range r.Sources {
		if s.Status == environment.Failed {
			gaps = append(gaps, fmt.Sprintf("%s（%s）：%s", s.Source, s.Environment, s.Detail))
		}
	}
	section("盤點缺口", gaps)
	var absent []string
	for _, s := range r.Sources {
		if s.Status == environment.Absent {
			absent = append(absent, s.Source+"（"+s.Environment+"）")
		}
	}
	fmt.Fprintf(w, "未偵測到的來源：%s\n", listOrNone(absent))
	fmt.Fprintln(w, "本次未安裝或移除任何工具，未啟用 Memory 或 Keeper。已安裝版本與路徑只留在本機。")
}

func printPending(w io.Writer, p environment.Pending) {
	parts := []string{p.Item.ID}
	add := func(label, value string) {
		if value != "" {
			parts = append(parts, label+value)
		}
	}
	if !strings.HasSuffix(p.Item.ID, ":"+p.Item.Name) {
		add("名稱 ", p.Item.Name)
	}
	add("類型 ", p.Item.Kind)
	add("環境 ", strings.Join(p.Environments, "、"))
	add("版本 ", strings.Join(p.Versions, "、"))
	add("設定值 ", p.Item.Value)
	add("用途 ", p.Item.Purpose)
	add("分類 ", p.Item.Category)
	if p.Item.Source == "" {
		add("", "來源不明")
	} else if p.Item.Source != p.Item.ID {
		add("來源 ", p.Item.Source)
	}
	add("需判斷是否相關 ", strings.Join(p.Similar, "、"))
	fmt.Fprintf(w, "  - %s\n", strings.Join(parts, "｜"))
}
