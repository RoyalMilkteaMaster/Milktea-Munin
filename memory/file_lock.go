package memory

import (
	"errors"
	"time"
)

// ErrLocked 表示另一個程序正持有鎖。
var ErrLocked = errors.New("另一個 Munin 程序正在使用")

// Lock 等待並取得跨程序鎖，最多十秒。程序結束時由作業系統釋放，不會留下失效的鎖。
func Lock(path string) (unlock func(), err error) {
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		unlock, err = TryLock(path)
		if !errors.Is(err, ErrLocked) || time.Now().After(deadline) {
			return unlock, err
		}
	}
}
