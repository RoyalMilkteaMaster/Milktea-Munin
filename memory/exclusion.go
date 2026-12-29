package memory

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// 排除記號讓「不再匯入這個對話」跟著記憶庫走，另一台匯入或重建索引時才不會讓遺忘的內容回來。
// 一個對話一個檔案，名稱是對話識別的雜湊，內容固定，因此兩台各自留下的完全相同，沒有衝突，也不屬於任何一台。
//
// 每台以自己的匯入紀錄為準：還有遺忘沒有復原（見 importedItem.Gone），每次同步都確保記號存在，全部復原才移除。
// 記號不是條目，只憑位置與完整內容認得，讀取、遺忘與合併條目都碰不到它。

// exclusionFolder 在封存區。它以外的檔案與欄位都不是記號。
const exclusionFolder = "archive/excluded"

var exclusionFiles = regexp.MustCompile(`^` + exclusionFolder + `/[0-9a-f]{16}\.json$`)

func exclusionFile(chat string) string {
	return exclusionFolder + "/" + shortHash("excluded", chat) + ".json"
}

func exclusionData(name string) []byte {
	return []byte(`{"version":1,"excluded":"` + strings.TrimSuffix(path.Base(name), ".json") + `"}` + "\n")
}

// exclusions 是記憶庫中有效的記號，以檔案名稱為鍵。
type exclusions map[string]bool

func (m exclusions) has(chat string) bool { return m[exclusionFile(chat)] }

// ownFolder 表示記號的位置是記憶庫內的實際資料夾，或還沒有建立。不是時不讀也不寫，連結通到哪裡不由記憶庫決定。
func ownFolder(root string) bool {
	info, err := os.Lstat(filepath.Join(root, filepath.FromSlash(exclusionFolder)))
	return !viaLink(root, exclusionFolder) && (errors.Is(err, fs.ErrNotExist) || err == nil && info.IsDir())
}

// loadExclusions 讀取記憶庫的記號。位置是連結或檔案時不讀它，改以 Git 中已取得的為準。
func loadExclusions(dataRoot string) (exclusions, error) {
	root, marks := realPath(dataRoot), exclusions{}
	if !ownFolder(root) {
		if !HasRepository(root) {
			return marks, nil
		}
		repo := openRepository(context.Background(), root)
		tree, err := repo.tree(repo.commit("HEAD"))
		maps.DeleteFunc(tree, func(name string, file gitFile) bool { return classify(name) != classExcluded || !file.regular() })
		if err == nil {
			err = repo.load(tree)
		}
		for name := range tree {
			marks[name] = bytes.Equal(repo.content(tree, name), exclusionData(name))
		}
		return marks, err
	}
	files, err := os.ReadDir(filepath.Join(root, filepath.FromSlash(exclusionFolder)))
	if errors.Is(err, fs.ErrNotExist) {
		return marks, nil
	}
	for _, file := range files {
		name := exclusionFolder + "/" + file.Name()
		if classify(name) != classExcluded || !file.Type().IsRegular() {
			continue
		}
		data, readErr := readRegular(filepath.Join(root, filepath.FromSlash(name)))
		if err = errors.Join(err, readErr); readErr == nil {
			marks[name] = toLF(string(data)) == string(exclusionData(name))
		}
	}
	return marks, err
}

var indexBody = regexp.MustCompile(`^- 來源：([^\n]+)\n- 期間：\S+ 至 \S+，\d+ 則訊息\n- 原文：munin memory-history \S+$`)

// retires 表示 e 是有記號的對話由程式寫成的索引，讀取時不提供。檔案不變，記號移除後就恢復。
// 使用者改過標題或正文的是使用者的內容，照常提供。
func (m exclusions) retires(e Entry) bool {
	chats, body := chatsOf(e), indexBody.FindStringSubmatch(strings.TrimSpace(e.Body))
	return e.Kind == "history" && e.Status == "active" && e.Reason == "" && isCurrentIndex(e) && isGenericTitle(e.Title) && body != nil && isGenericTitle(body[1]) &&
		len(chats) > 0 && !slices.ContainsFunc(chats, func(id string) bool { return !m.has(id) })
}

// marking 是一次遺忘或徹底刪除須留下記號的對話，與其中移出的條目。
type marking struct {
	gone    map[string][]string
	head    string // 當時的提交，用來確認之後仍是同一個記憶庫
	unknown bool   // 無法判定，沒有留下記號
}

// record 是記下它們的改寫，沒有時為 nil。
func (m marking) record() func(importRecord) {
	if len(m.gone) == 0 {
		return nil
	}
	return func(record importRecord) {
		for id, entries := range m.gone {
			item := record[id]
			item.Gone, item.Library = mergeSources(item.Gone, entries...), m.head
			record[id] = item
		}
	}
}

// marking 在移出 pieces 以前判定。只有已提交、而且現在仍能同步的內容才留下記號：本機限定、隔離、受保護或沒有提交過的，識別不會因此進 Git。
// 移除由哪個對話送出都一樣，因此以不屬於任何對話的身分判定，與 Keeper 相同。
func (w *writer) marking(pieces []StoredEntry) (m marking) {
	root := realPath(w.dataRoot)
	if !slices.ContainsFunc(itemsOf(pieces), isChat) || !HasRepository(root) {
		return m
	}
	outside := Context{AI: None, Account: None, Project: None, Environment: w.access.viewer().Environment, Ephemeral: "0"}
	s := &syncRun{SyncRequest: SyncRequest{RuntimeRoot: w.access.runtimeRoot, Context: outside}, dataRoot: w.dataRoot, root: root,
		repo: openRepository(context.Background(), root), result: &SyncResult{}}
	access, err := s.authorize()
	if err == nil {
		s.policy, err = openSyncPolicy(s.RuntimeRoot, root, access)
	}
	if err == nil {
		err = s.trace()
	}
	head := s.repo.commit("HEAD")
	tree, treeErr := s.repo.tree(head)
	if err = errors.Join(err, treeErr); err == nil {
		err = s.repo.load(tree)
	}
	if err != nil {
		return marking{unknown: true}
	}
	committed := map[string][]string{}
	for name, file := range tree {
		if classify(name).markdown() && file.regular() {
			for _, e := range ParseDocument(s.repo.content(tree, name)).Entries() {
				committed[e.ID] = append(committed[e.ID], sourceItems(StoredEntry{Entry: e, Path: name})...)
			}
		}
	}
	m.gone, m.head = map[string][]string{}, head
	blocked := map[string]bool{}
	for _, p := range pieces {
		barred := s.policy.privateIDs[p.ID] || s.policy.barred(filepath.ToSlash(p.Path), []byte(p.raw)) != nil
		for _, id := range sourceItems(p) {
			switch {
			case !isChat(id):
			case barred:
				blocked[id] = true
			case slices.Contains(committed[p.ID], id):
				m.gone[id] = append(m.gone[id], p.ID)
			}
		}
	}
	maps.DeleteFunc(m.gone, func(id string, _ []string) bool { return blocked[id] })
	return m
}

// unmark 是放回 back 之後的紀錄改寫，與因此不再需要的記號。沒有記下它們時都是 nil。
func unmark(runtimeRoot, dataRoot string, back []string) (record func(importRecord), edits []*fileEdit, err error) {
	before, err := loadImportRecord(runtimeRoot)
	if err != nil {
		return nil, nil, err
	}
	s := &syncRun{repo: &repository{root: realPath(dataRoot)}}
	marked := false
	for id, item := range before {
		if !overlaps(item.Gone, back) {
			continue
		}
		if marked = true; len(missing(back, item.Gone)) > 0 || !ownFolder(s.repo.root) || viaLink(s.repo.root, exclusionFile(id)) {
			continue
		}
		name := exclusionFile(id)
		data, err := readOptional(filepath.Join(s.repo.root, filepath.FromSlash(name)))
		if err != nil {
			return nil, nil, err
		}
		if data != nil {
			edits = append(edits, s.replaceFile(name, data, nil))
		}
	}
	if !marked {
		return nil, nil, nil
	}
	return func(record importRecord) {
		for id, item := range record {
			if !overlaps(item.Gone, back) {
				continue
			}
			if item.Gone = missing(back, item.Gone); len(item.Gone) == 0 {
				item.Gone, item.Library = nil, ""
			}
			if record[id] = item; item.same(importedItem{}) {
				delete(record, id)
			}
		}
	}, edits, nil
}

// wantedMarks 是這台還有遺忘沒有復原、因此須存在的記號，值是移出的條目。
func wantedMarks(runtimeRoot string) (map[string][]string, error) {
	record, err := loadImportRecord(runtimeRoot)
	wanted := map[string][]string{}
	for id, item := range record {
		if len(item.Gone) > 0 {
			wanted[exclusionFile(id)] = item.Gone
		}
	}
	return wanted, err
}

// placeMarks 補上這台須有的記號。寫不進去時不在這裡處理，需要它的移除由 unmarked 擋下。須持有記憶庫鎖。
func (s *syncRun) placeMarks() {
	record, err := loadImportRecord(s.RuntimeRoot)
	if err != nil || !ownFolder(s.repo.root) {
		return
	}
	for id, item := range record {
		name := exclusionFile(id)
		if len(item.Gone) == 0 || viaLink(s.repo.root, name) {
			continue
		}
		if data, err := readOptional(filepath.Join(s.repo.root, filepath.FromSlash(name))); err != nil || data != nil {
			continue
		}
		if s.repo.commit(item.Library) == "" { // 已改接另一個記憶庫，識別不帶過去
			continue
		}
		edits := []*fileEdit{s.replaceFile(name, nil, exclusionData(name))}
		_ = writeFiles(edits, nil)
		closeFolders(edits)
	}
}

// unmarked 保留這台遺忘、卻沒有記號一起提交的移除。只有移除了對話的條目時才需要匯入紀錄，讀不出來就不能判定，因此停止。
func (s *syncRun) unmarked(p *localPlan) error {
	kept := map[string]bool{}
	for name, data := range p.put {
		if classify(name).markdown() {
			for _, e := range ParseDocument(data).Entries() {
				kept[e.ID] = true
			}
		}
	}
	var wanted map[string][]string
	for _, name := range slices.Sorted(maps.Keys(p.put)) {
		if !classify(name).markdown() {
			continue
		}
		for _, e := range ParseDocument(s.repo.content(p.tree, name)).Entries() {
			for _, id := range sourceItems(StoredEntry{Entry: e, Path: name}) {
				if !isChat(id) || kept[e.ID] {
					continue
				}
				if wanted == nil {
					var err error
					if wanted, err = wantedMarks(s.RuntimeRoot); err != nil {
						return err
					}
				}
				mark := exclusionFile(id)
				data, changed := p.put[mark]
				if _, there := p.tree[mark]; !slices.Contains(wanted[mark], e.ID) || changed && data != nil || !changed && there {
					continue
				}
				if _, there := p.put[name]; there {
					delete(p.put, name)
					p.hold(name, "", noMark)
				}
				p.receives = p.receives || ownFolder(s.repo.root) // 還沒放上記號，下次同步就會處理
			}
		}
	}
	return nil
}

var noMark = held("移除了這台遺忘的內容，但 " + exclusionFolder + " 是連結或無法寫入，不能留下排除記號，其他設備之後會再匯入它，因此這項移除沒有提交也沒有推送。把它改回記憶庫內可以寫入的實際資料夾，再重新同步")

// mergeLibrary 合併三份內容。另一方移除、這台卻仍需要的記號留下，復原的一台才不會讓其他設備的遺忘失效。
func (s *syncRun) mergeLibrary(base, ours, theirs map[string][]byte) (*merged, error) {
	m, err := mergeLibrary(base, ours, theirs, s.shown, s.policy.privateIDs)
	if err != nil {
		return nil, err
	}
	var wanted map[string][]string
	for name, data := range ours {
		if classify(name) != classExcluded || data == nil || theirs[name] != nil {
			continue
		}
		if wanted == nil {
			if wanted, err = wantedMarks(s.RuntimeRoot); err != nil {
				return nil, err
			}
		}
		if wanted[name] != nil {
			m.files[name] = data
		}
	}
	return m, nil
}
