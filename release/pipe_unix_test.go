//go:build !windows

package release_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// 更新的備份與安裝位置的檔案被換成具名管道時，更新與回復不等待。
func TestUpdateDoesNotWaitForPipes(t *testing.T) {
	u := updated(t)
	const refused = "不是一般檔案"
	store := func(name string) string { return filepath.Join(u.home, ".munin", "update", name) }
	run := func(path string, wantCode int, args ...string) string {
		t.Helper()
		if err := os.Rename(path, path+".synthetic-saved"); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(path, 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, u.exe, args...)
		cmd.Env = isolated(u.home)
		out, _ := cmd.CombinedOutput()
		if ctx.Err() != nil {
			t.Fatalf("%v 等待具名管道 %s", args, path) // 之後的檢查會讀取同一個檔案
		}
		if code := cmd.ProcessState.ExitCode(); code != wantCode {
			t.Errorf("%v 結束碼 %d，預期 %d\n%s", args, code, wantCode, out)
		}
		return string(out)
	}
	putBack := func(path string) {
		t.Helper()
		if err := os.Rename(path+".synthetic-saved", path); err != nil {
			t.Fatal(err)
		}
	}

	path := filepath.Join(store("previous"), "record.json")
	wantContains(t, run(path, 1, "update", "--rollback"), refused)
	putBack(path)

	path = filepath.Join(store("previous"), "files", skillFile)
	wantContains(t, run(path, 1, "update", "--rollback"), "未能恢復", refused)
	putBack(path)
	u.wantVersion("v1.0.1")

	if err := os.Rename(store("previous"), store("applying")); err != nil {
		t.Fatal(err)
	}
	path = filepath.Join(store("applying"), "record.json")
	wantContains(t, run(path, 1, "update"), "尚未完成的更新", refused)
	putBack(path)
	if err := os.Rename(store("applying"), store("previous")); err != nil {
		t.Fatal(err)
	}

	// 安裝位置的檔案讀不到時視為與備份不同，照常以備份取代。
	path = filepath.Join(u.install, skillFile)
	run(path, 0, "update", "--rollback")
	os.Remove(path + ".synthetic-saved")
	u.wantVersion("v1.0.0")
}
