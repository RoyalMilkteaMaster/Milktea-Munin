package memory

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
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
	Place   string   `json:"place,omitempty"` // 在哪裡看到，見 anywhere
	Path    string   `json:"path,omitempty"`
	ID      string   `json:"id,omitempty"`
	Cites   []string `json:"cites,omitempty"`   // 它引用的其他受限來源
	Owners  []string `json:"owners,omitempty"`  // 受限的範圍，例如 project:<識別>
	Local   bool     `json:"local,omitempty"`   // 本機限定
	Project string   `json:"project,omitempty"` // 它是這個專案的本機限定概覽
	Gone    bool     `json:"gone,omitempty"`    // 已經找不到
}

func readLimits(runtimeRoot string) (list []limitRecord, err error) {
	data, err := os.ReadFile(filepath.Join(runtimeRoot, limitsFile))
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

// anywhere 是歷史的位置。其他位置是 ref 的名稱、HEAD，或表示工作檔與 private/ 的空字串。
const anywhere = "past"

// trace 以這台看得到的全部內容計算來源的限制：工作目錄與 private/ 的每一個檔案、Git 列出的每一個 ref 與全部歷史，
// 再加上曾經確定、現在已經找不到的來源。歷史中的條目現在仍看得到時，以現在的範圍為準，但當時所在的檔案仍視為含有它。
// 須持有 sync.lock，確定的限制在提交以前就已保存。
// shortcut: 有授權限制、本機限定的內容或紀錄時，每次同步都重讀工作目錄與全部歷史，提交達數千個或放入大型檔案而變慢時改為保存結果，只讀新的部分。
func (s *syncRun) trace() error {
	p := s.policy
	records, err := readLimits(s.RuntimeRoot)
	if err != nil || len(p.access.settings.Limits)+len(p.privateFiles)+len(records) == 0 {
		return err
	}
	now, seen, err := s.everyFile()
	if err != nil {
		return err
	}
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
	var past []piece
	if HasRepository(s.dataRoot) {
		tips, err := s.everyRef(mark)
		if err != nil {
			return err
		}
		now = append(now, tips...)
		if past, err = s.pastPieces(); err != nil {
			return err
		}
	}

	// 受限的版本所在的位置仍有同一筆時，以現在的為準。只剩其他位置的版本不算，因為受限的那一份是被刪除，不是改為可以同步。
	var gone []origin
	for _, r := range records {
		switch {
		case !visible[[2]string{r.Place, cmp.Or(r.ID, r.Path)}]:
			gone = append(gone, origin{place: r.Place, path: r.Path, id: r.ID, sources: r.Cites, owners: p.access.limited(Sync, r.Owners), local: r.Local, project: r.Project})
		case r.ID != "":
			seen = append(seen, origin{place: r.Place, path: r.Path, sources: []string{r.ID}})
		}
	}
	p.gonePrivate, p.goneProjects = nil, map[string]bool{}
	for _, one := range gone {
		if one.local && namedPrivate(one.path) {
			p.gonePrivate = append(p.gonePrivate, one.names()...)
		}
		if one.project != "" && !overviews[one.project] {
			p.goneProjects[one.project] = true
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
	p.origins = traceOrigins(append(slices.Clone(seen), gone...))
	return keepLimits(s.RuntimeRoot, records, p.records(seen, gone))
}

// origin 是一段內容作為來源時的樣子。
func (p *syncPolicy) origin(c piece) origin {
	one := origin{place: c.place, path: c.path, id: c.ID, sources: c.Sources, owners: p.access.owners(Sync, c.Entry), local: p.staysLocal(c)}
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
		if len(one.names()) == 0 || max(one.own(), p.origins.of(one.sources)) == unlimited {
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
		r.Owners = append(r.Owners, one.owners...)
		r.Local, r.Project = r.Local || one.local, cmp.Or(r.Project, one.project)
	}
	for _, one := range seen {
		keep(one, false)
	}
	for _, one := range gone {
		keep(one, true)
	}
	var list []limitRecord
	for _, r := range merged {
		slices.Sort(r.Cites)
		slices.Sort(r.Owners)
		r.Cites, r.Owners = slices.Compact(r.Cites), slices.Compact(r.Owners)
		list = append(list, *r)
	}
	slices.SortFunc(list, func(a, b limitRecord) int {
		return cmp.Or(cmp.Compare(a.Place, b.Place), cmp.Compare(a.Path, b.Path), cmp.Compare(a.ID, b.ID))
	})
	return list
}

// everyFile 列舉工作目錄與 private/ 的每一個檔案，不分副檔名。經連結到達的位置以實際位置為來源。
func (s *syncRun) everyFile() (now []piece, seen []origin, err error) {
	p := s.policy
	var names []string
	for name, data := range p.privateData {
		now = append(now, piecesOf(name, data)...)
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
			if target, err := filepath.Rel(s.repo.root, realPath(full)); err == nil && filepath.IsLocal(target) {
				links[name] = filepath.ToSlash(target)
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
		now = append(now, file.pieces...)
		if p.fromPrivate(name, file.data) {
			for _, c := range file.pieces {
				seen = append(seen, origin{path: name, id: c.ID, local: true})
			}
		}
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
	return now, seen, err
}

// diskFile 是讀過的檔案，大小與時間沒有改變就不重讀。
type diskFile struct {
	size   int64
	time   time.Time
	data   []byte
	pieces []piece
}

func (s *syncRun) readFile(name, full string, d fs.DirEntry) (*diskFile, error) {
	info, err := d.Info()
	if err != nil {
		return nil, err
	}
	if old := s.disk[name]; old != nil && old.size == info.Size() && old.time.Equal(info.ModTime()) {
		return old, nil
	}
	data, err := os.ReadFile(full)
	if err != nil {
		return nil, err
	}
	if s.disk == nil {
		s.disk = map[string]*diskFile{}
	}
	s.disk[name] = &diskFile{info.Size(), info.ModTime(), data, piecesOf(name, data)}
	return s.disk[name], nil
}

// everyRef 是 HEAD 與 Git 列出的每一個 ref 目前的全部檔案，不論名稱與種類。mark 記下每個位置有哪些內容，相同的檔案只列一次。
func (s *syncRun) everyRef(mark func(place string, one origin)) (now []piece, err error) {
	out, err := s.repo.line("for-each-ref", "--format=%(objecttype) %(objectname) %(refname)")
	if err != nil {
		return nil, err
	}
	read := map[string]bool{}
	for _, ref := range append([]string{"commit " + s.repo.commit("HEAD") + " HEAD"}, strings.Split(out, "\n")...) {
		kind, rest, _ := strings.Cut(ref, " ")
		id, place, _ := strings.Cut(rest, " ")
		if place == receivedRef { // 同步自己刪除它時，內容已在工作檔
			place = ""
		}
		if kind == "tag" {
			if id, err = s.repo.line("rev-parse", "--verify", id+"^{}"); err == nil {
				kind, err = s.repo.line("cat-file", "-t", id)
			}
			if err != nil {
				return nil, err
			}
		}
		if id == "" {
			continue
		}
		tree := gitTree{"": {"100644", id}} // 直接指向內容的 ref 沒有位置
		if kind != "blob" {
			if tree, err = s.repo.tree(id); err != nil {
				return nil, err
			}
		}
		if err := s.repo.load(tree); err != nil {
			return nil, err
		}
		for name, file := range tree {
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

// pastPieces 是本機 Git 全部歷史中的每一段，相同檔案中沒有改過的段落只列一次。分支沒有移動時沿用上次的結果。
// 為了不重複解析，每個版本先依標題切開再解析，程式碼區塊中的標題也會切開，只會多列。
func (s *syncRun) pastPieces() ([]piece, error) {
	refs, err := s.repo.line("for-each-ref", "--format=%(objectname)")
	if err != nil {
		return nil, err
	}
	if refs += " " + s.repo.commit("HEAD"); refs == s.pastRefs {
		return s.past, nil
	}
	files, err := s.repo.introduced([]string{"--all"}, "")
	if err != nil {
		return nil, err
	}
	files = slices.DeleteFunc(files, func(f introducedFile) bool { return !f.regular() })
	all := gitTree{}
	for _, file := range files {
		all[file.id] = file.gitFile
	}
	if err := s.repo.load(all); err != nil {
		return nil, err
	}
	s.past, s.pastRefs = nil, refs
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
