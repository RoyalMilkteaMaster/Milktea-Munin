package memory

import (
	"cmp"
	"errors"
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

// 一筆內容能不能提供、寫入、送出與接收，都由下面四個方法決定，本機與同步沒有各自的版本：
// owners 是它自己的部分，basis 是它依據哪些內容，asSource 是它被引用時的樣子，traceOrigins 再把限制沿著依據傳到底。
// 兩邊只差看得到哪些內容：同步另看 Git 與 private/ 的保護，見 syncRun.trace；讀取與寫入看工作目錄與同步留下的紀錄，見 sourceLimits。

// owners 是一筆內容的範圍與它的來源直接寫出的對象中，授權不允許的，沒有時為空。引用的對象是專案、帳號、AI 與環境，
// 以及對話與其他匯入項目在匯入紀錄中的歸屬。匯入的歷史索引只有來源與日期，它自己的對話另依 indexTopics.scope 與
// indexTopics.title 決定能不能提供與顯示主題，所以判定索引自己時不計；別的內容引用它時照常計入，見 asSource。
func (a *Access) owners(op Operation, e Entry) []string { return a.ownersOf(op, e, isImportedIndex(e)) }

func (a *Access) ownersOf(op Operation, e Entry, index bool) []string {
	if !a.restricts(op) {
		return nil
	}
	return append(a.limited(op, a.topics().scope(e)), a.namedBy(op, e, index)...)
}

// namedBy 是 owners 中由來源而來的部分。
func (a *Access) namedBy(op Operation, e Entry, index bool) (list []string) {
	for _, source := range e.Sources {
		if !index || !isChat(source) {
			list = append(list, a.named(op, source)...)
		}
	}
	return list
}

// asSource 是一筆內容被引用時的樣子，呼叫端另外填寫位置。
func (a *Access) asSource(op Operation, e Entry) origin {
	return origin{id: e.ID, sources: a.basis(e), owners: a.ownersOf(op, e, false)}
}

// basis 是一筆內容依據的來源。Munin 寫入的每日摘要另外依據那個專案的概覽，它的來源沒有寫出來。
func (a *Access) basis(e Entry) []string {
	id := projectOf(e)
	if e.Kind != "daily" || e.Sum == "" || id == "" {
		return e.Sources
	}
	// 概覽一般在這裡。已經刪除而只剩同步的紀錄時也由位置認得，其中包含不在 private/ 的同一個位置，見 phrases。
	return slices.Concat(e.Sources, []string{"private/project-overviews/" + id + ".md"}, a.cache().overviews[id])
}

// noteOverview 記下專案概覽的識別與檔案，供 basis 使用。列舉內容的一方在計算來源以前呼叫。
func (a *Access) noteOverview(path string, e Entry) {
	if id := projectOf(e); e.Kind == "overview" && id != "" {
		if a.cache().overviews == nil {
			a.cache().overviews = map[string][]string{}
		}
		for _, name := range (origin{path: path, id: e.ID}).names() {
			if !slices.Contains(a.cache().overviews[id], name) {
				a.cache().overviews[id] = append(a.cache().overviews[id], name)
			}
		}
	}
}

// 同步的紀錄在 owners 另外留下「來源 → 對象」：這項限制由哪個對話或匯入項目而來。匯入紀錄不見時，引用同一個來源的每一筆都由它判定，
// 而條目自己的範圍不寫成這樣，因此不會沿著來源傳給別的條目，改寬之後也不再算數。
const broughtMark = " → "

// brought 是同步記下的、由來源 id 而來的對象，不論現在是否仍受限。id 是空字串時是所有對話的隨拋紀錄，供 restricts 使用。
func (a *Access) brought(id string) []string {
	if a.cache().brought == nil {
		a.cache().brought = map[string][]string{}
		records, _ := a.syncLimits() // 讀不出來時由 sourceLimits 與 syncRun.trace 停止
		for _, r := range records {
			for _, owner := range r.Owners {
				from, tag, ok := strings.Cut(owner, broughtMark)
				if ok && !slices.Contains(a.cache().brought[from], tag) {
					a.cache().brought[from] = append(a.cache().brought[from], tag)
				}
				if ok && strings.HasPrefix(tag, targetEphemeral+":") && !slices.Contains(a.cache().brought[""], tag) {
					a.cache().brought[""] = append(a.cache().brought[""], tag)
				}
			}
		}
	}
	return a.cache().brought[id]
}

// stillLimited 是同步紀錄的 owners 中仍然受限的，保留它們由哪個來源而來。
func (a *Access) stillLimited(op Operation, owners []string) []string {
	return slices.DeleteFunc(slices.Clone(owners), func(owner string) bool {
		if _, tag, ok := strings.Cut(owner, broughtMark); ok {
			owner = tag
		}
		return len(a.limited(op, []string{owner})) == 0
	})
}

// syncLimits 是同步記下的限制，一次載入只讀一次。
func (a *Access) syncLimits() ([]limitRecord, error) {
	c := a.cache()
	if !c.recorded {
		c.records, c.recordsErr = readLimits(a.runtimeRoot)
		c.recorded = true
	}
	return c.records, c.recordsErr
}

// named 是一個來源直接寫出的對象中授權不允許的，包含它引用的對話與匯入項目的歸屬。同一個來源只算一次。
func (a *Access) named(op Operation, source string) []string {
	list, done := a.cache().owned[op][source]
	if done {
		return list
	}
	list = a.limited(op, sourceOwners(source))
	for _, ref := range chatRefs([]string{source}) {
		scope := append([]string{ref.id}, a.topics().owners(ref.id, a)...)
		if _, recorded := a.topics().record[ref.id]; recorded || ref.exact && !ref.bare {
			scope = append(scope, "ai:"+itemAI(ref.id))
		}
		unknown := a.topics().damaged && a.topics().record == nil // 無法得知它屬於誰，也無法得知有沒有它
		a.cache().unknown = a.cache().unknown || unknown
		if found := a.limited(op, scope); unknown || len(found) > 0 {
			list = append(append(list, ref.id), found...)
			for _, tag := range found {
				if tag != ref.id { // 對話自己的隨拋紀錄另有標籤，見 chatTags
					list = append(list, ref.id+broughtMark+tag)
				}
			}
		}
	}
	if a.cache().owned == nil {
		a.cache().owned = map[Operation]map[string][]string{}
	}
	if a.cache().owned[op] == nil {
		a.cache().owned[op] = map[string][]string{}
	}
	a.cache().owned[op][source] = list
	return list
}

func (a *Access) cache() *cited {
	if a.cited == nil {
		a.cited = &cited{}
	}
	return a.cited
}

func (a *Access) topics() *indexTopics {
	if a.cache().topics == nil {
		a.cache().topics = &indexTopics{runtimeRoot: a.runtimeRoot, strict: true}
		a.cache().topics.load()
	}
	return a.cache().topics
}

// needs 是內容的範圍與來源在 op 時須有的等級。Sync 與 Read 只需要可讀，Write 需要可寫。
func needs(op Operation) Level {
	if op == Write {
		return ReadWrite
	}
	return ReadOnly
}

// limited 留下授權不允許的範圍。對話的項目識別也可以是範圍，依隨拋聊天的紀錄與設定判斷。隨拋工作目錄見 ephemeralTags，隨拋對話的紀錄見 chatTags。
func (a *Access) limited(op Operation, scope []string) (list []string) {
	for _, tag := range scope {
		if dir, ok := strings.CutPrefix(tag, targetEphemeralDir+":"); ok {
			if a.overlapsEphemeral(dir) && min(ReadOnly, a.settings.Ephemeral) < needs(op) {
				list = append(list, tag) // 路徑保留大小寫
			}
			continue
		}
		if name, ok := strings.CutPrefix(tag, targetEphemeral+":"); ok {
			var level Level // 認不得的等級當成隔離
			if level.UnmarshalText([]byte(name)); min(level, a.settings.Ephemeral) < needs(op) {
				list = append(list, tag)
			}
			continue
		}
		if a.scopeLevel([]string{tag}) < needs(op) || isChat(tag) && a.topics().ephemeral(foldTag(tag), a) < needs(op) {
			list = append(list, foldTag(tag))
		}
	}
	return list
}

// ephemeralTags 是 c 的工作目錄所屬的隨拋工作目錄，寫成範圍標籤。留下的是使用者設定的目錄，不是對話自己的，
// 因此遺忘或排除之後也不留下對話在哪裡進行。由標記得知，或工作目錄不明時沒有目錄可寫，寫成沒有識別的，與帳號不明相同。
func (a *Access) ephemeralTags(c Context) (tags []string) {
	known := filepath.IsAbs(c.Dir)
	for _, dir := range a.settings.EphemeralDirs {
		if known && contains(foldedPath(dir), foldedPath(c.Dir)) {
			tags = append(tags, targetEphemeralDir+":"+dir)
		}
	}
	if known { // 目錄已經比對過，只剩標記
		a = &Access{}
	}
	if tags == nil && a.isEphemeral(c) {
		tags = []string{targetEphemeralDir + ":"}
	}
	return tags
}

// chatTags 是對話 id 的隨拋紀錄，寫成範圍標籤 ephemeral:<最嚴等級>，另含同步先前記下的，因此紀錄不見之後仍然算數。
// 紀錄整個讀不到時不寫：每個對話都暫時視為隔離，不能留下永久的紀錄。
func (a *Access) chatTags(id, chat string) (tags []string) {
	if !isChat(id) {
		return nil
	}
	_, hash, _ := strings.Cut(id, ":")
	for name, levels := range a.ephemeralChats() {
		if name == "" || !strings.HasPrefix(name, hash) && name != chat {
			continue
		}
		if i := slices.IndexFunc(levelNames, func(level string) bool { return strings.Contains(levels, level) }); i >= 0 {
			tags = append(tags, targetEphemeral+":"+levelNames[i])
		}
	}
	for _, tag := range a.brought(id) {
		if strings.HasPrefix(tag, targetEphemeral+":") {
			tags = append(tags, tag)
		}
	}
	slices.Sort(tags)
	return slices.Compact(tags)
}

// overlapsEphemeral 表示 dir 現在仍是隨拋工作目錄。改設為它的上層或下層時也算：不知道對話在其中的哪裡，不能確認已經解除。
func (a *Access) overlapsEphemeral(dir string) bool {
	return dir == "" || slices.Contains(a.settings.EphemeralDirs, dir) || slices.ContainsFunc(a.settings.EphemeralDirs, func(now string) bool {
		return contains(foldedPath(now), foldedPath(dir)) || contains(foldedPath(dir), foldedPath(now))
	})
}

// cited 是一次載入的記憶庫中可以被引用的每一段，以及由它們算出的來源限制。同一次操作的各份 Access 共用。
type cited struct {
	pieces    []StoredEntry       // 由 citable 列出，nil 表示還沒有讀取
	links     []origin            // 連結與經它到達的位置，見 linkOrigins
	overviews map[string][]string // 每個專案的概覽的識別與檔案，見 noteOverview
	whole     bool                // 已由 rest 列出其餘的檔案

	records    []limitRecord // 見 syncLimits
	recordsErr error
	recorded   bool
	brought    map[string][]string // 見 brought

	traced  map[Operation]origins
	owned   map[Operation]map[string][]string // 見 named
	topics  *indexTopics                      // 匯入紀錄記下的歸屬
	chats   map[string]string                 // 記為隨拋的對話，見 ephemeralChats。nil 表示還沒有讀取
	unknown bool                              // 有內容因為匯入紀錄無法讀取而不能確認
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
	restricted := a.restricts(Read) || a.restricts(Write)
	for i, file := range files {
		data, err := readRegular(filepath.Join(a.dataRoot, filepath.FromSlash(file.name)))
		if err != nil || !utf8.Valid(data) {
			unreadable = append(unreadable, file.name)
		} else {
			lists[i] = pieces(file, data)
		}
		if restricted {
			a.cache().pieces = append(a.cache().pieces, citable(file, lists[i])...)
		}
	}
	return lists, unreadable
}

// rest 列出讀取不提供、但同步也當成來源的其餘檔案：不是 Markdown 的、不供讀取的位置中的，以及每一個連結。
// 列舉（workLinks）、段落（piecesOf）與連結（linkOrigins）都用同步的，兩者看的檔案才會相同。不看 Git。
func (a *Access) rest() error {
	if a.cache().whole || a.dataRoot == "" { // 沒有接入記憶庫
		return nil
	}
	root := realPath(a.dataRoot)
	tree, links, err := workLinks(root)
	if err != nil {
		return errors.New("無法列舉記憶庫的檔案，不能確認哪些內容的來源受限，未提供也未變更任何資料。請使用者檢查記憶庫目錄的讀取權限")
	}
	seen := map[string]bool{}
	for _, e := range a.cache().pieces {
		seen[e.Path] = true
	}
	a.cache().whole = true
	for name, f := range tree.files {
		file := markdown{name: name, real: name}
		switch data, err := []byte(nil), error(nil); {
		case f.link():
			a.cache().links = append(a.cache().links, linkOrigins("", name, tree, links)...)
		case seen[name]:
		default:
			if data, err = readRegular(filepath.Join(root, filepath.FromSlash(name))); err != nil {
				a.cache().pieces = append(a.cache().pieces, citable(file, nil)...)
				continue
			}
			for _, p := range piecesOf(name, data) {
				a.cache().pieces = append(a.cache().pieces, StoredEntry{p.Entry, name})
			}
		}
	}
	for _, e := range a.cache().pieces {
		a.noteOverview(e.Path, e.Entry)
	}
	return nil
}

// restricts 表示有任何對象的授權不允許 op，包含記為隨拋的對話，以及紀錄已經不見、只剩同步記得的。
func (a *Access) restricts(op Operation) bool {
	if len(a.limited(op, slices.Collect(maps.Keys(a.settings.Limits)))) > 0 || len(a.settings.EphemeralDirs) > 0 && a.settings.Ephemeral < needs(op) {
		return true
	}
	if len(a.limited(op, a.brought(""))) > 0 {
		return true
	}
	for _, levels := range a.ephemeralChats() {
		for level := Isolated; level < needs(op); level++ {
			if strings.Contains(levels, level.String()) || a.settings.Ephemeral <= level {
				return true
			}
		}
	}
	return false
}

// ephemeralChats 是記為隨拋的對話。讀不出來時當成有一個受限的，之後逐一核對時從嚴。
func (a *Access) ephemeralChats() map[string]string {
	if a.cache().chats == nil {
		var err error
		if a.cache().chats, err = ephemeralChats(a.runtimeRoot); err != nil {
			a.cache().chats = map[string]string{"": Isolated.String()}
		}
	}
	return a.cache().chats
}

// sourceLimits 是讀取或寫入時記憶庫中每個識別與檔案受到的限制，每次載入只算一次。同步另有自己的一份，見 syncRun.trace。
// 沒有對象的授權不允許 op 時不讀取也不計算。同步記下、現在已經找不到的受限來源仍然算數。
func (a *Access) sourceLimits(op Operation) (origins, error) {
	if !a.restricts(op) {
		return origins{}, nil
	}
	if found, done := a.cache().traced[op]; done {
		return found, nil
	}
	if a.cache().pieces == nil && a.dataRoot != "" { // 沒有載入條目的命令，例如 project-show。有檔案讀不到時仍可使用，與讀取相同
		files, _, _ := markdownFiles(a.dataRoot)
		a.cut(files)
	}
	if err := a.rest(); err != nil {
		return origins{}, err
	}
	records, err := a.syncLimits()
	if err != nil {
		return origins{}, fmt.Errorf("本機狀態目錄的 %s 無法讀取，不能確認哪些內容的來源受限，未提供也未變更任何資料。請使用者檢查或由備份放回這個檔案", limitsFile)
	}
	seen := slices.Clone(a.cache().links)
	here := map[string]bool{}
	for _, e := range a.cache().pieces {
		one := a.asSource(op, e.Entry)
		one.path = e.Path
		seen = append(seen, one)
		for _, name := range one.names() {
			here[name] = true
		}
	}
	for _, r := range records {
		switch {
		case r.Place == guard || r.Place == released: // 保護只用來決定能不能離開這台電腦
		case !here[cmp.Or(r.ID, r.Path)]:
			seen = append(seen, r.origin(a.stillLimited(op, r.Owners)))
		case r.ID != "": // 現在仍看得到的以現在的範圍為準，當時所在的檔案仍視為含有它
			seen = append(seen, origin{path: r.Path, sources: []string{r.ID}})
		}
	}
	var found origins
	if slices.ContainsFunc(seen, func(one origin) bool { return one.own() == forbidden }) {
		found = traceOrigins(seen)
	}
	if a.cache().traced == nil {
		a.cache().traced = map[Operation]origins{}
	}
	a.cache().traced[op] = found
	return found, nil
}

// checkCited 核對一筆內容引用的對象，不含它自己的範圍，那由 Check 核對。
func (a *Access) checkCited(op Operation, e Entry) error {
	if len(e.Sources) == 0 && (e.Kind != "daily" || e.Sum == "") {
		return nil
	}
	limits, err := a.sourceLimits(op)
	if err != nil {
		return err
	}
	if a.restricts(op) && (len(a.namedBy(op, e, isImportedIndex(e))) > 0 || limits.of(a.basis(e)) == forbidden) {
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
