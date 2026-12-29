package main

import (
	"cmp"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"milktea-munin/environment"
	"milktea-munin/memory"
)

// scanEnvironment 供測試替換盤點來源。
var scanEnvironment = environment.ScanMachine

// scanPart 供測試替換 Keeper 的盤點來源，參數表示只盤點 ORCA，否則只盤點其他來源。
var scanPart = environment.ScanPart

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
			Location: memory.InitOptions{Home: home, RuntimeRoot: runtimeRoot, DataRoot: *dataRoot, Confirmed: *confirm},
			Now:      now(), Scan: scanEnvironment, Mode: *mode, Profile: *profile,
		}
		if *list != "" {
			if o.UserList, err = memory.ReadRegular(*list); err != nil {
				return nil, err
			}
		}
		if *apply != "" {
			if o.Decisions, err = memory.ReadRegular(*apply); err != nil {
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
	// 換機會依記憶庫的紀錄判斷是否接回 Keeper，備份時一併核對。
	k, err := newKeeper("")
	if err == nil {
		_ = settleInventory(k, report) // 未能更新時由下次喚醒重新計算
		err = k.SyncRecord()
	}
	if err != nil {
		fmt.Fprintf(stdout, "缺口：需求已保存，但 Keeper 的啟用紀錄未能更新，換機時可能無法正確判斷是否接回：%v\n", err)
	}
	if _, runtimeRoot, err := localRoots(); err == nil && *apply != "" {
		syncChange(stdout, runtimeRoot, *contextFlags(flag.NewFlagSet("requirement-backup", flag.ContinueOnError)))
	}
	return exitOK
}

var pendingTitles = []struct{ reason, title string }{
	{environment.NewItem, "新發現，尚未分類"},
	{environment.NewEnvironment, "已確認的需求，出現在未列入的環境"},
	{environment.RemovedItem, "上次基準有、這次未偵測到，需求未變更"},
	{environment.Changed, "設定值或來源與需求不同，需求未變更"},
	{environment.ListDiffers, "本人清單與已確認的需求不同，需求未變更"},
	{environment.Unrecognized, "本人清單中未能對應到盤點結果"},
}

func printBackupReport(w io.Writer, r *environment.Report) {
	if r.Saved {
		fmt.Fprintf(w, "已保存本機基準：%s\n", now().Format(time.DateOnly))
		if len(r.Pending) > 0 {
			fmt.Fprintf(w, "仍有 %d 項待決，下次會再列出\n", len(r.Pending))
		}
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
	section("ORCA 自動化與 Bot 的指示內容不會保存，清除這台電腦前請本人另行保存", instructionsNotSaved(r))
	section("可攜需求疑似含憑證，會隨私人資料同步，請移除", r.Suspicious)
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

// instructionsNotSaved 列出要帶走或待決、但指示內容沒有備份的項目。
// 不排除這台電腦未偵測到的：可能只有其中一個環境沒有，多提醒一次好過漏掉。
func instructionsNotSaved(r *environment.Report) (ids []string) {
	add := func(id string) {
		if strings.HasPrefix(id, "orca-automation:") || strings.HasPrefix(id, "orca-bot:") {
			ids = append(ids, id)
		}
	}
	for _, p := range r.Pending {
		add(p.Item.ID)
	}
	for _, item := range r.Requirements {
		if item.Category != environment.Ignored {
			add(item.ID)
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids)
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
	if !slices.Equal(p.Item.Environments, p.Environments) {
		add("適用 ", strings.Join(p.Item.Environments, "、"))
	}
	value := func(i environment.Item) string { return i.Value }
	source := func(i environment.Item) string { return i.Source }
	add("設定值 ", cmp.Or(eachEnvironment(p.Items, value), p.Item.Value))
	add("用途 ", p.Item.Purpose)
	add("分類 ", p.Item.Category)
	add("版本條件 ", p.Item.Version)
	add("別名 ", strings.Join(p.Item.Aliases, "、"))
	if s := eachEnvironment(p.Items, source); p.Item.Source == "" && s == "" {
		add("", "來源不明")
	} else if s = cmp.Or(s, p.Item.Source); s != p.Item.ID {
		add("來源 ", s)
	}
	if p.Reason == environment.Changed {
		var current []string
		for _, i := range p.Items {
			now := p.Current.ValueIn(i.Environment)
			if i.Value == "" {
				now = p.Current.Source
			}
			if !slices.Contains(current, now) {
				current = append(current, now)
			}
		}
		add("需求為 ", strings.Join(current, "、"))
	}
	add("需判斷是否相關 ", strings.Join(p.Similar, "、"))
	fmt.Fprintf(w, "  - %s\n", strings.Join(parts, "｜"))
}

// eachEnvironment 在各環境內容相同時只列一次，不同時逐一列出。
func eachEnvironment(items []environment.Item, get func(environment.Item) string) string {
	var values, labelled []string
	for _, i := range items {
		if !slices.Contains(values, get(i)) {
			values = append(values, get(i))
		}
		labelled = append(labelled, i.Environment+"="+cmp.Or(get(i), "不明"))
	}
	if len(values) == 1 {
		return values[0]
	}
	return strings.Join(labelled, "、")
}
