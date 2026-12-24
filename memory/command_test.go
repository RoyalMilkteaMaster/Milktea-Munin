package memory_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"milktea-munin/memory"
)

// 一個命令沿用同一份設定：同一個記憶庫的變更在取得鎖後看得到，改接其他記憶庫時只能讀取原本的一份，不能寫入。
func TestCommandKeepsOneConfig(t *testing.T) {
	root, library := t.TempDir(), t.TempDir()
	config := filepath.Join(root, "config.json")
	put := func(text string) {
		t.Helper()
		if err := os.WriteFile(config, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	value := func() (v string) {
		t.Helper()
		if err := memory.ReadConfigKey(root, "sample", &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	set := func(config map[string]json.RawMessage) error {
		config["sample"] = json.RawMessage(`"written"`)
		return nil
	}

	first := `{"data_root":"` + filepath.ToSlash(library) + `","memory_enabled":true,"sample":`
	put(first + `"1"}`)
	defer memory.BeginCommand()()
	if value() != "1" {
		t.Fatal("沒有讀到開始時的設定")
	}
	put(first + `"2"}`)
	if value() != "1" {
		t.Error("沒有取得鎖，卻讀到之後的設定")
	}
	unlock, err := memory.Lock(filepath.Join(root, "other.lock"))
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	if value() != "2" {
		t.Error("取得鎖後仍是等待以前的設定")
	}

	// 持有鎖時其他程序不能改寫設定，do 內的 UpdateConfig 不會等待自己。
	if err := memory.HoldConfig(root, func() error {
		if _, err := memory.TryLock(config + ".lock"); !errors.Is(err, memory.ErrLocked) {
			t.Errorf("沒有持有設定的鎖：%v", err)
		}
		return memory.UpdateConfig(root, set)
	}); err != nil || value() != "written" {
		t.Fatalf("%v，讀到 %q", err, value())
	}

	const other = `{"data_root":"/b","sample":"3"}`
	put(other)
	if unlock, err = memory.Lock(filepath.Join(root, "other.lock")); err != nil {
		t.Fatal(err)
	}
	unlock()
	if value() != "written" {
		t.Error("改接後讀到另一個記憶庫的設定")
	}
	var restricted *memory.Restricted
	if err := memory.UpdateConfig(root, set); !errors.As(err, &restricted) {
		t.Errorf("UpdateConfig 應拒絕：%v", err)
	}
	if err := memory.HoldConfig(root, func() error { t.Error("改接後仍執行"); return nil }); !errors.As(err, &restricted) {
		t.Errorf("HoldConfig 應拒絕：%v", err)
	}
	if err := memory.SaveEntry(root, filepath.Join(library, "x.md"), "", memory.Entry{}); !errors.As(err, &restricted) {
		t.Errorf("SaveEntry 取得寫入鎖後應拒絕：%v", err)
	}
	if data, _ := os.ReadFile(config); string(data) != other {
		t.Errorf("改接後的設定被改寫：%s", data)
	}
}
