package environment

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"milktea-munin/memory"
	"milktea-munin/tests/hosttrap"
)

// 寫完第一份清單、第二份失敗以前，使用者或其他程式可以不經過鎖改寫檔案。還原只處理仍是這次寫入的內容。
func TestRestoreKeepsOtherChanges(t *testing.T) {
	const old, other = "version: 1\nitems: []\n", "version: 1\nitems:\n  - id: npm:user\n    category: required\n"
	const refused = "未能還原，檔案已被其他修改"
	type state struct{ dataRoot, mode, limits, common string } // 空字串表示沒有
	for name, test := range map[string]struct {
		common string                                     // 原本的共用清單
		change func(common string, config map[string]any) // 途中的其他修改
		want   state                                      // dataRoot 以目錄名稱表示
		report string                                     // 空字串表示全部還原
	}{
		"沒有其他修改":   {old, func(string, map[string]any) {}, state{"甲", "single", "", old}, ""},
		"原本沒有檔案":   {"", func(string, map[string]any) {}, state{"甲", "single", "", ""}, ""},
		"改寫原有的清單":  {old, func(path string, _ map[string]any) { replace(t, path, other) }, state{"甲", "single", "", other}, refused},
		"改寫新建的清單":  {"", func(path string, _ map[string]any) { replace(t, path, other) }, state{"甲", "single", "", other}, refused},
		"刪除原有的清單":  {old, func(path string, _ map[string]any) { os.Remove(path) }, state{"甲", "single", "", ""}, refused},
		"改變清單選擇":   {old, func(_ string, c map[string]any) { c["environment"] = map[string]any{"mode": "layered"} }, state{"甲", "layered", "", old}, "未能還原，本機設定已被其他修改，保留現況，請使用者檢查：environment"},
		"移除清單選擇":   {old, func(_ string, c map[string]any) { delete(c, "environment") }, state{"甲", "", "", old}, "未能還原，本機設定已被其他修改"},
		"調整授權":     {old, func(_ string, c map[string]any) { c["access_limits"] = "收緊" }, state{"甲", "single", "收緊", old}, ""},
		"改接另一個記憶庫": {old, func(_ string, c map[string]any) { c["data_root"] = "/合成/丙" }, state{"丙", "independent", "", old}, "未能還原，本機設定的記憶庫位置與清單選擇保留現況，請使用者檢查：受限：接入的記憶庫已改變"},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			runtimeRoot, dataRoot := filepath.Join(home, ".munin"), filepath.Join(home, "乙")
			config := filepath.Join(runtimeRoot, "config.json")
			saved, settings := Settings{Mode: Single}, Settings{Mode: Independent, Profile: "synthetic"}
			common, profile := filepath.Join(dataRoot, "environment", "common", "requirements.yaml"), filepath.Join(dataRoot, "environment", "profiles", "synthetic.yaml")
			if err := os.MkdirAll(filepath.Dir(profile), 0o700); err != nil {
				t.Fatal(err)
			}
			if test.common != "" {
				replace(t, common, test.common)
			}
			replace(t, config, `{"data_root": `+strconv.Quote(filepath.Join(home, "甲"))+`, "environment": {"mode": "single"}}`)
			l, err := loadLists(dataRoot, settings.Profile)
			if err != nil {
				t.Fatal(err)
			}
			for _, d := range []*document{l.common, l.profile} {
				if err := d.set(Requirement{ID: "npm:synthetic", Category: Required}); err != nil {
					t.Fatal(err)
				}
			}
			// 核對第二份清單以前，其他程式改動了檔案，也剛建立了第二份清單。
			changed := false
			duringRead(t, func(_ int, path string) {
				if path != profile || changed {
					return
				}
				changed = true
				if data, err := os.ReadFile(common); err != nil || !strings.Contains(string(data), "npm:synthetic") {
					t.Errorf("第一份清單還沒有寫入：%v", err)
				}
				current := map[string]any{}
				data, err := os.ReadFile(config)
				if err == nil {
					err = json.Unmarshal(data, &current)
				}
				if err != nil || filepath.Base(current["data_root"].(string)) != "乙" {
					t.Errorf("設定還沒有寫入：%v", err)
				}
				if _, err := memory.TryLock(config + ".lock"); !errors.Is(err, memory.ErrLocked) {
					t.Errorf("寫入到還原之間沒有持有設定的鎖：%v", err)
				}
				test.change(common, current)
				if data, err = json.Marshal(current); err != nil {
					t.Error(err)
				}
				replace(t, config, string(data))
				replace(t, profile, "其他程式剛建立的內容")
			})
			err = memory.HoldConfig(runtimeRoot, func() error {
				_, err := saveLists(runtimeRoot, dataRoot, saved, settings, l)
				return err
			})
			if !changed || err == nil || !strings.Contains(err.Error(), "在盤點期間已被修改") {
				t.Fatalf("第二份清單應寫入失敗：%v", err)
			}
			if test.report == "" && strings.Contains(err.Error(), "未能還原") || !strings.Contains(err.Error(), test.report) {
				t.Errorf("回報 %q，預期 %q", err, test.report)
			}
			if test.report == refused && !strings.Contains(err.Error(), common) {
				t.Errorf("沒有說明檔案位置：%v", err)
			}
			var after struct {
				DataRoot    string `json:"data_root"`
				Environment Settings
				Limits      string `json:"access_limits"`
			}
			data, err := os.ReadFile(config)
			if err == nil {
				err = json.Unmarshal(data, &after)
			}
			if err != nil {
				t.Fatal(err)
			}
			text, _ := os.ReadFile(common)
			if got := (state{filepath.Base(after.DataRoot), after.Environment.Mode, after.Limits, string(text)}); got != test.want {
				t.Errorf("結果 %q，預期 %q", got, test.want)
			}
		})
	}
}

// 其他程式的保存可能落在還原的任何一步，不論先後都不能遺失。
func TestRestoreNeverOverwritesConcurrentSave(t *testing.T) {
	hosttrap.SkipOnWindows(t, "其他程式開啟中的檔案不能以更名取代，另一個程式的保存會自行失敗")
	path := filepath.Join(t.TempDir(), "common", "requirements.yaml")
	for i := range 2000 {
		d := &document{path: path, written: []byte("這次寫入")}
		if i%2 == 0 {
			d.raw = []byte("原本")
		}
		replace(t, path, "這次寫入")
		saved := make(chan struct{})
		go func() {
			defer close(saved)
			time.Sleep(time.Duration(i%50) * 2 * time.Microsecond)
			replace(t, path, "使用者剛保存")
		}()
		err := d.restore()
		<-saved
		if data, _ := os.ReadFile(path); string(data) != "使用者剛保存" {
			t.Fatalf("第 %d 次遺失使用者的內容，剩下 %q：%v", i+1, data, err)
		}
		if names, err := os.ReadDir(filepath.Dir(path)); err != nil || len(names) != 1 {
			t.Fatalf("留下暫存檔：%v %v", names, err)
		}
	}
}

// duringRead 在第 n 次讀取清單以前執行 change。清單不讀取具名管道（見 memory.ReadRegular），不能再用管道固定時機。
func duringRead(t *testing.T, change func(n int, path string)) {
	t.Helper()
	old, n := readFile, 0
	t.Cleanup(func() { readFile = old })
	readFile = func(path string) ([]byte, error) {
		n++
		change(n, path)
		return old(path)
	}
}

// replace 以更名整份替換，與編輯器及同步程式相同。
func replace(t *testing.T, path, text string) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Error(err)
	}
	if err := os.WriteFile(path+".new", []byte(text), 0o600); err != nil {
		t.Error(err)
	}
	if err := os.Rename(path+".new", path); err != nil {
		t.Error(err)
	}
}

// 只移除這次建立、而且仍是空的目錄。
func TestOnlyEmptyDirectoriesAreRemoved(t *testing.T) {
	root := t.TempDir()
	inner := filepath.Join(root, "甲", "乙")
	made, err := makeDirs(inner)
	if want := []string{filepath.Dir(inner), inner}; err != nil || !slices.Equal(made, want) {
		t.Fatalf("建立 %q，預期 %q：%v", made, want, err)
	}
	if again, err := makeDirs(inner); err != nil || len(again) != 0 {
		t.Errorf("已有的目錄不算這次建立：%q %v", again, err)
	}
	if err := removeEmptyDir(filepath.Dir(inner)); err != nil {
		t.Errorf("還有其他內容時只是保留：%v", err)
	}
	if err := removeEmptyDir(inner); err != nil {
		t.Error(err)
	}
	if _, err := os.Lstat(inner); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("空目錄應移除：%v", err)
	}
	replace(t, inner, "其他程式的檔案")
	if err := removeEmptyDir(inner); err == nil || !strings.Contains(err.Error(), inner) {
		t.Errorf("換成檔案時應回報位置：%v", err)
	}
	if data, _ := os.ReadFile(inner); string(data) != "其他程式的檔案" {
		t.Errorf("檔案被改變：%q", data)
	}
}

// 沒有持有設定的鎖時，清單與設定都不能寫入。
func TestListsNeedConfigLock(t *testing.T) {
	home := t.TempDir()
	runtimeRoot, dataRoot := filepath.Join(home, ".munin"), filepath.Join(home, "記憶庫")
	replace(t, filepath.Join(runtimeRoot, "config.json"), "{}")
	l, err := loadLists(dataRoot, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := l.common.set(Requirement{ID: "npm:synthetic", Category: Required}); err != nil {
		t.Fatal(err)
	}
	save := func() error {
		_, err := saveLists(runtimeRoot, dataRoot, Settings{}, Settings{Mode: Layered}, l)
		return err
	}
	if err := save(); err == nil || !strings.Contains(err.Error(), "沒有持有本機設定的鎖") {
		t.Errorf("應拒絕：%v", err)
	}
	if _, err := os.Lstat(dataRoot); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("拒絕時不應寫入：%v", err)
	}
	if err := memory.HoldConfig(runtimeRoot, save); err != nil {
		t.Error(err)
	}
	if err := save(); err == nil {
		t.Error("放開鎖以後應拒絕")
	}
}
