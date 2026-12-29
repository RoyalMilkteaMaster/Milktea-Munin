package memory

import (
	"cmp"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// 一筆內容受到的限制，是它自己的加上每個來源的，一路傳到底。
// 這裡只看條目，不依賴 Git，保存、讀取與同步都能使用。

// limit 由寬到嚴。
type limit int

const (
	unlimited limit = iota
	localOnly       // 只能留在這台電腦
	forbidden       // 授權不允許，也不能說出位置
)

// origin 是可以被引用的一筆內容，以及它自己的限制，尚未加上來源的。
type origin struct {
	path, id string
	place    string // 在哪裡看到，只用來記錄
	sources  []string
	mentions []string // 文字提到的本機限定內容，只用來記錄
	owners   []string // 授權不允許的範圍，由 owners 取得
	local    bool     // 只能留在這台電腦
	project  string   // 它是這個專案的本機限定概覽
	link     bool     // 它是經連結到達的位置，sources 是在同一個版本解到底的實際位置；失效時沒有 sources，local 為真
	outside  bool     // 同上，而且連結指向記憶庫以外，只用來說明原因
}

func (o origin) own() limit {
	switch {
	case len(o.owners) > 0, o.place == lost, o.place == guard: // 原本的限制不明，以最嚴的為準
		return forbidden
	case o.local:
		return localOnly
	}
	return unlimited
}

// names 是引用它的識別與檔案，已由 plainSource 整理。
func (o origin) names() (list []string) {
	for _, name := range []string{plainSource(o.path), plainSource(o.id)} {
		if name != "" {
			list = append(list, name)
		}
	}
	return list
}

// origins 是受限的識別與檔案，都已由 plainSource 整理。零值表示沒有任何限制。
type origins struct {
	limits  map[string]limit
	direct  map[string]limit // 同上，但不計經連結到達的位置；連結的實際位置只看這一份
	outside map[string]bool  // 指向記憶庫以外的連結
	staged  map[string]bool  // 其中在 Git 的暫存區也是這樣的；改了工作檔的連結還要更新暫存區
	stored  map[string]bool  // 其中在 Git 的提交（任何 ref、stash 或歷史）也是這樣的；那個版本改不掉，仍然算數
	longest int
}

// leaves 表示這些來源直接寫到了指向記憶庫以外的連結，staged 與 stored 表示其中有 Git 的暫存區或提交裡的版本。
func (o origins) leaves(sources []string) (outside, staged, stored bool) {
	for _, source := range sources {
		for name := range phrases(source, o.longest) {
			outside, staged, stored = outside || o.outside[name], staged || o.staged[name], stored || o.stored[name]
		}
	}
	return outside, staged, stored
}

// seenBy 是一筆內容查詢它的來源時用的限制。連結已經在自己的版本解到底，實際位置在那個版本一定不是連結，
// 所以只看那個位置的內容；否則同一個路徑在別的版本改成連結時，兩個不曾同時存在的版本會被接在一起。
func (o origins) seenBy(one origin) map[string]limit {
	if one.link {
		return o.direct
	}
	return o.limits
}

// owners 是條目自己的範圍，以及來源直接寫出的專案、帳號、AI 與環境中，授權不允許的。
func (a *Access) owners(op Operation, e Entry) []string {
	if len(a.settings.Limits) == 0 {
		return nil
	}
	scope := slices.Clone(e.Scope)
	for _, source := range e.Sources {
		scope = append(scope, sourceOwners(source)...)
	}
	return a.limited(op, scope)
}

// limited 留下授權不允許的範圍。Sync 與 Read 只需要可讀，Write 需要可寫。
func (a *Access) limited(op Operation, scope []string) (list []string) {
	need := ReadOnly
	if op == Write {
		need = ReadWrite
	}
	for _, tag := range scope {
		if a.scopeLevel([]string{tag}) < need {
			list = append(list, foldTag(tag))
		}
	}
	return list
}

// cited 是一次載入的記憶庫中可以被引用的每一段，以及由它們算出的來源限制。同一次操作的各份 Access 共用。
type cited struct {
	pieces []StoredEntry // 由 citable 列出，nil 表示還沒有讀取
	traced map[Operation]origins
	owned  map[Operation]map[string]bool // 來源的文字是否直接寫出受限的對象，同一個來源只算一次
}

// citable 列出一個檔案可以被引用的每一段與已知的範圍，不論內容能不能提供。檔案本身也算一段，讀不到內容時只有它。
func citable(file markdown, list []judgedPiece) []StoredEntry {
	found := []StoredEntry{{Entry{Scope: placeOf(file).Scope}, file.name}}
	for _, p := range list {
		switch {
		case p.hidden:
			for _, e := range maskedOwners(file, p.section) {
				found = append(found, StoredEntry{e, file.name})
			}
		case p.broken != intact:
			e := Entry{Scope: p.ownScope(file)}
			if own := p.known(); own != nil {
				e.ID, e.Sources, e.Scope = own.ID, own.Sources, slices.Concat(e.Scope, own.Scope)
			}
			found = append(found, StoredEntry{e, file.name})
		default:
			found = append(found, StoredEntry{p.judged, file.name})
		}
	}
	return found
}

// cut 讀取並切開每一個檔案，讀不到的列在 unreadable。有對象受限時留下可以被引用的每一段，供 sourceLimits 使用。
func (a *Access) cut(files []markdown) (lists [][]judgedPiece, unreadable []string) {
	lists = make([][]judgedPiece, len(files))
	for i, file := range files {
		data, err := readRegular(filepath.Join(a.dataRoot, filepath.FromSlash(file.name)))
		if err != nil || !utf8.Valid(data) {
			unreadable = append(unreadable, file.name)
		} else {
			lists[i] = pieces(file, data)
		}
		if len(a.settings.Limits) > 0 {
			a.cited.pieces = append(a.cited.pieces, citable(file, lists[i])...)
		}
	}
	return lists, unreadable
}

// ownedBy 表示任一個來源直接寫出了授權不允許 op 的對象，見 owners。
func (a *Access) ownedBy(op Operation, sources []string) bool {
	return slices.ContainsFunc(sources, func(source string) bool {
		owned, done := a.cited.owned[op][source]
		if !done {
			owned = len(a.owners(op, Entry{Sources: []string{source}})) > 0
			a.cited.owned[op][source] = owned
		}
		return owned
	})
}

// restricts 表示有任何對象的授權不允許 op。
func (a *Access) restricts(op Operation) bool {
	return len(a.limited(op, slices.Collect(maps.Keys(a.settings.Limits)))) > 0
}

// sourceLimits 是 op 時記憶庫中每個識別與檔案受到的限制，與同步用同一個 traceOrigins 計算，每次載入只算一次。
// 沒有對象的授權不允許 op 時不讀取也不計算。同步記下、現在已經找不到的受限來源仍然算數。
func (a *Access) sourceLimits(op Operation) (origins, error) {
	if !a.restricts(op) {
		return origins{}, nil
	}
	if found, done := a.cited.traced[op]; done {
		return found, nil
	}
	if a.cited.owned == nil {
		a.cited.traced, a.cited.owned = map[Operation]origins{}, map[Operation]map[string]bool{}
	}
	a.cited.owned[op] = map[string]bool{}
	if a.cited.pieces == nil { // 沒有載入條目的命令，例如 project-show。有檔案讀不到時仍可使用，與讀取相同
		files, _, _ := markdownFiles(a.dataRoot)
		a.cut(files)
	}
	records, err := readLimits(a.runtimeRoot)
	if err != nil {
		return origins{}, fmt.Errorf("本機狀態目錄的 %s 無法讀取，不能確認哪些內容的來源受限，未提供也未變更任何資料。請使用者檢查或由備份放回這個檔案", limitsFile)
	}
	topics := &indexTopics{runtimeRoot: a.runtimeRoot, strict: true}
	var seen []origin
	here := map[string]bool{}
	for _, e := range a.cited.pieces {
		e.Scope = topics.scope(e.Entry)
		one := origin{path: e.Path, id: e.ID, sources: e.Sources, owners: a.limited(op, e.Scope)}
		if a.ownedBy(op, e.Sources) {
			one.owners = append(one.owners, e.Sources...)
		}
		seen = append(seen, one)
		if len(records) > 0 {
			for _, name := range one.names() {
				here[name] = true
			}
		}
	}
	for _, r := range records {
		switch {
		case r.Place == guard || r.Place == released: // 保護只用來決定能不能離開這台電腦
		case !here[cmp.Or(r.ID, r.Path)]:
			seen = append(seen, r.origin(a.limited(op, r.Owners)))
		case r.ID != "": // 現在仍看得到的以現在的範圍為準，當時所在的檔案仍視為含有它
			seen = append(seen, origin{path: r.Path, sources: []string{r.ID}})
		}
	}
	var found origins
	if slices.ContainsFunc(seen, func(one origin) bool { return one.own() == forbidden }) {
		found = traceOrigins(seen)
	}
	a.cited.traced[op] = found
	return found, nil
}

// checkCited 核對一筆內容的來源，與同步不送出的判定相同：來源直接寫出受限的對象，或引用的內容受限，不論轉了幾手。
func (a *Access) checkCited(op Operation, e Entry) error {
	limits, err := a.sourceLimits(op)
	if err != nil {
		return err
	}
	if limits.of(e.Sources) == forbidden || a.restricts(op) && a.ownedBy(op, e.Sources) {
		return errSource
	}
	return nil
}

var errSource = &Restricted{"內容來源的授權不允許這項操作"}

// sees 表示這次對話可以讀取這一筆：它自己的範圍與每一個來源都允許。
func (a *Access) sees(e StoredEntry) bool {
	return a.Check(Read, Resource{Path: e.Path, Scope: e.Scope}) == nil && a.checkCited(Read, e.Entry) == nil
}

// traceOrigins 沿著來源把限制傳到底，不限層數，互相引用也會結束。seen 須包含這台看得到的全部內容，含 private/。
func traceOrigins(seen []origin) origins {
	known, outside, staged, stored, longest := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}, 0
	names := make([][]string, len(seen))
	for i, one := range seen {
		names[i] = one.names()
		for _, name := range names[i] {
			known[name], longest = true, max(longest, len(name))
			outside[name] = outside[name] || one.outside
			index := !strings.HasPrefix(one.place, "refs/") && path.Base(one.place) == "index" // 見 repository.statesIn
			staged[name] = staged[name] || one.outside && index
			stored[name] = stored[name] || one.outside && one.place != "" && !index
		}
	}
	found, direct := map[string]limit{}, map[string]limit{}
	cited := make([][]string, len(seen))
	for i, one := range seen {
		for _, source := range one.sources {
			for name := range phrases(source, longest) {
				if known[name] {
					cited[i] = append(cited[i], name)
				}
			}
		}
	}
	for again := true; again; { // 限制只會變嚴，因此一定會停
		again = false
		for i, one := range seen {
			level, from := one.own(), origins{limits: found, direct: direct}.seenBy(one)
			for _, name := range cited[i] {
				level = max(level, from[name])
			}
			for _, name := range names[i] {
				if level > found[name] {
					found[name], again = level, true
				}
				if !one.link && level > direct[name] {
					direct[name], again = level, true
				}
			}
		}
	}
	return origins{found, direct, outside, staged, stored, longest}
}

// of 是這些來源加起來的限制。
func (o origins) of(sources []string) (level limit) {
	if len(o.limits) == 0 {
		return unlimited
	}
	for _, source := range sources {
		for name := range phrases(source, o.longest) {
			level = max(level, o.limits[name])
		}
	}
	return level
}

// plainSource 讓同一個識別或位置的不同寫法相同：全形、大小寫、反斜線與重複的斜線。
func plainSource(text string) string {
	return plainReference(strings.TrimSpace(normalizeWidth(text)))
}

var parentStep = regexp.MustCompile(`[^/\s:]+/\.\./`)

// searchable 整理一段正文，其中的路徑另有一份解開 ./ 與 ../，供尋找識別與檔案。
func searchable(text string) string {
	text = plainSource(text)
	if !strings.Contains(text, "/.") {
		return text
	}
	tidy := text
	for before := ""; before != tidy; {
		before = tidy
		tidy = parentStep.ReplaceAllString(strings.ReplaceAll(tidy, "/./", "/"), "")
	}
	if tidy != text {
		text += "\n" + tidy
	}
	return text
}

// sourceForms 是一個來源整理後的文字。另有一份解開 ./、../ 與結尾的斜線，原本的也保留，因為無法得知路徑到哪裡為止。
func sourceForms(source string) []string {
	text := plainSource(source)
	kind, target, found := strings.Cut(text, ":")
	if !found {
		kind, target = "", text
	}
	target, _, _ = strings.Cut(target, "#")
	return []string{text, kind + ":" + path.Clean(strings.TrimSpace(target))}
}

// phrases 列出來源中可能是識別或檔案的每一段文字，前後都不是英數字、- 或 _，長度不超過 longest。
func phrases(source string, longest int) func(yield func(string) bool) {
	return func(yield func(string) bool) {
		word := func(c byte) bool {
			return c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_'
		}
		for _, text := range sourceForms(source) {
			for start := range text {
				if start > 0 && word(text[start-1]) {
					continue
				}
				for end := start + 1; end <= min(len(text), start+longest); end++ {
					if (end == len(text) || !word(text[end])) && !yield(text[start:end]) {
						return
					}
				}
			}
		}
	}
}

var (
	projectMention = regexp.MustCompile(`p-[0-9a-f]{16}`)
	ownerMention   = regexp.MustCompile(`\b(` + strings.Join(limitKinds, "|") + `)\s*:\s*`)
)

// mentionedProjects 是文字中出現的專案識別，寫成範圍標籤。
func mentionedProjects(text string) (tags []string) {
	for _, id := range projectMention.FindAllString(strings.ToLower(text), -1) {
		tags = append(tags, scopeProject+id)
	}
	return tags
}

// sourceOwners 列出一個來源可能屬於的對象，寫成範圍標籤，供 scopeLevel 以相同的規則核對。
// 識別本身可以含 /，無法得知到哪裡為止，因此每個可能的結尾都列入，寧可多擋。
func sourceOwners(source string) (tags []string) {
	for _, text := range append(sourceForms(source), foldTag(source)) {
		tags = append(tags, mentionedProjects(text)...)
		if platform, _ := splitTag(text); platform != "" { // 對話的來源也會以平台為類型，例如 codex:<對話識別>
			tags = append(tags, "ai:"+platform)
		}
		for _, at := range ownerMention.FindAllStringSubmatchIndex(text, -1) {
			kind, id := text[at[2]:at[3]], text[at[1]:]
			tags = append(tags, kind+":"+id)
			for i, c := range id {
				if !unicode.IsLetter(c) && !unicode.IsDigit(c) && !strings.ContainsRune("-_.@", c) {
					tags = append(tags, kind+":"+id[:i])
				}
			}
		}
	}
	return tags
}
