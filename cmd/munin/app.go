package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"

	"milktea-munin/memory"
	"milktea-munin/release"
)

// 以下由各平台的安裝命令共用。

// requireMemory 確認 Memory 已啟用，entry 是該平台初始化入口的呼叫方式。
func requireMemory(runtimeRoot, entry string) error {
	var enabled bool
	if err := memory.ReadConfigKey(runtimeRoot, "memory_enabled", &enabled); err != nil {
		return err
	}
	if !enabled {
		return &memory.NeedsConfirmation{Question: "Memory 尚未啟用，請先由使用者執行 " + entry + "。"}
	}
	return nil
}

// installApp 把發行包放到固定位置，回傳該處的執行檔。installed 表示目前執行的就是它。
func installApp(runtimeRoot string) (executable string, installed bool, err error) {
	current, err := os.Executable()
	if err == nil {
		current, err = filepath.EvalSymlinks(current)
	}
	if err != nil {
		return "", false, err
	}
	if executable, err = release.Install(current, version, filepath.Join(runtimeRoot, "app")); err != nil {
		return "", false, err
	}
	target, err := filepath.EvalSymlinks(executable)
	return executable, target == current, err
}

// runInstalled 由固定位置的程式接手。該處可能保留較新的版本，入口與指引須由同一版本產生。
func runInstalled(executable string, args []string, stdout, stderr io.Writer) int {
	cmd := exec.Command(executable, args...)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Run(); cmd.ProcessState == nil {
		fmt.Fprintln(stderr, "安裝未完成：", err)
		return exitFailed
	}
	return cmd.ProcessState.ExitCode()
}
