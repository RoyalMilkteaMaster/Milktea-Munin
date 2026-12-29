package main

import (
	"flag"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"milktea-munin/memory"
)

func init() {
	for name, c := range map[string]struct {
		summary string
		stage   memory.ReadStage
	}{
		"memory-read":   {"新對話載入必要背景，或依使用者要求重讀", memory.Background},
		"memory-check":  {"操作前檢查適用的紅燈、橘燈與相符的共同規則", memory.BeforeAction},
		"memory-search": {"資訊不足時依關鍵詞查找相關記憶", memory.Lookup},
	} {
		commands[name] = command{c.summary, func(args []string, stdout, stderr io.Writer) int {
			return runMemoryRead(name, c.stage, args, stdout, stderr)
		}}
	}
}

func runMemoryRead(name string, stage memory.ReadStage, args []string, stdout, stderr io.Writer) int {
	request := memory.ReadRequest{Stage: stage}
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(stderr)
	context := contextFlags(flags)
	flags.Func("domain", "工作所屬`領域`，可重複", func(value string) error {
		request.Domains = append(request.Domains, value)
		return nil
	})
	flags.Func("budget", "僅供實驗：這一次的額度，日常預設不變", func(value string) (err error) {
		if request.Budget, err = strconv.Atoi(value); err == nil && request.Budget < 1 {
			err = fmt.Errorf("須大於 0")
		}
		return err
	})
	if stage != memory.Background { // 重讀須取得完整的最新背景
		flags.Func("known", "已在對話中的`版本`，至少前 8 碼，可重複", func(value string) error {
			if len(value) < 8 {
				return fmt.Errorf("至少需要前 8 碼")
			}
			request.Known = append(request.Known, strings.ToLower(value))
			return nil
		})
	}
	if stage == memory.Lookup {
		flags.BoolVar(&request.Deep, "deep", false, "一併查找封存、待確認與歷史索引")
		flags.Func("continue", "續讀節錄或標題清單的`版本:位置`，照輸出的指示填寫，不加關鍵詞", func(value string) (err error) {
			version, offset, _ := strings.Cut(value, ":")
			if request.Offset, err = strconv.Atoi(offset); err != nil || request.Offset < 0 || len(version) < 8 {
				return fmt.Errorf("格式為 版本前 8 碼:位置")
			}
			request.Continue = strings.ToLower(version)
			return nil
		})
	}
	if err := flags.Parse(args); err != nil {
		return exitUsage
	}
	request.Terms = flags.Args()
	if slices.ContainsFunc(request.Terms, func(term string) bool { return strings.HasPrefix(term, "-") }) {
		fmt.Fprintln(stderr, "參數須放在關鍵詞之前")
		return exitUsage
	}
	if hasTerms := strings.TrimSpace(strings.Join(request.Terms, "")) != ""; stage == memory.Lookup && hasTerms == (request.Continue != "") ||
		stage == memory.Background && flags.NArg() > 0 {
		fmt.Fprintf(stderr, "用法：munin memory-read [參數]、munin memory-check [參數] [操作關鍵詞…]、munin memory-search [參數] <關鍵詞… | --continue 版本:位置>\n")
		return exitUsage
	}

	request.Context = *context
	_, runtimeRoot, err := localRoots()
	var result *memory.ReadResult
	if err == nil {
		removeExpired(runtimeRoot, stderr)
		request.RuntimeRoot = runtimeRoot
		if stage == memory.Background {
			syncLibrary(runtimeRoot, *context, memory.SyncStart) // 失敗時以本機內容繼續，結果由 notices 告知
		}
		result, err = memory.ReadMemory(request)
	}
	if err != nil {
		fmt.Fprintf(stderr, "未取得記憶：%v\n%s\n", err, memory.RulesCaution)
		return exitFailed
	}
	fmt.Fprint(stdout, result)
	return exitOK
}
