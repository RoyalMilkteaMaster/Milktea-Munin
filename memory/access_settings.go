package memory

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
	s := AccessSettings{Limits: map[string]Level{}, Ephemeral: ReadOnly}
	config, err := readConfig(runtimeRoot)
	if err != nil {
		return s, err
	}
	for key, target := range map[string]any{
		keyAccessLimits: &s.Limits, keyEphemeralAccess: &s.Ephemeral, keyEphemeralDirs: &s.EphemeralDirs,
	} {
		if err := decodeKey(config, key, target); err != nil {
			return s, err
		}
	}
	return s, s.validate()
}

// SaveAccessSettings 保存授權設定。放寬任何限制前須由使用者本人確認。
func SaveAccessSettings(runtimeRoot string, s AccessSettings, confirmed bool) error {
	if err := s.validate(); err != nil {
		return err
	}
	current, err := ReadAccessSettings(runtimeRoot)
	if err != nil {
		return err
	}
	if !confirmed && s.widens(current) {
		return &NeedsConfirmation{"這項變更會放寬記憶的存取範圍，是否由你本人確認？"}
	}
	config, err := readConfig(runtimeRoot)
	if err != nil {
		return err
	}
	for key, value := range map[string]any{
		keyAccessLimits: s.Limits, keyEphemeralAccess: s.Ephemeral, keyEphemeralDirs: s.EphemeralDirs,
	} {
		if config[key], err = json.Marshal(value); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(runtimeRoot, 0o700); err != nil {
		return err
	}
	return writeJSON(filepath.Join(runtimeRoot, configFile), config)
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
