package memory

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// CurrentSyncState 是最近一次同步的結果，另加上之後才改為本機限定的項目。只讀取，供通知使用。
func CurrentSyncState(ctx context.Context, runtimeRoot string) (SyncState, error) {
	state, err := ReadSyncState(runtimeRoot)
	if err != nil {
		return state, err
	}
	dataRoot, err := ConnectedDataRoot(runtimeRoot)
	if err != nil {
		return state, err
	}
	return trackCopies(ctx, dataRoot, state), nil
}

// CopiesID 辨識目前等待說明的項目，項目不同或說明過後再次出現時都會改變。只含次數與雜湊。
func (state SyncState) CopiesID() string {
	return fmt.Sprintf("%d-%s", state.Round, digest(strings.Join(slices.Sorted(slices.Values(state.Pending)), "\n"))[:16])
}

// trackCopies 找出目前屬於本機限定、但歷史或待套用版本中仍有的內容，把還沒說明的加入 Copies。
// 依目前的狀態判斷，不依賴哪個步驟造成，因此延後套用、切換同步內容或只讀取都不會遺漏。無法讀取時維持原有紀錄，由同步本身回報。
func trackCopies(ctx context.Context, dataRoot string, state SyncState) SyncState {
	p := newSyncPolicy(nil)
	if !HasRepository(dataRoot) || p.readPrivate(dataRoot) != nil {
		return state
	}
	found, mark := map[string]bool{}, ""
	if len(p.privateFiles) > 0 {
		repo := openRepository(ctx, dataRoot)
		refs, err := repo.line("for-each-ref", "--format=%(objectname)", "refs/remotes/", receivedRef)
		if err != nil {
			return state
		}
		tips := strings.Fields(refs + " " + repo.commit("HEAD"))
		slices.Sort(tips)
		moved := map[string]bool{} // 整個檔案移入 private/，共用的位置已經沒有
		for name := range p.privateFiles {
			_, err := os.Lstat(filepath.Join(dataRoot, filepath.FromSlash(name)))
			moved[name] = errors.Is(err, fs.ErrNotExist)
		}
		seen := slices.Clone(tips)
		for _, set := range []map[string]bool{p.privateIDs, p.privateText, moved} {
			for _, key := range slices.Sorted(maps.Keys(set)) {
				if seen = append(seen, digest(key)); set[key] {
					seen = append(seen, "+")
				}
			}
			seen = append(seen, "")
		}
		if mark = digest(strings.Join(seen, "\n")); mark == state.Scanned {
			return state
		}
		if found, err = p.copies(repo, slices.Compact(tips), moved); err != nil {
			return state
		}
	}
	state.Scanned = mark
	// 移回後再次改為限定時重新說明。還沒說明的仍計入 Copies，只是不再辨識是哪一項。
	gone := func(item string) bool { _, ok := found[item]; return !ok }
	state.Pending = slices.DeleteFunc(slices.Clone(state.Pending), gone)
	state.Told = slices.DeleteFunc(slices.Clone(state.Told), gone)
	for _, item := range slices.Sorted(maps.Keys(found)) {
		switch {
		case slices.Contains(state.Told, item), slices.Contains(state.Pending, item):
		case found[item]:
			state.Pending = append(state.Pending, item)
			state.Copies++
		default:
			state.Told = append(state.Told, item)
		}
	}
	return state
}

// copies 列出 tips 的歷史中目前屬於本機限定的項目。值為 false 表示同一項內容已用另一個項目計數。
// shortcut: 歷史或 private/ 有變動就重讀全部歷史，歷史很長而變慢時改為只讀新的提交。
func (p *syncPolicy) copies(repo *repository, tips []string, moved map[string]bool) (map[string]bool, error) {
	found := map[string]bool{}
	if len(tips) == 0 {
		return found, nil
	}
	files, err := repo.introduced(tips, "")
	if err != nil {
		return nil, err
	}
	files = slices.DeleteFunc(files, func(f introducedFile) bool { return !f.regular() || !classify(f.path).syncable() })
	all := gitTree{}
	for _, f := range files {
		all[f.id] = f.gitFile
	}
	if err := repo.load(all); err != nil {
		return nil, err
	}
	add := func(item string, counts bool) {
		item = digest(item)[:16]
		found[item] = found[item] || counts
	}
	entries := map[string]bool{} // 已以條目計數的檔案
	for _, f := range files {
		data := repo.contents[f.id]
		if classify(f.path).markdown() {
			for _, s := range ParseDocument(data).sections {
				switch same := p.privateText[sectionText(s)]; {
				case s.entry != nil && (same || p.privateIDs[s.entry.ID]):
					entries[f.path] = true
					add("條目\n"+s.entry.ID, true)
				case same:
					add("文字\n"+sectionText(s), !moved[f.path])
				}
			}
		} else if text := plainText(string(data)); p.privateText[text] {
			add("文字\n"+text, !moved[f.path])
		}
	}
	for _, f := range files {
		if moved[f.path] {
			add("檔案\n"+f.path, !entries[f.path])
		}
	}
	return found, nil
}
