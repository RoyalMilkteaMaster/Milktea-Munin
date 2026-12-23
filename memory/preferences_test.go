package memory_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"milktea-munin/memory"
)

func wantPreference(t *testing.T, a *memory.Access, value string, layer memory.PreferenceLayer) {
	t.Helper()
	got, from, err := a.Preference("density", "minimal")
	if err != nil || got != value || from != layer {
		t.Errorf("偏好為 %q（%s，%v），預期 %q（%s）", got, from, err, value, layer)
	}
}

func setPreference(t *testing.T, a *memory.Access, layer memory.PreferenceLayer, value string) {
	t.Helper()
	if err := a.SetPreference(layer, "density", value); err != nil {
		t.Fatal(err)
	}
}

func TestPreferencePrecedence(t *testing.T) {
	root, data := library(t)
	inA, inB := open(t, root, work), open(t, root, personal)
	wantPreference(t, inA, "minimal", memory.ProductDefault)
	setPreference(t, inA, memory.GlobalPreference, "balanced")
	wantPreference(t, inA, "balanced", memory.GlobalPreference)
	setPreference(t, inA, memory.LocalPreference, "full")
	wantPreference(t, inA, "full", memory.LocalPreference)
	setPreference(t, inA, memory.ProjectPreference, "minimal")
	wantPreference(t, inA, "minimal", memory.ProjectPreference)
	wantPreference(t, inB, "full", memory.LocalPreference)

	// 清除較局部的值後回到下一層，順序與設定先後無關。
	setPreference(t, inA, memory.ProjectPreference, "")
	wantPreference(t, inA, "full", memory.LocalPreference)
	setPreference(t, inA, memory.LocalPreference, "")
	wantPreference(t, inA, "balanced", memory.GlobalPreference)

	// 另一台設備連接同一份記憶庫時，只帶走全域與專案層。
	setPreference(t, inA, memory.LocalPreference, "full")
	setPreference(t, inB, memory.ProjectPreference, "minimal")
	otherHome := t.TempDir()
	other := filepath.Join(otherHome, ".munin")
	if _, err := memory.Init(memory.InitOptions{Home: otherHome, RuntimeRoot: other, DataRoot: data, Confirmed: true}); err != nil {
		t.Fatal(err)
	}
	wantPreference(t, open(t, other, work), "balanced", memory.GlobalPreference)
	wantPreference(t, open(t, other, personal), "minimal", memory.ProjectPreference)
}

func TestPreferencesCannotWidenAccess(t *testing.T) {
	root, _ := library(t)
	a := open(t, root, work)
	for _, key := range []string{"access_limits", "ephemeral_access", "project:p-a", "account:codex/work"} {
		for _, layer := range []memory.PreferenceLayer{memory.ProjectPreference, memory.LocalPreference, memory.GlobalPreference} {
			if err := a.SetPreference(layer, key, "read-write"); err != nil {
				t.Fatal(err)
			}
		}
	}
	configure(t, root, limit("project:p-a", memory.ReadOnly))
	setPreference(t, open(t, root, personal), memory.GlobalPreference, "balanced")

	a = open(t, root, work)
	want(t, a, shared, true, false, false)
	wantPreference(t, a, "balanced", memory.GlobalPreference)
	var restricted *memory.Restricted
	for _, layer := range []memory.PreferenceLayer{memory.ProjectPreference, memory.GlobalPreference} {
		if err := a.SetPreference(layer, "density", "full"); !errors.As(err, &restricted) {
			t.Errorf("唯讀範圍不應改寫記憶庫中的偏好：%v", err)
		}
	}
	chat := personal
	chat.Ephemeral = "1"
	want(t, open(t, root, chat), shared, true, false, false)

	configure(t, root, limit("project:p-a", memory.Isolated))
	wantPreference(t, open(t, root, work), "minimal", memory.ProductDefault)
}

func TestInvalidPreferencesAreNotOverwritten(t *testing.T) {
	root, data := library(t)
	a := open(t, root, work)
	path := filepath.Join(data, "settings.json")
	for _, content := range []string{`{壞掉`, `{"preferences": ["x"]}`} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := a.Preference("density", "minimal"); err == nil {
			t.Errorf("應回報無效的設定：%s", content)
		}
		if err := a.SetPreference(memory.GlobalPreference, "density", "full"); err == nil {
			t.Errorf("不應覆寫無效的設定：%s", content)
		}
		if got, _ := os.ReadFile(path); string(got) != content {
			t.Errorf("設定被改寫為 %s", got)
		}
	}

	if err := os.WriteFile(path, []byte(`{"other": 12345678901234567890}`), 0o600); err != nil {
		t.Fatal(err)
	}
	setPreference(t, a, memory.GlobalPreference, "full")
	if got, _ := os.ReadFile(path); !strings.Contains(string(got), "12345678901234567890") {
		t.Errorf("其他設定遺失：%s", got)
	}
	noProject := work
	noProject.Project = memory.None
	if err := open(t, root, noProject).SetPreference(memory.ProjectPreference, "density", "full"); err == nil {
		t.Error("沒有專案時不應保存專案偏好")
	}
	if err := a.SetPreference(memory.ProductDefault, "density", "full"); err == nil {
		t.Error("產品預設不可改寫")
	}
}

func TestLocalPreferenceWithoutLibrary(t *testing.T) {
	a := open(t, filepath.Join(t.TempDir(), ".munin"), work)
	setPreference(t, a, memory.LocalPreference, "full")
	wantPreference(t, a, "full", memory.LocalPreference)
	want(t, a, shared, false, false, false)
	if err := a.SetPreference(memory.GlobalPreference, "density", "full"); err == nil {
		t.Error("尚未接入記憶庫時不應保存全域偏好")
	}
}

// 修改偏好時不能把 private/ 中的內容複製到可同步的位置。
func TestPreferencesFollowLinkedFile(t *testing.T) {
	root, data := library(t)
	target := filepath.Join(data, "private", "prefs.json")
	if err := os.Mkdir(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte(`{"preferences": {"key": "local-only"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(data, "settings.json")
	symlink(t, filepath.Join("private", "prefs.json"), link)

	a := open(t, root, work)
	setPreference(t, a, memory.GlobalPreference, "full")
	wantPreference(t, a, "full", memory.GlobalPreference)
	if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Errorf("連結被一般檔案取代：%v", err)
	}
	if a.Check(memory.Sync, memory.Resource{Path: "settings.json"}) == nil {
		t.Error("偏好檔實際位於 private/，不應可同步")
	}
	if got, _ := os.ReadFile(target); !strings.Contains(string(got), "local-only") || !strings.Contains(string(got), "full") {
		t.Errorf("實際位置的內容不正確：%s", got)
	}
}

func TestRestrictedChatCannotChangeLocalPreferences(t *testing.T) {
	root, _ := library(t)
	setPreference(t, open(t, root, work), memory.LocalPreference, "balanced")
	for _, level := range []memory.Level{memory.ReadOnly, memory.Isolated} {
		configure(t, root, limit("account:claude/personal", level))
		var restricted *memory.Restricted
		if err := open(t, root, personal).SetPreference(memory.LocalPreference, "density", "full"); !errors.As(err, &restricted) {
			t.Errorf("%s 對話改寫了本機偏好：%v", level, err)
		}
	}
	wantPreference(t, open(t, root, work), "balanced", memory.LocalPreference)
	wantPreference(t, open(t, root, personal), "minimal", memory.ProductDefault)
}

func TestConcurrentPreferencesAreKept(t *testing.T) {
	root, _ := library(t)
	a := open(t, root, work)
	layers := []memory.PreferenceLayer{memory.ProjectPreference, memory.LocalPreference, memory.GlobalPreference}
	var wait sync.WaitGroup
	for i := range 30 {
		wait.Go(func() {
			if err := a.SetPreference(layers[i%3], fmt.Sprint("key", i), "x"); err != nil {
				t.Error(err)
			}
		})
	}
	wait.Wait()
	for i := range 30 {
		if _, layer, err := a.Preference(fmt.Sprint("key", i), ""); err != nil || layer != layers[i%3] {
			t.Errorf("key%d 遺失：%s，%v", i, layer, err)
		}
	}
}

// 等待鎖的期間位置、授權或記憶庫可能改變，取得鎖後要以當下狀態重新核對。
func TestPreferenceIsRecheckedAfterWaiting(t *testing.T) {
	// 鎖由測試持有，直接改檔模擬前一個持有者的寫入。
	rewrite := func(t *testing.T, root, key string, value any) {
		t.Helper()
		path := filepath.Join(root, "config.json")
		data, err := os.ReadFile(path)
		config := map[string]any{}
		if err := errors.Join(err, json.Unmarshal(data, &config)); err != nil {
			t.Fatal(err)
		}
		config[key] = value
		data, _ = json.Marshal(config)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	switched := func(t *testing.T, root, _, _ string) { rewrite(t, root, "data_root", t.TempDir()) }
	limited := func(t *testing.T, root, _, _ string) {
		rewrite(t, root, "access_limits", map[string]string{"project:p-a": "read-only"})
	}
	for _, c := range []struct {
		name   string
		layer  memory.PreferenceLayer
		change func(t *testing.T, root, data, outside string)
	}{
		{"連結改指庫外", memory.GlobalPreference, func(t *testing.T, _, data, outside string) {
			symlink(t, outside, filepath.Join(data, "settings.json"))
		}},
		{"共用偏好的授權收緊", memory.ProjectPreference, limited},
		{"本機偏好的授權收緊", memory.LocalPreference, limited},
		{"全域偏好的記憶庫切換", memory.GlobalPreference, switched},
		{"專案偏好的記憶庫切換", memory.ProjectPreference, switched},
	} {
		t.Run(c.name, func(t *testing.T) {
			root, data := library(t)
			outside := filepath.Join(t.TempDir(), "other.json")
			if err := os.WriteFile(outside, []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
			a := open(t, root, work)
			unlock, err := memory.Lock(filepath.Join(root, "config.json.lock"))
			if err != nil {
				t.Fatal(err)
			}
			result := make(chan error, 1)
			go func() { result <- a.SetPreference(c.layer, "density", "full") }()
			time.Sleep(100 * time.Millisecond) // 讓寫入先通過初次核對並開始等待
			c.change(t, root, data, outside)
			unlock()
			var restricted *memory.Restricted
			if err := <-result; !errors.As(err, &restricted) {
				t.Errorf("應以取得鎖後的狀態拒絕：%v", err)
			}
			if got, _ := os.ReadFile(outside); string(got) != "{}" {
				t.Errorf("庫外檔案被改寫：%s", got)
			}
			for _, path := range []string{filepath.Join(root, "config.json"), filepath.Join(data, "settings.json")} {
				if got, _ := os.ReadFile(path); strings.Contains(string(got), "full") {
					t.Errorf("%s 被改寫：%s", path, got)
				}
			}
		})
	}
}

// 切換記憶庫完成後，先前取得的授權不能再寫入舊庫，也不能誤寫新庫。
func TestPreferenceNeverReachesDisconnectedLibrary(t *testing.T) {
	refused := 0
	for i := range 60 {
		root, dataA := library(t)
		home := filepath.Dir(root)
		dataB := filepath.Join(home, "other")
		if err := os.Mkdir(dataB, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dataB, "MEMORY.md"), []byte("合成索引\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		a := open(t, root, work)
		layer := []memory.PreferenceLayer{memory.GlobalPreference, memory.ProjectPreference}[i%2]
		// 錯開兩者的起點，讓切換落在寫入流程的不同階段。
		offset := time.Duration(i-30) * 20 * time.Microsecond
		result := make(chan error, 1)
		go func() {
			time.Sleep(offset)
			result <- a.SetPreference(layer, "density", "full")
		}()
		time.Sleep(-offset)
		if _, err := memory.Init(memory.InitOptions{Home: home, RuntimeRoot: root, DataRoot: dataB, Confirmed: true}); err != nil {
			t.Fatal(err)
		}
		before, _ := os.ReadFile(filepath.Join(dataA, "settings.json"))
		err := <-result
		after, _ := os.ReadFile(filepath.Join(dataA, "settings.json"))
		if string(before) != string(after) {
			t.Errorf("第 %d 次：切換完成後舊庫仍被改寫（%v）", i, err)
		}
		if saved := len(after) > 0; saved != (err == nil) {
			t.Errorf("第 %d 次：回報 %v，但舊庫已寫入=%v", i, err, saved)
		}
		if _, statErr := os.Stat(filepath.Join(dataB, "settings.json")); statErr == nil {
			t.Errorf("第 %d 次：寫入了未經核對的新庫", i)
		}
		var restricted *memory.Restricted
		if errors.As(err, &restricted) {
			refused++
		} else if err != nil {
			t.Errorf("第 %d 次：非預期錯誤 %v", i, err)
		}
	}
	t.Logf("60 次中有 %d 次因記憶庫已切換而拒絕", refused)
}
