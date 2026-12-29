package memory

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"sync"
	"sync/atomic"
)

// command 是目前命令沿用的本機設定。各模組都由 readConfig 取得同一份，不需要彼此傳遞，
// 因此一個命令從頭到尾只屬於一個記憶庫，途中改接時不會以舊的授權讀寫新的記憶庫。
// shortcut: 整個行程共用一份，一個行程只執行一個命令。同一行程要並行執行命令時改為隨呼叫傳遞。
type command struct {
	sync.Mutex
	configs map[string]*snapshot // 以本機狀態目錄區分
	held    string               // HoldConfig 正持有鎖的本機狀態目錄
}

type snapshot struct {
	config map[string]json.RawMessage
	stale  bool // 取得鎖以後尚未重新讀取
}

var current atomic.Pointer[command]

// BeginCommand 讓之後讀取的本機設定都取自同一份，直到呼叫 end。沒有呼叫時每次都讀取最新的設定。
func BeginCommand() (end func()) {
	c := &command{configs: map[string]*snapshot{}}
	current.Store(c)
	return func() { current.CompareAndSwap(c, nil) }
}

// errSwitched 表示接入的記憶庫已不是命令開始時的那一個。
var errSwitched = &Restricted{"接入的記憶庫已改變，請重新執行"}

// readConfig 回傳目前命令沿用的設定。取得跨程序鎖以後重新讀取一次，才能看到等待期間的變更。
// 這時若已改接其他記憶庫，讀取仍沿用原本的一份，寫入則由 lockLibrary 與 editConfig 拒絕。
func readConfig(runtimeRoot string) (map[string]json.RawMessage, error) {
	c := current.Load()
	if c == nil {
		config, _, err := loadConfig(runtimeRoot)
		return config, err
	}
	c.Lock()
	defer c.Unlock()
	s := c.configs[filepath.Clean(runtimeRoot)]
	if s == nil || s.stale {
		config, _, err := loadConfig(runtimeRoot)
		if err != nil {
			return nil, err
		}
		if s == nil || sameKeys(s.config, config, keyDataRoot, keyMemoryEnabled) {
			s = &snapshot{config: config}
			c.configs[filepath.Clean(runtimeRoot)] = s
		}
	}
	return maps.Clone(s.config), nil
}

// keepConfig 讓目前的命令改用剛才核對或寫入的設定。
func keepConfig(runtimeRoot string, config map[string]json.RawMessage) {
	if c := current.Load(); c != nil {
		c.Lock()
		defer c.Unlock()
		c.configs[filepath.Clean(runtimeRoot)] = &snapshot{config: maps.Clone(config)}
	}
}

// expireConfig 在取得跨程序鎖後呼叫。HoldConfig 持有設定的鎖時，核對過的那一份仍是最新的，不重新讀取。
func expireConfig() {
	if c := current.Load(); c != nil {
		c.Lock()
		defer c.Unlock()
		for root, s := range c.configs {
			s.stale = root != c.held
		}
	}
}

// checkLibrary 核對 config 接入的仍是命令開始時的記憶庫，由持有鎖並即將寫入的程式呼叫。
// 其他對話調整授權不影響與對話無關的設定，因此只在 HoldConfig 內同時核對授權。
func checkLibrary(runtimeRoot string, config map[string]json.RawMessage) error {
	c := current.Load()
	if c == nil {
		return nil
	}
	c.Lock()
	defer c.Unlock()
	s := c.configs[filepath.Clean(runtimeRoot)]
	if s != nil && !sameKeys(s.config, config, keyDataRoot, keyMemoryEnabled) {
		return errSwitched
	}
	if s != nil && c.held == filepath.Clean(runtimeRoot) && !sameKeys(s.config, config, accessKeys...) {
		return errAccessChanged // 授權是在 HoldConfig 內取得的，之後的寫入須仍以它為準
	}
	return nil
}

// HoldConfig 取得 config.json 的鎖並核對記憶庫，再執行 do。期間其他 Munin 程序不能改接記憶庫或調整授權。
// 其他模組在 do 內寫入記憶庫或自己的設定時不需各自核對，do 內的 UpdateConfig 沿用同一個鎖。
func HoldConfig(runtimeRoot string, do func() error) error {
	if current.Load() == nil {
		defer BeginCommand()()
	}
	unlock, err := lockConfig(runtimeRoot)
	if err != nil {
		return err
	}
	defer unlock()
	if err := refreshConfig(runtimeRoot); err != nil {
		return err
	}
	if c := current.Load(); c != nil && c.hold(filepath.Clean(runtimeRoot)) {
		defer c.hold("")
	}
	return do()
}

func (c *command) hold(runtimeRoot string) bool {
	c.Lock()
	defer c.Unlock()
	if runtimeRoot != "" && c.held != "" {
		return false
	}
	c.held = runtimeRoot
	return true
}

// lockConfig 取得 config.json 的鎖，已由 HoldConfig 持有時沿用。
func lockConfig(runtimeRoot string) (unlock func(), err error) {
	return lockConfigBy(Lock, runtimeRoot)
}

// lockConfigBy 與 lockConfig 相同，以 lock 取得，例如不等待的 TryLock。
func lockConfigBy(lock func(string) (func(), error), runtimeRoot string) (unlock func(), err error) {
	if c := current.Load(); c != nil {
		c.Lock()
		held := c.held == filepath.Clean(runtimeRoot)
		c.Unlock()
		if held {
			return func() {}, nil
		}
	}
	release, err := lock(filepath.Join(runtimeRoot, configFile) + ".lock")
	if err != nil {
		return nil, err
	}
	lockedConfigs.Store(filepath.Clean(runtimeRoot), true)
	return func() {
		lockedConfigs.Delete(filepath.Clean(runtimeRoot))
		release()
	}, nil
}

// lockedConfigs 是這個行程正持有 config.json 鎖的本機狀態目錄。
// shortcut: 以行程為單位，與 command 相同，不分辨是哪一個 goroutine 持有。
var lockedConfigs sync.Map

// CheckConfigLocked 供改寫 config.json 或環境清單以前核對。沒有持有鎖是程式錯誤，拒絕寫入。
func CheckConfigLocked(runtimeRoot string) error {
	if _, held := lockedConfigs.Load(filepath.Clean(runtimeRoot)); !held {
		return errors.New("程式錯誤：沒有持有本機設定的鎖，未寫入")
	}
	return nil
}

// refreshConfig 在鎖內讀取最新的設定供之後沿用，已改接其他記憶庫時拒絕。
func refreshConfig(runtimeRoot string) error {
	config, _, err := loadConfig(runtimeRoot)
	if err == nil {
		err = checkLibrary(runtimeRoot, config)
	}
	if err == nil {
		keepConfig(runtimeRoot, config)
	}
	return err
}

// plain 去除縮排，重新寫入造成的縮排差異不算改變。
func plain(raw json.RawMessage) string {
	var out bytes.Buffer
	if json.Compact(&out, raw) != nil {
		return string(raw)
	}
	return out.String()
}

// sameKeys 比較兩份設定的鍵。
func sameKeys(a, b map[string]json.RawMessage, keys ...string) bool {
	for _, key := range keys {
		if plain(a[key]) != plain(b[key]) {
			return false
		}
	}
	return true
}
