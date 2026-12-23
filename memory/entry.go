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
	Replaces   string   `json:"replaces,omitempty"` // 待確認條目採用後要更新的條目識別

	extra map[string]json.RawMessage // 不認得的欄位，改寫時保留
	raw   string

	past     bool   // 位於歷史目錄，由 judge 判定
	unclear  string // judge 無法辨識的欄位
	afterPEM bool   // 代表一個檔案中起始標記之後的內容，只有位置與範圍，見 maskedIn
	fresh    bool   // 專案識別剛產生的概覽，記憶庫不可能已有另一份，見 guardOverviews
}

// Version 回傳讀取當時的版本，之後修改欄位不影響結果。不是由檔案讀出的條目為空字串。
func (e Entry) Version() string {
	if e.raw == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(strings.TrimRight(toLF(e.raw), blank)))
	return hex.EncodeToString(sum[:])
}

// Document 是一個記憶檔案。沒有改到的部分逐位元組保留。
type Document struct{ sections []section }

type section struct {
	raw    string
	entry  *Entry     // nil 表示使用者手寫內容
	broken bool       // 有 munin 註解但無法解析，視同手寫內容保留
	hidden bool       // 第一個 PEM 起始標記之後的全部原文，只為了保留檔案而留著，不解析也不輸出
	owners [][]string // hidden 用，標記所在與之後各筆的範圍，nil 表示由位置決定。只供核對能否告知檔案位置
}

// ParseDocument 將檔案切成手寫內容與條目，不會失敗。
// 檔案含 PEM 的起始標記時只解析到標記為止，之後的比對、去重與輸出都拿不到後面的內容，結果也就與它無關。
// 標記在標題或註解時還不能確定是哪一種內容，整段都算在標記之後。
func ParseDocument(data []byte) *Document {
	text := string(data)
	end := findPEM(text)
	if end < 0 {
		return parseSections(text)
	}
	hidden, at := section{raw: text[end:], hidden: true}, 0
	for _, s := range parseSections(text).sections {
		if at += len(s.raw); at < end {
			continue
		}
		var scope []string
		if s.entry != nil {
			scope = s.entry.Scope
		}
		hidden.owners = append(hidden.owners, scope)
	}
	doc := parseSections(text[:end])
	last := len(doc.sections) - 1
	raw := doc.sections[last].raw
	lines := strings.SplitAfter(raw, "\n")
	if comment := commentAfter(lines, 0); isHeading(lines[0]) && (hasPEM(lines[0]) || strings.HasPrefix(comment, commentStart) && hasPEM(comment)) {
		hidden.raw = raw + hidden.raw
		doc.sections = doc.sections[:last]
	}
	doc.sections = append(doc.sections, hidden)
	return doc
}

func parseSections(text string) *Document {
	doc := &Document{}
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

func parseEntry(raw, heading, comment string) *Entry {
	content, closed := strings.CutSuffix(comment[len(commentStart):], commentEnd)
	e := &Entry{raw: raw, Title: strings.TrimSpace(heading[2:])}
	if !closed || json.Unmarshal([]byte(content), e) != nil || e.ID == "" || json.Unmarshal([]byte(content), &e.extra) != nil {
		return nil
	}
	for _, key := range []string{"id", "kind", "scope", "sources", "status", "level", "reason", "time", "exceptions", "replaces"} {
		delete(e.extra, key)
	}
	_, body, _ := strings.Cut(raw, comment)
	e.Body = strings.Trim(toLF(body), blank)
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

// masked 是起始標記之後的內容，檔案沒有標記時為 nil。
func (d *Document) masked() *section {
	if i := slices.IndexFunc(d.sections, func(s section) bool { return s.hidden }); i >= 0 {
		return &d.sections[i]
	}
	return nil
}

// protected 是含起始標記的段落到檔案結尾的原文，沒有標記時為空字串。
func (d *Document) protected() string {
	var out strings.Builder
	for _, s := range d.sections {
		if s.hidden || out.Len() > 0 || hasPEM(s.raw) {
			out.WriteString(s.raw)
		}
	}
	return out.String()
}

// Entries 依檔案順序回傳所有條目的副本，不含起始標記之後的內容。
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
	if slices.ContainsFunc(d.sections, func(s section) bool { return !s.hidden && strings.Contains(s.raw, "\r\n") }) {
		newline = "\r\n"
	}
	text = strings.ReplaceAll(text, "\n", newline)
	if at >= 0 {
		raw := d.sections[at].raw
		d.sections[at] = ParseDocument([]byte(text + raw[len(strings.TrimRight(raw, blank)):])).sections[0]
		return nil
	}
	if whole != "" {
		gap := ""
		for !strings.HasSuffix(toLF(whole+gap), "\n\n") {
			gap += newline
		}
		d.sections[len(d.sections)-1].raw += gap
	}
	added := ParseDocument([]byte(text + newline)).sections[0]
	added.entry.fresh = e.fresh
	d.sections = append(d.sections, added)
	return nil
}

// Remove 移除指定識別的條目，沒有時不變更。
func (d *Document) Remove(id string) {
	d.sections = slices.DeleteFunc(d.sections, func(s section) bool { return s.entry != nil && s.entry.ID == id })
}

// markdown 產生條目文字，並確認重新讀取後仍是同一筆且不影響後面的內容。
// 所有條目寫入都經過這裡，因此在此拒絕明確的憑證，寫入功能不需各自檢查。待確認的情況由各命令詢問。
func (e Entry) markdown() (string, error) {
	if e.Scope == nil {
		e.Scope = []string{}
	}
	if e.Sources == nil {
		e.Sources = []string{}
	}
	meta, err := json.Marshal(e)
	if err != nil {
		return "", err
	}
	if len(e.extra) > 0 {
		extra, err := json.Marshal(e.extra)
		if err != nil {
			return "", err
		}
		meta = append(append(meta[:len(meta)-1], ','), extra[1:]...)
	}
	body := strings.Trim(toLF(e.Body), blank)
	text := strings.TrimRight("## "+e.Title+"\n"+commentStart+string(meta)+commentEnd+"\n"+body, blank)
	if !utf8.ValidString(text) { // 會讓整個檔案無法讀取。檢查實際寫入的文字，無效的欄位相接後可能變成有效
		return "", errors.New("標題或正文不是有效的 UTF-8 文字")
	}
	if err := explicitSecret(e.plain()+"\n"+text, ""); err != nil { // JSON 會跳脫部分字元，原文也要檢查
		return "", err
	}
	check := ParseDocument([]byte(text + "\n## 後續內容\n")).sections
	if len(check) != 2 || check[0].entry == nil || check[0].entry.Title != e.Title || check[0].entry.Body != body {
		return "", errors.New("條目的標題或正文會破壞檔案結構：標題須為單行，正文不得含二級標題或未關閉的程式碼區塊")
	}
	return text, nil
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
	// 讀取不提供起始標記之後的內容，因此條目不能寫到那裡，標記也不能移除、取代或搬移，否則後面的內容會變成可以讀取。
	if ParseDocument(data).protected() != ParseDocument(doc.Bytes()).protected() {
		return nil, maskedError(path)
	}
	if err := guardOverviews(dataRoot, path, ParseDocument(data), doc); err != nil {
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

// maskedIn 代表檔案中起始標記之後的內容。內容不能讀取，因此只有位置。
func maskedIn(path string) StoredEntry { return StoredEntry{Entry{afterPEM: true}, path} }

// maskedError 表示寫入會用到或影響起始標記之後的內容。
func maskedError(path string) error {
	return fmt.Errorf("檔案內有 PEM 的起始標記，讀取不提供標記之後的內容，未變更。%s：%s", maskedAdvice, path)
}

// checkMasked 拒絕含起始標記的檔案。讀不到的檔案由之後的步驟回報。
func checkMasked(path string) error {
	if data, err := os.ReadFile(path); err == nil && hasPEM(string(data)) {
		return maskedError(path)
	}
	return nil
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
