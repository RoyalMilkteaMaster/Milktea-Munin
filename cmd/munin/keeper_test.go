package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"milktea-munin/keeper"
)

type noScheduler struct{ keeper.Scheduler }

func (noScheduler) Name() string                   { return "orca" }
func (noScheduler) Available(keeper.Entry) error   { return nil }
func (noScheduler) Install(keeper.Entry) error     { return nil }
func (noScheduler) Remove(string) error            { return nil }
func (noScheduler) Installed(string) (bool, error) { return true, nil }

func keeperCommand(t *testing.T, wantCode int, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	if code := run(args, &out, &out); code != wantCode {
		t.Fatalf("%v 結束碼 %d，預期 %d\n%s", args, code, wantCode, out.String())
	}
	return out.String()
}

// ORCA 預檢只在確實需要 AI 時以 0 結束，AI 依狀態處理並回報完成。
func TestKeeperCommands(t *testing.T) {
	home := newUser(t)
	bin := t.TempDir()
	write(t, filepath.Join(bin, "codex"), "#!/bin/sh\n")
	if err := os.Chmod(filepath.Join(bin, "codex"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	runtimeRoot := filepath.Join(home, "另一個 runtime")
	root := []string{"--runtime-root", runtimeRoot}
	wake := append([]string{"keeper-run", "--scheduler", "orca"}, root...)

	// 未啟用時喚醒不做事，也不需要 AI。
	keeperCommand(t, exitFailed, wake...)
	keeperCommand(t, exitUsage, "keeper-run")
	keeperCommand(t, exitUsage, append([]string{"keeper-done"}, root...)...)
	wantContains(t, keeperCommand(t, exitOK, append([]string{"keeper-status"}, root...)...), "未啟用")

	changed := false
	keeperJobs["tool-inventory"] = keeper.Job{
		Check: func(context.Context) (bool, error) { return changed, nil },
		Run:   func(context.Context) (keeper.Outcome, error) { return keeper.Outcome{NeedsAI: true}, nil },
	}
	t.Cleanup(func() { delete(keeperJobs, "tool-inventory") })
	k, err := newKeeper(runtimeRoot)
	if err != nil {
		t.Fatal(err)
	}
	k.Schedulers = []keeper.Scheduler{noScheduler{}}
	enable := func() {
		t.Helper()
		if _, err := k.Apply(keeper.Settings{Enabled: true, Agent: "codex", Custom: map[string]string{"tidy": "1h"}}); err != nil {
			t.Fatal(err)
		}
	}
	enable()
	if out := keeperCommand(t, exitFailed, wake...); out != "" {
		t.Errorf("無待辦應保持安靜：%s", out)
	}
	wantContains(t, keeperCommand(t, exitOK, append([]string{"keeper-status"}, root...)...), "tool-inventory", "無待辦", "未啟用 Memory", "執行模組尚未提供")

	if err := os.Remove(filepath.Join(runtimeRoot, "keeper", "state.json")); err != nil {
		t.Fatal(err)
	}
	changed = true
	keeperCommand(t, exitOK, wake...)
	wantContains(t, keeperCommand(t, exitOK, append([]string{"keeper-status"}, root...)...), "待 AI 判斷")
	keeperCommand(t, exitFailed, wake...)
	done := append([]string{"keeper-done"}, root...)
	keeperCommand(t, exitOK, append(done, "--decisions", "2", "tool-inventory")...)
	wantContains(t, keeperCommand(t, exitOK, append([]string{"keeper-status"}, root...)...), "待決（2 項）")
	keeperCommand(t, exitFailed, append(done, "tool-inventory")...)
	if entries, _ := os.ReadDir(home); len(entries) != 1 {
		t.Errorf("家目錄出現預期外的項目：%v", entries)
	}
}
