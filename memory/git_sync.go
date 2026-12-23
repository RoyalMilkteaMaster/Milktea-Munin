package memory

import (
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

// Held 是留在這台電腦、沒有納入提交的檔案。Path 為空字串時，原因涉及授權限制。
type Held struct{ Path, Reason string }

// SyncResult 分開描述本機與遠端實際發生的事。
type SyncResult struct {
	Skipped   string // 沒有執行的原因，此時其他欄位除 Remote 外皆為空
	Checked   bool   // 本機變更已檢查並保存到 Git
	Committed bool   // 這次建立了提交
	Received  bool   // 已取得其他設備的變更
	Pushed    bool   // 這次推送了內容
	Behind    bool   // 遠端有新內容，須由完整的同步合併
	Remote    RemoteState
	Failure   *SyncFailure // 遠端沒有完成的原因，本機內容仍保留
	Question  string       // 須由使用者決定才能繼續
	Conflicts int          // 這次新增的待確認衝突
	Decisions int          // 尚待使用者決定的事項總數
	Held      []Held
	Notes     []string
}

// SyncFailure 是遠端未完成的原因。
type SyncFailure struct {
	Kind string // offline、auth、timeout、storage 或 other
	Err  error
}

// SyncState 是最近一次同步的結果，存在 .munin/sync.json，不含路徑與內容。
type SyncState struct {
	Time      time.Time `json:"time,omitzero"`
	Success   time.Time `json:"success,omitzero"` // 最近一次遠端完成的時間
	Error     string    `json:"error,omitempty"`
	Decisions int       `json:"decisions,omitempty"`
	Reported  int       `json:"reported,omitempty"` // 已交給 Keeper 的數量
	Held      int       `json:"held,omitempty"`     // 沒有納入同步的檔案數
	Behind    bool      `json:"behind,omitempty"`   // 遠端有尚未合併的內容
	Copies    int       `json:"copies,omitempty"`   // 已停止同步、但其他位置仍可能有副本的項目，使用者要求同步時說明後歸零
}

const (
	syncStateFile     = "sync.json"
	syncRetryInterval = 5 * time.Minute // 連不上時，保存記憶不必每次都等待逾時
	syncAttempts      = 4
)

// ReadSyncState 讀取最近一次同步的結果，從未同步時為零值。
func ReadSyncState(runtimeRoot string) (s SyncState, err error) {
	data, err := os.ReadFile(filepath.Join(runtimeRoot, syncStateFile))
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
	dataRoot string
	repo     *repository
	policy   *syncPolicy
	result   *SyncResult
	copies   int
}

const remoteMeaning = "接入同一遠端的設備會取得全部已同步內容與歷史，已送出的內容無法收回。"

// SyncLibrary 保存可同步的變更到本機 Git，已設定私人遠端時再與它同步。
// 錯誤表示本機沒有完成。遠端的問題列在結果中，兩者不混為一談。
func SyncLibrary(ctx context.Context, r SyncRequest) (*SyncResult, error) {
	s := &syncRun{SyncRequest: r, result: &SyncResult{Remote: RemoteNone}}
	skipped, err := s.prepare(ctx)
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
	err = s.execute(state)
	var question *NeedsConfirmation
	if errors.As(err, &question) {
		s.result.Question, err = question.Question, nil
	}
	if r.Event == SyncManual && err == nil { // 只有使用者要求的同步確定有人看到結果
		if state.Copies > 0 {
			s.result.Notes = append(s.result.Notes, fmt.Sprintf("先前自動同步時，%d 項內容已停止同步。%s", state.Copies, remainingCopies))
		}
		state.Copies = 0
	} else {
		state.Copies += s.copies
	}
	return s.result, errors.Join(err, s.saveState(state, err))
}

const remainingCopies = "舊提交、遠端歷史與其他設備仍可能保有副本，清除歷史須由使用者另外決定"

// prepare 核對設定、授權與執行者，尚未變更記憶庫的內容。
func (s *syncRun) prepare(ctx context.Context) (skipped string, err error) {
	if s.dataRoot, err = ConnectedDataRoot(s.RuntimeRoot); err != nil {
		return "", err
	}
	if s.dataRoot == "" {
		return "", errors.New("尚未接入記憶庫，請先執行 munin memory-init 或保存環境需求")
	}
	if exists, err := hasContent(s.dataRoot); err != nil || !exists {
		return "", errors.Join(errors.New("記憶庫目前無法讀取或沒有內容，可能已移動或尚未掛載，未執行同步"), err)
	}
	if s.Remote != "" {
		if explicitSecret(s.Remote, "") != nil {
			return "", InvalidInput("遠端位址不可包含帳號密碼或 Token，請改用 SSH 或 Git 的憑證管理")
		}
		if strings.HasPrefix(s.Remote, "-") || strings.ContainsAny(s.Remote, "\r\n\x00") {
			return "", InvalidInput("遠端位址無效")
		}
	}
	if s.Context.Project = foldTag(s.Context.Project); s.Context.Project == "" {
		s.Context.Project = identify(s.RuntimeRoot, s.Context.Dir)
	}
	access, err := s.authorize()
	if err != nil {
		return "", err
	}
	chosen, err := syncSettings(access)
	if err != nil {
		return "", err
	}
	hasRemote := false
	if HasRepository(s.dataRoot) {
		if hasRemote, err = HasRemote(s.dataRoot); err != nil {
			s.result.Remote = RemoteUnknown
		} else if hasRemote {
			s.result.Remote = RemoteUntouched
		}
	}
	switch {
	case chosen.storage == "local":
		state, _ := ReadSyncState(s.RuntimeRoot)
		if quiet := (SyncState{Copies: state.Copies}); state != quiet { // 不再同步，先前的失敗不需繼續提醒
			return "已設為純本機，不使用 Git", quiet.save(s.RuntimeRoot)
		}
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

	s.repo = openRepository(ctx, s.dataRoot)
	s.repo.deadline = time.Now().Add(s.Timeout)
	if s.Remote != "" && !s.Confirmed {
		target, known := s.Remote, false
		if remotes, err := git(s.repo.root, "remote"); hasRemote && err == nil && slices.Contains(remotes, s.Remote) {
			addresses, err := s.addresses(s.Remote)
			if err != nil {
				return "", err
			}
			target, known = strings.Join(addresses, "、"), true
		}
		question := "將連接遠端 " + urlUser.ReplaceAllString(target, "://") + "。請確認它是你本人的私人儲存庫。"
		if hasRemote && !known {
			question = "記憶庫已設定遠端，每人只使用一個。" + question + "原遠端的副本不會移除。"
		}
		s.result.Question = question + remoteMeaning + "確認後以相同參數加上 --confirm 執行"
		return "", nil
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

func (s *syncRun) authorize() (*Access, error) {
	access, err := OpenAccess(s.RuntimeRoot, s.Context)
	if err != nil {
		return nil, err
	}
	if access.dataRoot != s.dataRoot {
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
	current, err := os.ReadFile(name)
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

func (s *syncRun) execute(state SyncState) error {
	if !HasRepository(s.dataRoot) {
		if _, err := s.repo.run(nil, "-c", "init.defaultBranch=main", "init", "-q"); err != nil {
			return err
		}
		s.result.Notes = append(s.result.Notes, "已在記憶庫建立本機 Git")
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
			s.result.Failure = &SyncFailure{state.Error, errors.New("剛才無法連線，稍後再試")}
			return s.count()
		}
	}
	err = s.exchange(remote, branch)
	var question *NeedsConfirmation
	if err != nil && !errors.As(err, &question) {
		s.result.Failure, err = &SyncFailure{failureKind(err), err}, nil
	}
	return errors.Join(err, s.count())
}

// lock 取得記憶庫的寫入鎖，並以當下的設定重新核對授權與內容選擇。
func (s *syncRun) lock() (unlock func(), err error) {
	if unlock, err = lockLibrary(s.RuntimeRoot); err != nil {
		return nil, err
	}
	if err := s.reload(); err != nil {
		unlock()
		return nil, err
	}
	return unlock, nil
}

func (s *syncRun) reload() error {
	access, err := s.authorize()
	if err == nil {
		s.policy, err = openSyncPolicy(s.RuntimeRoot, s.dataRoot, access)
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
		return "", &NeedsConfirmation{"記憶庫已有遠端 " + urlUser.ReplaceAllString(target, "://") + "，但尚未確認它是你本人的私人儲存庫，沒有連線或推送。" + remoteMeaning +
			"確認後執行 munin memory-sync --remote " + remotes[0] + " --confirm"}
	}
	s.repo.remote = remotes[0]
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
		return "", &NeedsConfirmation{"遠端 " + name + " 對應多個位址：" + urlUser.ReplaceAllString(strings.Join(list, "、"), "://") +
			"。Munin 只使用一個，沒有連線或推送。使用者決定後執行 munin memory-sync --remote <位址> --confirm，其他位址會從這個遠端移除"}
	}
	return list[0], nil
}

// digest 辨識位址而不另存一份，位址可能含憑證。
func digest(text string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(text))) }

func (s *syncRun) setRemote() error {
	remotes, err := git(s.repo.root, "remote")
	if err != nil || len(remotes) > 1 {
		return err // 多個遠端由 confirmedRemote 說明
	}
	name := "origin"
	if len(remotes) == 0 {
		_, err = s.repo.run(nil, "remote", "add", name, s.Remote)
	} else if name = remotes[0]; s.Remote != name {
		err = s.changeRemote(name)
	}
	if err != nil {
		return err
	}
	target, err := s.singleAddress(name)
	if err == nil {
		_, err = s.repo.run(nil, "config", remoteKey, digest(target))
	}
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
	head      string
	tree      gitTree
	put       map[string][]byte // nil 表示刪除
	drop      []string          // 不應被追蹤的檔案
	exposed   []string          // 舊提交疑似含憑證的檔案
	localized int               // 改為本機限定的項目
	held      []Held
	notes     []string
}

func (p *localPlan) hold(name, prefix string, reason *heldReason) {
	if reason.restricted {
		name, prefix = "", "" // 檔名可能透露隔離的對象
	}
	p.held = append(p.held, Held{name, prefix + reason.text})
}

func (s *syncRun) plan() (*localPlan, error) {
	p := &localPlan{head: s.repo.commit("HEAD"), put: map[string][]byte{}}
	var err error
	if p.tree, err = s.repo.tree(p.head); err != nil {
		return nil, err
	}
	if err := s.repo.load(p.tree); err != nil {
		return nil, err
	}
	work, others, err := readWork(s.repo.root, p.tree)
	if err != nil {
		return nil, err
	}
	names := map[string]bool{}
	for name := range p.tree {
		names[name] = true
	}
	for name := range work {
		names[name] = true
	}
	eligible, deleted, outside := 0, 0, 0
	localized := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(names)) {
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
		if exists && same(old, current.data) {
			if reason := s.policy.verdict(name, old); reason != nil && !reason.outside {
				p.hold(name, "已提交的版本", reason)
			}
			continue
		}
		if reason := s.policy.change(name, current.data, old); reason != nil {
			if reason.outside {
				outside++
			} else {
				p.hold(name, "", reason)
			}
			continue
		}
		if !exists {
			deleted++
			localized[name] = s.policy.privateFiles[name]
		}
		p.put[name] = current.data
		if tracked && explicitSecret(string(old), "") != nil {
			p.exposed = append(p.exposed, name)
		}
		if classify(name).markdown() {
			kept := map[string]bool{}
			for _, e := range ParseDocument(current.data).Entries() {
				kept[e.ID] = true
			}
			for _, e := range ParseDocument(old).Entries() {
				if !kept[e.ID] && s.policy.privateIDs[e.ID] {
					localized[e.ID], localized[name] = true, false // 整個檔案搬移時以條目計算
				}
			}
		}
	}
	if deleted >= 3 && deleted*2 > eligible && !(s.Confirmed && s.Remote == "" && !s.CleanHistory) {
		return nil, &NeedsConfirmation{fmt.Sprintf("記憶庫少了 %d 個已追蹤的檔案，超過一半，尚未提交或同步。若是誤刪或尚未掛載，請先復原。確定要刪除時，使用者確認後執行 munin memory-sync --confirm", deleted)}
	}
	for _, moved := range localized {
		if moved {
			p.localized++
		}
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
	if err := excludePrivate(s.dataRoot, &InitReport{}); err != nil {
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
		return nil
	}
	next := maps.Clone(p.tree)
	for _, name := range p.drop {
		delete(next, name)
	}
	if err := s.storeAll(next, p.put); err != nil {
		return err
	}
	commit, err := s.repo.commitTree(next, "munin: 保存本機變更", p.head)
	if err == nil {
		err = s.repo.advance(commit, p.head)
	}
	if err != nil {
		return err
	}
	s.result.Committed = true
	s.copies += p.localized + len(p.drop) + len(p.exposed)
	if p.localized > 0 {
		s.note(fmt.Sprintf("%d 項已改為本機限定，之後不再同步。%s", p.localized, remainingCopies))
	}
	if n := len(p.drop); n > 0 {
		s.note(fmt.Sprintf("%d 個不應同步的檔案原本被 Git 追蹤（%s），已停止追蹤，檔案仍留在這台電腦。%s", n, strings.Join(shorten(p.drop), "、"), remainingCopies))
	}
	if len(p.exposed) > 0 {
		s.note("先前的提交疑似含憑證（" + strings.Join(shorten(p.exposed), "、") + "），請更換該憑證。" + remainingCopies)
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
		if s.ReceiveOnly {
			if head == theirs {
				s.result.Remote = RemoteSynced
			}
			return nil
		}
		if head == "" {
			return nil // 沒有任何可同步的內容
		}
		if head != theirs {
			if head, err = s.publishable(head, theirs); err != nil || head == "" {
				return err
			}
			if _, err = s.repo.run(nil, "push", "--porcelain", "--no-follow-tags", "--recurse-submodules=no", remote, head+":refs/heads/"+target); overtaken(err) {
				continue
			}
			if err != nil {
				return err
			}
			s.result.Pushed = true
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
	if !s.ReceiveOnly {
		if err := s.commitLocal(); err != nil { // 連線期間可能又有保存
			return err
		}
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
	next := maps.Clone(trees[2])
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
			return &NeedsConfirmation{"兩台設備都改了 " + name + "，其中一方是連結或子模組，無法合併。請使用者以 Git 自行合併後再同步"}
		}
	}
	m, err := mergeLibrary(files[0], files[1], files[2])
	if err != nil {
		return err
	}
	if err := s.storeAll(next, m.files); err != nil {
		return err
	}
	if err := s.apply(trees[1], next); err != nil {
		return err
	}
	commit := theirs
	if !s.ReceiveOnly {
		if err := s.reload(); err != nil { // 合併可能帶來新的設定
			return err
		}
		// 合併結果同樣須通過判定。通不過的只留在工作檔，提交中維持任一方原有的版本。
		for name, data := range m.files {
			if next[name] == trees[1][name] {
				continue
			}
			reason := s.policy.change(name, data, files[1][name], files[2][name])
			if reason == nil {
				continue
			}
			if delete(next, name); trees[2][name].id != "" {
				next[name] = trees[2][name]
			}
			if !reason.outside {
				p := localPlan{held: s.result.Held}
				p.hold(name, "合併後", reason)
				s.result.Held = p.held
			}
		}
		if !maps.Equal(next, trees[2]) {
			if commit, err = s.repo.commitTree(next, "munin: 合併其他設備的變更", head, theirs); err != nil {
				return err
			}
			s.result.Committed = true
		}
		if removed > 0 {
			s.copies += removed
			s.note(fmt.Sprintf("遠端含 %d 個不應同步的檔案，已停止追蹤且未寫入這台電腦。%s", removed, remainingCopies))
		}
	}
	if err := s.repo.advance(commit, head); err != nil {
		return err
	}
	s.result.Received = true
	s.result.Conflicts += m.conflicts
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

// apply 把 from 到 to 的變更寫進記憶庫。這台沒有納入提交的內容以同樣的規則合併，不會被覆寫。
func (s *syncRun) apply(from, to gitTree) error {
	if err := s.repo.load(from, to); err != nil {
		return err
	}
	names := map[string]bool{}
	for _, tree := range []gitTree{from, to} {
		for name, file := range tree {
			// 任一方是連結或子模組時沒有可寫入的正文，工作檔維持原狀。
			other := from[name].id != "" && !from[name].regular() || to[name].id != "" && !to[name].regular()
			if file.regular() && !other && classify(name) != classNever && from[name].id != to[name].id {
				names[name] = true
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(names)) {
		if err := s.applyFile(name, s.repo.content(from, name), s.repo.content(to, name)); err != nil {
			return fmt.Errorf("無法寫入 %s，遠端的變更尚未全部套用，重新同步即可續做：%w", name, err)
		}
	}
	return nil
}

func (s *syncRun) applyFile(name string, before, after []byte) error {
	full := filepath.Join(s.repo.root, filepath.FromSlash(name))
	if realPath(full) != full {
		return nil // 使用者以連結取代，不改動連結的目標
	}
	if name == settingsFile { // 一般偏好的寫入以 config.json 的鎖協調
		unlock, err := Lock(filepath.Join(s.RuntimeRoot, configFile+".lock"))
		if err != nil {
			return err
		}
		defer unlock()
	}
	read := func() ([]byte, error) {
		data, err := os.ReadFile(full)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return data, err
	}
	for {
		current, err := read()
		if err != nil {
			return err
		}
		data := after
		if !same(current, before) {
			if classify(name) == classOther {
				return nil
			}
			m, err := mergeLibrary(map[string][]byte{name: before}, map[string][]byte{name: current}, map[string][]byte{name: after})
			if err != nil {
				return err
			}
			if changed, ok := m.files[name]; ok {
				data = changed
			}
			s.result.Conflicts += m.conflicts
		} else if before == nil && classify(name) == classOther {
			return nil // 其他類型的檔案只更新，不新增
		}
		if same(data, current) {
			return nil
		}
		// 使用者可能正在編輯，合併期間有變動就重做。
		if latest, err := read(); err != nil || !same(latest, current) {
			if err != nil {
				return err
			}
			continue
		}
		if data != nil {
			if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
				return err
			}
			return WriteFileAtomic(full, data)
		}
		if err := os.Remove(full); err != nil {
			return err
		}
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			if os.Remove(filepath.Join(s.repo.root, filepath.FromSlash(dir))) != nil {
				break // 還有其他內容
			}
		}
		return nil
	}
}

// publishable 以目前的設定與授權檢查尚未送出的每一個提交，不只最新內容。推送會連同整段歷史一起送出。
// 其他設備已改為不同步時回傳空字串。
func (s *syncRun) publishable(head, theirs string) (string, error) {
	unlock, err := s.lock()
	if err != nil {
		return "", err
	}
	defer unlock()
	if s.policy.storage == "local" || s.policy.timing == "manual" && s.Event != SyncManual {
		s.note("取得其他設備的設定後，已改為純本機或只在使用者要求時同步，因此沒有推送")
		return "", nil
	}
	unsafe, err := s.unsafe(head, theirs)
	if err != nil || len(unsafe) == 0 {
		return head, err
	}
	if !s.CleanHistory || !s.Confirmed {
		return "", &NeedsConfirmation{"尚未送出的提交含不能離開這台電腦的內容：" + strings.Join(shorten(unsafe), "、") +
			"。沒有推送任何內容。使用者確認後執行 munin memory-sync --clean-history --confirm，只送出目前合格的內容，舊提交留在這台電腦的 refs/munin/ 下，不合格的檔案改為不追蹤"}
	}
	if s.repo.commit("HEAD") != head {
		return "", errors.New("整理期間記憶庫又有新的提交，請重新執行")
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
	for name := range joinTrees(tree, remote) {
		if tree[name] == remote[name] || s.judge(introducedFile{name, tree[name], []gitFile{remote[name]}}) == nil {
			continue
		}
		if delete(tree, name); remote[name].id != "" {
			tree[name] = remote[name]
		}
	}
	clean := theirs
	if !maps.Equal(tree, remote) {
		if clean, err = s.repo.commitTree(tree, "munin: 目前內容", theirs); err != nil {
			return "", err
		}
		s.result.Committed = true
	}
	if clean == "" {
		return "", errors.New("目前沒有可以送出的內容")
	}
	if _, err := s.repo.run(nil, "update-ref", "refs/munin/before-clean-"+head[:12], head); err != nil {
		return "", err
	}
	if err := s.repo.advance(clean, head); err != nil {
		return "", err
	}
	if unsafe, err = s.unsafe(clean, theirs); err != nil || len(unsafe) > 0 {
		return "", errors.Join(errors.New("整理後仍有不能送出的內容，沒有推送"), err)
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
	files, err := s.repo.introduced(head, theirs)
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
		text := file.path + "（" + reason.text + "）"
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
	s.result.Decisions = 0
	for name := range tree {
		s.result.Decisions += countConflicts(name, s.repo.content(tree, name))
	}
	return err
}

func (s *syncRun) saveState(state SyncState, failed error) error {
	state.Time, state.Decisions, state.Behind = s.Now, s.result.Decisions, s.result.Behind
	if !s.ReceiveOnly {
		state.Held = len(s.result.Held)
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
		state.Error, state.Success = "", s.Now
	case !s.ReceiveOnly: // 只取得內容時，先前未送出的失敗仍然存在
		state.Error = ""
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
func SyncNeeded(ctx context.Context, r SyncRequest) (bool, error) {
	r.Event = SyncSchedule
	s := &syncRun{SyncRequest: r, result: &SyncResult{}}
	skipped, err := s.prepare(ctx)
	var restricted *Restricted
	if errors.As(err, &restricted) { // 依設定不同步，不是失敗
		return false, nil
	}
	if err != nil || skipped != "" {
		return false, err
	}
	state, err := ReadSyncState(r.RuntimeRoot)
	if err != nil || state.Error != "" || state.Decisions != state.Reported || !HasRepository(s.dataRoot) {
		return true, nil
	}
	unlock, err := s.lock()
	if err != nil {
		return false, err
	}
	p, err := s.plan()
	unlock()
	var question *NeedsConfirmation
	if errors.As(err, &question) || err == nil && len(p.put)+len(p.drop) > 0 {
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
