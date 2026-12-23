package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"milktea-munin/memory"
)

func init() {
	commands["memory-init"] = command{"建立或連接自己的記憶庫，重跑只補缺項", runMemoryInit}
}

func runMemoryInit(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("memory-init", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dataRoot := flags.String("data-root", "", "記憶庫位置，省略時沿用已接入的位置，首次使用為家目錄下的 agents-memory")
	confirm := flags.Bool("confirm", false, "使用者本人已確認使用 --data-root 指定的位置")
	if err := flags.Parse(args); err != nil {
		return exitUsage
	}
	if flags.NArg() > 0 || (*confirm && *dataRoot == "") {
		fmt.Fprintln(stderr, "用法：munin memory-init [--data-root <路徑> [--confirm]]")
		return exitUsage
	}

	home, runtimeRoot, err := localRoots()
	if err != nil {
		fmt.Fprintln(stderr, "失敗：", err)
		return exitFailed
	}
	options := memory.InitOptions{Home: home, RuntimeRoot: runtimeRoot, Confirmed: *confirm}
	if *dataRoot != "" {
		if strings.HasPrefix(*dataRoot, "~") {
			fmt.Fprintln(stderr, "請提供完整路徑，~ 未被展開：", *dataRoot)
			return exitUsage
		}
		if options.DataRoot, err = filepath.Abs(*dataRoot); err != nil {
			fmt.Fprintln(stderr, "失敗：", err)
			return exitFailed
		}
	}

	report, err := memory.Init(options)
	var question *memory.NeedsConfirmation
	if errors.As(err, &question) {
		fmt.Fprintf(stdout, "需要確認，尚未變更任何資料\n%s\n", question.Question)
		fmt.Fprintln(stdout, "使用者決定後執行：munin memory-init --data-root <路徑> --confirm")
		return exitNeedsConfirm
	}
	var secret *memory.SecretError
	if errors.As(err, &secret) {
		fmt.Fprintln(stderr, "輸入不符，未變更任何資料：", err)
		return exitUsage
	}
	if err != nil {
		fmt.Fprintf(stderr, "初始化未完成：%v\n既有內容未被覆寫，排除問題後可重新執行。\n", err)
		return exitFailed
	}
	printInitReport(stdout, report)
	return exitOK
}

// localRoots 回傳使用者家目錄與本機狀態目錄，後者可用 MUNIN_RUNTIME_ROOT 指定。
func localRoots() (home, runtimeRoot string, err error) {
	if home, err = os.UserHomeDir(); err != nil {
		return "", "", err
	}
	if runtimeRoot = os.Getenv("MUNIN_RUNTIME_ROOT"); runtimeRoot == "" {
		runtimeRoot = filepath.Join(home, ".munin")
	}
	if !filepath.IsAbs(home) || !filepath.IsAbs(runtimeRoot) {
		return "", "", fmt.Errorf("家目錄 %q 與本機狀態目錄 %q 必須是完整路徑", home, runtimeRoot)
	}
	return home, runtimeRoot, nil
}

func printInitReport(w io.Writer, r *memory.InitReport) {
	action := "已連接既有記憶庫"
	if r.Created {
		action = "已建立記憶庫"
	}
	fmt.Fprintf(w, "%s：%s\n", action, r.DataRoot)
	fmt.Fprintf(w, "  新增：%s\n", listOrNone(r.Added))
	fmt.Fprintf(w, "  保留：%s\n", listOrNone(r.Kept))
	fmt.Fprintln(w, "  其他分類在有內容時才建立")
	if r.Created {
		fmt.Fprintln(w, "  未搜尋其他位置。若已有記憶庫，請用 --data-root 指定以改接")
	}
	fmt.Fprintf(w, "已接入 AI：%s\n", listOrNone(r.Connected))
	if len(r.Connected) > 0 {
		fmt.Fprintln(w, "  依全域指引中的 Munin 區段判斷，新對話是否實際載入未在此驗證")
	}
	fmt.Fprintf(w, "同步狀態：%s\n", r.Sync)
	fmt.Fprintln(w, "能力缺口：")
	for _, gap := range r.Gaps {
		fmt.Fprintf(w, "  - %s\n", gap)
	}
	if len(r.Gaps) == 0 {
		fmt.Fprintln(w, "  未偵測到")
	}
	fmt.Fprintln(w, "本次未匯入原生記憶或歷史對話，未安裝工具、未啟用 Keeper、未修改任何 AI 的指令或設定。")
}

func listOrNone(items []string) string {
	if len(items) == 0 {
		return "無"
	}
	return strings.Join(items, "、")
}
