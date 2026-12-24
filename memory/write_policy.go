package memory

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

// 寫入策略與保存密度是一般偏好，依專案、本機、全域、產品預設取值。
const (
	keyWriteStrategy = "write_strategy"
	keyWriteDensity  = "write_density"

	StrategyMixed  = "mixed"
	StrategyManual = "manual"
	StrategyAuto   = "auto"

	DensityMinimal  = "minimal"
	DensityBalanced = "balanced"
	DensityFull     = "full"
)

// densityLimits 是使用者沒有明確要求時，單筆正文與原因合計的字數上限，0 表示不限。
var densityLimits = map[string]int{DensityMinimal: 300, DensityBalanced: 1000, DensityFull: 0}

// WritePolicy 是目前對話適用的寫入策略與保存密度。
type WritePolicy struct {
	Strategy, Density           string
	StrategyLayer, DensityLayer PreferenceLayer

	importOnly bool // 記憶來源設為只用匯入
}

// WritePolicy 取得目前對話適用的設定。設定值無效時回報錯誤，不改用預設。
func (a *Access) WritePolicy() (p WritePolicy, err error) {
	if _, _, err := openLibrary(a.runtimeRoot); err != nil {
		return p, err // 未啟用 Memory 時不得當成可用
	}
	if p.Strategy, p.StrategyLayer, err = a.Preference(keyWriteStrategy, StrategyMixed); err != nil {
		return p, err
	}
	if p.Density, p.DensityLayer, err = a.Preference(keyWriteDensity, DensityMinimal); err != nil {
		return p, err
	}
	sources, err := a.choice(keyMemorySources, SourcesBoth, SourcesDaily, SourcesImport)
	if err != nil {
		return p, err
	}
	p.importOnly = sources == SourcesImport
	return p, validPolicy(p.Strategy, p.Density)
}

// SetWritePolicy 設定指定層級的寫入策略與保存密度，空字串表示不變更。
func (a *Access) SetWritePolicy(layer PreferenceLayer, strategy, density string) error {
	if err := validPolicy(strategy, density); err != nil {
		return err
	}
	if _, _, err := openLibrary(a.runtimeRoot); err != nil {
		return err
	}
	for key, value := range map[string]string{keyWriteStrategy: strategy, keyWriteDensity: density} {
		if value == "" {
			continue
		}
		if err := a.SetPreference(layer, key, value); err != nil {
			return err
		}
	}
	return nil
}

func validPolicy(strategy, density string) error {
	if !slices.Contains([]string{"", StrategyMixed, StrategyManual, StrategyAuto}, strategy) {
		return InvalidInput(fmt.Sprintf("寫入策略 %q 無效，須為 mixed、manual 或 auto", strategy))
	}
	if _, ok := densityLimits[density]; density != "" && !ok {
		return InvalidInput(fmt.Sprintf("保存密度 %q 無效，須為 minimal、balanced 或 full", density))
	}
	return nil
}

// question 回傳保存前須由使用者確認的原因，可直接保存時為空字串。old 是將被更正的條目，新增時為 nil。
func (p WritePolicy) question(r WriteRequest, old *StoredEntry, next Entry) string {
	limit := densityLimits[p.Density]
	routine := next.Kind == "daily" || next.Kind == "decision" && old == nil
	switch {
	case r.Confirmed:
		return ""
	case old != nil && old.unclear == unclearLevel:
		return "這筆的等級無法辨識，可能是重大禁止（紅燈），變更須由使用者本人確認"
	case next.Level == "red" || old != nil && old.Level == "red":
		return "新增或變更重大禁止（紅燈）須由使用者本人確認"
	case r.Basis == Requested:
		return ""
	case p.Strategy == StrategyManual:
		return "目前為手動寫入，只保存使用者明確要求的內容"
	case r.imported != nil:
		return r.imported.question(old, next)
	case p.importOnly && r.Basis != Confirmed:
		return "記憶來源設為只用匯入，日常對話只保存使用者明確要求或確認的內容"
	case r.Basis == Handoff && !routine:
		return "交接只能直接保存每日摘要或新的決策摘要，其他內容須由使用者確認"
	case r.Basis == Inferred && p.Strategy == StrategyMixed:
		return "推測須由使用者確認"
	case r.Basis == Inferred && (old != nil || next.Kind == "rule" || len(r.Entry.Sources) == 0):
		return "規則內自動只保存附有來源的新推測，不含共同規則，也不改動既有內容"
	case limit > 0 && utf8.RuneCountInString(next.Body+next.Reason) > limit:
		return fmt.Sprintf("內容超過目前保存密度的 %d 字。請濃縮並以來源指明細節，或由使用者確認保存全文", limit)
	}
	return ""
}

// topicFile 依最先列出的限定範圍決定檔名，只適用全域時為 global.md。
func topicFile(scope []string) string {
	kind, id := "global", ""
	if len(scope) > 0 { // 手動編輯可能留下空的範圍
		kind, id = splitTag(scope[0])
	}
	if kind == "global" {
		return "global.md"
	}
	return kind + "-" + strings.Map(func(c rune) rune {
		if strings.ContainsRune(`<>:"/\|?*. `, c) || c < ' ' {
			return '-'
		}
		return c
	}, id) + ".md"
}
