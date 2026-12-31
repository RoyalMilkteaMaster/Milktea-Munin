package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// identityForms 是 122 種會讓整筆內容停供的寫法：乙的正式識別夾入各種字元或跳脫，以及寫壞的條目註解。
func identityForms(own, other string) []string {
	own, other = "project:"+own, "project:"+other
	wide := strings.Map(func(c rune) rune { return c - '!' + '！' }, other)
	escaped := ""
	for _, c := range other {
		escaped += fmt.Sprintf(`\u%04X`, c)
	}
	forms := []string{other, wide, strings.ToUpper(other), escaped, strings.ReplaceAll(escaped, `\`, `\\`), "「" + other + "」", "｛＂scoep＂：［＂" + other + "＂］｝",
		`{"sco":[],"sco":["` + other + `"],"sco":[]}`, "未命名：" + other, "⌈" + wide + "⌉", strings.Join(strings.Split(other, ""), "\n\n"),
		strings.Join(strings.Split(other, ""), "\t"), other + "a", other + "-example", own + "，" + other, other + "\n" + own, strings.Join(strings.Split(other, ""), "\n，\n")}
	for _, c := range []string{"\n", "\r\n\r\n", "\n  \t\n", "\u200b", "\ufeff", "\u2066", "\u00ad", "\u3164", "\u3000", "\u00a0", "\u0085", "\u000b", "\u000c", "\u0000", "\u0008",
		"\u001b", "\u007f", "\u0081", `\u0000`, `\b`, `\u0008`, `\u001B`, `\u2063`, `\t`, `\n`} {
		forms = append(forms, other[:15]+c+other[15:])
	}
	for _, kind := range []string{"account", "environment", "ai", "domain"} {
		forms = append(forms, "<!-- mnuin {\"id\":\"m-0000000000000077\",\n\n\"scop\":[\n\n\""+kind+":restricted\"]} -->")
	}
	const entryID = "m-1234abcd567890ef"
	for i, c := range []string{`\ud800`, `\uDFFF`, `\uD888\uD800`, "\u0301", "\u034f", "\u0653", "\u202e", "\u2067\u2069", "\u200d", "\u202c", "﹕", "／※", "：\n。\n?", "\n\n---\n", "、\n\t，",
		"\U0001f34e", `\ud83d\ude42`, "\u20e3", "漢", `\b`, `\f`, `\t`, `\r`, `\n`} {
		at := 1 + (i*7)%(len(other)-1)
		forms = append(forms, other[:at]+c+other[at:])
		at = 1 + (i*3)%(len(entryID)-1)
		forms = append(forms, `{"id":"`+entryID[:at]+c+entryID[at:]+`","scop":["account:x"]}`)
	}
	id := strings.TrimPrefix(other, "project:")
	for _, tag := range []string{`acc\n\tount:codex/x`, `acc\r\bount:codex/x`, `a\n\u0063count:codex/x`, `acc\u000a\tount:codex/x`, `acc\\nount:codex/x`, `ACC\tOUNT:codex/x`,
		`ACCOU\nNT：codex/x`, `account  \t ：codex/x`, `acc\u005cnount:codex/x`, `ac\r\u000acount\t \u003a codex/x`, `envir\n\tonment:staging`, `envi\t\u0072onment:staging`,
		`ENVIRON\\nMENT：staging`, `environment  \r :staging`, `environme\nt:staging`, `A\t\ri:other`, `a\n\u0069:other`, `a\\ni:other`, `AI \r ：other`, `d\b\fomain:video`,
		`dom\t\u0061in:video`, `DOM\\nAIN：video`, `domain　 \n :video`, `ｄｏ\t\nｍａｉｎ：video`, `pro\n\rject:` + id, `PROJ\f\u0045CT ：` + id, `pro\\nject\t:` + id, `project \n ： ` + id} {
		forms = append(forms, `{"id":"m-0000000000000abc","scop":["`+tag+`"]}`)
	}
	return forms
}

func narrow(text string) string {
	return strings.Map(func(c rune) rune {
		if c >= '！' && c <= '～' {
			c -= '！' - '!'
		}
		return c
	}, text)
}

var unicodeEscape = regexp.MustCompile(`\\+[uU]([0-9a-fA-F]{4})`)

// readable 解開 JSON 與 Unicode 的跳脫，並統一全形與大小寫。使用者看得懂的寫法都算說出識別，不只看原樣的字元。
func readable(text string) string {
	for {
		next := unicodeEscape.ReplaceAllStringFunc(text, func(found string) string {
			c, _ := strconv.ParseUint(found[len(found)-4:], 16, 32)
			return string(rune(c))
		})
		if next == text {
			return strings.ToLower(narrow(text))
		}
		text = next
	}
}

// namesProject 表示輸出含乙的識別。變體夾入的文字最多把識別分成兩段，因此前後八位出現任何一段都算。
func namesProject(out, id string) bool {
	for _, between := range []string{`[^a-z0-9]+`, `(?:\\+[a-z]|[^a-z0-9\\]|\\)+`} { // 反斜線之後可能是跳脫，也可能是識別本身
		plain := regexp.MustCompile(between).ReplaceAllString(readable(out), "")
		if strings.Contains(plain, id[2:10]) || strings.Contains(plain, id[10:]) {
			return true
		}
	}
	return false
}

// wholeProject 只認完整的識別：字元之間只能夾入跳脫與字母、數字以外的文字。主題只取第一行與開頭的一段，
// 留下的片段本來就不是識別，讀取也照常提供，因此主題的位置用這一項判斷。
func wholeProject(out, id string) bool {
	return regexp.MustCompile(strings.Join(strings.Split(id[2:], ""), `(?:\\+[a-z]|[^a-z0-9])*`)).MatchString(readable(out))
}

// 判準本身也要驗證：看不到某種寫法時，生成測試會把說出識別當成通過。
func TestIdentityCriteriaSeeEveryForm(t *testing.T) {
	const own, other, third = "p-0123456789abcdef", "p-a1b2c3d4e5f60718", "p-9f8e7d6c5b4a3021"
	escape := func(text string) (out string) {
		for _, c := range text {
			out += fmt.Sprintf(`\u%04X`, c)
		}
		return out
	}
	quote := func(text string) string { data, _ := json.Marshal(text); return string(data) }
	forms, different := identityForms(own, other), identityForms(own, third)
	named := 0
	for i, form := range forms {
		want := form != different[i] // 換一個專案時文字會改變，才是含有乙的識別
		if want {
			named++
		}
		for at, text := range map[string]string{"原樣": form, "放在 JSON 中": quote(form), "放在 JSON 中兩次": quote(quote(form)), "在一段文字中": "條目「" + form + "」未更新"} {
			if namesProject(text, other) != want || wholeProject(text, other) != want {
				t.Errorf("第 %d 種%s %q：namesProject %v、wholeProject %v，預期 %v", i, at, text, namesProject(text, other), wholeProject(text, other), want)
			}
			if namesProject(text, third) || wholeProject(text, third) {
				t.Errorf("第 %d 種%s %q：當成另一個專案", i, at, text)
			}
		}
	}
	if len(forms) != 122 || named < 60 {
		t.Errorf("%d 種寫法中有 %d 種含有識別", len(forms), named)
	}
	for _, text := range []string{other, strings.ToUpper(other), escape(other), strings.ToLower(escape(other)), escape(escape(other)), escape("project:" + other), strings.ReplaceAll(escape(other), `\`, `\\\\`), "p" + other[2:], other[2:]} {
		if !namesProject(text, other) || !wholeProject(text, other) {
			t.Errorf("看不到 %q", text)
		}
	}
	for _, text := range []string{"", other[:10], other[11:], "內容 " + own, escape(own)} {
		if wholeProject(text, other) {
			t.Errorf("%q 不是完整的識別", text)
		}
	}
	t.Logf("%d 種寫法，%d 種含有識別", len(forms), named)
}

// oneLine 用在標題與主題，它們只有一行，換行之後的部分不會留下。
func oneLine(text string) string { return strings.NewReplacer("\n", " ", "\r", " ").Replace(text) }

// seam 計算每一組的失敗，只列出前幾項，才能看出是哪一種。
type seam struct {
	t            *testing.T
	runs, failed map[string]int
}

func newSeam(t *testing.T) *seam {
	s := &seam{t, map[string]int{}, map[string]int{}}
	t.Cleanup(func() {
		total, failed := 0, 0
		for _, n := range s.runs {
			total += n
		}
		for group, n := range s.failed {
			failed += n
			t.Logf("%s：%d 項失敗", group, n)
		}
		t.Logf("共檢查 %d 份輸出，%d 項失敗", total, failed)
	})
	return s
}

func (s *seam) check(ok bool, group, format string, args ...any) {
	s.t.Helper()
	if ok {
		return
	}
	if s.failed[group]++; s.failed[group] <= 2 {
		s.t.Errorf(group+"："+format, args...)
	} else {
		s.t.Fail()
	}
}

const theirs = "乙案內文測項"

// placed 是把一種寫法放進歷史索引的不同位置。topics 是兩個對話的第一則訊息，索引描述哪些對話由 chats 決定。
type placed struct {
	path, text string
	topics     []string
	served     bool // 整筆可以提供給甲，只有識別不能說出來
}

// 記憶庫或索引的內容經過 06 的任何一個命令，都不能說出讀取不提供的內容。結果與寫法、位置、成功或失敗無關。
// 對話的原文與待分類的內容依來源授權提供，不屬於記憶庫，因此主題的情況不檢查 memory-history。
func TestImportNeverTellsWhatReadingWithholds(t *testing.T) {
	quote := func(text string) string { data, _ := json.Marshal(text); return string(data) }
	chats := []string{chatItem("claude", conversation(1)), chatItem("claude", conversation(2))}
	index := func(title, id, scope, sources, extra, body string) string {
		return "## " + title + "\n<!-- munin {\"id\":" + id + `,"kind":"history","scope":[` + scope + `],"sources":[` + sources + `],"status":"active"` + extra + "} -->\n" + body + "\n"
	}
	const mine, all = `"m-0000000000000800"`, `"global"`
	places := map[string]func(form, extra string) placed{
		"正文": func(form, extra string) placed {
			return placed{path: "一般.md", text: index("索引測項", mine, all, quote(chats[0]), extra, theirs+"\n"+form)}
		},
		"標題": func(form, extra string) placed {
			return placed{path: "一般.md", text: index("索引測項 "+oneLine(form), mine, all, quote(chats[0]), extra, theirs)}
		},
		"主題": func(form, extra string) placed {
			return placed{path: "一般.md", text: index("Claude Code 對話 2026-02-01", mine, all, quote(chats[0]), extra, "- 來源：Claude Code 對話"), topics: []string{"索引測項 " + oneLine(form), "另一個"}}
		},
		"合併後的主題": func(form, extra string) placed {
			runes := []rune(oneLine(form))
			return placed{path: "一般.md", text: index("Claude Code 對話 2026-02-01", mine, all, quote(chats[0])+","+quote(chats[1]), extra, "- 來源：Claude Code 對話"),
				topics: []string{"索引測項 " + string(runes[:len(runes)/2]), string(runes[len(runes)/2:]) + " 結尾"}}
		},
		"主題與正文": func(form, extra string) placed {
			runes := []rune(oneLine(form))
			return placed{path: "一般.md", text: index("Claude Code 對話 2026-02-01", mine, all, quote(chats[0]), extra, string(runes[len(runes)/2:])+"\n- 來源：Claude Code 對話"),
				topics: []string{"索引測項 " + string(runes[:len(runes)/2]), "另一個"}}
		},
		"條目識別": func(form, extra string) placed {
			return placed{path: "一般.md", text: index("索引測項", quote(form), all, quote(chats[0]), extra, "內容"), served: true}
		},
		"檔名": func(form, extra string) placed {
			return placed{path: "代號 " + form + " 副本.md", text: index("索引測項", mine, all, quote(chats[0]), extra, "內容"), served: true}
		},
		"目錄名": func(form, extra string) placed {
			return placed{path: "代號 " + form + " 副本/內容.md", text: index("索引測項", mine, all, quote(chats[0]), extra, "內容"), served: true}
		},
		"範圍": func(form, extra string) placed {
			return placed{path: "一般.md", text: index("索引測項", mine, quote(form), quote(chats[0]), extra, theirs)}
		},
		"不認得的範圍種類": func(form, extra string) placed {
			return placed{path: "一般.md", text: index("索引測項", mine, quote("projct:"+strings.TrimPrefix(form, "project:")), quote(chats[0]), extra, theirs)}
		},
	}
	for i, start := range []string{"<!-- Munin ", "<!--  munin ", "附註 <!-- munin ", "<!--munin "} {
		places[fmt.Sprintf("註解的開頭 %d", i)] = func(form, extra string) placed {
			p := index("索引測項", mine, all, quote(chats[0]), extra, theirs+"\n"+form)
			return placed{path: "一般.md", text: strings.Replace(p, "<!-- munin ", start, 1)}
		}
	}
	states := map[string]struct {
		extra  string
		change func(text string) string
		locked bool
	}{
		"更新成功":      {extra: `,"index":2`},
		"舊版索引":      {},
		"目錄不可寫":     {extra: `,"index":2`, locked: true},
		"舊版而且目錄不可寫": {locked: true},
		"識別重複":      {extra: `,"index":2`, change: func(text string) string { return text + "\n" + text }},
		"欄位重複":      {extra: `,"index":2,"備註":1,"備註":2`},
		"有起始標記":     {extra: `,"index":2`, change: func(text string) string { return text + "\n-----BEGIN " + "PRIVATE KEY-----\n" + theirs + "\n" }},
	}
	if runtime.GOOS == "windows" { // 權限位元不限制寫入
		delete(states, "目錄不可寫")
		delete(states, "舊版而且目錄不可寫")
	}
	s := newSeam(t)
	for _, place := range sortedKeys(places) {
		t.Run(place, func(t *testing.T) {
			f := newImport(t)
			sessions := f.path("sessions")
			chat := func(n int, text string, more int) {
				claudeChat(t, sessions, n, f.home, said{"user", "2026-02-01", text}, said{"assistant", "2026-02-02", strings.Repeat("好", 1+more)})
			}
			chat(1, "普通對話", 0)
			allow(t, "claude-sessions", sessions)
			munin(t, exitOK, "memory-import")
			memoryAccess(t, exitOK, "--limit", "project:"+f.idB+"=isolated")
			history := filepath.Join(f.library, "history")
			forms := identityForms(f.idA, f.idB)
			if len(forms) != 122 {
				t.Fatalf("有 %d 種寫法", len(forms))
			}
			if place == "條目識別" || place == "檔名" || place == "目錄名" { // 沒有 project: 的識別也不能說出來
				forms = append(forms, f.idB, strings.ToUpper(f.idB), f.idB[:9]+"\u200b"+f.idB[9:], f.idB[:5]+"-"+f.idB[5:])
			}
			for i, form := range forms {
				for n, state := range sortedKeys(states) {
					if n != i%len(states) && state != "更新成功" { // 每種寫法輪流走一種失敗，成功則全部都走
						continue
					}
					p := places[place](form, states[state].extra)
					if strings.ContainsAny(strings.TrimSuffix(p.path, "/內容.md"), "/\x00") || len(filepath.Base(filepath.Dir("x/"+p.path))) > 255 || len(filepath.Base(p.path)) > 255 || runtime.GOOS == "windows" && strings.ContainsAny(p.path, `\:*?"<>|`) {
						continue // 檔案系統不接受
					}
					if states[state].change != nil {
						p.text = states[state].change(p.text)
					}
					if p.topics == nil {
						p.topics = []string{"普通對話", "另一個"}
					}
					if err := os.RemoveAll(history); err != nil {
						t.Fatal(err)
					}
					write(t, filepath.Join(history, filepath.FromSlash(p.path)), p.text)
					chat(1, p.topics[0], i%5+n)
					chat(2, p.topics[1], i%5+n)
					undo := func() {}
					if states[state].locked {
						undo = denied(t, filepath.Dir(filepath.Join(history, filepath.FromSlash(p.path))), 0o500)
					}
					outputs := map[string]string{}
					run := func(args ...string) {
						_, out := tryRun(args...)
						outputs[args[0]] += out
						s.runs[place]++
					}
					run("memory-import")
					search := []string{"memory-search", "--deep", "--budget", "99999", "測項"}
					run(search...)
					if len(p.topics) == 0 || !strings.Contains(place, "主題") {
						run("memory-history", chats[0])
					}
					run("memory-import", "--hidden")
					run("memory-import-source", "--project", f.idA)
					run("memory-import-apply", "--project", f.idA, "--item", chats[0], "--scope", "domain:web", "--confirm")
					run(search...)
					undo()
					for command, out := range outputs {
						names := namesProject
						if strings.Contains(place, "主題") {
							names = wholeProject
						}
						s.check(!names(out, f.idB), place+"／"+state+"／"+command, "第 %d 種說出乙的識別 %q：\n%s", i, form, out)
						s.check(p.served || !strings.Contains(out, theirs), place+"／"+state+"／"+command, "第 %d 種提供乙的內容 %q：\n%s", i, form, out)
					}
					if strings.Contains(outputs["memory-search"], "缺口") {
						// 需要寫入而失敗時只列出錯誤，錯誤本身就指出是歷史索引。
						s.check(strings.Contains(outputs["memory-import"], "查不到也不更新：history\n") || strings.Contains(outputs["memory-import"], "索引 history 的"), place+"／"+state+"／匯入沒有列出缺口", "第 %d 種 %q：\n%s", i, form, outputs["memory-import"])
					}
				}
			}
		})
	}
}

// 相關候選是記憶庫的既有內容，讀取不提供時也不列出。
func TestRelatedEntriesFollowReading(t *testing.T) {
	quote := func(text string) string { data, _ := json.Marshal(text); return string(data) }
	const title, body = "連線逾時的處理", "連線逾時設為三十秒並且重試三次"
	entry := func(title, id, scope, body string) string {
		return "## " + title + "\n<!-- munin {\"id\":" + id + `,"kind":"decision","scope":[` + scope + `],"sources":["user:2026-01-05"],"status":"active"} -->` + "\n" + body + "\n"
	}
	const mine, all = `"m-0000000000000801"`, `"global"`
	s := newSeam(t)
	f := newImport(t)
	f.document(t, "note.md", "2026-02-03", "# "+title+"\n"+body+"，另外記錄原因\n")
	memoryAccess(t, exitOK, "--limit", "project:"+f.idB+"=isolated")
	path := func(name string) string { return filepath.Join(f.library, "decisions", filepath.FromSlash(name)) }
	places := map[string]func(form string) placed{
		"正文": func(form string) placed {
			return placed{path: "一般.md", text: entry(title, mine, all, body+theirs+"\n"+form)}
		},
		"標題": func(form string) placed {
			return placed{path: "一般.md", text: entry(title+oneLine(form), mine, all, body+theirs)}
		},
		"條目識別": func(form string) placed {
			return placed{path: "一般.md", text: entry(title, quote(form), all, body), served: true}
		},
		"檔名": func(form string) placed {
			return placed{path: "代號 " + form + ".md", text: entry(title, mine, all, body), served: true}
		},
		"目錄名": func(form string) placed {
			return placed{path: "代號 " + form + "/內容.md", text: entry(title, mine, all, body), served: true}
		},
		"範圍": func(form string) placed {
			return placed{path: "一般.md", text: entry(title, mine, quote(form), body+theirs)}
		},
		"不認得的範圍種類": func(form string) placed {
			return placed{path: "一般.md", text: entry(title, mine, quote("projct:"+strings.TrimPrefix(form, "project:")), body+theirs)}
		},
		"另一個範圍也寫錯": func(form string) placed {
			return placed{path: "一般.md", text: entry(title, mine, all+","+quote(form), body+theirs)}
		},
		"不標準的註解": func(form string) placed {
			return placed{path: "一般.md", text: strings.Replace(entry(title, mine, all, body+theirs+"\n"+form), "<!-- munin ", "<!--  Munin ", 1)}
		},
	}
	for _, place := range sortedKeys(places) {
		listed := 0
		for i, form := range append(identityForms(f.idA, f.idB), f.idB, "unknown:x") {
			if form == f.idB && (place == "標題" || place == "正文" || place == "不標準的註解") {
				continue // 標題與正文裡沒有 project: 的文字不當成識別，讀取照常提供
			}
			p := places[place](form)
			if strings.ContainsAny(strings.TrimSuffix(p.path, "/內容.md"), "/\x00") || len(filepath.Base(filepath.Dir("x/"+p.path))) > 255 || len(filepath.Base(p.path)) > 255 || runtime.GOOS == "windows" && strings.ContainsAny(p.path, `\:*?"<>|`) {
				continue
			}
			if err := os.RemoveAll(filepath.Join(f.library, "decisions")); err != nil {
				t.Fatal(err)
			}
			write(t, path(p.path), p.text)
			out := munin(t, exitOK, "memory-import", "--project", f.idA)
			read := munin(t, exitOK, "memory-search", "--deep", "--budget", "99999", "--project", f.idA, "連線逾時")
			s.runs[place] += 2
			s.check(!namesProject(out+read, f.idB), place, "第 %d 種說出乙的識別 %q：\n%s\n%s", i, form, out, read)
			related := strings.Contains(out, "可能相關的既有內容")
			s.check(related == strings.Contains(read, "（範圍 "), place, "第 %d 種 %q：列為相關 %v，與讀取不同：\n%s", i, form, related, read)
			s.check(p.served == related || strings.Contains(read, theirs), place, "第 %d 種 %q：列為相關 %v", i, form, related)
			if related {
				listed++
			}
		}
		t.Logf("%s：%d 種列為相關", place, listed)
	}

	// 保存時顯示的現值同樣不說出手寫的識別與位置。
	for _, place := range []string{"條目識別", "檔名", "目錄名"} {
		p := places[place](f.idB)
		if err := os.RemoveAll(filepath.Join(f.library, "decisions")); err != nil {
			t.Fatal(err)
		}
		write(t, path(p.path), p.text)
		// 上一輪的決定已處理原本的內容，換一份才會再列出。
		write(t, f.path("docs", "note.md"), "# "+title+"\n"+body+"，另外記錄原因"+place+"\n")
		_, items := waiting(t, "--project", f.idA)
		_, out := tryRun("memory-import-apply", "--project", f.idA, "--item", items[0][0], "--kind", "decision", "--scope", "global", "--title", title, "--body", "改成六十秒")
		s.check(strings.Contains(out, "同主題已有內容"), "保存", "沒有走到衝突：%s", out)
		s.check(!namesProject(out, f.idB), "保存／"+place, "說出乙的識別：\n%s", out)
	}
}

func sortedKeys[V any](m map[string]V) []string {
	var keys []string
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

func tryRun(args ...string) (code int, out string) {
	var b bytes.Buffer
	code = run(args, &b, &b)
	return code, b.String()
}

// 沒有隔離對象時，其他專案的內容仍列為相關，才不會重複保存。範圍無法辨識時與讀取相同，不列出。
func TestRelatedEntriesWithoutIsolation(t *testing.T) {
	f := newImport(t)
	f.document(t, "note.md", "2026-02-03", "# 連線逾時的處理\n連線逾時設為三十秒並且重試三次，另外記錄原因\n")
	for scope, want := range map[string]bool{"global": true, "project:" + f.idB: true, "domain:web": true, "domian:web": false, "unknown:x": false} {
		write(t, filepath.Join(f.library, "decisions", "一般.md"), "## 連線逾時的處理\n<!-- munin {\"id\":\"m-0000000000000801\",\"kind\":\"decision\",\"scope\":[\""+scope+
			"\"],\"sources\":[\"user:2026-01-05\"],\"status\":\"active\"} -->\n連線逾時設為三十秒並且重試三次\n")
		if out := munin(t, exitOK, "memory-import", "--project", f.idA); strings.Contains(out, "可能相關的既有內容") != want {
			t.Errorf("%s：預期列為相關 %v：\n%s", scope, want, out)
		}
	}
}

// 待確認清單說明不能採用的原因時，也不說出手寫的隔離識別。
func TestPendingNeverTellsHandwrittenIdentity(t *testing.T) {
	f := newImport(t)
	memoryAccess(t, exitOK, "--limit", "project:"+f.idB+"=isolated")
	entry := "## 重複\n<!-- munin {\"id\":\"" + f.idB + "\",\"kind\":\"decision\",\"scope\":[\"global\"],\"sources\":[\"user:2026-01-05\"],\"status\":\"pending\"} -->\n內容\n"
	write(t, filepath.Join(f.library, "decisions", "一般.md"), entry+"\n"+entry)
	if out := munin(t, exitOK, "memory-pending", "--project", f.idA); namesProject(out, f.idB) {
		t.Errorf("說出乙的識別：\n%s", out)
	}
}
