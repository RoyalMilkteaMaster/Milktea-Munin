package memory

import (
	"encoding/binary"
	"path/filepath"
	"syscall"
	"testing"
)

// 一次匯入只開啟一次本機設定，之後辨識來源的專案都沿用它。結果恰好相同時，只有開啟的次數能分辨有沒有重新讀取。
// 開啟的通知只有 Linux 的 inotify 提供，macOS 的 kqueue 沒有。
func TestImportOpensConfigOnce(t *testing.T) {
	c := newCommitCase(t)
	r := c.request()
	r.Context.Project, r.Context.Dir = "", t.TempDir()
	watch, err := syscall.InotifyInit1(syscall.IN_CLOEXEC | syscall.IN_NONBLOCK)
	c.must(err)
	defer syscall.Close(watch)
	_, err = syscall.InotifyAddWatch(watch, filepath.Join(c.runtimeRoot, configFile), syscall.IN_OPEN|syscall.IN_CLOSE_NOWRITE) // 相同的事件不會合併
	c.must(err)
	opened := func() (count int) {
		buffer := make([]byte, 4096)
		n, _ := syscall.Read(watch, buffer)
		for at := 0; at < n; at += syscall.SizeofInotifyEvent + int(binary.NativeEndian.Uint32(buffer[at+12:])) {
			if binary.NativeEndian.Uint32(buffer[at+4:])&syscall.IN_OPEN != 0 {
				count++
			}
		}
		return count
	}
	s, err := newImportScan(r)
	c.must(err)
	if n := opened(); n != 1 {
		t.Errorf("開始匯入時開啟設定 %d 次，應為 1 次", n)
	}
	if id := s.projectAt(t.TempDir()); id != None {
		t.Errorf("未登記的目錄辨識為 %q", id)
	}
	c.must(s.recheck())
	if n := opened(); n != 0 {
		t.Errorf("辨識來源的專案時又開啟設定 %d 次", n)
	}
}
