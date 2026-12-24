package memory

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"
)

// ErrVersionChanged 表示條目在讀取後已被修改、新增或移除，寫入未執行。
var ErrVersionChanged = errors.New("條目與所見版本不同，未變更")

const (
	commentStart = "<!-- munin "
	commentEnd   = " -->"
	blank        = " \t\r\n"
)

// Entry 是一筆有穩定識別的記憶條目，格式見 docs/memory-format.md。
// Body 一律使用 LF 換行。
type Entry struct {
	Title string `json:"-"`
	Body  string `json:"-"`

	ID         string   `json:"id"`
	Kind       string   `json:"kind"`
	Scope      []string `json:"scope"`
	Sources    []string `json:"sources"`
	Status     string   `json:"status"`
	Level      string   `json:"level,omitempty"`
	Reason     string   `json:"reason,omitempty"`
	Time       string   `json:"time,omitempty"`
	Exceptions []string `json:"exceptions,omitempty"`
	Replaces   string   `json:"replaces,omitempty"`       // 待確認條目採用後要更新的條目識別
	Progress   []string `json:"progress_marks,omitempty"` // project-update 寫入的進度行，見 progressMark

	extra map[string]json.RawMessage // 不認得的欄位，改寫時保留
	twice []string                   // 註解中出現不只一次的欄位，見 parseEntry。任何文字都是合法的欄名，包含空字串
	raw   string

	past    bool   // 位於歷史目錄，由 judge 判定
	unclear string // judge 無法辨識的欄位
}

// Version 回傳讀取當時的版本，之後修改欄位不影響結果。不是由檔案讀出的條目為空字串。
func (e Entry) Version() string {
	if e.raw == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(toLF(strings.TrimSuffix(e.raw, ending(e.raw)))))
	return hex.EncodeToString(sum[:])
}

// Document 是一個記憶檔案。沒有改到的部分逐位元組保留。
type Document struct{ sections []section }

type section struct {
	raw    string
	entry  *Entry // nil 表示使用者手寫內容
	broken bool   // 有 munin 註解但無法解析，視同手寫內容保留
}

// ParseDocument 將檔案切成手寫內容與條目，不會失敗。
func ParseDocument(data []byte) *Document {
	doc := &Document{}
	text := string(data)
	bom := ""
	if strings.HasPrefix(text, "\ufeff") {
		bom, text = text[:3], text[3:]
	}
	lines := strings.SplitAfter(text, "\n")
	start, fence := 0, ""
	for i, line := range lines {
		if isHeading(line) && (fence == "" || strings.HasPrefix(commentAfter(lines, i), commentStart)) {
			doc.add(bom + strings.Join(lines[start:i], ""))
			start, fence, bom = i, "", ""
			continue
		}
		fence = nextFence(fence, line)
	}
	doc.add(bom + strings.Join(lines[start:], ""))
	return doc
}

func (d *Document) add(raw string) {
	if raw == "" {
		return
	}
	s := section{raw: raw}
	lines := strings.SplitAfter(raw, "\n")
	if comment := commentAfter(lines, 0); isHeading(lines[0]) && strings.HasPrefix(comment, commentStart) {
		s.entry = parseEntry(raw, lines[0], comment)
		s.broken = s.entry == nil
	}
	d.sections = append(d.sections, s)
}

// entryFields 是註解的已知欄位，取自 Entry 的定義。
var entryFields = func() (names []string) {
	for _, f := range reflect.VisibleFields(reflect.TypeFor[Entry]()) {
		if name, _, _ := strings.Cut(f.Tag.Get("json"), ","); name != "" && name != "-" {
			names = append(names, name)
		}
	}
	return names
}()

// fieldName 是欄位的正式名稱：已知欄位不分大小寫，其他名稱不變。解析、保留、合併、切除與輸出都以此辨識。
func fieldName(name string) string {
	for _, known := range entryFields {
		if strings.EqualFold(name, known) {
			return known
		}
	}
	return name
}

// parseEntry 解析註解。同一欄位出現不只一次時，讀取以最後一個為準，但改寫會遺失其他的值，由 markdown 拒絕。
func parseEntry(raw, heading, comment string) *Entry {
	content, closed := strings.CutSuffix(comment[len(commentStart):], commentEnd)
	if !closed || !json.Valid([]byte(content)) {
		return nil
	}
	e := &Entry{raw: raw, Title: strings.TrimSpace(heading[2:]), extra: map[string]json.RawMessage{}}
	known, seen := map[string]json.RawMessage{}, map[string]bool{}
	for _, field := range jsonItems(content, 0) {
		if seen[field.name] {
			e.twice = append(e.twice, field.name)
		}
		seen[field.name] = true
		if value := json.RawMessage(content[field.value:field.end]); slices.Contains(entryFields, field.name) {
			known[field.name] = value
		} else {
			e.extra[field.name] = value
		}
	}
	if data, err := json.Marshal(known); err != nil || json.Unmarshal(data, e) != nil || e.ID == "" {
		return nil
	}
	_, body, _ := strings.Cut(raw, comment)
	e.Body = trimBody(textLines(body))
	e.Progress = e.ownProgress()
	return e
}

func isHeading(line string) bool {
	return strings.HasPrefix(line, "## ") || strings.HasPrefix(line, "##\t") || strings.TrimRight(line, blank) == "##"
}

// commentAfter 回傳標題後第一個非空白行，容許格式化工具在標題後插入空行。
func commentAfter(lines []string, heading int) string {
	for _, line := range lines[heading+1:] {
		if line = strings.TrimSpace(line); line != "" {
			return line
		}
	}
	return ""
}

// nextFence 回傳讀過 line 之後仍開啟的程式碼區塊標記。
func nextFence(open, line string) string {
	text := strings.TrimLeft(line, " ")
	if len(line)-len(text) > 3 || text == "" || (text[0] != '`' && text[0] != '~') {
		return open
	}
	rest := strings.TrimLeft(text, text[:1])
	marker := text[:len(text)-len(rest)]
	switch {
	case open == "" && len(marker) >= 3 && !(marker[0] == '`' && strings.Contains(rest, "`")):
		return marker
	case open != "" && strings.HasPrefix(marker, open) && strings.TrimRight(rest, blank) == "":
		return ""
	}
	return open
}

func toLF(s string) string { return strings.ReplaceAll(s, "\r\n", "\n") }

// textLines 是原始文字各行的內容。解析檔案與接收輸入各使用一次，之後以 LF 相接的正文不再辨認 CRLF。
func textLines(raw string) (lines []string) {
	for line := range strings.SplitAfterSeq(raw, "\n") {
		content, _ := splitEnd(line)
		lines = append(lines, content)
	}
	return lines
}

// trimBody 去掉前後的空白行，以 LF 相接。第一行的縮排是內容，移出前一行後可能才成為第一行。
func trimBody(lines []string) string {
	empty := func(line string) bool { return strings.Trim(line, blank) == "" }
	for len(lines) > 0 && empty(lines[0]) {
		lines = lines[1:]
	}
	for len(lines) > 0 && empty(lines[len(lines)-1]) {
		lines = lines[:len(lines)-1]
	}
	return strings.Join(lines, "\n")
}

// splitEnd 分開一行的內容與換行。換行只有 LF 與 CRLF，其他位元組都是內容。
func splitEnd(line string) (content, end string) {
	content, ended := strings.CutSuffix(line, "\n")
	if ended {
		content = strings.TrimSuffix(content, "\r")
	}
	return content, line[len(content):]
}

// ending 是最後一個有內容的行之後的換行與空白行。
func ending(raw string) string {
	rest := raw[len(strings.TrimRight(raw, blank)):]
	at := strings.Index(rest, "\n")
	if at < 0 {
		return ""
	}
	if at > 0 && rest[at-1] == '\r' {
		at--
	}
	return rest[at:]
}

// Entries 依檔案順序回傳所有條目的副本。
func (d *Document) Entries() []Entry {
	var entries []Entry
	for _, s := range d.sections {
		if s.entry != nil {
			entries = append(entries, *s.entry)
		}
	}
	return entries
}

// Broken 表示檔案含有無法解析的 munin 註解。
func (d *Document) Broken() bool {
	return slices.ContainsFunc(d.sections, func(s section) bool { return s.broken })
}

func (d *Document) Bytes() []byte {
	var out strings.Builder
	for _, s := range d.sections {
		out.WriteString(s.raw)
	}
	return []byte(out.String())
}

// Put 依識別取代條目，沒有同一識別時加在結尾。
func (d *Document) Put(e Entry) error {
	text, err := e.markdown()
	if err != nil {
		return err
	}
	at := -1
	for i, s := range d.sections {
		if s.entry != nil && s.entry.ID == e.ID {
			if at >= 0 {
				return fmt.Errorf("檔案內有多筆條目使用識別 %s，未變更", e.ID)
			}
			at = i
		}
	}
	whole := string(d.Bytes())
	newline := "\n"
	if strings.Contains(whole, "\r\n") {
		newline = "\r\n"
	}
	text = strings.ReplaceAll(text, "\n", newline)
	if at >= 0 {
		raw := d.sections[at].raw
		d.sections[at] = ParseDocument([]byte(text + ending(raw))).sections[0]
	} else {
		gap, err := blankLine(whole, newline)
		if err != nil {
			return err
		}
		if gap != "" {
			d.sections[len(d.sections)-1].raw += gap
		}
		at = len(d.sections)
		d.sections = append(d.sections, ParseDocument([]byte(text + newline)).sections[0])
	}
	// 以最後的檔案文字重新解析，這一筆須與預期相同，其他部分不受影響。
	check := ParseDocument(d.Bytes()).sections
	if !slices.EqualFunc(check, d.sections, func(a, b section) bool { return a.raw == b.raw }) || check[at].entry == nil ||
		check[at].entry.Title != e.Title || check[at].entry.Body != trimBody(strings.Split(e.Body, "\n")) || check[at].entry.meta() != e.meta() {
		return InvalidInput("寫入後的內容會與預期不同，未變更")
	}
	return nil
}

// blankLine 是在 text 之後另起一段需要的換行。最後一行以單獨的 CR 結尾時，加上換行會改變那一行。
func blankLine(text, newline string) (gap string, err error) {
	if strings.HasSuffix(text, "\r") {
		return "", InvalidInput("檔案最後一行以單獨的 CR 結尾，加入內容會改變那一行，未變更。請先在檔案結尾加上換行")
	}
	for text != "" && !strings.HasSuffix(toLF(text+gap), "\n\n") {
		gap += newline
	}
	return gap, nil
}

// Remove 移除指定識別的條目，沒有時不變更。
func (d *Document) Remove(id string) {
	d.sections = slices.DeleteFunc(d.sections, func(s section) bool { return s.entry != nil && s.entry.ID == id })
}

// markdown 產生條目文字，並確認重新讀取後仍是同一筆且不影響後面的內容。
// 所有條目寫入都經過這裡，因此在此拒絕明確的憑證，寫入功能不需各自檢查。待確認的情況由各命令詢問。
func (e Entry) markdown() (string, error) {
	if len(e.twice) > 0 {
		return "", InvalidInput(fmt.Sprintf("條目 %s 的註解有不只一個 %.40q 欄位（已知欄位不分大小寫），改寫會遺失其中的值。請使用者開啟檔案，只保留要使用的一個", e.ID, e.twice[0]))
	}
	meta := e.meta()
	if len(e.extra) > 0 {
		extra, err := json.Marshal(e.extra)
		if err != nil {
			return "", err
		}
		meta = meta[:len(meta)-1] + "," + string(extra[1:])
	}
	body := trimBody(strings.Split(e.Body, "\n"))
	text := "## " + e.Title + "\n" + commentStart + meta + commentEnd
	if body != "" {
		text += "\n" + body
	}
	if !utf8.ValidString(text) { // 會讓整個檔案無法讀取。檢查實際寫入的文字，無效的欄位相接後可能變成有效
		return "", errors.New("標題或正文不是有效的 UTF-8 文字")
	}
	if err := explicitSecret(e.plain()+"\n"+text, ""); err != nil { // JSON 會跳脫部分字元，原文也要檢查
		return "", err
	}
	check := ParseDocument([]byte(text + "\n## 後續內容\n")).sections
	if len(check) != 2 || check[0].entry == nil || check[0].entry.Title != e.Title || check[0].entry.Body != body {
		return "", errors.New("條目的標題或正文會破壞檔案結構：標題須為單行，正文不得含二級標題或未關閉的程式碼區塊，行尾不得有單獨的 CR")
	}
	return text, nil
}

// meta 是註解中的已知欄位。不論由哪個命令改寫正文，歸屬都在此同步。
func (e Entry) meta() string {
	e.Progress = e.ownProgress()
	if e.Scope == nil {
		e.Scope = []string{}
	}
	if e.Sources == nil {
		e.Sources = []string{}
	}
	data, _ := json.Marshal(e) // 只含文字，不會失敗
	return string(data)
}

// progressMark 標示條目 id 中由 project-update 寫入的一行。以條目識別加鹽，不同條目的相同內容無法直接比對。
func progressMark(id, line string) string { return shortHash(id, line) }

// ownProgress 是仍能確定歸屬的標記：正文恰有一行與寫入時相同。
// 讀取與寫入都經過這裡，因此那一行消失或變成多行以後，標記不會再指向之後寫入的相同文字。
func (e Entry) ownProgress() (marks []string) {
	if len(e.Progress) == 0 {
		return nil
	}
	count := map[string]int{}
	for line := range strings.SplitSeq(e.Body, "\n") {
		count[progressMark(e.ID, line)]++
	}
	for _, mark := range e.Progress {
		if count[mark] == 1 {
			marks = append(marks, mark)
			count[mark] = 0
		}
	}
	return marks
}

// withID 換成新的識別，歸屬隨正文轉為新識別的標記。
func (e Entry) withID(id string) Entry {
	lines := e.progressLines()
	e.ID, e.Progress = id, nil
	for _, line := range lines {
		e.Progress = append(e.Progress, progressMark(id, line))
	}
	return e
}

// progressLines 是標記所指的各行。
func (e Entry) progressLines() (lines []string) {
	for line := range strings.SplitSeq(e.Body, "\n") {
		if slices.Contains(e.Progress, progressMark(e.ID, line)) {
			lines = append(lines, line)
		}
	}
	return lines
}

// sameOwner 表示 a 與 b 由 project-update 寫入的部分相同。文字相同而歸屬不同時，不能互相取代。
func sameOwner(a, b Entry) bool { return slices.Equal(a.progressLines(), b.progressLines()) }

// bare 表示正文以外沒有 project-update 不會寫入的欄位。以命令更正過的會多出日期來源。
func (e Entry) bare() bool {
	return len(e.Scope) == 1 && slices.Equal(e.Scope, e.Sources) && len(e.extra)+len(e.twice) == 0 &&
		e.Level+e.Reason+e.Time+e.Replaces == "" && len(e.Exceptions) == 0
}

// automatic 表示這一筆仍是自動的摘要：每一行都由 project-update 寫入，也沒有它不會寫入的欄位。
// 以命令更正過、另有其他內容，或有標記失效的，都是使用者的摘要。
func (e Entry) automatic() bool {
	return e.bare() && len(e.Progress) == len(strings.Split(e.Body, "\n"))
}

// SaveEntry 在記憶庫鎖內將一筆條目寫入檔案，檔案不存在時建立。path 須在已接入的記憶庫內。
// seen 是呼叫端讀到的版本，新增條目時為空字串，與現況不符時回傳 ErrVersionChanged。
func SaveEntry(runtimeRoot, path, seen string, e Entry) error {
	_, dataRoot, err := openLibrary(runtimeRoot)
	if err != nil {
		return err
	}
	unlock, err := lockLibrary(runtimeRoot)
	if err != nil {
		return err
	}
	defer unlock()
	return saveEntry(dataRoot, path, seen, e)
}

// lockLibrary 取得記憶庫的跨程序寫入鎖，持有者內部改用 saveEntry。需要同時改設定時，先取得本鎖。
// shortcut: 只協調使用同一個 Runtime Root 的程序，不同 Runtime Root 共用實體記憶庫時由 Ticket 08 的單一執行者處理。
func lockLibrary(runtimeRoot string) (unlock func(), err error) {
	return Lock(filepath.Join(runtimeRoot, "library.lock"))
}

func saveEntry(dataRoot, path, seen string, e Entry) error {
	write, err := prepareEntry(dataRoot, path, seen, e)
	if err != nil {
		return err
	}
	return write()
}

// prepareEntry 執行 saveEntry 的全部檢查，通過才回傳寫入動作。
// 需要寫入多個檔案時先逐一檢查，失敗才不會只寫入一部分。
func prepareEntry(dataRoot, path, seen string, e Entry) (write func() error, err error) {
	if err := checkPlace(dataRoot, path, e); err != nil {
		return nil, err
	}
	return prepareEdit(dataRoot, path, func(doc *Document) error {
		current := ""
		for _, existing := range doc.Entries() {
			if existing.ID == e.ID {
				current = existing.Version()
			}
		}
		if current != seen {
			return ErrVersionChanged
		}
		return doc.Put(e)
	})
}

// editDocument 重新讀取並改寫一個檔案，須持有記憶庫鎖。內容相同時不寫入。
func editDocument(dataRoot, path string, edit func(*Document) error) error {
	write, err := prepareEdit(dataRoot, path, edit)
	if err != nil {
		return err
	}
	return write()
}

// prepareEdit 執行 editDocument 寫入以前的步驟，通過才回傳寫入動作。
func prepareEdit(dataRoot, path string, edit func(*Document) error) (write func() error, err error) {
	if err := checkPrivatePath(dataRoot, path); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	doc, err := parseText(path, data)
	if err != nil {
		return nil, err
	}
	if err := edit(doc); err != nil {
		return nil, err
	}
	return func() error {
		if string(doc.Bytes()) == string(data) {
			return nil
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		return WriteFileAtomic(realPath(path), doc.Bytes()) // 保留使用者設定的符號連結
	}, nil
}

// checkPrivatePath 要求 private/ 下的檔案從 private/ 起每一層都不是連結。
// 不推論連結去向：連結可經任意層繞回同步範圍，private 本身是連結時 .gitignore 的 /private/ 也不適用。
func checkPrivatePath(dataRoot, path string) error {
	rel, err := filepath.Rel(dataRoot, path)
	if err != nil {
		return err
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if !strings.EqualFold(parts[0], "private") { // Windows 與 macOS 預設不分大小寫
		return nil
	}
	at := dataRoot
	for _, part := range parts {
		at = filepath.Join(at, part)
		info, err := os.Lstat(at)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return fmt.Errorf("%s 是連結或特殊檔案，本機限定內容可能因此被同步，未寫入。private/ 內請使用真正的目錄與檔案", at)
		}
	}
	return nil
}

// NewID 產生穩定識別，前綴 m- 用於條目，p- 用於專案。
func NewID(prefix string) string {
	b := make([]byte, 8)
	rand.Read(b)
	return prefix + hex.EncodeToString(b)
}
