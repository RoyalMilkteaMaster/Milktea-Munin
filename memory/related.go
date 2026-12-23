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
}

func whole(e StoredEntry) piece { return piece{StoredEntry: e, whole: e} }

// text 是可用來復原的完整文字，無法由共用寫入處放回時回傳錯誤。
func (p piece) text() (string, error) {
	text, err := p.markdown()
	if err == nil && p.left != nil {
		_, err = p.left.markdown()
	} else if err == nil {
		text = p.raw
	}
	return text, err
}

// takeOut 將要移出的部分移出檔案，讀取後又有改動時不變更。
func (p piece) takeOut(doc *Document) error {
	if p.left == nil {
		return removeSeen(doc, p.whole)
	}
	for _, e := range doc.Entries() {
		if e.ID == p.ID && e.Version() == p.whole.Version() {
			return doc.Put(*p.left)
		}
	}
	return ErrVersionChanged
}

// derived 判斷 other 是否由 e 衍生，衍生的內容不能在 e 停用後繼續供應。這是唯一的判定處：
//   - 要更新 e 的待確認內容。
//   - 與 e 來自同一對話的歷史索引，標題可能取自對話開頭。
//   - 專案概覽的進度，project-update 會同時寫入每日摘要。只取相同的那一行，其他進度不是現值。
func derived(e, other StoredEntry) (p piece, ok bool) {
	switch {
	case other.ID == e.ID:
	case other.Status == "pending" && other.Replaces == e.ID, other.Kind == "history" && overlaps(sourceItems(e), sourceItems(other)):
		return whole(other), true
	case e.Kind == "overview" && other.isDailyOf(projectOf(e.Entry)):
		progress := fieldOf(e.Body, "進度")
		if progress == "" {
			return p, false
		}
		progress = "- " + progress
		var kept []string
		lines := strings.Split(other.Body, "\n")
		for _, line := range lines {
			if strings.TrimSpace(line) != progress {
				kept = append(kept, line)
			}
		}
		if len(kept) == len(lines) {
			return p, false
		}
		p = whole(other)
		if left := other.Entry; strings.TrimSpace(strings.Join(kept, "")) != "" {
			left.Body, p.Body = strings.Join(kept, "\n"), progress
			p.left = &left
		}
		return p, true
	}
	return p, false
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
