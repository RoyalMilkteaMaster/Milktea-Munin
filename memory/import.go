package memory

import (
	"cmp"
	"encoding/json"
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

	parts []Candidate // 內容相同而合為一項的各個來源，每個都是完整的一項。只有一個來源時為 nil
}

// joined 將內容相同的各個來源合為一項，顯示第一個的文字、日期與相關內容，代號與原處則全部列出。
func joined(parts []Candidate) Candidate {
	c := parts[0]
	if len(parts) == 1 {
		return c
	}
	c.parts, c.Refs, c.At, c.Finds = parts, nil, nil, nil
	for _, p := range parts {
		c.Refs, c.At, c.Finds = append(c.Refs, p.Refs...), append(c.At, p.At...), append(c.Finds, p.Finds...)
	}
	return c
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

	Unfinished []Unfinished  // 沒有完成的安全核對
	Notices    []ScopeNotice // 加上範圍限制的既有索引，告知後以 ClearScopeNotices 清除
	Unsure     []string      // 無法確認標題來源的舊版索引
	Retitled   []string      // 舊版標題因對話有未提供的內容而移除的索引
	Unshown    []string      // 使用者的標題因對話有未提供的內容，暫不由搜尋顯示的索引
	Unread     []string      // history/ 中有條目讀不出來的檔案，由使用者修正
	NoKey      bool          // 還沒有匯入過，不能產生找到檔案的命令

	HiddenParts []HiddenPart // 這次讀取的部分。沒有改變而不重讀的對話只計入 Hidden
}

// importScan 是一次讀取來源的共同狀態。讀取期間不持有鎖，寫入前以新的授權與紀錄重新核對。
type importScan struct {
	ImportRequest
	access   *Access
	dataRoot string
	sources  []ImportSource
	record   importRecord
	marks    exclusions
	entries  []StoredEntry
	taken    map[string]string // 由條目來源得知已匯入的版本
	roots    []string
	settings string                // 影響處理方式的設定，改變時重新核對所有對話
	guard    string                // 來源授權、存取限制與偏好，寫入前須與讀取時相同
	special  []string              // 另有設定的專案
	projects map[string]place      // 工作目錄的狀態，見 place
	accounts map[string]string     // 來源所屬的帳號
	origins  map[string]sourceChat // 原生記憶的來源對話
	chats    map[string]bool       // 判斷過的對話，識別的雜湊
	relied   map[string]*basis     // 各項目已登記的判斷依據，見 rely
	checked  *checkedBasis         // 最近一次 hold 核對過的依據
	held     bool                  // 正在 hold 內
	asked    bool                  // 已在 hold 取得或等過設定的鎖
	key      []byte
	keyFresh bool // 金鑰尚未保存
	keyUsed  bool

	zone      string
	ephemeral map[string]string // 隨拋對話的雜湊與記錄的等級
	report    *ImportReport
	seen      map[string]bool
	files     map[string]*hiddenFile // 有遮蔽內容的檔案
	paths     []string               // files 的順序
	changes   map[string]importedItem
	groups    map[string]int
	due       map[string]bool       // 需要讀取的對話
	copies    map[string][]chatCopy // 各對話在所有已授權來源中的副本
	order     []string              // 對話的處理順序
	views     map[string]*chatView
	failures  []*readFailure
	failed    map[string]*readFailure
	planned   *indexPlan
	platforms map[string]bool // 這次處理的對話類型，例如 claude-chat
	local     map[string]bool // 本機限定的專案，例如 project:p-…，見 findLocal
}

// chatCopy 是同一個對話在一個來源中的一份。
type chatCopy struct {
	source ImportSource
	item   sourceItem
	origin itemOrigin
	asked  bool // 符合這次的條件。其他的只用來核對，不列出
	past   bool // 內容都屬於受限的期間，只用來核對其他副本的遮蔽
}

// itemOrigin 是一個項目原本的情境，寫入前須再次核對。
type itemOrigin struct {
	contexts []Context
	projects []string // 索引所屬的已登記專案
	owners   []string // 其中與情境的專案不同、只由索引的歸屬決定的，見 place.owner
	project  string   // 供取用設定與顯示，涉及多個時為第一個
	pending  bool     // 有工作目錄的歸屬尚未確定，見 errPending
	outside  bool     // 索引所屬的專案不在來源授權的專案之內，見 errOutside。只在逐一考慮來源的副本時設定
}

func (o itemOrigin) scope() []string {
	if len(o.projects) == 0 {
		return []string{"global"}
	}
	return o.tags()
}

// possible 是工作目錄實際認定的專案與另外可能屬於的專案（見 Project.also），與核對授權時用的是同一份。
// 索引可能歸給別的專案（place.owner），所以實際認定的專案也列在這裡：它在既有索引上的限制同樣不能移除。
func (o itemOrigin) possible() (tags []string) {
	add := func(tag string) {
		if tag != scopeProject && tag != scopeProject+None && !slices.Contains(tags, tag) { // 沒有識別的專案不是某一個專案的限制
			tags = append(tags, tag)
		}
	}
	for _, c := range o.contexts {
		add(scopeProject + c.Project)
		for _, owner := range c.owners {
			if len(owner) == 1 {
				add(owner[0])
			}
		}
	}
	return tags
}

func (o itemOrigin) tags() (tags []string) {
	for _, id := range o.projects {
		tags = append(tags, scopeProject+id)
	}
	return tags
}

// errPending 表示來源的工作目錄可能屬於不只一個專案，或歸屬還沒有確定。這時不建立索引也不提供內容，
// 否則索引會沒有任何專案的限制。使用者在該目錄以 project-update 決定歸屬之後，下一次匯入照常處理。
var errPending = &Restricted{"來源的工作目錄歸屬尚未確定，暫不處理。請使用者在該目錄執行 munin project-show 查看，並以 munin project-update --project <專案識別> 決定"}

// allowed 核對內容能否保存在這台電腦。唯讀、隔離與隨拋對話在這裡排除，之後的步驟都看不到它們。
func (o itemOrigin) allowed(a *Access, op Operation) error {
	if o.pending {
		return errPending
	}
	return a.Check(op, o.resource())
}

func (o itemOrigin) resource() Resource {
	return Resource{Path: LocalState, Scope: o.scope(), Origins: o.contexts}
}

// errPast 表示項目沒有受限期間以外的內容，見 importable。
var errPast = &Restricted{"這一項是授權受限期間的內容，放寬之後也不匯入"}

// errUnsourced 表示原生記憶標明的來源對話沒有完整讀到，不能排除它曾在受限的專案或隨拋目錄工作。
var errUnsourced = &Restricted{"有原生記憶標明的來源對話沒有讀到、沒有完整讀取或沒有可辨識的內容，不能排除它含有受限的內容，不匯入。來源對話仍在時，授權讀取它的對話來源後再匯入"}

// importable 去除受限期間的內容，沒有剩下時 refused 為原因。對話逐則依訊息的時間判斷，時間不明的不匯入。
// 其他項目只有整個檔案的修改時間：限制開始以前就沒有再修改的可以匯入。之後修改過的分不出哪些是受限期間寫的，
// 只有標明來源對話，而且那個對話在受限期間結束以後才開始時，才確定都是之後的內容。
// 平台把原生記憶存在對話最初的專案，因此標明來源對話時，那個對話涉及的每一個範圍與期間也都要符合。
func (s *importScan) importable(src ImportSource, item *sourceItem, o itemOrigin) (refused, err error) {
	chat, settings := importFormats[src.Format].chats, s.access.settings
	limited := len(settings.Limits)+len(settings.Periods)+len(settings.EphemeralDirs) > 0
	if chat && limited && len(item.messages) == 0 {
		item.title = "" // 只剩標題時，無法得知它描述哪裡的內容
	}
	periods := s.access.pastLimits(o.resource(), item.path)
	var from sourceChat
	if !chat && limited && item.conversation != "" {
		if from, err = s.sourceChat(importFormats[src.Format].ai, item.conversation); err != nil {
			return nil, err
		}
		if !from.whole { // 沒有讀到的部分可能在任何地方工作
			unknown := o.contexts[0]
			unknown.Project, unknown.Dir, unknown.owners, unknown.past = "", "", nil, ""
			from.contexts = append(slices.Clone(from.contexts), unknown)
			refused = errUnsourced
		}
		at := Resource{Path: LocalState, Origins: from.contexts}
		if err := s.access.Check(Write, at); err != nil {
			return cmp.Or(refused, err), nil
		}
		periods = slices.Concat(periods, from.periods, s.access.pastLimits(at, item.path))
	}
	modified := item.time
	if chat && len(periods) > 0 {
		total := len(item.messages)
		item.messages = slices.DeleteFunc(item.messages, func(m message) bool {
			return slices.ContainsFunc(periods, func(p LimitPeriod) bool { return p.covers(m.time) })
		})
		modified = time.Now()
		if len(item.messages) < total {
			item.partial = true
		} else if info, err := os.Stat(item.path); err == nil {
			modified = info.ModTime() // 沒有期間內的訊息時，只用來決定平台的標題
		}
	}
	periods = slices.DeleteFunc(periods, func(p LimitPeriod) bool { return modified.Before(p.From) })
	after := func(at time.Time) bool { // 確定在每一段期間結束以後
		return !slices.ContainsFunc(periods, func(p LimitPeriod) bool { return p.To.IsZero() || at.Before(p.To) })
	}
	switch {
	case len(periods) == 0:
		return nil, nil
	case !chat && after(from.start):
		return nil, nil
	case !chat:
		return cmp.Or(refused, error(errPast)), nil
	case len(item.messages) == 0:
		item.title = ""
		return errPast, nil
	}
	// 平台的標題沒有時間，只有整個對話都在期間結束以後，才確定不是期間內取的。
	if item.carried || item.undated || !after(item.start) {
		item.title = ""
	}
	return nil, nil
}

// sourceChat 是一筆原生記憶標明的來源對話，取自已授權的對話來源。
type sourceChat struct {
	whole    bool      // 完整讀取，contexts 與 periods 就是全部
	start    time.Time // 最早的一筆紀錄，見 sourceItem.dated。沒有完整讀取或有時間不明的紀錄時為零值
	contexts []Context
	periods  []LimitPeriod
}

// sourceChat 只讀取這一個對話。匯出檔來自網頁或應用程式，不是原生記憶的來源，不為此解析。
func (s *importScan) sourceChat(ai, conversation string) (sourceChat, error) {
	if found, known := s.origins[conversation]; known {
		return found, nil
	}
	var found sourceChat
	copies, unsure, undated := 0, false, false
	for _, src := range s.sources {
		f := importFormats[src.Format]
		if !f.chats || f.ai != ai || strings.HasSuffix(src.Format, "-export") || s.own(src.Path) {
			continue
		}
		if on, err := s.enabled(src); err != nil {
			return found, err
		} else if !on {
			continue
		}
		r := &sourceReader{source: src, tag: f.ai + chatTag, roots: s.roots, own: s.own, mark: s.digest,
			skip: func(item *sourceItem, _ func() string) bool {
				return !strings.EqualFold(item.conversation, conversation)
			},
			lost:    func(item sourceItem, _ string) { unsure = unsure || strings.EqualFold(item.conversation, conversation) },
			missing: func(string) { unsure = true },
		}
		r.yield = func(item sourceItem) {
			copies++
			unsure, undated = unsure || item.broken != "" || item.cut || len(item.messages) == 0, undated || item.undated
			if found.start.IsZero() || item.start.Before(found.start) {
				found.start = item.start
			}
			o := s.originOf(src, item)
			found.contexts = append(found.contexts, o.contexts...)
			found.periods = append(found.periods, s.access.pastLimits(o.resource(), item.path)...)
		}
		if err := f.read(r); err != nil {
			unsure = true
		}
	}
	if found.whole = copies > 0 && !unsure; !found.whole || undated {
		found.start = time.Time{}
	}
	s.origins[conversation] = found
	return found, nil
}

// own 表示路徑屬於 Munin 自己的資料，不能作為來源。
func (s *importScan) own(path string) bool {
	return contains(s.dataRoot, path) || contains(s.RuntimeRoot, path)
}

// newImportScan 供匯入與歷史查閱使用，讀不到排除標記時停止。
func newImportScan(r ImportRequest) (*importScan, error) {
	s, err := openImportScan(r)
	if err != nil {
		return nil, err
	}
	s.marks, err = loadExclusions(s.RuntimeRoot, s.dataRoot)
	return s, err
}

// openImportScan 不讀取排除標記，只供日常寫入核對引用的來源：標記不影響保存，讀不到時也不能擋下它。
func openImportScan(r ImportRequest) (*importScan, error) {
	if err := r.validate(); err != nil {
		return nil, err
	}
	config, dataRoot, err := openLibrary(r.RuntimeRoot)
	if err != nil {
		return nil, err
	}
	r.Context = r.Context.outside()
	s := &importScan{ImportRequest: r, dataRoot: dataRoot, report: &ImportReport{}, projects: map[string]place{}, accounts: map[string]string{}, origins: map[string]sourceChat{}, chats: map[string]bool{}, relied: map[string]*basis{},
		seen: map[string]bool{}, files: map[string]*hiddenFile{}, changes: map[string]importedItem{}, groups: map[string]int{},
		due: map[string]bool{}, copies: map[string][]chatCopy{}, views: map[string]*chatView{}, failed: map[string]*readFailure{}, zone: zoneData()}
	if s.access, err = openAccess(r.RuntimeRoot, config, r.Context); err != nil { // 與來源、記憶庫位置取自同一份設定
		return nil, err
	}
	// 記不下工作目錄時停止，與記不下來源的位置相同，也不再等第二次鎖。
	if err := errors.Join(s.access.Check(Read, Resource{}), s.access.unkept); err != nil {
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
	w := &writer{dataRoot: dataRoot, access: s.access} // 只借用載入，訊息依授權說出位置
	if err := w.load(); err != nil {
		return nil, err
	}
	s.entries = w.entries
	s.taken = importedFrom(s.entries)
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
		string(config[keyAccessLimits]), string(config[keyAccessPeriods]), string(config[keyEphemeralAccess]), string(config[keyEphemeralDirs]))
	s.guard = importGuard(config, shared)
	s.ephemeral, err = ephemeralChats(r.RuntimeRoot)
	return s, err
}

// importGuard 是決定能讀取與寫入什麼的設定，處理期間改變時須停止。
func importGuard(config, shared map[string]json.RawMessage) string {
	var parts []string
	for _, key := range []string{keyDataRoot, keyMemoryEnabled, keyImportSources, keyAccessLimits, keyAccessPeriods, keyEphemeralAccess, keyEphemeralDirs, keyPreferences, keyProjectLocations} {
		parts = append(parts, plain(config[key])) // 匯入途中會寫入設定檔，見 rememberPlaces
	}
	return shortHash(append(parts, string(shared[keyPreferences]), string(shared[keyProjectPreferences]))...)
}

// hold 取得本機設定的鎖，確認接入的記憶庫、來源授權、存取限制、偏好與來源的辨識結果自讀取後都沒有改變。
// 它是匯入唯一的核對入口，每次寫入、提供原文或列出位置以前都須呼叫，不能只做其中一部分。
// 取得鎖就先記下認定的位置，核對沒有通過時也相同，記不下來就停止。通過時記下核對過的項目，之後由 confirm 逐項確認，不在其中的不能寫入或輸出。
// 持有到寫入完成，撤回授權的命令結束後就不會再有依舊授權的寫入。須在記憶庫鎖之後取得。
func (s *importScan) hold() (release func(), err error) {
	s.checked, s.asked = nil, true
	release, err = lockConfig(s.RuntimeRoot)
	if err != nil {
		return nil, err
	}
	if places := s.limitedPlaces(); len(places) > 0 {
		if err := editConfig(s.RuntimeRoot, rememberPlaces(places)); err != nil {
			release()
			return nil, err
		}
	}
	config, _, err := loadConfig(s.RuntimeRoot) // 已改接時 readConfig 仍回傳命令開始時的一份，無法發現
	if err != nil {
		release()
		return nil, err
	}
	shared, err := readSettings(filepath.Join(s.dataRoot, settingsFile))
	if err == nil && importGuard(config, shared) != s.guard {
		err = &Restricted{"來源授權、存取限制或設定在處理期間已改變，請重新執行"}
	}
	if err == nil {
		err = s.recheck()
	}
	if err != nil {
		release()
		return nil, err
	}
	unlock := release // release 是具名的回傳值，不能在新的函式中直接使用
	s.checked, s.held = &checkedBasis{maps.Clone(s.relied), maps.Clone(s.chats), maps.Clone(s.accounts), maps.Clone(s.projects)}, true
	return func() {
		s.held = false
		unlock()
	}, nil
}

// errUnchecked 表示程式漏了登記某個項目的判斷依據，或它在處理期間才出現。
var errUnchecked = &Restricted{"有項目的帳號、專案或隨拋對話沒有在這次處理中核對，未寫入也未提供，請重新執行"}

// basis 是一個項目的判斷依據：對話（識別的摘要）、來源（帳號由它判讀）與工作目錄（專案由它辨識）。
type basis struct{ chats, sources, dirs []string }

// recorded 是匯入紀錄記載的依據。登記與提交前的確認都由這裡取得，兩者的清單才不會不同。
// 來源已撤回時沒有對應的帳號可以核對，也不會為此讀取它。
func (s *importScan) recorded(item importedItem) (b basis) {
	if item.Chat != "" {
		b.chats = []string{item.Chat}
	}
	for _, t := range item.Basis {
		if t.Dir != "" {
			b.dirs = append(b.dirs, t.Dir)
		}
		for _, src := range s.sources {
			if authOf(src) == t.Auth {
				b.sources = append(b.sources, src.ID())
			}
		}
	}
	return b
}

// rely 是唯一的登記入口：記下項目 id 的依據，並在取得鎖以前取得每一項的基準，hold 才有比較的對象。
// 讀到的項目由 read 登記，沒有重新讀取的由 recall 登記。
func (s *importScan) rely(id string, b basis) {
	known := s.relied[id]
	if known == nil {
		known = &basis{}
		s.relied[id] = known
	}
	for _, chat := range b.chats {
		s.chats[chat] = true
	}
	for _, src := range s.sources {
		if slices.Contains(b.sources, src.ID()) {
			s.account(src)
		}
	}
	for _, dir := range b.dirs {
		s.place(dir)
	}
	known.chats, known.sources, known.dirs = append(known.chats, b.chats...), append(known.sources, b.sources...), append(known.dirs, b.dirs...)
}

// recall 登記匯入紀錄中的依據，供沒有重新讀取的項目使用。工作目錄在此重新辨識，等待鎖之後才有比較的對象。
func (s *importScan) recall(id string) {
	if known, recorded := s.record[id]; recorded {
		s.rely(id, s.recorded(known))
	}
}

// recallIndexed 登記這次可能寫入的既有對話：所選平台的每一筆紀錄（沿用的、讀不到來源的），
// 以及與它們合併在同一筆索引的對話。後者可能屬於沒有選取的平台，來源也可能已撤回，改寫索引時同樣要核對。
func (s *importScan) recallIndexed() {
	chosen := func(id string) bool {
		tag, _, _ := strings.Cut(id, ":")
		return s.platforms[tag]
	}
	for id := range s.record {
		if chosen(id) {
			s.recall(id)
		}
	}
	for _, e := range s.entries {
		if chats := chatsOf(e.Entry); e.Kind == "history" && slices.ContainsFunc(chats, chosen) {
			for _, id := range chats {
				s.recall(id)
			}
		}
	}
}

// checkedBasis 是一次 hold 核對過的項目，以及核對過的對話、帳號（依來源識別）與工作目錄。
type checkedBasis struct {
	items    map[string]*basis
	chats    map[string]bool
	accounts map[string]string
	projects map[string]place
}

// covers 表示 b 的每一項依據都在這一次核對過。
func (c *checkedBasis) covers(b basis) bool {
	return !slices.ContainsFunc(b.chats, func(chat string) bool { return !c.chats[chat] }) &&
		!slices.ContainsFunc(b.sources, func(id string) bool { _, ok := c.accounts[id]; return !ok }) &&
		!slices.ContainsFunc(b.dirs, func(dir string) bool { _, ok := c.projects[dir]; return !ok })
}

// confirm 確認要寫入或輸出的項目都已在最近一次 hold 內核對，清單由呼叫者即將寫入或輸出的內容取得。
// 依據取自項目本身：讀取時所在的來源、工作目錄與對話，以及匯入紀錄與這次判斷記載的。只登記識別而漏了其中一項時也會停止。
// 原生筆記的紀錄不記載來源，它的依據只在讀取時得知。
func (s *importScan) confirm(ids ...string) error {
	for _, id := range ids {
		items := []importedItem{s.record[id]}
		if v := s.views[id]; v != nil {
			items = append(items, v.item)
		}
		if !s.covered(id, items...) {
			return errUnchecked
		}
	}
	return nil
}

func (s *importScan) covered(id string, items ...importedItem) bool {
	if s.checked == nil || s.checked.items[id] == nil || !s.checked.covers(*s.checked.items[id]) {
		return false
	}
	return !slices.ContainsFunc(items, func(item importedItem) bool { return !s.checked.covers(s.recorded(item)) })
}

// confirmIndexes 核對索引描述的對話。這台電腦沒有紀錄也沒有來源的對話來自其他設備，沒有依據可以核對，也不會提供它的內容。
func (s *importScan) confirmIndexes(record importRecord, chats ...string) error {
	return s.confirm(slices.DeleteFunc(slices.Clone(chats), func(id string) bool {
		_, recorded := record[id]
		return !recorded && s.views[id] == nil
	})...)
}

// confirmReport 核對即將輸出的每一個項目。
func (s *importScan) confirmReport() error {
	var ids []string
	for _, c := range s.report.Candidates {
		for _, ref := range c.Refs {
			id, _, _ := strings.Cut(ref, "@")
			ids = append(ids, id)
		}
	}
	for _, h := range s.report.HiddenParts {
		ids = append(ids, h.item)
	}
	for _, u := range s.report.Unfinished {
		ids = append(ids, u.Chats...)
	}
	for _, n := range s.planned.notices {
		ids = append(ids, n.Item)
	}
	return s.confirm(ids...)
}

// update 是匯入紀錄在匯入期間的寫入。改變的項目由寫入前後的內容比較得知，有任何一項沒有核對過就不寫入。
func (s *importScan) update(change func(importRecord)) error {
	if !s.held {
		return errUnchecked
	}
	before, err := loadImportRecord(s.RuntimeRoot)
	if err != nil {
		return err
	}
	after := maps.Clone(before)
	change(after)
	for id, item := range after {
		if old, recorded := before[id]; (!recorded || !item.same(old)) && (s.confirm(id) != nil || !s.covered(id, item)) {
			return errUnchecked
		}
	}
	return updateImportRecord(s.RuntimeRoot, func(record importRecord) { maps.Copy(record, after) })
}

// Import 讀取已授權來源的增量：建立歷史索引，略過重複與 Munin 自己的輸出，並列出需要語意判斷的項目。
// 不呼叫模型，也不直接保存待分類的內容。
func Import(r ImportRequest) (_ *ImportReport, err error) {
	defer conceal(r.RuntimeRoot, &err)
	s, err := newImportScan(r)
	if err != nil {
		return nil, err
	}
	defer s.finish(&err)
	if err := s.access.Check(Write, Resource{Path: LocalState}); err != nil {
		return nil, err
	}
	for _, name := range r.Sources {
		if !slices.ContainsFunc(s.sources, func(src ImportSource) bool { return src.Format == name || src.ID() == name }) {
			return nil, InvalidInput("沒有這個已授權的來源，執行 munin memory-import-source 可查看：" + name)
		}
	}
	gaps, err := s.survey()
	if err != nil {
		return nil, err
	}
	skip := func(item *sourceItem, _ func() string) bool { return !s.due[item.id] }
	for _, src := range s.sources {
		f := importFormats[src.Format]
		asked := s.selected(src, f)
		if !asked && gaps[src.ID()] == nil {
			continue
		}
		if asked {
			on, err := s.enabled(src)
			if err != nil {
				return nil, err
			}
			if !on {
				gap := "記憶來源設為只用日常工作，沒有讀取原生記憶與指定文件"
				if f.chats {
					gap = "歷史對話設為不處理，沒有讀取對話"
				}
				s.gap(gap)
				continue
			}
			s.report.Sources = append(s.report.Sources, src.Name())
		}
		report := s.gap
		if !asked { // 同一個對話在其他已授權來源的副本，只用來核對
			report = func(string) {}
		}
		if f.chats && !gaps[src.ID()].due {
			for _, gap := range gaps[src.ID()].texts {
				report(gap)
			}
			continue
		}
		if err := s.read(src, skip, report, func(item sourceItem) error { return s.consider(src, item, asked) }); err != nil {
			return nil, err
		}
	}
	s.locateLines()
	for _, id := range s.order {
		if err := s.considerChat(id); err != nil {
			return nil, err
		}
	}
	s.report.Hidden += len(s.report.HiddenParts)
	s.report.Pending = s.countPending(s.entries)
	if err := s.findLocal(s.entries); err != nil {
		return nil, err
	}
	s.planned = s.plan(s.access, s.entries)
	found := s.report
	found.Unfinished, found.NoKey = s.unfinished(), s.keyFresh
	found.Changed = len(found.Candidates) > 0 || s.changed(s.planned)
	switch {
	case r.DryRun:
	case r.Locate:
		release, err := s.hold()
		if err == nil {
			release()
			err = s.confirmReport()
		}
		if err != nil {
			return s.report, err
		}
	default:
		if err = s.commit(); err == nil {
			err = s.confirmReport()
		}
	}
	found.Indexed, found.Restricted = len(s.planned.indexed), found.Restricted+len(s.planned.barred)
	found.Notices, found.Unsure, found.Retitled, found.Unshown = s.planned.notices, s.planned.unsure, s.planned.retitled, s.planned.withheld
	found.Unread = s.unreadIndexes()
	return s.report, err
}

func (s *importScan) countPending(entries []StoredEntry) (count int) {
	for _, e := range entries {
		if e.Status == "pending" && s.access.sees(e) {
			count++
		}
	}
	return count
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
func (s *importScan) setting(key string, o itemOrigin) (string, error) {
	projects := slices.Clone(o.owners) // 索引歸給它，它關閉的匯入也要遵守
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

// surveyed 是第一次讀取一個來源的結果。
type surveyed struct {
	due   bool // 其中有需要讀取的對話
	texts []string
}

// survey 找出需要讀取的對話：任何一份副本的內容、副本的組合或判斷依據與上次不同，或沒有完整讀取。
// 只計算內容的摘要，不解析也不去敏，因此沒有變動時的成本遠低於讀取。
// 同一個平台的所有已授權來源都要核對，不只這次選擇的，否則會提供另一份副本遮蔽的內容。
func (s *importScan) survey() (gaps map[string]*surveyed, err error) {
	gaps = map[string]*surveyed{}
	s.platforms = map[string]bool{}
	for _, src := range s.sources {
		if f := importFormats[src.Format]; f.chats && s.selected(src, f) {
			s.platforms[f.ai+chatTag] = true
		}
	}
	s.recallIndexed()
	stamps, here, asked := map[string][]string{}, map[string]map[string]bool{}, map[string]bool{}
	for _, src := range s.sources {
		f := importFormats[src.Format]
		if !f.chats || !s.platforms[f.ai+chatTag] {
			continue
		}
		on, err := s.enabled(src)
		if err != nil {
			return nil, err
		}
		if !on {
			continue
		}
		note := func(item *sourceItem, stamp func() string) bool {
			known := s.record[item.id]
			if known.Excluded || s.current(item.conversation) {
				return true
			}
			s.rely(item.id, basis{chats: []string{chatHash(item.conversation)}, sources: []string{src.ID()}}) // 舊的紀錄可能沒有對話識別
			content := ""
			if known.Done && known.Source != "" && !s.Locate {
				content = s.copyStamp(src, item, stamp())
			}
			if here[item.id] == nil {
				here[item.id] = map[string]bool{}
				s.order = append(s.order, item.id)
			}
			stamps[item.id], here[item.id][src.ID()] = append(stamps[item.id], content), true
			asked[item.id] = asked[item.id] || s.selected(src, f)
			return true
		}
		found := &surveyed{}
		if err := s.read(src, note, func(gap string) { found.texts = append(found.texts, gap) }, nil); err != nil {
			return nil, err
		}
		gaps[src.ID()] = found
	}
	for _, f := range s.failures {
		if id := f.item.id; id != "" && here[id] == nil && !s.record[id].Excluded && !s.current(f.item.conversation) {
			here[id] = map[string]bool{}
			s.order = append(s.order, id)
		}
		asked[f.item.id] = asked[f.item.id] || f.asked
	}
	waiting := map[string]bool{} // 舊版索引的標題須在這次完整讀取後才能決定
	for _, e := range s.entries {
		for _, id := range chatsOf(e.Entry) {
			waiting[id] = waiting[id] || s.retitles(id, e.Entry) && !s.record[id].Open
		}
	}
	for _, id := range s.order {
		known := s.record[id]
		s.due[id] = asked[id] && (!known.Done || waiting[id] || known.Source == "" || known.Source != s.version(stamps[id], known.dirs(), nil) || len(s.affecting(id, here[id], false)) > 0 ||
			s.Locate || s.filtered() && known.Hidden > 0)
		if s.due[id] {
			for at := range here[id] {
				gaps[at].due = true
			}
		} else if asked[id] {
			s.report.Hidden += known.Hidden
			s.views[id] = &chatView{id: id, item: known}
		}
	}
	// 有紀錄但讀不到任何副本的對話，也要維持範圍，並核對是不是來源沒有完整讀取。
	for _, id := range slices.Sorted(maps.Keys(s.record)) {
		if tag, _, _ := strings.Cut(id, ":"); s.platforms[tag] && here[id] == nil && !s.record[id].Excluded {
			s.order, s.due[id] = append(s.order, id), len(s.affecting(id, nil, false)) > 0
			s.views[id] = &chatView{id: id, item: s.record[id]}
		}
	}
	return gaps, nil
}

// dirs 是上次完整判斷時的工作目錄。內容相同時它們也相同，因此可以直接重新辨識專案。
func (i importedItem) dirs() (dirs []string) {
	for _, b := range i.Basis {
		dirs = append(dirs, b.Dir)
	}
	return dirs
}

// current 表示這是目前的對話，或啟動它的對話。它仍在進行中，不匯入。
func (s *importScan) current(conversation string) bool {
	return slices.ContainsFunc(s.access.viewer().chain(), func(c Context) bool { return c.Conversation != "" && c.Conversation == conversation })
}

// copyStamp 含檔案的位置，因此互換兩份副本的內容時也會重新核對。
func (s *importScan) copyStamp(src ImportSource, item *sourceItem, content string) string {
	return shortHash(content, item.path, src.ID(), s.account(src), src.ImportRange.String(), s.ephemeral[chatHash(item.conversation)])
}

// ruleVersion 是解析、去敏、主題與選擇副本的規則版本。改動其中任何一項的結果時必須同時更新，
// 否則依舊規則處理過的對話不會重新核對，先前提供的內容會留下。TestRuleVersionMatchesTheRules 會檢查。
const ruleVersion = "5"

// version 是來源的內容、規則與所有判斷依據的摘要，與副本的順序無關。
// 內容可能含有容易猜中的值，因此以金鑰計算。
// survey 的 copies 含不在授權範圍內的副本，也不知道 dates，有任何一項時摘要一定不同，因此每次都重新讀取。
func (s *importScan) version(copies, dirs, dates []string) string {
	parts := slices.Concat([]string{ruleVersion, s.settings, s.zone}, slices.Sorted(slices.Values(copies)), slices.Sorted(slices.Values(dates)))
	for _, dir := range slices.Compact(slices.Sorted(slices.Values(dirs))) {
		if dir != "" {
			at := s.place(dir)
			if parts = append(parts, dir, at.project); at.also != "" || at.missing || at.pending || at.owner != "" { // 其他情況的摘要與先前的版本相同
				parts = append(parts, at.also, strconv.FormatBool(at.missing), strconv.FormatBool(at.pending), at.owner)
			}
		}
	}
	return s.digest(strings.Join(parts, "\n"))
}

// ephemeralChats 列出記為隨拋的對話與等級。同一個對話有多個等級時全部列出。
func ephemeralChats(runtimeRoot string) (map[string]string, error) {
	files, _, err := readState(filepath.Join(runtimeRoot, "ephemeral-chats"), os.ReadDir)
	chats := map[string]string{}
	for _, file := range files {
		hash, level, _ := strings.Cut(file.Name(), ".")
		chats[hash] += level + " "
	}
	return chats, err
}

// recheck 核對來源的辨識依據：帳號、專案、隨拋對話與金鑰。只由 hold 呼叫，須持有鎖。
func (s *importScan) recheck() error {
	changed := &Restricted{"來源所屬的帳號、專案或隨拋對話在處理期間已改變，請重新執行"}
	for _, src := range s.sources {
		if account, used := s.accounts[src.ID()]; used && account != sourceAccount(s.RuntimeRoot, src) {
			return changed
		}
	}
	for dir, at := range s.projects {
		if s.access.placeOf(dir) != at {
			return changed
		}
	}
	ephemeral, err := ephemeralChats(s.RuntimeRoot)
	if err != nil {
		return err
	}
	for hash := range s.chats {
		if ephemeral[hash] != s.ephemeral[hash] {
			return changed
		}
	}
	if key, fresh, err := loadImportKey(s.RuntimeRoot); err != nil {
		return err
	} else if !s.keyFresh && (fresh || !slices.Equal(key, s.key)) {
		return &Restricted{"匯入金鑰在處理期間已改變，請重新執行"}
	}
	return nil
}

// read 讀取一個來源。無法使用時列為缺口，不影響其他來源。只有 use 的錯誤會中止。
func (s *importScan) read(src ImportSource, skip func(item *sourceItem, stamp func() string) bool, gap func(string), use func(sourceItem) error) (failed error) {
	name := src.Name() + "（" + src.Path + "）"
	f, ok := importFormats[src.Format]
	if !ok || s.own(src.Path) {
		gap(name + "：不是可用的來源")
		return nil
	}
	asked := s.selected(src, f)
	objects, ids := 0, map[string]bool{}
	r := &sourceReader{source: src, tag: src.Format, roots: s.roots, own: s.own, skip: skip, mark: s.digest}
	// 讀到的每一個項目都經過這裡，因此在這裡登記它所在的來源、工作目錄與對話，不靠之後的各條路徑記得登記。
	seen := func(item sourceItem) {
		b := basis{sources: []string{src.ID()}, dirs: item.dirs}
		if item.conversation != "" {
			b.chats = []string{chatHash(item.conversation)}
		}
		if item.id != "" {
			s.rely(item.id, b)
		}
	}
	r.lost = func(item sourceItem, reason string) {
		seen(item)
		s.fail(&readFailure{src: src, item: item, reason: reason, asked: asked})
	}
	r.missing = func(reason string) {
		gap(name + "：" + reason)
		s.fail(&readFailure{src: src, reason: reason})
	}
	r.strange = func(raw json.RawMessage) {
		objects++
		mentionedChats(raw, r.chatID, ids)
	}
	if f.chats {
		r.tag = f.ai + chatTag
	}
	r.yield = func(item sourceItem) {
		if seen(item); failed == nil {
			failed = use(item)
		}
	}
	err := f.read(r)
	if objects > 0 {
		s.fail(&readFailure{src: src, reason: "匯出檔中有物件沒有對話識別", objects: objects, ids: ids})
	}
	var path *fs.PathError
	reason := ""
	switch {
	case errors.Is(err, fs.ErrNotExist):
		reason = "找不到內容，可能尚未產生、已移走或未掛載"
	case errors.As(err, &path):
		reason = "無法讀取"
	case err != nil:
		reason = err.Error()
	}
	if reason != "" && f.chats {
		r.missing(reason)
	} else if reason != "" {
		gap(name + "：" + reason)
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
	if r.subagents > 0 {
		gap(fmt.Sprintf("%s：略過 %d 個子代理的對話檔", name, r.subagents))
	}
	return failed
}

// originOf 還原項目原本的存取情境。無法辨識的部分留空，由授權檢查採用該類最嚴的限制。
func (s *importScan) originOf(src ImportSource, item sourceItem) itemOrigin {
	f := importFormats[src.Format]
	base := Context{AI: f.ai, Account: s.account(src), Environment: s.Here, Conversation: item.conversation}
	if s.Here == "wsl" && strings.HasPrefix(realPath(src.Path), "/mnt/") {
		base.Environment = "" // 可能是 Windows 端的資料
	}
	var o itemOrigin
	var owned []string // 各個工作目錄的索引歸屬，與情境一一對應
	switch {
	case len(item.dirs) > 0:
		for _, dir := range item.dirs {
			c := base
			c.Dir = dir
			at := s.place(dir)
			o.pending = o.pending || at.pending && f.chats // 筆記不會自動建立索引，範圍由保存時決定，維持原本的處理
			o.contexts, owned = append(o.contexts, at.in(c)), append(owned, at.owner)
		}
	case item.order > 0:
		// 匯出檔來自平台的網頁或應用程式，沒有工作目錄，也不屬於這台電腦的專案與環境。
		base.Project, base.Environment, base.Ephemeral = None, None, "0"
		o.contexts = []Context{base}
	default:
		o.contexts = []Context{base}
	}
	for i, c := range o.contexts {
		project := c.Project
		if i < len(owned) && owned[i] != "" {
			project = owned[i]
			o.owners = append(o.owners, project)
		}
		if project != "" && project != None && !slices.Contains(o.projects, project) {
			o.projects = append(o.projects, project)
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

// place 是來源的工作目錄影響授權的狀態，只由 Access.placeOf 決定。取得鎖前後各取一次，任何一項不同都是改變。
type place struct {
	project string // 所屬的專案。歸屬不明或無法辨識時為空字串，確定不屬於任何已登記的專案時為 None
	also    string // 另外適用限制的專案，以換行分隔，見 Project.also
	missing bool   // 目錄不存在，無法重新辨識。與存在但歸屬不明不同：這時沿用先前紀錄的專案
	pending bool   // 見 Project.pending
	// owner 是索引的歸屬與授權依據不同時，索引所屬的專案：工作目錄是經由它登記的連結路徑記下來的，見 placeOf。
	// 它只決定索引的範圍；能不能匯入、採用哪些設定，仍看 project 與 also，另外加上它自己。
	owner string
	past  string // 因位置而適用的受限期間，是 AccessSettings.Periods 的序號，以空白分隔，見 formerly
	known string // 認定與這個位置相連的專案，以換行分隔，見 Project.known
}

// placeOf 使用取得授權時的那一份設定。
func (a *Access) placeOf(dir string) place {
	if !filepath.IsAbs(dir) {
		return place{}
	}
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		return place{missing: true}
	}
	p, err := identifyIn(a.config, a.dataRoot, dir)
	if err != nil {
		return place{}
	}
	// 授權的依據是實際辨識的結果，與對話中的授權相同：已認定的專案加上另外適用的專案（also）；歸屬不明時專案留空，
	// 採用所有專案中最嚴的限制，候選另外列在 also，供核對既有索引的限制。
	at := place{project: foldTag(cmp.Or(p.ID, None)), pending: p.pending || p.unsettled}
	others := p.also
	if p.ID == "" && len(p.Candidates) > 0 {
		at.project, others = "", p.maybe
	}
	others = slices.Sorted(slices.Values(others))
	at.also = foldTag(strings.Join(slices.Compact(others), "\n"))
	at.past, at.known = a.formerly(dir), p.known()
	// 索引的歸屬另外決定，不改變上面的授權依據。工作目錄是經由某個專案登記的連結路徑記下來的，而那裡現在沒有認定為它
	// （認定為另一個專案，或歸屬不明）：索引仍歸給登記那個路徑的專案，與加上連結的規則以前相同。
	// 只限「那一筆登記」確實通到這裡：它在 findRoot 由這個位置往上到實際的邊界為止找到的登記之中，也就是授權據以
	// 把那個專案算作這裡另外適用的同一筆。比的是登記本身，不是專案識別：同一個專案的另一筆登記通到這裡不算。
	// 文字上落在它登記的路徑之下，但實際位在更內層的獨立專案，或途中又經過另一個連結離開了它所指的目錄時，這裡與它無關。
	via := registeredVia(a.config, dir)
	leads := slices.ContainsFunc(p.links, func(l location) bool {
		return l.Project == via.Project && filepath.Clean(l.Root) == filepath.Clean(via.Root)
	})
	if via.Project != "" && via.Project != p.ID && leads {
		at.owner = foldTag(via.Project)
		at.pending = p.pending // 沒有實際登記的三種暫不匯入照舊；有實際登記時，經由連結的對話歸給登記那個路徑的專案
	}
	return at
}

// formerly 是 dir 位於先前屬於某個專案的位置時，仍然適用的受限期間。邊界與登記的比對和辨識專案相同，
// 因此工作樹與子目錄都算，另外登記的內層專案不算。
func (a *Access) formerly(dir string) string {
	locations, err := projectLocations(a.config)
	const mark = "#" // 專案識別不含這個字元
	count := len(locations)
	for i, p := range a.settings.Periods {
		if kind, _ := splitTag(p.Target); kind == "project" {
			for _, l := range p.Places {
				locations = append(locations, location{Project: mark + strconv.Itoa(i), Root: l.Root, Git: l.Git})
			}
		}
	}
	if err != nil || len(locations) == count {
		return ""
	}
	s, err := findRoot(realPath(dir), locations)
	var found []string
	for i := range a.settings.Periods {
		if id := mark + strconv.Itoa(i); err != nil || slices.Contains(s.direct, id) || slices.Contains(s.linked, id) { // 無法辨識時從嚴
			found = append(found, strconv.Itoa(i))
		}
	}
	return strings.Join(found, " ")
}

// registeredVia 回傳路徑經過連結、而且在文字上包含 dir 的那一筆登記：dir 是經由它記下來的。
// 取最長的一筆；沒有，或同樣長的有不同的專案時為零值。以實際路徑記下來的目錄不在此列。
// 它只看文字，這一筆登記是否真的通到這個位置由呼叫端以 findRoot 的結果核對。
func registeredVia(config map[string]json.RawMessage, dir string) (via location) {
	locations, err := projectLocations(config)
	if err != nil {
		return location{}
	}
	dir, longest := filepath.Clean(dir), 0
	for _, l := range locations {
		root := filepath.Clean(l.Root)
		if dir != root && !strings.HasPrefix(dir, root+string(filepath.Separator)) || len(root) < longest || linkFree(root) {
			continue
		}
		if len(root) == longest && l.Project != via.Project {
			via = location{}
			continue
		}
		via, longest = l, len(root)
	}
	return via
}

// in 讓情境 c 套用這個位置的專案，以及另外適用的限制。
func (p place) in(c Context) Context {
	c.past = p.past
	if c.Project, c.owners = p.project, nil; p.also != "" {
		c.owners = [][]string{{scopeProject + p.project}} // 歸屬不明時是沒有識別的專案，採用所有專案中最嚴的限制
		for id := range strings.SplitSeq(p.also, "\n") {
			c.owners = append(c.owners, []string{scopeProject + id})
		}
	}
	return c
}

func (s *importScan) place(dir string) place {
	at, ok := s.projects[dir]
	if !ok {
		at = s.access.placeOf(dir)
		s.projects[dir] = at
	}
	return at
}

// limitedPlaces 是這次辨識過、認定屬於受限對象而還沒有記下的工作目錄。預檢不寫入任何檔案，因此沒有。
func (s *importScan) limitedPlaces() map[string][]string {
	places := map[string][]string{}
	for dir, at := range s.projects {
		if !s.DryRun {
			s.access.limitedAt(dir, at, places)
		}
	}
	return places
}

// finish 供每一個使用 importScan 的命令以 defer 呼叫。沒有經過 hold 就結束時，例如因授權而拒絕，在這裡等待設定的鎖並記下位置。
// 經過 hold 的已在其中記下，或等不到鎖而停止，不再等第二次。
func (s *importScan) finish(err *error) {
	if places := s.limitedPlaces(); !s.asked && len(places) > 0 {
		if failed := UpdateConfig(s.RuntimeRoot, rememberPlaces(places)); failed != nil {
			*err = errors.Join(*err, failed)
		}
	}
}

func (s *importScan) projectAt(dir string) string { return s.place(dir).project }

// consider 依序檢查範圍、授權、設定、回流、敏感資料與重複，剩下的才成為待分類項目。
// asked 表示來源符合這次的條件。
func (s *importScan) consider(src ImportSource, item sourceItem, asked bool) error {
	if s.record[item.id].Excluded && !importFormats[src.Format].chats {
		s.originOf(src, item) // 檔案中第一個項目代表這個檔案，輸出其他項目的位置時也要核對它
		s.file(src, item).add(item.lines, false)
	}
	if s.seen[item.id] || s.record[item.id].Excluded || s.current(item.conversation) {
		return nil // 同一項已由另一個來源提供、已排除，或就是目前的對話
	}
	o := s.originOf(src, item)
	chat := importFormats[src.Format].chats
	// 來源只授權某些專案時，工作目錄認定的專案要在其中：不在時這個來源視同沒有這一項，與原本相同。
	// 索引所屬的專案也要在其中，這一份才能匯入；只有它不在時，這一份仍然存在，只是不能讀取（outside）。
	covered := s.authorized(src, &item, o)
	o.outside = covered && !src.coversProjects(o.owners)
	asked = asked && covered && s.matches(src, item, o)
	allowed, past := covered && !o.outside && o.allowed(s.access, Write) == nil, false
	if allowed {
		total := len(item.messages)
		refused, err := s.importable(src, &item, o)
		if err != nil {
			return err
		}
		allowed, past = refused == nil, chat && refused != nil
		switch {
		case !asked:
		case errors.Is(refused, errUnsourced):
			s.gap(errUnsourced.Reason)
		case errors.Is(refused, errPast) || len(item.messages) < total:
			s.gap("有內容屬於授權受限的期間，放寬之後仍不匯入。以 munin memory-access --list 查看期間")
		}
	}
	if chat && item.broken != "" && !s.surelyBarred(src, item, o, Write) {
		s.fail(&readFailure{src: src, item: item, reason: item.broken, asked: asked || !covered && s.selected(src, importFormats[src.Format])})
	}
	// 暫不匯入以對話為單位：這一份仍然留在 copies，considerChat 看到它就不處理整個對話，
	// 它的遮蔽與範圍依據也照樣計入。只略過這一份的話，同一個對話的其他副本會以較寬的範圍建立索引。
	// 不在來源範圍內而仍然存在的那一份相同：它不能讀取，但不能當成沒有它。
	held := chat && covered && (o.pending || o.outside || past)
	if !allowed || held {
		if asked {
			s.report.Restricted++
		}
		if asked && o.pending { // 不說出是哪個目錄，使用者由對話的工作目錄得知
			s.gap("有來源的工作目錄歸屬尚未確定，暫不處理。在該目錄執行 munin project-show 查看，並以 munin project-update --project <專案識別> 決定後再匯入")
		}
		if asked && o.outside {
			s.gap("有對話的索引所屬的專案不在來源授權的專案之內，暫不處理。需要時請使用者調整來源授權的專案範圍")
		}
		if !held {
			return nil
		}
	}
	if s.marks.has(item.id) { // 不允許的已照常計入，沒有權限的對話看不出有沒有標記
		return nil
	}
	if chat {
		s.copies[item.id] = append(s.copies[item.id], chatCopy{src, item, o, asked && !past, past})
		return nil
	}
	if !asked {
		return nil
	}
	s.seen[item.id] = true
	return s.considerNote(src, item, o)
}

// authorized 核對來源授權的專案與日期，去除對話中不在授權日期內的訊息。
func (s *importScan) authorized(src ImportSource, item *sourceItem, o itemOrigin) bool {
	if !src.coversProjects(o.scopeProjects()) {
		return false
	}
	if !importFormats[src.Format].chats {
		return src.covers(item.time)
	}
	for _, m := range item.messages {
		if !m.time.IsZero() && (m.time.Before(zoneYears[0]) || !m.time.Before(zoneYears[1])) {
			item.dates = append(item.dates, day(m.time))
		}
	}
	total := len(item.messages)
	if item.messages = slices.DeleteFunc(item.messages, func(m message) bool { return !src.covers(m.time) }); len(item.messages) < total {
		item.title, item.partial = "", true // 平台的標題可能取自未授權的部分
	}
	return true
}

// matches 核對這次命令的條件。
func (s *importScan) matches(src ImportSource, item sourceItem, o itemOrigin) bool {
	if !s.coversProjects(o.scopeProjects()) || !s.coversProjects(o.owners) {
		return false
	}
	if !importFormats[src.Format].chats {
		return s.covers(item.time)
	}
	return len(item.messages) == 0 && !s.filtered() || slices.ContainsFunc(item.messages, func(m message) bool { return s.covers(m.time) })
}

// scopeProjects 供範圍比對，未登記或不明的部分也須列出，才不會被當成限定專案的內容。
func (o itemOrigin) scopeProjects() []string {
	var projects []string
	for _, c := range o.contexts {
		projects = append(projects, c.Project)
	}
	return projects
}

func (s *importScan) considerNote(src ImportSource, item sourceItem, o itemOrigin) error {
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
	// 有遮蔽時看不出情境，不能當成相同。Munin 的摘要會隨概覽停用，不代表已保存。
	if item.mark == "" && slices.ContainsFunc(s.entries, func(e StoredEntry) bool {
		return e.Kind != "history" && !e.automatic() && gist(e.Body) == gist(item.text) && gist(e.Title) == gist(item.place) && narrower(o.scope(), e.Scope)
	}) {
		s.changes[item.id] = known
		s.report.Duplicates++
		return nil
	}
	ref := item.id + "@" + version
	var at, finds []string
	if strings.Contains(item.place+item.text, Hidden) {
		place, code := s.hiddenPlace(src, item)
		if item.line > 0 {
			place += fmt.Sprintf(" 第 %d 行", item.line)
		}
		at, finds = []string{place}, []string{s.findCommand(code)}
	}
	offer := Candidate{Refs: []string{ref}, Source: src.Name(), Place: item.place, Project: o.project,
		Date: day(item.time), Text: item.text, Hidden: at != nil, At: at, Finds: finds, Related: s.related(item.id, item.text, o)}
	key := gist(item.text) + "\n" + strings.Join(append(o.scope(), item.mark), "\n")
	if i, ok := s.groups[key]; ok && s.report.Candidates[i].Place == item.place {
		c := &s.report.Candidates[i]
		if c.parts == nil {
			c.parts = []Candidate{*c}
		}
		*c = joined(append(c.parts, offer))
		return nil
	}
	s.groups[key] = len(s.report.Candidates)
	s.report.Candidates = append(s.report.Candidates, offer)
	return nil
}

// rank 將要採用的一份排在最前面。則數相同時以私鑰標記與遮蔽較多的優先，否則另一份多出的遮蔽會使整個對話都不提供。
// 其他條件只須固定。都由內容、來源與對話識別決定，不看檔名、路徑與列舉的次序，因此次序改變或互換內容後結果相同。
func rank(copies []chatCopy) {
	sealed := func(i *sourceItem) int {
		if i.redact.sealed {
			return 1
		}
		return 0
	}
	end := func(i *sourceItem) int64 { // 長訊息分成幾段不是條件
		if len(i.messages) == 0 {
			return 0
		}
		return i.messages[len(i.messages)-1].end
	}
	slices.SortStableFunc(copies, func(b, a chatCopy) int { // 較大的在前
		x, y := &a.item, &b.item
		return cmp.Or(cmp.Compare(len(x.said), len(y.said)), cmp.Compare(sealed(x), sealed(y)), cmp.Compare(x.withheld(), y.withheld()),
			cmp.Compare(end(x), end(y)), strings.Compare(x.stamp, y.stamp),
			strings.Compare(b.source.Format, a.source.Format), strings.Compare(a.source.ID(), b.source.ID()), strings.Compare(x.conversation, y.conversation))
	})
}

// settle 核對同一個對話的各份副本，回傳最新的一份。其他副本都是它的前段，遮蔽的每一行它也都遮蔽時，才確定它較新。
// 否則只要其中一份有遮蔽，就整個對話都不提供，不能因為選了另一份而顯示被遮蔽的內容。較舊的一份顯示了最新一份遮蔽的內容時，
// 那一份也不提供。任何一份的遮蔽及於整個對話時，不一定有訊息可以比較，因此不看其他條件，全部都不提供。
// 標題沒有經過去敏，有任何遮蔽時就不使用。之後不論選用哪一份，都不會顯示被遮蔽的內容。copies 依採用的次序排列。
func settle(copies []chatCopy) (latest *chatCopy, masked bool) {
	rank(copies)
	latest = &copies[0]
	masked = slices.ContainsFunc(copies, func(c chatCopy) bool { return c.item.masked })
	hidden := slices.ContainsFunc(copies, func(c chatCopy) bool { return c.item.whole || masked && !c.item.startOf(&latest.item) })
	for i := range copies {
		if item := &copies[i].item; masked && (hidden || !item.hides(&latest.item)) {
			if item.masked, item.title = true, ""; !item.whole { // 已有更明確的原因
				item.hideAll(hiddenCopy)
			}
		} else if masked {
			item.masked, item.title = true, ""
		}
	}
	return latest, masked
}

// judge 核對對話的所有副本。沒有完整讀取時，回傳影響它的失敗。
func (s *importScan) judge(id string, copies []chatCopy) (failures []*readFailure) {
	known, recorded := s.record[id]
	here := map[string]bool{}
	masked := slices.ContainsFunc(copies, func(c chatCopy) bool { return c.item.masked })
	for _, c := range copies {
		here[c.source.ID()] = true
		// 訊息只會遮蔽它自己與之後的內容，因此原本就沒有遮蔽時，不必等它寫完。
		if c.item.cut && (masked || recorded && !known.Open) {
			s.fail(&readFailure{src: c.source, item: c.item, reason: "檔尾有沒寫完的紀錄", asked: c.asked})
		}
	}
	return s.affecting(id, here, masked)
}

// basisOf 是所有副本的情境，與副本的順序無關。
func basisOf(copies []chatCopy) (basis []topicBasis) {
	for _, c := range copies {
		for _, context := range c.origin.contexts {
			basis = append(basis, topicBasis{authOf(c.source), context.Project, context.Environment, context.Dir, context.Ephemeral})
		}
	}
	slices.SortFunc(basis, func(a, b topicBasis) int {
		return cmp.Or(strings.Compare(a.Auth, b.Auth), strings.Compare(a.Dir, b.Dir), strings.Compare(a.Project, b.Project), strings.Compare(a.Environment, b.Environment), strings.Compare(a.Ephemeral, b.Ephemeral))
	})
	return slices.Compact(basis)
}

// unknown 處理沒有完整讀取的對話：不提供內容，也不解除先前的遮蔽。讀到的遮蔽與相關的來源都要記下，之後來源消失時才不會忘記。
func (s *importScan) unknown(id string, copies []chatCopy, failures []*readFailure) {
	known, recorded := s.record[id]
	if !recorded {
		known.Seen = s.taken[id]
	}
	from := slices.Clone(known.From)
	v := &chatView{id: id}
	for _, c := range copies {
		known.Open = known.Open && !c.item.masked
		from, v.tags = append(from, c.source.ID()), append(v.tags, c.origin.tags()...)
	}
	nameable := len(copies) > 0 || s.mayName(id, failures[0])
	for _, f := range failures {
		from = append(from, f.src.ID())
		f.chats[id] = nameable
	}
	if !recorded && !nameable {
		return // 授權不允許保存與它有關的任何內容
	}
	if !known.Open {
		known.Topic = ""
	}
	known.From, known.Source, known.Done = slices.Compact(slices.Sorted(slices.Values(from))), "", false
	s.report.Hidden += known.Hidden
	v.item, s.views[id] = known, v
}

// mayName 判斷沒有副本的對話能否列出識別，依先前的情境核對，沒有時視為可能屬於任何專案。
func (s *importScan) mayName(id string, f *readFailure) bool {
	o := s.originOf(f.src, f.item)
	if known := s.record[id]; len(known.Basis) > 0 {
		o = s.basisOrigin(id, known)
	}
	return o.allowed(s.access, Read) == nil
}

func (s *importScan) considerChat(id string) error {
	copies := s.copies[id]
	if !s.due[id] || len(copies) > 0 && !slices.ContainsFunc(copies, func(c chatCopy) bool { return !c.past }) {
		return nil // 沒有受限期間以外的內容時不留下紀錄
	}
	if v := s.views[id]; v == nil && !slices.ContainsFunc(copies, func(c chatCopy) bool { return c.asked }) &&
		!slices.ContainsFunc(s.failures, func(f *readFailure) bool { return f.item.id == id && f.asked }) {
		return nil
	}
	origins := []itemOrigin{}
	for _, c := range copies {
		origins = append(origins, c.origin)
	}
	if known := s.record[id]; len(copies) == 0 && len(known.Basis) > 0 {
		origins = append(origins, s.basisOrigin(id, known))
	}
	mode := HistoryFull
	for _, o := range origins {
		value, err := s.setting(keyHistoryImport, o)
		if err != nil || value == HistoryOff {
			return err
		}
		if value != HistoryFull {
			mode = value
		}
	}
	if failures := s.judge(id, copies); len(failures) > 0 {
		s.unknown(id, copies, failures)
		return nil
	}
	if len(copies) == 0 {
		return nil
	}
	whole, masked := settle(copies) // 索引描述最新的一份，列出的內容只取自符合條件的來源
	c := &copies[max(0, slices.IndexFunc(copies, func(c chatCopy) bool { return c.asked }))]
	src, item, o := c.source, c.item, c.origin
	known, recorded := s.record[id]
	if !recorded {
		known.Seen = s.taken[id]
	}
	v := &chatView{id: id, latest: whole}
	var from, stamps, dates []string
	for _, c := range copies {
		v.tags = append(v.tags, c.origin.tags()...)
		from, dates = append(from, c.source.ID()), append(dates, c.item.dates...)
		stamps = append(stamps, s.copyStamp(c.source, &c.item, c.item.stamp))
	}
	known.Open, known.From = !masked, slices.Compact(slices.Sorted(slices.Values(from)))
	known.Topic, known.Basis, known.Chat = "", basisOf(copies), chatHash(item.conversation)
	if !item.keeper {
		known.Topic = s.topicOf(whole.item)
	}
	known.Source = s.version(stamps, known.dirs(), dates)
	known.Hidden = len(whole.item.hiddenMessages())
	finish := func(all bool) {
		known.Done = all
		v.item, s.views[id] = known, v
	}
	if slices.ContainsFunc(copies, func(c chatCopy) bool { return c.origin.pending || c.origin.outside }) {
		// 有一份副本的工作目錄歸屬尚未確定，整個對話暫不匯入：不提供原文，不建立索引。紀錄只留下各副本的遮蔽與範圍依據，
		// 既有的索引因此只會變窄；歸屬確定後工作目錄的狀態改變，下一次匯入照常處理。
		known.Topic, v.latest = "", nil
		finish(false)
		return nil
	}
	if item.keeper {
		s.report.Own++
		v.latest = nil // 不建立索引
		finish(true)
		return nil
	}
	s.locateMessages(src, item)
	if mode != HistoryFull || !slices.ContainsFunc(item.messages, func(m message) bool { return !m.own }) {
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
		if c == whole { // 指定較舊的一份時，它不提供的內容，最新的一份可能可以提供
			known.Seen = done.String()
		}
		finish(!outside && c == whole)
		return nil
	}
	known.Seen = done.String()
	offer.Text = strings.Join(texts, "\n")
	offer.Refs = []string{id + "@" + part.String() + "/" + s.offerCode(id, part, offer.Text)}
	offer.Related = s.related(item.id, offer.Text, o)
	s.report.Candidates = append(s.report.Candidates, offer)
	finish(false)
	return nil
}

// offerCode 讓代號只對當時提供的文字有效。
func (s *importScan) offerCode(id string, part span, text string) string {
	return s.digest(strings.Join([]string{id, part.String(), text}, "\n"))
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
func (s *importScan) related(id, text string, about itemOrigin) []StoredEntry {
	type match struct {
		StoredEntry
		score float64
	}
	var matches []match
	pairs := pairsOf(strings.ReplaceAll(text, Hidden, ""))
	for _, e := range s.entries {
		if e.Kind == "history" || e.Status == "archived" || !s.offered(e, about) {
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
		found = append(found, s.access.settings.shown(m.StoredEntry))
	}
	return found
}

// offered 表示既有條目可以列在 about 這一項旁邊，授權與範圍的判定與讀取相同。無法辨識的範圍一律不列出。
// 設有隔離對象時，還須適用這次對話或這一項原本的情境，因為寫錯的範圍可能只是看起來屬於別的對象。
// 沒有隔離對象時，其他專案的條目照常列出，才不會重複保存。
func (s *importScan) offered(e StoredEntry, about itemOrigin) bool {
	return !unrecognized(e.Scope) && s.access.offers(e, about.contexts...)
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

// errOutside 表示來源中有這個項目，工作目錄認定的專案也在來源授權的專案之內，但索引所屬的專案不在其中：
// 這一份不能匯入或讀取，卻仍然存在，既有索引上的限制仍有依據。與「來源中已經沒有這個項目」不同，不能據以移除限制。
var errOutside = InvalidInput("來源中仍有這個項目，但來源授權的專案不含它的索引所屬的專案，無法讀取或核對。需要時請使用者調整來源授權的專案範圍，並重新匯入，只屬於那個專案的索引就會恢復。索引已同時需要兩個專案時，重新匯入之後，再移除對話的工作目錄所經過的舊連結，並以 --scope 改為其中一個專案")

var errIncomplete = errors.New("這個對話的來源沒有完整讀取，先前遮蔽的內容暫不提供。執行 munin memory-import 可查看原因與處理方式")

var errExcluded = InvalidInput("這個項目已排除，不再讀取")

// find 由已授權的來源取得指定項目，並核對目前的範圍與授權。對話一律以所有副本判斷，copies 是全部副本，latest 是最新的一份。
func (s *importScan) find(ids []string, op Operation, use func(copies []chatCopy, latest *chatCopy) error) error {
	wanted := map[string]bool{}
	for _, id := range ids {
		if wanted[id] = true; s.record[id].Excluded {
			return errExcluded
		}
		s.recall(id)
	}
	skip := func(item *sourceItem, _ func() string) bool { return !wanted[item.id] }
	found, outside, past := map[string][]chatCopy{}, map[string]bool{}, map[string]error{}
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
			covered := s.authorized(src, &item, o)
			if f.chats && item.broken != "" && !s.surelyBarred(src, item, o, op) {
				s.fail(&readFailure{src: src, item: item, reason: item.broken})
			}
			if !covered {
				return nil
			}
			if !src.coversProjects(o.owners) { // 這一份存在，只是不能讀取：不能當成來源已經沒有這個項目
				outside[item.id] = true
				return nil
			}
			if err := o.allowed(s.access, op); err != nil {
				return err
			}
			var refused error
			if op == Write { // 明確讀取原文不是匯入，只看目前的授權
				var err error
				if refused, err = s.importable(src, &item, o); err != nil {
					return err
				}
				if refused != nil {
					past[item.id] = refused
					if !f.chats {
						return nil
					}
				}
			}
			found[item.id] = append(found[item.id], chatCopy{source: src, item: item, origin: o, past: refused != nil})
			return nil
		})
		if err != nil {
			return err
		}
	}
	for _, id := range ids {
		copies := found[id]
		if past[id] != nil && !slices.ContainsFunc(copies, func(c chatCopy) bool { return !c.past }) {
			return past[id]
		}
		if isChat(id) && len(s.judge(id, copies)) > 0 {
			return errIncomplete
		}
		if outside[id] {
			return errOutside
		}
		if len(copies) == 0 {
			return InvalidInput("這台電腦已授權的來源中沒有指定的項目。來源已不存在（例如平台自動清除舊對話）、已改變、已撤回授權，或屬於另一台設備")
		}
		if s.marks.has(id) { // 到這裡才說，沒有權限的對話得不到任何線索
			return errExcluded
		}
		latest := &copies[0]
		if isChat(id) {
			latest, _ = settle(copies)
		}
		if err := use(copies, latest); err != nil {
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
	codes              map[string]string // 對話代號中的內容短碼
	exclude            bool
	origins            []itemOrigin
	owners             map[string][]string // 原生記憶與指定文件的歸屬，記入匯入紀錄，見 indexTopics.owners
	correction, unsure bool
	mode, date         string
	taken              map[string]string // 由條目來源推回的進度
}

// DecideImport 依決定保存、合併或略過，並記錄已處理的版本。沒有保存內容時結果為 nil。
func DecideImport(d ImportDecision) (_ *WriteResult, err error) {
	defer conceal(d.RuntimeRoot, &err)
	i := &imported{items: map[string]string{}, codes: map[string]string{}, owners: map[string][]string{}, exclude: d.Exclude, correction: d.Correction, unsure: d.Unsure}
	var ids, sources []string
	for _, ref := range d.Refs {
		m := itemRef.FindStringSubmatch(ref)
		if m == nil || isChat(m[1]) != (m[3] != "") && !(d.Exclude && isChat(m[1])) || m[2] == "" && !isChat(m[1]) {
			return nil, InvalidInput("項目代號須照 munin memory-import 列出的完整內容填寫")
		}
		if _, repeated := i.items[m[1]]; !repeated {
			ids = append(ids, m[1])
		}
		i.items[m[1]], i.codes[m[1]] = m[2], m[3]
		sources = append(sources, m[1]+"@"+m[2])
	}
	if len(ids) == 0 || d.Skip && d.Exclude {
		return nil, InvalidInput("須指明項目，略過與排除只能擇一")
	}
	if d.Entry.Kind == "daily" {
		return nil, InvalidInput("每日摘要只記錄當天的交接，匯入內容請選擇其他種類")
	}
	if i.scan, err = newImportScan(ImportRequest{RuntimeRoot: d.RuntimeRoot, Context: d.Context, Here: d.Here}); err != nil {
		return nil, err
	}
	defer i.scan.finish(&err)
	if d.Exclude { // 排除對話不需要內容，因此沒有完整讀取時也能使用
		for _, id := range ids {
			if isChat(id) {
				if err := i.acceptUnread(id); err != nil {
					return nil, err
				}
			}
		}
		ids = slices.DeleteFunc(ids, isChat)
	}
	if err := i.scan.find(ids, Write, i.accept); err != nil {
		return nil, err
	}
	done := func(change func(*importedItem, string)) func(importRecord) {
		return func(record importRecord) {
			for id, version := range i.items {
				item, recorded := record[id]
				if !recorded && isChat(id) {
					item.Seen = i.taken[id]
				}
				if !isChat(id) { // 對話的歸屬由 memory-import 記下
					item.Scope = scopeTags(append(item.Scope, i.owners[id]...))
				}
				change(&item, mergedVersions(id, item.Seen, version))
				record[id] = item
			}
		}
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
		return nil, i.scan.update(done(func(item *importedItem, version string) {
			seen(item, version)
			item.Excluded = item.Excluded || d.Exclude
		}))
	}

	r := d.WriteRequest
	r.Context = i.scan.Context // 與讀取來源時相同
	r.Basis, r.Entry.Sources, r.imported = Inferred, sources, i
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
		err = updateImportRecord(d.RuntimeRoot, done(seen)) // 條目已在 prepare 的 hold 內核對並保存，這裡只記下進度，授權改變也須記下
	}
	if err != nil {
		result.Notes = append(result.Notes, "內容已處理，但匯入紀錄未能更新，下次可能再列出這一項")
	}
	return result, nil
}

// accept 確認代號仍是來源目前的內容，且設定允許這類匯入。對話以所有副本的情境從嚴核對，不因採用其中一份而放寬。
func (i *imported) accept(copies []chatCopy, latest *chatCopy) error {
	id := latest.item.id
	key, want, at, current := keyMemorySources, "", latest.item.time, false
	if version := i.items[id]; !isChat(id) {
		copies, current = copies[:1], latest.item.version() == version
	} else {
		key, want = keyHistoryImport, HistoryFull
		known, recorded := i.scan.record[id]
		if !recorded {
			known.Seen = i.scan.taken[id]
		}
		seen := known.Seen
		if reached(id, seen, version) {
			return errProcessed
		}
		part := parseSpans(version)[0]
		for _, c := range append([]chatCopy{*latest}, copies...) {
			text, last, ok := c.item.offered(part, parseSpans(seen))
			if ok && i.scan.offerCode(id, part, text) == i.codes[id] {
				at, current = last, true
				break
			}
		}
	}
	if !current {
		return InvalidInput("來源內容已改變，請重新執行 munin memory-import")
	}
	for _, c := range copies {
		if value, err := i.scan.setting(key, c.origin); err != nil {
			return err
		} else if want != "" && value != want || value == SourcesDaily {
			return InvalidInput("目前的設定不分析這類來源，未變更")
		}
		mode, err := i.scan.setting(keyConflicts, c.origin)
		if err != nil {
			return err
		}
		if i.mode != "" && i.mode != mode {
			mode = ConflictsAsk // 來源所屬專案的設定不同時從嚴
		}
		i.mode, i.origins = mode, append(i.origins, c.origin)
		if isChat(id) {
			continue
		}
		contexts := c.origin.contexts
		if c.item.conversation != "" { // 平台把它存在對話最初的專案，內容可能來自那個對話之後的任何專案
			from, err := i.scan.sourceChat(itemAI(id), c.item.conversation)
			if err != nil {
				return err
			}
			contexts = slices.Concat(contexts, from.contexts)
		}
		for _, from := range contexts {
			for _, tag := range from.tags() { // 平台由項目識別得知，環境就是這台
				if kind, _ := splitTag(tag); kind == "project" || kind == "account" {
					i.owners[id] = append(i.owners[id], tag)
				}
			}
		}
	}
	i.date = max(i.date, day(at))
	return nil
}

// offered 重新取得先前列出的一段文字。從開頭到最後一則都須在目前的授權範圍內。
func (i *sourceItem) offered(part span, done spans) (text string, at time.Time, ok bool) {
	var texts []string
	whole := false
	for n, m := range i.messages {
		if whole = m.from == part.from || whole && i.follows(n); !whole {
			continue
		}
		if line := m.line(); line != "" && !m.own && !done.covers(span{m.from, m.pos}) {
			texts = append(texts, line)
		}
		if m.pos == part.to {
			return strings.Join(texts, "\n"), m.time, true
		}
	}
	return "", time.Time{}, false
}

// acceptUnread 不讀取來源，只依先前的紀錄核對權限。
func (i *imported) acceptUnread(id string) error {
	if _, recorded := i.scan.record[id]; !recorded {
		return InvalidInput("沒有這個對話的匯入紀錄，識別須照 munin memory-import 列出的內容填寫")
	}
	o, err := i.scan.checkRecorded(id)
	if err == nil {
		i.origins = append(i.origins, o)
	}
	return err
}

// checkRecorded 由紀錄還原對話的情境，並核對目前能不能寫入。
func (s *importScan) checkRecorded(id string) (itemOrigin, error) {
	known := s.record[id]
	o := s.basisOrigin(id, known)
	if s.access.chatLevel(known.Chat) < ReadWrite {
		return o, &Restricted{"這個對話記為唯讀或隔離的隨拋聊天，未變更"}
	}
	return o, s.access.Check(Write, Resource{Path: LocalState, Scope: known.Scope, Origins: o.contexts})
}

// basisOrigin 由紀錄還原對話的情境，沒有紀錄時只知道平台。
func (s *importScan) basisOrigin(id string, known importedItem) itemOrigin {
	s.recall(id)
	ai, _, _ := strings.Cut(id, chatTag+":")
	accounts := map[string]string{}
	for _, src := range s.sources {
		accounts[authOf(src)] = s.account(src)
	}
	var o itemOrigin
	for _, b := range known.Basis {
		o.add(b.contexts(ai, accounts[b.Auth], s.place))
	}
	if len(o.contexts) == 0 {
		o.contexts = []Context{{AI: ai, Environment: s.Here}}
	}
	return o
}

var errProcessed = InvalidInput("這一項已處理過，請重新執行 munin memory-import")

// recheck 在記憶庫鎖內以目前的授權與紀錄再核對一次，同一項不會由兩個對話各保存一筆。寫入完成後才 release。
func (i *imported) recheck(w *writer) (release func(), err error) {
	release, err = i.scan.hold()
	if err != nil {
		return nil, err
	}
	if err = i.scan.confirm(slices.Collect(maps.Keys(i.items))...); err == nil {
		err = i.unprocessed(w)
	}
	if err != nil {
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
	marks, err := loadExclusions(w.access.runtimeRoot, w.dataRoot)
	if err != nil {
		return err
	}
	i.taken = importedFrom(w.entries)
	for id, version := range i.items {
		item, recorded := record[id]
		if !recorded {
			item.Seen = i.taken[id]
		}
		if item.Excluded || marks.has(id) || !(i.exclude && isChat(id)) && reached(id, item.Seen, version) {
			return errProcessed
		}
	}
	return nil
}

// prepare 在共用的寫入流程取得鎖之後執行。
func (i *imported) prepare(w *writer, r WriteRequest, policy WritePolicy, sources []string) (release func(), err error) {
	limit := densityLimits[policy.Density]
	if !r.Confirmed && limit > 0 && utf8.RuneCountInString(r.Entry.Body+r.Entry.Reason) > limit {
		return nil, InvalidInput(fmt.Sprintf("內容超過目前保存密度的 %d 字，請濃縮。細節由來源追溯", limit))
	}
	for _, o := range i.origins {
		w.origins = append(w.origins, o.contexts...)
	}
	w.chats = map[string]error{}
	for id := range i.items { // 已由 accept 核對
		w.chats[id] = nil
	}
	if w.access.limitsChats() {
		w.checkSources(i.scan, chatRefs(sources))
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
func ReadHistory(r HistoryRequest) (_ *HistoryText, err error) {
	defer conceal(r.RuntimeRoot, &err)
	if m := itemRef.FindStringSubmatch(r.Item); m == nil || !isChat(r.Item) || m[1] != r.Item {
		return nil, InvalidInput("項目識別須照歷史索引的內容填寫")
	}
	r.Terms = withoutBlank(r.Terms)
	s, err := newImportScan(ImportRequest{RuntimeRoot: r.RuntimeRoot, Context: r.Context, Here: r.Here})
	if err != nil {
		return nil, err
	}
	defer s.finish(&err)
	result := &HistoryText{}
	err = s.find([]string{r.Item}, Read, func(copies []chatCopy, latest *chatCopy) error {
		for _, c := range copies {
			if mode, err := s.setting(keyHistoryImport, c.origin); err != nil {
				return err
			} else if mode == HistoryOff {
				return InvalidInput("歷史對話設為不處理，未讀取原文")
			}
		}
		item := latest.item
		result.Source = latest.source.Name()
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
	if err := s.confirm(r.Item); err != nil {
		return nil, err
	}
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
