package memory

import (
	"bufio"
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// sourceItem 是來源中可獨立追溯的一項：一筆原生記憶、文件的一段，或一個對話。
type sourceItem struct {
	id    string // 類型:雜湊，不含路徑與原文，部分內容被遮蔽時另含 mark。對話依平台的對話識別，在各設備相同
	stamp string // 對話全部內容的雜湊，包含不讀取的部分。含有被遮蔽的內容，不直接保存

	title, place string // place 是所在的標題，供使用者辨識
	text         string // 對話以外的正文，已遮蔽
	time         time.Time
	mark         string // 標題或正文有遮蔽時，原文以金鑰計算的摘要。遮蔽後的文字相同也能分辨
	path         string
	line         int          // 正文開始的行，不分行時為 0
	lines        []int        // 屬於這一項的行，包含所在的標題
	hidden       []hideReason // 整份檔案各行遮蔽的原因，同一個檔案的項目共用
	order        int          // 匯出檔中的第幾個對話，其他來源為 0
	masked       bool         // 有任何內容被遮蔽，此時不使用說明整份內容的名稱
	partial      bool         // 對話有一部分不在授權範圍內

	conversation string
	dirs         []string // 工作目錄，不明時為空
	side         bool     // 由另一個對話派出的子代理
	messages     []message
	said         []utterance // 整個對話的每一則，包含授權日期以外的部分，用來比對副本
	keeper       bool        // 由 Keeper 喚醒的維護對話

	redact   redactor
	named    bool   // 對話的標題提到標示詞
	previous string // 前一則的說話者與原文，用來略過重複的紀錄
	turns    int    // 已讀取的訊息數
}

// version 是對話以外的項目目前的版本。被遮蔽的部分改變時，情境可能不同，也算新的版本。
func (i *sourceItem) version() string {
	if i.mark == "" {
		return shortHash(i.text)
	}
	return shortHash(i.text, i.mark)
}

// message 是一則訊息，或長訊息的其中一段。
type message struct {
	user bool
	text string // 已遮蔽
	time time.Time
	pos  int64 // 在來源中的位置，只會增加，用來只處理未提供過的部分
	from int64 // 前一段之後的位置，pos 與它之間沒有其他內容
	more bool  // 接續同一則訊息的前一段
	own  bool  // Munin 自己的輸出

	at     int        // 供使用者尋找原處：對話檔的行號，或匯出檔中的第幾則
	hidden hideReason // 有內容遮蔽的原因
	after  bool       // 先前已有遮蔽的內容，這一則可能引用它
}

// utterance 是一則訊息原文的雜湊，以及有沒有內容被遮蔽。只在讀取期間使用。
type utterance struct {
	sum    string
	hidden bool
}

// sourceReader 讀取一個來源。各格式只負責解析，授權、範圍與去敏由 importScan 處理。
type sourceReader struct {
	source ImportSource
	tag    string
	roots  []string                                  // 已登記專案的位置
	own    func(path string) bool                    // 屬於 Munin 自己的資料
	skip   func(id string, stamp func() string) bool // stamp 讀取全部內容計算摘要，無法讀取時為空字串
	mark   func(raw string) string
	yield  func(sourceItem)
	lost   map[string]bool // 無法完整讀取的對話，空字串表示不知道是哪一個

	unreadable, unknown, outside int // 無法讀取、沒有可辨識的內容，以及不在授權位置內的檔案
}

func shortHash(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	return hex.EncodeToString(sum[:8])
}

// files 列出目錄內的一般檔案，不跟隨連結。
func (r *sourceReader) files(match func(rel string) bool, read func(path, rel string)) error {
	return filepath.WalkDir(realPath(r.source.Path), func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == realPath(r.source.Path) {
				return err
			}
			r.unreadable++
			r.lost[""] = true
			return nil
		}
		if rel, _ := filepath.Rel(realPath(r.source.Path), path); !d.IsDir() && match(filepath.ToSlash(rel)) {
			if !d.Type().IsRegular() {
				r.outside++
				return nil
			}
			read(path, filepath.ToSlash(rel))
		}
		return nil
	})
}

// allowed 確認解開連結後仍在授權的位置內，也不是 Munin 自己的資料。
func (r *sourceReader) allowed(path string) bool {
	ok := contains(r.source.Path, path) && !r.own(path)
	if !ok {
		r.outside++
	}
	return ok
}

func (r *sourceReader) readText(path string) (text string, modified time.Time, ok bool) {
	if !r.allowed(path) {
		return "", time.Time{}, false
	}
	info, err := os.Stat(path)
	if err == nil && info.Mode().IsRegular() {
		data, readErr := os.ReadFile(path)
		if readErr == nil && utf8.Valid(data) {
			return toLF(strings.TrimPrefix(string(data), "\ufeff")), info.ModTime(), true
		}
	}
	r.unreadable++
	return "", time.Time{}, false
}

var (
	frontmatter    = regexp.MustCompile(`(?s)\A---\n(.*?)\n---(?:\n|\z)`)
	originSession  = regexp.MustCompile(`(?m)^\s*originSessionId:\s*["']?([\w-]+)`)
	frontmatterKey = regexp.MustCompile(`(?m)^(name|title|description):\s*["']?(.*?)["']?\s*$`)
	siblingLink    = regexp.MustCompile(`\]\(([^)\s]+\.md)\)`)
	pathSeparators = regexp.MustCompile(`[^A-Za-z0-9]`)
)

// readClaudeMemory 讀取 projects/<專案>/memory/。有 frontmatter 的檔案是一項，其他依段落與清單分項。
func readClaudeMemory(r *sourceReader) error {
	match := func(rel string) bool {
		parts := strings.Split(rel, "/")
		return len(parts) > 2 && parts[1] == "memory" && strings.EqualFold(filepath.Ext(rel), ".md")
	}
	return r.files(match, func(path, rel string) {
		text, modified, ok := r.readText(path)
		if !ok {
			return
		}
		item := sourceItem{path: path, time: modified, dirs: r.projectOfFolder(strings.Split(rel, "/")[0])}
		head := frontmatter.FindString(text)
		if head == "" {
			// 索引只指向同目錄的檔案，內容由那些檔案提供。
			r.notes(item, text, func(note string) bool {
				link := siblingLink.FindStringSubmatch(note)
				if link == nil {
					return false
				}
				_, err := os.Stat(filepath.Join(filepath.Dir(path), filepath.FromSlash(link[1])))
				return err == nil
			})
			return
		}
		if session := originSession.FindStringSubmatch(head); session != nil {
			item.conversation = session[1]
		}
		item.id = r.tag + ":" + shortHash(realPath(path))
		shown, masked := item.redactFile(text)
		if names := namesOf(path, head); len(names) > 1 {
			if item.place = plainText(names[1]); item.masked { // 名稱沒有經過去敏，可能引用被遮蔽的內容
				item.place = Hidden
			}
		}
		for n := range item.hidden {
			item.lines = append(item.lines, n+1)
		}
		if item.text = strings.Trim(masked, blank); item.text != "" {
			if strings.Contains(item.text, Hidden) {
				item.mark = r.mark(shown)
			}
			r.yield(item)
		}
	})
}

// namesOf 是檔名與 frontmatter 中說明整份內容的名稱。
func namesOf(path, head string) []string {
	names := []string{strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))}
	for _, field := range frontmatterKey.FindAllStringSubmatch(head, -1) {
		if field[2] != "" {
			names = append(names, field[2])
		}
	}
	return names
}

// redactFile 去除 frontmatter 與 Munin 的指引區段，並遮蔽整份檔案。兩者的行數都與原文相同。
func (i *sourceItem) redactFile(text string) (shown, masked string) {
	head := frontmatter.FindString(text)
	var r redactor
	r.hideAll(namesOf(i.path, head)...)
	shown = muninSection.ReplaceAllStringFunc(blankOut(head)+text[len(head):], blankOut)
	masked, i.hidden = r.clean(text, shown)
	for n, line := range strings.Split(shown, "\n") {
		if i.hidden[n] != (hideReason{}) {
			i.masked = true
		} else if strings.TrimSpace(line) == "" {
			i.hidden[n].kind = blankLine
		}
	}
	return shown, masked
}

// projectOfFolder 由已登記的專案反推平台的資料夾名稱。名稱本身無法還原路徑，不符時視為不明。
func (r *sourceReader) projectOfFolder(folder string) []string {
	for _, root := range r.roots {
		if pathSeparators.ReplaceAllString(root, "-") == folder {
			return []string{root}
		}
	}
	return nil
}

// readCodexMemory 只讀整理後的 MEMORY.md，其他檔案是它的摘要或整理前的素材。
func readCodexMemory(r *sourceReader) error {
	path := filepath.Join(r.source.Path, "MEMORY.md")
	if _, err := os.Stat(path); err != nil {
		return err
	}
	if text, modified, ok := r.readText(path); ok {
		r.notes(sourceItem{path: path, time: modified}, text, nil)
	}
	return nil
}

func readDocument(r *sourceReader) error {
	info, err := os.Stat(r.source.Path)
	if err != nil {
		return err
	}
	if ext := strings.ToLower(filepath.Ext(r.source.Path)); info.IsDir() || ext != ".md" && ext != ".txt" {
		return errors.New("指定文件須為 .md 或 .txt 檔案")
	}
	if text, modified, ok := r.readText(r.source.Path); ok {
		r.notes(sourceItem{path: r.source.Path, time: modified, dirs: []string{filepath.Dir(realPath(r.source.Path))}}, text, nil)
	}
	return nil
}

var (
	muninSection = regexp.MustCompile(`(?s)` + regexp.QuoteMeta(GuidanceMarker) + `.*?(?:<!-- munin:end -->|\z)`)
	listItem     = regexp.MustCompile(`^(?:[-*+]|\d+[.)])\s+(?:\[[ xX]\]\s+)?`)
	headingLine  = regexp.MustCompile(`^(#{1,6})\s+(.*?)\s*#*\s*$`)
)

// notes 將遮蔽後的 Markdown 依標題、段落與最上層清單分項。識別含所在標題與內容，
// 因此加入或移動其他項目不影響既有項目，相同文字在不同標題下仍是不同情境。
func (r *sourceReader) notes(base sourceItem, text string, ignore func(string) bool) {
	var headings, block, rawHeadings, rawBlock []string // raw 是遮蔽前的原文，只用來計算 mark
	var headingLines, blockLines []int
	shown, masked := base.redactFile(text)
	raw := strings.Split(shown, "\n")
	flush := func() {
		note := strings.Trim(strings.Join(block, "\n"), blank)
		note = note[len(listItem.FindString(note)):]
		original, lines := strings.Join(rawBlock, "\n"), blockLines
		block, rawBlock, blockLines = nil, nil, nil
		if !visible(note) && !strings.Contains(note, Hidden) || visible(note) && ignore != nil && ignore(note) {
			return
		}
		item := base
		item.lines = append(lines, headingLines...)
		item.place, item.text = strings.Join(slices.DeleteFunc(slices.Clone(headings), func(h string) bool { return h == "" }), " > "), note
		id := []string{realPath(base.path), item.place, gist(note)}
		if strings.Contains(item.place+"\n"+note, Hidden) {
			item.mark = r.mark(strings.Join(rawHeadings, "\n") + "\n\n" + gist(original))
			id = append(id, item.mark)
		}
		item.id = r.tag + ":" + shortHash(id...)
		r.yield(item)
	}
	fence := ""
	for n, line := range strings.Split(masked, "\n") {
		if fence == "" {
			indented := strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")
			inList := len(block) > 0 && listItem.MatchString(block[0])
			if h := headingLine.FindStringSubmatch(line); h != nil {
				flush()
				for len(headings) < len(h[1]) {
					headings, rawHeadings, headingLines = append(headings, ""), append(rawHeadings, ""), append(headingLines, 0)
				}
				headings, rawHeadings = append(headings[:len(h[1])-1], h[2]), append(rawHeadings[:len(h[1])-1], strings.TrimSpace(raw[n]))
				headingLines = append(headingLines[:len(h[1])-1], n+1)
				continue
			}
			switch blankLine := strings.TrimSpace(line) == ""; {
			case blankLine && inList: // 清單項目可包含空行後縮排的內容
			case blankLine, listItem.MatchString(line), inList && !indented && strings.TrimSpace(block[len(block)-1]) == "":
				flush()
			}
		}
		fence = nextFence(fence, line)
		if len(block) == 0 {
			base.line = n + 1
		}
		block, rawBlock, blockLines = append(block, line), append(rawBlock, raw[n]), append(blockLines, n+1)
	}
	flush()
}

// gist 是比對重複內容用的文字，不分大小寫、空白與結尾標點。
func gist(text string) string {
	return strings.TrimRight(strings.ReplaceAll(foldText(text), " ", ""), "。.；;")
}

const uuidPattern = `[0-9a-fA-F]{8}(?:-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}`

var (
	claudeSession = regexp.MustCompile(`^[^/]+/(` + uuidPattern + `)\.jsonl$`)
	codexSession  = regexp.MustCompile(`(?:^|/)rollout-[^/]*?(` + uuidPattern + `)\.jsonl$`)
	reminder      = regexp.MustCompile(`(?s)<system-reminder>.*?</system-reminder>`)
	injected      = regexp.MustCompile(`^(?:<[A-Za-z][\w-]*[\s>]|# AGENTS\.md instructions|Caveat: The messages below)`)
)

// sessions 逐一讀取每個對話一檔的 JSONL。平台還在寫入時，最後一行可能不完整，留到下次。
func (r *sourceReader) sessions(name *regexp.Regexp, line func(item *sourceItem, data []byte, add func(message))) error {
	match := func(rel string) bool { return name.MatchString(rel) }
	return r.files(match, func(path, rel string) {
		conversation := name.FindStringSubmatch(rel)[1]
		item := sourceItem{path: path, conversation: conversation, id: r.tag + ":" + shortHash(strings.ToLower(conversation))}
		// 只看大小、修改時間或最後的位置，都會漏掉等長的改寫，因此核對全部內容。
		if r.skip(item.id, func() string { return r.fileStamp(path) }) {
			return
		}
		failed := func() {
			r.unreadable++
			r.lost[item.id] = true
		}
		file, err := os.Open(path)
		if err != nil {
			failed()
			return
		}
		defer file.Close()
		sum := sha256.New() // 摘要取自實際解析的內容，平台同時在寫入時，下次仍會發現
		in, pos := bufio.NewReaderSize(io.TeeReader(file, sum), 1<<16), int64(0)
		for at := 1; ; at++ {
			data, err := in.ReadBytes('\n')
			if err != nil {
				if err != io.EOF {
					failed()
					return
				}
				break
			}
			pos += int64(len(data))
			line(&item, data, func(m message) {
				m.pos, m.at = pos, at
				item.add(m)
			})
			item.seal(data)
		}
		item.stamp = hex.EncodeToString(sum.Sum(nil))
		if len(item.messages) == 0 {
			r.unknown++
		}
		if !item.side {
			item.settle()
			r.yield(item)
		}
	})
}

func (r *sourceReader) fileStamp(path string) string {
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()
	sum := sha256.New()
	if _, err := io.Copy(sum, file); err != nil {
		return ""
	}
	return hex.EncodeToString(sum.Sum(nil))
}

// add 遮蔽並加入一則訊息，略過平台注入的內容。過長時分段，每一段各有位置。
func (i *sourceItem) add(m message) {
	i.turns++
	m.at = cmp.Or(m.at, i.turns)
	raw := toLF(m.text)
	shown := reminder.ReplaceAllStringFunc(raw, blankOut)
	text := strings.Trim(shown, blank)
	if text == "" || m.user && injected.MatchString(text) {
		i.redact.sealed = i.redact.sealed || pemStart.MatchString(normalizeWidth(raw))
		return
	}
	same := strconv.FormatBool(m.user) + raw
	if i.previous == same {
		return // Codex 可能以兩種紀錄保存同一則
	}
	i.previous = same
	i.keeper = i.keeper || m.user && strings.HasPrefix(text, KeeperPrompt)
	m.own = fromMunin(plainText(text))
	m.after = i.redact.asked || i.redact.sealed
	if text, m.hidden = i.redact.say(m.user, m.at, raw, shown); m.hidden != (hideReason{}) {
		i.masked = true
	}
	i.said = append(i.said, utterance{shortHash(same), m.hidden != (hideReason{})})
	parts := split(strings.Trim(text, blank))
	end := m.pos
	for at, part := range parts {
		// 一段文字在檔案中至少占一個位元組，因此這些位置仍在這則訊息之內。
		m.text, m.pos, m.from, m.more = part, end-int64(len(parts)-1-at), i.end()+1, at > 0
		i.messages = append(i.messages, m)
	}
}

// split 將過長的訊息分段，優先在換行處分開。
func split(text string) (parts []string) {
	for utf8.RuneCountInString(text) > maxMessage {
		cut := len(string([]rune(text)[:maxMessage]))
		if line := strings.LastIndex(text[:cut], "\n"); line > cut/2 {
			cut = line + 1
		}
		parts, text = append(parts, strings.TrimRight(text[:cut], "\n")), text[cut:]
	}
	return append(parts, text)
}

// seal 在沒有讀取的部分出現私鑰起始標記時，不再提供這個對話之後的內容，後面的訊息可能引用它。
func (i *sourceItem) seal(raw []byte) {
	i.redact.sealed = i.redact.sealed || bytes.Contains(raw, pemMarker)
}

// follows 表示這一則緊接著前一則。中間有未授權或日期不明的訊息時不算，兩者不能記成連續的範圍。
func (i *sourceItem) follows(at int) bool {
	return at == 0 || i.messages[at].from == i.messages[at-1].pos+1
}

// end 是最後一則訊息的位置。
func (i *sourceItem) end() int64 {
	if len(i.messages) == 0 {
		return 0
	}
	return i.messages[len(i.messages)-1].pos
}

func (i *sourceItem) setTitle(title string) {
	if title != i.title {
		i.title, i.named = title, i.named || SecretWords(title) != "" || SecretWords(plainText(title)) != ""
	}
}

// settle 核對標題與內容。標題提到標示詞時遮蔽整個對話，與檔名相同。
// 平台可能在對話開始後才寫入標題，因此最後才處理。
func (i *sourceItem) settle() {
	if i.named {
		i.hideAll(hiddenTitle)
	}
	i.masked = i.masked || i.redact.sealed
}

// hideAll 不提供整個對話。
func (i *sourceItem) hideAll(kind hideKind) {
	i.masked, i.title = true, ""
	for at := range i.messages {
		i.messages[at].text, i.messages[at].hidden = Hidden, hideReason{kind: kind}
	}
	for at := range i.said {
		i.said[at].hidden = true
	}
}

// startOf 表示 other 是這個對話較新的內容：每一則都相同，而且這裡遮蔽的部分，那裡也都遮蔽。
func (i *sourceItem) startOf(other *sourceItem) bool {
	if len(i.said) > len(other.said) || i.masked && !other.masked {
		return false
	}
	for at, u := range i.said {
		if newer := other.said[at]; u.sum != newer.sum || u.hidden && !newer.hidden {
			return false
		}
	}
	return true
}

// hides 表示較新的 other 遮蔽的每一則，這裡也都遮蔽。
func (i *sourceItem) hides(other *sourceItem) bool {
	for at, u := range i.said {
		if other.said[at].hidden && !u.hidden {
			return false
		}
	}
	return true
}

// decode 解析一行。毀損的一行可能是標題或標示詞，因此這個對話不算完整讀取。欄位的形式不同則只是不需要的紀錄。
func (r *sourceReader) decode(item *sourceItem, data []byte, line any) bool {
	err := json.Unmarshal(data, line)
	var damaged *json.SyntaxError
	if errors.As(err, &damaged) {
		r.lost[item.id] = true
	}
	return err == nil
}

func (i *sourceItem) addDir(dir string) {
	if dir != "" && !slices.Contains(i.dirs, dir) {
		i.dirs = append(i.dirs, dir)
	}
}

func readClaudeSessions(r *sourceReader) error {
	return r.sessions(claudeSession, func(item *sourceItem, data []byte, add func(message)) {
		var line struct {
			Type, Timestamp, CWD          string
			Summary, AITitle, CustomTitle string
			IsMeta, IsSidechain           bool
			IsCompactSummary              bool
			Message                       struct{ Content json.RawMessage }
		}
		if !r.decode(item, data, &line) {
			return
		}
		item.addDir(line.CWD)
		item.setTitle(cmp.Or(line.CustomTitle, line.AITitle, item.title, line.Summary))
		if (line.Type == "user" || line.Type == "assistant") && !line.IsMeta && !line.IsSidechain && !line.IsCompactSummary {
			add(message{user: line.Type == "user", text: contentText(line.Message.Content), time: parseTime(line.Timestamp)})
		}
	})
}

func readCodexSessions(r *sourceReader) error {
	return r.sessions(codexSession, func(item *sourceItem, data []byte, add func(message)) {
		var line struct{ Type, Timestamp string }
		if !r.decode(item, data, &line) {
			return
		}
		var payload struct {
			Payload struct {
				Type, Role, CWD string
				Message         string
				Content, Source json.RawMessage
			}
		}
		switch line.Type {
		case "session_meta", "turn_context", "response_item", "event_msg":
			if json.Unmarshal(data, &payload) != nil {
				return
			}
		}
		p, at := payload.Payload, parseTime(line.Timestamp)
		item.addDir(p.CWD)
		item.side = item.side || line.Type == "session_meta" && bytes.HasPrefix(p.Source, []byte("{"))
		switch {
		case line.Type == "event_msg" && p.Type == "user_message":
			add(message{user: true, text: p.Message, time: at})
		case line.Type == "response_item" && p.Type == "message" && (p.Role == "user" || p.Role == "assistant"):
			add(message{user: p.Role == "user", text: contentText(p.Content), time: at})
		}
	})
}

// contentText 只取文字，不取工具輸出、思考與附件。Munin 命令的結果因此不會匯回。
func contentText(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var blocks []struct{ Type, Text string }
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var parts []string
	for _, b := range blocks {
		if slices.Contains([]string{"text", "input_text", "output_text"}, b.Type) {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func parseTime(text string) time.Time {
	t, _ := time.Parse(time.RFC3339, text)
	return t
}

// export 逐一解析匯出檔的 JSON 陣列，不把整份檔案留在記憶體。沒有改變的對話只解析，不去敏。
// open 填入對話的識別，並回傳讀取內容的函式。無法辨識時為 nil。
func (r *sourceReader) export(open func(raw json.RawMessage, item *sourceItem) (read func())) error {
	paths := []string{r.source.Path}
	if info, err := os.Stat(r.source.Path); err != nil {
		return err
	} else if info.IsDir() {
		if paths, _ = filepath.Glob(filepath.Join(r.source.Path, "conversations*.json")); len(paths) == 0 {
			return errors.New("目錄內沒有 conversations.json")
		}
	}
	for _, path := range paths {
		if !r.allowed(path) {
			continue
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		defer file.Close()
		if magic, _ := bufio.NewReader(file).Peek(2); bytes.Equal(magic, []byte("PK")) {
			return errors.New("匯出檔是 ZIP，請由使用者解壓後指定 conversations.json")
		}
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			return err
		}
		in := json.NewDecoder(file)
		if start, err := in.Token(); err != nil || start != json.Delim('[') {
			return errors.New("內容不是可辨識的匯出格式")
		}
		for order := 1; in.More(); order++ {
			var raw json.RawMessage
			if err := in.Decode(&raw); err != nil {
				return errors.New("匯出檔不完整或格式不符")
			}
			item := sourceItem{path: path, order: order}
			read := open(raw, &item)
			if read == nil {
				r.unknown++
				continue
			}
			item.id = r.tag + ":" + shortHash(strings.ToLower(item.conversation))
			stamp := func() string { return shortHash(string(raw)) }
			if r.skip(item.id, stamp) {
				continue
			}
			item.stamp = stamp()
			if read(); len(item.messages) == 0 {
				r.unknown++
				continue
			}
			// 位置取自訊息時間，重新匯出後仍相同。時間相同或缺少時依序遞增。
			for i := range item.messages {
				m := &item.messages[i]
				if !m.time.IsZero() {
					m.pos = m.time.UnixMilli()
				}
				m.from = 1
				if i > 0 {
					m.from = item.messages[i-1].pos + 1
				}
				m.pos = max(m.pos, m.from)
			}
			item.settle()
			r.yield(item)
		}
	}
	return nil
}

func readClaudeExport(r *sourceReader) error {
	return r.export(func(raw json.RawMessage, item *sourceItem) func() {
		var chat struct {
			UUID, Name string
			Messages   []struct {
				Text, Sender string
				Content      json.RawMessage
				Created      string `json:"created_at"`
			} `json:"chat_messages"`
		}
		if json.Unmarshal(raw, &chat) != nil || chat.UUID == "" {
			return nil
		}
		item.conversation = chat.UUID
		return func() {
			item.setTitle(chat.Name)
			for _, m := range chat.Messages {
				if m.Sender == "human" || m.Sender == "assistant" {
					item.add(message{user: m.Sender == "human", text: cmp.Or(m.Text, contentText(m.Content)), time: parseTime(m.Created)})
				}
				item.seal(m.Content)
			}
		}
	})
}

func readChatGPTExport(r *sourceReader) error {
	type node struct {
		Parent  string
		Message *struct {
			Author  struct{ Role string }
			Created float64 `json:"create_time"`
			Content struct {
				Type  string `json:"content_type"`
				Parts []json.RawMessage
			}
			Metadata struct {
				Hidden bool `json:"is_visually_hidden_from_conversation"`
			}
		}
	}
	return r.export(func(raw json.RawMessage, item *sourceItem) func() {
		var chat struct {
			ID, Title    string
			Conversation string `json:"conversation_id"`
			Current      string `json:"current_node"`
			Mapping      map[string]node
		}
		if json.Unmarshal(raw, &chat) != nil || cmp.Or(chat.Conversation, chat.ID) == "" {
			return nil
		}
		item.conversation = cmp.Or(chat.Conversation, chat.ID)
		return func() {
			item.setTitle(chat.Title)
			var branch []node // 只取目前的分支，由最後一則往回走
			for id := chat.Current; id != "" && len(branch) <= len(chat.Mapping); id = chat.Mapping[id].Parent {
				branch = append(branch, chat.Mapping[id])
			}
			for _, n := range slices.Backward(branch) {
				m := n.Message
				if m == nil {
					continue
				}
				if m.Metadata.Hidden || m.Author.Role != "user" && m.Author.Role != "assistant" || m.Content.Type != "text" && m.Content.Type != "multimodal_text" {
					for _, part := range m.Content.Parts {
						item.seal(part)
					}
					continue
				}
				var parts []string
				for _, part := range m.Content.Parts {
					var text string
					if json.Unmarshal(part, &text) == nil {
						parts = append(parts, text)
					}
				}
				at := time.Time{}
				if m.Created > 0 {
					at = time.UnixMilli(int64(m.Created * 1000))
				}
				item.add(message{user: m.Author.Role == "user", text: strings.Join(parts, "\n"), time: at})
			}
		}
	})
}
