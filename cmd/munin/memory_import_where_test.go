package main

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"milktea-munin/keeper"
	"milktea-munin/memory"
)

var whereCommand = regexp.MustCompile(`(?m)^  找到檔案：munin memory-import --where ([0-9a-f]{16})$`)

// B13、D11：短碼只對應目前仍會列出的檔案，每次都重新核對。
func TestWhereFindsOnlyWhatIsStillListed(t *testing.T) {
	const secret = "- 先備份\n- 密碼 x\n"
	where := func(t *testing.T, want int, code string) string {
		t.Helper()
		var out, problems strings.Builder
		if got := run([]string{"memory-import", "--where", code}, &out, &problems); got != want {
			t.Fatalf("結束碼 %d，應為 %d：%s%s", got, want, out.String(), problems.String())
		}
		if want != exitOK {
			wantLacks(t, out.String()+problems.String(), "n.md", "/source")
		}
		return strings.TrimSuffix(out.String(), "\n")
	}
	codes := func(t *testing.T) (list []string) {
		t.Helper()
		for _, m := range whereCommand.FindAllStringSubmatch(munin(t, exitOK, "memory-import", "--hidden"), -1) {
			list = append(list, m[1])
		}
		return list
	}
	setup := func(t *testing.T) (f importFixture, path, code string) {
		useTerminal(t, true)
		f = newImport(t)
		path = f.path("source", "m", "memory", "n.md")
		write(t, path, secret)
		allow(t, "claude-memory", f.path("source"))
		munin(t, exitOK, "memory-import")
		return f, path, codes(t)[0]
	}

	t.Run("名稱結尾的換行與敏感的位置", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("這些檔名在 Windows 無效")
		}
		useTerminal(t, true)
		f := newImport(t)
		var want []string
		for _, folder := range []string{"work", "work\n"} { // shell 的指令替換會去除結尾的換行
			path := f.path("密碼 notes", folder, "memory", "n.md")
			write(t, path, "密碼 "+strconv.Quote(folder)+"\n")
			want = append(want, path)
		}
		allow(t, "claude-memory", f.path("密碼 notes"))
		if out := munin(t, exitOK, "memory-import", "--hidden"); whereCommand.MatchString(out) || !strings.Contains(out, "先執行一次 munin memory-import") {
			t.Errorf("還沒有金鑰時應提示先匯入：\n%s", out)
		}
		if _, err := os.Stat(f.path(".munin", "import-key")); err == nil {
			t.Error("只列出位置不應產生金鑰")
		}
		munin(t, exitOK, "memory-import")
		out := munin(t, exitOK, "memory-import", "--hidden")
		wantLacks(t, out, "密碼 notes")
		list := codes(t)
		if len(list) != 2 || list[0] == list[1] {
			t.Fatalf("每個檔案各有一個短碼：%v", list)
		}
		if got := where(t, exitOK, list[0]); got != want[0] {
			t.Errorf("應為 %q：%q", want[0], got)
		}
		if got := where(t, exitOK, list[1]); got != strconv.Quote(want[1]) {
			t.Errorf("不可列印的字元應跳脫 %q：%q", want[1], got)
		}
	})
	t.Run("名稱含有明確的憑證", func(t *testing.T) {
		f, path, _ := setup(t)
		name := "ghp_" + strings.Repeat("x", 20) + ".md"
		if err := os.Rename(path, filepath.Join(filepath.Dir(path), name)); err != nil {
			t.Fatal(err)
		}
		var out, problems strings.Builder
		if got := run([]string{"memory-import", "--where", codes(t)[0]}, &out, &problems); got != exitFailed || out.Len() > 0 {
			t.Errorf("結束碼 %d：%s", got, out.String())
		}
		wantContains(t, problems.String(), "無法顯示", "依名稱排序第 N 個")
		wantLacks(t, problems.String(), "ghp_", f.path())
		wantContains(t, munin(t, exitOK, "memory-import", "--hidden"), "依名稱排序第 1 個")
	})
	t.Run("不是終端機", func(t *testing.T) {
		_, path, code := setup(t)
		useTerminal(t, false)
		var out, problems strings.Builder
		if got := run([]string{"memory-import", "--where", code}, &out, &problems); got != exitFailed || out.Len() > 0 {
			t.Errorf("結束碼 %d：%s", got, out.String())
		}
		wantContains(t, problems.String(), "自己的終端機")
		wantLacks(t, problems.String(), path)
	})
	t.Run("短碼不符", func(t *testing.T) {
		setup(t)
		for _, code := range []string{"0000000000000000", "x", " "} {
			where(t, exitUsage, code)
		}
		munin(t, exitUsage, "memory-import", "--where", "0000000000000000", "--hidden")
	})
	for name, change := range map[string]func(f importFixture, t *testing.T, path string){
		"撤回授權": func(f importFixture, t *testing.T, path string) {
			id := regexp.MustCompile(`(?m)^  ([0-9a-f]{8})  `).FindStringSubmatch(munin(t, exitOK, "memory-import-source"))[1]
			munin(t, exitOK, "memory-import-source", "--remove", id)
		},
		"隔離": func(f importFixture, t *testing.T, path string) {
			munin(t, exitOK, "memory-access", "--limit", "ai:claude=isolated")
		},
		"改名": func(f importFixture, t *testing.T, path string) {
			if err := os.Rename(path, filepath.Join(filepath.Dir(path), "o.md")); err != nil {
				t.Fatal(err)
			}
		},
		"不再有遮蔽":   func(f importFixture, t *testing.T, path string) { write(t, path, "- 先備份\n") },
		"金鑰已重新產生": func(f importFixture, t *testing.T, path string) { os.Remove(f.path(".munin", "import-key")) },
	} {
		t.Run(name, func(t *testing.T) {
			f, path, code := setup(t)
			change(f, t, path)
			want := exitUsage
			if name == "隔離" {
				want = exitFailed
			}
			where(t, want, code)
		})
	}
	t.Run("排除", func(t *testing.T) {
		useTerminal(t, true)
		f := newImport(t)
		path := f.path("export", "conversations-二.json")
		write(t, path, `[{"uuid":"`+conversation(1)+`","name":"","chat_messages":[{"sender":"human","text":"先備份"},{"sender":"human","text":"密碼是什麼？"}]}]`)
		allow(t, "claude-export", f.path("export"))
		munin(t, exitOK, "memory-import")
		code := codes(t)[0]
		if got := where(t, exitOK, code); got != path {
			t.Errorf("應為 %s：%s", path, got)
		}
		apply(t, exitOK, []string{chatItem("claude", conversation(1))}, "--exclude")
		where(t, exitUsage, code)
	})
	t.Run("重新排序", func(t *testing.T) { // 順序改變後，短碼仍指向同一個檔案
		_, path, code := setup(t)
		write(t, filepath.Join(filepath.Dir(path), "a.md"), "- 一般\n")
		if got := where(t, exitOK, code); got != path {
			t.Errorf("應為 %s：%s", path, got)
		}
	})
}

// N6：使用者合併的索引描述多個對話，不自動改寫，其中一個有未提供的內容時不顯示標題。
func TestMergedIndexesAreNotRewritten(t *testing.T) {
	c := newChats(t, false)
	first := claudeLines("", said{"user", "2026-02-01", "第一個主題"})
	c.put("one", first)
	other := c.path("one", "x", conversation(2)+".jsonl")
	write(t, other, claudeLines("", said{"user", "2026-02-01", "第二個主題"}))
	c.update()
	doc := memory.ParseDocument([]byte(readFile(t, c.indexFile())))
	second := chatItem("claude", conversation(2))
	merged := readFile(t, c.indexFile())
	for _, e := range doc.Entries() { // 留下第一筆，並加上第二個對話
		if e.Sources[0] == second {
			from := strings.Index(merged, "## "+e.Title+"\n<!-- munin {\"id\":\""+e.ID)
			end := strings.Index(merged[from+3:], "\n## ")
			if end < 0 {
				merged = merged[:from]
			} else {
				merged = merged[:from] + merged[from+3+end+1:]
			}
		}
	}
	merged = strings.Replace(merged, `"sources":["`+c.item+`"]`, `"sources":["`+c.item+`","`+second+`"]`, 1)
	write(t, c.indexFile(), strings.Replace(merged, "## "+generic, "## 合併的標題", 1))
	before := readFile(t, c.indexFile())
	wantContains(t, c.search("合併的標題"), "合併的標題\n")
	for range 2 {
		c.update()
		if readFile(t, c.indexFile()) != before {
			t.Fatalf("合併的索引被改寫：\n%s", readFile(t, c.indexFile()))
		}
	}
	write(t, other, claudeLines("", said{"user", "2026-02-01", "第二個主題"}, said{"user", "2026-02-02", "續談"})+titleLine("資料庫密碼"))
	c.update()
	if readFile(t, c.indexFile()) != before {
		t.Error("合併的索引不應改寫")
	}
	wantContains(t, c.search("合併的標題"), "沒有找到")
	out := c.search(second)
	wantContains(t, out, "："+"第一個主題") // 沒有遮蔽的那一個仍可搜尋
	wantLacks(t, out, "合併的標題", "第二個主題")

	// 其中任一個對話改變都不改寫，包含列在最前面的。
	c.put("one", first+claudeLines("", said{"user", "2026-02-03", "後續"}))
	c.update()
	if readFile(t, c.indexFile()) != before {
		t.Errorf("合併的索引不應改寫：\n%s", readFile(t, c.indexFile()))
	}

	// 合併的索引上的限制不知道屬於哪一個對話，不記到其中任何一個。
	write(t, c.indexFile(), strings.Replace(before, `"scope":["global"]`, `"scope":["project:`+c.idB+`"]`, 1))
	c.update()
	if scope := c.record()["scope"]; scope != nil {
		t.Errorf("對話不應得到合併索引的限制：%v", scope)
	}
	// 另一個對話仍需要的限制不能移除。
	write(t, other, claudeLines(c.b, said{"user", "2026-02-01", "第二個主題"}))
	c.update()
	limit := []string{"memory-import-apply", "--item", c.item, "--scope", "global", "--confirm"}
	wantContains(t, munin(t, exitUsage, limit...), "還包含其他對話")
	wantContains(t, readFile(t, c.indexFile()), "project:"+c.idB)
}

// 未完成的核對與待決事項分開顯示。只用 Keeper 時，來源恢復後也會歸零。
func TestKeeperShowsUnfinishedChecksSeparately(t *testing.T) {
	c := newChats(t, true)
	prefer(t, "history_import=full")
	original := keeperSchedulers
	keeperSchedulers = func() []keeper.Scheduler { return []keeper.Scheduler{noScheduler{}} }
	t.Cleanup(func() { keeperSchedulers = original })
	enable := func() *keeper.Keeper {
		k, err := newKeeper(c.path(".munin"))
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	if _, err := enable().Apply(keeper.Settings{Enabled: true, Custom: map[string]string{"import": "1h"}}); err != nil {
		t.Fatal(err)
	}
	state := c.path(".munin", "keeper", "state.json")
	wake := func() {
		t.Helper()
		// 讓工作再次到期，保留先前的數量。
		if text, err := os.ReadFile(state); err == nil {
			write(t, state, regexp.MustCompile(`"last_run":\s*"[^"]*",?`).ReplaceAllString(string(text), ""))
		}
		keeperCommand(t, exitFailed, "keeper-run", "--scheduler", "orca", "--runtime-root", c.path(".munin"))
	}
	open := claudeLines("", said{"user", "2026-02-01", "偏好深色主題"})
	c.put("one", open+"{毀損\n")
	write(t, c.path("one", "x", conversation(2)+".jsonl"), open)
	wake()
	status := keeperCommand(t, exitOK, "keeper-status")
	wantContains(t, status, "（1 項）", "（未完成安全核對 1 項）")
	wantLacks(t, status, "深色", c.item)
	wantContains(t, munin(t, exitOK, "notices"), "待決：history-index 1 項", "未完成安全核對：history-index 1 項")

	// 撤回與恢復都不一定有要寫入的內容，數量仍須歸零。
	c.move("one", "gone")
	c.put("two", open)
	wake()
	c.revoke("claude-sessions")
	wake()
	wantLacks(t, keeperCommand(t, exitOK, "keeper-status"), "未完成")
	wantLacks(t, readFile(t, state), "unfinished")

	// 使用者匯入後立即更新，不必等下次喚醒。
	c.put("two", open+"{毀損\n")
	wake()
	munin(t, exitOK, "memory-import")
	wantContains(t, keeperCommand(t, exitOK, "keeper-status"), "（未完成安全核對 1 項）")
	c.put("two", open)
	munin(t, exitOK, "memory-import")
	wantLacks(t, keeperCommand(t, exitOK, "keeper-status"), "未完成")
}
