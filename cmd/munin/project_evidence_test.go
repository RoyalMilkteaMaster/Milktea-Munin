package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// evidenceWorld 是連結的登記要指到的一個位置，以及它原本是怎麼被辨識的。
type evidenceWorld struct {
	name   string
	target string   // 連結指到的目錄
	others []string // 甲以外已登記的專案識別，逐一設為受限
}

var grantedLevel = regexp.MustCompile(`目前授權：(\S+)`)

// 連結的登記只能加上限制。目標位置依 Ticket 02 的每一種辨識途徑各建立一個（見各情境的說明），
// 再把甲登記的路徑改成指到它的連結、連結鏈或指到它的子目錄。每一種 × 登記的順序 × 誰受限 × 等級，
// 比較目標與其子目錄的授權等級，以及能否匯入工作目錄在那裡的對話：
// 一、不比甲登記的路徑仍是實際目錄時寬；二、與登記的順序無關。
func TestLinkedRegistrationOnlyAddsToHowAPlaceIsIdentified(t *testing.T) {
	var home, a, forget string // forget 是要從本機登記中拿掉的專案，模擬概覽由其他設備同步而來
	register := func(dir, name string, more ...string) string {
		return idIn(t, munin(t, exitOK, append([]string{"project-update", "--dir", dir, "--name", name}, more...)...))
	}
	plain := func(name string) string { return newProject(t, filepath.Join(home, "work", name), name) }
	copyTo := func(from, to string) string {
		if err := os.CopyFS(to, os.DirFS(from)); err != nil {
			t.Fatal(err)
		}
		return to
	}
	worlds := []func() evidenceWorld{
		func() evidenceWorld { // 本機登記的位置
			b := plain("b")
			return evidenceWorld{"直接登記的目錄", b, []string{register(b, "乙")}}
		},
		func() evidenceWorld { // Git 根提交相同、雙方都沒有遠端：可能是同一專案
			b := newRepo(t, filepath.Join(home, "work", "b"), "乙", "")
			return evidenceWorld{"已登記 Git 專案的複本，沒有遠端", copyTo(b, filepath.Join(home, "copy")), []string{register(b, "乙")}}
		},
		func() evidenceWorld { // 根提交相同而原位置已不存在：同一專案
			b := newRepo(t, filepath.Join(home, "work", "b"), "乙", "")
			id := register(b, "乙")
			if err := os.Rename(b, filepath.Join(home, "moved")); err != nil {
				t.Fatal(err)
			}
			return evidenceWorld{"搬移後的 Git 專案，沒有遠端", filepath.Join(home, "moved"), []string{id}}
		},
		func() evidenceWorld { // 遠端相同：同一專案
			b := newRepo(t, filepath.Join(home, "work", "b"), "乙", "https://example.invalid/b.git")
			return evidenceWorld{"已登記 Git 專案的複本，遠端相同", copyTo(b, filepath.Join(home, "copy")), []string{register(b, "乙")}}
		},
		func() evidenceWorld { // 遠端不同、根提交相同：只有部分相符
			b := newRepo(t, filepath.Join(home, "work", "b"), "乙", "https://example.invalid/b.git")
			id := register(b, "乙")
			fork := copyTo(b, filepath.Join(home, "fork"))
			gitIn(t, fork, "remote", "set-url", "origin", "https://example.invalid/fork.git")
			return evidenceWorld{"Git 紀錄只有部分相符的複本", fork, []string{id}}
		},
		func() evidenceWorld { // 各工作樹共用的 Git 目錄
			b := newRepo(t, filepath.Join(home, "work", "b"), "乙", "")
			id := register(b, "乙")
			gitIn(t, b, "worktree", "add", "-q", "-b", "side", filepath.Join(home, "tree"))
			return evidenceWorld{"Git 工作樹", filepath.Join(home, "tree"), []string{id}}
		},
		func() evidenceWorld { // 專案目錄內獨立的儲存庫是另一個專案
			b := plain("b")
			id := register(b, "乙")
			return evidenceWorld{"專案目錄內獨立的 Git 儲存庫", newRepo(t, filepath.Join(b, "inner"), "內", ""), []string{id}}
		},
		func() evidenceWorld {
			id := register(plain("b"), "乙")
			return evidenceWorld{"未登記的 Git 儲存庫", newRepo(t, filepath.Join(home, "repo"), "無關", ""), []string{id}}
		},
		func() evidenceWorld {
			id := register(plain("b"), "乙")
			return evidenceWorld{"未登記的一般目錄", newProject(t, filepath.Join(home, "free"), "無關"), []string{id}}
		},
		func() evidenceWorld { // 名稱相同而沒有可比對的 Git 紀錄
			id := register(newProject(t, filepath.Join(home, "one", "w"), "乙"), "w")
			return evidenceWorld{"名稱相同的一個候選", newProject(t, filepath.Join(home, "place", "w"), "無關"), []string{id}}
		},
		func() evidenceWorld {
			b := register(newProject(t, filepath.Join(home, "one", "w"), "乙"), "w")
			c := register(newProject(t, filepath.Join(home, "two", "w"), "丙"), "w", "--new")
			return evidenceWorld{"歸屬不明，兩個同名的候選", newProject(t, filepath.Join(home, "place", "w"), "無關"), []string{b, c}}
		},
		func() evidenceWorld { // 沒有 Git 紀錄，而且這台電腦找不到它的位置
			b := plain("b")
			id := register(b, "乙")
			if err := os.Rename(b, filepath.Join(home, "renamed")); err != nil {
				t.Fatal(err)
			}
			return evidenceWorld{"搬移並改名的一般專案", filepath.Join(home, "renamed"), []string{id}}
		},
		func() evidenceWorld { // 登記的位置還在，但 Git 紀錄已經不同
			b := newRepo(t, filepath.Join(home, "work", "b"), "乙", "https://example.invalid/b.git")
			id := register(b, "乙")
			if err := os.Rename(b, filepath.Join(home, "old-b")); err != nil {
				t.Fatal(err)
			}
			return evidenceWorld{"登記的位置換成另一個 Git 儲存庫", newRepo(t, b, "別的", "https://example.invalid/other.git"), []string{id}}
		},
		func() evidenceWorld { // 概覽由其他設備同步而來，這台電腦沒有登記它的位置
			b := newRepo(t, filepath.Join(home, "work", "b"), "乙", "")
			id := register(b, "乙")
			target := copyTo(b, filepath.Join(home, "copy"))
			if err := os.RemoveAll(b); err != nil {
				t.Fatal(err)
			}
			forget = id
			return evidenceWorld{"其他設備登記的 Git 專案的複本", target, []string{id}}
		},
		func() evidenceWorld { // 概覽在 PEM 起始標記之後，看不到它屬於誰
			id := register(plain("b"), "乙")
			overview := filepath.Join(home, "agents-memory", "project-overviews", id+".md")
			write(t, overview, pemBegin+" PRIVATE KEY-----\n"+readFile(t, overview))
			return evidenceWorld{"概覽在 PEM 起始標記之後", newProject(t, filepath.Join(home, "free"), "無關"), []string{id}}
		},
		func() evidenceWorld { // 讀不出來的概覽可能屬於任何專案
			id := register(plain("b"), "乙")
			write(t, filepath.Join(home, "agents-memory", "project-overviews", "壞.md"), "## 壞掉的概覽\n<!-- munin {\"id\": -->\n內容\n")
			return evidenceWorld{"概覽的註解損壞", newProject(t, filepath.Join(home, "free"), "無關"), []string{id}}
		},
	}
	levels := map[string]int{"isolated": 0, "read-only": 1, "read-write": 2}
	total, cells, wider, unordered := 0, 0, 0, 0
	for _, build := range worlds {
		home, forget = filepath.Dir(newMemory(t)), ""
		t.Chdir(home)
		a = plain("a")
		idA := register(a, "甲")
		w := build()
		total++
		inside := filepath.Join(w.target, "sub")
		if err := os.MkdirAll(inside, 0o700); err != nil {
			t.Fatal(err)
		}
		chats := filepath.Join(home, "chats")
		topics := map[string]string{w.target: "根目錄的合成主題", inside: "子目錄的合成主題"}
		n := 0
		for dir, topic := range topics {
			n++
			claudeChat(t, chats, n, dir, said{"user", "2026-02-02", topic})
		}
		allow(t, "claude-sessions", chats)
		prefer(t, "history_import=full")
		if err := os.Rename(a, filepath.Join(home, "former-a")); err != nil {
			t.Fatal(err)
		}
		configPath := filepath.Join(home, ".munin", "config.json")
		base := map[string]json.RawMessage{}
		if err := json.Unmarshal([]byte(readFile(t, configPath)), &base); err != nil {
			t.Fatal(err)
		}
		var locations []map[string]string
		json.Unmarshal(base["project_locations"], &locations)
		locations = slices.DeleteFunc(locations, func(l map[string]string) bool { return l["project"] == forget })
		measure := func(order []map[string]string, limited, level string, imports bool) (got []int) {
			config := map[string]json.RawMessage{}
			for key, value := range base {
				config[key] = value
			}
			config["project_locations"] = json.RawMessage(jsonLine(order))
			config["access_limits"] = json.RawMessage(jsonLine(map[string]string{"project:" + limited: level}))
			write(t, configPath, jsonLine(config))
			for _, dir := range []string{w.target, inside} {
				t.Chdir(dir)
				var out bytes.Buffer
				run([]string{"memory-access", "--ai", "none", "--account", "none", "--project", "none"}, &out, &out) // 未登記的目錄須明確宣告，已登記與歸屬不明的不採用宣告
				m := grantedLevel.FindStringSubmatch(out.String())
				if m == nil {
					t.Fatalf("%s：沒有授權等級：\n%s", w.name, out.String())
				}
				got = append(got, levels[m[1]])
			}
			t.Chdir(home)
			if imports {
				var out bytes.Buffer
				run([]string{"memory-import", "--ai", "none", "--account", "none", "--project", "none"}, &out, &out)
				for _, dir := range []string{w.target, inside} {
					got = append(got, map[bool]int{true: 1}[strings.Contains(out.String(), topics[dir])])
				}
			}
			return got
		}
		orders := [][]map[string]string{locations, slices.Clone(locations)}
		slices.Reverse(orders[1])
		if len(locations) > 2 {
			orders = append(orders, append(slices.Clone(locations[1:]), locations[0]))
		}
		// 基準是「甲登記的路徑仍是一個實際的目錄」。拿掉那筆登記不是基準：那會讓甲成為遺失的專案，到處都是可能的候選。
		if err := os.Mkdir(a, 0o700); err != nil {
			t.Fatal(err)
		}
		baseline := map[string][]int{}
		for _, limited := range append([]string{idA}, w.others...) {
			for _, level := range []string{"isolated", "read-only"} {
				baseline[limited+level] = measure(locations, limited, level, level == "isolated")
			}
		}
		for form, link := range map[string]func() error{
			"連到根目錄": func() error { return os.Symlink(w.target, a) },
			"連到子目錄": func() error { return os.Symlink(inside, a) },
			"連結鏈": func() error {
				if err := os.Symlink(w.target, a+"-hop"); err != nil {
					return err
				}
				return os.Symlink(a+"-hop", a)
			},
		} {
			os.Remove(a)
			os.Remove(a + "-hop")
			if err := link(); err != nil {
				t.Skip("無法建立連結：", err)
			}
			for _, limited := range append([]string{idA}, w.others...) {
				for _, level := range []string{"isolated", "read-only"} {
					imports := level == "isolated"
					name := fmt.Sprintf("%s，%s，%s %s", w.name, form, map[bool]string{true: "甲", false: "原有的專案"}[limited == idA], level)
					plainResult := baseline[limited+level]
					var first []int
					for i, order := range orders {
						got := measure(order, limited, level, imports)
						cells += len(got)
						for k := range got {
							if got[k] > plainResult[k] {
								wider++
								t.Errorf("%s：第 %d 項比甲的路徑仍是實際目錄時寬（%v → %v）", name, k, plainResult, got)
							}
						}
						if i == 0 {
							first = got
						} else if !slices.Equal(first, got) {
							unordered++
							t.Errorf("%s：結果隨登記順序改變（%v、%v）", name, first, got)
						}
					}
				}
			}
		}
	}
	t.Logf("共 %d 種辨識途徑、%d 格，%d 格因連結的登記變寬，%d 組隨登記順序改變", total, cells, wider, unordered)
}
