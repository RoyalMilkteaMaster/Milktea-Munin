package memory

import (
	"path"
	"path/filepath"
	"slices"
)

// 排除記號讓「不再匯入這個對話」跟著記憶庫走，另一台匯入或重建索引時才不會讓遺忘的內容回來。
// 它沿用條目的格式，只有對話識別與原本那一筆的範圍，沒有標題、正文、主題或路徑，也不會被當成記憶提供。
//
// 記號只由提交產生：條目原本就在上一次提交中，這次被移除，而且是由這台的遺忘或徹底刪除移出的（見 importedItem.Gone）。
// 識別因此一定早就在 Git，沒有進過 Git 的內容（本機限定、受隔離或還沒提交的）不會因為遺忘而留下任何資訊。

// exclusionFolder 在封存區，memory-only 時也和正式記憶一起同步。每筆一個檔案，才不會被其他內容擋住，復原時也只移除自己的。
const exclusionFolder = "archive/excluded"

// exclusionID 由移除的那一筆決定，因此兩台遺忘同一筆時是同一個記號，遺忘同一對話的不同條目時各有一個，全部復原才解除。
func exclusionID(entry string) string { return "m-" + shortHash("排除", entry) }

// markExcluded 為 p 將移除、由遺忘或徹底刪除移出的條目寫下記號，回傳是否寫了檔案。須持有記憶庫鎖。
func (s *syncRun) markExcluded(p *localPlan) (marked bool, err error) {
	record, err := loadImportRecord(s.RuntimeRoot)
	if err != nil {
		return false, err
	}
	kept := map[string]bool{} // 提交之後仍在的條目，搬到其他檔案的不是移除
	for name := range p.tree {
		if _, changed := p.put[name]; !changed && classify(name).markdown() {
			for _, e := range ParseDocument(s.repo.content(p.tree, name)).Entries() {
				kept[e.ID] = true
			}
		}
	}
	for _, data := range p.put {
		for _, e := range ParseDocument(data).Entries() {
			kept[e.ID] = true
		}
	}
	var edits []*fileEdit
	for name := range p.put {
		if !classify(name).markdown() {
			continue
		}
		for _, e := range ParseDocument(s.repo.content(p.tree, name)).Entries() {
			e = judge(markdown{name: name, real: name}, e)
			chats := slices.DeleteFunc(sourceItems(StoredEntry{e, name}), func(id string) bool { return !slices.Contains(record[id].Gone, e.ID) })
			if len(chats) == 0 || e.Excluded || kept[e.ID] || s.policy.privateIDs[e.ID] {
				continue
			}
			mark := Entry{ID: exclusionID(e.ID), Title: "不再匯入的對話", Kind: "decision", Scope: e.Scope, Sources: chats, Status: "archived", Excluded: true}
			text, err := mark.markdown()
			if err != nil {
				return false, err
			}
			at, data := path.Join(exclusionFolder, mark.ID+".md"), []byte(text+"\n")
			if current, err := readOptional(filepath.Join(s.repo.root, filepath.FromSlash(at))); err != nil {
				return false, err
			} else if current != nil || viaLink(s.repo.root, at) {
				continue // 能不能進 Git 由重新計算的 plan 判定，和其他檔案相同
			}
			if edit, held := s.edit(at, nil, data); held == nil {
				edits = append(edits, edit)
			}
		}
	}
	defer closeFolders(edits)
	return len(edits) > 0, writeFiles(edits, nil)
}

// splitExcluded 分開記號與記憶，查找、匯入、遺忘與清除都不會把記號當成一筆。
func splitExcluded(all []StoredEntry) (entries, marks []StoredEntry) {
	for _, e := range all {
		if e.Excluded {
			marks = append(marks, e)
		} else {
			entries = append(entries, e)
		}
	}
	return entries, marks
}

// addExcluded 把記憶庫中的記號併入 record。只在記憶體中使用，不寫回這台的紀錄，記號由同步移除後就不再排除。
func (w *writer) addExcluded(record importRecord) {
	for _, mark := range w.excluded {
		for _, id := range chatsOf(mark.Entry) {
			item := record[id]
			item.Excluded = true
			record[id] = item
		}
	}
}

// excludedElsewhere 表示 e 是歷史索引，而它的對話另有不屬於 f 的記號，也就是同一對話的其他內容在另一台遺忘。
func excludedElsewhere(marks []StoredEntry, f forgotten, e StoredEntry) bool {
	return e.Kind == "history" && slices.ContainsFunc(marks, func(mark StoredEntry) bool {
		return overlaps(chatsOf(mark.Entry), chatsOf(e.Entry)) &&
			!slices.ContainsFunc(f.entries(), func(own StoredEntry) bool { return exclusionID(own.ID) == mark.ID })
	})
}
