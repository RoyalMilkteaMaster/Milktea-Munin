package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"milktea-munin/environment"
	"milktea-munin/keeper"
	"milktea-munin/memory"
)

// runCommand 供測試替換安裝、設定與登入。
var runCommand environment.Runner = environment.RunCommand

func init() {
	commands["requirement-setup"] = command{"比對可攜需求與這台電腦，確認後只補缺項", runRequirementSetup}
}

func runRequirementSetup(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("requirement-setup", flag.ContinueOnError)
	flags.SetOutput(stderr)
	apply := flags.String("apply", "", "使用者本人已確認的確認檔 YAML，省略時只比對")
	login := flags.String("login", "", "對指定項目執行官方登入指令，由本人在官方頁面完成")
	profile := flags.String("profile", "", "這台電腦要使用的既有個別清單名稱")
	dataRoot := flags.String("data-root", "", "私人資料位置，省略時沿用已接入的位置，首次使用為家目錄下的 agents-memory")
	confirm := flags.Bool("confirm", false, "使用者本人已確認使用 --data-root 指定的位置")
	if err := flags.Parse(args); err != nil {
		return exitUsage
	}
	if flags.NArg() > 0 || (*confirm && *dataRoot == "") || strings.HasPrefix(*dataRoot, "~") || (*apply != "" && *login != "") {
		fmt.Fprintln(stderr, "用法：munin requirement-setup [--apply <檔案> | --login <識別>] [--profile <名稱>] [--data-root <完整路徑> [--confirm]]")
		return exitUsage
	}

	ctx := context.Background()
	o := environment.SetupOptions{Scan: scanEnvironment, Run: runCommand, Profile: *profile}
	var features []feature
	report, err := func() (_ *environment.SetupReport, err error) {
		if o.Location.Home, o.Location.RuntimeRoot, err = localRoots(); err != nil {
			return nil, err
		}
		o.Location.DataRoot, o.Location.Confirmed = *dataRoot, *confirm
		if *login != "" {
			connected, err := environment.Login(ctx, o, *login)
			for _, name := range connected {
				fmt.Fprintf(stdout, "已登入：%s\n", name)
			}
			return nil, err
		}
		if *apply != "" {
			data, err := memory.ReadRegular(*apply)
			if err != nil {
				return nil, err
			}
			if o.Confirmation, err = environment.ParseConfirmation(data); err != nil {
				return nil, err
			}
		}
		root, err := memory.LocateDataRoot(o.Location)
		if err != nil {
			return nil, err
		}
		if features, err = previousFeatures(o.Location.Home, root, o.Location.RuntimeRoot); err != nil {
			return nil, err
		}
		if o.Confirmation != nil {
			for _, name := range o.Confirmation.Restore {
				if !slices.ContainsFunc(features, func(f feature) bool { return f.name == name && (f.restore || f.active) }) {
					return nil, fmt.Errorf("確認檔的 restore 含沒有啟用紀錄的功能，未執行任何安裝：%s", name)
				}
			}
		}
		return environment.Setup(ctx, o)
	}()
	var question *memory.NeedsConfirmation
	if errors.As(err, &question) {
		fmt.Fprintf(stdout, "需要確認，尚未變更任何資料\n%s\n使用者決定後加上 --data-root <路徑> --confirm 重新執行。\n", question.Question)
		return exitNeedsConfirm
	}
	if err != nil {
		fmt.Fprintf(stderr, "建置未完成：%v\n排除問題後可重新執行，只會補缺項。\n", err)
		return exitFailed
	}
	if *login != "" {
		return exitOK
	}

	restorable := slices.ContainsFunc(features, func(f feature) bool { return f.restore })
	if report.NoList && !restorable && o.Confirmation == nil {
		printMissingSource(stdout, report)
		return exitNeedsConfirm
	}
	if o.Confirmation != nil {
		for i := range features {
			features[i].apply(o, report.DataRoot)
		}
	}
	printSetupReport(stdout, report, features, o.Confirmation != nil)
	if o.Confirmation == nil {
		if restorable || slices.ContainsFunc(report.Steps, func(s environment.Step) bool { return s.State == environment.Missing }) {
			return exitNeedsConfirm
		}
		return exitOK
	}
	if slices.ContainsFunc(features, func(f feature) bool { return f.failed }) ||
		slices.ContainsFunc(report.Steps, func(s environment.Step) bool { return s.State == environment.SetupFailed }) {
		return exitFailed
	}
	return exitOK
}

// feature 是私人資料或本機設定顯示曾經啟用的功能。
type feature struct {
	name, label, detail     string
	active, restore, failed bool // 目前已啟用、應接回、接回失敗
	settings                keeper.Settings
}

// previousFeatures 依私人資料與本機設定判斷原先啟用的功能，不變更任何資料。
// 這台電腦的明確設定優先，使用者停用過的功能不接回。
func previousFeatures(home, dataRoot, runtimeRoot string) ([]feature, error) {
	exists := func(name string) (bool, error) {
		_, err := os.Stat(filepath.Join(dataRoot, name))
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return err == nil, err
	}
	const disabled = "這台電腦已停用，不接回"

	m := feature{name: "memory", label: "Memory"}
	var enabled *bool
	if err := memory.ReadConfigKey(runtimeRoot, "memory_enabled", &enabled); err != nil {
		return nil, err
	}
	used, err := exists("MEMORY.md")
	switch {
	case err != nil:
		return nil, err
	case enabled != nil && *enabled:
		m.active, m.detail = true, "已接入，不重建"
		report, err := memory.InspectAt(home, runtimeRoot, dataRoot)
		if err != nil {
			return nil, err
		}
		m.detail += describeMemory(report)
	case enabled != nil:
		m.detail = disabled
	case used:
		m.restore, m.detail = true, "私人資料中有記憶，接回這份記憶庫"
	default:
		m.detail = "私人資料中沒有啟用紀錄，不啟用"
	}

	s := feature{name: "keeper", label: "Keeper"}
	var saved *keeper.Settings
	if err := memory.ReadConfigKey(runtimeRoot, "keeper", &saved); err != nil {
		return nil, err
	}
	switch {
	case saved != nil && !saved.Enabled:
		s.detail = disabled
	case saved != nil:
		k, err := newKeeper(runtimeRoot)
		if err != nil {
			return nil, err
		}
		status, err := k.Status()
		if err != nil {
			return nil, err
		}
		s.settings, s.active, s.restore = *saved, status.Installed, !status.Installed
		s.detail = map[bool]string{true: "排程已登記，不重複建立", false: "已啟用，但未確認排程存在，依原設定重新登記"}[status.Installed]
	default:
		s.detail = "私人資料中沒有設備啟用 Keeper 的紀錄，不啟用"
		previous, err := keeper.EnabledElsewhere(dataRoot)
		if err != nil {
			s.detail = "無法判斷原先是否啟用：" + err.Error()
		} else if previous != nil {
			s.settings, s.restore = *previous, true
			s.detail = fmt.Sprintf("其他設備已啟用，建立這台電腦的排程。頻率 %s，AI %s。喚醒方式依這台電腦決定，要由 ORCA 喚醒時在確認檔的 keeper 指明 scheduler: orca 與 workspace", previous.Frequency, orNone(previous.Agent))
		}
	}
	return []feature{m, s}, nil
}

// describeMemory 列出同步、已接入的 AI 與缺口，使用者才知道接回後哪些帳號還不能使用。
func describeMemory(r *memory.InitReport) string {
	return "。同步狀態：" + r.Sync + "。已接入 AI：" + strings.Join(append([]string{listOrNone(r.Connected)}, r.Gaps...), "\n    - ")
}

// apply 接回使用者勾選的功能，已啟用的不再處理。
func (f *feature) apply(o environment.SetupOptions, dataRoot string) {
	if !f.restore {
		return
	}
	f.restore = false
	if !slices.Contains(o.Confirmation.Restore, f.name) {
		f.detail = "未勾選，未接回"
		return
	}
	var notes []string
	err := func() error {
		if f.name == "memory" {
			o.Location.DataRoot = dataRoot
			report, err := memory.Init(o.Location)
			if err != nil {
				return err
			}
			f.detail = "已接回 " + report.DataRoot + describeMemory(report)
			notes = []string{"舊電腦的帳號、專案與隨拋聊天限制只存在該電腦，沒有帶來。需要限制時以 munin memory-access 重新設定"}
			return nil
		}
		k, err := newKeeper(o.Location.RuntimeRoot)
		if err != nil {
			return err
		}
		chosen := o.Confirmation.Keeper
		f.settings.Frequency = cmp.Or(chosen.Frequency, f.settings.Frequency)
		f.settings.Agent = cmp.Or(chosen.Agent, f.settings.Agent)
		f.settings.Scheduler = cmp.Or(chosen.Scheduler, f.settings.Scheduler)
		f.settings.Workspace = cmp.Or(chosen.Workspace, f.settings.Workspace)
		// 與設定中心相同，在設定的鎖內核對記憶庫後套用，兩者取得鎖的順序因此一致。
		if err = memory.HoldConfig(o.Location.RuntimeRoot, func() (err error) {
			notes, err = k.Apply(f.settings)
			return err
		}); err != nil {
			return err
		}
		status, err := k.Status()
		if err != nil {
			return err
		}
		f.detail = fmt.Sprintf("已接回，排程 %s，頻率 %s，AI %s", status.Settings.Scheduler, status.Settings.Frequency, orNone(status.Settings.Agent))
		if status.Manager != "" && status.Manager != status.Device.ID {
			notes = append(notes, "管理電腦仍是其他設備。舊電腦不再使用時，以 munin-settings 改指定這台")
		}
		notes = append(notes, status.Gaps...)
		return nil
	}()
	f.active = err == nil
	if err != nil {
		f.failed, f.detail = true, "接回失敗："+err.Error()
	}
	for _, note := range notes {
		f.detail += "\n    - " + note
	}
}

func printMissingSource(w io.Writer, r *environment.SetupReport) {
	fmt.Fprintf(w, "缺少私人來源，尚未變更任何資料\n%s 沒有這台電腦可用的需求清單。\n", filepath.Join(r.DataRoot, "environment"))
	if len(r.Profiles) > 0 {
		fmt.Fprintf(w, "可用的個別清單：%s。請以 --profile 指定。\n", strings.Join(r.Profiles, "、"))
		return
	}
	fmt.Fprintln(w, "請先取得自己的私人資料，再以 --data-root <完整路徑> --confirm 指定。舊電腦還沒有備份時，先在舊電腦執行 munin-make-a-requirement-backup。")
}

func printSetupReport(w io.Writer, r *environment.SetupReport, features []feature, applied bool) {
	if applied {
		fmt.Fprintln(w, "建置結果")
	} else {
		fmt.Fprintln(w, "建置清單，尚未變更任何資料")
	}
	fmt.Fprintf(w, "私人資料：%s，清單模式 %s", r.DataRoot, r.Settings.Mode)
	if r.Settings.Profile != "" {
		fmt.Fprintf(w, "，個別清單 %s", r.Settings.Profile)
	}
	fmt.Fprintf(w, "\n這台電腦：%s（%s/%s）\n", strings.Join(r.Environments, "、"), runtime.GOOS, runtime.GOARCH)
	if r.NoList {
		fmt.Fprintln(w, "缺口：私人資料中沒有這台電腦可用的需求清單")
	}
	if len(r.Profiles) > 0 {
		fmt.Fprintf(w, "未使用個別清單。私人資料中有：%s，可用 --profile 指定\n", strings.Join(r.Profiles, "、"))
	}

	section := func(title string, include func(environment.Step) bool, line func(environment.Step) string) {
		printed := false
		for _, s := range r.Steps {
			if !include(s) {
				continue
			}
			if !printed {
				fmt.Fprintf(w, "%s：\n", title)
				printed = true
			}
			fmt.Fprintf(w, "  - %s\n", line(s))
		}
	}
	line := func(s environment.Step) string {
		parts := []string{s.Name()}
		for _, text := range []string{s.Requirement.Purpose, s.Detail} {
			if text != "" {
				parts = append(parts, text)
			}
		}
		if len(s.Command) > 0 && slices.Contains([]string{environment.Missing, environment.SetupFailed, environment.Authorize}, s.State) {
			label := "指令 "
			if s.Command[0] == "sudo" {
				label = "需管理員授權，由本人執行 "
			}
			parts = append(parts, label+shellLine(s.Command))
		}
		return strings.Join(parts, "｜")
	}
	choice := func(s environment.Step) string {
		return map[bool]string{true: "[v] ", false: "[ ] "}[s.Selected] + line(s)
	}
	missing := func(category string, recommended bool) func(environment.Step) bool {
		return func(s environment.Step) bool {
			return s.State == environment.Missing && s.Requirement.Category == category && (category == environment.Required || s.Requirement.Recommended == recommended)
		}
	}
	section("必要", missing(environment.Required, false), choice)
	section("推薦選用", missing(environment.Optional, true), choice)
	section("其他選用", missing(environment.Optional, false), choice)
	if !applied {
		section("硬體相容性未能事先確認，安裝時才由工具回報", func(s environment.Step) bool { return s.Unverified }, environment.Step.Name)
	}
	for _, group := range []struct{ state, title string }{
		{environment.Installed, "本次完成"},
		{environment.Satisfied, "已符合，未重裝"},
		{environment.Declined, "略過，未勾選"},
		{environment.Deferred, "專案限定，延後處理"},
		{environment.Skipped, "忽略，不安裝"},
		{environment.SetupFailed, "失敗，重跑會再處理"},
		{environment.Incompatible, "不相容"},
		{environment.Authorize, "需本人授權"},
		{environment.Manual, "需人工處理"},
	} {
		section(group.title, func(s environment.Step) bool { return s.State == group.state }, line)
	}
	section("待登入或無法確認登入，由本人完成", func(s environment.Step) bool { return s.Login == environment.LoginPending }, func(s environment.Step) string {
		return s.Name() + "｜munin requirement-setup --login " + shellLine([]string{s.Requirement.ID})
	})
	section("登入狀態無法查詢，請本人確認", func(s environment.Step) bool { return s.Login == environment.LoginUnknown }, environment.Step.Name)

	fmt.Fprintln(w, "原先啟用的功能：")
	for _, f := range features {
		mark := ""
		if f.restore {
			mark = "[v] "
		}
		fmt.Fprintf(w, "  - %s%s｜%s\n", mark, f.label, f.detail)
	}
	for _, s := range r.Sources {
		if s.Status == environment.Failed {
			fmt.Fprintf(w, "盤點缺口：%s（%s）：%s\n", s.Source, s.Environment, s.Detail)
		}
	}
	if applied {
		fmt.Fprintln(w, "未搬移任何憑證。登入、管理員授權與需人工處理的項目由本人完成後，重跑只補缺項。")
		return
	}
	printDefaultConfirmation(w, r, features)
}

// printDefaultConfirmation 輸出符合預設勾選的確認檔，使用者可增減後套用。
func printDefaultConfirmation(w io.Writer, r *environment.SetupReport, features []feature) {
	fmt.Fprintln(w, "確認檔（預設勾選，由使用者增減並確認後才能套用）：")
	list := func(indent, name string, items []string) {
		if len(items) == 0 {
			fmt.Fprintf(w, "%s%s: []\n", indent, name)
			return
		}
		fmt.Fprintf(w, "%s%s:\n%s  - %s\n", indent, name, indent, strings.Join(items, "\n"+indent+"  - "))
	}
	fmt.Fprintln(w, "install:")
	for _, e := range r.Environments {
		var install []string
		for _, s := range r.Steps {
			if s.State == environment.Missing && s.Selected && s.Environment == e {
				install = append(install, fmt.Sprintf("%q", s.Requirement.ID))
			}
		}
		list("  ", e, install)
	}
	var restore []string
	for _, f := range features {
		if f.restore {
			restore = append(restore, f.name)
		}
	}
	list("", "restore", restore)
}

func plainArgument(arg string) bool {
	return !strings.ContainsAny(arg, " \t<>|&;()$`\"'\\*?[]#~!{}")
}

// shellLine 組成可直接貼上的一行指令。
func shellLine(command []string) string {
	quoted := make([]string, len(command))
	for i, arg := range command {
		if quoted[i] = arg; !plainArgument(arg) {
			quoted[i] = "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
		}
	}
	return strings.Join(quoted, " ")
}
