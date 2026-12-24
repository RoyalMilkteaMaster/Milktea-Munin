package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"milktea-munin/environment"
	"milktea-munin/keeper"
	"milktea-munin/memory"
)

// syncAfter 是成功後屬於「重要變更」的命令。值是代表寫入的參數，沒有這些參數時命令只是查看，不觸發同步。
var syncAfter = map[string][]string{"memory-write": nil, "project-update": nil, "memory-pending": {"accept", "discard"}, "requirement-backup": {"apply"}}

func changesLibrary(name string, args []string) bool {
	flags, ok := syncAfter[name]
	return ok && (flags == nil || slices.ContainsFunc(args, func(arg string) bool {
		flag, value, _ := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		return strings.HasPrefix(arg, "-") && value != "false" && slices.Contains(flags, flag)
	}))
}

// contextNames 是 contextFlags 登記的參數。
var contextNames = []string{"ai", "account", "project", "environment", "conversation"}

func init() {
	commands["memory-sync"] = command{"保存記憶庫的版本到本機 Git，已設定私人遠端時與其他設備同步", runMemorySync}
	keeperJobs["git-sync"] = keeper.Job{
		Check: func(ctx context.Context) (bool, error) {
			r, err := keeperSync()
			if err != nil {
				return false, err
			}
			needed, err := memory.SyncNeeded(ctx, r)
			return needed, keeperFailure(err)
		},
		Run: func(ctx context.Context) (keeper.Outcome, error) {
			r, err := keeperSync()
			if err != nil {
				return keeper.Outcome{}, err
			}
			result, err := memory.SyncLibrary(ctx, r)
			if err == nil && result.Failure != nil {
				err = result.Failure
			}
			if err != nil {
				return keeper.Outcome{}, keeperFailure(err)
			}
			return keeper.Outcome{Decisions: result.Decisions - result.Memories}, nil // 記憶的衝突由待確認記憶告知
		},
	}
}

func syncRequest(runtimeRoot string, c memory.Context, event memory.SyncEvent) (memory.SyncRequest, error) {
	timeout := time.Minute
	if event == memory.SyncStart || event == memory.SyncChange { // 使用者正在等待
		timeout = 8 * time.Second
	}
	device, err := keeper.LocalDevice(runtimeRoot)
	return memory.SyncRequest{RuntimeRoot: runtimeRoot, Context: c, Device: device.ID, Event: event, Timeout: timeout, Now: time.Now()}, err
}

// keeperSync 是排程喚醒時的情境。偵測不到平台時沒有對話、帳號或專案，環境限制仍然適用。
func keeperSync() (memory.SyncRequest, error) {
	_, runtimeRoot, err := localRoots()
	if err != nil {
		return memory.SyncRequest{}, err
	}
	c := *contextFlags(flag.NewFlagSet("git-sync", flag.ContinueOnError))
	if c.AI == "" {
		c.AI, c.Account, c.Environment = memory.None, memory.None, environment.Current()
		c.Project, c.Dir = memory.None, ""
		if c.Ephemeral == "" {
			c.Ephemeral = "0"
		}
	}
	return syncRequest(runtimeRoot, c, memory.SyncSchedule)
}

func keeperFailure(err error) error {
	var failure *memory.SyncFailure
	if errors.As(err, &failure) {
		return &keeper.Failure{Kind: failure.Kind, Err: err}
	}
	return err
}

// syncLibrary 處理讀取前的取得與重要變更，尚未使用版本管理時不建立。讀取不提交也不推送。
func syncLibrary(runtimeRoot string, c memory.Context, event memory.SyncEvent) (*memory.SyncResult, error) {
	dataRoot, err := memory.ConnectedDataRoot(runtimeRoot)
	if err != nil || !memory.HasRepository(dataRoot) {
		return nil, err
	}
	r, err := syncRequest(runtimeRoot, c, event)
	if err != nil {
		return nil, err
	}
	r.ReceiveOnly = event == memory.SyncStart
	return memory.SyncLibrary(context.Background(), r)
}

// syncChange 在寫入成功後執行，結果只影響同步，不改變寫入命令的結束碼。
func syncChange(args []string, stdout io.Writer) {
	var out maskedOutput // requirement-backup 的輸出不經過遮蔽
	defer out.flush()
	stdout = out.stream(stdout)
	_, runtimeRoot, err := localRoots()
	if err != nil {
		return
	}
	flags := flag.NewFlagSet("memory-sync", flag.ContinueOnError)
	c := contextFlags(flags)
	for i, arg := range args {
		name, value, joined := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		if !strings.HasPrefix(arg, "-") || !slices.Contains(contextNames, name) {
			continue
		}
		if !joined && i+1 < len(args) {
			value = args[i+1]
		}
		flags.Set(name, value)
	}
	result, err := syncLibrary(runtimeRoot, *c, memory.SyncChange)
	var restricted *memory.Restricted
	switch {
	case errors.As(err, &restricted):
		fmt.Fprintln(stdout, "同步：這次對話的授權不含同步，內容已保存在本機")
	case err != nil:
		fmt.Fprintf(stdout, "同步：本機 Git 尚未提交，內容已保存在檔案中，執行 munin memory-sync 查看（%v）\n", err)
	case result == nil || result.Skipped != "":
	case result.Question != "":
		fmt.Fprintln(stdout, "同步：需要使用者決定才能繼續，內容已保存在本機。執行 munin memory-sync 查看")
	case result.Failure != nil:
		fmt.Fprintf(stdout, "同步：遠端尚未同步（%s），本機內容仍保留\n", result.Failure.Kind)
	case len(result.Held) > 0 || result.Conflicts > 0:
		fmt.Fprintln(stdout, "同步：有未納入或待確認的內容，執行 munin memory-sync 查看")
	case result.Pushed && result.Committed:
		fmt.Fprintln(stdout, "同步：本機 Git 已提交，遠端已同步")
	case result.Pushed:
		fmt.Fprintln(stdout, "同步：先前尚未送出的內容已同步到遠端")
	}
}

func runMemorySync(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("memory-sync", flag.ContinueOnError)
	c := contextFlags(flags)
	event := memory.SyncManual
	flags.Func("event", "同步`時機`：manual（使用者要求，預設）、start、end、change、reconnect 或 schedule", func(value string) error {
		if event = memory.SyncEvent(value); !slices.Contains(memory.SyncEvents, event) {
			return errors.New("不是可用的時機")
		}
		return nil
	})
	remote := flags.String("remote", "", "連接使用者本人的私人遠端`位址`，不可含帳號密碼")
	confirm := flags.Bool("confirm", false, "使用者本人已確認輸出的問題")
	takeOver := flags.Bool("take-over", false, "使用者本人決定改由這個執行環境負責 Git")
	clean := flags.Bool("clean-history", false, "只送出目前合格的內容，尚未送出的舊提交留在這台電腦，須加上 --confirm")
	if err := parseFlags(flags, args, stderr); err != nil {
		return exitUsage
	}
	if flags.NArg() > 0 || event != memory.SyncManual && (*remote != "" || *confirm || *takeOver || *clean) {
		fmt.Fprintln(stderr, "用法：munin memory-sync [--event <時機>]\n設定：munin memory-sync [--remote <私人遠端>] [--take-over] [--clean-history] [--confirm]")
		return exitUsage
	}
	_, runtimeRoot, err := localRoots()
	var r memory.SyncRequest
	if err == nil {
		if _, statErr := os.Stat(runtimeRoot); statErr != nil { // 尚未使用任何功能，不建立設備識別
			err = errors.New("尚未接入記憶庫，請先執行 munin memory-init")
		} else {
			r, err = syncRequest(runtimeRoot, *c, event)
		}
	}
	var result *memory.SyncResult
	if err == nil {
		r.Remote, r.Confirmed, r.TakeOver, r.CleanHistory = *remote, *confirm, *takeOver, *clean
		result, err = memory.SyncLibrary(context.Background(), r)
	}
	if err != nil {
		return syncFailure(err, result, stdout, stderr)
	}
	return printSyncResult(stdout, result)
}

func syncFailure(err error, result *memory.SyncResult, stdout, stderr io.Writer) int {
	var restricted *memory.Restricted
	var invalid memory.InvalidInput
	if errors.As(err, &invalid) {
		fmt.Fprintln(stderr, "輸入不符：", err)
	} else if errors.As(err, &restricted) {
		fmt.Fprintln(stdout, err)
	} else {
		fmt.Fprintln(stderr, "失敗：", err)
	}
	switch {
	case invalid != "":
		fmt.Fprintln(stdout, "本機 Git：未變更\n遠端：本次未執行同步")
		return exitUsage
	case result != nil && result.Checked:
		fmt.Fprintln(stdout, "本機 Git：已保存，之後的步驟未完成\n遠端：尚未同步")
	default:
		fmt.Fprintln(stdout, "本機 Git：未完成，記憶檔案仍保留在這台電腦\n遠端：尚未同步")
	}
	return exitFailed
}

// printSyncResult 分開說明本機與遠端，任何一方成功都不代表另一方完成。
func printSyncResult(w io.Writer, r *memory.SyncResult) int {
	switch {
	case r.Skipped != "":
		fmt.Fprintf(w, "本機 Git：未執行，%s\n", r.Skipped)
	case r.Committed:
		fmt.Fprintln(w, "本機 Git：已提交")
	case r.Received:
		fmt.Fprintln(w, "本機 Git：已取得其他設備的變更，這台沒有新的提交")
	case r.Checked:
		fmt.Fprintln(w, "本機 Git：無變化，沒有提交")
	default:
		fmt.Fprintln(w, "本機 Git：未變更")
	}
	code := exitOK
	if r.Failure != nil {
		code = exitFailed
		fmt.Fprintf(w, "遠端：%s（%s），本機內容仍保留，下次會續做\n原因：%v\n", r.Remote, r.Failure.Kind, r.Failure)
	} else {
		fmt.Fprintf(w, "遠端：%s\n", r.Remote)
	}
	restricted := 0
	for _, held := range r.Held {
		if held.Path == "" {
			restricted++
			continue
		}
		if held.Incoming {
			fmt.Fprintf(w, "未套用其他設備的變更：%s，%s。這台電腦的檔案沒有改變\n", held.Path, held.Reason)
			continue
		}
		fmt.Fprintf(w, "未納入同步：%s，%s。內容只在這台電腦\n", held.Path, held.Reason)
	}
	if restricted > 0 {
		fmt.Fprintf(w, "未納入同步：另有 %d 個檔案受授權限制\n", restricted)
	}
	for _, note := range r.Notes {
		fmt.Fprintf(w, "注意：%s\n", note)
	}
	conflicts := r.Decisions
	if r.Question != "" {
		code = exitNeedsConfirm
		conflicts--
	}
	if conflicts > 0 {
		fmt.Fprintf(w, "待確認：%d 項，不同設備對同一內容的修改互相矛盾，雙方都已保留。記憶以 munin memory-pending 由使用者決定，設定與可攜需求見該檔的 sync_conflicts\n", conflicts)
	}
	if r.Question != "" {
		fmt.Fprintf(w, "需要使用者決定：%s\n", r.Question)
	}
	return code
}
