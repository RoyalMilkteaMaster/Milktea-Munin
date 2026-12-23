package keeper

import (
	"context"
	"errors"
	"fmt"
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
	// Check 只讀取並回報有沒有增量，沒有增量時不會呼叫 Run。
	Check func(context.Context) (changed bool, err error)
	// Run 處理程式能判斷的增量，其餘以 Outcome 交回。
	Run func(context.Context) (Outcome, error)
}

// Outcome 是處理增量後的結果，零值表示已完成。
type Outcome struct {
	NeedsAI   bool // 仍有增量需要 AI 判斷
	Decisions int  // 需要使用者決定的數量
}

// Report 是一次喚醒的結果。
type Report struct {
	Results   map[string]string // 這次處理的工作與結果
	NeedsAI   []string          // 這次要交給 AI 的工作
	Decisions int               // 這次新增的待決數量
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
	Gaps      []string
}

// Status 讀取設定、排程與各項工作的狀態。
func (k *Keeper) Status() (*Status, error) {
	settings, err := k.Settings()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(k.RuntimeRoot, stateDir), 0o700); err != nil {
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
	return status, nil
}

// plan 判斷每項工作是否排入及何時到期，只讀取本機資料。
func (k *Keeper) plan(settings Settings) (*Status, error) {
	device, err := LocalDevice(k.RuntimeRoot)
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
func (k *Keeper) Run(ctx context.Context, scheduler string) (Report, error) {
	report := Report{Results: map[string]string{}}
	settings, err := k.Settings()
	if err != nil || !settings.Enabled || scheduler != settings.Scheduler {
		return report, err
	}
	if err := os.MkdirAll(filepath.Join(k.RuntimeRoot, stateDir), 0o700); err != nil {
		return report, err
	}
	unlock, err := memory.TryLock(k.statePath("run.lock"))
	if errors.Is(err, memory.ErrLocked) {
		return report, nil // 前一次喚醒仍在執行
	}
	if err != nil {
		return report, err
	}
	defer unlock()

	// 捨去秒數，排程每次喚醒的秒差不會讓工作延後一輪。
	now := k.Now().UTC().Truncate(time.Minute)
	if err := k.updateState(func(s *state) error { s.LastWake = now; return nil }); err != nil {
		return report, err
	}
	status, err := k.plan(settings)
	if err != nil {
		return report, err
	}
	var problems []error
	for _, t := range status.Tasks {
		// 時鐘曾被往回調時，未來的紀錄不能擋住工作。
		clockMovedBack := t.LastRun.After(now) || t.AIRequested.After(now)
		if t.Blocked != "" || (t.Due.After(now) && !clockMovedBack) {
			continue
		}
		next, err := process(ctx, k.Jobs[t.Name], t.TaskState, now)
		if err != nil {
			problems = append(problems, fmt.Errorf("%s：%w", t.Name, err))
		}
		// 狀態先存檔才算完成，存檔失敗時停止，避免反覆請求 AI。
		if err := k.record(t.Name, next); err != nil {
			return report, errors.Join(append(problems, err)...)
		}
		report.Results[t.Name] = next.Result
		if next.Result == NeedsAI {
			report.NeedsAI = append(report.NeedsAI, t.Name)
		}
		if next.Result == Pending {
			report.Decisions += next.Decisions
		}
	}
	if len(report.NeedsAI) > 0 && settings.Agent == "" {
		report.NeedsAI = nil
	}
	if len(report.NeedsAI) > 0 && settings.Scheduler != orcaName {
		if err := k.startAI(ctx, settings); err != nil {
			problems = append(problems, fmt.Errorf("呼叫 %s 未成功：%w", settings.Agent, err), k.log("ai", Failed, errorKind(err)))
		}
		after, err := k.readState()
		if err != nil {
			problems = append(problems, err)
		}
		for _, name := range report.NeedsAI {
			report.Results[name] = after.Tasks[name].Result
			report.Decisions += after.Tasks[name].Decisions
		}
	}
	if report.Decisions > 0 && k.Notify != nil {
		problems = append(problems, k.Notify(report))
	}
	return report, errors.Join(problems...)
}

func process(ctx context.Context, job Job, t TaskState, now time.Time) (TaskState, error) {
	changed, err := job.Check(ctx)
	var outcome Outcome
	if err == nil && changed {
		outcome, err = job.Run(ctx)
	}
	switch {
	case err != nil:
		return TaskState{LastRun: t.LastRun, Result: Failed, Error: errorKind(err)}, err
	case !changed:
		return TaskState{LastRun: now, Result: Idle}, nil
	case outcome.NeedsAI:
		return TaskState{LastRun: t.LastRun, Result: NeedsAI, Decisions: outcome.Decisions, AIRequested: now}, nil
	case outcome.Decisions > 0:
		return TaskState{LastRun: now, Result: Pending, Decisions: outcome.Decisions}, nil
	}
	return TaskState{LastRun: now, Result: Done}, nil
}

// record 保存結果。無待辦只更新狀態，不留執行紀錄。
func (k *Keeper) record(name string, t TaskState) error {
	if err := k.updateState(func(s *state) error { s.Tasks[name] = t; return nil }); err != nil {
		return err
	}
	if t.Result == Idle {
		return nil
	}
	return k.log(name, t.Result, t.Error)
}

// Finish 由 AI 回報待判斷的工作已完成，decisions 是需要使用者決定的數量。
func (k *Keeper) Finish(name string, decisions int) error {
	if !knownTask(name) || decisions < 0 {
		return fmt.Errorf("工作名稱或待決數量無效：%s %d", name, decisions)
	}
	done := TaskState{LastRun: k.Now().UTC().Truncate(time.Minute), Result: Done, Decisions: decisions}
	if decisions > 0 {
		done.Result = Pending
	}
	if err := os.MkdirAll(filepath.Join(k.RuntimeRoot, stateDir), 0o700); err != nil {
		return err
	}
	if err := k.updateState(func(s *state) error {
		if s.Tasks[name].Result != NeedsAI {
			return fmt.Errorf("%s 目前沒有%s的內容，未變更", name, resultText[NeedsAI])
		}
		s.Tasks[name] = done
		return nil
	}); err != nil {
		return err
	}
	return k.log(name, done.Result, "")
}

// agentArgs 只使用非互動模式，不略過平台原有的權限檢查。
var agentArgs = map[string]func(prompt string) []string{
	"codex":  func(prompt string) []string { return []string{"exec", "--skip-git-repo-check", prompt} },
	"claude": func(prompt string) []string { return []string{"-p", prompt} },
}

func (k *Keeper) startAI(ctx context.Context, s Settings) error {
	ctx, cancel := context.WithTimeout(ctx, aiTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, s.AgentPath, agentArgs[s.Agent](k.prompt())...)
	cmd.Dir = k.RuntimeRoot
	// 排程環境的 PATH 很短，AI 需要的執行環境通常與它裝在同一處。
	cmd.Env = append(slices.DeleteFunc(os.Environ(), func(v string) bool { return strings.HasPrefix(v, "PATH=") }),
		"PATH="+filepath.Dir(s.AgentPath)+string(os.PathListSeparator)+os.Getenv("PATH"))
	err := cmd.Run()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}
