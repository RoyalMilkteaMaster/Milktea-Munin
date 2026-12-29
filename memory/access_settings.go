package memory

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	keyAccessLimits    = "access_limits"
	keyAccessPeriods   = "access_periods"
	keyLimitedPlaces   = "limited_places" // 不影響目前的授權，因此不在 accessKeys
	keyEphemeralAccess = "ephemeral_access"
	keyEphemeralDirs   = "ephemeral_dirs"
)

// limitKinds 是可設限的對象，寫法與條目的 scope 相同。
var limitKinds = []string{"account", "ai", "environment", "project"}

// AccessSettings 是本機的授權設定，與一般偏好分開保存，偏好無法改變它。
type AccessSettings struct {
	Limits        map[string]Level // 例如 "project:p-synthetic"，未列出的對象可讀寫
	Ephemeral     Level            // 隨拋聊天的等級，預設唯讀
	EphemeralDirs []string         // 使用者指定的隨拋工作目錄，其中的對話都視為隨拋聊天
	Periods       []LimitPeriod    // 各對象受限過的期間，由 UpdateAccessSettings 記下，不能清除

	// Seen 是曾經認定屬於受限對象的工作目錄，依期間分開，見 LimitPeriod.key。之後不論變成什麼，期間內的內容仍不匯入。
	// 只有路徑的原文，也只比較原文：連結可能已經移除或改指別處。
	Seen map[string][]string
}

// 隨拋聊天的期間使用的對象，其他對象與 Limits 相同。
const (
	targetEphemeral    = "ephemeral"     // 隨拋聊天的等級不能寫入
	targetEphemeralDir = "ephemeral-dir" // 目錄指定為隨拋工作目錄，位置是 Places 唯一的一項
)

// LimitPeriod 是一個對象不能寫入的期間。限制放寬之後，這段期間的內容仍不匯入。
// shortcut: 期間不會清除，每次收緊再放寬多一筆，數量造成負擔時再合併。
type LimitPeriod struct {
	Target string     `json:"target"`
	Places []location `json:"places,omitempty"` // 這段期間另外適用的位置：曾屬於這個專案或帳號，之後換了識別，見 keepPeriods
	From   time.Time  `json:"from,omitzero"`    // 零值表示不知道何時開始，例如限制由使用者直接寫入設定檔
	To     time.Time  `json:"to,omitzero"`      // 零值表示還沒有結束
}

// Name 是供顯示的對象。
func (p LimitPeriod) Name() string {
	switch p.Target {
	case targetEphemeral:
		return "隨拋聊天"
	case targetEphemeralDir:
		return "隨拋工作目錄 " + p.Places[0].Root
	}
	return p.Target
}

// same 表示兩段期間限制的是同一個對象。
func (p LimitPeriod) same(other LimitPeriod) bool {
	return canonicalTag(p.Target) == canonicalTag(other.Target) && (p.Target != targetEphemeralDir || p.Places[0].Root == other.Places[0].Root)
}

// key 識別一段期間。限制還沒有結束時相同，解除之後再次受限則是另一段。
func (p LimitPeriod) key() string {
	target := canonicalTag(p.Target)
	if p.Target == targetEphemeralDir {
		target += p.Places[0].Root
	}
	return target + "@" + p.From.UTC().Format(time.RFC3339)
}

// allPeriods 是 Periods 加上直接寫入設定檔、還沒有記下的限制，後者不知道何時開始。序號與 Periods 相同。
// 只供讀取，不結束任何期間：期間只由 UpdateAccessSettings 結束，見 periodsSince。
func (s AccessSettings) allPeriods() []LimitPeriod { return begin(s.Periods, s.limited(), time.Time{}) }

// begin 在 periods 之後加上 limited 中還沒有記下的限制，從 from 開始。
func begin(periods, limited []LimitPeriod, from time.Time) []LimitPeriod {
	periods = slices.Clone(periods)
	for _, next := range limited {
		if !slices.ContainsFunc(periods, func(p LimitPeriod) bool { return p.To.IsZero() && p.same(next) }) {
			next.From = from
			periods = append(periods, next)
		}
	}
	return periods
}

// rememberPlaces 記下 places，依 LimitPeriod.key 分開。lock 決定設定的鎖被占用時等待或放棄。
func rememberPlaces(runtimeRoot string, places map[string][]string, lock func(string) (func(), error)) error {
	if len(places) == 0 {
		return nil
	}
	unlock, err := lockConfigBy(lock, runtimeRoot)
	if err != nil {
		return err
	}
	defer unlock()
	return editConfig(runtimeRoot, func(config map[string]json.RawMessage) (err error) {
		seen := map[string][]string{}
		if err := decodeKey(config, keyLimitedPlaces, &seen); err != nil {
			return err
		}
		for key, dirs := range places {
			seen[key] = slices.Compact(slices.Sorted(slices.Values(append(seen[key], dirs...))))
		}
		config[keyLimitedPlaces], err = json.Marshal(seen)
		return err
	})
}

// covers 表示 at 在這段期間內。時間不明時視為在內。
func (p LimitPeriod) covers(at time.Time) bool {
	return at.IsZero() || !at.Before(p.From) && (p.To.IsZero() || at.Before(p.To))
}

// ReadAccessSettings 讀取授權設定。內容無效時回報錯誤，不退回較寬的預設。
func ReadAccessSettings(runtimeRoot string) (AccessSettings, error) {
	config, err := readConfig(runtimeRoot)
	if err != nil {
		return AccessSettings{}, err
	}
	return decodeAccessSettings(config)
}

func decodeAccessSettings(config map[string]json.RawMessage) (AccessSettings, error) {
	s := AccessSettings{Ephemeral: ReadOnly}
	var limits map[string]Level
	for key, target := range map[string]any{
		keyAccessLimits: &limits, keyAccessPeriods: &s.Periods, keyEphemeralAccess: &s.Ephemeral, keyEphemeralDirs: &s.EphemeralDirs, keyLimitedPlaces: &s.Seen,
	} {
		if err := decodeKey(config, key, target); err != nil {
			return s, err
		}
	}
	// 手動編輯可能留下同一對象的不同寫法，合併後取最嚴的一項。
	s.Limits = map[string]Level{}
	for target, level := range limits {
		target = canonicalTag(target)
		if existing, ok := s.Limits[target]; ok {
			level = min(level, existing)
		}
		s.Limits[target] = level
	}
	return s, s.validate()
}

// UpdateAccessSettings 在跨程序鎖內讀取、修改並保存授權設定。放寬任何限制前須由使用者本人確認。
func UpdateAccessSettings(runtimeRoot string, confirmed bool, change func(*AccessSettings)) error {
	if err := os.MkdirAll(runtimeRoot, 0o700); err != nil {
		return err
	}
	return UpdateConfig(runtimeRoot, func(config map[string]json.RawMessage) error {
		current, err := decodeAccessSettings(config)
		if err != nil {
			return err
		}
		s := current
		s.Limits, s.EphemeralDirs = maps.Clone(current.Limits), slices.Clone(current.EphemeralDirs)
		change(&s)
		if err := s.validate(); err != nil {
			return err
		}
		var added []string // 只檢查新增的項目，既有的仍可調整或移除
		for target := range s.Limits {
			if _, ok := current.Limits[target]; !ok {
				added = append(added, target)
			}
		}
		for _, dir := range s.EphemeralDirs {
			if !slices.Contains(current.EphemeralDirs, dir) {
				added = append(added, dir)
			}
		}
		if err := explicitSecret(strings.Join(added, "\n"), "它在授權對象或目錄中，請改用不含憑證的識別或目錄"); err != nil {
			return err
		}
		if !confirmed && s.widens(current) {
			question := "這項變更會放寬記憶的存取範圍，是否由你本人確認？"
			if limited := s.limited(); slices.ContainsFunc(current.limited(), func(p LimitPeriod) bool { return !slices.ContainsFunc(limited, p.same) }) {
				question += "\n注意：限制期間的對話與原生記憶，放寬後仍不會匯入，這段期間記下後不能清除。沒有標明來源對話的原生記憶與文件只有檔案的修改時間，限制開始之後修改過的都不匯入。需要的內容請由使用者要求記住"
			}
			return &NeedsConfirmation{question}
		}
		s.Periods = s.periodsSince(current, time.Now())
		for key, value := range map[string]any{
			keyAccessLimits: s.Limits, keyAccessPeriods: s.Periods, keyEphemeralAccess: s.Ephemeral, keyEphemeralDirs: s.EphemeralDirs,
		} {
			if config[key], err = json.Marshal(value); err != nil {
				return err
			}
		}
		return nil
	})
}

// limited 是目前不能寫入的每一個對象。隨拋工作目錄是連結時，另外列出它實際的位置，之後連結移動或移除仍能辨識。
func (s AccessSettings) limited() (open []LimitPeriod) {
	for _, target := range slices.Sorted(maps.Keys(s.Limits)) {
		if s.Limits[target] < ReadWrite {
			open = append(open, LimitPeriod{Target: target})
		}
	}
	if s.Ephemeral < ReadWrite {
		open = append(open, LimitPeriod{Target: targetEphemeral})
	}
	for _, dir := range s.EphemeralDirs {
		for _, root := range []string{dir, realPath(dir)} {
			if p := (LimitPeriod{Target: targetEphemeralDir, Places: []location{{Root: root}}}); !slices.ContainsFunc(open, p.same) {
				open = append(open, p)
			}
		}
	}
	return open
}

// periodsSince 由 current 的期間加上這次的變更：新的限制從 now 開始，解除的到 now 為止。只記到秒，前後都取較長的一邊，因為平台的時間可能較粗。
func (s AccessSettings) periodsSince(current AccessSettings, now time.Time) []LimitPeriod {
	now = now.UTC().Truncate(time.Second)
	periods, after := begin(current.Periods, current.limited(), time.Time{}), s.limited()
	for i, p := range periods {
		if p.To.IsZero() && !slices.ContainsFunc(after, p.same) {
			periods[i].To = now.Add(time.Second)
		}
	}
	periods = begin(periods, after, now)
	// 隨拋聊天預設就不能寫入，放寬時才需要記下。
	return slices.DeleteFunc(periods, func(p LimitPeriod) bool { return p.Target == targetEphemeral && p.From.IsZero() && p.To.IsZero() })
}

// keepPeriods 在位置 at 換成另一個專案或帳號以前，把它記到先前適用的期間（applied），這些期間因此不隨識別改變而失效。
// until 不是零值時，期間在這個位置只到 until 為止，但先前記為適用整段的不因此縮短。改變對照的程式在寫入設定的同一次呼叫中使用。
func keepPeriods(config map[string]json.RawMessage, at location, until time.Time, applied func(p LimitPeriod) bool) error {
	var periods []LimitPeriod
	if err := decodeKey(config, keyAccessPeriods, &periods); err != nil {
		return err
	}
	at.Project = ""
	whole := at
	at.Until = until
	kept := false
	for i, p := range periods {
		if p.Target == targetEphemeral || p.Target == targetEphemeralDir || slices.Contains(p.Places, whole) || !applied(p) {
			continue
		}
		places := slices.DeleteFunc(slices.Clone(p.Places), func(l location) bool { return l.Root == at.Root && l.Git == at.Git })
		periods[i].Places, kept = append(places, at), true
	}
	if !kept {
		return nil
	}
	raw, err := json.Marshal(periods)
	config[keyAccessPeriods] = raw
	return err
}

// keepAccount 是 path 不再屬於帳號 account 時的 keepPeriods，next 是確認後的帳號，還沒有確認時為空字串，例如撤回來源。
// account 為空字串表示帳號不明，先前適用所有帳號的期間，但它不一定是受限的帳號，因此確認之後只到現在為止，之後依確定的帳號處理。
func keepAccount(config map[string]json.RawMessage, path, account, next string) error {
	var until time.Time
	if account == "" && next != "" {
		until = time.Now().UTC().Truncate(time.Second).Add(time.Second)
	}
	return keepPeriods(config, location{Root: path}, until, func(p LimitPeriod) bool {
		return p.then().scopeLevel([]string{"account:" + account}) < ReadWrite
	})
}

// SetLimit 設定或解除一個對象的限制，寫法不同的同一對象視為同一項。
func (s *AccessSettings) SetLimit(target string, level Level) {
	if level == ReadWrite {
		delete(s.Limits, canonicalTag(target))
	} else {
		s.Limits[canonicalTag(target)] = level
	}
}

// SetEphemeralDir 指定或取消隨拋工作目錄。連結之後可能移動，因此保留每個指定過的路徑，取消時才以實際位置比對。
func (s *AccessSettings) SetEphemeralDir(dir string, ephemeral bool) {
	if !ephemeral {
		s.EphemeralDirs = slices.DeleteFunc(s.EphemeralDirs, func(d string) bool { return foldedPath(d) == foldedPath(dir) })
	} else if !slices.Contains(s.EphemeralDirs, dir) {
		s.EphemeralDirs = append(s.EphemeralDirs, dir)
	}
}

func (s AccessSettings) validate() error {
	targets := slices.Collect(maps.Keys(s.Limits))
	for _, p := range s.Periods {
		switch {
		case slices.ContainsFunc(p.Places, func(at location) bool { return !filepath.IsAbs(at.Root) }) || p.Target == targetEphemeralDir && len(p.Places) != 1:
			return fmt.Errorf("受限期間 %q 的位置無效", p.Target)
		case p.Target != targetEphemeral && p.Target != targetEphemeralDir:
			targets = append(targets, p.Target)
		}
	}
	for _, target := range targets {
		kind, id := splitTag(target)
		if !slices.Contains(limitKinds, kind) || id == "" || id == None {
			return fmt.Errorf("限制對象 %q 無效，格式為 類型:識別，類型須為 %s", target, strings.Join(limitKinds, "、"))
		}
	}
	for _, dir := range s.EphemeralDirs {
		if !filepath.IsAbs(dir) {
			return fmt.Errorf("隨拋工作目錄 %q 須為絕對路徑", dir)
		}
	}
	return nil
}

func (s AccessSettings) widens(current AccessSettings) bool {
	for target, level := range current.Limits {
		if next, ok := s.Limits[target]; !ok && level < ReadWrite || next > level {
			return true
		}
	}
	return s.Ephemeral > current.Ephemeral || slices.ContainsFunc(current.EphemeralDirs, func(dir string) bool {
		return !slices.Contains(s.EphemeralDirs, dir)
	})
}

// limitOf 回傳某個對象的有效等級。識別為空表示無法辨識，取該類最嚴的限制。
func (s AccessSettings) limitOf(kind, id string) Level {
	level := ReadWrite
	for target, limit := range s.Limits {
		if k, v := splitTag(target); k == kind && (id == "" || v == id) {
			level = min(level, limit)
		}
	}
	return level
}

// splitTag 拆開 類型:識別。使用者可能手動編輯，忽略大小寫與前後空白，避免因此漏掉限制。
func splitTag(tag string) (kind, id string) {
	kind, id, _ = strings.Cut(strings.ToLower(tag), ":")
	return strings.TrimSpace(kind), strings.TrimSpace(id)
}

func canonicalTag(tag string) string {
	kind, id := splitTag(tag)
	return kind + ":" + id
}

// foldedPath 不分大小寫，避免在 Windows 與 macOS 以不同寫法漏判。
func foldedPath(path string) string { return strings.ToLower(realPath(path)) }

func decodeKey(file map[string]json.RawMessage, key string, target any) error {
	if raw := file[key]; raw != nil {
		if err := json.Unmarshal(raw, target); err != nil {
			return fmt.Errorf("設定的 %s 無效：%w", key, err)
		}
	}
	return nil
}
