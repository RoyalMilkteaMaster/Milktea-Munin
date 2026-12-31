package memory

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"milktea-munin/tests/hosttrap"
)

// 確認能改寫之後才發生的失敗（例如更名失敗）同樣要還原，也不留下暫存檔與新目錄。還原不了時要說明。
func TestWriteFilesRestoresEverything(t *testing.T) {
	root := t.TempDir()
	at := func(name string) string { return filepath.Join(root, filepath.FromSlash(name)) }
	files := func() map[string]string {
		found := map[string]string{}
		filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			data, _ := os.ReadFile(path)
			found[path] = string(data)
			return err
		})
		return found
	}
	for _, name := range []string{"old.md", "gone.md", "dir.md/x"} {
		os.MkdirAll(filepath.Dir(at(name)), 0o700)
		if err := os.WriteFile(at(name), []byte("原內容"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	edit := func(name, after string) *fileEdit {
		data, err := os.ReadFile(at(name))
		links, _ := followLinks(at(name))
		return &fileEdit{path: at(name), real: at(name), names: []seenName{{at(name), links}}, before: data, after: ParseDocument([]byte(after)), exists: err == nil, remove: after == ""}
	}
	edits := func() []*fileEdit {
		return []*fileEdit{edit("a/b/new.md", "新"), edit("a/new.md", "新"), edit("old.md", "新"), edit("gone.md", ""), edit("same.md", "")}
	}
	before := files()
	blocked := append(edits(), edit("dir.md", "不能取代目錄"))
	if err := writeFiles(blocked, nil); err == nil || errors.Is(err, ErrNotRestored) {
		t.Errorf("應失敗並完整還原：%v", err)
	}
	if after := files(); !reflect.DeepEqual(before, after) {
		t.Errorf("還原後不同：\n前 %v\n後 %v", before, after)
	}
	stop := errors.New("停止")
	if err := writeFiles(edits(), func() error {
		if after := files(); after[at("old.md")] != "原內容" || after[at("gone.md")] != "原內容" {
			t.Errorf("確認之前就已變更：%v", after)
		}
		return stop
	}); !errors.Is(err, stop) {
		t.Errorf("應傳回原因：%v", err)
	}
	if after := files(); !reflect.DeepEqual(before, after) {
		t.Errorf("還原後不同：\n前 %v\n後 %v", before, after)
	}

	// 其他程序同時在新目錄放入檔案，因此目錄移除不了，不能說已完全還原。其他檔案仍要還原。
	if err := writeFiles(append(edits(), edit("dir.md", "不能取代目錄")), func() error {
		return os.WriteFile(at("a/other"), nil, 0o600)
	}); !errors.Is(err, ErrNotRestored) {
		t.Errorf("應說明沒有完全還原：%v", err)
	}
	os.RemoveAll(at("a"))
	if after := files(); !reflect.DeepEqual(before, after) {
		t.Errorf("還原後不同：\n前 %v\n後 %v", before, after)
	}

	// 沒有變化的檔案不論在清單的哪個位置都略過，但不能改動呼叫端的清單，它之後還要用來回報結果。
	for at := range 3 {
		list := slices.Insert(edits(), at*2, edit("dir.md/x", "原內容"))
		want := slices.Clone(list)
		if err := writeFiles(list, func() error { return stop }); !errors.Is(err, stop) || !slices.Equal(list, want) {
			t.Errorf("清單被改動：%v，%v", list, err)
		}
	}

	list := append([]*fileEdit{edit("dir.md/x", "原內容")}, edits()...)
	defer closeFolders(list)
	want := slices.Clone(list)
	if err := writeFiles(list, nil); err != nil || !slices.Equal(list, want) {
		t.Fatalf("清單被改動：%v，%v", list, err)
	}
	after := files()
	if _, kept := after[at("gone.md")]; kept || after[at("old.md")] != "新" || after[at("a/b/new.md")] != "新" || len(after) != len(before)+3 { // 兩個新檔與兩個新目錄，少一個移除的檔案
		t.Errorf("寫入結果不符：%v", after)
	}
}

// 同一批的兩個檔案經由不同的名稱（其中一個經過目錄連結）寫進同一個新建的目錄，之後目錄被換成內容相同的另一個（Reviewer B 第 20 輪）。
// 目錄的歸屬依實際位置判斷，兩個檔案都不是這次寫的，還原時不能移除。
func TestSharedNewFolderIsKnownByEveryName(t *testing.T) {
	hosttrap.SkipOnWindows(t, "使用中的目錄不能搬走或換掉")
	for _, name := range []string{"相同的名稱", "經過連結的名稱"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			top, alias := filepath.Join(root, "top"), filepath.Join(root, "top")
			if err := os.Mkdir(top, 0o700); err != nil {
				t.Fatal(err)
			}
			if name == "經過連結的名稱" {
				if alias = filepath.Join(root, "alias"); os.Symlink(top, alias) != nil {
					t.Skip("無法建立符號連結")
				}
			}
			dir := filepath.Join(top, "batch")
			one, two := filepath.Join(dir, "one.md"), filepath.Join(alias, "batch", "two.md")
			change := func(path, text string) fileChange {
				return fileChange{path, func(doc *Document) error { *doc = *ParseDocument([]byte(text)); return nil }}
			}
			edits, err := prepareEdits(root, change(one, "一"), change(two, "二"), change(filepath.Join(root, "last.md"), "三"))
			if err != nil {
				t.Fatal(err)
			}
			defer closeFolders(edits)
			old := BeforeWrite
			defer func() { BeforeWrite = old }()
			BeforeWrite = func(path string, _ bool) error {
				if filepath.Base(path) != "last.md" {
					return nil
				}
				if len(edits[0].inside) != 1 || len(edits[1].inside) != 1 {
					t.Errorf("兩個檔案都要記下所在的新建目錄：%d、%d", len(edits[0].inside), len(edits[1].inside))
				}
				err := errors.Join(os.Rename(dir, dir+".other"), os.Mkdir(dir, 0o700), os.WriteFile(one, []byte("一"), 0o600), os.WriteFile(two, []byte("二"), 0o600))
				return errors.Join(err, errors.New("測試：磁碟不能寫入"))
			}
			if err := writeFiles(edits, nil); err == nil {
				t.Fatal("應失敗")
			}
			for path, text := range map[string]string{one: "一", two: "二"} {
				if data, err := os.ReadFile(path); err != nil || string(data) != text {
					t.Errorf("其他程式的檔案消失或改變：%s %v", path, err)
				}
			}
		})
	}
}

// 各目錄只解析一次的結果，須與逐一解析每個名稱完全相同。
func TestLinksOfManyNamesMatchFollowLinks(t *testing.T) {
	root := t.TempDir()
	at := func(name string) string { return filepath.Join(root, filepath.FromSlash(name)) }
	for _, name := range []string{"a/b/file.md", "a/other.md", "c/d/file.md"} {
		if err := errors.Join(os.MkdirAll(filepath.Dir(at(name)), 0o700), os.WriteFile(at(name), nil, 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	for name, target := range map[string]string{
		"a/link.md": "other.md", "a/b/up.md": "../other.md", "a/dangling.md": "missing.md", "a/chain.md": "link.md",
		"folder": at("a"), "relative": "a/b", "c/back": "../a", "a/far.md": at("c/d/file.md"), "loop.md": "loop.md",
	} {
		if os.Symlink(target, at(name)) != nil {
			t.Skip("無法建立符號連結")
		}
	}
	now := linksNow{}
	for _, name := range []string{
		"a/b/file.md", "a/other.md", "a/link.md", "a/b/up.md", "a/dangling.md", "a/chain.md", "a/far.md", "a/missing.md", "loop.md",
		"folder/b/file.md", "folder/link.md", "relative/file.md", "relative/up.md", "c/back/b/file.md", "c/back/chain.md",
		"none/file.md", "a/b/file.md/under.md", "folder/none/file.md",
	} {
		want, wantErr := followLinks(at(name))
		got, _, err := now.of(at(name))
		if (err == nil) != (wantErr == nil) || !slices.Equal(got, want) {
			t.Errorf("%s：%q、%v，逐一解析是 %q、%v", name, got, err, want, wantErr)
		}
	}
}
