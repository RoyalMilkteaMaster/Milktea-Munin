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
	Text     string   `json:"text,omitempty"`     // guard：當時正文的雜湊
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
// guard 保護仍看得到、自己的紀錄卻遺失的內容：其他紀錄指出它受限，原因卻不明。保護不會解除。
// freed 是使用者本人放行過的一份內容。放行綁在內容上：受保護的內容只有與放行過的那一份逐位元組相同、位置也相同時才可以同步，
// 之後有任何變動又是受保護的內容，須重新預覽與確認。較早的開發版本寫在 guard 上的 confirmed 與 released 不採信。
const anywhere, lost, guard, freed = "past", "lost", "guard", "released"

// contentKey 是一段內容的摘要：檔案、它是第幾段，以及未經整理的原文。放行的紀錄與確認用的代碼都以它為準。
func contentKey(c piece) string {
	return digest(fmt.Sprintf("%s\x00%d\x00%s", c.path, c.at, c.raw))
}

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

// releasePlan 是放行受保護內容的計畫。預覽與確認都由 plan 以當下的狀態算出，差別只在確認會保存。
type releasePlan struct {
	text string            // 給使用者看的預覽
	code string            // 綁定可以放行的每一段原文、它們的位置與所屬的保護，沒有可以放行的內容時為空字串
	free map[string]string // 要放行的每一段內容與它所在的檔案，見 contentKey
}

// plan 不寫入任何東西。work 是工作目錄的每一段，now 另含 Git 中其他位置現在的內容。
// 放行只回答「這段內容可以離開這台電腦」，不能蓋過仍然成立的限制：每個來源都必須找得到對象，那個對象不受限，
// 而且這次對話對它沿著來源一路引用到的每個範圍都有寫入權。只記日期的預設來源不算對象。
// 沒有來源的內容沒有東西可以核對，由本人看過後決定。每一段以它在檔案中的位置認定，不以識別或正文回查。
func (p *syncPolicy) plan(now []piece, disk int, visible map[[2]string]bool) releasePlan {
	work, live := now[:disk], p.guards
	// 已經放行、之後沒有變動的內容不必再放行。
	covered := func(r limitRecord, i int) bool {
		_, free := p.released[contentKey(work[i])]
		return !free && !namedPrivate(work[i].path) && r.covers(work[i])
	}
	guarded := func(i int) bool {
		return slices.ContainsFunc(live, func(r limitRecord) bool { return covered(r, i) })
	}
	waiting := func(c piece) bool { // 受保護而且還沒有放行過的一份內容
		_, free := p.released[contentKey(c)]
		return !free && !namedPrivate(c.path) && slices.ContainsFunc(live, func(r limitRecord) bool { return r.covers(c) })
	}
	if !slices.ContainsFunc(now, waiting) {
		return releasePlan{text: noGuards}
	}
	ready, notes, unseen := make([]bool, len(work)), make([][]string, len(work)), 0
	for i, c := range work {
		if !guarded(i) {
			continue
		}
		ready[i] = true
		for n, source := range c.Sources {
			found := false
			for name := range phrases(source, p.origins.longest) {
				if found = visible[[2]string{anywhere, name}]; found {
					break
				}
			}
			switch {
			case p.origins.of([]string{source}) != unlimited:
				ready[i], notes[i] = false, append(notes[i], fmt.Sprintf("第 %d 個來源仍受限", n+1))
			case p.writable.of([]string{source}) != unlimited:
				ready[i], notes[i] = false, append(notes[i], fmt.Sprintf("第 %d 個來源屬於這次對話沒有寫入權的範圍", n+1))
			case found:
				notes[i] = append(notes[i], strings.TrimSpace(source)+"（找得到，不受限）")
			case dateSource.MatchString(sourceForms(source)[1]):
				notes[i] = append(notes[i], strings.TrimSpace(source)+"（只記日期）")
			default:
				ready[i], notes[i] = false, append(notes[i], fmt.Sprintf("第 %d 個來源找不到對象", n+1))
			}
		}
		if !p.shown(c) {
			ready[i], notes[i] = false, nil // 不能說出它在哪裡
			unseen++
			continue
		}
		if p.access.Check(Write, Resource{Path: filepath.FromSlash(c.path), Scope: c.Scope}) != nil || len(p.access.owners(Write, c.Entry)) > 0 {
			ready[i], notes[i] = false, append(notes[i], "這次對話對它的範圍沒有寫入權")
		}
		if len(notes[i]) == 0 {
			notes[i] = []string{"沒有來源，由使用者本人看過內容後決定"}
		}
	}
	// 一段內容要放行，保護它的每一個 guard 都要放行；一個 guard 要放行，它保護的每一段都要能放行。
	keys := map[[3]string]bool{}
	for _, r := range live {
		keys[r.key()] = true
	}
	freed := func(i int) bool {
		return ready[i] && !slices.ContainsFunc(live, func(r limitRecord) bool { return covered(r, i) && !keys[r.key()] })
	}
	for again := true; again; {
		again = false
		for _, r := range live {
			any, all := false, true
			for i := range work {
				if covered(r, i) {
					any, all = true, all && freed(i)
				}
			}
			if keys[r.key()] && !(any && all) {
				delete(keys, r.key())
				again = true
			}
		}
	}
	var yes, no []releaseLine
	var bound []string
	order := make([]int, len(work))
	for i := range work {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int { // 檔案之間依名稱，檔案之內依實際的順序
		return cmp.Or(cmp.Compare(work[a].path, work[b].path), cmp.Compare(work[a].at, work[b].at))
	})
	for _, i := range order {
		c := work[i]
		if !guarded(i) || notes[i] == nil {
			continue
		}
		switch {
		case freed(i):
			if line, ok := p.describe(c, strings.Join(notes[i], "、")); ok {
				yes, bound = append(yes, line), append(bound, fmt.Sprintf("%s\x00%d\x00%s", c.path, c.at, c.raw))
			}
		case ready[i]:
			if line, ok := p.describe(c, strings.Join(notes[i], "、")+"。同一個檔案或同一筆內容還有其他部分不能放行"); ok {
				no = append(no, line)
			}
		default:
			if line, ok := p.describe(c, strings.Join(notes[i], "、")); ok {
				no = append(no, line)
			}
		}
	}
	plan := releasePlan{free: map[string]string{}}
	if len(yes) > 0 {
		var names []string
		for key := range keys {
			names = append(names, strings.Join(key[:], "\x00"))
		}
		slices.Sort(names)
		for _, i := range order {
			if guarded(i) && notes[i] != nil && freed(i) {
				plan.free[contentKey(work[i])] = work[i].path
			}
		}
		plan.code = digest(strings.Join(append(bound, names...), "\x01"))[:10]
		plan.text = "下列受保護的內容可以放行。放行後會同步到遠端，已送出的內容無法收回：\n" + releaseText(yes)
	}
	if len(no) > 0 {
		plan.text += "下列還不能放行，須先移除或改正無法確認的來源：\n" + releaseText(no)
	}
	// 不在工作檔的版本如實列出。它們確認以前，保護仍然往下傳。
	here, listed := map[string]bool{}, map[string]bool{}
	for _, c := range work {
		here[contentKey(c)] = true
	}
	var elsewhere []releaseLine
	for _, c := range now[disk:] {
		key := contentKey(c) + "\x00" + c.path
		if !waiting(c) || here[contentKey(c)] || listed[key] {
			continue
		}
		listed[key] = true
		places := slices.Clone(p.seenAt[contentKey(c)])
		slices.Sort(places)
		if line, ok := p.describe(c, strings.Join(slices.Compact(places), "、")); ok {
			elsewhere = append(elsewhere, line)
		} else {
			unseen++
		}
	}
	if len(elsewhere) > 0 {
		slices.SortFunc(elsewhere, func(a, b releaseLine) int { return cmp.Compare(a.text, b.text) })
		plan.text += "下列受保護的版本不在這台的工作檔，這台不能直接放行。它們確認以前，引用同一筆內容的條目不會同步：\n" + releaseText(elsewhere) +
			"處理方式：其他設備送來的版本，請使用者以 git show <名稱>:<檔案> 查看。要採用時把這台的檔案改成相同的內容；這台原有的內容要保留時，另存成新的條目。再重新預覽。" +
			"索引、其他分支、stash 或其他工作樹中的版本，取出到工作檔後重新預覽，或移除那個版本\n"
	}
	if unseen > 0 {
		plan.text += fmt.Sprintf("另有 %d 段受保護的內容這次對話無權查看，須由有權限的對話處理\n", unseen)
	}
	if plan.code == "" {
		plan.text += "目前沒有可以放行的內容，沒有變更"
	} else {
		plan.text += "請使用者本人開啟檔案看過上列內容。確定可以離開這台電腦後，執行 munin memory-sync --release --code " + plan.code + "。只放行上列內容，之後有任何變動須重新預覽"
	}
	return plan
}

const noGuards = "目前沒有受保護的內容，不需要放行"

// versionPlace 說明一個現在的版本在哪裡。種類在列舉時就已經記下，不從名稱猜。
func versionPlace(kind, place string) string {
	switch kind {
	case kindIndex:
		return "Git 的索引（" + place + "）"
	case kindStash:
		return "stash（" + place + "）"
	case kindHead:
		return "目前的提交（" + place + "）"
	case kindOperation:
		return "進行中的操作（" + place + "）"
	}
	switch {
	case place == receivedRef:
		return "其他設備的變更尚未套用時，這台保留的版本"
	case strings.HasPrefix(place, "refs/remotes/"):
		return "其他設備送來的版本（" + place + "）"
	case strings.HasPrefix(place, "refs/heads/"):
		return "分支 " + strings.TrimPrefix(place, "refs/heads/")
	}
	return "這台 Git 中的 " + place
}

// releaseLine 是預覽中說到一段內容的一行。只有 describe 能建立，因此每一行都經過 shown。
type releaseLine struct{ text string }

// shown 是預覽的每一行共用的查看判斷：這次對話能不能知道這一段內容在哪裡。
// 它自己的範圍要可讀，沿著來源一路引用到的內容也都要可讀。來源的傳遞就是限制與同步所用的同一份，見 trace 的 p.hidden。
// 不能知道的只計入數量，不輸出檔名、識別、位置或來源。
func (p *syncPolicy) shown(c piece) bool {
	at := Resource{Path: filepath.FromSlash(c.path), Scope: c.Scope}
	return p.access.Check(Read, at) == nil && len(p.access.owners(Read, c.Entry)) == 0 && p.hidden.of(c.Sources) == unlimited
}

// describe 是唯一把一段內容寫進預覽的地方。
func (p *syncPolicy) describe(c piece, note string) (releaseLine, bool) {
	if !p.shown(c) {
		return releaseLine{}, false
	}
	line := "  - " + c.path
	if c.ID != "" {
		line += "　" + c.ID
	}
	return releaseLine{line + "　" + note}, true
}

func releaseText(lines []releaseLine) (text string) {
	for _, line := range lines {
		text += line.text + "\n"
	}
	return text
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
	s.pending = nil
	saved, err := readLimits(s.RuntimeRoot)
	if err != nil {
		return err
	}
	records := slices.Clone(saved)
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
		if s.Release {
			return &NeedsConfirmation{noGuards}
		}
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
	disk := len(now)
	now = append(now, tips...)
	past, err := s.pastPieces(history)
	if err != nil {
		return err
	}

	// 受限的版本所在的位置仍有同一筆時，以現在的為準。只剩其他位置的版本不算，因為受限的那一份是被刪除，不是改為可以同步。
	work := now[:disk] // 磁碟上的檔案。其餘是 Git 中其他位置現在的內容
	// 這次放行的內容先當成還沒放行，才能以同一份計畫重新核對代碼。
	earlier := map[string]string{}
	for _, r := range records {
		if _, mine := s.releasing[r.Text]; r.Place == freed && !mine {
			earlier[r.Text] = r.Path
		}
	}
	p.released = maps.Clone(earlier)
	base, list, verified, refused := seen, []limitRecord(nil), false, false
settle: // 核對代碼之後重算一次
	seen = slices.Clone(base)
	var gone []origin
	p.gonePrivate, p.goneProjects, p.guards, p.lost, p.away = nil, map[string]bool{}, nil, false, map[[3]string]bool{}
	guarded, handled := map[string]bool{}, map[string]bool{}
	// satisfied 表示 guard 保護的內容在每一處現在的版本都是放行過的那一份，此時它才不再讓引用它的內容受限。
	// 現在的版本就是限制所用的同一份列舉：工作檔、每個 ref、每個工作樹的 HEAD 與索引、進行中的操作、stash，以及剛取得的遠端。
	satisfiedIn := func(r limitRecord, list []piece) bool {
		any := false
		for _, c := range list {
			if namedPrivate(c.path) || !r.covers(c) {
				continue
			}
			if _, free := p.released[contentKey(c)]; !free {
				return false
			}
			any = true
		}
		return any
	}
	satisfied := func(r limitRecord) bool { return satisfiedIn(r, now) }
	var away []origin // 工作檔都放行過、只有其他位置還有未確認版本的保護
	protect := func(r limitRecord) {
		if slices.ContainsFunc(p.guards, func(old limitRecord) bool { return old.key() == r.key() }) {
			return
		}
		if p.guards = append(p.guards, r); satisfied(r) {
			return
		}
		// 受限的名稱是它的識別與當時的檔案，加上受保護的內容現在所在的位置。檔案中的內容都放行過時不再算。
		names := []origin{{place: guard, id: r.ID}}
		if !handled[r.Path] {
			names = append(names, origin{place: guard, path: r.Path})
		}
		for _, c := range now {
			if r.covers(c) {
				names = append(names, origin{place: guard, path: c.path, id: c.ID})
			}
		}
		if guarded[cmp.Or(r.ID, r.Path)] = true; satisfiedIn(r, work) { // 來源還在，只是別處有未確認的版本
			p.away[r.key()] = true
			away = append(away, names...)
		} else {
			p.lost, gone = true, append(gone, names...)
		}
	}
	for _, r := range records {
		if r.Place == guard && satisfied(r) {
			handled[r.ID], handled[r.Path] = true, true // 放行的是那一筆，以及它當時所在的檔案
		}
	}
	for _, r := range records {
		if r.Place == guard {
			protect(r)
		}
	}
	// 換了識別、正文或檔案的同一筆，以新的樣子繼續保護。新的樣子又認得其他段落時一併加入，直到不再增加，
	// 否則同樣的內容下一次核對會多出保護，算出不同的代碼。
	for count := -1; count != len(p.guards); {
		count = len(p.guards)
		for _, r := range slices.Clone(p.guards) {
			for _, c := range work {
				if c.ID != "" && r.covers(c) {
					protect(limitRecord{Place: guard, Path: plainSource(c.path), ID: plainSource(c.ID), Text: guardText(c)})
				}
			}
		}
	}
	for _, r := range records {
		switch {
		case r.Place == guard, r.Place == freed:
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
	p.origins = traceOrigins(slices.Concat(seen, gone, away))
	if p.elsewhere = len(away) > 0; p.elsewhere {
		p.settled = traceOrigins(append(slices.Clone(seen), gone...))
	}
	if p.writers {
		p.hidden = traceWith(append(slices.Clone(seen), gone...), func(o origin) limit { // 這次對話不能查看的來源，沿著同一份來源關係傳遞
			if len(o.owners) > 0 {
				return forbidden
			}
			return unlimited
		})
		p.writable = traceWith(seen, func(o origin) limit {
			if len(o.writers) > 0 {
				return forbidden
			}
			return unlimited
		})
	}
	list = p.records(seen, gone)
	// 預覽與確認是同一個計算。預覽不保存任何東西。確認時每一次重新核對都要算出相同的代碼，
	// 代碼不符時這次算出的結果不保存。保存由 renew 在全部的執行條件都通過之後進行，見 keepPending。
	s.pending = nil
	if s.Release && !verified {
		plan := p.plan(now, disk, visible)
		switch {
		case s.ReleaseCode == "":
			return &NeedsConfirmation{plan.text}
		case s.ReleaseCode != plan.code && s.applied && !refused:
			// 附帶的預覽要與此刻單獨執行預覽相同，因此以已經保存的狀態重算一次。
			refused = true
			maps.Copy(p.released, s.releasing)
			goto settle
		case s.ReleaseCode != plan.code || refused:
			return &NeedsConfirmation{s.refusal() + plan.text}
		}
		if verified = true; s.applying {
			s.releasing = plan.free
			maps.Copy(p.released, plan.free)
			goto settle
		}
	}
	if chosen || slices.ContainsFunc(list, func(r limitRecord) bool { return len(r.Cites) > 0 }) { // 只有不會同步的檔案、沒有內容引用它們時不留紀錄
		s.pending = func() error { return keepLimits(s.RuntimeRoot, saved, list) }
	}
	return nil
}

// refusal 說明確認被拒時實際已經發生的事。提交的段數由 releasedInHead 以確認時記下的摘要核對，不知道的原因不說。
func (s *syncRun) refusal() string {
	const after = "之後內容又有變動，變動後的內容仍受保護，沒有繼續同步。請使用者依下列預覽重新確認。\n"
	switch total := len(s.releasing); {
	case !s.applied:
		return "代碼與目前的內容不符，沒有放行，也沒有繼續同步。請使用者依下列預覽重新確認。\n"
	case s.committed == total:
		return "先前確認的內容已經提交到本機，尚未送出。" + after
	case s.committed == 0:
		return "確認已經保存，但確認的內容沒有提交到本機。" + after
	default:
		return fmt.Sprintf("確認已經保存。確認的 %d 段內容中，%d 段已提交到本機，%d 段沒有提交。", total, s.committed, total-s.committed) + after
	}
}

// keepPending 保存 trace 算出的限制。確認放行時，取得記憶庫的鎖並通過全部的執行條件以後才保存，在那之前什麼都不寫。
func (s *syncRun) keepPending() error {
	if s.pending == nil || s.Release && !s.applying {
		return nil
	}
	err := s.pending()
	s.applied = s.applied || err == nil && len(s.releasing) > 0
	return err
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
	if p.writers {
		one.writers = p.access.owners(Write, c.Entry)
	}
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
	for key, file := range p.released {
		list = append(list, limitRecord{Place: freed, Path: file, Text: key})
	}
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
				if s.Release { // 預覽要說明每一個版本在哪裡
					s.policy.seenAt[contentKey(c)] = append(s.policy.seenAt[contentKey(c)], versionPlace(at.kind, at.place))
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
