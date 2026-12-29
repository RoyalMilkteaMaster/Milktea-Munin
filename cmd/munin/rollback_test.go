package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"milktea-munin/memory"
)

// 可攜需求寫到一半失敗時，記憶庫位置、清單選擇與已改寫的清單都回到原狀。
func TestFailedListsRestoreSettings(t *testing.T) {
	const decide = "items: [{id: apt:ripgrep, purpose: 搜尋文字, category: required}]\n"
	single := func(t *testing.T, m *machine) { m.apply(exitOK, decide, "--mode", "single") }
	for name, test := range map[string]struct {
		prepare func(*testing.T, *machine)
		library string
		run     func(*machine) string
	}{
		"改接另一個記憶庫": {single, "另一份", func(m *machine) string {
			return m.apply(exitFailed, decide, "--data-root", m.path("另一份"), "--confirm", "--mode", "independent", "--profile", "synthetic")
		}},
		"同一個記憶庫改變模式": {single, "agents-memory", func(m *machine) string {
			return m.apply(exitFailed, "items: []\n", "--mode", "independent", "--profile", "synthetic")
		}},
		"以設定中心改變模式": {single, "agents-memory", func(m *machine) string {
			return munin(m.t, exitFailed, append([]string{"settings"}, set("environment.mode=independent", "environment.profile=synthetic")...)...)
		}},
		"共用清單已改寫": {func(t *testing.T, m *machine) { m.apply(exitOK, decide) }, "agents-memory", func(m *machine) string {
			return m.apply(exitFailed, "items:\n  - {id: apt:ripgrep, category: optional, scope: common}\n  - {id: apt:jq, purpose: 處理 JSON, category: required, scope: profile}\n", "--profile", "synthetic")
		}},
		"第一次使用": {nil, "另一份", func(m *machine) string {
			return m.apply(exitFailed, decide, "--data-root", m.path("另一份"), "--confirm", "--mode", "independent", "--profile", "synthetic")
		}},
		"第一次使用且共用清單已改寫": {nil, "另一份", func(m *machine) string {
			return m.apply(exitFailed, "items:\n  - {id: apt:ripgrep, purpose: 搜尋文字, category: required, scope: common}\n  - {id: apt:jq, purpose: 處理 JSON, category: required, scope: profile}\n",
				"--data-root", m.path("另一份"), "--confirm", "--profile", "synthetic")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t, apt("ripgrep", "14.1.0"), apt("jq", "1.7"))
			if test.prepare != nil {
				test.prepare(t, m)
			}
			closed := m.path(test.library, "environment", "profiles")
			if err := errors.Join(os.MkdirAll(closed, 0o700), os.Chmod(closed, 0o500)); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(closed, 0o700) })
			if f, err := os.Create(filepath.Join(closed, "probe")); err == nil {
				f.Close()
				t.Skip("目前帳號不受目錄權限限制")
			}
			settings := func() string { // 沒有設定檔與沒有任何鍵相同
				config := map[string]any{}
				if data, err := os.ReadFile(m.path(".munin", "config.json")); err == nil {
					if err := json.Unmarshal(data, &config); err != nil {
						t.Fatal(err)
					}
				}
				data, err := json.Marshal(config)
				if err != nil {
					t.Fatal(err)
				}
				return string(data)
			}
			libraries := func() map[string]string {
				all := snapshot(t, m.home)
				for name := range all {
					if strings.HasPrefix(name, ".munin/") {
						delete(all, name)
					}
				}
				return all
			}
			before, files := settings(), libraries()
			out := test.run(m)
			if after := settings(); after != before {
				t.Errorf("失敗後設定改變：\n前 %s\n後 %s", before, after)
			}
			wantSame(t, files, libraries())
			wantContains(t, out, "permission denied")
			wantLacks(t, out, "未能還原")
		})
	}
}

// 等待通知的鎖時收緊授權，原命令不得再顯示或記錄，也不整理記憶庫中的啟用紀錄。
func TestNoticesCheckAccessInsideLock(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("注入點以 Unix 的系統呼叫記錄")
	}
	f := newPointFixture(t)
	work, runtimeRoot := filepath.Join(f.home, "work"), filepath.Join(f.home, ".munin")
	start := func(args ...string) (*exec.Cmd, *strings.Builder) {
		cmd, out := exec.Command(filepath.Join(runtimeRoot, "app", "munin"), args...), new(strings.Builder)
		cmd.Dir, cmd.Stdout, cmd.Stderr = work, out, out
		cmd.Env = []string{"HOME=" + f.home, "PATH=" + os.Getenv("PATH"), "TMPDIR=" + t.TempDir(), memory.EphemeralEnv + "=0"}
		if err := os.Chmod(cmd.Path, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		return cmd, out
	}
	unlock, err := memory.Lock(filepath.Join(runtimeRoot, "notices.json.lock"))
	if err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, filepath.Join(f.home, "記憶庫甲"))
	notices, out := start("notices", "--ai", "codex", "--project", "none")
	time.Sleep(time.Second) // 讓它開始等待。還沒開始時同樣應停止，只是沒有測到這個時機
	limit, said := start("memory-access", "--limit", "ai:codex=isolated")
	err = limit.Wait()
	unlock()
	if err != nil {
		t.Fatalf("%v\n%s", err, said)
	}
	notices.Wait()
	if code := notices.ProcessState.ExitCode(); code != exitFailed {
		t.Errorf("結束碼 %d，預期 %d", code, exitFailed)
	}
	wantContains(t, out.String(), "未列出需要告知的事項", "授權設定已改變，請重新執行")
	wantLacks(t, out.String(), "待決", "需要告知使用者")
	if _, err := os.Stat(filepath.Join(runtimeRoot, "notices.json")); err == nil {
		t.Error("停止後仍記為已告知")
	}
	wantSame(t, before, snapshot(t, filepath.Join(f.home, "記憶庫甲")))
}

// writerFunc 讓測試在命令輸出時檢查當下的狀態。
type writerFunc func([]byte) (int, error)

func (w writerFunc) Write(data []byte) (int, error) { return w(data) }

// 核對授權到輸出、記錄之間持有本機設定的鎖，其他程序這時不能收緊授權。
func TestNoticesHoldConfigWhileTelling(t *testing.T) {
	home, _ := settingsUser(t)
	memoryInit(t, exitOK)
	candidate(t, "主題", "global")
	var out strings.Builder
	told := writerFunc(func(data []byte) (int, error) {
		if unlock, err := memory.TryLock(filepath.Join(home, ".munin", "config.json.lock")); !errors.Is(err, memory.ErrLocked) {
			t.Errorf("輸出時沒有持有本機設定的鎖：%v", err)
			if err == nil {
				unlock()
			}
		}
		return out.Write(data)
	})
	if code := run([]string{"notices", "--project", "none"}, told, &out); code != exitOK {
		t.Errorf("結束碼 %d", code)
	}
	wantContains(t, out.String(), "待決：記憶待確認 1 項")
}
