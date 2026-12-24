package environment

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"milktea-munin/memory"
)

// SetupOptions 是一次環境建置的輸入。
type SetupOptions struct {
	Location     memory.InitOptions
	Scan         func() Inventory
	Run          Runner
	Profile      string        // 空字串表示沿用
	Confirmation *Confirmation // 使用者本人已確認的清單，nil 表示只比對
}

// Confirmation 是使用者看過清單後的決定，格式見 docs/environment-format.md。
type Confirmation struct {
	Install map[string][]string // 各環境這次要安裝或設定的項目
	Done    map[string][]string // 各環境中本人已處理，但盤點無法確認的項目
	Restore []string            // 要接回的功能：memory、keeper
	Keeper  struct{ Frequency, Agent, Scheduler, Workspace string }
}

// ParseConfirmation 讀取確認檔，不接受不認得的欄位。
func ParseConfirmation(data []byte) (*Confirmation, error) {
	c := &Confirmation{}
	return c, strictYAML(data, c, "確認檔")
}

// 一個項目在一個環境的處理狀態。
const (
	Satisfied    = "satisfied"    // 原本就符合
	Missing      = "missing"      // 可以安裝或設定，等待確認
	Installed    = "installed"    // 這次完成
	Declined     = "declined"     // 使用者沒有勾選
	SetupFailed  = "failed"       // 這次沒有成功
	Authorize    = "authorize"    // 已勾選，需要本人以管理員權限執行
	Incompatible = "incompatible" // 不適用這台電腦
	Manual       = "manual"       // 沒有可靠的自動方式，由本人處理
	Deferred     = "deferred"     // 專案限定
	Skipped      = "skipped"      // 忽略
)

// 登入狀態。
const (
	LoginPending = "pending" // 官方工具回報尚未登入，或無法確認
	LoginUnknown = "unknown" // 沒有可用的查詢方式
)

// Step 是一項需求在一個環境的比對或處理結果。
type Step struct {
	Requirement Requirement
	Environment string // 不分環境時為空字串
	State       string
	Detail      string
	Command     []string // 安裝或設定的指令
	Selected    bool     // 建議勾選
	Unverified  bool     // 硬體相容性未能在安裝前確認
	Login       string

	target string // 安裝來源的識別，設定類項目為空字串
}

// Name 是顯示用的識別，同一項需求在各環境分開選擇與記錄。
func (s Step) Name() string { return stepName(s.Requirement.ID, s.Environment) }

func stepName(id, environment string) string {
	if environment == "" {
		return id
	}
	return id + "（" + environment + "）"
}

func stepNames(choices map[string][]string) (names []string) {
	for environment, ids := range choices {
		for _, id := range ids {
			names = append(names, stepName(id, environment))
		}
	}
	return names
}

// actionable 表示勾選後可以執行。回報過不相容的項目仍可由使用者主動重試。
func (s Step) actionable() bool {
	return s.State == Missing || s.State == Incompatible && len(s.Command) > 0
}

func (s Step) admin() bool { return len(s.Command) > 0 && s.Command[0] == "sudo" }

// SetupReport 只記錄實際比對與完成的狀態。
type SetupReport struct {
	DataRoot     string
	Settings     Settings
	Environments []string
	Steps        []Step
	NoList       bool     // 私人資料中沒有這台電腦可用的需求清單
	Profiles     []string // 未指定個別清單時，私人資料中可用的名稱
	Sources      []SourceStatus
}

// setupState 只留在本機，以 Step.Name 記得做過的選擇與結果。安裝與否一律以重新盤點為準。
type setupState struct {
	Declined     []string          `json:"declined,omitempty"`
	Done         []string          `json:"done,omitempty"`
	Failed       map[string]string `json:"failed,omitempty"`
	Incompatible []string          `json:"incompatible,omitempty"`
}

type setup struct {
	run       Runner
	scan      func() Inventory
	inventory Inventory
	state     setupState
	checks    map[string]error // 安裝前查詢來源的結果
}

// Setup 比對可攜需求與這台電腦。沒有確認內容時不變更任何資料。
func Setup(ctx context.Context, o SetupOptions) (*SetupReport, error) {
	dataRoot, err := memory.LocateDataRoot(o.Location)
	if err != nil {
		return nil, err
	}
	runtimeRoot := o.Location.RuntimeRoot
	statePath := filepath.Join(runtimeRoot, "environment", "setup.json")
	if o.Confirmation != nil {
		if _, err := os.Stat(dataRoot); err != nil {
			return nil, fmt.Errorf("無法使用私人資料，未執行任何安裝：%w", err)
		}
		if err := os.MkdirAll(filepath.Dir(statePath), 0o700); err != nil {
			return nil, err
		}
		unlock, err := memory.TryLock(statePath + ".lock")
		if err != nil {
			return nil, err
		}
		defer unlock()
	}

	var saved Settings
	if err := memory.ReadConfigKey(runtimeRoot, settingsKey, &saved); err != nil {
		return nil, err
	}
	settings, l, err := chooseLists(dataRoot, saved, "", o.Profile)
	if err != nil {
		return nil, err
	}
	report := &SetupReport{DataRoot: dataRoot, Settings: settings}
	if profiles, _ := filepath.Glob(filepath.Join(dataRoot, "environment", "profiles", "*.yaml")); settings.Profile == "" || l.profile.raw == nil {
		for _, path := range profiles {
			report.Profiles = append(report.Profiles, strings.TrimSuffix(filepath.Base(path), ".yaml"))
		}
	}
	if o.Profile != "" && l.profile.raw == nil {
		return nil, fmt.Errorf("私人資料中沒有個別清單 %s，可用的有：%s", o.Profile, cmp.Or(strings.Join(report.Profiles, "、"), "無"))
	}
	report.NoList = l.common.raw == nil && l.profile.raw == nil

	s := &setup{run: o.Run, scan: o.Scan, checks: map[string]error{}}
	if err := readState(statePath, &s.state); err != nil {
		return nil, err
	}
	s.inventory = s.scan()
	if !slices.ContainsFunc(s.inventory.Sources, func(s SourceStatus) bool { return s.Status == Scanned }) {
		return nil, errors.New("沒有任何來源可以盤點，無法比對")
	}
	requirements := l.effective(settings.Mode)
	if o.Confirmation != nil {
		if err := s.confirm(requirements, *o.Confirmation); err != nil {
			return nil, err
		}
	}
	var selected []string
	if o.Confirmation != nil {
		selected = stepNames(o.Confirmation.Install)
	}
	s.checkSources(ctx, s.compare(requirements), selected)
	report.Steps = s.compare(requirements)
	if o.Confirmation != nil {
		if err := memory.AttachDataRoot(runtimeRoot, dataRoot); err != nil {
			return nil, err
		}
		if err := saveSettings(runtimeRoot, saved, settings); err != nil {
			return nil, err
		}
		// 先記下選擇再安裝，中斷後重跑才會沿用。
		s.choose(report.Steps, selected)
		if err := s.save(statePath); err != nil {
			return nil, err
		}
		report.Steps = s.install(ctx, requirements, report.Steps, selected)
		if err := s.save(statePath); err != nil {
			return nil, fmt.Errorf("安裝步驟已執行，但無法保存結果，重跑會重新盤點：%w", err)
		}
	}
	s.checkLogins(ctx, report.Steps)
	report.Environments, report.Sources = s.environments(), s.inventory.Sources
	return report, nil
}

func readState(path string, state *setupState) error {
	err := readJSON(path, state)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("建置紀錄 %s 無法讀取，刪除後可重新執行：%w", path, err)
	}
	return nil
}

func (s *setup) save(path string) error {
	data, err := json.MarshalIndent(s.state, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(path, append(data, '\n'))
}

// confirm 檢查確認檔並記下本人已處理的項目。有不認得的識別時全部不執行。
func (s *setup) confirm(requirements []Requirement, c Confirmation) error {
	var known, unknown []string
	for _, r := range requirements {
		for _, e := range s.environments() {
			if r.Wanted() && r.AppliesTo(e) {
				known = append(known, stepName(r.ID, e))
			}
		}
	}
	install, done := stepNames(c.Install), stepNames(c.Done)
	for _, name := range slices.Concat(install, done) {
		if !slices.Contains(known, name) {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) > 0 {
		slices.Sort(unknown)
		return fmt.Errorf("確認檔含這台電腦的清單沒有、專案限定或忽略的項目，未執行任何安裝：%s", strings.Join(unknown, "、"))
	}
	s.state.Done = slices.DeleteFunc(append(s.state.Done, done...), func(name string) bool { return slices.Contains(install, name) })
	slices.Sort(s.state.Done)
	s.state.Done = slices.Compact(s.state.Done)
	return nil
}

// environments 是這台電腦可操作的環境。
func (s *setup) environments() (list []string) {
	for _, source := range s.inventory.Sources {
		if !slices.Contains(list, source.Environment) {
			list = append(list, source.Environment)
		}
	}
	return list
}

func (s *setup) status(environment, source string) string {
	for _, status := range s.inventory.Sources {
		if status.Environment == environment && status.Source == source {
			return status.Status
		}
	}
	return ""
}

func (s *setup) compare(requirements []Requirement) (steps []Step) {
	for _, r := range requirements {
		// 可攜需求可以手動編輯，寫入時的檢查不一定適用。任何內容進入報告前先檢查。
		if r.suspicious() {
			steps = append(steps, Step{Requirement: Requirement{ID: "（疑似含憑證，已隱藏）", Category: r.Category}, State: Manual, Detail: "需求疑似含憑證，請先從可攜需求移除"})
			continue
		}
		if r.Category == Project || r.Category == Ignored {
			steps = append(steps, Step{Requirement: r, State: map[string]string{Project: Deferred, Ignored: Skipped}[r.Category]})
			continue
		}
		local := slices.DeleteFunc(s.environments(), func(e string) bool { return !r.AppliesTo(e) })
		if len(local) == 0 {
			steps = append(steps, Step{Requirement: r, State: Incompatible, Detail: "只適用 " + strings.Join(r.Environments, "、")})
		}
		for _, e := range local {
			step := Step{Requirement: r, Environment: e}
			s.judge(&step)
			s.recall(&step)
			steps = append(steps, step)
		}
	}
	return steps
}

// recall 套用先前的選擇、安裝結果與來源查詢。
func (s *setup) recall(step *Step) {
	if step.State != Missing {
		return
	}
	name := step.Name()
	step.Selected = step.Selected && !slices.Contains(s.state.Declined, name)
	note := func(text string) { step.Detail = strings.TrimPrefix(step.Detail+"。"+text, "。") }
	if reason := s.state.Failed[name]; reason != "" {
		note("上次失敗：" + reason)
	}
	if step.target == "" {
		return
	}
	_, hardware := checkCommand(step.target, step.Command)
	err, checked := s.checks[name]
	step.Unverified = !hardware || !checked || err != nil
	switch {
	case errors.Is(err, ErrIncompatible) || slices.Contains(s.state.Incompatible, name):
		step.State, step.Selected, step.Unverified = Incompatible, false, false
		note(ErrIncompatible.Error() + "，主動勾選才會重試")
	case err != nil:
		note("未能確認來源有此項目，可能是離線、來源未更新或名稱有誤（" + err.Error() + "）")
	}
}

// checkSources 在確認前以唯讀查詢驗證來源與硬體相容性。已勾選的項目由安裝本身驗證。
func (s *setup) checkSources(ctx context.Context, steps []Step, selected []string) {
	var wait sync.WaitGroup
	var lock sync.Mutex
	slots := make(chan struct{}, 4)
	for _, step := range steps {
		if step.State != Missing || step.target == "" || slices.Contains(selected, step.Name()) || s.status(step.Environment, sourceOf(step.target)) != Scanned {
			continue
		}
		command, _ := checkCommand(step.target, step.Command)
		if command == nil {
			continue
		}
		wait.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			limited, cancel := context.WithTimeout(ctx, checkTimeout)
			defer cancel()
			err := s.run(limited, step.Environment, command, false)
			lock.Lock()
			defer lock.Unlock()
			s.checks[step.Name()] = err
		})
	}
	wait.Wait()
}

// listable 判斷盤點能不能看到這項需求。能看到的項目一律以盤點為準，不採用本人的回報。
func (s *setup) listable(r Requirement, environment string) bool {
	return slices.ContainsFunc(r.refs(), func(ref string) bool {
		source, name, _ := strings.Cut(ref, ":")
		switch source {
		case "git-config":
			return gitName.MatchString(name) && s.status(environment, source) == Scanned
		case "command":
			return slices.Contains(commandNames(), name) && s.status(environment, source) == Scanned
		case "orca-setting":
			return slices.Contains(orcaSettings, name) && s.status(environment, source) == Scanned
		}
		return s.status(environment, source) == Scanned
	})
}

// judge 依實際盤點結果判斷一項需求在一個環境要如何處理。
func (s *setup) judge(step *Step) {
	r, env := step.Requirement, step.Environment
	set := func(state, detail string) { step.State, step.Detail = state, detail }
	if r.Version != "" && !versionPattern.MatchString(r.Version) {
		set(Manual, "版本條件無效："+r.Version)
		return
	}
	step.Selected = r.Category == Required || r.Recommended
	target := ""
	if slices.Contains(installable, sourceOf(r.Source)) && slices.Contains(r.refs(), r.Source) {
		target = r.Source
	}

	var found []Item
	namesake := "" // 只有名稱相同，不能確認是同一項的工具
	exact := func(item Item) bool {
		l := loginFor(r)
		return slices.Contains(r.refs(), item.ID) || l != nil && item.ID == "command:"+l.command
	}
	for _, item := range s.inventory.Items {
		switch {
		case item.Environment != env || !exact(item) && !matches(r, item):
		case !exact(item) && (r.Kind == "package" || slices.ContainsFunc(r.refs(), func(ref string) bool { return strings.Contains(ref, ":@") })):
			// 函式庫與範圍套件常和指令同名，例如 pip 的 docker 與 @types/node。
			namesake = strings.TrimSpace(item.Name + " " + item.Version)
		default:
			found = append(found, item)
		}
	}
	want, current, unknown := r.ValueIn(env), "", true
	for _, item := range found {
		if want != "" && item.Value != "" && item.Value != want {
			current = item.Value
			continue
		}
		ok, known, _ := checkVersion(item.Version, r.Version)
		unknown = unknown && !known
		if ok {
			set(Satisfied, "")
			if !exact(item) {
				step.Detail = "依名稱判斷，由其他方式安裝：" + strings.TrimSpace(item.Name+" "+item.Version)
			}
			return
		}
	}
	reported := slices.Contains(s.state.Done, step.Name())
	if reported && current == "" && (len(found) > 0 && unknown || len(found) == 0 && (namesake != "" || !s.listable(r, env))) {
		set(Satisfied, "本人回報已完成，盤點無法確認")
		return
	}
	upgrade := false
	if current != "" {
		step.Selected = false // 改寫既有設定必須由使用者主動勾選
		set(Missing, fmt.Sprintf("目前為 %s，需求為 %s，勾選才會改寫", current, want))
	} else if len(found) > 0 {
		at := slices.IndexFunc(found, func(i Item) bool { return i.ID == target })
		item := found[max(at, 0)]
		_, known, tooNew := checkVersion(item.Version, r.Version)
		detail := fmt.Sprintf("已安裝 %s，需求為 %s", cmp.Or(item.Version, "版本不明"), r.Version)
		switch {
		case !known:
			set(Manual, detail+"，請本人確認版本")
			return
		case tooNew:
			set(Manual, detail+"，需要降版，由本人決定")
			return
		case at < 0:
			set(Manual, detail+"，由其他方式安裝，請以原方式更新，避免重複安裝")
			return
		}
		upgrade = true
		set(Missing, detail+"，將更新")
	} else {
		for _, source := range []string{sourceOf(r.ID), sourceOf(target), env} {
			if s.status(env, source) == Failed {
				set(Manual, source+" 無法盤點，不能確認是否已安裝")
				if target == "" {
					step.Detail = source + " 無法盤點，不能確認是否已有相同設定。請先核對，確認缺少或不同時才處理：" + manualHint(r, env, "")
				}
				return
			}
		}
		set(Missing, "")
		if reported {
			step.Detail = "本人回報已完成，但盤點未找到"
		}
	}

	if name, ok := strings.CutPrefix(r.ID, "git-config:"); ok && gitName.MatchString(name) && settingValue.MatchString(want) {
		step.Command = []string{"git", "config", "--global", name, want}
		return
	}
	if target == "" {
		set(Manual, manualHint(r, env, current))
		return
	}
	source := sourceOf(target)
	if !slices.Contains(managers[source], env) {
		set(Incompatible, env+" 不支援 "+source+" 來源")
		return
	}
	command, problem := installCommand(env, target, r.Version, upgrade)
	if problem != "" {
		set(Manual, strings.TrimPrefix(step.Detail+"。"+problem, "。"))
		return
	}
	step.Command, step.target = command, target
	if namesake != "" {
		step.Selected = false
		step.Detail = "已有同名工具 " + namesake + "，不能確認是同一項。勾選才會安裝，確認是同一項時列入 done"
	}
	if status := s.status(env, source); status != Scanned && status != Failed {
		step.Detail = strings.TrimPrefix(step.Detail+"。缺少安裝來源 "+source+"，需先安裝它", "。")
	}
}

// manualHint 說明無法自動處理的項目要由本人做什麼。
func manualHint(r Requirement, env, current string) string {
	want := r.ValueIn(env)
	switch sourceOf(r.ID) {
	case "wsl":
		return "在 Windows 執行 wsl --install -d " + strings.TrimPrefix(r.ID, "wsl:") + "，可能需要管理員授權與重新開機"
	case "orca-automation", "orca-bot":
		return "在 ORCA 重新建立，需求為 " + cmp.Or(want, "未記錄") + "。指示內容未備份"
	}
	switch {
	case current != "":
		return fmt.Sprintf("目前為 %s，需求為 %s，保留現有設定，由本人決定是否調整", current, want)
	case want != "":
		return "設定為 " + want
	case r.Kind == "mcp":
		return "從 " + r.Source + " 重新設定，參數與憑證未備份"
	}
	return "從 " + r.Source + " 取得"
}

// choose 記下這次沒有勾選的項目，下次不再預選。
func (s *setup) choose(steps []Step, selected []string) {
	s.state.Declined = slices.DeleteFunc(s.state.Declined, func(name string) bool { return slices.Contains(selected, name) })
	for _, step := range steps {
		if name := step.Name(); step.State == Missing && !slices.Contains(selected, name) && !slices.Contains(s.state.Declined, name) {
			s.state.Declined = append(s.state.Declined, name)
		}
	}
}

// install 依序處理已勾選的缺項，再以重新盤點的結果判斷是否完成。
func (s *setup) install(ctx context.Context, requirements []Requirement, steps []Step, selected []string) []Step {
	results := map[string]error{}
	// 缺少安裝來源的項目排在後面，來源可能就在這份清單中。
	for _, sourceReady := range []bool{true, false} {
		for _, step := range steps {
			ready := s.status(step.Environment, sourceOf(step.Requirement.Source)) == Scanned
			if !step.actionable() || step.admin() || ready != sourceReady || !slices.Contains(selected, step.Name()) {
				continue
			}
			limited, cancel := context.WithTimeout(ctx, installTimeout)
			results[step.Name()] = s.run(limited, step.Environment, step.Command, false)
			cancel()
		}
	}
	s.state.Failed = map[string]string{}
	s.state.Incompatible = slices.DeleteFunc(s.state.Incompatible, func(name string) bool { _, tried := results[name]; return tried })
	for name, err := range results {
		if errors.Is(err, ErrIncompatible) {
			s.state.Incompatible = append(s.state.Incompatible, name)
		}
	}
	slices.Sort(s.state.Incompatible)
	if len(results) > 0 {
		s.inventory = s.scan()
		steps = s.compare(requirements)
	}
	for i := range steps {
		step := &steps[i]
		err, tried := results[step.Name()]
		switch {
		case tried && step.State == Satisfied:
			step.State = Installed
		case tried && step.State == Incompatible:
		case tried && err != nil:
			step.State, step.Detail = SetupFailed, err.Error()
		case tried:
			step.State, step.Detail = SetupFailed, "指令已結束，但重新盤點仍未符合需求，可能需要重新開啟終端機。"+step.Detail
		case step.State == Missing && !slices.Contains(selected, step.Name()):
			step.State = Declined
		case step.State == Missing && step.admin():
			step.State = Authorize
		case step.State == Missing:
			step.State, step.Detail = SetupFailed, "盤點結果在執行期間改變，這次未處理"
		}
		if step.State == SetupFailed {
			s.state.Failed[step.Name()] = step.Detail
		}
	}
	return steps
}

// checkLogins 只看官方查詢指令的結束碼，不讀取帳號或憑證。
func (s *setup) checkLogins(ctx context.Context, steps []Step) {
	for i := range steps {
		step := &steps[i]
		if step.State != Satisfied && step.State != Installed {
			continue
		}
		if l := loginFor(step.Requirement); l != nil {
			if !s.loggedIn(ctx, step.Environment, l) {
				step.Login = LoginPending
			}
		} else if step.Requirement.Kind == "ai" && !slices.Contains(s.state.Done, step.Name()) {
			step.Login = LoginUnknown
		}
	}
}

func (s *setup) loggedIn(ctx context.Context, environment string, l *login) bool {
	limited, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	return s.run(limited, environment, append([]string{l.command}, l.status...), false) == nil
}

// Login 對待登入的項目執行官方登入指令，等本人在官方頁面完成後再確認結果。回傳已登入的項目。
func Login(ctx context.Context, o SetupOptions, id string) (connected []string, err error) {
	o.Confirmation = nil
	report, err := Setup(ctx, o)
	if err != nil {
		return nil, err
	}
	s := &setup{run: o.Run}
	for _, step := range report.Steps {
		l := loginFor(step.Requirement)
		if step.Requirement.ID != id || l == nil || step.State != Satisfied {
			continue
		}
		if step.Login == LoginPending {
			if err := s.run(ctx, step.Environment, append([]string{l.command}, l.start...), true); err != nil {
				return connected, fmt.Errorf("%s 的登入未完成：%w", step.Name(), err)
			}
			if !s.loggedIn(ctx, step.Environment, l) {
				return connected, fmt.Errorf("%s 的登入指令已結束，但官方工具仍回報未登入", step.Name())
			}
		}
		connected = append(connected, step.Name())
	}
	if len(connected) == 0 {
		return nil, fmt.Errorf("%s 尚未安裝、不在這台電腦的清單，或沒有可用的登入指令，請由本人開啟官方程式登入", id)
	}
	return connected, nil
}
