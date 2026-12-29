package memory

import (
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"unicode"
	"unicode/utf8"
)

// ErrVersionChanged 表示條目在讀取後已被修改、新增或移除，寫入未執行。
var ErrVersionChanged = errors.New("條目與所見版本不同，未變更")

const (
	commentStart = "<!-- munin "
	commentEnd   = " -->"
	blank        = " \t\r\n"
)

// 沒有解析成有效條目的文字，不能只憑位置當成全域的手寫內容，界線見 docs/memory-format.md。比對前一律先經過 foldComment。
// 專案的正式識別是隨機產生的，出現就足以判斷，不需要任何結構。帳號、環境、AI 與領域沒有這種識別，
// 一般 JSON 也有 scope、id 或以 project: 開頭的文字，因此須有條目的正式識別，或多個條目欄位一起出現。
var (
	// 尋找正式識別時，只有英數字與必要的冒號、橫線有意義，其他字元不論種類都略過，等於先刪除再比對。
	skip   = between(`[^a-z0-9]`)
	gap    = between(`[^\pL\pN]`)
	inWord = between(`\\`)
	start  = `(?:^|[^\pL\pN]|` + control + `)`
	hex16  = `([0-9a-f](?:` + skip + `[0-9a-f]){15})`
	dash   = `[\p{Pd}−]`
	fields = spell(inWord, `(id)`, `(kind)`, `(scope)`, `(sources)`, `(status)`)

	identity   = regexp.MustCompile(spell(skip, "project") + skip + `:` + skip + `p` + skip + dash + skip + hex16)
	ownID      = regexp.MustCompile(`(?:^|[^a-z0-9]|` + control + `)m` + skip + dash + skip + hex16)
	formalID   = regexp.MustCompile(`^m-[0-9a-f]{16}$`)
	anyProject = regexp.MustCompile(`p` + skip + dash + skip + hex16)
	// 識別的 16 位都是數字時可能是日期或編號。隨機識別也可能如此，因此只用於提示。
	dated         = regexp.MustCompile(`(?:^|[^a-z0-9]|` + control + `)[mp]` + skip + dash + skip + `[0-9](?:` + skip + `[0-9]){15}`)
	markedComment = regexp.MustCompile(`<` + between(`[^\pL\pN<]`) + `[!\-–—]` + between(`[^\pL\pN<]`) + spell(inWord, "munin") + gap + `(?:\{|["'“”„‟‘’]` + fields + `["'“”„‟‘’]` + gap + `:)`)
	bareComment   = regexp.MustCompile(spell(inWord, "munin") + gap + `\{`)
	ownKind       = regexp.MustCompile(start + spell(inWord, "kind") + gap + `:` + gap + spell(inWord, "profile", "preference", "rule", "decision", "lesson", "overview", "daily", "history") + `(?:$|[^\pL\pN])`)
	entryField    = regexp.MustCompile(start + fields + gap + `:`)
	// 冒號與逗號隔開 JSON 的不同字串，不能略過，否則 {"a":{"i":1}} 會當成 ai 的範圍。
	anyScope   = regexp.MustCompile(`[\["'“”„‟‘’]` + gap + spell(between(`[^a-z0-9:,]`), "project", "account", "environment", "ai", "domain") + gap + `:`)
	jsonEscape = regexp.MustCompile(`\\\\|(?:\\u[0-9a-f]{4})+|\\[/"]`)
	notHex     = regexp.MustCompile(`[^0-9a-f]`)
)

// control 是 JSON 的短跳脫。它可能是控制字元，也可能是反斜線接著原本的字母，因此 foldComment 不解開。
const control = `\\[bfnrt]`

// between 是可以略過的內容：class 中的字元與短跳脫。
func between(class string) string { return `(?:` + class + `|` + control + `)*` }

// spell 比對任一個詞在 JSON 與文字中的所有寫法：每兩個字母之間可以有 ignored。
// ignored 含反斜線時，每個短跳脫各自嘗試兩種解讀，等於逐一列出 2 的 n 次方種結果再比對。
// 專案、範圍、欄位與種類的名稱都由此產生，不要另外直接寫出名稱。
// 詞的前後可加括號成為一組，供呼叫端分辨是哪一個。
func spell(ignored string, words ...string) string {
	for i, word := range words {
		words[i] = strings.Join(strings.Split(word, ""), ignored)
	}
	return `(?:` + strings.Join(words, "|") + `)`
}

const datedHint = "。若其中的 m- 或 p- 後面是日期或編號，連續的數字合計達 16 位會被當成識別，請移除 m 或 p 後面的橫線"

// hasEntryComment 表示經過 foldComment 的文字含條目註解。寫壞的註解通常只壞一兩處，其餘部分仍足以辨識。
func hasEntryComment(text string) bool {
	if !strings.ContainsAny(text, ":{") {
		return false
	}
	if markedComment.MatchString(text) {
		return true
	}
	found := map[int]bool{}
	for _, m := range entryField.FindAllStringSubmatch(text, -1) {
		found[slices.IndexFunc(m[1:], func(name string) bool { return name != "" })] = true
	}
	scoped := anyScope.MatchString(text)
	if (len(found) >= 2 || scoped) && ownID.MatchString(text) {
		return true
	}
	return len(found) >= 3 && ownKind.MatchString(text) && (scoped || bareComment.MatchString(text))
}

// namesOthers 表示經過 foldComment 的文字含有 scope 以外的正式專案識別。
func namesOthers(text string, scope []string) bool {
	if !strings.Contains(text, ":") {
		return false
	}
	return slices.ContainsFunc(identity.FindAllStringSubmatch(text, -1), func(m []string) bool {
		return !slices.Contains(scope, "project:p-"+notHex.ReplaceAllString(m[1], ""))
	})
}

// misread 表示文字含條目註解，或 scope 以外的正式專案識別，寫在條目內時整筆不提供。
func misread(text string, scope []string) bool {
	text = foldComment(text)
	return hasEntryComment(text) || namesOthers(text, scope)
}

// foldComment 解開 JSON 的跳脫，沿用憑證檢查的正規化，再只留下看得見的字元：文字、數字、標點與符號。
// 空白、換行與控制字元都移除，因此判斷與文字怎麼分段無關。
func foldComment(text string) string {
	clean := func(text string) string {
		return strings.Map(func(c rune) rune {
			switch {
			case 'A' <= c && c <= 'Z': // 其他文字的大寫不轉換，例如 U+0130 會變成 i
				return c + 'a' - 'A'
			case ' ' < c && c <= '~':
				return c
			case !unicode.In(c, unicode.L, unicode.N, unicode.P, unicode.S), unicode.Is(unicode.Other_Default_Ignorable_Code_Point, c):
				return -1
			}
			return c
		}, normalizeWidth(text))
	}
	text = clean(text)
	for range 8 { // shortcut: 寫在字串中的 JSON 會重複跳脫，解到八層為止，需要更多層時再提高
		if !strings.Contains(text, `\`) {
			break
		}
		text = clean(jsonEscape.ReplaceAllStringFunc(text, func(escaped string) string {
			var plain string
			json.Unmarshal([]byte(`"`+escaped+`"`), &plain) // 樣式只收合法的跳脫
			return plain
		}))
	}
	return text
}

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
	Replaces   string   `json:"replaces,omitempty"`     // 待確認條目採用後要更新的條目識別
	Sum        string   `json:"progress_sum,omitempty"` // project-update 寫入整筆時的摘要，見 automatic

	heading string // 原文的標題行，標題沒有要修改時原樣寫回

	extra map[string]json.RawMessage // 不認得的欄位，改寫時保留
	twice []string                   // 註解中出現不只一次的欄位，見 parseEntry。任何文字都是合法的欄名，包含空字串
	raw   string
	added bool // 註解有 project-update 不會寫入的欄位，值為空也算

	past     bool    // 位於歷史目錄，由 judge 判定
	unclear  string  // judge 無法辨識的欄位
	afterPEM bool    // 代表一個檔案中起始標記之後的內容，只有位置與範圍，見 maskedIn
	fresh    bool    // 專案識別剛產生的概覽，記憶庫不可能已有另一份，見 guardOverviews
	verdict  *string // 顯示用的條目不能輸出的原因，見 AccessSettings.shown。原始條目為 nil
	shared   string  // 有多筆條目使用這個識別時，各筆的位置，由 load 填入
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
type Document struct {
	sections []section
	stray    bool // 已經過位置不對的 munin 註解，只在解析時使用
}

type section struct {
	raw    string
	entry  *Entry   // nil 表示使用者手寫內容
	own    *Entry   // broken 而自己的註解正確時的條目，不提供內容，只供同步得知它的識別、範圍與來源，見 known
	broken fault    // 不提供內容的原因，視同手寫內容保留
	dated  bool     // broken 時，內容有看似日期或編號的識別，只供提示
	scope  []string // 條目的範圍，broken 時仍保留，只供填入 owners
	hidden bool     // 第一個 PEM 起始標記之後的全部原文，只為了保留檔案而留著，不解析也不輸出
	owners []Entry  // hidden 用，標記所在與之後各筆的識別、範圍與來源，範圍為 nil 表示由位置決定。只供核對授權
}

// fault 是條目註解造成內容不能提供的原因。
type fault int

const (
	intact       fault = iota
	unparsed           // 註解在二級標題的下一行，但無法解析
	misplaced          // 註解在其他位置
	extraComment       // 條目自己的註解正確，標題或正文另有一個
	identified         // 沒有條目註解，但含有專案的正式識別，而且不是條目自己的範圍
	afterStray         // 沒有自己的註解，前面有位置不對的註解
	datedCount         // 不是原因，只在 faultCount 中計算 dated 的段數
	faultKinds
)

// known 是自己的註解正確的條目，包含另有問題而不提供內容的。限制與保護以它判定，否則加上一個註解就能讓引用它的內容不受限制。
func (s section) known() *Entry { return cmp.Or(s.entry, s.own) }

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
		owner := Entry{Scope: s.scope}
		if who := s.known(); who != nil {
			owner.ID, owner.Sources = who.ID, who.Sources
		}
		hidden.owners = append(hidden.owners, owner)
	}
	doc := parseSections(text[:end])
	last := len(doc.sections) - 1
	raw := doc.sections[last].raw
	lines := strings.SplitAfter(raw, "\n")
	if _, comment := commentAfter(lines); isHeading(lines[0]) && (hasPEM(lines[0]) || strings.HasPrefix(comment, commentStart) && hasPEM(comment)) {
		hidden.raw = raw + hidden.raw
		doc.sections = doc.sections[:last]
	}
	doc.sections = append(doc.sections, hidden)
	return doc
}

func parseSections(text string) *Document {
	doc := &Document{}
	for _, raw := range splitSections(text) {
		doc.add(raw)
	}
	return doc
}

// splitSections 是把一份記憶檔切成各段唯一的規則，各段接起來就是原文。程式碼區塊內的標題不切，除非緊接著識別註解。
// 工作檔、Git 各位置與歷史中的版本都經過這裡，同一段內容不論在哪裡都得到相同的結果。
func splitSections(text string) (raws []string) {
	bom := ""
	if strings.HasPrefix(text, "\ufeff") {
		bom, text = text[:3], text[3:]
	}
	lines := strings.SplitAfter(text, "\n")
	start, fence := 0, ""
	for i, line := range lines {
		if isHeading(line) {
			if _, comment := commentAfter(lines[i:]); fence == "" || strings.HasPrefix(comment, commentStart) {
				raws = append(raws, bom+strings.Join(lines[start:i], ""))
				start, fence, bom = i, "", ""
				continue
			}
		}
		fence = nextFence(fence, line)
	}
	return append(raws, bom+strings.Join(lines[start:], ""))
}

func (d *Document) add(raw string) {
	if raw == "" {
		return
	}
	s := section{raw: raw}
	lines := strings.SplitAfter(raw, "\n")
	at, comment := commentAfter(lines)
	rest := raw
	if isHeading(lines[0]) && strings.HasPrefix(comment, commentStart) {
		around := raw[:at] + raw[at+len(comment):]
		if s.entry = parseEntry(raw, lines[0], at, comment); s.entry != nil {
			s.scope, rest = s.entry.Scope, around
		} else if hasEntryComment(foldComment(comment)) {
			s.broken, rest = unparsed, around
		}
	}
	// 位置不對的註解看不出範圍屬於哪一段，之後沒有自己註解的內容也可能屬於它，都不能當成全域的手寫內容。
	rest = foldComment(rest)
	switch stray := hasEntryComment(rest); {
	case stray && s.entry != nil:
		s.broken = extraComment
	case stray:
		s.broken = misplaced
	case namesOthers(rest, s.scope):
		s.broken = identified
	case d.stray && s.entry == nil && s.broken == intact:
		s.broken = afterStray
	}
	d.stray = d.stray || s.broken == extraComment || s.broken == misplaced || s.broken == identified
	if s.broken != intact {
		s.own, s.entry, s.dated = s.entry, nil, s.broken != afterStray && dated.MatchString(rest)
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

// fieldName 是欄位的正式名稱：已知欄位不分大小寫，其他名稱不變。解析、保留、合併、清除與輸出都以此辨識。
func fieldName(name string) string {
	for _, known := range entryFields {
		if strings.EqualFold(name, known) {
			return known
		}
	}
	return name
}

// progressFields 是 project-update 寫入每日摘要的欄位。
var progressFields = []string{"id", "kind", "scope", "sources", "status", "progress_sum"}

// parseEntry 解析註解，at 是它在 raw 中的位置。同一欄位出現不只一次時，讀取以最後一個為準，但改寫會遺失其他的值，由 markdown 拒絕。
// 寫了範圍卻沒有生效時不是有效的條目，因此其他欄位的每一次出現都要檢查。
func parseEntry(raw, heading string, at int, comment string) *Entry {
	content, closed := strings.CutSuffix(comment[len(commentStart):], commentEnd)
	if !closed || !json.Valid([]byte(content)) {
		return nil
	}
	e := &Entry{raw: raw, Title: strings.TrimSpace(heading[2:]), extra: map[string]json.RawMessage{}}
	e.heading, _ = splitEnd(heading)
	known, seen, custom := map[string]json.RawMessage{}, map[string]bool{}, []string{}
	for _, field := range jsonItems(content, 0) {
		if seen[field.name] {
			e.twice = append(e.twice, field.name)
		}
		seen[field.name] = true
		e.added = e.added || !slices.Contains(progressFields, field.name)
		if value := json.RawMessage(content[field.value:field.end]); slices.Contains(entryFields, field.name) {
			known[field.name] = value
		} else {
			e.extra[field.name] = value
			custom = append(custom, foldComment(field.name+":"+string(value)))
		}
	}
	if data, err := json.Marshal(known); err != nil || json.Unmarshal(data, e) != nil || e.ID == "" || slices.Contains(e.twice, "scope") {
		return nil
	}
	if len(e.Scope) == 0 && (slices.ContainsFunc(custom, anyScope.MatchString) || namesOthers(foldComment(content), nil)) {
		return nil
	}
	if slices.ContainsFunc(custom, func(field string) bool { return namesOthers(field, e.Scope) }) {
		return nil
	}
	e.Body = trimBody(textLines(raw[at+len(comment):]))
	// 在任何改寫以前就依原文判定，之後整理格式或改變狀態也不會再相符。種類與狀態的寫法與 judge 相同，不分大小寫。
	asRead := *e
	asRead.Kind, asRead.Status = foldTag(e.Kind), foldTag(e.Status)
	if e.heading != "## "+e.Title || !asRead.automatic() {
		e.Sum = ""
	}
	return e
}

func isHeading(line string) bool {
	return strings.HasPrefix(line, "## ") || strings.HasPrefix(line, "##\t") || strings.TrimRight(line, blank) == "##"
}

// commentAfter 回傳標題後第一個非空白行與它的位置，容許格式化工具在標題後插入空行。lines 的第一行是標題。
// 標題與正文可能含有相同的文字，因此解析與改寫都使用這個位置，不搜尋文字。
func commentAfter(lines []string) (at int, comment string) {
	at = len(lines[0])
	for _, line := range lines[1:] {
		if comment = strings.TrimSpace(line); comment != "" {
			return at + len(line) - len(strings.TrimLeftFunc(line, unicode.IsSpace)), comment
		}
		at += len(line)
	}
	return at, ""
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

// trimBody 去掉前後的空白行，以 LF 相接。第一行的縮排是內容。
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

// Broken 表示檔案含有無法解析或位置不對的 munin 註解。
func (d *Document) Broken() bool {
	return slices.ContainsFunc(d.sections, func(s section) bool { return s.broken != intact })
}

func (d *Document) Bytes() []byte {
	var out strings.Builder
	for _, s := range d.sections {
		out.WriteString(s.raw)
	}
	return []byte(out.String())
}

// Put 依識別取代條目，沒有同一識別時加在結尾。
func (d *Document) Put(e Entry) (err error) {
	// 回傳錯誤時文件與呼叫前相同。有的呼叫端記下錯誤之後仍然寫入同一個檔案的其他條目，被拒絕的這一筆不能跟著寫進去。
	before := slices.Clone(d.sections)
	defer func() {
		if err != nil {
			d.sections = before
		}
	}()
	text, err := e.markdown()
	if err != nil {
		return err
	}
	at := -1
	for i, s := range d.sections {
		if s.entry != nil && s.entry.ID == e.ID {
			if at >= 0 {
				id := "識別 " + e.ID
				if anyProject.MatchString(foldComment(e.ID)) { // 這裡沒有授權設定可以核對，看起來像專案識別就不說出來
					id = "相同的識別"
				}
				return errors.New("檔案內有多筆條目使用" + id + "，未變更")
			}
			at = i
		}
	}
	whole, protected := string(d.Bytes()), d.protected()
	newline := "\n"
	if slices.ContainsFunc(d.sections, func(s section) bool { return !s.hidden && strings.Contains(s.raw, "\r\n") }) {
		newline = "\r\n"
	}
	text = strings.ReplaceAll(text, "\n", newline)
	if at >= 0 {
		raw := d.sections[at].raw
		d.sections[at] = ParseDocument([]byte(text + ending(raw))).sections[0]
	} else {
		gap, err := paragraphGap(whole, newline)
		if err != nil {
			return err
		}
		if gap != "" {
			d.sections[len(d.sections)-1].raw += gap
		}
		at = len(d.sections)
		d.sections = append(d.sections, ParseDocument([]byte(text + newline)).sections[0])
	}
	if ParseDocument(d.Bytes()).protected() != protected { // 改到起始標記的段落，或接在它之後而讀不到，由 prepareEdits 說明並拒絕
		return nil
	}
	// 以最後的檔案文字重新解析，這一筆須與預期相同，其他部分不受影響。
	check := ParseDocument(d.Bytes()).sections
	if !slices.EqualFunc(check, d.sections, func(a, b section) bool { return a.raw == b.raw }) || check[at].entry == nil ||
		check[at].entry.Title != e.Title || check[at].entry.Body != trimBody(strings.Split(e.Body, "\n")) || check[at].entry.meta() != e.meta() {
		return InvalidInput("寫入後的內容會與預期不同，未變更")
	}
	// 同步用的判斷（見 uncertain），看的是實際要寫進檔案的這一段，補上的換行與原有的結尾都在內：寫得進去卻會讓整個同步停止的內容不寫入。
	// 只擋寫入，markdown 另供遺忘與復原核對既有的原文，不在那裡擋。
	if unsure(check[at]) {
		return InvalidInput("標題與正文不能有以 munin 開頭的註解，程式碼區塊裡也一樣，否則整個同步會停止。要提到它時請改用一般的 HTML 註解，或把 < 與所有引號改成 HTML 寫法（&lt;、&quot;）")
	}
	d.sections[at].entry.fresh = e.fresh
	return nil
}

// paragraphGap 是在 text 之後另起一段需要的換行。最後一行以單獨的 CR 結尾時，加上換行會改變那一行。
func paragraphGap(text, newline string) (gap string, err error) {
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
	if len(e.twice) > 0 { // 自訂欄名與不是正式識別的 id 都是檔案的內容，可能含隔離專案的識別，不放進訊息，見 conceal
		name, field := "這筆條目", "有重複的自訂欄位"
		if formalID.MatchString(e.ID) {
			name = "條目 " + e.ID + " "
		}
		if at := slices.IndexFunc(e.twice, func(name string) bool { return slices.Contains(entryFields, name) }); at >= 0 {
			field = "有不只一個 " + e.twice[at] + " 欄位（不分大小寫）"
		}
		return "", InvalidInput(name + "的註解" + field + "，改寫會遺失其中的值。請使用者開啟檔案，每個欄位只保留要使用的一個")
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
	heading := "## " + e.Title
	if e.heading != "" && strings.TrimSpace(e.heading[2:]) == e.Title {
		heading = e.heading
	}
	text := heading + "\n" + commentStart + meta + commentEnd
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
	if len(check) != 2 || check[0].entry == nil || check[0].entry.Title != e.Title || check[0].entry.heading != heading || check[0].entry.Body != body {
		reason := "條目的標題或正文會破壞檔案結構：標題須為單行，正文不得含二級標題、munin 註解、適用範圍以外的專案識別（project:p- 開頭）或未關閉的程式碼區塊，行尾不得有單獨的 CR。只要記錄專案識別時，請省略 project:，只寫 p- 開頭的部分"
		if dated.MatchString(foldComment(e.Title + "\n" + body)) {
			reason += datedHint
		}
		return "", errors.New(reason)
	}
	return text, nil
}

// meta 是註解中的已知欄位。不論由哪個命令改寫，不再是 Munin 的一筆時都在此清掉摘要。
func (e Entry) meta() string {
	if !e.automatic() {
		e.Sum = ""
	}
	if e.Scope == nil {
		e.Scope = []string{}
	}
	if e.Sources == nil {
		e.Sources = []string{}
	}
	data, _ := json.Marshal(e) // 只含文字，不會失敗
	return string(data)
}

// automatic 表示這一筆是 Munin 的：現在的內容與 project-update 最後寫入時的摘要相符，也沒有它不會寫入的欄位。
// 其他每日摘要都是使用者的。只看這一筆，因此任何設備與狀態目錄的判定都相同。
func (e Entry) automatic() bool {
	return e.Sum != "" && e.Sum == e.sum() && !e.added && e.Kind == "daily" && (e.Status == "active" || e.Status == "archived") &&
		len(e.Scope) == 1 && slices.Equal(e.Scope, e.Sources) && len(e.extra)+len(e.twice)+len(e.Exceptions) == 0 &&
		e.Level+e.Reason+e.Time+e.Replaces == ""
}

// sum 綁定識別、專案、標題與正文。只有 dailyChange 可以用它設定 Sum，由現有內容重算會把使用者的一筆變成 Munin 的。
func (e Entry) sum() string {
	return shortHash(slices.Concat([]string{e.ID}, e.Scope, []string{e.Title, e.Body})...)
}

// SaveEntry 在記憶庫鎖內將一筆條目寫入檔案，檔案不存在時建立。path 須在已接入的記憶庫內。
// seen 是呼叫端讀到的版本，新增條目時為空字串，與現況不符時回傳 ErrVersionChanged。
func SaveEntry(runtimeRoot, path, seen string, e Entry) (err error) {
	defer conceal(runtimeRoot, &err)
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
// 不同 Runtime Root 共用同一份實體記憶庫時（例如 Windows 與 WSL），另以 Git 目錄內的鎖協調。
// 等待期間已改接其他記憶庫時拒絕。
func lockLibrary(runtimeRoot string) (unlock func(), err error) {
	release, err := Lock(filepath.Join(runtimeRoot, "library.lock"))
	if err != nil {
		return nil, err
	}
	shared := func() {}
	if err = refreshConfig(runtimeRoot); err == nil {
		var dataRoot string
		if dataRoot, err = ConnectedDataRoot(runtimeRoot); err == nil {
			shared, err = lockShared(dataRoot)
		}
	}
	if err == nil { // 等待另一個環境時也可能改接
		if err = refreshConfig(runtimeRoot); err != nil {
			shared()
		}
	}
	if err != nil {
		release()
		return nil, err
	}
	forget := func(held int) {
		firstSeen.Lock()
		firstSeen.held, firstSeen.libraries = firstSeen.held+held, nil
		firstSeen.Unlock()
	}
	forget(1)
	return func() { forget(-1); shared(); release() }, nil
}

// firstSeen 是持有記憶庫鎖之後第一次讀到的記憶庫，是之後準備與每一次核對的基準。
// 準備時才重新取得的話，讀取之後被換掉的名稱、搬走的條目或換掉的記憶庫，會被當成原本就是那樣。取得與釋放鎖時清除。
// shortcut: 以套件變數由 markdownFiles 與 loadEntries 帶到 prepareEdits，所有讀取與寫入的路徑才不必各自傳遞；同一個程序要同時持有兩把記憶庫鎖時改為由呼叫端傳遞。
var firstSeen struct {
	sync.Mutex
	held      int
	libraries []*seenLibrary
}

// seenLibrary 是一個記憶庫第一次讀到的狀態。
type seenLibrary struct {
	root, realRoot string
	folder         fs.FileInfo            // 記憶庫目錄的識別，換成另一個內容相同的目錄時才分得出來
	names          map[string][]seenName  // 檔案的實際位置 → 指到它的每一個名稱
	folders        map[string]fs.FileInfo // 名稱 → 它所在目錄的識別
	entries        map[string][]Entry     // 檔案的實際位置 → 第一次讀到的條目，由 loadEntries 記下
}

// AfterListing 在列舉記憶庫的檔案之後呼叫。只供測試模擬其他程式在讀取與準備之間的改動，正式執行時不改變。
var AfterListing = func(root string) {}

// seenLibraryAt 找出 root 的基準，沒有時為 nil。名稱或實際位置相同都是同一個記憶庫，
// 因此同一個名稱後來指到別處時仍會找到原本的基準，由 unchanged 回報。
func seenLibraryAt(root string) *seenLibrary {
	firstSeen.Lock()
	defer firstSeen.Unlock()
	if len(firstSeen.libraries) == 0 { // 沒有持鎖的讀取不必解析位置
		return nil
	}
	return seenLibraryIn(root, realPath(root))
}

// seenLibraryIn 是 seenLibraryAt，須已鎖定 firstSeen。
func seenLibraryIn(root, realRoot string) *seenLibrary {
	for _, l := range firstSeen.libraries {
		if l.root == root || l.realRoot == realRoot {
			return l
		}
	}
	return nil
}

// sawFiles 記下第一次列舉的結果，見 firstSeen。
func sawFiles(root, realRoot string, files []markdown) {
	firstSeen.Lock()
	defer firstSeen.Unlock()
	if firstSeen.held == 0 || seenLibraryIn(root, realRoot) != nil {
		return
	}
	l := &seenLibrary{root: root, realRoot: realRoot, names: map[string][]seenName{}, folders: map[string]fs.FileInfo{}, entries: map[string][]Entry{}}
	seen := map[string]fs.FileInfo{}
	identity := func(path string) fs.FileInfo {
		info, known := seen[path]
		if !known {
			if info, _ = os.Stat(path); info != nil {
				os.SameFile(info, info) // Windows 在第一次比較時才由路徑取得識別，現在就取得，之後才比得出目錄被換過
			}
			seen[path] = info
		}
		return info
	}
	l.folder = identity(root)
	for _, f := range files {
		name, real := filepath.Join(root, filepath.FromSlash(f.name)), filepath.Join(realRoot, filepath.FromSlash(f.real))
		links, _ := followLinks(name)
		l.folders[name] = identity(filepath.Dir(name))
		l.names[real] = append(l.names[real], seenName{name, links})
	}
	firstSeen.libraries = append(firstSeen.libraries, l)
}

// sawEntries 記下第一次由檔案讀到的條目，real 是相對於記憶庫的實際位置。l 可以為 nil。
func (l *seenLibrary) sawEntries(real string, entries []Entry) {
	if l == nil {
		return
	}
	firstSeen.Lock()
	defer firstSeen.Unlock()
	if key := filepath.Join(l.realRoot, filepath.FromSlash(real)); l.entries[key] == nil {
		l.entries[key] = append([]Entry{}, entries...)
	}
}

// changedFile 是其他程式在命令執行期間改過 path 的錯誤。
func changedFile(path string) error {
	return &fileError{path, "檔案在命令執行期間被其他程式改過，保留它目前的內容。請查看後重新執行：" + path}
}

// unchanged 確認記憶庫仍在第一次讀到的位置，而且當時的每一個名稱都還指到原本的地方。
// 不只核對這次改寫的檔案：另一個連結改指到含相同條目的檔案後，會再次提供已經移除的內容。
// 檔案本身被內容相同的新檔案取代（編輯器存檔）不算，目錄被換成另一個目錄則算。
func (l *seenLibrary) unchanged() error {
	if err := l.located(nil); err != nil {
		return err
	}
	firstSeen.Lock()
	defer firstSeen.Unlock()
	now := linksNow{}
	for _, names := range l.names {
		for _, n := range names {
			links, folder, err := now.of(n.path)
			if was := l.folders[n.path]; err != nil || !slices.Equal(links, n.links) || was != nil && (folder == nil || !os.SameFile(folder, was)) {
				return changedFile(n.path)
			}
		}
	}
	return nil
}

// located 確認記憶庫仍是第一次讀到的那一個目錄，names 所在的目錄也沒有被換成另一個。l 可以為 nil。
// 每個檔案的每一次核對都用它，含還原。它不核對不相干的名稱：記憶庫被換成另一個內容相同的目錄時，那裡的檔案看起來像是已經改回原樣，
// 其實這次改寫的是被搬走的那一個，不能當成已經還原，也不能寫進換上來的記憶庫。
func (l *seenLibrary) located(names []seenName) error {
	if l == nil {
		return nil
	}
	if l.folder != nil { // 第一次讀取時記憶庫還不存在的話，沒有位置可以核對
		if info, err := os.Stat(l.root); err != nil || !os.SameFile(info, l.folder) || realPath(l.root) != l.realRoot {
			return changedFile(l.root)
		}
	}
	for _, n := range names {
		if was := l.folders[n.path]; was != nil {
			if folder, err := os.Stat(filepath.Dir(n.path)); err != nil || !os.SameFile(folder, was) {
				return changedFile(n.path)
			}
		}
	}
	return nil
}

// linksNow 取得許多名稱現在的 followLinks 結果，同一個目錄只解析一次。每個檔案都由根目錄逐層解析的話，檔案多時每次寫入都明顯變慢。
type linksNow map[string]*struct {
	links []string // 目錄的 followLinks 結果，最後是它的實際位置
	info  fs.FileInfo
	err   error
}

// of 回傳 followLinks(path) 與所在目錄的識別。目錄解開之後已經沒有連結，因此只需要再看檔名本身是不是連結。
func (now linksNow) of(path string) (links []string, folder fs.FileInfo, err error) {
	dir := filepath.Dir(path)
	d := now[dir]
	if d == nil {
		d = new(struct {
			links []string
			info  fs.FileInfo
			err   error
		})
		d.links, d.err = followLinks(dir)
		d.info, _ = os.Stat(dir)
		now[dir] = d
	}
	if d.err == nil {
		at := filepath.Join(d.links[len(d.links)-1], filepath.Base(path))
		if info, failed := os.Lstat(at); failed == nil && info.Mode()&fs.ModeSymlink == 0 || errors.Is(failed, fs.ErrNotExist) {
			return append(slices.Clone(d.links[:len(d.links)-1]), at), d.info, nil
		}
	}
	links, err = followLinks(path) // 檔名本身是連結，或目錄無法確認
	return links, d.info, err
}

func saveEntry(dataRoot, path, seen string, e Entry) error {
	change, err := entryChange(dataRoot, path, seen, e)
	if err != nil {
		return err
	}
	edits, err := prepareEdits(dataRoot, change)
	if err != nil {
		return err
	}
	defer closeFolders(edits)
	return writeFiles(edits, nil)
}

// fileChange 是對一個檔案的改寫，path 是完整路徑，檔案可以尚未建立。
type fileChange struct {
	path string
	edit func(*Document) error
}

// entryChange 是 saveEntry 的改寫。位置與條目不符時為錯誤，版本在讀取檔案後核對。
func entryChange(dataRoot, path, seen string, e Entry) (fileChange, error) {
	return fileChange{path, func(doc *Document) error {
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
	}}, checkPlace(dataRoot, path, e)
}

// fileEdit 是一個檔案已通過全部檢查、尚未寫入的改寫。
type fileEdit struct {
	path, real string       // real 是解開連結後的位置，寫入這裡才會保留使用者設定的符號連結
	names      []seenName   // path 與讀取時指到同一個檔案的其他名稱。只核對 path 時，另一個名稱變成獨立的檔案後仍會提供舊的內容
	seen       *seenLibrary // 第一次讀到的記憶庫，每一次核對都確認它與這個檔案所在的目錄仍是原本的那一個
	undo       bool         // 還原用的改寫。不核對整個記憶庫的名稱，不相干的改動不該擋住還原
	before     []byte
	after      *Document
	exists     bool
	remove     bool // 改寫後沒有內容，不留下空檔
	whole      bool // 由同步指定存在與否，空檔的新增與移除也算變更

	// 由 writeFiles 記下，供 unwrite 還原。
	written bool
	made    []madeFolder // 為這個檔案建立的目錄，上層在前，由 unwrite 移除
	inside  []madeFolder // 這次建立、這個檔案在其中的每一層目錄，含為同一批其他檔案建立的
}

// seenName 是檔案的一個名稱。links 是它經過的每一個連結的指向，最後是實際位置，見 followLinks。
type seenName struct {
	path  string
	links []string
}

// madeFolder 是這次建立的目錄。保持開啟，系統才不會把同一個識別再給別的目錄。由 unwrite 或 closeFolders 關閉。
type madeFolder struct {
	path string
	open *os.File
}

// asFolder 讓系統把 path 當成目錄開啟。位置被換成具名管道時直接失敗，不會等待寫入端。
func asFolder(path string) string { return path + string(filepath.Separator) + "." }

// afterMkdir 在建立目錄之後、取得它的識別以前呼叫，只供測試。
var afterMkdir = func(path string) {}

// closeFolders 關閉這次建立的目錄，在不再需要還原時呼叫，之後不能再 unwrite。
func closeFolders(edits []*fileEdit) {
	for _, e := range edits {
		for _, m := range e.made {
			m.open.Close()
		}
		e.made, e.inside = nil, nil
	}
}

// ours 表示這個位置仍是這次建立的目錄，不是其他程式另外建立的同名目錄。
func (m madeFolder) ours() bool {
	made, err := m.open.Stat()
	now, failed := os.Lstat(m.path)
	return err == nil && failed == nil && os.SameFile(made, now)
}

// openRegular 與 os.Open 相同，但不開啟具名管道、裝置等特殊檔案。讀取它們可能一直等待，而命令正持有鎖。
func openRegular(path string) (*os.File, error) {
	special := func(info fs.FileInfo) error {
		if info.Mode().IsRegular() || info.IsDir() { // 目錄由讀取回報原因
			return nil
		}
		return &fs.PathError{Op: "read", Path: path, Err: errors.New("不是一般檔案，未讀取")}
	}
	if info, err := os.Stat(path); err == nil {
		if err := special(info); err != nil {
			return nil, err
		}
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0) // 辨識之後才被換成具名管道時也不等待
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err == nil {
		err = special(info)
	}
	if err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

// readRegular 與 os.ReadFile 相同，但不讀取特殊檔案。
func readRegular(path string) ([]byte, error) {
	file, err := openRegular(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(file)
}

// ReadRegular 供其他模組讀取使用者指定的檔案與本機狀態，與 os.ReadFile 相同，但遇到具名管道、裝置等特殊檔案時不等待，直接回報錯誤。
func ReadRegular(path string) ([]byte, error) { return readRegular(path) }

// prepareEdits 讀取並改寫檔案，執行寫入以前的全部檢查，不變更任何檔案，須持有記憶庫鎖。所有記憶檔案的寫入都經過這裡與 writeFiles。
// 一項操作的全部改寫須一次傳入。不同名稱指向同一個檔案時依序合成一次，後者才不會蓋過前者。
func prepareEdits(dataRoot string, changes ...fileChange) ([]*fileEdit, error) {
	var edits []*fileEdit
	files, _, _ := markdownFiles(dataRoot)
	realRoot := realPath(dataRoot)
	library := seenLibraryAt(dataRoot)
	var seen map[string][]seenName
	if library != nil {
		if err := library.unchanged(); err != nil {
			return nil, err
		}
		seen = library.names
	}
	changed := changedFile
	first := map[string]string{} // 第一次讀取時的名稱 → 當時的實際位置
	for real, names := range seen {
		for _, n := range names {
			first[n.path] = real
		}
	}
	name := func(e *fileEdit, path string) error {
		if slices.ContainsFunc(e.names, func(n seenName) bool { return n.path == path }) {
			return nil
		}
		links, unsure := followLinks(path)
		// 第一次讀取時這個名稱指到別的檔案，或列舉之後才被換掉。指向相同的已在基準中，不會到這裡。
		if was, known := first[path]; unsure == nil && (known && was != e.real || realPath(path) != e.real) {
			return changed(path)
		}
		e.names = append(e.names, seenName{path, links})
		return unsure
	}
	for _, c := range changes {
		if err := checkPrivatePath(dataRoot, c.path); err != nil {
			return nil, err
		}
		real := realPath(c.path)
		i := slices.IndexFunc(edits, func(e *fileEdit) bool { return e.real == real })
		if i < 0 {
			data, err := readRegular(c.path)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return nil, err
			}
			if _, dangling := os.Lstat(c.path); err != nil && dangling == nil { // 寫入會取代使用者的連結
				return nil, &fileError{c.path, "檔案是失效的符號連結，未變更。請使用者檢查連結：" + c.path}
			}
			doc, invalid := parseText(c.path, data)
			if invalid != nil {
				return nil, invalid
			}
			i, edits = len(edits), append(edits, &fileEdit{path: c.path, real: real, seen: library, before: data, after: doc, exists: err == nil})
			if library != nil { // 第一次讀到的條目都還在這個檔案，而且沒有改過。被搬到別處時，移除會找不到而誤以為已經完成
				now := doc.Entries()
				for _, was := range library.entries[real] {
					if !slices.ContainsFunc(now, func(e Entry) bool { return e.ID == was.ID && e.Version() == was.Version() }) {
						return nil, changed(c.path)
					}
				}
			}
			for _, n := range seen[real] { // 基準是第一次讀取時的名稱與指向，現在不同或檔案已經不在，就是讀取之後被改過
				if links, failed := followLinks(n.path); err != nil || failed != nil || !slices.Equal(links, n.links) || realPath(n.path) != real {
					return nil, changed(n.path)
				}
				edits[i].names = append(edits[i].names, n)
			}
			if err := name(edits[i], c.path); err != nil {
				return nil, err
			}
			for _, f := range files { // 讀取時經過的每一個名稱，loadEntries 只留下其中一個
				if filepath.Join(realRoot, filepath.FromSlash(f.real)) != real {
					continue
				}
				if err := name(edits[i], filepath.Join(dataRoot, filepath.FromSlash(f.name))); err != nil {
					return nil, err
				}
			}
		}
		if err := name(edits[i], c.path); err != nil {
			return nil, err
		}
		if err := c.edit(edits[i].after); err != nil {
			return nil, err
		}
	}
	for _, e := range edits {
		// 讀取不提供起始標記之後的內容，因此條目不能寫到那裡，標記也不能移除、取代或搬移，否則後面的內容會變成可以讀取。
		if ParseDocument(e.before).protected() != ParseDocument(e.after.Bytes()).protected() {
			return nil, maskedError(e.path)
		}
		file, err := fileAt(dataRoot, e.path)
		if err != nil {
			return nil, err
		}
		if err := guardOverviews(dataRoot, e.path, file, ParseDocument(e.before), e.after); err != nil {
			return nil, err
		}
		// 根文件與使用者的連結所指向的檔案保留空檔。
		e.remove = e.exists && len(e.after.Bytes()) == 0 && filepath.Dir(e.path) != filepath.Clean(dataRoot) && !file.linked(dataRoot)
	}
	return edits, nil
}

// ErrNotRestored 表示寫入到一半失敗，而且沒有完全還原。
var ErrNotRestored = errors.New("已改寫的檔案未能全部還原，請使用者檢查")

// writeFiles 寫入 prepareEdits 的結果。每個檔案都先在原目錄寫好暫存檔，確認能改寫、也沒有被其他程式改過，才變更第一個檔案。
// 記憶庫鎖擋不住使用者的編輯器，因此每個檔案在取代之前都再核對一次。最後一次核對與取代之間仍有極短的空隙，見 docs/memory-write.md。
// 任何一步失敗時還原檔案、內容與目錄，但不還原權限、硬連結與 ready 的結果。ready 在確認之後、變更之前執行，可以為 nil。
func writeFiles(edits []*fileEdit, ready func() error) (err error) {
	// 複製後才略過沒有變化的檔案，呼叫端還要用原來的清單回報結果。
	edits = slices.DeleteFunc(slices.Clone(edits), func(e *fileEdit) bool { return !e.whole && string(e.after.Bytes()) == string(e.before) })
	defer func() {
		if err == nil {
			return
		}
		if failed := unwrite(edits); failed != nil {
			err = errors.Join(err, failed)
		}
	}()
	temps := make([]string, len(edits))
	for i, e := range edits {
		dir := filepath.Dir(e.path)
		var missing []string
		for at := dir; ; at = filepath.Dir(at) {
			if _, err := os.Lstat(at); !errors.Is(err, fs.ErrNotExist) {
				break
			}
			missing = append(missing, at)
		}
		for _, at := range slices.Backward(missing) {
			if os.Mkdir(at, 0o700) != nil { // 其他程式剛建立的不算，失敗的原因由 MkdirAll 回報
				continue
			}
			afterMkdir(at)
			// 建立與開啟是兩個動作，這之間被換成另一個目錄時無法分辨，見 docs/memory-write.md 的界線。
			open, err := os.Open(asFolder(at))
			if err != nil {
				return &fileError{at, "目錄在命令執行期間被其他程式換過，保留目前的目錄：" + at}
			}
			e.made = append(e.made, madeFolder{at, open})
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		folder, err := os.OpenRoot(asFolder(filepath.Dir(e.real))) // 目錄被其他程式搬走時，仍能移除其中的暫存檔
		if err != nil {
			return err
		}
		defer folder.Close()
		if temps[i], err = writeTemp(e.real, e.after.Bytes()); err != nil {
			return err
		}
		defer folder.Remove(filepath.Base(temps[i]))
	}
	var made []madeFolder
	for _, e := range edits {
		made = append(made, e.made...)
	}
	// 依實際位置與目錄的識別判斷，不比較路徑的文字：同一個目錄可以經由連結以不同的名稱到達。
	for _, e := range edits {
		for dir := filepath.Dir(e.real); len(made) > 0; dir = filepath.Dir(dir) {
			at, err := os.Stat(dir)
			for _, m := range made {
				if info, failed := m.open.Stat(); err == nil && failed == nil && os.SameFile(info, at) {
					e.inside = append(e.inside, m)
				}
			}
			if dir == filepath.Dir(dir) {
				break
			}
		}
	}
	if ready != nil {
		if err := ready(); err != nil {
			return err
		}
	}
	untouched := func() error { // 每次都核對全部檔案，已寫入的須仍是寫入的結果，才不會在新的一份不見之後移除舊的
		if len(edits) > 0 && edits[0].seen != nil && !edits[0].undo {
			if err := edits[0].seen.unchanged(); err != nil {
				return err
			}
		}
		for _, e := range edits {
			if e.written {
				e = e.reverse()
			}
			if err := e.untouched(); err != nil {
				return err
			}
		}
		return nil
	}
	if err := untouched(); err != nil {
		return err
	}
	for i, e := range edits {
		if err := BeforeWrite(e.real, e.remove); err != nil {
			return err
		}
		if err := untouched(); err != nil {
			return err
		}
		if e.remove {
			err = os.Remove(e.real)
		} else {
			err = os.Rename(temps[i], e.real)
		}
		if err != nil {
			return err
		}
		e.written = true
	}
	firstSeen.Lock()
	for _, e := range edits { // 這次自己改寫的條目與移除的檔案，之後不再以原本的為基準
		if e.seen != nil {
			delete(e.seen.entries, e.real)
			if e.remove {
				delete(e.seen.names, e.real)
			}
		}
	}
	firstSeen.Unlock()
	return nil
}

// reverse 是把寫入的結果改回原樣的改寫，帶著同樣的名稱與目錄，核對時才知道檔案仍是這次寫入的那一個。
func (e *fileEdit) reverse() *fileEdit {
	return &fileEdit{path: e.path, real: e.real, names: e.names, seen: e.seen, undo: true, inside: e.inside, before: e.after.Bytes(), after: ParseDocument(e.before), exists: !e.remove, remove: !e.exists, whole: e.whole}
}

// untouched 確認目前的目錄項目與準備時相同：每一個名稱經過的連結與指向、檔案存不存在、是不是一般檔案、內容，以及它所在而由這次建立的目錄。
// 只比內容不夠，例如連結換成內容相同的一般檔案時，寫入原本的位置之後，讀取仍會提供舊的內容。只改時間或權限不算。
func (e *fileEdit) untouched() error {
	changed := &fileError{e.path, "檔案在命令執行期間被其他程式改過，保留它目前的內容。請查看後重新執行：" + e.path}
	// 記憶庫被換成另一個內容相同的目錄時，這個位置的檔案看起來沒有改變，其實不是原本的那一個。還原到最後一次核對都要確認。
	if err := e.seen.located(e.names); err != nil {
		return err
	}
	for _, n := range e.names {
		if links, err := followLinks(n.path); err != nil || !slices.Equal(links, n.links) {
			return &fileError{n.path, "檔案在命令執行期間被其他程式改過，保留它目前的內容。請查看後重新執行：" + n.path}
		}
	}
	if slices.ContainsFunc(e.inside, func(m madeFolder) bool { return !m.ours() }) {
		return changed
	}
	info, err := os.Lstat(e.real)
	switch {
	case errors.Is(err, fs.ErrNotExist) && !e.exists:
		return nil
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return err
	case err != nil || !e.exists || !info.Mode().IsRegular():
		return changed
	}
	data, err := readRegular(e.real)
	if err != nil {
		return err
	}
	if string(data) != string(e.before) {
		return changed
	}
	return nil
}

// unwrite 還原 writeFiles 已完成的改寫，用於之後的步驟失敗時，仍須持有記憶庫鎖。
// 只還原仍是這次寫入的結果的檔案，之後又被其他程式改過的保留並回報。目錄只移除這次建立的那一個，而且須是空的。
func unwrite(edits []*fileEdit) (failed error) {
	for _, e := range slices.Backward(edits) {
		if !e.written {
			continue
		}
		e.written = false
		target := &fileEdit{path: e.path, real: e.real, names: e.names, seen: e.seen, inside: e.inside, before: e.before, exists: e.exists}
		if target.untouched() == nil { // 使用者已自行改回
			continue
		}
		back := e.reverse()
		if err := back.untouched(); err != nil { // 先核對，才不會在其他程式的目錄建立暫存檔
			failed = errors.Join(failed, err)
			continue
		}
		failed = errors.Join(failed, writeFiles([]*fileEdit{back}, nil))
		closeFolders([]*fileEdit{back})
	}
	for _, e := range slices.Backward(edits) {
		for _, dir := range slices.Backward(e.made) { // 上層在前，因此由內而外移除
			ours := dir.ours()
			dir.open.Close() // Windows 不能移除開啟中的目錄
			if _, err := os.Lstat(dir.path); errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if !ours {
				failed = errors.Join(failed, &fileError{dir.path, "目錄在命令執行期間被其他程式換過，保留目前的目錄：" + dir.path})
			} else if err := syscall.Rmdir(dir.path); err != nil { // 不會移除檔案
				failed = errors.Join(failed, &fs.PathError{Op: "remove", Path: dir.path, Err: err})
			}
		}
		e.made, e.inside = nil, nil
	}
	if failed != nil {
		return errors.Join(ErrNotRestored, failed)
	}
	return nil
}

// maskedIn 代表檔案中起始標記之後的內容。內容不能讀取，因此只有位置。
func maskedIn(path string) StoredEntry { return StoredEntry{Entry{afterPEM: true}, path} }

// maskedError 表示寫入會用到或影響起始標記之後的內容。path 不是完整路徑時，已由呼叫端決定能說到哪一層。
func maskedError(path string) error {
	text := "檔案內有 PEM 的起始標記，讀取不提供標記之後的內容，未變更。" + maskedAdvice + "：" + path
	if !filepath.IsAbs(path) {
		return errors.New(text)
	}
	return &fileError{path, text}
}

// checkMasked 拒絕含起始標記的檔案。讀不到的檔案由之後的步驟回報。
func checkMasked(path string) error {
	if data, err := readRegular(path); err == nil && hasPEM(string(data)) {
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
			return &fileError{at, at + " 是連結或特殊檔案，本機限定內容可能因此被同步，未寫入。private/ 內請使用真正的目錄與檔案"}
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
