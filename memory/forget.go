package memory

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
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
	Text string `json:"text"` // 移出的內容，自成一筆條目

	// 以下用來逐位元組放回。Rest 是移出後剩下部分的摘要，剩下的部分又有改動時不使用。
	Rest string `json:"rest,omitempty"`
	At   int    `json:"at,omitempty"`   // 整筆移出時，在檔案中的位置
	Cuts []cut  `json:"cuts,omitempty"` // 只移出部分時，由條目原文切除的各段
}

// exactly 把內容放回移出時的位置，剩下的部分與移出當時不同時不變更。
func (s setAside) exactly(doc *Document) bool {
	if s.Cuts == nil {
		text := string(doc.Bytes())
		if s.Rest == "" || s.Rest != shortHash(text) {
			return false
		}
		*doc = *ParseDocument([]byte(cut{s.At, s.Text}.into(text)))
		return true
	}
	id := s.entry().ID
	for i, section := range doc.sections {
		if section.entry != nil && section.entry.ID == id && s.Rest == shortHash(section.raw) {
			text := section.raw
			for _, c := range slices.Backward(s.Cuts) {
				text = c.into(text)
			}
			doc.sections[i] = ParseDocument([]byte(text)).sections[0]
			return true
		}
	}
	return false
}

func (s setAside) entry() StoredEntry {
	e := ParseDocument([]byte(s.Text)).Entries()[0] // 讀取時已確認
	name := filepath.ToSlash(s.Path)
	return StoredEntry{judge(markdown{name, name}, e), s.Path}
}

func (f forgotten) until() time.Time { return f.At.Add(RecoveryPeriod) }

func (f forgotten) entries() (entries []StoredEntry) {
	for _, s := range f.Items {
		entries = append(entries, s.entry())
	}
	return entries
}

// holder 找出仍在遺忘中、e 由它衍生的內容，沒有時為 -1。在它復原以前，e 不能放回。
// 正在復原的 id 不算。索引只有標題，兩份索引不互相限制。
func holder(list []forgotten, id string, e StoredEntry) int {
	return slices.IndexFunc(list, func(f forgotten) bool {
		return f.ID != id && slices.ContainsFunc(f.Items, func(s setAside) bool {
			from := s.entry()
			_, ok := derived(from, e)
			return ok && from.Kind != "history" && s.Cuts == nil // 只移出一行的摘要仍在使用
		})
	})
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
	Until      time.Time // 可復原的期限
	Proposals  int       // 一併停用的待確認內容
	Indexes    int       // 一併停用的歷史索引
	Dailies    int       // 一併停用相同進度的每日摘要
	Sources    int       // 不再匯入的來源項目
	Restricted bool      // 有相關內容因授權而沒有處理
	Remaining
	Remote RemoteState
}

// Remaining 是沒有變更、仍可能含相同資訊的內容。
type Remaining struct {
	Entries []StoredEntry
	Files   []string // 手寫內容與記憶庫內的其他檔案

	fileVersions []string // Files 的路徑與內容摘要，供確認代碼使用
}

// Forget 依設定遺忘或封存一筆條目，action 為空字串時採用 forget_action。
// 遺忘會移出正文與衍生內容，隔離到期限為止，並排除同一來源項目。它不永久移除任何內容，無法復原的內容只能徹底刪除。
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
	pieces, restricted := w.withDerived(*e)
	f := forgotten{ID: e.ID, At: r.Now.UTC()}
	docs := map[string]*Document{} // 依序試算移出後的檔案，記下放回的位置
	for _, p := range pieces {
		text, err := p.text()
		if err != nil { // 先於紅燈的確認，那項確認不包含永久移除
			return nil, &NeedsConfirmation{"這筆或一併停用的內容含明確的憑證，或手動改動後不符合條目格式，遺忘後無法復原，未變更。請使用者修正檔案後再遺忘，或查看範圍後徹底刪除：munin memory-purge --id " + e.ID}
		}
		if docs[p.Path] == nil {
			data, err := os.ReadFile(filepath.Join(w.dataRoot, p.Path))
			if err != nil {
				return nil, err
			}
			docs[p.Path] = ParseDocument(data)
		}
		item, err := p.setAside(text, docs[p.Path])
		if err != nil {
			return nil, err
		}
		f.Items = append(f.Items, item)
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

	// 先保存復原內容與排除紀錄，最後才移出記憶庫。中斷時內容仍在，重做即可。
	before := slices.Clone(list)
	if i := latest(list, e.ID); i >= 0 && f.absorb(list[i]) {
		list = slices.Delete(list, i, i+1)
	}
	sources := itemsOf(contents(pieces))
	added, err := exclude(r.RuntimeRoot, sources, true)
	if err != nil {
		return nil, err
	}
	undo := func(err error) error {
		_, undone := exclude(r.RuntimeRoot, added, false)
		return errors.Join(err, undone, saveForgotten(r.RuntimeRoot, before))
	}
	f.Excluded = mergeSources(f.Excluded, added...)
	if err := saveForgotten(r.RuntimeRoot, append(list, f)); err != nil {
		return nil, undo(err)
	}
	if _, err := w.rewrite(takeOuts(pieces)); err != nil {
		return nil, undo(err)
	}
	w.reload()
	result := &ForgetResult{Entry: pieces[0].StoredEntry, Until: f.until(), Restricted: restricted, Sources: len(sources),
		Remaining: w.remaining(pieces, pieces), Remote: w.remote(pieces[0].Path, true)}
	for _, p := range pieces[1:] {
		switch {
		case p.Kind == "history":
			result.Indexes++
		case p.Status == "pending":
			result.Proposals++
		default:
			result.Dailies++
		}
	}
	return result, nil
}

// setAside 將 p 移出 doc，並記下逐位元組放回所需的位置。
func (p piece) setAside(text string, doc *Document) (setAside, error) {
	s := setAside{Path: p.Path, Text: text, Cuts: p.cuts}
	before := string(doc.Bytes())
	for _, section := range doc.sections {
		if section.entry != nil && section.entry.ID == p.ID {
			break
		}
		s.At += len(section.raw)
	}
	if err := p.takeOut(doc); err != nil {
		return s, err
	}
	if p.left != nil {
		s.At, s.Rest = 0, shortHash(p.left.raw)
	} else if rest := string(doc.Bytes()); (cut{s.At, text}).into(rest) == before {
		s.Rest = shortHash(rest)
	}
	return s, nil
}

func latest(list []forgotten, id string) int {
	for i, f := range slices.Backward(list) {
		if f.ID == id {
			return i
		}
	}
	return -1
}

// absorb 併入同一筆先前的遺忘，例如中斷後重做。內容不同時不併入，兩個版本都保留到各自期滿。
func (f *forgotten) absorb(old forgotten) bool {
	items := slices.Clone(f.Items)
	for _, s := range old.Items {
		i := slices.IndexFunc(f.Items, func(x setAside) bool { return x.entry().ID == s.entry().ID })
		if i < 0 {
			items = append(items, s)
		} else if !sameContent(f.Items[i].entry().Entry, s.entry().Entry) {
			return false
		}
	}
	f.Items, f.Excluded = items, old.Excluded
	return true
}

// withDerived 是 e 與記憶庫中由它衍生的內容，e 為第一筆。restricted 表示有些因授權而不能處理。
func (w *writer) withDerived(e StoredEntry) (pieces []piece, restricted bool) {
	found := related([]StoredEntry{e}, w.entries, func(i int) bool {
		other := w.entries[i]
		denied := w.checkWrite(other.Path, other.Entry, &other) != nil
		restricted = restricted || denied
		return !denied
	})
	pieces = []piece{whole(e)}
	for _, i := range slices.Sorted(maps.Keys(found)) {
		pieces = append(pieces, found[i])
	}
	return pieces, restricted
}

// reload 在寫入完成後重新讀取，之後輸出的版本才是改寫後的。內容已保存，讀取失敗不算失敗。
func (w *writer) reload() {
	if entries, _, err := loadEntries(w.dataRoot); err == nil {
		w.entries = entries
	}
}

// rewriting 是對一個檔案的改寫。
type rewriting struct {
	path   string
	change func(*Document) error
}

func takeOuts(pieces []piece) (changes []rewriting) {
	for _, p := range pieces {
		changes = append(changes, rewriting{p.Path, p.takeOut})
	}
	return changes
}

// rewrite 依序改寫檔案，任何一個失敗時還原已改寫的部分。回傳還原全部檔案的動作。
func (w *writer) rewrite(changes []rewriting) (undo func() error, err error) {
	old := map[string][]byte{}
	undo = func() (err error) {
		for path, data := range old {
			_, failed := w.edit(path, func(doc *Document) error { *doc = *ParseDocument(data); return nil }, "")
			err = errors.Join(err, failed)
		}
		return err
	}
	for _, c := range changes {
		_, err := w.edit(c.path, func(doc *Document) error {
			if _, seen := old[c.path]; !seen {
				old[c.path] = doc.Bytes()
			}
			return c.change(doc)
		}, "")
		if err != nil {
			return nil, errors.Join(err, undo())
		}
	}
	return undo, nil
}

// needles 是在其他位置找出同一筆內容的文字。太短的文字到處都有，不使用。
func needles(e StoredEntry) (texts []string) {
	lines := []string{e.Body}
	if e.Kind == "overview" || e.Kind == "daily" { // 逐行記錄，不比對欄位名稱
		lines = strings.Split(e.Body, "\n")
	}
	texts = []string{e.ID}
	for _, line := range lines {
		line = strings.TrimPrefix(strings.TrimSpace(line), "- ")
		if e.Kind == "overview" {
			_, line, _ = strings.Cut(line, "：")
		}
		if utf8.RuneCountInString(gist(line)) >= 4 {
			texts = append(texts, line)
		}
	}
	return texts
}

// alike 判斷其他內容是否可能含有相同資訊。以文字、來源與專案比對，不判斷語意。
type alike struct {
	entries                []StoredEntry
	sources, texts, titles []string
}

func alikeTo(pieces []piece) (a alike) {
	a.entries = contents(pieces)
	a.sources = itemsOf(a.entries)
	for _, e := range a.entries {
		for _, text := range needles(e) {
			a.texts = append(a.texts, gist(text))
		}
		if title := gist(e.Title); utf8.RuneCountInString(title) >= 4 {
			a.titles = append(a.titles, title)
		}
	}
	return a
}

func saysAny(text string, texts []string) bool {
	text = gist(text)
	return slices.ContainsFunc(texts, func(s string) bool { return strings.Contains(text, s) })
}

func (a alike) entry(other StoredEntry) bool {
	return saysAny(other.plain(), a.texts) || overlaps(a.sources, sourceItems(other)) || slices.ContainsFunc(a.entries, func(e StoredEntry) bool {
		return other.Status == "pending" && sameTopic(e, other) || e.Kind == "overview" && other.isDailyOf(projectOf(e.Entry))
	})
}

// file 比對手寫內容與其他檔案，它們沒有來源，因此也比對標題。
func (a alike) file(text string) bool { return saysAny(text, a.texts) || saysAny(text, a.titles) }

// remaining 列出處理 pieces 之後，記憶庫中仍可能含相同資訊的內容。current 是 pieces 中位於記憶庫的部分。
// 只列出目前對話可讀的部分，是否處理由使用者決定。
func (w *writer) remaining(pieces, current []piece) (r Remaining) {
	like := alikeTo(pieces)
	for _, e := range w.entries {
		kept := e
		if i := slices.IndexFunc(current, func(p piece) bool { return p.ID == e.ID }); i >= 0 {
			if current[i].left == nil {
				continue
			}
			kept.Entry = *current[i].left
		}
		if w.canRead(e) && like.entry(kept) {
			r.Entries = append(r.Entries, e)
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
		if like.file(text) {
			r.Files = append(r.Files, rel)
			r.fileVersions = append(r.fileVersions, rel+" "+shortHash(text))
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
	i := latest(list, r.ID)
	if i < 0 {
		return nil, InvalidInput("沒有可復原的 " + r.ID + "，可能已期滿移除，或是在另一台設備遺忘")
	}
	f := list[i]
	rest := slices.Delete(slices.Clone(list), i, i+1)
	e := f.Items[0].entry()
	for _, item := range f.entries() { // 先確認有權處理，之後的檢查才能說明細節
		if err := w.checkWrite(item.Path, item.Entry, nil); err != nil {
			return nil, err
		}
	}
	if j := holder(rest, r.ID, e); j >= 0 {
		return nil, InvalidInput("這筆衍生自仍在遺忘中的" + w.named(rest[j].Items[0].entry()) + "，放回會讓那筆內容重新出現，未變更。請先復原那一筆")
	}
	if e.Kind == "overview" { // 專案只能有一份概覽，標題與保存位置不同也算
		if i := slices.IndexFunc(w.entries, func(x StoredEntry) bool {
			return x.Kind == "overview" && x.ID != e.ID && projectOf(x.Entry) == projectOf(e.Entry)
		}); i >= 0 {
			return nil, InvalidInput("這個專案已有另一份概覽，未變更：" + w.named(w.entries[i]) + "。請由使用者決定保留哪一份，先遺忘另一份")
		}
	}
	if !e.deep() {
		if err := r.checkRed(e.Entry); err != nil {
			return nil, err
		}
		if w.sameDaily(e) == nil {
			if err := w.checkTopic(e.Entry, e.Path); err != nil {
				return nil, err
			}
		}
	}

	// 衍生內容若也來自另一筆仍在遺忘中的內容，連同來源排除改由那一筆持有。
	result := &WriteResult{State: Saved}
	var changes []rewriting
	for _, s := range f.Items {
		item := s.entry()
		if j := holder(rest, r.ID, item); j >= 0 {
			if !slices.ContainsFunc(rest[j].Items, func(x setAside) bool { return x.entry().ID == item.ID }) {
				rest[j].Items = append(slices.Clone(rest[j].Items), s)
			}
			result.Notes = []string{"相關的索引或摘要也來自另一筆仍在遺忘中的內容，到那一筆也復原時才放回"}
			continue
		}
		change, err := w.putBack(s, item)
		if err != nil {
			return nil, err
		}
		changes = append(changes, change...)
	}
	for j := range rest { // 同一筆較早的版本
		if rest[j].ID == r.ID {
			f.Excluded, rest[j].Excluded = mergeSources(f.Excluded, rest[j].Excluded...), nil
		}
	}
	var excluded []string
	for _, id := range f.Excluded {
		if j := slices.IndexFunc(rest, func(other forgotten) bool {
			return other.ID != r.ID && slices.Contains(itemsOf(other.entries()), id)
		}); j >= 0 {
			rest[j].Excluded = mergeSources(rest[j].Excluded, id)
		} else {
			excluded = append(excluded, id)
		}
	}
	slices.Reverse(changes) // 與移出的順序相反，同一個檔案的位置才相符
	undo, err := w.rewrite(changes)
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
	w.reload()
	result.Current, result.Remote = &e, w.remote(e.Path, true)
	if current, err := w.byID(e.ID); err == nil {
		result.Current = current
	} else if into := w.sameDaily(e); into != nil {
		result.Current = into
	}
	return result, nil
}

// sameDaily 找出 e 應併入的每日摘要：同一筆，或遺忘期間由 project-update 為同專案同一天新建的一筆。
func (w *writer) sameDaily(e StoredEntry) *StoredEntry {
	project := projectOf(e.Entry)
	if !e.isDailyOf(project) {
		return nil
	}
	generated := func(x StoredEntry) bool { return slices.Contains(x.Sources, scopeProject+project) }
	var sameDay *StoredEntry
	for i, x := range w.entries {
		if x.ID == e.ID && x.isDailyOf(project) {
			return &w.entries[i]
		}
		if x.Kind == "daily" && x.Path == e.Path && generated(x) && generated(e) && !x.deep() && !e.deep() {
			sameDay = &w.entries[i]
		}
	}
	return sameDay
}

// putBack 將復原內容放回原本的位置。原處在遺忘期間沒有改動時逐位元組還原，
// 否則條目加在檔案結尾，每日摘要則把移出的行加在同一筆的結尾。
func (w *writer) putBack(s setAside, item StoredEntry) ([]rewriting, error) {
	if _, err := fileAt(w.dataRoot, filepath.Join(w.dataRoot, item.Path)); err != nil {
		return nil, err
	}
	if into := w.sameDaily(item); into != nil {
		if err := w.checkWrite(into.Path, into.Entry, into); err != nil {
			return nil, err
		}
		return []rewriting{{into.Path, func(doc *Document) error {
			if s.exactly(doc) {
				return nil
			}
			for _, e := range doc.Entries() {
				if e.ID == into.ID {
					e.addLines(item.Entry)
					return doc.Put(e)
				}
			}
			return ErrVersionChanged
		}}}, nil
	}
	if j := slices.IndexFunc(w.entries, func(x StoredEntry) bool { return x.ID == item.ID }); j >= 0 {
		if sameContent(w.entries[j].Entry, item.Entry) { // 上次復原中斷，接著完成
			return nil, nil
		}
		return nil, InvalidInput("記憶庫已有相同識別但內容不同的條目，未復原：" + w.named(w.entries[j]))
	}
	return []rewriting{{item.Path, func(doc *Document) error {
		if s.exactly(doc) {
			return nil
		}
		return doc.Put(ParseDocument([]byte(s.Text)).Entries()[0])
	}}}, nil
}

// addLines 把 from 的正文加在 e 的結尾。只略過已經有的追加進度，使用者自寫的行即使相同也保留，
// 因為縮排的子項目離開原本的上下文就會改變意思。
func (e *Entry) addLines(from Entry) {
	if strings.Contains("\n"+e.Body+"\n", "\n"+from.Body+"\n") { // 上次復原中斷，已經放回
		return
	}
	lines := strings.Split(e.Body, "\n")
	for line := range strings.SplitSeq(from.Body, "\n") {
		if mark := appendedMark(line); slices.Contains(from.Appended, mark) {
			if slices.Contains(lines, line) {
				continue
			}
			e.Appended = mergeSources(e.Appended, mark)
		}
		lines = append(lines, line)
	}
	e.Body = strings.Join(lines, "\n")
}
