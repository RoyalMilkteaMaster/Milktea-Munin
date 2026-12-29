package memory

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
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
// 受限的對話略過不可讀的層級。偏好只影響行為，不影響 Check 的結果。
func (a *Access) Preference(key, productDefault string) (string, PreferenceLayer, error) {
	return a.preference(key, productDefault, true, ProjectPreference, LocalPreference, GlobalPreference)
}

// LibraryPreference 取得作用於整個記憶庫的偏好。專案層不能改變它，任何一層不可讀時停止，不退回可能較寬的預設。
func (a *Access) LibraryPreference(key, productDefault string) (string, error) {
	value, _, err := a.preference(key, productDefault, false, LocalPreference, GlobalPreference)
	return value, err
}

// preferenceIn 取得一項偏好在指定專案的有效值，供處理不屬於目前對話的內容。不可讀時停止。
func (a *Access) preferenceIn(project, key, productDefault string) (string, error) {
	in := *a
	in.context.Project = project
	value, _, err := in.preference(key, productDefault, false, ProjectPreference, LocalPreference, GlobalPreference)
	return value, err
}

func (a *Access) preference(key, productDefault string, skipRestricted bool, layers ...PreferenceLayer) (string, PreferenceLayer, error) {
	for _, layer := range layers {
		err := a.checkPreference(Read, layer, settingsFile)
		var restricted *Restricted
		if errors.Is(err, errNoProject) || skipRestricted && errors.As(err, &restricted) {
			continue
		}
		if err != nil {
			return "", "", err
		}
		file, err := a.readPreferenceFile(layer)
		if err != nil {
			return "", "", err
		}
		values, _, err := a.preferences(file, layer)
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
	if err := explicitSecret(a.context.Project, "它在專案識別中，請改用正確的識別"); layer == ProjectPreference && err != nil {
		return err
	}
	if err := a.checkPreference(Write, layer, settingsFile); err != nil {
		return err
	}
	// 未啟用 Memory 的模組也能保存本機偏好。
	if err := os.MkdirAll(a.runtimeRoot, 0o700); err != nil {
		return err
	}
	// 授權與記憶庫位置都在 config.json。持有它的鎖直到寫完，核對過的狀態就不會在寫入前改變。
	return UpdateConfig(a.runtimeRoot, func(config map[string]json.RawMessage) error {
		current, err := openAccess(a.runtimeRoot, config, a.context)
		if err != nil {
			return err
		}
		if layer != LocalPreference && current.dataRoot != a.dataRoot {
			return &Restricted{"接入的記憶庫已改變，請重新執行"}
		}
		return current.writePreference(config, layer, key, value)
	})
}

// writePreference 須在 config.json 的鎖內，由同一份 config 建立的授權呼叫。
func (a *Access) writePreference(config map[string]json.RawMessage, layer PreferenceLayer, key, value string) error {
	if layer == LocalPreference {
		if err := a.checkPreference(Write, layer, ""); err != nil {
			return err
		}
		return a.editPreference(config, layer, key, value)
	}
	// 只解析一次實際位置，核對、讀取與寫入都用它。寫到連結本身會讓 private/ 內的內容變成可同步的一般檔案。
	target := realPath(filepath.Join(a.dataRoot, settingsFile))
	inLibrary, err := filepath.Rel(realPath(a.dataRoot), target)
	if err != nil {
		return err
	}
	if err := a.checkPreference(Write, layer, inLibrary); err != nil {
		return err
	}
	file, err := readSettings(target)
	if err != nil {
		return err
	}
	if err := a.editPreference(file, layer, key, value); err != nil {
		return err
	}
	data, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(target, append(data, '\n'))
}

func (a *Access) editPreference(file map[string]json.RawMessage, layer PreferenceLayer, key, value string) error {
	values, save, err := a.preferences(file, layer)
	if err != nil {
		return err
	}
	if value == "" {
		delete(values, key)
	} else {
		values[key] = value
	}
	return save()
}

var errNoProject = errors.New("目前對話沒有可辨識的專案，無法設定專案偏好。" + otherProject)

// errOtherProject 對每一個沒有採用的宣告都相同，不論它是否存在或受限。
const errOtherProject = InvalidInput("宣告的專案與工作目錄所屬的專案不同，沒有採用。" + otherProject)

// CheckProjectPreference 核對能否設定目前專案的偏好，供變更其他設定以前先確認。
func (a *Access) CheckProjectPreference() error {
	return a.checkPreference(Write, ProjectPreference, settingsFile)
}

// checkPreference 核對該層的授權，path 是共用偏好在記憶庫中的位置。
func (a *Access) checkPreference(op Operation, layer PreferenceLayer, path string) error {
	project := a.context.Project
	switch layer {
	case LocalPreference:
		return a.Check(op, Resource{Path: LocalState})
	case GlobalPreference:
		return a.Check(op, Resource{Path: path, Scope: []string{"global"}})
	case ProjectPreference:
		if project == "" || project == None {
			return errNoProject
		}
		if err := a.Check(op, Resource{Path: path, Scope: []string{"project:" + project}}); err != nil {
			return err
		}
		if op == Write && a.declined {
			return errOtherProject
		}
		return nil
	}
	return fmt.Errorf("偏好層級 %q 無法設定", layer)
}

func (a *Access) readPreferenceFile(layer PreferenceLayer) (map[string]json.RawMessage, error) {
	if layer == LocalPreference {
		return readConfig(a.runtimeRoot)
	}
	return readSettings(filepath.Join(a.dataRoot, settingsFile))
}

func readSettings(path string) (map[string]json.RawMessage, error) {
	data, err := readRegular(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]json.RawMessage{}, nil
	}
	if err != nil {
		return nil, err
	}
	var file map[string]json.RawMessage
	if err := json.Unmarshal(data, &file); err != nil || file == nil {
		return nil, fmt.Errorf("偏好設定 %s 無法解析，未變更：%v", path, err)
	}
	return file, nil
}

// preferences 取出檔案中該層的偏好，修改後以 save 放回 file。
func (a *Access) preferences(file map[string]json.RawMessage, layer PreferenceLayer) (values map[string]string, save func() error, err error) {
	if layer != ProjectPreference {
		err = decodeKey(file, keyPreferences, &values)
		if values == nil {
			values = map[string]string{}
		}
		return values, func() (err error) {
			file[keyPreferences], err = json.Marshal(values)
			return err
		}, err
	}
	var projects map[string]map[string]string
	err = decodeKey(file, keyProjectPreferences, &projects)
	if projects == nil {
		projects = map[string]map[string]string{}
	}
	if projects[a.context.Project] == nil {
		projects[a.context.Project] = map[string]string{}
	}
	return projects[a.context.Project], func() (err error) {
		file[keyProjectPreferences], err = json.Marshal(projects)
		return err
	}, err
}
