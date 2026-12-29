//go:build !windows

package main

import (
	"syscall"
	"testing"
	"time"
)

const hasPipes = true

// makePipe 建立具名管道，並守到 stop 為止。有程式等待讀取時記下並放行，測試才不會卡住。
func makePipe(t *testing.T, path string) (stop func() (waited bool)) {
	t.Helper()
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	done, result := make(chan bool), make(chan bool)
	go func() {
		waited := false
		for {
			select {
			case <-done:
				result <- waited
				return
			case <-time.After(100 * time.Millisecond):
				if fd, err := syscall.Open(path, syscall.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil { // 沒有讀取端時會失敗
					waited = true
					syscall.Close(fd)
				}
			}
		}
	}()
	return func() bool {
		close(done)
		return <-result
	}
}
