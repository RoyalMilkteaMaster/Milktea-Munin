package memory

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// 這裡以 stateFault 模擬寫入在每個邊界中斷，因此使用套件內部的測試。其他匯入行為都由命令測試。

const (
	commitChat = "00000000-0000-4000-8000-000000000001"
	commitWord = "ExampleOnlyEcho"
)

// commitCase 是一台電腦，有一個已授權的來源，其中一個對話已匯入，在兩個月份的檔案各有一筆索引。
type commitCase struct {
	*testing.T
	runtimeRoot, library string
	source               ImportSource
	item                 string
}

func newCommitCase(t *testing.T) *commitCase {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, name := range []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR"} {
		t.Setenv(name, "")
	}
	c := &commitCase{T: t, runtimeRoot: filepath.Join(home, ".munin"), source: ImportSource{Format: "claude-sessions", Path: filepath.Join(home, "source")}}
	report, err := Init(InitOptions{Home: home, RuntimeRoot: c.runtimeRoot})
	c.must(err)
	c.library = report.DataRoot
	c.item = "claude" + chatTag + ":" + chatHash(commitChat)[:16]
	c.put(c.line("user", "2026-02-01", commitWord))
	c.must(AllowImportSource(c.runtimeRoot, c.source, true))
	return c
}

func (c *commitCase) must(err error) {
	c.Helper()
	if err != nil {
		c.Fatal(err)
	}
}

func (c *commitCase) write(path, text string) {
	c.Helper()
	c.must(os.MkdirAll(filepath.Dir(path), 0o700))
	c.must(os.WriteFile(path, []byte(text), 0o600))
}

// inJSON 是路徑在 JSON 字串中的寫法。
func inJSON(path string) string {
	quoted := strconv.Quote(path)
	return quoted[1 : len(quoted)-1]
}

func (c *commitCase) read(path string) string {
	data, _ := os.ReadFile(path)
	return string(data)
}

func (c *commitCase) line(who, day, text string) string {
	data, err := json.Marshal(map[string]any{"type": who, "cwd": "", "timestamp": day + "T12:00:00Z", "message": map[string]any{"content": text}})
	c.must(err)
	return string(data) + "\n"
}

func (c *commitCase) put(text string) {
	c.write(filepath.Join(c.source.Path, "x", commitChat+".jsonl"), text)
}

func (c *commitCase) request() ImportRequest {
	return ImportRequest{RuntimeRoot: c.runtimeRoot, Here: "linux", Kind: ImportChats, Context: Context{AI: "claude", Account: None, Project: None, Environment: "linux", Ephemeral: "0"}}
}

func (c *commitCase) index(folder string) string {
	return filepath.Join(c.library, "history", folder, "2026-02.md")
}

// second 加入另一台設備同步而來的第二筆索引，位於自己的資料夾，才能只讓其中一檔無法寫入。
func (c *commitCase) second() {
	c.write(c.index("b"), entryIDs.ReplaceAllString(c.read(c.index("")), "m-00000000000000bb"))
}

var entryIDs = regexp.MustCompile(`m-[0-9a-f]{16}`)

func (c *commitCase) files() map[string]string {
	files := map[string]string{}
	for _, root := range []string{c.runtimeRoot, c.library} {
		c.must(filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() && filepath.Ext(path) != ".lock" {
				files[path] = c.read(path)
			}
			return err
		}))
	}
	return files
}

// shown 是以識別深入搜尋顯示的標題。
func (c *commitCase) shown() (titles []string) {
	c.Helper()
	for _, term := range []string{c.item, commitWord} {
		r, err := ReadMemory(ReadRequest{RuntimeRoot: c.runtimeRoot, Context: c.request().Context, Stage: Lookup, Terms: []string{term}, Deep: true, Budget: 1 << 20})
		c.must(err)
		for _, e := range append(r.Items, r.Omitted...) {
			titles = append(titles, e.Title)
		}
	}
	return titles
}

// safe 確認先前的主題不再由搜尋、原文、紀錄或記憶庫取得。
func (c *commitCase) safe(when string) {
	c.Helper()
	for _, title := range c.shown() {
		if strings.Contains(title, commitWord) {
			c.Errorf("%s：搜尋顯示 %q", when, title)
		}
	}
	for path, text := range c.files() {
		if strings.Contains(text, commitWord) {
			c.Errorf("%s：%s 含有先前的主題", when, path)
		}
	}
	if text, err := ReadHistory(HistoryRequest{RuntimeRoot: c.runtimeRoot, Context: c.request().Context, Here: "linux", Item: c.item}); err == nil && strings.Contains(strings.Join(text.Lines, "\n"), commitWord) {
		c.Errorf("%s：原文提供了遮蔽的內容", when)
	}
}

// interrupt 讓第 n 次寫入本機狀態失敗或在寫入後中斷，n 由 1 開始。
func (c *commitCase) interrupt(n int, crash bool) {
	c.Cleanup(func() { stateFault = nil })
	count := 0
	stateFault = func(path string, data []byte) error {
		if count++; count == n && !crash {
			return errors.New("合成的寫入失敗")
		}
		err := WriteFileAtomic(path, data)
		if count == n {
			panic("合成的中斷")
		}
		return err
	}
}

func (c *commitCase) resume() {
	stateFault = nil
	c.must(os.Chmod(c.runtimeRoot, 0o700))
}

// try 執行一次匯入，合成的中斷視為失敗。
func (c *commitCase) try() (err error) {
	defer func() {
		if problem := recover(); problem != nil {
			err = fmt.Errorf("%v", problem)
		}
	}()
	_, err = Import(c.request())
	return err
}

func (c *commitCase) changed() bool {
	c.Helper()
	r := c.request()
	r.DryRun = true
	report, err := Import(r)
	c.must(err)
	return report.Changed
}

// D1、D4：對話新增敏感標題，寫入在任一處中斷，都不再提供先前的主題，恢復後的結果與沒有中斷時相同。
func TestInterruptedUpdatesNeverRevealHiddenContent(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("需要能設為不可寫入的資料夾")
	}
	lock := func(folder string) func(*commitCase) {
		return func(c *commitCase) {
			dir := filepath.Dir(c.index(folder))
			c.must(os.Chmod(dir, 0o500))
			c.Cleanup(func() { os.Chmod(dir, 0o700) })
		}
	}
	for name, x := range map[string]struct {
		stop    func(*commitCase)
		message string
		before  bool // 保護還沒寫入，已知限制是本機搜尋仍可能顯示舊主題
	}{
		"第一次寫入紀錄失敗": {func(c *commitCase) { c.interrupt(1, false) }, "先前的主題", true},
		"紀錄實際上無法寫入": {func(c *commitCase) { // 不使用 stateFault
			c.must(os.Chmod(c.runtimeRoot, 0o500))
			c.Cleanup(func() { os.Chmod(c.runtimeRoot, 0o700) })
		}, "先前的主題", true},
		"第一次寫入紀錄後中斷": {func(c *commitCase) { c.interrupt(1, true) }, "", false},
		"所有索引無法寫入":   {func(c *commitCase) { lock("")(c); lock("b")(c) }, "沒有寫入", false},
		"只有一個索引無法寫入": {lock("b"), "沒有寫入", false},
		"最後一次寫入紀錄失敗": {func(c *commitCase) { c.interrupt(2, false) }, "下次會重新核對", false},
		"最後一次寫入後中斷":  {func(c *commitCase) { c.interrupt(2, true) }, "", false},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCommitCase(t)
			c.must(c.try())
			c.second()
			c.must(c.try())
			if titles := c.shown(); len(titles) != 4 || slices.ContainsFunc(titles, func(title string) bool { return !strings.Contains(title, commitWord) }) {
				t.Fatalf("遮蔽前應可搜尋：%v", titles)
			}
			library := c.files()
			next := c.line("user", "2026-02-01", commitWord) + c.line("assistant", "2026-02-03", "一般回答") + `{"type":"ai-title","aiTitle":"資料庫密碼"}` + "\n"
			c.put(next)
			x.stop(c)
			err := c.try()
			if err == nil || !strings.Contains(err.Error(), x.message) {
				t.Fatalf("應回報失敗並說明「%s」：%v", x.message, err)
			}
			if x.before {
				for path, text := range c.files() {
					if library[path] != text {
						t.Errorf("紀錄寫入失敗時不應變更 %s", path)
					}
				}
			} else {
				c.safe("中斷之後")
			}
			c.resume()
			if name != "最後一次寫入後中斷" && !c.changed() {
				t.Error("沒有完成的更新應回報有變動")
			}

			// 還沒恢復就重試，或來源這時離線，也不提供。
			if !x.before {
				c.must(os.Rename(c.source.Path, c.source.Path+"-gone"))
				c.try()
				c.safe("來源離線時")
				c.must(os.Rename(c.source.Path+"-gone", c.source.Path))
			}
			c.must(os.Chmod(filepath.Dir(c.index("")), 0o700))
			c.must(os.Chmod(filepath.Dir(c.index("b")), 0o700))
			c.must(c.try())
			c.safe("恢復之後")
			if c.changed() {
				t.Error("恢復之後應收斂")
			}
			for _, folder := range []string{"", "b"} {
				if text := c.read(c.index(folder)); !strings.Contains(text, "2026-02-01 至 2026-02-03，2 則訊息") {
					t.Errorf("索引沒有更新：\n%s", text)
				}
			}
			record, err := loadImportRecord(c.runtimeRoot)
			c.must(err)
			if item := record[c.item]; item.Open || !item.Done || item.Source == "" || !slices.Equal(item.From, []string{c.source.ID()}) {
				t.Errorf("恢復後的紀錄：%+v", item)
			}
		})
	}
	t.Run("金鑰無法寫入", func(t *testing.T) {
		c := newCommitCase(t)
		before := c.files()
		c.interrupt(1, false)
		if c.try() == nil {
			t.Error("應回報失敗")
		}
		if !maps.Equal(before, c.files()) {
			t.Error("金鑰沒有保存時不應寫入其他內容")
		}
		c.resume()
		c.must(c.try())
	})
	t.Run("中斷後的標題", func(t *testing.T) { // 索引還沒寫入時照常更新。已寫入而沒有留下紀錄時無法判明是誰寫的，不再改寫
		for n, want := range map[int]string{1: "2026-02-01", 2: "2026-02-03"} {
			c := newCommitCase(t)
			c.put(c.line("user", "2026-02-05", commitWord))
			c.must(c.try())
			c.put(c.line("user", "2026-02-03", commitWord) + c.line("user", "2026-02-05", "續談"))
			c.interrupt(n, n == 1) // 第 2 次是最後的紀錄，寫入失敗
			if c.try() == nil {
				t.Fatal("應中斷")
			}
			c.resume()
			c.must(c.try())
			c.put(c.line("user", "2026-02-01", commitWord) + c.line("user", "2026-02-05", "續談"))
			c.must(c.try())
			if text := c.read(c.index("")); !strings.Contains(text, "## Claude Code 對話 "+want+"\n") || !strings.Contains(text, "2026-02-01 至 2026-02-05") {
				t.Errorf("第 %d 次寫入後中斷，標題應為 %s：\n%s", n, want, text)
			}
		}
	})
	t.Run("完成以前保留先前的來源", func(t *testing.T) { // 第 6 節第 3 步
		c := newCommitCase(t)
		c.must(c.try())
		c.must(updateImportRecord(c.runtimeRoot, func(record importRecord) {
			item := record[c.item]
			item.From = append(item.From, "00000000")
			record[c.item] = item
		}))
		c.put(c.line("user", "2026-02-01", "另一個主題") + c.line("user", "2026-02-02", "續談"))
		c.interrupt(1, true)
		if c.try() == nil {
			t.Fatal("應中斷")
		}
		c.resume()
		for _, want := range []int{2, 1} {
			record, err := loadImportRecord(c.runtimeRoot)
			c.must(err)
			if from := record[c.item].From; len(from) != want {
				t.Errorf("來源應有 %d 個：%v", want, from)
			}
			c.must(c.try())
		}
	})
	t.Run("中斷後新的來源離線", func(t *testing.T) { // 只有新的副本有遮蔽，紀錄須已記住它提供過副本
		c := newCommitCase(t)
		c.must(c.try())
		other := ImportSource{Format: c.source.Format, Path: c.source.Path + "2"}
		masked := filepath.Join(other.Path, "x", commitChat+".jsonl")
		c.write(masked, c.line("user", "2026-02-01", commitWord)+c.line("assistant", "2026-02-03", "一般回答")+`{"type":"ai-title","aiTitle":"資料庫密碼"}`+"\n")
		c.must(AllowImportSource(c.runtimeRoot, other, true))
		c.interrupt(1, true)
		if c.try() == nil {
			t.Fatal("應中斷")
		}
		c.resume()
		c.must(os.Rename(other.Path, other.Path+"-gone"))
		report, err := Import(c.request())
		c.must(err)
		if len(report.Unfinished) != 1 {
			t.Errorf("新的來源離線時應列為未完成：%v", report.Unfinished)
		}
		c.safe("新的來源離線時")
	})
	t.Run("未知時的寫入不放寬", func(t *testing.T) { // 索引要加上範圍，因此寫入兩次
		c := newCommitCase(t)
		c.must(c.try())
		c.put(c.line("user", "2026-02-01", commitWord) + `{"type":"ai-title","aiTitle":"資料庫密碼"}` + "\n")
		c.must(c.try())
		c.must(updateImportRecord(c.runtimeRoot, func(record importRecord) {
			item := record[c.item]
			item.Scope, item.From = []string{"project:p-0000000000000000"}, append(item.From, "00000000")
			record[c.item] = item
		}))
		c.put("{毀損\n")
		c.must(c.try())
		record, err := loadImportRecord(c.runtimeRoot)
		c.must(err)
		if item := record[c.item]; item.Source != "" || item.Done || item.Open || len(item.From) != 2 {
			t.Errorf("沒有完整讀取時不應核發依據或縮減來源：%+v", item)
		}
		if !strings.Contains(c.read(c.index("")), "project:p-0000000000000000") {
			t.Error("索引應加上紀錄中的範圍")
		}
		if c.changed() {
			t.Error("維持未知時應收斂")
		}
	})
}

// 等待鎖的期間，授權與設定可能已改變。
func TestImportRechecksAfterWaiting(t *testing.T) {
	for name, x := range map[string]struct {
		change func(*commitCase)
		allow  bool // 仍可寫入
	}{
		"撤回來源": {func(c *commitCase) { c.must(RemoveImportSource(c.runtimeRoot, c.source.ID())) }, false},
		"縮小日期": {func(c *commitCase) {
			src := c.source
			src.Since = "2026-02-02"
			c.must(AllowImportSource(c.runtimeRoot, src, true))
		}, false},
		"存取限制": {func(c *commitCase) {
			c.must(UpdateAccessSettings(c.runtimeRoot, true, func(s *AccessSettings) { s.SetLimit("ai:claude", Isolated) }))
		}, false},
		"設定": {func(c *commitCase) {
			c.must(UpdateConfig(c.runtimeRoot, func(config map[string]json.RawMessage) error {
				config[keyPreferences] = json.RawMessage(`{"history_import":"off"}`)
				return nil
			}))
		}, false},
		"金鑰": {func(c *commitCase) {
			c.write(filepath.Join(c.runtimeRoot, importKeyFile), strings.Repeat("ab", 32)+"\n")
		}, false},
		"帳號": {func(c *commitCase) {
			guidance := filepath.Join(c.source.Path, "CLAUDE.md")
			c.must(ConnectAccount(c.runtimeRoot, guidance, "synthetic-a"))
			c.write(guidance, GuidanceMarker)
		}, false},
		"隨拋對話": {func(c *commitCase) {
			c.write(filepath.Join(c.runtimeRoot, "ephemeral-chats", chatHash(commitChat)+".isolated"), "")
		}, false},
		"紀錄損壞": {func(c *commitCase) { c.write(filepath.Join(c.runtimeRoot, importRecordFile), "損壞") }, false},
		"紀錄已由另一個程序更新": {func(c *commitCase) {
			c.must(updateImportRecord(c.runtimeRoot, func(record importRecord) {
				item := record[c.item]
				item.Source, item.Topic = "0000000000000000", ""
				record[c.item] = item
			}))
		}, false},
		"索引": {func(c *commitCase) {
			c.write(c.index(""), regexp.MustCompile(`(?m)^## .*$`).ReplaceAllString(c.read(c.index("")), "## 人工標題"))
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCommitCase(t)
			c.must(c.try())
			c.put(c.line("user", "2026-02-01", "另一個主題") + c.line("user", "2026-02-02", "續談"))
			unlock, err := lockLibrary(c.runtimeRoot)
			c.must(err)
			done := make(chan error)
			go func() { done <- c.try() }()
			time.Sleep(200 * time.Millisecond)
			x.change(c)
			before := c.files()
			unlock()
			err = <-done
			if x.allow {
				c.must(err)
				if text := c.read(c.index("")); !strings.Contains(text, "## 人工標題\n") || !strings.Contains(text, "2 則訊息") {
					t.Errorf("應以等待後的索引更新：\n%s", text)
				}
				return
			}
			if err == nil {
				t.Error("應要求重新執行")
			}
			if !maps.Equal(before, c.files()) {
				t.Error("不應寫入任何內容")
			}
		})
	}
}

// 等待鎖的期間由同步取得同一個對話的索引時，更新它而不另外建立一筆。
func TestIndexesSyncedWhileWaitingAreReused(t *testing.T) {
	c := newCommitCase(t)
	c.must(c.try())
	synced := c.read(c.index(""))
	c = newCommitCase(t)
	unlock, err := lockLibrary(c.runtimeRoot)
	c.must(err)
	done := make(chan error)
	go func() { done <- c.try() }()
	time.Sleep(200 * time.Millisecond)
	c.write(c.index(""), synced)
	unlock()
	c.must(<-done)
	if got := c.read(c.index("")); got != synced {
		t.Errorf("應沿用同步的索引：\n%s", got)
	}
}

// 移除範圍限制時，等待鎖的期間紀錄或判斷依據改變就停止。
func TestRemovingALimitRechecksAfterWaiting(t *testing.T) {
	for name, change := range map[string]func(*commitCase){
		"紀錄": func(c *commitCase) {
			c.must(updateImportRecord(c.runtimeRoot, func(record importRecord) {
				item := record[c.item]
				item.Scope = append(item.Scope, "project:p-0000000000000000")
				record[c.item] = item
			}))
		},
		"金鑰": func(c *commitCase) {
			c.write(filepath.Join(c.runtimeRoot, importKeyFile), strings.Repeat("ab", 32)+"\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCommitCase(t)
			c.must(c.try())
			r := c.request()
			unlock, err := lockLibrary(c.runtimeRoot)
			c.must(err)
			done := make(chan error)
			go func() {
				done <- SetChatScope(ImportDecision{WriteRequest: WriteRequest{RuntimeRoot: c.runtimeRoot, Context: r.Context, Confirmed: true, Entry: Entry{Scope: []string{"global"}}}, Here: r.Here, Refs: []string{c.item}})
			}()
			time.Sleep(200 * time.Millisecond)
			change(c)
			before := c.files()
			unlock()
			if <-done == nil || !maps.Equal(before, c.files()) {
				t.Error("應停止而不寫入")
			}
		})
	}
}

// B15：移除限制時紀錄無法寫入，索引須還原。寫入紀錄以前中斷時，先前的限制仍然有效，重新執行可以完成。
func TestRemovingALimitIsAllOrNothing(t *testing.T) {
	for name, fault := range map[string]func(string, []byte) error{
		"紀錄無法寫入":   func(string, []byte) error { return errors.New("合成的寫入失敗") },
		"寫入紀錄以前中斷": func(string, []byte) error { panic("合成的中斷") },
	} {
		t.Run(name, func(t *testing.T) {
			c := newCommitCase(t)
			c.must(c.try())
			set := func(scope string) (err error) {
				defer func() {
					if problem := recover(); problem != nil {
						err = fmt.Errorf("%v", problem)
					}
				}()
				r := c.request()
				return SetChatScope(ImportDecision{WriteRequest: WriteRequest{RuntimeRoot: c.runtimeRoot, Context: r.Context, Confirmed: true, Entry: Entry{Scope: []string{scope}}}, Here: r.Here, Refs: []string{c.item}})
			}
			c.must(set("project:p-00000000000000aa"))
			c.second()
			c.write(c.index("b"), strings.Replace(c.read(c.index("b")), `"kind":`, `  "kind": `, 1)+"\n\n") // 還原時保留使用者的寫法
			before := c.files()
			c.Cleanup(func() { stateFault = nil })
			stateFault = fault
			if set("global") == nil {
				t.Fatal("應回報失敗")
			}
			c.resume()
			if name == "紀錄無法寫入" && !maps.Equal(before, c.files()) {
				t.Error("失敗時索引與紀錄都應還原")
			}
			if titles := c.shown(); len(titles) > 0 {
				t.Errorf("先前的限制應繼續有效：%q", titles)
			}
			c.must(set("global"))
			if len(c.shown()) == 0 {
				t.Error("重新執行後應移除限制")
			}
		})
	}
}

// 沒有要寫入的內容時，提供待分類的文字以前同樣核對授權。
func TestListingRechecksAfterWaiting(t *testing.T) {
	c := newCommitCase(t)
	c.must(UpdateConfig(c.runtimeRoot, func(config map[string]json.RawMessage) error {
		config[keyPreferences] = json.RawMessage(`{"history_import":"full"}`)
		return nil
	}))
	c.must(c.try())
	before := c.files()
	report, err := Import(c.request())
	c.must(err)
	if len(report.Candidates) != 1 || !maps.Equal(before, c.files()) {
		t.Fatalf("應只列出一項而不寫入：%+v", report)
	}
	config := filepath.Join(c.runtimeRoot, configFile)
	release, err := Lock(config + ".lock")
	c.must(err)
	done := make(chan error)
	go func() { done <- c.try() }()
	time.Sleep(200 * time.Millisecond)
	c.write(config, strings.Replace(c.read(config), inJSON(c.source.Path), inJSON(c.source.Path)+"-other", 1)) // 撤回的命令也須取得這個鎖
	release()
	if <-done == nil {
		t.Error("授權改變後不應提供內容")
	}

	// 讀取原文也一樣。
	c.write(config, strings.Replace(c.read(config), inJSON(c.source.Path)+"-other", inJSON(c.source.Path), 1))
	read := func() error {
		_, err := ReadHistory(HistoryRequest{RuntimeRoot: c.runtimeRoot, Context: c.request().Context, Here: "linux", Item: c.item})
		return err
	}
	c.must(read())
	release, err = Lock(config + ".lock")
	c.must(err)
	go func() { done <- read() }()
	time.Sleep(200 * time.Millisecond)
	c.write(config, strings.Replace(c.read(config), inJSON(c.source.Path), inJSON(c.source.Path)+"-other", 1))
	release()
	if <-done == nil {
		t.Error("授權改變後不應提供原文")
	}
}

// 命令開始後改接其他記憶庫時，寫入前的核對須拒絕。命令沿用的是原本的一份設定，只比較它就無法發現。
func TestHoldRejectsAnotherLibrary(t *testing.T) {
	c := newCommitCase(t)
	defer BeginCommand()()
	s, err := newImportScan(c.request())
	c.must(err)
	release, err := s.hold()
	c.must(err)
	release()
	config := filepath.Join(c.runtimeRoot, configFile)
	c.write(config, strings.Replace(c.read(config), inJSON(c.library), inJSON(c.library)+"-other", 1))
	var restricted *Restricted
	if release, err = s.hold(); !errors.As(err, &restricted) {
		t.Errorf("應拒絕：%v", err)
	}
	if err == nil {
		release()
	}
}

// 沒有登記判斷依據的項目不能寫入或輸出。這裡直接移除登記，重現某條路徑漏了登記的情況。
func TestUncheckedItemsAreNeverWritten(t *testing.T) {
	c := newCommitCase(t)
	config := filepath.Join(c.runtimeRoot, configFile)
	c.write(config, strings.Replace(c.read(config), "{", `{"preferences":{"history_import":"full"},`, 1))
	dir := t.TempDir()
	c.put(strings.Replace(c.line("user", "2026-02-01", commitWord), `"cwd":""`, `"cwd":`+strconv.Quote(filepath.ToSlash(dir)), 1))
	// 原生筆記的紀錄不記載來源，它的依據只在讀取時得知。
	notes := ImportSource{Format: "claude-memory", Path: filepath.Join(filepath.Dir(c.runtimeRoot), "notes")}
	c.write(filepath.Join(notes.Path, "m", "memory", "合成.md"), "- 合成的筆記\n")
	c.must(AllowImportSource(c.runtimeRoot, notes, true))
	scan := func() *importScan {
		s, err := newImportScan(c.request())
		c.must(err)
		_, err = s.survey()
		c.must(err)
		for _, src := range s.sources {
			c.must(s.read(src, func(*sourceItem, func() string) bool { return false }, s.gap, func(item sourceItem) error { return s.consider(src, item, true) }))
		}
		for _, id := range s.order {
			c.must(s.considerChat(id))
		}
		s.planned = s.plan(s.access, s.entries)
		return s
	}
	before := c.files()
	rejects := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, errUnchecked) {
			t.Errorf("%s 應因沒有核對而停止：%v", what, err)
		}
		if !maps.Equal(before, c.files()) {
			t.Errorf("%s 停止時不應改變檔案", what)
		}
	}
	s := scan()
	if len(s.report.Candidates) != 2 || len(s.planned.created) != 1 {
		t.Fatalf("應有對話與筆記兩項待分類，以及一筆新索引：%+v", s.report)
	}
	note, version, _ := strings.Cut(s.report.Candidates[slices.IndexFunc(s.report.Candidates, func(c Candidate) bool { return !c.Chat })].Refs[0], "@")
	rejects("沒有取得鎖就寫入紀錄", s.update(func(record importRecord) { record[c.item] = importedItem{Seen: "1-1"} }))
	rejects("沒有核對就輸出", s.confirmReport())
	for what, forget := range map[string]func(s *importScan){
		"項目":   func(s *importScan) { delete(s.relied, c.item) },
		"對話":   func(s *importScan) { delete(s.chats, chatHash(commitChat)) },
		"帳號":   func(s *importScan) { delete(s.accounts, c.source.ID()) },
		"工作目錄": func(s *importScan) { delete(s.projects, filepath.ToSlash(dir)) },
	} {
		s := scan()
		forget(s)
		rejects("漏了"+what+"時匯入", s.commit())
		rejects("漏了"+what+"時輸出", s.confirmReport())
	}

	s = scan()
	release, err := s.hold()
	c.must(err)
	rejects("寫入其他項目的紀錄", s.update(func(record importRecord) { record["claude-chat:0000000000000000"] = importedItem{Seen: "1-1"} }))
	release()

	i := &imported{scan: s, items: map[string]string{c.item: "1-1"}}
	delete(s.relied, c.item)
	w, unlock, err := openWriter(c.runtimeRoot, c.request().Context)
	c.must(err)
	_, err = i.recheck(w)
	unlock()
	rejects("保存、略過與排除", err)

	// 筆記的每一項依據各漏掉一次。保存、略過、寫入紀錄與輸出都要停止，沒有漏掉時則全部通過。
	forgets := map[string]func(s *importScan){"": func(*importScan) {}, "項目": func(s *importScan) { delete(s.relied, note) }}
	for _, id := range s.relied[note].sources {
		forgets["來源帳號"] = func(s *importScan) { delete(s.accounts, id) }
	}
	for _, dir := range s.relied[note].dirs {
		forgets["工作目錄"] = func(s *importScan) { delete(s.projects, dir) }
	}
	for _, chat := range s.relied[note].chats {
		forgets["對話"] = func(s *importScan) { delete(s.chats, chat) }
	}
	if forgets["來源帳號"] == nil || !slices.Contains(s.relied[note].sources, notes.ID()) {
		t.Fatalf("筆記應帶著它的來源：%+v", s.relied[note])
	}
	for what, forget := range forgets {
		s := scan()
		forget(s)
		release, err := s.hold()
		c.must(err)
		w, unlock, err := openWriter(c.runtimeRoot, c.request().Context)
		c.must(err)
		recheck := func() error {
			hold, err := (&imported{scan: s, items: map[string]string{note: version}}).recheck(w)
			if err == nil {
				hold()
			}
			return err
		}
		results := map[string]error{"輸出": s.confirmReport()}
		if what != "" { // 沒有漏掉時會真的寫入，由其他測試確認
			results["寫入紀錄"] = s.update(func(record importRecord) { record[note] = importedItem{Seen: version} })
		}
		release()
		results["保存與略過"] = recheck()
		unlock()
		for step, err := range results {
			if what == "" {
				c.must(err)
			} else {
				rejects("筆記漏了"+what+"時"+step, err)
			}
		}
	}

	// 索引描述多個對話時，每一個都要核對。
	s = scan()
	release, err = s.hold()
	c.must(err)
	defer release()
	record := importRecord{"claude-chat:0000000000000000": {Seen: "1-1"}}
	rejects("合併的索引", s.confirmIndexes(record, c.item, "claude-chat:0000000000000000"))
	c.must(s.confirmIndexes(record, c.item, "claude-chat:1111111111111111")) // 其他設備的對話，這台電腦沒有依據
}

// 第一次匯入由多個程序同時執行時，只留下一組金鑰，沒有寫入的一方要求重新執行。
func TestFirstImportsShareOneKey(t *testing.T) {
	c := newCommitCase(t)
	var wait sync.WaitGroup
	results := make([]error, 8)
	for i := range results {
		wait.Go(func() { _, results[i] = Import(c.request()) })
	}
	wait.Wait()
	saved := 0
	for _, err := range results {
		var restricted *Restricted
		if err == nil {
			saved++
		} else if !errors.As(err, &restricted) && !errors.Is(err, errRaced) {
			t.Errorf("非預期的錯誤：%v", err)
		}
	}
	if saved == 0 {
		t.Error("至少應有一個程序完成")
	}
	if c.changed() {
		t.Error("紀錄應由保存的金鑰計算")
	}
	if n := strings.Count(c.read(c.index("")), "munin memory-history"); n != 1 {
		t.Errorf("應只有一筆索引，共 %d 筆", n)
	}
}
