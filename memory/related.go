package memory

import (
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
func (p piece) text() (string, error) {
	text, err := p.markdown()
	if err == nil && p.left == nil {
		text = p.raw
	}
	return text, err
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
//   - 專案概覽的進度，project-update 會同時寫入每日摘要。只取它追加的那一行，其他進度不是現值。
func derived(e, other StoredEntry) (p piece, ok bool) {
	switch {
	case other.ID == e.ID:
	case other.Status == "pending" && other.Replaces == e.ID, other.Kind == "history" && overlaps(sourceItems(e), sourceItems(other)):
		return whole(other), true
	case e.Kind == "overview" && other.isDailyOf(projectOf(e.Entry)):
		project := projectOf(e.Entry)
		line := "- " + fieldOf(e.Body, "進度")
		cuts := other.appendedCuts(line)
		if cuts == nil {
			return p, false
		}
		raw := other.raw
		for _, c := range cuts {
			raw = c.from(raw)
		}
		left := ParseDocument([]byte(raw)).Entries()[0]
		left.past, left.unclear = other.past, other.unclear
		p = whole(other)
		if left.Body == "" && slices.Contains(other.Sources, scopeProject+project) { // 整筆都由 project-update 建立
			return p, true
		}
		p.Body, p.Appended = line, []string{appendedMark(line)}
		p.left, p.cuts = &left, cuts
		return p, true
	}
	return p, false
}

// appendedMark 識別 project-update 追加的一行，不含原文。
func appendedMark(line string) string { return shortHash(line) }

// appendedCuts 是由每日摘要的原文移出 project-update 追加的一行與其紀錄的切除，不能確定時為 nil。
// 須有追加的紀錄，而且正文恰有一行與寫入的格式完全相同：沒有縮排、沒有行尾空白。
// 使用者自寫的相同文字沒有紀錄。同時有兩行相同時分不出是哪一行，也不處理。
func (e StoredEntry) appendedCuts(line string) []cut {
	mark := appendedMark(line)
	if !slices.Contains(e.Appended, mark) {
		return nil
	}
	var cuts []cut
	at, before := 0, ""
	for text := range strings.SplitAfterSeq(e.raw, "\n") {
		if content, end := splitEnd(text); content == line {
			c := cut{at, text}
			if _, newline := splitEnd(before); end == "" { // 檔案結尾沒有換行，改為移出前面的換行
				c = cut{at - len(newline), newline + text}
			}
			cuts = append(cuts, c)
		}
		at, before = at+len(text), text
	}
	if len(cuts) != 1 {
		return nil
	}
	for _, field := range []string{`,"appended":["` + mark + `"]`, `,"` + mark + `"`, `"` + mark + `",`} {
		if at := strings.Index(e.raw, field); at >= 0 {
			return append(cuts, cut{at, field})
		}
	}
	return nil
}

// splitEnd 分開一行的內容與換行。
func splitEnd(line string) (content, end string) {
	content = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
	return content, line[len(content):]
}

// isDailyOf 表示 project-update 可能為專案寫入進度的每日摘要。它會沿用使用者已有的一筆而不改來源，
// 因此適用範圍或來源任一含有專案就算，須涵蓋 prepareDaily 選擇的所有條目。
func (e StoredEntry) isDailyOf(project string) bool {
	return e.Kind == "daily" && project != "" && (slices.Contains(e.Scope, scopeProject+project) || slices.Contains(e.Sources, scopeProject+project))
}

func fieldOf(body, label string) string {
	for line := range strings.SplitSeq(body, "\n") {
		if value, ok := strings.CutPrefix(line, "- "+label+"："); ok {
			return value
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
				queue = append(queue, pool[i])
			} else if seen {
				p.Body, p.whole = old.Body+"\n"+p.Body, pool[i]
				p.Appended, p.cuts = append(old.Appended, p.Appended...), append(old.cuts, p.cuts...)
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
