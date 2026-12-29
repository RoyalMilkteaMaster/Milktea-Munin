package memory

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

const (
	syncConflictSource = "sync:conflict"  // 同步產生的待確認條目以這個來源辨識
	keySyncConflicts   = "sync_conflicts" // 設定與可攜需求中，未採用的另一方
	deletedVersion     = "（已刪除）"          // 未採用的一方是刪除
)

// merged 是三方合併的結果。files 只列與 theirs 不同的檔案，nil 表示刪除。
type merged struct {
	show   func(name string) string // 可以寫進訊息的檔案名稱，見 syncRun.shown
	files  map[string][]byte
	joined int        // 兩邊都有新增、已並列保留的手寫內容
	linked [][]string // 同一筆條目涉及的檔案，不論哪一方搬移，須一起採用
	stuck  []string   // 有同一筆條目兩方不同、而其中一方不提供內容的檔案，無法合併，見 mergeBlock

	local map[string]bool // 這台改放在 private/ 的條目識別，它們從共用位置移除不是刪除
}

// mergeLibrary 以條目為單位合併三份內容，不使用 Git 的文字合併。三者都是「路徑 → 內容」。
// 同一筆的矛盾修改保留雙方：先到遠端的一方為現值，另一方成為待確認條目，與 05 的版本衝突相同。
func mergeLibrary(base, ours, theirs map[string][]byte, show func(string) string, local map[string]bool) (*merged, error) {
	result := &merged{show: show, local: local, files: map[string][]byte{}}
	var documents []string
	for _, name := range slices.Sorted(maps.Keys(joinKeys(base, ours, theirs))) {
		b, o, t := base[name], ours[name], theirs[name]
		if classify(name).markdown() && !slices.ContainsFunc([][]byte{b, o, t}, func(data []byte) bool { return !utf8.Valid(data) }) {
			documents = append(documents, name)
			continue
		}
		data := t
		switch {
		case same(o, t), same(b, o):
		case same(b, t):
			data = o
		case name == ".gitignore":
			data = []byte(joinLines(string(b), string(o), string(t)))
		case classify(name) == classPortable:
			var err error
			if data, err = mergeFields(name, show(name), b, o, t); err != nil {
				return nil, err
			}
		default:
			return nil, &NeedsConfirmation{"兩台設備都改了 " + show(name) + "，Munin 無法合併這種檔案。請使用者以 Git 自行合併後再同步"}
		}
		if !same(data, t) {
			result.files[name] = data
		}
	}
	return result, result.mergeDocuments(documents, base, ours, theirs)
}

var (
	halfMoved  = held("有條目與未納入的檔案相同，需一併處理")
	blindMoved = held("有檔案無法讀取，移除的條目可能是搬到那裡，需一併處理。恢復讀取後重新同步")
)

// splitMoves 找出只送出一部分就會讓同一筆條目出現在兩個檔案，或從全部檔案消失的變更，須與未納入的檔案一起保留原有的版本。
// next 是將送出的內容，old 是原有的，wanted 是全部納入時的，不含使用者選擇不同步的檔案。原本就重複的識別不處理。
// blind 表示有檔案讀不到，消失的條目可能就是搬到那裡，因此每一筆移除都當成搬移的一半。
func splitMoves(next, old, wanted map[string][]byte, blind bool) (back []string) {
	if !blind && maps.EqualFunc(next, wanted, same) {
		return nil
	}
	where := func(files map[string][]byte) map[string][]string {
		found := map[string][]string{}
		for name, data := range files {
			if !classify(name).markdown() {
				continue
			}
			for _, s := range parseSections(toLF(string(data))).sections {
				// 不提供內容的條目仍然在這個檔案裡：不算的話，搬到那裡的條目會被當成已經刪除，移除就單獨送出。
				if who := identityOf(s); who != nil && !slices.Contains(found[who.ID], name) {
					found[who.ID] = append(found[who.ID], name)
				}
			}
		}
		return found
	}
	next = maps.Clone(next)
	before, after := where(old), where(wanted)
	for again := true; again; { // 每次至少還原一個檔案，因此一定會停
		again = false
		split := map[string][]string{}
		now := where(next)
		for id, names := range now {
			if len(names) > 1 {
				split[id] = names
			}
		}
		for id, names := range before {
			if len(now[id]) == 0 && (blind || len(after[id]) > 0) {
				split[id] = names
			}
		}
		for id, names := range split {
			for _, name := range names {
				if len(before[id]) < 2 && len(after[id]) < 2 && !same(next[name], old[name]) {
					next[name], again = old[name], true
					back = append(back, name)
				}
			}
		}
	}
	slices.Sort(back)
	return back
}

func joinKeys(sides ...map[string][]byte) map[string]bool {
	keys := map[string]bool{}
	for _, side := range sides {
		for name := range side {
			keys[name] = true
		}
	}
	return keys
}

// same 區分不存在（nil）與空檔案。
func same(a, b []byte) bool { return (a == nil) == (b == nil) && bytes.Equal(a, b) }

// block 是 Markdown 中的一段：一筆條目，或一段手寫內容。
type block struct {
	key, path string
	raw       string // 換行為 LF，去除結尾空白
	id        string // 段落在同步裡的識別，見 identityOf；空字串表示手寫內容
	entry     *Entry // 可提供的條目，改寫欄位與另存待確認時才用。有識別而為 nil 表示這一筆不提供內容，不能改寫
	ours      bool   // 這台設備新增或改動，另一方沒有
	theirs    bool   // 相反
}

func (b *block) rank() int {
	if line, _, _ := strings.Cut(b.raw, "\n"); isHeading(line) {
		return 1
	}
	return 0
}

type side struct {
	blocks map[string]*block
	order  map[string][]string // 各檔案的 key 順序
}

func readSide(files map[string][]byte, names []string) side {
	s := side{map[string]*block{}, map[string][]string{}}
	for _, name := range names {
		// 用完整的解析，否則起始標記之後的條目會被當成已刪除。含標記的結果由 verdict 擋下。
		doc := parseSections(strings.TrimPrefix(toLF(string(files[name])), "\ufeff"))
		for _, section := range doc.sections {
			b := &block{path: name, raw: strings.TrimRight(section.raw, blank), entry: section.entry}
			if b.raw == "" {
				continue
			}
			if b.key = "手寫\n" + name + "\n"; identityOf(section) != nil {
				b.id = identityOf(section).ID
				b.key = b.id // 條目跟著識別走，搬到其他檔案也認得；不提供內容的也一樣，否則修正後會與另一台的同一筆並存
			} else if line, _, _ := strings.Cut(b.raw, "\n"); isHeading(line) {
				b.key += foldText(line)
			}
			for key, n := b.key, 2; s.blocks[b.key] != nil; n++ { // 同名的手寫段落，或已重複的識別
				b.key = fmt.Sprintf("%s\x00%d", key, n)
			}
			s.blocks[b.key] = b
			s.order[name] = append(s.order[name], b.key)
		}
	}
	return s
}

func (m *merged) mergeDocuments(names []string, base, ours, theirs map[string][]byte) error {
	b, o, t := readSide(base, names), readSide(ours, names), readSide(theirs, names)
	final := map[string][]*block{} // 依原本的 key 存放結果，矛盾時多一筆待確認內容
	keys := map[string]bool{}
	for _, s := range []side{b, o, t} {
		for key := range s.blocks {
			keys[key] = true
		}
	}
	for _, key := range slices.Sorted(maps.Keys(keys)) {
		blocks, err := m.mergeBlock(b.blocks[key], o.blocks[key], t.blocks[key])
		if err != nil {
			return err
		}
		final[key] = blocks
		paths := map[string]bool{}
		for _, item := range append(blocks, b.blocks[key], o.blocks[key], t.blocks[key]) {
			if item != nil {
				paths[item.path] = true
			}
		}
		if len(paths) > 1 { // 任一方搬移過
			m.linked = append(m.linked, slices.Sorted(maps.Keys(paths)))
		}
	}
	if err := m.settleTopics(final); err != nil {
		return err
	}
	m.dropExcluded(final)

	for _, name := range names {
		var list []*block
		placed := map[string]bool{}
		put := func(at int, key string) int {
			for _, item := range final[key] {
				if item.path == name {
					list = slices.Insert(list, at, item)
					at++
				}
			}
			placed[key] = true
			return at
		}
		for _, key := range t.order[name] {
			put(len(list), key)
		}
		at := 0
		for _, key := range o.order[name] { // 這台新增的段落接在原本的前一段之後
			if i := slices.IndexFunc(list, func(item *block) bool { return item.key == key }); i >= 0 {
				for at = i; at < len(list) && list[at].key == key; at++ {
				}
			} else if !placed[key] {
				at = put(min(at, len(list)), key)
			}
		}
		for _, key := range slices.Sorted(maps.Keys(final)) { // 由其他檔案搬來的條目
			if !placed[key] {
				put(len(list), key)
			}
		}
		// 檔案開頭沒有標題的內容排在條目後面時，會變成那筆條目的正文。
		slices.SortStableFunc(list, func(a, b *block) int { return cmp.Compare(a.rank(), b.rank()) })
		if same(base[name], theirs[name]) && sameTexts(list, name, o) { // 只有這台改過，保留原本的順序與空白
			if !same(ours[name], theirs[name]) {
				m.files[name] = ours[name]
			}
			continue
		}
		data, err := render(list, name, m.show(name), ours[name], theirs[name], o, t)
		if err != nil {
			return err
		}
		if !same(data, theirs[name]) {
			m.files[name] = data
		}
	}
	return nil
}

// sameTexts 表示 list 就是這一方在檔案中的全部段落，不論順序。
func sameTexts(list []*block, name string, s side) bool {
	var a, b []string
	for _, item := range list {
		a = append(a, item.raw)
	}
	for _, key := range s.order[name] {
		b = append(b, s.blocks[key].raw)
	}
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

// render 組成檔案。與其中一方的內容相同時，直接採用該方的位元組。
func render(list []*block, name, shown string, ours, theirs []byte, o, t side) ([]byte, error) {
	raws := func(s side) (raws []string) {
		for _, key := range s.order[name] {
			raws = append(raws, s.blocks[key].raw)
		}
		return raws
	}
	var texts []string
	for _, item := range list {
		texts = append(texts, item.raw)
	}
	switch {
	case slices.Equal(texts, raws(t)) && (theirs != nil || ours == nil):
		return theirs, nil
	case slices.Equal(texts, raws(o)):
		return ours, nil
	case len(texts) == 0:
		return nil, nil
	}
	text := strings.Join(texts, "\n\n") + "\n"
	// 合併後以條目層級核對：重新解析必須得到同樣的段落，否則有內容會被另一段吞掉。
	check := readSide(map[string][]byte{name: []byte(text)}, []string{name})
	if !slices.Equal(raws(check), texts) {
		return nil, &NeedsConfirmation{"兩台設備對 " + shown + " 的修改合併後無法正確解析，未變更。請使用者檢查其中未關閉的程式碼區塊"}
	}
	if strings.Contains(cmp.Or(string(theirs), string(ours)), "\r\n") {
		text = strings.ReplaceAll(text, "\n", "\r\n")
	}
	return []byte(text), nil
}

func sameBlock(x, y *block) bool {
	return x == y || x != nil && y != nil && x.raw == y.raw && x.path == y.path
}

func (m *merged) mergeBlock(b, o, t *block) ([]*block, error) {
	is := sameBlock
	mark := func(b *block, ours bool) *block { c := *b; c.ours, c.theirs = ours, !ours; return &c }
	switch {
	case o == nil && t == nil, t == nil && is(b, o), o == nil && is(b, t):
		return nil, nil
	case is(o, t):
		return []*block{t}, nil
	case is(b, o):
		return []*block{mark(t, false)}, nil
	case is(b, t):
		return []*block{mark(o, true)}, nil
	case o == nil || t == nil:
		if setAsideOnly(b, cmp.Or(o, t)) && !(o == nil && m.local[b.id]) {
			return nil, nil // 沒有新內容，以刪除為準，否則遺忘的原文會留在封存裡
		}
		return m.keepDeleted(cmp.Or(o, t), o != nil)
	case o.id == "":
		return m.mergeHandwritten(b, o, t)
	case o.entry == nil || t.entry == nil: // 同一筆兩方不同，但有一方不提供內容，無法改寫也無法另存：兩方都維持原狀，由呼叫端擋下這些檔案
		m.stuck = append(m.stuck, o.path, t.path)
		return []*block{mark(o, true), mark(t, false)}, nil
	}

	// 一方只搬移、另一方只改內容時，兩者可同時成立。
	place := t.path
	if b != nil && b.path == t.path {
		place = o.path
	}
	moved := func(from *block, ours bool) []*block {
		c := mark(from, ours)
		c.path = place
		return []*block{c}
	}
	switch {
	case o.raw == t.raw, b != nil && o.raw == b.raw:
		return moved(t, false), nil
	case b != nil && t.raw == b.raw:
		return moved(o, true), nil
	}
	if e, ok := joinEntries(b, o, t); ok {
		c, err := m.blockOf(e, place, t.key)
		return []*block{c}, err
	}
	winner, loser := mark(t, false), mark(o, true)
	if outranks(o, t) {
		winner, loser = loser, winner
	}
	kept, err := m.pendingOf(loser, winner)
	if err != nil {
		return nil, err
	}
	kept.path = winner.path
	return []*block{winner, kept}, nil
}

// setAsideOnly 表示 next 與共同版本 b 相比只封存或搬到別的檔案。狀態與位置以外的任何不同，包含適用範圍，都是實質修改。
func setAsideOnly(b, next *block) bool {
	if b == nil || b.entry == nil || next.entry == nil {
		return false
	}
	old, now := judged(b), judged(next)
	if now.Status != old.Status && !(old.Status == "active" && now.Status == "archived") {
		return false
	}
	old.Status, now.Status = "", ""
	return old.Title == now.Title && old.Body == now.Body && old.meta() == now.meta() && sameExtra(old, now) && sameExtra(now, old)
}

func judged(b *block) Entry { return judge(markdown{name: b.path, real: b.path}, *b.entry) }

// outranks 決定矛盾時是否改以這台的內容為現值：已封存的不因另一方的修改恢復，重大禁止不因另一方降級而失效。
func outranks(o, t *block) bool {
	mine, other := judged(o), judged(t)
	if mine.deep() != other.deep() {
		return mine.Status == "archived"
	}
	return mine.Level == "red" && other.Level != "red"
}

// joinEntries 合併同一筆中不互相矛盾的修改：來源取聯集，每日摘要另可並列雙方新增的進度。
func joinEntries(b, o, t *block) (Entry, bool) {
	mine, e := *o.entry, *t.entry
	if mine.Excluded && e.Excluded { // 兩台各自為同一筆寫下的記號，任一個都算數
		mine.Scope = e.Scope
	}
	if mine.Kind != e.Kind || mine.Status != e.Status || mine.Replaces != e.Replaces || !slices.Equal(mine.Scope, e.Scope) {
		return e, false
	}
	if e.Kind == "daily" {
		before := ""
		if b != nil && b.entry != nil {
			before = b.entry.Body
		}
		if added(before, mine.Body) != nil && added(before, e.Body) != nil {
			e.Body = joinLines(before, mine.Body, e.Body)
			mine.Body = e.Body
		}
	}
	if !sameContent(mine, e) {
		return e, false
	}
	extra := map[string]json.RawMessage{}
	maps.Copy(extra, mine.extra)
	for key, value := range e.extra {
		if other, ok := extra[key]; ok && string(other) != string(value) {
			return e, false
		}
		extra[key] = value
	}
	e.extra, e.Sources = extra, mergeSources(e.Sources, mine.Sources...)
	return e, true
}

func (m *merged) blockOf(e Entry, path, key string) (*block, error) {
	text, err := e.markdown()
	if err != nil {
		return nil, &NeedsConfirmation{"兩台設備對 " + m.show(path) + " 的修改互相矛盾，且無法另存為待確認內容。請使用者檢查這個檔案：" + err.Error()}
	}
	return &block{key: key, path: path, raw: text, id: e.ID, entry: ParseDocument([]byte(text)).sections[0].entry}, nil
}

// pendingOf 把沒有成為現值的一方存成待確認條目。winner 為 nil 表示沒有要更新的現值。
// 已封存或原本就待確認的內容不是現值，只換識別後保留。
func (m *merged) pendingOf(loser, winner *block) (*block, error) {
	e := *loser.entry
	if judged(loser).Status == "active" {
		e.Status, e.Replaces = "pending", ""
		if winner != nil && !judged(winner).deep() {
			e.Replaces = winner.entry.ID
		}
	}
	// 識別由內容決定，中斷後重做不會多出一筆。
	e.ID = conflictID(loser.raw)
	e.Sources = mergeSources(e.Sources, syncConflictSource)
	kept, err := m.blockOf(e, loser.path, loser.key)
	return kept, err
}

func conflictID(text string) string {
	return fmt.Sprintf("m-%x", sha256.Sum256([]byte("同步衝突\n"+text)))[:18]
}

// keepDeleted 處理一方刪除、另一方修改。手寫內容照原樣保留，有效條目改為待確認，不自行恢復成有效記憶。
func (m *merged) keepDeleted(changed *block, ours bool) ([]*block, error) {
	c := *changed
	c.ours, c.theirs = ours, !ours
	if c.entry == nil {
		if c.id == "" {
			m.joined++
		}
		return []*block{&c}, nil
	}
	if judged(&c).Status != "active" {
		return []*block{&c}, nil
	}
	kept, err := m.pendingOf(&c, nil)
	return []*block{kept}, err
}

// mergeHandwritten 並列雙方新增的行。改到同一段時，另一台的內容留在原處，這台的內容另存為待確認。
func (m *merged) mergeHandwritten(b, o, t *block) ([]*block, error) {
	before := ""
	if b != nil {
		before = b.raw
	}
	if added(before, o.raw) != nil && added(before, t.raw) != nil {
		c := *t
		if c.raw = strings.TrimRight(joinLines(before, o.raw, t.raw), blank); c.raw != t.raw && c.raw != o.raw {
			m.joined++
		}
		return []*block{&c}, nil
	}
	place := placeOf(markdown{name: o.path, real: o.path})
	e := Entry{Kind: cmp.Or(place.Kind, "decision"), Level: place.Level, Scope: place.Scope, Status: "active"}
	if e.Kind == "overview" { // 概覽由 project-update 維護，另一份概覽會擋住更新
		e.Kind = "decision"
	}
	_, e.Title, e.Body = handwritten(o.raw)
	e.Title, e.Body = cmp.Or(e.Title, "手寫內容"), cmp.Or(e.Body, e.Title)
	kept, err := m.pendingOf(&block{path: o.path, key: o.key, raw: o.raw, entry: &e, ours: true}, nil)
	return []*block{t, kept}, err
}

// settleTopics 處理識別不同但同主題的內容：兩台各自新增時，每一筆都能通過識別比對，實際上仍互相矛盾。
func (m *merged) settleTopics(final map[string][]*block) error {
	var mine, others []*block
	where := map[*block]string{}
	for _, key := range slices.Sorted(maps.Keys(final)) {
		for _, item := range final[key] {
			if where[item] = key; item.entry == nil || judged(item).deep() {
				continue
			}
			switch {
			case item.ours:
				mine = append(mine, item)
			case item.theirs:
				others = append(others, item)
			}
		}
	}
	at := func(b *block) StoredEntry { return StoredEntry{judged(b), b.path} }
	replace := func(old, next *block) {
		list := final[where[old]]
		list[slices.Index(list, old)] = next
		where[next] = where[old]
	}
	for _, o := range mine {
		i := slices.IndexFunc(others, func(t *block) bool { return sameTopic(at(o), at(t)) })
		if i < 0 {
			continue
		}
		t := others[i]
		if o.entry.ID == t.entry.ID {
			continue
		}
		if o.path != t.path {
			m.linked = append(m.linked, []string{o.path, t.path})
		}
		mineEntry := *o.entry
		mineEntry.Replaces, mineEntry.Status, mineEntry.Scope, mineEntry.Kind = t.entry.Replaces, t.entry.Status, t.entry.Scope, t.entry.Kind
		if e, ok := joinEntries(nil, &block{entry: &mineEntry}, t); ok { // 同樣的內容只留一筆
			next, err := m.blockOf(e, t.path, t.key)
			if err != nil {
				return err
			}
			next.theirs = true
			replace(t, next)
			others[i] = next
			final[where[o]] = slices.DeleteFunc(final[where[o]], func(b *block) bool { return b == o })
			continue
		}
		winner, loser := t, o
		if outranks(o, t) {
			winner, loser = o, t
		}
		kept, err := m.pendingOf(loser, winner)
		if err != nil {
			return err
		}
		replace(loser, kept)
	}
	return nil
}

// dropExcluded 移除已有排除記號的對話的歷史索引，例如另一台在取得記號以前自己建立的。記號與索引的檔案須一起採用。
func (m *merged) dropExcluded(final map[string][]*block) {
	var marks []*block
	for _, list := range final {
		for _, item := range list {
			if item.entry != nil && item.entry.Excluded {
				marks = append(marks, item)
			}
		}
	}
	for key, list := range final {
		final[key] = slices.DeleteFunc(list, func(item *block) bool {
			if item.entry == nil || item.entry.Excluded || judged(item).Kind != "history" {
				return false
			}
			i := slices.IndexFunc(marks, func(mark *block) bool { return overlaps(chatsOf(*mark.entry), chatsOf(*item.entry)) })
			if i >= 0 {
				m.linked = append(m.linked, []string{marks[i].path, item.path})
			}
			return i >= 0
		})
	}
}

// added 回傳 next 在 base 各行之前與結尾新增的行。base 有任何一行被改動或移除時為 nil。
func added(base, next string) [][]string {
	var lines []string
	if base != "" {
		lines = strings.Split(toLF(base), "\n")
	}
	gaps := make([][]string, len(lines)+1)
	at := 0
	if next != "" {
		for _, line := range strings.Split(toLF(next), "\n") {
			if at < len(lines) && line == lines[at] {
				at++
			} else {
				gaps[at] = append(gaps[at], line)
			}
		}
	}
	if at < len(lines) {
		return nil
	}
	return gaps
}

// joinLines 並列雙方新增的行，相同的行只留一份。任一方改動過原有的行時，以 theirs 為主並補上缺少的行。
func joinLines(base, ours, theirs string) string {
	theirs = toLF(theirs)
	existing := strings.Split(theirs, "\n")
	mine, other := added(base, ours), added(base, theirs)
	if mine == nil || other == nil {
		mine, other = added("", ours), added("", theirs)
		base = ""
	}
	var lines, before []string
	if base != "" {
		before = strings.Split(toLF(base), "\n")
	}
	for i := range other {
		lines = append(lines, other[i]...)
		fresh := slices.ContainsFunc(mine[i], func(line string) bool { return !slices.Contains(existing, line) })
		for _, line := range mine[i] {
			if fresh && (strings.TrimSpace(line) == "" || !slices.Contains(existing, line)) {
				lines = append(lines, line)
			}
		}
		if i < len(before) {
			lines = append(lines, before[i])
		}
	}
	return strings.Join(lines, "\n")
}

// fieldMerge 合併設定與可攜需求。不同欄位各自生效，同一欄位的矛盾記在檔案的 sync_conflicts。
type fieldMerge struct{ conflicts []*yaml.Node }

func mergeFields(name, shown string, b, o, t []byte) ([]byte, error) {
	var roots, documents [3]yaml.Node
	for i, data := range [][]byte{b, o, t} {
		if data == nil {
			continue
		}
		var err error
		if path.Ext(name) == ".json" {
			var value any
			if err = json.Unmarshal(data, &value); err == nil {
				err = roots[i].Encode(value)
			}
		} else if err = yaml.Unmarshal([]byte(toLF(string(data))), &documents[i]); err == nil && len(documents[i].Content) == 1 {
			roots[i] = *documents[i].Content[0]
		}
		if err != nil || roots[i].Kind != yaml.MappingNode {
			return nil, &NeedsConfirmation{"兩台設備都改了 " + shown + "，但其中一份的格式無法解析。請使用者修正後再同步"}
		}
	}
	nodeOf := func(i int, data []byte) *yaml.Node {
		if data == nil {
			return nil
		}
		return &roots[i]
	}
	var m fieldMerge
	root := m.merge("", nodeOf(0, b), nodeOf(1, o), nodeOf(2, t))
	if len(m.conflicts) > 0 {
		if root.Kind != yaml.MappingNode {
			return nil, errors.New("設定合併的結果無效")
		}
		record := lookup(root, keySyncConflicts)
		if record == nil || record.Kind != yaml.MappingNode {
			record = &yaml.Node{Kind: yaml.MappingNode}
			root.Content = append(root.Content, scalar(keySyncConflicts), record)
		}
		for i := 0; i < len(m.conflicts); i += 2 {
			addConflict(record, m.conflicts[i].Value, m.conflicts[i+1])
		}
	}
	var out bytes.Buffer
	if path.Ext(name) == ".json" {
		var value any
		if err := root.Decode(&value); err != nil {
			return nil, err
		}
		encoder := json.NewEncoder(&out)
		encoder.SetEscapeHTML(false)
		encoder.SetIndent("", "  ")
		err := encoder.Encode(value)
		return out.Bytes(), err
	}
	encoder := yaml.NewEncoder(&out)
	encoder.SetIndent(2)
	document := yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{root}, // 檔案開頭與結尾的註解在文件節點上
		HeadComment: cmp.Or(documents[2].HeadComment, documents[1].HeadComment), FootComment: cmp.Or(documents[2].FootComment, documents[1].FootComment)}
	err := errors.Join(encoder.Encode(&document), encoder.Close())
	return out.Bytes(), err
}

// addConflict 保留同一欄位先前尚未決定的版本，另一個版本加上編號。
func addConflict(record *yaml.Node, key string, value *yaml.Node) {
	name := key
	for n := 2; ; n++ {
		existing := lookup(record, name)
		if existing == nil {
			record.Content = append(record.Content, scalar(name), value)
			return
		}
		if sameNode(existing, value) {
			return
		}
		name = fmt.Sprintf("%s (%d)", key, n)
	}
}

func scalar(value string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value}
}

func lookup(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

// sameNode 連同註解一起比對，使用者只改註解時也算修改。
func sameNode(a, b *yaml.Node) bool {
	if a == nil || b == nil {
		return a == b
	}
	x, errX := yaml.Marshal(a)
	y, errY := yaml.Marshal(b)
	return errX == nil && errY == nil && bytes.Equal(x, y)
}

// 同步範圍的設定矛盾時採較嚴的一方，數字越小越嚴。沒有設定時為產品預設。
var syncStrictness = map[string]int{"local": 0, "git": 1, "memory-only": 0, contentStandard: 1, contentWithHistory: 2, "manual": 0, "auto": 1}

func (m *fieldMerge) merge(at string, b, o, t *yaml.Node) *yaml.Node {
	switch {
	case sameNode(o, t), sameNode(b, o):
		return t
	case sameNode(b, t):
		return o
	}
	if at == keySyncConflicts { // 一方已全部處理完，仍逐項比較
		o, t = cmp.Or(o, &yaml.Node{Kind: yaml.MappingNode}), cmp.Or(t, &yaml.Node{Kind: yaml.MappingNode})
	}
	join := func(name string) string { return strings.TrimPrefix(at+"."+name, ".") }
	if o != nil && t != nil && o.Kind == yaml.MappingNode && t.Kind == yaml.MappingNode {
		result := *t
		result.Content = nil
		for i, side := range []*yaml.Node{t, o} {
			for j := 0; j+1 < len(side.Content); j += 2 {
				key := side.Content[j]
				if i == 1 && lookup(t, key.Value) != nil {
					continue
				}
				if value := m.merge(join(key.Value), lookup(b, key.Value), lookup(o, key.Value), lookup(t, key.Value)); value != nil {
					result.Content = append(result.Content, key, value)
				}
			}
		}
		return &result
	}
	if at == "items" && o != nil && t != nil && o.Kind == yaml.SequenceNode && t.Kind == yaml.SequenceNode {
		result := *t
		result.Content = nil
		seen := map[string]bool{}
		for _, item := range slices.Concat(t.Content, o.Content) {
			id := itemID(item)
			if seen[id] {
				continue
			}
			seen[id] = true
			if value := m.merge(id, itemOf(b, id), itemOf(o, id), itemOf(t, id)); value != nil {
				result.Content = append(result.Content, value)
			}
		}
		return &result
	}
	if name, ok := strings.CutPrefix(at, keySyncConflicts+"."); ok {
		if o != nil && t != nil { // 兩邊各有不同的待決版本
			m.conflicts = append(m.conflicts, scalar(name), o)
		}
		return cmp.Or(t, o)
	}
	winner, loser := t, o
	if key, ok := strings.CutPrefix(at, "preferences.sync_"); ok || t == nil {
		rank := func(n *yaml.Node) int {
			if n == nil {
				return syncStrictness[map[string]string{"storage": "git", "content": contentStandard, "timing": "auto"}[key]]
			}
			return syncStrictness[n.Value]
		}
		if t == nil && !ok || ok && rank(o) < rank(t) { // 刪除不蓋掉另一方的修改
			winner, loser = o, t
		}
	}
	if loser == nil {
		loser = scalar(deletedVersion)
	}
	m.conflicts = append(m.conflicts, scalar(at), loser)
	return winner
}

// itemID 是可攜需求中一個項目的識別，沒有時以內容辨識。
func itemID(item *yaml.Node) string {
	if id := lookup(item, "id"); id != nil {
		return id.Value
	}
	text, _ := yaml.Marshal(item)
	return string(text)
}

func itemOf(list *yaml.Node, id string) *yaml.Node {
	if list == nil || list.Kind != yaml.SequenceNode {
		return nil
	}
	if i := slices.IndexFunc(list.Content, func(item *yaml.Node) bool { return itemID(item) == id }); i >= 0 {
		return list.Content[i]
	}
	return nil
}

// countConflicts 計算檔案中尚待使用者決定的同步衝突。
func countConflicts(name string, data []byte) (count int) {
	switch class := classify(name); {
	case class.markdown():
		for _, e := range ParseDocument(data).Entries() {
			if foldTag(e.Status) == "pending" && slices.Contains(e.Sources, syncConflictSource) {
				count++
			}
		}
	case class == classPortable:
		var file map[string]any
		if yaml.Unmarshal(data, &file) == nil {
			record, _ := file[keySyncConflicts].(map[string]any)
			count = len(record)
		}
	}
	return count
}
