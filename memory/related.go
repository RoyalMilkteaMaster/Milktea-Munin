package memory

import (
	"encoding/json"
	"slices"
	"strings"
)

// piece 是一筆條目中要一併處理的部分。
type piece struct {
	StoredEntry // 要移出的內容
	whole       StoredEntry
	left        *Entry // 移出後留下的內容，整筆移出時為 nil
	cuts        []cut  // 由 whole 的原文依序切除後就是 left
}

// cut 是由原文切除的一段。只切除、不改寫其他部分，反向接回後逐位元組相同。
type cut struct {
	At   int    `json:"at"`
	Text string `json:"text"`
}

func (c cut) from(text string) string { return text[:c.At] + text[c.At+len(c.Text):] }
func (c cut) into(text string) string { return text[:c.At] + c.Text + text[c.At:] }

func whole(e StoredEntry) piece { return piece{StoredEntry: e, whole: e} }

// text 是要移出的內容自成一筆的文字，無法由共用寫入處放回時回傳錯誤。
// 只移出一行時用新的識別，不能放回原處時才能直接加入檔案，不與留下的部分混淆。
func (p piece) text() (string, error) {
	if p.left != nil {
		e := Entry{ID: p.ID, Title: p.Title, Kind: p.Kind, Scope: p.Scope, Sources: p.Sources, Status: p.Status, Replaces: p.Replaces, Body: p.Body, Progress: p.Progress}
		text, err := e.withID(NewID("m-")).markdown()
		return text + "\n", err
	}
	_, err := p.markdown()
	return p.raw, err
}

// takeOut 將要移出的部分移出檔案，讀取後又有改動時不變更。
func (p piece) takeOut(doc *Document) error {
	if p.left == nil {
		return removeSeen(doc, p.whole)
	}
	for i, s := range doc.sections {
		if s.entry != nil && s.raw == p.whole.raw {
			doc.sections[i] = ParseDocument([]byte(p.left.raw)).sections[0]
			return nil
		}
	}
	return ErrVersionChanged
}

// derived 判斷 other 是否由 e 衍生，衍生的內容不能在 e 停用後繼續供應。這是唯一的判定處：
//   - 要更新 e 的待確認內容。
//   - 與 e 來自同一對話的歷史索引，標題可能取自對話開頭。
//   - 專案概覽的進度，project-update 會同時寫入每日摘要。只取它寫入的那一行，其他進度不是現值。
func derived(e, other StoredEntry) (p piece, ok bool) {
	switch {
	case other.ID == e.ID:
	case other.Status == "pending" && other.Replaces == e.ID, other.Kind == "history" && overlaps(sourceItems(e), sourceItems(other)):
		return whole(other), true
	case progressOf(e, other):
		return other.split(progressMark(other.ID, "- "+fieldOf(e.Body, "進度")))
	}
	return p, false
}

// progressOf 表示 other 是可能含有概覽 e 進度的每日摘要。
func progressOf(e, other StoredEntry) bool {
	return e.Kind == "overview" && other.isDailyOf(projectOf(e.Entry))
}

// split 移出標記 mark 與它所指的一行，其他部分逐位元組不變，沒有這個標記時為否。
// 沒有任何一行，或有多行與標記相符時，分不出哪一行來自 Munin，只移出標記，正文不變。
func (e StoredEntry) split(mark string) (p piece, ok bool) {
	field, ok := markCut(e.raw, mark)
	if !ok {
		return p, false
	}
	var cuts []cut
	at, before, line := 0, "", ""
	for text := range strings.SplitAfterSeq(e.raw, "\n") {
		if content, end := splitEnd(text); progressMark(e.ID, content) == mark {
			c := cut{at, text}
			if _, newline := splitEnd(before); end == "" { // 檔案結尾沒有換行，改為移出前面的換行
				c = cut{at - len(newline), newline + text}
			}
			cuts, line = append(cuts, c), content
		}
		at, before = at+len(text), text
	}
	if len(cuts) != 1 {
		cuts, line = nil, ""
	}
	raw := e.raw
	for _, c := range append(cuts, field) { // 標記在正文之前，先移出正文不影響它的位置
		raw = c.from(raw)
	}
	doc := ParseDocument([]byte(raw))
	if len(doc.sections) != 1 || doc.sections[0].entry == nil {
		return p, false
	}
	left := *doc.sections[0].entry
	left.past, left.unclear = e.past, e.unclear
	if p = whole(e); line != "" && left.Body == "" && e.bare() { // 沒有其他內容
		return p, true
	}
	p.Body, p.left, p.cuts = line, &left, append(cuts, field)
	p.Sources = slices.DeleteFunc(slices.Clone(e.Sources), func(s string) bool { return !strings.HasPrefix(s, scopeProject) }) // 其他來源屬於留下的內容
	return p, true
}

// markCut 是由註解移出一個進度標記的切除。只在解析後的 progress_marks 欄位內定位，不搜尋其他欄位、標題或正文。
func markCut(raw, mark string) (c cut, ok bool) {
	comment := commentAfter(strings.SplitAfter(raw, "\n"), 0)
	start := strings.Index(raw, comment) + len(commentStart)
	fields := jsonItems(raw, start)
	for i, field := range slices.Backward(fields) { // 欄位重複時以最後一個為準，與解析相同
		if field.name != "progress_marks" {
			continue
		}
		marks := jsonItems(raw, field.value)
		for j, item := range marks {
			var value string
			if json.Unmarshal([]byte(raw[item.value:item.end]), &value) != nil || value != mark {
				continue
			}
			if len(marks) == 1 { // 不留下空欄位
				return cutItem(raw, fields, i), true
			}
			return cutItem(raw, marks, j), true
		}
	}
	return c, false
}

// progressIn 是條目原文註解中的所有標記，包含已失效的。
func progressIn(raw string) []string {
	var fields struct {
		Progress []string `json:"progress_marks"`
	}
	comment := commentAfter(strings.SplitAfter(raw, "\n"), 0)
	_ = json.Unmarshal([]byte(strings.TrimSuffix(strings.TrimPrefix(comment, commentStart), commentEnd)), &fields)
	return fields.Progress
}

// cutMarks 是切除片段中的標記。片段恰為欄位陣列的一項，或整個 progress_marks 欄位，以解碼後的值為準。
func cutMarks(text string) (marks []string, ok bool) {
	item := strings.Trim(text, ","+blank)
	if json.Unmarshal([]byte("["+item+"]"), &marks) == nil && len(marks) == 1 {
		return marks, true
	}
	var field map[string][]string
	err := json.Unmarshal([]byte("{"+item+"}"), &field)
	return field["progress_marks"], err == nil && len(field) == 1 && len(field["progress_marks"]) > 0
}

// jsonItem 是 JSON 物件或陣列中的一項在原文中的位置。
type jsonItem struct {
	name              string // 物件的欄位名稱
	start, value, end int
}

// jsonItems 列出由 at 開始的物件或陣列的各項，空白與跳脫方式都依原文。
func jsonItems(raw string, at int) (items []jsonItem) {
	d := json.NewDecoder(strings.NewReader(raw[at:]))
	open, err := d.Token()
	for err == nil && d.More() {
		rest := raw[at+int(d.InputOffset()):]
		item := jsonItem{start: len(raw) - len(strings.TrimLeft(rest, ","+blank))}
		if open == json.Delim('{') {
			var name json.Token
			name, _ = d.Token()
			item.name, _ = name.(string)
		}
		var value json.RawMessage
		if err = d.Decode(&value); err == nil {
			item.end = at + int(d.InputOffset())
			item.value = item.end - len(value)
			items = append(items, item)
		}
	}
	return items
}

// cutItem 移出第 i 項與一個相鄰的逗號。
func cutItem(raw string, items []jsonItem, i int) cut {
	from, to := items[i].start, items[i].end
	if i > 0 {
		from = items[i-1].end
	} else if len(items) > 1 {
		to = items[1].start
	}
	return cut{from, raw[from:to]}
}

// isDailyOf 表示專案的每日摘要，適用範圍或來源任一含有專案就算。
func (e StoredEntry) isDailyOf(project string) bool {
	return e.Kind == "daily" && project != "" && (slices.Contains(e.Scope, scopeProject+project) || slices.Contains(e.Sources, scopeProject+project))
}

func fieldOf(body, label string) string {
	for line := range strings.SplitSeq(body, "\n") {
		if value, ok := strings.CutPrefix(line, "- "+label+"："); ok {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// related 由 seeds 逐層找出 pool 中的衍生內容，以 pool 的位置為鍵。allow 為否的內容不處理，也不再往下找。
// 遺忘與徹底刪除以此決定範圍，復原以 derived 決定哪些內容還不能放回。
func related(seeds, pool []StoredEntry, allow func(i int) bool) map[int]piece {
	found := map[int]piece{}
	for queue := slices.Clone(seeds); len(queue) > 0; queue = queue[1:] {
		for i, other := range pool {
			old, seen := found[i]
			if seen && old.left == nil {
				continue
			}
			if seen {
				other.Entry = *old.left
			}
			p, ok := derived(queue[0], other)
			if !ok || !allow(i) {
				continue
			}
			if p.left == nil {
				p = whole(pool[i])
				if !progressOf(queue[0], pool[i]) { // 摘要的更正是使用者另寫的內容，不隨進度停用
					queue = append(queue, pool[i])
				}
			} else if seen {
				p.Body, p.whole = strings.Trim(old.Body+"\n"+p.Body, "\n"), pool[i]
				p.cuts = append(old.cuts, p.cuts...)
			}
			found[i] = p
		}
	}
	return found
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

func itemsOf(entries []StoredEntry) (items []string) {
	for _, e := range entries {
		items = mergeSources(items, sourceItems(e)...)
	}
	return items
}

func contents(pieces []piece) (entries []StoredEntry) {
	for _, p := range pieces {
		entries = append(entries, p.StoredEntry)
	}
	return entries
}
