// Command munin 是 Milktea-Munin 的共用執行入口。
package main

import (
	"fmt"
	"io"
	"maps"
	"os"
	"slices"

	"milktea-munin/memory"
)

// 結束碼供平台 Skills 判斷下一步。
const (
	exitOK           = 0
	exitFailed       = 1
	exitUsage        = 2
	exitNeedsConfirm = 3 // 既有內容未變更，等待使用者決定
)

type command struct {
	summary string
	run     func(args []string, stdout, stderr io.Writer) int
}

// commands 由各命令自己的檔案在 init() 中登記，新增命令不需修改本檔。
var commands = map[string]command{}

func main() {
	os.Exit(runSafely(os.Args[1:], os.Stdout, os.Stderr))
}

// runSafely 攔截未預期的崩潰。Go 預設的結束碼 2 會被當成「輸入不符，未變更」，堆疊與崩潰的值也沒有經過憑證遮蔽。
// 與 run 分開，直接呼叫 run 的測試才看得到崩潰。
func runSafely(args []string, stdout, stderr io.Writer) (code int) {
	defer func() {
		if recover() != nil {
			fmt.Fprintln(stderr, "程式發生未預期的錯誤，已中止。無法判斷是否已經變更，重做前先檢查目前的內容。")
			code = exitFailed
		}
	}()
	return run(args, stdout, stderr)
}

func run(args []string, stdout, stderr io.Writer) (code int) {
	if len(args) > 0 {
		if maskSecrets(args[0]) {
			var out maskedOutput
			direct := stderr
			defer func() {
				if out.flush(nil); out.err == nil {
					return
				}
				fmt.Fprintln(direct, "輸出未能完整送出，命令可能已經執行，重做前先確認結果：", out.err)
				if code == exitOK {
					code = exitFailed
				}
			}()
			stdout, stderr = out.stream(stdout), out.stream(stderr)
		}
		if c, ok := commands[args[0]]; ok {
			defer memory.BeginCommand()() // 整個命令沿用同一份本機設定，不會混用兩個記憶庫
			return c.run(args[1:], stdout, stderr)
		}
		fmt.Fprintf(stderr, "未知命令：%s\n", args[0])
	}
	fmt.Fprintln(stderr, "用法：munin <命令> [參數]")
	for _, name := range slices.Sorted(maps.Keys(commands)) {
		fmt.Fprintf(stderr, "  %-24s %s\n", name, commands[name].summary)
	}
	return exitUsage
}
