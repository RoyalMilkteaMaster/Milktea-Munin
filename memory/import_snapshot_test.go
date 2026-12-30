package memory

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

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
