package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"milktea-munin/release"
)

func init() {
	commands["update"] = command{"檢查新版本，經確認後更新或回復上一版", runUpdate}
}

func runUpdate(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("update", flag.ContinueOnError)
	flags.SetOutput(stderr)
	auto := flags.Bool("auto", false, "由排程或平台觸發，依設定決定是否檢查及套用，無事時不輸出")
	confirm := flags.String("confirm", "", "使用者本人已確認要更新到的版本")
	rollback := flags.Bool("rollback", false, "回復更新前保留的上一版")
	if err := flags.Parse(args); err != nil {
		return exitUsage
	}
	if flags.NArg() > 0 || flags.NFlag() > 1 {
		fmt.Fprintln(stderr, "用法：munin update [--auto | --confirm <版本> | --rollback]")
		return exitUsage
	}
	_, runtimeRoot, err := localRoots()
	if err != nil {
		fmt.Fprintln(stderr, "失敗：", err)
		return exitFailed
	}
	state, err := updateMunin(release.UpdateOptions{RuntimeRoot: runtimeRoot, Auto: *auto, Confirm: *confirm, Rollback: *rollback})

	code := exitOK
	if err != nil {
		code = exitFailed
	}
	switch state.Result {
	case release.ResultNone:
		if err != nil {
			fmt.Fprintln(stderr, "未執行更新，未變更：", err)
		}
		return code
	case release.ResultCurrent:
		if !*auto {
			fmt.Fprintf(stdout, "已是最新版本 %s\n", state.Current)
		}
	case release.ResultAvailable:
		fmt.Fprintf(stdout, "有新版本 %s，目前為 %s，尚未變更。\n使用者確認後執行：munin update --confirm %s\n",
			state.Latest, state.Current, state.Latest)
		if err == nil {
			code = exitNeedsConfirm
		}
	case release.ResultUpdated:
		if k, err := newKeeper(""); err == nil {
			_ = k.Settle(updateJob, 0, 0) // 未能更新時由下次喚醒重新計算
		}
		fmt.Fprintf(stdout, "已更新：%s → %s，記憶、權限與設定未變更。\n上一版已保留，可執行 munin update --rollback 回復。\n", version, state.Current)
	case release.ResultRolledBack:
		fmt.Fprintf(stdout, "已回復為 %s，%s 不會再自動套用。\n", state.Current, state.Skipped)
	case release.ResultCheckFailed:
		fmt.Fprintf(stderr, "無法檢查新版本，未變更，仍使用 %s\n", state.Current)
	case release.ResultDownloadFailed:
		fmt.Fprintf(stderr, "未能套用新版本，未變更，仍使用 %s\n", state.Current)
	case release.ResultRestored:
		fmt.Fprintf(stderr, "更新失敗，已恢復 %s\n", state.Current)
	case release.ResultRestoreFailed:
		if state.Current == "" {
			fmt.Fprintln(stderr, "未能恢復上一版，目前安裝的執行檔無法使用")
		} else {
			fmt.Fprintf(stderr, "未能恢復上一版，目前為 %s\n", state.Current)
		}
	}
	if err != nil {
		fmt.Fprintln(stderr, "原因：", err)
	}
	return code
}

// updateMunin 以目前執行檔的位置、版本與來源執行更新，供 update 與設定入口共用。
func updateMunin(o release.UpdateOptions) (release.State, error) {
	executable, err := os.Executable()
	if err == nil {
		executable, err = filepath.EvalSymlinks(executable)
	}
	if err != nil {
		return release.State{}, err
	}
	o.Executable, o.Version, o.Source = executable, version, updateSource
	return release.Update(o)
}
