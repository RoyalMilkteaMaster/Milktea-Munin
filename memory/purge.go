package memory

import (
	"errors"
	"fmt"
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
	var target StoredEntry
	var removed []StoredEntry
	report := &PurgeReport{}
	kept := slices.IndexFunc(list, func(f forgotten) bool { return f.ID == r.ID })
	e, missing := w.byID(r.ID)
	switch {
	case missing == nil:
		target = *e
	case kept >= 0:
		target = list[kept].Items[0].entry()
	default:
		return nil, missing
	}
	if err := w.checkWrite(target.Path, target.Entry, nil); err != nil {
		return nil, err
	}
	report.Target = target
	if missing == nil {
		var restricted bool
		removed, restricted = w.withDerived(target)
		for _, e := range removed {
			report.Clear = append(report.Clear, fmt.Sprintf("記憶庫目前的內容：%s（識別 %s，版本 %.8s）", e.Path, e.ID, e.Version()))
		}
		if restricted {
			report.Keep = append(report.Keep, "相關的候選或索引：有部分因授權限制不能處理")
		}
	}
	sources := itemsOf(append([]StoredEntry{target}, removed...))
	if kept >= 0 {
		for _, s := range list[kept].Items {
			sources = mergeSources(sources, sourceItems(s.entry())...)
		}
		report.Clear = append(report.Clear, "隔離中的復原內容："+filepath.Join(r.RuntimeRoot, forgottenFile))
	}
	report.Remaining = w.remaining(target, append(removed, target))
	report.Keep = append(report.Keep, gitCopies(w.dataRoot, target.Entry))
	report.Keep = append(report.Keep, w.deviceCopies())
	origins, err := originalCopies(r.RuntimeRoot, sources)
	if err != nil {
		return nil, err
	}
	report.Keep = append(report.Keep, origins...)
	report.Keep = append(report.Keep, "備份：系統備份、雲端硬碟與自行複製的副本，Munin 無法得知")

	parts := slices.Concat([]string{target.ID, target.Version()}, report.Clear, report.Keep, report.Files)
	for _, e := range report.Entries {
		parts = append(parts, e.ID+e.Version())
	}
	report.Code = shortHash(parts...)
	if report.Changed = code != "" && code != report.Code; code != report.Code {
		return report, nil
	}

	added, err := exclude(r.RuntimeRoot, sources, true)
	if err != nil {
		return nil, err
	}
	undo, err := w.takeOut(removed)
	if err != nil {
		_, undone := exclude(r.RuntimeRoot, added, false)
		return nil, errors.Join(err, undone)
	}
	rest, _ := release(slices.DeleteFunc(list, func(f forgotten) bool { return f.ID == r.ID }), sources)
	if err := saveForgotten(r.RuntimeRoot, rest); err != nil {
		_, undone := exclude(r.RuntimeRoot, added, false)
		return nil, errors.Join(err, undone, undo())
	}
	report.Done, report.Remote = true, w.remote(target.Path, len(removed) > 0)
	return report, nil
}

// gitCopies 說明本機 Git 歷史與遠端追蹤分支中是否有這筆內容。只讀取，不連線。
func gitCopies(dataRoot string, e Entry) string {
	root := realPath(dataRoot)
	if _, err := os.Lstat(filepath.Join(root, ".git")); err != nil {
		return "Git 歷史：記憶庫沒有 Git 歷史"
	}
	texts := []string{e.ID}
	longest := ""
	for line := range strings.SplitSeq(e.Body, "\n") {
		if line = strings.TrimSpace(line); len(line) > len(longest) {
			longest = line
		}
	}
	if utf8.RuneCountInString(longest) >= 4 { // 識別加入以前手寫的同一段內容
		texts = append(texts, longest)
	}
	search := func(refs ...string) (commits []string, err error) {
		for _, text := range texts {
			found, err := git(root, append([]string{"log", "--format=%H", "-S" + text}, refs...)...)
			if err != nil {
				return nil, err
			}
			commits = mergeSources(commits, found...)
		}
		return commits, nil
	}
	all, err := search("--all", "--reflog")
	pushed, failed := search("--remotes")
	switch {
	case err != nil || failed != nil:
		return "Git 歷史：無法讀取，不能確認是否含有副本"
	case len(all) == 0:
		return "Git 歷史：本機的提交中沒有找到。只暫存而未提交過的內容，以及遠端尚未取回的提交，無法確認"
	}
	return fmt.Sprintf("Git 歷史：%d 個提交曾加入或變更這筆內容，其中 %d 個已在遠端。Munin 不改寫歷史，舊提交仍可取回內容。要清除須由使用者自行改寫本機歷史、強制推送，並讓每台設備重新複製", len(all), len(pushed))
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
		lines = append(lines, fmt.Sprintf("原始來源：%s（%s），原文仍由來源保存。%s", name, id, where))
	}
	return append(lines, "原始來源：提到這件事的對話與平台原生記憶由各平台保存，須在該平台刪除"), nil
}
