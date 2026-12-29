package memory

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// 適用的專案與登記的先後、登記路徑的寫法無關，而且加上任何一個連結的登記都不會讓限制變寬。
// 乙是實際的目錄。甲與丙各自是實際的目錄、連結、連結鏈，或名稱只差大小寫的連結，指向乙的各層、乙的上層或未登記的目錄。
// 每一種組合 × 三個登記的全部排列 × 誰受限 × 入口，比較對話的等級與匯入其中對話的結果。
func TestRegistrationsApplyWhateverTheirOrderOrPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	runtimeRoot := filepath.Join(home, ".munin")
	if _, err := Init(InitOptions{Home: home, RuntimeRoot: runtimeRoot}); err != nil {
		t.Fatal(err)
	}
	base, _, err := loadConfig(runtimeRoot)
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	// 名稱只差大小寫的連結只在分大小寫的檔案系統才是另一個名稱。
	must(os.WriteFile(filepath.Join(home, "probe"), nil, 0o600))
	_, err = os.Stat(filepath.Join(home, "PROBE"))
	sensitive := err != nil
	kinds := []string{"實際目錄"}
	for _, target := range []string{"b", "b/sub", "b/sub/x", ".", "free", "free/sub"} {
		kinds = append(kinds, "連結:"+target, "連結鏈:"+target)
	}
	if sensitive {
		kinds = append(kinds, "別名:b/Sub", "別名:Free")
	}
	ids := map[string]string{"甲": "p-00000000000000a1", "乙": "p-00000000000000b2", "丙": "p-00000000000000c3"}
	type result struct {
		level  Level
		origin bool // 可以匯入工作目錄在這裡的對話
	}
	worlds, cells, unordered, wider := 0, 0, 0, 0
	build := func(a, b, c string) (roots map[string]string, entrances []string) {
		worlds++
		w := filepath.Join(home, fmt.Sprint("w", worlds))
		for _, dir := range []string{"b/sub/x", "free/sub", "outside"} {
			must(os.MkdirAll(filepath.Join(w, filepath.FromSlash(dir)), 0o700))
		}
		roots = map[string]string{}
		for name, kind := range map[string]string{"甲": a, "乙": b, "丙": c} {
			how, target, _ := strings.Cut(kind, ":")
			path := filepath.Join(w, map[string]string{"甲": "a", "乙": "b", "丙": "c"}[name])
			switch how {
			case "實際目錄":
				must(os.MkdirAll(path, 0o700))
			case "連結":
				if name == "乙" {
					path = filepath.Join(w, "b-link")
				}
				must(os.Symlink(filepath.Join(w, filepath.FromSlash(target)), path))
			case "連結鏈":
				must(os.Symlink(filepath.Join(w, filepath.FromSlash(target)), path+"-hop"))
				must(os.Symlink(path+"-hop", path))
			case "別名": // 登記的路徑與實際的目錄只差大小寫
				path = filepath.Join(w, filepath.FromSlash(target))
				if _, err := os.Lstat(path); err != nil {
					must(os.Symlink(filepath.Join(w, filepath.FromSlash(strings.ToLower(target))), path))
				}
			}
			roots[name] = path
		}
		for _, dir := range []string{".", "a", "c", "b", "b/sub", "b/sub/x", "free", "free/sub"} {
			if info, err := os.Stat(filepath.Join(w, filepath.FromSlash(dir))); err == nil && info.IsDir() {
				entrances = append(entrances, realPath(filepath.Join(w, filepath.FromSlash(dir))))
			}
		}
		slices.Sort(entrances)
		return roots, slices.Compact(entrances)
	}
	measure := func(roots map[string]string, order []string, limited string, level Level, entrances []string) []result {
		config := map[string]json.RawMessage{}
		for key, value := range base {
			config[key] = value
		}
		var locations []location
		for _, name := range order {
			locations = append(locations, location{Project: ids[name], Root: roots[name]})
		}
		config[keyProjectLocations], _ = json.Marshal(locations)
		config[keyAccessLimits], _ = json.Marshal(map[string]string{"project:" + ids[limited]: level.String()})
		var results []result
		for _, dir := range entrances {
			here, err := openAccess(runtimeRoot, config, Context{AI: None, Account: None, Environment: None, Project: None, Dir: dir, Ephemeral: "0"})
			must(err)
			outside, err := openAccess(runtimeRoot, config, Context{AI: None, Account: None, Environment: None, Project: None, Ephemeral: "0"})
			must(err)
			origin := outside.placeOf(dir).in(Context{AI: None, Account: None, Environment: None, Dir: dir, Ephemeral: "0"})
			results = append(results, result{here.Level, outside.Check(Write, Resource{Path: LocalState, Origins: []Context{origin}}) == nil})
		}
		return results
	}
	orders := [][]string{{"甲", "乙", "丙"}, {"甲", "丙", "乙"}, {"乙", "甲", "丙"}, {"乙", "丙", "甲"}, {"丙", "甲", "乙"}, {"丙", "乙", "甲"}}
	for _, a := range kinds {
		for _, c := range kinds {
			for _, b := range []string{"實際目錄", "連結:free"} {
				if b != "實際目錄" && !strings.HasSuffix(a, "free") && a != "實際目錄" {
					continue // 乙也是連結的情況只列舉一部分
				}
				roots, entrances := build(a, b, c)
				for _, limited := range []string{"甲", "乙", "丙"} {
					for _, level := range []Level{Isolated, ReadOnly} {
						name := fmt.Sprintf("甲=%s 乙=%s 丙=%s，%s %s", a, b, c, limited, level)
						full := measure(roots, orders[0], limited, level, entrances)
						cells += len(entrances) * len(orders)
						for _, order := range orders[1:] {
							for i, got := range measure(roots, order, limited, level, entrances) {
								if got != full[i] {
									if unordered++; unordered <= 5 {
										t.Errorf("%s：%s 的結果隨登記順序改變，%v 是 %+v，%v 是 %+v", name, entrances[i][len(home):], orders[0], full[i], order, got)
									}
								}
							}
						}
						for removed, kind := range map[string]string{"甲": a, "乙": b, "丙": c} {
							if kind == "實際目錄" {
								continue
							}
							rest := slices.DeleteFunc(slices.Clone(orders[0]), func(name string) bool { return name == removed })
							for i, without := range measure(roots, rest, limited, level, entrances) {
								cells++
								if full[i].level > without.level || full[i].origin && !without.origin {
									if wider++; wider <= 5 {
										t.Errorf("%s：%s 加上%s的連結登記後變寬，%+v → %+v", name, entrances[i][len(home):], removed, without, full[i])
									}
								}
							}
						}
					}
				}
			}
		}
	}
	t.Logf("共 %d 種登記組合、%d 格，%d 格隨登記順序改變，%d 格因連結的登記變寬（分大小寫的檔案系統：%v）", worlds, cells, unordered, wider, sensitive)
}
