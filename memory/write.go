package memory

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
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
	NotSecret   bool // 使用者本人已確認輸入與所見版本不是憑證，見 CheckSecret

	// Entry.ID 為空字串表示新增。更正時，空的欄位表示不變更，適用範圍與種類固定不變。
	Entry   Entry
	Seen    string // 更正時必填，呼叫端所見的版本
	Private bool   // 新增為本機限定
	Now     time.Time

	imported *imported // 由匯入流程設定，見 DecideImport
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
	dataRoot  string
	access    *Access
	entries   []StoredEntry
	broken    []StoredEntry // 未能讀取或條目註解有問題的檔案，見 loadEntries
	masked    []StoredEntry // 有內容在 PEM 起始標記之後的位置，見 loadEntries
	notSecret bool
	origins   []Context        // 匯入內容原本的存取情境
	automatic string           // 這次自動加入的日期來源，使用者明確指定時為空字串
	chats     map[string]error // 對話與原生記憶作為來源時的核對結果，nil 表示這項操作不核對，見 holdSources
	kept      []StoredEntry    // 隔離中的原有條目，要放回或清除，它們引用的對話不算新加，見 checkChats
	local     bool             // 封存與遺忘：匯入的索引帶上這台電腦已知的限制再核對授權，見 mark
}

// Remember 新增或更正一筆記憶。與所見版本不同時不覆蓋，另存為待確認條目以保留雙方。
func Remember(r WriteRequest) (_ *WriteResult, err error) {
	defer conceal(r.RuntimeRoot, &err)
	// 先檢查所有輸入，之後的錯誤與提示才能引用它們。
	e := r.Entry
	input := strings.Join(slices.Concat([]string{e.Title, e.Body, e.Reason, e.Time, e.Level, e.Kind, e.ID, r.Seen, string(r.Basis)}, e.Exceptions, e.Sources, e.Scope), "\n")
	asked := CheckSecret(input, r.NotSecret)
	var question *NeedsConfirmation
	if asked != nil && (e.ID == "" || !errors.As(asked, &question)) {
		return nil, asked
	}
	result, err := remember(r, SecretWords(input))
	// 更正時等到讀出既有內容才一併詢問。提早失敗的訊息可能引用輸入，仍以詢問優先。
	if invalid := InvalidInput(""); asked != nil && errors.As(err, &invalid) {
		return nil, asked
	}
	return result, err
}

func remember(r WriteRequest, words string) (result *WriteResult, err error) {
	if err := r.validate(); err != nil {
		return nil, err
	}
	w, unlock, err := openWriter(r.RuntimeRoot, r.Context)
	if err != nil {
		return nil, err
	}
	defer unlock()
	defer func() { w.show(result) }()
	w.notSecret = r.NotSecret
	if source := r.defaultSource(); !slices.Contains(r.Entry.Sources, source) {
		w.automatic = source
	}
	policy, err := w.access.WritePolicy()
	if err != nil {
		return nil, err
	}
	sources := slices.Clone(r.Entry.Sources)
	for _, e := range w.entries { // 更正保留的來源同樣核對
		if r.Entry.ID != "" && e.ID == r.Entry.ID {
			sources = append(sources, e.Sources...)
		}
	}
	var release func()
	if r.imported != nil {
		release, err = r.imported.prepare(w, r, policy, sources)
	} else if release, err = w.holdSources(sources); err == nil {
		if policy, err = w.access.WritePolicy(); err != nil { // 等待期間偏好也可能改變
			release()
		}
	}
	if err != nil {
		return nil, err
	}
	defer release()
	if r.Entry.ID != "" {
		return w.correct(r, policy, words)
	}
	return w.add(r, policy)
}

func (w *writer) add(r WriteRequest, policy WritePolicy) (*WriteResult, error) {
	next := r.Entry
	next.ID, next.Status, next.Replaces, next.raw = NewID("m-"), "active", "", ""
	next.Exceptions = withoutBlank(next.Exceptions)
	path := entryPath(next, r.Private, r.Now)
	if err := w.checkWrite(path, next, nil); err != nil {
		return nil, err
	}
	for _, tag := range next.Scope {
		if id, ok := strings.CutPrefix(tag, scopeProject); ok {
			if _, err := findIn(w.access.config, w.dataRoot, id); err != nil {
				return nil, err
			}
		}
	}

	// 先看同範圍的現值，沒有時才看較廣的範圍。較廣的現值互相不同時，無法確定哪一筆適用，仍另外保存。
	topic := w.find(next, path, r.Private, sameTopic)
	same := topic
	if topic == nil && w.find(next, path, r.Private, func(e, next StoredEntry) bool { return covers(e, next) && !sameValue(e.Entry, next.Entry) }) == nil {
		same = w.find(next, path, r.Private, covers)
	}
	if same != nil && sameValue(same.Entry, next) {
		result := w.unchanged(same)
		result.Notes = w.otherPlace(next, path)
		if missing := missingSources(same.Sources, next.Sources); len(missing) > 0 {
			result.Notes = append(result.Notes, "內容相同，這次的來源沒有加入："+strings.Join(missing, "、")+"。需要時以 --id 更正加入")
		}
		return result, nil
	}

	next.Sources = mergeSources(next.Sources, r.defaultSource())
	if next.Kind == "lesson" && next.Time == "" {
		next.Time = r.Now.Format(time.DateOnly)
	}
	question := policy.question(r, nil, next)
	if topic != nil {
		// 呼叫端沒有看過既有內容，不自行判定為更正。
		return w.undecided(joinReasons("同主題已有內容，未覆蓋", question), next, topic, topic.Path, keepConflict(r, policy))
	}
	if question != "" {
		return w.undecided(question, next, nil, path, policy.Density != DensityMinimal || r.imported != nil)
	}
	if !r.Confirmed {
		// 這些情況沒有要取代的現值，只列出供使用者判斷，不另存候選。
		ask := func(reason string, current *StoredEntry) (*WriteResult, error) {
			result, err := w.undecided(reason, next, nil, path, false)
			if err == nil {
				result.Current = current
			}
			return result, err
		}
		if other := w.find(next, path, !r.Private, sameTopic); other != nil && !sameValue(other.Entry, next) {
			return ask("另一個保存位置已有同主題的不同內容。要改變現值請更正那一筆，確定兩者並存才另外保存", other)
		}
		if similar := w.find(next, path, r.Private, func(e, next StoredEntry) bool {
			return strings.Trim(e.Body, blank) == strings.Trim(next.Body, blank) && narrower(next.Scope, e.Scope)
		}); similar != nil && !sameText(similar.Title, next.Title) {
			return ask("已有正文相同但標題不同的一筆。同一件事不必再存，確定是另一件事才另外保存", similar)
		}
		if w.handwritten(path, next.Title) {
			return ask("檔案中已有同名的手寫內容，Munin 不會改寫它，請確認是否另外保存", nil)
		}
	}
	return w.save(next, nil, path)
}

func (w *writer) correct(r WriteRequest, policy WritePolicy, words string) (*WriteResult, error) {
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
	if err := r.checkKept(target, words); err != nil {
		return nil, err
	}
	if hasPEM(target.raw) { // 新內容取代不了標記之後的部分
		return nil, maskedError(w.access.settings.known(target.Path))
	}
	if r.Private && !w.isPrivate(target.Path) {
		return nil, InvalidInput("更正不會搬移條目。這筆位於可同步的位置，不能以 --private 改為本機限定。使用者決定改為本機限定時，請把整筆移到 private/ 下的同一路徑，再執行 munin memory-sync 查看哪些副本仍存在")
	}
	if !sameContent(target.Entry, next) || target.unclear != "" { // 即使內容相同，也要把判定結果寫回檔案
		next.Sources = mergeSources(next.Sources, r.defaultSource())
	} else if len(next.Sources) == len(target.Sources) {
		return w.unchanged(target), nil
	}
	question := policy.question(r, target, next)
	if r.Seen != target.Version() {
		return w.undecided(joinReasons("既有內容與所見的版本不同，未覆蓋", question), next, target, target.Path, keepConflict(r, policy))
	}
	if question != "" {
		return w.undecided(question, next, target, target.Path, policy.Density != DensityMinimal || r.imported != nil && !sameContent(target.Entry, next))
	}
	return w.save(next, target, w.destination(next, target, r.Now))
}

// checkKept 檢查更正後會沿用的既有內容。使用者只能確認看過的版本，之後才出現的內容不輸出也不另存。
// words 是這次輸入提到的標示詞。
func (r *WriteRequest) checkKept(target *StoredEntry, words string) error {
	kept := target.Entry
	for _, field := range []struct {
		to    *string
		value string
	}{{&kept.Title, r.Entry.Title}, {&kept.Body, r.Entry.Body}, {&kept.Reason, r.Entry.Reason}, {&kept.Time, r.Entry.Time}} {
		if field.value != "" {
			*field.to = ""
		}
	}
	if len(r.Entry.Exceptions) > 0 {
		kept.Exceptions = nil
	}
	extra, err := json.Marshal(kept.extra)
	if err != nil {
		return err
	}
	text := kept.plain() + "\n" + string(extra)
	name := "既有內容（識別 " + r.Entry.ID + "）"
	advice := "請使用者開啟檔案移除，或在更正時以新內容取代含憑證的欄位"
	if hasPEM(text) {
		advice = maskedAdvice
	}
	if err := explicitSecret(text, "這是"+name+"，"+advice); err != nil {
		return err
	}
	existing := SecretWords(text)
	unseen := existing != "" && r.Seen != target.Version()
	if words+existing == "" || r.NotSecret && !unseen {
		return nil
	}
	var found []string
	if words != "" {
		found = append(found, "這次輸入提到"+words)
	}
	if existing != "" {
		found = append(found, name+"提到"+existing+"，請開啟檔案查看")
	}
	how := "以相同參數加上 --not-secret 執行"
	if unseen {
		how = "改用 --seen " + target.Version() + " 並加上 --not-secret 執行，會以這次輸入更正該版本"
	}
	return &NeedsConfirmation{strings.Join(found, "；") + "。無法確認是否含有憑證，請使用者檢查，確認不是憑證後，" + how}
}

// keepConflict 決定版本衝突時是否另存新內容。極簡密度只略過推測，其他依據與匯入一律保留雙方。
func keepConflict(r WriteRequest, policy WritePolicy) bool {
	return r.imported != nil || r.Basis != Inferred || r.Confirmed || policy.Density != DensityMinimal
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
	// 等待鎖的期間授權或接入的記憶庫可能已改變，取得鎖後才核對。
	w = &writer{dataRoot: dataRoot}
	if w.access, err = OpenAccess(runtimeRoot, c); err == nil {
		err = w.access.Check(Write, Resource{Path: LocalState})
	}
	if err == nil && w.access.dataRoot != dataRoot {
		err = &Restricted{"接入的記憶庫已改變，請重新執行"}
	}
	if err == nil {
		err = w.load()
	}
	if err != nil {
		unlock()
		return nil, nil, err
	}
	return w, unlock, nil
}

// load 載入所有條目，並標示使用相同識別的各筆位置，這次對話無權得知的不列出。
func (w *writer) load() (err error) {
	var pieces *[]StoredEntry
	if w.access.cited = (&cited{}); w.access.restricts(Write) || w.access.restricts(Read) { // 沒有限制時不必為來源留下每一段
		pieces = &w.access.cited.pieces
	}
	if w.entries, w.broken, w.masked, err = loadEntries(w.dataRoot, pieces); err != nil {
		var file *unreadableFile
		if errors.As(err, &file) {
			place, _ := w.access.tell(file.name, locate(file.name), nil)
			return errors.New("無法讀取，不能確認既有內容：" + cmp.Or(place, w.dataRoot))
		}
		return err
	}
	if _, err := w.access.sourceLimits(Read); err != nil { // 之後逐筆核對時不再說明原因
		return err
	}
	if w.local {
		if err := checkLocalLimits(w.access.runtimeRoot); err != nil {
			return err
		}
	}
	w.mark()
	return nil
}

// mark 在載入後標示各筆條目，重複呼叫的結果相同。
func (w *writer) mark() {
	if w.local { // 與讀取用同一個判斷。只影響授權與顯示，原文與版本不變；歷史索引不會由欄位重新寫出
		topics := &indexTopics{runtimeRoot: w.access.runtimeRoot, strict: true}
		for i, e := range w.entries {
			w.entries[i].Scope = topics.scope(e.Entry)
		}
	}
	places := map[string][]string{}
	for _, e := range w.entries {
		path := w.access.settings.known(e.Path)
		if !w.access.sees(e) {
			path = elsewhere
		}
		places[e.ID] = append(places[e.ID], path)
	}
	for i, e := range w.entries {
		if at := places[e.ID]; len(at) > 1 {
			w.entries[i].shared = strings.Join(at, "、")
		}
	}
}

// duplicated 說明識別由多筆條目使用（例如硬連結的兩個名稱），沒有時為 nil。只改其中一筆時，其他的仍是有效的舊值。
func (e StoredEntry) duplicated() error {
	if e.shared == "" {
		return nil
	}
	return InvalidInput(fmt.Sprintf("多筆條目使用識別 %s，請先修正：%s", e.ID, e.shared))
}

// unreadableFile 表示記憶庫內的檔案或目錄無法讀取。訊息沒有名稱，由知道授權的呼叫端補上。
type unreadableFile struct {
	name string // 相對於記憶庫
	err  error
}

func (e *unreadableFile) Error() string {
	return "記憶庫內有檔案或目錄無法讀取，不能確認既有內容，未變更任何資料。請使用者檢查讀取權限"
}
func (e *unreadableFile) Unwrap() error { return e.err }

// loadEntries 讀取記憶庫的所有條目，broken 是未能讀取或條目註解有問題的檔案，只有位置與已知的範圍，不能直接寫進訊息，見 Access.tell。
// 列舉的檔案與每一筆的判定都與 ReadMemory 相同，否則會以對話讀不到的內容當成現值。
// PEM 起始標記之後的內容沒有載入，masked 只有位置、由位置決定的種類，以及供核對授權的範圍。
// cited 不是 nil 時加上每個名稱可以被引用的每一段，見 citable。
// shortcut: 每次寫入都讀取整個記憶庫，條目多到寫入變慢時再加上可重建的索引。
func loadEntries(dataRoot string, cited *[]StoredEntry) (entries []StoredEntry, broken, masked []StoredEntry, err error) {
	files, unreadable, blocked := markdownFiles(dataRoot)
	damaged := func(name string, known Entry) {
		broken = append(broken, StoredEntry{known, filepath.FromSlash(name)})
	}
	for _, name := range blocked {
		damaged(name, locate(name))
	}
	for _, name := range unreadable {
		// 失效的連結沒有內容。其他情況可能藏有同主題的現值，不能繼續。
		if info, err := os.Lstat(filepath.Join(dataRoot, filepath.FromSlash(name))); err != nil || name == "" || info.Mode()&fs.ModeSymlink == 0 {
			return nil, nil, nil, &unreadableFile{name, err}
		}
		damaged(name, locate(name))
	}
	library := seenLibraryAt(dataRoot) // 第一次讀到的條目是之後準備改寫時的基準
	names := map[string][]markdown{}   // 同一個檔案可由連結以多個名稱讀到
	var order []string
	for _, f := range files {
		if names[f.real] == nil {
			order = append(order, f.real)
		}
		names[f.real] = append(names[f.real], f)
	}
	for _, real := range order {
		path := names[real][0].name
		if slices.ContainsFunc(names[real], func(f markdown) bool { return f.name == real }) {
			path = real
		}
		data, err := readRegular(filepath.Join(dataRoot, filepath.FromSlash(path)))
		if err != nil {
			return nil, nil, nil, &unreadableFile{path, err}
		}
		doc, err := parseText(path, data)
		if cited != nil {
			for _, f := range names[real] {
				var list []judgedPiece
				if err == nil {
					list = sectionPieces(f, doc.sections)
				}
				*cited = append(*cited, citable(f, list)...)
			}
		}
		if err != nil {
			damaged(path, placeOf(names[real][0]))
			continue
		}
		library.sawEntries(real, doc.Entries())
		for _, s := range doc.sections {
			if s.broken != intact {
				damaged(path, s.owner(names[real][0]))
			}
		}
		for _, entry := range doc.Entries() {
			e := judge(names[real][0], entry)
			if e.past {
				e.Status = "archived" // 對寫入而言，歷史目錄內的條目與封存相同
			}
			entries = append(entries, StoredEntry{e, filepath.FromSlash(path)})
		}
		if hidden := doc.masked(); hidden != nil {
			for _, f := range names[real][0].names() { // 看不到種類，因此每個名稱的位置都算
				for _, e := range maskedOwners(f, *hidden) {
					masked = append(masked, StoredEntry{e, filepath.FromSlash(path)})
				}
			}
		}
	}
	return entries, broken, masked, nil
}

// maskedFiles 列出目前對話可讀，但有使用中的內容在 PEM 起始標記之後的檔案。match 為 nil 時不限位置。
func (w *writer) maskedFiles(match func(StoredEntry) bool) []string {
	return w.maskedAnywhere(func(e StoredEntry) bool { return !e.deep() && (match == nil || match(e)) })
}

// maskedAnywhere 是 maskedFiles，也包含封存與歷史的位置。
func (w *writer) maskedAnywhere(match func(StoredEntry) bool) []string {
	var files []string
	for _, e := range w.masked {
		if !slices.Contains(files, e.Path) && match(e) && w.access.sees(e) {
			files = append(files, e.Path)
		}
	}
	return files
}

// shown 是供顯示的條目，見 AccessSettings.shown。
func (w *writer) shown(e *StoredEntry) *StoredEntry {
	if e == nil {
		return nil
	}
	shown := w.access.settings.shown(*e)
	return &shown
}

func (w *writer) show(r *WriteResult) {
	if r != nil {
		r.Current, r.Proposal = w.shown(r.Current), w.shown(r.Proposal)
	}
}

// known 將已確認可讀的位置寫進訊息，見 AccessSettings.known。
func (w *writer) known(files []string) string {
	var places []string
	for _, file := range files {
		if place := w.access.settings.known(file); !slices.Contains(places, place) {
			places = append(places, place)
		}
	}
	return strings.Join(places, "、")
}

// maskedTopic 列出標記之後可能有 next 同主題現值的檔案。無法得知內容，因此以位置的種類判斷，沒有特定種類的位置也算。
func (w *writer) maskedTopic(next StoredEntry, private bool) []string {
	return w.maskedFiles(func(e StoredEntry) bool {
		return w.isPrivate(e.Path) == private && (e.Kind == "" || e.Kind == "index" || e.Kind == next.Kind && e.day() == next.day())
	})
}

// byID 找出使用中的條目。
func (w *writer) byID(id string) (*StoredEntry, error) {
	for i, e := range w.entries {
		if e.ID == id {
			return &w.entries[i], e.duplicated()
		}
	}
	files := w.maskedFiles(nil)
	switch {
	case len(files) > 0:
		return nil, fmt.Errorf("找不到指定的識別，它可能在標記之後。%w", maskedError(w.known(files)))
	case len(w.broken) > 0:
		var places []string
		for _, e := range w.broken {
			if place, _ := w.access.tell(e.Path, e.Entry, nil); !slices.Contains(places, place) {
				places = append(places, place)
			}
		}
		return nil, InvalidInput(fmt.Sprintf("找不到條目 %s。下列位置有檔案的條目註解無法解析或位置不對、不是 UTF-8 文字，或經連結指向記憶庫以外等不供讀取的位置，請先檢查：%s", id, strings.Join(places, "、")))
	}
	return nil, InvalidInput(fmt.Sprintf("找不到條目 %s，可能已被移除。要重新保存請省略識別", id))
}

// find 在可同步或本機限定的可讀有效條目裡，找第一筆相符的其他條目。path 是 next 的位置。
// Munin 的每日摘要與使用者的摘要各自獨立，不互為現值。
func (w *writer) find(next Entry, path string, private bool, match func(existing, next StoredEntry) bool) *StoredEntry {
	at := StoredEntry{next, path}
	for i, e := range w.entries {
		if !e.automatic() && !next.automatic() && !e.deep() && e.Kind == next.Kind && e.ID != next.ID && w.isPrivate(e.Path) == private &&
			e.day() == at.day() && match(e, at) && w.access.sees(e) {
			return &w.entries[i]
		}
	}
	return nil
}

// day 是每日摘要的日期檔名，只與同一天的內容比對。其他種類為空字串。
func (e StoredEntry) day() string {
	if e.Kind != "daily" {
		return ""
	}
	return filepath.Base(e.Path)
}

// topic 相同表示種類、標題與適用範圍都相同，每日摘要另須為同一天。
// 讀取的「本機限定優先」與寫入的現值、衝突都以此判斷。
func (e StoredEntry) topic() string {
	return strings.Join(append([]string{e.Kind, e.day(), foldText(e.Title)}, scopeTags(e.Scope)...), "\n")
}

// sameValue 表示使用者看得到的內容相同。呼叫端沒有指明日期時不比對日期。
func sameValue(e, next Entry) bool {
	if next.Time == "" {
		next.Time = e.Time
	}
	e.Body, next.Body = strings.Trim(e.Body, blank), strings.Trim(next.Body, blank) // 只差前後空白不另存一筆
	return sameContent(e, next)
}

// covers 表示 e 是同一主題，且範圍與 next 相同或更廣。
func covers(e, next StoredEntry) bool {
	return sameText(e.Title, next.Title) && narrower(next.Scope, e.Scope)
}

func sameTopic(a, b StoredEntry) bool { return a.topic() == b.topic() }

func sameScope(a, b Entry) bool { return slices.Equal(scopeTags(a.Scope), scopeTags(b.Scope)) }

// scopeTags 是可直接比較的適用範圍。全域不構成限制，因此略去。
func scopeTags(scope []string) []string {
	var tags []string
	for _, tag := range scope {
		if tag = canonicalTag(tag); !strings.HasPrefix(tag, "global:") {
			tags = append(tags, tag)
		}
	}
	slices.Sort(tags)
	return slices.Compact(tags)
}

func sameText(a, b string) bool { return foldText(a) == foldText(b) }

// foldText 不分大小寫與空白寬度。結果與 strings.EqualFold 一致，strings.ToLower 會漏掉 Σ 與 ς 這類對應。
func foldText(s string) string {
	return strings.Map(func(c rune) rune {
		for next := unicode.SimpleFold(c); next > c; next = unicode.SimpleFold(c) {
			c = next
		}
		return c
	}, strings.Join(strings.Fields(s), " "))
}

// sameContent 比對使用者看得到的內容，不含來源與狀態。
func sameContent(a, b Entry) bool {
	return a.Title == b.Title && a.Body == b.Body && a.Level == b.Level && a.Reason == b.Reason && a.Time == b.Time &&
		slices.Equal(a.Exceptions, b.Exceptions)
}

// sameExtra 表示 e 的自訂欄位都已在 next 中。
func sameExtra(e, next Entry) bool {
	for key, value := range e.extra {
		var a, b bytes.Buffer // 只差排版的視為相同
		if json.Compact(&a, value) != nil || json.Compact(&b, next.extra[key]) != nil || !bytes.Equal(a.Bytes(), b.Bytes()) {
			return false
		}
	}
	return true
}

func (w *writer) handwritten(path, title string) bool {
	data, err := readRegular(filepath.Join(w.dataRoot, path))
	return err == nil && slices.ContainsFunc(ParseDocument(data).sections, func(s section) bool {
		heading, _, _ := strings.Cut(strings.TrimPrefix(s.raw, "\ufeff"), "\n")
		return s.entry == nil && !s.hidden && isHeading(heading) && sameText(heading[2:], title)
	})
}

func (w *writer) isPrivate(path string) bool { return w.access.isLocal(Resource{Path: path}) }

// checkWrite 核對一筆內容能不能以這個樣子保存：位置與範圍、引用的對象，以及引用的對話。
// 命令以它提早拒絕，實際寫入的每一筆另由 prepare 以最後的內容核對。target 是它所依據的既有條目。
func (w *writer) checkWrite(path string, next Entry, target *StoredEntry) error {
	r := Resource{Path: path, Scope: next.Scope, Origins: w.origins}
	if target != nil {
		r.From = []Resource{{Path: target.Path, Scope: target.Scope}}
	}
	err := w.access.Check(Write, r)
	if err == nil {
		err = w.access.checkCited(Write, next)
	}
	if err == nil && target != nil {
		err = w.access.checkCited(Write, target.Entry)
	}
	return cmp.Or(err, w.checkChats(next))
}

func (w *writer) unchanged(current *StoredEntry) *WriteResult {
	return &WriteResult{State: Unchanged, Current: current, Remote: w.remote(current.Path, false)}
}

// undecided 保留有效內容。keep 表示另存待確認條目，內容相同的候選只留一筆。
func (w *writer) undecided(reason string, next Entry, target *StoredEntry, path string, keep bool) (*WriteResult, error) {
	if err := w.checkContent(next, path); err != nil {
		return nil, err
	}
	next.ID, next.Status, next.Replaces, next.raw = "", "pending", "", ""
	if target != nil {
		next.Replaces = target.ID
	}
	if err := w.checkWrite(path, next, target); err != nil { // 不另存而只回報時也不接受
		return nil, err
	}
	result := &WriteResult{State: Undecided, Reason: reason, Current: target, Proposal: &StoredEntry{next, path}, Remote: w.remote(path, false)}
	if !keep {
		return result, nil
	}
	for i, e := range w.entries {
		if e.Status == "pending" && e.Replaces == next.Replaces && sameTopic(e, StoredEntry{next, path}) && sameContent(e.Entry, next) &&
			len(missing(append(slices.Clone(e.Sources), w.automatic), next.Sources)) == 0 && w.isPrivate(e.Path) == w.isPrivate(path) && w.access.sees(e) {
			result.Proposal = &w.entries[i]
			return result, nil
		}
	}
	next.ID = NewID("m-")
	stored, err := w.apply(next.ID, w.change(path, func(doc *Document) error { return doc.Put(next) }))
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

// save 寫入有效內容，並移除已不需決定的相同候選。跨檔搬移與 also 一起檢查與寫入，任何一個檔案不能改寫時都不變更。
func (w *writer) save(next Entry, target *StoredEntry, path string, also ...fileChange) (*WriteResult, error) {
	if err := w.checkContent(next, path); err != nil {
		return nil, err
	}
	seen, moved := "", false
	if target != nil {
		seen = target.Version()
		moved = realPath(filepath.Join(w.dataRoot, target.Path)) != realPath(filepath.Join(w.dataRoot, path))
		if err := w.checkWrite(path, next, target); err != nil {
			return nil, err
		}
		// Munin 的一筆可以與同名摘要並存，更正後就是使用者的。封存與恢復不改變內容。
		if !sameText(target.Title, next.Title) || target.automatic() && !next.automatic() {
			for _, private := range []bool{false, true} {
				if other := w.find(next, path, private, sameTopic); other != nil {
					return nil, InvalidInput(fmt.Sprintf("標題與另一筆有效內容同主題：%s（%s）。請更正那一筆，或使用不同標題", w.access.settings.id(other.ID), w.access.settings.known(other.Path)))
				}
				if files := w.maskedTopic(StoredEntry{next, path}, private); len(files) > 0 {
					return nil, fmt.Errorf("不能確認標題是否與另一筆有效內容同主題。%w", maskedError(w.known(files)))
				}
			}
		}
	}
	expect := func(doc *Document, version string) error {
		for _, e := range doc.Entries() {
			if e.ID == next.ID {
				if e.Version() != version {
					return ErrVersionChanged
				}
				return nil
			}
		}
		if version != "" {
			return ErrVersionChanged
		}
		return nil
	}
	settled := func(e StoredEntry) bool {
		return e.Status == "pending" && !next.automatic() && len(e.twice) == 0 && e.ID != next.ID && sameContent(e.Entry, next) && sameTopic(e, StoredEntry{next, e.Path}) &&
			(e.Replaces == "" || e.Replaces == next.ID) && len(missingSources(next.Sources, e.Sources)) == 0 && sameExtra(e.Entry, next)
	}
	for _, e := range w.entries { // 候選的日期可能由使用者指定，移除候選前先併入
		if (e.Path == path || target != nil && e.Path == target.Path) && settled(e) {
			next.Sources = mergeSources(next.Sources, e.Sources...)
		}
	}
	settle := func(path string, doc *Document) {
		for _, e := range w.entries {
			if e.Path == path && settled(e) {
				_ = removeSeen(doc, e) // 期間又有改動就保留
			}
		}
	}
	changes := []fileChange{w.change(path, func(doc *Document) error {
		version := seen
		if moved {
			version = ""
		}
		if err := expect(doc, version); err != nil {
			return err
		}
		settle(path, doc)
		return doc.Put(next)
	})}
	if moved {
		changes = append(changes, w.change(target.Path, func(doc *Document) error {
			if err := expect(doc, seen); err != nil {
				return err
			}
			settle(target.Path, doc)
			doc.Remove(next.ID)
			return nil
		}))
	}
	stored, err := w.apply(next.ID, append(changes, also...)...)
	if err != nil {
		return nil, err
	}
	result := &WriteResult{State: Saved, Current: stored, Remote: w.remote(path, true), Notes: append(w.otherPlace(next, path), w.maskedNote()...)}
	return result, nil
}

// maskedNote 提醒使用中的內容可能在起始標記之後另有一份。
func (w *writer) maskedNote() []string {
	files := w.maskedFiles(nil)
	if len(files) == 0 {
		return nil
	}
	return []string{"下列檔案有 PEM 的起始標記，無法確認標記之後是否已有相同或衝突的記憶。" + maskedAdvice + "：" + w.known(files)}
}

// otherPlace 說明可同步與本機限定兩處都有同主題內容的情況。
func (w *writer) otherPlace(next Entry, path string) []string {
	other := w.find(next, path, !w.isPrivate(path), sameTopic)
	if other == nil {
		return nil
	}
	at := w.access.settings.known(other.Path)
	switch {
	case !sameValue(other.Entry, next):
		return []string{"另一個保存位置仍有同主題的不同內容（" + at + "）。本機限定的內容在這台電腦優先，其他設備使用可同步的內容"}
	case w.isPrivate(path):
		return []string{"相同內容另存在可同步的位置（" + at + "），那一份與 Git 歷史、其他設備的副本不會因此移除"}
	}
	return []string{"相同內容也保存在本機限定的位置（" + at + "）"}
}

func (w *writer) change(path string, edit func(*Document) error) fileChange {
	return fileChange{filepath.Join(w.dataRoot, path), edit}
}

// prepare 是把條目寫進記憶檔的唯一關卡：prepareEdits 之後，逐一核對這次新增或改變的每一筆最後的樣子，不論由哪個步驟加上。
// 任何一筆不允許時整個操作都不寫入。同步搬移已核准的內容，由自己的授權判定，不經過這裡。
func (w *writer) prepare(changes ...fileChange) ([]*fileEdit, error) {
	for _, c := range changes { // 位置不允許時不讀取檔案，也不說明它的狀況
		name, err := filepath.Rel(w.dataRoot, c.path)
		if err == nil {
			err = w.access.checkPath(Write, name)
		}
		if err != nil {
			return nil, err
		}
	}
	edits, err := prepareEdits(w.dataRoot, changes...)
	if err != nil {
		return nil, err
	}
	for _, edit := range edits {
		old := ParseDocument(edit.before).Entries()
		written := slices.DeleteFunc(edit.after.Entries(), func(e Entry) bool {
			return slices.ContainsFunc(old, func(o Entry) bool { return o.ID == e.ID && o.Version() == e.Version() })
		})
		if len(written) == 0 {
			continue
		}
		file, err := fileAt(w.dataRoot, edit.path)
		if err != nil {
			return nil, err
		}
		for _, e := range written {
			if err := w.checkWrite(filepath.FromSlash(file.name), judge(file, e), nil); err != nil {
				return nil, err
			}
		}
	}
	return edits, nil
}

// apply 一起執行一項操作的全部改寫，回傳寫入後識別為 id 的條目，它在第一個改寫的檔案。
func (w *writer) apply(id string, changes ...fileChange) (*StoredEntry, error) {
	edits, err := w.prepare(changes...)
	if err != nil {
		return nil, err
	}
	defer closeFolders(edits)
	if err := writeFiles(edits, nil); err != nil {
		return nil, err
	}
	for _, e := range edits[0].after.Entries() {
		if e.ID == id {
			path, err := filepath.Rel(w.dataRoot, changes[0].path)
			return &StoredEntry{e, path}, err
		}
	}
	return nil, nil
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
	for _, field := range []*string{&e.Title, &e.Reason, &e.Time} {
		*field = strings.Trim(toLF(*field), blank)
	}
	e.Body = trimBody(textLines(e.Body))
	if e.Level != "" && !slices.Contains(entryLevels, e.Level) {
		return InvalidInput("等級須為 red、orange 或 yellow")
	}
	if _, err := time.Parse(time.DateOnly, e.Time); e.Time != "" && err != nil {
		return InvalidInput("時間格式為 YYYY-MM-DD")
	}
	for _, source := range e.Sources {
		if !validSource(source) {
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
	case target.unclear == unclearStatus:
		return next, InvalidInput(target.unresolved())
	case target.Status == "pending":
		return next, InvalidInput("這是待確認的內容，請使用 munin memory-pending 決定")
	case target.deep():
		return next, InvalidInput("這筆已不是使用中的內容，未更正")
	case target.unclear == unclearKind:
		return next, InvalidInput(target.unresolved())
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
		next.Exceptions = withoutBlank(e.Exceptions) // 只給空白表示清空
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

func validSource(source string) bool {
	kind, id, _ := strings.Cut(source, ":")
	return strings.TrimSpace(kind) != "" && strings.TrimSpace(id) != ""
}

func withoutBlank(list []string) (kept []string) {
	for _, item := range list {
		if item = strings.TrimSpace(item); item != "" {
			kept = append(kept, item)
		}
	}
	return kept
}

var dateSource = regexp.MustCompile(`^(user|assistant):\d{4}-\d{2}-\d{2}$`)

// missingSources 列出 have 沒有的來源。只記錄日期的預設來源不影響判斷。
func missingSources(have, want []string) []string {
	return slices.DeleteFunc(slices.Clone(want), func(s string) bool {
		return slices.Contains(have, s) || dateSource.MatchString(s)
	})
}

// missing 列出 have 沒有的項目。
func missing(have, want []string) []string {
	return slices.DeleteFunc(slices.Clone(want), func(s string) bool { return slices.Contains(have, s) })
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

// plain 是未經 JSON 跳脫的文字，只供檢查。
func (e Entry) plain() string {
	return strings.Join(slices.Concat([]string{e.Title, e.Body, e.Reason, e.Time}, e.Exceptions, e.Sources, e.Scope), "\n")
}

// checkContent 是保存任何內容前的共同檢查，候選與手動改過的候選也要經過。
// 拒絕會破壞檔案結構的內容、憑證與讀不到的位置，並避免把這台電腦的路徑寫進可同步的檔案。
func (w *writer) checkContent(e Entry, path string) error {
	if reason := e.unresolved(); reason != "" {
		return InvalidInput(reason)
	}
	text, err := e.markdown() // 檢查實際會寫入的全文，包含不認得的欄位
	var secret *SecretError
	if errors.As(err, &secret) {
		return err
	}
	if err != nil {
		return InvalidInput(err.Error())
	}
	raw := e.plain()
	if err := CheckSecret(raw+"\n"+text, w.notSecret); err != nil {
		return err
	}
	if err := checkPlace(w.dataRoot, filepath.Join(w.dataRoot, path), e); err != nil {
		return err
	}
	if w.isPrivate(path) {
		return nil
	}
	home, _ := os.UserHomeDir()
	if HasMachinePath(raw, home, w.dataRoot, w.access.context.Dir) {
		return InvalidInput("可同步的記憶不可包含本機路徑。請改用專案內相對路徑，或以 --private 保存為本機限定")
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
