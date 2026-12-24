package main

import (
	"bytes"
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
						if got := strings.Contains(out, "條目的狀態無法辨識"); got != strings.HasPrefix(x.state, "狀態") {
							t.Errorf("%v：是否列出狀態的缺口為 %v", x, got)
						}
						if got := strings.Contains(out, "另有 1 筆匯入的歷史索引不能提供"); got != (allowed == nil && x.state != "註解損壞") {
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
