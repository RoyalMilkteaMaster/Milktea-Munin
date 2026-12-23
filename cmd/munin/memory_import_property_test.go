package main

import (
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
//	P1 目前判定遮蔽的內容，不出現在任何輸出與記憶庫。
//	P2 逐次更新的結果，與全新的記憶庫一次讀取目前來源相同，不受歷程與來源順序影響。
//	P3 Keeper 的預檢不寫入任何檔案，而且只在實際執行會更新或有待分類內容時回報有變動。
//	P4 檔案大小、修改時間、訊息數與最後訊息的位置都相同時，內容的改變仍會被發現。
//
// 狀態 U 沒有遮蔽，P 部分遮蔽，F 整個對話遮蔽。每條序列涵蓋全部 27 種連續三個狀態，共 28 次變動。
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

// token 是只出現在合成資料一處的字，長度固定、不含數字與引號，去敏只能由前後文判斷。
var token = regexp.MustCompile(`Zq[a-z]{6}`)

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
}

// talk 是一個對話目前的內容，與來源格式無關。
type talk struct {
	id       string
	folder   string
	file     string // 檔名中可任意改變的部分
	head     bool   // 最前面的工具輸出含有私鑰標記
	titles   []string
	messages []spoken
	still    bool // 大小、修改時間與最後訊息的位置固定
}

func (c talk) clone() talk {
	c.titles, c.messages = slices.Clone(c.titles), slices.Clone(c.messages)
	return c
}

const sensitive = "資料庫密碼 "

// hides 依文件記載的規則推算哪些訊息不提供：提到標示詞的一則，以及之後的訊息，直到對方回答完、原本的一方再次發言。
func (c talk) hides(f chatFormat) (hidden []bool, state byte) {
	all := c.head
	for i, title := range c.titles {
		all = all || strings.HasPrefix(title, sensitive) && (f.keepsTitles || i == len(c.titles)-1)
	}
	open, answered, asker, count := false, false, false, 0
	for _, m := range c.messages {
		if answered && m.user == asker {
			open, answered = false, false
		}
		if m.ask {
			open, answered, asker = true, false, m.user
		} else if open && m.user != asker {
			answered = true
		}
		hidden = append(hidden, all || open)
		if all || open {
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
		if c.head {
			text += jsonLine(marker)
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
			text += jsonLine(line(m, times[i]))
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
		if c.head {
			messages = append(messages, map[string]any{"sender": "tool", "content": []any{map[string]any{"type": "tool_result", "text": pemLine}}})
		}
		for i, m := range c.messages {
			messages = append(messages, map[string]any{"sender": who(m.user, "human", "assistant"), "text": m.text, "created_at": times[i]})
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
		if c.head {
			node("tool", pemLine, time.Unix(0, 0))
		}
		for i, m := range c.messages {
			at, _ := time.Parse(time.RFC3339, times[i])
			node(who(m.user, "user", "assistant"), m.text, at)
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
	end := time.Date(2026, 2, 1, 12, 0, 0, 0, time.UTC)
	var times []string
	for i := range c.messages {
		at := end.Add(time.Duration(i) * time.Minute)
		if c.still {
			at = end.Add(time.Duration(i-len(c.messages)) * time.Minute)
		}
		times = append(times, at.Format(time.RFC3339))
	}
	text, path := f.render(*c, times), f.path(root, *c)
	write(t, path, text)
	if c.still {
		if len(text) != size {
			t.Fatalf("合成檔案應為 %d 位元組，實際 %d", size, len(text))
		}
		if err := os.Chtimes(path, end, end); err != nil {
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
	masked        bool // 這個對話曾有遮蔽。當時沒有提供的部分已記為處理過，之後不再列為待分類
	steps         []string
	seen, applied map[string]int
	seed          uint64
	path          string
}

func (s *scene) broken(property, format string, args ...any) {
	s.Helper()
	s.Fatalf("違反 %s：%s\nseed %d，格式 %s，路徑 %s，操作序列：\n  %s", property, fmt.Sprintf(format, args...), s.seed, s.format.name, s.path, strings.Join(s.steps, "\n  "))
}

func (s *scene) some() int { return s.IntN(len(s.now.messages)) }

// value 是新的字，或沿用某一則訊息的字，讓標題與名稱引用之後可能被遮蔽的內容。
func (s *scene) value() string {
	if s.chance() {
		return token.FindString(s.now.messages[s.some()].text)
	}
	return s.token()
}

func (s *scene) say(ask bool) spoken {
	if ask {
		return spoken{s.chance(), true, "密碼是什麼 " + s.token()}
	}
	return spoken{s.chance(), false, "先處理 " + s.token()}
}

func (s *scene) firstAsk() int {
	return slices.IndexFunc(s.now.messages, func(m spoken) bool { return m.ask })
}

// changes 的每一項回傳是否確實改變了內容。
var changes = map[string]func(*scene) bool{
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
		m.text = token.ReplaceAllString(m.text, s.token())
		return true
	},
	"新增標題": func(s *scene) bool { s.now.titles = append(s.now.titles, "討論 "+s.value()); return s.format.titles },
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
		s.now.messages[i].text = "回答 " + s.token()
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
		s.now.id = conversation(s.IntN(1e9))
		if strings.HasSuffix(s.format.name, "-export") && s.chance() {
			s.now.id = "對話." + s.token()
		}
		for i := range s.now.messages {
			s.now.messages[i].text = token.ReplaceAllString(s.now.messages[i].text, s.token())
		}
		for i := range s.now.titles {
			s.now.titles[i] = token.ReplaceAllString(s.now.titles[i], s.token())
		}
		s.now.folder, s.now.file, s.copied, s.earlier, s.human, s.masked = "x", "", nil, nil, "", false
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
	"移除副本":   func(s *scene) bool { had := s.copied != nil; s.copied = nil; return had },
	"交換來源順序": func(s *scene) bool { s.swapped = !s.swapped; s.allow(s.swapped); return true },
	"人工標題": func(s *scene) bool {
		e, path := s.index()
		if e == nil {
			return false
		}
		s.human = "人工 " + s.value()
		write(s.T, path, strings.Replace(readFile(s.T, path), "## "+e.Title+"\n<!-- munin {\"id\":\""+e.ID, "## "+s.human+"\n<!-- munin {\"id\":\""+e.ID, 1))
		return true
	},
}

// reach 以最少的修改讓對話成為指定的狀態。
func (s *scene) reach(state byte) {
	c := &s.now
	if _, now := c.hides(s.format); state != 'F' || now != 'F' {
		c.head = false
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
			if c.messages[i].ask {
				c.messages[i] = spoken{c.messages[i].user, false, "普通 " + token.FindString(c.messages[i].text)}
			}
		}
	case state == 'P' && now == 'U':
		c.messages = slices.Insert(c.messages, 1+s.IntN(len(c.messages)), s.say(true))
	case state == 'P' && now == 'F':
		c.messages = slices.Insert(c.messages, 0, s.say(false))
	case state == 'F' && now != 'F':
		if c.head = !s.format.titles || s.applied["敏感標題改為一般標題"] > 2 && s.chance(); !c.head {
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

// restore 讓目錄回到先前的內容。
func restore(t *testing.T, root string, files map[string]string) {
	t.Helper()
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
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

var historyItem = regexp.MustCompile(`munin memory-history ([a-z-]+:[0-9a-f]{16})`)

// index 是目前這個對話在記憶庫中的索引。識別由另一個全新的記憶庫取得。
func (s *scene) index() (*memory.Entry, string) {
	s.Helper()
	id := s.itemID()
	files, _ := filepath.Glob(filepath.Join(s.home, "agents-memory", "history", "*.md"))
	var found *memory.Entry
	var at string
	for _, path := range files {
		for _, e := range memory.ParseDocument([]byte(readFile(s.T, path))).Entries() {
			if slices.Contains(e.Sources, id) {
				if found != nil {
					s.broken("P2", "同一個對話有多筆索引")
				}
				found, at = &e, path
			}
		}
	}
	return found, at
}

var knownItems = map[string]string{}

func (s *scene) itemID() string {
	ai := map[bool]string{true: "claude", false: "codex"}[strings.Contains(s.format.name, "claude")]
	if s.format.name == "chatgpt-export" {
		ai = "chatgpt"
	}
	return ai + "-chat:" + knownItems[s.now.id]
}

type result struct {
	entries []string
	out     string
	history string
}

// newly 以全新的記憶庫讀取目前的來源，來源的順序相反。
func (s *scene) newly() result {
	s.Helper()
	s.use(s.fresh)
	defer s.use(s.home)
	restore(s.T, s.fresh, s.pristine)
	s.allow(!s.swapped)
	out := munin(s.T, exitOK, "memory-import")
	files, _ := filepath.Glob(filepath.Join(s.fresh, "agents-memory", "history", "*.md"))
	for _, path := range files {
		for _, e := range memory.ParseDocument([]byte(readFile(s.T, path))).Entries() {
			if e.Title != "無關的對話" {
				_, knownItems[s.now.id], _ = strings.Cut(historyItem.FindStringSubmatch(e.Body)[1], ":")
			}
		}
	}
	return s.result(filepath.Join(s.fresh, "agents-memory"), out)
}

// result 收集與歷程無關的結果，不含隨機的條目識別、來源的順序與累計的數量。
func (s *scene) result(library, out string) result {
	s.Helper()
	var r result
	files, _ := filepath.Glob(filepath.Join(library, "history", "*.md"))
	for _, path := range files {
		for _, e := range memory.ParseDocument([]byte(readFile(s.T, path))).Entries() {
			if slices.Contains(e.Sources, s.itemID()) {
				r.entries = append(r.entries, strings.Join([]string{filepath.Base(path), e.Title, e.Body, fmt.Sprint(e.Scope, e.Sources, e.Status)}, "\n"))
			}
		}
	}
	lines := strings.Split(munin(s.T, exitOK, "memory-import", "--hidden"), "\n")
	slices.Sort(lines)
	_, candidates, _ := strings.Cut(out, "\n待分類：")
	r.out = strings.Join(lines, "\n")
	for _, part := range strings.Split(candidates, "\n\n") {
		if _, content, _ := strings.Cut(part, "] "); !s.masked && strings.Contains(content, "代號："+s.itemID()+"@") {
			r.out += "\n待分類：" + content
		}
	}
	r.history = munin(s.T, exitOK, "memory-history", s.itemID())
	return r
}

func (s *scene) check(update string) string {
	s.Helper()
	before := snapshot(s.T, s.home)
	job := keeperJobs["history-index"]
	changed, err := job.Check(s.Context())
	if err != nil {
		s.Fatal(err)
	}
	if !sameFiles(before, snapshot(s.T, s.home)) {
		s.broken("P3", "預檢寫入了檔案")
	}
	// 預檢前後逐位元組相同，因此以下的執行是由相同的初始狀態獨立開始，不論預檢的結果都執行。
	out, decisions := "", 0
	if update == "Keeper" {
		outcome, err := job.Run(s.Context())
		if err != nil {
			s.Fatal(err)
		}
		decisions = outcome.Decisions
	} else {
		out = munin(s.T, exitOK, "memory-import")
		decisions, _ = strconv.Atoi(importLeft.FindStringSubmatch(out)[1])
	}
	after := snapshot(s.T, s.home)
	written := !sameFiles(libraryOf(before), libraryOf(after))
	if needed := written || decisions > 0; needed && !changed || changed && !needed && (!s.full || sameFiles(before, after)) {
		s.broken("P3", "預檢回報 %v，實際更新記憶庫 %v，待分類 %d 項", changed, written, decisions)
	}
	if out != "" && written == strings.Contains(out, "新增或更新 0 個對話") {
		s.broken("P3", "更新記憶庫 %v，與輸出不符：\n%s", written, out)
	}
	return out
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

// verify 處理一次目前的來源並檢查所有性質。
func (s *scene) verify(update string) {
	s.Helper()
	fresh := s.newly()
	existing, _ := s.index()
	narrowed, narrow, root := "", s.IntN(4) == 0, s.roots[s.IntN(2)]
	if narrow && update != "Keeper" { // 只指定其中一個來源時，仍不能由它重新提供另一份副本遮蔽的內容
		id := regexp.MustCompile(`(?m)^  ([0-9a-f]{8})  .*` + regexp.QuoteMeta(root)).FindStringSubmatch(munin(s.T, exitOK, "memory-import-source"))[1]
		narrowed = munin(s.T, exitOK, "memory-import", "--from", id)
	}
	out := s.check(update)
	if out == "" {
		out = munin(s.T, exitOK, "memory-import")
	}

	// 可以出現的字：看得到的訊息，以及沒有任何遮蔽時的標題。
	hidden, state := s.now.hides(s.format)
	allowed, forbidden := map[string]bool{}, map[string]bool{}
	read := func(c talk) {
		hidden, _ := c.hides(s.format)
		for i, m := range c.messages {
			if name := token.FindString(m.text); hidden[i] {
				forbidden[name] = true
			} else {
				allowed[name] = true
			}
		}
	}
	read(s.now)
	masked := state != 'U'
	defer func() { s.masked = s.masked || masked }()
	if s.copied != nil {
		read(*s.copied)
		_, other := s.copied.hides(s.format)
		masked = masked || other != 'U'
	}
	if masked {
		s.human = "" // 安全優先
	} else {
		allowed[token.FindString(lastOf(s.now.titles))] = true
		if s.copied != nil {
			allowed[token.FindString(lastOf(s.copied.titles))] = true
		}
	}
	allowed[token.FindString(s.human)] = true

	e, path := s.index()
	if e == nil {
		s.broken("P2", "沒有索引")
	}
	if existing != nil && existing.ID != e.ID {
		s.broken("P2", "索引換了識別")
	}
	got := s.result(filepath.Join(s.home, "agents-memory"), out)
	texts := map[string]string{"匯入輸出": out, "指定來源的輸出": narrowed, "遮蔽位置": got.out, "原文": got.history, "索引": strings.Join(got.entries, "\n"),
		"深入搜尋": munin(s.T, exitOK, "memory-search", "--deep", e.Title)}
	for name, content := range snapshot(s.T, filepath.Join(s.home, "agents-memory")) {
		texts[name] = name + content
	}
	for where, text := range texts {
		for _, name := range token.FindAllString(text, -1) {
			if forbidden[name] || !allowed[name] && s.mine(name) {
				s.broken("P1", "%s 含有不提供的 %s：\n%s", where, name, text)
			}
		}
	}

	// 對照組：沒有遮蔽的內容照常提供。
	if s.copied == nil {
		title := ""
		if state == 'U' {
			title = token.FindString(lastOf(s.now.titles))
		}
		for i, m := range s.now.messages {
			if hidden[i] != !strings.Contains(got.history, token.FindString(m.text)) {
				s.broken("P2", "第 %d 則應遮蔽 %v：\n%s", i+1, hidden[i], got.history)
			}
			if slices.Contains(hidden[:i+1], true) {
				break
			}
			if title == "" && m.user {
				title = token.FindString(m.text)
			}
		}
		for i, m := range s.now.messages {
			if !hidden[i] && !strings.Contains(got.history, token.FindString(m.text)) {
				s.broken("P2", "沒有提供第 %d 則：\n%s", i+1, got.history)
			}
		}
		if s.human == "" && token.FindString(e.Title) != title {
			s.broken("P2", "標題應引用 %q，實際為 %q", title, e.Title)
		}
	}
	if s.human != "" {
		if e.Title != s.human {
			s.broken("人工標題", "沒有遮蔽時應保留 %q，實際為 %q（%s）", s.human, e.Title, path)
		}
		for i := range got.entries {
			lines, want := strings.SplitN(got.entries[i], "\n", 3), strings.SplitN(fresh.entries[i], "\n", 3)
			got.entries[i], fresh.entries[i] = lines[0]+lines[2], want[0]+want[2]
		}
	}
	for name, pair := range map[string][2]string{"索引": {strings.Join(got.entries, "\n"), strings.Join(fresh.entries, "\n")}, "位置與待分類": {got.out, fresh.out}, "原文": {got.history, fresh.history}} {
		if pair[0] != pair[1] {
			s.broken("P2", "%s與重新讀取不同：\n目前\n%s\n重新讀取\n%s", name, pair[0], pair[1])
		}
	}
}

// mine 表示這個字曾用於目前的對話。
func (s *scene) mine(name string) bool { return s.seen[name] == s.seen["對話"] }

func (s *scene) note() {
	if s.seen["識別 "+s.now.id] == 0 {
		s.seen["對話"]++
		s.seen["識別 "+s.now.id] = s.seen["對話"]
	}
	for _, c := range []*talk{&s.now, s.copied} {
		if c != nil {
			for _, name := range token.FindAllString(fmt.Sprint(c.titles, c.messages, c.folder, c.file), -1) {
				s.seen[name] = s.seen["對話"]
			}
		}
	}
	for _, name := range token.FindAllString(s.human, -1) {
		s.seen[name] = s.seen["對話"]
	}
}

func (s *scene) run(states string, updates []string) {
	s.Helper()
	// 每次選目前適用、次數最少的操作，次數相同時隨機。
	draw := func() string {
		order := slices.Sorted(maps.Keys(changes))
		s.Shuffle(len(order), func(i, j int) { order[i], order[j] = order[j], order[i] })
		slices.SortStableFunc(order, func(a, b string) int { return s.applied[a] - s.applied[b] })
		for _, name := range order {
			if changes[name](s) {
				return name
			}
		}
		return ""
	}
	s.now = talk{id: conversation(s.IntN(1e9)), folder: "x", messages: []spoken{s.say(false), s.say(false), s.say(false)}}
	for i := range states {
		var done []string
		for i > 0 && len(done) < 3 {
			name := draw()
			done = append(done, name)
			s.applied[name]++
			for len(s.now.messages) < 2 {
				s.now.messages = append(s.now.messages, s.say(false))
			}
		}
		s.reach(states[i])
		if _, got := s.now.hides(s.format); got != states[i] {
			s.Fatalf("產生的狀態是 %c，應為 %c：%+v", got, states[i], s.now)
		}
		if s.now.still = s.IntN(4) > 0; s.now.still && i > 0 && s.earlier != nil && s.earlier[len(s.earlier)-1].still {
			want := len(s.earlier[len(s.earlier)-1].messages)
			for len(s.now.messages) < want {
				s.now.messages = append(s.now.messages, s.say(false))
			}
			for shorter := s.now.clone(); len(s.now.messages) > want; s.now = shorter.clone() {
				shorter.messages = shorter.messages[:len(shorter.messages)-1]
				if _, got := shorter.hides(s.format); got != states[i] {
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
		update := updates[i%len(updates)]
		s.steps = append(s.steps, fmt.Sprintf("%d %c %s，固定 %v，副本 %v，%s", i, states[i], strings.Join(done, "、"), s.now.still, s.copied != nil, update))
		s.verify(update)
		s.earlier = append(s.earlier, s.now.clone())
	}
	for range 2 { // 沒有變動時不再更新
		before := snapshot(s.T, s.home)
		s.check(updates[0])
		if !sameFiles(before, snapshot(s.T, s.home)) {
			s.broken("P3", "沒有變動仍改寫檔案")
		}
	}
}

const unchangedMeta = "大小、時間、則數與最後位置都與前一次相同"

func TestImportedHistoryDependsOnlyOnTheCurrentSources(t *testing.T) {
	seed, total := seedOf(t), map[string]int{}
	for n, f := range chatFormats() {
		var same []string // 三條路徑必須使用相同的序列
		for _, updates := range [][]string{{"使用者"}, {"Keeper"}, {"使用者", "Keeper"}} {
			path := strings.Join(updates, "與")
			t.Run(f.name+"/"+path, func(t *testing.T) {
				rng := rand.New(rand.NewPCG(seed, uint64(n)))
				s := &scene{T: t, world: &world{Rand: rng}, format: f, seed: seed, path: path, seen: map[string]int{}, applied: map[string]int{}}
				sources := t.TempDir()
				s.roots = [2]string{filepath.Join(sources, "one"), filepath.Join(sources, "two")}
				for _, root := range s.roots {
					f.put(t, root, nil)
				}
				s.full = len(updates) > 1 // 交替執行時使用完整分析
				prepare := func() string {
					home := filepath.Dir(newMemory(t))
					if s.full {
						prefer(t, "history_import=full")
					}
					return home
				}
				s.fresh = prepare()
				s.pristine = snapshot(t, s.fresh)
				s.home = prepare()
				t.Chdir(s.home)
				s.allow(false)
				s.run(allTriples(rng), updates)
				var steps []string
				for _, step := range s.steps {
					steps = append(steps, step[:strings.LastIndex(step, "，")])
				}
				if same != nil && !slices.Equal(steps, same) {
					t.Errorf("序列與其他路徑不同：\n%s\n%s", strings.Join(steps, "\n"), strings.Join(same, "\n"))
				}
				same = steps
				for name := range changes {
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
	for name := range changes {
		if total[name] < 2*len(chatFormats()) {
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
	for n, f := range []pageFormat{{"claude-memory", true}, {"codex-memory", false}, {"document", false}} {
		t.Run(f.name, func(t *testing.T) {
			w := &world{Rand: rand.New(rand.NewPCG(seed, uint64(100+n)))}
			steps, applied := []string{}, map[string]int{}
			broken := func(property, format string, args ...any) {
				t.Helper()
				t.Fatalf("違反 %s：%s\nseed %d，格式 %s，操作序列：\n  %s", property, fmt.Sprintf(format, args...), seed, f.name, strings.Join(steps, "\n  "))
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
					return token.FindString(p.parts[some()].text)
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
					part.text = token.ReplaceAllString(part.text, w.token())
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

				restore(t, fresh, pristine)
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
						restore(t, fresh, pristine)
						write(t, filepath.Join(fresh, ".munin", "import-key"), string(key))
						use(fresh)
						allow(t, f.name, place)
						want, _ = read()
						use(home)
					}
				}
				for ref := range want {
					if id, version, _ := strings.Cut(ref, "@"); done[id] == version {
						delete(want, ref)
					}
				}

				before := snapshot(t, home)
				job := keeperJobs["native-memory-import"]
				changed, err := job.Check(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				if !sameFiles(before, snapshot(t, home)) {
					broken("P3", "預檢寫入了檔案")
				}
				outcome, err := job.Run(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				after := snapshot(t, home)
				if needed := outcome.Decisions > 0 || !sameFiles(before, after); needed != changed {
					broken("P3", "預檢回報 %v，待分類 %d 項", changed, outcome.Decisions)
				}
				if !sameFiles(libraryOf(before), libraryOf(after)) {
					broken("P3", "待分類的內容不應寫入記憶庫")
				}
				items, out := read()
				if !maps.Equal(items, want) || outcome.Decisions != len(want) {
					broken("P2", "待分類與重新讀取不同：\n目前 %v\n重新讀取 %v", items, want)
				}
				listed := munin(t, exitOK, "memory-import", "--hidden")
				if listed != places {
					broken("P2", "遮蔽位置與重新讀取不同：\n%s\n%s", listed, places)
				}
				allowed := map[string]bool{}
				for i, part := range p.parts {
					allowed[token.FindString(part.text)] = !hidden[i]
				}
				if got == 'U' {
					allowed[token.FindString(p.about)], allowed[token.FindString(p.file)] = true, true // frontmatter 的名稱
				}
				for _, name := range token.FindAllString(out+listed, -1) {
					if !allowed[name] {
						broken("P1", "含有不提供的 %s：\n%s\n%s", name, out, listed)
					}
				}
				if len(done) == 0 { // 對照組：看得到的內容照常列出
					for i, part := range p.parts {
						if name := token.FindString(part.text); !hidden[i] && !strings.Contains(out, name) {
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
			t.Logf("seed %d，各項操作的次數：%v", seed, applied)
		})
	}
}
