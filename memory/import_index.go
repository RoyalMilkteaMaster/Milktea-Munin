package memory

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// chatView 是這次對一個對話的判斷，plan 再依當時的索引補上範圍。
type chatView struct {
	id     string
	item   importedItem // 判斷後的紀錄
	tags   []string     // 這次辨識到的專案
	latest *chatCopy    // 完整讀取時最新的一份，其他情況為 nil
}

// spoken 是索引描述的訊息，不含 Munin 自己的輸出。
func (v *chatView) spoken() []message {
	if v == nil || v.latest == nil {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(v.latest.item.messages), func(m message) bool { return m.own })
}

// indexPlan 是紀錄與索引應有的內容。預檢與寫入使用同一個計算，才不會互相矛盾。
type indexPlan struct {
	items   map[string]importedItem
	edits   map[string]map[string][]string // 檔案、條目識別與它描述的對話
	moved   map[string]map[string][]string // 同 edits，須移到 private/ 下的同一路徑
	created map[string][]Entry
	indexed map[string]bool // 新增或更新索引的對話
	barred  map[string]bool // 授權不允許改寫索引的對話

	notices  []ScopeNotice
	unsure   []string
	retitled []string
	withheld []string
}

// ScopeNotice 說明一筆既有索引加上了範圍限制。
type ScopeNotice struct {
	Entry, Item string
	Scope       []string

	version string // 告知時這個對話全部的限制，見 limitsOf
}

// limitsOf 是一個對話待告知的內容：紀錄與每一筆索引的限制。產生通知與清除通知使用同一個計算，不同時表示告知之後又有改變。
func limitsOf(item importedItem, indexes map[string][]string) string {
	parts := []string{strings.Join(scopeTags(item.Scope), "\n")}
	for _, id := range slices.Sorted(maps.Keys(indexes)) {
		parts = append(parts, id+"\n"+strings.Join(indexes[id], "\n"))
	}
	return shortHash(parts...)
}

// indexesOf 依對話列出既有的索引。同步可能讓同一個對話有多筆，須一併更新。
func indexesOf(entries []StoredEntry) map[string][]StoredEntry {
	indexes := map[string][]StoredEntry{}
	for _, e := range entries {
		if e.Kind == "history" {
			for _, id := range chatsOf(e.Entry) {
				indexes[id] = append(indexes[id], e)
			}
		}
	}
	return indexes
}

// findLocal 找出概覽為本機限定的專案，它們的對話索引也只留在這台電腦。概覽已刪除時依同步保存的紀錄，與同步的判定相同。
func (s *importScan) findLocal(entries []StoredEntry) error {
	local, shared := map[string]bool{}, map[string]bool{}
	for _, e := range entries {
		if id := projectOf(e.Entry); e.Kind == "overview" && id != "" {
			shared[canonicalTag(scopeProject+id)] = true
		}
	}
	files, _, _ := markdownFiles(s.dataRoot)
	for _, f := range files {
		if !f.local() {
			continue
		}
		data, err := readRegular(filepath.Join(s.dataRoot, filepath.FromSlash(f.name)))
		if err != nil {
			return &unreadableFile{err: err}
		}
		found := []Entry{placeOf(f)} // 註解損壞、手寫或在 PEM 起始標記之後的概覽由位置得知
		for _, p := range pieces(f, data) {
			found = append(found, p.judged)
		}
		for _, e := range found {
			if id := projectOf(e); e.Kind == "overview" && id != "" {
				local[canonicalTag(scopeProject+id)] = true
			}
		}
	}
	limits, err := readLimits(s.RuntimeRoot)
	if err != nil {
		return fmt.Errorf("無法確認哪些專案為本機限定，沒有更新索引。請使用者檢查本機狀態目錄的 %s", limitsFile)
	}
	for _, l := range limits {
		if tag := canonicalTag(scopeProject + l.Project); l.Project != "" && !shared[tag] {
			local[tag] = true
		}
	}
	s.local = local
	return nil
}

// indexPath 是索引的位置。涉及本機限定的專案時，在 private/ 下的同一路徑。
func (s *importScan) indexPath(path string, scope []string) string {
	if !namedPrivate(path) && slices.ContainsFunc(scopeTags(scope), func(tag string) bool { return s.local[tag] }) {
		return filepath.Join("private", path)
	}
	return path
}

// plan 只計算，不寫入。範圍只會變窄：索引與紀錄中已有的限制，加上這次辨識到的專案。
func (s *importScan) plan(a *Access, entries []StoredEntry) *indexPlan {
	p := &indexPlan{items: map[string]importedItem{}, edits: map[string]map[string][]string{}, moved: map[string]map[string][]string{}, created: map[string][]Entry{}, indexed: map[string]bool{}, barred: map[string]bool{}}
	indexes := indexesOf(entries)
	for id, v := range s.views {
		item := v.item
		tags := slices.Concat(item.Scope, v.tags)
		for _, e := range indexes[id] {
			if len(chatsOf(e.Entry)) == 1 { // 合併過的索引無法得知限制屬於哪一個對話
				tags = append(tags, slices.DeleteFunc(scopeTags(e.Scope), func(tag string) bool { return slices.Contains(item.Lifted, tag) })...)
			}
		}
		if item.Scope = scopeTags(tags); len(indexes[id]) > 0 && len(v.spoken()) > 0 {
			item.Indexed = withIndexed(item.Indexed, v.latest.item.end())
		}
		p.items[id] = item
	}
	unsure, limits := map[string]bool{}, map[string]map[string][]string{}
	for _, e := range entries {
		chats := chatsOf(e.Entry)
		if e.Kind != "history" || !slices.ContainsFunc(chats, func(id string) bool { return s.platforms[strings.Split(id, ":")[0]] }) {
			continue
		}
		next, sure := s.revise(e.Entry, p.items)
		readable := a.sees(StoredEntry{next, e.Path})
		if !sure {
			for _, id := range chats {
				unsure[id] = true
			}
			if readable {
				p.unsure = append(p.unsure, a.settings.id(e.ID))
			}
		}
		path := s.indexPath(e.Path, next.Scope)
		if !slices.ContainsFunc(chats, func(id string) bool {
			_, recorded := s.record[id] // 已排除的對話只移動索引
			return s.views[id] != nil || recorded && path != e.Path
		}) {
			continue // 這台電腦沒有紀錄也沒有來源，內容不變
		}
		written := next.Scope // 寫入之後檔案中的限制
		if path != e.Path || !sameIndex(next, e.Entry) {
			edits := p.edits
			if path != e.Path {
				edits = p.moved
			}
			if a.Check(Write, Resource{Path: e.Path, Scope: next.Scope}) != nil || a.Check(Write, Resource{Path: path, Scope: next.Scope}) != nil || a.checkCited(Write, next) != nil {
				written = e.Scope
				p.bar(chats)
			} else {
				if edits[e.Path] == nil {
					edits[e.Path] = map[string][]string{}
				}
				edits[e.Path][e.ID] = chats
				if next.Title != e.Title && strings.TrimSpace(e.Title) != "" && !isCurrentIndex(e.Entry) && readable {
					p.retitled = append(p.retitled, a.settings.id(e.ID))
				}
				for _, id := range chats {
					if item, ok := p.items[id]; ok {
						p.indexed[id] = true
						item.Notice = item.Notice || !narrower(e.Scope, next.Scope)
						p.items[id] = item
					}
				}
			}
		}
		if readable && isCurrentIndex(next) && !isGenericTitle(next.Title) && slices.ContainsFunc(chats, func(id string) bool {
			item, recorded := p.items[id]
			if !recorded {
				item, recorded = s.record[id]
			}
			return recorded && !item.Open
		}) {
			p.withheld = append(p.withheld, a.settings.id(e.ID))
		}
		for _, id := range chats {
			if limits[id] == nil {
				limits[id] = map[string][]string{}
			}
			limits[id][e.ID] = written
			if item, ok := p.items[id]; ok {
				title := next.Title
				if title == e.Title && title != item.Titles[e.ID] {
					title = "" // 已由使用者或其他設備改寫
				}
				p.items[id] = item.titled(e.ID, title)
			}
			if p.items[id].Notice && readable {
				p.notices = append(p.notices, ScopeNotice{Entry: a.settings.id(e.ID), Item: id, Scope: a.settings.tags(next.Scope)})
			}
		}
	}
	for _, id := range s.order {
		v, item := s.views[id], p.items[id]
		if v == nil {
			continue
		}
		if len(indexes[id]) > 0 {
			if !unsure[id] {
				item.Title = ""
			}
		} else if spoken := v.spoken(); len(spoken) > 0 {
			end := v.latest.item.end()
			at := indexedAt(item.Indexed, end)
			if rebuild := item.Indexed == "" || at > 0 && end > at; rebuild {
				month := "undated"
				if first := v.latest.item.messages[0].time; !first.IsZero() {
					month = first.Local().Format("2006-01")
				}
				e, _ := s.revise(Entry{ID: NewID("m-"), Kind: "history", Sources: []string{id}, Status: "active"}, p.items)
				path := s.indexPath(filepath.Join("history", month+".md"), e.Scope)
				if a.Check(Write, Resource{Path: path, Scope: e.Scope}) == nil && a.checkCited(Write, e) == nil {
					p.created[path] = append(p.created[path], e)
					p.indexed[id] = true
					item.Indexed, item.Title = withIndexed(item.Indexed, end), ""
					item = item.titled(e.ID, e.Title)
				} else {
					p.bar([]string{id})
				}
			} else if at == 0 { // 使用者已移除這筆索引，改由另一種格式提供時不重建
				item.Indexed = withIndexed(item.Indexed, end)
			}
		}
		p.items[id] = item
	}
	for id := range p.barred {
		if item, ok := p.items[id]; ok {
			p.items[id] = incomplete(s.record[id], item)
		}
	}
	for i := range p.notices {
		n := &p.notices[i]
		n.version = limitsOf(p.items[n.Item], limits[n.Item])
	}
	return p
}

func (p *indexPlan) bar(chats []string) {
	for _, id := range chats {
		p.barred[id] = true
	}
}

// incomplete 是索引寫入以前的紀錄，其他欄位仍保留先前的狀態，中斷後會重新核對。範圍限制只會增加。
// 有沒有未提供的內容與主題採用這次完整核對的結果，來源解除遮蔽後，即使索引沒有寫入，人工標題也會恢復顯示。
func incomplete(before, item importedItem) importedItem {
	item.Source, item.Done, item.Indexed, item.Title, item.Titles = "", false, before.Indexed, before.Title, before.Titles
	item.From = slices.Compact(slices.Sorted(slices.Values(slices.Concat(before.From, item.From))))
	if len(item.From) == 0 {
		item.From = nil
	}
	return item
}

// revise 是一筆索引應有的內容，保留其他欄位。sure 為 false 表示舊版的標題無法確認是誰寫的，須由使用者決定。
// 標題空白，或與這台電腦最後寫入這一筆的標題相同時，才確定屬於程式。
func (s *importScan) revise(e Entry, items map[string]importedItem) (next Entry, sure bool) {
	chats := chatsOf(e)
	next = e
	// 只有來源改變時才更新，索引由另一台設備更新時不改回。
	if v := s.views[chats[0]]; len(chats) == 1 && v != nil && v.item.Source != s.record[v.id].Source {
		if spoken := v.spoken(); len(spoken) > 0 {
			count := len(slices.DeleteFunc(slices.Clone(spoken), func(m message) bool { return m.more }))
			next.Body = setField(next.Body, "來源", v.latest.source.Name())
			next.Body = setField(next.Body, "期間", fmt.Sprintf("%s 至 %s，%d 則訊息", cmp.Or(day(spoken[0].time), "不明"), cmp.Or(day(spoken[len(spoken)-1].time), "不明"), count))
			next.Body = setField(next.Body, "原文", "munin memory-history "+v.id)
			if isCurrentIndex(e) && next.Title == s.record[v.id].Titles[e.ID] {
				next.Title = genericTitle(next)
			}
		}
	}
	var tags []string
	for _, id := range chats {
		item, ok := items[id]
		if !ok {
			item = s.record[id]
		}
		tags = append(tags, item.Scope...)
	}
	next.Scope = withTags(e.Scope, tags)

	switch {
	case strings.TrimSpace(e.Title) == "":
		next.Title = genericTitle(next)
	case isCurrentIndex(e) || isGenericTitle(e.Title):
	case slices.ContainsFunc(chats, func(id string) bool {
		// 舊版程式與使用者寫過相同的標題時，紀錄的摘要也相同，因此只在這次完整讀取後，確認對話有未提供的內容時先移除它。
		v := s.views[id]
		return s.retitles(id, e) && v != nil && v.latest != nil && !v.item.Open
	}):
		next.Title = genericTitle(next)
	default:
		return next, false
	}
	if !isCurrentIndex(e) {
		if next.extra = maps.Clone(e.extra); next.extra == nil {
			next.extra = map[string]json.RawMessage{}
		}
		next.extra[indexMark] = currentIndex
	}
	return next, true
}

// unreadIndexes 列出 history/ 中有內容不能提供的檔案。只使用讀取的判定：檔案能不能讀取、pieces 列舉的每一段，以及 serve。
// 不另外計算，否則讀取不提供的內容會沒有任何說明。只有這次對話能讀取的內容才列入。
func (s *importScan) unreadIndexes() (places []string) {
	files, unreadable, blocked := markdownFiles(s.dataRoot)
	add := func(name string) {
		if place := s.access.settings.place(name); !slices.Contains(places, place) {
			places = append(places, place)
		}
	}
	past := func(f markdown) bool { return placeOf(f).past }
	topics := &indexTopics{runtimeRoot: s.RuntimeRoot}
	for _, f := range files {
		if !past(f) {
			continue
		}
		data, err := readRegular(filepath.Join(s.dataRoot, filepath.FromSlash(f.name)))
		if err != nil || !utf8.Valid(data) {
			add(f.name)
			continue
		}
		for _, p := range pieces(f, data) {
			if p.hidden || p.broken != intact {
				add(f.name)
				continue
			}
			e := p.judged
			e.Scope = topics.scope(e)
			if s.access.sees(StoredEntry{e, filepath.FromSlash(f.name)}) &&
				serve(e, f.name, s.fits(e.Scope, s.access.viewer()), topics, s.access).barred != "" {
				add(f.name)
			}
		}
	}
	for _, name := range slices.Concat(unreadable, blocked) {
		if past(markdown{name: name, real: name}) {
			add(name)
		}
	}
	return places
}

// fits 與讀取的 match 相同，但目前專案不明時當成不屬於任何專案：匯入處理所有專案的來源，設有隔離對象時這樣的對話本來就不能匯入。
func (s *importScan) fits(scope []string, c Context) int {
	c.Project = cmp.Or(c.Project, None)
	return match(scope, c, nil)
}

// retitles 表示這是舊版索引，而且標題與這個對話的紀錄的摘要相符。
func (s *importScan) retitles(id string, e Entry) bool {
	return e.Kind == "history" && !isCurrentIndex(e) && !isGenericTitle(e.Title) && s.record[id].Title == shortHash(e.Title)
}

func sameIndex(a, b Entry) bool {
	return a.Title == b.Title && a.Body == b.Body && slices.Equal(a.Scope, b.Scope) && isCurrentIndex(a) == isCurrentIndex(b)
}

// withTags 加上缺少的限制，已有的寫法不變。
func withTags(scope, tags []string) []string {
	tags = slices.DeleteFunc(scopeTags(tags), func(tag string) bool { return narrower(scope, []string{tag}) })
	if len(tags) == 0 && len(scope) > 0 {
		return scope
	}
	kept := slices.DeleteFunc(slices.Clone(scope), func(tag string) bool { return foldTag(tag) == "global" })
	if kept = append(kept, tags...); len(kept) == 0 {
		return []string{"global"}
	}
	return kept
}

// changed 表示紀錄或索引需要寫入。
func (s *importScan) changed(p *indexPlan) bool {
	return len(s.changes)+len(p.indexed)+len(p.moved) > 0 || s.keyFresh && s.keyUsed ||
		slices.ContainsFunc(slices.Collect(maps.Keys(p.items)), func(id string) bool { return !p.items[id].same(s.record[id]) })
}

var errRaced = errors.New("部分對話同時由另一個程序處理，這次沒有更新，請重新執行")

// dropForgotten 以鎖內的紀錄與條目更新要寫入與輸出的結果，讀取來源期間遺忘或排除的內容都不再出現。
func (s *importScan) dropForgotten(entries []StoredEntry, record importRecord, marks exclusions) {
	excluded := func(id string) bool { return record[id].Excluded && !s.record[id].Excluded || marks.has(id) }
	maps.DeleteFunc(s.views, func(id string, _ *chatView) bool { return excluded(id) })
	maps.DeleteFunc(s.changes, func(id string, _ importedItem) bool { return excluded(id) })
	var left []Candidate
	for _, c := range s.report.Candidates {
		if c.parts == nil {
			c.parts = []Candidate{c}
		}
		// 合併時顯示的是第一個來源的文字與日期，它可能就是遺忘的一個，因此由留下的來源重新合併。
		parts := slices.DeleteFunc(c.parts, func(p Candidate) bool {
			id, _, _ := strings.Cut(p.Refs[0], "@")
			return excluded(id)
		})
		if len(parts) == 0 {
			continue
		}
		c = joined(parts)
		c.Related = slices.DeleteFunc(c.Related, func(e StoredEntry) bool {
			return !slices.ContainsFunc(entries, func(now StoredEntry) bool { return now.Version() == e.Version() })
		})
		left = append(left, c)
	}
	s.report.Candidates = left
	s.report.Pending = s.countPending(entries)
}

// commit 在記憶庫鎖內寫入紀錄與索引。等待期間授權與索引可能已改變，因此重新核對與計算。
// 先寫入含有保護的紀錄，再逐檔寫入索引，最後才記下完成，任何一步中斷都不會提供先前遮蔽的內容。
func (s *importScan) commit() error {
	if !s.changed(s.planned) && len(s.report.Candidates) == 0 {
		release, err := s.hold()
		if err != nil {
			return err
		}
		release()
		return nil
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
	before, err := loadImportRecord(s.RuntimeRoot)
	if err != nil {
		return err
	}
	marks, err := loadExclusions(w.access.runtimeRoot, w.dataRoot)
	if err != nil {
		return err
	}
	s.dropForgotten(w.entries, before, marks)
	if !s.changed(s.planned) { // 沒有要寫入的內容，但即將提供讀到的內容
		return nil
	}
	// 其他程序已處理的項目以較新的紀錄為準，索引也不能改回較舊的內容。
	var failed []error
	for id, v := range s.views {
		if now := before[id]; !now.same(s.record[id]) {
			if now.Source != v.item.Source || now.Seen != v.item.Seen || now.Source == "" {
				failed = append(failed, errRaced)
			}
			delete(s.views, id)
		}
	}
	for id := range s.changes {
		if !before[id].same(s.record[id]) {
			delete(s.changes, id)
		}
	}
	s.record = before
	if err := s.findLocal(w.entries); err != nil {
		return err
	}
	p := s.plan(w.access, w.entries)
	s.planned = p
	ids := slices.Concat(slices.Collect(maps.Keys(p.items)), slices.Collect(maps.Keys(s.changes)))
	if err := s.confirm(ids...); err != nil { // 索引由 writeIndexes 逐筆確認，這裡先確認才不會只寫入一部分
		return err
	}
	for _, files := range []map[string]map[string][]string{p.edits, p.moved} {
		for _, edits := range files {
			for _, chats := range edits {
				if err := s.confirmIndexes(before, chats...); err != nil {
					return err
				}
			}
		}
	}
	if err := s.saveKey(); err != nil {
		return err
	}
	save := func(item func(id string) importedItem) error {
		changes := maps.Clone(s.changes)
		for id := range p.items {
			changes[id] = item(id)
		}
		maps.DeleteFunc(changes, func(id string, item importedItem) bool { return item.same(s.record[id]) })
		if len(changes) == 0 {
			return nil
		}
		s.record = maps.Clone(s.record)
		maps.Copy(s.record, changes)
		return s.update(func(record importRecord) { maps.Copy(record, changes) })
	}
	prior := maps.Clone(before)
	if err := save(func(id string) importedItem {
		if p.indexed[id] {
			return incomplete(prior[id], p.items[id])
		}
		return p.items[id]
	}); err != nil {
		return fmt.Errorf("匯入紀錄無法寫入，沒有更新索引。先前的主題在下次成功匯入以前仍可能出現在這台電腦的搜尋結果：%w", err)
	}
	unwritten := map[string]bool{}
	s.record = before // 索引須依寫入以前的紀錄計算
	for _, err := range s.writeIndexes(w, p, unwritten) {
		failed = append(failed, err)
	}
	s.record, err = loadImportRecord(s.RuntimeRoot)
	if err == nil {
		err = save(func(id string) importedItem {
			if unwritten[id] {
				return s.record[id]
			}
			return p.items[id]
		})
	}
	if err != nil {
		failed = append(failed, fmt.Errorf("匯入紀錄無法寫入，下次會重新核對：%w", err))
	}
	return errors.Join(slices.CompactFunc(failed, func(a, b error) bool { return a == b })...)
}

// writeIndexes 逐檔改寫 history/<月份>.md，並移走須留在本機的索引。一個檔案失敗時其他照常完成，沒有寫入的對話記在 unwritten。
func (s *importScan) writeIndexes(w *writer, p *indexPlan, unwritten map[string]bool) (failed []error) {
	lost := func(path string, err error, what string, chats []string) {
		failed = append(failed, fmt.Errorf("索引 %s 的%s沒有寫入：%w", w.access.settings.place(filepath.ToSlash(path)), what, err))
		for _, id := range chats {
			unwritten[id] = true
		}
	}
	// revise 改寫 doc 中列在 edits 的條目，put 決定寫到哪裡。
	revise := func(path string, doc *Document, edits map[string][]string, put func(Entry) error) {
		for _, e := range doc.Entries() {
			chats := edits[e.ID]
			if chats == nil {
				continue
			}
			next, _ := s.revise(e, p.items)
			err := s.confirmIndexes(s.record, chatsOf(e)...)
			if err == nil {
				err = put(next)
			}
			if err != nil {
				lost(path, err, "條目 "+w.access.settings.id(e.ID)+" ", chats)
			}
		}
	}
	missed := func(path string, err error, edits map[string][]string) {
		for _, entry := range slices.Sorted(maps.Keys(edits)) {
			lost(path, err, "條目 "+w.access.settings.id(entry)+" ", edits[entry])
		}
	}
	w.chats = map[string]error{}
	for _, entries := range p.created {
		for _, e := range entries {
			for _, id := range e.Sources { // 已由這次匯入讀取並核對
				w.chats[id] = nil
			}
		}
	}
	paths := slices.Collect(maps.Keys(p.edits))
	paths = append(paths, slices.Collect(maps.Keys(p.created))...)
	slices.Sort(paths)
	for _, path := range slices.Compact(paths) {
		_, err := w.apply("", w.change(path, func(doc *Document) error {
			revise(path, doc, p.edits[path], doc.Put)
			for _, e := range p.created[path] {
				err := s.confirm(e.Sources...)
				if err == nil {
					err = w.checkContent(e, path)
				}
				if err == nil {
					err = doc.Put(e)
				}
				if err != nil {
					lost(path, err, "新對話 "+e.Sources[0]+" ", e.Sources)
				}
			}
			return nil
		}))
		if err != nil {
			missed(path, err, p.edits[path])
			for _, e := range p.created[path] {
				lost(path, err, "新對話 "+e.Sources[0]+" ", e.Sources)
			}
		}
	}
	for _, path := range slices.Sorted(maps.Keys(p.moved)) {
		var local *Document
		// 先列出 private/ 的檔案，才會先寫入新的一份，再移除原本的。
		_, err := w.apply("", w.change(filepath.Join("private", path), func(doc *Document) error {
			local = doc
			return nil
		}), w.change(path, func(doc *Document) error {
			revise(path, doc, p.moved[path], func(e Entry) error {
				// 同步可能帶回已移走的一份，這時以 private/ 的為準。
				if !slices.ContainsFunc(local.Entries(), func(kept Entry) bool { return kept.ID == e.ID }) {
					if err := local.Put(e); err != nil {
						return err
					}
				}
				doc.Remove(e.ID)
				return nil
			})
			return nil
		}))
		if err != nil {
			missed(path, err, p.moved[path])
		}
	}
	return failed
}

// ClearScopeNotices 在使用者看到之後，不再重複告知。輸出期間其他命令可能又加上限制或索引，
// 因此在記憶庫鎖內確認目前的內容仍與告知時相同，不同時保留，下次告知。
// 條目與匯入時相同，由 openWriter 在鎖內載入，c 是執行匯入的對話。
func ClearScopeNotices(runtimeRoot string, c Context, notices []ScopeNotice) (err error) {
	defer conceal(runtimeRoot, &err)
	if len(notices) == 0 {
		return nil
	}
	w, unlock, err := openWriter(runtimeRoot, c)
	if err != nil {
		return err
	}
	defer unlock()
	indexes := indexesOf(w.entries)
	return updateImportRecord(runtimeRoot, func(record importRecord) {
		for _, n := range notices {
			limits := map[string][]string{}
			for _, e := range indexes[n.Item] {
				limits[e.ID] = e.Scope
			}
			if item, ok := record[n.Item]; ok && limitsOf(item, limits) == n.version {
				item.Notice = false
				record[n.Item] = item
			}
		}
	})
}

// zoneYears 是時區資料涵蓋的時間，超出範圍的對話每次都重新讀取，見 version。
var zoneYears = [2]time.Time{time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)}

// zoneData 是目前時區的起始時差與每次切換，訊息的日期由它決定。
func zoneData() string {
	var b strings.Builder
	for at := zoneYears[0]; ; {
		_, offset := at.In(time.Local).Zone()
		fmt.Fprintf(&b, "%d:%d,", at.Unix(), offset)
		_, end := at.In(time.Local).ZoneBounds()
		if end.IsZero() || !end.Before(zoneYears[1]) {
			return b.String()
		}
		at = end
	}
}
