package keeper

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"milktea-munin/memory"
)

const (
	aiRetry   = 24 * time.Hour // AI 未回報完成時，隔多久才再次請求
	aiTimeout = time.Hour
)

// Job 是執行模組提供的一項維護工作。兩個函式都不呼叫模型。
type Job struct {
	// Check 只讀取並回報有沒有增量，沒有增量時不會呼叫 Run。以 *Unchanged 作為錯誤時，同時回報目前的數量。
	Check func(context.Context) (changed bool, err error)
	// Run 處理程式能判斷的增量，其餘以 Outcome 交回。
	Run func(context.Context) (Outcome, error)
	// Blocked 回報這台設備沒有啟用對應功能的原因，空字串表示可以排入。可為 nil，只讀取本機設定。
	Blocked func() string
}

// Outcome 是處理增量後的結果，零值表示已完成。
type Outcome struct {
	NeedsAI bool // 仍有增量需要 AI 判斷
	// Decisions 是這項工作目前未決的總數，包含先前尚未決定的事項。
	// 沒有增量或執行失敗時，Keeper 會沿用上次的數量。
	Decisions int
	// Unfinished 是目前沒有完成的安全核對，須由使用者處理來源，與待決事項分開計算。
	Unfinished int
	Items      []string // 待決事項的識別，見 TaskState.Items
	Judging    []string // 這次交給 AI 判斷的事項，見 TaskState.Judging
}

// Unchanged 表示沒有增量，並回報目前的數量。沒有回報時沿用上次的數量。
type Unchanged struct {
	Decisions, Unfinished int
	Items                 []string // 見 TaskState.Items
}

func (*Unchanged) Error() string { return "沒有增量" }

// Report 是一次喚醒的結果。
type Report struct {
	Results    map[string]string // 這次處理的工作與結果
	NeedsAI    []string          // 這次要交給 AI 的工作
	Decisions  int               // 這次有增量的工作目前未決的總數
	Unfinished int               // 這次有增量的工作目前未完成的安全核對
}

// TaskStatus 是一項工作的排程情形。
type TaskStatus struct {
	Name, Group, Interval string
	Blocked               string    // 不排入的原因，空字串表示已排入
	Due                   time.Time // 下次到期，零值表示下次喚醒就執行
	TaskState
}

// Status 是設定入口需要的完整狀態。
type Status struct {
	Settings  Settings
	Device    Device
	Manager   string // 管理電腦的設備識別，空字串表示尚未指定
	Installed bool   // 排程項目實際存在
	LastWake  time.Time
	Tasks     []TaskStatus
	Refused   string // 最近一次喚醒時，設定中的 AI 不獲准啟動的原因
	Gaps      []string
}

// Stuck 表示有工作等待 AI 判斷，而 AI 不獲准啟動。
func (s *Status) Stuck() bool {
	return s.Settings.Enabled && s.Refused != "" && slices.ContainsFunc(s.Tasks, func(t TaskStatus) bool {
		return t.Blocked == "" && (t.Result == NeedsAI || len(t.Judging) > 0)
	})
}

// Status 讀取設定、排程與各項工作的狀態。停用後不再喚醒，因此查詢時一併整理記憶庫中的啟用紀錄。
func (k *Keeper) Status() (*Status, error) {
	status, err := k.Inspect()
	if err == nil {
		k.Tidy(status)
	}
	return status, err
}

// Tidy 在停用時移除記憶庫中的啟用紀錄，未能移除時記為缺口。
func (k *Keeper) Tidy(status *Status) {
	if status.Settings.Enabled || k.ReadOnly {
		return
	}
	if err := k.SyncRecord(); err != nil {
		status.Gaps = append(status.Gaps, fmt.Sprintf("Keeper 已停用，但記憶庫中的啟用紀錄尚未移除，換機時可能誤判為啟用：%v", err))
	}
}

// Inspect 與 Status 相同，但不整理啟用紀錄。提供結果以前還要核對授權的命令在核對後才以 Tidy 整理。
func (k *Keeper) Inspect() (*Status, error) {
	settings, err := k.Settings()
	if err != nil {
		return nil, err
	}
	status, err := k.plan(settings)
	if err != nil {
		return nil, err
	}
	for _, s := range k.Schedulers {
		if !settings.Enabled || s.Name() != settings.Scheduler {
			continue
		}
		if status.Installed, err = s.Installed(status.Device.ID); err != nil {
			status.Gaps = append(status.Gaps, fmt.Sprintf("無法確認 %s 排程：%v", s.Name(), err))
		} else if !status.Installed {
			status.Gaps = append(status.Gaps, s.Name()+" 的排程項目不存在，需重新啟用")
		}
	}
	if settings.Enabled && status.LastWake.IsZero() {
		status.Gaps = append(status.Gaps, "尚未收到排程喚醒，無法確認排程實際運作")
	}
	if settings.Enabled && settings.Agent == "" {
		status.Gaps = append(status.Gaps, "未指定 AI，需要判斷的工作會停在「"+resultText[NeedsAI]+"」")
	}
	if status.Stuck() {
		status.Gaps = append(status.Gaps, fmt.Sprintf("最近一次喚醒時 %s 無權處理維護工作，沒有啟動，需要判斷的工作會停在「%s」。調整後由下次喚醒重新核對：%s", settings.Agent, resultText[NeedsAI], status.Refused))
	} else if settings.Enabled && settings.Agent != "" {
		waiting := func(undelivered bool) bool {
			return slices.ContainsFunc(status.Tasks, func(t TaskStatus) bool {
				return t.Blocked == "" && t.Result == NeedsAI && t.Undelivered == undelivered
			})
		}
		if waiting(false) {
			status.Gaps = append(status.Gaps, "已請求 AI 但尚未回報完成。持續出現時，請確認 "+settings.Agent+" 有執行 munin 及寫入本機狀態目錄的權限")
		}
		if waiting(true) {
			status.Gaps = append(status.Gaps, "最近一次喚醒沒有完成啟動 "+settings.Agent+" 以前的核對，需要判斷的工作尚未交付，由下次喚醒重新核對")
		}
	}
	for i, t := range status.Tasks { // 只供顯示：尚未交付的不等正常間隔，見 run 的 deliver
		if settings.Enabled && settings.Agent != "" && t.Result == NeedsAI && t.Undelivered {
			status.Tasks[i].Due = time.Time{}
		}
	}
	return status, nil
}

func (k *Keeper) refusal(s Settings) *refusal {
	if k.Permitted == nil || s.Agent == "" {
		return nil
	}
	if err := k.Permitted(s); err != nil {
		return &refusal{s.Agent, err.Error()}
	}
	return nil
}

// plan 判斷每項工作是否排入及何時到期，只讀取本機資料。
func (k *Keeper) plan(settings Settings) (*Status, error) {
	device, err := readDevice(filepath.Join(k.RuntimeRoot, deviceFile))
	if errors.Is(err, fs.ErrNotExist) {
		if err = nil; !k.ReadOnly {
			if err = os.MkdirAll(k.RuntimeRoot, 0o700); err == nil {
				device, err = LocalDevice(k.RuntimeRoot)
			}
		}
	}
	if err != nil {
		return nil, err
	}
	state, err := k.readState()
	if err != nil {
		return nil, err
	}
	dataRoot, memoryEnabled, err := k.library()
	if err != nil {
		return nil, err
	}
	status := &Status{Settings: settings, Device: device, LastWake: state.LastWake}
	if state.Refused != nil && state.Refused.Agent == settings.Agent {
		status.Refused = state.Refused.Reason
	}
	hasRemote := false
	if dataRoot != "" {
		if hasRemote, err = memory.HasRemote(dataRoot); err != nil {
			status.Gaps = append(status.Gaps, "無法讀取記憶庫的 Git 遠端設定，暫不排入補同步")
		}
		if status.Manager, err = manager(dataRoot); err != nil {
			status.Gaps = append(status.Gaps, "無法確認管理電腦，暫停共用整理："+err.Error())
		} else if status.Manager == "" && memoryEnabled {
			status.Gaps = append(status.Gaps, "尚未指定管理電腦，共用整理不會執行")
		}
	}
	for _, t := range tasks {
		ts := TaskStatus{Name: t.name, Group: t.group, Interval: settings.interval(t.group), TaskState: state.Tasks[t.name]}
		switch {
		case len(settings.Tasks) > 0 && !slices.Contains(settings.Tasks, t.name):
			ts.Blocked = "未選用"
		case t.memory && !memoryEnabled:
			ts.Blocked = "未啟用 Memory"
		case t.remote && !hasRemote:
			ts.Blocked = "未設定 Git 遠端"
		case t.shared && status.Manager == "":
			ts.Blocked = "尚未指定管理電腦"
		case t.shared && status.Manager != device.ID:
			ts.Blocked = "由指定的管理電腦處理"
		case k.Jobs[t.name].Check == nil:
			ts.Blocked = "執行模組尚未提供"
		case k.Jobs[t.name].Blocked != nil:
			ts.Blocked = k.Jobs[t.name].Blocked()
		}
		if ts.Due, err = ts.next(); err != nil {
			return nil, err
		}
		status.Tasks = append(status.Tasks, ts)
	}
	return status, nil
}

func (t *TaskStatus) next() (time.Time, error) {
	if t.Result == Failed || (t.LastRun.IsZero() && t.Result != NeedsAI) {
		return time.Time{}, nil
	}
	if t.Result != NeedsAI {
		return after(t.LastRun, t.Interval)
	}
	due, err := after(t.AIRequested, t.Interval)
	if retry := t.AIRequested.Add(aiRetry); retry.Before(due) {
		due = retry
	}
	return due, err
}

// Run 由排程喚醒，處理到期且有增量的工作。scheduler 是喚醒來源，與設定不符時不做任何事。
// 使用 ORCA 時由 ORCA 依 Report.NeedsAI 啟動 AI，其他排程由此直接啟動。
// 錯誤只含工作名稱與類別，排程平台可能保存輸出。設定或狀態損壞的細節由 Status 在使用者查詢時顯示。
func (k *Keeper) Run(ctx context.Context, scheduler string) (Report, error) {
	report, problems, err := k.run(ctx, scheduler)
	if err != nil {
		problems = append(problems, "設定或狀態："+errorKind(err))
	}
	if len(problems) > 0 {
		return report, errors.New(strings.Join(problems, "、"))
	}
	return report, nil
}

func (k *Keeper) run(ctx context.Context, scheduler string) (report Report, problems []string, err error) {
	report.Results = map[string]string{}
	settings, err := k.Settings()
	if err != nil || !settings.Enabled || scheduler != settings.Scheduler {
		return report, nil, err
	}
	if err := os.MkdirAll(filepath.Join(k.RuntimeRoot, stateDir), 0o700); err != nil {
		return report, nil, err
	}
	unlock, err := memory.TryLock(k.statePath("run.lock"))
	if errors.Is(err, memory.ErrLocked) {
		return report, nil, nil // 前一次喚醒仍在執行
	}
	if err != nil {
		return report, nil, err
	}
	defer unlock()

	// 捨去秒數，排程每次喚醒的秒差不會讓工作延後一輪。
	now := k.Now().UTC().Truncate(time.Minute)
	refused := k.refusal(settings)
	if err := k.updateState(func(s *state) error { s.LastWake, s.Refused = now, refused; return nil }); err != nil {
		return report, nil, err
	}
	status, err := k.plan(settings)
	if err != nil {
		return report, nil, err
	}
	// 啟用後才接入記憶庫時，在這裡補上紀錄。
	if err := k.SyncRecord(); err != nil {
		problems = append(problems, "啟用紀錄："+errorKind(err))
	}
	var needsAI []string // 核對授權以後才放入 report，途中停止時不會讓 ORCA 啟動 AI
	for _, t := range status.Tasks {
		// 時鐘曾被往回調時，未來的紀錄不能擋住工作。
		clockMovedBack := t.LastRun.After(now) || t.AIRequested.After(now)
		deliver := t.Result == NeedsAI && t.Undelivered && settings.Agent != "" && refused == nil
		due := !t.Due.After(now) || clockMovedBack || deliver
		if t.Blocked != "" || !due {
			continue
		}
		next, changed := process(ctx, k.Jobs[t.Name], t.TaskState, now)
		if next.Result == Failed {
			problems = append(problems, t.Name+"："+next.Error)
		}
		next.Undelivered = next.Result == NeedsAI && settings.Agent != "" // 通過啟動以前的核對才算交付，核對不了時下次喚醒重試
		// 狀態先存檔才算完成，存檔失敗時停止，避免反覆請求 AI。
		if err := k.record(t.Name, next, changed); err != nil {
			return report, problems, err
		}
		report.Results[t.Name] = next.Result
		if next.Result == NeedsAI {
			needsAI = append(needsAI, t.Name)
		}
		if next.Result == Pending && changed {
			report.Decisions += next.Decisions
			report.Unfinished += next.Unfinished
		}
	}
	if len(needsAI) > 0 && settings.Agent != "" {
		// 工作執行期間授權可能已改變，因此在啟動以前重新讀取並核對，以這次的結果為準。
		if err := memory.HoldConfig(k.RuntimeRoot, func() error {
			refused = k.refusal(settings)
			return k.updateState(func(s *state) error {
				s.Refused = refused
				for _, name := range needsAI {
					t := s.Tasks[name]
					t.Undelivered = refused != nil
					s.Tasks[name] = t
				}
				return nil
			})
		}); err != nil {
			return report, problems, err
		}
		if refused == nil { // 不允許的原因由 Status 列為缺口
			report.NeedsAI = needsAI
		}
	}
	if len(report.NeedsAI) > 0 && settings.Scheduler != orcaName {
		if err := k.startAI(ctx, settings); err != nil {
			problems = append(problems, "呼叫 "+settings.Agent+"："+errorKind(err))
			if err := k.log("ai", Failed, errorKind(err)); err != nil {
				problems = append(problems, "執行紀錄："+errorKind(err))
			}
		}
		after, err := k.readState()
		if err != nil {
			problems = append(problems, "狀態："+errorKind(err))
		}
		for _, name := range report.NeedsAI {
			report.Results[name] = after.Tasks[name].Result
			if after.Tasks[name].Result == Pending {
				report.Decisions += after.Tasks[name].Decisions
			}
		}
	}
	if report.Decisions+report.Unfinished > 0 && k.Notify != nil {
		if err := k.Notify(report); err != nil {
			problems = append(problems, "通知："+errorKind(err))
		}
	}
	return report, problems, nil
}

func process(ctx context.Context, job Job, t TaskState, now time.Time) (next TaskState, changed bool) {
	changed, err := job.Check(ctx)
	same := &Unchanged{t.Decisions, t.Unfinished, t.Items}
	if errors.As(err, &same) {
		changed, err = false, nil
	}
	var outcome Outcome
	if err == nil && changed {
		outcome, err = job.Run(ctx)
	}
	switch {
	case err != nil:
		return TaskState{LastRun: t.LastRun, Result: Failed, Error: errorKind(err), Decisions: t.Decisions, Unfinished: t.Unfinished, Items: t.Items, Judging: t.Judging}, true
	case !changed:
		next = TaskState{LastRun: now, Result: Idle, Decisions: same.Decisions, Unfinished: same.Unfinished, Items: same.Items}
		if next.waiting() {
			next.Result = Pending
		}
		return next, next.Decisions != t.Decisions || next.Unfinished != t.Unfinished
	case outcome.NeedsAI:
		decisions := outcome.Decisions
		if outcome.Items == nil { // 沒有識別時數量由 AI 回報，在此之前不減少
			decisions = max(t.Decisions, decisions)
		}
		return TaskState{LastRun: t.LastRun, Result: NeedsAI, Decisions: decisions, Unfinished: outcome.Unfinished, Items: outcome.Items, Judging: outcome.Judging, AIRequested: now}, true
	}
	next = TaskState{LastRun: now, Decisions: outcome.Decisions, Unfinished: outcome.Unfinished, Items: outcome.Items}
	next.settle()
	return next, true
}

func (t TaskState) waiting() bool { return t.Decisions+t.Unfinished > 0 }

// settle 依剩餘的數量決定處理完畢後的結果。失敗的工作仍需重試，只更新數量。
func (t *TaskState) settle() {
	switch {
	case t.Result == Failed:
	case t.waiting():
		t.Result = Pending
	default:
		t.Result = Done
	}
}

// record 保存結果。沒有增量時只更新狀態，不留執行紀錄。
func (k *Keeper) record(name string, t TaskState, changed bool) error {
	if err := k.updateState(func(s *state) error {
		t.Ignored = s.Tasks[name].Ignored // 執行期間可能又有事項決定不再詢問
		s.Tasks[name] = t
		return nil
	}); err != nil {
		return err
	}
	if !changed {
		return nil
	}
	return k.log(name, t.Result, t.Error)
}

// KeepDecisions 讓 Finish 沿用先前的待決數量。
const KeepDecisions = -1

// Finish 回報 AI 已處理完待判斷的工作，或使用者已決定待決事項。decisions 是目前仍未決的總數。
func (k *Keeper) Finish(name string, decisions int) error {
	if decisions < KeepDecisions {
		return fmt.Errorf("待決數量無效：%s %d", name, decisions)
	}
	return k.finish(name, func(t *TaskState) error {
		if t.Result != NeedsAI && (t.Decisions == 0 || decisions == KeepDecisions) {
			return fmt.Errorf("%s 目前沒有%s的內容，或未說明剩餘的待決數量，未變更", name, resultText[NeedsAI])
		}
		if decisions != KeepDecisions && decisions != t.Decisions {
			t.Decisions, t.Items = decisions, nil // 只知道數量，不知道剩下哪些
		}
		return nil
	})
}

// FinishItems 與 Finish 相同，用於有識別的事項。items 是目前仍未決的事項，ignored 是這次決定不再詢問的事項。
// more 表示還有事項等待 AI 判斷，工作因此維持待判斷，隔天再請求。
func (k *Keeper) FinishItems(name string, items, ignored []string, more bool) error {
	return k.finish(name, func(t *TaskState) error {
		if t.Result != NeedsAI && t.Decisions == 0 {
			return fmt.Errorf("%s 目前沒有%s或待決的內容，未變更", name, resultText[NeedsAI])
		}
		t.Decisions, t.Items = len(items), items
		if t.Result == NeedsAI { // 失敗的工作保留這一批，之後重試
			t.Judging = nil
		}
		for _, id := range ignored {
			if !slices.Contains(t.Ignored, id) {
				t.Ignored = append(t.Ignored, id)
			}
		}
		if more && t.Result == NeedsAI {
			return errUnfinished
		}
		return nil
	})
}

var errUnfinished = errors.New("還有事項等待判斷")

func (k *Keeper) finish(name string, change func(*TaskState) error) error {
	if !knownTask(name) {
		return fmt.Errorf("沒有名為 %q 的維護工作", name)
	}
	if err := os.MkdirAll(filepath.Join(k.RuntimeRoot, stateDir), 0o700); err != nil {
		return err
	}
	var t TaskState
	if err := k.updateState(func(s *state) error {
		t = s.Tasks[name]
		err := change(&t)
		if err != nil && err != errUnfinished {
			return err
		}
		if err == nil {
			if t.Result == NeedsAI {
				t.LastRun, t.AIRequested, t.Undelivered = k.Now().UTC().Truncate(time.Minute), time.Time{}, false
			}
			t.settle()
		}
		s.Tasks[name] = t
		return nil
	}); err != nil {
		return err
	}
	return k.log(name, t.Result, t.Error)
}

// Settle 在使用者自行處理後更新兩種數量。先前沒有任何事項時不變更，留給下次喚醒計算。items 是剩餘事項的識別，沒有識別的工作省略。
func (k *Keeper) Settle(name string, decisions, unfinished int, items ...string) error {
	if !knownTask(name) || decisions < 0 || unfinished < 0 {
		return fmt.Errorf("工作名稱或數量無效：%s %d %d", name, decisions, unfinished)
	}
	var t TaskState
	unchanged := errors.New("沒有需要更新的數量")
	err := k.updateState(func(s *state) error {
		t = s.Tasks[name]
		if !t.waiting() || t.Result == NeedsAI || t.Decisions == decisions && t.Unfinished == unfinished && slices.Equal(t.Items, items) {
			return unchanged
		}
		t.Decisions, t.Unfinished, t.Items = decisions, unfinished, items
		t.settle()
		s.Tasks[name] = t
		return nil
	})
	if errors.Is(err, unchanged) {
		return nil
	}
	if err != nil {
		return err
	}
	return k.log(name, t.Result, t.Error)
}

// agentArgs 只給回報 Keeper 狀態所需的權限。codex 只能寫入工作目錄，也就是 Runtime Root，claude 只能執行兩個命令。
var agentArgs = map[string]func(k *Keeper) []string{
	"codex": func(k *Keeper) []string {
		return []string{"exec", "--skip-git-repo-check", "--sandbox", "workspace-write", k.prompt()}
	},
	"claude": func(k *Keeper) []string {
		return []string{"-p", k.prompt(), "--allowedTools", "Bash(" + k.command("keeper-status") + ")", "Bash(" + k.command("keeper-done") + " *)"}
	},
}

// UnattendedEnv 標明對話由 Keeper 啟動、沒有使用者在看，通知因此留給下一個對話。
const UnattendedEnv = "MUNIN_UNATTENDED"

func (k *Keeper) startAI(ctx context.Context, s Settings) error {
	ctx, cancel := context.WithTimeout(ctx, aiTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, s.AgentPath, agentArgs[s.Agent](k)...)
	cmd.Dir = k.RuntimeRoot
	// 排程環境的 PATH 很短，AI 需要的執行環境通常與它裝在同一處。
	cmd.Env = append(slices.DeleteFunc(os.Environ(), func(v string) bool { return strings.HasPrefix(v, "PATH=") }),
		"PATH="+filepath.Dir(s.AgentPath)+string(os.PathListSeparator)+os.Getenv("PATH"), UnattendedEnv+"=1")
	err := cmd.Run()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}
