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
	configFile         = "config.json"
	keyDataRoot        = "data_root"
	keyMemoryEnabled   = "memory_enabled"
	keyAccessLimits    = "access_limits"
	keyEphemeralAccess = "ephemeral_access"
	keyEphemeralDirs   = "ephemeral_dirs"
)

func readConfig(runtimeRoot string) (map[string]json.RawMessage, error) {
	return readJSON(filepath.Join(runtimeRoot, configFile))
}

func readJSON(path string) (map[string]json.RawMessage, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]json.RawMessage{}, nil
	}
	if err != nil {
		return nil, err
	}
	var content map[string]json.RawMessage
	if err := json.Unmarshal(data, &content); err != nil || content == nil {
		return nil, fmt.Errorf("設定 %s 無法解析，未變更：%v", path, err)
	}
	return content, nil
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
	config[keyDataRoot] = location
	config[keyMemoryEnabled] = json.RawMessage("true")
	return writeJSON(filepath.Join(runtimeRoot, configFile), config)
}

// writeJSON 先寫暫存檔再更名，中斷時保留原內容。
func writeJSON(path string, content map[string]json.RawMessage) error {
	data, err := json.MarshalIndent(content, "", "  ")
	if err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	_, err = temp.Write(append(data, '\n'))
	if err := errors.Join(err, temp.Close()); err != nil {
		return err
	}
	return os.Rename(temp.Name(), path)
}
