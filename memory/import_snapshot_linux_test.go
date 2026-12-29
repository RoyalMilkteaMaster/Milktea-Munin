package memory

import (
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// 一次匯入只開啟一次本機設定，之後辨識來源的專案都沿用它。結果恰好相同時，只有開啟的次數能分辨有沒有重新讀取。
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

// 設定的內容在兩次讀取之間改變時，授權、來源與專案都只取自第一份。第一次讀到甲，之後都讀到乙。
// 設定不讀取具名管道（見 readRegular），因此由 readConfigFile 模擬，不能把設定換成管道。
func TestImportNeverMixesConfigs(t *testing.T) {
	c := newCommitCase(t)
	r, dir := c.request(), filepath.Join(filepath.Dir(c.runtimeRoot), "place")
	c.must(os.MkdirAll(dir, 0o700))
	r.Context.Project, r.Context.Dir = "", dir
	path := filepath.Join(c.runtimeRoot, configFile)
	const projectA, projectB = "p-00000000000000aa", "p-00000000000000bb"
	version := func(library, project, target string) string {
		config := map[string]json.RawMessage{}
		c.must(json.Unmarshal([]byte(c.read(path)), &config))
		set := func(key string, value any) {
			data, err := json.Marshal(value)
			c.must(err)
			config[key] = data
		}
		set(keyDataRoot, library)
		set(keyProjectLocations, []location{{Project: project, Root: dir}})
		set(keyAccessLimits, map[string]string{target: "isolated"})
		data, err := json.Marshal(config)
		c.must(err)
		return string(data)
	}
	first := version(c.library, projectA, scopeProject+projectB)
	later := version(filepath.Join(filepath.Dir(c.library), "乙"), projectB, scopeProject+projectA)
	reads, old := 0, readConfigFile
	defer func() { readConfigFile = old }()
	readConfigFile = func(string) ([]byte, error) {
		if reads++; reads == 1 {
			return []byte(first), nil
		}
		return []byte(later), nil
	}

	s, err := newImportScan(r)
	if err != nil {
		t.Fatalf("混用了乙的授權：%v", err)
	}
	if s.dataRoot != c.library || s.access.dataRoot != c.library || s.access.context.Project != projectA {
		t.Errorf("記憶庫 %q，授權的記憶庫 %q，對話的專案 %q", s.dataRoot, s.access.dataRoot, s.access.context.Project)
	}
	if id := s.projectAt(dir); id != projectA {
		t.Errorf("來源的專案為 %q，應為 %q", id, projectA)
	}
	if s.access.Check(Read, Resource{Scope: []string{scopeProject + projectB}}) == nil {
		t.Error("沒有採用甲的限制")
	}
}
