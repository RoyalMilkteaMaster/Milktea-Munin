package memory

import (
	"slices"
	"strings"
)

// 定期整理的種類，名稱與 Keeper 的工作相同。
const (
	TidyDuplicates = "memory-dedupe"
	TidyConflicts  = "memory-conflicts"
	TidyLessons    = "lesson-review"
	TidyExpired    = "memory-expiry"
	TidyProgress   = "progress-summary"
)

// nearby 是兩筆內容需要判斷是否重複或矛盾的相近程度。比匯入時的門檻高，因為這裡逐對比較整個記憶庫。
const nearby = 0.6

// TidyItem 是一項可能需要整理的內容，不變更任何資料。
type TidyItem struct {
	ID      string        // 代號，由條目的識別與判斷所用的欄位算出。這些內容改變後視為新的一項，只改來源等欄位時不變
	Reason  string        // 固定的說明
	Judge   bool          // 只有文字相近，須先由 AI 判斷是否成立
	Entries []StoredEntry // 供顯示的條目
}

// Tidy 依既有的欄位與文字比對列出需要整理的內容，不呼叫模型。只含 c 可以讀取的有效條目，
// 隔離對象、含憑證與範圍無法辨識的內容都不列入。待確認的內容由 Pending 列出，這裡不重複。
func Tidy(runtimeRoot, kind string, c Context) (items []TidyItem, err error) {
	defer conceal(runtimeRoot, &err)
	access, err := OpenAccess(runtimeRoot, c)
	if err != nil {
		return nil, err
	}
	if err := access.Check(Read, Resource{}); err != nil {
		return nil, err
	}
	dataRoot, err := access.library()
	if err != nil {
		return nil, err
	}
	w := &writer{dataRoot: dataRoot, access: access, local: true}
	if err := w.load(); err != nil {
		return nil, err
	}
	var all, active []StoredEntry
	for _, e := range w.entries {
		if !w.canRead(e) || !w.canHandle(e) || unrecognized(e.Scope) || e.shared != "" || e.Withheld() != "" || w.access.settings.names(e.raw) {
			continue
		}
		if all = append(all, e); !e.deep() {
			active = append(active, e)
		}
	}
	add := func(id, reason string, judge bool, entries ...StoredEntry) {
		item := TidyItem{ID: shortHash(kind, id), Reason: reason, Judge: judge}
		for _, e := range entries {
			item.Entries = append(item.Entries, *w.shown(&e))
		}
		items = append(items, item)
	}
	switch kind {
	case TidyDuplicates, TidyConflicts, TidyLessons:
		w.compare(kind, active, add)
	case TidyExpired:
		finished(all, active, add)
	case TidyProgress:
		record, err := loadImportRecord(runtimeRoot)
		if err != nil {
			return nil, err
		}
		behind(all, record, add)
	}
	return items, access.CheckUnchanged()
}

type addTidy func(id, reason string, judge bool, entries ...StoredEntry)

// compare 逐對比較長期內容。教訓只與教訓比較並歸入教訓整理，同一對內容因此只會由一項工作提出。
// 每日摘要、概覽與歷史索引有各自的更新方式，不在這裡比較。
// 範圍不同而內容也不同時各自適用，不是矛盾；本機限定與可同步的內容依讀取規則並存，也不互相比較。
// shortcut: 逐對比較，條目達數千筆而明顯變慢時再加上可重建的索引。
func (w *writer) compare(kind string, active []StoredEntry, add addTidy) {
	var entries []StoredEntry
	for _, e := range active {
		if e.Kind == "lesson" == (kind == TidyLessons) && slices.Contains([]string{"lesson", "preference", "rule", "decision", "profile"}, e.Kind) {
			entries = append(entries, e)
		}
	}
	pairs, private := make([]map[string]bool, len(entries)), map[string]bool{}
	for i, e := range entries {
		pairs[i] = pairsOf(e.Title + " " + e.Body)
		if _, known := private[e.Path]; !known { // 會解析路徑，每個檔案只做一次
			private[e.Path] = w.isPrivate(e.Path)
		}
	}
	for i, e := range entries {
		if kind == TidyLessons && (e.Reason == "" || e.unclear != "") {
			add(pairID(e), "教訓缺少原因，或等級無法辨識", false, e)
		}
		repeated := false
		for j, other := range entries[:i] {
			if private[e.Path] != private[other.Path] {
				continue
			}
			same := strings.Trim(e.Body, blank) == strings.Trim(other.Body, blank)
			switch {
			case same && (narrower(e.Scope, other.Scope) || narrower(other.Scope, e.Scope)):
				if kind != TidyConflicts && !repeated { // 每筆只與一筆比較，多份相同時不逐對列出
					repeated = true
					add(pairID(other, e), "正文相同", false, other, e)
				}
			case same || !sameScope(e.Entry, other.Entry):
			case sameText(e.Title, other.Title):
				if kind != TidyDuplicates {
					add(pairID(other, e), "標題與範圍相同，內容不同", true, other, e)
				}
			case kind != TidyConflicts && overlap(pairs[i], pairs[j]) >= nearby:
				add(pairID(other, e), "文字相近，可能重複或矛盾", true, other, e)
			}
		}
	}
}

// pairID 不受檔案順序影響，只含判斷所用的欄位。版本涵蓋來源等其他欄位，補上來源不應讓已忽略的事項再次提出。
func pairID(entries ...StoredEntry) string {
	var ids []string
	for _, e := range entries {
		scope := slices.Clone(e.Scope)
		slices.Sort(scope)
		ids = append(ids, shortHash(e.ID, e.Title, strings.Trim(e.Body, blank), strings.Join(scope, "\n"), e.Level, e.Reason, strings.Join(e.Exceptions, "\n")))
	}
	slices.Sort(ids)
	return strings.Join(ids, " ")
}

// isFinished 表示概覽記載專案已結束，須由使用者附上依據才會有這個狀態。
func isFinished(overview StoredEntry) bool {
	state := fieldOf(overview.Body, "狀態")
	return strings.HasPrefix(state, "已完成") || strings.HasPrefix(state, "已封存")
}

// finished 列出已結束的專案仍在日常讀取的內容，每個專案一項。閒置、日期久遠都不是依據，每日摘要不列入。
// 專案設為已封存時，概覽本身也是已封存，因此由 all 找出概覽，只有相關內容須仍有效。
func finished(all, active []StoredEntry, add addTidy) {
	for _, overview := range all {
		project := projectOf(overview.Entry)
		if overview.Kind != "overview" || overview.Status == "pending" || project == "" || !isFinished(overview) {
			continue
		}
		entries, ids := []StoredEntry{overview}, []string{project}
		for _, e := range active {
			if e.Kind != "overview" && e.Kind != "daily" && slices.Contains(e.Scope, scopeProject+project) {
				entries, ids = append(entries, e), append(ids, e.ID)
			}
		}
		if len(entries) > 1 {
			slices.Sort(ids)
			add(strings.Join(ids, " "), "專案已結束，相關內容仍在日常讀取", false, entries...)
		}
	}
}

// behind 列出這台電腦的對話比每日摘要新的專案。從未記錄進度的專案沒有在使用這項功能，不詢問。其他設備的對話由該設備處理，因此只看這台的匯入紀錄。
// 代號只含最近一次摘要的日期，補上進度以前不因新的對話再次提出。
func behind(all []StoredEntry, record importRecord, add addTidy) {
	for _, overview := range all {
		project := projectOf(overview.Entry)
		if overview.Kind != "overview" || overview.deep() || project == "" || isFinished(overview) {
			continue
		}
		talked, noted := "", ""
		for _, e := range all {
			if e.isDailyOf(project) && e.Status != "pending" {
				noted = max(noted, strings.TrimSuffix(e.day(), ".md"))
			}
			if e.Kind != "history" || projectOf(e.Entry) != project || !slices.ContainsFunc(chatsOf(e.Entry), func(id string) bool { return record[id].Indexed != "" }) {
				continue
			}
			for _, day := range datePattern.FindAllString(fieldOf(e.Body, "期間"), -1) {
				talked = max(talked, day)
			}
		}
		if noted != "" && talked > noted {
			add(project+" "+noted, "最近一次對話是 "+talked+"，進度只記到 "+noted, false, overview)
		}
	}
}
