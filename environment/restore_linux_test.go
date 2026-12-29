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
	"time"

	"milktea-munin/memory"
)

const (
	mineText  = "這次寫入"
	otherText = "使用者剛保存"
)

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

// 移開檔案以後、放回以前的其他變動。清單是具名管道，讀取移開的那一份時會停住，時機因此固定。
func TestRestoreAfterMovingAside(t *testing.T) {
	const old = "原本"
	kept := map[string]string{"管道": "移開的檔案在 ", old: "這次寫入以前的內容在 "}
	for name, test := range map[string]struct {
		aside string            // 移開的那一份內容
		save  bool              // 其他程式這時又保存了一份
		close bool              // 這時目錄變成不能寫入
		want  string            // 之後的清單
		kept  map[string]string // 留下的副本：內容與回報中的說明，管道的內容讀過就沒有，以「管道」表示
	}{
		"沒有其他變動":      {aside: mineText, want: old},
		"又保存了一份":      {aside: mineText, save: true, want: otherText},
		"移開的也是其他內容":   {aside: "較早的保存", save: true, want: otherText, kept: kept},
		"不能放回":        {aside: mineText, close: true, kept: kept},
		"不能放回其他程式的檔案": {aside: "較早的保存", close: true, kept: kept},
		"原樣放回":        {aside: "較早的保存", want: "管道"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "requirements.yaml")
			if err := syscall.Mkfifo(path, 0o600); err != nil {
				t.Fatal(err)
			}
			defer os.Chmod(dir, 0o700)
			moved := make(chan struct{})
			go func() {
				defer close(moved)
				feed(t, path, mineText) // 第一次核對
				for {                   // 移開後才有不是暫存檔的管道
					for _, name := range listNames(t, dir) {
						at := filepath.Join(dir, name)
						if info, err := os.Lstat(at); err != nil || at == path || info.Mode()&fs.ModeNamedPipe == 0 {
							continue
						}
						if test.save {
							replace(t, path, otherText)
						}
						if test.close {
							os.Chmod(dir, 0o500)
						}
						feed(t, at, test.aside)
						return
					}
					time.Sleep(100 * time.Microsecond)
				}
			}()
			err := (&document{path: path, raw: []byte(old), written: []byte(mineText)}).restore()
			<-moved
			os.Chmod(dir, 0o700)
			if os.Getuid() == 0 && test.close {
				t.Skip("root 不受目錄權限限制")
			}
			if (err == nil) != (name == "沒有其他變動") {
				t.Errorf("回報 %v", err)
			}
			got, left := "", map[string]string{}
			for _, name := range listNames(t, dir) {
				at := filepath.Join(dir, name)
				text := "管道"
				if info, err := os.Lstat(at); err != nil {
					t.Fatal(err)
				} else if info.Mode().IsRegular() {
					data, _ := os.ReadFile(at)
					text = string(data)
				}
				if at == path {
					got = text
				} else if left[text] = at; err == nil || !strings.Contains(err.Error(), test.kept[text]+at) || test.kept[text] == "" {
					t.Errorf("留下 %s（%s），回報為 %v", name, text, err)
				}
			}
			if got != test.want || len(left) != len(test.kept) {
				t.Errorf("清單為 %q，預期 %q。留下 %q", got, test.want, left)
			}
		})
	}
}

// 寫入期間其他程式在 profiles 的位置保存了一般檔案。寫入共用清單時停在讀取管道，時機因此固定。
func TestRestoreKeepsFileInPlaceOfDirectory(t *testing.T) {
	const old = "version: 1\nitems: []\n"
	home := t.TempDir()
	runtimeRoot, dataRoot := filepath.Join(home, ".munin"), filepath.Join(home, "記憶庫")
	common, profiles := filepath.Join(dataRoot, "environment", "common", "requirements.yaml"), filepath.Join(dataRoot, "environment", "profiles")
	replace(t, common, old)
	if err := os.MkdirAll(runtimeRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	l, err := loadLists(dataRoot, "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []*document{l.common, l.profile} {
		if err := d.set(Requirement{ID: "npm:synthetic", Category: Required}); err != nil {
			t.Fatal(err)
		}
	}
	os.Remove(common)
	if err := syscall.Mkfifo(common, 0o600); err != nil {
		t.Fatal(err)
	}
	go func() {
		pipe, err := os.OpenFile(common, os.O_WRONLY, 0)
		if err != nil {
			t.Error(err)
			return
		}
		defer pipe.Close()
		replace(t, profiles, otherText)
		pipe.WriteString(old)
	}()
	err = memory.HoldConfig(runtimeRoot, func() error {
		_, err := saveLists(runtimeRoot, dataRoot, Settings{}, Settings{Mode: Layered, Profile: "synthetic"}, l)
		return err
	})
	if !errors.Is(err, syscall.ENOTDIR) || strings.Contains(err.Error(), "未能還原") {
		t.Errorf("應只回報個別清單不能寫入：%v", err)
	}
	if data, err := os.ReadFile(profiles); string(data) != otherText {
		t.Errorf("其他程式保存的檔案為 %q：%v", data, err)
	}
	if data, err := os.ReadFile(common); string(data) != old {
		t.Errorf("共用清單為 %q：%v", data, err)
	}
}

func feed(t *testing.T, path, text string) {
	pipe, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Error(err)
		return
	}
	defer pipe.Close()
	pipe.WriteString(text)
}

func listNames(t *testing.T, dir string) (names []string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Error(err)
	}
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}
