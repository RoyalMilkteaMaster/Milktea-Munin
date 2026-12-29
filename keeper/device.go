package keeper

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"

	"milktea-munin/environment"
	"milktea-munin/memory"
)

// Device 識別這個執行環境。Windows 與 WSL 各有自己的 Runtime Root，視為兩台設備。
type Device struct {
	ID   string `json:"id"`   // 隨機產生，不含主機資訊
	Name string `json:"name"` // 供本人辨認，只留在本機
}

const (
	deviceFile  = "device.json"
	managerFile = "keeper.json"
	applyLock   = "apply.lock"
	enabledDir  = "keeper-devices" // 各設備自己的啟用紀錄，分檔才不會產生同步衝突
)

var deviceIDPattern = regexp.MustCompile("^" + environment.KeeperDeviceID + "$")

func init() {
	strict := func(data []byte, into any) error {
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		return decoder.Decode(into)
	}
	memory.RegisterPortable(managerFile, func(data []byte) error {
		var file struct {
			Manager string `json:"manager"`
		}
		if err := strict(data, &file); err != nil {
			return err
		}
		if !deviceIDPattern.MatchString(file.Manager) {
			return errors.New("管理電腦識別無效")
		}
		return nil
	})
	memory.RegisterPortable(enabledDir, func(data []byte) error {
		var s Settings
		if err := strict(data, &s); err != nil {
			return err
		}
		if s.Scheduler+s.Workspace+s.AgentPath != "" {
			return errors.New("排程、工作區與 AI 路徑只適用一台電腦")
		}
		return s.validate()
	})
}

// LocalDevice 讀取設備識別，尚未建立時產生。
func LocalDevice(runtimeRoot string) (Device, error) {
	path := filepath.Join(runtimeRoot, deviceFile)
	// 已建立時不取鎖，唯讀環境中的 AI 也能查詢狀態。
	if device, err := readDevice(path); !errors.Is(err, fs.ErrNotExist) {
		return device, err
	}
	unlock, err := memory.Lock(path + ".lock")
	if err != nil {
		return Device{}, err
	}
	defer unlock()
	device, err := readDevice(path) // 等待期間可能已由另一個程序建立
	if !errors.Is(err, fs.ErrNotExist) {
		return device, err
	}
	random := make([]byte, 8)
	rand.Read(random)
	device.ID = "d-" + hex.EncodeToString(random)
	device.Name, _ = os.Hostname()
	data, err := json.MarshalIndent(device, "", "  ")
	if err != nil {
		return Device{}, err
	}
	return device, memory.WriteFileAtomic(path, append(data, '\n'))
}

func readDevice(path string) (device Device, err error) {
	data, err := memory.ReadRegular(path)
	if err != nil {
		return Device{}, err
	}
	if err := json.Unmarshal(data, &device); err != nil || !deviceIDPattern.MatchString(device.ID) {
		return Device{}, fmt.Errorf("設備識別 %s 無效，未變更", path)
	}
	return device, nil
}

// manager 回傳記憶庫指定的管理電腦識別，尚未指定時為空字串。
// 指定結果放在記憶庫，所有接入同一份庫的設備才會看到同一台。
func manager(dataRoot string) (string, error) {
	path := filepath.Join(dataRoot, managerFile)
	data, err := memory.ReadRegular(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var file struct {
		Manager string `json:"manager"`
	}
	if err := json.Unmarshal(data, &file); err != nil || !deviceIDPattern.MatchString(file.Manager) {
		return "", fmt.Errorf("%s 無效，可能有未處理的同步衝突", path)
	}
	return file.Manager, nil
}

// SetManager 指定這台為管理電腦。取代其他設備前，呼叫端須先取得使用者確認。
func (k *Keeper) SetManager() error {
	dataRoot, enabled, err := k.library()
	if err != nil {
		return err
	}
	if !enabled {
		return errors.New("尚未啟用 Memory，沒有需要管理電腦處理的共用整理")
	}
	device, err := LocalDevice(k.RuntimeRoot)
	if err != nil {
		return err
	}
	// 讀不懂時可能是同步衝突，不覆寫，由使用者先處理該檔案。
	if current, err := manager(dataRoot); err != nil || current == device.ID {
		return err
	}
	return memory.WriteFileAtomic(filepath.Join(dataRoot, managerFile), []byte("{\"manager\": \""+device.ID+"\"}\n"))
}

// SyncRecord 依目前設定補寫或移除記憶庫中的啟用紀錄，用於當時未能更新的情況，例如記憶庫離線。
// 必須持有 Apply 的鎖並在鎖內重讀設定，否則停用前開始的喚醒會寫回舊狀態。
func (k *Keeper) SyncRecord() error {
	device, err := readDevice(filepath.Join(k.RuntimeRoot, deviceFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil // 從未使用 Keeper
	}
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(k.RuntimeRoot, stateDir), 0o700); err != nil {
		return err
	}
	unlock, err := memory.TryLock(k.statePath(applyLock))
	if errors.Is(err, memory.ErrLocked) {
		return nil // 另一個程序正在套用設定，會自行更新紀錄
	}
	if err != nil {
		return err
	}
	defer unlock()
	settings, err := k.Settings()
	if err != nil {
		return err
	}
	return k.recordEnabled(device.ID, settings)
}

// recordEnabled 在記憶庫記下這台設備啟用 Keeper 時可攜的設定，停用時移除，供換機時判斷是否接回。
// 內容相同時不寫入。尚未接入記憶庫時沒有可攜的位置，接入後由 SyncRecord 補上。
// 呼叫端須持有 Apply 的鎖，s 須為目前設定。
func (k *Keeper) recordEnabled(id string, s Settings) error {
	dataRoot, err := memory.ConnectedDataRoot(k.RuntimeRoot)
	if err != nil || dataRoot == "" {
		return err
	}
	// 記憶庫不存在時（例如尚未掛載）必須失敗，不可另建一份，也不可當成紀錄已移除。
	if _, err := os.Stat(dataRoot); err != nil {
		return err
	}
	path := filepath.Join(dataRoot, enabledDir, id+".json")
	if !s.Enabled {
		if err := os.Remove(path); !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	s.Scheduler, s.Workspace, s.AgentPath = "", "", "" // 只適用這台電腦
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if current, err := memory.ReadRegular(path); err == nil && bytes.Equal(current, data) {
		return nil
	}
	if err := os.Mkdir(filepath.Dir(path), 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return memory.WriteFileAtomic(path, data)
}

// EnabledElsewhere 回傳記憶庫中已啟用 Keeper 的設備所用的設定，沒有時為 nil。多台時優先採用管理電腦。
func EnabledElsewhere(dataRoot string) (*Settings, error) {
	paths, err := filepath.Glob(filepath.Join(dataRoot, enabledDir, "d-*.json"))
	if err != nil || len(paths) == 0 {
		return nil, err
	}
	path := paths[0]
	if id, err := manager(dataRoot); err == nil && slices.Contains(paths, filepath.Join(dataRoot, enabledDir, id+".json")) {
		path = filepath.Join(dataRoot, enabledDir, id+".json")
	}
	data, err := memory.ReadRegular(path)
	if err != nil {
		return nil, err
	}
	var s Settings
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("%s 無效，可能有未處理的同步衝突", path)
	}
	s.Scheduler, s.Workspace, s.AgentPath = "", "", ""
	return &s, s.validate()
}

// library 回傳記憶庫位置，以及是否已啟用 Memory。
func (k *Keeper) library() (dataRoot string, memoryEnabled bool, err error) {
	if dataRoot, err = memory.ConnectedDataRoot(k.RuntimeRoot); err != nil {
		return "", false, err
	}
	err = memory.ReadConfigKey(k.RuntimeRoot, "memory_enabled", &memoryEnabled)
	return dataRoot, memoryEnabled && dataRoot != "", err
}
