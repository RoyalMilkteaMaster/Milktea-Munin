package memory

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	keyAccessLimits    = "access_limits"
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
		keyAccessLimits: &limits, keyEphemeralAccess: &s.Ephemeral, keyEphemeralDirs: &s.EphemeralDirs,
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
			if s.opens(current) {
				question += "\n注意：限制期間的對話與原生記憶，放寬後就可以匯入，只有隨拋聊天會沿用當時的等級。不想匯入時，放寬以前先以 munin memory-import-source --allow <種類> --since <放寬之後的日期> 重新授權各個來源，較早的內容就不再讀取"
			}
			return &NeedsConfirmation{question}
		}
		for key, value := range map[string]any{
			keyAccessLimits: s.Limits, keyEphemeralAccess: s.Ephemeral, keyEphemeralDirs: s.EphemeralDirs,
		} {
			if config[key], err = json.Marshal(value); err != nil {
				return err
			}
		}
		return nil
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
	for target := range s.Limits {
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

// opens 表示有對象由不可寫入改為可寫入，它在限制期間的內容因此可以匯入。
func (s AccessSettings) opens(current AccessSettings) bool {
	for target, level := range current.Limits {
		if next, ok := s.Limits[target]; level < ReadWrite && (!ok || next == ReadWrite) {
			return true
		}
	}
	return false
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
