package environment

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"go.yaml.in/yaml/v3"

	"milktea-munin/memory"
)

const settingsKey = "environment"

// Options 是一次環境備份的輸入。
type Options struct {
	Location      memory.InitOptions
	Now           time.Time
	Scan          func() Inventory
	Mode, Profile string // 空字串表示沿用
	UserList      []byte // 本人清單，nil 表示未提供
	Decisions     []byte // 使用者已確認的決定，nil 表示只盤點比對
}

// 待決原因。
const (
	NewItem        = "new"         // 尚未分類
	NewEnvironment = "environment" // 已確認的需求出現在未列入的環境
	RemovedItem    = "removed"     // 上次基準有、這次沒有
	Changed        = "changed"     // 設定值或來源與需求不同
	ListDiffers    = "list"        // 本人清單與已確認的需求不同
	Unrecognized   = "user"        // 本人清單中無法對應到盤點結果
)

// Pending 是需要使用者決定的一項，Item 是建議內容。
type Pending struct {
	Reason       string
	Item         Requirement
	Environments []string
	Versions     []string
	Similar      []string     // 可能是改名、合併、重複或替代，需要判斷
	Current      *Requirement // 已確認的需求，新項目為 nil
	Items        []Item       // 相關的本機項目，已移除者取自上次基準
}

// Report 只記錄實際偵測與完成的狀態。
type Report struct {
	Saved        bool
	DataRoot     string
	Written      []string // 本次改寫的可攜需求檔案
	Settings     Settings
	Previous     time.Time // 上次基準時間，零值表示首次
	Pending      []Pending
	Updated      []string // 版本有變的項目
	Missing      []Requirement
	Unjudged     []string // 來源本次無法盤點，不能判斷是否已移除
	Sources      []SourceStatus
	Requirements []Requirement
	Suspicious   []string // 疑似含憑證的可攜需求
	Bundled      []string // 本人清單有寫、但由 Munin 的安裝帶入的入口
}

// hideCredentials 只處理要顯示的內容，比對與寫入使用原值。
func (r *Report) hideCredentials() {
	for _, requirement := range r.Requirements {
		if requirement.suspicious() {
			r.Suspicious = append(r.Suspicious, shown(requirement.ID))
		}
	}
	for _, list := range [][]Requirement{r.Requirements, r.Missing} {
		for i := range list {
			list[i] = list[i].forDisplay()
		}
	}
	r.Updated, r.Unjudged = allShown(r.Updated), allShown(r.Unjudged)
	r.Pending = slices.Clone(r.Pending)
	for i := range r.Pending {
		p := &r.Pending[i]
		p.Item, p.Versions, p.Similar, p.Items = p.Item.forDisplay(), allShown(p.Versions), allShown(p.Similar), slices.Clone(p.Items)
		if p.Current != nil {
			current := p.Current.forDisplay()
			p.Current = &current
		}
		for j := range p.Items {
			item := &p.Items[j]
			for _, text := range []*string{&item.ID, &item.Name, &item.Version, &item.Value, &item.Source} {
				*text = shown(*text)
			}
		}
	}
}

type baseline struct {
	RecordedAt time.Time      `json:"recorded_at"`
	Items      []Item         `json:"items"`
	Sources    []SourceStatus `json:"sources"`
}

// Backup 盤點並比對。有待決項目且未提供決定時，不變更任何資料。
func Backup(o Options) (*Report, error) {
	dataRoot, err := memory.LocateDataRoot(o.Location)
	if err != nil {
		return nil, err
	}
	runtimeRoot := o.Location.RuntimeRoot
	var saved Settings
	if err := memory.ReadConfigKey(runtimeRoot, settingsKey, &saved); err != nil {
		return nil, err
	}
	settings, l, err := chooseLists(dataRoot, saved, o.Mode, o.Profile)
	if err != nil {
		return nil, err
	}
	baselinePath := filepath.Join(runtimeRoot, "environment", "baseline.json")
	previous, err := readBaseline(baselinePath)
	if err != nil {
		return nil, err
	}
	userList, err := parseUserList(o.UserList)
	if err != nil {
		return nil, err
	}
	inventory := o.Scan()
	if !slices.ContainsFunc(inventory.Sources, func(s SourceStatus) bool { return s.Status == Scanned }) {
		return nil, errors.New("沒有任何來源可以盤點")
	}

	report := &Report{DataRoot: dataRoot, Settings: settings, Previous: previous.RecordedAt, Sources: inventory.Sources}
	c := comparison{inventory: inventory, previous: previous, userList: userList}
	c.run(l.effective(settings.Mode))
	if o.Decisions != nil {
		kept, err := decide(l, settings, c.pending, o.Decisions)
		if err != nil {
			return nil, err
		}
		c.kept = kept
		c.run(l.effective(settings.Mode))
	}
	report.Pending, report.Updated, report.Missing, report.Unjudged, report.Bundled = c.pending, c.updated, c.missing, c.unjudged, c.bundled
	report.Requirements = l.effective(settings.Mode)
	report.hideCredentials()
	if len(c.pending) > 0 && o.Decisions == nil {
		return report, nil
	}

	// 先確認本機狀態可寫，最後才更新基準，中斷後重跑會重新比對。
	if err := os.MkdirAll(filepath.Dir(baselinePath), 0o700); err != nil {
		return nil, err
	}
	// 在設定的鎖內核對並寫入，途中不會改接記憶庫。
	if err := memory.HoldConfig(runtimeRoot, func() (err error) {
		report.Written, err = saveLists(runtimeRoot, dataRoot, saved, settings, l)
		return err
	}); err != nil {
		return nil, err
	}
	data, err := json.MarshalIndent(baseline{o.Now, c.newBaseline(), inventory.Sources}, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := writeFile(baselinePath, append(data, '\n')); err != nil {
		return nil, err
	}
	report.Saved = true
	return report, nil
}

// saveLists 記錄記憶庫位置與清單選擇，並改寫有變更的可攜需求，回傳改寫的檔案。任何一步失敗時還原已寫入的部分。
// 使用者或其他程式可以不經過鎖改寫這些檔案，因此只還原仍是這次寫入的內容，其他的保留並回報。
// 已有私人資料時先記錄設定，被拒絕時還沒有改寫可攜需求。呼叫端須以 HoldConfig 持有設定的鎖，寫入到還原都在同一個鎖內。
func saveLists(runtimeRoot, dataRoot string, saved, settings Settings, l lists) (written []string, err error) {
	if err := memory.CheckConfigLocked(runtimeRoot); err != nil {
		return nil, err
	}
	var undo []func() error
	defer func() {
		if err == nil {
			return
		}
		written = nil
		for _, step := range slices.Backward(undo) {
			if failed := step(); failed != nil {
				err = errors.Join(err, fmt.Errorf("未能還原，%w", failed))
			}
		}
	}()
	record := func(attach bool) error {
		restore, err := recordSettings(runtimeRoot, dataRoot, saved, settings, attach)
		if err == nil {
			undo = append(undo, restore)
		}
		return err
	}
	_, missing := os.Stat(dataRoot)
	if missing == nil {
		if err := record(true); err != nil {
			return nil, err
		}
	}
	for _, d := range []*document{l.common, l.profile} {
		if !d.changed {
			continue
		}
		made, err := makeDirs(filepath.Dir(d.path))
		for _, dir := range made { // 倒序還原時由內而外
			undo = append(undo, func() error { return removeEmptyDir(dir) })
		}
		if err == nil {
			err = d.save()
		}
		if err != nil {
			return nil, err
		}
		written = append(written, d.path)
		undo = append(undo, d.restore)
	}
	if missing != nil {
		_, missing = os.Stat(dataRoot) // 沒有要寫入的清單時不會建立記憶庫，也不接入
		if err := record(missing == nil); err != nil {
			return nil, err
		}
	}
	return written, nil
}

// recordSettings 一次寫入清單選擇與記憶庫位置，attach 為 false 時不接入。restore 逐項還原仍是這次寫入的值，原本沒有的鍵會移除。
func recordSettings(runtimeRoot, dataRoot string, saved, settings Settings, attach bool) (restore func() error, err error) {
	before, after := map[string]json.RawMessage{}, map[string]json.RawMessage{}
	if attach {
		if after["data_root"], err = json.Marshal(dataRoot); err != nil {
			return nil, err
		}
	}
	if saved != settings {
		if after[settingsKey], err = json.Marshal(settings); err != nil {
			return nil, err
		}
	}
	if err := memory.UpdateConfig(runtimeRoot, func(config map[string]json.RawMessage) error {
		for key, value := range after {
			before[key] = config[key]
			if !sameJSON(config[key], value) {
				config[key] = value
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return func() error {
		var kept []string
		if err := memory.RestoreConfig(runtimeRoot, func(config map[string]json.RawMessage) error {
			for key, value := range after {
				switch {
				case sameJSON(before[key], value): // 這次沒有改寫
				case !sameJSON(config[key], value):
					kept = append(kept, key)
				case before[key] == nil:
					delete(config, key)
				default:
					config[key] = before[key]
				}
			}
			return nil
		}); err != nil {
			return fmt.Errorf("本機設定的記憶庫位置與清單選擇保留現況，請使用者檢查：%w", err)
		}
		if len(kept) > 0 {
			return fmt.Errorf("本機設定已被其他修改，保留現況，請使用者檢查：%s", strings.Join(slices.Sorted(slices.Values(kept)), "、"))
		}
		return nil
	}, nil
}

// sameJSON 不計縮排，nil 表示沒有這個鍵。
func sameJSON(a, b json.RawMessage) bool {
	var x, y bytes.Buffer
	json.Compact(&x, a)
	json.Compact(&y, b)
	return x.String() == y.String()
}

func saveSettings(runtimeRoot string, saved, settings Settings) error {
	if saved == settings {
		return nil
	}
	return memory.UpdateConfig(runtimeRoot, func(config map[string]json.RawMessage) (err error) {
		config[settingsKey], err = json.Marshal(settings)
		return err
	})
}

func readBaseline(path string) (b baseline, err error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return b, nil
	}
	if err != nil {
		return b, err
	}
	if err := json.Unmarshal(data, &b); err != nil {
		return b, fmt.Errorf("本機基準 %s 無法解析，未變更：%w", path, err)
	}
	return b, nil
}

// chooseLists 決定這台電腦使用的清單與模式。
func chooseLists(dataRoot string, saved Settings, mode, profile string) (Settings, lists, error) {
	want := Settings{cmp.Or(mode, saved.Mode, Layered), cmp.Or(profile, saved.Profile)}
	fail := func(err error) (Settings, lists, error) { return want, lists{}, err }
	if !slices.Contains([]string{Layered, Single, Independent}, want.Mode) {
		return fail(fmt.Errorf("清單模式只能是 %s、%s 或 %s：%q", Layered, Single, Independent, want.Mode))
	}
	if want.Mode == Single {
		if profile != "" {
			return fail(errors.New("單一共用清單不使用個別清單名稱"))
		}
		want.Profile = ""
	}
	l, err := loadLists(dataRoot, want.Profile)
	if err != nil || want.Mode == Single {
		return want, l, err
	}
	if want.Mode == Independent && want.Profile == "" {
		return fail(&memory.NeedsConfirmation{Question: "完全獨立的清單需要名稱。請以 --profile 指定這台電腦要用的清單名稱，名稱會隨可攜需求同步。"})
	}

	exists, fileMode := l.profile.raw != nil, l.mode(want.Mode)
	switch {
	case exists && fileMode == want.Mode:
		return want, l, nil
	case exists && mode == "":
		want.Mode = fileMode
		return want, l, nil
	case exists && (saved.Mode != fileMode || saved.Profile != want.Profile):
		return fail(&memory.NeedsConfirmation{Question: fmt.Sprintf(
			"個別清單 %s 已存在，模式是 %s，可能由其他電腦使用。請省略 --mode 沿用，或以 --profile 改用其他名稱。", want.Profile, fileMode)})
	}
	if want.Mode == Layered {
		if exists {
			l.profile.setBase("common")
		}
		return want, l, nil
	}
	// 改為獨立時帶入目前生效的需求，避免遺漏原本來自共用清單的項目。
	l.profile.setBase("none")
	if saved.Mode != "" {
		current, err := Load(dataRoot, saved)
		if err != nil {
			return fail(err)
		}
		for _, r := range current {
			if err := l.profile.set(r); err != nil {
				return fail(err)
			}
		}
	}
	return want, l, nil
}

func strictYAML(data []byte, value any, name string) error {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(value); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("%s格式錯誤：%w", name, err)
	}
	return nil
}

func parseUserList(data []byte) ([]listed, error) {
	var file struct{ Items []Requirement }
	var nodes struct{ Items []yaml.Node }
	if err := strictYAML(data, &file, "本人清單"); err != nil {
		return nil, err
	}
	if err := yaml.Unmarshal(data, &nodes); err != nil {
		return nil, err
	}
	var list []listed
	for i, r := range file.Items {
		if r.Name == "" && r.ID == "" {
			return nil, errors.New("本人清單的每一項都需要 name 或 id")
		}
		list = append(list, listed{r, nodes.Items[i]})
	}
	return list, nil
}

// comparison 把盤點結果與需求、上次基準比對。
type comparison struct {
	inventory Inventory
	previous  baseline
	userList  []listed
	kept      map[string]bool // 使用者決定維持需求不變的待決項目

	pending  []Pending
	updated  []string
	missing  []Requirement
	unjudged []string
	bundled  []string
}

func (c *comparison) run(requirements []Requirement) {
	c.pending, c.updated, c.missing, c.unjudged, c.bundled = nil, nil, nil, nil, nil
	for _, item := range distinct(slices.DeleteFunc(slices.Clone(c.inventory.Items), bundled)) {
		old := findItem(c.previous.Items, item)
		if old != nil && old.Version != item.Version {
			c.updated = append(c.updated, fmt.Sprintf("%s（%s）%s → %s", item.ID, item.Environment, cmp.Or(old.Version, "不明"), cmp.Or(item.Version, "不明")))
		}
		covered, elsewhere := lookup(requirements, item)
		switch {
		case covered != nil:
			if covered.Wanted() && changed(*covered, item, old) {
				c.add(Changed, covered, item)
			}
		case elsewhere != nil:
			if old == nil {
				c.add(NewEnvironment, elsewhere, item)
			}
		default:
			c.add(NewItem, nil, item)
		}
	}
	for _, r := range requirements {
		if r.Wanted() {
			c.checkInstalled(r)
		}
	}
	c.mergeUserList(requirements)
	c.findSimilar(requirements)
}

// add 記錄一項變動。同一項的建議內容由所有待決原因共用，一次確認才會包含每個環境的變動。
func (c *comparison) add(reason string, current *Requirement, item Item) {
	id := item.ID
	if current != nil {
		id = current.ID
	}
	if c.kept[reason+" "+id] {
		return
	}
	suggestion := Requirement{ID: id, Name: item.Name, Kind: item.Kind, Source: item.Source}
	if current != nil {
		suggestion = *current
		suggestion.Environments = slices.Clone(current.Environments)
	}
	at := -1
	for i, p := range c.pending {
		if p.Item.ID == id {
			suggestion = p.Item
			if p.Reason == reason {
				at = i
			}
		}
	}
	if at < 0 {
		at = len(c.pending)
		c.pending = append(c.pending, Pending{Reason: reason, Current: current, Item: suggestion})
	}
	p := &c.pending[at]
	p.Items = append(p.Items, item)
	p.Environments = append(p.Environments, item.Environment)
	if item.Version != "" && !slices.Contains(p.Versions, item.Version) {
		p.Versions = append(p.Versions, item.Version)
	}
	if reason == RemovedItem {
		return
	}
	if reason != Changed && !slices.Contains(suggestion.Environments, item.Environment) {
		suggestion.Environments = append(suggestion.Environments, item.Environment)
	}
	if item.Value != "" {
		suggestion.setValue(item.Environment, item.Value)
	}
	if source, ok := c.localSource(id, current); ok {
		suggestion.Source = source
	}
	for i := range c.pending {
		if c.pending[i].Item.ID == id {
			c.pending[i].Item = suggestion
		}
	}
}

// localSource 從各環境的變動得出建議來源。來源不一致時為空字串，由使用者指明。ok 為 false 表示沒有來源變動。
func (c *comparison) localSource(id string, current *Requirement) (source string, ok bool) {
	var sources, replaced []string
	for _, p := range c.pending {
		if p.Item.ID != id || p.Reason == RemovedItem {
			continue
		}
		for _, item := range p.Items {
			// 套件的來源就是識別。新環境的來源不明時，沿用需求的來源。
			if item.Source == item.ID || item.Source == "" && p.Reason == NewEnvironment {
				continue
			}
			sources = append(sources, item.Source)
			if p.Reason == Changed {
				replaced = append(replaced, item.Environment)
			}
		}
	}
	if len(sources) == 0 {
		return "", false
	}
	// 需求仍適用於來源沒有改變的環境時，原來源也要列入比較。
	if current != nil && (len(current.Environments) == 0 || slices.ContainsFunc(current.Environments, func(e string) bool { return !slices.Contains(replaced, e) })) {
		sources = append(sources, current.Source)
	}
	if slices.ContainsFunc(sources, func(s string) bool { return s != sources[0] }) {
		return "", true
	}
	return sources[0], true
}

// checkInstalled 分辨「曾在這台電腦、現在沒有」與「從未在這台電腦」。
func (c *comparison) checkInstalled(r Requirement) {
	var scanned []string
	for _, s := range c.inventory.Sources {
		if r.AppliesTo(s.Environment) && !slices.Contains(scanned, s.Environment) {
			scanned = append(scanned, s.Environment)
		}
	}
	missing := false
	for _, env := range scanned {
		here := func(i Item) bool { return i.Environment == env && matches(r, i) }
		if slices.ContainsFunc(c.inventory.Items, here) {
			continue
		}
		i := slices.IndexFunc(c.previous.Items, here)
		switch {
		case i < 0:
			missing = true
		case !c.scanned(c.previous.Items[i]):
			c.unjudged = append(c.unjudged, fmt.Sprintf("%s（%s）", r.ID, env))
		default:
			c.add(RemovedItem, &r, c.previous.Items[i])
		}
	}
	if missing {
		c.missing = append(c.missing, r)
	}
}

func (c *comparison) scanned(item Item) bool {
	return slices.ContainsFunc(c.inventory.Sources, func(s SourceStatus) bool {
		return s.Environment == item.Environment && s.Source == sourceOf(item.ID) && s.Status == Scanned
	})
}

// mergeUserList 以本人清單明列的欄位覆蓋建議內容。與已確認的需求不同時列為待決。
func (c *comparison) mergeUserList(requirements []Requirement) {
	for _, wanted := range c.userList {
		same := func(r Requirement) bool {
			if wanted.ID != "" {
				return slices.Contains(r.refs(), wanted.ID)
			}
			return normalize(r.Name) == normalize(wanted.Name) || sameTool(r.ID, wanted.Name)
		}
		var found []*Pending
		known := func(id string) bool {
			return slices.ContainsFunc(found, func(p *Pending) bool { return p.Item.ID == id })
		}
		for i := range c.pending {
			if same(c.pending[i].Item) && !known(c.pending[i].Item.ID) {
				found = append(found, &c.pending[i])
			}
		}
		satisfied := false
		for _, r := range requirements {
			if !same(r) || known(r.ID) {
				continue
			}
			p := &Pending{Reason: ListDiffers, Current: &r, Item: wanted.over(r)}
			if p.Item.equal(r) || c.kept[ListDiffers+" "+r.ID] {
				satisfied = true
				break
			}
			found = append(found, p)
		}
		var entries []string
		for _, item := range c.inventory.Items {
			if bundled(item) && same(Requirement{ID: item.ID, Name: item.Name}) && !slices.Contains(entries, item.ID) {
				entries = append(entries, item.ID)
			}
		}
		switch {
		case satisfied:
		case len(found) == 0 && entries != nil:
			c.bundled = append(c.bundled, entries...)
		case len(found) == 1 && found[0].Reason == ListDiffers:
			c.pending = append(c.pending, *found[0])
		case len(found) == 1:
			found[0].Item = wanted.over(found[0].Item)
		default:
			p := Pending{Reason: Unrecognized, Item: wanted.Requirement, Environments: wanted.Environments}
			p.Item.ID = cmp.Or(wanted.ID, "user:"+wanted.Name)
			for _, f := range found {
				p.Similar = append(p.Similar, f.Item.ID)
			}
			c.pending = append(c.pending, p)
		}
	}
}

// listed 是本人清單的一項，保留原始節點以分辨明列與省略的欄位。
type listed struct {
	Requirement
	node yaml.Node
}

func (l listed) over(r Requirement) Requirement {
	result := r
	if r.Category == Ignored {
		result.Category = "" // 列入清單就是想帶走，未寫分類時需要重新決定
	}
	overlay(&result, &l.node) // 已在讀取時驗證過格式
	result.ID = r.ID
	if l.ID == "" && r.Category != "" {
		result.Name = r.Name // 名稱只用來對應已確認的需求
	}
	return result
}

// overlay 套用節點中有寫到的欄位，其餘維持不變。
func overlay(r *Requirement, node *yaml.Node) error {
	r.Values = maps.Clone(r.Values)
	if field(node, "value") != nil && field(node, "values") == nil {
		r.Values = nil // 指定所有環境使用同一個值
	}
	r.Environments, r.Aliases = slices.Clone(r.Environments), slices.Clone(r.Aliases)
	if err := node.Decode(r); err != nil {
		return err
	}
	if field(node, "values") == nil {
		r.settleValues() // 適用環境可能已改變
	}
	return nil
}

// findSimilar 只標出可能相關的項目，是否為改名、合併或替代由 AI 協助判斷、使用者決定。
func (c *comparison) findSimilar(requirements []Requirement) {
	for i := range c.pending {
		p := &c.pending[i]
		consider := func(id, name string, loose bool) {
			if id == p.Item.ID || slices.Contains(p.Similar, id) {
				return
			}
			a, b := normalize(p.Item.Name), normalize(name)
			related := a != "" && a == b || sameTool(id, p.Item.Name) || sameTool(p.Item.ID, name)
			if loose && min(len(a), len(b)) >= 3 {
				related = related || strings.Contains(a, b) || strings.Contains(b, a)
			}
			if related {
				p.Similar = append(p.Similar, id)
			}
		}
		for _, other := range c.pending {
			// 移除與新增同時出現時最可能是改名，放寬比對。
			loose := p.Reason == Unrecognized || other.Reason == Unrecognized || (p.Reason == RemovedItem) != (other.Reason == RemovedItem)
			consider(other.Item.ID, other.Item.Name, loose)
		}
		for _, r := range requirements {
			if r.Category != Ignored {
				consider(r.ID, r.Name, p.Reason == Unrecognized)
			}
		}
	}
}

// newBaseline 只納入已處理的變動，未決項目維持原狀，下次會再提出。
func (c *comparison) newBaseline() []Item {
	items := distinct(c.inventory.Items)
	for _, old := range c.previous.Items {
		if !c.scanned(old) && findItem(items, old) == nil {
			items = append(items, old)
		}
	}
	for _, p := range c.pending {
		for _, item := range p.Items {
			items = slices.DeleteFunc(items, item.same)
			if old := findItem(c.previous.Items, item); old != nil {
				items = append(items, *old)
			}
		}
	}
	return items
}

// lookup 找出涵蓋這個項目的需求，識別完全相同者優先。elsewhere 是同一項目但未列入此環境的需求。
func lookup(requirements []Requirement, item Item) (covered, elsewhere *Requirement) {
	for i := range requirements {
		r := &requirements[i]
		switch {
		case !matches(*r, item):
		case !r.AppliesTo(item.Environment) && r.Category != Ignored:
			elsewhere = r
		case r.ID == item.ID:
			return r, nil
		case covered == nil:
			covered = r
		}
	}
	return covered, elsewhere
}

// changed 判斷本機的設定值或來源是否與需求不同。已決定維持需求的差異會留在基準，不再提出。
func changed(r Requirement, item Item, old *Item) bool {
	if item.Value != "" && item.Value != r.ValueIn(item.Environment) && (old == nil || old.Value != item.Value) {
		return true
	}
	if item.Source == item.ID || item.Source == r.Source {
		return false // 套件的來源就是識別，不會單獨改變
	}
	if old == nil {
		return item.Source != ""
	}
	return old.Source != item.Source
}

func matches(r Requirement, item Item) bool {
	for _, ref := range r.refs() {
		if ref == item.ID || r.AppliesTo(item.Environment) && generic(item) && sameTool(ref, item.Name) {
			return true
		}
	}
	return false
}

// distinct 去除重複，並略過套件管理器已回報的同一工具。
func distinct(items []Item) []Item {
	var result []Item
	for _, item := range items {
		if findItem(result, item) == nil && !(generic(item) && slices.ContainsFunc(items, func(o Item) bool {
			return !generic(o) && o.Environment == item.Environment && sameTool(o.ID, item.Name)
		})) {
			result = append(result, item)
		}
	}
	return result
}

// generic 是只知道名稱、不知道安裝來源的盤點方式。
func generic(item Item) bool { return slices.Contains(nameOnly, sourceOf(item.ID)) }

var nameOnly = []string{"windows-app", "appx", "command"}

// same 判斷是否為同一個本機項目。不同帳號可以各有 Munin 的入口與使用者自己的同名 Skill，兩者分開記錄。
func (i Item) same(other Item) bool {
	return i.ID == other.ID && i.Environment == other.Environment && bundled(i) == bundled(other)
}

func findItem(items []Item, like Item) *Item {
	i := slices.IndexFunc(items, like.same)
	if i < 0 {
		return nil
	}
	return &items[i]
}

func sourceOf(id string) string {
	source, _, _ := strings.Cut(id, ":")
	return source
}

var parenthesised = regexp.MustCompile(`\([^)]*\)`)

func normalize(name string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '+' || r == '#' { // 保留 C、C++、C# 的差別
			return unicode.ToLower(r)
		}
		return -1
	}, parenthesised.ReplaceAllString(name, ""))
}

// sameTool 判斷套件識別（例如 winget:Google.Chrome）與顯示名稱是否為同一工具。
func sameTool(ref, name string) bool {
	source, id, ok := strings.Cut(ref, ":")
	target := normalize(name)
	if !ok || target == "" || !slices.Contains(installable, source) {
		return false
	}
	parts := strings.FieldsFunc(id, func(r rune) bool { return strings.ContainsRune("./@", r) })
	for i := range parts {
		joined := ""
		for j := i; j < len(parts); j++ {
			joined += normalize(parts[j])
			// 多段識別的第一段是發行者，單獨相同不算。
			if joined == target && !(i == 0 && j == 0 && len(parts) > 1) {
				return true
			}
		}
	}
	return false
}
