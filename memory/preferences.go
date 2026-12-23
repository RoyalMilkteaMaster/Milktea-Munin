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
	for _, layer := range []PreferenceLayer{ProjectPreference, LocalPreference, GlobalPreference} {
		err := a.checkPreference(Read, layer)
		var restricted *Restricted
		if errors.Is(err, errNoProject) || errors.As(err, &restricted) {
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
	if err := a.checkPreference(Write, layer); err != nil {
		return err
	}
	// 未啟用 Memory 的模組也能保存本機偏好。
	if err := os.MkdirAll(a.runtimeRoot, 0o700); err != nil {
		return err
	}
	edit := func(file map[string]json.RawMessage) error {
		// 等待鎖的期間授權可能已收緊，以目前設定重新核對。
		current, err := OpenAccess(a.runtimeRoot, a.context)
		if err != nil {
			return err
		}
		if err := current.checkPreference(Write, layer); err != nil {
			return err
		}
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
	if layer == LocalPreference {
		return UpdateConfig(a.runtimeRoot, edit)
	}

	// 鎖留在本機，不進記憶庫。
	unlock, err := Lock(filepath.Join(a.runtimeRoot, settingsFile+".lock"))
	if err != nil {
		return err
	}
	defer unlock()
	// 只解析一次實際位置，核對、讀取與寫入都用它。寫到連結本身會讓 private/ 內的內容變成可同步的一般檔案。
	target := realPath(filepath.Join(a.dataRoot, settingsFile))
	inLibrary, err := filepath.Rel(realPath(a.dataRoot), target)
	if err != nil {
		return err
	}
	if err := a.checkPath(Write, inLibrary); err != nil {
		return err
	}
	file, err := readSettings(target)
	if err != nil {
		return err
	}
	if err := edit(file); err != nil {
		return err
	}
	data, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(target, append(data, '\n'))
}

var errNoProject = errors.New("目前對話沒有可辨識的專案，無法設定專案偏好")

func (a *Access) checkPreference(op Operation, layer PreferenceLayer) error {
	project := a.context.Project
	switch layer {
	case LocalPreference:
		return a.Check(op, Resource{Path: LocalState})
	case GlobalPreference:
		return a.Check(op, Resource{Path: settingsFile, Scope: []string{"global"}})
	case ProjectPreference:
		if project == "" || project == None {
			return errNoProject
		}
		return a.Check(op, Resource{Path: settingsFile, Scope: []string{"project:" + project}})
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
	data, err := os.ReadFile(path)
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
