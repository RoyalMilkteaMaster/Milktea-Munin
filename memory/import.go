package memory

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// 匯入使用的一般偏好，可用值見 docs/settings.md。
const (
	keyMemorySources = "memory_sources"
	SourcesBoth      = "both"
	SourcesDaily     = "daily"
	SourcesImport    = "import"

	keyHistoryImport = "history_import"
	HistoryIndex     = "index"
	HistoryOff       = "off"
	HistoryFull      = "full"

	keyConflicts      = "conflict_handling"
	ConflictsEvidence = "evidence"
	ConflictsAsk      = "ask"
	ConflictsNewest   = "newest"
)

// KeeperPrompt 是 Keeper 交給 AI 的指示開頭，由此認出不應匯入的維護對話。
const KeeperPrompt = "這是 Munin Keeper 的排程喚醒"

const (
	// ImportBudget 是一次列出待分類內容的估算 Tokens。這不是日常讀取，只在使用者要求匯入時使用。
	ImportBudget = 2000

	maxMessage  = 2000 // 單則訊息最多顯示的字數
	maxTitle    = 60
	relatedMost = 3
)

// choice 取得一般偏好，第一個可用值是產品預設。
func (a *Access) choice(key string, valid ...string) (string, error) {
	value, _, err := a.Preference(key, valid[0])
	if err == nil && !slices.Contains(valid, value) {
		err = InvalidInput(fmt.Sprintf("設定 %s 的值 %q 無效，須為 %s", key, value, strings.Join(valid, "、")))
	}
	return value, err
}

// in 以另一個專案的設定取值，授權等級不變。
func (a *Access) in(project string) *Access {
	b := *a
	b.context.Project = project
	return &b
}

// ImportKind 限定這次處理的內容。
type ImportKind string

const (
	ImportNotes ImportKind = "notes" // 原生記憶與指定文件
	ImportChats ImportKind = "chats" // 歷史對話
)

// ImportRequest 描述一次匯入。來源的授權範圍一律有效，這裡的條件只能再縮小。
type ImportRequest struct {
	RuntimeRoot string
	Context     Context
	Here        string     // 這台電腦的環境識別，本機來源沿用它
	Kind        ImportKind // 空字串表示全部
	Sources     []string   // 來源種類或識別，空的表示全部
	AI          string
	ImportRange
	DryRun bool // 只檢查有沒有增量，不寫入任何檔案
}

func (r ImportRequest) filtered() bool {
	return len(r.Sources) > 0 || r.AI != "" || !r.ImportRange.equal(ImportRange{})
}

// Candidate 是需要語意判斷的一項。文字已去敏，只供分類。
type Candidate struct {
	Refs    []string // 處理時使用的代號，內容相同的多個來源合為一項
	Source  string
	Place   string
	Project string // 空字串表示不明，None 表示未登記
	Date    string
	Text    string
	Hidden  bool // 有疑似憑證的部分未提供
	More    bool // 對話還有後續內容，處理後再次匯入時提供
	Chat    bool
	Related []StoredEntry // 先前由同一來源匯入，或文字相近的既有內容
}

// ImportReport 只記錄實際發生的事。
type ImportReport struct {
	Candidates []Candidate
	Indexed    int // 新增或更新索引的對話
	Duplicates int // 已有相同內容，不重複保存
	Own        int // Munin 自己的輸出
	Withheld   int // 全部內容疑似含憑證
	Restricted int // 授權不允許或來自隨拋聊天
	Pending    int // 記憶庫中待使用者確認的項目
	Changed    bool
	Sources    []string // 這次讀取的來源
	Gaps       []string
}

// importScan 是一次讀取來源的共同狀態。讀取期間不持有鎖，寫入前以新的授權與紀錄重新核對。
type importScan struct {
	ImportRequest
	access   *Access
	dataRoot string
	sources  []ImportSource
	record   importRecord
	entries  []StoredEntry
	taken    map[string]string // 由條目來源得知已匯入的版本
	roots    []string
	settings string            // 影響處理方式的設定，改變時重新核對所有對話
	projects map[string]string // 目錄所屬的專案
	accounts map[string]string // 來源所屬的帳號

	report  *ImportReport
	seen    map[string]bool
	changes map[string]importedItem
	groups  map[string]int
	chats   []indexedChat
}

// origin 是一個項目原本的情境，寫入前須再次核對。
type origin struct {
	contexts []Context
	projects []string // 已登記的專案
	project  string   // 供取用設定與顯示，涉及多個時為第一個
}

func (o origin) scope() []string {
	if len(o.projects) == 0 {
		return []string{"global"}
	}
	var scope []string
	for _, id := range o.projects {
		scope = append(scope, scopeProject+id)
	}
	return scope
}

// allowed 核對內容能否保存在這台電腦。唯讀、隔離與隨拋對話在這裡排除，之後的步驟都看不到它們。
func (o origin) allowed(a *Access, op Operation) error {
	return a.Check(op, Resource{Path: LocalState, Scope: o.scope(), Origins: o.contexts})
}

func newImportScan(r ImportRequest) (*importScan, error) {
	if err := r.validate(); err != nil {
		return nil, err
	}
	config, dataRoot, err := openLibrary(r.RuntimeRoot)
	if err != nil {
		return nil, err
	}
	if r.Context.Project = foldTag(r.Context.Project); r.Context.Project == "" {
		r.Context.Project = identify(r.RuntimeRoot, r.Context.Dir)
	}
	s := &importScan{ImportRequest: r, dataRoot: dataRoot, report: &ImportReport{}, projects: map[string]string{}, accounts: map[string]string{},
		seen: map[string]bool{}, changes: map[string]importedItem{}, groups: map[string]int{}}
	if s.access, err = OpenAccess(r.RuntimeRoot, r.Context); err != nil {
		return nil, err
	}
	if err := s.access.Check(Read, Resource{}); err != nil {
		return nil, err
	}
	if s.sources, err = importSources(config); err != nil {
		return nil, err
	}
	if s.record, err = loadImportRecord(r.RuntimeRoot); err != nil {
		return nil, err
	}
	if s.entries, _, err = loadEntries(dataRoot); err != nil {
		return nil, err
	}
	s.taken = importedFrom(s.entries)
	locations, err := projectLocations(config)
	if err != nil {
		return nil, err
	}
	for _, l := range locations {
		s.roots = append(s.roots, l.Root)
	}
	shared, err := os.ReadFile(filepath.Join(dataRoot, settingsFile))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	s.settings = shortHash(string(config[keyPreferences]), string(config[keyProjectLocations]), string(shared))
	return s, nil
}

// Import 讀取已授權來源的增量：建立歷史索引，略過重複與 Munin 自己的輸出，並列出需要語意判斷的項目。
// 不呼叫模型，也不直接保存待分類的內容。
func Import(r ImportRequest) (*ImportReport, error) {
	s, err := newImportScan(r)
	if err != nil {
		return nil, err
	}
	if err := s.access.Check(Write, Resource{Path: LocalState}); err != nil {
		return nil, err
	}
	for _, name := range r.Sources {
		if !slices.ContainsFunc(s.sources, func(src ImportSource) bool { return src.Format == name || src.ID() == name }) {
			return nil, InvalidInput("沒有這個已授權的來源，執行 munin memory-import-source 可查看：" + name)
		}
	}
	for _, src := range s.sources {
		if f := importFormats[src.Format]; !s.selected(src, f) {
			continue
		}
		on, err := s.enabled(src)
		if err != nil {
			return nil, err
		}
		if !on {
			gap := "記憶來源設為只用日常工作，沒有讀取原生記憶與指定文件"
			if importFormats[src.Format].chats {
				gap = "歷史對話設為不處理，沒有讀取對話"
			}
			s.gap(gap)
			continue
		}
		s.report.Sources = append(s.report.Sources, src.Name())
		if err := s.read(src, s.unchanged(src), func(item sourceItem) error { return s.consider(src, item) }); err != nil {
			return nil, err
		}
	}
	s.report.Pending = s.countPending(s.entries)
	found := s.report
	found.Changed = found.changed()
	if r.DryRun || len(s.changes)+len(s.chats)+len(found.Candidates) == 0 {
		return s.report, nil
	}
	return s.report, s.commit()
}

func (s *importScan) countPending(entries []StoredEntry) (count int) {
	for _, e := range entries {
		if e.Status == "pending" && s.access.Check(Read, Resource{Path: e.Path, Scope: e.Scope}) == nil {
			count++
		}
	}
	return count
}

func (r *ImportReport) changed() bool {
	return len(r.Candidates)+r.Indexed+r.Duplicates+r.Own+r.Withheld > 0
}

func (s *importScan) selected(src ImportSource, f importFormat) bool {
	return (len(s.Sources) == 0 || slices.Contains(s.Sources, src.Format) || slices.Contains(s.Sources, src.ID())) &&
		(s.AI == "" || strings.EqualFold(s.AI, f.ai)) &&
		(s.Kind == "" || (s.Kind == ImportChats) == f.chats)
}

func (s *importScan) gap(text string) {
	if !slices.Contains(s.report.Gaps, text) {
		s.report.Gaps = append(s.report.Gaps, text)
	}
}

// enabled 判斷來源是否需要讀取。設為關閉時不開啟檔案，除非有專案另外啟用。
func (s *importScan) enabled(src ImportSource) (bool, error) {
	key, off := keyMemorySources, SourcesDaily
	if importFormats[src.Format].chats {
		key, off = keyHistoryImport, HistoryOff
	}
	if value, err := s.access.in(None).choice(key, choicesOf(key)...); err != nil || value != off {
		return err == nil, err
	}
	file, err := readSettings(filepath.Join(s.dataRoot, settingsFile))
	if err != nil {
		return false, err
	}
	var projects map[string]map[string]string
	if err := decodeKey(file, keyProjectPreferences, &projects); err != nil {
		return false, err
	}
	for _, values := range projects {
		if value, ok := values[key]; ok && value != off {
			return true, nil
		}
	}
	return false, nil
}

func choicesOf(key string) []string {
	return map[string][]string{
		keyMemorySources: {SourcesBoth, SourcesDaily, SourcesImport},
		keyHistoryImport: {HistoryIndex, HistoryOff, HistoryFull},
		keyConflicts:     {ConflictsEvidence, ConflictsAsk, ConflictsNewest},
	}[key]
}

// setting 取得項目所屬專案適用的設定。
func (s *importScan) setting(key string, o origin) (string, error) {
	return s.access.in(o.project).choice(key, choicesOf(key)...)
}

// unchanged 判斷對話檔案與相關設定自上次處理後是否相同。
func (s *importScan) unchanged(src ImportSource) func(id, stamp string) bool {
	return func(id, stamp string) bool { return s.record[id].Stamp == s.stamp(src, stamp) }
}

func (s *importScan) stamp(src ImportSource, stamp string) string {
	return shortHash(stamp, s.settings, src.ImportRange.String())
}

// read 讀取一個來源。無法使用時列為缺口，不影響其他來源。只有 use 的錯誤會中止。
func (s *importScan) read(src ImportSource, skip func(id, stamp string) bool, use func(sourceItem) error) (failed error) {
	name := src.Name() + "（" + src.Path + "）"
	f, ok := importFormats[src.Format]
	own := func(path string) bool { return contains(s.dataRoot, path) || contains(s.RuntimeRoot, path) }
	if !ok || own(src.Path) {
		s.gap(name + "：不是可用的來源")
		return nil
	}
	r := &sourceReader{source: src, tag: src.Format, roots: s.roots, own: own, skip: skip}
	if f.chats {
		r.tag = f.ai + chatTag
	}
	r.yield = func(item sourceItem) {
		if failed == nil {
			failed = use(item)
		}
	}
	err := f.read(r)
	var path *fs.PathError
	switch {
	case errors.Is(err, fs.ErrNotExist):
		s.gap(name + "：找不到內容，可能尚未產生、已移走或未掛載")
	case errors.As(err, &path):
		s.gap(name + "：無法讀取")
	case err != nil:
		s.gap(name + "：" + err.Error())
	}
	if r.unreadable > 0 {
		s.gap(fmt.Sprintf("%s：%d 個檔案無法讀取", name, r.unreadable))
	}
	if r.unknown > 0 {
		s.gap(fmt.Sprintf("%s：%d 個對話沒有可辨識的內容，格式可能已改變", name, r.unknown))
	}
	return failed
}

// originOf 還原項目原本的存取情境。無法辨識的部分留空，由授權檢查採用該類最嚴的限制。
func (s *importScan) originOf(src ImportSource, item sourceItem) origin {
	f := importFormats[src.Format]
	if _, ok := s.accounts[src.ID()]; !ok {
		s.accounts[src.ID()] = sourceAccount(s.RuntimeRoot, src)
	}
	base := Context{AI: f.ai, Account: s.accounts[src.ID()], Environment: s.Here, Conversation: item.conversation}
	if s.Here == "wsl" && strings.HasPrefix(realPath(src.Path), "/mnt/") {
		base.Environment = "" // 可能是 Windows 端的資料
	}
	var o origin
	switch {
	case len(item.dirs) > 0:
		for _, dir := range item.dirs {
			c := base
			c.Dir, c.Project = dir, s.projectAt(dir)
			o.contexts = append(o.contexts, c)
		}
	case f.chats && len(f.folders) == 0 && item.stamp == "":
		// 匯出檔來自平台的網頁或應用程式，沒有工作目錄，也不屬於這台電腦的專案與環境。
		base.Project, base.Environment, base.Ephemeral = None, None, "0"
		o.contexts = []Context{base}
	default:
		o.contexts = []Context{base}
	}
	for _, c := range o.contexts {
		if c.Project != "" && c.Project != None && !slices.Contains(o.projects, c.Project) {
			o.projects = append(o.projects, c.Project)
		}
	}
	if o.project = o.contexts[0].Project; len(o.projects) > 0 {
		o.project = o.projects[0]
	}
	return o
}

func (s *importScan) projectAt(dir string) string {
	id, ok := s.projects[dir]
	if !ok {
		if filepath.IsAbs(dir) {
			id = foldTag(identify(s.RuntimeRoot, dir))
		}
		s.projects[dir] = id
	}
	return id
}

// consider 依序檢查範圍、授權、設定、回流、敏感資料與重複，剩下的才成為待分類項目。
func (s *importScan) consider(src ImportSource, item sourceItem) error {
	if s.seen[item.id] || slices.ContainsFunc(s.Context.chain(), func(c Context) bool {
		return c.Conversation != "" && c.Conversation == item.conversation
	}) {
		return nil // 同一項已由另一個來源提供，或就是目前的對話
	}
	o := s.originOf(src, item)
	chat := importFormats[src.Format].chats
	if !s.inRange(src, &item, o) {
		return nil
	}
	if o.allowed(s.access, Write) != nil {
		s.report.Restricted++
		return nil
	}
	s.seen[item.id] = true
	if s.record[item.id].Excluded {
		return nil
	}
	if chat {
		return s.considerChat(src, item, o)
	}
	return s.considerNote(src, item, o)
}

func (s *importScan) inRange(src ImportSource, item *sourceItem, o origin) bool {
	if !src.coversProjects(o.scopeProjects()) || !s.coversProjects(o.scopeProjects()) {
		return false
	}
	if !importFormats[src.Format].chats {
		return src.covers(item.time) && s.covers(item.time)
	}
	total := len(item.messages)
	item.messages = slices.DeleteFunc(item.messages, func(m message) bool { return !src.covers(m.time) })
	// 這次的日期條件只選擇對話，不切割內容，否則較早的部分會被當成已處理。
	return total == 0 && !s.filtered() || slices.ContainsFunc(item.messages, func(m message) bool { return s.covers(m.time) })
}

// scopeProjects 供範圍比對，未登記或不明的部分也須列出，才不會被當成限定專案的內容。
func (o origin) scopeProjects() []string {
	var projects []string
	for _, c := range o.contexts {
		projects = append(projects, c.Project)
	}
	return projects
}

func (s *importScan) considerNote(src ImportSource, item sourceItem, o origin) error {
	if use, err := s.setting(keyMemorySources, o); err != nil || use == SourcesDaily {
		return err
	}
	item.text = plainText(item.text)
	version := shortHash(item.text)
	known, recorded := s.record[item.id]
	if seen := known.Seen; seen == version || !recorded && s.taken[item.id] == version {
		return nil
	}
	known.Seen = version
	if fromMunin(item.text) {
		s.changes[item.id] = known
		s.report.Own++
		return nil
	}
	text, hidden := redact(item.text)
	if text == "" {
		s.changes[item.id] = known
		s.report.Withheld++
		return nil
	}
	if slices.ContainsFunc(s.entries, func(e StoredEntry) bool {
		return e.Kind != "history" && !e.automatic() && gist(e.Body) == gist(item.text) && narrower(o.scope(), e.Scope) // Munin 的摘要會隨概覽停用，不代表已保存
	}) {
		s.changes[item.id] = known
		s.report.Duplicates++
		return nil
	}
	place, _ := redact(item.place)
	ref := item.id + "@" + version
	key := gist(item.text) + "\n" + strings.Join(o.scope(), "\n")
	if i, ok := s.groups[key]; ok && s.report.Candidates[i].Place == place {
		s.report.Candidates[i].Refs = append(s.report.Candidates[i].Refs, ref)
		return nil
	}
	s.groups[key] = len(s.report.Candidates)
	s.report.Candidates = append(s.report.Candidates, Candidate{Refs: []string{ref}, Source: src.Name(), Place: place, Project: o.project,
		Date: day(item.time), Text: text, Hidden: hidden, Related: s.related(item.id, text)})
	return nil
}

func (s *importScan) considerChat(src ImportSource, item sourceItem, o origin) error {
	mode, err := s.setting(keyHistoryImport, o)
	if err != nil || mode == HistoryOff {
		return err
	}
	known, recorded := s.record[item.id]
	before := known
	stamp := func() {
		if item.stamp != "" {
			known.Stamp = s.stamp(src, item.stamp)
		}
		if known != before {
			s.changes[item.id] = known
		}
	}
	if slices.ContainsFunc(item.messages, func(m message) bool { return m.user && strings.HasPrefix(m.text, KeeperPrompt) }) {
		s.report.Own++
		stamp()
		return nil
	}
	for i := range item.messages {
		item.messages[i].text = plainText(item.messages[i].text)
	}
	item.messages = slices.DeleteFunc(item.messages, func(m message) bool { return fromMunin(m.text) })
	if len(item.messages) == 0 {
		stamp()
		return nil
	}
	last := strconv.FormatInt(item.last(), 10)
	fresh := known.Indexed == "" || !reached(item.id, known.Indexed, last)
	if !fresh {
		delete(s.seen, item.id) // 其他來源可能有同一個對話較新的副本
	}
	if !fresh && known.Indexed != last {
		return nil // 較舊的副本
	}
	s.chats = append(s.chats, indexedChat{item: item, origin: o, name: src.Name(), fresh: fresh})
	if fresh {
		known.Indexed = last
		s.report.Indexed++
	}
	if mode != HistoryFull {
		stamp()
		return nil
	}
	if !recorded {
		known.Seen = s.taken[item.id]
	}
	c := Candidate{Source: src.Name(), Project: o.project, Chat: true}
	c.Place, _ = redact(item.title)
	var texts []string
	used := 0
	for i, m := range item.messages {
		if m.pos <= position(known.Seen) {
			continue
		}
		line, hidden := item.shown(i)
		if line == "" {
			c.Hidden = true
			continue
		}
		cost := EstimateTokens(line + "\n")
		if c.More = len(texts) > 0 && used+cost > ImportBudget; c.More {
			break
		}
		used += cost
		texts, c.Hidden, c.Date = append(texts, line), c.Hidden || hidden, day(m.time)
		c.Refs = []string{item.id + "@" + strconv.FormatInt(m.pos, 10)}
	}
	if len(texts) == 0 {
		if c.Hidden {
			s.report.Withheld++
		}
		known.Seen = last
		stamp()
		return nil
	}
	if !c.More { // 之後只剩未提供的訊息時，一併視為處理過
		c.Refs = []string{item.id + "@" + last}
	}
	c.Text = strings.Join(texts, "\n")
	c.Related = s.related(item.id, c.Text)
	s.report.Candidates, s.seen[item.id] = append(s.report.Candidates, c), true
	if known != before {
		s.changes[item.id] = known
	}
	return nil
}

// shown 是一則訊息供 AI 或使用者查看的文字，全部不能提供時為空字串。
func (i *sourceItem) shown(at int) (line string, hidden bool) {
	m := i.messages[at]
	text, hidden := redactAfter(i.before(at), m.text)
	if text == "" {
		return "", true
	}
	if utf8.RuneCountInString(text) > maxMessage {
		text = string([]rune(text)[:maxMessage]) + "…（節錄）"
	}
	who := "AI"
	if m.user {
		who = "使用者"
	}
	return who + "：" + text, hidden
}

// before 是前一則訊息的最後一行。它若在詢問密碼，這一則就可能是答案。
func (i *sourceItem) before(at int) string {
	if at == 0 {
		return ""
	}
	text := i.messages[at-1].text
	return text[strings.LastIndex(text, "\n")+1:]
}

func day(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Local().Format(time.DateOnly)
}

// plainText 去除控制字元，來源文字不能改變終端機的顯示。
func plainText(text string) string {
	return strings.Map(func(c rune) rune {
		if c < ' ' && c != '\n' && c != '\t' || c >= 0x7f && c < 0xa0 {
			return -1
		}
		return c
	}, text)
}

// redact 移除疑似憑證的部分。來源沒有經過使用者確認，因此只提到標示詞的一行與下一行也不提供。
// 沒有剩下任何內容時為空字串。
func redact(text string) (clean string, hidden bool) { return redactAfter("", text) }

// redactAfter 的 before 是接在 text 之前的一行，只用來判斷，不輸出。
func redactAfter(before, text string) (clean string, hidden bool) {
	lines := strings.Split(MaskSecrets(before+"\n"+text), "\n")
	mentioned := SecretWords(before) != ""
	left := false
	lines = lines[1:]
	for i, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		masked := strings.Contains(line, Hidden)
		mention := !masked && SecretWords(line) != ""
		if mention || mentioned {
			lines[i] = Hidden
		}
		hidden = hidden || masked || mention || mentioned
		left = left || !masked && !mention && !mentioned
		mentioned = mention
	}
	if !left {
		return "", hidden
	}
	return strings.Join(lines, "\n"), hidden
}

var muninOutput = regexp.MustCompile(`<!-- munin|Munin 啟動訊息|(?:共同記憶|操作前檢查|記憶查找)（本專案：|\bm-[0-9a-f]{16}\b`)

// fromMunin 認出 Munin 自己的輸出，避免記憶經由原生記憶或對話再匯回來。
func fromMunin(text string) bool { return muninOutput.MatchString(text) }

// related 找出可能同義或矛盾的既有內容，只用文字比對，語意由 AI 判斷。
func (s *importScan) related(id, text string) []StoredEntry {
	type match struct {
		StoredEntry
		score float64
	}
	var matches []match
	pairs := pairsOf(text)
	for _, e := range s.entries {
		if e.Kind == "history" || e.Status == "archived" || s.access.Check(Read, Resource{Path: e.Path, Scope: e.Scope}) != nil {
			continue
		}
		score := overlap(pairs, pairsOf(e.Title+" "+e.Body))
		if slices.ContainsFunc(e.Sources, func(source string) bool { return strings.HasPrefix(source, id+"@") }) {
			score = 2
		}
		if score >= 0.25 {
			matches = append(matches, match{e, score})
		}
	}
	slices.SortStableFunc(matches, func(a, b match) int { return cmp.Compare(b.score, a.score) })
	var found []StoredEntry
	for _, m := range matches[:min(relatedMost, len(matches))] {
		found = append(found, m.StoredEntry)
	}
	return found
}

func pairsOf(text string) map[string]bool {
	runes := []rune(gist(text))
	pairs := map[string]bool{}
	for i := 1; i < len(runes); i++ {
		pairs[string(runes[i-1:i+1])] = true
	}
	return pairs
}

// overlap 是共有的相鄰字組占較短一方的比例。
func overlap(a, b map[string]bool) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	common := 0
	for pair := range a {
		if b[pair] {
			common++
		}
	}
	return float64(common) / float64(min(len(a), len(b)))
}

// indexedChat 是要寫入索引的對話。
type indexedChat struct {
	item   sourceItem
	origin origin
	name   string
	fresh  bool // 上次建立索引後有新內容
}

// commit 在記憶庫鎖內寫入索引與紀錄。等待期間授權可能已收緊，因此逐項重新核對。
func (s *importScan) commit() error {
	w, unlock, err := openWriter(s.RuntimeRoot, s.Context)
	if err != nil {
		return err
	}
	defer unlock()
	record, err := loadImportRecord(s.RuntimeRoot)
	if err != nil {
		return err
	}
	s.dropForgotten(w, record)
	if len(s.changes)+len(s.chats) == 0 {
		return nil
	}
	if err := s.writeIndex(w); err != nil {
		return err
	}
	return updateImportRecord(s.RuntimeRoot, func(record importRecord) {
		for id, change := range s.changes {
			if record[id] == s.record[id] { // 其他程序已處理的項目以較新的紀錄為準
				record[id] = change
			}
		}
	})
}

// dropForgotten 以鎖內的紀錄與條目更新要寫入的索引及要輸出的結果。讀取來源期間遺忘或排除的內容都不再出現。
func (s *importScan) dropForgotten(w *writer, record importRecord) {
	s.chats = slices.DeleteFunc(s.chats, func(c indexedChat) bool {
		if record[c.item.id].Excluded && c.fresh {
			s.report.Indexed--
		}
		return record[c.item.id].Excluded
	})
	var left []Candidate
	for _, c := range s.report.Candidates {
		c.Refs = slices.DeleteFunc(c.Refs, func(ref string) bool {
			id, _, _ := strings.Cut(ref, "@")
			return record[id].Excluded
		})
		c.Related = slices.DeleteFunc(c.Related, func(e StoredEntry) bool {
			return !slices.ContainsFunc(w.entries, func(now StoredEntry) bool { return now.ID == e.ID && now.Version() == e.Version() })
		})
		if len(c.Refs) > 0 {
			left = append(left, c)
		}
	}
	s.report.Candidates = left
	s.report.Pending = s.countPending(w.entries)
	s.report.Changed = s.report.changed()
}

// writeIndex 每個對話一筆，放在 history/<月份>.md，不含對話原文，只有標題、期間與取得原文的方式。
func (s *importScan) writeIndex(w *writer) error {
	paths := map[string]string{} // 既有索引的位置
	for _, e := range w.entries {
		for _, source := range e.Sources {
			if e.Kind == "history" && isChat(source) {
				paths[source] = e.Path
			}
		}
	}
	byPath := map[string][]indexedChat{}
	for _, c := range s.chats {
		path, exists := paths[c.item.id]
		if !exists && !c.fresh {
			continue // 使用者已移除這筆索引，對話也沒有新內容
		}
		if !exists {
			month := "undated"
			if first := c.item.messages[0].time; !first.IsZero() {
				month = first.Local().Format("2006-01")
			}
			path = filepath.Join("history", month+".md")
		}
		if c.origin.allowed(w.access, Write) != nil || w.access.Check(Write, Resource{Path: path, Scope: c.origin.scope(), Origins: c.origin.contexts}) != nil {
			delete(s.changes, c.item.id)
			continue
		}
		byPath[path] = append(byPath[path], c)
	}
	for _, path := range slices.Sorted(maps.Keys(byPath)) {
		_, err := w.edit(path, func(doc *Document) error {
			for _, c := range byPath[path] {
				e := Entry{ID: NewID("m-"), Title: c.title(w), Kind: "history", Sources: []string{c.item.id}, Status: "active"}
				for _, existing := range doc.Entries() {
					if slices.Contains(existing.Sources, c.item.id) {
						e = existing
					}
				}
				first, last := c.item.messages[0], c.item.messages[len(c.item.messages)-1]
				e.Scope = c.origin.scope()
				e.Body = setField(e.Body, "來源", c.name)
				e.Body = setField(e.Body, "期間", fmt.Sprintf("%s 至 %s，%d 則訊息", cmp.Or(day(first.time), "不明"), cmp.Or(day(last.time), "不明"), len(c.item.messages)))
				e.Body = setField(e.Body, "原文", "munin memory-history "+c.item.id)
				if err := w.checkContent(e, path); err != nil {
					return err
				}
				if err := doc.Put(e); err != nil {
					return err
				}
			}
			return nil
		}, "")
		if err != nil {
			return err
		}
	}
	return nil
}

// title 取平台的標題或第一則使用者訊息的開頭。含疑似憑證或本機路徑時改用日期。
func (c indexedChat) title(w *writer) string {
	text, before := c.item.title, ""
	for i, m := range c.item.messages {
		if text == "" && m.user {
			text, before = m.text, c.item.before(i)
		}
	}
	text, _, _ = strings.Cut(strings.Trim(plainText(text), blank), "\n")
	if runes := []rune(text); len(runes) > maxTitle {
		text = string(runes[:maxTitle]) + "…"
	}
	text = strings.TrimSpace(text)
	e := Entry{ID: "m-0", Title: text, Kind: "history", Status: "active"}
	if _, hidden := redactAfter(before, text); text == "" || hidden || slices.ContainsFunc(c.item.dirs, func(dir string) bool { return strings.Contains(text, dir) }) ||
		w.checkContent(e, filepath.Join("history", "title.md")) != nil {
		return strings.TrimSpace(c.name + " " + day(c.item.messages[0].time))
	}
	return text
}

// find 由已授權的來源取得指定項目，並核對目前的範圍與授權。
func (s *importScan) find(ids []string, op Operation, use func(ImportSource, sourceItem, origin) error) error {
	wanted := map[string]bool{}
	for _, id := range ids {
		wanted[id] = true
	}
	skip := func(id, _ string) bool { return !wanted[id] }
	type copyOf struct {
		src    ImportSource
		item   sourceItem
		origin origin
	}
	found := map[string]copyOf{} // 同一個對話有多份時取最新的一份
	for _, src := range s.sources {
		f := importFormats[src.Format]
		if !slices.ContainsFunc(ids, func(id string) bool {
			return strings.HasPrefix(id, src.Format+":") || f.chats && strings.HasPrefix(id, f.ai+chatTag+":")
		}) {
			continue
		}
		err := s.read(src, skip, func(item sourceItem) error {
			if !wanted[item.id] {
				return nil
			}
			o := s.originOf(src, item)
			if !s.inRange(src, &item, o) {
				return nil
			}
			if err := o.allowed(s.access, op); err != nil {
				return err
			}
			if known, ok := found[item.id]; !ok || known.item.last() < item.last() {
				found[item.id] = copyOf{src, item, o}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	if len(found) < len(wanted) {
		return InvalidInput("這台電腦已授權的來源中沒有指定的項目，可能已移除、改變、撤回授權，或屬於另一台設備")
	}
	for _, id := range ids {
		if err := use(found[id].src, found[id].item, found[id].origin); err != nil {
			return err
		}
	}
	return nil
}

// last 是最後一則訊息的位置。
func (i *sourceItem) last() int64 {
	if len(i.messages) == 0 {
		return 0
	}
	return i.messages[len(i.messages)-1].pos
}

// ImportDecision 是對待分類項目的決定。語意由 AI 判斷，是否直接生效由核心依設定決定。
// WriteRequest.Entry.ID 為空字串表示新增，否則為合併或更正既有條目。Basis 與來源由核心填寫。
type ImportDecision struct {
	WriteRequest
	Here       string
	Refs       []string
	Skip       bool // 不保存，來源內容改變時再判斷
	Exclude    bool // 不保存，之後也不再匯入
	Correction bool // 來源中使用者明確更正了既有內容
	Unsure     bool // 意思、情境或何者有效不明確
	More       bool // 同一項還有其他內容要保存
}

// imported 讓共用的寫入流程採用匯入的規則。
type imported struct {
	scan               *importScan
	items              map[string]string // 項目識別與版本
	origins            []origin
	correction, unsure bool
	mode, date         string
}

// DecideImport 依決定保存、合併或略過，並記錄已處理的版本。沒有保存內容時結果為 nil。
func DecideImport(d ImportDecision) (*WriteResult, error) {
	i := &imported{items: map[string]string{}, correction: d.Correction, unsure: d.Unsure}
	var ids []string
	for _, ref := range d.Refs {
		m := importRef.FindStringSubmatch(ref)
		if m == nil {
			return nil, InvalidInput("項目代號須照 munin memory-import 列出的完整內容填寫")
		}
		if _, repeated := i.items[m[1]]; !repeated {
			ids = append(ids, m[1])
		}
		i.items[m[1]] = m[2]
	}
	if len(ids) == 0 || d.Skip && d.Exclude {
		return nil, InvalidInput("須指明項目，略過與排除只能擇一")
	}
	if d.Entry.Kind == "daily" {
		return nil, InvalidInput("每日摘要只記錄當天的交接，匯入內容請選擇其他種類")
	}
	var err error
	if i.scan, err = newImportScan(ImportRequest{RuntimeRoot: d.RuntimeRoot, Context: d.Context, Here: d.Here}); err != nil {
		return nil, err
	}
	if err := i.scan.find(ids, Write, i.accept); err != nil {
		return nil, err
	}
	done := func(change func(*importedItem, string)) error {
		return updateImportRecord(d.RuntimeRoot, func(record importRecord) {
			for id, version := range i.items {
				item := record[id]
				change(&item, version)
				record[id] = item
			}
		})
	}
	seen := func(item *importedItem, version string) { item.Seen = version }
	if d.Skip || d.Exclude {
		w, unlock, err := openWriter(d.RuntimeRoot, d.Context)
		if err != nil {
			return nil, err
		}
		defer unlock()
		if err := i.recheck(w); err != nil {
			return nil, err
		}
		return nil, done(func(item *importedItem, version string) {
			seen(item, version)
			item.Excluded = item.Excluded || d.Exclude
		})
	}

	r := d.WriteRequest
	r.Context = i.scan.Context // 已辨識專案
	r.Basis, r.Entry.Sources, r.imported = Inferred, slices.Clone(d.Refs), i
	// 沒有本人確認時，條目記錄來源的日期，而不是匯入的日期，之後才能判斷新舊。
	if at, err := time.ParseInLocation(time.DateOnly, i.date, time.Local); err == nil && !r.Confirmed {
		r.Now = at
	}
	result, err := Remember(r)
	if err != nil || result.State == Undecided && result.Proposal.ID == "" {
		return result, err
	}
	unlock, err := lockLibrary(d.RuntimeRoot)
	if err == nil {
		defer unlock()
		if d.More {
			seen = func(*importedItem, string) {} // 留下紀錄，才不會因條目已有這個來源而視為處理完畢
		}
		err = done(seen)
	}
	if err != nil {
		result.Notes = append(result.Notes, "內容已處理，但匯入紀錄未能更新，下次可能再列出這一項")
	}
	return result, nil
}

// accept 確認代號仍是來源目前的內容，且設定允許這類匯入。
func (i *imported) accept(src ImportSource, item sourceItem, o origin) error {
	key, want, at := keyMemorySources, "", item.time
	version := i.items[item.id]
	current := !isChat(item.id) && shortHash(plainText(item.text)) == version
	if isChat(item.id) {
		key, want = keyHistoryImport, HistoryFull
		for _, m := range item.messages {
			if strconv.FormatInt(m.pos, 10) == version {
				current, at = true, m.time
			}
		}
	}
	if !current {
		return InvalidInput("來源內容已改變，請重新執行 munin memory-import")
	}
	if value, err := i.scan.setting(key, o); err != nil {
		return err
	} else if want != "" && value != want || value == SourcesDaily {
		return InvalidInput("目前的設定不分析這類來源，未變更")
	}
	mode, err := i.scan.setting(keyConflicts, o)
	if err != nil {
		return err
	}
	if i.mode != "" && i.mode != mode {
		mode = ConflictsAsk // 來源所屬專案的設定不同時從嚴
	}
	i.mode, i.date, i.origins = mode, max(i.date, day(at)), append(i.origins, o)
	return nil
}

// recheck 在鎖內以目前的授權與紀錄再核對一次，同一項不會由兩個對話各保存一筆。
func (i *imported) recheck(w *writer) error {
	record, err := loadImportRecord(w.access.runtimeRoot)
	if err != nil {
		return err
	}
	for _, o := range i.origins {
		if err := o.allowed(w.access, Write); err != nil {
			return err
		}
	}
	taken := importedFrom(w.entries)
	for id, version := range i.items {
		item, recorded := record[id]
		if item.Excluded || recorded && reached(id, item.Seen, version) || !recorded && taken[id] != "" && reached(id, taken[id], version) {
			return InvalidInput("這一項已處理過，請重新執行 munin memory-import")
		}
	}
	return nil
}

// prepare 在共用的寫入流程取得鎖之後執行。
func (i *imported) prepare(w *writer, r WriteRequest, policy WritePolicy) error {
	if err := i.recheck(w); err != nil {
		return err
	}
	for _, o := range i.origins {
		w.origins = append(w.origins, o.contexts...)
	}
	limit := densityLimits[policy.Density]
	if !r.Confirmed && limit > 0 && utf8.RuneCountInString(r.Entry.Body+r.Entry.Reason) > limit {
		return InvalidInput(fmt.Sprintf("內容超過目前保存密度的 %d 字，請濃縮。細節由來源追溯", limit))
	}
	return nil
}

// question 是匯入內容須由使用者決定的原因。紅燈與手動策略已由 WritePolicy 處理。
func (i *imported) question(old *StoredEntry, next Entry) string {
	switch {
	case i.unsure:
		return "來源的意思、適用情境或何者有效不明確，須由使用者決定"
	case old != nil && sameContent(old.Entry, next):
		return "" // 只補上來源
	case next.Kind == "rule":
		return "匯入的內容不直接成為共同規則，須由使用者確認"
	case old == nil:
		return ""
	case i.mode == ConflictsAsk:
		return "與現有內容不同，目前設定為一律由使用者確認"
	case i.mode == ConflictsEvidence && !i.correction:
		return "與現有內容不同，來源沒有明確更正，無法判斷何者有效"
	}
	if known := latestDate(old.Entry); known == "" || i.date <= known {
		return "與現有內容不同，且無法確認來源較新"
	}
	return ""
}

// latestDate 是條目最近一次有依據的日期。
func latestDate(e Entry) string {
	latest := datePattern.FindString(e.Time)
	for _, source := range e.Sources {
		if dateSource.MatchString(source) {
			latest = max(latest, datePattern.FindString(source))
		}
	}
	return latest
}

// HistoryRequest 依索引讀取一個對話的原文。
type HistoryRequest struct {
	RuntimeRoot string
	Context     Context
	Here        string
	Item        string   // 索引中的項目識別
	After       int64    // 續讀位置
	Terms       []string // 只取含任一關鍵詞的訊息
}

// HistoryText 是原文的一部分，已去敏。
type HistoryText struct {
	Source string
	Lines  []string
	Hidden int   // 疑似含憑證而未提供的訊息
	Next   int64 // 還有內容時的續讀位置，讀完為 0
}

// ReadHistory 在需要時才讀取原文，內容不保存到任何位置。每次讀取都重新核對授權。
func ReadHistory(r HistoryRequest) (*HistoryText, error) {
	if !isChat(r.Item) || !importRef.MatchString(r.Item+"@0") {
		return nil, InvalidInput("項目識別須照歷史索引的內容填寫")
	}
	s, err := newImportScan(ImportRequest{RuntimeRoot: r.RuntimeRoot, Context: r.Context, Here: r.Here})
	if err != nil {
		return nil, err
	}
	result := &HistoryText{}
	return result, s.find([]string{r.Item}, Read, func(src ImportSource, item sourceItem, o origin) error {
		if mode, err := s.setting(keyHistoryImport, o); err != nil {
			return err
		} else if mode == HistoryOff {
			return InvalidInput("歷史對話設為不處理，未讀取原文")
		}
		result.Source = src.Name()
		used := 0
		for at := range item.messages {
			item.messages[at].text = plainText(item.messages[at].text)
		}
		for at, m := range item.messages {
			lower := strings.ToLower(m.text)
			if m.pos <= r.After || fromMunin(m.text) || len(r.Terms) > 0 && !slices.ContainsFunc(r.Terms, func(term string) bool {
				return termIndex(lower, strings.ToLower(term)) >= 0
			}) {
				continue
			}
			line, _ := item.shown(at)
			if line == "" {
				result.Hidden++
				continue
			}
			cost := EstimateTokens(line + "\n")
			if len(result.Lines) > 0 && used+cost > LookupBudget {
				result.Next = r.After
				return nil
			}
			used += cost
			r.After = m.pos
			result.Lines = append(result.Lines, cmp.Or(day(m.time), "日期不明")+" "+line)
		}
		return nil
	})
}
