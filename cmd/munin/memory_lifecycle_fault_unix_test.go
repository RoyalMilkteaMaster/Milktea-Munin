//go:build !windows

package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"testing"
	"time"
)

// 來源排除已解除、復原紀錄卻寫不進去時，須重新排除並還原全部檔案。
// 檔案大小的限制只設在另一個程序，不影響其他測試。
func TestRestoreExcludesAgainWhenTheRecordCannotBeSaved(t *testing.T) {
	const limit = 16 << 10
	if args := os.Getenv("MUNIN_TEST_LIMITED"); args != "" {
		var command []string
		at, err := time.Parse(time.RFC3339, os.Getenv("MUNIN_TEST_NOW"))
		if err == nil {
			err = json.Unmarshal([]byte(args), &command)
		}
		if err == nil {
			signal.Ignore(syscall.SIGXFSZ)
			err = syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: limit, Max: limit})
		}
		if err != nil {
			t.Fatal(err)
		}
		now = func() time.Time { return at }
		t.Setenv("HOME", os.Getenv("MUNIN_TEST_HOME")) // TestMain 會換成沒有設定的家目錄
		os.Exit(run(command, os.Stdout, os.Stderr))
	}

	f, imported := chatDecision(t)
	lifecycle(t, exitOK, "memory-forget", saved(t, "無關的偏好", strings.Repeat("無關的正文。", 3000))) // 剩下的紀錄超過限制
	lifecycle(t, exitOK, "memory-forget", imported[:4])
	record := f.path(".munin", "import-record.json")
	wantContains(t, readFile(t, record), `"excluded":true`)
	before := snapshot(t, f.home)
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(record, old, old); err != nil {
		t.Fatal(err)
	}

	args, _ := json.Marshal([]string{"memory-restore", "--id", imported[1]})
	child := exec.Command(os.Args[0], "-test.run=^TestRestoreExcludesAgainWhenTheRecordCannotBeSaved$")
	child.Env = append(os.Environ(), "MUNIN_TEST_LIMITED="+string(args), "MUNIN_TEST_HOME="+f.home, "HOME="+t.TempDir(), "MUNIN_TEST_NOW="+now().Format(time.RFC3339))
	out, _ := child.CombinedOutput()
	if code := child.ProcessState.ExitCode(); code != exitFailed || !strings.Contains(string(out), "forgotten.json") || !strings.Contains(string(out), "file too large") {
		t.Fatalf("應因復原紀錄過大而失敗，結束碼 %d：%s", code, out)
	}
	// 失敗發生在解除排除之後：排除紀錄曾改寫，最後的內容仍與原本逐位元組相同。
	if info, err := os.Stat(record); err != nil || info.ModTime().Equal(old) {
		t.Errorf("失敗時還沒有解除排除，沒有測到要驗證的步驟：%v", err)
	}
	wantSame(t, before, snapshot(t, f.home))
	munin(t, exitOK, "memory-restore", "--id", imported[1])
	wantLacks(t, readFile(t, record), `"excluded":true`)
}
