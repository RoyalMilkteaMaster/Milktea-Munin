package memory

import (
	"encoding/json"
	"slices"
	"strings"
)

// derived 判斷 other 是否由 e 衍生，衍生的內容不能在 e 停用後繼續供應。這是唯一的判定處：
//   - 要更新 e 的待確認內容。
//   - 與 e 來自同一對話的歷史索引，標題可能取自對話開頭。
//   - 專案概覽目前的進度，project-update 會同時寫入每日摘要。只取仍屬 Munin 的一筆，連同其中較早的進度，見 automatic。
func derived(e, other StoredEntry) bool {
	switch {
	case other.ID == e.ID:
		return false
	case other.Status == "pending" && other.Replaces == e.ID, other.Kind == "history" && overlaps(sourceItems(e), sourceItems(other)):
		return true
	}
	return progressOf(e, other) && other.automatic() && slices.Contains(strings.Split(other.Body, "\n"), "- "+fieldOf(e.Body, "進度"))
}

// progressOf 表示 other 是可能含有概覽 e 進度的每日摘要。
func progressOf(e, other StoredEntry) bool {
	return e.Kind == "overview" && other.isDailyOf(projectOf(e.Entry))
}

// withoutSum 移除註解中的 progress_sum，其他部分逐位元組不變。只在解析後的欄位內定位，不搜尋其他欄位、標題或正文。
func withoutSum(raw string) string {
	comment := commentAfter(strings.SplitAfter(raw, "\n"), 0)
	start := strings.Index(raw, comment) + len(commentStart)
	for {
		fields := jsonItems(raw, start)
		i := slices.IndexFunc(fields, func(f jsonItem) bool { return f.name == "progress_sum" })
		if i < 0 {
			return raw
		}
		from, to := fields[i].start, fields[i].end // 連同一個相鄰的逗號
		if i > 0 {
			from = fields[i-1].end
		} else if len(fields) > 1 {
			to = fields[1].start
		}
		raw = raw[:from] + raw[to:]
	}
}

// jsonItem 是 JSON 物件或陣列中的一項在原文中的位置。
type jsonItem struct {
	name              string // 物件的欄位名稱，已知欄位為正式名稱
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
			item.name = fieldName(item.name)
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
func related(seeds, pool []StoredEntry, allow func(i int) bool) map[int]bool {
	found := map[int]bool{}
	for queue := slices.Clone(seeds); len(queue) > 0; queue = queue[1:] {
		for i, other := range pool {
			if found[i] || !derived(queue[0], other) || !allow(i) {
				continue
			}
			found[i] = true
			if !progressOf(queue[0], other) { // 摘要的更正是使用者另寫的內容，不隨進度停用
				queue = append(queue, other)
			}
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
