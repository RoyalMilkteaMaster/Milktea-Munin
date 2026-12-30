package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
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
// 命令在取得鎖以前就結束時回傳 false。
// 檔案開啟的通知只有 Linux 的 inotify 提供，macOS 的 kqueue 沒有，因此其他平台沒有對應的測試。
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
// 逐一列舉項目的來歷、每個寫入的呼叫、兩把鎖，以及來源的授權、帳號、專案、工作目錄的歸屬與隨拋辨識的每一種變更。
// 只讀取的呼叫不取得記憶庫的鎖。
func TestImportRechecksSourcesAfterWaiting(t *testing.T) {
	const topic, note = "合成的對話主題", "合成的筆記"
	f := newImport(t)
	idC := idIn(t, munin(t, exitOK, "project-update", "--dir", newProject(t, f.path("work", "c"), "丙"), "--name", "丙"))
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
	former := f.path("work", "former")
	relink := func(target string) func() {
		return func() {
			if err := errors.Join(os.Rename(f.a, former), os.Symlink(f.path("work", target), f.a)); err != nil {
				t.Fatal(err)
			}
		}
	}
	changes := map[string]func(){
		"目錄改為指向隔離專案的連結": relink("b"), "目錄改為指向唯讀專案的連結": relink("c"),
		"目錄移走": func() {
			if err := os.Rename(f.a, former); err != nil {
				t.Fatal(err)
			}
		},
		"目錄改登記到另一個專案": edit(func(c setting) {
			c["project_locations"] = json.RawMessage(strings.ReplaceAll(string(c["project_locations"]), f.idA, idC))
		}),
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
		note  bool // 處理的是筆記，與對話的隨拋紀錄及工作目錄無關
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
		"依來源篩選":     {args: as("memory-import", "--from", "claude-sessions")},
		"依 AI 篩選":   {args: as("memory-import", "--only-ai", "claude")},
	}

	kept := func() map[string]string {
		files := snapshot(t, f.home)
		maps.DeleteFunc(files, func(name, _ string) bool {
			return !strings.HasPrefix(name, "agents-memory/") && name != ".munin/import-record.json" && name != ".munin/import-key"
		})
		return files
	}
	restore := func() {
		if _, err := os.Lstat(f.path("plain-former")); err == nil {
			os.Remove(f.path("plain")) // 只可能是連結
			if err := os.Rename(f.path("plain-former"), f.path("plain")); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := os.Lstat(former); err == nil {
			os.Remove(f.a) // 只可能是連結
			if err := os.Rename(former, f.a); err != nil {
				t.Fatal(err)
			}
		}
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
	// 來歷：這次新讀到的、沿用完成紀錄的，以及來源已不存在、只憑匯入紀錄的。後兩者的索引少了限制，因此匯入時會補回。
	// 另有隔離與唯讀的專案時，歸屬不明的筆記不匯入，因此筆記只在第一種檢查。
	base := initial
	indexes := func() string {
		paths, _ := filepath.Glob(filepath.Join(f.library, "history", "*.md"))
		if len(paths) != 1 {
			t.Fatalf("索引：%q", paths)
		}
		return paths[0]
	}
	others := func() {
		limits("project:"+f.idB, "isolated")()
		limits("project:"+idC, "read-only")()
		if err := os.RemoveAll(f.path("place", "notes", "m")); err != nil {
			t.Fatal(err)
		}
	}
	finished := func() {
		others()
		if err := os.Remove(f.path("place", "chats", "synthetic", conversation(2)+".jsonl")); err != nil {
			t.Fatal(err)
		}
		munin(t, exitOK, as("memory-import-apply", "--item", chat, "--skip")...)
		munin(t, exitOK, as("memory-import")...)
		if record := readFile(t, f.path(".munin", "import-record.json")); !strings.Contains(record, `"done":true`) {
			t.Fatalf("對話應已處理完畢：%s", record)
		}
		index := readFile(t, indexes())
		wantContains(t, index, `"scope":["project:`+f.idA+`"]`)
		write(t, indexes(), strings.Replace(index, `"scope":["project:`+f.idA+`"]`, `"scope":["global"]`, 1))
	}
	// 使用者把 Claude Code 與 Codex 的對話索引合併成一筆。只選取其中一個平台，或另一個平台的來源已撤回時，
	// 改寫這筆索引仍要核對兩個對話，但不能因此擋下沒有任何改變的匯入。
	codex, other := f.path("place", "codex"), chatItem("codex", conversation(3))
	merged := func() {
		if err := errors.Join(os.MkdirAll(f.path("plain"), 0o700), os.Remove(f.path("place", "chats", "synthetic", conversation(2)+".jsonl"))); err != nil {
			t.Fatal(err)
		}
		codexChat(t, codex, 3, f.path("plain"), said{"user", "2026-02-02", "合成的另一個平台對話"})
		munin(t, exitOK, as("memory-import-source", "--allow", "codex-sessions", "--path", codex, "--source-account", "codex/free", "--confirm")...)
		munin(t, exitOK, as("memory-import")...)
		var kept []string
		for _, part := range strings.Split(readFile(t, indexes()), "## ")[1:] {
			if strings.Contains(part, item) {
				kept = append(kept, strings.Replace(part, `"sources":["`+item+`"]`, `"sources":["`+item+`","`+other+`"]`, 1))
			} else if !strings.Contains(part, other) {
				kept = append(kept, part)
			}
		}
		index := "## " + strings.Join(kept, "## ")
		wantContains(t, index, `"sources":["`+item+`","`+other+`"]`, `"scope":["project:`+f.idA+`"]`)
		write(t, indexes(), strings.Replace(index, `"scope":["project:`+f.idA+`"]`, `"scope":["global"]`, 1))
	}
	selective := []string{"一般匯入", "Keeper", "依來源篩選", "依 AI 篩選"}
	another := map[string]func(){ // 合併在同一筆索引的另一個平台的對話
		"另一個平台的對話標為隔離的隨拋": func() {
			write(t, f.path(".munin", "ephemeral-chats", fmt.Sprintf("%x.isolated", sha256.Sum256([]byte(conversation(3))))), "")
		},
		"另一個平台對話的目錄改為指向隔離專案的連結": func() {
			if err := errors.Join(os.Rename(f.path("plain"), f.path("plain-former")), os.Symlink(f.b, f.path("plain"))); err != nil {
				t.Fatal(err)
			}
		},
	}
	origins := []struct {
		name  string
		setup func()
		calls []string // nil 是全部
		more  map[string]func()
	}{
		{"跨平台合併的索引", func() {
			merged()
			limits("project:"+f.idB, "isolated")()
		}, selective, another},
		{"跨平台合併的索引，另一個平台的來源已撤回", func() {
			merged()
			limits("project:"+f.idB, "isolated")()
			sources(func(list []memory.ImportSource) []memory.ImportSource {
				return slices.DeleteFunc(list, func(src memory.ImportSource) bool { return src.Format == "codex-sessions" })
			})()
		}, selective, another},
		{"新讀到", func() {}, nil, nil},
		{"新讀到，另有受限的專案", others, []string{"一般匯入", "Keeper", "保存對話", "--into", "--skip", "--exclude", "--scope", "讀取原文", "--hidden"}, nil},
		{"沿用完成紀錄", finished, []string{"一般匯入", "Keeper", "--exclude", "--scope", "讀取原文", "--hidden"}, nil},
		{"只憑匯入紀錄", func() {
			finished()
			if err := os.Remove(f.path("place", "chats", "synthetic", conversation(1)+".jsonl")); err != nil {
				t.Fatal(err)
			}
		}, []string{"一般匯入", "Keeper", "--exclude", "--scope", "--hidden"}, nil},
	}
	cells, failed := 0, map[string]int{}
	for _, origin := range origins {
		initial = base
		restore()
		origin.setup()
		edit(func(setting) {})()
		initial = snapshot(t, f.home)
		for _, name := range slices.Sorted(maps.Keys(calls)) {
			if origin.calls != nil && !slices.Contains(origin.calls, name) {
				continue
			}
			c := calls[name]
			for _, lock := range []string{"library.lock", "config.json.lock"} {
				if c.reads && lock == "library.lock" {
					continue
				}
				restore()
				before := kept()
				if code, out, ok := waited(c.args, lock, nil); !ok || code != exitOK && code != exitNeedsConfirm {
					t.Fatalf("%s：%s 等待 %s 而沒有變更時應完成，結束碼 %d，等待 %v：\n%s", origin.name, name, lock, code, ok, out)
				} else if !c.reads && sameFiles(before, kept()) {
					t.Fatalf("%s：%s 沒有寫入，不能用來檢查：\n%s", origin.name, name, out)
				}
				every := maps.Clone(changes)
				maps.Copy(every, origin.more)
				for _, change := range slices.Sorted(maps.Keys(every)) {
					if c.note && (strings.HasPrefix(change, "對話") || strings.HasPrefix(change, "目錄")) {
						continue
					}
					cells++
					code, out, ok := waited(c.args, lock, every[change])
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
					case strings.Contains(out, f.idB) || strings.Contains(out, idC):
						problem = "停止但說出了其他專案的識別"
					}
					if problem != "" {
						failed[origin.name+"："+name]++
						t.Errorf("%s：%s，等待 %s 時%s：%s，結束碼 %d", origin.name, name, lock, change, problem, code)
					}
				}
			}
		}
	}
	restore()
	sum := 0
	for _, n := range failed {
		sum += n
	}
	t.Log(fmt.Sprintf("共 %d 格，%d 格不成立：%v", cells, sum, failed))
}

// 來源的工作目錄有四種影響授權的狀態：不存在、存在而不屬於任何專案、存在而屬於某個專案、存在但歸屬不明。
// 「不存在」沿用先前紀錄的專案，「歸屬不明」套用最嚴的限制，兩者辨識出的專案都是空的，因此狀態本身也要比較。
// 命令等待鎖的期間，在任兩種狀態之間改變都要停止，匯入紀錄與索引不變。
func TestDirectoryStateChangesStopAfterWaiting(t *testing.T) {
	f := newImport(t)
	as := func(name string, args ...string) []string {
		return append([]string{name, "--ai", "none", "--account", "none", "--project", "none"}, args...)
	}
	dir, chats := newProject(t, f.path("place", "w"), "丁"), f.path("src")
	claudeChat(t, chats, 1, dir, said{"user", "2026-02-02", "合成的對話"})
	allow(t, "claude-sessions", chats)
	prefer(t, "history_import=full")
	ref := itemRefs.FindStringSubmatch(munin(t, exitOK, as("memory-import")...))
	if ref == nil {
		t.Fatal("沒有列出對話")
	}
	item := chatItem("claude", conversation(1))
	munin(t, exitOK, as("memory-import-apply", "--item", strings.Fields(ref[1])[0], "--skip")...)
	munin(t, exitOK, as("memory-import")...) // 紀錄記載的是不屬於任何專案
	owner := idIn(t, munin(t, exitOK, "project-update", "--dir", dir, "--name", "丁"))
	named := idIn(t, munin(t, exitOK, "project-update", "--dir", newProject(t, f.path("other", "w"), "同名"), "--name", "w"))
	claudeChat(t, chats, 2, f.a, said{"user", "2026-02-03", "還沒有匯入的對話"})

	// 三份設定只差目錄的登記與同名專案的限制，其他位元組相同。
	configPath := f.path(".munin", "config.json")
	config := func(registered, isolated bool) string {
		all := map[string]json.RawMessage{}
		if err := json.Unmarshal([]byte(readFile(t, configPath)), &all); err != nil {
			t.Fatal(err)
		}
		var locations []map[string]any
		json.Unmarshal(all["project_locations"], &locations)
		if !registered {
			locations = slices.DeleteFunc(locations, func(l map[string]any) bool { return l["project"] == owner })
		}
		all["project_locations"] = json.RawMessage(jsonLine(locations))
		if isolated {
			all["access_limits"] = json.RawMessage(jsonLine(map[string]string{"project:" + named: "isolated"}))
		}
		return jsonLine(all)
	}
	registered, unregistered, isolated := config(true, false), config(false, false), config(false, true)
	overview := func(id string) string { return filepath.Join(f.library, "project-overviews", id+".md") }
	texts := map[string]string{owner: readFile(t, overview(owner)), named: readFile(t, overview(named))}
	initial := snapshot(t, f.home)
	type state struct {
		name            string
		exists          bool
		settings        string
		owned, sameName bool // 目錄登記的專案與同名專案的概覽在不在記憶庫
	}
	missing := state{"不存在", false, unregistered, false, false}
	states := []state{
		missing,
		{"不屬於任何專案", true, unregistered, false, false},
		{"屬於某個專案", true, registered, true, false},
		{"歸屬不明", true, unregistered, false, true},
	}
	present := func(exists bool) {
		_, err := os.Stat(dir)
		if exists && err != nil {
			err = os.Rename(dir+"-gone", dir)
		} else if !exists && err == nil {
			err = os.Rename(dir, dir+"-gone")
		} else {
			err = nil
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	library := func(s state) {
		for id, in := range map[string]bool{owner: s.owned, named: s.sameName} {
			if in {
				write(t, overview(id), texts[id])
			} else if err := os.Remove(overview(id)); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
		}
	}
	set := func(s state) {
		present(true)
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
		write(t, configPath, s.settings)
		library(s)
		present(s.exists)
	}
	// 目錄消失時只移走目錄，設定與記憶庫不變，才是由目錄的狀態發現的。
	change := func(to state) func() {
		return func() {
			if to.exists {
				write(t, configPath, to.settings)
				library(to)
			}
			present(to.exists)
		}
	}
	kept := func() map[string]string {
		files := snapshot(t, f.home)
		maps.DeleteFunc(files, func(name, _ string) bool {
			return !strings.HasPrefix(name, "agents-memory/history/") && name != ".munin/import-record.json"
		})
		return files
	}
	waited := func(args []string, lock string, change func()) (code int, ok bool) {
		wait, release := heldLock(t, f.path(".munin", lock))
		done := make(chan struct{})
		go func() {
			defer close(done)
			code, _ = call(args...)
		}()
		if ok = wait(done); ok && change != nil {
			change()
		}
		release()
		<-done
		return code, ok
	}
	type transition struct{ from, to state }
	var transitions []transition
	for _, from := range states {
		for _, to := range states {
			if from.name != to.name {
				transitions = append(transitions, transition{from, to})
			}
		}
	}
	// Reviewer 的重現：目錄不存在時沿用紀錄而可以排除，重新出現後可能屬於隔離的同名專案。
	transitions = append(transitions, transition{state{"不存在，同名的專案已隔離", false, isolated, false, true}, state{"歸屬不明，可能屬於隔離的專案", true, isolated, false, true}})
	calls := map[string][]string{"--exclude": as("memory-import-apply", "--item", item, "--exclude"), "一般匯入": as("memory-import")}
	cells, failed := 0, 0
	for _, name := range slices.Sorted(maps.Keys(calls)) {
		for _, lock := range []string{"library.lock", "config.json.lock"} {
			for _, move := range transitions {
				set(move.from)
				before := kept()
				if code, ok := waited(calls[name], lock, nil); !ok || code != exitOK || sameFiles(before, kept()) {
					t.Fatalf("%s 在目錄%s而沒有改變時應完成並寫入，結束碼 %d，等待 %v", name, move.from.name, code, ok)
				}
				set(move.from)
				cells++
				if code, ok := waited(calls[name], lock, change(move.to)); !ok || code == exitOK || code == exitNeedsConfirm || !sameFiles(before, kept()) {
					failed++
					t.Errorf("%s，等待 %s 時目錄由「%s」變成「%s」：應停止而不寫入，結束碼 %d，等待 %v", name, lock, move.from.name, move.to.name, code, ok)
				}
			}
		}
	}
	t.Logf("共 %d 格，%d 格不成立", cells, failed)
}
