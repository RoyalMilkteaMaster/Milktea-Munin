package memory

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 其他設備的排除標記在等待鎖的期間由同步取得時，匯入、保存與調整範圍都以它為準。其餘行為由 tests/offline-lifecycle 測試。
func TestMarksSyncedWhileWaitingAreRespected(t *testing.T) {
	for name, x := range map[string]struct {
		imported bool // 等待以前已有索引
		run      func(c *commitCase, ref string) error
		want     error
	}{
		"匯入": {false, func(c *commitCase, _ string) error {
			report, err := Import(c.request())
			if err == nil && len(report.Candidates) > 0 {
				err = errors.New("仍列為待分類")
			}
			return err
		}, nil},
		"保存": {true, func(c *commitCase, ref string) error {
			r := c.request()
			_, err := DecideImport(ImportDecision{WriteRequest: WriteRequest{RuntimeRoot: c.runtimeRoot, Context: r.Context, Confirmed: true,
				Entry: Entry{Kind: "preference", Title: "偏好", Body: "內容", Scope: []string{"global"}}}, Here: r.Here, Refs: []string{ref}})
			return err
		}, errProcessed},
		"調整範圍": {true, func(c *commitCase, _ string) error {
			r := c.request()
			return SetChatScope(ImportDecision{WriteRequest: WriteRequest{RuntimeRoot: c.runtimeRoot, Context: r.Context, Confirmed: true, Entry: Entry{Scope: []string{"domain:synthetic"}}}, Here: r.Here, Refs: []string{c.item}})
		}, errRaced},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCommitCase(t)
			c.must(UpdateConfig(c.runtimeRoot, func(config map[string]json.RawMessage) error {
				config[keyPreferences] = json.RawMessage(`{"history_import":"full"}`)
				return nil
			}))
			var ref string
			if x.imported {
				report, err := Import(c.request())
				c.must(err)
				ref = report.Candidates[0].Refs[0]
			}
			unlock, err := lockLibrary(c.runtimeRoot)
			c.must(err)
			done := make(chan error)
			go func() { done <- x.run(c, ref) }()
			time.Sleep(200 * time.Millisecond)
			mark := exclusionFile(c.item)
			before := c.files()
			repo := openRepository(context.Background(), c.library)
			for _, args := range [][]string{{"init", "-q"}, {"symbolic-ref", "HEAD", "refs/heads/main"}, {"remote", "add", "origin", filepath.Join(c.runtimeRoot, "no-remote.git")}} {
				_, err := repo.run(nil, args...)
				c.must(err)
			}
			repo = openRepository(context.Background(), c.library)
			blob, err := repo.store(exclusionData(mark))
			c.must(err)
			commit, err := repo.commitTree(gitTree{mark: blob}, "synthetic")
			c.must(err)
			_, err = repo.run(nil, "update-ref", "HEAD", commit)
			c.must(err)
			unlock()
			if err := <-done; !errors.Is(err, x.want) {
				t.Errorf("結果為 %v，應為 %v", err, x.want)
			}
			after := c.files()
			for _, files := range []map[string]string{before, after} { // 匯入可記下自己的進度與金鑰
				maps.DeleteFunc(files, func(path, _ string) bool {
					return filepath.Dir(path) == c.runtimeRoot || strings.Contains(filepath.ToSlash(path), "/.git/")
				})
			}
			if !maps.Equal(before, after) {
				t.Errorf("記憶庫不應改變：%v", after)
			}
		})
	}
}
