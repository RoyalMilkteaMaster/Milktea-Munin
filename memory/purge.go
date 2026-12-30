package memory

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"
)

// PurgeReport 是徹底刪除的範圍，或執行後的結果。
type PurgeReport struct {
	Target  StoredEntry
	Library string // 記憶庫實際的位置
	Done    bool
	Code    string        // 代表這個範圍，範圍改變時不同
	Changed bool          // 提供了代碼，但範圍已改變
	Clear   []string      // Munin 能清除，或已經清除的副本
	Dailies []StoredEntry // Clear 中隨概覽清除的每日摘要，由 Munin 寫入，可能含同一天較早的進度
	Keep    []string      // Munin 無法清除或無法確認的副本
	Remaining
	Unmarked string // 有內容會從 Git 移除，卻沒有留下排除標記的原因
	Remote   RemoteState
}

// purgeScope 是確認代碼綁定的全部項目，其中任何一項改變都須重新確認。
type purgeScope struct {
	ID       string
	Library  string         // 記憶庫實際的位置
	Runtime  string         // 復原內容與匯入紀錄所在的本機狀態
	Access   AccessSettings // 全部授權設定
	Level    Level          // 這個對話的等級
	Clear    []purgeItem    // 要清除的每一項，包含隔離中的
	Unlisted []string       // 因授權不能處理或不能顯示的相關內容，只進入代碼，不輸出
	Commits  []string       // 含有這些內容的提交，以及已由哪個遠端追蹤
	Devices  []string       // 遠端設定與登記的設備
	Others   []string       // 列出但不清除的內容與其版本
	Text     []string       // 顯示給使用者的說明
}

type purgeItem struct {
	Batch, At         string // 所屬的遺忘，在記憶庫中時為空字串
	Path, Real        string
	ID, Version, Body string
}

// purgePlan 是一次盤點的結果與清除所需的內容。
type purgePlan struct {
	report  *PurgeReport
	target  StoredEntry
	list    []forgotten
	expired bool // 紀錄檔中還有期滿的內容，已不在 list
	found   map[int]bool
	start   int // found 中隔離內容的起點
	pieces  []StoredEntry
	current []StoredEntry // pieces 中位於記憶庫的部分
	stale   map[int]bool  // 留下來、但註解中有失效摘要的每日摘要，位置與 found 相同
	edits   []*fileEdit   // 記憶庫的全部改寫
	sources []string
}

// Purge 盤點一筆內容的副本。code 與目前範圍相符時才清除 Munin 能處理的部分，不留復原內容。
// 不改寫 Git 歷史，也不變更原始來源、其他設備與備份，只如實列出。
//
// 盤點可能較久，期間不阻擋使用者收緊授權。代碼相符後才持有授權設定的鎖，以當下的狀態完整再盤點一次，
// 仍然相符才清除，並持有到清除完成。
func Purge(r LifecycleRequest, code string) (_ *PurgeReport, err error) {
	defer conceal(r.RuntimeRoot, &err)
	w, unlock, err := r.openLibrary()
	if err != nil {
		return nil, err
	}
	defer unlock()
	history := &gitHistory{root: realPath(w.dataRoot)}
	p, err := w.planPurge(r, history)
	if err != nil {
		return nil, err
	}
	if code == p.report.Code {
		release, err := w.hold()
		if err != nil {
			return nil, err
		}
		defer release()
		if p, err = w.planPurge(r, history); err != nil {
			return nil, err
		}
	}
	if code != p.report.Code {
		p.report.Changed = code != ""
		return p.report, nil
	}

	rest := p.without()
	marks := w.marking(r.Device, p.current)
	p.report.Unmarked = marks.missing
	_, include, err := exclude(r.RuntimeRoot, p.sources, true, marks.edit())
	if err != nil {
		return nil, err
	}
	defer closeFolders(p.edits)
	if err := writeFiles(p.edits, nil); err != nil {
		return nil, errors.Join(err, include())
	}
	if len(p.list) > 0 || p.expired { // 原本就沒有紀錄時不改寫，留著的金鑰可能屬於暫時移走的紀錄
		err = saveForgotten(r.RuntimeRoot, rest)
	}
	if err != nil {
		return nil, errors.Join(err, include(), unwrite(p.edits))
	}
	p.report.Done, p.report.Remote = true, w.remote(p.target.Path, len(p.edits) > 0)
	w.reload()
	p.report.Remaining, _ = w.remaining(p.pieces, p.current)
	return p.report, nil
}

// planPurge 以 w 目前的授權與條目盤點範圍，不變更任何資料。
func (w *writer) planPurge(r LifecycleRequest, history *gitHistory) (*purgePlan, error) {
	list, expired, err := loadForgotten(r.RuntimeRoot, r.Now)
	if err != nil {
		return nil, err
	}

	// seeds 是這一筆在記憶庫與隔離中的所有版本。pool 先是記憶庫的條目，再依序是各次遺忘的內容。
	var seeds []StoredEntry
	e, missing := w.visibleByID(r.ID)
	if missing == nil {
		seeds = append(seeds, *e)
	} else if w.has(r.ID) || latest(list, r.ID) < 0 { // 只在隔離中時仍可清除，看不到的檔案列在 Remaining
		return nil, missing
	}
	pool := slices.Clone(w.entries)
	var batches []forgotten // 隔離內容所屬的遺忘，順序與 pool 相同
	for _, f := range list {
		for i, s := range f.Items {
			e := s.entry()
			if f.ID == r.ID && (i == 0 || !progressOf(f.Items[0].entry(), e)) { // 摘要的更正是使用者另寫的內容，不隨進度清除
				seeds = append(seeds, e)
			}
			pool, batches = append(pool, e), append(batches, f)
		}
	}
	w.kept = pool[len(w.entries):]
	if len(seeds) == 0 { // 只剩損壞的紀錄，不能確認範圍
		return nil, errDamaged
	}
	batch := func(i int) *forgotten {
		if i < len(w.entries) {
			return nil
		}
		return &batches[i-len(w.entries)]
	}
	scope := purgeScope{ID: r.ID, Library: history.root, Runtime: realPath(r.RuntimeRoot), Access: w.access.settings, Level: w.access.Level}
	denied := false
	allow := func(i int) bool {
		if w.checkWrite(pool[i].Path, pool[i].Entry, nil) == nil && w.canHandle(pool[i]) {
			return true
		}
		if denied = denied || batch(i) != nil; batch(i) == nil {
			scope.Unlisted = append(scope.Unlisted, pool[i].ID+" "+pool[i].Version())
		}
		return false
	}
	found := related(seeds, pool, allow)
	stale := map[int]bool{}
	for i, e := range pool {
		switch f := batch(i); {
		case found[i]:
		case e.ID == r.ID || f != nil && f.ID == r.ID: // 這一筆的所有版本，包含由其他遺忘持有的
			if allow(i) {
				found[i] = true
			}
		case progressOf(seeds[0], e) && withoutSum(e.raw) != e.raw && !e.automatic(): // 失效的摘要仍可用來猜出改動前的內容
			if allow(i) {
				stale[i] = true
			}
		}
	}
	report := &PurgeReport{Target: w.access.listed(seeds[0]), Library: scope.Library}
	if err := w.checkWrite(seeds[0].Path, seeds[0].Entry, nil); err != nil {
		return nil, err
	}
	if denied { // 不只清除其中一部分，也不沿用授權改變以前的確認
		return nil, &Restricted{"隔離中的復原內容有部分不允許這項操作，未變更任何資料"}
	}

	var changes []fileChange
	p := &purgePlan{report: report, target: seeds[0], list: list, expired: expired, found: found, start: len(w.entries), stale: stale}
	for i, x := range pool {
		if !found[i] && !stale[i] {
			continue
		}
		where, what, body := "記憶庫目前的內容", x.label(), x.Body
		if stale[i] {
			what, body = "使用者改過的每日摘要中失效的 progress_sum 欄位，其他內容不變", ""
		}
		item := purgeItem{Path: x.Path, Real: realPath(filepath.Join(w.dataRoot, x.Path)), ID: x.ID, Version: x.Version(), Body: body}
		if f := batch(i); f != nil {
			where = "隔離中的復原內容"
			item.Batch, item.At = f.ID, f.At.String()
		} else if stale[i] {
			changes = append(changes, w.change(x.Path, func(doc *Document) error { return dropSum(doc, x) }))
		} else {
			p.current, changes = append(p.current, x), append(changes, w.removal(&x))
		}
		if found[i] {
			p.pieces = append(p.pieces, x)
			if x.automatic() && x.ID != r.ID {
				report.Dailies = append(report.Dailies, w.access.listed(x))
			}
		}
		scope.Clear = append(scope.Clear, item)
		report.Clear = append(report.Clear, fmt.Sprintf("%s：%s，%s（識別 %s，版本 %.8s）", where, what, w.access.settings.known(x.Path), w.access.settings.id(x.ID), x.Version()))
	}
	if err := w.unique(p.current); err != nil {
		return nil, err
	}
	if p.edits, err = w.prepare(changes...); err != nil { // 不能清除時，預覽就要說明
		return nil, err
	}
	for _, f := range list {
		if f.damaged != nil {
			scope.Others = append(scope.Others, "damaged "+shortHash(string(f.damaged)))
			report.Keep = append(report.Keep, "隔離中的其他復原內容：有一次遺忘的紀錄已損壞，無法確認是否含相同資訊，"+DamagedHelp)
		}
	}
	if len(scope.Unlisted) > 0 {
		report.Keep = append(report.Keep, "相關內容：記憶庫中有部分因授權限制不能處理")
	}
	like := alikeTo(p.pieces)
	for i, e := range pool[p.start:] {
		if !found[i+p.start] && like.entry(e) {
			scope.Others = append(scope.Others, e.ID+" "+e.Version()+" "+batch(i+p.start).At.String())
			name := "有一筆因授權限制不能顯示"
			if w.access.offers(e) {
				name = "識別 " + w.access.settings.id(e.ID)
			}
			report.Keep = append(report.Keep, "隔離中的其他復原內容："+name+"，可能含相同資訊，期滿才移除")
		}
	}
	remaining, versions := w.remaining(p.pieces, p.current)
	report.Remaining, scope.Others = remaining, append(scope.Others, versions...)
	var copies, devices string
	copies, scope.Commits = history.copies(p.pieces)
	devices, scope.Devices = w.deviceCopies()
	p.sources = itemsOf(p.pieces)
	origins, err := originalCopies(r.RuntimeRoot, p.sources)
	if err != nil {
		return nil, err
	}
	report.Keep = append(append(append(report.Keep, copies, devices), origins...), "備份：系統備份、雲端硬碟與自行複製的副本，Munin 無法得知")
	scope.Text = slices.Concat(report.Clear, report.Keep)
	data, err := json.Marshal(scope)
	if err != nil {
		return nil, err
	}
	report.Code = shortHash(string(data))
	return p, nil
}

// without 是清除之後的隔離內容。sources 不再由其他遺忘持有，之後的復原就不會解除排除。
func (p *purgePlan) without() (rest []forgotten) {
	at := p.start
	for _, f := range p.list {
		var items []setAside
		for _, s := range f.Items {
			if p.stale[at] {
				s.Text = withoutSum(s.Text)
			}
			if !p.found[at] {
				items = append(items, s)
			}
			at++
		}
		if len(items) > 0 && items[0].entry().ID != f.Items[0].entry().ID { // 遺忘的對象已清除，留下的內容仍要能復原
			f.ID = items[0].entry().ID
		}
		f.Items = items
		purged := func(id string) bool { return slices.Contains(p.sources, id) }
		f.Excluded, f.Marked = slices.DeleteFunc(slices.Clone(f.Excluded), purged), slices.DeleteFunc(slices.Clone(f.Marked), purged)
		if len(items) > 0 || f.damaged != nil {
			rest = append(rest, f)
		}
	}
	return rest
}

// dropSum 移除 e 註解中失效的摘要，讀取後又有改動時不變更。
func dropSum(doc *Document, e StoredEntry) error {
	for i, s := range doc.sections {
		if s.entry != nil && s.raw == e.raw {
			doc.sections[i] = ParseDocument([]byte(withoutSum(s.raw))).sections[0]
			return nil
		}
	}
	return ErrVersionChanged
}

// label 說明清除的是什麼，不含標題與正文。
func (p StoredEntry) label() string {
	switch {
	case p.Kind == "history":
		return "歷史索引"
	case p.Status == "pending":
		return "待確認內容"
	case !p.deep() && p.Level == "red":
		return "重大禁止（紅燈），清除後不再生效"
	case !p.deep() && p.unclear == unclearLevel:
		return "等級無法辨識的條目，可能是重大禁止（紅燈），清除後不再生效"
	case p.automatic():
		return "Munin 寫入的每日摘要，整筆清除"
	case p.Kind == "daily":
		return "每日摘要"
	case p.Kind == "overview":
		return "專案概覽"
	}
	return "條目"
}

// gitHistory 盤點一個儲存庫的提交。提交集合相同時沿用先前的比對，持有鎖的再次盤點因此很快。
type gitHistory struct {
	root  string
	key   string
	found map[string]bool
}

// copies 說明本機 Git 歷史與遠端追蹤分支中是否有這些內容，bound 是相關的提交與追蹤它的遠端。只讀取，不連線。
// 正文不能出現在程序參數中，因此取出全部變更，在程式內比對，不使用 git log -S。
func (h *gitHistory) copies(entries []StoredEntry) (text string, bound []string) {
	if _, err := os.Lstat(filepath.Join(h.root, ".git")); err != nil {
		return "Git 歷史：記憶庫沒有 Git 歷史", nil
	}
	var texts []string
	for _, e := range entries {
		texts = append(texts, e.ID)
		for _, text := range needles(e)[1:] { // 識別加入以前手寫的同一段內容，以最長的一行比對
			longest := ""
			for line := range strings.SplitSeq(text, "\n") {
				if line = strings.TrimSpace(line); len(line) > len(longest) {
					longest = line
				}
			}
			if utf8.RuneCountInString(longest) >= 4 {
				texts = append(texts, longest)
			}
		}
	}
	const unknown = "Git 歷史：無法讀取，不能確認是否含有副本"
	commits, err := git(h.root, "rev-list", "--all", "--reflog")
	if err != nil {
		return unknown, nil
	}
	slices.Sort(commits)
	if key := shortHash(append(texts, commits...)...); h.found == nil || h.key != key {
		if h.found, err = commitsWith(h.root, texts); err != nil {
			h.found = nil
			return unknown, nil
		}
		h.key = key
	}
	bound = slices.Sorted(maps.Keys(h.found))
	remotes, err := git(h.root, "for-each-ref", "--format=%(refname)", "refs/remotes")
	if err != nil {
		return unknown, bound
	}
	pushed := map[string]bool{}
	for _, ref := range remotes {
		reached, err := git(h.root, "rev-list", ref)
		if err != nil {
			return unknown, bound
		}
		slices.Sort(reached)
		for _, id := range reached {
			if h.found[id] {
				pushed[id] = true
				bound = append(bound, ref+" "+id)
			}
		}
	}
	if len(h.found) == 0 {
		return "Git 歷史：本機的提交中沒有找到。只暫存而未提交過的內容，以及遠端尚未取回的提交，無法確認", bound
	}
	return fmt.Sprintf("Git 歷史：%d 個提交曾加入或變更這些內容，其中 %d 個已在遠端。Munin 不改寫歷史，舊提交仍可取回內容。要清除須由使用者自行改寫本機歷史、強制推送，並讓每台設備重新複製", len(h.found), len(pushed)), bound
}

// commitsWith 找出訊息或變更中含任一段文字的提交，涵蓋所有分支、標籤與 reflog。
// 設定以參數指明，結果不受使用者的 Git 設定影響。
func commitsWith(root string, texts []string) (map[string]bool, error) {
	const start = "\x00commit "
	cmd := gitCommand(root, "-c", "log.showRoot=true", "log", "--all", "--reflog", "--format=%x00commit %H%n%B",
		"--patch", "-m", "--unified=0", "--text", "--no-renames", "--no-ext-diff", "--no-textconv", "--no-color", "--inter-hunk-context=0", "--no-show-signature")
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	found, commit := map[string]bool{}, ""
	for reader := bufio.NewReader(out); err == nil; {
		var line string
		line, err = reader.ReadString('\n')
		if id, ok := strings.CutPrefix(line, start); ok {
			commit = strings.TrimSpace(id)
		} else if !strings.HasPrefix(line, "@@") && slices.ContainsFunc(texts, func(s string) bool { return strings.Contains(line, s) }) { // @@ 之後是沒有變更的前文
			found[commit] = true
		}
	}
	if err != io.EOF {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, err
	}
	return found, cmd.Wait()
}

// deviceCopies 的 bound 是遠端設定與登記的設備。遠端網址可能含憑證，不輸出。
func (w *writer) deviceCopies() (text string, bound []string) {
	if has, err := HasRemote(w.dataRoot); err != nil {
		return "其他設備：無法讀取遠端設定，不能確認", nil
	} else if !has {
		return "其他設備：未設定遠端。曾以其他方式複製記憶庫的設備，Munin 無法得知", nil
	}
	remotes, err := git(realPath(w.dataRoot), "remote", "-v")
	if err != nil {
		return "其他設備：無法讀取遠端設定，不能確認", nil
	}
	known, _ := filepath.Glob(filepath.Join(w.dataRoot, "keeper-devices", "*.json"))
	return fmt.Sprintf("其他設備：接入同一遠端的設備與遠端本身都可能有副本，記憶庫登記了 %d 台啟用 Keeper 的設備。離線或尚未連線的設備無法確認，目前檔案的移除須在同步後才會到達", len(known)), append(remotes, known...)
}

// originalCopies 列出已知的匯入來源。Munin 不變更平台的原生記憶、對話與文件。
func originalCopies(runtimeRoot string, items []string) (lines []string, err error) {
	config, err := readConfig(runtimeRoot)
	if err != nil {
		return nil, err
	}
	allowed, err := importSources(config)
	if err != nil {
		return nil, err
	}
	for _, id := range items {
		tag, _, _ := strings.Cut(id, ":")
		name, places := importFormats[tag].name, []string{}
		if isChat(id) {
			name = strings.TrimSuffix(tag, chatTag) + " 對話"
		}
		for _, s := range allowed {
			if f := importFormats[s.Format]; s.Format == tag || f.chats && f.ai+chatTag == tag {
				places = append(places, s.Path)
			}
		}
		where := "這台電腦目前沒有授權這類來源，無法確認位置"
		if len(places) > 0 {
			where = "可能的位置：" + strings.Join(places, "、")
		}
		lines = append(lines, fmt.Sprintf("原始來源：%s（%s），原文仍由來源保存，之後不再匯入。%s", name, id, where))
	}
	return append(lines, "原始來源：提到這件事的對話與平台原生記憶由各平台保存，須在該平台刪除"), nil
}
