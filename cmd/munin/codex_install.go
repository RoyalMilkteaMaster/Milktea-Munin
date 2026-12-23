package main

import (
	"cmp"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"milktea-munin/ai-platforms/codex"
	"milktea-munin/environment"
	"milktea-munin/memory"
	"milktea-munin/release"
)

func init() {
	commands["codex-install"] = command{"在一個 Codex 帳號安裝或更新四個管理入口，指定 --connect 才接入共同記憶", runCodexInstall}
}

func runCodexInstall(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("codex-install", flag.ContinueOnError)
	flags.SetOutput(stderr)
	folder := flags.String("codex-home", "", "Codex 設定目錄，省略時依 CODEX_HOME，再來是家目錄下的 .codex")
	connect := flags.String("connect", "", "使用者同意讓這個帳號讀寫共同記憶，並指定`帳號名稱`，例如 work")
	if err := flags.Parse(args); err != nil {
		return exitUsage
	}
	if flags.NArg() > 0 {
		fmt.Fprintln(stderr, "用法：munin codex-install [--codex-home <路徑>] [--connect <帳號名稱>]")
		return exitUsage
	}
	if *connect != "" && !codex.ValidAccount(*connect) {
		fmt.Fprintln(stderr, "帳號名稱只能使用英數字與 . _ @ -，並以英數字開頭")
		return exitUsage
	}
	report, err := installCodex(*folder, *connect)
	var question *memory.NeedsConfirmation
	if errors.As(err, &question) {
		fmt.Fprintf(stdout, "需要處理，這個 Codex 帳號尚未變更\n%s\n", question.Question)
		return exitNeedsConfirm
	}
	if err != nil {
		fmt.Fprintln(stderr, "安裝未完成：", err)
		return exitFailed
	}
	fmt.Fprintln(stdout, "已安裝四個管理入口，在新的 Codex 對話輸入名稱或由 /skills 選取：")
	for _, name := range codex.Entries {
		fmt.Fprintf(stdout, "  $%s\n", name)
	}
	if report.Account == "" {
		fmt.Fprintln(stdout, "共同記憶：尚未接入。需要時先執行 $munin-memory-init")
	} else {
		fmt.Fprintf(stdout, "共同記憶：已接入為 %s，從新對話開始生效\n", report.Account)
	}
	for _, warning := range report.Warnings {
		fmt.Fprintf(stdout, "注意：%s\n", warning)
	}
	fmt.Fprintln(stdout, "未啟用 Memory 或 Keeper，未變更其他指令、Skills 與工具設定。")
	return exitOK
}

func installCodex(folder, connect string) (*codex.Report, error) {
	home, runtimeRoot, err := localRoots()
	if err != nil {
		return nil, err
	}
	if folder, err = filepath.Abs(cmp.Or(folder, os.Getenv("CODEX_HOME"), filepath.Join(home, ".codex"))); err != nil {
		return nil, err
	}
	if connect != "" {
		var enabled bool
		if err := memory.ReadConfigKey(runtimeRoot, "memory_enabled", &enabled); err != nil {
			return nil, err
		}
		if !enabled {
			return nil, &memory.NeedsConfirmation{Question: "Memory 尚未啟用，請先由使用者執行 $munin-memory-init。"}
		}
	}
	executable, err := os.Executable()
	if err == nil {
		executable, err = filepath.EvalSymlinks(executable)
	}
	if err != nil {
		return nil, err
	}
	app := filepath.Join(runtimeRoot, "app")
	if executable, err = release.Install(executable, version, app); err != nil {
		return nil, err
	}
	return codex.Install(codex.Options{Home: home, Folder: folder, App: app, Executable: executable,
		Environment: environment.Current(), Connect: connect})
}
