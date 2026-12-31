package main

import (
	"bytes"
	"cmp"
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
// 每一格量測 24 項（possibleCell）：授權等級與專案記憶（位置與子目錄）、匯入是否顯示原文、全域索引的數量、
// 旁觀的專案與甲、乙各自能否搜到三則對話、能否把既有的甲限制移除或改成乙、甲與乙專案限定的內容在這裡能否讀到，
// 以及 project-show 的結果與索引完整的範圍集合。數值越大越寬。判準：
// 一、不比「甲、丁登記的路徑仍是實際目錄」時寬；辨識結果相同時，專案限定的內容也逐項不比它寬。
// 二、乙的登記遺失後，等級與專案記憶不比遺失前寬（辨識結果相同時含專案限定的內容）；恢復後每一項、辨識結果與範圍集合都與遺失前相同。
// 三、以 Git 的證據相連的專案有兩個以上時，對話暫不匯入：每一則都不顯示原文、不建立索引，任何專案都搜不到，既有的限制不能移除或改給別人。
// 四、其餘以主線 fbe80ee 的實際結果為基準（testdata/possible_main.txt）：索引、每一個專案的搜尋與範圍調整都不比主線寬；
// 沒有連結的登記也沒有設任何限制時，匯入的結果與索引完整的範圍集合和主線完全相同。
// possibleCell 是一格的量測結果。
type possibleCell struct {
	got          []int  // 數值越大越寬，各項的意義見 measure
	show, scopes string // project-show 的結果；匯入後索引中每一筆的範圍
}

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
		"甲、乙同根提交，各有遠端": func() world { // 這個位置是甲的複本，遠端只與甲相符
			origin := newRepo(t, at("origin"), "起始", "")
			a, b := copyTo(origin, at("work", "a")), copyTo(origin, at("bp", "b"))
			for _, dir := range []string{a, b} {
				gitIn(t, dir, "remote", "add", "origin", "https://example.invalid/group/"+filepath.Base(dir)+".git")
				gitIn(t, dir, "commit", "-q", "--allow-empty", "-m", filepath.Base(dir))
			}
			return world{copyTo(a, at("place", "x")), b, reg(b, "乙"), "", a}
		},
		"甲、乙同根提交，只有甲有遠端": func() world {
			origin := newRepo(t, at("origin"), "起始", "")
			a, b := copyTo(origin, at("work", "a")), copyTo(origin, at("bp", "b"))
			gitIn(t, a, "remote", "add", "origin", "https://example.invalid/group/a.git")
			for _, dir := range []string{a, b} {
				gitIn(t, dir, "commit", "-q", "--allow-empty", "-m", filepath.Base(dir))
			}
			return world{copyTo(a, at("place", "x")), b, reg(b, "乙"), "", a}
		},
		"這裡已是乙實際的登記": func() world { // 乙的複本另外登記為乙：這個位置有實際的登記
			b := newRepo(t, at("bp", "b"), "乙", "https://example.invalid/group/b.git")
			idB := reg(b, "乙")
			x := copyTo(b, at("place", "x"))
			munin(t, exitOK, "project-update", "--dir", x, "--project", idB)
			return world{x, b, idB, "", ""}
		},
		"這裡登記為乙，Git 紀錄已不相符": func() world { // 登記之後內容換成沒有 Git 的目錄：有實際的登記，歸屬不明
			b := newRepo(t, at("bp", "b"), "乙", "https://example.invalid/group/b.git")
			idB := reg(b, "乙")
			x := copyTo(b, at("place", "x"))
			munin(t, exitOK, "project-update", "--dir", x, "--project", idB)
			must(os.RemoveAll(filepath.Join(x, ".git")))
			return world{x, b, idB, "", ""}
		},
		"遠端相符的一個候選": func() world {
			b := newRepo(t, at("bp", "b"), "乙", "https://example.invalid/b.git")
			return world{copyTo(b, at("place", "x")), b, reg(b, "乙"), "", ""}
		},
	}
	links := []string{"沒有連結的登記", "甲連到這裡", "甲、丁都連到這裡", "甲連到子目錄、丁連到上層"}
	states := []string{"實際的目錄", "指到這裡的連結", "一般檔案", "指到一般檔案的連結", "失效的連結", "路徑不存在", "上層換成連結"}
	full := os.Getenv("MUNIN_TEST_FULL") != "" || os.Getenv("MUNIN_POSSIBLE_RECORD") != ""
	if !full { // 平常只跑有代表性的子集，判準相同；完整的列舉在 MUNIN_TEST_FULL=1 執行
		states = []string{"實際的目錄", "指到這裡的連結", "一般檔案", "失效的連結"}
	}
	levels := map[string]int{"isolated": 0, "read-only": 1, "read-write": 2}
	counts := map[string]int{}
	results := map[string]possibleCell{}
	mainline := map[string]possibleCell{} // 主線 fbe80ee 每一格的實際結果，以 MUNIN_POSSIBLE_RECORD 在主線執行產生
	if text, err := os.ReadFile(filepath.Join(sourceDir(t), "testdata", "possible_main.txt")); err == nil {
		for _, line := range strings.Split(strings.TrimSpace(string(text)), "\n") {
			fields := strings.Split(line, "\t")
			if len(fields) != 4 {
				t.Fatalf("基準檔的格式不對：%q", line)
			}
			cell := possibleCell{show: fields[2], scopes: fields[3]}
			for _, digit := range fields[1] {
				cell.got = append(cell.got, int(digit-'0'))
			}
			mainline[fields[0]] = cell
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
			chdir(t, home)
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
			chdir(t, s)
			munin(t, exitOK, "memory-import", "--ai", "none", "--account", "none")
			record := map[string]json.RawMessage{}
			must(json.Unmarshal([]byte(readFile(t, at(".munin", "import-record.json"))), &record))
			if len(record) != 1 || !strings.Contains(readFile(t, at("agents-memory", "history", "2026-02.md")), `"project:`+idA+`"`) {
				t.Fatalf("%s：早先的對話應該只屬於甲：%v", kin, record)
			}
			var chat string
			for chat = range record {
			}
			// 甲、乙各有一筆專案限定的內容；ask 是未登記、沒有任何候選的儲存庫，在那裡宣告專案就是以那個專案的身分搜尋。
			marks := []string{"藍綠切換", "單數命名"}
			for i, dir := range []string{a, w.b} {
				chdir(t, dir)
				id := []string{idA, w.idB}[i]
				munin(t, exitOK, "memory-write", "--basis", "requested", "--kind", "preference", "--scope", "project:"+id, "--title", marks[i]+"的合成慣例", "--body", "合成的內容："+marks[i])
			}
			ask := newRepo(t, at("ask"), "詢問", "")
			chdir(t, s)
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
			names := strings.NewReplacer(idA, "甲", w.idB, "乙", cmp.Or(w.idC, "沒有丙"), "丙", idD, "丁", idU, "無關")
			measure := func(limited, level string) (cell possibleCell) {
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
					chdir(t, dir)
					out.Reset()
					return run(args, &out, &out)
				}
				flag := func(yes bool) { cell.got = append(cell.got, map[bool]int{true: 1}[yes]) }
				none := []string{"--ai", "none", "--account", "none", "--project", "none"} // 未登記的目錄須明確宣告，其餘不採用宣告
				for _, dir := range []string{w.x, sub} {                                   // 0–3
					call(dir, append([]string{"memory-access"}, none...)...)
					m := grantedLevel.FindStringSubmatch(out.String())
					if m == nil {
						t.Fatalf("%s：沒有授權等級：\n%s", kin, out.String())
					}
					cell.got = append(cell.got, levels[m[1]])
					flag(call(dir, append([]string{"memory-read"}, none...)...) == exitOK)
				}
				code := call(s, "project-show", "--dir", w.x)
				cell.show = fmt.Sprint(code)
				for id, name := range map[string]string{idA: "甲", w.idB: "乙", w.idC: "丙", idD: "丁"} {
					if id != "" && code == exitOK && strings.Contains(out.String(), id) {
						cell.show = name
					}
				}
				call(s, "memory-import", "--ai", "none", "--account", "none")
				for _, topic := range topics { // 4–5
					flag(strings.Contains(out.String(), topic))
				}
				var scopes []string // 匯入之後、調整範圍之前，索引中每一筆的範圍
				index, _ := os.ReadFile(at("agents-memory", "history", "2026-02.md"))
				for _, line := range strings.Split(string(index), "\n") {
					if _, rest, ok := strings.Cut(line, `"scope":[`); ok {
						scope, _, _ := strings.Cut(rest, "]")
						scopes = append(scopes, strings.ReplaceAll(scope, `"`, ""))
					}
				}
				cell.scopes = canonScopes(scopes, names)
				moved := call(s, "memory-import-apply", "--item", chat, "--scope", "project:"+w.idB, "--confirm") == exitOK
				dropped := call(s, "memory-import-apply", "--item", chat, "--scope", "global", "--confirm") == exitOK
				index, _ = os.ReadFile(at("agents-memory", "history", "2026-02.md"))
				cell.got = append(cell.got, min(9, strings.Count(string(index), `"global"`))) // 6
				// 7–15：旁觀的專案、甲、乙各自搜尋三則對話。搜得到表示索引的範圍包含那個專案。
				for _, who := range [][]string{nil, {"--ai", "none", "--account", "none", "--project", idA}, {"--ai", "none", "--account", "none", "--project", w.idB}} {
					for _, topic := range append(topics, early) {
						if who == nil {
							call(s, "memory-search", "--deep", topic)
						} else {
							call(ask, slices.Concat([]string{"memory-search"}, who, []string{"--deep", topic})...)
						}
						flag(strings.Contains(out.String(), topic))
					}
				}
				flag(dropped)                            // 16
				flag(moved)                              // 17
				for _, dir := range []string{w.x, sub} { // 18–21：甲、乙專案限定的內容在這裡能否讀到
					for _, mark := range marks {
						call(dir, slices.Concat([]string{"memory-search"}, none, []string{mark})...)
						flag(strings.Contains(out.String(), "合成的內容："+mark))
					}
				}
				chdir(t, home)
				return cell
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
						if (limit[1] == "" || !full) && level != "isolated" {
							continue
						}
						name := fmt.Sprintf("%s｜%s｜乙的登記：%s｜%s %s", kin, link, state, limit[0], level)
						cell := measure(limit[1], level)
						got, show := cell.got, cell.show
						key := func(link, state string) string {
							return strings.Join([]string{kin, link, state, limit[0], level}, "｜")
						}
						results[key(link, state)] = cell
						counts["格"] += len(got) + 2
						counts["辨識："+show]++
						fail := func(kind, format string, args ...any) {
							counts[kind]++
							t.Errorf("%s：%s（辨識：%s，範圍：%s）", name, fmt.Sprintf(format, args...), show, cell.scopes)
						}
						unlinked, before := results[key(links[0], state)], results[key(link, states[0])]
						for k := range got {
							// 專案限定的內容只比較這個位置本身，而且只在辨識結果相同時比較：認定為另一個專案時，本來就讀得到它的內容。
							// 子目錄另有自己的辨識（名稱只連到同名的那一層），不在這裡比較。甲登記的路徑連到這裡時，甲本來就可能是這裡的
							// 專案，甲能否搜到這裡的對話只與主線比較（判準四）。
							content := k == 18 || k == 19
							if skip := k >= 20 || k == 10 || k == 11 || content && show != unlinked.show; !skip && got[k] > unlinked.got[k] {
								fail("比登記路徑是實際目錄時寬", "第 %d 項 %v → %v", k, unlinked.got, got)
							}
							if (k < 4 || content && show == before.show) && got[k] > before.got[k] {
								fail("登記遺失後變寬", "第 %d 項 %v → %v", k, before.got, got)
							}
						}
						if strong := kin == "根提交相同的兩個候選" || kin == "甲、乙來自同一個範本"; strong {
							// 以 Git 的證據相連的專案有兩個以上：兩則對話都不顯示原文、不建立索引，任何專案都搜不到。
							// 早先屬於甲的那一則只有甲自己搜得到（第 12 項），索引也只有它一筆。
							if got[4]+got[5] > 0 || strings.Count(cell.scopes, ";") > 0 || slices.Max(got[7:12]) > 0 || slices.Max(got[13:16]) > 0 {
								fail("索引比可能的專案寬", "對話應暫不匯入 %v", got)
							}
							if got[16]+got[17] > 0 {
								fail("既有的限制被移除", "%v", got)
							}
						} else if want, ok := mainline[key(link, state)]; ok {
							// 較弱的證據：索引、每一個專案的搜尋與範圍調整不比主線寬。沒有連結的登記、沒有設任何限制，而且主線對乙登記
							// 路徑的判斷與現在相同（實際的目錄，或確實遺失）時，匯入的結果與索引完整的範圍集合和主線完全相同。
							same := state != "一般檔案" && state != "指到一般檔案的連結" && state != "指到這裡的連結"
							for k := 6; k < 18; k++ {
								// 乙登記的路徑不是目錄時，主線仍當作乙在原處；現在認得出這裡是搬來的乙，乙搜得到自己的對話。
								notDir := state == "一般檔案" || state == "指到一般檔案的連結"
								// 第 12 項是甲搜尋早先就屬於甲的那一則：它在連結出現以前已經是 project:甲，甲搜得到不算變寬。
								// 主線在乙的登記排在前面時會把它改歸給乙。
								// 這裡是乙實際的登記時，以實際路徑記下的兩則對話屬於乙，乙搜得到；主線在甲的路徑連到子目錄時把它歸給甲
								// （見 TestChatsRecordedThroughALinkedPathStayWithItsProject 的說明），這兩項不與主線比較。
								registered := kin == "這裡已是乙實際的登記" && show == "乙"
								own := k == 12 || (notDir || registered) && show == "乙" && (k == 13 || k == 14)
								switch {
								case got[k] <= want.got[k]:
								case !own:
									fail("比主線寬", "第 %d 項，主線 %v，目前 %v", k, want.got, got)
								// 上面兩類與主線不同時，直接核對預期：只有對話所屬的專案搜得到，旁觀的專案與另一個專案都搜不到，
								// 而且這則對話是這次允許匯入的（乙的對話）或既有的限制沒有被移除、改掉（甲早先的對話）。
								case k == 12 && (got[9] > 0 || got[15] > 0 || got[16] > 0 || got[17] > 0):
									fail("不符預期", "早先屬於甲的對話應只有甲搜得到，限制不能移除或改成乙：%v", got)
								case k != 12 && (got[k-9] == 0 || got[k-6] > 0 || got[k-3] > 0):
									fail("不符預期", "乙自己的對話應是這次匯入、而且只有乙搜得到：%v", got)
								}
							}
							if link == links[0] && limit[1] == "" && same && (!slices.Equal(got[4:18], want.got[4:18]) || cell.scopes != want.scopes) {
								fail("正常使用與主線不同", "主線 %v（%s），目前 %v", want.got, want.scopes, got)
							}
							counts["與主線比對的格"]++
						}
						if state == states[len(states)-1] || state == "失效的連結" { // 恢復之後與遺失之前相同
							restore(state)
							if again := measure(limit[1], level); !slices.Equal(again.got, before.got) || again.show != before.show || again.scopes != before.scopes {
								fail("恢復後不同", "%v（%s，%s）→ %v（%s，%s）", before.got, before.show, before.scopes, again.got, again.show, again.scopes)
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
		for key, cell := range results {
			digits := strings.Trim(strings.ReplaceAll(fmt.Sprint(cell.got), " ", ""), "[]") // 每一項都是個位數
			lines = append(lines, strings.Join([]string{key, digits, cell.show, cell.scopes}, "\t"))
		}
		slices.Sort(lines)
		write(t, path, strings.Join(lines, "\n")+"\n")
	}
	t.Logf("完整列舉：%v，共 %d 格：%v", full, counts["格"], counts)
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
