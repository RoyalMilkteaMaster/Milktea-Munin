// Package environment 盤點本機工作環境，管理可攜需求。
// 檔案格式見 docs/environment-format.md。
package environment

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"go.yaml.in/yaml/v3"

	"milktea-munin/memory"
)

const formatVersion = 1

// 分類。
const (
	Required = "required"
	Optional = "optional"
	Project  = "project"
	Ignored  = "ignored"
)

// 清單模式。
const (
	Layered     = "layered"     // 共用基礎加差異
	Single      = "single"      // 單一共用
	Independent = "independent" // 完全獨立
)

var (
	categories   = []string{Required, Optional, Project, Ignored}
	environments = []string{"windows", "wsl", "linux", "macos"}
	kinds        = []string{"app", "ai", "cli", "mcp", "skill", "language", "package", "git", "wsl", "terminal", "browser", "orca"}
)

// Requirement 是使用者確認過的一筆可攜需求，不含已安裝版本與機器路徑。
type Requirement struct {
	ID           string            `yaml:"id"`
	Name         string            `yaml:"name,omitempty"`
	Kind         string            `yaml:"kind,omitempty"`
	Purpose      string            `yaml:"purpose,omitempty"`
	Source       string            `yaml:"source,omitempty"`
	Category     string            `yaml:"category,omitempty"`
	Recommended  bool              `yaml:"recommended,omitempty"`
	Environments []string          `yaml:"environments,flow,omitempty"`
	Version      string            `yaml:"version,omitempty"`
	Value        string            `yaml:"value,omitempty"`
	Values       map[string]string `yaml:"values,flow,omitempty"` // 各環境的值不同時使用
	Aliases      []string          `yaml:"aliases,flow,omitempty"`
}

var fieldNames = []string{"id", "name", "kind", "purpose", "source", "category", "recommended", "environments", "version", "value", "values", "aliases"}

// refs 是視為同一項的識別。套件可改由其他來源安裝，MCP 與 Skill 的來源只說明取得方式，不是識別。
func (r Requirement) refs() []string {
	refs := append([]string{r.ID}, r.Aliases...)
	source := sourceOf(r.ID)
	if slices.Contains(installable, source) || slices.Contains(nameOnly, source) || source == "user" && r.Kind != "mcp" && r.Kind != "skill" {
		refs = append(refs, r.Source)
	}
	return refs
}

// ValueIn 回傳設定類項目在該環境的值。
func (r Requirement) ValueIn(environment string) string {
	if value, ok := r.Values[environment]; ok {
		return value
	}
	return r.Value
}

// setValue 只改變一個環境的值。
func (r *Requirement) setValue(environment, value string) {
	r.Values = maps.Clone(r.Values)
	if r.Values == nil {
		r.Values = map[string]string{}
	}
	r.Values[environment] = value
	r.settleValues()
}

// settleValues 在各環境的值相同時收斂成單一 value，並去除不適用的環境。
func (r *Requirement) settleValues() {
	if len(r.Values) == 0 || len(r.Environments) == 0 {
		return // 適用全部環境時，未列出的環境沿用 value
	}
	values, same := map[string]string{}, true
	first := r.ValueIn(r.Environments[0])
	for _, e := range r.Environments {
		values[e] = r.ValueIn(e)
		same = same && values[e] == first
	}
	r.Value, r.Values = "", values
	if same {
		r.Value, r.Values = first, nil
	}
}

// AppliesTo 判斷需求是否適用該環境，未列環境表示全部適用。
func (r Requirement) AppliesTo(environment string) bool {
	return len(r.Environments) == 0 || slices.Contains(r.Environments, environment)
}

// Wanted 表示換機時會列入或可勾選。
func (r Requirement) Wanted() bool {
	return r.Category == Required || r.Category == Optional
}

func (r Requirement) equal(o Requirement) bool {
	a, _ := yaml.Marshal(r)
	b, _ := yaml.Marshal(o)
	return bytes.Equal(a, b)
}

var (
	idPattern      = regexp.MustCompile(`^[a-z][a-z0-9-]*:\S(.*\S)?$`)
	versionPattern = regexp.MustCompile(`^(>=|<=|>|<|=)\s*\d[\w.+-]*(\s*,\s*(>=|<=|>|<|=)\s*\d[\w.+-]*)*$`)
	labelledSecret = regexp.MustCompile(`(?i)(token|password|passwd|secret|api[_-]?key)["']?\s*[=:]\s*\S{6,}`)
)

func init() {
	memory.RegisterPortable("environment", func(data []byte) error {
		var list struct {
			Version int
			Base    string
			Items   []Requirement
		}
		if err := strictYAML(data, &list, "可攜需求"); err != nil {
			return err
		}
		if list.Version != formatVersion || !slices.Contains([]string{"", "common", "none"}, list.Base) {
			return errors.New("version 或 base 無效")
		}
		for _, r := range list.Items {
			if err := r.check(); err != nil {
				return err
			}
		}
		return nil
	})
}

func hasCredential(text string) bool {
	return memory.HasFixedCredential(text) || labelledSecret.MatchString(text)
}

// shown 避免把手動編輯或盤點內容中的憑證印到畫面。
func shown(text string) string {
	if hasCredential(text) {
		return "（疑似含憑證，已隱藏）"
	}
	return text
}

func allShown(texts []string) []string {
	result := slices.Clone(texts)
	for i := range result {
		result[i] = shown(result[i])
	}
	return result
}

// forDisplay 逐欄隱藏疑似憑證，欄位須與 texts 一致。
func (r Requirement) forDisplay() Requirement {
	for _, text := range []*string{&r.ID, &r.Source, &r.Name, &r.Kind, &r.Purpose, &r.Value, &r.Version} {
		*text = shown(*text)
	}
	r.Environments, r.Aliases, r.Values = allShown(r.Environments), allShown(r.Aliases), maps.Clone(r.Values)
	for e, value := range r.Values {
		r.Values[e] = shown(value)
	}
	return r
}

func (r Requirement) suspicious() bool {
	return slices.ContainsFunc(r.texts(), hasCredential)
}

// texts 是所有會寫入或顯示的內容。
func (r Requirement) texts() []string {
	return slices.Concat([]string{r.ID, r.Source, r.Name, r.Kind, r.Purpose, r.Value, r.Version}, r.Environments, r.Aliases, slices.Collect(maps.Values(r.Values)))
}

// check 在寫入可同步的檔案前驗證一筆需求。
func (r Requirement) check() error {
	var problems []string
	add := func(bad bool, text string) {
		if bad {
			problems = append(problems, text)
		}
	}
	add(!idPattern.MatchString(r.ID), "id 必須是「來源:名稱」")
	add(!slices.Contains(categories, r.Category), "category 必須是 "+strings.Join(categories, "、"))
	if r.Category != Ignored {
		add(r.Name == "", "缺少 name")
		add(r.Purpose == "", "缺少 purpose")
		add(r.Source == "", "缺少 source")
		add(!slices.Contains(kinds, r.Kind), "kind 必須是 "+strings.Join(kinds, "、"))
		add(len(r.Environments) == 0, "缺少 environments")
	}
	for _, e := range r.Environments {
		add(!slices.Contains(environments, e), "environments 只能是 "+strings.Join(environments, "、"))
	}
	add(r.Version != "" && !versionPattern.MatchString(r.Version), "version 必須是條件，例如 >=1.2 或 >=1.2,<2")
	for e := range r.Values {
		add(!slices.Contains(environments, e) || !r.AppliesTo(e), "values 的環境必須列在 environments")
	}
	for _, text := range r.texts() {
		add(memory.HasMachinePath(text), "含本機路徑，不可寫入可攜需求")
		add(hasCredential(text), "疑似含憑證，不可寫入可攜需求")
	}
	if problems == nil {
		return nil
	}
	slices.Sort(problems)
	return fmt.Errorf("%s：%s", shown(r.ID), strings.Join(slices.Compact(problems), "；"))
}

// Settings 是這台電腦的清單選擇，存在 config.json 的 environment 鍵。
type Settings struct {
	Mode    string `json:"mode"`
	Profile string `json:"profile,omitempty"`
}

// Load 回傳這台電腦生效的可攜需求。
func Load(dataRoot string, s Settings) ([]Requirement, error) {
	l, err := loadLists(dataRoot, s.Profile)
	if err != nil {
		return nil, err
	}
	return l.effective(l.mode(s.Mode)), nil
}

type lists struct{ common, profile *document }

func loadLists(dataRoot, profile string) (l lists, err error) {
	root := filepath.Join(dataRoot, "environment")
	if l.common, err = loadDocument(filepath.Join(root, "common", "requirements.yaml")); err != nil {
		return l, err
	}
	l.profile = &document{}
	if profile != "" {
		if !profilePattern.MatchString(profile) {
			return l, fmt.Errorf("個別清單名稱只能用小寫英數字、- 與 _：%q", profile)
		}
		l.profile, err = loadDocument(filepath.Join(root, "profiles", profile+".yaml"))
	}
	return l, err
}

var profilePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// mode 以個別清單檔記錄的模式為準，共用同一清單的電腦才會一致。
func (l lists) mode(chosen string) string {
	switch {
	case chosen == Single || l.profile.raw == nil:
		return chosen
	case l.profile.base == "none":
		return Independent
	}
	return Layered
}

// effective 以整筆取代的方式套用個別清單。
func (l lists) effective(mode string) []Requirement {
	switch mode {
	case Single:
		return slices.Clone(l.common.items)
	case Independent:
		return slices.Clone(l.profile.items)
	}
	merged := slices.Clone(l.profile.items)
	for _, r := range l.common.items {
		if l.profile.find(r.ID) < 0 {
			merged = append(merged, r)
		}
	}
	return merged
}

// document 保留使用者的註解、排列與不認得的欄位，只改動有變更的條目。
type document struct {
	path    string
	raw     []byte // nil 表示檔案不存在
	written []byte // save 實際寫出的內容
	root    yaml.Node
	base    string
	items   []Requirement
	changed bool
}

// readFile 讀取清單。只供測試在兩次讀取之間模擬其他程式的改動，正式執行時不改變。
var readFile = memory.ReadRegular

func loadDocument(path string) (*document, error) {
	d := &document{path: path}
	raw, err := readFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return d, nil
	}
	if err != nil {
		return nil, err
	}
	d.raw = raw
	fail := func(problem any) (*document, error) {
		return nil, fmt.Errorf("可攜需求 %s 無法使用，未變更：%v", path, problem)
	}
	// 重新編碼時 CRLF 會在註解後多出空行。
	if err := yaml.Unmarshal(bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n")), &d.root); err != nil {
		return fail(err)
	}
	var content struct {
		Version int
		Base    string
		Items   []Requirement
	}
	if err := d.root.Decode(&content); err != nil {
		return fail(err)
	}
	if content.Version != formatVersion {
		return fail(fmt.Sprintf("格式版本 %d 不受支援", content.Version))
	}
	if !slices.Contains([]string{"", "common", "none"}, content.Base) {
		return fail("base 只能是 common 或 none")
	}
	seen := map[string]bool{}
	for _, r := range content.Items {
		if r.ID == "" || seen[r.ID] {
			return fail(fmt.Sprintf("id 空白或重複：%q", shown(r.ID)))
		}
		if !slices.Contains(categories, r.Category) {
			return fail(shown(r.ID) + " 的 category 無效")
		}
		seen[r.ID] = true
	}
	d.base, d.items = content.Base, content.Items
	return d, nil
}

func (d *document) find(id string) int {
	return slices.IndexFunc(d.items, func(r Requirement) bool { return r.ID == id })
}

func (d *document) set(r Requirement) error {
	i := d.find(r.ID)
	if i >= 0 && d.items[i].equal(r) {
		return nil
	}
	var node yaml.Node
	if err := node.Encode(r); err != nil {
		return err
	}
	list := d.itemList()
	d.changed = true
	if i < 0 {
		d.items = append(d.items, r)
		list.Content = append(list.Content, &node)
		return nil
	}
	d.items[i] = r
	old := list.Content[i]
	if old.Kind == yaml.AliasNode {
		list.Content[i] = &node
		return nil
	}
	for _, name := range fieldNames {
		setField(old, name, field(&node, name))
	}
	return nil
}

func (d *document) remove(id string) {
	if i := d.find(id); i >= 0 {
		list := d.itemList()
		list.Content = slices.Delete(list.Content, i, i+1)
		d.items = slices.Delete(d.items, i, i+1)
		d.changed = true
	}
}

func (d *document) setBase(base string) {
	d.base, d.changed = base, true
	setField(d.mapping(), "base", &yaml.Node{Kind: yaml.ScalarNode, Value: base})
}

func (d *document) mapping() *yaml.Node {
	if d.root.Kind == 0 {
		d.root = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode}}}
		setField(d.root.Content[0], "version", &yaml.Node{Kind: yaml.ScalarNode, Value: fmt.Sprint(formatVersion)})
	}
	return d.root.Content[0]
}

func (d *document) itemList() *yaml.Node {
	m := d.mapping()
	list := field(m, "items")
	if list == nil || list.Kind != yaml.SequenceNode {
		list = &yaml.Node{Kind: yaml.SequenceNode}
		setField(m, "items", list)
	}
	list.Style = 0
	return list
}

func field(m *yaml.Node, name string) *yaml.Node {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == name {
			return m.Content[i+1]
		}
	}
	return nil
}

// setField 更新或新增欄位，value 為 nil 時移除。
func setField(m *yaml.Node, name string, value *yaml.Node) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value != name {
			continue
		}
		if value == nil {
			m.Content = slices.Delete(m.Content, i, i+2)
			return
		}
		value.LineComment = m.Content[i+1].LineComment
		m.Content[i+1] = value
		return
	}
	if value != nil {
		m.Content = append(m.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: name}, value)
	}
}

func (d *document) save() error {
	if !d.changed {
		return nil
	}
	var out bytes.Buffer
	encoder := yaml.NewEncoder(&out)
	encoder.SetIndent(2)
	if err := errors.Join(encoder.Encode(&d.root), encoder.Close()); err != nil {
		return err
	}
	// 盤點期間使用者或其他程式可能已改動檔案，不以舊內容覆寫。
	current, err := readFile(d.path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if !bytes.Equal(current, d.raw) {
		return fmt.Errorf("%s 在盤點期間已被修改，未覆寫，請重新執行", d.path)
	}
	d.written = out.Bytes()
	return memory.WriteFileAtomic(d.path, d.written) // 目錄由 saveLists 建立
}

// restore 還原 save 改寫的檔案。檔案已不是 save 寫出的內容時，可能是使用者剛保存的，保留現況。
// 核對後直接覆寫，仍可能蓋掉這段期間的新內容，因此先把檔案移開再核對，並且只以 placeNew 放回。
// 移開以前先寫好原本的內容並試過連結，空間不足或檔案系統不支援時檔案留在原處，不會移開後放不回去。
func (d *document) restore() (err error) {
	changed := fmt.Errorf("檔案已被其他修改或刪除，保留現況，請使用者檢查：%s", shown(d.path))
	if current, err := readFile(d.path); errors.Is(err, fs.ErrNotExist) || err == nil && !bytes.Equal(current, d.written) {
		return changed
	} else if err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(d.path), filepath.Base(d.path)+".*")
	if err != nil {
		return err
	}
	original, aside := temp.Name(), temp.Name()+".aside"
	mine := []string{original} // 結束時移除，只能放確定由這次建立、內容也是這次寫出的檔案
	defer func() {
		for _, path := range mine {
			if failed := os.Remove(path); !errors.Is(failed, fs.ErrNotExist) {
				err = errors.Join(err, failed)
			}
		}
	}()
	_, err = temp.Write(d.raw)
	if err = errors.Join(err, temp.Close()); err == nil {
		err = os.Link(original, aside)
	}
	if err != nil {
		return fmt.Errorf("無法準備原本的內容，檔案保留現況，請使用者檢查：%s：%w", shown(d.path), err)
	}
	mine = append(mine, aside)
	if err := os.Rename(d.path, aside); errors.Is(err, fs.ErrNotExist) { // 只取代上面試連結的檔案
		return changed
	} else if err != nil {
		return err
	}
	mine = []string{original}
	stuck := func(err error) error {
		kept := "移開的檔案在 " + shown(aside)
		if d.raw != nil {
			kept, mine = kept+"，這次寫入以前的內容在 "+shown(original), nil
		}
		return fmt.Errorf("%w。%s：%w", changed, kept, err)
	}
	current, err := readFile(aside)
	if err != nil {
		return stuck(err)
	}
	if !bytes.Equal(current, d.written) { // 移開以前剛好被替換，原樣放回
		if err := placeNew(aside, d.path); err != nil {
			return stuck(err)
		}
		return changed
	}
	if d.raw != nil {
		if err := placeNew(original, d.path); err != nil && !errors.Is(err, fs.ErrExist) {
			return stuck(err)
		} else if err != nil {
			mine = append(mine, aside)
			return changed // 其他程式又保存了一份，以它為準。移開的是這次寫入的內容
		}
	}
	mine = append(mine, aside)
	return nil
}

// placeNew 把寫好的檔案 from 改放到 to，to 不會出現寫到一半的內容。to 已存在時不取代，回傳 fs.ErrExist，from 留在原處。
func placeNew(from, to string) error {
	if err := os.Link(from, to); err != nil {
		return err
	}
	return os.Remove(from)
}

// makeDirs 建立目錄與缺少的上層，由外而內回傳這次確實建立的項目，失敗時也回傳。
func makeDirs(dir string) (made []string, err error) {
	err = os.Mkdir(dir, 0o700)
	if errors.Is(err, fs.ErrNotExist) {
		if made, err = makeDirs(filepath.Dir(dir)); err != nil {
			return made, err
		}
		err = os.Mkdir(dir, 0o700)
	}
	if errors.Is(err, fs.ErrExist) {
		return made, nil // 不是目錄時，之後的寫入會失敗
	}
	if err != nil {
		return made, err
	}
	return append(made, dir), nil
}

// removeEmptyDir 只移除空目錄。os.Remove 也會刪除一般檔案，其他程式可能已在同一個位置保存了檔案。
func removeEmptyDir(dir string) error {
	if err := syscall.Rmdir(dir); err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, fs.ErrExist) { // 已有其他內容時屬於 ErrExist
		return fmt.Errorf("這次建立的目錄已被其他修改，保留現況，請使用者檢查：%s：%w", shown(dir), err)
	}
	return nil
}

// writeFile 建立所需目錄後，以不中斷原檔的方式寫入。
func writeFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return memory.WriteFileAtomic(path, data)
}
