package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"milktea-munin/environment"
	"milktea-munin/keeper"
	"milktea-munin/memory"
	"milktea-munin/release"
)

type choice struct{ value, meaning string }

// preferenceSetting 是以一般偏好保存的設定，採用順序見 docs/access-scope.md。
type preferenceSetting struct {
	section, key, label string
	choices             []choice // 第一個是產品預設
	usedBy              string   // 採用它的命令或 Keeper 工作，尚未登記時顯示功能尚未提供
	confirm             []string // 會擴大處理或同步範圍的值，須由使用者本人確認
	shared              bool     // 作用於整個記憶庫，不能依專案設定
}

var preferences = []preferenceSetting{
	{section: "來源與寫入", key: "memory_sources", label: "記憶來源", usedBy: "native-memory-import",
		choices: []choice{{"both", "日常工作與原生記憶增量匯入"}, {"daily", "只用日常工作"}, {"import", "只用匯入"}}},
	{section: "來源與寫入", key: "write_strategy", label: "寫入策略", usedBy: "memory-write",
		choices: []choice{{"mixed", "明確要求、已確認與必要交接直接保存，其他待確認"}, {"manual", "只保存明確要求"}, {"auto", "規則內自動"}}},
	{section: "來源與寫入", key: "write_density", label: "保存密度", usedBy: "memory-write",
		choices: []choice{{"minimal", "極簡"}, {"balanced", "平衡"}, {"full", "完整"}}},
	{section: "來源與寫入", key: "history_import", label: "歷史對話", usedBy: "history-index", confirm: []string{"full"},
		choices: []choice{{"index", "只建索引，需要時讀原文"}, {"off", "不處理"}, {"full", "在授權範圍內完整分析"}}},
	{section: "來源與寫入", key: "conflict_handling", label: "矛盾處理", usedBy: "native-memory-import",
		choices: []choice{{"evidence", "依範圍與證據判斷，重大或模糊者待決"}, {"ask", "一律由使用者確認"}, {"newest", "偏重新資訊"}}},
	{section: "保留與遺忘", key: "forget_action", label: "遺忘方式", usedBy: "memory-forget",
		choices: []choice{{"forget", "停止使用，30 天內可復原"}, {"archive", "改為封存，可主動回查"}}},
	{section: "同步", key: "sync_storage", label: "保存方式", usedBy: "git-sync", shared: true, confirm: []string{"git", ""},
		choices: []choice{{"git", "可用時使用本機 Git，已設定私人遠端時同步"}, {"local", "純本機，不使用 Git"}}},
	{section: "同步", key: "sync_content", label: "同步內容", usedBy: "git-sync", shared: true, confirm: []string{"standard", "with-history", ""},
		choices: []choice{{"standard", "正式記憶、摘要、過濾索引、可攜需求與核准設定"}, {"memory-only", "只有正式記憶"}, {"with-history", "另含經授權且已篩選的歷史"}}},
	{section: "同步", key: "sync_timing", label: "同步時機", usedBy: "git-sync", shared: true,
		choices: []choice{{"auto", "開始、結束、重要變更與重連時"}, {"manual", "只在使用者要求時"}}},
	{section: "通知", key: keyNotifyMode, label: "通知模式",
		choices: []choice{{noticeImportant, "待決與失敗集中告知，例行成功不通知"}, {noticeQuiet, "只告知重大風險"}, {noticeInstant, "例行成功也告知"}}},
}

func (p preferenceSetting) meaning(value string) (string, bool) {
	i := slices.IndexFunc(p.choices, func(c choice) bool { return c.value == value })
	if i < 0 {
		return "", false
	}
	return p.choices[i].meaning, true
}

func (p preferenceSetting) values() string {
	var values []string
	for _, c := range p.choices {
		values = append(values, c.value)
	}
	return strings.Join(values, "、")
}

// provided 依實際登記判斷，功能加入後不需修改這裡。
func (p preferenceSetting) provided() bool {
	_, command := commands[p.usedBy]
	return p.usedBy == "" || command || keeperJobs[p.usedBy].Check != nil
}

// 由其他模組保存的設定，同一組一次套用。
var (
	environmentKeys = []string{"environment.mode", "environment.profile"}
	keeperKeys      = []string{"keeper", "keeper.agent", "keeper.scheduler", "keeper.workspace", "keeper.frequency",
		"keeper.sync", "keeper.import", "keeper.tidy", "keeper.tasks"}
	managerKeys = []string{"keeper.manager"}
	updateKeys  = []string{"update.mode", "update.auto_allow", "update.source"}
)

const unset = "（未指定）"

var layerNames = map[memory.PreferenceLayer]string{
	memory.ProjectPreference: "專案設定", memory.LocalPreference: "本機設定", memory.GlobalPreference: "全域設定", memory.ProductDefault: "產品預設",
}

func init() {
	memory.RegisterPortable("settings.json", checkSharedSettings)
	commands["settings"] = command{"設定中心：查看有效設定與健康狀態，或以 --set 調整", runSettings}
}

// checkSharedSettings 只接受設定中心認得的偏好與值，供同步前檢查。
func checkSharedSettings(data []byte) error {
	var file struct {
		Preferences map[string]string            `json:"preferences"`
		Projects    map[string]map[string]string `json:"project_preferences"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&file); err != nil {
		return err
	}
	check := func(values map[string]string, project bool) error {
		for key, value := range values {
			i := slices.IndexFunc(preferences, func(p preferenceSetting) bool { return p.key == key })
			if i < 0 {
				return fmt.Errorf("沒有名為 %q 的偏好", key)
			}
			if _, ok := preferences[i].meaning(value); !ok {
				return fmt.Errorf("%s 可用 %s", key, preferences[i].values())
			}
			if project && preferences[i].shared {
				return fmt.Errorf("%s 作用於整個記憶庫，不能依專案設定", key)
			}
		}
		return nil
	}
	if err := check(file.Preferences, false); err != nil {
		return err
	}
	for id, values := range file.Projects {
		if !sharedProjectID.MatchString(id) {
			return fmt.Errorf("專案識別 %q 無效", id)
		}
		if err := check(values, true); err != nil {
			return err
		}
	}
	return nil
}

var sharedProjectID = regexp.MustCompile(`^p-[0-9a-f]{16}$`)

// settingsCenter 是一次查看或調整的共同資料。設定留在各模組，這裡不另外保存。
type settingsCenter struct {
	home, runtimeRoot string
	context           memory.Context
	access            *memory.Access // 讀取設定時共用，套用每一項以前重新取得
	layer             memory.PreferenceLayer
	stdout, stderr    io.Writer
}

func runSettings(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("settings", flag.ContinueOnError)
	flags.SetOutput(stderr)
	context := contextFlags(flags)
	changes := map[string]string{}
	flags.Func("set", "`設定=值`，可重複。值留空表示恢復預設", func(text string) error {
		key, value, ok := strings.Cut(text, "=")
		if !ok {
			return errors.New("格式為 設定=值")
		}
		if _, repeated := changes[key]; repeated {
			return errors.New("重複指定 " + key)
		}
		changes[key] = strings.TrimSpace(value)
		return validSetting(key, changes[key])
	})
	layer := flags.String("layer", "", "偏好的套用`層級`：global、local 或 project，省略時為 global，沒有記憶庫時為 local")
	confirm := flags.Bool("confirm", false, "使用者本人已確認")
	if err := flags.Parse(args); err != nil {
		return exitUsage
	}
	if flags.NArg() > 0 || len(changes) == 0 && (*confirm || *layer != "") || !slices.Contains([]string{"", "global", "local", "project"}, *layer) {
		fmt.Fprintln(stderr, "用法：munin settings [--set <設定>=<值>]... [--layer global|local|project] [--confirm]")
		return exitUsage
	}
	s := &settingsCenter{context: *context, layer: memory.PreferenceLayer(*layer), stdout: stdout, stderr: stderr}
	var err error
	if s.home, s.runtimeRoot, err = localRoots(); err != nil {
		fmt.Fprintln(stderr, "失敗：", err)
		return exitFailed
	}
	op := memory.Read
	if len(changes) > 0 {
		op = memory.Write
	}
	if s.access, err = openLocalState(s.runtimeRoot, s.context, op); err != nil {
		fmt.Fprintf(stderr, "未提供也未變更任何設定：%v\n", err)
		if !errors.Is(err, errAccessUnknown) {
			fmt.Fprintln(stderr, "未提供帳號、專案、AI 或環境識別時，套用該類最嚴的限制。授權由使用者本人以 munin memory-access 調整。")
		}
		return exitFailed
	}
	fmt.Fprintln(s.stdout, s.access.ProjectNote())
	if len(changes) == 0 {
		var out maskedOutput // 確認結果屬於同一個記憶庫以後才送出
		s.stdout, s.stderr = out.stream(stdout), out.stream(stderr)
		code := s.show()
		if err := s.access.CheckUnchanged(); err != nil {
			fmt.Fprintln(stderr, "未提供任何設定：", err)
			return exitFailed
		}
		tidyKeeper(s.runtimeRoot, s.access, s.stdout)
		out.flush(nil)
		return code
	}
	return s.change(changes, *confirm)
}

// validSetting 先檢查所有輸入。其他模組的值由該模組在套用時檢查。
func validSetting(key, value string) error {
	for _, p := range preferences {
		if p.key == key {
			if _, ok := p.meaning(value); !ok && value != "" {
				return fmt.Errorf("%s 可用 %s", key, p.values())
			}
			return nil
		}
	}
	switch {
	case !slices.Contains(slices.Concat(environmentKeys, keeperKeys, managerKeys, updateKeys), key):
		return fmt.Errorf("沒有名為 %q 的設定，執行 munin settings 可查看全部", key)
	case key == "keeper" && value != "on" && value != "off":
		return errors.New("keeper 可用 on、off")
	case key == "keeper.manager" && value != "this":
		return errors.New("keeper.manager 只能設為 this，在要擔任管理電腦的設備上執行")
	case strings.HasPrefix(key, "environment.") && value == "":
		return errors.New(key + " 不能留空")
	}
	return nil
}

// questions 列出必須由使用者本人確認的變更。
func (s *settingsCenter) questions(changes map[string]string) (list []string, err error) {
	for _, p := range preferences {
		value, ok := changes[p.key]
		if !ok || !slices.Contains(p.confirm, value) {
			continue
		}
		target := cmp.Or(value, p.choices[0].value)
		if current, layer, err := s.preference(p); err == nil && current == target && (layer == memory.ProductDefault || value != "" && layer == s.layer) {
			continue // 結果與目前相同
		}
		meaning, _ := p.meaning(target)
		if value == "" {
			meaning = "其他層級的設定，沒有時為產品預設：" + meaning
		}
		list = append(list, fmt.Sprintf("%s將改為「%s」。已同步的內容會留在遠端歷史與其他設備，是否由你本人確認？", p.label, meaning))
		if p.key == "history_import" {
			list[len(list)-1] = fmt.Sprintf("%s將改為「%s」，會讀取已授權來源的完整對話，是否由你本人確認？", p.label, meaning)
		}
	}
	if source, ok := changes["update.source"]; ok {
		current, err := release.ReadSettings(s.runtimeRoot, updateSource)
		if err != nil || current.Source != cmp.Or(source, updateSource) {
			list = append(list, fmt.Sprintf("之後會從 %s 取得並執行新版 Munin，是否由你本人確認這個來源可信？", cmp.Or(source, updateSource, "（未設定）")))
		}
	}
	if _, ok := changes["keeper.manager"]; ok {
		k, err := newKeeper(s.runtimeRoot)
		if err != nil {
			return nil, err
		}
		status, err := k.Inspect()
		if err != nil {
			return nil, err
		}
		if status.Manager != "" && status.Manager != status.Device.ID {
			list = append(list, "目前的管理電腦是另一台設備（"+status.Manager+"）。是否改由這台負責共用整理？")
		}
	}
	return list, nil
}

func (s *settingsCenter) change(changes map[string]string, confirmed bool) int {
	if s.layer == "" {
		s.layer = memory.GlobalPreference
		if root, err := memory.ConnectedDataRoot(s.runtimeRoot); err == nil && root == "" {
			s.layer = memory.LocalPreference
		}
	}
	for _, p := range preferences {
		_, ok := changes[p.key]
		if ok && p.shared && s.layer == memory.ProjectPreference {
			fmt.Fprintf(s.stderr, "%s 作用於整個記憶庫，不能只套用到一個專案\n", p.key)
			return exitUsage
		}
		if ok && s.layer == memory.ProjectPreference {
			if err := s.access.CheckProjectPreference(); err != nil {
				fmt.Fprintln(s.stderr, "未變更設定：", err)
				if invalid := memory.InvalidInput(""); errors.As(err, &invalid) {
					return exitUsage
				}
				return exitFailed
			}
		}
	}
	if !confirmed {
		questions, err := s.questions(changes)
		if err != nil {
			fmt.Fprintln(s.stderr, "未變更設定：", err)
			return exitFailed
		}
		if len(questions) > 0 {
			fmt.Fprintf(s.stdout, "需要確認，尚未變更任何設定\n  - %s\n本人確認後以相同參數加上 --confirm 執行。\n", strings.Join(questions, "\n  - "))
			return exitNeedsConfirm
		}
	}
	if err := os.MkdirAll(s.runtimeRoot, 0o700); err != nil {
		fmt.Fprintln(s.stderr, "未變更設定：", err)
		return exitFailed
	}
	// Keeper 的設定是讀取後整份套用，兩個設定程序不能交錯。
	unlock, err := memory.Lock(filepath.Join(s.runtimeRoot, "settings.lock"))
	if err != nil {
		fmt.Fprintln(s.stderr, "未變更設定：", err)
		return exitFailed
	}
	defer unlock()
	// 各項在設定的同一個鎖內核對並套用，期間不能改接記憶庫或調整授權，不會只有部分項目屬於新的記憶庫。
	code := exitFailed
	if err := memory.HoldConfig(s.runtimeRoot, func() error { code = s.apply(changes); return nil }); err != nil {
		fmt.Fprintln(s.stderr, "未變更設定：", err)
	}
	return code
}

// apply 依序套用各項設定，由 HoldConfig 呼叫。
func (s *settingsCenter) apply(changes map[string]string) int {
	type step struct {
		keys  []string
		apply func(map[string]string) error
	}
	// 可能要求使用者決定的排在前面，此時尚未變更其他設定。
	steps := []step{
		{environmentKeys, s.changeEnvironment}, {keeperKeys, s.changeKeeper}, {managerKeys, s.changeManager}, {updateKeys, s.changeUpdate},
	}
	for _, p := range preferences {
		steps = append(steps, step{[]string{p.key}, func(changes map[string]string) error { return s.changePreference(p, changes[p.key]) }})
	}
	applied := 0
	for _, step := range steps {
		var keys []string
		for _, key := range step.keys {
			if _, ok := changes[key]; ok {
				keys = append(keys, key)
			}
		}
		if len(keys) == 0 {
			continue
		}
		before := map[string]string{}
		for _, key := range step.keys {
			before[key], _ = s.moduleSetting(key)
		}
		// 等待鎖的期間授權可能已收緊，因此在鎖內重新取得。
		var err error
		if s.access, err = openLocalState(s.runtimeRoot, s.context, memory.Write); err == nil {
			err = step.apply(changes)
		}
		if err == nil {
			for _, key := range keys {
				err = errors.Join(err, s.verify(key, changes[key]))
			}
			for _, key := range step.keys {
				if now, _ := s.moduleSetting(key); !slices.Contains(keys, key) && now != before[key] {
					fmt.Fprintf(s.stdout, "  %s = %s（隨之改變，原為 %s）\n", key, cmp.Or(now, unset), cmp.Or(before[key], unset))
				}
			}
		}
		if err == nil {
			applied += len(keys)
			continue
		}
		var question *memory.NeedsConfirmation
		if errors.As(err, &question) {
			fmt.Fprintf(s.stdout, "需要決定，%s 未變更\n%s\n在這裡以 --set environment.mode=<模式>、--set environment.profile=<名稱> 指定。\n", strings.Join(keys, "、"), question.Question)
		} else {
			fmt.Fprintf(s.stderr, "未完成：%s\n原因：%v\n", strings.Join(keys, "、"), err)
		}
		if rest := len(changes) - applied - len(keys); rest > 0 {
			fmt.Fprintf(s.stdout, "另有 %d 項尚未處理，沒有變更\n", rest)
		}
		invalid := memory.InvalidInput("")
		switch {
		case applied > 0: // 已有部分套用，不能只當成輸入不符或待決
		case question != nil:
			return exitNeedsConfirm
		case errors.As(err, &invalid): // 等待鎖的期間才發現宣告的專案不同，與事先發現時相同
			return exitUsage
		}
		return exitFailed
	}
	fmt.Fprintln(s.stdout, "以上為套用後重新讀取的結果，未列出的設定沒有變更。")
	return exitOK
}

// verify 重新讀取並顯示實際結果，與要求不同時回報錯誤。
func (s *settingsCenter) verify(key, value string) error {
	for _, p := range preferences {
		if p.key != key {
			continue
		}
		current, layer, err := s.preference(p)
		if err != nil {
			return err
		}
		if layer == s.layer && current != value {
			return fmt.Errorf("重新讀取為 %s，與要求不同", current)
		}
		s.printPreference(p)
		if value != "" && layer != s.layer {
			fmt.Fprintf(s.stdout, "    %s = %s 已保存於%s，目前對話採用優先的%s\n", key, value, layerNames[s.layer], layerNames[layer])
		}
		return nil
	}
	current, err := s.moduleSetting(key)
	if err != nil {
		return err
	}
	if key == "keeper.tasks" {
		value = strings.Join(taskList(value), ",")
	}
	if value != "" && value != current {
		return fmt.Errorf("重新讀取為 %s，與要求不同", orNone(current))
	}
	fmt.Fprintf(s.stdout, "  %s = %s\n", key, cmp.Or(current, unset))
	return nil
}

func (s *settingsCenter) preference(p preferenceSetting) (value string, layer memory.PreferenceLayer, err error) {
	return s.access.Preference(p.key, p.choices[0].value)
}

func (s *settingsCenter) changePreference(p preferenceSetting, value string) error {
	return s.access.SetPreference(s.layer, p.key, value)
}

func (s *settingsCenter) changeEnvironment(changes map[string]string) error {
	return environment.ChangeSettings(memory.InitOptions{Home: s.home, RuntimeRoot: s.runtimeRoot}, changes["environment.mode"], changes["environment.profile"])
}

// taskList 拆開以逗號分隔的工作名稱，略過空項目。
func taskList(value string) (tasks []string) {
	for task := range strings.SplitSeq(value, ",") {
		if task = strings.TrimSpace(task); task != "" {
			tasks = append(tasks, task)
		}
	}
	return tasks
}

func (s *settingsCenter) changeKeeper(changes map[string]string) error {
	k, err := newKeeper(s.runtimeRoot)
	if err != nil {
		return err
	}
	settings, err := k.Settings()
	if err != nil {
		// 個別值無效時可用這次的設定取代，整份讀不懂時不猜測。
		if memory.ReadConfigKey(s.runtimeRoot, "keeper", new(keeper.Settings)) != nil {
			return err
		}
	}
	for key, value := range changes {
		switch key {
		case "keeper":
			settings.Enabled = value == "on"
		case "keeper.agent":
			settings.Agent = value
		case "keeper.scheduler":
			settings.Scheduler = value
		case "keeper.workspace":
			settings.Workspace = value
		case "keeper.frequency":
			settings.Frequency = value
		case "keeper.sync", "keeper.import", "keeper.tidy":
			group := strings.TrimPrefix(key, "keeper.")
			delete(settings.Custom, group)
			if value != "" {
				if settings.Custom == nil {
					settings.Custom = map[string]string{}
				}
				settings.Custom[group] = value
			}
		case "keeper.tasks":
			settings.Tasks = taskList(value)
		}
	}
	warnings, err := k.Apply(settings)
	for _, warning := range warnings {
		fmt.Fprintf(s.stdout, "注意：%s\n", warning)
	}
	return err
}

func (s *settingsCenter) changeManager(map[string]string) error {
	k, err := newKeeper(s.runtimeRoot)
	if err != nil {
		return err
	}
	return k.SetManager()
}

func (s *settingsCenter) changeUpdate(changes map[string]string) error {
	return release.ChangeSettings(s.runtimeRoot, func(settings *release.Settings) {
		for key, field := range map[string]*string{
			"update.mode": &settings.Mode, "update.auto_allow": &settings.AutoAllow, "update.source": &settings.Source,
		} {
			if value, ok := changes[key]; ok {
				*field = value
			}
		}
	})
}

// moduleSetting 重新讀取一項由其他模組保存的設定。
func (s *settingsCenter) moduleSetting(key string) (string, error) {
	module, _, _ := strings.Cut(key, ".")
	switch module {
	case "environment":
		settings, err := environment.ReadSettings(s.runtimeRoot)
		if key == "environment.mode" {
			return settings.Mode, err
		}
		return settings.Profile, err
	case "update":
		settings, err := release.ReadSettings(s.runtimeRoot, updateSource)
		return map[string]string{
			"update.mode": settings.Mode, "update.auto_allow": settings.AutoAllow, "update.source": settings.Source,
		}[key], err
	}
	k, err := newKeeper(s.runtimeRoot)
	if err != nil {
		return "", err
	}
	if key == "keeper.manager" {
		k.ReadOnly = !mayWriteState(s.access)
		status, err := k.Inspect()
		if err != nil {
			return "", err
		}
		if status.Manager != "" && status.Manager == status.Device.ID {
			return "this", nil
		}
		return status.Manager, nil
	}
	settings, err := k.Settings()
	enabled := "off"
	if settings.Enabled {
		enabled = "on"
	}
	return map[string]string{
		"keeper": enabled, "keeper.agent": settings.Agent, "keeper.scheduler": settings.Scheduler, "keeper.workspace": settings.Workspace,
		"keeper.frequency": settings.Frequency, "keeper.tasks": strings.Join(settings.Tasks, ","),
		"keeper.sync": settings.Custom["sync"], "keeper.import": settings.Custom["import"], "keeper.tidy": settings.Custom["tidy"],
	}[key], err
}

func (s *settingsCenter) printPreference(p preferenceSetting) error {
	value, layer, err := s.preference(p)
	if err != nil {
		fmt.Fprintf(s.stdout, "  %s：無法讀取\n", p.label)
		return err
	}
	meaning, ok := p.meaning(value)
	if !ok {
		meaning = "值無效"
	}
	fmt.Fprintf(s.stdout, "  %s %s = %s（%s）：%s。可用 %s\n", p.label, p.key, value, layerNames[layer], meaning, p.values())
	if !p.provided() {
		fmt.Fprintln(s.stdout, "    功能尚未提供，目前只保存選擇，不會生效")
	}
	return nil
}

// show 列出全部設定與狀態。單一部分無法讀取時仍顯示其他部分，並以失敗結束。
func (s *settingsCenter) show() int {
	code := exitOK
	check := func(err error) bool {
		if err != nil {
			fmt.Fprintln(s.stderr, "無法讀取：", err)
			code = exitFailed
		}
		return err == nil
	}
	section := func(name string) {
		fmt.Fprintf(s.stdout, "%s\n", name)
		for _, p := range preferences {
			if p.section == name {
				check(s.printPreference(p))
			}
		}
	}
	h := inspect(s.home, s.runtimeRoot, s.access)

	fmt.Fprintln(s.stdout, "記憶庫")
	var enabled bool
	if check(h.libraryErr) && check(memory.ReadConfigKey(s.runtimeRoot, "memory_enabled", &enabled)) {
		state := "未啟用，以 munin-memory-init 啟用"
		if enabled {
			state = "已啟用"
		}
		fmt.Fprintf(s.stdout, "  Memory：%s\n  位置：%s\n  已接入 AI：%s\n", state, cmp.Or(h.library.DataRoot, "尚未接入"), listOrNone(h.library.Connected))
		for _, gap := range h.library.Gaps {
			fmt.Fprintf(s.stdout, "  缺口：%s\n", gap)
		}
	}
	section("來源與寫入")

	fmt.Fprintln(s.stdout, "共享（以 munin memory-access 調整）")
	if access, err := memory.ReadAccessSettings(s.runtimeRoot); check(err) {
		printAccessSettings(s.stdout, access)
	}
	section("保留與遺忘")
	section("同步")

	fmt.Fprintln(s.stdout, "環境")
	if settings, err := environment.ReadSettings(s.runtimeRoot); check(err) {
		if settings.Mode == "" {
			fmt.Fprintln(s.stdout, "  尚未使用環境備份，以 munin-make-a-requirement-backup 開始")
		} else {
			fmt.Fprintf(s.stdout, "  environment.mode = %s。可用 layered、single、independent\n  environment.profile = %s\n", settings.Mode, orNone(settings.Profile))
		}
	}

	if check(h.keeperErr) {
		printKeeperStatus(s.stdout, h.keeper)
		fmt.Fprintln(s.stdout, "調整：keeper 可用 on、off，頻率可用 low、balanced、active，AI 可用 codex、claude，各組間隔例如 12h、2w、1mo")
		for _, key := range slices.Concat(keeperKeys, managerKeys) {
			if value, err := s.moduleSetting(key); check(err) {
				fmt.Fprintf(s.stdout, "  %s = %s\n", key, cmp.Or(value, unset))
			}
		}
	}
	section("通知")

	fmt.Fprintln(s.stdout, "版本")
	if settings, err := release.ReadSettings(s.runtimeRoot, updateSource); check(err) {
		fmt.Fprintf(s.stdout, "  目前執行 %s\n  update.mode = %s。可用 confirm、manual、auto\n  update.auto_allow = %s。可用 patch、minor\n  update.source = %s\n",
			version, settings.Mode, settings.AutoAllow, orNone(settings.Source))
		// 有節流，手動模式與自行建置的版本不會連線。失敗只反映在狀態，不影響其他設定。
		if _, err := updateMunin(release.UpdateOptions{RuntimeRoot: s.runtimeRoot, Auto: true}); err != nil {
			fmt.Fprintf(s.stdout, "  本次檢查或更新未完成：%v\n", err)
		}
		h.update, h.updateErr = release.LoadState(s.runtimeRoot)
	}
	s.printHealth(h)
	return code
}

// printHealth 分開列出本機、遠端、維護與版本，任何一項成功都不代表其他項目完成。
func (s *settingsCenter) printHealth(h health) {
	local, remote := "無法確認", "無法確認"
	if h.libraryErr == nil {
		remote = h.library.Sync
		switch {
		case h.library.DataRoot == "":
			local = "尚未接入記憶庫"
		case h.library.Unwritable:
			local = "記憶庫目前無法寫入，新內容無法保存"
		default:
			local = "記憶庫可寫入"
		}
	}
	if !h.sync.Success.IsZero() {
		remote += "。最近一次完成同步：" + localTime(h.sync.Success, "")
	}
	if h.sync.Fetched.After(h.sync.Success) {
		remote += "。最近一次取得其他設備的內容：" + localTime(h.sync.Fetched, "")
	}
	if h.sync.Held > 0 {
		remote += fmt.Sprintf("。%d 個檔案未納入同步，執行 munin memory-sync 查看原因", h.sync.Held)
	}
	work := "無法確認"
	if h.keeperErr == nil {
		work = "Keeper 未啟用"
		count := map[string]int{}
		for _, t := range h.keeper.Tasks {
			if t.Blocked == "" {
				count[t.Result]++
			}
			if t.Name == "git-sync" && t.Blocked == "" && t.Result != "" && !h.synced(t) {
				remote += "。最近一次補同步：" + keeper.ResultText(t.Result)
				if t.Result == keeper.Failed {
					remote += "（" + t.Error + "），本機內容仍保留"
				} else {
					remote += "，" + localTime(t.LastRun, "時間不明")
				}
			}
		}
		if h.keeper.Settings.Enabled {
			var parts []string
			for _, result := range []string{keeper.Failed, keeper.NeedsAI, keeper.Pending, keeper.Done, keeper.Idle, ""} {
				if count[result] > 0 {
					parts = append(parts, fmt.Sprintf("%s %d 項", keeper.ResultText(result), count[result]))
				}
			}
			work = cmp.Or(strings.Join(parts, "、"), "沒有排入的工作")
		}
	}
	updates := h.updateText()
	switch {
	case h.updateErr != nil:
		updates = "無法讀取更新狀態"
	case version == "dev":
		updates = "自行建置的版本，不檢查更新"
	case h.updateStale():
		updates = "尚未以目前版本檢查"
	case !h.update.CheckedAt.IsZero():
		updates += "，檢查於 " + localTime(h.update.CheckedAt, "")
	}
	fmt.Fprintf(s.stdout, "健康狀態\n  本機保存：%s\n  遠端同步：%s\n  維護工作：%s\n  版本更新：%s\n", local, remote, work, updates)

	// 這裡是使用者主動查看，不受通知模式影響，也不改變已告知的紀錄。
	var attention []string
	for _, n := range h.notices() {
		if line := "  - " + n.text; n.weight > routine && !slices.Contains(attention, line) {
			attention = append(attention, line)
		}
	}
	hidden := ""
	if h.pendingHidden() {
		hidden = "（不含記憶的待確認內容，這次對話無權查看）"
	}
	if len(attention) == 0 {
		fmt.Fprintf(s.stdout, "待處理：無%s\n", hidden)
		return
	}
	fmt.Fprintf(s.stdout, "待處理：%s\n%s\n", hidden, strings.Join(attention, "\n"))
}
