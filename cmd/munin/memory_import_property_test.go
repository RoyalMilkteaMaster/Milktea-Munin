package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"milktea-munin/memory"
)

// 匯入來源任意改變之後都要成立的性質，以固定的 seed 產生，失敗時輸出 seed、來源格式與操作序列：
//
//	P1 目前判定遮蔽的內容，不出現在任何輸出、記憶庫與增量紀錄的主題。記憶庫從不包含取自對話的文字。
//	P2 逐次更新的結果，與全新的記憶庫一次讀取目前來源相同，不受歷程與來源順序影響。每一種來源只有一種正確的結果。
//	P3 Keeper 的預檢不寫入任何檔案，而且只在實際執行會寫入或有待分類內容時回報有變動。
//	P4 檔案大小、修改時間、訊息數與最後訊息的位置都相同時，內容的改變仍會被發現。
//	P5 來源沒有完整讀取時不提供內容，並列為未完成。恢復後重新處理。
//
// 狀態 U 沒有遮蔽，P 部分遮蔽，F 整個對話遮蔽。每條序列持續到同一個對話涵蓋全部 27 種連續三個狀態。
// 每一步由相同的初始狀態分別執行預檢、直接執行與強制重算。預期結果由 model 依文件推算，不使用程式的判斷。
// 以 MUNIN_IMPORT_SEED=<整數> 重播或改用其他 seed。
const importSeed = 20260107

func seedOf(t *testing.T) uint64 {
	if text := os.Getenv("MUNIN_IMPORT_SEED"); text != "" {
		seed, err := strconv.ParseUint(text, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		return seed
	}
	return importSeed
}

// allTriples 是包含全部 27 種連續三個狀態的最短序列，由 rng 決定順序。
func allTriples(rng *rand.Rand) string {
	var walk func(path string, used map[string]bool) string
	walk = func(path string, used map[string]bool) string {
		if len(path) == 29 {
			return path
		}
		for _, i := range rng.Perm(3) {
			next := path + "UPF"[i:i+1]
			if triple := next[max(0, len(next)-3):]; len(triple) < 3 || !used[triple] {
				used[triple] = len(triple) == 3
				if found := walk(next, used); found != "" {
					return found
				}
				used[triple] = false
			}
		}
		return ""
	}
	return walk("", map[string]bool{})
}

// tokenPattern 是只出現在合成資料一處的字，長度固定、不含數字與引號，去敏只能由前後文判斷。
var tokenPattern = regexp.MustCompile(`Zq[a-z]{6}`)

type world struct {
	*rand.Rand
	issued int
}

func (w *world) token() string {
	w.issued++
	text := []byte("Zq000000")
	for i, n := 7, w.issued; i > 1; i, n = i-1, n/26 {
		text[i] = byte('a' + n%26)
	}
	return string(text)
}

func (w *world) chance() bool { return w.IntN(2) == 0 }

type spoken struct {
	user, ask bool
	text      string
	mark      bool // 第二行是私鑰的起始標記，因此只有第一行可以提供，之後的訊息都不提供
}

// talk 是一個對話目前的內容，與來源格式無關。
type talk struct {
	id       string
	folder   string
	file     string // 檔名中可任意改變的部分
	head     bool   // 有一筆工具輸出含有私鑰標記，位於第 at 則訊息之前，0 時整個對話遮蔽
	at       int
	titles   []string
	messages []spoken
	still    bool // 大小、修改時間與最後訊息的位置固定
}

func (c talk) clone() talk {
	c.titles, c.messages = slices.Clone(c.titles), slices.Clone(c.messages)
	return c
}

const sensitive = "資料庫密碼 "

// sealAt 是含有私鑰標記的工具輸出在第幾則之前，沒有時為 -1。
func (c talk) sealAt() int {
	switch {
	case !c.head:
		return -1
	case c.still: // 最後一則須在檔尾
		return min(c.at, len(c.messages)-1)
	}
	return min(c.at, len(c.messages))
}

// sealed 表示對話中有任何私鑰標記，之後的內容都不提供。
func (c talk) sealed() bool {
	return c.head || slices.ContainsFunc(c.messages, func(m spoken) bool { return m.mark })
}

// hides 依文件記載的規則推算哪些訊息全部不提供：提到標示詞的一則，以及之後的訊息，直到對方回答完、原本的一方再次發言。
// 私鑰標記之後全部不提供。標記在訊息之內時，那一則只提供標記之前的行。
func (c talk) hides(f chatFormat) (hidden []bool, state byte) {
	all, sealed := c.whole(f), false
	open, answered, asker, count := false, false, false, 0
	for i, m := range c.messages {
		sealed = sealed || i == c.sealAt()
		if answered && m.user == asker {
			open, answered = false, false
		}
		if m.ask {
			open, answered, asker = true, false, m.user
		} else if open && m.user != asker {
			answered = true
		}
		hidden = append(hidden, all || open || sealed)
		if hidden[i] {
			count++
		}
		sealed = sealed || m.mark
	}
	switch {
	case count == len(hidden):
		return hidden, 'F'
	case count > 0 || c.sealed():
		return hidden, 'P'
	}
	return hidden, 'U'
}

type chatFormat struct {
	name, other string // other 是另一份副本使用的來源種類
	titles      bool   // 格式含有標題
	keepsTitles bool   // 改名後，先前的標題仍在檔案中
	path        func(root string, c talk) string
	render      func(c talk, times []string) string
}

// size 大於任何一份合成檔案，固定大小時以此補足。
const size = 1 << 15

func jsonl(path func(string, talk) string, title bool, line func(m spoken, at string) any, start, marker any) func(talk, []string) string {
	return func(c talk, times []string) string {
		text := ""
		if start != nil {
			text = jsonLine(start)
		}
		last := len(c.messages) - 1
		var titles string
		for _, t := range c.titles {
			if title {
				titles += jsonLine(map[string]any{"type": "ai-title", "aiTitle": t})
			}
		}
		for i, m := range c.messages {
			if i == last && c.still {
				text, titles = text+titles, ""
			}
			if i == c.sealAt() {
				text += jsonLine(marker)
			}
			text += jsonLine(line(m, times[i]))
		}
		if c.sealAt() == len(c.messages) {
			text += jsonLine(marker)
		}
		text += titles
		if c.still {
			empty := len(jsonLine(map[string]any{"type": "pad", "pad": ""}))
			text = jsonLine(map[string]any{"type": "pad", "pad": strings.Repeat("x", size-len(text)-empty)}) + text
		}
		return text
	}
}

func inFolder(name string) func(string, talk) string {
	return func(root string, c talk) string {
		return filepath.Join(root, c.folder, fmt.Sprintf(name, c.file)+c.id+".jsonl")
	}
}

func who(user bool, names ...string) string {
	if user {
		return names[0]
	}
	return names[1]
}

var pemLine = "-----BEGIN " + "PRIVATE KEY-----"

func exported(chat func(c talk, times []string) map[string]any) func(talk, []string) string {
	return func(c talk, times []string) string {
		value := chat(c, times)
		text := jsonLine([]any{value})
		if c.still {
			value["pad"] = strings.Repeat("x", size-len(text)-len(`"pad":"",`))
			text = jsonLine([]any{value})
		}
		return text
	}
}

func lastOf(titles []string) string {
	if len(titles) == 0 {
		return ""
	}
	return titles[len(titles)-1]
}

func chatFormats() []chatFormat {
	claude := func(m spoken, at string) any {
		return map[string]any{"type": who(m.user, "user", "assistant"), "timestamp": at, "message": map[string]any{"content": m.text}}
	}
	codex := func(m spoken, at string) any {
		return map[string]any{"type": "response_item", "timestamp": at, "payload": map[string]any{"type": "message", "role": who(m.user, "user", "assistant"),
			"content": []any{map[string]any{"type": who(m.user, "input_text", "output_text"), "text": m.text}}}}
	}
	claudePath, codexPath := inFolder("%.0s"), inFolder("rollout-%s-")
	claudeLog := jsonl(claudePath, true, claude, nil, map[string]any{"type": "user", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "content": pemLine}}}})
	codexLog := jsonl(codexPath, false, codex, map[string]any{"type": "session_meta", "payload": map[string]any{"source": "cli"}},
		map[string]any{"type": "response_item", "payload": map[string]any{"type": "function_call_output", "output": pemLine}})
	exportPath := func(root string, c talk) string { return filepath.Join(root, "conversations"+c.file+".json") }
	claudeExport := exported(func(c talk, times []string) map[string]any {
		messages := []any{}
		for i, m := range c.messages {
			messages = append(messages, map[string]any{"sender": who(m.user, "human", "assistant"), "text": m.text, "created_at": times[i]})
		}
		if at := c.sealAt(); at >= 0 {
			messages = slices.Insert(messages, at, any(map[string]any{"sender": "tool", "content": []any{map[string]any{"type": "tool_result", "text": pemLine}}}))
		}
		return map[string]any{"uuid": c.id, "name": lastOf(c.titles), "chat_messages": messages}
	})
	chatgptExport := exported(func(c talk, times []string) map[string]any {
		nodes, last := map[string]any{"0": map[string]any{"parent": ""}}, "0"
		node := func(role, text string, at time.Time) {
			next := strconv.Itoa(len(nodes))
			nodes[next] = map[string]any{"parent": last, "message": map[string]any{"author": map[string]any{"role": role}, "create_time": float64(at.Unix()),
				"content": map[string]any{"content_type": "text", "parts": []any{text}}}}
			last = next
		}
		for i, m := range c.messages {
			if i == c.sealAt() {
				node("tool", pemLine, time.Unix(0, 0))
			}
			at, _ := time.Parse(time.RFC3339, times[i])
			node(who(m.user, "user", "assistant"), m.text, at)
		}
		if c.sealAt() == len(c.messages) {
			node("tool", pemLine, time.Unix(0, 0))
		}
		return map[string]any{"conversation_id": c.id, "title": lastOf(c.titles), "current_node": last, "mapping": nodes}
	})
	return []chatFormat{
		{"claude-sessions", "orca-claude", true, true, claudePath, claudeLog},
		{"codex-sessions", "orca-codex", false, false, codexPath, codexLog},
		{"orca-claude", "claude-sessions", true, true, claudePath, claudeLog},
		{"orca-codex", "codex-sessions", false, false, codexPath, codexLog},
		{"claude-export", "claude-export", true, false, exportPath, claudeExport},
		{"chatgpt-export", "chatgpt-export", true, false, exportPath, chatgptExport},
	}
}

var lastTime = time.Date(2026, 2, 14, 12, 0, 0, 0, time.UTC)

// times 是各則訊息的時間，間隔 6 小時，都在同一個月之內。
func (c talk) times() (list []string) {
	for i := range c.messages {
		if c.still {
			i -= len(c.messages)
		}
		list = append(list, lastTime.Add(time.Duration(i)*6*time.Hour).Format(time.RFC3339))
	}
	return list
}

// put 以這份內容取代 root 內的檔案。
func (f chatFormat) put(t *testing.T, root string, c *talk) {
	t.Helper()
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if c == nil {
		if strings.HasSuffix(f.name, "-export") { // 仍有其他對話
			f.put(t, root, &talk{id: "unrelated", messages: []spoken{{user: true, text: "無關的對話"}}})
		}
		return
	}
	text, path := f.render(*c, c.times()), f.path(root, *c)
	write(t, path, text)
	if c.still {
		if len(text) != size {
			t.Fatalf("合成檔案應為 %d 位元組，實際 %d", size, len(text))
		}
		if err := os.Chtimes(path, lastTime, lastTime); err != nil {
			t.Fatal(err)
		}
	}
}

// scene 是一條序列目前的狀態。
type scene struct {
	*testing.T
	*world
	format        chatFormat
	home, fresh   string
	pristine      map[string]string // 全新的記憶庫
	roots         [2]string
	swapped       bool
	now           talk
	copied        *talk
	earlier       []talk
	human         string // 使用者修改的索引標題
	full          bool
	failure       string // 這一步無法完整讀取的方式
	content       string // 上一步來源的內容
	skipped       bool   // 上一步最後處理了一項待分類的內容
	known         bool   // 這個對話曾由第一個來源完整讀取
	open          bool   // 上次完整判斷沒有遮蔽，之後也沒有讀到遮蔽
	topic         string // 目前可以顯示的主題中的字
	states        string // 同一個對話連續的有效狀態
	triples       map[string]bool
	steps         []string
	seen, applied map[string]int
	seed          uint64
	path          string
}

func (s *scene) broken(property, format string, args ...any) {
	s.Helper()
	s.Fatalf("違反 %s：%s\n目前的來源：%+v\nseed %d，格式 %s，路徑 %s，操作序列：\n  %s", property, fmt.Sprintf(format, args...), s.copies(), s.seed, s.format.name, s.path, strings.Join(s.steps, "\n  "))
}

func (s *scene) some() int { return s.IntN(len(s.now.messages)) }

// value 是新的字，或沿用某一則訊息的字，讓標題與名稱引用之後可能被遮蔽的內容。
func (s *scene) value() string {
	if s.chance() {
		return tokenPattern.FindString(s.now.messages[s.some()].text)
	}
	return s.token()
}

func (s *scene) say(ask bool) spoken {
	if ask {
		return spoken{user: s.chance(), ask: true, text: "密碼是什麼 " + s.token()}
	}
	return spoken{user: s.chance(), text: "先處理 " + s.token()}
}

func (s *scene) firstAsk() int {
	return slices.IndexFunc(s.now.messages, func(m spoken) bool { return m.ask })
}

// sourceChanges 的每一項回傳是否確實改變了內容。
var sourceChanges = map[string]func(*scene) bool{
	"追加訊息": func(s *scene) bool { s.now.messages = append(s.now.messages, s.say(false)); return true },
	"插入訊息": func(s *scene) bool {
		s.now.messages = slices.Insert(s.now.messages, s.some(), s.say(false))
		return true
	},
	"修改訊息": func(s *scene) bool {
		m := &s.now.messages[s.some()]
		m.text = "改寫後 " + m.text
		return true
	},
	"刪除訊息": func(s *scene) bool {
		i := s.some()
		s.now.messages = slices.Delete(s.now.messages, i, i+1)
		return true
	},
	"截短": func(s *scene) bool {
		s.now.messages = s.now.messages[:1+s.some()]
		return true
	},
	"等長替換": func(s *scene) bool {
		m := &s.now.messages[s.some()]
		m.text = tokenPattern.ReplaceAllString(m.text, s.token())
		return true
	},
	"新增標題": func(s *scene) bool {
		if s.format.titles {
			s.now.titles = append(s.now.titles, "討論 "+s.value())
		}
		return s.format.titles
	},
	"修改標題": func(s *scene) bool {
		if len(s.now.titles) == 0 {
			return false
		}
		s.now.titles[len(s.now.titles)-1] = "改名 " + s.value()
		return true
	},
	"移除標題": func(s *scene) bool { had := len(s.now.titles) > 0; s.now.titles = nil; return had },
	"敏感標題改為一般標題": func(s *scene) bool {
		if !strings.HasPrefix(lastOf(s.now.titles), sensitive) {
			return false
		}
		s.now.titles = append(s.now.titles, "一般 "+s.value())
		return true
	},
	"新增標示詞": func(s *scene) bool {
		s.now.messages = slices.Insert(s.now.messages, s.some(), s.say(true))
		return true
	},
	"移除標示詞": func(s *scene) bool {
		i := s.firstAsk()
		if i >= 0 {
			s.now.messages = slices.Delete(s.now.messages, i, i+1)
		}
		return i >= 0
	},
	"移動標示詞": func(s *scene) bool {
		i := s.firstAsk()
		if i < 0 || len(s.now.messages) < 2 {
			return false
		}
		m := s.now.messages[i]
		s.now.messages = slices.Delete(s.now.messages, i, i+1)
		s.now.messages = slices.Insert(s.now.messages, s.IntN(len(s.now.messages)+1), m)
		return true
	},
	"改變回答": func(s *scene) bool {
		i := s.firstAsk() + 1
		if i == 0 || i == len(s.now.messages) || s.now.messages[i].ask {
			return false
		}
		s.now.messages[i].text, s.now.messages[i].mark = "回答 "+s.token(), false
		return true
	},
	"訊息的第二行加上私鑰標記": func(s *scene) bool {
		m := &s.now.messages[s.some()]
		if !m.mark && !m.ask {
			m.text, m.mark = m.text+"\n"+pemLine, true
		}
		return true
	},
	"移動工具輸出的私鑰標記": func(s *scene) bool {
		s.now.head, s.now.at = true, 1+s.some()
		return true
	},
	"加入標記位置不同的副本": func(s *scene) bool { // 訊息都相同，只有遮蔽的範圍不同
		c := s.now.clone()
		c.messages = c.messages[:1+s.some()]
		c.head, c.at = s.IntN(4) > 0, s.IntN(len(c.messages)+1)
		s.copied = &c
		return true
	},
	"改變資料夾": func(s *scene) bool {
		s.now.folder = "資料夾." + s.value() + ".v"
		return !strings.HasSuffix(s.format.name, "-export")
	},
	"改變檔名": func(s *scene) bool {
		s.now.file = "檔." + s.value()
		return !strings.Contains(s.format.name, "claude-") || strings.HasSuffix(s.format.name, "-export")
	},
	// 換了識別就是另一個對話，先前那一個的來源已不存在，因此內容也全部換新。
	"改變對話識別": func(s *scene) bool {
		if s.applied["改變對話識別"] > 1 { // 每次都會中斷連續的狀態
			return false
		}
		s.now.id = conversation(s.IntN(1e9))
		if strings.HasSuffix(s.format.name, "-export") && s.chance() {
			s.now.id = "對話." + s.token()
		}
		for i := range s.now.messages {
			s.now.messages[i].text = tokenPattern.ReplaceAllString(s.now.messages[i].text, s.token())
		}
		for i := range s.now.titles {
			s.now.titles[i] = tokenPattern.ReplaceAllString(s.now.titles[i], s.token())
		}
		s.now.folder, s.now.file, s.copied, s.earlier, s.human, s.known, s.open, s.states = "x", "", nil, nil, "", false, false, ""
		return true
	},
	"換成較舊的內容作為副本": func(s *scene) bool {
		if len(s.earlier) > 0 {
			old := s.earlier[s.IntN(len(s.earlier))]
			s.copied = &old
		}
		return s.copied != nil
	},
	"加入較短的副本": func(s *scene) bool {
		c := s.now.clone()
		c.messages, c.titles = c.messages[:1+s.some()], c.titles[:min(1, len(c.titles))]
		s.copied = &c
		return true
	},
	"加入較新的副本": func(s *scene) bool {
		c := s.now.clone()
		c.messages = append(c.messages, s.say(s.chance()), s.say(false))
		s.copied = &c
		return true
	},
	"移除副本": func(s *scene) bool { had := s.copied != nil; s.copied = nil; return had },
	"交換來源順序": func(s *scene) bool {
		s.format.put(s.T, s.roots[0], nil) // 上一步可能移除了整個來源，內容稍後寫入
		s.swapped = !s.swapped
		s.allow(s.swapped)
		return true
	},
	"人工標題": func(s *scene) bool {
		e, path := s.index()
		if e == nil {
			return false
		}
		word := s.token()
		s.human, s.seen["人工 "+word] = "人工 "+word, 1
		write(s.T, path, strings.Replace(readFile(s.T, path), "## "+e.Title+"\n<!-- munin {\"id\":\""+e.ID, "## "+s.human+"\n<!-- munin {\"id\":\""+e.ID, 1))
		return true
	},
}

// reach 以最少的修改讓對話成為指定的狀態。
func (s *scene) reach(state byte) {
	c := &s.now
	if _, now := c.hides(s.format); state != 'F' || now != 'F' {
		c.head = c.head && c.at > 0 && state != 'U'
		c.titles = slices.DeleteFunc(c.titles, func(title string) bool { return strings.HasPrefix(title, sensitive) })
		if !s.format.titles {
			c.titles = nil
		}
	}
	for len(c.messages) < 3 {
		c.messages = append(c.messages, s.say(false))
	}
	switch _, now := c.hides(s.format); {
	case state == 'U':
		for i := range c.messages {
			if c.messages[i].ask || c.messages[i].mark {
				c.messages[i] = spoken{user: c.messages[i].user, text: "普通 " + tokenPattern.FindString(c.messages[i].text)}
			}
		}
	case state == 'P' && now == 'U':
		c.messages = slices.Insert(c.messages, 1+s.IntN(len(c.messages)), s.say(true))
	case state == 'P' && now == 'F':
		c.messages = slices.Insert(c.messages, 0, s.say(false))
	case state == 'F' && now != 'F':
		if c.at = 0; !s.format.titles || s.applied["敏感標題改為一般標題"] > 2 && s.chance() {
			c.head = true
		} else {
			c.titles = append(c.titles, sensitive+s.value())
		}
	}
}

func (s *scene) allow(swapped bool) {
	s.Helper()
	for _, m := range regexp.MustCompile(`(?m)^  ([0-9a-f]{8})  `).FindAllStringSubmatch(munin(s.T, exitOK, "memory-import-source"), -1) {
		munin(s.T, exitOK, "memory-import-source", "--remove", m[1])
	}
	formats := []string{s.format.name, s.format.other}
	for i := range 2 {
		if swapped {
			i = 1 - i
		}
		allow(s.T, formats[i], s.roots[i])
	}
}

func (s *scene) use(home string) {
	os.Setenv("HOME", home) // 由 useHome 還原
	os.Setenv("USERPROFILE", home)
}

// rebuild 讓目錄回到先前的內容，包含空資料夾。
func rebuild(t *testing.T, root string, files map[string]string) {
	t.Helper()
	entries, _ := os.ReadDir(root)
	for _, e := range entries { // 保留 root，Windows 不能移除目前的工作目錄
		if err := os.RemoveAll(filepath.Join(root, e.Name())); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range files {
		if strings.HasSuffix(name, "/") {
			if err := os.MkdirAll(filepath.Join(root, name), 0o700); err != nil {
				t.Fatal(err)
			}
		} else {
			write(t, filepath.Join(root, name), content)
		}
	}
}

func (s *scene) itemID() string {
	ai := map[bool]string{true: "claude", false: "codex"}[strings.Contains(s.format.name, "claude")]
	if s.format.name == "chatgpt-export" {
		ai = "chatgpt"
	}
	return chatItem(ai, s.now.id)
}

// index 是目前這個對話在記憶庫中的索引。
func (s *scene) index() (*memory.Entry, string) {
	s.Helper()
	files, _ := filepath.Glob(filepath.Join(s.home, "agents-memory", "history", "*.md"))
	var found *memory.Entry
	var at string
	for _, path := range files {
		for _, e := range memory.ParseDocument([]byte(readFile(s.T, path))).Entries() {
			if slices.Contains(e.Sources, s.itemID()) {
				if found != nil {
					s.broken("P2", "同一個對話有多筆索引")
				}
				found, at = &e, path
			}
		}
	}
	return found, at
}

type result struct {
	entries []string
	places  string
	offered string
	shown   string // 搜尋顯示的標題
	history string
}

var contentCode = regexp.MustCompile(`(@\d+-\d+)/[0-9a-f]+`)

// offeredIn 是輸出中屬於目前對話的待分類項目，內容短碼與金鑰有關，不比較。
func (s *scene) offeredIn(out string) (text string) {
	_, candidates, _ := strings.Cut(out, "\n待分類：")
	for _, part := range strings.Split(candidates, "\n\n") {
		if _, content, _ := strings.Cut(part, "] "); strings.Contains(content, "代號："+s.itemID()+"@") {
			text += contentCode.ReplaceAllString(content, "$1") + "\n"
		}
	}
	return text
}

// shownTitle 是深入搜尋顯示的標題，以項目識別查找，不受標題影響。
func (s *scene) shownTitle() string {
	out := munin(s.T, exitOK, "memory-search", "--deep", s.itemID())
	_, found, _ := strings.Cut(out, "\n\n")
	title, _, _ := strings.Cut(found, "\n")
	return title
}

// newly 以全新的記憶庫讀取目前的來源，來源的順序相反。只帶入已處理的進度。
func (s *scene) newly() result {
	s.Helper()
	seen := ""
	if data, err := os.ReadFile(filepath.Join(s.home, ".munin", "import-record.json")); err == nil {
		var record map[string]struct{ Seen string }
		if err := json.Unmarshal(data, &record); err != nil {
			s.Fatal(err)
		}
		seen = record[s.itemID()].Seen
	}
	s.use(s.fresh)
	defer s.use(s.home)
	rebuild(s.T, s.fresh, s.pristine)
	if seen != "" {
		write(s.T, filepath.Join(s.fresh, ".munin", "import-record.json"), jsonLine(map[string]any{s.itemID(): map[string]string{"seen": seen}}))
	}
	if key, err := os.ReadFile(filepath.Join(s.home, ".munin", "import-key")); err == nil { // 代號才能比較
		write(s.T, filepath.Join(s.fresh, ".munin", "import-key"), string(key))
	}
	s.allow(!s.swapped)
	out := munin(s.T, exitOK, "memory-import")
	return s.result(filepath.Join(s.fresh, "agents-memory"), out)
}

// result 收集與歷程無關的結果，不含隨機的條目識別、來源的順序與累計的數量。
func (s *scene) result(library, out string) result {
	s.Helper()
	r := result{offered: s.offeredIn(out)}
	files, _ := filepath.Glob(filepath.Join(library, "history", "*.md"))
	for _, path := range files {
		for _, e := range memory.ParseDocument([]byte(readFile(s.T, path))).Entries() {
			if slices.Contains(e.Sources, s.itemID()) {
				if s.human != "" { // 全新的記憶庫沒有使用者的標題，另外檢查
					e.Title = ""
				}
				r.entries = append(r.entries, strings.Join([]string{filepath.Base(path), e.Title, e.Body, fmt.Sprint(e.Scope, e.Sources, e.Status)}, "\n"))
			}
		}
	}
	lines := strings.Split(munin(s.T, exitOK, "memory-import", "--hidden"), "\n")
	slices.Sort(lines)
	r.places = strings.Join(lines, "\n")
	r.shown = s.shownTitle()
	for args := []string{"memory-history", s.itemID()}; args != nil; { // 長訊息分成幾次讀完
		page := munin(s.T, exitOK, args...)
		r.history += page
		_, next, _ := strings.Cut(page, "\n續讀：munin ")
		args = strings.Fields(next)
		if next == "" {
			args = nil
		}
	}
	return r
}

// comparable 去除新條目隨機產生的識別，以及紀錄中欄位的順序。
func comparable(files map[string]string) map[string]string {
	same := map[string]string{}
	for name, content := range files {
		var record any
		if strings.HasSuffix(name, "import-record.json") && json.Unmarshal([]byte(content), &record) == nil {
			content = jsonLine(record)
		}
		same[name] = entryID.ReplaceAllString(content, "m-")
	}
	return same
}

// check 由相同的初始狀態分別執行預檢、強制重算與直接執行，最後留下直接執行的結果。
func (s *scene) check(update string) (out string, changed bool) {
	s.Helper()
	before := snapshot(s.T, s.home)
	job := keeperJobs["history-index"]
	changed = checkJob(s.T, "history-index")
	if !sameFiles(before, snapshot(s.T, s.home)) {
		s.broken("P3", "預檢寫入了檔案")
	}
	perform := func() (out string, decisions int) {
		if update == "Keeper" {
			outcome, err := job.Run(s.Context())
			if err != nil {
				s.Fatal(err)
			}
			return "", outcome.Decisions
		}
		out = munin(s.T, exitOK, "memory-import")
		decisions, _ = strconv.Atoi(importLeft.FindStringSubmatch(out)[1])
		return out, decisions
	}
	// 清除略過重算的依據後，結果必須相同。
	record := filepath.Join(s.home, ".munin", "import-record.json")
	var forced map[string]string
	if data, err := os.ReadFile(record); err == nil {
		var items map[string]map[string]any
		if err := json.Unmarshal(data, &items); err != nil {
			s.Fatal(err)
		}
		for _, name := range []string{"done", "stamp"} { // 後者是第 7 輪的欄位名稱
			delete(items[s.itemID()], name)
		}
		write(s.T, record, jsonLine(items))
		perform()
		forced = comparable(snapshot(s.T, s.home))
		rebuild(s.T, s.home, before)
	}
	out, decisions := perform()
	after := snapshot(s.T, s.home)
	if forced != nil && !sameFiles(forced, comparable(after)) {
		s.broken("P4", "強制重算的結果不同：\n%s\n%s", forced[".munin/import-record.json"], after[".munin/import-record.json"])
	}
	if needed := !sameFiles(before, after) || decisions > 0; needed != changed {
		s.broken("P3", "預檢回報 %v，實際寫入 %v，待分類 %d 項", changed, !sameFiles(before, after), decisions)
	}
	if out != "" && sameFiles(libraryOf(before), libraryOf(after)) != strings.Contains(out, "新增或更新 0 個對話") {
		s.broken("P3", "更新記憶庫與輸出不符：\n%s", out)
	}
	return out, changed
}

func sameFiles(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for name, content := range a {
		if other, ok := b[name]; !ok || other != content {
			return false
		}
	}
	return true
}

// expected 是目前的來源應有的結果。
type expected struct {
	state         byte
	shown, hidden []string // 訊息中的字
	topic         string
	period        string // 索引中的期間與則數
	day           string // 第一則的日期
}

// whole 表示整個對話都不提供：標題提到標示詞，或開頭就有私鑰標記。
func (c talk) whole(f chatFormat) bool {
	return c.sealAt() == 0 || slices.ContainsFunc(c.titles, func(title string) bool {
		return strings.HasPrefix(title, sensitive) && (f.keepsTitles || title == lastOf(c.titles))
	})
}

// model 依文件的規則推算結果。採用則數最多的一份，則數相同時依序採用有私鑰標記的、遮蔽的行最多的、最後一則位置較後的，
// 以及內容的摘要較大的一份。這些條件都與檔名、路徑、列舉的順序無關，因此只有一種結果。
func model(f chatFormat, copies ...talk) expected {
	masked := slices.ContainsFunc(copies, func(c talk) bool { _, state := c.hides(f); return state != 'U' })
	latest := slices.MaxFunc(copies, func(a, b talk) int {
		return slices.Compare(a.rank(f), b.rank(f))
	})
	return latest.expect(f, masked, copies)
}

// rank 是決定採用哪一份副本的各項條件，依序比較，都以較大的為準。
func (c talk) rank(f chatFormat) []string {
	number := func(n int) string { return fmt.Sprintf("%020d", n) }
	masked, _ := c.hides(f)
	hidden := 0
	for i, m := range c.messages {
		if masked[i] {
			hidden += 1 + strings.Count(m.text, "\n")
		} else if m.mark {
			hidden++
		}
	}
	text, last := f.render(c, c.times()), c.times()[len(c.messages)-1]
	sum := sha256.Sum256([]byte(text))
	stamp := hex.EncodeToString(sum[:])
	end := last // 匯出檔的位置是時間
	if strings.HasSuffix(f.name, "-export") {
		sum = sha256.Sum256([]byte(strings.TrimSuffix(strings.TrimPrefix(text, "["), "]\n")))
		stamp = hex.EncodeToString(sum[:8])
	} else {
		end = number(strings.LastIndex(text, last) + strings.Index(text[strings.LastIndex(text, last):], "\n"))
	}
	return []string{number(len(c.messages)), strconv.FormatBool(c.sealed()), number(hidden), end, stamp}
}

// expect 是採用 c 時的結果。任何一份整體遮蔽，或有遮蔽而另一份不是它的前段、遮蔽了它提供的內容時，全部不提供。
func (c talk) expect(f chatFormat, masked bool, copies []talk) (want expected) {
	hidden, state := c.hides(f)
	all := false
	for _, other := range copies {
		own, _ := other.hides(f)
		for i, m := range other.messages {
			all = all || masked && (m.text != c.messages[i].text || m.user != c.messages[i].user || own[i] && !hidden[i])
		}
		all = all || other.whole(f) || other.sealed() && (!c.sealed() || slices.Contains(hidden[len(own):], false))
	}
	if want.state = state; all {
		want.state = 'F'
	}
	if !masked {
		want.topic = tokenPattern.FindString(lastOf(c.titles))
	}
	before := true
	for i, m := range c.messages {
		name := tokenPattern.FindString(m.text)
		if all || hidden[i] {
			want.hidden, before = append(want.hidden, name), false
			continue
		}
		if want.shown = append(want.shown, name); want.topic == "" && before && m.user {
			want.topic = name
		}
		before = before && !m.mark
	}
	day := func(text string) string {
		at, _ := time.Parse(time.RFC3339, text)
		return at.Local().Format(time.DateOnly)
	}
	times := c.times()
	want.day = day(times[0])
	want.period = fmt.Sprintf("- 期間：%s 至 %s，%d 則訊息\n", want.day, day(times[len(times)-1]), len(times))
	return want
}

func (s *scene) copies() []talk {
	if s.copied != nil {
		return []talk{s.now, *s.copied}
	}
	return []talk{s.now}
}

// failures 是第一個來源無法完整讀取的方式，回傳仍讀得到的副本。
var failures = map[string]func(s *scene) []talk{
	"毀損": func(s *scene) []talk {
		path := s.format.path(s.roots[0], s.now)
		if text := readFile(s.T, path); strings.HasSuffix(s.format.name, "-export") {
			write(s.T, path, strings.TrimSuffix(text, "]\n"))
		} else {
			write(s.T, path, text+"{毀損\n")
		}
		return s.copies()
	},
	"連結": func(s *scene) []talk {
		path := s.format.path(s.roots[0], s.now)
		if err := os.Rename(path, filepath.Join(s.roots[0], "elsewhere")); err != nil {
			s.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(s.roots[0], "elsewhere"), path); err != nil {
			s.Fatal(err)
		}
		return s.copies()[1:]
	},
	"找不到": func(s *scene) []talk {
		if err := os.RemoveAll(s.roots[0]); err != nil {
			s.Fatal(err)
		}
		return s.copies()[1:]
	},
}

// verify 處理一次目前的來源並檢查所有性質。readable 是無法完整讀取時仍讀得到的副本。
func (s *scene) verify(update string, readable []talk) {
	s.Helper()
	want := model(s.format, s.copies()...)
	var fresh result
	if s.failure == "" {
		fresh = s.newly()
	}
	existing, _ := s.index()
	narrowed, chosen := "", s.IntN(2)
	if s.IntN(4) == 0 && update != "Keeper" { // 只指定其中一個來源時，仍不能由它重新提供另一份副本遮蔽的內容
		id := regexp.MustCompile(`(?m)^  ([0-9a-f]{8})  .*` + regexp.QuoteMeta(s.roots[chosen])).FindStringSubmatch(munin(s.T, exitOK, "memory-import-source"))[1]
		narrowed = munin(s.T, exitOK, "memory-import", "--from", id)
	}
	out, changed := s.check(update)
	content := fmt.Sprint(s.now.id, s.format.render(s.now, s.now.times()))
	if s.copied != nil {
		content += s.format.render(*s.copied, s.copied.times())
	}
	if s.failure == "" && narrowed == "" && content != s.content && !changed {
		s.broken("P3", "來源的內容改變，預檢卻回報沒有變動")
	}
	if s.content = content; s.failure != "" {
		s.content = ""
	}
	texts := map[string]string{"匯入輸出": out, "指定來源的輸出": narrowed, "遮蔽位置": munin(s.T, exitOK, "memory-import", "--hidden")}

	if s.failure != "" {
		want = expected{state: '?', topic: s.topic}
		s.open = s.open && !slices.ContainsFunc(readable, func(c talk) bool { _, state := c.hides(s.format); return state != 'U' || c.whole(s.format) })
		if !s.open {
			want.topic = ""
		}
		texts["原文"] = munin(s.T, exitFailed, "memory-history", s.itemID())
	}
	e, path := s.index()
	if e == nil {
		s.broken("P2", "沒有索引")
	}
	if existing != nil && existing.ID != e.ID {
		s.broken("P2", "索引換了識別")
	}

	title := s.shownTitle()
	texts["深入搜尋"] = title
	var record map[string]struct{ Topic string }
	if err := json.Unmarshal([]byte(readFile(s.T, filepath.Join(s.home, ".munin", "import-record.json"))), &record); err != nil {
		s.Fatal(err)
	}
	texts["紀錄的主題"] = record[s.itemID()].Topic
	if s.failure == "" {
		got := s.result(filepath.Join(s.home, "agents-memory"), out)
		if want.topic != tokenPattern.FindString(record[s.itemID()].Topic) || !strings.Contains(e.Body, want.period) || !slices.Equal(want.shown, tokenPattern.FindAllString(got.history, -1)) {
			s.broken("P2", "主題 %q、索引與原文須與這個結果相同：%+v\n%s\n%s", texts["紀錄的主題"], want, e.Body, got.history)
		}
		if s.human == "" && !strings.HasSuffix(e.Title, " "+want.day) {
			s.broken("P2", "索引的標題應是 %s：%q", want.day, e.Title)
		}
		texts["原文"], texts["索引"] = got.history, strings.Join(got.entries, "\n")
		for name, pair := range map[string][2]string{"索引": {texts["索引"], strings.Join(fresh.entries, "\n")}, "位置": {got.places, fresh.places}, "原文": {got.history, fresh.history}} {
			if pair[0] != pair[1] {
				s.broken("P2", "%s與重新讀取不同：\n目前\n%s\n重新讀取\n%s", name, pair[0], pair[1])
			}
		}
		if out != "" && got.offered != fresh.offered {
			s.broken("P2", "待分類與重新讀取不同：\n目前\n%s\n重新讀取\n%s", got.offered, fresh.offered)
		}
		if s.human == "" && title != fresh.shown {
			s.broken("P2", "主題與重新讀取不同：%q、%q", title, fresh.shown)
		}
		s.open, s.known = want.state == 'U', true
	}

	// 可以出現的字：看得到的訊息與主題。使用者的標題只在記憶庫，沒有未提供的內容時才由搜尋顯示。
	allow := func(topic string, shown ...string) map[string]bool {
		allowed := map[string]bool{topic: true}
		for _, name := range shown {
			allowed[name] = true
		}
		return allowed
	}
	everywhere := allow(want.topic, want.shown...)
	single := everywhere
	if want.state == 'U' { // 沒有任何遮蔽時，指定的來源列出它自己的那一份
		if single = allow(""); chosen < len(s.copies()) {
			c := s.copies()[chosen]
			single = allow(tokenPattern.FindString(lastOf(c.titles)), tokenPattern.FindAllString(fmt.Sprint(c.messages), -1)...)
		}
	}
	for _, name := range want.hidden {
		texts["以 "+name+" 搜尋"] = munin(s.T, exitOK, "memory-search", "--deep", name)
	}
	for where, text := range texts {
		allowed := everywhere
		if where == "指定來源的輸出" {
			allowed = single
		}
		for _, name := range tokenPattern.FindAllString(text, -1) {
			if s.human != "" && strings.Contains(s.human, name) && where == "深入搜尋" && s.open {
				continue
			}
			if !allowed[name] && s.mine(name) || slices.Contains(want.hidden, name) && !allowed[name] {
				s.broken("P1", "%s 含有不提供的 %s：\n%s", where, name, text)
			}
		}
	}
	for name, content := range snapshot(s.T, filepath.Join(s.home, "agents-memory")) {
		for _, found := range tokenPattern.FindAllString(name+content, -1) {
			if s.seen["人工 "+found] == 0 {
				s.broken("P1", "記憶庫的 %s 含有取自對話的 %s", name, found)
			}
		}
	}

	switch {
	case s.human != "" && e.Title != s.human:
		s.broken("人工標題", "應保留 %q，實際為 %q（%s）", s.human, e.Title, path)
	case s.human != "" && s.open && title != s.human:
		s.broken("人工標題", "沒有未提供的內容時應顯示 %q，實際為 %q", s.human, title)
	case (s.human == "" || !s.open) && tokenPattern.FindString(title) != want.topic:
		s.broken("P2", "主題應引用 %q，實際為 %q", want.topic, title)
	}
	s.topic = want.topic
	if unfinished := strings.Contains(munin(s.T, exitOK, "memory-import"), "未完成安全核對：1 項"); unfinished != (s.failure != "") {
		s.broken("P5", "無法完整讀取「%s」，列為未完成 %v", s.failure, unfinished)
	}
	// 完整分析時偶爾處理列出的內容。
	s.skipped = false
	if s.IntN(4) == 0 && s.full && s.failure == "" { // 各條路徑使用的亂數必須相同
		if m := regexp.MustCompile(regexp.QuoteMeta(s.itemID()) + `@\S+`).FindString(munin(s.T, exitOK, "memory-import")); m != "" {
			apply(s.T, exitOK, []string{m}, "--skip")
			s.skipped = true
		}
	}
	if s.states += string(want.state); s.failure != "" {
		s.states = ""
	}
	if n := len(s.states); n >= 3 {
		s.triples[s.states[n-3:]] = true
	}
}

// mine 表示這個字曾用於目前的對話。
func (s *scene) mine(name string) bool { return s.seen[name] == s.seen["對話"] }

func (s *scene) note() {
	if s.seen["識別 "+s.now.id] == 0 {
		s.seen["對話"]++
		s.seen["識別 "+s.now.id] = s.seen["對話"]
	}
	for _, c := range s.copies() {
		for _, name := range tokenPattern.FindAllString(fmt.Sprint(c.titles, c.messages, c.folder, c.file), -1) {
			s.seen[name] = s.seen["對話"]
		}
	}
	for _, name := range tokenPattern.FindAllString(s.human, -1) {
		s.seen[name] = s.seen["對話"]
	}
}

// next 是最快完成一個尚未出現的組合所需的狀態。
func (s *scene) next() byte {
	type path struct{ states, first string }
	recent := s.states[max(0, len(s.states)-2):]
	for queue := []path{{recent, ""}}; ; queue = queue[1:] {
		for _, i := range s.Perm(3) {
			p := path{queue[0].states + "UPF"[i:i+1], queue[0].first}
			if p.first == "" {
				p.first = "UPF"[i : i+1]
			}
			if n := len(p.states); n >= 3 && !s.triples[p.states[n-3:]] {
				return p.first[0]
			}
			queue = append(queue, p)
		}
	}
}

func (s *scene) run(updates []string) {
	s.Helper()
	// 每次選目前適用、次數最少的操作，次數相同時隨機。
	draw := func() string {
		order := slices.Sorted(maps.Keys(sourceChanges))
		s.Shuffle(len(order), func(i, j int) { order[i], order[j] = order[j], order[i] })
		slices.SortStableFunc(order, func(a, b string) int { return s.applied[a] - s.applied[b] })
		for _, name := range order {
			if sourceChanges[name](s) {
				return name
			}
		}
		return ""
	}
	s.now = talk{id: conversation(s.IntN(1e9)), folder: "x", messages: []spoken{s.say(false), s.say(false), s.say(false)}}
	for i := 0; len(s.triples) < 27; i++ {
		if i == 150 {
			s.Fatalf("同一個對話只涵蓋 %d 種連續三個狀態：%v", len(s.triples), slices.Sorted(maps.Keys(s.triples)))
		}
		var done []string
		for i > 0 && len(done) < 3 {
			name := draw()
			done = append(done, name)
			s.applied[name]++
			for len(s.now.messages) < 2 {
				s.now.messages = append(s.now.messages, s.say(false))
			}
		}
		state := s.next()
		s.reach(state)
		if _, got := s.now.hides(s.format); got != state {
			s.Fatalf("產生的狀態是 %c，應為 %c：%+v", got, state, s.now)
		}
		// 另一份副本使整個對話改變狀態時，大多移除它，才能涵蓋所有組合。
		if s.copied != nil && model(s.format, s.copies()...).state != state && s.IntN(3) > 0 {
			s.copied = nil
		}
		if s.now.still = s.IntN(4) > 0; s.now.still && i > 0 && s.earlier != nil && s.earlier[len(s.earlier)-1].still {
			want := len(s.earlier[len(s.earlier)-1].messages)
			for len(s.now.messages) < want {
				s.now.messages = append(s.now.messages, s.say(false))
			}
			for shorter := s.now.clone(); len(s.now.messages) > want; s.now = shorter.clone() {
				shorter.messages = shorter.messages[:len(shorter.messages)-1]
				if _, got := shorter.hides(s.format); got != state {
					break
				}
			}
			if len(s.now.messages) == want {
				s.applied[unchangedMeta]++
			}
		}
		s.note()
		s.format.put(s.T, s.roots[0], &s.now)
		other := s.format
		for _, f := range chatFormats() {
			if f.name == s.format.other {
				other = f
			}
		}
		other.put(s.T, s.roots[1], s.copied)
		var readable []talk
		if s.failure = ""; s.known && s.IntN(8) == 0 {
			s.failure = slices.Sorted(maps.Keys(failures))[s.IntN(len(failures))]
			readable = failures[s.failure](s)
			s.applied[s.failure]++
		}
		update := updates[i%len(updates)]
		s.steps = append(s.steps, fmt.Sprintf("%d %c %s，固定 %v，副本 %v，無法讀取「%s」，%s", i, state, strings.Join(done, "、"), s.now.still, s.copied != nil, s.failure, update))
		s.verify(update, readable)
		s.earlier = append(s.earlier, s.now.clone())
	}
	for i := range 3 { // 沒有變動時不再更新
		before := snapshot(s.T, s.home)
		_, changed := s.check(updates[0])
		after := snapshot(s.T, s.home)
		if i == 0 && s.skipped { // 剛處理完最後一項時，補記一次已全部處理，其他內容都不變
			before = s.nowDone(before, after)
		} else if changed && !s.full {
			s.broken("P3", "沒有變動，預檢卻回報有變動")
		}
		if !sameFiles(before, after) {
			s.broken("P3", "沒有變動仍改寫檔案")
		}
	}
}

// nowDone 是只把這個對話由未完成改為完成的內容。原本就已完成，或改為未完成時不改變。
func (s *scene) nowDone(before, after map[string]string) map[string]string {
	const name = ".munin/import-record.json"
	var old, now map[string]map[string]any
	if err := errors.Join(json.Unmarshal([]byte(before[name]), &old), json.Unmarshal([]byte(after[name]), &now)); err != nil {
		s.Fatal(err)
	}
	if old[s.itemID()]["done"] == nil && now[s.itemID()]["done"] == true {
		old[s.itemID()]["done"] = true
	}
	before[name], after[name] = jsonLine(old), jsonLine(now)
	return before
}

const unchangedMeta = "大小、時間、則數與最後位置都與前一次相同"

func TestImportedHistoryDependsOnlyOnTheCurrentSources(t *testing.T) {
	seed, total, ran := seedOf(t), map[string]int{}, 0
	for n, f := range chatFormats() {
		var same []string // 三條路徑必須使用相同的序列
		for _, updates := range [][]string{{"使用者"}, {"Keeper"}, {"使用者", "Keeper"}} {
			path := strings.Join(updates, "與")
			t.Run(f.name+"/"+path, func(t *testing.T) {
				rng := rand.New(rand.NewPCG(seed, uint64(n)))
				s := newScene(t, f, rng, seed, path, len(updates) > 1) // 交替執行時使用完整分析
				s.run(updates)
				ran++
				var steps []string
				for _, step := range s.steps {
					steps = append(steps, step[:strings.LastIndex(step, "，")])
				}
				if same != nil && !slices.Equal(steps, same) {
					t.Errorf("序列與其他路徑不同：\n%s\n%s", strings.Join(steps, "\n"), strings.Join(same, "\n"))
				}
				same = steps
				for name := range sourceChanges {
					if s.applied[name] < 2 && !(!f.titles && strings.Contains(name, "標題") && name != "人工標題") && name != "改變資料夾" && name != "改變檔名" {
						t.Errorf("「%s」只執行 %d 次", name, s.applied[name])
					}
				}
				if s.applied[unchangedMeta] < 2 {
					t.Errorf("「%s」只執行 %d 次", unchangedMeta, s.applied[unchangedMeta])
				}
				for name, count := range s.applied {
					total[name] += count
				}
			})
		}
	}
	if t.Failed() {
		return
	}
	for name := range sourceChanges {
		if ran == 3*len(chatFormats()) && total[name] < 2*len(chatFormats()) { // 以 -run 只選部分格式時不檢查
			t.Errorf("「%s」只執行 %d 次", name, total[name])
		}
	}
	t.Logf("seed %d，各項操作的次數：%v", seed, total)
}

// page 是一份原生記憶或指定文件目前的內容。
type page struct {
	folder, file, about string
	head                bool // 開頭有私鑰標記
	parts               []spoken
}

type pageFormat struct {
	name  string
	named bool // 資料夾、檔名與說明都由來源決定，整份檔案是一項
}

func (p page) hides(f pageFormat) (hidden []bool, state byte) {
	all := p.head || strings.HasPrefix(p.file, sensitive) || strings.HasPrefix(p.about, sensitive)
	count := 0
	for i, part := range p.parts {
		hidden = append(hidden, all || part.ask || i > 0 && p.parts[i-1].ask)
		if hidden[i] {
			count++
		}
	}
	switch count {
	case 0:
		return hidden, 'U'
	case len(hidden):
		return hidden, 'F'
	}
	return hidden, 'P'
}

// 原生記憶與文件：名稱、說明與遮蔽位置任意改變之後，輸出都不含不提供的內容，待分類項目與全新讀取時相同，扣除已處理的版本。
func TestImportedNotesDependOnlyOnTheCurrentFile(t *testing.T) {
	seed := seedOf(t)
	type run struct {
		pageFormat
		n       int
		updates []string
	}
	var runs []run
	for n, f := range []pageFormat{{"claude-memory", true}, {"codex-memory", false}, {"document", false}} {
		runs = append(runs, run{f, n, []string{"使用者"}}, run{f, n, []string{"Keeper"}}, run{f, n, []string{"使用者", "Keeper"}})
	}
	for _, r := range runs {
		f, n, path := r.pageFormat, r.n, strings.Join(r.updates, "與")
		t.Run(f.name+"/"+path, func(t *testing.T) {
			w := &world{Rand: rand.New(rand.NewPCG(seed, uint64(100+n)))}
			steps, applied := []string{}, map[string]int{}
			broken := func(property, format string, args ...any) {
				t.Helper()
				t.Fatalf("違反 %s：%s\nseed %d，格式 %s，路徑 %s，操作序列：\n  %s", property, fmt.Sprintf(format, args...), seed, f.name, path, strings.Join(steps, "\n  "))
			}
			say := func(ask bool) spoken {
				if ask {
					return spoken{ask: true, text: "密碼 " + w.token()}
				}
				return spoken{text: "先處理 " + w.token()}
			}
			p := page{folder: "x", file: "n", parts: []spoken{say(false), say(false), say(false)}}
			some := func() int { return w.IntN(len(p.parts)) }
			value := func() string { // 名稱與說明引用內容中的字
				if w.chance() {
					return tokenPattern.FindString(p.parts[some()].text)
				}
				return w.token()
			}
			ask := func() int { return slices.IndexFunc(p.parts, func(part spoken) bool { return part.ask }) }
			edits := map[string]func() bool{
				"追加": func() bool { p.parts = append(p.parts, say(false)); return true },
				"插入": func() bool { p.parts = slices.Insert(p.parts, some(), say(false)); return true },
				"刪除": func() bool { i := some(); p.parts = slices.Delete(p.parts, i, i+1); return true },
				"等長替換": func() bool {
					part := &p.parts[some()]
					part.text = tokenPattern.ReplaceAllString(part.text, w.token())
					return true
				},
				"新增標示詞": func() bool { p.parts = slices.Insert(p.parts, some(), say(true)); return true },
				"移除標示詞": func() bool {
					i := ask()
					if i >= 0 {
						p.parts = slices.Delete(p.parts, i, i+1)
					}
					return i >= 0
				},
				"移動標示詞": func() bool {
					i := ask()
					if i >= 0 {
						part := p.parts[i]
						p.parts = slices.Delete(p.parts, i, i+1)
						p.parts = slices.Insert(p.parts, w.IntN(len(p.parts)+1), part)
					}
					return i >= 0
				},
				"改變檔名":  func() bool { p.file = "檔." + value() + ".v"; return f.named },
				"改變資料夾": func() bool { p.folder = "夾." + value() + ".v"; return f.named },
				"改變說明":  func() bool { p.about = "關於 " + value(); return f.named },
			}
			source := t.TempDir()
			place := filepath.Join(source, "notes.md")
			if f.named {
				place = filepath.Join(source, "projects")
			} else if f.name == "codex-memory" {
				place = filepath.Join(source, "memories")
			}
			put := func() {
				path, text := place, ""
				if f.named {
					path = filepath.Join(place, p.folder, "memory", p.file+".md")
					text = "---\nname: " + p.file + "\ndescription: " + p.about + "\n---\n"
					if err := os.RemoveAll(place); err != nil {
						t.Fatal(err)
					}
				} else if f.name == "codex-memory" {
					path = filepath.Join(place, "MEMORY.md")
				}
				if p.head {
					text += pemLine + "\n\n"
				}
				for _, part := range p.parts {
					text += part.text + "\n\n"
				}
				write(t, path, text+strings.Repeat("\n", 1<<11-len(text))) // 大小與修改時間固定
				if at := time.Unix(1767355200, 0); os.Chtimes(path, at, at) != nil {
					t.Fatal("無法設定時間")
				}
			}
			put()
			fresh := filepath.Dir(newMemory(t))
			pristine := snapshot(t, fresh)
			home := filepath.Dir(newMemory(t))
			t.Chdir(home)
			allow(t, f.name, place)
			use := func(home string) { os.Setenv("HOME", home); os.Setenv("USERPROFILE", home) }
			read := func() (refs map[string]string, out string) {
				out, items := waiting(t)
				refs = map[string]string{}
				for i, part := range strings.Split(out, "\n代號：")[1:] {
					content, _, _ := strings.Cut(part, "\n\n")
					refs[items[i][0]] = content
				}
				return refs, out
			}
			job := keeperJobs["native-memory-import"]
			done := map[string]string{} // 已處理的版本
			for i, state := range allTriples(w.Rand) {
				var names []string
				for i > 0 && len(names) < 3 {
					order := slices.Sorted(maps.Keys(edits))
					w.Shuffle(len(order), func(i, j int) { order[i], order[j] = order[j], order[i] })
					slices.SortStableFunc(order, func(a, b string) int { return applied[a] - applied[b] })
					for _, name := range order {
						if edits[name]() {
							names = append(names, name)
							applied[name]++
							break
						}
					}
					for len(p.parts) < 2 {
						p.parts = append(p.parts, say(false))
					}
				}
				// 以最少的修改成為指定的狀態。
				if p.head = false; strings.HasPrefix(p.file, sensitive) {
					p.file = "n." + w.token()
				}
				if strings.HasPrefix(p.about, sensitive) {
					p.about = ""
				}
				switch _, now := p.hides(f); {
				case state == 'U':
					for i := range p.parts {
						if p.parts[i].ask {
							p.parts[i] = say(false)
						}
					}
				case state == 'P' && now == 'U':
					p.parts = append(p.parts, say(true))
				case state == 'P' && now == 'F':
					p.parts = slices.Insert(p.parts, 0, say(false))
				case state == 'F' && now != 'F':
					switch choice := w.IntN(3); {
					case !f.named || choice == 0:
						p.head = true
					case choice == 1:
						p.file = sensitive + value()
					default:
						p.about = sensitive + value()
					}
				}
				hidden, got := p.hides(f)
				if got != byte(state) {
					t.Fatalf("產生的狀態是 %c，應為 %c：%+v", got, state, p)
				}
				steps = append(steps, fmt.Sprintf("%d %c %s", i, state, strings.Join(names, "、")))
				put()
				if f.named && got == 'F' { // 整份檔案是一項，全部不提供也是一個版本
					clear(done)
				}

				rebuild(t, fresh, pristine)
				if key, err := os.ReadFile(filepath.Join(home, ".munin", "import-key")); err == nil {
					write(t, filepath.Join(fresh, ".munin", "import-key"), string(key)) // 代號才能比較
				}
				use(fresh)
				allow(t, f.name, place)
				want, _ := read()
				places := munin(t, exitOK, "memory-import", "--hidden")
				use(home)
				if key, err := os.ReadFile(filepath.Join(home, ".munin", "import-key")); err != nil && got != 'U' || i == 0 {
					// 第一次遮蔽時才產生金鑰，兩邊的代號不同，因此先處理一次再比較。
					_, _ = key, munin(t, exitOK, "memory-import")
					if key, err := os.ReadFile(filepath.Join(home, ".munin", "import-key")); err == nil {
						rebuild(t, fresh, pristine)
						write(t, filepath.Join(fresh, ".munin", "import-key"), string(key))
						use(fresh)
						allow(t, f.name, place)
						want, _ = read()
						places = munin(t, exitOK, "memory-import", "--hidden") // 其中的短碼也由金鑰計算
						use(home)
					}
				}
				before := snapshot(t, home)
				// 清除增量紀錄強制重算時，列出全部的項目，與全新的記憶庫相同。
				if err := os.Remove(filepath.Join(home, ".munin", "import-record.json")); err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
				if forced, _ := read(); !maps.Equal(forced, want) {
					broken("P4", "強制重算的結果不同：\n目前 %v\n重新讀取 %v", forced, want)
				}
				rebuild(t, home, before)
				for ref := range want {
					if id, version, _ := strings.Cut(ref, "@"); done[id] == version {
						delete(want, ref)
					}
				}

				changed, err := job.Check(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				if !sameFiles(before, snapshot(t, home)) {
					broken("P3", "預檢寫入了檔案")
				}
				decisions := 0
				if r.updates[i%len(r.updates)] == "Keeper" {
					outcome, err := job.Run(t.Context())
					if err != nil {
						t.Fatal(err)
					}
					decisions = outcome.Decisions
				} else {
					listed, _ := read()
					decisions = len(listed)
				}
				after := snapshot(t, home)
				if needed := decisions > 0 || !sameFiles(before, after); needed != changed {
					broken("P3", "預檢回報 %v，待分類 %d 項", changed, decisions)
				}
				if !sameFiles(libraryOf(before), libraryOf(after)) {
					broken("P3", "待分類的內容不應寫入記憶庫")
				}
				items, out := read()
				if !maps.Equal(items, want) || decisions != len(want) {
					broken("P2", "待分類與重新讀取不同：\n目前 %v\n重新讀取 %v", items, want)
				}
				listed := munin(t, exitOK, "memory-import", "--hidden")
				if listed != places {
					broken("P2", "遮蔽位置與重新讀取不同：\n%s\n%s", listed, places)
				}
				allowed := map[string]bool{}
				for i, part := range p.parts {
					allowed[tokenPattern.FindString(part.text)] = !hidden[i]
				}
				if got == 'U' {
					allowed[tokenPattern.FindString(p.about)], allowed[tokenPattern.FindString(p.file)] = true, true // frontmatter 的名稱
				}
				for _, name := range tokenPattern.FindAllString(out+listed, -1) {
					if !allowed[name] {
						broken("P1", "含有不提供的 %s：\n%s\n%s", name, out, listed)
					}
				}
				if len(done) == 0 { // 對照組：看得到的內容照常列出
					for i, part := range p.parts {
						if name := tokenPattern.FindString(part.text); !hidden[i] && !strings.Contains(out, name) {
							broken("P2", "沒有列出 %s：\n%s", name, out)
						}
					}
				}
				if w.IntN(3) == 0 {
					for ref := range items {
						apply(t, exitOK, []string{ref}, "--skip")
						id, version, _ := strings.Cut(ref, "@")
						done[id] = version
					}
					if changed, err := job.Check(t.Context()); err != nil || changed {
						broken("P3", "全部處理後仍回報有變動：%v", err)
					}
				}
			}
			for range 2 { // 沒有變動時不再更新
				before := snapshot(t, home)
				if _, err := job.Run(t.Context()); err != nil {
					t.Fatal(err)
				}
				if read(); !sameFiles(before, snapshot(t, home)) {
					broken("P3", "沒有變動仍改寫檔案")
				}
			}
			t.Logf("seed %d，各項操作的次數：%v", seed, applied)
		})
	}
}
