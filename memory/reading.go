package memory

import (
	"cmp"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"
)

// 每次讀取的日常額度，單位見 EstimateTokens。實驗以 ReadRequest.Budget 逐次指定，不保存。
const (
	BackgroundBudget = 900
	LookupBudget     = 1500
)

// ReadStage 是讀取時機。核心只在被呼叫時讀取，不輪詢、不推送，也不記錄對話讀過什麼。
type ReadStage int

const (
	Background   ReadStage = iota // 新對話初載，或使用者要求重讀
	BeforeAction                  // 操作前檢查紅燈與橘燈
	Lookup                        // 資訊不足時依關鍵詞補讀
)

// ReadRequest 描述一次讀取。專案由 Context.Dir 辨識，辨識不出時才採用 Context.Project。
type ReadRequest struct {
	RuntimeRoot string
	Context     Context
	Stage       ReadStage
	Domains     []string // 任務所屬領域，對應 domain: 範圍。留空表示未提供
	Terms       []string // Lookup 必填，BeforeAction 用來排序並帶入相符的共同規則
	Continue    string   // Lookup 續讀節錄：版本前 8 碼。取代 Terms，只取這一筆。也可以是標題清單的代號，見 titles
	Offset      int      // 續讀的起點，單位為正文字元
	Known       []string // 已在對話中的版本，至少前 8 碼。內容改變後版本不同，會再提供
	Deep        bool     // Lookup 一併查找封存、待確認與歷史索引
	Budget      int      // 0 表示日常額度
}

// Found 是一筆讀取結果。手寫內容沒有 ID，種類、等級與範圍由位置決定。
type Found struct {
	Entry
	Path    string // 相對於記憶庫，以 / 分隔
	Excerpt bool   // Body 只是節錄，不可直接存回

	// 輸出一律用這三個欄位，Entry 與 Path 保留原文供判定，見 serve。
	id    string   // 見 AccessSettings.id，不能列出時為空字串
	scope []string // 見 AccessSettings.tags
	place string   // 見 AccessSettings.known

	barred  string // 整筆不能提供的原因，見 serve
	topic   string // 有效條目的主題，供 preferLocal 配對
	hits    int
	inTitle bool
	fits    int // 適用程度，見 match

	local      bool // 本機限定
	stale      bool // 名稱或實際位置在封存或歷史目錄
	superseded bool // 可同步的內容，本機限定位置另有同主題的有效內容
	leads      bool // 本機限定的內容，取代了初載會提供正文的同主題內容

	start, next, length int // 節錄的起點、續讀位置與正文總長
}

// ReadResult 是可供應給對話的結果，String 是實際送入的文字。
type ReadResult struct {
	Project      string // 辨識出的專案，None 表示不屬於任何專案，空字串表示無法辨識
	Items        []Found
	Omitted      []Found  // 適用但沒有供應正文
	Gaps         []string // 讀取缺口
	RulesMissing bool     // 有規則讀不到或無法判斷是否適用，高風險操作前須說明並確認

	stage                  ReadStage
	dataRoot               string
	known, partial, hidden int
	barred                 int      // 沒有要求追溯時，不能提供的封存、待確認與歷史內容。不論關鍵詞是否相符都計入
	free                   []string // Gaps 中不占額度的幾項，見 collect
	freeCaution            bool     // RulesMissing 只由不能提供的條目造成
	continued, cramped     bool     // 續讀，以及續讀時額度放不下
	left                   int      // 還沒供應的筆數
	first                  []Found  // 其中最優先的幾筆，供列出標題
	titles                 titlePage
}

// ReadMemory 依目前授權與本機最新內容取得記憶，不寫入記憶庫。
func ReadMemory(r ReadRequest) (_ *ReadResult, err error) {
	defer conceal(r.RuntimeRoot, &err)
	config, dataRoot, err := openLibrary(r.RuntimeRoot)
	if err != nil {
		return nil, err
	}
	access, err := openAccess(r.RuntimeRoot, config, r.Context.outside())
	if err != nil {
		return nil, err
	}
	viewer := access.viewer()
	if err := access.Check(Read, Resource{}); err != nil {
		return nil, err
	}
	budget := r.Budget
	if budget == 0 {
		budget = LookupBudget
		if r.Stage == Background {
			budget = BackgroundBudget
		}
	}
	terms := strings.Fields(strings.ToLower(strings.Join(r.Terms, " ")))
	result := &ReadResult{Project: viewer.Project, stage: r.Stage, dataRoot: dataRoot, continued: r.Continue != ""}
	if access.settings.Ephemeral == Isolated { // 其他等級不影響讀取，不占用額度
		result.Gaps = append(result.Gaps, access.Gaps...)
	}
	if r.Stage == Lookup && isTitleList(r.Continue) { // 以初載的條件重新收集，授權、適用範圍與排序因此都相同
		found, err := result.collect(ReadRequest{RuntimeRoot: r.RuntimeRoot, Domains: r.Domains}, access, nil)
		if err != nil {
			return nil, err
		}
		sortFound(found, Background)
		result.listTitles(found, r, budget)
		return result, nil
	}
	found, err := result.collect(r, access, terms)
	if err != nil {
		return nil, err
	}
	result.choose(found, r, terms, budget)
	return result, nil
}

// collect 讀取全部 Markdown，只留下已授權、適用且符合這次讀取時機的內容。
func (r *ReadResult) collect(q ReadRequest, access *Access, terms []string) ([]Found, error) {
	var all, found []Found
	withheld, otherDomain := 0, 0
	problem := func(name, reason string) {
		r.addGap(name, reason)
		r.RulesMissing = true
	}
	// 專案不明的內容可能屬於任何專案，有問題時也只計入筆數，不提檔案、標題與識別。
	// 範圍的種類不認得時，不論專案是否已知，都列出可以說的位置，使用者才找得到要修正的檔案。
	hidden := func(scope []string, fits int) bool { return fits == matchHidden && !unrecognized(scope) }
	readable := func(name string, scope []string) bool {
		return access.Check(Read, Resource{Path: filepath.FromSlash(name), Scope: scope}) == nil
	}
	viewer := access.viewer()
	hide := func() {
		withheld++
		r.RulesMissing = true
	}
	// 位置屬於隔離或其他專案的檔案，連損壞也不提。
	damaged := func(name, reason string) {
		scope := locate(name).Scope
		if readable(name, scope) && hidden(scope, match(scope, viewer, q.Domains)) {
			hide() // 不說出位置，仍計入筆數並警告
		} else if place, ok := access.tell(name, Entry{Scope: scope}, q.Domains); ok {
			problem(place, reason)
		}
	}

	topics := &indexTopics{runtimeRoot: q.RuntimeRoot}
	loadMarks := sync.OnceValues(func() (exclusions, error) { return loadExclusions(q.RuntimeRoot, r.dataRoot) }) // 要提供索引時才需要
	var marksErr error
	files, unreadable, blocked := markdownFiles(r.dataRoot)
	for _, name := range blocked {
		damaged(name, "連結指向記憶庫以外或不供讀取的位置，內容未提供")
	}
	if !slices.ContainsFunc(files, func(f markdown) bool { return f.name == "RULES.md" }) {
		problem("RULES.md", "找不到共同規則")
	}
	// 來源可能在後面的檔案，因此先切開每一個檔案，再逐筆決定能不能提供。每個檔案只讀取與解析一次。
	lists, broken := access.cut(files)
	unreadable = append(unreadable, broken...)
	if _, err := access.sourceLimits(Read); err != nil {
		return nil, err
	}
	for i, file := range files {
		name := file.name
		place, marked := placeOf(file), "" // marked 指出標記所在的條目
		faults := map[string]*faultCount{}
		for _, section := range lists[i] {
			if section.hidden { // 沒有種類與等級可以判斷，因此視為可能是必讀的紅燈。不論後面有什麼，每個檔案只列一次
				fits := matchNo
				for _, e := range maskedOwners(file, section.section) {
					if access.sees(StoredEntry{e, filepath.FromSlash(name)}) {
						fits = max(fits, match(ownerScope(e.Scope), viewer, nil))
					}
				}
				deep := place.deep()
				switch {
				case deep && !q.Deep || fits == matchNo:
					continue
				case fits == matchHidden:
					withheld++
				default:
					r.addGap(access.settings.known(name), "可能有必讀的紅燈教訓未提供，"+marked+maskedReason)
				}
				r.RulesMissing = r.RulesMissing || !deep
				continue
			}
			masked := hasPEM(section.raw) // 由標記之後的那一項一起說明
			if section.broken != intact {
				// 條目的範圍可知時不說出位置，但另一個註解可能屬於這個專案，因此仍列為缺口。專案不明時只計入筆數。
				known := section.owner(file)
				scope := known.Scope
				if at, ok := access.tell(name, known, q.Domains); masked {
				} else if access.sees(StoredEntry{known, filepath.FromSlash(name)}) && hidden(scope, match(scope, viewer, q.Domains)) {
					hide()
				} else if ok || section.scope != nil {
					if faults[at] == nil {
						faults[at] = &faultCount{}
					}
					faults[at][section.broken]++
					if section.dated {
						faults[at][datedCount]++
					}
				}
				continue
			}
			e, own := section.judged, section.own
			e.Scope = topics.scope(e) // 判定之後才加上這台電腦已知的限制，只會更嚴
			if !access.sees(StoredEntry{e, filepath.FromSlash(name)}) {
				continue
			}
			fits := match(e.Scope, viewer, q.Domains)
			if fits == matchNo {
				if !masked && e.Level == "red" && !e.deep() && q.Stage != Lookup {
					switch match(e.Scope, viewer, nil) {
					case matchNo:
					case matchHidden:
						withheld++
					default:
						otherDomain++
					}
				}
				continue
			}
			if q.Stage != Lookup && e.deep() && own.deep() && own.unclear != unclearStatus {
				continue // 只有查找會用到
			}
			if e.Kind == "history" {
				if topics.marks, marksErr = loadMarks(); topics.marks.retires(e) || marksErr != nil && isImportedIndex(e) {
					continue
				}
			}
			// 以上只判定原始條目，這裡決定最終的形式。之後的比對、缺口與輸出只使用 f。
			f := serve(e, name, fits, topics, access)
			f.local, f.stale = file.local(), place.deep()
			switch {
			case masked:
				if f.id != "" && (!f.deep() || q.Deep) {
					marked = "標記在條目 " + f.id + " 內，"
				}
			case hidden(e.Scope, fits) && own.unclear != "" && (own.unclear == unclearStatus || !own.deep()):
				hide()
				continue
			case own.unclear == unclearStatus:
				problem(access.settings.place(name), strings.TrimSuffix("條目的狀態無法辨識，未當成有效內容："+f.label(access), "："))
			case own.deep(): // 不是有效內容，種類與等級不影響現在的規則
			case own.unclear == unclearLevel && own.Level != "":
				problem(access.settings.place(name), "等級無法辨識，只能以所在的 red、orange 或 yellow 目錄判斷")
			case own.unclear == unclearLevel:
				problem(access.settings.place(name), "等級無法辨識，也不在 red、orange 或 yellow 目錄，可能是紅燈")
			case own.unclear == unclearKind:
				problem(access.settings.place(name), "種類無法辨識，也無法由位置判斷，可能是必要規則")
			}

			f.countHits(terms)
			all = append(all, f)
		}
		for _, at := range slices.Sorted(maps.Keys(faults)) {
			problem(at, faults[at].String())
		}
	}
	preferLocal(all, q)
	seen := map[string]int{}
	var secrets []Found
	barredRules := false
	for _, f := range all {
		// 紅燈必讀，即使本機限定的內容優先也不略過。查找須能追溯兩筆。
		if !f.wanted(q) || f.superseded && f.Level != "red" && q.Stage != Lookup {
			continue
		}
		if hasPEM(f.raw) { // 本機限定時仍要取代同主題的可同步內容，因此到這裡才略過
			continue
		}
		// 封存、待確認與歷史內容不是現在的規則。沒有要求追溯時由 choose 計入筆數，不說明細節。
		if required := !f.deep() && (f.Kind == "rule" || f.Level == "red" || f.Level == "orange"); !f.deep() || q.Deep {
			if f.barred != "" {
				if f.fits == matchHidden {
					withheld++
				} else {
					secrets = append(secrets, f)
				}
				barredRules = barredRules || required
				continue
			}
		}
		// 同一筆可能經連結或副本讀到兩次。
		key := f.ID + "\n" + f.Kind + f.Level + f.Status + f.Version()
		if i, ok := seen[key]; !ok {
			seen[key] = len(found)
			found = append(found, f)
		} else if found[i].stale && !f.stale {
			found[i] = f // 封存與歷史目錄內的副本或名稱不可取代日常內容
		}
	}
	before := len(r.Gaps)
	r.addSecretGaps(secrets, q.Stage)
	free := slices.Clone(r.Gaps[before:])
	for _, name := range unreadable {
		damaged(name, "無法讀取")
	}
	if marksErr != nil && q.Deep {
		r.addGap(exclusionFolder, "排除標記無法讀取，歷史索引都沒有提供")
	}
	if topics.damaged && q.Deep {
		r.addGap(importRecordFile, "匯入紀錄無法讀取，歷史索引只顯示來源與日期，也無法用主題查找")
	}
	if access.cache().unknown {
		r.addGap(importRecordFile, "匯入紀錄無法讀取，不能確認引用對話的內容屬於誰，沒有提供。請使用者檢查或由備份放回這個檔案")
	}
	if r.Project == "" {
		r.Gaps = append(r.Gaps, "無法辨識目前專案，未載入專案限定的記憶。可執行 munin project-show 確認歸屬")
	}
	if withheld > 0 {
		gap := plural(withheld, "因專案或適用範圍無法辨識而未提供")
		r.Gaps, free = append(r.Gaps, gap), append(free, gap)
	}
	if q.Stage != Background { // 這些說明與關鍵詞無關，不占相符內容的額度
		r.free, r.freeCaution = free, barredRules && !r.RulesMissing
	}
	r.RulesMissing = r.RulesMissing || barredRules
	if otherDomain > 0 {
		r.Gaps = append(r.Gaps, plural(otherDomain, "紅燈限定其他領域，工作涉及時以 --domain 重讀"))
	}
	return found, nil
}

// faultCount 是一個檔案內各種註解問題的數量，依 fault 編號。
type faultCount [faultKinds]int

func (n faultCount) String() string {
	var parts []string
	for kind, text := range []string{unparsed: "條目註解無法解析", misplaced: "條目註解不在二級標題的下一行",
		extraComment: "條目自己的註解正確，但標題或正文另有條目註解，無法分辨是範例還是另一筆",
		identified:   "內容含專案的正式識別（project:p- 開頭），無法確認是否屬於該專案"} {
		if n[kind] > 1 {
			text += fmt.Sprintf("（%d 段）", n[kind])
		}
		if n[kind] > 0 {
			parts = append(parts, text+"，內容未提供")
		}
	}
	if n[afterStray] > 0 {
		parts = append(parts, fmt.Sprintf("之後沒有註解的 %d 段內容可能屬於它，一併未提供", n[afterStray]))
	}
	text, hint := strings.Join(parts, "；"), ""
	if n[datedCount] > 0 {
		hint = datedHint
	}
	if n[unparsed]+n[misplaced]+n[extraComment] == 0 {
		return text + "。請使用者開啟檔案，只要記錄專案識別時，省略 project:，只寫 p- 開頭的部分。若是範例，專案識別改成 project:p-x。若是寫壞的條目，請修正註解" + hint
	}
	return text + "。請使用者開啟檔案，將註解移到所屬二級標題的下一行並修正格式。若是範例，請移除，或把其中的 < 與所有引號（含單引號與彎引號）改成 HTML 寫法，例如 &lt;、&quot;、&#39;，專案識別改成 project:p-x" + hint
}

// serve 決定一筆已授權、範圍相符的條目在這次對話中最終的形式：可以提供的完整條目，或不提供與固定的原因。
// 原始條目與換上標題後的完整條目都須通過憑證檢查，憑證可能由兩個欄位合起來才成立。
// 不提供時只留下可以列出的識別，以及決定優先順序與版本所需的欄位，因此之後無法比對或輸出其他文字。
// 判定只看原文，顯示用的識別、範圍與位置另存在 f，不改寫原文：先換掉識別再判定時，識別中的憑證會查不到。
func serve(e Entry, name string, fits int, topics *indexTopics, access *Access) Found {
	f := Found{Entry: e, Path: name, fits: fits}
	if e.ID != "" && !e.deep() {
		f.topic = StoredEntry{e, name}.topic()
	}
	if fits == matchHidden {
		f.barred = "因專案或適用範圍無法辨識而未提供"
	} else if f.barred = access.settings.withheld(StoredEntry{e, name}); f.barred == "" && isImportedIndex(e) {
		if f.Title = topics.title(e, access); f.Title != e.Title {
			f.barred = access.settings.withheld(StoredEntry{f.Entry, name})
		}
	}
	if f.barred != "" {
		f.Entry = Entry{ID: e.ID, Kind: e.Kind, Level: e.Level, Status: e.Status, Scope: e.Scope, past: e.past, unclear: e.unclear, raw: e.raw}
		if fits == matchHidden || explicitSecret(e.ID, "") != nil {
			f.ID = ""
		}
	}
	f.id, f.scope, f.place = access.settings.id(f.ID), access.settings.tags(e.Scope), access.settings.known(name)
	return f
}

// secretsShown 是合併的缺口最多列出的識別與檔案數，紅燈不限。
const secretsShown = 3

// addSecretGaps 列出含明確憑證的條目。初載逐筆列出。其他時機不論關鍵詞是否相符都會列出，因此合併，紅燈另列一項。
// 隔離時也列出檔名：這些已授權給目前對話，查找本來就會列出位置。
func (r *ReadResult) addSecretGaps(secrets []Found, stage ReadStage) {
	for _, red := range []bool{true, false} {
		var ids, files, versions []string
		var group []Found
		for _, f := range secrets {
			if red != (f.Level == "red" && !f.deep()) {
				continue
			}
			group = append(group, f)
			if v := f.ID + f.Version(); !slices.Contains(versions, v) { // 同一筆可能由多個名稱讀到
				versions = append(versions, v)
				if f.id != "" {
					ids = append(ids, f.id)
				}
			}
			if name := safeName(f.place); !slices.Contains(files, name) {
				files = append(files, name)
			}
		}
		note := ""
		if red {
			note = "必讀的紅燈教訓未提供，"
		}
		if stage == Background || len(versions) < 2 {
			for _, f := range group {
				r.addGap(f.place, note+f.barred)
			}
			continue
		}
		rest := ""
		if !red && len(ids) > secretsShown {
			ids, rest = ids[:secretsShown], "。移除後以相同命令重讀，會列出其餘條目"
		}
		where := strings.Join(files, "、")
		if !red && len(files) > secretsShown {
			where = fmt.Sprintf("%s 等 %d 個檔案", strings.Join(files[:secretsShown], "、"), len(files))
		}
		what := ""
		if len(ids) > 0 {
			what = "條目 " + strings.Join(ids, "、")
			if len(ids) < len(versions) {
				what += " 等"
			}
			what += "，"
		}
		r.Gaps = append(r.Gaps, fmt.Sprintf("%s：%s%s共 %d 筆有內容含明確的憑證，任何參數都不能放行，未提供。請告知使用者自行開啟檔案移除，不要代為開啟或轉述%s", where, note, what, len(versions), rest))
	}
}

func safeName(name string) string {
	if explicitSecret(name, "") != nil {
		return "（檔名疑似含憑證，未顯示）"
	}
	return name
}

func (r *ReadResult) addGap(name, reason string) {
	name = safeName(name)
	if gap := name + "：" + reason; !slices.Contains(r.Gaps, gap) {
		r.Gaps = append(r.Gaps, gap)
	}
}

// preferLocal 找出可同步與本機限定都有的同主題有效內容。本機限定者優先，見 docs/memory-reading.md。
// all 只含已授權的內容，因此讀不到的本機限定內容不影響結果。
func preferLocal(all []Found, q ReadRequest) {
	local := map[string][]int{}
	for i, f := range all {
		if f.local && f.topic != "" {
			local[f.topic] = append(local[f.topic], i)
		}
	}
	if len(local) == 0 {
		return
	}
	for i := range all {
		f := &all[i]
		if f.local || f.topic == "" {
			continue
		}
		for _, j := range local[f.topic] {
			winner := &all[j]
			f.superseded = true
			// 只有可同步的那筆符合這次讀取時，也要帶出優先的那筆。
			winner.hits, winner.inTitle = max(winner.hits, f.hits), winner.inTitle || f.inTitle
			winner.leads = winner.leads || f.wanted(q) && !f.contextual()
		}
	}
}

// choose 依優先順序放入額度內的內容。紅燈不受額度限制，也不節錄。
func (r *ReadResult) choose(found []Found, q ReadRequest, terms []string, budget int) {
	if q.Stage == Lookup { // 續讀沒有關鍵詞，同樣須經過這裡的深度限制
		best := 0
		for _, f := range found {
			if q.Deep || !f.deep() {
				best = max(best, f.hits)
			}
		}
		found = slices.DeleteFunc(found, func(f Found) bool {
			switch {
			case f.deep() && !q.Deep:
				if f.barred != "" {
					r.barred++
				} else if f.hits >= best {
					r.hidden++
				}
				return true
			case f.hits < best:
				r.partial++
				return true
			}
			return false
		})
	}
	found = slices.DeleteFunc(found, func(f Found) bool {
		known := slices.ContainsFunc(q.Known, func(v string) bool { return len(v) >= 8 && strings.HasPrefix(f.Version(), v) })
		if known {
			r.known++
		}
		return known
	})
	sortFound(found, q.Stage)

	if q.Continue != "" {
		found = found[:min(1, len(found))] // 同一版本就是同一份內容
	}

	// 優先順序見 docs/memory-reading.md。所有規則都試過全文之後才節錄，片段不擠掉放得下的規則，因此規則再排一次。
	order := make([]int, 0, len(found))
	lead := func(f Found, kind string) bool { return q.Stage == Background && f.Kind == kind && f.Level != "red" }
	var rules []int
	for i, f := range found {
		if !lead(f, "rule") {
			order, rules = append(order, rules...), nil
		} else {
			rules = append(rules, i)
		}
		order = append(order, i)
	}
	order = append(order, rules...)
	tried := make([]bool, len(found))

	counted := slices.DeleteFunc(slices.Clone(r.Gaps), func(gap string) bool { return slices.Contains(r.free, gap) })
	// 項目以換行結尾，估算值可以逐筆相加，不必每次重算全文。
	used, red, from := 0, 0, 0
	kinds := map[string]bool{}
	titles := newTitles(found, q.Stage == Background)
	r.titles.version = titles.version
	taken := make([]bool, len(found))
	for _, i := range order {
		if taken[i] {
			continue
		}
		f := found[i]
		for ; taken[from]; from++ {
		}
		trial := *r
		trial.left = len(found) - len(r.Items) - 1
		trial.Items = append(r.Items, f)
		trial.first = nil
		for n := from; n < len(found) && len(trial.first) < titlesShown; n++ {
			if n != i && !taken[n] {
				trial.first = append(trial.first, found[n])
			}
		}
		trial.titles.rules = len(trial.first) > 0 && trial.first[0].Kind == "rule" // 規則排在最前
		bare := trial                                                              // 不占額度的說明不計入，初載時沒有這種說明
		bare.Gaps, bare.RulesMissing, bare.barred = counted, r.RulesMissing && !r.freeCaution, 0
		frame := EstimateTokens(bare.header() + bare.notes())
		least := frame
		if q.Stage == Background {
			least = titles.frame(bare, f)
			if frame = max(frame, least); !lead(f, "rule") {
				frame = least
			}
		}
		cost := func(f Found) int { return EstimateTokens("\n" + r.describe(f)) }
		fits := func(frame int) func(Found) bool {
			return func(f Found) bool { return used+frame+cost(f) <= budget }
		}

		titleOnly := q.Stage == Background && f.contextual()
		ok := f.Level == "red" || !titleOnly && q.Offset == 0 && fits(least)(f)
		// 每種內容只節錄第一筆，不以片段湊滿額度。規則的片段先試著留下前幾個標題的位置。
		if !ok && !titleOnly && (q.Stage != Background && len(kinds) == 0 ||
			q.Stage == Background && !kinds[f.Kind] && (lead(f, "rule") && tried[i] || f.Kind == "preference")) {
			for _, room := range slices.Compact([]int{frame, least}) {
				if part, enough := f.excerpt(q, terms, fits(room)); enough {
					f, ok = part, true
					break
				}
			}
		}
		tried[i] = true
		if ok {
			trial.Items[len(trial.Items)-1] = f
			*r = trial
			found[i], taken[i] = f, true
			used += cost(f)
			titles.total -= titles.cost(f)
			if f.Level != "red" {
				kinds[f.Kind] = true
			} else {
				red += cost(f)
			}
		} else if q.Stage == Lookup { // 依相關程度排序，後面較短的不拿來湊滿額度
			break
		}
	}
	var skipped []Found
	r.Items = nil
	for i, f := range found {
		if taken[i] {
			r.Items = append(r.Items, f)
		} else {
			skipped = append(skipped, f)
		}
	}
	if q.Continue != "" {
		// 沒有供應時由 header 說明是額度不足，還是已讀到結尾
		r.cramped = len(skipped) > 0 && q.Offset < utf8.RuneCountInString(skipped[0].Body)
		skipped = nil
	}
	r.Omitted, r.left, r.first = skipped, len(skipped), skipped[:min(titlesShown, len(skipped))]
	if q.Stage == Background {
		titles.show(r, used, red, budget)
	}
}

const (
	matchNo      = iota
	matchHidden  // 專案或寫法無法辨識，可能屬於別的專案，不提供
	matchUnknown // 只缺領域、平台、帳號或環境，可標明範圍後提供
	matchYes
)

// unrecognized 表示範圍含無法辨識的種類，可能是寫錯的專案限制。只看寫法，不受其他範圍適不適用影響。
// 讀取、相關候選、調整範圍與匯入列出的缺口都以此為準。
func unrecognized(scope []string) bool {
	return slices.ContainsFunc(scope, func(tag string) bool {
		kind, _ := splitTag(tag)
		return kind != "global" && kind != "domain" && !slices.Contains(limitKinds, kind)
	})
}

// match 判斷 scope 是否適用，須全部符合。
func match(scope []string, c Context, domains []string) int {
	if unrecognized(scope) {
		return matchHidden
	}
	result := matchYes
	for _, tag := range scope {
		kind, id := splitTag(tag)
		one := matchHidden
		for _, d := range c.dimensions() {
			if d.kind != kind {
				continue
			}
			switch _, current := splitTag(kind + ":" + d.id); {
			case current != "" && current != id:
				one = matchNo
			case current != "":
				one = matchYes
			case kind != "project":
				one = matchUnknown
			}
		}
		switch {
		case kind == "global":
			one = matchYes
		case kind == "domain" && len(domains) == 0:
			one = matchUnknown
		case kind == "domain":
			one = matchNo
			if slices.ContainsFunc(domains, func(d string) bool { return foldTag(d) == id }) {
				one = matchYes
			}
		}
		result = min(result, one)
	}
	return result
}

// ownerScope 只留下專案與無法辨識的範圍，用來核對能否告知檔案位置。其他範圍不構成授權，計入時會透露標記之後的內容。
func ownerScope(scope []string) []string {
	return slices.DeleteFunc(slices.Clone(scope), func(tag string) bool {
		kind, _ := splitTag(tag)
		return kind != "project" && !unrecognized([]string{tag})
	})
}

// name 是列出這筆時使用的文字。
func (f Found) name() string { return cmp.Or(f.Title, f.place) }

// sortFound 依這次讀取的優先順序排列，同等優先時先看較新的。
func sortFound(found []Found, stage ReadStage) {
	slices.SortStableFunc(found, func(a, b Found) int {
		return cmp.Or(slices.Compare(a.rank(stage), b.rank(stage)), cmp.Compare(b.date(), a.date()))
	})
}

func foldTag(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

// locate 由位置決定手寫內容的種類、等級與範圍，分類見核准需求 M1。
func locate(name string) Entry {
	e := Entry{Scope: []string{"global"}, Status: "active"}
	parts := strings.Split(strings.ToLower(name), "/")
	if parts[0] == "private" {
		parts = parts[1:]
	}
	if len(parts) == 0 {
		return e
	}
	switch parts[0] {
	case "memory.md":
		e.Kind = "index"
	case "user.md":
		e.Kind = "profile"
	case "preferences.md", "preferences":
		e.Kind = "preference"
	case "rules.md":
		e.Kind = "rule"
	case "decisions":
		e.Kind = "decision"
	case "lessons":
		e.Kind = "lesson"
		if len(parts) > 2 && levelNamesZH[parts[1]] != "" {
			e.Level = parts[1]
		}
	case "project-overviews":
		e.Kind = "overview"
		e.Scope = []string{scopeProject + strings.TrimSuffix(parts[len(parts)-1], ".md")}
	case "daily", "history":
		e.Kind = parts[0]
	case "archive":
		e.Status = "archived"
	}
	return e
}

// handwritten 將手寫段落分成標題與正文，沒有標題時標題為空字串。
func handwritten(raw string) (depth int, title, body string) {
	body = strings.Trim(toLF(strings.TrimPrefix(raw, "\ufeff")), blank)
	first, rest, _ := strings.Cut(body, "\n")
	heading := strings.TrimLeft(first, "#")
	depth = len(first) - len(heading)
	if (depth == 1 || depth == 2) && (heading == "" || strings.ContainsAny(heading[:1], blank)) {
		return depth, strings.TrimSpace(heading), strings.Trim(rest, blank)
	}
	return 0, "", body
}

// label 是缺口指出這一筆的文字。歷史內容的標題只在追溯時提供，因此只列識別。
// 設有隔離對象時標題與識別都可能含有它，因此只列 Munin 產生的識別，與 AccessSettings.place 相同。
func (f Found) label(a *Access) string {
	if a.settings.isolates() {
		return formalID.FindString(f.id)
	}
	if f.Kind == "history" || f.past {
		return f.id
	}
	return cmp.Or(f.Title, f.id)
}

// wanted 判斷內容是否屬於這次讀取時機。
func (f Found) wanted(q ReadRequest) bool {
	red := f.Level == "red"
	switch {
	case q.Continue != "":
		return strings.HasPrefix(f.Version(), q.Continue)
	case q.Stage == Lookup:
		return f.hits > 0 || f.barred != "" // 不能提供的不論是否相符都列出，否則可以由此確認猜測的內容
	case f.deep():
		return false
	case f.leads:
		return true
	case q.Stage == BeforeAction:
		return red || f.Level == "orange" || f.Kind == "rule" && (f.hits > 0 || f.barred != "")
	}
	return red || slices.Contains([]string{"rule", "overview", "preference", "profile", "index"}, f.Kind) && !f.isDefaultIndex()
}

// contextual 是無法確認是否相關的背景，初載只列標題：preferences/ 內沒有限定範圍的情境偏好，
// 以及缺少領域、平台、帳號或環境而無法判斷的內容。規則與紅燈漏掉會有風險，仍標明範圍後提供。
func (f Found) contextual() bool {
	if f.Level == "red" || f.Kind == "rule" || f.leads {
		return false
	}
	return f.fits == matchUnknown || f.Kind == "preference" && strings.HasPrefix(strings.ToLower(strings.TrimPrefix(f.Path, "private/")), "preferences/") &&
		!slices.ContainsFunc(f.Scope, func(tag string) bool { kind, _ := splitTag(tag); return kind != "global" })
}

var backgroundOrder = []string{"rule", "overview", "preference", "profile", "index"}
var lookupOrder = []string{"lesson", "decision", "rule", "preference", "overview", "profile", "", "index", "daily", "history"}

// rank 越小越優先。紅燈永遠最先，範圍較小的先於共用內容。
func (f Found) rank(stage ReadStage) []int {
	is := func(first bool) int {
		if first {
			return 0
		}
		return 1
	}
	general := 2
	if f.local {
		general = 1
	}
	if projectOf(f.Entry) != "" {
		general = 0
	}
	switch stage {
	case Lookup:
		return []int{is(f.Level == "red"), is(f.inTitle), is(!f.deep()), slices.Index(lookupOrder, f.Kind), is(!f.superseded)}
	case BeforeAction:
		return []int{is(f.Level == "red"), -f.hits, general, is(!f.superseded)}
	}
	return []int{is(f.Level == "red"), slices.Index(backgroundOrder, f.Kind), is(!f.contextual()), is(f.fits == matchYes), general, is(!f.superseded)}
}

var datePattern = regexp.MustCompile(`\d{4}-\d{2}-\d{2}`)

func (f Found) date() string {
	return datePattern.FindString(f.Time + " " + strings.Join(f.Sources, " ") + " " + f.Path)
}

func (f *Found) countHits(terms []string) {
	if f.barred != "" {
		return
	}
	title := strings.ToLower(f.Title + " " + f.ID)
	text := strings.ToLower(strings.Join([]string{title, f.Body, f.Reason, strings.Join(f.Exceptions, " "),
		strings.Join(f.Sources, " "), strings.Join(f.Scope, " "), f.Path}, "\n"))
	for _, term := range terms {
		if termIndex(text, term) >= 0 {
			f.hits++
			f.inTitle = f.inTitle || termIndex(title, term) >= 0
		}
	}
}

// termIndex 直接比對文字，中文短詞不需斷詞。兩個字元以內的英數詞須為完整詞，避免 ai 命中 email。
func termIndex(text, term string) int {
	word := len(term) <= 2 && isWord(term[0]) && isWord(term[len(term)-1])
	for from := 0; ; {
		i := strings.Index(text[from:], term)
		if i < 0 {
			return -1
		}
		i += from
		end := i + len(term)
		if !word || (i == 0 || !isWord(text[i-1])) && (end == len(text) || !isWord(text[end])) {
			return i
		}
		from = end
	}
}

func isWord(b byte) bool { return 'a' <= b && b <= 'z' || '0' <= b && b <= '9' }

// markdown 是記憶庫內的一個檔案。real 是解開連結後的位置，兩者都相對於記憶庫。
type markdown struct {
	name, real string
	info       fs.FileInfo
	aliases    []markdown // 同一個實際檔案的所有名稱（含硬連結與自己），依列舉的順序。沒有其他名稱時可以為 nil
}

// names 是同一個實際檔案的所有名稱，至少有自己。
func (f markdown) names() []markdown {
	if len(f.aliases) == 0 {
		return []markdown{f}
	}
	return f.aliases
}

// linked 表示有名稱是檔案的符號連結，移除檔案會讓它失效。
func (f markdown) linked(dataRoot string) bool {
	return slices.ContainsFunc(f.names(), func(a markdown) bool {
		info, err := os.Lstat(filepath.Join(dataRoot, filepath.FromSlash(a.name)))
		return err != nil || !info.Mode().IsRegular()
	})
}

// local 表示檔案名稱或實際位置在 private/ 內。
func (f markdown) local() bool { return namedPrivate(f.name) || namedPrivate(f.real) }

// markdownFiles 列出記憶庫內的 Markdown，只跟隨仍指向可讀位置的連結。
// 略過 neverRead 的位置。unreadable 無法讀取，blocked 是指向其他位置的連結。
func markdownFiles(root string) (files []markdown, unreadable, blocked []string) {
	realRoot := realPath(root)
	var walk func(at markdown, parents []string)
	walk = func(at markdown, parents []string) {
		full := filepath.Join(root, filepath.FromSlash(at.name))
		entries, err := os.ReadDir(full)
		if err != nil {
			unreadable = append(unreadable, at.name)
			return
		}
		parents = append(slices.Clone(parents), at.real)
		for _, entry := range entries {
			f := markdown{name: path.Join(at.name, entry.Name()), real: path.Join(at.real, entry.Name())}
			if neverRead(f.name) {
				continue
			}
			isMarkdown := strings.EqualFold(path.Ext(f.name), ".md")
			info, err := os.Stat(filepath.Join(full, entry.Name()))
			linked := entry.Type()&fs.ModeSymlink != 0
			switch {
			case err != nil && (linked || isMarkdown):
				unreadable = append(unreadable, f.name)
				continue
			case err != nil || !info.IsDir() && !(isMarkdown && info.Mode().IsRegular()):
				continue
			case entry.Type()&fs.ModeIrregular != 0 && info.IsDir(): // Windows 目錄連接點無法解開核對
				blocked = append(blocked, f.name)
				continue
			case linked:
				real, ok := insideLibrary(realRoot, filepath.Join(full, entry.Name()))
				if f.real = real; !ok {
					blocked = append(blocked, f.name)
					continue
				}
			}
			if f.info = info; !info.IsDir() {
				files = append(files, f)
			} else if f.real != "." && !slices.Contains(parents, f.real) { // 略過繞回上層的連結
				walk(f, parents)
			}
		}
	}
	walk(markdown{}, nil)
	same := map[[2]int64][]markdown{} // 同一個檔案的修改時間與大小必定相同，只需在其中比對
	key := func(f markdown) [2]int64 { return [2]int64{f.info.ModTime().UnixNano(), f.info.Size()} }
	for _, f := range files {
		same[key(f)] = append(same[key(f)], f)
	}
	for i, f := range files {
		files[i].aliases = sameFile(same[key(f)], f.info)
	}
	sawFiles(root, realRoot, files)
	AfterListing(root)
	return files, unreadable, blocked
}

func sameFile(files []markdown, info fs.FileInfo) (same []markdown) {
	for _, f := range files {
		if os.SameFile(f.info, info) {
			same = append(same, f)
		}
	}
	return same
}

// neverRead 是讀寫都不當成記憶的位置：點開頭的項目與可攜需求 environment/。rel 相對於記憶庫，以 / 分隔。
func neverRead(rel string) bool {
	return topFolder(rel) == "environment" || slices.ContainsFunc(strings.Split(rel, "/"), func(part string) bool { return part != "." && strings.HasPrefix(part, ".") })
}

// insideLibrary 解開連結，回傳實際位置相對於記憶庫的路徑，以 / 分隔。
// 無法解開、在記憶庫以外或不供讀取時 ok 為 false。realRoot 須已解開連結。
func insideLibrary(realRoot, path string) (rel string, ok bool) {
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", false
	}
	return locationIn(realRoot, target)
}

// locationIn 與 insideLibrary 相同，兩個路徑都須已解開連結。
func locationIn(realRoot, target string) (rel string, ok bool) {
	rel, err := filepath.Rel(realRoot, target)
	if err != nil {
		return "", false
	}
	rel = filepath.ToSlash(rel)
	return rel, filepath.IsLocal(filepath.FromSlash(rel)) && !neverRead(rel)
}
