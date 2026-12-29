package memory

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// SetChatScope 由使用者移除一個對話已失效的範圍限制，同時更新索引與這台電腦的紀錄。
// 目前的來源仍屬於某個專案時不能移除它，沒有完整讀取時也不能確認，因此都拒絕。
func SetChatScope(d ImportDecision) (err error) {
	defer conceal(d.RuntimeRoot, &err)
	if len(d.Refs) != 1 || !isChat(d.Refs[0]) || itemRef.FindStringSubmatch(d.Refs[0]) == nil || strings.Contains(d.Refs[0], "@") {
		return InvalidInput("調整範圍時須指明一個對話的識別")
	}
	id, wanted := d.Refs[0], Entry{Scope: d.Entry.Scope}
	if err := normalizeScope(&wanted); err != nil {
		return err
	}
	s, err := newImportScan(ImportRequest{RuntimeRoot: d.RuntimeRoot, Context: d.Context, Here: d.Here})
	if err != nil {
		return err
	}
	known, recorded := s.record[id]
	switch {
	case !recorded:
		return InvalidInput("沒有這個對話的匯入紀錄，識別須照 munin memory-import 列出的內容填寫")
	case known.Excluded:
		return InvalidInput("這個對話已排除，不再更新它的索引。需要時請使用者直接修改檔案")
	}
	if err := s.access.Check(Write, Resource{Path: LocalState, Scope: known.Scope}); err != nil {
		return err
	}
	if !d.Confirmed {
		return &NeedsConfirmation{"是否由你本人將這個對話的適用範圍改為 " + strings.Join(wanted.Scope, "、") + "？移除限制後，其他專案的對話也能查到它的索引。"}
	}

	s.recall(id)
	for _, e := range indexesOf(s.entries)[id] { // 同一筆索引可能還包含其他對話
		for _, other := range chatsOf(e.Entry) {
			s.recall(other)
		}
	}

	// 沒有副本而相關的來源都完整時，才確定限制已沒有依據。
	var copies []chatCopy
	err = s.find([]string{id}, Read, func(found []chatCopy, _ *chatCopy) error { copies = found; return nil })
	// 只有「來源中已經沒有這個項目」才繼續：這時沒有副本可以核對。來源中仍有、只是不能讀取的（errOutside）不在此列。
	if invalid := InvalidInput(""); err != nil && (!errors.As(err, &invalid) || errors.Is(err, errOutside)) {
		return err
	}
	origins := []Context{}
	limited := slices.Clone(known.Scope) // 紀錄與既有索引上的限制
	for _, e := range indexesOf(s.entries)[id] {
		limited = append(limited, scopeTags(e.Scope)...)
	}
	for _, c := range copies {
		if !narrower(wanted.Scope, c.origin.tags()) {
			return InvalidInput("目前的來源仍屬於 " + strings.Join(s.access.settings.tags(c.origin.tags()), "、") + "，不能移除這項限制")
		}
		// 來源的工作目錄實際認定的專案、仍可能屬於的專案（與核對授權用同一份），在既有的索引上的限制也不能移除。
		for _, tag := range c.origin.possible() {
			if slices.Contains(limited, tag) && !narrower(wanted.Scope, []string{tag}) {
				return InvalidInput("目前來源的工作目錄仍屬於或可能屬於 " + strings.Join(s.access.settings.tags([]string{tag}), "、") + "，不能移除這項限制")
			}
		}
		origins = append(origins, c.origin.contexts...)
	}

	w, unlock, err := openWriter(d.RuntimeRoot, d.Context)
	if err != nil {
		return err
	}
	defer unlock()
	release, err := s.hold()
	if err != nil {
		return err
	}
	defer release()
	record, err := loadImportRecord(d.RuntimeRoot)
	if err != nil {
		return err
	}
	if !record[id].same(known) {
		return errRaced
	}
	entries := indexesOf(w.entries)[id]
	chats := []string{id}
	for _, e := range entries {
		chats = append(chats, chatsOf(e.Entry)...)
	}
	if err := s.confirmIndexes(record, chats...); err != nil {
		return err
	}
	removed := slices.Clone(known.Scope)
	for _, e := range entries {
		for _, other := range chatsOf(e.Entry) {
			if other != id && !narrower(wanted.Scope, record[other].Scope) {
				if err := w.access.Check(Read, Resource{Scope: record[other].Scope}); err != nil { // 訊息會列出識別
					return err
				}
				return InvalidInput("這筆索引還包含其他對話，它們需要 " + strings.Join(w.access.settings.tags(record[other].Scope), "、") + "，不能移除這項限制")
			}
		}
		// 寫錯的範圍看不出原本限制給誰，改寫會讓讀取開始提供這一筆。
		if w.access.settings.isolates() && (unrecognized(e.Scope) || slices.ContainsFunc(e.Scope, w.access.settings.names)) {
			return &Restricted{"索引的適用範圍無法辨識，不能由這次對話改寫。請使用者開啟 history/ 的檔案修正"}
		}
		for _, scope := range [][]string{e.Scope, wanted.Scope} {
			if err := w.access.Check(Write, Resource{Path: e.Path, Scope: scope, Origins: origins}); err != nil {
				return err
			}
		}
		removed = append(removed, scopeTags(e.Scope)...)
	}
	known.Lifted = scopeTags(slices.DeleteFunc(append(removed, known.Lifted...), func(tag string) bool { return narrower(wanted.Scope, []string{tag}) }))
	known.Scope, known.Source, known.Done, known.Notice = scopeTags(wanted.Scope), "", false, false
	save := func() error {
		return s.update(func(record importRecord) { record[id] = known })
	}
	if len(entries) == 0 {
		return save()
	}
	// 先改寫索引，最後才更新紀錄：讀取時兩者的限制都要符合，因此中斷時先前的限制仍然有效。
	var changes, undo []fileChange
	for _, e := range entries {
		before, err := os.ReadFile(filepath.Join(w.dataRoot, e.Path))
		if err != nil {
			return err
		}
		undo = append(undo, w.change(e.Path, func(doc *Document) error {
			*doc = *ParseDocument(before)
			return nil
		}))
		changes = append(changes, w.change(e.Path, func(doc *Document) error {
			for _, current := range doc.Entries() {
				if current.ID == e.ID {
					current.Scope = wanted.Scope
					return doc.Put(current)
				}
			}
			return ErrVersionChanged
		}))
	}
	if _, err := w.apply("", changes...); err != nil {
		return err
	}
	if err := save(); err != nil {
		if _, failed := w.apply("", undo...); failed != nil {
			return errors.Join(err, ErrNotRestored, failed)
		}
		return err
	}
	return nil
}
