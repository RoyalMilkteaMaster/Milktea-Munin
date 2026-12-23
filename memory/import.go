package memory

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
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
	Locate bool // 只列出所有疑似含憑證而沒有提供的位置，含已處理的項目，不寫入任何檔案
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
	Hidden  bool     // 有疑似憑證的部分未提供
	At      []string // 有未提供的部分時，各來源的原處
	Finds   []string // At 各項找到檔案的指令，位置本身已足夠時為空字串
	More    bool     // 對話還有後續內容，處理後再次匯入時提供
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
	Hidden     int // 疑似含憑證而沒有提供的位置，不論是否處理過
	Pending    int // 記憶庫中待使用者確認的項目
	Changed    bool
	Sources    []string // 這次讀取的來源
	Gaps       []string

	HiddenParts []HiddenPart // 這次讀取的部分。沒有改變而不重讀的對話只計入 Hidden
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
	guard    string            // 來源授權、存取限制與偏好，寫入前須與讀取時相同
	special  []string          // 另有設定的專案
	projects map[string]string // 目錄所屬的專案
	accounts map[string]string // 來源所屬的帳號
	key      []byte
	keyFresh bool // 金鑰尚未保存
	keyUsed  bool

	report  *ImportReport
	seen    map[string]bool
	files   map[string]*hiddenFile // 有遮蔽內容的檔案
	paths   []string               // files 的順序
	skipped map[string]bool        // 沒有改變而不重讀的對話
	changes map[string]importedItem
	groups  map[string]int
	due     map[string]bool       // 有改變，需要讀取的對話
	lost    map[string]bool       // 無法完整讀取的對話，空字串表示不知道是哪一個
	copies  map[string][]chatCopy // 各對話在所有已授權來源中的副本
	order   []string              // copies 的順序
	indexes map[string][]StoredEntry
	chats   []indexedChat
}

// chatCopy 是同一個對話在一個來源中的一份。
type chatCopy struct {
	source ImportSource
	item   sourceItem
	origin origin
	asked  bool // 符合這次的條件。其他的只用來核對，不列出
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
		seen: map[string]bool{}, files: map[string]*hiddenFile{}, skipped: map[string]bool{}, changes: map[string]importedItem{}, groups: map[string]int{},
		due: map[string]bool{}, lost: map[string]bool{}, copies: map[string][]chatCopy{}}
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
	if s.key, s.keyFresh, err = loadImportKey(r.RuntimeRoot); err != nil {
		return nil, err
	}
	if s.entries, _, err = loadEntries(dataRoot); err != nil {
		return nil, err
	}
	s.taken, s.indexes = importedFrom(s.entries), indexesOf(s.entries)
	locations, err := projectLocations(config)
	if err != nil {
		return nil, err
	}
	for _, l := range locations {
		s.roots = append(s.roots, l.Root)
	}
	shared, err := readSettings(filepath.Join(dataRoot, settingsFile))
	if err != nil {
		return nil, err
	}
	var projects map[string]map[string]string
	if err := decodeKey(shared, keyProjectPreferences, &projects); err != nil {
		return nil, err
	}
	s.special = slices.Sorted(maps.Keys(projects))
	s.settings = shortHash(string(config[keyPreferences]), string(shared[keyPreferences]), string(shared[keyProjectPreferences]), string(config[keyProjectLocations]),
		string(config[keyAccessLimits]), string(config[keyEphemeralAccess]), string(config[keyEphemeralDirs]))
	s.guard = importGuard(config, shared)
	return s, nil
}

// importGuard 是決定能讀取與寫入什麼的設定，處理期間改變時須停止。
func importGuard(config, shared map[string]json.RawMessage) string {
	var parts []string
	for _, key := range []string{keyImportSources, keyAccessLimits, keyEphemeralAccess, keyEphemeralDirs, keyPreferences} {
		parts = append(parts, string(config[key]))
	}
	return shortHash(append(parts, string(shared[keyPreferences]), string(shared[keyProjectPreferences]))...)
}

// hold 取得本機設定的鎖，確認來源授權、存取限制與偏好自讀取後沒有改變。
// 持有到寫入完成，撤回授權的命令結束後就不會再有依舊授權的寫入。須在記憶庫鎖之後取得。
func (s *importScan) hold() (release func(), err error) {
	release, err = Lock(filepath.Join(s.RuntimeRoot, configFile) + ".lock")
	if err != nil {
		return nil, err
	}
	config, err := readConfig(s.RuntimeRoot)
	if err != nil {
		release()
		return nil, err
	}
	shared, err := readSettings(filepath.Join(s.dataRoot, settingsFile))
	if err == nil && importGuard(config, shared) != s.guard {
		err = &Restricted{"來源授權、存取限制或設定在處理期間已改變，請重新執行"}
	}
	if err != nil {
		release()
		return nil, err
	}
	return release, nil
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
	if err := s.survey(); err != nil {
		return nil, err
	}
	skip := func(id string, _ func() string) bool { return !s.due[id] }
	for _, src := range s.sources {
		f := importFormats[src.Format]
		asked := s.selected(src, f)
		if !asked && (!f.chats || len(s.due) == 0) {
			continue
		}
		on, err := s.enabled(src)
		if err != nil {
			return nil, err
		}
		if !asked { // 同一個對話在其他已授權來源的副本，只用來核對
			if on {
				if err := s.read(src, skip, func(string) {}, func(item sourceItem) error { return s.consider(src, item, false) }); err != nil {
					return nil, err
				}
			}
			continue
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
		if err := s.read(src, skip, s.gap, func(item sourceItem) error { return s.consider(src, item, true) }); err != nil {
			return nil, err
		}
	}
	s.locateLines()
	for _, id := range s.order {
		if err := s.considerChat(s.copies[id]); err != nil {
			return nil, err
		}
	}
	for id := range s.skipped {
		s.report.Hidden += s.record[id].Hidden
	}
	s.report.Hidden += len(s.report.HiddenParts)
	for _, e := range s.entries {
		if e.Status == "pending" && s.access.Check(Read, Resource{Path: e.Path, Scope: e.Scope}) == nil {
			s.report.Pending++
		}
	}
	found := s.report
	found.Changed = len(found.Candidates)+found.Indexed+found.Duplicates+found.Own+found.Withheld > 0
	if r.DryRun {
		return s.report, nil
	}
	if r.Locate {
		release, err := s.hold()
		if err == nil {
			release()
		}
		return s.report, err
	}
	return s.report, s.commit()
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
	for _, project := range append([]string{None}, s.special...) {
		if value, err := s.access.in(project).choice(key, importChoices[key]...); err != nil || value != off {
			return err == nil, err
		}
	}
	return false, nil
}

// importChoices 的第一個值是產品預設。
var importChoices = map[string][]string{
	keyMemorySources: {SourcesBoth, SourcesDaily, SourcesImport},
	keyHistoryImport: {HistoryIndex, HistoryOff, HistoryFull},
	keyConflicts:     {ConflictsEvidence, ConflictsAsk, ConflictsNewest},
}

// strictest 由最嚴排到最寬。
var strictest = map[string][]string{
	keyMemorySources: {SourcesDaily, SourcesBoth, SourcesImport},
	keyHistoryImport: {HistoryOff, HistoryIndex, HistoryFull},
	keyConflicts:     {ConflictsAsk, ConflictsEvidence, ConflictsNewest},
}

// setting 取得項目適用的設定。涉及多個專案時採用最嚴的一個，專案不明時視為可能屬於任何一個。
func (s *importScan) setting(key string, o origin) (string, error) {
	var projects []string
	for _, c := range o.contexts {
		if projects = append(projects, c.Project); c.Project == "" {
			projects = append(projects, s.special...)
		}
	}
	order := strictest[key]
	level := len(order) - 1
	for _, project := range projects {
		value, err := s.access.in(project).choice(key, importChoices[key]...)
		if err != nil {
			return "", err
		}
		level = min(level, slices.Index(order, value))
	}
	return order[level], nil
}

// survey 找出需要讀取的對話：任何一份副本的內容、副本的組合或相關設定與上次處理時不同。
// 只計算內容的摘要，不解析也不去敏，因此沒有變動時的成本遠低於讀取。
func (s *importScan) survey() error {
	stamps := map[string][]string{}
	for _, src := range s.sources {
		if f := importFormats[src.Format]; !f.chats || !s.selected(src, f) {
			continue
		}
		on, err := s.enabled(src)
		if err != nil {
			return err
		}
		if !on {
			continue
		}
		note := func(id string, stamp func() string) bool {
			if known := s.record[id]; !known.Excluded {
				content := ""
				if known.Stamp != "" {
					content = s.copyStamp(src, stamp())
				}
				stamps[id] = append(stamps[id], content)
			}
			return true
		}
		if err := s.read(src, note, func(string) {}, nil); err != nil {
			return err
		}
	}
	for id, copies := range stamps {
		known := s.record[id]
		if known.Stamp == "" || known.Stamp != s.stamp(copies, known.Masked) || known.Hidden > 0 && (s.Locate || s.filtered()) || known.Masked && !s.titled(id) {
			s.due[id] = true
		} else {
			s.skipped[id] = true
		}
	}
	return nil
}

func (s *importScan) copyStamp(src ImportSource, content string) string {
	return shortHash(content, src.ID(), s.account(src), src.ImportRange.String())
}

// stamp 與副本的順序無關。有遮蔽的對話以金鑰計算，才不能由紀錄猜出被遮蔽的值。
func (s *importScan) stamp(copies []string, masked bool) string {
	parts := append(slices.Sorted(slices.Values(copies)), s.settings)
	if masked {
		return s.digest(strings.Join(parts, "\n"))
	}
	return shortHash(parts...)
}

// titled 表示索引的標題都是由程式產生的。
func (s *importScan) titled(id string) bool {
	return !slices.ContainsFunc(s.indexes[id], func(e StoredEntry) bool { return shortHash(e.Title) != s.record[id].Title })
}

// read 讀取一個來源。無法使用時列為缺口，不影響其他來源。只有 use 的錯誤會中止。
func (s *importScan) read(src ImportSource, skip func(id string, stamp func() string) bool, gap func(string), use func(sourceItem) error) (failed error) {
	name := src.Name() + "（" + src.Path + "）"
	f, ok := importFormats[src.Format]
	own := func(path string) bool { return contains(s.dataRoot, path) || contains(s.RuntimeRoot, path) }
	if !ok || own(src.Path) {
		gap(name + "：不是可用的來源")
		return nil
	}
	r := &sourceReader{source: src, tag: src.Format, roots: s.roots, own: own, skip: skip, mark: s.digest, lost: s.lost}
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
	if f.chats && err != nil && !errors.Is(err, fs.ErrNotExist) {
		s.lost[""] = true
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		gap(name + "：找不到內容，可能尚未產生、已移走或未掛載")
	case errors.As(err, &path):
		gap(name + "：無法讀取")
	case err != nil:
		gap(name + "：" + err.Error())
	}
	if r.unreadable > 0 {
		gap(fmt.Sprintf("%s：%d 個檔案無法讀取", name, r.unreadable))
	}
	if r.outside > 0 {
		gap(fmt.Sprintf("%s：%d 個檔案是連結、在授權位置以外或屬於 Munin，未讀取", name, r.outside))
	}
	if r.unknown > 0 {
		gap(fmt.Sprintf("%s：%d 個對話沒有可辨識的內容，格式可能已改變", name, r.unknown))
	}
	return failed
}

// originOf 還原項目原本的存取情境。無法辨識的部分留空，由授權檢查採用該類最嚴的限制。
func (s *importScan) originOf(src ImportSource, item sourceItem) origin {
	f := importFormats[src.Format]
	base := Context{AI: f.ai, Account: s.account(src), Environment: s.Here, Conversation: item.conversation}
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
	case item.order > 0:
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

func (s *importScan) account(src ImportSource) string {
	id := src.ID()
	if _, ok := s.accounts[id]; !ok {
		s.accounts[id] = sourceAccount(s.RuntimeRoot, src)
	}
	return s.accounts[id]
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
// asked 表示來源符合這次的條件。
func (s *importScan) consider(src ImportSource, item sourceItem, asked bool) error {
	if s.record[item.id].Excluded && !importFormats[src.Format].chats {
		s.file(src, item).add(item.lines, false)
	}
	if s.seen[item.id] || s.record[item.id].Excluded || slices.ContainsFunc(s.Context.chain(), func(c Context) bool {
		return c.Conversation != "" && c.Conversation == item.conversation
	}) {
		return nil // 同一項已由另一個來源提供、已排除，或就是目前的對話
	}
	o := s.originOf(src, item)
	chat := importFormats[src.Format].chats
	if !s.authorized(src, &item, o) {
		return nil
	}
	asked = asked && s.matches(src, item, o)
	if !asked && !chat {
		return nil
	}
	if o.allowed(s.access, Write) != nil {
		if asked {
			s.report.Restricted++
		}
		return nil
	}
	if chat {
		if s.copies[item.id] == nil {
			s.order = append(s.order, item.id)
		}
		s.copies[item.id] = append(s.copies[item.id], chatCopy{src, item, o, asked})
		return nil
	}
	s.seen[item.id] = true
	return s.considerNote(src, item, o)
}

// authorized 核對來源授權的專案與日期，去除對話中不在授權日期內的訊息。
func (s *importScan) authorized(src ImportSource, item *sourceItem, o origin) bool {
	if !src.coversProjects(o.scopeProjects()) {
		return false
	}
	if !importFormats[src.Format].chats {
		return src.covers(item.time)
	}
	total := len(item.messages)
	if item.messages = slices.DeleteFunc(item.messages, func(m message) bool { return !src.covers(m.time) }); len(item.messages) < total {
		item.title, item.partial = "", true // 平台的標題可能取自未授權的部分
	}
	return true
}

// matches 核對這次命令的條件。
func (s *importScan) matches(src ImportSource, item sourceItem, o origin) bool {
	if !s.coversProjects(o.scopeProjects()) {
		return false
	}
	if !importFormats[src.Format].chats {
		return s.covers(item.time)
	}
	return len(item.messages) == 0 && !s.filtered() || slices.ContainsFunc(item.messages, func(m message) bool { return s.covers(m.time) })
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
	s.file(src, item).add(item.lines, true)
	version := item.version()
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
	if !visible(item.text) {
		s.changes[item.id] = known
		s.report.Withheld++
		return nil
	}
	// 所在的標題與既有條目的標題都是情境，不同時由 AI 判斷是合併還是分開。
	// 有遮蔽時看不出情境，不能當成相同。
	if item.mark == "" && slices.ContainsFunc(s.entries, func(e StoredEntry) bool {
		return e.Kind != "history" && gist(e.Body) == gist(item.text) && gist(e.Title) == gist(item.place) && narrower(o.scope(), e.Scope)
	}) {
		s.changes[item.id] = known
		s.report.Duplicates++
		return nil
	}
	ref := item.id + "@" + version
	var at, finds []string
	if strings.Contains(item.place+item.text, Hidden) {
		place, find := hiddenPlace(src, item)
		if item.line > 0 {
			place += fmt.Sprintf(" 第 %d 行", item.line)
		}
		at, finds = []string{place}, []string{find}
	}
	key := gist(item.text) + "\n" + strings.Join(append(o.scope(), item.mark), "\n")
	if i, ok := s.groups[key]; ok && s.report.Candidates[i].Place == item.place {
		c := &s.report.Candidates[i]
		c.Refs, c.At, c.Finds = append(c.Refs, ref), append(c.At, at...), append(c.Finds, finds...)
		return nil
	}
	s.groups[key] = len(s.report.Candidates)
	s.report.Candidates = append(s.report.Candidates, Candidate{Refs: []string{ref}, Source: src.Name(), Place: item.place, Project: o.project,
		Date: day(item.time), Text: item.text, Hidden: at != nil, At: at, Finds: finds, Related: s.related(item.id, item.text)})
	return nil
}

// newest 是內容最多的一份的位置，與來源的順序無關。內容一樣多時以有遮蔽的為準。
func newest(copies []chatCopy) int {
	best := 0
	for i := range copies {
		a, b := &copies[i], &copies[best]
		masked := 0
		if a.item.masked != b.item.masked {
			masked = map[bool]int{true: 1, false: -1}[a.item.masked]
		}
		if cmp.Or(cmp.Compare(len(a.item.said), len(b.item.said)), cmp.Compare(a.item.end(), b.item.end()), cmp.Compare(len(a.item.messages), len(b.item.messages)),
			masked, strings.Compare(a.source.ID()+a.item.path, b.source.ID()+b.item.path)) > 0 {
			best = i
		}
	}
	return best
}

// settle 核對同一個對話的各份副本，回傳最新的一份。其他副本都是它的前段，遮蔽也不比它多時，才確定它較新。
// 否則只要其中一份有遮蔽，就整個對話都不提供，不能因為選了另一份而顯示被遮蔽的內容。較舊的一份顯示了最新一份遮蔽的內容時，
// 那一份也不提供。標題沒有經過去敏，有任何遮蔽時就不使用。之後不論選用哪一份，都不會顯示被遮蔽的內容。
// 先前有遮蔽、現在看不到，而且來源沒有完整讀取時，ok 為 false，表示還不能判斷。
func (s *importScan) settle(id string, copies []chatCopy) (latest chatCopy, ok bool) {
	at := newest(copies)
	latest = copies[at]
	masked := slices.ContainsFunc(copies, func(c chatCopy) bool { return c.item.masked })
	conflict := slices.ContainsFunc(copies, func(c chatCopy) bool { return !c.item.startOf(&latest.item) })
	for i := range copies {
		if item := &copies[i].item; masked && (conflict || !item.hides(&latest.item)) {
			item.hideAll(hiddenCopy)
		} else if masked {
			item.masked, item.title = true, ""
		}
	}
	return copies[at], masked || !s.record[id].Masked || !s.lost[id] && !s.lost[""]
}

func (s *importScan) considerChat(copies []chatCopy) error {
	id := copies[0].item.id
	if !slices.ContainsFunc(copies, func(c chatCopy) bool { return c.asked }) {
		return nil
	}
	mode := HistoryFull
	for _, c := range copies {
		value, err := s.setting(keyHistoryImport, c.origin)
		if err != nil || value == HistoryOff {
			return err
		}
		if value != HistoryFull {
			mode = value
		}
	}
	whole, ok := s.settle(id, copies) // 索引描述最新的一份，列出的內容只取自符合條件的來源
	if !ok {
		s.gap("有對話的來源沒有完整讀取，先前遮蔽的內容暫不更新")
		return nil
	}
	c := whole
	if !c.asked {
		asked := slices.DeleteFunc(slices.Clone(copies), func(c chatCopy) bool { return !c.asked })
		c = asked[newest(asked)]
	}
	src, item, o := c.source, c.item, c.origin
	known, recorded := s.record[id]
	before := known
	if !recorded {
		known.Seen = s.taken[id]
	}
	finish := func(all bool) {
		known.Stamp = ""
		if all { // 沒有處理完時清除，內容之後改回先前的樣子也要重讀
			var stamps []string
			for _, c := range copies {
				stamps = append(stamps, s.copyStamp(c.source, c.item.stamp))
			}
			known.Stamp = s.stamp(stamps, known.Masked)
		}
		if known != before {
			s.changes[id] = known
		}
	}
	if item.keeper {
		s.report.Own++
		finish(true)
		return nil
	}
	s.locateMessages(src, item)
	known.Hidden = len(whole.item.hiddenMessages())
	if err := s.considerIndex(whole, &known); err != nil {
		return err
	}
	if !slices.ContainsFunc(item.messages, func(m message) bool { return !m.own }) {
		finish(true)
		return nil
	}
	if mode != HistoryFull {
		finish(true)
		return nil
	}

	offer := Candidate{Source: src.Name(), Place: safeTitle(item.title), Project: o.project, Chat: true}
	done := parseSpans(known.Seen)
	var texts []string
	var part span // 這次連續提供的範圍
	used, ended, outside := 0, false, false
	for at, m := range item.messages {
		ended = ended || part.to > 0 && !item.follows(at)
		if m.own || done.covers(span{m.from, m.pos}) {
			continue
		}
		if !s.covers(m.time) { // 不在這次的日期條件內，不能算處理過
			outside, ended = true, part.to > 0
			continue
		}
		if ended && len(texts) == 0 {
			done, part, ended = done.add(part), span{}, false
		}
		line := m.line()
		cost := EstimateTokens(line + "\n")
		if ended || line != "" && len(texts) > 0 && used+cost > ImportBudget {
			offer.More = true
			break
		}
		if part.to == 0 {
			part.from = m.from
		}
		part.to = m.pos
		if offer.Hidden = offer.Hidden || line == "" || strings.Contains(line, Hidden); line != "" {
			used += cost
			texts, offer.Date = append(texts, line), day(m.time)
		}
	}
	if len(texts) == 0 {
		if part.to > 0 {
			done = done.add(part)
		}
		if offer.Hidden {
			s.report.Withheld++
		}
		known.Seen = done.String()
		finish(!outside && item.path == whole.item.path)
		return nil
	}
	known.Seen = done.String()
	offer.Refs = []string{id + "@" + part.String()}
	offer.Text = strings.Join(texts, "\n")
	offer.Related = s.related(item.id, offer.Text)
	s.report.Candidates = append(s.report.Candidates, offer)
	finish(false)
	return nil
}

// line 是一段訊息供 AI 或使用者查看的文字，全部不能提供時為空字串。
func (m message) line() string {
	if !visible(m.text) {
		return ""
	}
	who := "AI"
	if m.user {
		who = "使用者"
	}
	if m.more {
		who += "（續）"
	}
	return who + "：" + m.text
}

// safeTitle 在標題疑似含憑證時改為空字串。
func safeTitle(title string) string {
	if title, _ = (&redactor{}).clean(title, title); strings.Contains(title, Hidden) {
		return ""
	}
	return title
}

func day(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Local().Format(time.DateOnly)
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
	pairs := pairsOf(strings.ReplaceAll(text, Hidden, ""))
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
}

// indexesOf 依對話列出既有的索引。同步可能讓同一個對話有多筆，須一併更新。
func indexesOf(entries []StoredEntry) map[string][]StoredEntry {
	indexes := map[string][]StoredEntry{}
	for _, e := range entries {
		for _, source := range e.Sources {
			if e.Kind == "history" && isChat(source) {
				indexes[source] = append(indexes[source], e)
			}
		}
	}
	return indexes
}

// considerIndex 比對索引與目前的內容，不同時才列為需要更新。預檢與實際寫入使用相同的判斷。
func (s *importScan) considerIndex(c chatCopy, known *importedItem) error {
	id, chat := c.item.id, indexedChat{c.item, c.origin, c.source.Name()}
	existing := s.indexes[id]
	empty := !slices.ContainsFunc(c.item.messages, func(m message) bool { return !m.own })
	switch {
	case empty && !(c.item.masked && len(existing) > 0): // 沒有可辨識的內容，不改動先前的索引
		return nil
	case len(existing) == 0 && c.item.end() <= position(known.Indexed): // 使用者已移除這筆索引，對話也沒有新內容
		return nil
	}
	w := &writer{dataRoot: s.dataRoot, access: s.access}
	stale := len(existing) == 0
	for _, e := range existing {
		stale = stale || !sameIndex(chat.entry(w, s, e.Entry), e.Entry)
	}
	if stale {
		s.chats = append(s.chats, chat)
		s.report.Indexed++
	}
	known.Indexed, known.Masked = strconv.FormatInt(c.item.end(), 10), c.item.masked
	if auto := shortHash(chat.title(w)); len(existing) == 0 || slices.ContainsFunc(existing, func(e StoredEntry) bool { return shortHash(chat.entry(w, s, e.Entry).Title) == auto }) {
		known.Title = auto
	}
	return nil
}

func sameIndex(a, b Entry) bool {
	return a.Title == b.Title && a.Body == b.Body && slices.Equal(a.Scope, b.Scope)
}

// entry 以目前的內容更新索引，保留其他欄位。沒有遮蔽時保留使用者修改的標題，有遮蔽時它可能含有不能提供的內容，因此重建。
func (c indexedChat) entry(w *writer, s *importScan, e Entry) Entry {
	title := c.title(w)
	if e.Title == "" || c.item.masked || shortHash(e.Title) == s.record[c.item.id].Title {
		e.Title = title
	}
	messages := slices.DeleteFunc(slices.Clone(c.item.messages), func(m message) bool { return m.own })
	var first, last time.Time
	if len(messages) > 0 {
		first, last = messages[0].time, messages[len(messages)-1].time
	}
	messages = slices.DeleteFunc(messages, func(m message) bool { return m.more })
	e.Scope = c.origin.scope()
	e.Body = setField(e.Body, "來源", c.name)
	e.Body = setField(e.Body, "期間", fmt.Sprintf("%s 至 %s，%d 則訊息", cmp.Or(day(first), "不明"), cmp.Or(day(last), "不明"), len(messages)))
	e.Body = setField(e.Body, "原文", "munin memory-history "+c.item.id)
	return e
}

// commit 在記憶庫鎖內寫入索引與紀錄。等待期間授權可能已收緊，因此逐項重新核對。
func (s *importScan) commit() error {
	if len(s.changes)+len(s.chats) == 0 && !(s.keyFresh && s.keyUsed) { // 沒有要寫入的內容，但即將提供讀到的內容
		release, err := s.hold()
		if err == nil {
			release()
		}
		return err
	}
	w, unlock, err := openWriter(s.RuntimeRoot, s.Context)
	if err != nil {
		return err
	}
	defer unlock()
	release, err := s.hold()
	if err != nil {
		return err
	}
	defer release()
	if err := s.saveKey(); err != nil {
		return err
	}
	// 其他程序已處理的項目以較新的紀錄為準，索引也不能改回較舊的內容。
	record, err := loadImportRecord(s.RuntimeRoot)
	if err != nil {
		return err
	}
	s.chats = slices.DeleteFunc(s.chats, func(c indexedChat) bool { return record[c.item.id] != s.record[c.item.id] })
	if err := s.writeIndex(w); err != nil {
		return err
	}
	return updateImportRecord(s.RuntimeRoot, func(record importRecord) {
		for id, change := range s.changes {
			if record[id] == s.record[id] {
				record[id] = change
			}
		}
	})
}

// writeIndex 每個對話一筆，放在 history/<月份>.md，不含對話原文，只有標題、期間與取得原文的方式。
func (s *importScan) writeIndex(w *writer) error {
	indexes := indexesOf(w.entries)
	byPath := map[string][]indexedChat{}
	for _, c := range s.chats {
		var paths []string
		for _, e := range indexes[c.item.id] {
			if !slices.Contains(paths, e.Path) {
				paths = append(paths, e.Path)
			}
		}
		if len(paths) == 0 && len(c.item.messages) > 0 {
			month := "undated"
			if first := c.item.messages[0].time; !first.IsZero() {
				month = first.Local().Format("2006-01")
			}
			paths = []string{filepath.Join("history", month+".md")}
		}
		for _, path := range paths {
			if c.origin.allowed(w.access, Write) != nil || w.access.Check(Write, Resource{Path: path, Scope: c.origin.scope(), Origins: c.origin.contexts}) != nil {
				delete(s.changes, c.item.id)
				continue
			}
			byPath[path] = append(byPath[path], c)
		}
	}
	for _, path := range slices.Sorted(maps.Keys(byPath)) {
		_, err := w.edit(path, func(doc *Document) error {
			for _, c := range byPath[path] {
				targets := slices.DeleteFunc(doc.Entries(), func(e Entry) bool { return e.Kind != "history" || !slices.Contains(e.Sources, c.item.id) })
				if len(targets) == 0 {
					targets = []Entry{{ID: NewID("m-"), Kind: "history", Sources: []string{c.item.id}, Status: "active"}}
				}
				for _, existing := range targets {
					e := c.entry(w, s, existing)
					if sameIndex(e, existing) {
						continue
					}
					if err := w.checkContent(e, path); err != nil {
						return err
					}
					if err := doc.Put(e); err != nil {
						return err
					}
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

// title 只取去敏後的內容：沒有任何遮蔽時的平台標題，或第一處遮蔽之前的使用者訊息開頭。其他情況與含本機路徑時改用來源與日期。
func (c indexedChat) title(w *writer) string {
	text := safeTitle(c.item.title)
	for _, m := range c.item.messages {
		if text == "" && m.user && !m.own && !m.after && visible(m.text) {
			text = m.text
		}
	}
	text, _, _ = strings.Cut(strings.Trim(text, blank), "\n")
	if runes := []rune(text); len(runes) > maxTitle {
		text = string(runes[:maxTitle]) + "…"
	}
	text = strings.TrimSpace(text)
	e := Entry{ID: "m-0", Title: text, Kind: "history", Status: "active"}
	if text == "" || strings.Contains(text, Hidden) || slices.ContainsFunc(c.item.dirs, func(dir string) bool { return strings.Contains(text, dir) }) ||
		w.checkContent(e, filepath.Join("history", "title.md")) != nil {
		date := ""
		if len(c.item.messages) > 0 {
			date = day(c.item.messages[0].time)
		}
		return strings.TrimSpace(c.name + " " + date)
	}
	return text
}

// find 由已授權的來源取得指定項目，並核對目前的範圍與授權。
func (s *importScan) find(ids []string, op Operation, use func(ImportSource, sourceItem, origin) error) error {
	wanted := map[string]bool{}
	for _, id := range ids {
		if wanted[id] = true; s.record[id].Excluded {
			return InvalidInput("這個項目已排除，不再讀取")
		}
	}
	skip := func(id string, _ func() string) bool { return !wanted[id] }
	found := map[string][]chatCopy{}
	for _, src := range s.sources {
		f := importFormats[src.Format]
		if !slices.ContainsFunc(ids, func(id string) bool {
			return strings.HasPrefix(id, src.Format+":") || f.chats && strings.HasPrefix(id, f.ai+chatTag+":")
		}) {
			continue
		}
		err := s.read(src, skip, s.gap, func(item sourceItem) error {
			if !wanted[item.id] {
				return nil
			}
			o := s.originOf(src, item)
			if !s.authorized(src, &item, o) || !s.matches(src, item, o) {
				return nil
			}
			if err := o.allowed(s.access, op); err != nil {
				return err
			}
			found[item.id] = append(found[item.id], chatCopy{source: src, item: item, origin: o})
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
		c, ok := found[id][0], true
		if isChat(id) {
			c, ok = s.settle(id, found[id])
		}
		if !ok {
			return errors.New("這個對話的來源沒有完整讀取，先前遮蔽的內容暫不提供")
		}
		if err := use(c.source, c.item, c.origin); err != nil {
			return err
		}
	}
	return nil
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
	taken              map[string]string // 由條目來源推回的進度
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
				item, recorded := record[id]
				if !recorded && isChat(id) {
					item.Seen = i.taken[id]
				}
				change(&item, merged(id, item.Seen, version))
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
		release, err := i.recheck(w)
		if err != nil {
			return nil, err
		}
		defer release()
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
	current := !isChat(item.id) && item.version() == version
	if isChat(item.id) {
		key, want = keyHistoryImport, HistoryFull
		for _, part := range parseSpans(version) {
			whole := false // 從開頭到這一則都在目前的授權範圍內
			for n, m := range item.messages {
				if whole = m.from == part.from || whole && item.follows(n); m.pos == part.to {
					current, at = whole, m.time
				}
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

// recheck 在記憶庫鎖內以目前的授權與紀錄再核對一次，同一項不會由兩個對話各保存一筆。寫入完成後才 release。
func (i *imported) recheck(w *writer) (release func(), err error) {
	release, err = i.scan.hold()
	if err != nil {
		return nil, err
	}
	if err := i.unprocessed(w); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

func (i *imported) unprocessed(w *writer) error {
	record, err := loadImportRecord(w.access.runtimeRoot)
	if err != nil {
		return err
	}
	for _, o := range i.origins {
		if err := o.allowed(w.access, Write); err != nil {
			return err
		}
	}
	i.taken = importedFrom(w.entries)
	for id, version := range i.items {
		item, recorded := record[id]
		if !recorded {
			item.Seen = i.taken[id]
		}
		if item.Excluded || reached(id, item.Seen, version) {
			return InvalidInput("這一項已處理過，請重新執行 munin memory-import")
		}
	}
	return nil
}

// prepare 在共用的寫入流程取得鎖之後執行。
func (i *imported) prepare(w *writer, r WriteRequest, policy WritePolicy) (release func(), err error) {
	limit := densityLimits[policy.Density]
	if !r.Confirmed && limit > 0 && utf8.RuneCountInString(r.Entry.Body+r.Entry.Reason) > limit {
		return nil, InvalidInput(fmt.Sprintf("內容超過目前保存密度的 %d 字，請濃縮。細節由來源追溯", limit))
	}
	for _, o := range i.origins {
		w.origins = append(w.origins, o.contexts...)
	}
	return i.recheck(w)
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
	Hidden int   // 疑似含憑證而未提供的段數
	Next   int64 // 還有內容時的續讀位置，讀完為 0
}

// ReadHistory 在需要時才讀取原文，內容不保存到任何位置。每次讀取都重新核對授權。
func ReadHistory(r HistoryRequest) (*HistoryText, error) {
	if !isChat(r.Item) || !importRef.MatchString(r.Item+"@0") {
		return nil, InvalidInput("項目識別須照歷史索引的內容填寫")
	}
	r.Terms = withoutBlank(r.Terms)
	s, err := newImportScan(ImportRequest{RuntimeRoot: r.RuntimeRoot, Context: r.Context, Here: r.Here})
	if err != nil {
		return nil, err
	}
	result := &HistoryText{}
	err = s.find([]string{r.Item}, Read, func(src ImportSource, item sourceItem, o origin) error {
		if mode, err := s.setting(keyHistoryImport, o); err != nil {
			return err
		} else if mode == HistoryOff {
			return InvalidInput("歷史對話設為不處理，未讀取原文")
		}
		result.Source = src.Name()
		used := 0
		for at, m := range item.messages {
			if m.pos <= r.After || m.own || !mentioned(item.messages, at, r.Terms) {
				continue
			}
			line := m.line()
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
	if err != nil {
		return nil, err
	}
	release, err := s.hold()
	if err != nil {
		return nil, err
	}
	release()
	return result, nil
}

// mentioned 表示這一段含任一關鍵詞。長訊息的分段可能切開關鍵詞，因此一併比對相鄰兩段的邊緣。
func mentioned(messages []message, at int, terms []string) bool {
	text := strings.ToLower(messages[at].text)
	return len(terms) == 0 || slices.ContainsFunc(terms, func(term string) bool {
		term = strings.ToLower(term)
		near := text
		if messages[at].more && at > 0 {
			before := strings.ToLower(messages[at-1].text)
			near = before[max(0, len(before)-len(term)+1):] + near
		}
		if at+1 < len(messages) && messages[at+1].more {
			after := strings.ToLower(messages[at+1].text)
			near += after[:min(len(after), len(term)-1)]
		}
		return termIndex(near, term) >= 0
	})
}
