package memory

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	keyForgetAction = "forget_action"
	ForgetEntry     = "forget"  // 停止使用，期限內可復原
	ForgetArchive   = "archive" // 改為封存

	// RecoveryPeriod 是一般遺忘後可復原的期間，期滿移除復原內容。
	RecoveryPeriod = 30 * 24 * time.Hour

	// forgottenFile 位於 Runtime Root，不會被讀取掃描到，也不進 Git。只含期限內的復原內容。
	forgottenFile = "forgotten.json"
)

// forgotten 是一次遺忘移出記憶庫的內容。
type forgotten struct {
	ID       string     `json:"id"`
	At       time.Time  `json:"at"`
	Items    []setAside `json:"items"`              // 第一筆是遺忘的條目，其餘是一併停用的候選與索引
	Excluded []string   `json:"excluded,omitempty"` // 因這次遺忘才排除的來源項目，復原時解除
}

type setAside struct {
	Path string `json:"path"`
	Text string `json:"text"` // 原本的完整文字
}

func (s setAside) entry() StoredEntry {
	e := ParseDocument([]byte(s.Text)).Entries()[0] // 讀取時已確認
	name := filepath.ToSlash(s.Path)
	return StoredEntry{judge(markdown{name, name}, e), s.Path}
}

func (f forgotten) until() time.Time { return f.At.Add(RecoveryPeriod) }

func (f forgotten) uses(source string) bool {
	return slices.ContainsFunc(f.Items, func(s setAside) bool { return slices.Contains(sourceItems(s.entry()), source) })
}

// loadForgotten 只回傳期限內的內容，changed 表示檔案中還有期滿的內容。
func loadForgotten(runtimeRoot string, now time.Time) (list []forgotten, changed bool, err error) {
	data, err := os.ReadFile(filepath.Join(runtimeRoot, forgottenFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err == nil {
		err = json.Unmarshal(data, &list)
	}
	for _, f := range list {
		if len(f.Items) == 0 || slices.ContainsFunc(f.Items, func(s setAside) bool { return len(ParseDocument([]byte(s.Text)).Entries()) != 1 }) {
			err = errors.Join(err, errors.New("內容不完整"))
		}
	}
	if err != nil { // 不能當成沒有內容，改寫會失去其他復原資料
		return nil, false, fmt.Errorf("復原內容 %s 無法讀取，未變更：%w", forgottenFile, err)
	}
	all := len(list)
	list = slices.DeleteFunc(list, func(f forgotten) bool { return !now.Before(f.until()) })
	return list, len(list) != all, nil
}

// saveForgotten 須持有記憶庫鎖。
func saveForgotten(runtimeRoot string, list []forgotten) error {
	path := filepath.Join(runtimeRoot, forgottenFile)
	if len(list) == 0 {
		if err := os.Remove(path); !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	data, err := json.Marshal(list)
	if err != nil {
		return err
	}
	return WriteFileAtomic(path, append(data, '\n'))
}

// RemoveExpired 移除期滿的復原內容，沒有時不取得鎖也不寫入。
func RemoveExpired(runtimeRoot string, now time.Time) error {
	if _, expired, err := loadForgotten(runtimeRoot, now); err != nil || !expired {
		return err
	}
	unlock, err := lockLibrary(runtimeRoot)
	if err != nil {
		return err
	}
	defer unlock()
	list, _, err := loadForgotten(runtimeRoot, now)
	if err != nil {
		return err
	}
	return saveForgotten(runtimeRoot, list)
}

// sourceItems 是條目所列的匯入來源項目，不含版本。
func sourceItems(e StoredEntry) (items []string) {
	for _, source := range e.Sources {
		id, _, _ := strings.Cut(source, "@")
		tag, _, _ := strings.Cut(id, ":")
		if _, known := importFormats[tag]; (known || isChat(id)) && importRef.MatchString(id+"@0") && !slices.Contains(items, id) {
			items = append(items, id)
		}
	}
	return items
}

// exclude 設定或解除來源項目的排除，回傳實際改變的項目。紀錄只有項目識別，須持有記憶庫鎖。
func exclude(runtimeRoot string, items []string, on bool) (changed []string, err error) {
	if len(items) == 0 {
		return nil, nil
	}
	return changed, updateImportRecord(runtimeRoot, func(record importRecord) {
		for _, id := range items {
			item := record[id]
			if item.Excluded == on {
				continue
			}
			item.Excluded = on
			changed = append(changed, id)
			if record[id] = item; item == (importedItem{}) {
				delete(record, id) // 留下空紀錄會被當成有新內容
			}
		}
	})
}

// ForgetResult 只描述實際發生的事。
type ForgetResult struct {
	Archived *WriteResult // 依設定改為封存時的結果，其他欄位為零值

	Entry      StoredEntry
	Until      time.Time // 可復原的期限，零值表示無法復原
	Proposals  int       // 一併停用的待確認內容
	Indexes    int       // 一併停用的歷史索引
	Sources    int       // 不再匯入的來源項目
	Restricted bool      // 有相關的候選或索引因授權而沒有處理
	Remaining
	Remote RemoteState
}

// Remaining 是沒有變更、仍可能含相同資訊的內容。
type Remaining struct {
	Entries []StoredEntry
	Files   []string // 手寫內容與記憶庫內的其他檔案
}

// Forget 依設定遺忘或封存一筆條目，action 為空字串時採用 forget_action。
// 遺忘會移出正文、候選與索引，復原內容隔離到期限為止，並排除同一來源項目。
func Forget(r LifecycleRequest, action string) (*ForgetResult, error) {
	w, unlock, err := r.open()
	if err != nil {
		return nil, err
	}
	defer unlock()
	if action == "" {
		if action, err = w.access.choice(keyForgetAction, ForgetEntry, ForgetArchive); err != nil {
			return nil, err
		}
	}
	switch action {
	case ForgetEntry:
		return w.forget(r)
	case ForgetArchive:
		result, err := w.archive(r)
		return &ForgetResult{Archived: result}, err
	}
	return nil, InvalidInput("處理方式須為 forget 或 archive")
}

func (w *writer) forget(r LifecycleRequest) (*ForgetResult, error) {
	e, err := w.target(r)
	if err != nil {
		return nil, err
	}
	if !e.deep() {
		if err := r.checkRed(e.Entry); err != nil {
			return nil, err
		}
	}
	list, _, err := loadForgotten(r.RuntimeRoot, r.Now)
	if err != nil {
		return nil, err
	}
	result := &ForgetResult{Entry: *e}
	removed, restricted := w.withDerived(*e)
	result.Restricted = restricted
	f := forgotten{ID: e.ID, At: r.Now.UTC()}
	for _, item := range removed {
		if _, err := item.markdown(); err != nil { // 復原時共用寫入處會拒絕
			if !r.Confirmed {
				return nil, &NeedsConfirmation{"這筆或相關候選含明確的憑證，或手動改動後不符合條目格式，遺忘後無法復原。使用者確認後，以相同參數加上 --confirm 執行"}
			}
			if item.ID == e.ID {
				f.Items = nil
				break
			}
			continue
		}
		f.Items = append(f.Items, setAside{item.Path, item.raw})
	}

	// 先保存復原內容與排除紀錄，最後才移出記憶庫。中斷時內容仍在，重做即可。
	before := slices.Clone(list)
	list = slices.DeleteFunc(list, func(old forgotten) bool {
		if old.ID == e.ID {
			f.Excluded = old.Excluded
		}
		return old.ID == e.ID
	})
	sources := itemsOf(removed)
	added, err := exclude(r.RuntimeRoot, sources, true)
	if err != nil {
		return nil, err
	}
	undo := func(err error) error {
		_, undone := exclude(r.RuntimeRoot, added, false)
		return errors.Join(err, undone, saveForgotten(r.RuntimeRoot, before))
	}
	f.Excluded = mergeSources(f.Excluded, added...)
	if len(f.Items) > 0 {
		list = append(list, f)
		result.Until = f.until()
	} else {
		list, _ = release(list, sources)
	}
	if err := saveForgotten(r.RuntimeRoot, list); err != nil {
		return nil, undo(err)
	}
	if _, err := w.takeOut(removed); err != nil {
		return nil, undo(err)
	}
	for _, item := range removed[1:] {
		if item.Status == "pending" {
			result.Proposals++
		} else {
			result.Indexes++
		}
	}
	result.Sources = len(sources)
	result.Remaining = w.remaining(*e, removed)
	result.Remote = w.remote(e.Path, true)
	return result, nil
}

// withDerived 加上由 e 衍生、須一併停用的內容：要更新它的候選，以及同一對話的歷史索引。
func (w *writer) withDerived(e StoredEntry) (all []StoredEntry, restricted bool) {
	all = []StoredEntry{e}
	sources := sourceItems(e)
	for _, other := range w.entries {
		proposal := other.Status == "pending" && other.Replaces == e.ID
		index := other.Kind == "history" && slices.ContainsFunc(sourceItems(other), func(id string) bool { return slices.Contains(sources, id) })
		switch {
		case other.ID == e.ID || !proposal && !index:
		case w.checkWrite(other.Path, other.Entry, &other) != nil:
			restricted = true
		default:
			all = append(all, other)
		}
	}
	return all, restricted
}

func itemsOf(entries []StoredEntry) (items []string) {
	for _, e := range entries {
		items = mergeSources(items, sourceItems(e)...)
	}
	return items
}

// release 讓其他復原內容不再持有這些來源項目，回傳取出的歷史索引。之後的復原就不會解除排除或帶回索引。
func release(list []forgotten, sources []string) (rest []forgotten, indexes []setAside) {
	held := func(id string) bool { return slices.Contains(sources, id) }
	for _, f := range list {
		f.Excluded = slices.DeleteFunc(slices.Clone(f.Excluded), held)
		var items []setAside
		for i, s := range f.Items {
			if e := s.entry(); i > 0 && e.Kind == "history" && slices.ContainsFunc(sourceItems(e), held) {
				indexes = append(indexes, s)
			} else {
				items = append(items, s)
			}
		}
		f.Items = items
		rest = append(rest, f)
	}
	return rest, indexes
}

// takeOut 將條目移出記憶庫，任何一個檔案失敗時還原已改寫的部分。
func (w *writer) takeOut(entries []StoredEntry) (undo func() error, err error) {
	return w.rewrite(entries, removeSeen)
}

// rewrite 對每筆條目所在的檔案執行 change，回傳還原全部檔案的動作。
func (w *writer) rewrite(entries []StoredEntry, change func(*Document, StoredEntry) error) (undo func() error, err error) {
	old := map[string][]byte{}
	undo = func() (err error) {
		for path, data := range old {
			_, failed := w.edit(path, func(doc *Document) error { *doc = *ParseDocument(data); return nil }, "")
			err = errors.Join(err, failed)
		}
		return err
	}
	for _, e := range entries {
		_, err := w.edit(e.Path, func(doc *Document) error {
			if _, seen := old[e.Path]; !seen {
				old[e.Path] = doc.Bytes()
			}
			return change(doc, e)
		}, "")
		if err != nil {
			return nil, errors.Join(err, undo())
		}
	}
	return undo, nil
}

// remaining 以文字比對列出沒有變更、仍可能含相同資訊的內容。只列出目前對話可讀的部分，是否處理由使用者決定。
func (w *writer) remaining(e StoredEntry, removed []StoredEntry) (r Remaining) {
	sources, title, body := sourceItems(e), gist(e.Title), gist(e.Body)
	long := func(text string) bool { return utf8.RuneCountInString(text) >= 4 } // 太短的文字到處都有
	has := func(text string) bool {
		text = gist(text)
		return strings.Contains(text, gist(e.ID)) || long(body) && strings.Contains(text, body)
	}
	for _, other := range w.entries {
		if slices.ContainsFunc(removed, func(x StoredEntry) bool { return x.ID == other.ID }) || w.access.Check(Read, Resource{Path: other.Path, Scope: other.Scope}) != nil {
			continue
		}
		if has(other.plain()) || slices.ContainsFunc(sourceItems(other), func(id string) bool { return slices.Contains(sources, id) }) {
			r.Entries = append(r.Entries, other)
		}
	}
	root := realPath(w.dataRoot)
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() && d.Name() == ".git" {
			return filepath.SkipDir
		}
		rel, _ := filepath.Rel(root, path)
		if !d.Type().IsRegular() || w.access.Check(Read, Resource{Path: rel, Scope: locate(filepath.ToSlash(rel)).Scope}) != nil {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		text := string(data)
		if strings.EqualFold(filepath.Ext(path), ".md") { // 條目已在上面比對
			text = ""
			for _, s := range ParseDocument(data).sections {
				if s.entry == nil {
					text += s.raw
				}
			}
		}
		if has(text) || long(title) && strings.Contains(gist(text), title) {
			r.Files = append(r.Files, rel)
		}
		return nil
	})
	return r
}

// Recoverable 是期限內可復原的一筆。
type Recoverable struct {
	StoredEntry
	Until time.Time
}

// Recoverables 列出目前對話可讀的復原內容，不變更任何資料。
func Recoverables(runtimeRoot string, c Context, now time.Time) (found []Recoverable, err error) {
	if _, _, err := openLibrary(runtimeRoot); err != nil {
		return nil, err
	}
	access, err := OpenAccess(runtimeRoot, inProject(runtimeRoot, c))
	if err != nil {
		return nil, err
	}
	if err := access.Check(Read, Resource{}); err != nil {
		return nil, err
	}
	list, _, err := loadForgotten(runtimeRoot, now)
	for _, f := range list {
		if e := f.Items[0].entry(); access.Check(Read, Resource{Path: e.Path, Scope: e.Scope}) == nil {
			found = append(found, Recoverable{e, f.until()})
		}
	}
	return found, err
}

// Restore 將期限內遺忘的內容放回原本的位置，並解除因此設定的來源排除。Seen 不使用。
func Restore(r LifecycleRequest) (*WriteResult, error) {
	w, unlock, err := r.open()
	if err != nil {
		return nil, err
	}
	defer unlock()
	list, _, err := loadForgotten(r.RuntimeRoot, r.Now)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(list, func(f forgotten) bool { return f.ID == r.ID })
	if i < 0 {
		return nil, InvalidInput("沒有可復原的 " + r.ID + "，可能已期滿移除，或是在另一台設備遺忘")
	}
	f := list[i]
	rest := slices.Delete(slices.Clone(list), i, i+1)
	e := f.Items[0].entry()
	if !e.deep() {
		if err := r.checkRed(e.Entry); err != nil {
			return nil, err
		}
		if err := w.checkTopic(e.Entry, e.Path); err != nil {
			return nil, err
		}
	}

	// 另一筆仍遺忘的內容來自同一個來源項目時，排除與索引改由那一筆持有。
	var excluded []string
	for _, id := range f.Excluded {
		if j := slices.IndexFunc(rest, func(other forgotten) bool { return other.uses(id) }); j >= 0 {
			own, indexes := release([]forgotten{f}, []string{id})
			f = own[0]
			rest[j].Excluded = mergeSources(rest[j].Excluded, id)
			rest[j].Items = append(slices.Clone(rest[j].Items), indexes...)
		} else {
			excluded = append(excluded, id)
		}
	}
	var items []StoredEntry
	for _, s := range f.Items {
		item := StoredEntry{ParseDocument([]byte(s.Text)).Entries()[0], s.Path}
		if err := w.checkWrite(item.Path, item.Entry, nil); err != nil {
			return nil, err
		}
		if _, err := fileAt(w.dataRoot, filepath.Join(w.dataRoot, item.Path)); err != nil {
			return nil, err
		}
		if j := slices.IndexFunc(w.entries, func(x StoredEntry) bool { return x.ID == item.ID }); j < 0 {
			items = append(items, item)
		} else if !sameContent(w.entries[j].Entry, item.Entry) { // 內容相同表示上次復原中斷，接著完成
			return nil, InvalidInput("記憶庫已有相同識別但內容不同的條目，未復原：" + w.entries[j].Path)
		}
	}
	undo, err := w.rewrite(items, func(doc *Document, e StoredEntry) error { return doc.Put(e.Entry) })
	if err != nil {
		return nil, err
	}
	released, err := exclude(r.RuntimeRoot, excluded, false)
	if err == nil {
		if err = saveForgotten(r.RuntimeRoot, rest); err != nil {
			_, undone := exclude(r.RuntimeRoot, released, true)
			err = errors.Join(err, undone)
		}
	}
	if err != nil {
		return nil, errors.Join(err, undo())
	}
	return &WriteResult{State: Saved, Current: &e, Remote: w.remote(e.Path, true)}, nil
}
