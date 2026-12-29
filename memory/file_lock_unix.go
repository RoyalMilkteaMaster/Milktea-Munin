//go:build !windows

package memory

import (
	"errors"
	"os"
	"syscall"
)

// TryLock 嘗試取得跨程序鎖，已被持有時立即回傳 ErrLocked。取得後，目前的命令會重新讀取本機設定。
func TryLock(path string) (unlock func(), err error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, err
	}
	expireConfig()
	return func() { file.Close() }, nil
}
