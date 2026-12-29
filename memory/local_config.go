package memory

import (
	"bytes"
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

// readConfigFile 讀取本機設定的檔案。只供測試模擬兩次讀取之間內容改變：設定不讀取具名管道，不能再用管道模擬。正式執行時不改變。
var readConfigFile = readRegular

// loadConfig 讀取目前的本機設定，raw 是檔案內容，檔案不存在時為 nil。一般讀取用 readConfig。
func loadConfig(runtimeRoot string) (config map[string]json.RawMessage, raw []byte, err error) {
	path := filepath.Join(runtimeRoot, configFile)
	data, err := readConfigFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]json.RawMessage{}, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if err := json.Unmarshal(data, &config); err != nil || config == nil {
		return nil, nil, fmt.Errorf("本機設定 %s 無法解析，未變更：%v", path, err)
	}
	return config, data, nil
}

// ConnectedDataRoot 回傳本機已接入的記憶庫位置，尚未接入時為空字串。
func ConnectedDataRoot(runtimeRoot string) (string, error) {
	config, err := readConfig(runtimeRoot)
	if err != nil {
		return "", err
	}
	return dataRootIn(runtimeRoot, config)
}

func dataRootIn(runtimeRoot string, config map[string]json.RawMessage) (string, error) {
	if config[keyDataRoot] == nil {
		return "", nil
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
	if err != nil {
		return err
	}
	return configKeyIn(config, key, into)
}

func configKeyIn(config map[string]json.RawMessage, key string, into any) error {
	if config[key] == nil {
		return nil
	}
	if err := json.Unmarshal(config[key], into); err != nil {
		return fmt.Errorf("本機設定的 %s 無效：%w", key, err)
	}
	return nil
}

// UpdateConfig 在跨程序鎖內改寫本機設定，update 只改自己的鍵，其他模組的鍵會保留。
// 接入的記憶庫已不是命令開始時的那一個時，不呼叫 update 也不寫入。
func UpdateConfig(runtimeRoot string, update func(config map[string]json.RawMessage) error) error {
	unlock, err := lockConfig(runtimeRoot)
	if err != nil {
		return err
	}
	defer unlock()
	return editConfig(runtimeRoot, update)
}

// RestoreConfig 供寫入之後的步驟失敗時還原，restore 只改回仍是自己寫入的值。
// 期間授權被調整時仍須還原，因此不核對授權。已改接其他記憶庫時與 UpdateConfig 相同，不寫入。
func RestoreConfig(runtimeRoot string, restore func(config map[string]json.RawMessage) error) error {
	unlock, err := lockConfig(runtimeRoot)
	if err != nil {
		return err
	}
	defer unlock()
	mine, err := readConfig(runtimeRoot)
	if err != nil {
		return err
	}
	config, _, err := loadConfig(runtimeRoot)
	if err != nil {
		return err
	}
	if sameKeys(mine, config, keyDataRoot, keyMemoryEnabled) {
		keepConfig(runtimeRoot, config)
	}
	return editConfig(runtimeRoot, restore)
}

// editConfig 與 UpdateConfig 相同，呼叫端須持有 lockConfig 的鎖。
func editConfig(runtimeRoot string, update func(config map[string]json.RawMessage) error) error {
	if err := CheckConfigLocked(runtimeRoot); err != nil {
		return err
	}
	config, raw, err := loadConfig(runtimeRoot)
	if err != nil {
		return err
	}
	if err := checkLibrary(runtimeRoot, config); err != nil {
		return err
	}
	before := maps.Clone(config)
	if err := update(config); err != nil {
		return err
	}
	if maps.EqualFunc(before, config, func(a, b json.RawMessage) bool { return string(a) == string(b) }) {
		keepConfig(runtimeRoot, config)
		return nil
	}
	data, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return err
	}
	// 使用者或其他程式可以不經過鎖改寫這個檔案，寫入以前再核對一次，不以舊內容覆寫。
	// 核對與更名之間仍有極短的窗口，保證的範圍見 docs/environment-format.md。
	if _, latest, err := loadConfig(runtimeRoot); err != nil {
		return err
	} else if !bytes.Equal(latest, raw) {
		return &Restricted{"本機設定在處理期間已被改寫，未變更，請重新執行"}
	}
	if err := WriteFileAtomic(filepath.Join(runtimeRoot, configFile), append(data, '\n')); err != nil {
		return err
	}
	keepConfig(runtimeRoot, config)
	return nil
}

// connect 記錄記憶庫位置並啟用 Memory，保留其他模組的設定。呼叫端須持有 lockConfig 的鎖。
func connect(runtimeRoot, dataRoot string) error {
	return editConfig(runtimeRoot, func(config map[string]json.RawMessage) error {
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
