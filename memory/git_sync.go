package memory

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

// SyncEvent 是要求同步的時機。
type SyncEvent string

const (
	SyncManual    SyncEvent = "manual"    // 使用者要求
	SyncStart     SyncEvent = "start"     // 對話開始，只在有遠端時處理
	SyncEnd       SyncEvent = "end"       // 工作結束
	SyncChange    SyncEvent = "change"    // 重要變更，沒有變更時不連線
	SyncReconnect SyncEvent = "reconnect" // 恢復連線
	SyncSchedule  SyncEvent = "schedule"  // Keeper 的定期補同步
)

// SyncEvents 是可用的時機，第一個是預設。
var SyncEvents = []SyncEvent{SyncManual, SyncStart, SyncEnd, SyncChange, SyncReconnect, SyncSchedule}

// RemoteSynced 只在遠端確認收到這次的內容後使用。
const RemoteSynced RemoteState = "已同步"

// SyncRequest 是一次同步要求。
type SyncRequest struct {
	RuntimeRoot string
	Context     Context
	Device      string // 這個執行環境的設備識別，Windows 與 WSL 不同
	Event       SyncEvent

	Remote       string // 使用者本人的私人遠端的位址或既有名稱，空字串表示沿用
	TakeOver     bool   // 改由這個環境執行 Git
	CleanHistory bool   // 只送出目前內容，未送出的舊提交留在本機
	Confirmed    bool   // 使用者本人已確認上述變更，或確認大量刪除
	ReceiveOnly  bool   // 只取得其他設備的內容，不提交也不推送，供唯讀命令使用

	Timeout time.Duration // 連線的總時限
	Now     time.Time
}

// Held 是沒有同步的檔案。Path 為空字串時，原因涉及授權限制。
type Held struct {
	Path, Reason string // 記憶庫有受限的內容時 Path 是空的，Reason 是固定的分類，Count 是這一類有幾個檔案
	Incoming     bool   // 其他設備的變更，沒有寫進這台電腦
	Limited      bool   // 授權限制，只計數量
	Count        int
	name         string
	gone         bool // 來源已經找不到
}

// SyncResult 分開描述本機與遠端實際發生的事。
type SyncResult struct {
	Skipped   string // 沒有執行的原因，此時其他欄位除 Remote 外皆為空
	Checked   bool   // 本機變更已檢查並保存到 Git
	Committed bool   // 這次建立了提交
	Fetched   bool   // 這台已有遠端的全部提交
	Received  bool   // 這次取得了其他設備的變更
	Pushed    bool   // 這次推送了內容
	Behind    bool   // 遠端有新內容，須由完整的同步合併
	Remote    RemoteState
	Failure   *SyncFailure // 遠端沒有完成的原因，本機內容仍保留
	Question  string       // 須由使用者決定才能繼續
	Conflicts int          // 這次新增的待確認衝突
	Decisions int          // 尚待使用者決定的事項總數
	Memories  int          // 其中屬於記憶的衝突，也列在 munin memory-pending
	Held      []Held
	Notes     []string
}

// SyncFailure 是遠端未完成的原因。
type SyncFailure struct {
	Kind string // offline、auth、timeout、storage 或 other
	Err  error
}

// SyncState 是最近一次同步的結果，存在 .munin/sync.json，不含路徑與內容。各時間只在該動作完成時更新。
type SyncState struct {
	Time      time.Time `json:"time,omitzero"`
	Success   time.Time `json:"success,omitzero"`   // 完整的同步完成
	Fetched   time.Time `json:"fetched,omitzero"`   // 連線確認這台已有遠端的全部提交，沒有新提交時也更新
	Committed time.Time `json:"committed,omitzero"` // 建立提交
	Pushed    time.Time `json:"pushed,omitzero"`    // 遠端收到新的提交
	Error     string    `json:"error,omitempty"`
	Decisions int       `json:"decisions,omitempty"`
	Memories  int       `json:"memories,omitempty"` // Decisions 中由待確認記憶依授權告知的
	Reported  int       `json:"reported,omitempty"` // 已交給 Keeper 的數量
	Held      int       `json:"held,omitempty"`     // 沒有同步的檔案數，包含沒有套用的
	Behind    bool      `json:"behind,omitempty"`   // 遠端有尚未合併的內容
	Copies    int       `json:"copies,omitempty"`   // 已停止同步、但其他位置仍可能有副本的項目，使用者要求同步時說明後歸零
	Pending   []string  `json:"pending,omitempty"`  // Copies 的各個項目，見 trackCopies
	Told      []string  `json:"told,omitempty"`     // 已說明過的項目
	Scanned   string    `json:"scanned,omitempty"`  // 上次核對時的內容，相同時不必重做
	Checks    int       `json:"checks,omitempty"`   // 核對並保存過幾次，見 trackCopies
}

const (
	syncStateFile     = "sync.json"
	syncRetryInterval = 5 * time.Minute // 連不上時，保存記憶不必每次都等待逾時
	syncAttempts      = 4
)

// ReadSyncState 讀取最近一次同步的結果，從未同步時為零值。
func ReadSyncState(runtimeRoot string) (s SyncState, err error) {
	defer conceal(runtimeRoot, &err)
	data, err := readRegular(filepath.Join(runtimeRoot, syncStateFile))
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err == nil {
		err = json.Unmarshal(data, &s)
	}
	return s, err
}

// syncRun 是一次同步的執行狀態。
type syncRun struct {
	SyncRequest
	dataRoot   string
	root       string // 記憶庫的實體位置。prepare 只解開一次，Git 與同步的每一種列舉、判定都用它，否則各自解開可能不是同一處
	repo       *repository
	policy     *syncPolicy
	result     *SyncResult
	copies     int
	withheld   map[string]*heldReason // 沒有寫進這台電腦的變更
	left       map[string]gitFile     // withheld 中其他設備有改動的
	unsent     bool                   // 本機有遠端沒有的提交
	local      bool                   // 已設為純本機
	retried    bool                   // 剛才無法連線，這次沒有再試
	address    string                 // 這次使用的遠端位址，連線以前為空字串
	parsed     map[string][]piece     // 見 pieces
	past       []piece                // 見 pastPieces
	pastLocal  map[string]bool        // 算出 past 時的本機限定文字，改變時重算
	pastLinks  []origin               // 歷史中的符號連結，見 everyVersion
	versions   []introducedFile       // 見 everyVersion
	versionsOf []string
	disk       diskCache
	unknown    bool // 授權不明：一建立就是，只有 authorize 成功才清掉，每次等鎖以前再設一次。這時輸出取保守的一邊，見 restricts
	gone       bool // 尚未送出的歷史有內容引用已經找不到的來源
	preview    bool // 只判定，不保存任何紀錄，見 trace
}

const remoteMeaning = "接入同一遠端的設備會取得全部已同步內容與歷史，已送出的內容無法收回。"

// SyncLibrary 保存可同步的變更到本機 Git，已設定私人遠端時再與它同步。
// 錯誤表示本機沒有完成。遠端的問題列在結果中，兩者不混為一談。
func SyncLibrary(ctx context.Context, r SyncRequest) (_ *SyncResult, err error) {
	defer conceal(r.RuntimeRoot, &err)
	s := &syncRun{SyncRequest: r, result: &SyncResult{Remote: RemoteNone}, unknown: true}
	defer func() { s.conceal(&err) }()
	skipped, err := s.prepare(ctx)
	if err == nil && (skipped != "" || s.result.Question != "") {
		err = s.updateCopies(ctx)
	}
	if err != nil || skipped != "" {
		s.result.Skipped = skipped
		return s.result, err
	}
	if s.result.Question != "" {
		return s.result, nil
	}
	lock := Lock
	if r.Event != SyncManual {
		lock = TryLock
	}
	s.unknown = true // 等這把鎖的期間授權可能改變：取得後由 execute 開頭的 renew 重新核對，取不到就停在不明
	unlock, err := lock(filepath.Join(r.RuntimeRoot, "sync.lock"))
	if errors.Is(err, ErrLocked) && r.Event != SyncManual {
		s.result.Skipped = "另一個同步正在進行，由它一併處理"
		return s.result, nil
	}
	if err != nil {
		return nil, err
	}
	defer unlock()

	state, err := ReadSyncState(r.RuntimeRoot)
	if err != nil {
		state = SyncState{} // 可重建
	}
	state = trackCopies(ctx, s.root, state, s.disk) // 同步可能放回同名的檔案，之前之後各核對一次
	err = s.execute(state)
	state = trackCopies(ctx, s.root, state, s.disk)
	outside := 0
	for _, name := range slices.Sorted(maps.Keys(s.withheld)) {
		if s.withheld[name].outside {
			outside++
			continue
		}
		held := heldFile(name, "", s.withheld[name])
		_, held.Incoming = s.left[name] // 只有這台改過的，其他設備沒有版本可以查看
		s.report(held)
	}
	if outside > 0 {
		s.note(fmt.Sprintf("%d 個其他設備的變更不在目前選擇的同步內容內，沒有寫進這台電腦", outside))
	}
	// 每一句只說實際存在的事：紀錄中真的有標為 gone 的來源才提到它，有保護才提到保護。
	if s.policy != nil && (s.gone || slices.ContainsFunc(s.result.Held, func(h Held) bool { return h.gone })) {
		if s.policy.goneRecords {
			s.note("有內容的來源已不在這台電腦，但先前確認過受到限制，因此仍不同步。這些來源列在本機狀態目錄的 " + limitsFile + "，標有 gone，可用來找出引用它們的條目。下一步：請使用者確認內容可以離開這台電腦後，直接開啟檔案，把來源改為可以同步的依據，再執行 munin memory-sync；不能離開時，移到 private/ 或標上所屬專案的範圍")
		}
		if s.policy.lost {
			s.note(limitsFile + " 缺少部分來源的紀錄，無法得知它們原本的限制，因此視為受限")
		}
		if len(s.policy.guards) > 0 {
			s.note("剩下的紀錄指出的條目或檔案本身受保護，在 " + limitsFile + " 標為 guard。受保護的內容只留在這台設備，這一版不提供同步它們的方式；修改內容、來源或日期都不會改變。引用它們的條目把來源改為可以同步的依據後，可以照常同步")
		}
	}
	var question *NeedsConfirmation
	if errors.As(err, &question) {
		s.result.Question, err = question.Question, nil
	}
	var stopped *syncStopped
	if errors.As(err, &stopped) {
		if err = nil; s.result.Checked {
			s.note(stopped.reason + "，沒有繼續同步")
		} else {
			s.result.Skipped = stopped.reason
		}
	}
	if told := s.tell(state); r.Event == SyncManual && err == nil { // 只有使用者要求的同步確定有人看到結果
		state = told
	} else {
		for n := range s.copies {
			state.Pending = append(state.Pending, fmt.Sprintf("-%d@%d", n, state.Checks))
		}
		state.Copies += s.copies
	}
	state.Checks++
	return s.result, errors.Join(err, s.saveState(state, err))
}

// conceal 是結果與錯誤離開本模組之前唯一的出口。記憶庫對這次執行有任何受限的內容時（restricts，以這時最新載入的授權與
// 來源追蹤為準），輸出不含任何記憶檔的名稱、行數、標題或識別，也不含 Git 或作業系統自己的訊息：
// 訊息裡每一處 either 都換成固定文字（spoken），沒有納入的檔案依固定的原因分類只留數量，錯誤只留同步自己的說明與原因的固定分類（final）。
// 沒有受限的內容時照常說出名稱與原因。設有隔離對象時，其餘路徑（例如遠端的位址）仍由 conceal 處理。
func (s *syncRun) conceal(failed *error) {
	restricted := s.restricts()
	r := s.result
	r.Skipped, r.Question = spoken(r.Skipped, restricted), spoken(r.Question, restricted)
	for i, note := range r.Notes {
		r.Notes[i] = spoken(note, restricted)
	}
	var held []Held
	for _, h := range r.Held {
		if h.Reason = spoken(h.Reason, restricted); !restricted && !h.Limited {
			held = append(held, h)
			continue
		}
		h.Path, h.name = "", "" // 只留分類與數量
		at := slices.IndexFunc(held, func(old Held) bool {
			return old.Path == "" && old.Limited == h.Limited && old.Incoming == h.Incoming && (h.Limited || old.Reason == h.Reason)
		})
		if at < 0 {
			at, held = len(held), append(held, h)
		}
		held[at].Count++
	}
	r.Held = held
	if *failed != nil {
		*failed = final(*failed, restricted)
	}
	if r.Failure != nil {
		r.Failure.Err = final(r.Failure.Err, restricted)
	}
	config, err := readConfig(s.RuntimeRoot)
	settings := strictSettings(config)
	if err != nil || s.dataRoot == "" || !settings.isolates() {
		return
	}
	r.Question = settings.conceal(s.dataRoot, r.Question, nil)
	for i, note := range r.Notes {
		r.Notes[i] = settings.conceal(s.dataRoot, note, nil)
	}
	if r.Failure != nil {
		conceal(s.RuntimeRoot, &r.Failure.Err)
	}
}

// final 是錯誤的輸出文字。restricted 為否時只把 either 換成說出來的那一個，其餘照舊。restricted 為是時，
// 只留下同步自己組出的說明（syncError 與幾種固定型別），其他來源的錯誤一律換成 cause 的固定分類。
func final(err error, restricted bool) error {
	text := spoken(err.Error(), false)
	if restricted {
		var parts, causes []string
		fixedParts(err, &parts, &causes)
		slices.Sort(causes)
		if text = strings.Join(parts, "\n"); text == "" {
			text = "同步未能完成"
		}
		if causes = slices.Compact(causes); len(causes) > 0 {
			text += "\n原因：" + strings.Join(causes, "；") + "。" + whyUnnamed + "；其他程式回報的訊息可能提到檔名，因此不顯示"
		}
	}
	var question *NeedsConfirmation
	switch {
	case text == err.Error():
		return err
	case errors.As(err, &question): // 呼叫端直接使用 Question
		return &NeedsConfirmation{text}
	}
	return &concealed{text, err}
}

// fixedParts 走過錯誤與它的每一個原因：同步自己的說明放進 parts（either 取固定文字），其餘的只把分類放進 causes。
func fixedParts(err error, parts, causes *[]string) {
	var git *gitError
	switch e := err.(type) {
	case nil:
	case *syncError:
		*parts = append(*parts, spoken(e.text, true))
		fixedParts(e.cause, parts, causes)
	case *NeedsConfirmation:
		*parts = append(*parts, spoken(e.Question, true))
	case *syncInvalid:
		*parts = append(*parts, spoken(e.text, true))
	case *Restricted, *syncStopped: // 文字都是固定的，整個套件的 Restricted 由 TestSyncTextLeavesOnlyThroughOneExit 核對
		*parts = append(*parts, spoken(e.Error(), true))
	case InvalidInput: // 其他模組的：可能回顯設定檔或輸入的值
		*causes = append(*causes, "設定或輸入的內容無效")
	case *gitError:
		*causes = append(*causes, gitCause(e))
	case interface{ Unwrap() []error }:
		for _, cause := range e.Unwrap() {
			fixedParts(cause, parts, causes)
		}
	case interface{ Unwrap() error }:
		if inner := e.Unwrap(); errors.As(inner, &git) || inner == nil {
			fixedParts(inner, parts, causes)
		} else {
			found := len(*parts) + len(*causes)
			if fixedParts(inner, parts, causes); len(*parts)+len(*causes) == found {
				*causes = append(*causes, osCause(err))
			}
		}
	default:
		*causes = append(*causes, osCause(err))
	}
}

// osCause 是作業系統或其他模組回報的錯誤的固定分類，不含它的文字與路徑。
func osCause(err error) string {
	switch {
	case errors.Is(err, fs.ErrPermission):
		return "權限不足"
	case errors.Is(err, syscall.ENOSPC):
		return "磁碟空間不足"
	case errors.Is(err, fs.ErrNotExist):
		return "找不到檔案或資料夾"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return "逾時或被中止"
	case errors.Is(err, ErrLocked):
		return "另一個程序正在使用記憶庫"
	case errors.Is(err, ErrVersionChanged), errors.Is(err, errWorkChanged):
		return "檔案在同步期間被改過"
	}
	return "讀寫記憶庫或本機狀態時發生錯誤"
}

// gitCause 是 Git 指令失敗的固定說明：是哪一個操作、屬於哪一類原因、使用者可以自己執行什麼來看完整的訊息。
// 分類只看 Git 的訊息裡有沒有幾個固定的字樣，訊息本身不輸出。
func gitCause(e *gitError) string {
	has := func(parts ...string) bool {
		return slices.ContainsFunc(parts, func(part string) bool { return strings.Contains(e.detail+" "+e.err.Error(), part) })
	}
	if slices.Contains(networkCommands, e.command) {
		kind := failureKind(e)
		reached := "無法確定遠端是否已收到這次的內容，下一次同步會重新核對" // 逾時或斷線時，遠端可能已經收完
		if e.command != "push" || kind == "auth" {
			reached = "遠端沒有因為這次操作而改變"
		}
		// 不請使用者直接推送：那會真的送出內容，而且跳過同步送出前的檢查。這裡給的做法都不送出也不取得內容。
		check := "git ls-remote <遠端名稱>：它只向遠端詢問分支清單，檢查連線與驗證，不會送出或取得任何內容"
		if e.command == "push" {
			check = "git push --dry-run <遠端名稱> HEAD：它只檢查連線、驗證與這台的 pre-push hook，不會送出任何內容。" +
				"遠端那一邊拒絕的原因這樣看不到，請到提供遠端的服務查看；不要直接執行 git push，它會跳過 Munin 送出前的檢查"
		}
		return "git " + e.command + " 失敗（" + cmp.Or(map[string]string{"auth": "驗證失敗或沒有權限", "offline": "無法連線到遠端", "timeout": "連線逾時"}[kind], "遠端拒絕、hook 拒絕或其他原因") +
			"）；這台的內容仍在本機 Git，" + reached + "。要看完整訊息，請使用者在記憶庫以 git remote 查看遠端名稱，再執行 " + check
	}
	kind := "其他原因"
	switch {
	case has("index.lock", ".lock': File exists", ".lock': 檔案已存在"):
		kind = "Git 的索引或參照被鎖住：可能有另一個 Git 正在執行，或上次中斷留下 .git 裡的 .lock 檔"
	case has("Permission denied", "insufficient permission", "Read-only file system") || errors.Is(e, fs.ErrPermission):
		kind = "沒有寫入 .git 的權限"
	case has("No space left on device") || errors.Is(e, syscall.ENOSPC):
		kind = "磁碟空間不足"
	}
	return "本機的 git " + e.command + " 失敗（" + kind + "）。請使用者在記憶庫執行 git status --untracked-files=all 與 git fsck 查看"
}

// restricts 見 syncPolicy.restricts。設定還沒有讀成時（例如讀取 private/ 就失敗），以授權設定與保存的來源紀錄判斷。
func (s *syncRun) restricts() bool {
	switch {
	case s.unknown: // 授權不明就是受限，以核對失敗本身為準，不再去讀設定
		return true
	case s.policy != nil:
		return s.policy.restricts()
	}
	config, failed := readConfig(s.RuntimeRoot)
	saved, err := readLimits(s.RuntimeRoot)
	access := &Access{runtimeRoot: s.RuntimeRoot, settings: strictSettings(config)}
	return failed != nil || access.restricts(Sync) || err != nil || len(saved) > 0
}

// SyncSetupError 是同步的請求還沒有建立就失敗時（例如讀不到這台設備的識別），錯誤要輸出的樣子。這時還問不到記憶庫
// 有沒有受限的內容，一律取保守的一邊：只留固定的說明與原因的分類，與 conceal 對其他錯誤的處理相同。
func SyncSetupError(err error) error {
	if err == nil {
		return nil
	}
	return final(told("無法準備同步：讀不到這台電腦的本機狀態（預設 ~/.munin）。請使用者檢查那個資料夾與其中檔案的權限；"+
		"也可能是其中檔案的內容無效，或 HOME、MUNIN_RUNTIME_ROOT 的設定不正確，可執行 munin keeper-status 查看", err), true)
}

// shown 是寫進訊息的檔案名稱，見 either。同步的每一則訊息在組成文字以前逐一經過這裡，不靠事後切分整段文字：
// 名稱可以含空白，事後切不出它在哪裡結束。說不說由結束時的 conceal 決定。
func (s *syncRun) shown(name string) string { return either(name, unnamed) }

// shownAll 是一串檔名寫進訊息的樣子：說出來時逐一列出（相同的只留一個、太多時省略），不說時只有數量。前後的括號算在裡面。
func (s *syncRun) shownAll(names []string) string {
	names = slices.Clone(names)
	slices.Sort(names)
	names = slices.Compact(names)
	return either("（"+strings.Join(shorten(names), "、")+"）", fmt.Sprintf("（%d 個，不顯示名稱）", len(names)))
}

const remainingCopies = "舊提交、遠端歷史與其他設備仍可能保有副本，清除歷史須由使用者另外決定"

// updateCopies 在不使用 Git 時仍核對並保存副本的紀錄。先前送出的副本還在，移回共用也要記下，再次移入時才會重新說明。
func (s *syncRun) updateCopies(ctx context.Context) error {
	if _, err := os.Stat(filepath.Join(s.RuntimeRoot, syncStateFile)); err != nil && !HasRepository(s.root) {
		return nil // 從未同步
	}
	unlock, err := TryLock(filepath.Join(s.RuntimeRoot, "sync.lock"))
	if errors.Is(err, ErrLocked) {
		return nil // 由進行中的同步處理
	}
	if err == nil {
		defer unlock()
		state, readErr := ReadSyncState(s.RuntimeRoot)
		if readErr != nil {
			state = SyncState{} // 可重建
		}
		if s.local { // 不再同步，先前的失敗不需繼續提醒
			state = SyncState{Copies: state.Copies, Pending: state.Pending, Told: state.Told, Scanned: state.Scanned, Checks: state.Checks}
		}
		state = trackCopies(ctx, s.root, state, s.disk)
		if s.Event == SyncManual {
			state = s.tell(state)
		}
		state.Checks++
		err = state.save(s.RuntimeRoot)
	}
	if s.Event != SyncManual {
		return nil // 讀取或保存記憶時沒有要求同步，下次再記錄
	}
	return err
}

// tell 說明仍有副本的項目，回傳已說明的狀態。
func (s *syncRun) tell(state SyncState) SyncState {
	var current []string // 仍屬於本機限定的
	for _, item := range state.Pending {
		if name, _, _ := strings.Cut(item, "@"); !strings.HasPrefix(item, "-") {
			current = append(current, name)
		}
	}
	if n := len(current); n > 0 {
		s.note(fmt.Sprintf("%d 項已改為本機限定，之後不再同步。%s", n, remainingCopies))
	}
	if n := state.Copies - len(current); n > 0 && s.Event == SyncManual {
		s.note(fmt.Sprintf("%d 項先前的內容已停止同步。%s", n, remainingCopies))
	}
	state.Told = slices.Concat(state.Told, current)
	state.Copies, state.Pending = 0, nil
	return state
}

// prepare 核對設定、授權與執行者，尚未變更記憶庫的內容。
func (s *syncRun) prepare(ctx context.Context) (skipped string, err error) {
	if s.dataRoot, err = ConnectedDataRoot(s.RuntimeRoot); err != nil {
		return "", err
	}
	if s.dataRoot == "" {
		return "", told("尚未接入記憶庫，請先執行 munin memory-init 或保存環境需求")
	}
	if exists, err := hasContent(s.dataRoot); err != nil || !exists {
		return "", told("記憶庫目前無法讀取或沒有內容，可能已移動或尚未掛載，未執行同步", err)
	}
	if s.root, err = filepath.EvalSymlinks(s.dataRoot); err != nil {
		return "", told("無法確定記憶庫實際的位置，未執行同步", err)
	}
	// private 本身是連結時，授權的檢查會先以「本機限定內容不同步」結束，使用者看不到是哪個連結、該怎麼處理，因此先看。
	if top, _ := os.ReadDir(s.root); slices.ContainsFunc(top, func(d fs.DirEntry) bool {
		return namedPrivate(d.Name()) && d.Type()&(fs.ModeSymlink|fs.ModeIrregular) != 0
	}) {
		_, links, err := workLinks(s.root)
		if err == nil {
			err = privateLinks(links)
		}
		if err != nil {
			return "", err
		}
	}
	if s.Remote != "" {
		if explicitSecret(s.Remote, "") != nil {
			return "", invalid("遠端位址不可包含帳號密碼或 Token，請改用 SSH 或 Git 的憑證管理")
		}
		if strings.HasPrefix(s.Remote, "-") || strings.ContainsAny(s.Remote, "\r\n\x00") {
			return "", invalid("遠端位址無效")
		}
	}
	access, err := s.authorize()
	if err != nil {
		return "", err
	}
	chosen, err := syncSettings(s.root, access)
	if err != nil {
		return "", err
	}
	hasRemote := false
	if HasRepository(s.root) {
		if hasRemote, err = HasRemote(s.root); err != nil {
			s.result.Remote = RemoteUnknown
		} else if hasRemote {
			s.result.Remote = RemoteUntouched
		}
	}
	switch {
	case chosen.storage == "local":
		s.local = true
		return "已設為純本機，不使用 Git", nil
	case chosen.timing == "manual" && s.Event != SyncManual:
		return "已設為只在使用者要求時同步", nil
	}
	if _, lookErr := exec.LookPath("git"); lookErr != nil {
		return "找不到 Git，內容只保存在這台電腦", nil
	}
	if err != nil {
		return "", err
	}
	if s.Event == SyncStart && !hasRemote {
		return "沒有遠端，開始工作時不需同步", nil
	}

	s.repo = openRepository(ctx, s.root)
	s.repo.deadline = time.Now().Add(s.Timeout)
	if s.Remote != "" {
		if s.result.Question, err = s.askRemote(hasRemote); err != nil || s.result.Question != "" {
			return "", err
		}
	}
	mine, err := claimExecutor(s.repo.dir, s.Device, s.TakeOver)
	if err != nil {
		return "", err
	}
	if !mine {
		s.result.Remote = RemoteUntouched
		const elsewhere = "這份記憶庫由另一個執行環境（例如 Windows 或 WSL）負責 Git，內容已保存在共用位置，由它下次一併同步"
		if s.Event != SyncManual {
			return elsewhere, nil
		}
		s.result.Question = elsewhere + "。要改由這個環境負責，使用者確認後執行 munin memory-sync --take-over"
	}
	return "", nil
}

func (s *syncRun) authorize() (_ *Access, err error) {
	defer func() { s.unknown = err != nil }()
	access, err := OpenAccess(s.RuntimeRoot, s.Context.outside()) // 沒有指明專案時由工作目錄辨識，與讀取相同
	if err != nil {
		return nil, err
	}
	if access.dataRoot != s.dataRoot {
		return nil, &Restricted{"接入的記憶庫已改變，請重新執行"}
	}
	// 設定的路徑沒有變，但它是連結而且等鎖期間被改指時，同樣已經是另一個記憶庫：授權與設定經設定的路徑讀取，其餘用 s.root，不能各看一處。
	if now, err := filepath.EvalSymlinks(s.dataRoot); err != nil || now != s.root {
		return nil, &Restricted{"接入的記憶庫已改變，請重新執行"}
	}
	return access, access.Check(Sync, Resource{Path: ".gitignore"})
}

// 執行者記在 Git 目錄內，因此只屬於這份實體記憶庫，不會同步到其他設備。
const (
	executorFile  = "munin-executor"
	sharedLibLock = "munin-library.lock"
)

// claimExecutor 由第一個執行同步的環境取得 Git，之後只有使用者能更換。
func claimExecutor(dir, device string, takeOver bool) (mine bool, err error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, err
	}
	name := filepath.Join(dir, executorFile)
	if takeOver {
		return true, WriteFileAtomic(name, []byte(device+"\n"))
	}
	file, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err == nil {
		_, err = file.WriteString(device + "\n")
		return true, errors.Join(err, file.Close())
	}
	current, err := readRegular(name)
	return err == nil && strings.TrimSpace(string(current)) == device, err
}

// lockShared 協調共用同一份實體記憶庫的不同執行環境，它們各有自己的 library.lock。
// dataRoot 為空字串或沒有 Git 時不處理。
func lockShared(dataRoot string) (unlock func(), err error) {
	none := func() {}
	if !HasRepository(dataRoot) {
		return none, nil
	}
	dir := gitDir(realPath(dataRoot))
	unlock, err = Lock(filepath.Join(dir, sharedLibLock))
	if errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EROFS) {
		// shortcut: 沙箱把 .git 設為唯讀時只剩各環境自己的鎖，平台提供其他共用位置後改用該處。
		return none, nil
	}
	return unlock, err
}

// execute 須持有 sync.lock。
func (s *syncRun) execute(state SyncState) error {
	renewed := s.renew()
	var stopped *syncStopped
	var restricted *Restricted
	if errors.As(renewed, &stopped) || errors.As(renewed, &restricted) {
		return renewed
	}
	if !HasRepository(s.root) {
		if _, err := s.repo.run(nil, "-c", "init.defaultBranch=main", "init", "-q"); err != nil {
			return err
		}
		s.result.Notes = append(s.result.Notes, "已在記憶庫建立本機 Git")
	}
	if renewed != nil { // 讀不到內容等錯誤。本機 Git 已建立，之後的寫入才會繼續提醒
		return renewed
	}
	for _, name := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-merge", "rebase-apply"} {
		if _, err := os.Stat(filepath.Join(s.repo.dir, name)); err == nil {
			return &NeedsConfirmation{"記憶庫有尚未完成的手動 Git 操作（" + name + "）。請使用者先完成或取消，再重新同步"}
		}
	}
	branch, err := s.repo.line("symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		return &NeedsConfirmation{"記憶庫的 Git 目前不在任何分支上。請使用者先切換到要同步的分支"}
	}
	if s.Remote != "" {
		if err := s.setRemote(); err != nil {
			return err
		}
	}
	if !s.ReceiveOnly {
		unlock, err := s.lock()
		if err != nil {
			return err
		}
		err = s.commitLocal()
		unlock()
		if err != nil {
			return err
		}
		s.result.Checked = true
	}

	if remotes, err := git(s.repo.root, "remote"); err != nil {
		return err
	} else if len(remotes) > 0 {
		s.result.Remote = RemotePending
	}
	remote, err := s.confirmedRemote()
	if err != nil || remote == "" {
		return errors.Join(err, s.count())
	}
	if s.Event == SyncChange && state.Error == "" && !state.Behind && s.upToDate(remote, branch) {
		s.result.Remote = RemoteUntouched
		return s.count()
	}
	if s.Event == SyncChange || s.ReceiveOnly {
		if (state.Error == "offline" || state.Error == "timeout") && s.Now.Sub(state.Time) < syncRetryInterval && !s.Now.Before(state.Time) {
			s.retried, s.result.Failure = true, &SyncFailure{state.Error, told("剛才無法連線，稍後再試")}
			return s.count()
		}
	}
	err = s.exchange(remote, branch)
	var question *NeedsConfirmation
	if err != nil && !errors.As(err, &question) && !errors.As(err, &stopped) {
		s.result.Failure, err = &SyncFailure{failureKind(err), err}, nil
	}
	return errors.Join(err, s.count())
}

// syncStopped 表示等待鎖的期間已改為不由這次同步處理，不是失敗。
type syncStopped struct{ reason string }

func (e *syncStopped) Error() string { return e.reason }

// lock 取得記憶庫的寫入鎖。
func (s *syncRun) lock() (unlock func(), err error) {
	return s.hold(func() (func(), error) { return lockLibrary(s.RuntimeRoot) })
}

// hold 取得一個鎖，並確認等待之後這次同步仍然要做。同步的每一個鎖都由這裡取得，sync.lock 例外，由 execute 開頭的 renew 確認。
func (s *syncRun) hold(take func() (func(), error)) (unlock func(), err error) {
	s.unknown = true // 等鎖期間什麼都可能改變：取得鎖或之後的核對有任何一步沒有完成，授權就算不明
	if unlock, err = take(); err != nil {
		return nil, err
	}
	if err = s.renew(); err != nil {
		unlock()
		return nil, err
	}
	return unlock, nil
}

// renew 以當下的狀態重新核對授權、內容選擇、來源的限制、執行者、保存方式、同步時機與遠端位址。
func (s *syncRun) renew() error {
	if err := s.reload(); err != nil {
		return err
	}
	mine, err := claimExecutor(s.repo.dir, s.Device, false)
	switch {
	case err != nil:
		return err
	case !mine:
		return &syncStopped{"已改由另一個執行環境負責 Git"}
	case s.policy.storage == "local":
		return &syncStopped{"已設為純本機，不使用 Git"}
	case s.policy.timing == "manual" && s.Event != SyncManual:
		return &syncStopped{"已設為只在使用者要求時同步"}
	}
	return s.sameRemote()
}

// sameRemote 確認遠端仍是這次開始連線時的位址。還沒有連線時不核對。
func (s *syncRun) sameRemote() error {
	name, address := s.repo.remote, s.address
	if address == "" {
		return nil
	}
	if now, err := s.confirmedRemote(); err != nil || now != name || s.address != address {
		return cmp.Or(err, told("遠端在同步期間已改變或移除，請重新執行"))
	}
	return nil
}

func (s *syncRun) reload() error {
	// 重新核對完成以前授權都算不明：設定讀不到或無效、已改接、對話不再有授權，任何一步失敗都停在這個狀態，
	// 先前那一份授權（s.policy）不能再用來決定輸出。
	s.unknown = true
	if err := refreshConfig(s.RuntimeRoot); err != nil { // 命令沿用開始時的設定，等待鎖的期間已改接時只有這裡看得到
		return err
	}
	access, err := s.authorize()
	if err == nil {
		if s.disk == nil {
			s.disk = diskCache{}
		}
		s.policy, err = openSyncPolicy(s.RuntimeRoot, s.root, access, s.disk)
	}
	if err == nil {
		err = s.trace()
	}
	return err
}

// remoteKey 記下使用者確認過的遠端位址。使用者自行加入或改過的遠端可能不是私人的。
const remoteKey = "munin.remote"

// confirmedRemote 是唯一能取得遠端名稱並開放連線的地方，沒有遠端時為空字串。
// 只認使用者確認過、且只對應一個位址的遠端。
func (s *syncRun) confirmedRemote() (string, error) {
	remotes, err := git(s.repo.root, "remote")
	if err != nil || len(remotes) == 0 {
		return "", err
	}
	if len(remotes) > 1 {
		return "", &NeedsConfirmation{"記憶庫設定了 " + strings.Join(remotes, "、") + " 等多個遠端，Munin 只使用一個。請使用者移除其他遠端後再同步，本機內容已保存"}
	}
	target, err := s.singleAddress(remotes[0])
	if err != nil {
		return "", err
	}
	if confirmed, _ := s.repo.line("config", remoteKey); confirmed != digest(target) {
		shown, confirm := s.addressText(target)
		return "", &NeedsConfirmation{"記憶庫已有遠端 " + shown + "，但尚未確認它是你本人的私人儲存庫，沒有連線或推送。" + remoteMeaning + confirm}
	}
	s.repo.remote, s.address = remotes[0], target
	return remotes[0], nil
}

// addresses 是一個遠端名稱取得與推送時的所有實際位址。
func (s *syncRun) addresses(name string) ([]string, error) {
	fetch, err := s.repo.line("remote", "get-url", "--all", name)
	push, pushErr := s.repo.line("remote", "get-url", "--push", "--all", name)
	list := strings.Split(fetch+"\n"+push, "\n")
	slices.Sort(list)
	return slices.Compact(list), errors.Join(err, pushErr)
}

func (s *syncRun) singleAddress(name string) (string, error) {
	list, err := s.addresses(name)
	if err != nil {
		return "", err
	}
	if len(list) != 1 {
		shown, _ := s.addressText(strings.Join(list, "、"))
		return "", &NeedsConfirmation{"遠端 " + name + " 對應多個位址：" + shown +
			"。Munin 只使用一個，沒有連線或推送。使用者決定後執行 munin memory-sync --remote <位址> --confirm，其他位址會從這個遠端移除"}
	}
	return list[0], nil
}

var (
	webUser  = regexp.MustCompile(`(?i)(https?://)[^/\s@]+@`)
	password = regexp.MustCompile(`(://[^/\s@:]+):[^/\s@]*@`)
)

// shownAddress 隱藏位址中的憑證，保留 SSH 需要的帳號。
func shownAddress(text string) string {
	return password.ReplaceAllString(webUser.ReplaceAllString(text, "$1"), "$1@")
}

func confirmAddress(target string) string {
	return `確認後執行 munin memory-sync --remote "` + shownAddress(target) + `" --confirm`
}

// addressText 是訊息中的遠端位址與確認的做法。位址含隔離專案的識別時不能顯示，也不能把替代的文字放進要使用者執行的命令：
// 改請使用者自己查出實際位址，再以它確認。
func (s *syncRun) addressText(target string) (shown, confirm string) {
	config, err := readConfig(s.RuntimeRoot)
	if err == nil && !strictSettings(config).names(target) { // 設定讀不到就無法確認位址有沒有受限專案的名稱
		return shownAddress(target), confirmAddress(target)
	}
	return "（位址含受限專案的名稱，不在這裡顯示）", "請使用者在記憶庫的目錄執行 git ls-remote --get-url <輸入的遠端名稱或位址> 查看實際位址，" +
		"確認後執行 munin memory-sync --remote <實際位址> --confirm"
}

// askRemote 說明實際會連線的位址。只有使用者以該位址加上 --confirm 時不需再問，名稱與改寫前的位址之後都可能指向別處。
func (s *syncRun) askRemote(hasRemote bool) (string, error) {
	remotes, err := git(s.repo.root, "remote")
	known := hasRemote && slices.Contains(remotes, s.Remote)
	var target string
	if known {
		target, err = s.singleAddress(s.Remote)
	} else if list, addressErr := git(s.repo.root, "ls-remote", "--get-url", s.Remote); addressErr != nil || len(list) != 1 { // 只套用 Git 的改寫設定，不連線
		return "", told("無法判斷遠端的實際位址", addressErr)
	} else {
		target, err = list[0], nil
	}
	var question *NeedsConfirmation
	if errors.As(err, &question) {
		return question.Question, nil
	}
	if err != nil || target == s.Remote && s.Confirmed {
		return "", err
	}
	shown, confirm := s.addressText(target)
	text := "將連接遠端 " + shown + "。請確認它是你本人的私人儲存庫。"
	if hasRemote && !known {
		text = "記憶庫已設定遠端，每人只使用一個。" + text + "原遠端的副本不會移除。"
	}
	if target != s.Remote && !known {
		typed, _ := s.addressText(s.Remote)
		text = "這台電腦的 Git 設定會改寫 " + typed + "。" + text
	}
	return text + remoteMeaning + confirm, nil
}

// digest 辨識位址而不另存一份，位址可能含憑證。
func digest(text string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(text))) }

// setRemote 改用使用者確認過的位址。
func (s *syncRun) setRemote() error {
	remotes, err := git(s.repo.root, "remote")
	if err != nil || len(remotes) > 1 {
		return err // 多個遠端由 confirmedRemote 說明
	}
	name := "origin"
	if len(remotes) == 0 {
		_, err = s.repo.run(nil, "remote", "add", name, s.Remote)
	} else {
		name = remotes[0]
		err = s.changeRemote(name)
	}
	if err != nil {
		return err
	}
	target, err := s.singleAddress(name)
	if err != nil || target != s.Remote { // 仍不同時由 confirmedRemote 說明
		return err
	}
	_, err = s.repo.run(nil, "config", remoteKey, digest(target))
	return err
}

func (s *syncRun) changeRemote(name string) error {
	before, err := s.addresses(name)
	if err != nil {
		return err
	}
	if _, err := s.repo.run(nil, "config", "--replace-all", "remote."+name+".url", s.Remote); err != nil {
		return err
	}
	if out, _ := s.repo.line("config", "--get-all", "remote."+name+".pushurl"); out != "" { // 另設的推送位址會送往別處
		if _, err := s.repo.run(nil, "config", "--unset-all", "remote."+name+".pushurl"); err != nil {
			return err
		}
	}
	if after, err := s.addresses(name); err != nil || slices.Equal(before, after) {
		return err
	}
	// 舊遠端的進度不能當成新遠端已經擁有的內容，否則推送前的檢查會漏掉舊提交。
	refs, err := s.repo.line("for-each-ref", "--format=%(refname)", "refs/remotes/"+name+"/")
	for _, ref := range strings.Fields(refs) {
		_, deleteErr := s.repo.run(nil, "update-ref", "--no-deref", "-d", ref)
		err = errors.Join(err, deleteErr)
	}
	return err
}

func tracking(remote, branch string) string { return "refs/remotes/" + remote + "/" + branch }

func (s *syncRun) upToDate(remote, branch string) bool {
	head := s.repo.commit("HEAD")
	return head != "" && head == s.repo.commit(tracking(remote, s.upstream(remote, branch)))
}

// upstream 是遠端上對應的分支，首次同步後記在 Git 設定。
func (s *syncRun) upstream(remote, branch string) string {
	if name, _ := s.repo.line("config", "branch."+branch+".remote"); name == remote {
		if ref, _ := s.repo.line("config", "branch."+branch+".merge"); strings.HasPrefix(ref, "refs/heads/") {
			return strings.TrimPrefix(ref, "refs/heads/")
		}
	}
	return branch
}

// localPlan 是目前內容與最近一次提交的差異，只讀取，不變更任何資料。
type localPlan struct {
	head     string
	tree     gitTree
	waiting  map[string]gitFile // 尚未套用其他設備的變更，工作檔不是這台的修改
	receives bool               // 其中有現在可以套用的
	put      map[string][]byte  // nil 表示刪除
	drop     []string           // 不應被追蹤的檔案
	held     []Held
	notes    []string
	unmarked []string // 這次移除標記的對話，提交後記下
}

func heldFile(name, prefix string, reason *heldReason) Held {
	h := Held{Path: name, Reason: prefix + reason.text, name: name, gone: reason.gone, Limited: reason.restricted}
	if reason.restricted {
		h.Path, h.Reason = "", "" // 檔名可能透露隔離的對象
	}
	return h
}

// report 以同一個檔案最後的判定為準，不重複計算。
func (s *syncRun) report(h Held) {
	s.result.Held = append(slices.DeleteFunc(s.result.Held, func(old Held) bool { return old.name == h.name }), h)
}

func (p *localPlan) hold(name, prefix string, reason *heldReason) {
	p.held = append(p.held, heldFile(name, prefix, reason))
}

func (s *syncRun) plan() (*localPlan, error) {
	p := &localPlan{head: s.repo.commit("HEAD"), put: map[string][]byte{}}
	var err error
	if p.tree, err = s.repo.tree(p.head); err != nil {
		return nil, err
	}
	if p.waiting, err = s.repo.waiting(p.head); err != nil {
		return nil, err
	}
	seen := overlay(p.tree, p.waiting)
	if err := s.repo.load(p.tree, seen); err != nil {
		return nil, err
	}
	work, others, err := readWork(s.repo.root, p.tree)
	if err != nil {
		return nil, err
	}
	var refused map[string]*heldReason
	if len(p.waiting) > 0 {
		a, err := s.arrive(seen, p.tree)
		if err != nil {
			return nil, err
		}
		refused = a.refused
		for name := range p.waiting {
			p.receives = p.receives || a.refused[name] == nil
		}
	}
	names := map[string]bool{}
	for name := range p.tree {
		names[name] = true
	}
	for name := range work {
		names[name] = true
	}
	eligible, deleted, outside := 0, 0, 0
	kept, wanted := map[string][]byte{}, map[string][]byte{}
	for name := range names {
		if classify(name).markdown() {
			kept[name], wanted[name] = s.repo.content(p.tree, name), work[name].data
		}
	}
	for _, name := range slices.Sorted(maps.Keys(names)) {
		if _, waits := p.waiting[name]; waits {
			continue
		}
		file, tracked := p.tree[name]
		if classify(name) == classNever {
			p.drop = append(p.drop, name)
			continue
		}
		if !classify(name).syncable() || tracked && !file.regular() {
			continue // 使用者自己追蹤的其他檔案，推送前另行檢查
		}
		old := s.repo.content(p.tree, name)
		current, exists := work[name]
		if tracked {
			eligible++
		}
		if current.held != nil {
			p.hold(name, "", current.held)
			continue
		}
		if reason := refused[name]; reason != nil && !same(old, current.data) { // 與等待中的檔案一起處理
			if reason.outside {
				delete(wanted, name)
			} else {
				p.hold(name, "", reason)
			}
			continue
		}
		if exists && same(old, current.data) {
			if reason := s.policy.verdict(name, old); reason != nil && !reason.outside {
				p.hold(name, "已提交的版本", reason)
			}
			continue
		}
		if reason := s.policy.change(name, current.data, old); reason != nil {
			if reason.outside {
				delete(wanted, name)
				outside++
			} else {
				p.hold(name, "", reason)
			}
			continue
		}
		if !exists {
			deleted++
		}
		p.put[name] = current.data
	}
	if err := s.planMarks(p); err != nil {
		return nil, err
	}
	next := maps.Clone(kept)
	for name, data := range p.put {
		next[name] = data
	}
	// 讀不到的檔案不知道裡面有什麼。記憶庫內的連結以它實際的檔案得知條目在哪裡。離開記憶庫的連結不讀它的目標，
	// 否則只改記憶庫以外的內容，移除會不會送出就跟著改變。
	blind, away := false, []string(nil)
	var tree *linkTree
	var links map[string][]byte
	for name, file := range work {
		if file.held == nil {
			continue
		}
		if tree == nil {
			if tree, links, err = workLinks(s.repo.root); err != nil {
				return nil, err
			}
		}
		real, ok, outside := tree.resolve(name, links)
		data, err := []byte(nil), fs.ErrNotExist
		if ok {
			data, err = readRegular(filepath.Join(s.repo.root, filepath.FromSlash(real)))
		}
		if outside { // 列出路徑上真正離開記憶庫的那個連結，不是它之下的檔案
			link := name
			for at := name; at != "."; at = path.Dir(at) {
				if _, _, leaves := tree.resolve(at, links); leaves && tree.files[at].link() {
					link = at
				}
			}
			away = append(away, link)
		}
		if blind = blind || err != nil; err == nil && classify(name).markdown() {
			wanted[name] = data
		}
	}
	reason := halfMoved
	if len(away) > 0 {
		reason = held("有連結指向記憶庫以外" + s.shownAll(away) + "，移除的條目可能是搬到那裡，而同步不讀記憶庫以外的內容，需一併處理。把連結改成記憶庫內的相對路徑或移走它，再重新同步")
	} else if blind {
		reason = blindMoved
	}
	for _, name := range splitMoves(next, kept, wanted, blind) {
		delete(p.put, name)
		p.hold(name, "", reason)
	}
	if deleted >= 3 && deleted*2 > eligible && !(s.Confirmed && s.Remote == "" && !s.CleanHistory) {
		return nil, &NeedsConfirmation{fmt.Sprintf("記憶庫少了 %d 個已追蹤的檔案，超過一半，尚未提交或同步。若是誤刪或尚未掛載，請先復原。確定要刪除時，使用者確認後執行 munin memory-sync --confirm", deleted)}
	}
	if outside > 0 {
		p.notes = append(p.notes, fmt.Sprintf("%d 個檔案的修改不在目前選擇的同步內容內，只保存在這台電腦", outside))
	}
	if others > 0 && p.head == "" {
		p.notes = append(p.notes, fmt.Sprintf("%d 個其他類型的檔案不由 Munin 同步", others))
	}
	return p, nil
}

func shorten(names []string) []string {
	if len(names) > 5 {
		return append(slices.Clone(names[:5]), "…")
	}
	return names
}

func (s *syncRun) note(text string) {
	if !slices.Contains(s.result.Notes, text) {
		s.result.Notes = append(s.result.Notes, text)
	}
}

// commitLocal 只提交通過檢查的內容，沒有變更時不提交。須持有記憶庫鎖。
func (s *syncRun) commitLocal() error {
	if err := excludePrivate(s.root, &InitReport{}); err != nil {
		return err
	}
	if err := s.catchUp(); err != nil {
		return err
	}
	p, err := s.plan()
	if err != nil {
		return err
	}
	s.result.Held = p.held
	for _, text := range p.notes {
		s.note(text)
	}
	if len(p.put)+len(p.drop) == 0 {
		return s.clearUnmark(p.unmarked)
	}
	next := maps.Clone(p.tree)
	for _, name := range p.drop {
		delete(next, name)
	}
	if err := s.storeAll(next, p.put); err != nil {
		return err
	}
	commit, err := s.repo.commitTree(next, "munin: 保存本機變更\n\n"+NewID("c-"), p.head) // 兩台在同一秒的相同修改仍是兩個提交，合併才看得出各自改過
	if err != nil {
		return err
	}
	if err := s.move(commit, p.head, p.waiting); err != nil {
		return err
	}
	s.result.Committed = true
	return s.clearUnmark(p.unmarked)
}

// move 是唯一移動分支的地方。不應同步的檔案與憑證離開追蹤後就沒有比對依據，因此不論由提交、接收或整理歷史造成，都在這裡記下。
func (s *syncRun) move(commit, head string, waiting map[string]gitFile) error {
	from, err := s.repo.tree(head)
	if err != nil {
		return err
	}
	to, err := s.repo.tree(commit)
	if err != nil {
		return err
	}
	if err := s.repo.load(from, to); err != nil { // 先備妥比對依據才移動
		return err
	}
	if err := s.repo.advance(commit, head, waiting); err != nil {
		return err
	}
	var dropped, exposed []string
	for _, name := range slices.Sorted(maps.Keys(from)) {
		_, kept := to[name]
		if classify(name) == classNever && !kept {
			dropped = append(dropped, name)
		}
		if to[name] == from[name] || !classify(name).syncable() || !from[name].regular() {
			continue
		}
		old, next := s.repo.content(from, name), s.repo.content(to, name)
		if explicitSecret(string(old), "") != nil && explicitSecret(string(next), "") == nil {
			exposed = append(exposed, name)
		}
	}
	s.copies += len(dropped) + len(exposed)
	if n := len(dropped); n > 0 {
		s.note(fmt.Sprintf("%d 個不應同步的檔案原本被 Git 追蹤%s，已停止追蹤，檔案仍留在這台電腦。%s%s", n, s.shownAll(dropped), remainingCopies, hintCommitted))
	}
	if len(exposed) > 0 {
		s.note("先前的提交疑似含憑證" + s.shownAll(exposed) + "，請更換該憑證。" + remainingCopies + hintCommitted)
	}
	return nil
}

func (s *syncRun) storeAll(tree gitTree, files map[string][]byte) error {
	for name, data := range files {
		if data == nil {
			delete(tree, name)
			continue
		}
		file, err := s.repo.store(data)
		if err != nil {
			return err
		}
		if old, ok := tree[name]; ok && old.regular() {
			file.mode = old.mode
		}
		tree[name] = file
	}
	return nil
}

// exchange 取得遠端、合併並推送。推送前遠端又有更新時重做，不強制覆蓋。
func (s *syncRun) exchange(remote, branch string) (err error) {
	if shallow, err := s.repo.line("rev-parse", "--is-shallow-repository"); err != nil || shallow != "false" {
		return errors.Join(&NeedsConfirmation{"記憶庫是淺層複製，無法判斷哪些內容已同步。請使用者執行 git fetch --unshallow 後再同步"}, err)
	}
	for range syncAttempts {
		var target, theirs string
		if target, theirs, err = s.fetch(remote, branch); err != nil {
			return err
		}
		if err = s.merge(theirs); err != nil {
			return err
		}
		head := s.repo.commit("HEAD")
		s.result.Fetched, s.unsent = !s.result.Behind, head != theirs
		if s.ReceiveOnly { // 沒有檢查這台的修改，不能說已同步
			return nil
		}
		if head == "" {
			return nil // 沒有任何可同步的內容
		}
		if head != theirs {
			if head, err = s.publishable(head, theirs); err != nil || head == "" {
				return err
			}
			s.unsent = head != theirs
		}
		if s.unsent { // 整理後可能與遠端相同，沒有東西要送
			// 等鎖期間使用者可能改了遠端，只推送到確認過的位址。
			if err := s.sameRemote(); err != nil {
				return err
			}
			if _, err = s.repo.run(nil, "push", "--porcelain", "--no-follow-tags", "--recurse-submodules=no", remote, head+":refs/heads/"+target); overtaken(err) {
				s.result.Fetched = false // 遠端又有新的提交
				continue
			}
			if err != nil {
				return err
			}
			s.result.Pushed, s.unsent = true, false
			if _, err = s.repo.run(nil, "update-ref", tracking(remote, target), head); err != nil {
				return err
			}
		}
		s.result.Remote = RemoteSynced
		return nil
	}
	return err
}

// fetch 取得遠端目前的提交，遠端是空的時 commit 為空字串。
func (s *syncRun) fetch(remote, branch string) (target, commit string, err error) {
	out, err := s.repo.line("ls-remote", "--heads", remote)
	if err != nil {
		return "", "", err
	}
	var heads []string
	for line := range strings.Lines(out) {
		if _, ref, ok := strings.Cut(strings.TrimSpace(line), "\trefs/heads/"); ok {
			heads = append(heads, ref)
		}
	}
	target = s.upstream(remote, branch)
	if len(heads) > 0 && !slices.Contains(heads, target) {
		if len(heads) > 1 {
			return "", "", &NeedsConfirmation{"遠端有多個分支，沒有與本機 " + target + " 對應的一個。請使用者以 git branch --set-upstream-to 指定要同步的分支"}
		}
		target = heads[0]
	}
	if s.upstream(remote, branch) != target {
		for key, value := range map[string]string{"remote": remote, "merge": "refs/heads/" + target} {
			if _, err := s.repo.run(nil, "config", "branch."+branch+"."+key, value); err != nil {
				return "", "", err
			}
		}
	}
	if len(heads) == 0 {
		return target, "", nil
	}
	if _, err := s.repo.run(nil, "fetch", "--quiet", "--no-tags", "--no-recurse-submodules", remote, "+refs/heads/"+target+":"+tracking(remote, target)); err != nil {
		return "", "", err
	}
	return target, s.repo.commit(tracking(remote, target)), nil
}

// merge 把遠端的提交併入本機。先寫入記憶庫才移動分支，中斷後重做不會把其他設備的修改當成刪除。
func (s *syncRun) merge(theirs string) error {
	if theirs == "" {
		return nil
	}
	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()
	if s.ReceiveOnly {
		err = s.catchUp()
	} else {
		err = s.commitLocal() // 連線期間可能又有保存
	}
	if err != nil {
		return err
	}
	head := s.repo.commit("HEAD")
	base := ""
	if head != "" {
		base, _ = s.repo.line("merge-base", head, theirs) // 沒有共同歷史時為空字串
	}
	if base == theirs {
		return nil
	}
	if s.ReceiveOnly && base != head { // 合併需要新的提交
		s.result.Behind = true
		return nil
	}
	var trees [3]gitTree
	for i, commit := range []string{base, head, theirs} {
		if trees[i], err = s.repo.tree(commit); err != nil {
			return err
		}
	}
	if base == "" && foreign(trees[2]) {
		return &NeedsConfirmation{"遠端已有內容，但不像 Munin 記憶庫，未合併也未推送。請使用者改用空的私人儲存庫，或自己既有的記憶庫"}
	}
	if err := s.repo.load(trees[:]...); err != nil {
		return err
	}
	next := maps.Clone(trees[2]) // 提交的內容，被拒絕的檔案都採用遠端的版本
	var files [3]map[string][]byte
	for i, tree := range trees {
		files[i] = map[string][]byte{}
		for name, file := range tree {
			if classify(name) != classNever && file.regular() {
				files[i][name] = s.repo.content(tree, name)
			}
		}
	}
	removed := 0
	for name := range next {
		if classify(name) == classNever {
			delete(next, name)
			removed++
		}
	}
	for name, file := range trees[1] { // 連結與子模組沒有可合併的內容
		if classify(name) == classNever || file.regular() && next[name].regular() {
			continue
		}
		b, t := trees[0][name], trees[2][name]
		switch {
		case file == t || file == b || file.regular() && t == (gitFile{}):
		case t == b:
			next[name] = file
		default:
			return &NeedsConfirmation{"兩台設備都改了 " + s.shown(name) + "，其中一方是連結或子模組，無法合併。請使用者以 Git 自行合併後再同步" + hintBothChanged}
		}
	}
	m, err := mergeLibrary(files[0], files[1], files[2], s.shown, s.policy.privateIDs)
	if err == nil && len(m.stuck) > 0 {
		err = &NeedsConfirmation{"兩台設備已提交的內容有同一筆條目，其中一方的註解或正文無法解析，無法合併。請使用者以 Git 查看兩方的版本並修正後再同步" + hintBothChanged}
	}
	if err != nil {
		return err
	}
	if err := errors.Join(s.storeAll(next, m.files), s.keepMarks(next, trees[1])); err != nil {
		return err
	}
	waiting, err := s.repo.waiting(head)
	if err != nil {
		return err
	}
	// 由共同版本算起，與只取得內容時相同。只有合併後通過判定的才寫入。
	left, err := s.apply(overlay(trees[0], waiting), trees[2])
	if err != nil {
		return err
	}
	commit := theirs
	if !s.ReceiveOnly {
		// 合併結果同樣須通過判定。通不過的只留在工作檔，提交中採用遠端的版本。
		sent, wanted := maps.Clone(files[2]), maps.Clone(files[2])
		maps.Copy(wanted, m.files)
		for name, data := range m.files {
			waits := s.withheld[name] != nil // 不只 left，另一方沒有改動的檔案也可能因為有相同的條目而未套用
			if !waits && next[name] == trees[1][name] {
				continue
			}
			reason := s.policy.change(name, data, files[1][name], files[2][name])
			if reason == nil && !waits {
				continue
			}
			if reason != nil && reason.outside {
				delete(wanted, name)
			}
			if delete(next, name); trees[2][name].id != "" {
				next[name] = trees[2][name]
			}
			if !waits && !reason.outside {
				s.report(heldFile(name, "合併後", reason))
			}
		}
		for name, data := range m.files {
			if next[name] != trees[2][name] {
				sent[name] = data
			}
		}
		for _, name := range splitMoves(sent, files[2], wanted, false) {
			if delete(next, name); trees[2][name].id != "" {
				next[name] = trees[2][name]
			}
			s.report(heldFile(name, "", halfMoved))
		}
		if !maps.Equal(next, trees[2]) {
			if commit, err = s.repo.commitTree(next, "munin: 合併其他設備的變更", head, theirs); err != nil {
				return err
			}
		}
	}
	if err := s.move(commit, head, left); err != nil {
		return err
	}
	s.result.Committed = commit != theirs // 結果與遠端相同時直接採用遠端的提交，剛才建立的不再使用
	if s.result.Committed && removed > 0 {
		s.copies += removed
		s.note(fmt.Sprintf("遠端含 %d 個不應同步的檔案，已停止追蹤且未寫入這台電腦。%s", removed, remainingCopies))
	}
	s.result.Received = true
	if m.joined > 0 {
		s.result.Notes = append(s.result.Notes, fmt.Sprintf("%d 處手寫內容在兩台設備都有修改，已並列保留，請使用者核對", m.joined))
	}
	return nil
}

// foreign 表示內容不像記憶庫。只有說明與授權檔的新儲存庫可以使用。
func foreign(tree gitTree) bool {
	found := false
	for name := range tree {
		if name == "MEMORY.md" || portableFiles.MatchString(name) {
			return false
		}
		upper := strings.ToUpper(name)
		found = found || !strings.HasPrefix(upper, "README") && !strings.HasPrefix(upper, "LICENSE") && !strings.HasPrefix(name, ".git")
	}
	return found
}

// catchUp 套用先前保留、現在已通過判定的變更，例如使用者後來授權的專案。須持有記憶庫鎖。
func (s *syncRun) catchUp() error {
	head := s.repo.commit("HEAD")
	waiting, err := s.repo.waiting(head)
	if err != nil || len(waiting) == 0 {
		return err
	}
	tree, err := s.repo.tree(head)
	if err != nil {
		return err
	}
	left, err := s.apply(overlay(tree, waiting), tree)
	if err != nil || len(left) == len(waiting) {
		return err
	}
	s.result.Received = true
	return s.move(head, head, left)
}

// arrival 是其他設備的變更寫進這台電腦後的實際結果。
type arrival struct {
	work    map[string]workFile
	files   map[string]*fileEdit   // 通過判定且與目前不同的內容，已通過共用寫入處的檢查
	refused map[string]*heldReason // 沒有通過判定，工作檔維持原狀
}

// arrive 計算 from 到 to 的變更與工作檔合併的結果，並以送出時的同一個判定核對，尚未寫入。這台沒有納入提交的內容以同樣的規則合併，不會被覆寫。
func (s *syncRun) arrive(from, to gitTree) (*arrival, error) {
	if err := s.repo.load(from, to); err != nil {
		return nil, err
	}
	all := maps.Clone(to)
	maps.Copy(all, from)
	work, _, err := readWork(s.repo.root, all)
	if err != nil {
		return nil, err
	}
	a := &arrival{work, map[string]*fileEdit{}, map[string]*heldReason{}}
	base, ours, theirs := map[string][]byte{}, map[string][]byte{}, map[string][]byte{}
	for name := range all {
		b, t := from[name], to[name]
		if classify(name) == classNever || classify(name) == classExcluded || b.id != "" && !b.regular() || t.id != "" && !t.regular() {
			delete(work, name) // 任一方是連結或子模組時沒有可寫入的正文，工作檔維持原狀
			continue
		}
		before, after := s.repo.content(from, name), s.repo.content(to, name)
		linked := false
		if b.id != t.id {
			// 是連結的位置不讀也不寫：它通到哪裡不由記憶庫決定。
			if linked = viaLink(s.repo.root, name); !linked && !classify(name).syncable() { // 使用者自己追蹤的其他檔案，只更新沒有改過的，不新增
				current, err := readOptional(filepath.Join(s.repo.root, filepath.FromSlash(name)))
				if err != nil {
					return nil, err
				}
				if work[name] = (workFile{data: current}); before != nil && same(current, before) {
					a.files[name] = s.replaceFile(name, current, after)
				}
			}
		}
		if !classify(name).syncable() {
			continue
		}
		if base[name], theirs[name] = before, after; linked {
			work[name] = workFile{held: held("這台電腦的這個位置是連結")}
		}
	}
	for name, file := range work {
		if !classify(name).syncable() {
			continue
		}
		if file.held == nil && classify(name).markdown() && hasPEM(string(file.data)) { // 標記之後的內容不能參與合併，也不能搬到別處
			file.held = cmp.Or(s.policy.change(name, nil, file.data, base[name], theirs[name]), held("檔案內有 PEM 的起始標記，不改寫。"+maskedAdvice))
			work[name] = file
		}
		if ours[name] = file.data; file.held != nil {
			if ours[name] = base[name]; !same(base[name], theirs[name]) {
				a.refused[name] = file.held
			}
		}
	}
	m, err := mergeLibrary(base, ours, theirs, s.shown, s.policy.privateIDs)
	if err != nil {
		return nil, err
	}
	for _, name := range m.stuck {
		if a.refused[name] == nil && !same(base[name], theirs[name]) {
			// 授權受限的內容只列數量，先照對方送來的內容判定；不受限的才說明無法合併。
			reason := s.policy.change(name, theirs[name], base[name], ours[name])
			if reason == nil || !reason.restricted {
				reason = held("其中一筆條目與這台另一筆識別相同，而兩者之一的註解或正文無法解析，無法合併。修正那一筆之後重新同步")
			}
			a.refused[name] = reason
		}
	}
	for name := range joinKeys(base, ours, theirs) {
		result, merged := m.files[name]
		if !merged {
			result = theirs[name]
		}
		if a.refused[name] != nil || same(result, ours[name]) {
			continue
		}
		reason := work[name].held
		if reason == nil {
			reason = s.policy.change(name, result, base[name], ours[name], theirs[name])
		}
		if reason == nil {
			if edit, reason := s.edit(name, ours[name], result); reason == nil {
				a.files[name] = edit
			} else {
				a.refused[name] = reason
			}
			continue
		}
		if merged && !reason.restricted && !reason.outside && s.policy.change(name, theirs[name], base[name], ours[name]) == nil {
			reason = held("與這台的修改合併後" + reason.text)
		}
		a.refused[name] = reason
	}
	// 條目在檔案之間搬移時，只寫入其中一個檔案會遺失或重複，因此一起等待。
	for again := true; again; {
		again = false
		for _, group := range m.linked {
			i := slices.IndexFunc(group, func(name string) bool { return a.refused[name] != nil })
			if i < 0 {
				continue
			}
			reason := a.refused[group[i]]
			if !reason.restricted && !reason.outside {
				reason = held("與未套用的" + either(" "+group[i]+" ", "另一個檔案") + "有相同的條目，需一併處理")
			}
			for _, name := range group {
				if _, ready := a.files[name]; a.refused[name] == nil && (ready || !same(base[name], theirs[name]) || !same(base[name], ours[name])) {
					delete(a.files, name)
					a.refused[name], again = reason, true
				}
			}
		}
	}
	return a, nil
}

func readOptional(full string) ([]byte, error) {
	data, err := readRegular(full)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

// apply 把 from 到 to 的變更寫進記憶庫，回傳仍待套用的檔案與工作檔目前依據的版本。
func (s *syncRun) apply(from, to gitTree) (left map[string]gitFile, err error) {
	from, left = maps.Clone(from), map[string]gitFile{}
	for {
		a, err := s.arrive(from, to)
		if err != nil {
			return nil, err
		}
		again := a.files[settingsFile] != nil
		if again { // 其他檔案以合併後的設定判定
			err = s.applySettings(from, to)
		} else {
			again, err = s.write(slices.Sorted(maps.Keys(a.files)), a, from, to)
		}
		if err != nil {
			return nil, err
		}
		if again {
			if err := s.reload(); err != nil {
				return nil, err
			}
			continue
		}
		s.withheld = a.refused
		for name := range a.refused {
			if from[name] != to[name] {
				left[name] = from[name]
			}
		}
		s.left = left
		return left, nil
	}
}

// replaceFile 是以 data 取代整個檔案的改寫，data 為 nil 表示刪除。只供不是記憶條目的檔案直接使用。
func (s *syncRun) replaceFile(name string, current, data []byte) *fileEdit {
	full := filepath.Join(s.repo.root, filepath.FromSlash(name))
	links, _ := followLinks(full)
	return &fileEdit{path: full, real: full, names: []seenName{{full, links}}, seen: seenLibraryAt(s.repo.root),
		before: current, after: &Document{sections: []section{{raw: string(data)}}}, exists: current != nil, remove: data == nil, whole: true}
}

// edit 是接收一個檔案的改寫。記憶檔案先通過共用寫入處的全部檢查，沒有通過的不套用，其他檔案照常。
// shortcut: 每個改寫的既有檔案都重新列舉記憶庫，概覽還會重讀全部檔案，記憶庫很大而變慢時改為一次檢查全部改寫。
func (s *syncRun) edit(name string, current, data []byte) (*fileEdit, *heldReason) {
	e := s.replaceFile(name, current, data)
	if !classify(name).markdown() {
		return e, nil
	}
	if overviewChanged(name, current, data) {
		tree, links, err := workLinks(s.repo.root)
		if err != nil {
			return nil, held(either(err.Error(), "無法讀取記憶庫中的連結"))
		}
		away := slices.DeleteFunc(slices.Sorted(maps.Keys(links)), func(link string) bool {
			_, _, outside := tree.resolve(link, links)
			return !outside || neverRead(link)
		})
		if len(away) > 0 {
			return nil, held("記憶庫內有指向記憶庫以外的連結" + s.shownAll(away) + "，而同步不讀記憶庫以外的內容，無法確認專案概覽的保護，未變更。把連結改成記憶庫內的相對路徑或移走它，再重新同步")
		}
	}
	checked, err := prepareEdits(s.repo.root, fileChange{e.path, func(doc *Document) error {
		*doc = *ParseDocument(data)
		return nil
	}})
	if err != nil {
		conceal(s.RuntimeRoot, &err) // 可能提到另一個檔案
		return nil, held(either(strings.ReplaceAll(err.Error(), s.repo.root+string(filepath.Separator), ""), "寫進這台電腦以前的檢查沒有通過"))
	}
	// 名稱與第一次讀到的記憶庫由準備時取得，之後每次核對都用它。原有的內容仍是合併時的那一份，不同時由 write 重新計算。
	e.after, e.names, e.seen = checked[0].after, checked[0].names, checked[0].seen
	return e, nil
}

// overviewChanged 表示 from 到 to 有概覽的變動。這時共用的寫入檢查（guardOverviews）會跟著連結列舉每個檔案的其他名稱，
// 指向記憶庫以外的連結通到哪裡不由記憶庫決定，因此 edit 在有這種連結時先不套用，結果才不會隨記憶庫以外的東西改變。
// 種類無法辨識的條目也算：它是不是概覽由檔案的每個名稱決定。
func overviewChanged(name string, from, to []byte) bool {
	old, next := ParseDocument(from).Entries(), ParseDocument(to).Entries()
	for i, e := range slices.Concat(old, next) {
		others := next
		if i >= len(old) {
			others = old
		}
		unknown := foldTag(e.Kind) == "" || !slices.Contains(lookupOrder, foldTag(e.Kind))
		if (unknown || judgeAt(markdown{name: name, real: name}, e).Kind == "overview") && !slices.ContainsFunc(others, func(o Entry) bool { return o.Version() == e.Version() }) {
			return true
		}
	}
	return false
}

// content 是改寫後的內容，nil 表示刪除。
func (e *fileEdit) content() []byte {
	if e.remove {
		return nil
	}
	return e.after.Bytes()
}

// applySettings 寫入一般偏好。授權與偏好以 config.json 的鎖協調，等待期間授權可能收緊，因此取得鎖以後才判定。
func (s *syncRun) applySettings(from, to gitTree) error {
	unlock, err := s.hold(func() (func(), error) { return lockConfig(s.RuntimeRoot) })
	if err != nil {
		return err
	}
	defer unlock()
	a, err := s.arrive(from, to)
	if err != nil || a.files[settingsFile] == nil {
		return err
	}
	_, err = s.write([]string{settingsFile}, a, from, to)
	return err
}

var errWorkChanged = told("工作檔在判定後有變動")

// write 一次寫入 names 的全部改寫並更新 from，任何一個失敗都還原。
// 只在每個工作檔仍是判定時的內容才寫入，使用者可能正在編輯，有變動時 changed 為 true，須重新計算。
func (s *syncRun) write(names []string, a *arrival, from, to gitTree) (changed bool, err error) {
	var edits []*fileEdit
	for _, name := range names {
		edits = append(edits, a.files[name])
	}
	unchanged := func() error {
		for _, e := range edits {
			name, err := filepath.Rel(s.repo.root, e.path)
			if err != nil {
				return err
			}
			if viaLink(s.repo.root, filepath.ToSlash(name)) { // 先確認，不經連結讀取
				return errWorkChanged
			}
			if latest, err := readOptional(e.path); err != nil {
				return err
			} else if !same(latest, e.before) {
				return errWorkChanged
			}
		}
		return nil
	}
	if err = unchanged(); err == nil { // 建立暫存檔以前也要確認位置不是連結
		defer closeFolders(edits)
		err = writeFiles(edits, unchanged)
	}
	if errors.Is(err, errWorkChanged) && !errors.Is(err, ErrNotRestored) {
		return true, nil
	}
	if err != nil {
		return false, told("無法寫入記憶庫，遠端的變更尚未套用，重新同步即可續做", err)
	}
	for _, name := range names {
		if a.files[name].remove {
			s.removeEmptyFolders(path.Dir(name))
		}
		current, data := a.work[name].data, a.files[name].content()
		arrived := max(0, countConflicts(name, s.repo.content(to, name))-countConflicts(name, s.repo.content(from, name)))
		s.result.Conflicts += max(0, countConflicts(name, data)-countConflicts(name, current)-arrived)
		if delete(from, name); to[name].id != "" {
			from[name] = to[name]
		}
	}
	return false, nil
}

// removeEmptyFolders 移除刪除檔案後留下的空目錄。
func (s *syncRun) removeEmptyFolders(dir string) {
	for ; dir != "."; dir = path.Dir(dir) {
		if syscall.Rmdir(filepath.Join(s.repo.root, filepath.FromSlash(dir))) != nil { // 位置已被換成檔案時不會移除它
			return // 還有其他內容
		}
	}
}

// publishable 以目前的設定與授權檢查尚未送出的每一個提交，不只最新內容。推送會連同整段歷史一起送出。
// 其他設備已改為不同步時回傳空字串。
func (s *syncRun) publishable(head, theirs string) (string, error) {
	unlock, err := s.lock()
	var stopped *syncStopped
	if errors.As(err, &stopped) { // 可能來自剛取得的設定
		s.note(stopped.reason + "，因此沒有推送")
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer unlock()
	unsafe, err := s.unsafe(head, theirs)
	if err != nil || len(unsafe) == 0 {
		return head, err
	}
	if !s.CleanHistory || !s.Confirmed {
		return "", &NeedsConfirmation{"尚未送出的提交含不能離開這台電腦的內容：" + strings.Join(shorten(unsafe), "、") + hintUnpushed +
			"。沒有推送任何內容。使用者確認後執行 munin memory-sync --clean-history --confirm，只送出目前合格的內容，舊提交留在這台電腦的 refs/munin/ 下，不合格的檔案改為不追蹤"}
	}
	if s.repo.commit("HEAD") != head {
		return "", told("整理期間記憶庫又有新的提交，請重新執行")
	}
	tree, err := s.repo.tree(head)
	if err != nil {
		return "", err
	}
	remote, err := s.repo.tree(theirs)
	if err != nil {
		return "", err
	}
	if err := s.repo.load(tree, remote); err != nil {
		return "", err
	}
	contents := func(tree gitTree) map[string][]byte {
		files := map[string][]byte{}
		for name, file := range tree {
			if classify(name).markdown() && file.regular() {
				files[name] = s.repo.content(tree, name)
			}
		}
		return files
	}
	wanted := contents(tree)
	for name := range joinTrees(tree, remote) {
		if tree[name] == remote[name] {
			continue
		}
		reason := s.judge(introducedFile{path: name, gitFile: tree[name], before: []gitFile{remote[name]}})
		if reason == nil {
			continue
		}
		if reason.outside {
			delete(wanted, name)
		}
		if delete(tree, name); remote[name].id != "" {
			tree[name] = remote[name]
		}
	}
	for _, name := range splitMoves(contents(tree), contents(remote), wanted, false) {
		if delete(tree, name); remote[name].id != "" {
			tree[name] = remote[name]
		}
		s.report(heldFile(name, "", halfMoved))
	}
	clean := theirs
	if !maps.Equal(tree, remote) {
		if clean, err = s.repo.commitTree(tree, "munin: 目前內容", theirs); err != nil {
			return "", err
		}
	}
	if clean == "" {
		return "", told("目前沒有可以送出的內容")
	}
	if _, err := s.repo.run(nil, "update-ref", "refs/munin/before-clean-"+head[:12], head); err != nil {
		return "", err
	}
	waiting, err := s.repo.waiting(head)
	if err == nil {
		err = s.move(clean, head, waiting)
	}
	if err != nil {
		return "", err
	}
	s.result.Committed = clean != theirs || s.result.Committed
	if unsafe, err = s.unsafe(clean, theirs); err != nil || len(unsafe) > 0 {
		return "", told("整理後仍有不能送出的內容，沒有推送", err)
	}
	s.note("只送出目前合格的內容。先前的提交仍留在這台電腦的 refs/munin/ 下，不會隨 Munin 同步")
	return clean, nil
}

func joinTrees(trees ...gitTree) map[string]bool {
	names := map[string]bool{}
	for _, tree := range trees {
		for name := range tree {
			names[name] = true
		}
	}
	return names
}

// judge 以同一個 verdict 判定歷史中的一項變更，內容須已載入。
func (s *syncRun) judge(file introducedFile) *heldReason {
	version := func(f gitFile) []byte {
		if !f.regular() {
			return nil
		}
		return s.repo.content(gitTree{"": f}, "")
	}
	if file.id != "" && !file.regular() {
		return held("是連結或子模組，無法檢查")
	}
	var before [][]byte
	for _, old := range file.before {
		before = append(before, version(old))
	}
	return s.policy.change(file.path, version(file.gitFile), before...)
}

// unsafe 列出 head 相對於遠端的歷史中，不能離開這台電腦的檔案與原因。
func (s *syncRun) unsafe(head, theirs string) (found []string, err error) {
	files, err := s.repo.introduced([]string{head}, theirs)
	if err != nil {
		return nil, err
	}
	all := gitTree{}
	for _, file := range files {
		for _, version := range append(file.before, file.gitFile) {
			all[version.id] = version
		}
	}
	if err := s.repo.load(all); err != nil {
		return nil, err
	}
	for _, file := range files {
		reason := s.judge(file)
		if reason == nil {
			continue
		}
		s.gone = s.gone || reason.gone
		text := s.shown(file.path) + "（" + reason.text + "）"
		if reason.restricted {
			text = "授權受限的內容"
		}
		if !slices.Contains(found, text) {
			found = append(found, text)
		}
	}
	// 使用者自己的提交訊息也會一併送出。
	args := []string{"log", "--no-show-signature", "--format=%B", head}
	if theirs != "" {
		args = append(args, "--not", theirs)
	}
	messages, err := s.repo.line(args...)
	if reason := s.policy.unsafeText(messages); reason != nil {
		found = append(found, "提交訊息（"+reason.text+"）")
	}
	return found, err
}

// count 計算所有尚待決定的同步衝突，包含其他設備留下的。
func (s *syncRun) count() error {
	tree, err := s.repo.tree(s.repo.commit("HEAD"))
	if err == nil {
		err = s.repo.load(tree)
	}
	s.result.Decisions, s.result.Memories = 0, 0
	for name := range tree {
		n := countConflicts(name, s.repo.content(tree, name))
		if s.result.Decisions += n; classify(name).markdown() {
			s.result.Memories += n
		}
	}
	return err
}

func (s *syncRun) saveState(state SyncState, failed error) error {
	state.Decisions, state.Memories, state.Behind = s.result.Decisions, s.result.Memories, s.result.Behind
	if !s.retried { // 沒有嘗試連線時不延後下次重試
		state.Time = s.Now
	}
	for at, done := range map[*time.Time]bool{&state.Fetched: s.result.Fetched, &state.Committed: s.result.Committed, &state.Pushed: s.result.Pushed,
		&state.Success: s.result.Remote == RemoteSynced} {
		if done {
			*at = s.Now
		}
	}
	if held := len(s.result.Held); !s.ReceiveOnly || held > state.Held { // 只取得內容時沒有檢查這台的檔案
		state.Held = held
	}
	if s.result.Question != "" {
		state.Decisions++
		s.result.Decisions++
	}
	switch {
	case failed != nil:
		state.Error = failureKind(failed)
	case s.result.Failure != nil:
		state.Error = s.result.Failure.Kind
	case s.result.Remote == RemoteSynced:
		state.Error = ""
	case !s.ReceiveOnly, s.result.Fetched && !s.unsent && slices.Contains([]string{"offline", "timeout", "auth"}, state.Error):
		state.Error = "" // 只取得內容時，只有連線問題確定已解決
	}
	if s.Event == SyncSchedule {
		state.Reported = state.Decisions
	}
	return state.save(s.RuntimeRoot)
}

func (state SyncState) save(runtimeRoot string) error {
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return WriteFileAtomic(filepath.Join(runtimeRoot, syncStateFile), append(data, '\n'))
}

// SyncNeeded 判斷定期補同步有沒有待辦，供 Keeper 在呼叫 SyncLibrary 前使用。只讀取，不變更記憶庫。
func SyncNeeded(ctx context.Context, r SyncRequest) (_ bool, err error) {
	defer conceal(r.RuntimeRoot, &err)
	r.Event = SyncSchedule
	s := &syncRun{SyncRequest: r, result: &SyncResult{}, unknown: true}
	defer func() { s.conceal(&err) }()
	skipped, err := s.prepare(ctx)
	var restricted *Restricted
	if errors.As(err, &restricted) { // 依設定不同步，不是失敗
		return false, nil
	}
	if err != nil || skipped != "" {
		return false, err
	}
	state, err := ReadSyncState(r.RuntimeRoot)
	if err != nil || state.Error != "" || state.Decisions != state.Reported || !HasRepository(s.root) {
		return true, nil
	}
	unlock, err := s.lock()
	var stopped *syncStopped
	if errors.As(err, &stopped) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	p, err := s.plan()
	unlock()
	var question *NeedsConfirmation
	if errors.As(err, &question) || err == nil && (len(p.put)+len(p.drop) > 0 || p.receives) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	remote, err := s.confirmedRemote()
	if errors.As(err, &question) {
		return true, nil // 由 Run 記為待決，不連線
	}
	if err != nil || remote == "" {
		return false, err
	}
	branch, err := s.repo.line("symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil || !s.upToDate(remote, branch) {
		return true, nil
	}
	out, err := s.repo.line("ls-remote", "--heads", remote, "refs/heads/"+s.upstream(remote, branch))
	if err != nil {
		return false, &SyncFailure{failureKind(err), err}
	}
	id, _, _ := strings.Cut(out, "\t")
	return id != p.head, nil
}

func (f *SyncFailure) Error() string { return f.Err.Error() }
func (f *SyncFailure) Unwrap() error { return f.Err }
