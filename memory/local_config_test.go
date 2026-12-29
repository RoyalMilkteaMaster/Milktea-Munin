package memory

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// 多個模組同時改寫設定時，每次變更都要保留。
func TestConcurrentConfigUpdatesAreKept(t *testing.T) {
	root := t.TempDir()
	var wait sync.WaitGroup
	for i := range 20 {
		wait.Go(func() {
			if err := UpdateConfig(root, func(config map[string]json.RawMessage) error {
				config["module"+strconv.Itoa(i)] = json.RawMessage("true")
				return nil
			}); err != nil {
				t.Error(err)
			}
		})
	}
	wait.Wait()
	for i := range 20 {
		saved := false
		if err := ReadConfigKey(root, "module"+strconv.Itoa(i), &saved); err != nil || !saved {
			t.Errorf("module%d 的設定遺失：%v", i, err)
		}
	}
}

func TestTryLockReportsHolder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	unlock, err := TryLock(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := TryLock(path); !errors.Is(err, ErrLocked) {
		t.Errorf("鎖被持有時得到 %v", err)
	}
	unlock()
	if unlock, err = TryLock(path); err != nil {
		t.Fatal(err)
	}
	unlock()
}

// 每一次改寫 config.json 都經過 editConfig，沒有持有鎖時拒絕，不論是不是在命令內。
func TestEditConfigNeedsLock(t *testing.T) {
	root := t.TempDir()
	edit := func() error { return connect(root, filepath.Join(root, "記憶庫")) }
	if err := edit(); err == nil || !strings.Contains(err.Error(), "沒有持有本機設定的鎖") {
		t.Errorf("應拒絕：%v", err)
	}
	if _, raw, err := loadConfig(root); raw != nil || err != nil {
		t.Errorf("拒絕時不應寫入：%q %v", raw, err)
	}
	unlock, err := lockConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := edit(); err != nil {
		t.Error(err)
	}
	unlock()
	if err := edit(); err == nil {
		t.Error("放開鎖以後應拒絕")
	}
}
