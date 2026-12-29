package memory

import (
	"errors"
	"syscall"
)

const errorSharingViolation = syscall.Errno(32)

// TryLock 嘗試取得跨程序鎖，已被持有時立即回傳 ErrLocked。取得後，目前的命令會重新讀取本機設定。
// 以不共用的方式開啟檔案，其他程序在關閉前無法再開啟。
func TryLock(path string) (unlock func(), err error) {
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	handle, err := syscall.CreateFile(name, syscall.GENERIC_WRITE, 0, nil, syscall.OPEN_ALWAYS, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if errors.Is(err, errorSharingViolation) {
		return nil, ErrLocked
	}
	if err != nil {
		return nil, err
	}
	expireConfig()
	return func() { syscall.CloseHandle(handle) }, nil
}
