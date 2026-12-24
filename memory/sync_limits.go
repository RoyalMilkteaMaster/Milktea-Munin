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
	Place     string   `json:"place,omitempty"` // 在哪裡看到，見 anywhere
	Path      string   `json:"path,omitempty"`
	ID        string   `json:"id,omitempty"`
	Cites     []string `json:"cites,omitempty"`     // 它引用的其他受限來源
	Mentions  []string `json:"mentions,omitempty"`  // 它的文字提到的本機限定識別與檔案，或本機限定概覽的專案
	Owners    []string `json:"owners,omitempty"`    // 受限的範圍，例如 project:<識別>
	Local     bool     `json:"local,omitempty"`     // 本機限定
	Project   string   `json:"project,omitempty"`   // 它是這個專案的本機限定概覽
	Gone      bool     `json:"gone,omitempty"`      // 已經找不到
	Text      string   `json:"text,omitempty"`      // guard：當時正文的雜湊
	Confirmed bool     `json:"confirmed,omitempty"` // guard：使用者本人已經以 munin memory-sync --release 確認，不再保護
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
// guard 保護仍看得到、自己的紀錄卻遺失的內容：其他紀錄指出它受限，原因卻不明。它一直受限，直到使用者本人放行，見 release。
// 內容、來源或日期怎麼改都不影響它。
const anywhere, lost, guard = "past", "lost", "guard"

// covers 表示 guard 保護這一段。被指到的是檔案時，檔案中的每一段都算；被指到的是條目時，以識別或正文認得，因此只換其中一項仍是同一筆。
func (r limitRecord) covers(c piece) bool {
	if r.ID == "" && r.Text == "" {
		return r.Path == plainSource(c.path)
	}
	return r.ID != "" && r.ID == plainSource(c.ID) || r.Text != "" && r.Text == guardText(c)
}

func guardText(c piece) string {
	if c.text == "" {
		return ""
	}
	return digest(c.text)
}

// releaseItem 是一段受保護、這次對話看得到的內容，以及它能不能放行。
type releaseItem struct {
	piece
	sources []string // 每個來源的說明。不能確認的只說第幾個，因為它可能寫著這次對話不能看的對象
	ready   bool
}

// release 是放行受保護內容的唯一途徑：使用者本人看過預覽後，以綁定目前內容的代碼確認。
// 確認只回答「這段內容可以離開這台電腦」，不能蓋過仍然成立的限制：每個來源都必須找得到對象而且不受限，
// 只記日期的預設來源不算對象。沒有來源的內容沒有東西可以核對，由本人看過後決定。
// keys 是可以放行的 guard，code 綁定它們與受保護內容現在的樣子。
func (p *syncPolicy) release(work []piece, visible map[[2]string]bool) (text, code string, keys map[[3]string]bool) {
	var live []limitRecord
	for _, r := range p.guards {
		if !r.Confirmed {
			live = append(live, r)
		}
	}
	var items []releaseItem
	unseen := 0
	for _, c := range work {
		if namedPrivate(c.path) || !slices.ContainsFunc(live, func(r limitRecord) bool { return r.covers(c) }) {
			continue
		}
		item := releaseItem{piece: c, ready: true}
		for i, source := range c.Sources {
			found := false
			for name := range phrases(source, p.origins.longest) {
				if found = visible[[2]string{anywhere, name}]; found {
					break
				}
			}
			switch {
			case p.origins.of([]string{source}) != unlimited:
				item.ready, item.sources = false, append(item.sources, fmt.Sprintf("第 %d 個來源仍受限", i+1))
			case found:
				item.sources = append(item.sources, strings.TrimSpace(source)+"（找得到，不受限）")
			case dateSource.MatchString(sourceForms(source)[1]):
				item.sources = append(item.sources, strings.TrimSpace(source)+"（只記日期）")
			default:
				item.ready, item.sources = false, append(item.sources, fmt.Sprintf("第 %d 個來源找不到對象", i+1))
			}
		}
		at := Resource{Path: filepath.FromSlash(c.path), Scope: c.Scope}
		if p.access.Check(Write, at) != nil || len(p.access.owners(Write, c.Entry)) > 0 {
			if p.access.Check(Read, at) != nil || len(p.access.owners(Read, c.Entry)) > 0 {
				unseen++ // 不能說出它在哪裡
				continue
			}
			item.ready, item.sources = false, append(item.sources, "這次對話對它的範圍沒有寫入權")
		}
		items = append(items, item)
	}
	// 一筆內容要放行，保護它的每一個 guard 都要放行；一個 guard 要放行，它保護的每一段都要能放行。
	keys = map[[3]string]bool{}
	for _, r := range live {
		keys[r.key()] = true
	}
	freed := func(c piece) bool {
		return !slices.ContainsFunc(live, func(r limitRecord) bool { return r.covers(c) && !keys[r.key()] })
	}
	for again := true; again; {
		again = false
		for _, r := range live {
			covered := slices.DeleteFunc(slices.Clone(work), func(c piece) bool { return namedPrivate(c.path) || !r.covers(c) })
			blocked := slices.ContainsFunc(covered, func(c piece) bool {
				i := slices.IndexFunc(items, func(item releaseItem) bool { return item.path == c.path && item.ID == c.ID && item.text == c.text })
				return i < 0 || !items[i].ready || !freed(c)
			})
			if keys[r.key()] && (len(covered) == 0 || blocked) {
				delete(keys, r.key())
				again = true
			}
		}
	}
	var yes, no, bound []string
	for _, item := range items {
		line := "  - " + item.path
		if item.ID != "" {
			line += "　" + item.ID
		}
		if line += "　" + cmp.Or(strings.Join(item.sources, "、"), "沒有來源，由使用者本人看過內容後決定"); item.ready && freed(item.piece) {
			yes, bound = append(yes, line), append(bound, item.path+"\x00"+item.ID+"\x00"+digest(item.full))
		} else if item.ready {
			no = append(no, line+"。同一個檔案或同一筆內容還有其他部分不能放行")
		} else {
			no = append(no, line)
		}
	}
	if len(yes) == 0 {
		keys = nil
	} else {
		for key := range keys {
			bound = append(bound, strings.Join(key[:], "\x00"))
		}
		slices.Sort(bound)
		code = digest(strings.Join(bound, "\n"))[:10]
		text = "下列受保護的內容可以放行。放行後會同步到遠端，已送出的內容無法收回：\n" + strings.Join(yes, "\n") + "\n"
	}
	if len(no) > 0 {
		text += "下列還不能放行，須先移除或改正無法確認的來源：\n" + strings.Join(no, "\n") + "\n"
	}
	if unseen > 0 {
		text += fmt.Sprintf("另有 %d 段受保護的內容這次對話無權查看，須由有權限的對話處理\n", unseen)
	}
	switch {
	case len(live) == 0:
		text = "目前沒有受保護的內容，不需要放行"
	case code == "":
		text += "目前沒有可以放行的內容，沒有變更"
	default:
		text += "請使用者本人開啟檔案看過上列內容。確定可以離開這台電腦後，執行 munin memory-sync --release --code " + code + "。只放行上列內容，之後有變動須重新預覽"
	}
	return text, code, keys
}

func (r limitRecord) key() [3]string { return [3]string{r.ID, r.Path, r.Text} }

func (r limitRecord) origin(owners []string) origin {
	return origin{place: r.Place, path: r.Path, id: r.ID, sources: r.Cites, mentions: r.Mentions, owners: owners, local: r.Local, project: r.Project}
}

// trace 以這台看得到的全部內容計算來源的限制：工作目錄與 private/ 的每一個檔案、Git 中每一處現在的內容與全部歷史，
// 再加上曾經確定、現在已經找不到的來源。歷史中的條目現在仍看得到時，以現在的範圍為準，但當時所在的檔案仍視為含有它。
// 須持有 sync.lock，確定的限制在提交以前就已保存。
// shortcut: 只要有受限的來源，每次同步都重讀工作目錄、每個 ref 與全部歷史，提交達數千個、ref 達數百個或放入大型檔案而變慢時改為保存結果，只讀新的部分。
func (s *syncRun) trace() error {
	p := s.policy
	saved, err := readLimits(s.RuntimeRoot)
	if err != nil {
		return err
	}
	records := saved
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
	var work []piece
	for _, c := range now {
		if c.place == "" {
			work = append(work, c)
		}
	}
	base, list, released := seen, []limitRecord(nil), map[[3]string]bool{}
settle: // 只在使用者放行之後重算一次
	seen = slices.Clone(base)
	var gone []origin
	p.gonePrivate, p.goneProjects, p.guards, p.lost = nil, map[string]bool{}, nil, false
	guarded, handled := map[string]bool{}, map[string]bool{}
	for key := range released {
		handled[key[0]], handled[key[1]] = true, true
	}
	protect := func(r limitRecord) {
		r.Confirmed = r.Confirmed || released[r.key()] // 使用者剛放行
		if slices.ContainsFunc(p.guards, func(old limitRecord) bool { return old.key() == r.key() }) {
			return
		}
		if r.Confirmed {
			p.guards = append(p.guards, r)
		} else {
			// 受限的名稱是它的識別與當時的檔案，加上受保護的內容現在所在的位置。檔案已經確認過時不再算。
			p.guards, p.lost, guarded[cmp.Or(r.ID, r.Path)] = append(p.guards, r), true, true
			if gone = append(gone, origin{place: guard, id: r.ID}); !handled[r.Path] {
				gone = append(gone, origin{place: guard, path: r.Path})
			}
			for _, c := range now {
				if r.covers(c) {
					gone = append(gone, origin{place: guard, path: c.path, id: c.ID})
				}
			}
		}
	}
	for _, r := range records {
		if r.Place == guard && r.Confirmed {
			handled[r.ID], handled[r.Path] = true, true // 確認的是那一筆，以及它當時所在的檔案
			p.guards = append(p.guards, r)              // 留著，否則剩下的紀錄會讓它再受保護一次
		}
	}
	for _, r := range records {
		if r.Place == guard && !r.Confirmed {
			protect(r)
		}
	}
	for _, r := range slices.Clone(p.guards) { // 換了識別、正文或檔案的同一筆，以新的樣子繼續保護
		for _, c := range work {
			if !r.Confirmed && c.ID != "" && r.covers(c) {
				protect(limitRecord{Place: guard, Path: plainSource(c.path), ID: plainSource(c.ID), Text: guardText(c)})
			}
		}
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
	point := func(name string) { // 紀錄直接指出的對象現在仍看得到時，它本身也受限
		var here []piece
		for _, c := range now {
			if name == plainSource(c.ID) || name == plainSource(c.path) {
				here = append(here, c)
			}
		}
		if at := slices.DeleteFunc(slices.Clone(here), func(c piece) bool { return c.place != "" }); len(at) > 0 {
			here = at
		}
		for _, c := range here {
			if c.ID != "" {
				protect(limitRecord{Place: guard, Path: plainSource(c.path), ID: plainSource(c.ID), Text: guardText(c)})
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
			case handled[name]:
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
			if !had[name] && !absent[name] && !handled[name] && p.present.limits[name] != forbidden && !slices.Contains(p.private, name) {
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
	list = p.records(seen, gone)
	keep := func() error {
		if !chosen && !slices.ContainsFunc(list, func(r limitRecord) bool { return len(r.Cites) > 0 }) {
			return nil // 只是有不會同步的檔案，沒有內容引用它們
		}
		return keepLimits(s.RuntimeRoot, saved, list)
	}
	if s.Release && !s.released {
		text, code, keys := p.release(work, visible)
		if s.ReleaseCode == "" || s.ReleaseCode != code {
			if s.ReleaseCode != "" {
				text = "代碼與目前的內容不符，沒有放行任何內容。請使用者依下列預覽重新確認。\n" + text
			}
			return errors.Join(keep(), &NeedsConfirmation{text})
		}
		s.released, released = true, keys
		goto settle
	}
	p.guards = slices.DeleteFunc(p.guards, func(r limitRecord) bool { return r.Confirmed })
	return keep()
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
		return cmp.Or(cmp.Compare(a.Place, b.Place), cmp.Compare(a.Path, b.Path), cmp.Compare(a.ID, b.ID), cmp.Compare(a.Text, b.Text))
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
