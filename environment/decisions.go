package environment

import (
	"errors"
	"fmt"
	"slices"

	"go.yaml.in/yaml/v3"

	"milktea-munin/memory"
)

// decisionFile 是使用者確認後的決定，格式見 docs/environment-format.md。
type decisionFile struct {
	Items []struct {
		Requirement `yaml:",inline"`
		Scope       string `yaml:"scope"` // common 或 profile
	}
	Ignore []string
	Keep   []string
}

// decide 把決定套用到清單，全部通過檢查才會由呼叫端寫入。回傳維持不變的待決項目。
func decide(l lists, settings Settings, pending []Pending, data []byte) (map[string]bool, error) {
	var file decisionFile
	var nodes struct{ Items []yaml.Node }
	if err := strictYAML(data, &file, "決定檔"); err != nil {
		return nil, err
	}
	if err := yaml.Unmarshal(data, &nodes); err != nil {
		return nil, err
	}
	d := decider{lists: l, settings: settings, pending: pending, kept: map[string]bool{}, seen: map[string]bool{}}
	for _, id := range file.Keep {
		d.keep(id)
	}
	for i, item := range file.Items {
		d.classify(item.ID, item.Scope, func(r *Requirement) error { return overlay(r, &nodes.Items[i]) })
	}
	for _, id := range file.Ignore {
		d.classify(id, "", func(r *Requirement) error { r.Category = Ignored; return nil })
	}
	if err := errors.Join(d.problems...); err != nil {
		return nil, fmt.Errorf("決定未套用：\n%w", err)
	}
	if d.question != "" {
		return nil, &memory.NeedsConfirmation{Question: d.question}
	}
	return d.kept, nil
}

type decider struct {
	lists    lists
	settings Settings
	pending  []Pending
	kept     map[string]bool
	seen     map[string]bool
	problems []error
	question string
}

func (d *decider) fail(id, problem string) {
	d.problems = append(d.problems, fmt.Errorf("%s：%s", shown(id), problem))
}

func (d *decider) once(id string) bool {
	if d.seen[id] {
		d.fail(id, "重複決定")
		return false
	}
	d.seen[id] = true
	return true
}

func (d *decider) keep(id string) {
	found := false
	for _, p := range d.pending {
		if p.Item.ID == id && p.Reason != NewItem && p.Reason != Unrecognized {
			d.kept[p.Reason+" "+id], found = true, true
		}
	}
	if !found {
		d.fail(id, "沒有可維持不變的待決變動，新項目需要分類")
	}
}

func (d *decider) classify(id, scope string, change func(*Requirement) error) {
	if !d.once(id) {
		return
	}
	// 從目前內容開始，決定檔沒有寫到的欄位維持不變。識別完全相同者優先，其次才是別名。
	var r Requirement
	effective := d.lists.effective(d.settings.Mode)
	exact := func(e Requirement) bool { return e.ID == id }
	at := slices.IndexFunc(effective, exact)
	if at < 0 && !slices.ContainsFunc(d.pending, func(p Pending) bool { return exact(p.Item) }) {
		at = slices.IndexFunc(effective, func(e Requirement) bool { return slices.Contains(e.refs(), id) })
	}
	if at >= 0 {
		r = effective[at]
		id = r.ID
	}
	// 同時列入 keep 的項目以需求為準，不採用本機的變動。
	if i := slices.IndexFunc(d.pending, func(p Pending) bool { return exact(p.Item) && !d.kept[p.Reason+" "+id] }); i >= 0 {
		r = d.pending[i].Item
	}
	r.ID = id
	if err := change(&r); err != nil {
		d.fail(id, err.Error())
		return
	}
	r.ID = id
	if err := r.check(); err != nil {
		d.problems = append(d.problems, err)
		return
	}
	// 使用者已看過差異並決定，採用第三種內容時也不再重問。
	d.kept[ListDiffers+" "+id], d.kept[Changed+" "+id] = true, true
	if at >= 0 && scope == "" && effective[at].equal(r) {
		return
	}

	target := d.target(id, scope, at >= 0)
	if target == nil {
		return
	}
	if err := target.set(r); err != nil {
		d.fail(id, err.Error())
	}
	if scope == "common" {
		d.lists.profile.remove(id) // 內容已移到共用清單，保留個別設定會遮住它
	}
}

// target 決定寫入哪份清單。修改既有的共用需求會影響其他電腦，必須由使用者明示。
func (d *decider) target(id, scope string, existing bool) *document {
	common, profile := d.lists.common, d.lists.profile
	switch {
	case scope != "" && scope != "common" && scope != "profile":
		d.fail(id, "scope 只能是 common 或 profile")
	case d.settings.Mode == Independent && scope == "common":
		d.fail(id, "這台電腦使用完全獨立的清單，不寫入共用清單")
	case d.settings.Mode == Single && scope == "profile":
		d.fail(id, "單一共用清單沒有個別設定，請改用 --mode layered")
	case d.settings.Mode == Single && existing && scope == "":
		d.question = fmt.Sprintf("修改 %s 會影響使用同一份清單的所有電腦。確認後在決定檔加上 scope: common，或改用 --mode layered --profile <名稱> 只改這台。", shown(id))
	case d.settings.Mode == Single || scope == "common" || d.settings.Mode == Layered && scope == "" && !existing:
		return common
	case d.settings.Profile == "":
		d.question = fmt.Sprintf("%s 是共用需求。只改這台電腦請以 --profile 指定個別清單名稱，要影響所有電腦請在決定檔加上 scope: common。", shown(id))
	default:
		if profile.raw == nil && profile.base == "" {
			profile.setBase("common")
		}
		return profile
	}
	return nil
}
