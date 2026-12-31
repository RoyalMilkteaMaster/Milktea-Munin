package memory

import (
	"bufio"
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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
	dates        []string     // 時區資料涵蓋不到的訊息日期，包含不在授權範圍內的，見 zoneYears

	conversation string
	dirs         []string // 工作目錄，不明時為空
	side         bool     // 由另一個對話派出的子代理
	messages     []message
	said         []utterance // 整個對話的每一則，包含授權日期以外的部分，用來比對副本
	keeper       bool        // 由 Keeper 喚醒的維護對話

	redact   redactor
	named    bool      // 對話的標題提到標示詞
	whole    bool      // 遮蔽及於整個對話，不能只比較各則訊息：標題提到標示詞、私鑰標記在所有訊息之前，或有遮蔽而沒有訊息
	previous string    // 前一則的說話者與原文，用來略過重複的紀錄
	turns    int       // 已讀取的訊息數
	broken   string    // 對話沒有完整讀取的原因
	carried  bool      // 標題是摘要，可能描述先前的對話，不能由這個對話的時間得知何時取的
	start    time.Time // 最早的一筆紀錄，包含沒有文字、不讀取的，見 dated
	undated  bool      // 有紀錄的時間不明，可能早於 start
	cut      bool      // 只有檔尾的一則訊息還沒寫完，其他都已讀取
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
	end  int64 // 整則訊息的位置，不受分段影響，只用來比較副本
	own  bool  // Munin 自己的輸出

	at     int        // 供使用者尋找原處：對話檔的行號，或匯出檔中的第幾則
	hidden hideReason // 有內容遮蔽的原因
	after  bool       // 先前已有遮蔽的內容，這一則可能引用它
}

// utterance 是一則訊息原文的雜湊，以及各行有沒有提供，空行一律不算。只在讀取期間使用。
type utterance struct {
	sum   string
	shown []bool
}

// within 表示兩則的原文相同，而且這裡提供的每一行，other 也都提供。
func (u utterance) within(other utterance) bool {
	if u.sum != other.sum {
		return false
	}
	for n, shown := range u.shown {
		if shown && !other.shown[n] {
			return false
		}
	}
	return true
}

// sourceReader 讀取一個來源。各格式只負責解析，授權、範圍與去敏由 importScan 處理。
type sourceReader struct {
	source ImportSource
	tag    string
	roots  []string                                         // 已登記專案的位置
	own    func(path string) bool                           // 屬於 Munin 自己的資料
	skip   func(item *sourceItem, stamp func() string) bool // stamp 讀取全部內容計算摘要，無法讀取時為空字串
	mark   func(raw string) string
	yield  func(sourceItem)

	lost    func(item sourceItem, reason string) // 一個對話無法讀取，沒有 yield。能讀取一部分時由 broken 說明
	missing func(reason string)                  // 可能有不知道是哪些的對話沒有讀到
	strange func(raw json.RawMessage)            // 匯出檔中沒有對話識別的物件

	unreadable, unknown, outside int // 無法讀取、沒有可辨識的內容，以及不在授權位置內的檔案
	subagents                    int // 略過的子代理對話檔
}

func shortHash(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	return hex.EncodeToString(sum[:8])
}

// files 列出目錄內的一般檔案，不跟隨連結。sample 是一個對話檔的名稱，用來判斷讀不到的資料夾會不會有對話，
// 不是對話時為空字串。other 處理名稱符合但不是一般檔案的項目。
func (r *sourceReader) files(match func(rel string) bool, sample string, read, other func(path, rel string)) error {
	root := realPath(r.source.Path)
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil && path == root {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		holds := sample != "" && match(rel+"/"+sample)
		switch {
		case err != nil:
			r.unreadable++
			if holds {
				r.missing("有資料夾無法讀取")
			}
		case match(rel) && d.Type().IsRegular():
			read(path, rel)
		case match(rel) && (!d.IsDir() || sample != ""):
			r.outside++
			other(path, rel)
		case holds && d.Type()&fs.ModeSymlink != 0:
			if info, err := os.Stat(path); err != nil || info.IsDir() {
				r.outside++
				r.missing("有資料夾是連結，沒有讀取")
			}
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
		data, readErr := readRegular(path)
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
	return r.files(match, "", func(path, rel string) {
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
			if item.place = printableText(names[1]); item.masked { // 名稱沒有經過去敏，可能引用被遮蔽的內容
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
	}, func(string, string) {})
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

// noSession 是用來判斷資料夾內會不會有對話檔的名稱，不是任何對話。
const noSession = "rollout-00000000-0000-0000-0000-000000000000.jsonl"

// sessions 逐一讀取每個對話一檔的 JSONL。line 處理一行，需要的內容形式不符時回傳 false。
// kinds 是訊息紀錄的類型，供判斷檔尾沒有寫完的一行。
func (r *sourceReader) sessions(name *regexp.Regexp, sample string, kinds []string, line func(item *sourceItem, data []byte, add func(message)) bool) error {
	match := func(rel string) bool { return name.MatchString(rel) }
	open := func(path, rel string) sourceItem {
		conversation := name.FindStringSubmatch(rel)[1]
		return sourceItem{path: path, conversation: conversation, id: r.chatID(conversation)}
	}
	return r.files(match, sample, func(path, rel string) {
		item := open(path, rel)
		// 只看大小、修改時間或最後的位置，都會漏掉等長的改寫，因此核對全部內容。
		if r.skip(&item, func() string { return r.fileStamp(path) }) {
			return
		}
		failed := func() {
			r.unreadable++
			r.lost(item, "檔案無法讀取")
		}
		file, err := openRegular(path)
		if err != nil {
			failed()
			return
		}
		defer file.Close()
		sum := sha256.New() // 摘要取自實際解析的內容，平台同時在寫入時，下次仍會發現
		in, pos := bufio.NewReaderSize(io.TeeReader(file, sum), 1<<16), int64(0)
		var bad []string // 無法解析的行號
		for at, last := 1, false; !last; at++ {
			data, err := in.ReadBytes('\n')
			if last = err == io.EOF; err != nil && !last {
				failed()
				return
			}
			if last && len(bytes.TrimSpace(data)) == 0 {
				break
			}
			if last && !json.Valid(data) {
				if !item.spare(data) {
					item.fragment(data, kinds)
				}
			} else {
				if pos += int64(len(data)); last {
					pos++ // 平台之後補上換行時，位置不變
				}
				if !line(&item, data, func(m message) {
					m.pos, m.at = pos, at
					item.add(m)
				}) && !item.spare(data) {
					bad = append(bad, strconv.Itoa(at))
				}
			}
			item.seal(data)
		}
		if n := len(bad); n > 5 {
			item.broken = fmt.Sprintf("第 %s 行等 %d 行無法解析或格式不符", strings.Join(bad[:5], "、"), n)
		} else if n > 0 {
			item.broken = fmt.Sprintf("第 %s 行無法解析或格式不符", strings.Join(bad, "、"))
		}
		item.stamp = hex.EncodeToString(sum.Sum(nil))
		if item.side {
			r.subagents++
			return
		}
		if len(item.messages) == 0 {
			r.unknown++
		}
		item.settle()
		r.yield(item)
	}, func(path, rel string) {
		r.lost(open(path, rel), "對話檔是連結或不是一般檔案，沒有讀取")
	})
}

func (r *sourceReader) chatID(conversation string) string {
	return r.tag + ":" + shortHash(strings.ToLower(conversation))
}

var unicodeEscape = regexp.MustCompile(`\\u[0-9a-fA-F]{4}`)

// torn 是沒有寫完的一行中已經寫出的部分。
type torn struct {
	kind     string
	dirs     []string
	attached bool   // 有平台附件的欄位，訊息沒有這個欄位
	cut      bool   // 只是沒寫完，寫出的部分沒有其他錯誤
	at       string // 中斷的欄位
}

func readTorn(data []byte) (t torn) {
	in := json.NewDecoder(bytes.NewReader(data))
	// 不使用 More：讀到結尾時，它會讓接下來的 Token 回傳語法錯誤，與真正的毀損無法分辨。
	var walk func(path string, depth int) (end bool, err error)
	walk = func(path string, depth int) (end bool, err error) {
		t.at = path
		t.attached = t.attached || path == "/attachment"
		token, err := in.Token()
		if err != nil {
			return false, err
		}
		if depth > 100 {
			return false, errors.New("層數過多")
		}
		switch token := token.(type) {
		case json.Delim:
			if token == '}' || token == ']' {
				return true, nil
			}
			for {
				key := any("")
				if token == '{' {
					if key, err = in.Token(); err != nil || key == json.Delim('}') {
						return false, err
					}
				}
				if end, err := walk(path+"/"+strings.ToLower(key.(string)), depth+1); end || err != nil {
					return false, err
				}
				t.at = path
			}
		case string:
			switch path {
			case "/type":
				t.kind = token
			case "/cwd", "/payload/cwd":
				t.dirs = append(t.dirs, token)
			}
		}
		return false, nil
	}
	_, err := walk("", 0)
	t.cut = errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
	return t
}

// spare 處理沒有寫完、而且確定是平台附件或費用的一行。平台中斷後會接著寫下一行，不會補完它。在檔尾而之後補完時，檔案改變會重新讀取。
// 這兩種紀錄完整時也只取時間與工作目錄，因此其他內容仍可判斷。工作目錄只寫到一半時不算。
func (i *sourceItem) spare(data []byte) bool {
	if json.Valid(data) {
		return false
	}
	t := readTorn(bytes.TrimRight(data, "\r\n"))
	if !t.cut || t.at == "/cwd" || t.kind != "attachment" && t.kind != "cost-state" && (t.kind != "" || !t.attached) {
		return false
	}
	i.dated(time.Time{}, false)
	for _, dir := range t.dirs {
		i.addDir(dir)
	}
	return true
}

// fragment 處理檔尾沒有寫完的一行。訊息只會遮蔽它自己與之後的內容，因此確定是訊息、沒有標示詞，
// 工作目錄也沒有只寫到一半時，先前的內容仍可判斷，以 cut 表示。其他情況都不算完整讀取。
func (i *sourceItem) fragment(data []byte, kinds []string) {
	t := readTorn(data)
	text := unicodeEscape.ReplaceAllStringFunc(string(data), func(code string) string {
		c, _ := strconv.ParseUint(code[2:], 16, 32)
		return string(rune(c))
	})
	if !t.cut || !slices.Contains(kinds, t.kind) ||
		SecretWords(text) != "" || SecretWords(printableText(text)) != "" || hasPEM(text) ||
		strings.Count(strings.ToLower(text), "cwd") != len(t.dirs) {
		i.broken = "檔尾有沒寫完的紀錄"
		return
	}
	i.cut = true
	for _, dir := range t.dirs {
		i.addDir(dir)
	}
}

func (r *sourceReader) fileStamp(path string) string {
	file, err := openRegular(path)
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

// dated 記下一筆紀錄的時間，不論它有沒有可以讀取的內容。Codex 沒有標題，它的原生記憶也不標明來源對話，因此不需要。
// 平台依序寫入，因此沒有時間的紀錄不早於前一筆有時間的。
// 之前沒有任何時間，或它是訊息時，無法得知何時產生。
func (i *sourceItem) dated(at time.Time, message bool) {
	if at.IsZero() {
		i.undated = i.undated || message || i.start.IsZero()
	} else if i.start.IsZero() || at.Before(i.start) {
		i.start = at
	}
}

// add 遮蔽並加入一則訊息，略過平台注入的內容。過長時分段，每一段各有位置。
func (i *sourceItem) add(m message) {
	i.turns++
	m.at = cmp.Or(m.at, i.turns)
	raw := toLF(m.text)
	shown := reminder.ReplaceAllStringFunc(raw, blankOut)
	text := strings.Trim(shown, blank)
	if text == "" || m.user && injected.MatchString(text) {
		if hasPEM(raw) {
			i.sealAll()
		}
		return
	}
	same := strconv.FormatBool(m.user) + raw
	if i.previous == same {
		return // Codex 可能以兩種紀錄保存同一則
	}
	i.previous = same
	i.keeper = i.keeper || m.user && strings.HasPrefix(text, KeeperPrompt)
	m.own = fromMunin(printableText(text))
	m.after = i.redact.asked || i.redact.sealed
	text, reasons := i.redact.say(m.user, m.at, raw, shown)
	u := utterance{shortHash(same), make([]bool, len(reasons))}
	for n, line := range strings.Split(text, "\n") {
		if u.shown[n] = reasons[n] == (hideReason{}) && strings.TrimSpace(line) != ""; m.hidden == (hideReason{}) {
			m.hidden = reasons[n]
		}
	}
	i.masked = i.masked || m.hidden != (hideReason{})
	i.said = append(i.said, u)
	parts := split(strings.Trim(text, blank))
	end := m.pos
	for at, part := range parts {
		// 一段文字在檔案中至少占一個位元組，因此這些位置仍在這則訊息之內。
		m.text, m.pos, m.from, m.more, m.end = part, end-int64(len(parts)-1-at), i.end()+1, at > 0, end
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
	if bytes.Contains(raw, pemMarker) {
		i.sealAll()
	}
}

func (i *sourceItem) sealAll() {
	i.redact.sealed, i.whole = true, i.whole || len(i.said) == 0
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

// withheld 是有遮蔽時沒有提供的行數。空行也算，只有原文相同的副本之間才需要比較。
func (i *sourceItem) withheld() (lines int) {
	for _, u := range i.said {
		for _, shown := range u.shown {
			if i.masked && !shown {
				lines++
			}
		}
	}
	return lines
}

func (i *sourceItem) setTitle(title string) {
	if title != i.title {
		i.title, i.named = title, i.named || SecretWords(title) != "" || SecretWords(printableText(title)) != ""
	}
}

// settle 核對標題與內容。標題提到標示詞時遮蔽整個對話，與檔名相同。
// 平台可能在對話開始後才寫入標題，因此最後才處理。
func (i *sourceItem) settle() {
	if i.named {
		i.hideAll(hiddenTitle)
	}
	i.masked = i.masked || i.redact.sealed
	i.whole = i.whole || i.named || i.masked && len(i.said) == 0
}

// hideAll 不提供整個對話。
func (i *sourceItem) hideAll(kind hideKind) {
	i.masked, i.title = true, ""
	for at := range i.messages {
		i.messages[at].text, i.messages[at].hidden = Hidden, hideReason{kind: kind}
	}
	for _, u := range i.said {
		clear(u.shown)
	}
}

// startOf 表示 other 是這個對話較新的內容：每一則都相同，而且這裡遮蔽的每一行，那裡也都遮蔽。
// 這裡已出現私鑰標記時，那裡接下來的內容也須全部遮蔽。
func (i *sourceItem) startOf(other *sourceItem) bool {
	if len(i.said) > len(other.said) || i.masked && !other.masked || i.redact.sealed && (!other.redact.sealed ||
		slices.ContainsFunc(other.said[len(i.said):], func(u utterance) bool { return slices.Contains(u.shown, true) })) {
		return false
	}
	for at, u := range i.said {
		if !other.said[at].within(u) {
			return false
		}
	}
	return true
}

// hides 表示較新的 other 遮蔽的每一行，這裡也都遮蔽。須先以 startOf 確認。
func (i *sourceItem) hides(other *sourceItem) bool {
	for at, u := range i.said {
		if !u.within(other.said[at]) {
			return false
		}
	}
	return true
}

// textOf 取得文字欄位。沒有這個欄位或為 null 時是空字串，形式不符時 ok 為 false。
func textOf(raw json.RawMessage) (text string, ok bool) {
	ok = raw == nil || json.Unmarshal(raw, &text) == nil
	return text, ok
}

func flagOf(raw json.RawMessage) (set, ok bool) {
	ok = raw == nil || json.Unmarshal(raw, &set) == nil
	return set, ok
}

// decodeLine 解析一行。不是物件的紀錄沒有需要的內容，object 為 false。
func decodeLine(data []byte, line any) (object, ok bool) {
	err := json.Unmarshal(data, line)
	var other *json.UnmarshalTypeError
	return err == nil, err == nil || errors.As(err, &other)
}

func (i *sourceItem) addDir(dir string) {
	if dir != "" && !slices.Contains(i.dirs, dir) {
		i.dirs = append(i.dirs, dir)
	}
}

func readClaudeSessions(r *sourceReader) error {
	return r.sessions(claudeSession, strings.TrimPrefix(noSession, "rollout-"), []string{"user", "assistant"}, func(item *sourceItem, data []byte, add func(message)) bool {
		var line struct{ Type, Timestamp, CWD, Summary, AITitle, CustomTitle, IsMeta, IsSidechain, IsCompactSummary, Message, Snapshot json.RawMessage }
		if object, ok := decodeLine(data, &line); !object {
			return ok
		}
		kind, ok := textOf(line.Type)
		dir, dirOK := textOf(line.CWD)
		if !ok || !dirOK {
			return false
		}
		item.addDir(dir)
		at, atOK := textOf(line.Timestamp)
		if kind == "file-history-snapshot" && at == "" { // 時間在快照內
			var snapshot struct{ Timestamp string }
			_ = json.Unmarshal(line.Snapshot, &snapshot)
			at = snapshot.Timestamp
		}
		if when := parseTime(at); kind != "permission-mode" || !when.IsZero() { // 權限模式沒有時間，也沒有對話的內容
			item.dated(when, kind == "user" || kind == "assistant")
		}
		if kind == "user" || kind == "assistant" {
			for _, raw := range []json.RawMessage{line.IsMeta, line.IsSidechain, line.IsCompactSummary} {
				if skip, ok := flagOf(raw); skip || !ok {
					return ok
				}
			}
			var body struct{ Content json.RawMessage }
			if !atOK || json.Unmarshal(line.Message, &body) != nil || body.Content == nil {
				return false
			}
			text, ok := contentText(body.Content)
			if ok {
				add(message{user: kind == "user", text: text, time: parseTime(at)})
			}
			return ok
		}
		custom, customOK := textOf(line.CustomTitle)
		generated, generatedOK := textOf(line.AITitle)
		summary, summaryOK := textOf(line.Summary)
		if title := cmp.Or(custom, generated, item.title, summary); title != item.title {
			item.carried = custom+generated == ""
			item.setTitle(title)
		}
		return customOK && generatedOK && summaryOK || !slices.Contains([]string{"custom-title", "ai-title", "summary"}, kind)
	})
}

func readCodexSessions(r *sourceReader) error {
	return r.sessions(codexSession, noSession, []string{"response_item", "event_msg"}, func(item *sourceItem, data []byte, add func(message)) bool {
		var line struct{ Type, Timestamp, Payload json.RawMessage }
		if object, ok := decodeLine(data, &line); !object {
			return ok
		}
		kind, ok := textOf(line.Type)
		if !ok || !slices.Contains([]string{"session_meta", "turn_context", "response_item", "event_msg"}, kind) {
			return ok
		}
		var p struct{ Type, Role, CWD, Message, Content, Source json.RawMessage }
		if line.Payload == nil || json.Unmarshal(line.Payload, &p) != nil {
			return false
		}
		dir, dirOK := textOf(p.CWD)
		form, formOK := textOf(p.Type)
		at, atOK := textOf(line.Timestamp)
		if !dirOK || !formOK || !atOK {
			return false
		}
		item.addDir(dir)
		item.side = item.side || kind == "session_meta" && bytes.HasPrefix(p.Source, []byte("{"))
		switch {
		case kind == "event_msg" && form == "user_message":
			text, ok := textOf(p.Message)
			if ok = ok && p.Message != nil; ok {
				add(message{user: true, text: text, time: parseTime(at)})
			}
			return ok
		case kind == "response_item" && form == "message":
			role, ok := textOf(p.Role)
			if !ok || role != "user" && role != "assistant" {
				return ok
			}
			text, ok := contentText(p.Content)
			if ok = ok && p.Content != nil; ok {
				add(message{user: role == "user", text: text, time: parseTime(at)})
			}
			return ok
		}
		return true
	})
}

// contentText 只取文字，不取工具輸出、思考與附件。Munin 命令的結果因此不會匯回。文字的形式不符時 ok 為 false。
func contentText(raw json.RawMessage) (text string, ok bool) {
	if text, ok := textOf(raw); ok {
		return text, true
	}
	var blocks []struct {
		Type string
		Text json.RawMessage
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return "", false
	}
	var parts []string
	for _, b := range blocks {
		if slices.Contains([]string{"text", "input_text", "output_text"}, b.Type) {
			part, ok := textOf(b.Text)
			if !ok {
				return "", false
			}
			parts = append(parts, part)
		}
	}
	return strings.Join(parts, "\n"), true
}

func parseTime(text string) time.Time {
	t, _ := time.Parse(time.RFC3339, text)
	return t
}

// exportStart 是匯出檔位置的起點。對話檔的位置是位元組數，兩種格式的範圍因此不會重疊。
const exportStart = 1_000_000_000_000

// export 逐一解析匯出檔的 JSON 陣列，不把整份檔案留在記憶體。沒有改變的對話只解析，不去敏。
// open 填入對話的識別，並回傳讀取內容的函式，內容形式不符時它回傳 false。無法辨識時為 nil。
// 一個檔案無法讀完時仍讀取其他檔案。
func (r *sourceReader) export(open func(raw json.RawMessage, item *sourceItem) (read func() bool)) error {
	paths := []string{r.source.Path}
	if info, err := os.Stat(r.source.Path); err != nil {
		return err
	} else if info.IsDir() {
		if paths, _ = filepath.Glob(filepath.Join(r.source.Path, "conversations*.json")); len(paths) == 0 {
			return errors.New("目錄內沒有 conversations.json")
		}
		paths = slices.DeleteFunc(paths, func(path string) bool {
			info, err := os.Lstat(path)
			linked := err != nil || !info.Mode().IsRegular()
			if linked {
				r.outside++
				r.missing("匯出檔是連結或不是一般檔案，沒有讀取")
			}
			return linked
		})
	}
	for _, path := range paths {
		if err := r.exportFile(path, open); err != nil {
			reason := err.Error()
			if errors.As(err, new(*fs.PathError)) {
				reason = "無法讀取"
			}
			r.missing(reason)
		}
	}
	return nil
}

func (r *sourceReader) exportFile(path string, open func(raw json.RawMessage, item *sourceItem) (read func() bool)) error {
	if !r.allowed(path) {
		return errors.New("匯出檔不在授權的位置內")
	}
	file, err := openRegular(path)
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
	incomplete := errors.New("匯出檔不完整或格式不符")
	for order := 1; in.More(); order++ {
		var raw json.RawMessage
		if err := in.Decode(&raw); err != nil {
			return incomplete
		}
		item := sourceItem{path: path, order: order}
		read := open(raw, &item)
		if read == nil {
			r.unknown++
			r.strange(raw)
			continue
		}
		item.id = r.chatID(item.conversation)
		stamp := func() string { return shortHash(string(raw)) }
		if r.skip(&item, stamp) {
			continue
		}
		if item.stamp = stamp(); !read() {
			item.broken = "有格式不符的內容"
		}
		if len(item.messages) == 0 {
			r.unknown++
		}
		// 位置取自訊息時間，重新匯出後仍相同。時間相同或缺少時依序遞增。
		for i := range item.messages {
			m := &item.messages[i]
			if !m.time.IsZero() {
				m.pos = m.time.UnixMilli()
				m.end = m.pos
			}
			m.from = exportStart
			if i > 0 {
				m.from = item.messages[i-1].pos + 1
				m.end = max(m.end, item.messages[i-1].end)
			}
			m.pos = max(m.pos, m.from)
		}
		item.settle()
		r.yield(item)
	}
	if end, err := in.Token(); err != nil || end != json.Delim(']') {
		return incomplete
	}
	if _, err := in.Token(); err != io.EOF {
		return incomplete
	}
	return nil
}

func readClaudeExport(r *sourceReader) error {
	return r.export(func(raw json.RawMessage, item *sourceItem) func() bool {
		var chat struct{ UUID json.RawMessage }
		_, _ = decodeLine(raw, &chat)
		if item.conversation, _ = textOf(chat.UUID); item.conversation == "" {
			return nil
		}
		return func() bool {
			var chat struct {
				Name     string
				Created  string            `json:"created_at"`
				Messages []json.RawMessage `json:"chat_messages"`
			}
			if json.Unmarshal(raw, &chat) != nil || chat.Messages == nil {
				item.seal(raw)
				return false
			}
			item.setTitle(chat.Name)
			if at := parseTime(chat.Created); !at.IsZero() {
				item.dated(at, false)
			}
			ok := true
			for _, raw := range chat.Messages {
				var m struct {
					Text, Content json.RawMessage
					Sender        string
					Created       string `json:"created_at"`
				}
				text, textOK := "", json.Unmarshal(raw, &m) == nil
				item.dated(parseTime(m.Created), true)
				if textOK && (m.Sender == "human" || m.Sender == "assistant") {
					if text, textOK = textOf(m.Text); textOK && text == "" {
						text, textOK = contentText(m.Content)
						textOK = textOK && (m.Text != nil || m.Content != nil)
					}
					if textOK {
						item.add(message{user: m.Sender == "human", text: text, time: parseTime(m.Created)})
					}
				}
				ok = ok && textOK
				item.seal(m.Content)
			}
			return ok
		}
	})
}

func readChatGPTExport(r *sourceReader) error {
	type body struct {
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
	return r.export(func(raw json.RawMessage, item *sourceItem) func() bool {
		var chat struct {
			ID           json.RawMessage
			Conversation json.RawMessage `json:"conversation_id"`
		}
		_, _ = decodeLine(raw, &chat)
		id, ok := textOf(chat.ID)
		conversation, conversationOK := textOf(chat.Conversation)
		if item.conversation = cmp.Or(conversation, id); !ok || !conversationOK || item.conversation == "" {
			return nil
		}
		return func() bool {
			var chat struct {
				Title   string
				Created float64         `json:"create_time"`
				Current json.RawMessage `json:"current_node"`
				Mapping map[string]json.RawMessage
			}
			err := json.Unmarshal(raw, &chat)
			current, ok := textOf(chat.Current)
			if err != nil || !ok || chat.Current == nil || current == "" && len(chat.Mapping) > 0 {
				item.seal(raw)
				return false
			}
			item.setTitle(chat.Title)
			created := func(seconds float64) (at time.Time) {
				if seconds > 0 {
					at = time.UnixMilli(int64(seconds * 1000))
				}
				return at
			}
			if at := created(chat.Created); !at.IsZero() {
				item.dated(at, false)
			}
			for _, raw := range chat.Mapping { // 標題也可能取自不在目前分支的訊息。平台的系統訊息沒有時間
				var node struct{ Message *body }
				if json.Unmarshal(raw, &node) != nil {
					item.undated = true
				} else if m := node.Message; m != nil && (m.Created > 0 || m.Author.Role == "user" || m.Author.Role == "assistant") {
					item.dated(created(m.Created), true)
				}
			}
			var branch []json.RawMessage // 只取目前的分支，由最後一則往回走
			for id := current; id != "" && len(branch) <= len(chat.Mapping); {
				var node struct {
					Parent  string
					Message json.RawMessage
				}
				if json.Unmarshal(chat.Mapping[id], &node) != nil {
					ok = false
					break
				}
				branch, id = append(branch, node.Message), node.Parent
			}
			for _, raw := range slices.Backward(branch) {
				if raw == nil || string(raw) == "null" {
					continue
				}
				var who struct{ Author struct{ Role string } }
				if json.Unmarshal(raw, &who) != nil {
					ok = false
					item.seal(raw)
					continue
				}
				role := who.Author.Role
				if role != "user" && role != "assistant" {
					item.seal(raw)
					continue
				}
				var m body
				if json.Unmarshal(raw, &m) != nil {
					ok = false
					item.seal(raw)
					continue
				}
				if m.Metadata.Hidden || m.Content.Type != "text" && m.Content.Type != "multimodal_text" {
					item.seal(raw)
					continue
				}
				var parts []string
				for _, part := range m.Content.Parts {
					var text string
					var speech struct { // 語音對話的逐字稿
						Type string `json:"content_type"`
						Text json.RawMessage
					}
					if json.Unmarshal(part, &text) == nil {
						parts = append(parts, text)
					} else if json.Unmarshal(part, &speech) == nil && speech.Type == "audio_transcription" {
						said, isText := textOf(speech.Text)
						ok = ok && isText && speech.Text != nil
						parts = append(parts, said)
					}
				}
				item.add(message{user: role == "user", text: strings.Join(parts, "\n"), time: created(m.Created)})
			}
			return ok
		}
	})
}
