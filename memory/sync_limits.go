package memory

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
)

// limitsFile 記下這台曾經確定受限的來源，因此來源刪除後，引用它的內容仍不同步。
// 只有識別、位置與限制，沒有正文。它在本機狀態目錄，不屬於記憶庫。
const limitsFile = "sync-limits.json"

// limitRecord 是一個受限的來源。限制以當下的授權重新計算，因此解除隔離就會放行。
type limitRecord struct {
	Place    string   `json:"place,omitempty"` // 在哪裡看到，見 anywhere
	Path     string   `json:"path,omitempty"`
	ID       string   `json:"id,omitempty"`
	Cites    []string `json:"cites,omitempty"`    // 它引用的其他受限來源
	Mentions []string `json:"mentions,omitempty"` // 它的文字提到的本機限定識別與檔案，或本機限定概覽的專案
	Owners   []string `json:"owners,omitempty"`   // 受限的範圍，例如 project:<識別>。由來源而來的另有一筆，前面加上那個來源，見 brought
	Local    bool     `json:"local,omitempty"`    // 本機限定
	Project  string   `json:"project,omitempty"`  // 它是這個專案的本機限定概覽
	Gone     bool     `json:"gone,omitempty"`     // 已經找不到
	Link     bool     `json:"link,omitempty"`     // 它是經連結到達的位置，見 origin.link
	Text     string   `json:"text,omitempty"`     // guard：當時正文的雜湊
}

func readLimits(runtimeRoot string) (list []limitRecord, err error) {
	data, found, err := readState(filepath.Join(runtimeRoot, limitsFile), readRegular)
	if !found {
		return nil, nil
	}
	if err == nil {
		err = json.Unmarshal(data, &list)
	}
	if err != nil { // 不能當成沒有限制
		return nil, told("無法讀取本機狀態目錄的 "+limitsFile+"，不能確認哪些內容受到限制，同步因此停止，尚未完成的步驟不再繼續", err)
	}
	return list, nil
}

// keepLimits 保存這次確定的限制，須持有 sync.lock。
func keepLimits(runtimeRoot string, before, now []limitRecord) error {
	if reflect.DeepEqual(before, now) {
		return nil
	}
	data, err := json.MarshalIndent(now, "", " ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(filepath.Join(runtimeRoot, limitsFile), append(data, '\n'))
}

// anywhere 是歷史的位置，lost 是紀錄缺少的來源，不保存。其他位置是 gitState 的 place，或表示工作檔與 private/ 的空字串。
// guard 保護仍看得到、自己的紀錄卻遺失的內容：其他紀錄指出它受限，原因卻不明。保護不會解除。
// released 是較早的開發版本留下的放行紀錄。這一版沒有放行，讀到時一律忽略，也不再寫入。
const anywhere, lost, guard, released = "past", "lost", "guard", "released"

// covers 表示 guard 保護這一段。被指到的是檔案時，檔案中的每一段都算；被指到的是條目時，以識別或正文認得，因此只換其中一項仍是同一筆。
func (r limitRecord) covers(c limitRecord) bool {
	if r.ID == "" && r.Text == "" {
		return r.Path == c.Path
	}
	return r.ID != "" && r.ID == c.ID || r.Text != "" && r.Text == c.Text
}

func guardFor(c piece) limitRecord {
	r := limitRecord{Place: guard, Path: plainSource(c.path), ID: plainSource(c.ID)}
	if c.text != "" {
		r.Text = digest(c.text)
	}
	return r
}

func (r limitRecord) key() [3]string { return [3]string{r.ID, r.Path, r.Text} }

func (r limitRecord) origin(owners []string) origin {
	return origin{place: r.Place, path: r.Path, id: r.ID, sources: r.Cites, mentions: r.Mentions, owners: owners, local: r.Local, project: r.Project, link: r.Link}
}

// trace 以這台看得到的全部內容計算來源的限制：工作目錄與 private/ 的每一個檔案、Git 中每一處現在的內容與全部歷史，
// 再加上曾經確定、現在已經找不到的來源。歷史中的條目現在仍看得到時，以現在的範圍為準，但當時所在的檔案仍視為含有它。
// 須持有 sync.lock，確定的限制在提交以前就已保存。
// shortcut: 只要有受限的來源、保護的紀錄或 private/ 的檔案，每次同步都重讀工作目錄、每個 ref 與全部歷史：歷史中每個版本的原文都載入記憶體並完整切段，
// 相同的段落只解析、保留一份。量測（單一檔案、每個提交改一段）：1,100 個提交 × 100 段約 0.2 秒、110 MB，5,000 × 100 段約 0.8 秒、450 MB；
// 有保護時另加「保護數 × 不同的段落數」的比對，1,100 × 50 段、40 筆條目的保護約 1.2 秒。歷史的原文總量達數百 MB、ref 達數百個
// 或保護達數百筆，使讀取觸發的同步接近 8 秒的額度時，改為保存結果，只讀新的部分。
func (s *syncRun) trace() error {
	p := s.policy
	saved, err := readLimits(s.RuntimeRoot)
	if err != nil {
		return err
	}
	records := slices.DeleteFunc(slices.Clone(saved), func(r limitRecord) bool { return r.Place == released })
	files, seen, err := s.everyFile()
	if err != nil {
		return err
	}
	// 工作檔有段落帶著條目註解卻無法確定身分時，限制、保護與搬移都無從判定，整個同步停止。
	// 說明能不能指出檔案，要看這個檔案完整的來源限制（它引用的內容可能屬於被隔離的對象），因此算完來源才回報，見下面兩處。
	found := slices.Clone(p.unsure)
	for _, file := range files {
		if strings.EqualFold(path.Ext(file.name), ".md") && !namedPrivate(file.name) && len(file.uncertain()) > 0 {
			found = append(found, file)
		}
	}
	var states []gitState
	var history []introducedFile
	if HasRepository(s.root) {
		if states, err = s.repo.states(); err != nil {
			return err
		}
		if history, err = s.everyVersion(states); err != nil {
			return err
		}
	}
	links, err := s.stateLinks(states)
	if err != nil {
		return err
	}
	// 沒有隔離的對象與本機限定的內容時，限制只來自位置與能不能讀取，不必解析內容。
	chosen := len(p.access.settings.Limits)+len(p.privateFiles)+len(records) > 0 || p.access.restricts(Sync) // 隨拋的限制不在 Limits 裡
	if never := func(name string) bool { return name != "" && classify(name) == classNever }; !chosen &&
		!slices.ContainsFunc(seen, func(one origin) bool { return one.local }) &&
		!slices.ContainsFunc(files, func(file *diskFile) bool { return never(file.name) }) &&
		!slices.ContainsFunc(states, func(at gitState) bool { return anyKey(at.tree, never) }) &&
		!slices.ContainsFunc(history, func(file introducedFile) bool { return never(file.path) }) &&
		!slices.ContainsFunc(slices.Concat(links, s.pastLinks), func(one origin) bool { return one.local }) {
		p.traced = true // 沒有任何限制要追蹤
		return p.unsureError(found)
	}
	now := s.current(files, &seen)
	visible := map[[2]string]bool{} // 位置與其中現在看得到的識別、檔案
	overviews := map[string]bool{}
	mark := func(place string, one origin) {
		for _, name := range one.names() {
			visible[[2]string{place, name}], visible[[2]string{anywhere, name}] = true, true
		}
	}
	for _, c := range now {
		mark("", origin{path: c.path, id: c.ID})
		overviews[projectOf(c.Entry)] = overviews[projectOf(c.Entry)] || c.Kind == "overview" && !namedPrivate(c.path)
	}
	for _, one := range seen {
		mark("", one)
	}
	tips, err := s.stored(states, mark)
	if err != nil {
		return err
	}
	for _, one := range links {
		mark(one.place, one)
	}
	seen = append(seen, slices.Concat(links, s.pastLinks)...)
	now = append(now, tips...)
	past, err := s.pastPieces(history)
	if err != nil {
		return err
	}

	for _, c := range slices.Concat(now, past) { // 包含剛取得、還沒有套用的版本
		p.access.noteOverview(c.path, c.Entry)
	}

	// 受限的版本所在的位置仍有同一筆時，以現在的為準。只剩其他位置的版本不算，因為受限的那一份是被刪除，不是改為可以同步。
	var gone []origin
	p.gonePrivate, p.goneProjects, p.guards, p.lost = nil, map[string]bool{}, nil, false
	// 保護看的範圍與限制相同，不只工作檔：同一個識別留在索引、其他分支、stash 或歷史中的版本，正文也要認得。
	every := slices.Concat(now, past)
	var candidates []limitRecord
	guarded := map[string]bool{}
	protect := func(r limitRecord) {
		if slices.ContainsFunc(p.guards, func(old limitRecord) bool { return old.key() == r.key() }) {
			return
		}
		// 受限的名稱是它的識別與當時的檔案，加上受保護的內容現在所在的位置。
		p.guards, p.lost, guarded[cmp.Or(r.ID, r.Path)] = append(p.guards, r), true, true
		gone = append(gone, origin{place: guard, id: r.ID}, origin{place: guard, path: r.Path})
		// 第一次需要保護時才算摘要，同一段不必為每筆保護重新計算。
		if candidates == nil {
			candidates = make([]limitRecord, len(every))
			for i, c := range every {
				candidates[i] = guardFor(c)
			}
		}
		for i := range candidates {
			if r.covers(candidates[i]) {
				c := every[i]
				gone = append(gone, origin{place: guard, path: c.path, id: c.ID})
			}
		}
	}
	// follow：換了識別、正文或檔案的同一筆，以新的樣子繼續保護。新的樣子又認得其他段落時一併加入，直到不再增加。
	follow := func() {
		for count := -1; count != len(p.guards); {
			count = len(p.guards)
			for _, r := range slices.Clone(p.guards) {
				for i := range candidates {
					if every[i].ID != "" && r.covers(candidates[i]) {
						protect(candidates[i])
					}
				}
			}
		}
	}
	for _, r := range records {
		if r.Place == guard {
			protect(limitRecord{Place: guard, Path: r.Path, ID: r.ID, Text: r.Text})
		}
	}
	follow()
	for _, r := range records {
		switch {
		case r.Place == guard:
		case !visible[[2]string{r.Place, cmp.Or(r.ID, r.Path)}]:
			gone = append(gone, r.origin(p.access.stillLimited(Sync, r.Owners)))
		case r.ID != "":
			seen = append(seen, origin{place: r.Place, path: r.Path, sources: []string{r.ID}})
		}
	}
	for _, one := range gone {
		if one.local && namedPrivate(one.path) {
			p.gonePrivate = append(p.gonePrivate, one.names()...)
		}
		if one.project != "" && !overviews[one.project] {
			p.goneProjects[one.project] = true
		}
	}
	// 紀錄一定同時包含提到與引用的對象。缺少時是紀錄遺失了一部分，無法得知是否已改為可以同步，因此仍視為受限。
	known, absent := map[string]bool{}, map[string]bool{}
	for _, r := range records {
		known[r.Path], known[r.ID], known[scopeProject+r.Project] = true, true, true
	}
	missing := func(name string) {
		known[name], absent[name], p.lost = true, true, true
		gone = append(gone, origin{place: lost, id: name})
	}
	point := func(name string) { // 紀錄直接指出的對象現在仍看得到時，它本身也受限
		var here []piece
		for _, c := range every {
			if name == plainSource(c.ID) || name == plainSource(c.path) {
				here = append(here, c)
			}
		}
		if at := slices.DeleteFunc(slices.Clone(here), func(c piece) bool { return c.place != "" }); len(at) > 0 {
			here = at
		}
		for _, c := range here {
			if c.ID != "" {
				protect(guardFor(c))
			}
		}
		if slices.ContainsFunc(here, func(c piece) bool { return name != plainSource(c.ID) }) { // 被指到的是檔案
			protect(limitRecord{Place: guard, Path: name})
		}
	}
	for _, r := range records {
		for _, name := range r.Mentions {
			id, project := strings.CutPrefix(name, scopeProject)
			switch {
			case guarded[name]:
				p.gonePrivate = append(p.gonePrivate, name)
			case known[name], slices.Contains(p.private, name), project && (p.privateProjects[id] || overviews[id]):
			case project:
				p.goneProjects[id], p.lost = true, true
			default:
				p.gonePrivate = append(p.gonePrivate, name)
				missing(name)
				point(name)
			}
		}
	}

	for _, c := range now {
		seen = append(seen, p.origin(c))
	}
	for _, c := range past {
		if id := plainSource(c.ID); id != "" && visible[[2]string{anywhere, id}] {
			seen = append(seen, origin{place: anywhere, path: c.path, sources: []string{id}})
		} else {
			seen = append(seen, p.origin(c))
		}
	}
	p.present = traceOrigins(seen)
	cite := func(r limitRecord, had map[string]bool) {
		for _, name := range r.Cites { // 只是仍為本機限定也算缺少，因為原本可能連位置都不能說出
			if !had[name] && !absent[name] && p.present.limits[name] != forbidden && !slices.Contains(p.private, name) {
				missing(name)
				point(name)
			}
		}
	}
	for _, r := range records {
		cite(r, known)
	}
	// 每筆紀錄沿著引用都到得了最初的原因。到不了時只剩互相引用的紀錄，原因已經遺失。
	rooted := maps.Clone(absent)
	reaches := func(r limitRecord) bool {
		return r.Place == guard || r.Local || r.Project != "" || len(r.Owners)+len(r.Mentions) > 0 || slices.ContainsFunc(r.Cites, func(name string) bool { return rooted[name] })
	}
	for again := true; again; {
		again = false
		for _, r := range records {
			for _, name := range []string{r.Path, r.ID} {
				if name != "" && !rooted[name] && reaches(r) {
					rooted[name], again = true, true
				}
			}
		}
	}
	for _, r := range records {
		if !reaches(r) {
			cite(r, rooted)
		}
	}
	for again := true; again; { // 沒有識別的紀錄只說明檔案含有哪些條目，條目的紀錄遺失時檔案也算
		again = false
		for _, r := range records {
			if r.ID == "" && !absent[r.Path] && slices.ContainsFunc(r.Cites, func(name string) bool { return absent[name] }) {
				missing(r.Path)
				again = true
			}
		}
	}
	follow() // 剩下的紀錄剛指出的對象也要在這一次就跟上，保存的保護才與這次判定用的相同
	p.origins, p.traced = traceOrigins(append(slices.Clone(seen), gone...)), true
	if err := p.unsureError(found); err != nil { // 停止時不保存這次算出的紀錄：無法確定的段落原本的識別與來源都不在其中
		return err
	}
	list := p.records(seen, gone)
	p.goneRecords = slices.ContainsFunc(list, func(r limitRecord) bool { return r.Gone })
	if !chosen && !slices.ContainsFunc(list, func(r limitRecord) bool { return len(r.Cites) > 0 }) {
		return nil // 只是有不會同步的檔案，沒有內容引用它們
	}
	if s.preview {
		return nil
	}
	return keepLimits(s.RuntimeRoot, saved, list)
}

func anyKey(tree gitTree, check func(string) bool) bool {
	for name := range tree {
		if check(name) {
			return true
		}
	}
	return false
}

// origin 是一段內容作為來源時的樣子。
func (p *syncPolicy) origin(c piece) origin {
	one := p.access.asSource(Sync, c.Entry)
	one.place, one.path, one.local = c.place, c.path, p.staysLocal(c)
	if one.local && !namedPrivate(c.path) {
		for _, name := range slices.Concat(p.private, p.gonePrivate) {
			if strings.Contains(c.full, name) {
				one.mentions = append(one.mentions, name)
			}
		}
		for _, projects := range []map[string]bool{p.privateProjects, p.goneProjects} {
			for id := range projects {
				if fromProject(c.Entry, map[string]bool{id: true}) {
					one.mentions = append(one.mentions, scopeProject+id)
				}
			}
		}
	}
	if id := projectOf(c.Entry); c.Kind == "overview" && namedPrivate(c.path) {
		one.project = id
	}
	return one
}

// staysLocal 表示一段內容本身就只能留在這台電腦，尚未加上來源的限制。
func (p *syncPolicy) staysLocal(c piece) bool {
	return c.path != "" && classify(c.path) == classNever || p.privateText[c.whole] || p.privateText[c.text] ||
		p.fromPrivateProject(c.Entry) || p.mentionsPrivate(c.full) || c.unsure
}

// records 是要保存的限制。找不到的來源一直保留，因為引用它的內容可能只是暫時移走。
// shortcut: 每個刪除過的受限來源留下一筆，達數萬筆而變慢時改為提供清理方式。
func (p *syncPolicy) records(seen, gone []origin) []limitRecord {
	merged := map[[3]string]*limitRecord{}
	keep := func(one origin, missing bool) {
		key := [3]string{one.place, plainSource(one.path), plainSource(one.id)}
		limits, level := p.origins.seenBy(one), one.own()
		for _, source := range one.sources {
			for name := range phrases(source, p.origins.longest) {
				level = max(level, limits[name])
			}
		}
		if one.place == lost || one.place == guard || len(one.names()) == 0 || level == unlimited {
			return
		}
		r := merged[key]
		if r == nil {
			r = &limitRecord{Place: key[0], Path: key[1], ID: key[2], Gone: missing, Link: one.link}
			merged[key] = r
		}
		r.Link = r.Link && one.link // 同一個位置另有不是連結的來源時，照一般的來源處理
		for _, source := range one.sources {
			for name := range phrases(source, p.origins.longest) {
				if limits[name] != unlimited {
					r.Cites = append(r.Cites, name)
				}
			}
		}
		r.Mentions = append(r.Mentions, one.mentions...)
		r.Owners = append(r.Owners, one.owners...)
		r.Local, r.Project = r.Local || one.local, cmp.Or(r.Project, one.project)
	}
	for _, one := range seen {
		keep(one, false)
	}
	for _, one := range gone {
		keep(one, true)
	}
	list := slices.Clone(p.guards)
	for _, r := range merged {
		slices.Sort(r.Cites)
		slices.Sort(r.Mentions)
		slices.Sort(r.Owners)
		r.Cites, r.Mentions, r.Owners = slices.Compact(r.Cites), slices.Compact(r.Mentions), slices.Compact(r.Owners)
		list = append(list, *r)
	}
	slices.SortFunc(list, func(a, b limitRecord) int {
		return cmp.Or(cmp.Compare(a.Place, b.Place), cmp.Compare(a.Path, b.Path), cmp.Compare(a.ID, b.ID), cmp.Compare(a.Text, b.Text))
	})
	return list
}

// everyFile 列舉工作目錄與 private/ 的每一個檔案，不分副檔名。讀不到的在 seen 中，視為本機限定。
// 連結與經它到達的每個位置由 linkOrigins 解開，與 Git 中的連結用同一段程式，只讀連結本身的內容。
func (s *syncRun) everyFile() (files []*diskFile, seen []origin, err error) {
	p := s.policy
	var names, dirs []string
	for name, data := range p.privateData {
		if file := p.privateDisk[name]; file != nil { // 沿用已經解析過的結果
			files = append(files, file)
		} else {
			files = append(files, &diskFile{name: name, data: data})
		}
	}
	for name := range p.privateFiles {
		names = append(names, "private/"+name)
		seen = append(seen, origin{path: "private/" + name, local: true})
	}
	links := map[string][]byte{} // 連結與它的內容
	err = filepath.WalkDir(s.repo.root, func(full string, d fs.DirEntry, err error) error {
		rel, relErr := filepath.Rel(s.repo.root, full)
		if relErr != nil || rel == "." {
			return errors.Join(err, relErr)
		}
		name := filepath.ToSlash(rel)
		switch {
		case d != nil && d.Type()&(fs.ModeSymlink|fs.ModeIrregular) != 0:
			if to, err := os.Readlink(full); err != nil { // 無法得知指向哪裡的內容不會同步
				seen = append(seen, origin{path: name, local: true, link: true})
			} else {
				links[name] = []byte(filepath.ToSlash(to)) // 內容原樣交給 resolve，不在這裡整理
			}
			return nil
		case d != nil && d.IsDir() && (namedPrivate(name) || strings.EqualFold(name, ".git")):
			return fs.SkipDir
		case err == nil && d.IsDir():
			dirs = append(dirs, name)
			return nil
		}
		names = append(names, name)
		if err != nil { // 讀不到就無法判斷，因此以它為來源的內容不同步
			seen = append(seen, origin{path: name, local: true})
			return fs.SkipDir
		}
		file, err := p.disk.read(name, full) // 與 private/ 共用，見 openSyncPolicy
		if err != nil {
			seen = append(seen, origin{path: name, local: true})
			return nil
		}
		files = append(files, file)
		return nil
	})
	if len(links) > 0 {
		tree := gitTree{}
		for _, name := range names {
			tree[name] = gitFile{mode: "100644"}
		}
		for name := range links {
			tree[name] = gitFile{"120000", name}
		}
		at := newLinkTree(tree)
		for _, dir := range dirs { // 空的目錄也是連結可以到達的位置
			at.count(dir+"/", 1)
		}
		for name := range links {
			seen = append(seen, linkOrigins("", name, at, links)...)
		}
	}
	return files, seen, err
}

// workLinks 是工作目錄現在的檔案清單與其中每個連結的內容，交給 resolve 在記憶庫之內解開。只讀連結本身，不跟著它走。
// root 須是已經解開的實體目錄（見 syncRun.root）：它本身是連結時走不進去，會得到空的清單，因此當成錯誤。
func workLinks(root string) (t *linkTree, links map[string][]byte, err error) {
	t, links = newLinkTree(nil), map[string][]byte{}
	err = filepath.WalkDir(root, func(full string, d fs.DirEntry, err error) error {
		rel, relErr := filepath.Rel(root, full)
		if relErr != nil || rel == "." {
			if err == nil && relErr == nil && !d.IsDir() {
				err = told(either(root, "記憶庫的位置") + " 不是實際的目錄")
			}
			return errors.Join(err, relErr)
		}
		name := filepath.ToSlash(rel)
		switch {
		case err != nil: // 讀不到的目錄
			t.count(name+"/", 1)
			return fs.SkipDir
		case d.Type()&(fs.ModeSymlink|fs.ModeIrregular) != 0:
			to, _ := os.Readlink(full) // 讀不出內容的與失效的連結相同
			links[name] = []byte(filepath.ToSlash(to))
			t.set(name, gitFile{"120000", name})
		case d.IsDir() && strings.EqualFold(name, ".git"):
			return fs.SkipDir
		case d.IsDir():
			t.count(name+"/", 1)
		default:
			t.set(name, gitFile{mode: "100644"})
		}
		return nil
	})
	return t, links, err
}

// insideMarkdown 是同步自己的 Markdown 列舉。規則與各命令共用的 markdownFiles 相同，差別只在連結由 resolve 在記憶庫之內解開：
// 離開記憶庫的連結不算任何檔案的名稱，也不讀它的目標，與失效的連結一樣略過。
// 跟著作業系統解開時，只把記憶庫以外的別名改指，哪些檔案算本機限定就會跟著改變。
func insideMarkdown(root string, t *linkTree, links map[string][]byte) (files []markdown) {
	var walk func(at markdown, parents []string)
	walk = func(at markdown, parents []string) {
		parents = append(slices.Clone(parents), at.real)
		for _, entry := range slices.Sorted(maps.Keys(t.kids[at.real])) {
			f := markdown{name: path.Join(at.name, entry), real: path.Join(at.real, entry)}
			if neverRead(f.name) {
				continue
			}
			linked := t.files[f.real].link()
			if linked {
				real, ok, _ := t.resolve(f.real, links)
				if f.real = real; !ok || neverRead(real) {
					continue
				}
			}
			if _, file := t.files[f.real]; !file {
				if !slices.Contains(parents, f.real) { // 略過繞回上層的連結
					walk(f, parents)
				}
			} else if strings.EqualFold(path.Ext(f.name), ".md") {
				info, err := os.Lstat(filepath.Join(root, filepath.FromSlash(f.real)))
				if f.info = info; err == nil && info.Mode().IsRegular() {
					files = append(files, f)
				}
			}
		}
	}
	walk(markdown{}, nil)
	same := map[[2]int64][]markdown{} // 見 markdownFiles
	key := func(f markdown) [2]int64 { return [2]int64{f.info.ModTime().UnixNano(), f.info.Size()} }
	for _, f := range files {
		same[key(f)] = append(same[key(f)], f)
	}
	for i, f := range files {
		files[i].aliases = sameFile(same[key(f)], f.info)
	}
	return files
}

// viaLink 表示 name 在工作目錄中是連結，或要經過連結才到得了。只看記憶庫內每一層本身，不跟著連結走：
// 它通到哪裡、目標還在不在，都不由記憶庫決定。
func viaLink(root, name string) bool {
	at := root
	for _, part := range strings.Split(name, "/") {
		at = filepath.Join(at, part)
		info, err := os.Lstat(at)
		if err != nil {
			return false
		}
		if info.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
			return true
		}
	}
	return false
}

// current 解析工作目錄與 private/ 的檔案。硬連結由檔案系統辨識，內容相同的複本一律由 staysLocal 判定。
func (s *syncRun) current(files []*diskFile, seen *[]origin) (now []piece) {
	for _, file := range files {
		if file.pieces == nil {
			file.pieces = piecesOf(file.name, file.data)
		}
		now = append(now, file.pieces...)
		if !namedPrivate(file.name) && s.policy.privateLink(file.name) {
			for _, c := range file.pieces {
				*seen = append(*seen, origin{path: file.name, id: c.ID, local: true})
			}
		}
	}
	return now
}

// diskFile 是讀過的檔案與由它算出的結果。
type diskFile struct {
	name   string
	data   []byte
	pieces []piece // 由 current 解析

	// 以下由各自的方法在第一次需要時算出，之後沿用。
	doc     *Document
	text    *string
	checked bool
	unsure  []unsureAt
}

// sections 是檔案切段並解析的結果，起始標記之後的也在內。
func (f *diskFile) sections() *Document {
	if f.doc == nil {
		f.doc = parseSections(string(f.data))
	}
	return f.doc
}

// plain 是整份檔案的文字，供辨識整份本機限定的副本。
func (f *diskFile) plain() string {
	if f.text == nil {
		text := plainText(string(f.data))
		f.text = &text
	}
	return *f.text
}

// uncertain 是檔案中無法確定身分的段落，見 uncertain。
func (f *diskFile) uncertain() []unsureAt {
	if !f.checked { // 工作檔很多，解析的結果用完就放掉，只留下結論；private/ 的檔案另由 sections 留著
		doc := f.doc
		if doc == nil {
			doc = parseSections(string(f.data))
		}
		f.checked, f.unsure = true, unsureIn(doc)
	}
	return f.unsure
}

// diskCache 記下讀過的檔案，以名稱為鍵，讓解析的結果可以沿用。每次都重新讀取，內容完全相同才沿用：
// 大小與修改時間都可以不變而內容不同，等待鎖的期間被換掉的檔案必須以換過之後的內容判定。
type diskCache map[string]*diskFile

func (c diskCache) read(name, full string) (*diskFile, error) {
	data, err := readRegular(full)
	if err != nil {
		delete(c, name)
		return nil, err
	}
	if old := c[name]; old == nil || !bytes.Equal(old.data, data) {
		c[name] = &diskFile{name: name, data: data}
	}
	return c[name], nil
}

// stored 是 Git 中每一處現在的內容。mark 記下每個位置有哪些，相同的檔案只列一次。
func (s *syncRun) stored(states []gitState, mark func(place string, one origin)) (now []piece, err error) {
	read := map[string]bool{}
	for _, at := range states {
		if err := s.repo.load(at.tree); err != nil {
			return nil, err
		}
		place := at.place
		if place == receivedRef { // 同步自己刪除它時，內容已在工作檔
			place = ""
		}
		for name, file := range at.tree {
			key := name + "\x00" + file.id
			for _, c := range s.pieces(name, file) {
				if place != "" {
					mark(place, origin{path: c.path, id: c.ID})
				}
				if c.place = place; !read[key] {
					now = append(now, c)
				}
			}
			read[key] = true
		}
	}
	return now, nil
}

// stateLinks 是 Git 中每一處現在的符號連結作為來源時的樣子。只讀連結本身，沒有連結時不讀任何內容。
func (s *syncRun) stateLinks(states []gitState) (links []origin, err error) {
	for _, at := range states {
		only := gitTree{}
		for name, file := range at.tree {
			if file.link() {
				only[name] = file
			}
		}
		if len(only) == 0 {
			continue
		}
		if err := s.repo.load(only); err != nil {
			return nil, err
		}
		place := at.place
		if place == receivedRef { // 見 stored
			place = ""
		}
		tree := newLinkTree(at.tree)
		for name := range only {
			links = append(links, linkOrigins(place, name, tree, s.repo.contents)...)
		}
	}
	return links, nil
}

// linkTree 是一個版本的檔案清單，另記下其中的目錄與連結，用來照檔案系統的規則解開連結。
type linkTree struct {
	files gitTree
	dirs  map[string]int            // 每個目錄之下的檔案數
	kids  map[string]map[string]int // 每個目錄之下的項目，根目錄是空字串
	links map[string]bool
}

func newLinkTree(tree gitTree) *linkTree {
	t := &linkTree{gitTree{}, map[string]int{}, map[string]map[string]int{}, map[string]bool{}}
	for name, file := range tree {
		t.set(name, file)
	}
	return t
}

// count 增減一個路徑的每一層上層目錄。name 以斜線結尾時是一個空的目錄。
func (t *linkTree) count(name string, by int) {
	for dir, base := path.Split(name); ; dir, base = path.Split(dir) {
		dir = strings.TrimSuffix(dir, "/")
		if base != "" {
			if t.kids[dir] == nil {
				t.kids[dir] = map[string]int{}
			}
			if t.kids[dir][base] += by; t.kids[dir][base] == 0 {
				delete(t.kids[dir], base)
			}
		}
		if dir == "" {
			return
		}
		if t.dirs[dir] += by; t.dirs[dir] == 0 {
			delete(t.dirs, dir)
		}
	}
}

// set 放入、取代或刪除（零值）一個檔案，回傳原有的。
func (t *linkTree) set(name string, file gitFile) (old gitFile) {
	if old = t.files[name]; old.mode != "" {
		t.count(name, -1)
		delete(t.files, name)
		delete(t.links, name)
	}
	if file.mode != "" {
		t.count(name, 1)
		if t.files[name] = file; file.link() {
			t.links[name] = true
		}
	}
	return old
}

// resolve 照檔案系統的順序一段一段走到實際的位置，只看這個版本自己的檔案清單，不看記憶庫以外的任何東西：
// 遇到連結就換成它的內容，「..」是實際到達的位置的上一層，中途的每一段都必須是目錄。
// 連結的內容是絕對路徑，或走到一半往上離開了記憶庫的根目錄，就到此為止，outside 為 true：它在這台電腦上最後到哪裡、
// 會不會繞回庫內，只有那台電腦當時的檔案系統知道，別的版本與別的設備無法得到相同的答案。
// 繞不出來，或最後的位置既不是檔案也不是目錄時 ok 為 false。根目錄是空字串。
func (t *linkTree) resolve(name string, contents map[string][]byte) (target string, ok, outside bool) {
	var at []string
	rest := strings.Split(name, "/")
	for hops := 0; len(rest) > 0; {
		part := rest[0]
		rest = rest[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			if len(at) == 0 {
				return "", false, true
			}
			at = at[:len(at)-1]
			continue
		}
		at = append(at, part)
		here := strings.Join(at, "/")
		switch file := t.files[here]; {
		case file.link():
			to := string(contents[file.id])
			if leavesLibrary(to) {
				return "", false, true
			}
			if hops++; hops > 40 || to == "" {
				return "", false, false
			}
			at, rest = at[:len(at)-1], append(strings.Split(to, "/"), rest...)
		case len(rest) > 0 && t.dirs[here] == 0:
			return "", false, false
		}
	}
	target = strings.Join(at, "/")
	_, file := t.files[target]
	return target, file || target == "" || t.dirs[target] > 0, false
}

// leavesLibrary 表示連結的內容是絕對路徑。判斷不依作業系統，因為同一份內容會同步到其他系統：
// 以「/」或「\」開頭（含 //主機/分享），或以磁碟代號開頭，在哪裡都算。
func leavesLibrary(to string) bool {
	drive := len(to) > 1 && to[1] == ':' && (to[0]|0x20 >= 'a' && to[0]|0x20 <= 'z')
	return drive || strings.HasPrefix(to, "/") || strings.HasPrefix(to, `\`)
}

// linkOrigins 是一個符號連結作為來源時的樣子，工作檔與 Git 的每個版本都用它：目標以同一個版本的內容為準。
// 連結本身以實際位置為來源；目標是目錄時照檔案系統走進去，其下的每個檔案與每個連結各有一筆，不分副檔名，
// 其中的連結同樣解到底，指向目錄的再走進去。指向記憶庫以外（見 resolve）、找不到目標或繞不出來的，視為本機限定。
// 正在走的目錄不再走第二次。繞回那個目錄之後的路徑可以一直重複、列不完，因此繞回的那個名稱與繞不出來的連結一樣
// 視為本機限定，以它開頭的來源一併受限，寧可多擋。失效與繞回的名稱也標為 link：它們限制直接引用這個名稱的內容，
// 但不限制別的版本中實際位置恰好是同一個路徑的連結。
// shortcut: 多個目錄兩兩以連結互通時，每一種不重複的走法都會展開一次，數量隨目錄數呈階乘成長。複驗時量到 200 個提交、
// 5 個互連的目錄約 5 秒、150 MB，6 個時超過讀取的 8 秒額度。遇到這種布局時改為每個實際的目錄只展開一次。
func linkOrigins(place, name string, t *linkTree, contents map[string][]byte) (list []origin) {
	var reach func(name, at string, inside []string)
	reach = func(name, at string, inside []string) { // name 是經連結到達的名稱，at 是它在這個版本的路徑
		real, linked := at, t.files[at].link()
		if linked {
			var ok, outside bool
			if real, ok, outside = t.resolve(at, contents); !ok {
				list = append(list, origin{place: place, path: name, local: true, link: true, outside: outside})
				return
			}
		}
		if _, file := t.files[real]; file || linked {
			if list = append(list, origin{place: place, path: name, sources: []string{cmp.Or(real, ".")}, link: true}); file {
				return
			}
		}
		if slices.Contains(inside, real) {
			list = append(list, origin{place: place, path: name, local: true, link: true})
			return
		}
		inside = append(slices.Clone(inside), real)
		for entry := range t.kids[real] {
			reach(path.Join(name, entry), path.Join(real, entry), inside)
		}
	}
	reach(name, name, nil)
	return list
}

// pastLinkOrigins 是歷史中每一個提交裡的連結作為來源時的樣子。連結以它所在的那個提交的內容解開：連結本身沒有變、
// 而鏈的中間或目標在別的提交改動時也會算到，互不同時存在的連結與目標不會接在一起。
// 做法是取每個提交相對於第一個上一個提交的變更，由根提交沿著先後重放檔案清單，有增刪或連結改動的提交才重新解開。
// shortcut: 沿第一個上一個提交遞迴，深度等於最長的一串提交；歷史達數十萬個提交時改為自己管理堆疊。
// shortcut: 每個有增刪的提交都把當時的每個連結重新解開，指向目錄的連結要列出其下的檔案，成本是「有增刪的提交數 × 目錄內的檔案數」；
// 量到 1,100 個提交各在連結所指的目錄新增一個檔案時多約 0.2 秒，3,000 個時約 2 到 4 秒。再多時改為只處理有變動的部分。
func (s *syncRun) pastLinkOrigins(commits []string) ([]origin, error) {
	changes, err := s.repo.firstParentChanges(commits)
	if err != nil {
		return nil, err
	}
	known, next, blobs := map[string]bool{}, map[string][]int{}, gitTree{}
	for _, c := range changes {
		known[c.id] = true
		for _, f := range c.files {
			if f.link() {
				blobs[f.id] = f.gitFile
			}
		}
	}
	for i, c := range changes {
		if !known[c.parent] { // 根提交，或上一個提交不在這份歷史裡
			c.parent = ""
		}
		next[c.parent] = append(next[c.parent], i)
	}
	if err := s.repo.load(blobs); err != nil {
		return nil, err
	}
	type same struct { // linkOrigins 的每一筆最多一個來源
		path, source   string
		local, outside bool
	}
	at, found := newLinkTree(nil), map[same]origin{}
	var walk func(i int)
	walk = func(i int) {
		c := changes[i]
		before, changed := make([]gitFile, len(c.files)), false
		for n, f := range c.files {
			before[n] = at.set(f.path, f.gitFile)
			changed = changed || before[n].mode != f.mode || f.link()
		}
		if changed { // 只改一般檔案的內容時，每個連結的結果與上一個提交相同
			for name := range at.links {
				for _, one := range linkOrigins(anywhere, name, at, s.repo.contents) {
					found[same{one.path, strings.Join(one.sources, "\x00"), one.local, one.outside}] = one
				}
			}
		}
		for _, child := range next[c.id] {
			walk(child)
		}
		for n := len(c.files) - 1; n >= 0; n-- {
			at.set(c.files[n].path, before[n])
		}
	}
	for _, root := range next[""] {
		walk(root)
	}
	return slices.Collect(maps.Values(found)), nil
}

// everyVersion 是本機 Git 全部歷史中每個檔案的每個版本，內容尚未載入。提交沒有增減時沿用上次的結果。
func (s *syncRun) everyVersion(states []gitState) ([]introducedFile, error) {
	commits := []string{"--all"}
	for _, at := range states {
		if at.commit != "" {
			commits = append(commits, at.commit)
		}
	}
	slices.Sort(commits)
	commits = slices.Compact(commits)
	if slices.Equal(commits, s.versionsOf) {
		return s.versions, nil
	}
	files, err := s.repo.introduced(commits, "")
	if err != nil {
		return nil, err
	}
	// 歷史中沒有任何連結時不必重放。
	if s.pastLinks = nil; slices.ContainsFunc(files, func(f introducedFile) bool { return f.link() }) {
		if s.pastLinks, err = s.pastLinkOrigins(commits); err != nil {
			return nil, err
		}
	}
	s.versions = slices.DeleteFunc(files, func(f introducedFile) bool { return !f.regular() })
	s.versionsOf, s.past = commits, nil
	return s.versions, nil
}

// samePiece 是一段內容中會影響判定的每一個欄位。兩段的這些欄位都相同時，限制與保護對它們的判定就相同。
// whole 每個版本都不同，判定只問它是不是本機限定的副本，因此以 local 代替。條目的其餘欄位由所在的檔案與 raw 決定。
type samePiece struct {
	path, raw, id, kind, scope, sources, text, full string
	local                                           bool
}

func (p *syncPolicy) same(c piece) samePiece {
	return samePiece{c.path, c.Entry.raw, c.ID, c.Kind, strings.Join(c.Scope, "\x00"), strings.Join(c.Sources, "\x00"), c.text, c.full, p.privateText[c.whole]}
}

// pastPieces 是歷史中每個版本的每一段。每個版本都以完整的原文經 piecesOf 解析，註解可能跨段，不能先切開再解析；
// 得到結果之後，判定上相同的段落才只留一份，只在歷史中的版本也不留下解析結果，否則一段沒有改過的內容會隨提交數重複。
func (s *syncRun) pastPieces(files []introducedFile) ([]piece, error) {
	p := s.policy
	if s.past != nil && maps.Equal(s.pastLocal, p.privateText) {
		return s.past, nil
	}
	s.past, s.pastLocal = nil, maps.Clone(p.privateText) // samePiece 的 local 取決於本機限定的文字，它改變時重算
	all := gitTree{}
	for _, file := range files {
		all[file.id] = file.gitFile
	}
	if err := s.repo.load(all); err != nil {
		return nil, err
	}
	versions, kept, memo := map[[2]string]bool{}, map[samePiece]bool{}, sectionMemo{}
	for _, file := range files {
		key := [2]string{file.path, file.id}
		if versions[key] || !file.regular() {
			continue
		}
		versions[key] = true
		list, tip := s.parsed[file.path+"\x00"+file.id] // 也是某個位置現在的版本時，沿用同一份解析結果
		if !tip {
			list = memo.piecesOf(file.path, s.repo.contents[file.id])
		}
		for _, c := range list {
			if key := p.same(c); !kept[key] {
				kept[key] = true
				c.place = anywhere
				s.past = append(s.past, c)
			}
		}
	}
	return s.past, nil
}

// pieces 是一個已載入版本的各段，內容不會改變，因此只解析一次。
func (s *syncRun) pieces(name string, file gitFile) []piece {
	if !file.regular() {
		return nil
	}
	key := name + "\x00" + file.id
	list, ok := s.parsed[key]
	if !ok {
		list = piecesOf(name, s.repo.contents[file.id])
		if s.parsed == nil {
			s.parsed = map[string][]piece{}
		}
		s.parsed[key] = list
	}
	return list
}
