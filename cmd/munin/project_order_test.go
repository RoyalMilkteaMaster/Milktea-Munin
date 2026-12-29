package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// 由命令確認：三個專案的登記不論先後，在每個目錄讀取記憶的結果都相同，而且加上連結的登記不會讓原本被拒絕的讀取變成允許。
// 完整的列舉在 memory 套件的 TestRegistrationsApplyWhateverTheirOrderOrPath，這裡只取其中一部分，並涵蓋 Reviewer 的兩個重現。
func TestRegistrationOrderNeverChangesWhatCanBeRead(t *testing.T) {
	home := filepath.Dir(newMemory(t))
	configPath := filepath.Join(home, ".munin", "config.json")
	base := map[string]json.RawMessage{}
	if err := json.Unmarshal([]byte(readFile(t, configPath)), &base); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(home, "probe"), "")
	_, err := os.Stat(filepath.Join(home, "PROBE"))
	kinds := []string{"實際目錄", "連結:b/sub", "連結:free", "連結鏈:free", "連結:."}
	if err != nil { // 分大小寫的檔案系統
		kinds = append(kinds, "別名:b/Sub")
	}
	ids := map[string]string{"甲": "p-00000000000000a1", "乙": "p-00000000000000b2", "丙": "p-00000000000000c3"}
	orders := [][]string{{"甲", "乙", "丙"}, {"甲", "丙", "乙"}, {"乙", "甲", "丙"}, {"乙", "丙", "甲"}, {"丙", "甲", "乙"}, {"丙", "乙", "甲"}}
	worlds, cells, unordered, wider := 0, 0, 0, 0
	for _, a := range kinds {
		for _, c := range kinds {
			worlds++
			w := filepath.Join(home, fmt.Sprint("w", worlds))
			roots := map[string]string{"乙": filepath.Join(w, "b")}
			for _, dir := range []string{"b/sub", "free/sub"} {
				if err := os.MkdirAll(filepath.Join(w, filepath.FromSlash(dir)), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			for name, kind := range map[string]string{"甲": a, "丙": c} {
				how, target, _ := strings.Cut(kind, ":")
				path := filepath.Join(w, map[string]string{"甲": "a", "丙": "c"}[name])
				var err error
				switch how {
				case "實際目錄":
					err = os.MkdirAll(path, 0o700)
				case "連結":
					err = os.Symlink(filepath.Join(w, filepath.FromSlash(target)), path)
				case "連結鏈":
					if err = os.Symlink(filepath.Join(w, filepath.FromSlash(target)), path+"-hop"); err == nil {
						err = os.Symlink(path+"-hop", path)
					}
				case "別名":
					if path = filepath.Join(w, filepath.FromSlash(target)); !exists(path) {
						err = os.Symlink(filepath.Join(w, filepath.FromSlash(strings.ToLower(target))), path)
					}
				}
				if err != nil {
					t.Skip("無法建立連結：", err)
				}
				roots[name] = path
			}
			entrances := []string{filepath.Join(w, "b"), filepath.Join(w, "b", "sub"), filepath.Join(w, "free"), filepath.Join(w, "free", "sub")}
			reads := func(order []string, limited string) (allowed []bool) {
				config := map[string]json.RawMessage{}
				for key, value := range base {
					config[key] = value
				}
				var locations []map[string]string
				for _, name := range order {
					locations = append(locations, map[string]string{"project": ids[name], "root": roots[name]})
				}
				config["project_locations"] = json.RawMessage(jsonLine(locations))
				config["access_limits"] = json.RawMessage(jsonLine(map[string]string{"project:" + ids[limited]: "isolated"}))
				write(t, configPath, jsonLine(config))
				for _, dir := range entrances {
					t.Chdir(dir)
					var out bytes.Buffer
					allowed = append(allowed, run([]string{"memory-read", "--ai", "none", "--account", "none"}, &out, &out) == exitOK)
				}
				return allowed
			}
			for _, limited := range []string{"甲", "乙", "丙"} {
				name := fmt.Sprintf("甲=%s 丙=%s，%s隔離", a, c, limited)
				full := reads(orders[0], limited)
				cells += len(entrances) * len(orders)
				for _, order := range orders[1:] {
					if got := reads(order, limited); !slices.Equal(got, full) {
						unordered++
						t.Errorf("%s：結果隨登記順序改變，%v 是 %v，%v 是 %v", name, orders[0], full, order, got)
					}
				}
				for removed, kind := range map[string]string{"甲": a, "丙": c} {
					if kind == "實際目錄" {
						continue
					}
					rest := slices.DeleteFunc(slices.Clone(orders[0]), func(name string) bool { return name == removed })
					for i, without := range reads(rest, limited) {
						cells++
						if full[i] && !without {
							wider++
							t.Errorf("%s：%s 加上%s的連結登記後變成可以讀取", name, entrances[i][len(w):], removed)
						}
					}
				}
			}
		}
	}
	t.Chdir(home)
	t.Logf("共 %d 種登記組合、%d 格，%d 組隨登記順序改變，%d 格因連結的登記變寬", worlds, cells, unordered, wider)
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}
