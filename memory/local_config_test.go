package memory

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strconv"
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
