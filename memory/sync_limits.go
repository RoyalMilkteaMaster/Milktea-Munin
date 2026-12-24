package memory

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"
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
	Owners   []string `json:"owners,omitempty"`   // 受限的範圍，例如 project:<識別>
	Local    bool     `json:"local,omitempty"`    // 本機限定
	Project  string   `json:"project,omitempty"`  // 它是這個專案的本機限定概覽
	Gone     bool     `json:"gone,omitempty"`     // 已經找不到
	Seen     []string `json:"seen,omitempty"`     // guard 當時的來源，見 evidence
}

func readLimits(runtimeRoot string) (list []limitRecord, err error) {
	data, err := readFile(filepath.Join(runtimeRoot, limitsFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err == nil {
		err = json.Unmarshal(data, &list)
	}
	if err != nil { // 不能當成沒有限制
		return nil, fmt.Errorf("無法讀取本機狀態目錄的 %s，不能確認哪些內容受到限制，未提交也未推送：%w", limitsFile, err)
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
// guard 保護仍看得到、自己的紀錄卻遺失的內容：其他紀錄指出它受限，原因卻不明，因此使用者改掉它的來源以前都受限。
const anywhere, lost, guard = "past", "lost", "guard"

// evidence 是一段內容目前來源的雜湊，沒有來源時是文字的。
func evidence(c piece) (list []string) {
	for _, source := range c.Sources {
		list = append(list, digest(plainSource(source)))
	}
	if len(list) == 0 {
		list = []string{digest(cmp.Or(c.text, c.full))}
	}
	slices.Sort(list)
	return slices.Compact(list)
}

// about 表示 guard 說的是這一段，不論它在哪個檔案或版本。沒有識別的以檔案為準。
func (r limitRecord) about(c piece) bool {
	return r.ID == plainSource(c.ID) && (r.ID != "" || r.Path == plainSource(c.path))
}

// guarded 表示 r 仍保護這一段。當時的來源全部都在，或留下的來源中有找不到對象的，就是尚未處理。只新增來源不算處理。
func (p *syncPolicy) guarded(r limitRecord, c piece) bool {
	if !r.about(c) {
		return false
	}
	now := evidence(c)
	left := slices.DeleteFunc(slices.Clone(r.Seen), func(source string) bool { return !slices.Contains(now, source) })
	return len(left) == len(r.Seen) || slices.ContainsFunc(left, func(source string) bool { return p.dangling[source] })
}

// findDangling 找出現在內容的來源中，寫明條目或檔案卻找不到對象的。
func (p *syncPolicy) findDangling(now []piece, visible map[[2]string]bool) {
	p.dangling = map[string]bool{}
	longest := 0
	for key := range visible {
		longest = max(longest, len(key[1]))
	}
	for _, c := range now {
		for _, source := range c.Sources {
			text, found := plainSource(source), false
			for name := range phrases(source, longest) {
				if found = visible[[2]string{anywhere, name}]; found {
					break
				}
			}
			if !found && (strings.Contains(text, "memory:") || strings.Contains(text, "file:")) {
				p.dangling[digest(text)] = true
			}
		}
	}
}

func (r limitRecord) origin(owners []string) origin {
	return origin{place: r.Place, path: r.Path, id: r.ID, sources: r.Cites, mentions: r.Mentions, owners: owners, local: r.Local, project: r.Project}
}

// trace 以這台看得到的全部內容計算來源的限制：工作目錄與 private/ 的每一個檔案、Git 中每一處現在的內容與全部歷史，
// 再加上曾經確定、現在已經找不到的來源。歷史中的條目現在仍看得到時，以現在的範圍為準，但當時所在的檔案仍視為含有它。
// 須持有 sync.lock，確定的限制在提交以前就已保存。
// shortcut: 只要有受限的來源，每次同步都重讀工作目錄、每個 ref 與全部歷史，提交達數千個、ref 達數百個或放入大型檔案而變慢時改為保存結果，只讀新的部分。
func (s *syncRun) trace() error {
	p := s.policy
	records, err := readLimits(s.RuntimeRoot)
	if err != nil {
		return err
	}
	files, seen, err := s.everyFile()
	if err != nil {
		return err
	}
	var states []gitState
	var history []introducedFile
	if HasRepository(s.dataRoot) {
		if states, err = s.repo.states(); err != nil {
			return err
		}
		if history, err = s.everyVersion(states); err != nil {
			return err
		}
	}
	// 沒有隔離的對象與本機限定的內容時，限制只來自位置與能不能讀取，不必解析內容。
	chosen := len(p.access.settings.Limits)+len(p.privateFiles)+len(records) > 0
	if never := func(name string) bool { return name != "" && classify(name) == classNever }; !chosen &&
		!slices.ContainsFunc(seen, func(one origin) bool { return one.local }) &&
		!slices.ContainsFunc(files, func(file *diskFile) bool { return never(file.name) }) &&
		!slices.ContainsFunc(states, func(at gitState) bool { return anyKey(at.tree, never) }) &&
		!slices.ContainsFunc(history, func(file introducedFile) bool { return never(file.path) }) {
		return nil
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
	now = append(now, tips...)
	past, err := s.pastPieces(history)
	if err != nil {
		return err
	}

	// 受限的版本所在的位置仍有同一筆時，以現在的為準。只剩其他位置的版本不算，因為受限的那一份是被刪除，不是改為可以同步。
	var gone []origin
	p.gonePrivate, p.goneProjects, p.guards = nil, map[string]bool{}, nil
	if slices.ContainsFunc(records, func(r limitRecord) bool { return r.Place == guard }) {
		p.findDangling(now, visible)
	}
	guarded, handled := map[string]bool{}, map[string]bool{}
	for _, r := range records {
		if r.Place != guard {
			continue
		}
		work := slices.DeleteFunc(slices.Clone(now), func(c piece) bool { return c.place != "" || !r.about(c) })
		if len(work) > 0 && !slices.ContainsFunc(work, func(c piece) bool { return p.guarded(r, c) }) {
			handled[cmp.Or(r.ID, r.Path)] = true
			continue
		}
		p.guards, p.lost, guarded[r.Path], guarded[r.ID] = append(p.guards, r), true, true, true
		gone = append(gone, r.origin(nil))
	}
	for _, r := range records {
		switch {
		case r.Place == guard:
		case !visible[[2]string{r.Place, cmp.Or(r.ID, r.Path)}]:
			r.Mentions = slices.DeleteFunc(slices.Clone(r.Mentions), func(name string) bool { return handled[name] })
			gone = append(gone, r.origin(p.access.limited(Sync, r.Owners)))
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
	protect := func(name string) { // 紀錄直接指出的對象現在仍看得到時，它本身也受限
		var here []piece
		for _, c := range now {
			if name == plainSource(c.ID) || name == plainSource(c.path) {
				here = append(here, c)
			}
		}
		if work := slices.DeleteFunc(slices.Clone(here), func(c piece) bool { return c.place != "" }); len(work) > 0 {
			here = work
		}
		for _, c := range here {
			r := limitRecord{Place: guard, Path: plainSource(c.path), ID: plainSource(c.ID), Seen: evidence(c)}
			if !slices.ContainsFunc(p.guards, func(old limitRecord) bool { return reflect.DeepEqual(old, r) }) {
				p.guards = append(p.guards, r)
				gone = append(gone, r.origin(nil))
			}
		}
	}
	for _, r := range records {
		for _, name := range r.Mentions {
			id, project := strings.CutPrefix(name, scopeProject)
			switch {
			case guarded[name]:
				p.gonePrivate = append(p.gonePrivate, name)
			case handled[name]:
			case known[name], slices.Contains(p.private, name), project && (p.privateProjects[id] || overviews[id]):
			case project:
				p.goneProjects[id], p.lost = true, true
			default:
				p.gonePrivate = append(p.gonePrivate, name)
				missing(name)
				protect(name)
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
			if !had[name] && !absent[name] && !handled[name] && p.present.limits[name] != forbidden && !slices.Contains(p.private, name) {
				missing(name)
				protect(name)
			}
		}
	}
	for _, r := range records {
		cite(r, known)
	}
	// 每筆紀錄沿著引用都到得了最初的原因。到不了時只剩互相引用的紀錄，原因已經遺失。
	rooted := maps.Clone(absent)
	maps.Copy(rooted, handled)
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
	p.origins = traceOrigins(append(slices.Clone(seen), gone...))
	list := p.records(seen, gone)
	if !chosen && !slices.ContainsFunc(list, func(r limitRecord) bool { return len(r.Cites) > 0 }) {
		return nil // 只是有不會同步的檔案，沒有內容引用它們
	}
	return keepLimits(s.RuntimeRoot, records, list)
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
	one := origin{place: c.place, path: c.path, id: c.ID, sources: c.Sources, owners: p.access.owners(Sync, c.Entry), local: p.staysLocal(c)}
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
	return c.path != "" && classify(c.path) == classNever || p.privateText[c.text] || p.fromPrivateProject(c.Entry) || p.mentionsPrivate(c.full)
}

// records 是要保存的限制。找不到的來源一直保留，因為引用它的內容可能只是暫時移走。
// shortcut: 每個刪除過的受限來源留下一筆，達數萬筆而變慢時改為提供清理方式。
func (p *syncPolicy) records(seen, gone []origin) []limitRecord {
	merged := map[[3]string]*limitRecord{}
	keep := func(one origin, missing bool) {
		key := [3]string{one.place, plainSource(one.path), plainSource(one.id)}
		if one.place == lost || one.place == guard || len(one.names()) == 0 || max(one.own(), p.origins.of(one.sources)) == unlimited {
			return
		}
		r := merged[key]
		if r == nil {
			r = &limitRecord{Place: key[0], Path: key[1], ID: key[2], Gone: missing}
			merged[key] = r
		}
		for _, source := range one.sources {
			for name := range phrases(source, p.origins.longest) {
				if p.origins.limits[name] != unlimited {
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
		return cmp.Or(cmp.Compare(a.Place, b.Place), cmp.Compare(a.Path, b.Path), cmp.Compare(a.ID, b.ID), slices.Compare(a.Seen, b.Seen))
	})
	return list
}

// everyFile 列舉工作目錄與 private/ 的每一個檔案，不分副檔名。讀不到的在 seen 中，視為本機限定。經連結到達的位置以實際位置為來源。
func (s *syncRun) everyFile() (files []*diskFile, seen []origin, err error) {
	p := s.policy
	var names []string
	for name, data := range p.privateData {
		files = append(files, &diskFile{name: name, data: data})
	}
	for name := range p.privateFiles {
		names = append(names, "private/"+name)
		seen = append(seen, origin{path: "private/" + name, local: true})
	}
	links := p.links
	err = filepath.WalkDir(s.repo.root, func(full string, d fs.DirEntry, err error) error {
		rel, relErr := filepath.Rel(s.repo.root, full)
		if relErr != nil || rel == "." {
			return errors.Join(err, relErr)
		}
		name := filepath.ToSlash(rel)
		switch {
		case d != nil && d.Type()&(fs.ModeSymlink|fs.ModeIrregular) != 0:
			_, broken := os.Stat(full)
			if target, err := filepath.Rel(s.repo.root, realPath(full)); err == nil && broken == nil && filepath.IsLocal(target) {
				links[name] = filepath.ToSlash(target)
			} else { // 記憶庫以外或讀不到的內容不會同步
				seen = append(seen, origin{path: name, local: true})
			}
			return nil
		case d != nil && d.IsDir() && (namedPrivate(name) || strings.EqualFold(name, ".git")):
			return fs.SkipDir
		case err == nil && d.IsDir():
			return nil
		}
		names = append(names, name)
		if err != nil { // 讀不到就無法判斷，因此以它為來源的內容不同步
			seen = append(seen, origin{path: name, local: true})
			return fs.SkipDir
		}
		file, err := s.readFile(name, full, d)
		if err != nil {
			seen = append(seen, origin{path: name, local: true})
			return nil
		}
		files = append(files, file)
		return nil
	})
	for name, target := range links {
		seen = append(seen, origin{path: name, sources: []string{target}})
		for _, file := range names {
			if rest, inside := strings.CutPrefix("/"+file, strings.TrimSuffix("/"+target, "/.")+"/"); inside {
				seen = append(seen, origin{path: name + "/" + rest, sources: []string{file}})
			}
		}
	}
	return files, seen, err
}

// current 解析工作目錄與 private/ 的檔案，與 private/ 相同的複本加入 seen。
func (s *syncRun) current(files []*diskFile, seen *[]origin) (now []piece) {
	for _, file := range files {
		if file.pieces == nil {
			file.pieces = piecesOf(file.name, file.data)
		}
		now = append(now, file.pieces...)
		if !namedPrivate(file.name) && s.policy.fromPrivate(file.name, file.data) {
			for _, c := range file.pieces {
				*seen = append(*seen, origin{path: file.name, id: c.ID, local: true})
			}
		}
	}
	return now
}

// diskFile 是讀過的檔案，大小與時間沒有改變就不重讀。
type diskFile struct {
	name   string
	size   int64
	time   time.Time
	data   []byte
	pieces []piece // 由 current 解析
}

func (s *syncRun) readFile(name, full string, d fs.DirEntry) (*diskFile, error) {
	info, err := d.Info()
	if err != nil {
		return nil, err
	}
	if old := s.disk[name]; old != nil && old.size == info.Size() && old.time.Equal(info.ModTime()) {
		return old, nil
	}
	data, err := readFile(full)
	if err != nil {
		return nil, err
	}
	if s.disk == nil {
		s.disk = map[string]*diskFile{}
	}
	s.disk[name] = &diskFile{name: name, size: info.Size(), time: info.ModTime(), data: data}
	return s.disk[name], nil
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
	s.versions = slices.DeleteFunc(files, func(f introducedFile) bool { return !f.regular() })
	s.versionsOf, s.past = commits, nil
	return s.versions, nil
}

// pastPieces 是每個版本中的每一段，相同檔案中沒有改過的段落只列一次。
// 為了不重複解析，每個版本先依標題切開再解析，程式碼區塊中的標題也會切開，只會多列。
func (s *syncRun) pastPieces(files []introducedFile) ([]piece, error) {
	if s.past != nil {
		return s.past, nil
	}
	all := gitTree{}
	for _, file := range files {
		all[file.id] = file.gitFile
	}
	if err := s.repo.load(all); err != nil {
		return nil, err
	}
	known := map[[2]string]bool{}
	for _, file := range files {
		parts := []string{string(s.repo.contents[file.id])}
		if strings.EqualFold(filepath.Ext(file.path), ".md") {
			parts = strings.Split(parts[0], "\n## ")
		}
		for i, part := range parts {
			if i > 0 {
				part = "## " + part
			}
			if key := [2]string{file.path, strings.TrimRight(part, blank)}; !known[key] {
				known[key] = true
				for _, c := range piecesOf(file.path, []byte(part)) {
					c.place = anywhere
					s.past = append(s.past, c)
				}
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
