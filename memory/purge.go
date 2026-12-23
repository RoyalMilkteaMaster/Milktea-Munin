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
	Done    bool
	Code    string   // 代表這個範圍，範圍改變時不同
	Changed bool     // 提供了代碼，但範圍已改變
	Clear   []string // Munin 能清除，或已經清除的副本
	Keep    []string // Munin 無法清除或無法確認的副本
	Remaining
	Remote RemoteState
}

// Purge 盤點一筆內容的副本。code 與目前範圍相符時才清除 Munin 能處理的部分，不留復原內容。
// 不改寫 Git 歷史，也不變更原始來源、其他設備與備份，只如實列出。
func Purge(r LifecycleRequest, code string) (*PurgeReport, error) {
	w, unlock, err := r.open()
	if err != nil {
		return nil, err
	}
	defer unlock()
	list, _, err := loadForgotten(r.RuntimeRoot, r.Now)
	if err != nil {
		return nil, err
	}

	// seeds 是這一筆在記憶庫與隔離中的所有版本。pool 先是記憶庫的條目，再依序是各次遺忘的內容。
	var seeds []StoredEntry
	e, missing := w.byID(r.ID)
	if missing == nil {
		seeds = append(seeds, *e)
	} else if slices.ContainsFunc(w.entries, func(e StoredEntry) bool { return e.ID == r.ID }) || latest(list, r.ID) < 0 {
		return nil, missing
	}
	pool := slices.Clone(w.entries)
	var batches []forgotten // 隔離內容所屬的遺忘，順序與 pool 相同
	for _, f := range list {
		for _, e := range f.entries() {
			if f.ID == r.ID {
				seeds = append(seeds, e)
			}
			pool, batches = append(pool, e), append(batches, f)
		}
	}
	batch := func(i int) *forgotten {
		if i < len(w.entries) {
			return nil
		}
		return &batches[i-len(w.entries)]
	}
	restricted, denied := false, false
	allow := func(i int) bool {
		if w.checkWrite(pool[i].Path, pool[i].Entry, nil) == nil {
			return true
		}
		restricted, denied = restricted || batch(i) == nil, denied || batch(i) != nil
		return false
	}
	found := related(seeds, pool, allow)
	for i, e := range pool {
		if f := batch(i); (f == nil && e.ID == r.ID || f != nil && f.ID == r.ID) && allow(i) {
			found[i] = whole(e)
		}
	}
	report := &PurgeReport{Target: seeds[0]}
	if err := w.checkWrite(report.Target.Path, report.Target.Entry, nil); err != nil {
		return nil, err
	}
	if denied { // 不只清除其中一部分，也不沿用授權改變以前的確認
		return nil, &Restricted{"隔離中的復原內容有部分不允許這項操作，未變更任何資料"}
	}

	// 代碼涵蓋每一項的位置、完整版本與遺忘時間，以及當下的授權。
	access, err := json.Marshal(w.access.settings)
	if err != nil {
		return nil, err
	}
	scope := []string{r.ID, string(access)}
	var pieces, current []piece
	for _, i := range slices.Sorted(maps.Keys(found)) {
		p, where := found[i], "記憶庫目前的內容"
		if f := batch(i); f != nil {
			where = "隔離中的復原內容"
			scope = append(scope, f.ID, f.At.String())
		} else {
			current = append(current, p)
		}
		pieces = append(pieces, p)
		scope = append(scope, p.Path, p.whole.Version(), p.Body)
		report.Clear = append(report.Clear, fmt.Sprintf("%s：%s，%s（識別 %s，版本 %.8s）", where, p.label(), p.Path, p.ID, p.whole.Version()))
	}
	if restricted {
		report.Keep = append(report.Keep, "相關內容：記憶庫中有部分因授權限制不能處理")
	}
	like := alikeTo(pieces)
	for i, e := range pool[len(w.entries):] {
		if _, cleared := found[i+len(w.entries)]; !cleared && like.entry(e) {
			name := "有一筆因授權限制不能顯示"
			if w.access.Check(Read, Resource{Path: e.Path, Scope: e.Scope}) == nil {
				name = "識別 " + e.ID
			}
			report.Keep = append(report.Keep, "隔離中的其他復原內容："+name+"，可能含相同資訊，期滿才移除")
		}
	}
	report.Remaining = w.remaining(pieces)
	report.Keep = append(report.Keep, gitCopies(w.dataRoot, contents(pieces)), w.deviceCopies())
	sources := itemsOf(contents(pieces))
	origins, err := originalCopies(r.RuntimeRoot, sources)
	if err != nil {
		return nil, err
	}
	report.Keep = append(append(report.Keep, origins...), "備份：系統備份、雲端硬碟與自行複製的副本，Munin 無法得知")
	scope = slices.Concat(scope, report.Clear, report.Keep, report.Files)
	for _, e := range report.Entries {
		scope = append(scope, e.ID+e.Version())
	}
	report.Code = shortHash(scope...)
	if report.Changed = code != "" && code != report.Code; code != report.Code {
		return report, nil
	}

	rest, err := without(list, found, len(w.entries), sources)
	if err != nil {
		return nil, err
	}
	added, err := exclude(r.RuntimeRoot, sources, true)
	if err != nil {
		return nil, err
	}
	undo, err := w.rewrite(takeOuts(current))
	if err != nil {
		_, undone := exclude(r.RuntimeRoot, added, false)
		return nil, errors.Join(err, undone)
	}
	if err := saveForgotten(r.RuntimeRoot, rest); err != nil {
		_, undone := exclude(r.RuntimeRoot, added, false)
		return nil, errors.Join(err, undone, undo())
	}
	report.Done, report.Remote = true, w.remote(report.Target.Path, len(current) > 0)
	w.reload()
	report.Remaining = w.remaining(pieces)
	return report, nil
}

// without 是清除 found 之後的隔離內容，found 的鍵由 start 起依序對應 list 的內容。
// sources 不再由其他遺忘持有，之後的復原就不會解除排除。
func without(list []forgotten, found map[int]piece, start int, sources []string) (rest []forgotten, err error) {
	for _, f := range list {
		var items []setAside
		for _, s := range f.Items {
			p, cleared := found[start]
			start++
			if cleared && p.left == nil {
				continue
			}
			if cleared {
				if s.Text, err = p.left.markdown(); err != nil {
					return nil, err
				}
			}
			items = append(items, s)
		}
		f.Items = items
		f.Excluded = slices.DeleteFunc(slices.Clone(f.Excluded), func(id string) bool { return slices.Contains(sources, id) })
		if len(items) > 0 {
			rest = append(rest, f)
		}
	}
	return rest, nil
}

// label 說明清除的是什麼，不含標題與正文。
func (p piece) label() string {
	switch {
	case p.left != nil:
		return "每日摘要中的相同進度"
	case p.Kind == "history":
		return "歷史索引"
	case p.Status == "pending":
		return "待確認內容"
	case !p.deep() && p.Level == "red":
		return "重大禁止（紅燈），清除後不再生效"
	case !p.deep() && p.unclear == unclearLevel:
		return "等級無法辨識的條目，可能是重大禁止（紅燈），清除後不再生效"
	case p.Kind == "daily":
		return "每日摘要"
	case p.Kind == "overview":
		return "專案概覽"
	}
	return "條目"
}

// gitCopies 說明本機 Git 歷史與遠端追蹤分支中是否有這些內容。只讀取，不連線。
// 正文不能出現在程序參數中，因此取出全部變更，在程式內比對，不使用 git log -S。
func gitCopies(dataRoot string, entries []StoredEntry) string {
	root := realPath(dataRoot)
	if _, err := os.Lstat(filepath.Join(root, ".git")); err != nil {
		return "Git 歷史：記憶庫沒有 Git 歷史"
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
	all, err := commitsWith(root, texts)
	pushed, failed := git(root, "rev-list", "--remotes")
	if err != nil || failed != nil {
		return "Git 歷史：無法讀取，不能確認是否含有副本"
	}
	if len(all) == 0 {
		return "Git 歷史：本機的提交中沒有找到。只暫存而未提交過的內容，以及遠端尚未取回的提交，無法確認"
	}
	remote := 0
	for _, id := range pushed {
		if all[id] {
			remote++
		}
	}
	return fmt.Sprintf("Git 歷史：%d 個提交曾加入或變更這些內容，其中 %d 個已在遠端。Munin 不改寫歷史，舊提交仍可取回內容。要清除須由使用者自行改寫本機歷史、強制推送，並讓每台設備重新複製", len(all), remote)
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

func (w *writer) deviceCopies() string {
	if has, err := HasRemote(w.dataRoot); err != nil {
		return "其他設備：無法讀取遠端設定，不能確認"
	} else if !has {
		return "其他設備：未設定遠端。曾以其他方式複製記憶庫的設備，Munin 無法得知"
	}
	known, _ := filepath.Glob(filepath.Join(w.dataRoot, "keeper-devices", "*.json"))
	return fmt.Sprintf("其他設備：接入同一遠端的設備與遠端本身都可能有副本，記憶庫登記了 %d 台啟用 Keeper 的設備。離線或尚未連線的設備無法確認，目前檔案的移除須在同步後才會到達", len(known))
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
