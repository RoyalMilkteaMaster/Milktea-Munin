package memory

import (
	"cmp"
	"encoding/json"
	"maps"
	"slices"
	"time"
)

// PendingEntry 是一筆待確認內容，以及採用後會更新的現值。
type PendingEntry struct {
	Proposal StoredEntry
	Current  *StoredEntry // 不更新既有條目，或原條目已不存在時為 nil
}

// Pending 列出目前對話可讀的待確認內容，不變更任何資料。
func Pending(runtimeRoot string, c Context) ([]PendingEntry, error) {
	_, dataRoot, err := openLibrary(runtimeRoot)
	if err != nil {
		return nil, err
	}
	w := &writer{dataRoot: dataRoot}
	if w.access, err = OpenAccess(runtimeRoot, c); err != nil {
		return nil, err
	}
	if err := w.access.Check(Read, Resource{}); err != nil {
		return nil, err
	}
	if w.entries, w.broken, err = loadEntries(dataRoot); err != nil {
		return nil, err
	}
	var pending []PendingEntry
	for _, e := range w.entries {
		if e.Status == "pending" && w.access.Check(Read, Resource{Path: e.Path, Scope: e.Scope}) == nil {
			pending = append(pending, PendingEntry{e, w.currentOf(e)})
		}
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

// Decide 採用或捨棄待確認內容。顯示後任一方又有變更時不執行，回傳雙方的現況。
func Decide(d Decision) (*WriteResult, error) {
	if err := CheckSecret(d.ID, false); err != nil {
		return nil, err
	}
	w, unlock, err := openWriter(d.RuntimeRoot, d.Context)
	if err != nil {
		return nil, err
	}
	defer unlock()
	w.notSecret = d.NotSecret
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
	currentVersion := ""
	if current != nil {
		currentVersion = current.Version()
	}
	if d.Seen != proposal.Version() || d.Accept && d.Current != currentVersion {
		return &WriteResult{State: Undecided, Reason: "內容與所見的版本不同，尚未執行決定", Current: current, Proposal: proposal, Remote: w.remote(proposal.Path, false)}, nil
	}
	if d.Accept {
		if err := explicitSecret(proposal.plain(), "這是待確認內容，請使用者開啟檔案移除後重新列出，或捨棄這一項"); err != nil {
			return nil, err
		}
	} else {
		if err := w.remove(proposal); err != nil {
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
	next.Progress = proposal.withID(next.ID).Progress // 正文整份換成候選的，歸屬也是
	if proposal.Body == "" {                          // 正文已隨進度停用，只更正其他欄位
		next.Body, next.Progress = current.Body, current.Progress
	}
	if len(proposal.extra) > 0 { // 候選隨後移除，它的自訂欄位一併保留
		next.extra = map[string]json.RawMessage{}
		maps.Copy(next.extra, current.extra)
		maps.Copy(next.extra, proposal.extra)
		if !sameExtra(current.Entry, next) {
			return nil, InvalidInput("待確認內容與現值有名稱相同但值不同的自訂欄位，未變更。請使用者先修改檔案，只保留要採用的值")
		}
	}
	next.twice = cmp.Or(current.twice, proposal.twice) // 候選中另一個值也會遺失，由保存前的檢查拒絕
	path := w.destination(next, current, d.Now)
	if err := w.checkWrite(path, next, proposal); err != nil { // 本機限定的候選不能寫入可同步的現值
		return nil, err
	}
	result, err := w.save(next, current, path)
	if err != nil {
		return nil, err
	}
	// 內容相同的候選通常已隨 save 移除，這裡處理留在其他檔案的情況。
	if err := w.remove(proposal); err != nil {
		result.Notes = append(result.Notes, "已採用，但待確認項未能移除，請稍後捨棄")
	}
	return result, nil
}

// currentOf 找出採用後會更新的現值。候選保存之後才出現的同主題內容也算。
func (w *writer) currentOf(proposal StoredEntry) *StoredEntry {
	if proposal.Replaces == "" {
		return w.find(proposal.Entry, proposal.Path, w.isPrivate(proposal.Path), sameTopic)
	}
	i := slices.IndexFunc(w.entries, func(e StoredEntry) bool {
		return e.ID == proposal.Replaces && !e.deep() && e.Kind == proposal.Kind && sameScope(e.Entry, proposal.Entry)
	})
	if i < 0 || w.access.Check(Read, Resource{Path: w.entries[i].Path, Scope: w.entries[i].Scope}) != nil {
		return nil
	}
	return &w.entries[i]
}

// remove 移除一筆待確認條目，已不存在時不變更。
func (w *writer) remove(e *StoredEntry) error {
	_, err := w.edit(e.Path, func(doc *Document) error { return removeSeen(doc, *e) }, "")
	return err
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
