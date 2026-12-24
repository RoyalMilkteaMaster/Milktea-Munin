package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"milktea-munin/memory"
)

// heldLock 持有 path，直到呼叫 release。wait 確認另一個命令已在等待：它第二次開啟鎖檔時，第一次必定沒有取得。
// 命令在取得鎖以前就結束時回傳 false。只有 Linux 的做法，其他平台沒有對應的測試。
func heldLock(t *testing.T, path string) (wait func(done <-chan struct{}) bool, release func()) {
	t.Helper()
	release, err := memory.Lock(path)
	if err != nil {
		t.Fatal(err)
	}
	watch, err := syscall.InotifyInit1(syscall.IN_CLOEXEC | syscall.IN_NONBLOCK)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := syscall.InotifyAddWatch(watch, path, syscall.IN_OPEN); err != nil {
		t.Fatal(err)
	}
	return func(done <-chan struct{}) bool {
		defer syscall.Close(watch)
		for opened := 0; opened < 2; { // 每次嘗試相隔 20 毫秒，不會合併成一個事件
			if n, _ := syscall.Read(watch, make([]byte, syscall.SizeofInotifyEvent)); n > 0 {
				opened++
				continue
			}
			select {
			case <-done:
				return false
			case <-time.After(time.Millisecond):
			}
		}
		return true
	}, release
}

// 匯入的命令等待鎖的期間，來源不再能寫入或讀取時都要停止，記憶庫、索引與匯入紀錄逐位元組不變。
// 逐一列舉每個寫入的呼叫、兩把鎖，以及來源的授權、帳號、專案與隨拋辨識的每一種變更。只讀取的呼叫不取得記憶庫的鎖。
func TestImportRechecksSourcesAfterWaiting(t *testing.T) {
	const topic, note = "合成的對話主題", "合成的筆記"
	f := newImport(t)
	useTerminal(t, true)
	chats, notes := f.path("place", "chats"), f.path("place", "notes")
	marker := f.path("place", "CLAUDE.md")
	write(t, marker, memory.GuidanceMarker+" -->\n")
	if err := memory.ConnectAccount(f.path(".munin"), marker, "claude/free"); err != nil {
		t.Fatal(err)
	}
	claudeChat(t, chats, 1, f.a, said{"user", "2026-02-02", topic})
	write(t, filepath.Join(notes, "m", "memory", "合成.md"), "- "+note+"\n- 密碼 x\n")
	allow(t, "claude-sessions", chats)
	allow(t, "claude-memory", notes)
	prefer(t, "history_import=full")
	munin(t, exitOK, "memory-access", "--limit", "account:claude/locked=isolated", "--limit", "account:claude/viewer=read-only")
	// 目前的對話不受來源的限制，因此被拒絕只可能來自對來源的核對。
	as := func(name string, args ...string) []string {
		return append([]string{name, "--ai", "none", "--account", "none", "--project", "none"}, args...)
	}
	munin(t, exitOK, as("memory-write", preference("既有偏好", "既有內容")...)...)
	old := stored(t, f.library, "active")[0]
	out := munin(t, exitOK, as("memory-import")...)
	item := chatItem("claude", conversation(1))
	ref := func(prefix string) string {
		_, rest, found := strings.Cut(out, "代號："+prefix)
		if !found {
			t.Fatalf("沒有列出 %s：\n%s", prefix, out)
		}
		return prefix + strings.Fields(rest)[0]
	}
	chat, noted := ref(item+"@"), ref("claude-memory:")
	where := whereCommand.FindStringSubmatch(munin(t, exitOK, as("memory-import", "--hidden")...))
	if where == nil {
		t.Fatal("沒有列出找到檔案的命令")
	}
	claudeChat(t, chats, 2, f.a, said{"user", "2026-02-03", topic + "二"}) // 還沒有匯入

	type setting = map[string]json.RawMessage
	edit := func(change func(setting)) func() {
		return func() {
			config := setting{}
			path := f.path(".munin", "config.json")
			if err := json.Unmarshal([]byte(readFile(t, path)), &config); err != nil {
				t.Fatal(err)
			}
			change(config)
			write(t, path, jsonLine(config))
		}
	}
	edit(func(setting) {})() // 之後改變一項時，其他設定的位元組才不會因重新排版而不同
	initial := snapshot(t, f.home)
	limits := func(target, level string) func() {
		return edit(func(c setting) {
			all := map[string]string{}
			json.Unmarshal(c["access_limits"], &all)
			all[target] = level
			c["access_limits"] = json.RawMessage(jsonLine(all))
		})
	}
	account := func(id string) func() {
		return edit(func(c setting) {
			accounts := map[string]string{}
			json.Unmarshal(c["connected_accounts"], &accounts)
			for folder := range accounts {
				if accounts[folder] = id; id == "" {
					delete(accounts, folder)
				}
			}
			c["connected_accounts"] = json.RawMessage(jsonLine(accounts))
		})
	}
	sources := func(change func([]memory.ImportSource) []memory.ImportSource) func() {
		return edit(func(c setting) {
			var list []memory.ImportSource
			json.Unmarshal(c["import_sources"], &list)
			c["import_sources"] = json.RawMessage(jsonLine(change(list)))
		})
	}
	ephemeral := func(level memory.Level) func() {
		return func() { // 與那個對話首次執行 Munin 時留下的紀錄相同
			_, err := memory.OpenAccess(f.path(".munin"), memory.Context{AI: "claude", Account: memory.None, Project: memory.None, Conversation: conversation(1), Ephemeral: "1"})
			if err != nil {
				t.Fatal(err)
			}
			records, _ := filepath.Glob(f.path(".munin", "ephemeral-chats", "*"))
			if len(records) != 1 {
				t.Fatalf("隨拋紀錄：%q", records)
			}
			if err := os.Rename(records[0], strings.TrimSuffix(records[0], filepath.Ext(records[0]))+"."+level.String()); err != nil {
				t.Fatal(err)
			}
		}
	}
	changes := map[string]func(){
		"帳號限制改為隔離": limits("account:claude/free", "isolated"), "帳號限制改為唯讀": limits("account:claude/free", "read-only"),
		"改屬隔離的帳號": account("claude/locked"), "改屬唯讀的帳號": account("claude/viewer"), "帳號解除接入": account(""),
		"接入標記移除": func() {
			if err := os.Remove(marker); err != nil {
				t.Fatal(err)
			}
		},
		"專案改為隔離": limits("project:"+f.idA, "isolated"), "專案改為唯讀": limits("project:"+f.idA, "read-only"),
		"對話標為隔離的隨拋": ephemeral(memory.Isolated), "對話標為唯讀的隨拋": ephemeral(memory.ReadOnly),
		"來源授權移除": sources(func([]memory.ImportSource) []memory.ImportSource { return nil }),
		"來源只含另一個專案": sources(func(list []memory.ImportSource) []memory.ImportSource {
			for i := range list {
				list[i].Projects = []string{f.idB}
			}
			return list
		}),
	}
	new := func(ref string) []string {
		return as("memory-import-apply", append([]string{"--item", ref}, asPreference("global", "新偏好", "新內容")...)...)
	}
	calls := map[string]struct {
		args  []string // nil 是 Keeper 的工作
		reads bool
		note  bool // 處理的是筆記，與對話的隨拋紀錄無關
	}{
		"一般匯入":      {args: as("memory-import")},
		"Keeper":    {},
		"保存對話":      {args: new(chat)},
		"保存筆記":      {args: new(noted), note: true},
		"--into":    {args: as("memory-import-apply", "--item", chat, "--into", old.ID, "--seen", old.Version(), "--body", "改寫後的內容", "--correction")},
		"--skip":    {args: as("memory-import-apply", "--item", chat, "--skip")},
		"略過筆記":      {args: as("memory-import-apply", "--item", noted, "--skip"), note: true},
		"--exclude": {args: as("memory-import-apply", "--item", item, "--exclude")},
		"--scope":   {args: as("memory-import-apply", "--item", item, "--scope", "project:"+f.idA, "--scope", "domain:synthetic", "--confirm")},
		"讀取原文":      {args: as("memory-history", item), reads: true},
		"--hidden":  {args: as("memory-import", "--hidden"), reads: true},
		"--where":   {args: as("memory-import", "--where", where[1]), reads: true},
	}

	kept := func() map[string]string {
		files := snapshot(t, f.home)
		maps.DeleteFunc(files, func(name, _ string) bool {
			return !strings.HasPrefix(name, "agents-memory/") && name != ".munin/import-record.json" && name != ".munin/import-key"
		})
		return files
	}
	restore := func() {
		for name := range snapshot(t, f.home) {
			if _, ok := initial[name]; !ok && !strings.HasSuffix(name, "/") {
				os.Remove(f.path(filepath.FromSlash(name)))
			}
		}
		for name, text := range initial {
			if !strings.HasSuffix(name, "/") {
				write(t, f.path(filepath.FromSlash(name)), text)
			}
		}
	}
	// waited 執行一次，等它開始等待 lock 以後才改變。沒有等待時回傳 false。
	waited := func(args []string, lock string, change func()) (code int, out string, ok bool) {
		restore()
		wait, release := heldLock(t, f.path(".munin", lock))
		done := make(chan struct{})
		go func() {
			defer close(done)
			if args != nil {
				code, out = call(args...)
			} else if _, err := keeperJobs["history-index"].Run(t.Context()); err != nil {
				code, out = exitFailed, err.Error()
			}
		}()
		ok = wait(done)
		if ok && change != nil {
			change()
		}
		release()
		<-done
		return code, out, ok
	}
	cells, failed := 0, map[string]int{}
	for _, name := range slices.Sorted(maps.Keys(calls)) {
		c := calls[name]
		for _, lock := range []string{"library.lock", "config.json.lock"} {
			if c.reads && lock == "library.lock" {
				continue
			}
			restore()
			before := kept()
			if code, out, ok := waited(c.args, lock, nil); !ok || code != exitOK && code != exitNeedsConfirm {
				t.Fatalf("%s 等待 %s 而沒有變更時應完成，結束碼 %d，等待 %v：\n%s", name, lock, code, ok, out)
			} else if !c.reads && sameFiles(before, kept()) {
				t.Fatalf("%s 沒有寫入，不能用來檢查：\n%s", name, out)
			}
			for _, change := range slices.Sorted(maps.Keys(changes)) {
				if c.note && strings.HasPrefix(change, "對話") {
					continue
				}
				cells++
				code, out, ok := waited(c.args, lock, changes[change])
				problem := ""
				switch {
				case !ok:
					problem = "沒有等待鎖"
				case code == exitOK || code == exitNeedsConfirm:
					problem = "沒有停止"
				case !sameFiles(before, kept()):
					problem = "停止但改變了記憶庫或匯入紀錄"
				case strings.Contains(out, topic) || strings.Contains(out, note) || strings.Contains(out, "合成.md"):
					problem = "停止但輸出了來源"
				}
				if problem != "" {
					failed[name]++
					t.Errorf("%s，等待 %s 時%s：%s，結束碼 %d", name, lock, change, problem, code)
				}
			}
		}
	}
	sum := 0
	for _, n := range failed {
		sum += n
	}
	t.Log(fmt.Sprintf("共 %d 格，%d 格不成立：%v", cells, sum, failed))
}
