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

// 沒有實際登記的位置，限制是每一個可能的專案中最嚴的一項；決定「這是哪個專案」不會讓其他可能的專案的限制消失。
// 交叉列舉：候選（乙、丙與這個位置的關係）× 連結的登記（甲、丁）× 乙登記路徑的狀態 × 誰受限（或沒有任何限制）× 等級。
// 每一格量測：授權等級與專案記憶（位置與子目錄）、匯入是否顯示原文、全域索引的數量、其他專案能否搜到各個對話、
// 能否移除既有的專案限制，另外記下 project-show 的結果。數值越大越寬。判準：
// 一、不比「甲、丁登記的路徑仍是實際目錄」時寬；二、乙的登記遺失後，等級與專案記憶不比遺失前寬，恢復後與遺失前相同；
// 三、以 Git 的證據相連的專案有兩個以上時，對話暫不匯入：其他專案搜不到，既有的限制不能移除；
// 四、其餘（名稱、位置遺失等較弱的證據）以主線 fbe80ee 的實際結果為基準（testdata/possible_main.txt）：索引、搜尋與
// 移除限制不比主線寬；沒有連結的登記也沒有設任何限制時，匯入的結果與主線完全相同。
func TestPossibleProjectsKeepTheirLimits(t *testing.T) {
	var home string
	reg := func(dir, name string) string {
		t.Helper()
		var out bytes.Buffer
		args := []string{"project-update", "--dir", dir, "--name", name}
		if run(args, &out, &out) != exitOK {
			out.Reset()
			if run(append(args, "--new"), &out, &out) != exitOK {
				t.Fatal(out.String())
			}
		}
		return idIn(t, out.String())
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	copyTo := func(from, to string) string {
		must(os.CopyFS(to, os.DirFS(from)))
		return to
	}
	at := func(parts ...string) string { return filepath.Join(append([]string{home}, parts...)...) }
	type world struct{ x, b, idB, idC, a string } // a 不是空字串時，甲由這個情境建立
	kins := map[string]func() world{
		"沒有候選": func() world {
			b := newProject(t, at("bp", "b"), "乙")
			return world{newProject(t, at("place", "x"), "某處"), b, reg(b, "乙"), "", ""}
		},
		"名稱相符的一個候選": func() world {
			b := newProject(t, at("bp", "w"), "乙")
			return world{newProject(t, at("place", "w"), "某處"), b, reg(b, "w"), "", ""}
		},
		"名稱相符的兩個候選": func() world {
			b := newProject(t, at("bp", "w"), "乙")
			idB := reg(b, "w")
			return world{newProject(t, at("place", "w"), "某處"), b, idB, reg(newProject(t, at("cp", "w"), "丙"), "w"), ""}
		},
		"根提交相同的一個候選": func() world {
			b := newRepo(t, at("bp", "b"), "乙", "")
			return world{copyTo(b, at("place", "x")), b, reg(b, "乙"), "", ""}
		},
		"根提交相同的兩個候選": func() world { // 乙、丙來自同一個範本
			template := newRepo(t, at("template"), "範本", "")
			b, c := copyTo(template, at("bp", "b")), copyTo(template, at("cp", "c"))
			for _, dir := range []string{b, c} {
				gitIn(t, dir, "commit", "-q", "--allow-empty", "-m", filepath.Base(dir))
			}
			idB := reg(b, "乙")
			return world{copyTo(b, at("place", "x")), b, idB, reg(c, "丙"), ""}
		},
		"甲、乙來自同一個範本": func() world { // 這個位置是甲的複本，連結的登記指到它時就是甲搬到這裡
			template := newRepo(t, at("template"), "範本", "")
			a, b := copyTo(template, at("work", "a")), copyTo(template, at("bp", "b"))
			for _, dir := range []string{a, b} {
				gitIn(t, dir, "commit", "-q", "--allow-empty", "-m", filepath.Base(dir))
			}
			return world{copyTo(a, at("place", "x")), b, reg(b, "乙"), "", a}
		},
		"遠端相符的一個候選": func() world {
			b := newRepo(t, at("bp", "b"), "乙", "https://example.invalid/b.git")
			return world{copyTo(b, at("place", "x")), b, reg(b, "乙"), "", ""}
		},
	}
	links := []string{"沒有連結的登記", "甲連到這裡", "甲、丁都連到這裡", "甲連到子目錄、丁連到上層"}
	states := []string{"實際的目錄", "指到這裡的連結", "一般檔案", "指到一般檔案的連結", "失效的連結", "路徑不存在", "上層換成連結"}
	levels := map[string]int{"isolated": 0, "read-only": 1, "read-write": 2}
	counts := map[string]int{}
	results := map[string][]int{}
	mainline := map[string][]int{} // 主線 fbe80ee 每一格的實際結果，以 MUNIN_POSSIBLE_RECORD 在主線執行產生
	if text, err := os.ReadFile(filepath.Join(sourceDir(t), "testdata", "possible_main.txt")); err == nil {
		for _, line := range strings.Split(strings.TrimSpace(string(text)), "\n") {
			cell, digits, _ := strings.Cut(line, "\t")
			for _, digit := range digits {
				mainline[cell] = append(mainline[cell], int(digit-'0'))
			}
		}
	} else if os.Getenv("MUNIN_POSSIBLE_RECORD") == "" {
		t.Fatal(err)
	}
	for _, kin := range slices.Sorted(func(yield func(string) bool) {
		for name := range kins {
			if !yield(name) {
				return
			}
		}
	}) {
		for _, link := range links {
			home = filepath.Dir(newMemory(t))
			t.Chdir(home)
			s := newProject(t, at("work", "s"), "旁觀")
			reg(s, "旁觀")
			idU := reg(newProject(t, at("work", "u"), "無關"), "無關")
			w := kins[kin]()
			a, d := w.a, newProject(t, at("work", "d"), "丁")
			if a == "" {
				a = newProject(t, at("work", "a"), "甲")
			}
			idA, idD := reg(a, "甲"), reg(d, "丁")
			sub := filepath.Join(w.x, "sub")
			must(os.MkdirAll(sub, 0o700))
			chats := at("chats")
			early := "早先在甲匯入的事情"
			claudeChat(t, chats, 3, a, said{"user", "2026-02-02", early})
			allow(t, "claude-sessions", chats)
			prefer(t, "history_import=full")
			t.Chdir(s)
			munin(t, exitOK, "memory-import", "--ai", "none", "--account", "none")
			record := map[string]json.RawMessage{}
			must(json.Unmarshal([]byte(readFile(t, at(".munin", "import-record.json"))), &record))
			if len(record) != 1 || !strings.Contains(readFile(t, at("agents-memory", "history", "2026-02.md")), `"project:`+idA+`"`) {
				t.Fatalf("%s：早先的對話應該只屬於甲：%v", kin, record)
			}
			var chat string
			for chat = range record {
			}
			topics := []string{"根目錄的合成主題", "子目錄的合成主題"}
			claudeChat(t, chats, 1, w.x, said{"user", "2026-02-02", topics[0]})
			claudeChat(t, chats, 2, sub, said{"user", "2026-02-02", topics[1]})
			for i, dir := range []string{a, d} { // 連結的登記
				target := map[string][]string{"甲連到這裡": {w.x}, "甲、丁都連到這裡": {w.x, w.x}, "甲連到子目錄、丁連到上層": {sub, w.x}}[link]
				if i < len(target) {
					must(os.Rename(dir, dir+"-former"))
					must(os.Symlink(target[i], dir))
				}
			}
			saved := at("saved")
			for _, name := range []string{".munin", "agents-memory"} {
				must(os.CopyFS(filepath.Join(saved, name), os.DirFS(at(name))))
			}
			config := map[string]json.RawMessage{}
			must(json.Unmarshal([]byte(readFile(t, at(".munin", "config.json"))), &config))
			measure := func(limited, level string) (got []int, show string) {
				t.Helper()
				for _, name := range []string{".munin", "agents-memory"} {
					must(os.RemoveAll(at(name)))
					must(os.CopyFS(at(name), os.DirFS(filepath.Join(saved, name))))
				}
				config["access_limits"] = json.RawMessage(jsonLine(map[string]string{"project:" + limited: level}))
				if limited == "" {
					config["access_limits"] = json.RawMessage("{}")
				}
				write(t, at(".munin", "config.json"), jsonLine(config))
				var out bytes.Buffer
				call := func(dir string, args ...string) int {
					t.Chdir(dir)
					out.Reset()
					return run(args, &out, &out)
				}
				none := []string{"--ai", "none", "--account", "none", "--project", "none"} // 未登記的目錄須明確宣告，其餘不採用宣告
				for _, dir := range []string{w.x, sub} {
					call(dir, append([]string{"memory-access"}, none...)...)
					m := grantedLevel.FindStringSubmatch(out.String())
					if m == nil {
						t.Fatalf("%s：沒有授權等級：\n%s", kin, out.String())
					}
					got = append(got, levels[m[1]], map[bool]int{true: 1}[call(dir, append([]string{"memory-read"}, none...)...) == exitOK])
				}
				code := call(s, "project-show", "--dir", w.x)
				show = fmt.Sprint(code)
				for id, name := range map[string]string{idA: "甲", w.idB: "乙", w.idC: "丙", idD: "丁"} {
					if id != "" && code == exitOK && strings.Contains(out.String(), id) {
						show = name
					}
				}
				call(s, "memory-import", "--ai", "none", "--account", "none")
				for _, topic := range topics {
					got = append(got, map[bool]int{true: 1}[strings.Contains(out.String(), topic)])
				}
				dropped := call(s, "memory-import-apply", "--item", chat, "--scope", "global", "--confirm") == exitOK
				index, _ := os.ReadFile(at("agents-memory", "history", "2026-02.md"))
				got = append(got, strings.Count(string(index), `"global"`))
				for _, topic := range append(topics, early) { // 其他專案搜得到，表示索引的範圍不限於這裡可能的專案
					call(s, "memory-search", "--deep", topic)
					got = append(got, map[bool]int{true: 1}[strings.Contains(out.String(), topic)])
				}
				t.Chdir(home)
				return append(got, map[bool]int{true: 1}[dropped]), show
			}
			limits := [][2]string{{"乙", w.idB}, {"甲", idA}, {"無關", idU}, {"沒有任何限制", ""}}
			if w.idC != "" {
				limits = append(limits, [2]string{"丙", w.idC})
			}
			former := w.b + "-former"
			change := map[string]func(){
				"實際的目錄":   func() {},
				"指到這裡的連結": func() { must(os.Rename(w.b, former)); must(os.Symlink(w.x, w.b)) },
				"一般檔案":    func() { must(os.Rename(w.b, former)); write(t, w.b, "合成的檔案\n") },
				"指到一般檔案的連結": func() {
					must(os.Rename(w.b, former))
					write(t, at("regular"), "合成的檔案\n")
					must(os.Symlink(at("regular"), w.b))
				},
				"失效的連結": func() { must(os.Rename(w.b, former)); must(os.Symlink(at("absent"), w.b)) },
				"路徑不存在": func() { must(os.Rename(w.b, former)) },
				"上層換成連結": func() { // 上層是有效的連結，下層的登記因此遺失
					must(os.Rename(filepath.Dir(w.b), at("bp-former")))
					must(os.MkdirAll(at("elsewhere"), 0o700))
					must(os.Symlink(at("elsewhere"), filepath.Dir(w.b)))
				},
			}
			restore := func(state string) {
				if state == "上層換成連結" {
					must(os.Remove(filepath.Dir(w.b)))
					must(os.Rename(at("bp-former"), filepath.Dir(w.b)))
				} else if state != "實際的目錄" {
					os.Remove(w.b) // 路徑不存在時沒有東西可以拿掉
					must(os.Rename(former, w.b))
				}
			}
			for _, state := range states {
				change[state]()
				for _, limit := range limits {
					for _, level := range []string{"isolated", "read-only"} {
						if limit[1] == "" && level != "isolated" {
							continue
						}
						name := fmt.Sprintf("%s｜%s｜乙的登記：%s｜%s %s", kin, link, state, limit[0], level)
						got, show := measure(limit[1], level)
						key := func(link, state string) string {
							return strings.Join([]string{kin, link, state, limit[0], level}, "｜")
						}
						results[key(link, state)] = got
						counts["格"] += len(got) + 1
						counts["辨識："+show]++
						fail := func(kind, format string, args ...any) {
							counts[kind]++
							t.Errorf("%s：%s（辨識：%s）", name, fmt.Sprintf(format, args...), show)
						}
						unlinked, before := results[key(links[0], state)], results[key(link, states[0])]
						for k := range got {
							if got[k] > unlinked[k] {
								fail("比登記路徑是實際目錄時寬", "第 %d 項 %v → %v", k, unlinked, got)
							}
							if k < 4 && got[k] > before[k] {
								fail("登記遺失後變寬", "第 %d 項 %v → %v", k, before, got)
							}
						}
						if strong := kin == "根提交相同的兩個候選" || kin == "甲、乙來自同一個範本"; strong {
							// 以 Git 的證據相連的專案有兩個以上：對話暫不匯入，其他專案搜不到，既有的限制不能移除。
							if got[7] > 0 || got[8] > 0 {
								fail("索引比可能的專案寬", "其他專案搜得到這裡的對話 %v", got)
							}
							if got[9] > 0 || got[10] > 0 {
								fail("既有的限制被移除", "%v", got)
							}
						} else if want, ok := mainline[key(link, state)]; ok {
							// 較弱的證據：索引、搜尋與移除限制不比主線寬。沒有連結的登記、沒有設任何限制，而且主線對乙登記路徑的
							// 判斷與現在相同（實際的目錄，或確實遺失）時，匯入的結果與主線完全相同。
							for k := 6; k < len(got); k++ {
								if got[k] > want[k] {
									fail("比主線寬", "第 %d 項，主線 %v，目前 %v", k, want, got)
								}
							}
							same := state != "一般檔案" && state != "指到一般檔案的連結" && state != "指到這裡的連結"
							if link == links[0] && limit[1] == "" && same && !slices.Equal(got[4:], want[4:]) {
								fail("正常使用與主線不同", "主線 %v，目前 %v", want, got)
							}
							counts["與主線比對的格"]++
						}
						if state == states[len(states)-1] || state == "失效的連結" { // 恢復之後與遺失之前相同
							restore(state)
							if again, _ := measure(limit[1], level); !slices.Equal(again, before) {
								fail("恢復後不同", "%v → %v", before, again)
							}
							change[state]()
						}
					}
				}
				restore(state)
			}
		}
	}
	if path := os.Getenv("MUNIN_POSSIBLE_RECORD"); path != "" { // 在主線執行，記下每一格的實際結果作為基準
		var lines []string
		for key, got := range results {
			lines = append(lines, key+"\t"+strings.Trim(strings.ReplaceAll(fmt.Sprint(got), " ", ""), "[]")) // 每一項都是個位數
		}
		slices.Sort(lines)
		write(t, path, strings.Join(lines, "\n")+"\n")
	}
	t.Logf("共 %d 格：%v", counts["格"], counts)
}

// 同一個範本的兩個專案（根提交相同、都沒有遠端）其中一個搬走：另一個專案仍然可能是這裡。
// 歸屬不明，其中的對話不建立全域索引，既有的專案限制不能移除；使用者確認一次之後恢復。
func TestTemplateSiblingsMovedStayUndecidedUntilConfirmed(t *testing.T) {
	for _, together := range []bool{false, true} { // 只搬甲並留下連結，或上層資料夾整個搬走並留下連結
		home := filepath.Dir(newMemory(t))
		t.Chdir(home)
		template := newRepo(t, filepath.Join(home, "template"), "範本", "")
		dirs, ids := map[string]string{}, map[string]string{}
		for _, name := range []string{"甲", "乙"} {
			dirs[name] = filepath.Join(home, "work", name)
			if err := os.CopyFS(dirs[name], os.DirFS(template)); err != nil {
				t.Fatal(err)
			}
			gitIn(t, dirs[name], "commit", "-q", "--allow-empty", "-m", name)
			ids[name] = idIn(t, munin(t, exitOK, "project-update", "--dir", dirs[name], "--name", name, "--new"))
		}
		chats, index := filepath.Join(home, "chats"), filepath.Join(home, "agents-memory", "history", "2026-02.md")
		const before, after = "搬移之前談的合成主題", "搬到新位置才談的另一件事"
		claudeChat(t, chats, 1, dirs["甲"], said{"user", "2026-02-02", before})
		allow(t, "claude-sessions", chats)
		prefer(t, "history_import=full")
		wantContains(t, munin(t, exitOK, "memory-import", "--ai", "none", "--account", "none"), before)
		record := map[string]json.RawMessage{}
		if err := json.Unmarshal([]byte(readFile(t, filepath.Join(home, ".munin", "import-record.json"))), &record); err != nil || len(record) != 1 {
			t.Fatal(err, record)
		}
		var chat string
		for chat = range record {
		}
		moved := filepath.Join(home, "moved")
		from, to := dirs["甲"], filepath.Join(moved, "甲")
		if together {
			from, to = filepath.Join(home, "work"), moved
		} else if err := os.Mkdir(moved, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(from, to); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(to, from); err != nil {
			t.Skip("無法建立連結：", err)
		}
		place := filepath.Join(moved, "甲")
		claudeChat(t, chats, 2, place, said{"user", "2026-02-02", after})
		check := func(when string, decided bool) {
			t.Helper()
			show := munin(t, map[bool]int{true: exitOK, false: exitNeedsConfirm}[decided], "project-show", "--dir", place)
			imported := munin(t, exitOK, "memory-import", "--ai", "none", "--account", "none")
			if decided {
				wantContains(t, show, ids["甲"])
				wantContains(t, imported, after)
			} else {
				wantLacks(t, imported, after)
				wantContains(t, imported, "project-update --project")
			}
			var out bytes.Buffer
			if code := run([]string{"memory-import-apply", "--item", chat, "--scope", "global", "--confirm"}, &out, &out); code == exitOK {
				t.Errorf("%s：既有的專案限制不應被移除：\n%s", when, out.String())
			}
			if text := readFile(t, index); strings.Contains(text, `"global"`) || strings.Count(text, `"project:`+ids["甲"]+`"`) != map[bool]int{true: 2, false: 1}[decided] {
				t.Errorf("%s：索引的範圍不對：\n%s", when, text)
			}
			t.Chdir(dirs["乙"]) // 上層一起搬走時，乙登記的路徑經過連結仍然有效
			for _, topic := range []string{before, after} {
				out.Reset()
				run([]string{"memory-search", "--deep", topic}, &out, &out)
				wantLacks(t, out.String(), topic)
			}
			t.Chdir(home)
		}
		check("搬移後", false)
		munin(t, exitOK, "project-update", "--dir", place, "--project", ids["甲"])
		check("確認後", true)
	}
}

// 登記的路徑變成一般檔案、指到一般檔案的連結、失效的連結或不存在，都是位置遺失：那個專案仍然可能搬到別處。
// 乙受隔離而搬到與甲同名的資料夾，甲登記的路徑再改成指到那裡的連結，那裡仍然受限；
// 乙登記的路徑恢復成實際的目錄之後，乙確實不在那裡，才認定為甲。
func TestRegistrationThatIsNotADirectoryIsALostProject(t *testing.T) {
	for state, lose := range map[string]func(b, home string) error{
		"一般檔案": func(b, home string) error { return os.WriteFile(b, []byte("合成的檔案\n"), 0o600) },
		"指到一般檔案的連結": func(b, home string) error {
			write(t, filepath.Join(home, "regular"), "合成的檔案\n")
			return os.Symlink(filepath.Join(home, "regular"), b)
		},
		"失效的連結": func(b, home string) error { return os.Symlink(filepath.Join(home, "absent"), b) },
		"路徑不存在": func(b, home string) error { return nil },
	} {
		home := filepath.Dir(newMemory(t))
		t.Chdir(home)
		a, b := newProject(t, filepath.Join(home, "A"), "甲"), newProject(t, filepath.Join(home, "B"), "乙")
		idA := idIn(t, munin(t, exitOK, "project-update", "--dir", a, "--name", "A"))
		idB := idIn(t, munin(t, exitOK, "project-update", "--dir", b, "--name", "B"))
		caller := newProject(t, filepath.Join(home, "C"), "旁觀") // 匯入由另一個已登記的專案執行
		munin(t, exitOK, "project-update", "--dir", caller, "--name", "C")
		t.Chdir(caller)
		munin(t, exitOK, "memory-access", "--limit", "project:"+idB+"=isolated")
		const topic = "搬走的乙裡面的合成主題"
		place := filepath.Join(home, "moved", "A")
		claudeChat(t, filepath.Join(home, "chats"), 1, place, said{"user", "2026-02-02", topic})
		allow(t, "claude-sessions", filepath.Join(home, "chats"))
		prefer(t, "history_import=full")
		if err := os.Mkdir(filepath.Dir(place), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(b, place); err != nil {
			t.Fatal(err)
		}
		if err := lose(b, home); err != nil {
			t.Skip("無法建立連結：", err)
		}
		if err := os.Rename(a, filepath.Join(home, "former-A")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(place, a); err != nil {
			t.Skip("無法建立連結：", err)
		}
		level := func() string {
			t.Helper()
			t.Chdir(place)
			defer t.Chdir(caller)
			m := grantedLevel.FindStringSubmatch(munin(t, exitOK, "memory-access", "--ai", "none", "--account", "none", "--project", "none"))
			if m == nil {
				t.Fatal("沒有授權等級")
			}
			return m[1]
		}
		if got := level(); got != "isolated" {
			t.Errorf("乙登記的路徑是%s：授權等級是 %s，應該仍然受隔離", state, got)
		}
		wantLacks(t, munin(t, exitOK, "memory-import", "--ai", "none", "--account", "none"), topic)
		if text, _ := os.ReadFile(filepath.Join(home, "agents-memory", "history", "2026-02.md")); strings.Contains(string(text), idA) {
			t.Errorf("乙登記的路徑是%s：不應建立甲的索引：\n%s", state, text)
		}
		os.Remove(b)
		newProject(t, b, "乙") // 乙登記的路徑恢復成實際的目錄：乙有位置，而且不在那裡
		if got := level(); got != "read-write" {
			t.Errorf("乙登記的路徑由%s恢復成實際的目錄：授權等級是 %s", state, got)
		}
	}
}
