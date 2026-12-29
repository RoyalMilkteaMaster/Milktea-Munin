package memory

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// CurrentSyncState 是最近一次同步的結果，另加上之後才改為本機限定的項目。只讀取，供通知使用。
func CurrentSyncState(ctx context.Context, runtimeRoot string) (_ SyncState, err error) {
	defer conceal(runtimeRoot, &err)
	state, err := ReadSyncState(runtimeRoot)
	if err != nil {
		return state, err
	}
	dataRoot, err := ConnectedDataRoot(runtimeRoot)
	if err != nil {
		return state, err
	}
	return trackCopies(ctx, dataRoot, state, nil), nil
}

// CopiesID 辨識目前等待說明的項目，供通知記下告知過哪些。只含雜湊。
func (state SyncState) CopiesID() string {
	var items []string
	for _, item := range state.Pending {
		items = append(items, strings.TrimPrefix(item, "-"))
	}
	slices.Sort(items)
	return digest(strings.Join(items, "\n"))[:16]
}

// trackCopies 找出目前屬於本機限定、但歷史或待套用版本中仍有的內容，把還沒說明的加入 Copies。
// 依目前的狀態判斷，不依賴哪個步驟造成，因此延後套用、切換同步內容或只讀取都不會遺漏。無法讀取時維持原有紀錄，由同步本身回報。
//
// Pending 的每一項是「內容的雜湊@出現時的 Checks」。讀取與同步每次核對後 Checks 加一，因此移回後經過核對再移入就是新的項目，
// 即使先前只由 notices 看過、沒有存檔。相同的存檔一定得到相同的結果，notices 與之後的存檔因此一致。
// 說明前就移回的項目，以及同步中停止追蹤的檔案，開頭加上 -，仍須說明但不再對應目前的內容。
func trackCopies(ctx context.Context, dataRoot string, state SyncState, disk diskCache) SyncState {
	p := newSyncPolicy(nil)
	if disk != nil { // 同一次同步讀過的 private/ 檔案不再重讀
		p.disk = disk
	}
	dataRoot, err := filepath.EvalSymlinks(dataRoot) // 與同步一樣只解開一次，見 syncRun.root
	if err != nil || !HasRepository(dataRoot) || p.readPrivate(dataRoot) != nil {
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
			// 上層經過連結時只在記憶庫之內解開：離開記憶庫的連結之下有沒有同名的檔案，不由記憶庫決定，一律算已經沒有。
			dir, base := path.Split(name)
			if real, ok, _ := p.diskTree.resolve(dir, p.diskLinks); ok {
				_, err := os.Lstat(filepath.Join(dataRoot, filepath.FromSlash(real), base))
				moved[name] = errors.Is(err, fs.ErrNotExist)
			} else {
				moved[name] = true
			}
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
	gone := func(item string) bool { _, ok := found[item]; return !ok }
	state.Told = slices.DeleteFunc(slices.Clone(state.Told), gone) // 移回後再次改為限定時重新說明
	state.Pending = slices.Clone(state.Pending)
	waiting := map[string]bool{}
	for i, item := range state.Pending {
		name, _, _ := strings.Cut(item, "@")
		if waiting[name] = true; !strings.HasPrefix(item, "-") && gone(name) {
			state.Pending[i] = "-" + item
		}
	}
	for _, item := range slices.Sorted(maps.Keys(found)) {
		switch {
		case slices.Contains(state.Told, item), waiting[item]:
		case found[item]:
			state.Pending = append(state.Pending, fmt.Sprintf("%s@%d", item, state.Checks))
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
			for _, s := range parseSections(string(data)).sections {
				switch same, who := p.privateText[sectionText(s)], identityOf(s); {
				case who != nil && (same || p.privateIDs[who.ID]):
					entries[f.path] = true
					add("條目\n"+who.ID, true)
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
