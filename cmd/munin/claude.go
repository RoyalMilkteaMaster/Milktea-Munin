package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"unicode/utf8"

	"milktea-munin/ai-platforms/claude"
	"milktea-munin/environment"
	"milktea-munin/memory"
	"milktea-munin/release"
)

func init() {
	commands["claude-install"] = command{"在一個 Claude Code 帳號安裝或更新四個管理入口，指定 --connect 才接入共同記憶", runClaudeInstall}
	commands[claude.SessionCommand] = command{"由 Claude Code 的啟動 Hook 執行，提供新對話的背景與通知", runClaudeSessionStart}
}

// claudeContext 回傳目前 Claude Code 對話的識別，不在 Claude Code 內執行時為 false。
// 帳號由設定目錄判斷，不採用對話自行宣告的值。
func claudeContext() (bool, memory.Context) {
	if os.Getenv("CLAUDECODE") == "" {
		return false, memory.Context{}
	}
	c := memory.Context{AI: "claude", Account: memory.Unconnected,
		Environment: environment.Current(), Conversation: os.Getenv("CLAUDE_CODE_SESSION_ID")}
	if home, runtimeRoot, err := localRoots(); err == nil {
		c.Account = claude.Account(home, runtimeRoot)
	}
	return true, c
}

func runClaudeInstall(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("claude-install", flag.ContinueOnError)
	flags.SetOutput(stderr)
	connect := flags.String("connect", "", "使用者同意讓這個帳號讀寫共同記憶，並指定`帳號名稱`，例如 work")
	if err := flags.Parse(args); err != nil {
		return exitUsage
	}
	if flags.NArg() > 0 {
		fmt.Fprintln(stderr, "用法：munin claude-install [--connect <帳號名稱>]。其他帳號以環境變數 CLAUDE_CONFIG_DIR 指定設定目錄")
		return exitUsage
	}
	if *connect != "" && !claude.ValidAccount(*connect) {
		fmt.Fprintln(stderr, "帳號名稱只能使用英數字與 . _ @ -，並以英數字開頭")
		return exitUsage
	}
	report, err := installClaude(*connect)
	var question *memory.NeedsConfirmation
	if errors.As(err, &question) {
		fmt.Fprintf(stdout, "需要處理，這個 Claude Code 帳號尚未變更\n%s\n", question.Question)
		return exitNeedsConfirm
	}
	if err != nil {
		fmt.Fprintln(stderr, "安裝未完成：", err)
		return exitFailed
	}
	fmt.Fprintf(stdout, "已安裝四個管理入口（%s），在新的 Claude Code 對話輸入：\n", report.Folder)
	for _, name := range claude.Entries {
		fmt.Fprintf(stdout, "  /%s\n", name)
	}
	fmt.Fprintf(stdout, "這次寫入：%s\n", listOrNone(report.Changed))
	if report.Account == "" {
		fmt.Fprintln(stdout, "共同記憶：尚未接入。需要時先執行 /munin-memory-init")
	} else {
		fmt.Fprintf(stdout, "共同記憶：已接入為 %s，從新對話開始生效\n", report.Account)
	}
	if report.HooksDisabled {
		fmt.Fprintln(stdout, "注意：settings.json 的 disableAllHooks 停用了所有 Hook，新對話改由 AI 依指引讀取記憶")
	}
	fmt.Fprintln(stdout, "未啟用 Memory 或 Keeper，未變更其他指令、Skills 與工具設定。")
	return exitOK
}

func installClaude(connect string) (*claude.Report, error) {
	home, runtimeRoot, err := localRoots()
	if err != nil {
		return nil, err
	}
	if connect != "" {
		var enabled bool
		if err := memory.ReadConfigKey(runtimeRoot, "memory_enabled", &enabled); err != nil {
			return nil, err
		}
		if !enabled {
			return nil, &memory.NeedsConfirmation{Question: "Memory 尚未啟用，請先由使用者執行 /munin-memory-init。"}
		}
	}
	executable, err := os.Executable()
	if err == nil {
		executable, err = filepath.EvalSymlinks(executable)
	}
	if err != nil {
		return nil, err
	}
	if executable, err = release.Install(executable, version, filepath.Join(runtimeRoot, "app")); err != nil {
		return nil, err
	}
	return claude.Install(claude.Options{Home: home, RuntimeRoot: runtimeRoot, Executable: executable, Connect: connect})
}

// hookOutputLimit 低於 Claude Code 的 10,000 字元上限，超過時平台只提供開頭的預覽。
const hookOutputLimit = 9000

func runClaudeSessionStart(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet(claude.SessionCommand, flag.ContinueOnError)
	flags.SetOutput(stderr)
	checkUpdate := flags.Bool("check-update", false, "只檢查版本，不輸出，供背景執行")
	if err := flags.Parse(args); err != nil || flags.NArg() > 0 {
		return exitUsage
	}
	home, runtimeRoot, err := localRoots()
	if err != nil || claude.Account(home, runtimeRoot) == memory.Unconnected {
		return exitOK // 共用同一份 settings.json 的其他帳號也會執行這個 Hook
	}
	if *checkUpdate {
		// 失敗不打擾使用者，結果記錄後由 notices 依通知模式告知。
		updateMunin(release.UpdateOptions{RuntimeRoot: runtimeRoot, Auto: true})
		return exitOK
	}

	fmt.Fprintln(stdout, "Munin 啟動訊息")
	var background bytes.Buffer
	commands["memory-read"].run(nil, &background, &background) // 失敗時的說明同樣要提供給對話
	if utf8.RuneCount(background.Bytes()) > hookOutputLimit {
		fmt.Fprintln(stdout, "必要背景過長，無法在此提供。開始處理工作前先執行一次 munin memory-read。")
	} else {
		stdout.Write(background.Bytes())
	}
	// 無人值守的執行沒有使用者可告知，留給下一個對話。
	if os.Getenv("CLAUDE_CODE_SESSION_ATTENDED") != "0" {
		commands["notices"].run(nil, stdout, io.Discard)
	}
	return exitOK
}
