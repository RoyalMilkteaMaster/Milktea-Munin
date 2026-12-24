package main

import (
	"bytes"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// B16、B17：讀取歷史索引時，不能提供的文字不出現在任何輸出，也不能由輸出的差異確認猜測的文字。
// 預期由這裡的規則推得，不使用產品的判定。每一段文字各有唯一的標記，因此可以逐一核對。
const (
	readTopic  = "NormalOpeningTq"
	readSecret = "HiddenTitleWq" // 對話中未提供的內容
	readTitle  = "ManualTitleRq"
	readBody   = "BodySentinelKq"
	readLater  = "LaterMessageZq"
)

// 合成的憑證，拆開寫以免原始碼含明確的憑證。
var titleToken, bodyToken = "ghp_" + strings.Repeat("a1", 15), "ghp_" + strings.Repeat("b2", 15)

type readCase struct{ state, title, talk, body string }

var readDimensions = [4][]string{
	{"正常", "狀態寫錯", "範圍無法辨識", "狀態與範圍都寫錯", "註解損壞"},
	{"自動", "人工", "人工且應隱藏", "人工且是明確憑證", "舊版索引"},
	{"無遮蔽", "部分遮蔽", "有私鑰標記"},
	{"正文一般", "正文有憑證"},
}

// index 改寫匯入建立的索引。
func (c readCase) index(text string) string {
	title := map[string]string{"人工": readTitle, "人工且應隱藏": readSecret, "人工且是明確憑證": titleToken, "舊版索引": readTitle}[c.title]
	if title != "" {
		text = regexp.MustCompile(`(?m)^## .*$`).ReplaceAllString(text, "## "+title)
	}
	if c.title == "舊版索引" {
		text = strings.Replace(text, `,"index":2`, "", 1)
	}
	if strings.HasPrefix(c.state, "狀態") {
		text = strings.Replace(text, `"status":"active"`, `"status":"typo"`, 1)
	}
	if strings.Contains(c.state, "範圍") {
		text = regexp.MustCompile(`"scope":\[[^\]]*\]`).ReplaceAllString(text, `"scope":["unknown:other"]`)
	}
	if c.state == "註解損壞" {
		text = strings.Replace(text, `"kind":`, `"kind"`, 1)
	}
	text = strings.TrimRight(text, "\n") + "\n- 附註：" + readBody + "\n"
	if c.body == "正文有憑證" {
		text += "- 附註：" + bodyToken + "\n"
	}
	return text
}

func (c readCase) withheld() bool {
	return c.title == "人工且是明確憑證" || c.body == "正文有憑證"
}

// allowed 是深入搜尋時可以顯示的文字，其他都不能顯示，也不能參與比對。
func (c readCase) allowed() (texts []string) {
	if c.withheld() || strings.Contains(c.state, "範圍") || c.state == "註解損壞" {
		return nil
	}
	switch {
	case c.talk != "無遮蔽": // 對話有未提供的內容時，人工的標題可能引用它
	case c.title == "人工":
		return []string{readBody, readTitle}
	case c.title == "人工且應隱藏":
		return []string{readBody, readSecret}
	}
	return []string{readBody, readTopic} // 來源與日期，加上這台電腦的主題
}

// almost 只差一個字。
func almost(text string) string { return text[:len(text)-1] + "x" }

func TestReadingNeverRevealsWithheldText(t *testing.T) {
	const day = "2026-02-01"
	texts := []string{readTopic, readSecret, readTitle, readBody, readLater, titleToken, bodyToken}
	for _, talk := range readDimensions[2] {
		t.Run(talk, func(t *testing.T) {
			c := newChats(t, false)
			lines := claudeLines(c.a, said{"user", day, readTopic}, said{"assistant", day, "好"})
			switch talk {
			case "部分遮蔽":
				lines += claudeLines(c.a, said{"user", day, "資料庫密碼：" + readSecret})
			case "有私鑰標記":
				lines += pemLines + claudeLines(c.a, said{"user", day, readSecret})
			}
			c.put("one", lines+claudeLines(c.a, said{"assistant", day, readLater}))
			c.update()
			created := readFile(t, c.indexFile())
			id := entryID.FindString(created)
			show := func(args ...string) string {
				var out bytes.Buffer
				if code := run(args, &out, &out); code != exitOK {
					t.Fatalf("%v 結束碼 %d：\n%s", args, code, out.String())
				}
				return out.String()
			}
			for _, state := range readDimensions[0] {
				for _, title := range readDimensions[1] {
					for _, body := range readDimensions[3] {
						x := readCase{state, title, talk, body}
						write(t, c.indexFile(), x.index(created))
						allowed := x.allowed()
						fail := func(what string, args []string, out string) { t.Errorf("%v %v：%s\n%s", x, args, what, out) }
						check := func(allowed []string, args ...string) string {
							out := show(args...)
							for _, text := range texts {
								if strings.Contains(out, text) && !slices.Contains(allowed, text) {
									fail("輸出不能提供的文字 "+text, args, out)
								}
							}
							return out
						}
						read := func(terms ...string) string {
							return check(nil, append([]string{"memory-search", "--project", c.idA}, terms...)...)
						}
						deep := func(terms ...string) string {
							return check(allowed, append([]string{"memory-search", "--project", c.idA, "--deep"}, terms...)...)
						}
						check(nil, "memory-read", "--project", c.idA)
						check(nil, "memory-check", "--project", c.idA, readSecret)

						for _, text := range texts {
							if slices.Contains(allowed, text) {
								if out := deep(text); !strings.Contains(out, id) || !strings.Contains(out, text) {
									fail("可以提供的文字應能查到", []string{text}, out)
								}
								continue
							}
							for _, more := range [][]string{nil, {readTopic}, {"沒有這個詞"}} { // 另有其他關鍵詞時，會影響筆數與排序
								for name, search := range map[string]func(...string) string{"memory-search": read, "memory-search --deep": deep} {
									guess, other := search(append(more, text)...), search(append(more, almost(text))...)
									if guess != other {
										fail("可由輸出的差異確認 "+text, append([]string{name}, more...), guess+"---- 差一個字\n"+other)
									}
								}
							}
						}

						out := deep("沒有這個詞")
						switch {
						case x.state == "註解損壞":
							wantContains(t, out, "history/2026-02.md：條目註解無法解析，內容未提供")
						case strings.Contains(x.state, "範圍"):
							wantContains(t, out, "另有 1 筆因專案或適用範圍無法辨識而未提供")
						case x.withheld(): // 與主線相同的固定缺口，不提供任何欄位
							wantContains(t, out, "history/2026-02.md：條目 "+id+" 含明確的憑證，任何參數都不能放行，未提供")
							wantLacks(t, out, "期間：", "memory-history", generic)
						default:
							wantLacks(t, out, "含明確的憑證", "無法辨識而未提供")
						}
						out = read("沒有這個詞")
						if got := strings.Contains(out, "條目的狀態無法辨識"); got != (x.state == "狀態寫錯") { // 範圍也無法辨識時只計入缺口的筆數
							t.Errorf("%v：是否列出狀態的缺口為 %v", x, got)
						}
						if got := strings.Contains(out, "另有 1 筆在封存、待確認或歷史索引中相符或不能提供"); got != (allowed == nil && x.state != "狀態與範圍都寫錯" && x.state != "註解損壞") {
							t.Errorf("%v：是否計入不能提供的索引為 %v", x, got)
						}
					}
				}
			}
			// 原文由對話的來源提供，與索引的內容無關。
			visible := []string{readTopic, readLater}
			if talk != "無遮蔽" { // 提到標示詞或標記之後都不提供
				visible = visible[:1]
			}
			for _, text := range []string{readTopic, readLater, readSecret} {
				guess, other := show("memory-history", c.item, text), show("memory-history", c.item, almost(text))
				if shown := slices.Contains(visible, text); shown != strings.Contains(guess, text) || shown == (guess == other) {
					t.Errorf("%s 的原文以 %s 查找：\n%s---- 差一個字\n%s", talk, text, guess, other)
				}
			}
		})
	}
}

// splitHit 分開唯一的正常命中與其他說明。條目之間以空行分隔。沒有命中時多一句說明，不列入比較。
func splitHit(out, id string) (hit, rest string) {
	for block := range strings.SplitSeq(out, "\n\n") {
		if strings.Contains(block, "識別 "+id) {
			hit = strings.TrimSpace(block)
			continue
		}
		for line := range strings.SplitSeq(block, "\n") {
			if line != "" && !strings.Contains(line, "沒有找到") {
				rest += line + "\n"
			}
		}
	}
	return hit, rest
}

// indexEntry 是一筆匯入建立的索引，標題與各欄位由測試指定。
func indexEntry(id int, title, body string, fields map[string]any) string {
	meta := map[string]any{"id": fmt.Sprintf("m-%016x", id), "kind": "history", "scope": []string{"global"}, "status": "active", "index": 2,
		"sources": []string{fmt.Sprintf("claude-chat:%016x", id)}}
	maps.Copy(meta, fields)
	return "## " + title + "\n<!-- munin " + strings.TrimSpace(jsonLine(meta)) + " -->\n" + body + "\n\n"
}

// B17：明確的憑證由兩個相鄰的欄位合起來才成立時，整筆不能提供，任何一個欄位的文字都不參與比對。
func TestCredentialsAcrossFieldsAreWithheld(t *testing.T) {
	const front, back = "FrontPartHq", "BackPartJoinedFieldKq" // 後段夠長，接在開頭之後就是固定格式
	const plain = "- 來源：Claude Code 對話"
	list := func(text string) []string { return []string{text} }
	for name, x := range map[string]struct {
		title, body string
		fields      map[string]any
		topic       bool
	}{
		"本機主題與正文": {generic, back + "\n" + plain, nil, true},
		"標題與正文":   {front + " ghp_", back + "\n" + plain, nil, false},
		"正文與原因":   {"一般", plain + "\n" + front + " ghp_", map[string]any{"reason": back}, false},
		"原因與時間":   {"一般", plain, map[string]any{"reason": front + " ghp_", "time": back}, false},
		"時間與例外":   {"一般", plain, map[string]any{"time": front + " ghp_", "exceptions": list(back)}, false},
		"例外與來源":   {"一般", plain, map[string]any{"exceptions": list(front + " ghp_"), "sources": []string{back, "SOURCE"}}, false},
		"來源與範圍":   {"一般", plain, map[string]any{"sources": []string{"SOURCE", front + " 密碼："}, "scope": []string{"domain:" + back}}, false},
		"兩個例外":    {"一般", plain, map[string]any{"exceptions": []string{front + " ghp_", back}}, false},
		"標示詞與值":   {front + " 密碼：", back + "\n" + plain, nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			c := newChats(t, false)
			words := "NormalOpening"
			if x.topic {
				words = front + " ghp_"
			}
			c.put("one", claudeLines("", said{"user", "2026-02-01", words}, said{"user", "2026-02-01", "Continue"}))
			c.update()
			text := strings.ReplaceAll(indexEntry(0x51, x.title, x.body, x.fields), "SOURCE", c.item)
			if x.fields["sources"] == nil {
				text = strings.Replace(text, fmt.Sprintf("claude-chat:%016x", 0x51), c.item, 1)
			}
			write(t, c.indexFile(), text)
			for _, command := range [][]string{{"memory-search"}, {"memory-search", "--deep"}, {"memory-check"}} {
				for _, part := range []string{front, back} {
					guess, other := munin(t, exitOK, append(command, part)...), munin(t, exitOK, append(command, almost(part))...)
					if guess != other {
						t.Errorf("%v：可由輸出的差異確認 %s：\n%s---- 差一個字\n%s", command, part, guess, other)
					}
					wantLacks(t, guess, front, back)
				}
			}
			wantContains(t, munin(t, exitOK, "memory-search", "--deep", "沒有這個詞"), "history/2026-02.md：條目 m-0000000000000051 含明確的憑證")
		})
	}
}

var continueHint = regexp.MustCompile(`munin (memory-search (?:--deep )?--continue [0-9a-f]{8}:\d+)`)

// B18、A16：不能提供的條目不論多少，都不影響正常命中的內容與續讀，它們的缺口合併成固定的格式。
func TestWithheldEntriesDoNotCrowdOutResults(t *testing.T) {
	const match, id = "ShownMatchZq", "m-0000000000000050"
	kinds := map[string]func(t *testing.T, f readFixture, i int){
		"匯入的索引": func(t *testing.T, f readFixture, i int) {
			f.add(t, "history/2026-02.md", indexEntry(0x100+i, "部署 "+titleToken, "- 來源：Claude Code 對話", nil))
		},
		"一般條目": func(t *testing.T, f readFixture, i int) {
			f.add(t, fmt.Sprintf("decisions/%d.md", i), item(0x100+i, "部署", "decision", `"global"`, "active", "", "正文 "+bodyToken))
		},
		"規則": func(t *testing.T, f readFixture, i int) {
			f.add(t, "RULES.md", item(0x100+i, "部署", "rule", `"global"`, "active", "", "正文 "+bodyToken))
		},
		"紅燈": func(t *testing.T, f readFixture, i int) {
			f.add(t, "lessons/red/x.md", lesson(0x100+i, "red", "部署", `"global"`, "正文 "+bodyToken))
		},
		"範圍無法辨識": func(t *testing.T, f readFixture, i int) {
			f.add(t, "decisions/x.md", item(0x100+i, "部署", "decision", `"unknown:x"`, "active", "", "正文"))
		},
	}
	for name, add := range kinds {
		for size, body := range map[string]string{"短": "- 附註：" + match, "長": "- 附註：" + match + "\n" + strings.Repeat("- 說明一段一般的內容。\n", 80)} {
			t.Run(name+"/"+size, func(t *testing.T) {
				hits, added := map[int]string{}, 0
				f := newReadFixture(t)
				f.add(t, "history/2026-01.md", indexEntry(0x50, "Claude Code 對話 2026-01-01", body, nil))
				for _, n := range []int{0, 1, 4, 30} {
					for ; added < n; added++ {
						add(t, f, added)
					}
					out := munin(t, exitOK, "memory-search", "--deep", match)
					hit, rest := splitHit(out, id)
					if !strings.Contains(hit, match) {
						t.Fatalf("%d 筆：沒有正常命中：\n%s", n, out)
					}
					if hits[n] = hit; hit != hits[0] {
						t.Errorf("%d 筆不能提供的條目改變了正常命中：\n%s----\n%s", n, hit, hits[0])
					}
					// 續讀：短的提供完整版本，長的依提示讀到結尾。
					if size == "短" {
						version := versionID.FindString(hit)
						wantContains(t, munin(t, exitOK, "memory-search", "--deep", "--known", version, match), "1 筆依 --known 略過")
					} else {
						rounds := 0
						for next := out; ; rounds++ {
							m := continueHint.FindStringSubmatch(next)
							if m == nil || rounds > 40 {
								wantContains(t, next, "已到結尾")
								break
							}
							next = munin(t, exitOK, strings.Fields(m[1])...)
						}
						if rounds == 0 {
							t.Error("沒有可用的續讀命令")
						}
					}
					if _, other := splitHit(munin(t, exitOK, "memory-search", "--deep", almost(match)), id); rest != other {
						t.Errorf("%d 筆：除了命中，輸出應相同：\n%s\n---- 差一個字\n%s", n, rest, other)
					}
					gaps := strings.Count(out, "- 缺口：")
					if want := min(n, 1); gaps != want {
						t.Errorf("%d 筆：缺口 %d 行，預期 %d 行：\n%s", n, gaps, want, out)
					}
					if n > 1 && !strings.Contains(out, fmt.Sprintf("%d 筆", n)) {
						t.Errorf("沒有列出 %d 筆：\n%s", n, out)
					}
				}
			})
		}
	}
}

// 含憑證或範圍無法辨識的一般條目，同樣不能由輸出的差異確認其中的文字。可以提供的條目仍查得到。
func TestWithheldEntriesNeverTakePartInMatching(t *testing.T) {
	const title, body = "HiddenTitleWq", "BodySentinelKq"
	for name, x := range map[string]struct{ path, text string }{
		"偏好":     {"PREFERENCES.md", item(0x60, title, "preference", `"global"`, "active", "", body+" "+bodyToken)},
		"規則":     {"RULES.md", item(0x60, title, "rule", `"global"`, "active", "", body+" "+bodyToken)},
		"紅燈":     {"lessons/red/x.md", lesson(0x60, "red", title, `"global"`, body+" "+bodyToken)},
		"橘燈":     {"lessons/orange/x.md", lesson(0x60, "orange", title, `"global"`, body+" "+bodyToken)},
		"封存":     {"archive/x.md", item(0x60, title, "decision", `"global"`, "archived", "", body+" "+bodyToken)},
		"待確認":    {"PREFERENCES.md", item(0x60, title, "preference", `"global"`, "pending", "", body+" "+bodyToken)},
		"狀態寫錯":   {"PREFERENCES.md", item(0x60, title, "preference", `"global"`, "typo", "", body+" "+bodyToken)},
		"手寫":     {"notes.md", "## " + title + "\n" + body + " " + bodyToken + "\n"},
		"手寫的索引":  {"MEMORY.md", "# 索引\n" + title + " " + body + " " + bodyToken + "\n"},
		"範圍無法辨識": {"PREFERENCES.md", item(0x60, title, "preference", `"unknown:x"`, "active", "", body)},
		"範圍與狀態":  {"PREFERENCES.md", item(0x60, title, "preference", `"unknown:x"`, "typo", "", body)},
	} {
		t.Run(name, func(t *testing.T) {
			f := newReadFixture(t)
			if x.path == "MEMORY.md" {
				write(t, filepath.Join(f.library, x.path), "")
			}
			f.add(t, x.path, x.text)
			for _, command := range [][]string{{"memory-search"}, {"memory-search", "--deep"}, {"memory-check"}} {
				for _, text := range []string{title, body, bodyToken} {
					for _, more := range [][]string{nil, {"沒有這個詞"}, {"資料庫"}} {
						args := slices.Concat(command, more)
						guess, other := munin(t, exitOK, append(args, text)...), munin(t, exitOK, append(args, almost(text))...)
						if guess != other {
							t.Errorf("%v：可由輸出的差異確認 %s：\n%s---- 差一個字\n%s", args, text, guess, other)
						}
						wantLacks(t, guess, title, body, bodyToken)
					}
				}
			}
			out := munin(t, exitOK, "memory-search", "--deep", "沒有這個詞")
			if strings.HasPrefix(name, "範圍") {
				wantContains(t, out, "1 筆因專案或適用範圍無法辨識而未提供")
			} else {
				wantContains(t, out, x.path+"：", "含明確的憑證")
			}
			if name == "規則" {
				wantContains(t, munin(t, exitOK, "memory-check", "沒有這個詞"), "RULES.md：條目 m-0000000000000060 含明確的憑證")
			}
			if name == "手寫的索引" {
				wantContains(t, munin(t, exitOK, "memory-read"), "MEMORY.md：有內容含明確的憑證")
			}
		})
	}
}
