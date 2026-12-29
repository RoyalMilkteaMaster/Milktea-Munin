//go:build !windows

package memory

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// 建立目錄之後、取得它的識別以前，目錄被其他程式搬走（Reviewer B 第 19 輪）。
func TestNewFolderReplacedBeforeItIsOpened(t *testing.T) {
	for _, with := range []string{"具名管道", "另一個空目錄"} {
		t.Run(with, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "a", "new.md")
			dir := filepath.Dir(path)
			old := afterMkdir
			defer func() { afterMkdir = old }()
			afterMkdir = func(at string) {
				err := os.Rename(at, at+".away")
				if err == nil && with == "具名管道" {
					err = syscall.Mkfifo(at, 0o600)
				} else if err == nil {
					err = os.Mkdir(at, 0o700)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			links, _ := followLinks(path)
			edit := &fileEdit{path: path, real: path, names: []seenName{{path, links}}, after: ParseDocument([]byte("新"))}
			done := make(chan error, 1)
			go func() { done <- writeFiles([]*fileEdit{edit}, nil) }()
			var err error
			select {
			case err = <-done:
			case <-time.After(5 * time.Second):
				if fd, err := syscall.Open(dir, syscall.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil { // 放行等待中的讀取
					syscall.Close(fd)
				}
				t.Fatal("等待具名管道的寫入端")
			}
			if left, _ := os.ReadDir(dir + ".away"); len(left) != 0 {
				t.Errorf("在其他程式搬走的目錄留下 %v", left)
			}
			if with == "具名管道" {
				if info, failed := os.Lstat(dir); err == nil || failed != nil || info.Mode()&fs.ModeNamedPipe == 0 {
					t.Errorf("應失敗並保留具名管道：%v、%v", err, failed)
				}
				return
			}
			// 界線：建立與取得識別是兩個動作，這之間換成的目錄無法與這次建立的分辨，見 docs/memory-write.md。寫入的結果仍須是真的。
			if data, failed := os.ReadFile(path); err != nil || failed != nil || string(data) != "新" {
				t.Errorf("寫入的結果不符：%v、%v、%q", err, failed, data)
			}
			folder := edit.made[0].open
			closeFolders([]*fileEdit{edit})
			if _, err := folder.Stat(); err == nil {
				t.Error("不再需要還原之後，目錄仍然開啟")
			}
		})
	}
}
