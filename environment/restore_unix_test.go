//go:build !windows

package environment

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"milktea-munin/memory"
)

const (
	mineText  = "這次寫入"
	otherText = "使用者剛保存"
)

// 移開檔案以後、放回以前的其他變動，在讀取移開的那一份時發生。
func TestRestoreAfterMovingAside(t *testing.T) {
	const old, earlier = "原本", "較早的保存"
	kept := map[string]string{earlier: "移開的檔案在 ", old: "這次寫入以前的內容在 "}
	for name, test := range map[string]struct {
		aside string            // 移開的那一份內容，與這次寫入不同時是在第一次核對之後才被替換
		save  bool              // 其他程式這時又保存了一份
		close bool              // 這時目錄變成不能寫入
		want  string            // 之後的清單
		kept  map[string]string // 留下的副本：內容與回報中的說明
	}{
		"沒有其他變動":      {aside: mineText, want: old},
		"又保存了一份":      {aside: mineText, save: true, want: otherText},
		"移開的也是其他內容":   {aside: earlier, save: true, want: otherText, kept: kept},
		"不能放回":        {aside: mineText, close: true, kept: map[string]string{mineText: kept[earlier], old: kept[old]}},
		"不能放回其他程式的檔案": {aside: earlier, close: true, kept: kept},
		"原樣放回":        {aside: earlier, want: earlier},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "requirements.yaml")
			replace(t, path, mineText)
			defer os.Chmod(dir, 0o700)
			first := readFile
			duringRead(t, func(n int, at string) {
				if n == 1 {
					return
				}
				if at == path {
					t.Errorf("第 %d 次應讀取移開的那一份", n)
				}
				if test.save {
					replace(t, path, otherText)
				}
				if test.close {
					os.Chmod(dir, 0o500)
				}
			})
			if test.aside != mineText { // 第一次核對讀到這次寫入的內容，之後才被替換
				counted := readFile
				readFile = func(at string) ([]byte, error) {
					if at != path {
						return counted(at)
					}
					data, err := first(at)
					counted(at)
					replace(t, path, test.aside)
					return data, err
				}
			}
			err := (&document{path: path, raw: []byte(old), written: []byte(mineText)}).restore()
			os.Chmod(dir, 0o700)
			if os.Getuid() == 0 && test.close {
				t.Skip("root 不受目錄權限限制")
			}
			if (err == nil) != (name == "沒有其他變動") {
				t.Errorf("回報 %v", err)
			}
			got, left := "", map[string]string{}
			for _, name := range listNames(t, dir) {
				at := filepath.Join(dir, name)
				data, _ := os.ReadFile(at)
				if text := string(data); at == path {
					got = text
				} else if left[text] = at; err == nil || !strings.Contains(err.Error(), test.kept[text]+at) || test.kept[text] == "" {
					t.Errorf("留下 %s（%s），回報為 %v", name, text, err)
				}
			}
			if got != test.want || len(left) != len(test.kept) {
				t.Errorf("清單為 %q，預期 %q。留下 %q", got, test.want, left)
			}
		})
	}
}

// 寫入期間其他程式在 profiles 的位置保存了一般檔案，發生在寫入共用清單以前的核對。
func TestRestoreKeepsFileInPlaceOfDirectory(t *testing.T) {
	const old = "version: 1\nitems: []\n"
	home := t.TempDir()
	runtimeRoot, dataRoot := filepath.Join(home, ".munin"), filepath.Join(home, "記憶庫")
	common, profiles := filepath.Join(dataRoot, "environment", "common", "requirements.yaml"), filepath.Join(dataRoot, "environment", "profiles")
	replace(t, common, old)
	if err := os.MkdirAll(runtimeRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	l, err := loadLists(dataRoot, "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []*document{l.common, l.profile} {
		if err := d.set(Requirement{ID: "npm:synthetic", Category: Required}); err != nil {
			t.Fatal(err)
		}
	}
	duringRead(t, func(n int, path string) {
		if n == 1 {
			if path != common {
				t.Errorf("應先核對共用清單：%s", path)
			}
			replace(t, profiles, otherText)
		}
	})
	err = memory.HoldConfig(runtimeRoot, func() error {
		_, err := saveLists(runtimeRoot, dataRoot, Settings{}, Settings{Mode: Layered, Profile: "synthetic"}, l)
		return err
	})
	if !errors.Is(err, syscall.ENOTDIR) || strings.Contains(err.Error(), "未能還原") {
		t.Errorf("應只回報個別清單不能寫入：%v", err)
	}
	if data, err := os.ReadFile(profiles); string(data) != otherText {
		t.Errorf("其他程式保存的檔案為 %q：%v", data, err)
	}
	if data, err := os.ReadFile(common); string(data) != old {
		t.Errorf("共用清單為 %q：%v", data, err)
	}
}

func listNames(t *testing.T, dir string) (names []string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Error(err)
	}
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}
