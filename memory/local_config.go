package memory

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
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
	// 相對路徑會隨執行目錄改變，可能把當下的專案當成記憶庫。
	if !filepath.IsAbs(dataRoot) {
		return "", fmt.Errorf("本機設定的 %s 必須是完整路徑，目前為 %q。請修正 %s", keyDataRoot, dataRoot, filepath.Join(runtimeRoot, configFile))
	}
	return dataRoot, nil
}

// ReadConfigKey 將本機設定中的一個鍵讀入 into，沒有該鍵時不變更 into。
func ReadConfigKey(runtimeRoot, key string, into any) error {
	config, err := readConfig(runtimeRoot)
	if err != nil || config[key] == nil {
		return err
	}
	if err := json.Unmarshal(config[key], into); err != nil {
		return fmt.Errorf("本機設定的 %s 無效：%w", key, err)
	}
	return nil
}

// UpdateConfig 在跨程序鎖內改寫本機設定，update 只改自己的鍵，其他模組的鍵會保留。
func UpdateConfig(runtimeRoot string, update func(config map[string]json.RawMessage) error) error {
	path := filepath.Join(runtimeRoot, configFile)
	unlock, err := Lock(path + ".lock")
	if err != nil {
		return err
	}
	defer unlock()
	config, err := readConfig(runtimeRoot)
	if err != nil {
		return err
	}
	before := maps.Clone(config)
	if err := update(config); err != nil {
		return err
	}
	if maps.EqualFunc(before, config, func(a, b json.RawMessage) bool { return string(a) == string(b) }) {
		return nil
	}
	data, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(path, append(data, '\n'))
}

// connect 記錄記憶庫位置並啟用 Memory，保留其他模組的設定。
func connect(runtimeRoot, dataRoot string) error {
	return UpdateConfig(runtimeRoot, func(config map[string]json.RawMessage) error {
		location, err := json.Marshal(dataRoot)
		config[keyDataRoot] = location
		config[keyMemoryEnabled] = json.RawMessage("true")
		return err
	})
}

// LocateDataRoot 依 Init 的歸屬規則決定記憶庫位置，不變更任何資料。
func LocateDataRoot(o InitOptions) (string, error) {
	root, _, err := chooseDataRoot(o)
	return root, err
}

// AttachDataRoot 記錄記憶庫位置，不啟用 Memory，也不建立記憶根文件。
func AttachDataRoot(runtimeRoot, dataRoot string) error {
	return UpdateConfig(runtimeRoot, func(config map[string]json.RawMessage) error {
		location, err := json.Marshal(dataRoot)
		config[keyDataRoot] = location
		return err
	})
}

// BeforeWrite 在寫入或移除（remove）檔案以前呼叫。只供測試模擬磁碟不能寫入，正式執行時不改變。
var BeforeWrite = func(path string, remove bool) error { return nil }

// removeFile 移除檔案，原本就沒有時不算失敗。
func removeFile(path string) error {
	if err := BeforeWrite(path, true); err != nil {
		return err
	}
	if err := os.Remove(path); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// WriteFileAtomic 先寫暫存檔再更名，中斷時保留原檔案。
func WriteFileAtomic(path string, data []byte) error {
	if err := BeforeWrite(path, false); err != nil {
		return err
	}
	temp, err := writeTemp(path, data)
	if err != nil {
		return err
	}
	defer os.Remove(temp)
	return os.Rename(temp, path)
}

// writeTemp 在 path 所在的目錄寫好暫存檔，由呼叫端更名或移除。失敗時不留下檔案。
func writeTemp(path string, data []byte) (string, error) {
	temp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*")
	if err != nil {
		return "", err
	}
	_, err = temp.Write(data)
	if err := errors.Join(err, temp.Close()); err != nil {
		os.Remove(temp.Name())
		return "", err
	}
	return temp.Name(), nil
}
