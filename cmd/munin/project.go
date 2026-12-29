package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"milktea-munin/memory"
)

// now 供測試控制日期。
var now = time.Now

func init() {
	commands["project-show"] = command{"辨識目前專案，顯示概覽與正式文件位置", runProjectShow}
	commands["project-update"] = command{"登記專案或更新概覽與進度，無變化時不寫入", runProjectUpdate}
}

func runProjectShow(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("project-show", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dir := flags.String("dir", ".", "專案或工作樹內的任一目錄")
	id := flags.String("project", "", "改以專案識別查詢")
	context := contextFlags(flags)
	if err := flags.Parse(args); err != nil {
		return exitUsage
	}
	if flags.NArg() > 0 {
		fmt.Fprintln(stderr, "用法：munin project-show [--dir <路徑> | --project <專案識別>]")
		return exitUsage
	}
	_, runtimeRoot, err := localRoots()
	if err != nil {
		return projectFailure(err, nil, stdout, stderr)
	}
	p, err := memory.ShowProject(runtimeRoot, *context, *dir, *id)
	switch {
	case err != nil:
		return projectFailure(err, nil, stdout, stderr)
	case p.ID != "":
		printProject(stdout, p)
		if note := p.Note(); note != "" {
			fmt.Fprintln(stdout, note)
		}
	case len(p.Candidates) > 0:
		return projectFailure(&memory.NeedsConfirmation{Question: p.Question()}, nil, stdout, stderr)
	default:
		fmt.Fprintf(stdout, "尚未登記的專案：%s\n沒有可能相符的既有概覽，執行 munin project-update 時會建立。\n", p.Root)
	}
	return exitOK
}

func runProjectUpdate(args []string, stdout, stderr io.Writer) int {
	u := memory.ProjectUpdate{Now: now()}
	flags := flag.NewFlagSet("project-update", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&u.Dir, "dir", ".", "專案或工作樹內的任一目錄")
	flags.StringVar(&u.ProjectID, "project", "", "使用者本人已確認這是哪個既有專案")
	flags.BoolVar(&u.New, "new", false, "使用者本人已確認這是另一個新專案")
	flags.StringVar(&u.Seen, "seen", "", "project-show 顯示的版本，改動既有內容時必填")
	flags.StringVar(&u.Name, "name", "", "專案名稱，首次登記預設為資料夾名稱")
	flags.StringVar(&u.Summary, "summary", "", "一句簡介")
	flags.StringVar(&u.State, "state", "", "進行中、暫停、已完成或已封存")
	flags.StringVar(&u.Basis, "basis", "", "已完成或已封存的依據")
	flags.StringVar(&u.Progress, "progress", "", "必要進度與下一步")
	flags.Func("doc", "正式文件相對於專案根目錄的路徑，可重複", func(path string) error {
		u.Documents = append(u.Documents, path)
		return nil
	})
	context := contextFlags(flags)
	if err := flags.Parse(args); err != nil {
		return exitUsage
	}
	if flags.NArg() > 0 || (u.New && u.ProjectID != "") {
		fmt.Fprintln(stderr, "用法：munin project-update [--dir <路徑>] [--project <專案識別> | --new] [--seen <版本>] [欄位]")
		return exitUsage
	}
	u.Context = *context
	var err error
	if _, u.RuntimeRoot, err = localRoots(); err != nil {
		return projectFailure(err, nil, stdout, stderr)
	}
	p, changed, err := memory.UpdateProject(u)
	var restricted *memory.Restricted
	if errors.As(err, &restricted) {
		return writeFailure(err, stdout, stderr)
	}
	if err != nil {
		return projectFailure(err, p, stdout, stderr)
	}
	if changed {
		fmt.Fprintln(stdout, "已保存於本機，未執行同步")
		context.Project = p.ID
		printSavedNotice(stdout, u.RuntimeRoot, *context, false, true)
	} else {
		fmt.Fprintln(stdout, "無變化，未寫入概覽或每日摘要")
	}
	printProject(stdout, p)
	syncChange(stdout, u.RuntimeRoot, u.Context)
	return exitOK
}

func projectFailure(err error, p *memory.Project, stdout, stderr io.Writer) int {
	var question *memory.NeedsConfirmation
	var invalid memory.InvalidInput
	var secret *memory.SecretError
	switch {
	case errors.As(err, &question):
		fmt.Fprintf(stdout, "需要確認，尚未變更任何資料\n%s\n", question.Question)
		return exitNeedsConfirm
	case errors.Is(err, memory.ErrVersionChanged):
		fmt.Fprintln(stdout, "需要確認，概覽尚未變更：未提供所見版本，或內容在讀取後已被修改。核對下列現況後，以新的 --seen 重新執行。")
		if p != nil && p.Overview != nil {
			printProject(stdout, p)
		}
		return exitNeedsConfirm
	case errors.As(err, &secret):
		fmt.Fprintf(stderr, "輸入不符，未變更：%v\n", err)
		if p != nil { // 路徑被拒時還沒有辨識專案，與既有內容無關
			fmt.Fprintln(stderr, "這次輸入沒有憑證時，它在既有概覽或當日摘要中：以新內容取代概覽的該欄位，或由使用者自行開啟檔案移除。")
		}
		return exitUsage
	case errors.As(err, &invalid):
		fmt.Fprintln(stderr, "輸入不符，未變更：", err)
		return exitUsage
	}
	fmt.Fprintln(stderr, "失敗：", err)
	return exitFailed
}

func printProject(w io.Writer, p *memory.Project) {
	if p.Overview == nil {
		fmt.Fprintf(w, "專案：%s（%s）\n位置：%s\n概覽：尚未建立\n", p.Name, p.ID, p.Root)
		return
	}
	withheld := p.Overview.Withheld()
	if withheld == "" {
		fmt.Fprintf(w, "專案：%s（%s）\n", p.Overview.Title, p.ID)
	} else {
		fmt.Fprintf(w, "專案：%s\n", p.ID)
	}
	if p.Root == "" {
		fmt.Fprintln(w, "位置：此電腦找不到，在專案目錄執行 munin project-update 可重新連接")
	} else {
		fmt.Fprintf(w, "位置：%s\n", p.Root)
	}
	if withheld != "" {
		fmt.Fprintf(w, "概覽：%s\n", p.OverviewPlace())
		if version := p.Overview.Version(); version != "" {
			fmt.Fprintf(w, "版本：%s\n", version)
		}
		fmt.Fprintln(w, withheld)
		return
	}
	fmt.Fprintf(w, "概覽：%s\n版本：%s\n%s\n", p.OverviewPlace(), p.Overview.Version(), p.Overview.Body)
	fmt.Fprintln(w, "來源（技術細節與正式決策以原專案文件為準）：")
	for _, source := range p.Overview.Sources {
		if strings.HasPrefix(source, "git-") {
			continue // 只供辨識專案
		}
		path := p.DocumentPath(source)
		if path == "" {
			fmt.Fprintf(w, "  - %s\n", source)
			continue
		}
		missing := ""
		if _, err := os.Stat(path); err != nil {
			missing = "（目前找不到）"
		}
		fmt.Fprintf(w, "  - %s%s\n", path, missing)
	}
}
