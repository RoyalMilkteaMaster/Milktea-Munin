package memory

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Basis 是呼叫端標明的寫入依據。核心不判讀內容，寒暄與一次性細節由呼叫端略過。
type Basis string

const (
	Requested Basis = "requested" // 使用者明確要求記住或更正
	Confirmed Basis = "confirmed" // 使用者已確認的偏好或事實
	Handoff   Basis = "handoff"   // 必要交接
	Inferred  Basis = "inferred"  // 推測
)

// WriteState 是沒有發生錯誤時的寫入結果。受限為 *Restricted，其他錯誤為失敗，兩者都沒有變更有效內容。
type WriteState string

const (
	Saved     WriteState = "saved"
	Unchanged WriteState = "unchanged"
	Undecided WriteState = "undecided" // 待確認，有效內容未變更
	Discarded WriteState = "discarded" // 已依使用者決定捨棄待確認內容，有效內容未變更
)

// RemoteState 是遠端的實際狀態，與本機結果分開回報。
type RemoteState string

const (
	RemoteNone      RemoteState = "未設定遠端，未跨設備同步"
	RemotePending   RemoteState = "尚未同步"
	RemoteUntouched RemoteState = "本次未執行同步，無法確認是否最新"
	RemoteLocalOnly RemoteState = "本機限定，不同步"
	RemoteUnknown   RemoteState = "無法確認遠端設定，未執行同步"
)

// WriteRequest 是一次新增或更正。
type WriteRequest struct {
	RuntimeRoot string
	Context     Context
	Basis       Basis
	Confirmed   bool // 使用者本人已確認這份內容，不略過版本比對

	// Entry.ID 為空字串表示新增。更正時，空的欄位表示不變更，適用範圍與種類固定不變。
	Entry   Entry
	Seen    string // 更正時必填，呼叫端所見的版本
	Private bool   // 新增為本機限定
	Now     time.Time
}

// StoredEntry 是條目與它相對於記憶庫的位置。
type StoredEntry struct {
	Entry
	Path string
}

// WriteResult 只描述實際發生的事。
type WriteResult struct {
	State    WriteState
	Reason   string       // 待確認的原因
	Current  *StoredEntry // 目前有效的條目，尚無時為 nil
	Proposal *StoredEntry // 待確認的內容。ID 為空字串表示沒有保存這份內容
	Remote   RemoteState
	Notes    []string
}

// writer 持有記憶庫鎖，並以目前授權處理一次寫入。
type writer struct {
	dataRoot string
	access   *Access
	entries  []StoredEntry
	broken   []string
}

// Remember 新增或更正一筆記憶。與所見版本不同時不覆蓋，另存為待確認條目以保留雙方。
func Remember(r WriteRequest) (*WriteResult, error) {
	if err := r.validate(); err != nil {
		return nil, err
	}
	w, unlock, err := openWriter(r.RuntimeRoot, r.Context)
	if err != nil {
		return nil, err
	}
	defer unlock()
	policy, err := w.access.WritePolicy()
	if err != nil {
		return nil, err
	}
	if r.Entry.ID != "" {
		return w.correct(r, policy)
	}
	return w.add(r, policy)
}

func (w *writer) add(r WriteRequest, policy WritePolicy) (*WriteResult, error) {
	next := r.Entry
	next.ID, next.Status, next.Replaces, next.raw = NewID("m-"), "active", "", ""
	next.Sources = mergeSources(next.Sources, r.defaultSource())
	if next.Kind == "lesson" && next.Time == "" {
		next.Time = r.Now.Format(time.DateOnly)
	}
	path := entryPath(next, r.Private, r.Now)
	if err := w.checkWrite(path, next, nil); err != nil {
		return nil, err
	}
	if err := w.checkContent(r, next, path); err != nil {
		return nil, err
	}
	for _, tag := range next.Scope {
		if id, ok := strings.CutPrefix(tag, scopeProject); ok {
			if _, err := FindProject(w.access.runtimeRoot, id); err != nil {
				return nil, err
			}
		}
	}

	if same := w.find(next, path, sameValue); same != nil {
		return w.unchanged(same), nil
	}
	var notes []string
	if r.Private && w.find(next, entryPath(next, false, r.Now), sameValue) != nil {
		notes = []string{"相同內容另存在可同步的位置，那一份與 Git 歷史、其他設備的副本不會因此移除"}
	}
	var result *WriteResult
	var err error
	similar := w.find(next, path, sameBody)
	question := policy.question(r, nil, next)
	if topic := w.find(next, path, sameTopic); topic != nil {
		// 呼叫端沒有看過既有內容，不自行判定為更正。
		if err := w.checkWrite(topic.Path, next, topic); err != nil {
			return nil, err
		}
		result, err = w.undecided(joinReasons("同主題已有內容，未覆蓋", question), next, topic, topic.Path, keepConflict(r, policy))
	} else if question != "" {
		result, err = w.undecided(question, next, nil, path, policy.Density != DensityMinimal)
	} else if similar != nil && !r.Confirmed {
		result, err = w.undecided("已有正文相同但標題不同的一筆。同一件事不必再存，確定是另一件事才另外保存", next, nil, path, false)
		if err == nil {
			result.Current = similar
		}
	} else if !r.Confirmed && w.handwritten(path, next.Title) {
		result, err = w.undecided("檔案中已有同名的手寫內容，Munin 不會改寫它，請確認是否另外保存", next, nil, path, false)
	} else {
		result, err = w.save(next, nil, path)
	}
	if err != nil {
		return nil, err
	}
	result.Notes = notes
	return result, nil
}

func (w *writer) correct(r WriteRequest, policy WritePolicy) (*WriteResult, error) {
	target, err := w.byID(r.Entry.ID)
	if err != nil {
		return nil, err
	}
	if err := w.checkWrite(target.Path, target.Entry, target); err != nil {
		return nil, err
	}
	next, err := r.applyTo(target.Entry)
	if err != nil {
		return nil, err
	}
	if r.Private && !w.isPrivate(target.Path) {
		return nil, InvalidInput("更正不會搬移條目。這筆位於可同步的位置，不能以 --private 改為本機限定")
	}
	if err := w.checkContent(r, next, target.Path); err != nil {
		return nil, err
	}
	if sameContent(target.Entry, next) && len(next.Sources) == len(target.Sources) {
		return w.unchanged(target), nil
	}
	question := ""
	if !sameContent(target.Entry, next) {
		next.Sources = mergeSources(next.Sources, r.defaultSource())
		question = policy.question(r, target, next)
	}
	if r.Seen != target.Version() {
		return w.undecided(joinReasons("既有內容與所見的版本不同，未覆蓋", question), next, target, target.Path, keepConflict(r, policy))
	}
	if question != "" {
		return w.undecided(question, next, target, target.Path, policy.Density != DensityMinimal)
	}
	return w.save(next, target, w.destination(next, target, r.Now))
}

// keepConflict 決定版本衝突時是否另存新內容。極簡密度只略過推測，其他依據一律保留雙方。
func keepConflict(r WriteRequest, policy WritePolicy) bool {
	return r.Basis != Inferred || r.Confirmed || policy.Density != DensityMinimal
}

func joinReasons(conflict, question string) string {
	if question == "" {
		return conflict
	}
	return conflict + "。" + question
}

func openWriter(runtimeRoot string, c Context) (w *writer, unlock func(), err error) {
	_, dataRoot, err := openLibrary(runtimeRoot)
	if err != nil {
		return nil, nil, err
	}
	if unlock, err = lockLibrary(runtimeRoot); err != nil {
		return nil, nil, err
	}
	// 等待鎖的期間授權可能已收緊，取得鎖後才核對。
	w = &writer{dataRoot: dataRoot}
	if w.access, err = OpenAccess(runtimeRoot, c); err == nil {
		err = w.access.Check(Write, Resource{Path: LocalState})
	}
	if err == nil {
		w.entries, w.broken, err = loadEntries(dataRoot)
	}
	if err != nil {
		unlock()
		return nil, nil, err
	}
	return w, unlock, nil
}

// loadEntries 讀取記憶庫的所有條目，broken 是含有無法解析註解的檔案。
// shortcut: 每次寫入都讀取整個記憶庫，條目多到寫入變慢時再加上可重建的索引。
func loadEntries(dataRoot string) (entries []StoredEntry, broken []string, err error) {
	root := realPath(dataRoot) // WalkDir 不進入本身是連結的起點
	seen := map[string]bool{}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir() && d.Name() == ".git":
			return filepath.SkipDir
		case d.IsDir() || filepath.Ext(path) != ".md":
			return nil
		}
		real := realPath(path)
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() || seen[real] {
			return nil // 失效的連結、連到目錄的連結，或已由另一個路徑讀過
		}
		seen[real] = true
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		doc := ParseDocument(data)
		if doc.Broken() {
			broken = append(broken, rel)
		}
		for _, e := range doc.Entries() {
			entries = append(entries, StoredEntry{e, rel})
		}
		return nil
	})
	return entries, broken, err
}

// byID 找出使用中的條目。
func (w *writer) byID(id string) (*StoredEntry, error) {
	var found *StoredEntry
	for i, e := range w.entries {
		if e.ID != id {
			continue
		}
		if found != nil {
			return nil, InvalidInput(fmt.Sprintf("多筆條目使用識別 %s，請先修正：%s、%s", id, found.Path, e.Path))
		}
		found = &w.entries[i]
	}
	switch {
	case found == nil && len(w.broken) > 0:
		return nil, InvalidInput(fmt.Sprintf("找不到條目 %s。下列檔案含無法解析的註解，請先檢查：%s", id, strings.Join(w.broken, "、")))
	case found == nil:
		return nil, InvalidInput(fmt.Sprintf("找不到條目 %s，可能已被移除。要重新保存請省略識別", id))
	}
	return found, nil
}

// find 在相同種類、相同保存範圍（可同步或本機限定）且可讀的使用中條目裡找第一筆相符的。每日摘要只比對同一天。
func (w *writer) find(next Entry, path string, match func(existing, next Entry) bool) *StoredEntry {
	for i, e := range w.entries {
		if e.Status == "active" && e.Kind == next.Kind && w.isPrivate(e.Path) == w.isPrivate(path) &&
			(e.Kind != "daily" || e.Path == path) && match(e.Entry, next) &&
			w.access.Check(Read, Resource{Path: e.Path, Scope: e.Scope}) == nil {
			return &w.entries[i]
		}
	}
	return nil
}

// sameValue 表示既有條目已涵蓋新內容，範圍可以更廣。
func sameValue(e, next Entry) bool {
	return sameText(e.Title, next.Title) && sameBody(e, next) && e.Level == next.Level && slices.Equal(e.Exceptions, next.Exceptions)
}

func sameBody(e, next Entry) bool {
	return sameText(e.Body, next.Body) && narrower(next.Scope, e.Scope)
}

func sameTopic(e, next Entry) bool {
	return sameText(e.Title, next.Title) && sameScope(e, next)
}

func sameScope(a, b Entry) bool { return narrower(a.Scope, b.Scope) && narrower(b.Scope, a.Scope) }

func sameText(a, b string) bool {
	return strings.EqualFold(strings.Join(strings.Fields(a), " "), strings.Join(strings.Fields(b), " "))
}

// sameContent 比對使用者看得到的內容，不含來源與狀態。
func sameContent(a, b Entry) bool {
	return a.Title == b.Title && a.Body == b.Body && a.Level == b.Level && a.Reason == b.Reason && a.Time == b.Time &&
		slices.Equal(a.Exceptions, b.Exceptions)
}

func (w *writer) handwritten(path, title string) bool {
	data, err := os.ReadFile(filepath.Join(w.dataRoot, path))
	return err == nil && slices.ContainsFunc(ParseDocument(data).sections, func(s section) bool {
		heading, _, _ := strings.Cut(strings.TrimPrefix(s.raw, "\ufeff"), "\n")
		return s.entry == nil && isHeading(heading) && sameText(heading[2:], title)
	})
}

func (w *writer) isPrivate(path string) bool { return w.access.isLocal(Resource{Path: path}) }

func (w *writer) checkWrite(path string, next Entry, target *StoredEntry) error {
	r := Resource{Path: path, Scope: next.Scope}
	if target != nil {
		r.From = []Resource{{Path: target.Path, Scope: target.Scope}}
	}
	return w.access.Check(Write, r)
}

func (w *writer) unchanged(current *StoredEntry) *WriteResult {
	return &WriteResult{State: Unchanged, Current: current, Remote: w.remote(current.Path, false)}
}

// undecided 保留有效內容。keep 表示另存待確認條目，內容相同的候選只留一筆。
func (w *writer) undecided(reason string, next Entry, target *StoredEntry, path string, keep bool) (*WriteResult, error) {
	next.ID, next.Status, next.Replaces, next.raw = "", "pending", "", ""
	if target != nil {
		next.Replaces = target.ID
	}
	result := &WriteResult{State: Undecided, Reason: reason, Current: target, Proposal: &StoredEntry{next, path}, Remote: w.remote(path, false)}
	if !keep {
		return result, nil
	}
	for i, e := range w.entries {
		if e.Status == "pending" && e.Kind == next.Kind && e.Replaces == next.Replaces && sameTopic(e.Entry, next) && sameContent(e.Entry, next) &&
			w.isPrivate(e.Path) == w.isPrivate(path) {
			result.Proposal = &w.entries[i]
			return result, nil
		}
	}
	next.ID = NewID("m-")
	stored, err := w.edit(path, func(doc *Document) error { return doc.Put(next) }, next.ID)
	if err != nil {
		return nil, err
	}
	result.Proposal, result.Remote = stored, w.remote(path, true)
	return result, nil
}

// destination 在教訓等級改變時移到對應目錄，其他更正留在原檔案。
func (w *writer) destination(next Entry, target *StoredEntry, now time.Time) string {
	if next.Level == target.Level {
		return target.Path
	}
	return entryPath(next, w.isPrivate(target.Path), now)
}

// save 寫入有效內容，並移除內容相同而已不需決定的候選。
func (w *writer) save(next Entry, target *StoredEntry, path string) (*WriteResult, error) {
	seen, moved := "", false
	if target != nil {
		seen = target.Version()
		moved = realPath(filepath.Join(w.dataRoot, target.Path)) != realPath(filepath.Join(w.dataRoot, path))
		if err := w.checkWrite(path, next, target); err != nil {
			return nil, err
		}
	}
	replace := func(seen string, change func(*Document) error) func(*Document) error {
		return func(doc *Document) error {
			current := ""
			for _, e := range doc.Entries() {
				if e.ID == next.ID {
					current = e.Version()
				} else if e.Status == "pending" && e.Kind == next.Kind && sameContent(e, next) && sameTopic(e, next) &&
					(e.Replaces == next.ID || e.Replaces == "") {
					doc.Remove(e.ID)
				}
			}
			if current != seen {
				return ErrVersionChanged
			}
			return change(doc)
		}
	}
	remove := func(doc *Document) error { doc.Remove(next.ID); return nil }
	expected := seen
	if moved {
		expected = ""
	}
	stored, err := w.edit(path, replace(expected, func(doc *Document) error { return doc.Put(next) }), next.ID)
	if err != nil {
		return nil, err
	}
	if moved {
		if _, err := w.edit(target.Path, replace(seen, remove), ""); err != nil {
			_, undo := w.edit(path, remove, "") // 不留下兩筆相同識別
			return nil, errors.Join(err, undo)
		}
	}
	return &WriteResult{State: Saved, Current: stored, Remote: w.remote(path, true)}, nil
}

// edit 改寫一個檔案，回傳寫入後識別為 id 的條目。
func (w *writer) edit(path string, change func(*Document) error, id string) (stored *StoredEntry, err error) {
	err = editDocument(w.dataRoot, filepath.Join(w.dataRoot, path), func(doc *Document) error {
		if err := change(doc); err != nil {
			return err
		}
		for _, e := range doc.Entries() {
			if e.ID == id {
				stored = &StoredEntry{e, path}
			}
		}
		return nil
	})
	// 不留下空檔。根文件與使用者的連結除外。
	full := filepath.Join(w.dataRoot, path)
	if info, statErr := os.Lstat(full); err == nil && statErr == nil && info.Mode().IsRegular() && info.Size() == 0 && filepath.Dir(path) != "." {
		err = os.Remove(full)
	}
	return stored, err
}

func (w *writer) remote(path string, saved bool) RemoteState {
	has, err := HasRemote(w.dataRoot)
	switch {
	case w.isPrivate(path):
		return RemoteLocalOnly
	case err != nil:
		return RemoteUnknown
	case !has:
		return RemoteNone
	case saved:
		return RemotePending
	}
	return RemoteUntouched
}

var (
	entryKinds  = []string{"profile", "preference", "rule", "decision", "lesson", "daily"}
	entryLevels = []string{"red", "orange", "yellow"}
	scopeKinds  = []string{"project", "domain", "environment", "ai"}
)

func (r *WriteRequest) validate() error {
	e := &r.Entry
	if !slices.Contains([]Basis{Requested, Confirmed, Handoff, Inferred}, r.Basis) {
		return InvalidInput("必須標明寫入依據：requested、confirmed、handoff 或 inferred。寒暄與一次性細節不保存")
	}
	for _, field := range []*string{&e.Title, &e.Body, &e.Reason, &e.Time} {
		*field = strings.Trim(toLF(*field), blank)
	}
	if e.Level != "" && !slices.Contains(entryLevels, e.Level) {
		return InvalidInput("等級須為 red、orange 或 yellow")
	}
	if _, err := time.Parse(time.DateOnly, e.Time); e.Time != "" && err != nil {
		return InvalidInput("時間格式為 YYYY-MM-DD")
	}
	for _, source := range e.Sources {
		if kind, id, _ := strings.Cut(source, ":"); strings.TrimSpace(kind) == "" || strings.TrimSpace(id) == "" {
			return InvalidInput(fmt.Sprintf("來源 %q 的格式須為 類型:識別", source))
		}
	}
	if e.ID != "" {
		return nil // 其餘欄位以既有條目為準
	}
	if r.Seen != "" {
		return InvalidInput("所見版本只用於更正，須同時指明條目識別")
	}
	switch {
	case e.Kind == "overview":
		return InvalidInput("專案概覽與進度請使用 munin project-update")
	case !slices.Contains(entryKinds, e.Kind):
		return InvalidInput("種類須為 " + strings.Join(entryKinds, "、"))
	case e.Title == "" || e.Body == "":
		return InvalidInput("新增時須提供標題與正文")
	case e.Kind == "lesson" && (e.Level == "" || e.Reason == ""):
		return InvalidInput("教訓須提供等級與原因")
	}
	if err := r.checkLessonFields(e.Kind); err != nil {
		return err
	}
	return normalizeScope(e)
}

func (r *WriteRequest) checkLessonFields(kind string) error {
	e := r.Entry
	if kind != "lesson" && (e.Level != "" || e.Reason != "" || e.Time != "" || len(e.Exceptions) > 0) {
		return InvalidInput("等級、原因、時間與例外只用於教訓")
	}
	return nil
}

// normalizeScope 要求明確的適用範圍，不自行推定為全域。
func normalizeScope(e *Entry) error {
	scope := []string{}
	for _, tag := range e.Scope {
		kind, _ := splitTag(tag)
		_, id, _ := strings.Cut(tag, ":")
		id = strings.TrimSpace(id)
		switch {
		case kind == "global" && id == "":
			tag = kind
		case slices.Contains(scopeKinds, kind) && id != "" && id != None:
			tag = kind + ":" + id
		default:
			return InvalidInput(fmt.Sprintf("適用範圍 %q 無效，須為 global 或 %s 加上 :識別", tag, strings.Join(scopeKinds, "、")))
		}
		if !slices.Contains(scope, tag) {
			scope = append(scope, tag)
		}
	}
	if len(scope) == 0 || len(scope) > 1 && slices.Contains(scope, "global") {
		return InvalidInput("須指明適用範圍，global 不可與其他範圍並用")
	}
	e.Scope = scope
	return nil
}

// applyTo 把更正套用到既有條目，識別、種類、範圍與不認得的欄位不變。
func (r *WriteRequest) applyTo(target Entry) (Entry, error) {
	e, next := r.Entry, target
	switch {
	case target.Status == "pending":
		return next, InvalidInput("這是待確認的內容，請使用 munin memory-pending 決定")
	case target.Status != "active":
		return next, InvalidInput("這筆已不是使用中的內容，未更正")
	case !slices.Contains(entryKinds, target.Kind):
		return next, InvalidInput("這種條目由其他功能維護，專案概覽請使用 munin project-update")
	case e.Kind != "" && e.Kind != target.Kind:
		return next, InvalidInput("更正不能改變種類")
	}
	if len(e.Scope) > 0 {
		if err := normalizeScope(&e); err != nil {
			return next, err
		}
		if !sameScope(e, target) {
			return next, InvalidInput("更正不能改變適用範圍，不同情境請另存一筆")
		}
	}
	if err := r.checkLessonFields(target.Kind); err != nil {
		return next, err
	}
	for _, field := range []struct {
		to    *string
		value string
	}{{&next.Title, e.Title}, {&next.Body, e.Body}, {&next.Level, e.Level}, {&next.Reason, e.Reason}, {&next.Time, e.Time}} {
		if field.value != "" {
			*field.to = field.value
		}
	}
	if len(e.Exceptions) > 0 {
		next.Exceptions = e.Exceptions
	}
	next.Sources = mergeSources(target.Sources, e.Sources...)
	return next, nil
}

func (r *WriteRequest) defaultSource() string {
	kind := "assistant:"
	if r.Confirmed || r.Basis == Requested || r.Basis == Confirmed {
		kind = "user:"
	}
	return kind + r.Now.Format(time.DateOnly)
}

func mergeSources(existing []string, added ...string) []string {
	merged := slices.Clone(existing)
	for _, source := range added {
		if !slices.Contains(merged, source) {
			merged = append(merged, source)
		}
	}
	return merged
}

// secretPattern 只攔截明確的憑證格式。
// shortcut: 無法辨識沒有固定格式的憑證，匯入功能需要更完整的去敏時再擴充。
var secretPattern = regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----|\b(gh[pousr]_|github_pat_|sk-|xox[abprs]-|AKIA|AIza)[A-Za-z0-9_-]{12,}|(?i)(password|passwd|密碼|secret|token|api[_ -]?key)\s*[=:：]\s*[!-~]{8,}`)

// checkContent 拒絕會破壞檔案結構的內容與憑證，並避免把這台電腦的路徑寫進可同步的檔案。
// 後兩項只檢查這次提供的內容，不妨礙使用者更正既有條目。
func (w *writer) checkContent(r WriteRequest, next Entry, path string) error {
	if _, err := next.markdown(); err != nil {
		return InvalidInput(err.Error())
	}
	e := r.Entry
	text := strings.Join(slices.Concat([]string{e.Title, e.Body, e.Reason}, e.Exceptions, e.Sources, e.Scope), "\n")
	if secretPattern.MatchString(text) {
		return InvalidInput("內容疑似含密碼、金鑰或存取代碼，這類資料不保存為記憶")
	}
	if w.isPrivate(path) {
		return nil
	}
	home, _ := os.UserHomeDir()
	for _, local := range []string{home, w.dataRoot, r.Context.Dir} {
		// 最上層目錄（例如 /tmp）不足以識別這台電腦。
		if local != "" && filepath.Dir(filepath.Dir(local)) != filepath.Dir(local) && strings.Contains(text, local) {
			return InvalidInput("可同步的記憶不可包含本機路徑。請改用專案內相對路徑，或以 --private 保存為本機限定")
		}
	}
	return nil
}

// entryPath 依種類、範圍與等級決定新條目相對於記憶庫的位置。
func entryPath(e Entry, private bool, now time.Time) string {
	path := ""
	switch topic := topicFile(e.Scope); e.Kind {
	case "profile":
		path = "USER.md"
	case "preference":
		path = "PREFERENCES.md"
		if topic != "global.md" {
			path = filepath.Join("preferences", topic)
		}
	case "rule":
		path = "RULES.md"
	case "decision":
		path = filepath.Join("decisions", topic)
	case "lesson":
		path = filepath.Join("lessons", e.Level, topic)
	case "daily":
		path = filepath.Join("daily", now.Format(time.DateOnly)+".md")
	}
	if private {
		path = filepath.Join("private", path)
	}
	return path
}
