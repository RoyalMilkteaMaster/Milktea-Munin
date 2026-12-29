package memory

import (
	"encoding/json"
	"maps"
	"path/filepath"
	"slices"
	"time"
)

// PendingEntry 是一筆待確認內容，以及採用後會更新的現值。
type PendingEntry struct {
	Proposal StoredEntry
	Current  *StoredEntry // 不更新既有條目，或原條目已不存在時為 nil
	Locked   error        // 不能採用也不能捨棄的原因，可以決定時為 nil
}

// Pending 列出目前對話可讀的待確認內容，不變更任何資料。
// PEM 起始標記之後可能還有候選，無法得知有幾筆，因此每個檔案列為一項，只有位置。
func Pending(runtimeRoot string, c Context) (pending []PendingEntry, err error) {
	defer conceal(runtimeRoot, &err)
	config, _, err := openLibrary(runtimeRoot)
	if err != nil {
		return nil, err
	}
	access, err := openAccess(runtimeRoot, config, c)
	if err != nil {
		return nil, err
	}
	return access.Pending()
}

// Pending 同上，供已取得授權的同一次操作沿用，不再次辨識專案。只讀取取得授權時接入的記憶庫。
func (a *Access) Pending() (pending []PendingEntry, err error) {
	defer conceal(a.runtimeRoot, &err)
	dataRoot, err := a.library()
	if err != nil {
		return nil, err
	}
	w := &writer{dataRoot: dataRoot, access: a}
	if err := w.access.Check(Read, Resource{}); err != nil {
		return nil, err
	}
	if err := w.load(); err != nil {
		return nil, err
	}
	for _, e := range w.entries {
		// 正文含標記的候選不能採用也不能捨棄，由所在的檔案代表。
		if e.Status == "pending" && !hasPEM(e.raw) && w.access.sees(e) {
			locked := w.shown(&e).duplicated()
			if locked == nil {
				locked = w.lockedOverview(e)
				conceal(a.runtimeRoot, &locked)
			}
			pending = append(pending, PendingEntry{*w.shown(&e), w.shown(w.currentOf(e)), locked})
		}
	}
	for _, path := range w.maskedFiles(nil) {
		pending = append(pending, PendingEntry{Proposal: maskedIn(w.access.settings.known(path))})
	}
	return pending, nil
}

// Decision 是使用者對一筆待確認內容的決定。
type Decision struct {
	RuntimeRoot string
	Context     Context
	ID, Seen    string // 待確認條目與所見的版本
	Current     string // 採用時，所見現值的版本，沒有現值時為空字串
	Accept      bool   // 否則捨棄
	NotSecret   bool   // 使用者本人已確認所見的雙方版本不是憑證
	Now         time.Time
}

const acceptNext = "這是待確認內容，請使用者開啟檔案移除後重新列出，或捨棄這一項"

// CheckAccept 拒絕採用會用到或影響 PEM 起始標記之後內容，或現值的識別由多筆條目使用的候選，列出候選時也以此決定是否提供採用命令。
func CheckAccept(current, proposal *StoredEntry) error {
	if hasPEM(proposal.raw) {
		return explicitSecret(proposal.raw, "這是待確認內容，"+maskedAdvice)
	}
	for _, e := range []*StoredEntry{proposal, current} {
		if e != nil && (e.afterPEM || hasPEM(e.raw)) {
			return maskedError(e.Path)
		}
	}
	if current != nil {
		return current.duplicated()
	}
	return nil
}

// lockedOverview 提早說明候選為何因概覽的保護而不能採用也不能捨棄，並依授權決定能否提供位置。寫入時另由 guardOverviews 檢查。
func (w *writer) lockedOverview(e StoredEntry) error {
	path, whole := e.Path, false // whole 表示位於概覽目錄內含標記的檔案，判斷與 guardOverviews 相同
	if slices.ContainsFunc(w.masked, func(m StoredEntry) bool { return m.Path == path && !m.deep() }) {
		file, err := fileAt(w.dataRoot, filepath.Join(w.dataRoot, path))
		if err != nil {
			return err
		}
		whole = file.overview()
	}
	if !whole {
		if e.Kind != "overview" {
			return nil
		}
		overviews, _, err := loadOverviews(w.dataRoot)
		if err != nil {
			return w.access.settings.unreadableOverview(w.dataRoot, err)
		}
		if path, err = maskedOverview(w.dataRoot, projectOf(e.Entry), overviews); path == "" {
			return err
		}
		if path, err = filepath.Rel(w.dataRoot, path); err != nil {
			return err
		}
	}
	if !slices.Contains(w.maskedFiles(nil), path) {
		path = unlisted
	}
	return maskedError(w.access.settings.known(path))
}

// Decide 採用或捨棄待確認內容。顯示後任一方又有變更時不執行，回傳雙方的現況。
func Decide(d Decision) (result *WriteResult, err error) {
	defer conceal(d.RuntimeRoot, &err)
	if err := CheckSecret(d.ID, false); err != nil {
		return nil, err
	}
	w, unlock, err := openWriter(d.RuntimeRoot, d.Context)
	if err != nil {
		return nil, err
	}
	defer unlock()
	defer func() { w.show(result) }()
	w.notSecret = d.NotSecret
	var sources []string
	if d.Accept { // 捨棄不會寫成條目，不核對對話，否則引用受限對話的候選永遠不能移除
		for _, e := range w.entries {
			if e.ID == d.ID {
				sources = append(sources, e.Sources...)
				if current := w.currentOf(e); current != nil {
					sources = append(sources, current.Sources...)
				}
			}
		}
	}
	release, err := w.holdSources(sources)
	if err != nil {
		return nil, err
	}
	defer release()
	if !d.Accept {
		w.chats = nil
	}
	proposal, err := w.byID(d.ID)
	if err != nil {
		return nil, err
	}
	if err := w.checkWrite(proposal.Path, proposal.Entry, proposal); err != nil {
		return nil, err
	}
	if proposal.Status != "pending" {
		return nil, InvalidInput("這筆不是待確認的內容，未變更")
	}
	current := w.currentOf(*proposal)
	if d.Accept && current == nil && proposal.Replaces != "" && w.has(proposal.Replaces) && !slices.ContainsFunc(w.entries, func(e StoredEntry) bool {
		return e.ID == proposal.Replaces && w.access.sees(e)
	}) { // 要更新的條目現在受限時，currentOf 視為沒有它，不能因此說成版本不同
		return nil, errSource
	}
	currentVersion := ""
	if current != nil {
		currentVersion = current.Version()
	}
	if d.Accept {
		err = CheckAccept(w.shown(current), w.shown(proposal))
	} else if hasPEM(proposal.raw) {
		err = maskedError(w.shown(proposal).Path)
	}
	if err == nil {
		err = w.lockedOverview(*proposal)
	}
	if err != nil {
		return nil, err
	}
	if d.Seen != proposal.Version() || d.Accept && d.Current != currentVersion {
		return &WriteResult{State: Undecided, Reason: "內容與所見的版本不同，尚未執行決定", Current: current, Proposal: proposal, Remote: w.remote(proposal.Path, false)}, nil
	}
	if d.Accept {
		if err := explicitSecret(proposal.plain(), acceptNext); err != nil {
			return nil, err
		}
	} else {
		if _, err := w.apply("", w.removal(proposal)); err != nil {
			return nil, err
		}
		return &WriteResult{State: Discarded, Current: current, Remote: w.remote(proposal.Path, true)}, nil
	}
	if current == nil {
		if proposal.Replaces != "" {
			return nil, InvalidInput("要更新的原條目已不是使用中的內容。請另存一筆，或捨棄這項待確認內容")
		}
		next := proposal.Entry
		next.Status = "active"
		next.Sources = mergeSources(next.Sources, "user:"+d.Now.Format(time.DateOnly))
		return w.save(next, proposal, proposal.Path)
	}
	next := current.Entry
	next.Title, next.Body, next.Level, next.Reason = proposal.Title, proposal.Body, proposal.Level, proposal.Reason
	next.Time, next.Exceptions, next.unclear = proposal.Time, proposal.Exceptions, proposal.unclear
	next.Sources = mergeSources(mergeSources(next.Sources, proposal.Sources...), "user:"+d.Now.Format(time.DateOnly))
	if len(proposal.extra) > 0 { // 候選隨後移除，它的自訂欄位一併保留
		next.extra = map[string]json.RawMessage{}
		maps.Copy(next.extra, current.extra)
		maps.Copy(next.extra, proposal.extra)
		if !sameExtra(current.Entry, next) {
			return nil, InvalidInput("待確認內容與現值有名稱相同但值不同的自訂欄位，未變更。請使用者先修改檔案，只保留要採用的值")
		}
	}
	next.twice = slices.Concat(current.twice, proposal.twice) // 候選中另一個值也會遺失，由保存前的檢查拒絕
	path := w.destination(next, current, d.Now)
	if err := w.checkWrite(path, next, proposal); err != nil { // 本機限定的候選不能寫入可同步的現值
		return nil, err
	}
	return w.save(next, current, path, w.removal(proposal)) // 候選可能在另一個檔案
}

// currentOf 找出採用後會更新的現值。候選保存之後才出現的同主題內容也算。
// 找不到現值，而有檔案含起始標記時，它可能就在標記之後，因此只回傳位置，見 CheckAccept。
func (w *writer) currentOf(proposal StoredEntry) *StoredEntry {
	masked := func(files []string) *StoredEntry {
		if len(files) == 0 {
			return nil
		}
		e := maskedIn(w.known(files))
		return &e
	}
	if proposal.Replaces == "" {
		private := w.isPrivate(proposal.Path)
		if e := w.find(proposal.Entry, proposal.Path, private, sameTopic); e != nil {
			return e
		}
		return masked(w.maskedTopic(proposal, private))
	}
	i := slices.IndexFunc(w.entries, func(e StoredEntry) bool {
		return e.ID == proposal.Replaces && !e.deep() && e.Kind == proposal.Kind && sameScope(e.Entry, proposal.Entry)
	})
	if i < 0 {
		return masked(w.maskedFiles(nil))
	}
	if !w.access.sees(w.entries[i]) {
		return nil
	}
	return &w.entries[i]
}

// removal 移除一筆待確認條目，已不存在時不變更。
func (w *writer) removal(e *StoredEntry) fileChange {
	return w.change(e.Path, func(doc *Document) error { return removeSeen(doc, *e) })
}

// removeSeen 移除條目，讀取後又有改動時不變更。
func removeSeen(doc *Document, e StoredEntry) error {
	for _, existing := range doc.Entries() {
		if existing.ID == e.ID && existing.Version() != e.Version() {
			return ErrVersionChanged
		}
	}
	doc.Remove(e.ID)
	return nil
}
