package environment

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// 這個檔案的測試以 inotify 在檔案一出現時介入。macOS 的 kqueue 只通知目錄改變、不提供名稱，趕不上這兩個時點。

// 放回原本的內容時寫入失敗，同時其他程式保存了新的清單。目的地一出現檔案，另一端就立即替換。
func TestRestoreWriteFailureKeepsOtherSave(t *testing.T) {
	path := filepath.Join(t.TempDir(), "requirements.yaml")
	replace(t, path, mineText)
	next := filepath.Join(t.TempDir(), "next")
	if err := os.WriteFile(next, []byte(otherText), 0o600); err != nil {
		t.Fatal(err)
	}
	watch, err := syscall.InotifyInit1(syscall.IN_CLOEXEC | syscall.IN_NONBLOCK)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(watch)
	if _, err := syscall.InotifyAddWatch(watch, filepath.Dir(path), syscall.IN_CREATE); err != nil {
		t.Fatal(err)
	}
	var limit syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &limit); err != nil {
		t.Fatal(err)
	}
	signal.Ignore(syscall.SIGXFSZ)
	defer signal.Reset(syscall.SIGXFSZ)
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: 4 << 20, Max: limit.Max}); err != nil {
		t.Fatal(err)
	}
	defer syscall.Setrlimit(syscall.RLIMIT_FSIZE, &limit)

	done, saved := make(chan struct{}), make(chan bool)
	go func() {
		buffer := make([]byte, 4096)
		for {
			n, _ := syscall.Read(watch, buffer)
			if n > 0 && bytes.Contains(buffer[:n], []byte("requirements.yaml\x00")) {
				saved <- os.Rename(next, path) == nil
				return
			}
			select {
			case <-done:
				saved <- false
				return
			default:
			}
		}
	}()
	err = (&document{path: path, written: []byte(mineText), raw: bytes.Repeat([]byte("x"), 6<<20)}).restore()
	close(done)
	want := mineText // 目的地沒有出現過寫到一半的檔案
	if <-saved {
		want = otherText
	}
	if !errors.Is(err, syscall.EFBIG) {
		t.Errorf("應回報寫入失敗：%v", err)
	}
	if data, _ := os.ReadFile(path); string(data) != want {
		t.Errorf("清單為 %.40q，預期 %q", data, want)
	}
	if names := listNames(t, filepath.Dir(path)); len(names) != 1 {
		t.Errorf("留下暫存檔：%q", names)
	}
}

// 準備原本的內容時，其他程式已在試連結的名稱保存了檔案。結束時只移除這次確實建立的暫存檔。
func TestRestoreKeepsFileAtLinkName(t *testing.T) {
	path := filepath.Join(t.TempDir(), "requirements.yaml")
	replace(t, path, mineText)
	watch, err := syscall.InotifyInit1(syscall.IN_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(watch)
	if _, err := syscall.InotifyAddWatch(watch, filepath.Dir(path), syscall.IN_CREATE); err != nil {
		t.Fatal(err)
	}
	other := make(chan string)
	go func() { // 暫存檔一出現就保存同名的檔案。原本的內容有 64 MiB，這時還沒有寫完
		buffer := make([]byte, 4096)
		n, _ := syscall.Read(watch, buffer)
		if n < syscall.SizeofInotifyEvent {
			other <- ""
			return
		}
		name, _, _ := strings.Cut(string(buffer[syscall.SizeofInotifyEvent:n]), "\x00")
		aside := filepath.Join(filepath.Dir(path), name+".aside")
		if err := os.WriteFile(aside, []byte(otherText), 0o600); err != nil {
			t.Error(err)
		}
		other <- aside
	}()
	err = (&document{path: path, written: []byte(mineText), raw: bytes.Repeat([]byte("x"), 64<<20)}).restore()
	aside := <-other
	if !errors.Is(err, fs.ErrExist) {
		t.Errorf("應回報不能建立連結：%v", err)
	}
	if data, err := os.ReadFile(aside); string(data) != otherText {
		t.Errorf("其他程式保存的檔案為 %.40q：%v", data, err)
	}
	if data, err := os.ReadFile(path); string(data) != mineText {
		t.Errorf("清單為 %.40q：%v", data, err)
	}
	if names := listNames(t, filepath.Dir(path)); len(names) != 2 {
		t.Errorf("應只剩清單與其他程式的檔案：%q", names)
	}
	// 放回時目的地已有檔案，兩份都留在原處。
	from := filepath.Join(filepath.Dir(path), "from")
	replace(t, from, "放回的內容")
	if err := placeNew(from, aside); !errors.Is(err, fs.ErrExist) {
		t.Errorf("目的地已有檔案時不能取代：%v", err)
	}
	for file, want := range map[string]string{from: "放回的內容", aside: otherText} {
		if data, err := os.ReadFile(file); string(data) != want {
			t.Errorf("%s 為 %.40q：%v", file, data, err)
		}
	}
}
