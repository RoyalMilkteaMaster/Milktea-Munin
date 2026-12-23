package memory

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// 本機設定 config.json 由各模組共用，各自使用自己的鍵。
const (
	configFile       = "config.json"
	keyDataRoot      = "data_root"
	keyMemoryEnabled = "memory_enabled"
)

func readConfig(runtimeRoot string) (map[string]json.RawMessage, error) {
	path := filepath.Join(runtimeRoot, configFile)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]json.RawMessage{}, nil
	}
	if err != nil {
		return nil, err
	}
	var config map[string]json.RawMessage
	if err := json.Unmarshal(data, &config); err != nil || config == nil {
		return nil, fmt.Errorf("本機設定 %s 無法解析，未變更：%v", path, err)
	}
	return config, nil
}

// ConnectedDataRoot 回傳本機已接入的記憶庫位置，尚未接入時為空字串。
func ConnectedDataRoot(runtimeRoot string) (string, error) {
	config, err := readConfig(runtimeRoot)
	if err != nil || config[keyDataRoot] == nil {
		return "", err
	}
	var dataRoot string
	if err := json.Unmarshal(config[keyDataRoot], &dataRoot); err != nil {
		return "", fmt.Errorf("本機設定的 %s 無效：%w", keyDataRoot, err)
	}
	return dataRoot, nil
}

// connect 記錄記憶庫位置並啟用 Memory，保留其他模組的設定。
func connect(runtimeRoot, dataRoot string) error {
	config, err := readConfig(runtimeRoot)
	if err != nil {
		return err
	}
	location, err := json.Marshal(dataRoot)
	if err != nil {
		return err
	}
	if string(config[keyDataRoot]) == string(location) && string(config[keyMemoryEnabled]) == "true" {
		return nil
	}
	return SaveLocalSettings(runtimeRoot, map[string]any{keyDataRoot: dataRoot, keyMemoryEnabled: true})
}

// LocateDataRoot 依 Init 的歸屬規則決定記憶庫位置，不變更任何資料。
func LocateDataRoot(o InitOptions) (string, error) {
	root, _, err := chooseDataRoot(o)
	return root, err
}

// AttachDataRoot 記錄記憶庫位置，不啟用 Memory，也不建立記憶根文件。
func AttachDataRoot(runtimeRoot, dataRoot string) error {
	connected, err := ConnectedDataRoot(runtimeRoot)
	if err != nil || connected == dataRoot {
		return err
	}
	return SaveLocalSettings(runtimeRoot, map[string]any{keyDataRoot: dataRoot})
}

// LocalSetting 把 config.json 中指定的鍵讀入 value，沒有該鍵時不變更 value。
func LocalSetting(runtimeRoot, key string, value any) error {
	config, err := readConfig(runtimeRoot)
	if err != nil || config[key] == nil {
		return err
	}
	if err := json.Unmarshal(config[key], value); err != nil {
		return fmt.Errorf("本機設定的 %s 無效：%w", key, err)
	}
	return nil
}

// SaveLocalSettings 更新 config.json 中指定的鍵，保留其他模組的設定。
func SaveLocalSettings(runtimeRoot string, values map[string]any) error {
	config, err := readConfig(runtimeRoot)
	if err != nil {
		return err
	}
	for key, value := range values {
		if config[key], err = json.Marshal(value); err != nil {
			return err
		}
	}
	data, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return err
	}
	// 先寫暫存檔再更名，中斷時保留原設定。
	temp, err := os.CreateTemp(runtimeRoot, configFile+".*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	_, err = temp.Write(append(data, '\n'))
	if err := errors.Join(err, temp.Close()); err != nil {
		return err
	}
	return os.Rename(temp.Name(), filepath.Join(runtimeRoot, configFile))
}
