package memory

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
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
	want := slices.Clone(list)
	if err := writeFiles(list, nil); err != nil || !slices.Equal(list, want) {
		t.Fatalf("清單被改動：%v，%v", list, err)
	}
	after := files()
	if _, kept := after[at("gone.md")]; kept || after[at("old.md")] != "新" || after[at("a/b/new.md")] != "新" || len(after) != len(before)+3 { // 兩個新檔與兩個新目錄，少一個移除的檔案
		t.Errorf("寫入結果不符：%v", after)
	}
}
