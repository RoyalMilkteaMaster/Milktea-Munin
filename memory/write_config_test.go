package memory

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// 寫入途中改接另一個記憶庫時，範圍裡的專案仍以取得授權時的設定核對，不會拿新記憶庫的專案來判斷。
func TestRememberChecksProjectsInTheSameLibrary(t *testing.T) {
	root, runtimeRoot := t.TempDir(), t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const projectA, projectB = "p-00000000000000aa", "p-00000000000000bb"
	config := map[string]string{}
	for name, project := range map[string]string{"甲": projectA, "乙": projectB} {
		library := filepath.Join(root, name)
		must(os.MkdirAll(filepath.Join(library, "project-overviews"), 0o700))
		must(os.WriteFile(filepath.Join(library, "project-overviews", project+".md"), []byte(`## 專案
<!-- munin {"id":"m-`+project[2:]+`","kind":"overview","scope":["project:`+project+`"],"sources":["user:2026-01-05"],"status":"active"} -->
簡介
`), 0o600))
		data, err := json.Marshal(map[string]any{keyDataRoot: library, keyMemoryEnabled: true})
		must(err)
		config[name] = string(data)
	}
	path := filepath.Join(runtimeRoot, configFile)
	old := readConfigFile
	defer func() { readConfigFile = old }()
	for _, c := range []struct {
		project string
		saved   bool
	}{{projectA, true}, {projectB, false}} {
		for at := 1; ; at++ { // 逐一在第 at 次讀取設定以前改接
			must(os.WriteFile(path, []byte(config["甲"]), 0o600))
			before := libraryText(t, root)
			reads := 0
			readConfigFile = func(name string) ([]byte, error) {
				if reads++; reads == at {
					must(os.WriteFile(path, []byte(config["乙"]), 0o600))
				}
				return old(name)
			}
			_, err := Remember(WriteRequest{RuntimeRoot: runtimeRoot, Context: Context{AI: "codex", Project: None}, Basis: Requested, Now: time.Now(),
				Entry: Entry{Kind: "decision", Title: time.Now().String(), Body: "正文", Scope: []string{scopeProject + c.project}, Sources: []string{"wiki:x"}}})
			after := libraryText(t, root)
			switch {
			case at == 1: // 一開始就接入乙，結果相反
				if (err == nil) == c.saved {
					t.Errorf("%s：全程使用乙的結果為 %v", c.project, err)
				}
			case reads < at:
				if (err == nil) != c.saved {
					t.Errorf("%s：全程使用甲的結果為 %v", c.project, err)
				}
			case err == nil && !c.saved, err == nil && before["乙"] != after["乙"], err != nil && before != nil && (before["甲"] != after["甲"] || before["乙"] != after["乙"]):
				t.Errorf("%s：第 %d 次讀取時改接，結果為 %v，甲改變 %v，乙改變 %v", c.project, at, err, before["甲"] != after["甲"], before["乙"] != after["乙"])
			}
			if reads < at {
				break
			}
		}
	}
}

// libraryText 是每個記憶庫全部檔案的內容。
func libraryText(t *testing.T, root string) map[string]string {
	t.Helper()
	text := map[string]string{}
	for _, name := range []string{"甲", "乙"} {
		files, _, _ := markdownFiles(filepath.Join(root, name))
		for _, f := range files {
			data, err := os.ReadFile(filepath.Join(root, name, filepath.FromSlash(f.name)))
			if err != nil {
				t.Fatal(err)
			}
			text[name] += f.name + "\n" + string(data)
		}
	}
	return text
}
