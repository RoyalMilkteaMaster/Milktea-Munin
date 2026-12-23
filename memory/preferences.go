package memory

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// PreferenceLayer 是一般偏好的設定層級，較局部者優先。
type PreferenceLayer string

const (
	ProjectPreference PreferenceLayer = "project"
	LocalPreference   PreferenceLayer = "local"
	GlobalPreference  PreferenceLayer = "global"
	ProductDefault    PreferenceLayer = "default"
)

// settingsFile 位於記憶庫，保存可跨設備沿用的全域與專案偏好。本機偏好留在 config.json。
const (
	settingsFile          = "settings.json"
	keyPreferences        = "preferences"
	keyProjectPreferences = "project_preferences"
)

// Preference 依專案、本機、使用者全域、產品預設取值，並回傳採用的層級。
// 受限的對話略過記憶庫中的層級。偏好只影響行為，不影響 Check 的結果。
func (a *Access) Preference(key, productDefault string) (string, PreferenceLayer, error) {
	for _, layer := range []PreferenceLayer{ProjectPreference, LocalPreference, GlobalPreference} {
		_, _, values, err := a.loadPreferences(Read, layer)
		var restricted *Restricted
		if errors.Is(err, errNoProject) || errors.As(err, &restricted) {
			continue
		}
		if err != nil {
			return "", "", err
		}
		if value, ok := values[key]; ok {
			return value, layer, nil
		}
	}
	return productDefault, ProductDefault, nil
}

// SetPreference 設定目前專案、本機或全域的偏好，空字串表示清除，改由下一層決定。
func (a *Access) SetPreference(layer PreferenceLayer, key, value string) error {
	path, file, values, err := a.loadPreferences(Write, layer)
	if err != nil {
		return err
	}
	if value == "" {
		delete(values, key)
	} else {
		values[key] = value
	}
	if layer == LocalPreference {
		// 未啟用 Memory 的模組也能保存本機偏好。
		if err := os.MkdirAll(a.runtimeRoot, 0o700); err != nil {
			return err
		}
	}
	if layer != ProjectPreference {
		if file[keyPreferences], err = json.Marshal(values); err != nil {
			return err
		}
		return writeJSON(path, file)
	}
	projects := map[string]json.RawMessage{}
	if err := decodeKey(file, keyProjectPreferences, &projects); err != nil {
		return err
	}
	if projects[a.context.Project], err = json.Marshal(values); err != nil {
		return err
	}
	if file[keyProjectPreferences], err = json.Marshal(projects); err != nil {
		return err
	}
	return writeJSON(path, file)
}

var errNoProject = errors.New("目前對話沒有可辨識的專案，無法設定專案偏好")

// loadPreferences 核對授權後讀取該層所在的檔案與偏好。
func (a *Access) loadPreferences(op Operation, layer PreferenceLayer) (path string, file map[string]json.RawMessage, values map[string]string, err error) {
	path = filepath.Join(a.dataRoot, settingsFile)
	resource := Resource{Path: settingsFile, Scope: []string{"global"}}
	project := a.context.Project
	switch layer {
	case LocalPreference:
		path = filepath.Join(a.runtimeRoot, configFile)
	case ProjectPreference:
		if project == "" || project == None {
			return "", nil, nil, errNoProject
		}
		resource.Scope = []string{"project:" + project}
	case GlobalPreference:
	default:
		return "", nil, nil, fmt.Errorf("偏好層級 %q 無法設定", layer)
	}
	if layer != LocalPreference {
		if err := a.Check(op, resource); err != nil {
			return "", nil, nil, err
		}
	}
	if file, err = readJSON(path); err != nil {
		return "", nil, nil, err
	}
	values = map[string]string{}
	if layer != ProjectPreference {
		return path, file, values, decodeKey(file, keyPreferences, &values)
	}
	projects := map[string]map[string]string{}
	err = decodeKey(file, keyProjectPreferences, &projects)
	if projects[project] != nil {
		values = projects[project]
	}
	return path, file, values, err
}

func decodeKey(file map[string]json.RawMessage, key string, target any) error {
	if raw := file[key]; raw != nil && string(raw) != "null" {
		if err := json.Unmarshal(raw, target); err != nil {
			return fmt.Errorf("設定的 %s 無效：%w", key, err)
		}
	}
	return nil
}
