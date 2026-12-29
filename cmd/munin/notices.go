package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"milktea-munin/keeper"
	"milktea-munin/memory"
	"milktea-munin/release"
)

// 通知模式是一般偏好 notify_mode 的值。
const (
	keyNotifyMode   = "notify_mode"
	noticeImportant = "important"
	noticeQuiet     = "quiet"
	noticeInstant   = "instant"
)

// weight 是一項通知的重要性。
type weight int

const (
	routine  weight = iota // 例行成功
	ordinary               // 待決事項與未完成的工作
	urgent                 // 資料可能遺失、外流或無法使用
)

func tells(mode string, w weight) bool {
	return w == urgent || mode == noticeInstant || w == ordinary && mode != noticeQuiet
}

// notice 只由固定文字、工作名稱、錯誤類別、版本與數量組成，不含內容、路徑或受限對象。
type notice struct {
	key    string // 重要性或失敗類別改變時須不同，才會重新告知
	weight weight
	count  int // 待決數量增加時才再次告知，其他通知為 1
	text   string
}

func init() {
	commands["notices"] = command{"依通知模式列出需要告知使用者的事項，已告知過的不重複，無事時不輸出", runNotices}
}

// noticeMode 取得適用的通知模式。設定無法讀取時依重要性處理，不因此漏報。
func noticeMode(runtimeRoot string, c memory.Context) string {
	access, err := memory.OpenAccess(runtimeRoot, c)
	if err != nil {
		return noticeImportant
	}
	return noticeModeOf(access)
}

func noticeModeOf(access *memory.Access) string {
	mode, _, err := access.Preference(keyNotifyMode, noticeImportant)
	if err != nil || mode != noticeQuiet && mode != noticeInstant {
		return noticeImportant
	}
	return mode
}

// printSavedNotice 依保存結果與通知模式，指示 AI 是否告知使用者，保存記憶的命令共用。
// requested 表示使用者明確要求記住。沒有新保存內容時不輸出，由命令說明實際結果。
func printSavedNotice(w io.Writer, runtimeRoot string, c memory.Context, requested, saved bool) {
	switch {
	case !saved:
	case requested:
		fmt.Fprintln(w, "通知：回覆使用者「已記在共同記憶庫」")
	case tells(noticeMode(runtimeRoot, c), routine):
		fmt.Fprintln(w, "通知：告知使用者已保存於本機")
	default:
		fmt.Fprintln(w, "通知：例行保存，不需告知使用者")
	}
}

var errAccessUnknown = errors.New("無法確認記憶授權，已停止存取。執行 munin memory-access 可查看原因")

// openLocalState 取得授權，並核對目前對話能否讀寫本機的設定與狀態。錯誤不含受限對象、路徑或設定內容。
// 同一次操作接著要讀取偏好時沿用這份授權。每次取得都會辨識專案，在未登記的大型 Git 儲存庫較慢。
func openLocalState(runtimeRoot string, c memory.Context, op memory.Operation) (*memory.Access, error) {
	access, err := memory.OpenAccess(runtimeRoot, c)
	if err != nil {
		return nil, errAccessUnknown
	}
	return access, access.Check(op, memory.Resource{Path: memory.LocalState})
}

// health 是各模組目前的實際狀態，設定入口與通知共用。
type health struct {
	library    *memory.InitReport
	libraryErr error
	pending    []memory.PendingEntry // 這次對話可讀的待確認記憶
	pendingErr error
	keeper     *keeper.Status
	keeperErr  error
	update     release.State
	updateErr  error
	sync       memory.SyncState
}

// inspect 沿用這次操作的授權列出待確認的記憶，不再次辨識專案。
func inspect(home, runtimeRoot string, access *memory.Access) (h health) {
	h.library, h.libraryErr = memory.Inspect(home, runtimeRoot)
	var enabled bool
	if h.pendingErr = memory.ReadConfigKey(runtimeRoot, "memory_enabled", &enabled); h.pendingErr == nil && enabled {
		h.pending, h.pendingErr = access.Pending()
	}
	k, err := newKeeper(runtimeRoot)
	if err == nil {
		k.ReadOnly = !mayWriteState(access)
		h.keeper, err = k.Inspect() // 確認可以提供結果後才由 tidyKeeper 整理
	}
	h.keeperErr = err
	h.update, h.updateErr = release.LoadState(runtimeRoot)
	h.sync, _ = memory.CurrentSyncState(context.Background(), runtimeRoot) // 可重建，下次同步會重寫
	return h
}

// tidyKeeper 在結果確定可以提供以後，整理 Keeper 停用後留在記憶庫的啟用紀錄。中途停止的命令與只能讀取的查詢因此沒有變更。
func tidyKeeper(runtimeRoot string, access *memory.Access, w io.Writer) {
	k, err := newKeeper(runtimeRoot)
	if err != nil {
		return // 讀取狀態時已回報
	}
	k.ReadOnly = !mayWriteState(access)
	status := new(keeper.Status)
	if status.Settings, err = k.Settings(); err != nil {
		return
	}
	k.Tidy(status)
	for _, gap := range status.Gaps {
		fmt.Fprintf(w, "缺口：%s\n", gap)
	}
}

// pendingKey 是待確認記憶的通知鍵開頭。無法列出時，已告知的紀錄須保留，否則其他對話會重複告知。
const pendingKey = "memory-pending:"

// pendingHidden 表示這次對話無權查看待確認的記憶，不能據此說沒有。
func (h health) pendingHidden() bool {
	var restricted *memory.Restricted
	return errors.As(h.pendingErr, &restricted)
}

// updateStale 表示紀錄屬於另一個版本，例如使用者已自行換過版本。
func (h health) updateStale() bool {
	return h.update.Current != "" && h.update.Current != version && h.update.Result != release.ResultUpdated
}

// synced 表示最近一次同步比 Keeper 的這項紀錄新，以它的結果為準。
func (h health) synced(t keeper.TaskStatus) bool {
	return t.Name == "git-sync" && h.sync.Time.After(t.LastRun)
}

func (h health) notices() (list []notice) {
	add := func(key string, w weight, format string, args ...any) {
		list = append(list, notice{key, w, 1, fmt.Sprintf(format, args...)})
	}
	if h.libraryErr != nil {
		add("config", urgent, "本機：設定無法讀取，記憶與維護可能停止運作")
	} else {
		if h.library.Unwritable {
			add("library", urgent, "本機：記憶庫目前無法寫入，新內容無法保存")
		}
		if h.library.Exposed {
			add("private", urgent, "隱私：本機限定內容已被 Git 追蹤，可能隨同步離開這台電腦")
		}
	}

	for _, p := range h.pending {
		// 每項各有一個鍵，才能分辨解決一項又新增一項。文字相同，顯示時合併為一行。
		id := sha256.Sum256([]byte(cmp.Or(p.Proposal.ID, p.Proposal.Path)))
		add(fmt.Sprintf("%s%x", pendingKey, id), ordinary, "待決：記憶待確認 %d 項，執行 munin memory-pending 查看並決定", len(h.pending))
	}
	if h.pendingErr != nil && !h.pendingHidden() && h.libraryErr == nil && !h.library.Unwritable {
		add(pendingKey+"error", ordinary, "記憶：無法確認有沒有待確認內容，執行 munin memory-pending 查看原因")
	}

	switch {
	case h.keeperErr != nil && h.libraryErr == nil:
		add("keeper", ordinary, "維護：無法讀取 Keeper 狀態")
	case h.keeper != nil:
		for _, t := range h.keeper.Tasks {
			if h.synced(t) {
				continue
			}
			switch text := fmt.Sprintf("待決：%s %d 項", t.Name, t.Decisions); {
			case t.Decisions == 0 || t.Name == updateJob: // 有新版本由版本狀態告知
			case len(t.Items) == t.Decisions:
				for _, id := range t.Items { // 與待確認的記憶相同，每項各有一個鍵，顯示時合併為一行
					add("decisions:"+t.Name+":"+id, ordinary, "%s，執行 munin keeper-status --pending 查看", text)
				}
			default:
				// shortcut: 沒有事項識別的工作只比較數量，舊事項換成等量新事項時不會再次告知，該工作提供識別後就會分辨。
				list = append(list, notice{"decisions:" + t.Name, ordinary, t.Decisions, text})
			}
			if t.Unfinished > 0 {
				list = append(list, notice{"unfinished:" + t.Name, ordinary, t.Unfinished, fmt.Sprintf("未完成安全核對：%s %d 項", t.Name, t.Unfinished)})
			}
			if t.Blocked != "" || !h.keeper.Settings.Enabled {
				continue
			}
			switch {
			case t.Result == keeper.Failed && t.Error == "storage":
				add("failed:"+t.Name+":"+t.Error, urgent, "本機：%s 無法儲存，尚未完成", t.Name)
			case t.Result == keeper.Failed && t.Name == "git-sync":
				add("failed:"+t.Name+":"+t.Error, ordinary, "遠端：尚未同步（%s），本機內容仍保留", t.Error)
			case t.Result == keeper.Failed && t.Name == updateJob && h.update.Result == release.ResultCheckFailed && !h.updateStale(): // 由版本狀態告知
			case t.Result == keeper.Failed:
				add("failed:"+t.Name+":"+t.Error, ordinary, "維護：%s 未完成（%s）", t.Name, t.Error)
			case t.Result == keeper.Done:
				add("done:"+t.Name+":"+t.LastRun.Format(time.RFC3339), routine, "維護：%s 已完成", t.Name)
			}
		}
		if agent := h.keeper.Settings.Agent; h.keeper.Stuck() {
			add("refused:"+agent, ordinary, "維護：%s 無權處理需要判斷的工作，沒有啟動，執行 munin keeper-status 查看原因", agent)
		}
		if h.keeper.Settings.Enabled && !h.keeper.Installed {
			add("schedule", ordinary, "維護：Keeper 已啟用，但未確認排程存在")
		}
	}
	if h.sync.Copies > 0 {
		list = append(list, notice{"copies:" + h.sync.CopiesID(), urgent, h.sync.Copies, fmt.Sprintf("隱私：%d 項內容已停止同步，舊提交、遠端歷史與其他設備仍可能保有副本。執行 munin memory-sync 查看", h.sync.Copies)})
	}
	if h.sync.Held > 0 { // 只靠自動同步的使用者看不到同步的輸出
		list = append(list, notice{"held", ordinary, h.sync.Held, fmt.Sprintf("同步：%d 個檔案沒有納入同步，或尚未套用其他設備的變更。執行 munin memory-sync 查看原因與下一步", h.sync.Held)})
	}
	if h.sync.Behind {
		add("behind", ordinary, "遠端：其他設備有新內容尚未合併，執行 munin memory-sync")
	}
	// 沒有啟用 Keeper 時，同步仍由工作開始、結束與重要變更觸發。
	if h.keeper == nil || !slices.ContainsFunc(h.keeper.Tasks, func(t keeper.TaskStatus) bool {
		return t.Name == "git-sync" && !t.LastRun.IsZero() && !h.synced(t)
	}) {
		if n := h.sync.Decisions - h.sync.Memories; n > 0 { // 記憶的衝突由待確認記憶告知
			list = append(list, notice{"decisions:git-sync", ordinary, n, fmt.Sprintf("待決：同步 %d 項，執行 munin memory-sync 查看", n)})
		}
		switch h.sync.Error {
		case "":
		case "storage":
			add("failed:git-sync:storage", urgent, "本機：Git 版本管理未能完成，記憶檔案仍保留，執行 munin memory-sync 查看原因")
		default:
			add("failed:git-sync:"+h.sync.Error, ordinary, "遠端：尚未同步（%s），本機內容仍保留", h.sync.Error)
		}
	}

	key := h.update.Result + ":" + h.update.Latest
	switch {
	case h.updateErr != nil:
		add("update", ordinary, "版本：無法讀取更新狀態")
	case h.updateStale():
	case h.update.Result == release.ResultAvailable:
		add(key, ordinary, "待決：有新版本 %s，確認後才更新", h.update.Latest)
	case h.update.Result == release.ResultRestoreFailed:
		add(key, urgent, "版本：%s", h.updateText())
	case h.update.Result == release.ResultUpdated, h.update.Result == release.ResultRolledBack:
		add(key, routine, "版本：%s", h.updateText())
	case h.update.Result != release.ResultNone && h.update.Result != release.ResultCurrent:
		add(key, ordinary, "版本：%s", h.updateText())
	}
	return list
}

func (h health) updateText() string {
	switch h.update.Result {
	case release.ResultCurrent:
		return "已是最新版本"
	case release.ResultAvailable:
		return "有新版本 " + h.update.Latest + " 待確認，尚未變更"
	case release.ResultUpdated:
		return "已更新為 " + h.update.Current
	case release.ResultRolledBack:
		return "已回復為 " + h.update.Current
	case release.ResultCheckFailed:
		return "無法檢查新版本，仍使用 " + h.update.Current
	case release.ResultDownloadFailed:
		return "更新失敗，未變更，仍使用 " + h.update.Current
	case release.ResultRestored:
		return "更新失敗，已恢復 " + h.update.Current
	case release.ResultRestoreFailed:
		return "更新失敗且未能恢復上一版，請執行 munin update 查看處理方式"
	}
	return "尚未檢查"
}

func runNotices(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("notices", flag.ContinueOnError)
	flags.SetOutput(stderr)
	context := contextFlags(flags)
	if err := flags.Parse(args); err != nil || flags.NArg() > 0 {
		return exitUsage
	}
	if os.Getenv(keeper.UnattendedEnv) != "" {
		return exitOK
	}
	home, runtimeRoot, err := localRoots()
	if err != nil {
		fmt.Fprintln(stderr, "失敗：", err)
		return exitFailed
	}
	if _, err := os.Stat(runtimeRoot); errors.Is(err, fs.ErrNotExist) {
		return exitOK // 尚未使用任何功能，不建立檔案
	}
	access, err := openLocalState(runtimeRoot, *context, memory.Read)
	if errors.Is(err, errAccessUnknown) {
		fmt.Fprintf(stdout, "需要告知使用者：\n  - 本機：%v\n", err)
		return exitFailed
	} else if err != nil {
		return exitOK // 隔離的對話不取得任何 Munin 狀態，留給其他對話告知
	}
	h := inspect(home, runtimeRoot, access)
	if err := tellOnce(runtimeRoot, access, h, stdout); err != nil {
		problem := "未能記錄已告知的事項"
		if restricted := (*memory.Restricted)(nil); errors.As(err, &restricted) {
			problem = "未列出需要告知的事項"
		}
		fmt.Fprintf(stderr, "%s，下次會再列出： %v\n", problem, err)
		return exitFailed
	}
	tidyKeeper(runtimeRoot, access, io.Discard) // 未能整理時由 settings 與 keeper-status 說明
	return exitOK
}

// tellOnce 輸出尚未告知的事項，確實送出後才記為已告知。已解決的事項從紀錄移除，再次發生時重新告知。
// 等待鎖的期間可能已改接記憶庫或收緊授權，因此在設定的鎖內核對後才輸出與記錄。
func tellOnce(runtimeRoot string, access *memory.Access, h health, w io.Writer) error {
	path, mode, notices := filepath.Join(runtimeRoot, "notices.json"), noticeModeOf(access), h.notices()
	unlock, err := memory.Lock(path + ".lock")
	if err != nil {
		if changed := access.CheckUnchanged(); changed != nil {
			return changed
		}
		return errors.Join(err, printNotices(w, mode, notices, nil, nil))
	}
	defer unlock()
	return memory.HoldConfig(runtimeRoot, func() error {
		if err := access.CheckUnchanged(); err != nil {
			return err
		}
		told, next := map[string]int{}, map[string]int{}
		data, err := memory.ReadRegular(path)
		if err == nil {
			err = json.Unmarshal(data, &told)
		}
		if err != nil {
			told = nil // 紀錄可重建，損壞時重新告知一次
		}
		if err := printNotices(w, mode, notices, told, next); err != nil {
			return err
		}
		for key, count := range told {
			if h.pendingErr != nil && strings.HasPrefix(key, pendingKey) {
				next[key] = count
			}
		}
		if maps.Equal(told, next) {
			return nil
		}
		if data, err = json.Marshal(next); err != nil {
			return err
		}
		return memory.WriteFileAtomic(path, append(data, '\n'))
	})
}

// printNotices 合併輸出比 told 新的事項，next 不是 nil 時記下目前已告知的數量，使用者看不到完整內容的不算。回傳 nil 表示內容已送出。
func printNotices(w io.Writer, mode string, notices []notice, told, next map[string]int) error {
	line := func(text string) string { return "  - " + text + "\n" }
	fresh := func(n notice) bool { return n.count > told[n.key] && tells(mode, n.weight) }
	var lines []string
	for _, n := range notices {
		if text := line(memory.MaskSecrets(n.text)); fresh(n) && !slices.Contains(lines, text) {
			lines = append(lines, text)
		}
	}
	sent := ""
	if len(lines) > 0 {
		deliver(w, "") // 與前面的背景分開遮蔽，背景中的起始標記才不會連通知一起遮住。背景的錯誤由出口回報
		var err error
		if sent, err = deliver(w, "需要告知使用者：\n"+strings.Join(lines, "")+"詳情可執行 munin settings 查看。\n"); err != nil {
			return err
		}
	}
	for _, n := range notices {
		count := min(n.count, told[n.key])
		if fresh(n) {
			if count = 0; strings.Contains(sent, line(n.text)) {
				count = n.count
			}
		}
		if count > 0 && next != nil {
			next[n.key] = count
		}
	}
	return nil
}
