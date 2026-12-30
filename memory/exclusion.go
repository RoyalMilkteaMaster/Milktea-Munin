package memory

import (
	"context"
	"errors"
	"maps"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// 排除標記讓「不再匯入這個對話」跟著記憶庫走，另一台匯入或重建索引時才不會讓遺忘的內容回來。
// 一個對話一個檔案，名稱是對話識別的雜湊，內容固定，因此兩台各自留下的完全相同，沒有衝突，也不屬於任何一台。
//
// 標記只存在於 Git 的提交：同步直接放進提交，判斷時也只看提交，不讀也不寫工作目錄。那裡的同名檔案、連結或資料夾都是使用者的，
// 不影響結果。每台以自己的匯入紀錄為準：Mark 還在就在每次同步確保標記存在，由留下它的那次遺忘復原時才改為 Unmark 並移除。
// 徹底刪除與期滿後沒有遺忘持有它，之後任何復原都不會解除，與 Excluded 相同（見 forgotten.Marked）。

// exclusionFolder 在封存區。它以外的檔案與欄位都不是標記。
const exclusionFolder = "archive/excluded"

var exclusionFiles = regexp.MustCompile(`^` + exclusionFolder + `/[0-9a-f]{16}\.json$`)

func exclusionFile(chat string) string {
	return exclusionFolder + "/" + shortHash("excluded", chat) + ".json"
}

func exclusionData(name string) []byte {
	return []byte(`{"version":1,"excluded":"` + strings.TrimSuffix(path.Base(name), ".json") + `"}` + "\n")
}

// exclusions 是有效的標記，以檔案名稱為鍵。
type exclusions map[string]bool

func (m exclusions) has(chat string) bool { return m[exclusionFile(chat)] }

// marksIn 是 tree 中位置與內容都完整的標記，其他檔案不算。
func (r *repository) marksIn(tree gitTree) (exclusions, error) {
	files, marks := gitTree{}, exclusions{}
	for name, file := range tree {
		if classify(name) == classExcluded && file.regular() {
			files[name] = file
		}
	}
	err := r.load(files)
	for name := range files {
		if err == nil && toLF(string(r.content(files, name))) == string(exclusionData(name)) {
			marks[name] = true
		}
	}
	return marks, err
}

// marksAt 是一個提交中的標記，commit 為空字串時沒有。
func (r *repository) marksAt(commit string) (exclusions, error) {
	tree, err := r.tree(commit)
	if err != nil {
		return nil, err
	}
	return r.marksIn(tree)
}

// ours 是 commits 中屬於這個記憶庫的。Mark 與 Unmark 記下當時的提交，改接另一個記憶庫後對話的識別才不會帶過去。
func (r *repository) ours(commits ...string) (map[string]bool, error) {
	found := map[string]bool{}
	if len(commits) == 0 {
		return found, nil
	}
	out, err := r.run([]byte(strings.Join(commits, "\n")+"\n"), "cat-file", "--batch-check")
	for line := range strings.Lines(string(out)) {
		if fields := strings.Fields(line); len(fields) == 3 && fields[1] == "commit" {
			found[fields[0]] = true
		}
	}
	return found, err
}

// loadExclusions 是現在有效的標記：這台已提交的，加上已取得、還沒合併的其他提交新增的。這台已復原、還沒提交移除的不算。
// 沒有設定遠端時不讀取，也不執行 Git。設定了遠端而讀不到時是錯誤，不能當成沒有標記。
func loadExclusions(runtimeRoot, dataRoot string) (marks exclusions, err error) {
	has, err := remoteConfigured(dataRoot)
	if err == nil && has {
		marks, err = openRepository(context.Background(), dataRoot).exclusions(runtimeRoot)
	}
	if err != nil {
		err = told("記憶庫的 Git 無法讀取，不能確認哪些對話已經在其他設備遺忘，因此匯入與歷史查閱先停止。請確認這個環境可以執行 Git、儲存庫沒有損壞", err)
		(&syncRun{SyncRequest: SyncRequest{RuntimeRoot: runtimeRoot}, dataRoot: dataRoot, result: &SyncResult{}}).conceal(&err) // Git 的訊息可能含檔名
		return nil, err
	}
	return marks, nil
}

func (r *repository) exclusions(runtimeRoot string) (exclusions, error) {
	head, err := r.line("rev-parse", "--verify", "--quiet", "HEAD")
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) && exit.ExitCode() == 1 { // 還沒有任何提交
		head, err = "", nil
	}
	if err != nil {
		return nil, err
	}
	marks, err := r.marksAt(head)
	if err != nil {
		return nil, err
	}
	// 紀錄讀不出來時不知道復原了哪些，因此都算還沒復原。
	if record, err := loadImportRecord(runtimeRoot); err == nil {
		for id, item := range record {
			if len(item.Unmark) == 0 || !marks.has(id) {
				continue
			}
			here, err := r.ours(item.Unmark...)
			if err != nil {
				return nil, err
			}
			if len(here) > 0 {
				delete(marks, exclusionFile(id))
			}
		}
	}
	refs, err := r.line("for-each-ref", "--format=%(objectname)", "refs/heads/", "refs/remotes/")
	if err == nil && strings.Contains(r.warning, "ignoring broken ref") { // 損壞的分支只有警告，HEAD 指向它時又與還沒有提交的樣子相同
		err = &gitError{"for-each-ref", r.warning, errors.New("分支的紀錄損壞")}
	}
	if err != nil {
		return nil, err
	}
	tips := strings.Fields(refs)
	slices.Sort(tips)
	for _, tip := range slices.Compact(tips) {
		base := ""
		if tip != head && head != "" {
			base, _ = r.line("merge-base", head, tip) // 沒有共同歷史時為空字串
		}
		if tip == head || tip == base {
			continue
		}
		before, err := r.marksAt(base)
		if err != nil {
			return nil, err
		}
		after, err := r.marksAt(tip)
		if err != nil {
			return nil, err
		}
		for name := range after {
			if !before[name] { // 原本就有的，由 HEAD 決定是否已復原
				marks[name] = true
			}
		}
	}
	return marks, nil
}

var indexBody = regexp.MustCompile(`^- 來源：([^\n]+)\n- 期間：\S+ 至 \S+，\d+ 則訊息\n- 原文：munin memory-history \S+$`)

// retires 表示 e 是有標記的對話由程式寫成的索引，讀取時不提供。檔案不變，標記移除後就恢復。
// 使用者改過標題或正文的是使用者的內容，照常提供。
func (m exclusions) retires(e Entry) bool {
	chats, body := chatsOf(e), indexBody.FindStringSubmatch(strings.TrimSpace(e.Body))
	return e.Kind == "history" && e.Status == "active" && e.Reason == "" && isCurrentIndex(e) && isGenericTitle(e.Title) && body != nil && isGenericTitle(body[1]) &&
		len(chats) > 0 && !slices.ContainsFunc(chats, func(id string) bool { return !m.has(id) })
}

// marking 是一次遺忘或徹底刪除新留下的標記。
type marking struct {
	added   []string // 這次才須有標記的對話
	head    string   // 當時的提交
	ours    map[string]bool
	missing string // 有內容會從 Git 移除，卻沒有留下標記的原因
}

const (
	unknownRange = "目前無法判定同步的範圍（執行 munin memory-sync 可查看原因）"
	limitedChat  = "同一個對話有內容屬於本機限定或受授權限制"
	otherRunner  = "這份記憶庫由另一個執行環境（例如 Windows 或 WSL）負責 Git，它不知道這次遺忘"

	markStays = "這份記憶庫由另一個執行環境負責 Git，因此排除標記還在，其他設備仍不匯入這個對話。改由這個環境負責（munin memory-sync --take-over）並同步後才會移除"
)

// edit 是記下它們的改寫，沒有時為 nil。
func (m marking) edit() func(importRecord) {
	if len(m.added) == 0 {
		return nil
	}
	return func(record importRecord) {
		for _, id := range m.added {
			item := record[id]
			item.Mark, item.Unmark = append(slices.Clone(item.Mark), m.head), without(item.Unmark, m.ours)
			record[id] = item
		}
	}
}

// without 移除 gone 中的項目，沒有剩下時為 nil。
func without(list []string, gone map[string]bool) []string {
	var left []string
	for _, one := range list {
		if !gone[one] {
			left = append(left, one)
		}
	}
	return left
}

// marking 在移出 pieces 以前判定，只讀取。對話的識別已隨其中一筆提交過，而且移出的內容都不是本機限定、隔離或受保護時才留下標記。
// 移除由哪個對話送出都一樣，因此以不屬於任何對話的身分判定，與 Keeper 相同。
func (w *writer) marking(device func() string, pieces []StoredEntry) (m marking) {
	root := realPath(w.dataRoot)
	if !slices.ContainsFunc(itemsOf(pieces), isChat) || !HasRepository(root) {
		return m
	}
	outside := Context{AI: None, Account: None, Project: None, Environment: w.access.viewer().Environment, Ephemeral: "0"}
	s := &syncRun{SyncRequest: SyncRequest{RuntimeRoot: w.access.runtimeRoot, Context: outside}, dataRoot: w.dataRoot, root: root,
		repo: openRepository(context.Background(), root), result: &SyncResult{}, preview: true}
	access, err := s.authorize()
	if err == nil {
		s.policy, err = openSyncPolicy(s.RuntimeRoot, root, access, diskCache{})
	}
	if err == nil {
		err = s.trace()
	}
	m.head = s.repo.commit("HEAD")
	tree, treeErr := s.repo.tree(m.head)
	if err = errors.Join(err, treeErr); err == nil {
		err = s.repo.load(tree)
	}
	record, recordErr := loadImportRecord(s.RuntimeRoot)
	if errors.Join(err, recordErr) != nil {
		return marking{missing: unknownRange}
	}
	committed := map[string][]string{}
	for name := range tree {
		s.eachItem(tree, name, func(entry, chat string) { committed[entry] = append(committed[entry], chat) })
	}
	var commits []string
	for _, id := range itemsOf(pieces) {
		commits = append(append(commits, record[id].Mark...), record[id].Unmark...)
	}
	if m.ours, err = s.repo.ours(commits...); err != nil {
		return marking{missing: unknownRange}
	}
	here := func(commit string) bool { return m.ours[commit] }
	var leaving []string
	blocked := map[string]bool{}
	for _, p := range pieces {
		limited := s.policy.limited(p)
		for _, id := range sourceItems(p) {
			blocked[id] = blocked[id] || limited
			// 復原後還沒提交就再次遺忘時，提交中沒有這一筆，但標記還在
			if slices.Contains(committed[p.ID], id) || slices.ContainsFunc(record[id].Unmark, here) {
				leaving = mergeSources(leaving, id)
			}
		}
	}
	for _, id := range leaving {
		if blocked[id] {
			m.missing = limitedChat
		} else if !slices.ContainsFunc(record[id].Mark, here) {
			m.added = append(m.added, id)
		}
	}
	if len(leaving) > 0 && m.missing == "" && runsElsewhere(root, device) {
		m.missing = otherRunner
	}
	return m
}

// runsElsewhere 表示記憶庫的 Git 由同一台電腦的另一個執行環境負責，它有自己的匯入紀錄。
func runsElsewhere(root string, device func() string) bool {
	if device == nil || !HasRepository(root) {
		return false
	}
	runner, err := readRegular(filepath.Join(gitDir(root), executorFile))
	return err == nil && strings.TrimSpace(string(runner)) != device()
}

// eachItem 逐一取出 tree 中一個記憶檔案的條目與它來自的對話，內容須已載入。
func (s *syncRun) eachItem(tree gitTree, name string, each func(entry, chat string)) {
	if !classify(name).markdown() || !tree[name].regular() {
		return
	}
	for _, part := range parseSections(string(s.repo.content(tree, name))).sections {
		if e := identityOf(part); e != nil {
			for _, id := range sourceItems(StoredEntry{Entry: *e, Path: name}) {
				if isChat(id) {
					each(e.ID, id)
				}
			}
		}
	}
}

// limited 表示 e 是本機限定、受授權限制或受保護的內容。只因文字含路徑等原因而不能同步的不算。
func (p *syncPolicy) limited(e StoredEntry) bool {
	name, data := filepath.ToSlash(e.Path), []byte(e.raw)
	return p.privateIDs[e.ID] || p.privateLink(name) || p.restricted(name, data) != nil || p.origins.of(e.Sources) != unlimited ||
		slices.ContainsFunc(piecesOf(name, data), p.staysLocal)
}

// unmark 是復原之後的紀錄改寫：chats 的標記由下一次提交移除，在那以前這台也不再當成已排除。沒有時為 nil。
func unmark(chats []string) func(importRecord) {
	if len(chats) == 0 {
		return nil
	}
	return func(record importRecord) {
		for _, id := range chats {
			if item := record[id]; len(item.Mark) > 0 {
				item.Mark, item.Unmark = nil, mergeSources(item.Unmark, item.Mark...)
				record[id] = item
			}
		}
	}
}

// planMarks 把這台須有的標記放進提交，並移除已經復原的。標記放不進去時，需要它的移除也不提交。
func (s *syncRun) planMarks(p *localPlan) error {
	if !s.policy.memoryEnabled {
		return nil
	}
	kept, removed := map[string]bool{}, map[string][]string{} // 對話 → 移除了它的條目的檔案
	for _, data := range p.put {
		for _, part := range parseSections(string(data)).sections {
			if e := identityOf(part); e != nil {
				kept[e.ID] = true
			}
		}
	}
	for name := range p.put {
		s.eachItem(p.tree, name, func(entry, chat string) {
			if !kept[entry] {
				removed[chat] = append(removed[chat], name)
			}
		})
	}
	record, err := loadImportRecord(s.RuntimeRoot)
	if err != nil { // 在 openSyncPolicy 核對之後才損壞
		return err
	}
	marks, err := s.repo.marksIn(p.tree)
	if err != nil {
		return err
	}
	var commits []string
	for id, item := range record {
		if commits = append(commits, item.Unmark...); !marks.has(id) {
			commits = append(commits, item.Mark...)
		}
	}
	ours, err := s.repo.ours(commits...)
	if err != nil {
		return err
	}
	here := func(commit string) bool { return ours[commit] }
	for id, item := range record {
		name := exclusionFile(id)
		switch _, taken := p.tree[name]; {
		case !marks[name] && slices.ContainsFunc(item.Mark, here):
			if !taken && !collides(p.tree, name) {
				p.put[name] = exclusionData(name)
				continue
			}
			for _, at := range mergeSources([]string{name}, removed[id]...) {
				delete(p.put, at)
				p.hold(at, "", noMark)
			}
		case slices.ContainsFunc(item.Unmark, here):
			if p.unmarked = append(p.unmarked, id); marks[name] {
				p.put[name] = nil
			}
		}
	}
	return nil
}

// collides 表示 tree 中有檔案或連結占用 name 的上層，或 name 是資料夾，兩者不能在同一個提交。
func collides(tree gitTree, name string) bool {
	return tree[exclusionFolder].id != "" || tree[path.Dir(exclusionFolder)].id != "" ||
		anyKey(tree, func(other string) bool { return strings.HasPrefix(other, name+"/") })
}

var noMark = held("移除了這台遺忘的內容，但 Git 的提交中已有使用者的檔案或連結占用 " + exclusionFolder + " 的位置，不能留下排除標記，其他設備之後會再匯入它，因此這項移除沒有提交也沒有推送。Munin 不變更那個檔案。請使用者以 Git 把它移走並提交，再重新同步")

// clearUnmark 記下 chats 的標記已由這台移除，之後其他設備再留下的就不是它的。須持有記憶庫鎖，並在提交之後才呼叫。
func (s *syncRun) clearUnmark(chats []string) error {
	if len(chats) == 0 {
		return nil
	}
	var commits []string
	record, err := loadImportRecord(s.RuntimeRoot)
	for _, id := range chats {
		commits = append(commits, record[id].Unmark...)
	}
	ours, oursErr := s.repo.ours(commits...)
	if err = errors.Join(err, oursErr); err != nil {
		return err
	}
	return updateImportRecord(s.RuntimeRoot, func(record importRecord) {
		for _, id := range chats {
			item := record[id]
			item.Unmark = without(item.Unmark, ours)
			if record[id] = item; item.same(importedItem{}) {
				delete(record, id)
			}
		}
	})
}

// keepMarks 在合併的結果 next 留下這台仍需要、另一方卻移除的標記，復原的一台才不會讓其他設備的遺忘失效。
func (s *syncRun) keepMarks(next, ours gitTree) error {
	marks, err := s.repo.marksIn(ours)
	if err != nil {
		return err
	}
	maps.DeleteFunc(marks, func(name string, _ bool) bool { return next[name].id != "" })
	if len(marks) > 0 {
		record, err := loadImportRecord(s.RuntimeRoot)
		if err != nil {
			return err
		}
		for id, item := range record {
			if !marks.has(id) {
				continue
			}
			here, err := s.repo.ours(item.Mark...)
			if err != nil {
				return err
			}
			if len(here) > 0 {
				next[exclusionFile(id)] = ours[exclusionFile(id)]
			}
		}
	}
	for name := range next {
		if classify(name) == classExcluded && collides(next, name) {
			return &NeedsConfirmation{"兩台設備已提交的內容中，一方有排除標記，另一方有檔案或連結占用 " + exclusionFolder + " 的位置，無法合併。Munin 不變更那個檔案，請使用者以 Git 把它移走並提交後再同步"}
		}
	}
	return nil
}
