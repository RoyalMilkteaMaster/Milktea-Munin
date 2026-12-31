package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"milktea-munin/keeper"
	"milktea-munin/memory"
	"milktea-munin/tests/hosttrap"
)

// 這裡是歷次審查提出的操作順序，逐一以使用者與 Keeper 兩條路徑執行。規則見 docs/memory-import.md。

const echo = "ExampleOnlyEcho"

// useTerminal 決定命令的輸出是不是使用者的終端機。
func useTerminal(t *testing.T, yes bool) {
	original := isTerminal
	isTerminal = func(io.Writer) bool { return yes }
	t.Cleanup(func() { isTerminal = original })
}

// checkJob 執行 Keeper 的預檢。沒有變動時可以另外回報目前的數量。
func checkJob(t *testing.T, name string) (changed bool) {
	t.Helper()
	changed, err := keeperJobs[name].Check(t.Context())
	var same *keeper.Unchanged
	if err != nil && (changed || !errors.As(err, &same)) {
		t.Fatalf("預檢失敗：%v %v", changed, err)
	}
	return changed
}

func fullHash(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func titleLine(text string) string {
	return jsonLine(map[string]any{"type": "ai-title", "aiTitle": text})
}

func chatItem(tag, conversation string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(conversation)))
	return tag + "-chat:" + hex.EncodeToString(sum[:8])
}

// chats 是兩個授權來源中的同一個對話，one 與 two 都是資料夾。
type chats struct {
	*testing.T
	importFixture
	keeper bool
	item   string
	out    string
}

func newChats(t *testing.T, keeper bool) *chats {
	c := &chats{T: t, importFixture: newImport(t), keeper: keeper, item: chatItem("claude", conversation(1))}
	for _, dir := range []string{"one", "two"} {
		if err := os.MkdirAll(c.path(dir, "x"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	allow(t, "claude-sessions", c.path("one"))
	allow(t, "orca-claude", c.path("two"))
	return c
}

func (c *chats) file(dir string) string { return c.path(dir, "x", conversation(1)+".jsonl") }

// put 寫入一份副本，修改時間固定。
func (c *chats) put(dir, text string) {
	c.Helper()
	write(c.T, c.file(dir), text)
	if err := os.Chtimes(c.file(dir), time.Unix(0, 0), time.Unix(0, 0)); err != nil {
		c.Fatal(err)
	}
}

func (c *chats) move(from, to string) {
	c.Helper()
	if err := os.Rename(c.path(from), c.path(to)); err != nil {
		c.Fatal(err)
	}
}

func (c *chats) link(dir, target string) {
	c.Helper()
	if err := os.Remove(c.file(dir)); err != nil {
		c.Fatal(err)
	}
	if err := os.Symlink(target, c.file(dir)); err != nil {
		c.Skip("無法建立連結")
	}
}

// update 執行一次匯入。沒有指定條件時依 keeper 選擇路徑，並核對預檢與實際執行一致。
func (c *chats) update(args ...string) {
	c.Helper()
	if !c.keeper || len(args) > 0 {
		c.out = munin(c.T, exitOK, append([]string{"memory-import"}, args...)...)
		return
	}
	job := keeperJobs["history-index"]
	before := snapshot(c.T, c.home)
	changed := checkJob(c.T, "history-index")
	if !sameFiles(before, snapshot(c.T, c.home)) {
		c.Fatal("預檢寫入了檔案")
	}
	outcome, err := job.Run(c.Context())
	if err != nil {
		c.Fatal(err)
	}
	if written := !sameFiles(before, snapshot(c.T, c.home)); changed != (written || outcome.Decisions > 0) {
		c.Errorf("預檢回報 %v，實際寫入 %v，待分類 %d 項", changed, written, outcome.Decisions)
	}
	c.out = ""
}

func (c *chats) search(terms ...string) string {
	c.Helper()
	return munin(c.T, exitOK, append([]string{"memory-search", "--project", c.idA, "--deep"}, terms...)...)
}

// record 是增量紀錄中這個對話的一項。
func (c *chats) record() map[string]any {
	c.Helper()
	var record map[string]map[string]any
	if err := json.Unmarshal([]byte(readFile(c.T, c.path(".munin", "import-record.json"))), &record); err != nil {
		c.Fatal(err)
	}
	return record[c.item]
}

func (c *chats) editRecord(change func(record map[string]map[string]any)) {
	c.Helper()
	path := c.path(".munin", "import-record.json")
	var record map[string]map[string]any
	if err := json.Unmarshal([]byte(readFile(c.T, path)), &record); err != nil {
		c.Fatal(err)
	}
	change(record)
	write(c.T, path, jsonLine(record))
}

// history 讀取原文，不論能不能提供。
func (c *chats) history() string {
	var out strings.Builder
	run([]string{"memory-history", c.item}, &out, &out)
	return out.String()
}

// visible 匯入後，值可以由搜尋與原文取得，記憶庫的檔案則從不包含它。
func (c *chats) visible(args ...string) {
	c.Helper()
	c.update(args...)
	c.shows(echo)
	wantContains(c.T, c.history(), echo)
}

func (c *chats) shows(text string) {
	c.Helper()
	wantContains(c.T, c.search(text), "："+text)
	for name, content := range snapshot(c.T, c.library) {
		wantLacks(c.T, name+content, text)
	}
}

// hidden 匯入後，任何輸出、記憶庫與紀錄都沒有這個值。
func (c *chats) hidden(args ...string) {
	c.Helper()
	c.update(args...)
	c.secret()
}

func (c *chats) secret() {
	c.Helper()
	found := c.search(echo)
	wantContains(c.T, found, "沒有找到")
	texts := []string{c.out, found, c.search(c.item), c.history(), munin(c.T, exitOK, "memory-import", "--hidden"), fmt.Sprint(c.record())}
	for name, content := range snapshot(c.T, c.library) {
		texts = append(texts, name+content)
	}
	for _, text := range texts {
		wantLacks(c.T, text, echo)
	}
}

var unfinishedLine = regexp.MustCompile(`\A未完成安全核對：(\d+) 項\n`)

// unfinished 是目前沒有完成的安全核對，0 時沒有這一行。
func (c *chats) unfinished(want int) string {
	c.Helper()
	out := munin(c.T, exitOK, "memory-import")
	got := "0"
	if m := unfinishedLine.FindStringSubmatch(out); m != nil {
		got = m[1]
	}
	if got != fmt.Sprint(want) {
		c.Errorf("未完成應為 %d 項：\n%s", want, out)
	}
	return out
}

func (c *chats) indexFile() string { return filepath.Join(c.library, "history", "2026-02.md") }

func (c *chats) title() string {
	c.Helper()
	return memory.ParseDocument([]byte(readFile(c.T, c.indexFile()))).Entries()[0].Title
}

// retitle 模擬使用者直接修改檔案中的標題。
func (c *chats) retitle(title string) {
	c.Helper()
	write(c.T, c.indexFile(), strings.Replace(readFile(c.T, c.indexFile()), "## "+c.title()+"\n", "## "+title+"\n", 1))
}

const generic = "Claude Code 對話 2026-02-01"

// pemLines 是工具輸出中的私鑰起始標記，之後的內容都不提供。
var pemLines = jsonLine(map[string]any{"type": "user", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "content": pemLine}}}})

func TestHiddenContentStaysHidden(t *testing.T) {
	day := "2026-02-01"
	open := claudeLines("", said{"user", day, echo})
	ask := claudeLines("", said{"assistant", day, "注意 Token 用量"})
	secret := titleLine("資料庫密碼")
	cut := func(line string, n int) string { return strings.TrimSuffix(line, "\n")[:n] }
	export := func(objects ...any) string { return jsonLine(objects) }
	for name, steps := range map[string]func(c *chats){
		"B10-1 指定來源時另一份新增敏感標題": func(c *chats) {
			c.put("one", open)
			c.visible()
			c.put("two", open+secret)
			c.hidden("--from", "claude-sessions")
			c.unfinished(0)
		},
		"B10-2 仍有部分遮蔽時標題行毀損": func(c *chats) {
			c.put("one", open+ask+secret)
			c.hidden()
			c.put("one", open+ask+strings.Replace(secret, `{"aiTitle"`, `{"aiTitle`, 1))
			c.hidden()
			c.hidden()
			c.unfinished(1)
		},
		"B10-3 索引移除期間才遮蔽": func(c *chats) {
			c.put("one", open)
			c.visible()
			index := readFile(c.T, c.indexFile())
			write(c.T, c.indexFile(), "")
			c.put("one", open+secret)
			c.update()
			write(c.T, c.indexFile(), index)
			c.hidden()
		},
		"N1 含敏感標題的來源整個不見": func(c *chats) {
			c.put("one", open)
			c.put("two", open+secret)
			c.hidden()
			c.move("two", "gone")
			c.hidden()
			c.unfinished(1)
			c.move("gone", "two")
			c.hidden()
			c.unfinished(0)
		},
		"N2 含敏感標題的檔案變成連結": func(c *chats) {
			c.put("one", open)
			c.put("two", open+secret)
			c.hidden()
			c.link("two", c.file("one"))
			c.hidden()
			c.unfinished(1)
		},
		"N3 敏感標題沒有換行": func(c *chats) {
			c.put("one", open)
			c.visible()
			c.put("one", open+strings.TrimSuffix(secret, "\n"))
			c.hidden()
			c.unfinished(0)
		},
		"N4 只有敏感標題的副本": func(c *chats) {
			c.put("one", open)
			c.visible()
			c.put("two", secret)
			c.hidden()
			c.unfinished(0)
		},
		"N4 匯出檔中只有敏感標題的副本": func(c *chats) {
			chat := func(title string, messages ...any) string {
				return export(map[string]any{"uuid": conversation(1), "name": title, "chat_messages": append([]any{}, messages...)})
			}
			write(c.T, c.path("export", "conversations-1.json"), chat("一般", map[string]string{"sender": "human", "text": echo, "created_at": day + "T12:00:00Z"}))
			allow(c.T, "claude-export", c.path("export"))
			c.update()
			wantContains(c.T, c.history(), echo)
			write(c.T, c.path("export", "conversations-2.json"), chat("資料庫密碼"))
			c.hidden()
			c.unfinished(0)
		},
		"N5 標題欄位的形式改變": func(c *chats) {
			c.put("one", open+secret)
			c.hidden()
			c.put("one", open+jsonLine(map[string]any{"type": "ai-title", "aiTitle": map[string]any{"text": "資料庫密碼"}}))
			c.hidden()
			c.unfinished(1)
		},
		"B-1 部分遮蔽與只有敏感標題的副本並存": func(c *chats) {
			c.put("one", open+ask)
			c.put("two", secret)
			c.hidden()
			c.unfinished(0)
		},
		"B-1 標題敏感的副本較短，另一份之後還有訊息": func(c *chats) {
			start := claudeLines("", said{"user", day, "注意 Token 用量"})
			c.put("one", start+claudeLines("", said{"assistant", day, "好"}, said{"user", day, echo}))
			c.put("two", start+secret)
			c.hidden()
			c.unfinished(0)
		},
		"B-1 部分遮蔽與只有私鑰標記的副本並存": func(c *chats) {
			c.put("one", open+ask)
			c.put("two", pemLines)
			c.hidden()
			c.unfinished(0)
		},
		"B-1 較舊的一份在結尾出現私鑰標記": func(c *chats) {
			start := claudeLines("", said{"user", day, "開始"})
			c.put("one", start+claudeLines("", said{"assistant", day, echo}, said{"user", day, "注意 Token 用量"}))
			c.put("two", start+pemLines)
			c.hidden()
			c.unfinished(0)
		},
		"B-1 同一則訊息的遮蔽範圍不同，較長的一份之後追加": func(c *chats) {
			first := claudeLines("", said{"user", day, echo + "\n" + pemLine})
			c.put("one", first)
			c.put("two", pemLines+first)
			c.hidden()
			c.put("one", first+claudeLines("", said{"assistant", day, "一般"}))
			c.hidden()
			c.hidden("--from", "claude-sessions")
			c.unfinished(0)
		},
		"B-1 同一則訊息的遮蔽範圍不同，前面還有一般訊息": func(c *chats) {
			start, first := claudeLines("", said{"user", day, "開始"}), claudeLines("", said{"user", day, echo + "\n" + pemLine})
			c.put("two", start+first+claudeLines("", said{"assistant", day, "一般"}))
			c.put("one", start+pemLines+first)
			c.hidden()
			c.hidden("--from", "orca-claude")
			c.unfinished(0)
		},
		"B-1 只有私鑰標記的副本，另一份的標記在第一則之中": func(c *chats) {
			c.put("one", claudeLines("", said{"user", day, echo + "\n" + pemLine}, said{"assistant", day, "一般"}))
			c.put("two", pemLines)
			c.hidden()
			c.unfinished(0)
		},
		"B-1 較舊的一份在標記之後還沒有訊息": func(c *chats) {
			start := claudeLines("", said{"user", day, "開始"})
			c.put("one", start+claudeLines("", said{"user", day, echo + "\n" + pemLine}, said{"assistant", day, "一般"}))
			c.put("two", start+pemLines)
			c.hidden()
			c.unfinished(0)
		},
		"指定較舊的副本時，較新的一份已遮蔽": func(c *chats) {
			prefer(c.T, "history_import=full")
			start, answer := claudeLines("", said{"user", day, "開始"}), claudeLines("", said{"assistant", day, echo})
			c.put("one", start+answer)
			c.put("two", start+pemLines+answer+claudeLines("", said{"user", day, "後續"}))
			c.hidden("--from", "claude-sessions")
			c.unfinished(0)
		},
		"有遮蔽時檔尾沒寫完": func(c *chats) {
			c.put("one", open+ask+`{"type":"user","message":{"content":"尚未`)
			c.hidden()
			c.unfinished(1)
		},
		"先前有遮蔽，之後檔尾沒寫完": func(c *chats) {
			c.put("one", open+ask)
			c.update()
			c.put("one", open+`{"type":"user","message":{"content":"尚未`)
			c.hidden()
			c.unfinished(1)
			c.put("one", open)
			c.visible()
		},
		"毀損的副本不知道是不是隨拋": func(c *chats) {
			munin(c.T, exitOK, "memory-access", "--ephemeral-dir", c.path("scratch"), "--ephemeral", "isolated")
			c.put("one", claudeLines(c.a, said{"user", day, echo}))
			c.put("two", open+"{毀損\n")
			c.hidden()
			c.unfinished(1)
		},
		"毀損的副本不知道屬於哪個專案": func(c *chats) {
			munin(c.T, exitOK, "memory-access", "--limit", "project:"+c.idB+"=isolated")
			c.put("one", claudeLines(c.a, said{"user", day, echo}))
			c.put("two", open+"{毀損\n")
			c.hidden()
			c.unfinished(1)
		},
		"同一個來源中有資料夾是連結": func(c *chats) {
			c.put("one", open)
			if err := os.Symlink(c.path("work"), c.path("one", "y")); err != nil {
				c.Skip("無法建立連結")
			}
			c.hidden()
			c.unfinished(1)
		},
		"首次未知之後另一個來源不見": func(c *chats) {
			c.put("one", open+"{毀損\n")
			c.put("two", open+secret)
			c.hidden()
			c.put("one", open)
			c.move("two", "gone")
			c.hidden()
			c.unfinished(1)
		},
		"標題行在第一次讀取前就毀損": func(c *chats) {
			c.put("one", open+strings.Replace(secret, `{"aiTitle"`, `{"aiTitle`, 1))
			c.hidden()
			c.hidden()
			c.unfinished(1)
		},
		"截斷的標題永久停在檔尾": func(c *chats) {
			c.put("one", open)
			c.visible()
			c.put("one", open+cut(jsonLine(map[string]any{"type": "ai-title", "x": strings.Repeat("y", 40)}), 30))
			c.update()
			wantLacks(c.T, c.history(), echo)
			c.unfinished(1)
		},
		"截斷的訊息提到標示詞": func(c *chats) {
			c.put("one", open+`{"type":"user","message":{"content":"資料庫密碼`)
			c.hidden()
			c.unfinished(1)
		},
		"截斷的訊息以跳脫字元提到標示詞": func(c *chats) {
			c.put("one", open+`{"type":"user","message":{"content":"\u5bc6\u78bc`)
			c.hidden()
			c.unfinished(1)
		},
		"截斷的訊息以跳脫字元寫出 PEM 標記": func(c *chats) {
			c.put("one", open+`{"type":"user","message":{"content":"\u002d----BEGIN CERTIFICATE`)
			c.hidden()
			c.unfinished(1)
		},
		"資料夾無法讀取": func(c *chats) {
			c.put("one", open)
			hosttrap.SkipOnWindows(c, "權限位元不限制讀取")
			c.put("two", open+secret)
			c.hidden()
			if os.Chmod(c.path("two", "x"), 0) != nil || os.Geteuid() == 0 {
				c.Skip("無法限制讀取")
			}
			c.Cleanup(func() { os.Chmod(c.path("two", "x"), 0o700) })
			c.hidden("--only-ai", "claude")
			c.unfinished(1)
		},
		"連結指向另一個已授權來源中的其他對話": func(c *chats) {
			c.put("one", open)
			c.put("two", open+secret)
			c.hidden()
			other := c.path("one", "x", conversation(2)+".jsonl")
			write(c.T, other, claudeLines("", said{"user", day, "其他對話"}))
			c.link("two", other)
			c.hidden()
			c.unfinished(1)
		},
		"子資料夾變成連結": func(c *chats) {
			c.put("one", open)
			c.put("two", open+secret)
			c.hidden()
			if err := os.Rename(c.path("two", "x"), c.path("elsewhere")); err != nil {
				c.Fatal(err)
			}
			if err := os.Symlink(c.path("elsewhere"), c.path("two", "x")); err != nil {
				c.Skip("無法建立連結")
			}
			c.hidden()
			c.unfinished(1)
		},
		"副本數量相同但成員不同": func(c *chats) { // 匯出檔中的一份毀損，同時加入一份沒有遮蔽的舊副本
			line := map[string]string{"sender": "human", "text": echo, "created_at": day + "T12:00:00Z"}
			chat := func(title string) any {
				return map[string]any{"uuid": conversation(1), "name": title, "chat_messages": []any{line}}
			}
			write(c.T, c.path("export", "conversations-1.json"), export(chat("一般")))
			write(c.T, c.path("export", "conversations-2.json"), export(chat("資料庫密碼")))
			allow(c.T, "claude-export", c.path("export"))
			c.hidden()
			write(c.T, c.path("export", "conversations-2.json"), export(chat("資料庫密碼"))[:60])
			write(c.T, c.path("export", "conversations-3.json"), export(chat("一般")))
			c.hidden()
			c.unfinished(1)
		},
		"第一份匯出檔毀損時仍讀到後面的遮蔽": func(c *chats) {
			chat := func(title string) string {
				return export(map[string]any{"uuid": conversation(1), "name": title, "chat_messages": []any{map[string]string{"sender": "human", "text": echo, "created_at": day + "T12:00:00Z"}}})
			}
			write(c.T, c.path("export", "conversations-1.json"), chat(""))
			allow(c.T, "claude-export", c.path("export"))
			c.update()
			wantContains(c.T, c.search(echo), "："+echo)
			write(c.T, c.path("export", "conversations-1.json"), "[{")
			write(c.T, c.path("export", "conversations-2.json"), chat("資料庫密碼"))
			c.hidden()
			c.unfinished(1)
		},
		"從未解除時多次不完整也不忘記": func(c *chats) {
			c.put("one", open)
			c.put("two", open+secret)
			c.hidden()
			for range 2 {
				c.move("two", "gone")
				c.hidden()
				c.move("gone", "two")
				c.put("two", open+secret+"{毀損\n")
				c.hidden()
			}
			c.unfinished(1)
		},
		"舊索引由同步放回": func(c *chats) {
			c.put("one", open)
			c.visible()
			index := readFile(c.T, c.indexFile())
			c.put("one", open+secret)
			c.hidden()
			c.put("one", open+cut(secret, 20))
			write(c.T, c.indexFile(), index)
			c.hidden()
		},
		"N11 索引移除時遮蔽，標題行毀損後放回": func(c *chats) {
			c.put("one", open)
			c.visible()
			index := readFile(c.T, c.indexFile())
			write(c.T, c.indexFile(), "")
			c.put("one", open+secret)
			c.hidden()
			c.put("one", open+strings.Replace(secret, `{"aiTitle"`, `{"aiTitle`, 1))
			c.hidden()
			write(c.T, c.indexFile(), index)
			c.hidden()
			c.unfinished(1)
		},
	} {
		for _, keeper := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/Keeper=%v", name, keeper), func(t *testing.T) { steps(newChats(t, keeper)) })
		}
	}
}

// B10：同一個來源內的兩份副本只差結尾的私鑰標記，互換內容後結果相同，並重新核對一次。
func TestExchangedCopiesGiveTheSameResult(t *testing.T) {
	for _, keeper := range []bool{false, true} {
		c := newChats(t, keeper)
		talk := claudeLines("", said{"user", "2026-02-01", echo}, said{"assistant", "2026-02-01", "密碼是什麼"})
		files := []string{c.path("one", "a", conversation(1)+".jsonl"), c.path("one", "b", conversation(1)+".jsonl")}
		write(t, files[0], talk+pemLines)
		write(t, files[1], talk)
		c.visible()
		first := c.record()
		write(t, files[0], talk)
		write(t, files[1], talk+pemLines)
		if !checkJob(t, "history-index") {
			t.Error("預檢應發現內容已互換")
		}
		c.visible()
		second := c.record()
		if first["source"] == second["source"] {
			t.Error("處理摘要應改變")
		}
		c.editRecord(func(record map[string]map[string]any) { delete(record[c.item], "done") })
		c.visible()
		if forced := c.record(); fmt.Sprint(forced) != fmt.Sprint(second) {
			t.Errorf("強制重算的結果不同：\n%v\n%v", second, forced)
		}
		delete(first, "source")
		delete(second, "source")
		if fmt.Sprint(first) != fmt.Sprint(second) {
			t.Errorf("互換後的結果不同：\n%v\n%v", first, second)
		}
	}
}

// 相關來源完整之後，遮蔽依目前的來源解除，不受無關來源影響。
func TestProtectionEndsWhenTheSourcesAreComplete(t *testing.T) {
	day := "2026-02-01"
	open := claudeLines("", said{"user", day, echo})
	secret := titleLine("資料庫密碼")
	for name, steps := range map[string]func(c *chats){
		"遮蔽的副本確定刪除，另一個來源持續毀損": func(c *chats) {
			c.put("one", open)
			c.put("two", open+secret)
			c.hidden()
			allow(c.T, "claude-export", c.path("bad.json"))
			if err := os.Remove(c.file("two")); err != nil {
				c.Fatal(err)
			}
			c.visible()
			wantContains(c.T, c.unfinished(0), "內容不是可辨識的匯出格式")
		},
		"含遮蔽副本的來源撤回授權": func(c *chats) {
			c.put("one", open)
			c.put("two", open+secret)
			c.hidden()
			c.move("two", "gone")
			c.hidden()
			c.revoke("orca-claude")
			c.visible()
			c.unfinished(0)
		},
		"兩份副本的遮蔽範圍相同": func(c *chats) { // 對照組：第一行仍照常提供
			first := claudeLines("", said{"user", day, echo + "\n" + pemLine})
			c.put("one", first+claudeLines("", said{"assistant", day, "一般"}))
			c.put("two", first)
			c.visible()
			c.unfinished(0)
		},
		"毀損修復": func(c *chats) {
			c.put("one", open+"{毀損\n")
			c.update()
			wantLacks(c.T, c.history(), echo)
			c.unfinished(1)
			c.put("one", open)
			c.visible()
			c.unfinished(0)
		},
		"寫入中的一行": func(c *chats) { // 平台正在寫入訊息時照常處理
			c.put("one", open+`{"type":"user","message":`)
			c.visible()
			c.unfinished(0)
			c.put("one", open+`{"type":"user","message":{"content":"還沒寫`)
			c.visible()
			c.unfinished(0)
		},
		"最後一行沒有換行": func(c *chats) {
			prefer(c.T, "history_import=full")
			c.put("one", strings.TrimSuffix(open, "\n"))
			c.visible()
			_, items := wantWaiting(c.T, 1)
			apply(c.T, exitOK, items[0], "--skip")
			c.put("one", open) // 平台補上換行，不是新的內容
			wantWaiting(c.T, 0)
		},
	} {
		for _, keeper := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/Keeper=%v", name, keeper), func(t *testing.T) {
				c := newChats(t, keeper)
				write(t, c.path("bad.json"), "{}")
				steps(c)
			})
		}
	}
}

// revoke 撤回一種來源的授權。
func (c *chats) revoke(format string) {
	c.Helper()
	munin(c.T, exitOK, "memory-import-source", "--remove", c.sourceID(format))
}

func (c *chats) sourceID(format string, context ...string) string {
	c.Helper()
	out := munin(c.T, exitOK, append([]string{"memory-import-source"}, context...)...)
	return regexp.MustCompile(`(?m)^  ([0-9a-f]{8})  ` + format).FindStringSubmatch(out)[1]
}

// B12：使用者的標題不會被當成程式產生的，也不會被改寫。N8：來源離線期間改過的標題也一樣。
func TestManualTitlesAreNeverRewritten(t *testing.T) {
	c := newChats(t, false)
	open := claudeLines("", said{"user", "2026-02-01", "開始"})
	c.put("one", open+titleLine("主題甲"))
	c.update()
	c.shows("主題甲")
	c.retitle("Manual")
	c.update()
	for _, title := range []string{"Manual", "Updated"} {
		c.put("one", open+titleLine("主題甲")+titleLine(title))
		c.update()
		if c.title() != "Manual" {
			t.Fatalf("平台標題改為 %s 後，人工標題變成 %q", title, c.title())
		}
	}
	wantContains(t, c.search("Manual"), "Manual\n")

	// 出現遮蔽後檔案不變，搜尋不顯示、不比對，也不計入筆數。解除後恢復。
	c.put("one", open+claudeLines("", said{"assistant", "2026-02-01", "注意 Token 用量"}))
	out := munin(t, exitOK, "memory-import")
	id := memory.ParseDocument([]byte(readFile(t, c.indexFile()))).Entries()[0].ID
	wantContains(t, out, "1 筆索引有你修改的標題", id)
	if c.title() != "Manual" {
		t.Errorf("檔案中的標題變成 %q", c.title())
	}
	for _, out := range []string{c.search("Manual"), munin(t, exitOK, "memory-search", "--project", c.idA, "Manual")} {
		wantContains(t, out, "沒有找到")
		wantLacks(t, out, "Manual", "另有")
	}
	wantContains(t, c.search(c.item), generic+"：開始\n")
	c.put("one", open)
	wantLacks(t, munin(t, exitOK, "memory-import"), "你修改的標題")
	wantContains(t, c.search("Manual"), "Manual\n")
}

// B12：符合通用格式不能證明是程式寫的，只有與這台電腦最後一次寫入的相同時才更新。
func TestGenericTitlesWrittenByTheUserAreKept(t *testing.T) {
	const mine = "Claude Code 對話 2025-12-31"
	early := claudeLines("", said{"user", "2026-01-31", "較早的開頭"})
	open := claudeLines("", said{"user", "2026-02-01", "開始"})
	more := claudeLines("", said{"user", "2026-02-02", "續談"})
	c := newChats(t, false)
	c.put("one", open)
	c.update()
	c.retitle(mine)
	for i, text := range []string{open, open + more, early + open + more, early + open + more + titleLine("資料庫密碼"), open + more} {
		c.put("one", text)
		c.update()
		if c.title() != mine {
			t.Fatalf("第 %d 次匯入後，使用者的標題變成 %q", i+1, c.title())
		}
	}
	// 清空後交還程式，之後再隨來源更新。
	c.retitle("")
	c.update()
	if c.title() != generic {
		t.Errorf("清空後的標題是 %q", c.title())
	}
	c.put("one", early+open+more)
	c.update()
	if want := "Claude Code 對話 2026-01-31"; c.title() != want {
		t.Errorf("程式寫入的標題應更新為 %q：%q", want, c.title())
	}

	// 由另一台設備建立的索引，或紀錄遺失後，都不知道標題是誰寫的。
	if err := os.Remove(c.path(".munin", "import-record.json")); err != nil {
		t.Fatal(err)
	}
	before := c.title()
	c.put("one", open+more)
	c.update()
	if c.title() != before {
		t.Errorf("沒有紀錄時不應改寫標題：%q", c.title())
	}
	wantContains(t, readFile(t, c.indexFile()), "2026-02-01 至 2026-02-02，2 則訊息")
}

// B12：同一個對話有多筆索引時，標題各自歸屬，補上其中一筆不能成為改寫另一筆的依據。
func TestEachIndexKeepsItsOwnTitle(t *testing.T) {
	const mine = "Claude Code 對話 2025-12-31"
	open := claudeLines("", said{"user", "2026-02-01", "開始"})
	c := newChats(t, false)
	c.put("one", open)
	c.update()
	other := entryID.ReplaceAllString(readFile(t, c.indexFile()), "m-00000000000000bb") // 另一台設備的對話開始得較早
	other = strings.Replace(strings.Replace(other, "## "+generic, "## ", 1), "期間：2026-02-01", "期間：2025-12-31", 1)
	c.retitle(mine)
	write(t, c.path("agents-memory", "history", "2025-12.md"), other)
	titles := func() string {
		second := memory.ParseDocument([]byte(readFile(t, c.path("agents-memory", "history", "2025-12.md")))).Entries()[0].Title
		return c.title() + "、" + second
	}
	c.update()
	if got := titles(); got != mine+"、"+mine {
		t.Fatalf("應補上空白的標題：%s", got)
	}
	for i, text := range []string{open + claudeLines("", said{"user", "2026-02-02", "續談"}), claudeLines("", said{"user", "2026-01-31", "較早的開頭"}) + open} {
		c.put("one", text)
		c.update()
		if want := mine + "、Claude Code 對話 " + []string{"2026-02-01", "2026-01-31"}[i]; titles() != want {
			t.Errorf("標題應為 %s：%s", want, titles())
		}
	}

	// 看到其他標題之後，恢復成相同的文字也是使用者的。
	c = newChats(t, false)
	c.put("one", open)
	c.update()
	c.retitle("我的標題")
	c.update()
	c.retitle(generic)
	c.put("one", claudeLines("", said{"user", "2026-01-31", "較早的開頭"})+open)
	c.update()
	if c.title() != generic {
		t.Errorf("使用者改回的標題變成 %q", c.title())
	}
}

// 主題只由讀取結果提供，封存、更正與合併等寫入流程都重新讀取檔案。
func TestTopicsAreNeverWrittenToTheLibrary(t *testing.T) {
	c := newChats(t, false)
	c.put("one", claudeLines(c.a, said{"user", "2026-02-01", echo}))
	c.visible()
	entry := memory.ParseDocument([]byte(readFile(t, c.indexFile()))).Entries()[0]
	found := c.search(echo)
	version := regexp.MustCompile(`版本 ([0-9a-f]{64})`).FindStringSubmatch(found)
	if version == nil || version[1] != entry.Version() {
		t.Fatalf("顯示的版本須是檔案的版本：\n%s", found)
	}
	before := snapshot(t, c.library)
	munin(t, exitUsage, "memory-write", "--basis", "requested", "--id", entry.ID, "--seen", version[1], "--body", "改寫")
	wantSame(t, before, snapshot(t, c.library))
	remember(t, exitOK, preference("另一筆", "不相關的內容")...)
	munin(t, exitOK, "memory-read", "--project", c.idA)
	for name, content := range snapshot(t, c.library) {
		wantLacks(t, name+content, echo)
	}
	if info, err := os.Stat(c.path(".munin", "import-record.json")); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("紀錄含有主題，應只有本人可讀：%v %v", info, err)
	}
	// 紀錄損壞時停止提供主題與人工標題，並說明缺口。
	c.retitle("我的標題")
	wantContains(t, c.search("我的標題"), "我的標題\n")
	write(t, c.path(".munin", "import-record.json"), "損壞")
	out := c.search(c.item)
	wantContains(t, out, generic+"\n", "匯入紀錄")
	wantLacks(t, out, echo, "我的標題")
	wantLacks(t, c.search("我的標題"), "我的標題\n", "識別 m-")
}

// 主題只取自目前可以提供的內容。記憶庫不含主題，因此核對本機紀錄與搜尋結果。
func TestTopicsOnlyQuoteWhatIsProvided(t *testing.T) {
	const day = "2026-02-01"
	user := func(texts ...string) (out string) {
		for _, text := range texts {
			out += claudeLines("/synthetic/project", said{"user", day, text})
		}
		return out
	}
	home := func(c *chats) string { return c.home }
	for name, x := range map[string]struct {
		text func(c *chats) string
		want string
	}{
		"一般內容":        {func(*chats) string { return user("第一則", "第二則") }, "第一則"},
		"平台的標題":       {func(*chats) string { return user("第一則") + titleLine("平台標題") }, "平台標題"},
		"AI 的訊息在前":    {func(*chats) string { return claudeLines("", said{"assistant", day, "AI 先說"}) + user("第二則") }, "第二則"},
		"Munin 的輸出在前": {func(*chats) string { return user("Munin 啟動訊息\n舊內容", "第二則") }, "第二則"},
		"含有家目錄":       {func(c *chats) string { return user("請看 " + home(c) + "/notes") }, ""},
		"含有工作目錄":      {func(*chats) string { return user("請看 /synthetic/project/notes") }, ""},
		"截短處在工作目錄之中": {func(*chats) string {
			return user(strings.Repeat("長", 50) + " /synthetic/project/notes")
		}, ""},
		"平台標題的截短處在工作目錄之中": {func(*chats) string {
			return user("第一則") + titleLine(strings.Repeat("長", 50)+" /synthetic/project/notes")
		}, ""},
		"第一行是固定格式的憑證": {func(*chats) string { return user("gh" + "p_" + strings.Repeat("a1", 18) + "\n第二行") }, ""},
		"標示詞之後的訊息": {func(*chats) string {
			return user("注意 Token 用量") + claudeLines("", said{"assistant", day, "好"}) + user("可能引用它")
		}, ""},
		"部分內容不在授權日期內": {func(*chats) string {
			return strings.ReplaceAll(user("較早的內容"), day, "2025-12-01") + user("第二則") + titleLine("平台標題")
		}, "第二則"},
		"Keeper 的維護對話": {func(*chats) string { return user(memory.KeeperPrompt + "，請處理") }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			c := newChats(t, false)
			c.revoke("claude-sessions")
			allow(t, "claude-sessions", c.path("one"), "--since", "2026-01-01")
			c.put("one", x.text(c))
			c.update()
			topic, _ := c.record()["topic"].(string)
			if topic != x.want {
				t.Errorf("主題應為 %q：%q", x.want, topic)
			}
			title := generic + "\n"
			if x.want != "" {
				title = generic + "：" + x.want + "\n"
			}
			if out := c.search(c.item); !strings.Contains(out, title) && !strings.HasPrefix(name, "Keeper") {
				t.Errorf("搜尋應顯示 %q：\n%s", title, out)
			}
			for name, content := range snapshot(t, c.library) {
				wantLacks(t, name+content, "第一則", "第二則", "平台標題")
			}
		})
	}
}

// 主題計入查找的額度。
func TestTopicsCountTowardTheBudget(t *testing.T) {
	c := newChats(t, false)
	long := strings.Repeat("很長的主題", 11)
	for n := range 40 {
		write(t, c.path("one", "x", conversation(n+1)+".jsonl"), claudeLines("", said{"user", "2026-02-01", fmt.Sprint(n, long)}))
	}
	c.update()
	out := c.search("很長的主題")
	if n := strings.Count(out, long); n == 0 || n == 40 || memory.EstimateTokens(out) > memory.LookupBudget {
		t.Errorf("顯示 %d 筆，共 %d Tokens，額度 %d：\n%s", n, memory.EstimateTokens(out), memory.LookupBudget, out)
	}
}

// B-3：搜尋提供主題前核對來源授權與目前的限制，不必先匯入。
func TestTopicsFollowTheCurrentAuthorization(t *testing.T) {
	limit := func(target string) func(*chats) {
		return func(c *chats) { munin(c.T, exitOK, "memory-access", "--limit", target+"=isolated") }
	}
	for name, restrict := range map[string]func(*chats){
		"帳號隔離":  limit("account:synthetic-a"),
		"AI 隔離": limit("ai:claude"),
		"隨拋目錄": func(c *chats) {
			munin(c.T, exitOK, "memory-access", "--ephemeral-dir", c.path("scratch"), "--ephemeral", "isolated")
		},
		"隨拋對話": func(c *chats) {
			munin(c.T, exitOK, "memory-access", "--ephemeral", "isolated")
			c.Setenv("MUNIN_EPHEMERAL", "1")
			munin(c.T, exitFailed, "memory-read", "--ai", "claude", "--account", "synthetic-b", "--project", "none", "--environment", "none", "--conversation", conversation(1))
			c.Setenv("MUNIN_EPHEMERAL", "0")
		},
		"授權日期縮小": func(c *chats) {
			allow(c.T, "claude-sessions", c.path("one"), "--source-account", "synthetic-a", "--since", "2026-03-01")
		},
		"撤回來源": func(c *chats) { c.revoke("claude-sessions") },
		"目錄改為連到隔離的專案": func(c *chats) {
			munin(c.T, exitOK, "memory-access", "--limit", "project:"+c.idB+"=isolated")
			if err := errors.Join(os.Rename(c.path("scratch"), c.path("former")), os.Symlink(c.b, c.path("scratch"))); err != nil {
				c.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newChats(t, false)
			allow(t, "claude-sessions", c.path("one"), "--source-account", "synthetic-a")
			if err := os.Mkdir(c.path("scratch"), 0o700); err != nil {
				t.Fatal(err)
			}
			c.put("one", claudeLines(c.path("scratch"), said{"user", "2026-02-01", echo}))
			c.update()
			find := func(term string) string {
				return munin(t, exitOK, "memory-search", "--ai", "codex", "--account", "synthetic-b", "--project", "none", "--environment", "none", "--deep", term)
			}
			wantContains(t, find(echo), "："+echo)
			restrict(c)
			for range 2 {
				wantContains(t, find(echo), "沒有找到")
				out := find(c.item)
				wantContains(t, out, generic+"\n")
				wantLacks(t, out, echo)
				munin(t, exitOK, "memory-import", "--ai", "codex", "--account", "synthetic-b", "--project", "none", "--environment", "none") // 重新匯入也不會恢復
			}
		})
	}

	// 其中一個來源撤回後，先停止提供，重新匯入才依其餘來源恢復。無關帳號的限制不影響。
	c := newChats(t, false)
	allow(t, "claude-sessions", c.path("one"), "--source-account", "synthetic-a")
	allow(t, "orca-claude", c.path("two"), "--source-account", "synthetic-a")
	c.put("one", claudeLines("", said{"user", "2026-02-01", echo}))
	c.put("two", claudeLines("", said{"user", "2026-02-01", echo}))
	c.update()
	munin(t, exitOK, "memory-access", "--limit", "account:synthetic-c=isolated")
	known := []string{"--ai", "claude", "--account", "synthetic-a", "--project", "none", "--environment", "none"}
	find := func() string {
		return munin(t, exitOK, append(append([]string{"memory-search"}, known...), "--deep", echo)...)
	}
	wantContains(t, find(), "："+echo)
	munin(t, exitOK, append([]string{"memory-import-source"}, append(known, "--remove", c.sourceID("orca-claude", known...))...)...)
	wantContains(t, find(), "沒有找到")
	munin(t, exitOK, append([]string{"memory-import"}, known...)...)
	wantContains(t, find(), "："+echo)

	// 範圍標籤在下一次匯入前就生效，無關的限制則不影響已保存的主題，即使來源已由平台清除。
	c = newChats(t, false)
	c.put("one", claudeLines(c.a, said{"user", "2026-02-01", echo}))
	c.visible()
	write(t, c.indexFile(), strings.Replace(readFile(t, c.indexFile()), "project:"+c.idA, "global", 1))
	wantLacks(t, munin(t, exitOK, "memory-search", "--project", c.idB, "--deep", c.item), c.item)
	if err := os.Remove(c.file("one")); err != nil {
		t.Fatal(err)
	}
	munin(t, exitOK, "memory-access", "--limit", "project:"+c.idB+"=isolated")
	c.update()
	c.shows(echo)
	wantContains(t, readFile(t, c.indexFile()), "project:"+c.idA)
	wantContains(t, munin(t, exitUsage, "memory-history", c.item), "來源已不存在")
}

// 改變授權後主題不再顯示，來源檔已不存在時，重新匯入也不會恢復，因此須告知恢復的方法。
func TestChangingTheAuthorizationExplainsTheTopics(t *testing.T) {
	c := newChats(t, false)
	path := c.path("three")
	write(t, filepath.Join(path, "x", conversation(1)+".jsonl"), claudeLines("", said{"user", "2026-02-01", echo}))
	source := func(more ...string) string {
		return munin(t, exitOK, append([]string{"memory-import-source", "--allow", "claude-sessions", "--path", path, "--confirm"}, more...)...)
	}
	original := []string{"--until", "2026-12-31", "--source-account", "synthetic-a"}
	wantLacks(t, source(original...), "主題")
	c.update()
	c.shows(echo)
	wantLacks(t, source(original...), "主題") // 沒有改變
	c.shows(echo)

	if err := os.Remove(filepath.Join(path, "x", conversation(1)+".jsonl")); err != nil {
		t.Fatal(err)
	}
	for _, changed := range [][]string{{"--since", "2026-01-01", "--source-account", "synthetic-a"}, {"--until", "2026-12-31"}} {
		wantContains(t, source(changed...), "主題", "重新匯入", "來源檔已不存在", "範圍：到 2026-12-31，帳號 synthetic-a", "就會恢復")
		c.update()
		wantLacks(t, c.search(c.item), echo)
		source(original...)
		c.shows(echo)
	}
	id := regexp.MustCompile(`(?m)^  ([0-9a-f]{8})  .*three`).FindStringSubmatch(munin(t, exitOK, "memory-import-source"))[1]
	wantContains(t, munin(t, exitOK, "memory-import-source", "--remove", id), "主題", "範圍：到 2026-12-31，帳號 synthetic-a", "就會恢復")
	wantLacks(t, c.search(c.item), echo)
	source(original...)
	c.shows(echo)
}

// 以 --from 指定較舊的副本時，它因遮蔽不同而整份不提供，不能把最新一份可以提供的內容也記為處理過。
func TestChoosingAnOlderCopyDoesNotSkipContent(t *testing.T) {
	for name, older := range map[string]string{
		"沒有標記":     claudeLines("", said{"user", "2026-02-01", echo}, said{"assistant", "2026-02-01", "先備份"}),
		"標記在第二則之中": claudeLines("", said{"user", "2026-02-01", echo}, said{"assistant", "2026-02-01", "先備份\n" + pemLine}),
	} {
		t.Run(name, func(t *testing.T) {
			c := newChats(t, false)
			prefer(t, "history_import=full")
			c.put("two", older)
			second := strings.TrimPrefix(older, claudeLines("", said{"user", "2026-02-01", echo}))
			c.put("one", claudeLines("", said{"user", "2026-02-01", echo})+pemLines+second+claudeLines("", said{"user", "2026-02-02", "續談"}))
			wantLacks(t, munin(t, exitOK, "memory-import", "--from", c.sourceID("orca-claude")), echo, "先備份")
			out := munin(t, exitOK, "memory-import")
			wantContains(t, out, "| 使用者："+echo)
			wantLacks(t, out, "先備份", "續談")
		})
	}
}

func TestUnreadableLinesAreLocated(t *testing.T) {
	line := claudeLines("", said{"user", "2026-02-01", echo})
	for name, x := range map[string]struct{ text, want string }{
		"兩行":     {line + "{毀損\n" + line + `{"type":3}` + "\n" + line, "第 2、4 行無法解析或格式不符"},
		"很多行":    {line + strings.Repeat("{毀損\n", 30), "第 2、3、4、5、6 行等 30 行無法解析或格式不符"},
		"檔尾也沒寫完": {line + "{毀損\n" + `{"type":"user","message":`, "第 2 行無法解析或格式不符"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newChats(t, false)
			c.put("one", x.text)
			out := c.unfinished(1)
			wantContains(t, out, x.want)
			wantLacks(t, out, "毀損")
		})
	}
}

// D10、A5、第二次設計審查第 8 項：範圍只會變窄。
func TestScopesOnlyNarrow(t *testing.T) {
	day := "2026-02-01"
	c := newChats(t, false)
	talk := claudeLines(c.a, said{"user", day, "先在甲"}) + claudeLines(c.b, said{"assistant", day, "再到乙"}, said{"user", day, "好"})
	c.put("one", talk)
	c.update()
	scope := func() []string { return memory.ParseDocument([]byte(readFile(t, c.indexFile()))).Entries()[0].Scope }
	both := func(when string) {
		t.Helper()
		if got := scope(); !slices.Contains(got, "project:"+c.idA) || !slices.Contains(got, "project:"+c.idB) {
			t.Errorf("%s：範圍變成 %v", when, got)
		}
	}
	both("第一次匯入")
	c.put("one", claudeLines(c.a, said{"user", day, "先在甲"}))
	c.update()
	both("換成只含甲的副本")

	// 改由沒有工作目錄的匯出檔提供。
	var messages []any
	for i := range 9 {
		messages = append(messages, map[string]string{"sender": "human", "text": fmt.Sprint("第 ", i), "created_at": day + "T12:00:00Z"})
	}
	write(t, c.path("export.json"), jsonLine([]any{map[string]any{"uuid": conversation(1), "name": "", "chat_messages": messages}}))
	allow(t, "claude-export", c.path("export.json"))
	c.update()
	both("匯出檔的內容較多")
	if err := os.Remove(c.file("one")); err != nil {
		t.Fatal(err)
	}
	c.update()
	both("只剩匯出檔")

	// 同步回較早的索引，兩個專案都已無法辨識。
	index := readFile(t, c.indexFile())
	write(t, c.indexFile(), regexp.MustCompile(`"scope":\[[^\]]*\]`).ReplaceAllString(index, `"scope":["global"]`))
	if os.RemoveAll(c.a) != nil || os.RemoveAll(c.b) != nil {
		t.Fatal("無法移除")
	}
	munin(t, exitOK, "memory-import", "--hidden")
	if _, err := keeperJobs["history-index"].Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	out := munin(t, exitOK, "memory-import") // Keeper 與只列出位置都不算已告知
	both("同步回較寬的索引")
	wantContains(t, out, "範圍", "同時符合", "project:"+c.idA, "--scope")
	wantLacks(t, munin(t, exitOK, "memory-import"), "同時符合") // 只告知一次

	// 使用者自行加上的限制也保留。
	write(t, c.indexFile(), strings.Replace(readFile(t, c.indexFile()), `"scope":[`, `"scope":["ai:codex",`, 1))
	c.update()
	write(t, c.indexFile(), strings.Replace(readFile(t, c.indexFile()), `"ai:codex",`, "", 1))
	c.update()
	both("加上平台限制之後")
	if !slices.Contains(scope(), "ai:codex") {
		t.Errorf("曾經看過的限制不應因同步回舊版本而消失：%v", scope())
	}

	// 來源已不存在，加上限制之後才設為隔離：告知時不列出讀不到的索引。
	write(t, c.indexFile(), regexp.MustCompile(`"scope":\[[^\]]*\]`).ReplaceAllString(readFile(t, c.indexFile()), `"scope":["global"]`))
	if err := os.WriteFile(c.path("export.json"), []byte("[]"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := keeperJobs["history-index"].Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	both("來源不存在時")
	munin(t, exitOK, "memory-access", "--limit", "project:"+c.idA+"=isolated")
	t.Chdir(newRepo(t, c.path("elsewhere"), "其他", "")) // 甲的目錄已移除，沒有 Git 紀錄的目錄可能就是它
	wantLacks(t, munin(t, exitOK, "memory-import", "--project", "none"), "同時符合", "project:"+c.idA)
	munin(t, exitOK, "memory-access", "--limit", "project:"+c.idA+"=read-write", "--confirm")
	wantContains(t, munin(t, exitOK, "memory-import"), "同時符合", "project:"+c.idA)
}

// 範圍加上限制的說明寫不出去時不算已告知，下次再列出。
func TestUndeliveredScopeNoticeIsToldAgain(t *testing.T) {
	c := newChats(t, false)
	c.put("one", claudeLines(c.a, said{"user", "2026-02-01", echo}))
	c.update()
	write(t, c.indexFile(), strings.Replace(readFile(t, c.indexFile()), `"scope":["project:`+c.idA+`"]`, `"scope":["global"]`, 1))
	for range 2 {
		var stderr bytes.Buffer
		if code := run([]string{"memory-import"}, &cutWriter{}, &stderr); code == exitOK {
			t.Error("輸出寫不出去時不應以 0 結束")
		}
	}
	wantContains(t, munin(t, exitOK, "memory-import"), "同時符合", "project:"+c.idA)
	wantLacks(t, munin(t, exitOK, "memory-import"), "同時符合")
}

// 說明被前面的內容連帶遮蔽時，使用者看不到限制，因此保留到看得見的那一次。
func TestMaskedScopeNoticeIsToldAgain(t *testing.T) {
	c := newChats(t, false)
	c.put("one", claudeLines(c.a, said{"user", "2026-02-01", echo}))
	c.update()
	index := readFile(t, c.indexFile())
	write(t, c.indexFile(), strings.Replace(index, `"scope":["project:`+c.idA+`"]`, `"scope":["global"]`, 1))
	broken := c.path("-----BEGIN-SYNTHETIC")
	write(t, filepath.Join(broken, "x", conversation(2)+".jsonl"), claudeLines(c.a, said{"user", "2026-02-01", "合成"})+"{毀損\n")
	config := c.path(".munin", "config.json")
	settings := readFile(t, config) // 正常的授權會拒絕這個位置，因此直接改寫設定
	write(t, config, strings.Replace(settings, `"import_sources": [`, `"import_sources": [{"format":"claude-sessions","path":`+strings.TrimSpace(jsonLine(broken))+`},`, 1))
	for range 2 {
		out := munin(t, exitOK, "memory-import")
		wantContains(t, out, memory.Hidden)
		wantLacks(t, out, "同時符合")
	}
	if readFile(t, c.indexFile()) != index {
		t.Error("限制應已補回")
	}
	write(t, config, settings)
	wantContains(t, munin(t, exitOK, "memory-import"), "同時符合", "project:"+c.idA)
	wantLacks(t, munin(t, exitOK, "memory-import"), "同時符合")
}

// 排除不讀取來源，仍依目前的歸屬與隨拋紀錄核對。目錄已不存在時無法重新辨識，沿用紀錄，否則毀損的來源沒有辦法結束。
func TestExcludingFollowsTheCurrentOrigin(t *testing.T) {
	none := []string{"--ai", "none", "--account", "none", "--project", "none"}
	for name, c := range map[string]struct {
		change func(c *chats)
		want   int
	}{
		"沒有改變": {func(*chats) {}, exitOK},
		"目錄移走": {func(c *chats) {
			if err := os.Rename(c.path("scratch"), c.path("former")); err != nil {
				t.Fatal(err)
			}
		}, exitOK},
		"目錄改為連到隔離的專案": {func(c *chats) {
			if err := errors.Join(os.Rename(c.path("scratch"), c.path("former")), os.Symlink(c.b, c.path("scratch"))); err != nil {
				t.Fatal(err)
			}
		}, exitFailed},
		"對話記為唯讀的隨拋": {func(c *chats) {
			sum := sha256.Sum256([]byte(conversation(1)))
			write(t, c.path(".munin", "ephemeral-chats", hex.EncodeToString(sum[:])+".read-only"), "")
		}, exitFailed},
	} {
		t.Run(name, func(t *testing.T) {
			f := newChats(t, false)
			if err := os.Mkdir(f.path("scratch"), 0o700); err != nil {
				t.Fatal(err)
			}
			f.put("one", claudeLines(f.path("scratch"), said{"user", "2026-02-01", echo}))
			f.update()
			munin(t, exitOK, "memory-access", "--limit", "project:"+f.idB+"=isolated")
			c.change(f)
			before := readFile(t, f.path(".munin", "import-record.json"))
			munin(t, c.want, append(append([]string{"memory-import-apply"}, none...), "--item", f.item, "--exclude")...)
			if same := readFile(t, f.path(".munin", "import-record.json")) == before; same != (c.want != exitOK) {
				t.Errorf("匯入紀錄是否不變：%v", same)
			}
		})
	}
}

// slowWriter 在第一次寫入時先執行 meanwhile，重現輸出被擋住的期間另一個命令已完成。
type slowWriter struct {
	got       strings.Builder
	meanwhile func()
}

func (w *slowWriter) Write(p []byte) (int, error) {
	if run := w.meanwhile; run != nil {
		w.meanwhile = nil
		run()
	}
	return w.got.Write(p)
}

// 較早的命令送出的是當時的限制。輸出期間另一個命令又加上限制或索引，而使用者還沒有看到時，須保留到下次告知。
func TestOlderOutputKeepsNewerScopeNotice(t *testing.T) {
	const day = "2026-02-01"
	for name, second := range map[string]func(c *chats) (left string){
		"沒有其他變更": func(*chats) string { return "" },
		"新的限制被遮蔽": func(c *chats) string {
			c.put("one", claudeLines(c.a, said{"user", day, echo})+claudeLines(c.b, said{"user", day, "乙的合成內容"}))
			broken := c.path("-----BEGIN-SYNTHETIC")
			write(t, filepath.Join(broken, "x", conversation(2)+".jsonl"), claudeLines(c.a, said{"user", day, "合成"})+"{毀損\n")
			config := c.path(".munin", "config.json")
			settings := readFile(t, config)
			write(t, config, strings.Replace(settings, `"import_sources": [`, `"import_sources": [{"format":"claude-sessions","path":`+strings.TrimSpace(jsonLine(broken))+`},`, 1))
			out := munin(t, exitOK, "memory-import")
			wantContains(t, out, memory.Hidden)
			wantLacks(t, out, "同時符合")
			write(t, config, settings)
			return "project:" + c.idB
		},
		"新的限制寫不出去": func(c *chats) string {
			c.put("one", claudeLines(c.a, said{"user", day, echo})+claudeLines(c.b, said{"user", day, "乙的合成內容"}))
			if code := run([]string{"memory-import"}, &cutWriter{}, io.Discard); code != exitFailed {
				t.Errorf("輸出寫不出去時結束碼 %d", code)
			}
			return "project:" + c.idB
		},
		"新的索引寫不出去": func(c *chats) string { // 例如由其他設備同步而來
			index := strings.Replace(readFile(t, c.indexFile()), `"scope":["project:`+c.idA+`"]`, `"scope":["global"]`, 1)
			write(t, filepath.Join(c.library, "history", "synced.md"), regexp.MustCompile(`m-[0-9a-f]{16}`).ReplaceAllString(index, "m-00000000000000aa"))
			if code := run([]string{"memory-import"}, &cutWriter{}, io.Discard); code != exitFailed {
				t.Errorf("輸出寫不出去時結束碼 %d", code)
			}
			return "m-00000000000000aa"
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newChats(t, false)
			c.put("one", claudeLines(c.a, said{"user", day, echo}))
			c.update()
			write(t, c.indexFile(), strings.Replace(readFile(t, c.indexFile()), `"scope":["project:`+c.idA+`"]`, `"scope":["global"]`, 1))
			left := ""
			first := &slowWriter{meanwhile: func() { left = second(c) }}
			if code := run([]string{"memory-import"}, first, io.Discard); code != exitOK {
				t.Fatalf("結束碼 %d", code)
			}
			if first.meanwhile != nil {
				t.Fatal("沒有在輸出時執行另一個命令")
			}
			wantContains(t, first.got.String(), "同時符合", "project:"+c.idA)
			if left != "" {
				wantLacks(t, first.got.String(), left)
				wantContains(t, munin(t, exitOK, "memory-import"), "同時符合", left)
			}
			wantLacks(t, munin(t, exitOK, "memory-import"), "同時符合")
		})
	}
}

// B-4：移除限制時當場重新核對來源，仍有效的不能移除。
func TestRemovingALimitChecksTheSources(t *testing.T) {
	c := newChats(t, false)
	text := claudeLines(c.a, said{"user", "2026-02-01", echo})
	c.put("one", text)
	c.visible()
	global := []string{"memory-import-apply", "--item", c.item, "--scope", "global"}
	confirmed := append(slices.Clone(global), "--confirm")
	before := snapshot(t, c.home)
	munin(t, exitNeedsConfirm, global...)
	wantContains(t, munin(t, exitUsage, confirmed...), "目前的來源仍屬於")
	c.put("one", text+"{毀損\n")
	wantContains(t, munin(t, exitFailed, confirmed...), "沒有完整讀取")
	c.put("one", text)
	if after := snapshot(t, c.home); !sameFiles(before, after) {
		t.Error("拒絕時不應變更任何檔案")
	}
	munin(t, exitUsage, "memory-import-apply", "--item", chatItem("claude", "unknown"), "--scope", "global", "--confirm")
	munin(t, exitUsage, "memory-import-apply", "--item", c.item, "--scope", "錯誤", "--confirm")

	// 甲已不存在，限制才是歷史紀錄。移除後不再加回，同一目錄重新登記時則由來源重新加上。
	root := c.a + "-moved"
	if err := os.Rename(c.a, root); err != nil {
		t.Fatal(err)
	}
	c.update()
	wantContains(t, readFile(t, c.indexFile()), "project:"+c.idA)
	munin(t, exitOK, confirmed...)
	wantLacks(t, readFile(t, c.indexFile()), "project:")
	if record := c.record(); record["source"] != nil || record["done"] != nil {
		t.Errorf("來源判斷應失效：%v", record)
	}
	c.update()
	wantLacks(t, readFile(t, c.indexFile()), "project:")
	if err := os.Rename(root, c.a); err != nil {
		t.Fatal(err)
	}
	c.update()
	wantContains(t, readFile(t, c.indexFile()), "project:"+c.idA)

	// 沒有寫入權限時不能移除，即使來源已不屬於它，或索引中的限制還沒有匯入。
	if err := os.Rename(c.a, root); err != nil {
		t.Fatal(err)
	}
	c.update()
	index := readFile(t, c.indexFile())
	munin(t, exitOK, "memory-access", "--limit", "ai:claude=read-only")
	wantContains(t, munin(t, exitFailed, append(slices.Clone(confirmed), "--ai", "codex")...), "內容來源的授權")
	munin(t, exitOK, "memory-access", "--limit", "ai:claude=read-write", "--confirm")
	munin(t, exitOK, "memory-access", "--limit", "ai:codex=isolated")
	write(t, c.indexFile(), strings.Replace(index, `"scope":[`, `"scope":["ai:codex",`, 1))
	wantContains(t, munin(t, exitFailed, append(slices.Clone(confirmed), "--ai", "claude")...), "內容所屬範圍")
	munin(t, exitOK, "memory-access", "--limit", "ai:codex=read-write", "--confirm")
	write(t, c.indexFile(), "")
	munin(t, exitOK, "memory-access", "--limit", "project:"+c.idA+"=isolated")
	t.Chdir(newRepo(t, c.path("elsewhere"), "其他", "")) // 甲的目錄已移除，沒有 Git 紀錄的目錄可能就是它
	wantContains(t, munin(t, exitFailed, append(slices.Clone(confirmed), "--project", "none")...), "內容所屬範圍")
	wantContains(t, munin(t, exitFailed, "memory-import-apply", "--item", c.item, "--exclude", "--project", "none"), "內容所屬範圍")
	munin(t, exitOK, "memory-access", "--limit", "project:"+c.idA+"=read-write", "--confirm")

	// 排除後不再更新它的索引。
	write(t, c.indexFile(), index)
	apply(t, exitOK, []string{c.item}, "--exclude")
	wantContains(t, munin(t, exitUsage, confirmed...), "已排除")
	if readFile(t, c.indexFile()) != index {
		t.Error("排除後不應變更索引")
	}
}

// sharer 是共用同一份記憶庫的一台電腦。切換後 HOME 與本機狀態都不同，記憶庫的檔案相同。
type sharer string // Runtime Root

func (c *chats) device(name string) sharer {
	c.Helper()
	d := c.path("devices", name)
	for file, content := range snapshot(c.T, c.path(".munin")) {
		if !strings.HasSuffix(file, "/") && !strings.HasPrefix(file, "import-") {
			write(c.T, filepath.Join(d, file), content)
		}
	}
	return sharer(d)
}

func (c *chats) on(d sharer) { c.Setenv("MUNIN_RUNTIME_ROOT", string(d)) }

// 等待鎖的期間專案資料夾被移走，辨識結果改變，不能依舊的結果寫入範圍。
func TestProjectsAreCheckedAgainAfterWaiting(t *testing.T) {
	c := newChats(t, false)
	c.put("one", claudeLines(c.a, said{"user", "2026-02-01", echo}))
	unlock, err := memory.Lock(c.path(".munin", "library.lock"))
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	done := make(chan int)
	go func() { done <- run([]string{"memory-import"}, &out, &out) }()
	time.Sleep(300 * time.Millisecond)
	if err := os.Rename(c.a, c.a+"-moved"); err != nil {
		t.Fatal(err)
	}
	unlock()
	if code := <-done; code != exitFailed {
		t.Errorf("專案的辨識結果改變後應停止，結束碼 %d\n%s", code, out.String())
	}
	if text, err := os.ReadFile(c.indexFile()); err == nil {
		t.Errorf("不應寫入索引：\n%s", text)
	}
}

// A-2：每台設備各確認一次之後，不再有設備加回，與順序無關。
func TestDevicesAgreeAfterEachRemovesALimit(t *testing.T) {
	for _, order := range [][]int{{0, 1}, {1, 0}} {
		for _, between := range []bool{true, false} { // 第二台確認之前，第一台是否又執行過匯入
			t.Run(fmt.Sprint(order, between), func(t *testing.T) {
				c := newChats(t, false)
				devices := []sharer{c.device("a"), c.device("b")}
				c.put("one", claudeLines(c.a, said{"user", "2026-02-01", "討論"}))
				for _, d := range devices {
					c.on(d)
					c.update()
				}
				if err := os.RemoveAll(c.a); err != nil {
					t.Fatal(err)
				}
				first, second := devices[order[0]], devices[order[1]]
				remove := func(d sharer) {
					c.on(d)
					munin(t, exitOK, "memory-import-apply", "--item", c.item, "--scope", "global", "--confirm")
				}
				remove(first)
				c.on(second)
				c.update()
				wantContains(t, readFile(t, c.indexFile()), "project:"+c.idA) // 第二台還沒確認
				if between {
					c.on(first)
					c.update()
				}
				remove(second)
				for range 2 {
					for _, d := range devices {
						c.on(d)
						c.update()
						wantLacks(t, readFile(t, c.indexFile()), "project:")
					}
				}
			})
		}
	}
}

// 兩台設備的副本不同時，來源每次變動後各寫一次就不再改寫，不論有沒有待分類的內容。
func TestDevicesDoNotRewriteEachOther(t *testing.T) {
	for _, mode := range []string{"index", "full"} {
		t.Run(mode, func(t *testing.T) {
			c := newChats(t, true)
			prefer(t, "history_import="+mode)
			c.revoke("orca-claude")
			devices := []sharer{c.device("a"), c.device("b")}
			ask := claudeLines("", said{"assistant", "2026-02-01", "注意 Token 用量"})
			texts := []string{claudeLines("", said{"user", "2026-02-01", "甲的開頭"}) + ask, claudeLines("", said{"user", "2026-02-01", "乙的開頭"}, said{"user", "2026-02-02", "續談"}) + ask}
			turn := func() (written bool) {
				for i, d := range devices {
					c.on(d)
					c.put("one", texts[i])
					before := snapshot(t, c.library)
					c.update()
					written = written || !sameFiles(before, snapshot(t, c.library))
				}
				return written
			}
			turn()
			turn()
			for range 3 {
				if turn() {
					t.Fatal("兩台設備反覆改寫同一筆索引")
				}
			}
			texts[0] += claudeLines("", said{"user", "2026-02-03", "新的一則"})
			if !turn() {
				t.Error("來源改變時應更新")
			}
			if turn() {
				t.Error("更新後應停止")
			}
		})
	}
}

// B-5、B10、B12：舊版索引的標題無法證明是誰寫的，因此不改寫、不提供，由使用者確認。
// 舊紀錄的摘要也不能證明：平台後來採用使用者寫的標題時，舊版會記下相同的摘要。只有對話確實有未提供的內容時才先移除。
func TestOldIndexesAreRecognized(t *testing.T) {
	old := func(id, title string) string {
		return "## " + title + "\n<!-- munin {\"id\":\"" + id + "\",\"kind\":\"history\",\"scope\":[\"global\"],\"sources\":[\"" + chatItem("claude", conversation(1)) +
			"\"],\"status\":\"active\"} -->\n- 來源：Claude Code 對話\n- 期間：2026-02-01 至 2026-02-01，1 則訊息\n- 原文：munin memory-history " + chatItem("claude", conversation(1)) + "\n"
	}
	const id = "m-00000000000000aa"
	open := claudeLines("", said{"user", "2026-02-01", echo})
	for name, x := range map[string]struct {
		title, known, source, want string
		unsure                     bool
	}{
		"與舊紀錄相同":      {title: echo, known: titleHash(echo), source: open, want: echo, unsure: true},
		"與舊紀錄相同，後來遮蔽": {title: echo, known: titleHash(echo), source: open + titleLine("資料庫密碼"), want: generic},
		"與舊紀錄相同，沒有來源": {title: echo, known: titleHash(echo), want: echo, unsure: true},
		"與舊紀錄相同，讀取失敗": {title: echo, known: titleHash(echo), source: open + "{毀損\n", want: echo, unsure: true},
		"與舊紀錄不同":      {title: "我的標題", known: titleHash(echo), source: open, want: "我的標題", unsure: true},
		"與舊紀錄不同，後來遮蔽": {title: echo, known: titleHash("其他"), source: open + titleLine("資料庫密碼"), want: echo, unsure: true},
		"沒有紀錄，與來源相同":  {title: echo, source: open, want: echo, unsure: true},
		"沒有紀錄，與來源不同":  {title: "ExampleOnlyOther", source: open, want: "ExampleOnlyOther", unsure: true},
		"沒有紀錄也沒有來源":   {title: echo, want: echo, unsure: true},
		"已是通用標題":      {title: generic, source: open, want: generic},
	} {
		t.Run(name, func(t *testing.T) {
			c := newChats(t, false)
			if x.source != "" {
				c.put("one", x.source)
			}
			write(t, c.indexFile(), old(id, x.title))
			if x.known != "" {
				write(t, c.path(".munin", "import-record.json"), jsonLine(map[string]any{c.item: map[string]any{"indexed": "999", "stamp": "0", "title": x.known}}))
			}
			if x.title != generic { // 匯入前也不提供
				wantContains(t, c.search(x.title), "沒有找到")
			}
			out := munin(t, exitOK, "memory-import")
			entry := memory.ParseDocument([]byte(readFile(t, c.indexFile()))).Entries()[0]
			if entry.Title != x.want || entry.ID != id {
				t.Errorf("標題應為 %q：%+v", x.want, entry)
			}
			if x.unsure {
				wantContains(t, out, "舊版索引", id, `"index":2`, "清空標題", "history/ 的檔案照常同步", "只需在一台", "private/history/ 的只留在這台電腦", "在 private/history/ 的不會")
				wantLacks(t, readFile(t, c.indexFile()), `"index"`)
				wantLacks(t, c.search(c.item), "\n"+x.title+"\n")
				if record := c.path(".munin", "import-record.json"); x.source != "" || x.known != "" {
					if topic := c.record()["topic"]; topic != x.title { // 這台電腦的主題恰好相同時仍可搜尋
						wantContains(t, c.search(x.title), "沒有找到")
					}
					if err := os.Rename(record, record+".bak"); err != nil {
						t.Fatal(err)
					}
					wantContains(t, c.search(x.title), "沒有找到") // 沒有紀錄的設備也不提供
					if err := os.Rename(record+".bak", record); err != nil {
						t.Fatal(err)
					}
				}
				// 清空標題就改為通用標題。
				c.retitle("")
				if x.source != "" || x.known != "" {
					wantLacks(t, munin(t, exitOK, "memory-import"), "舊版索引")
					if c.title() != generic {
						t.Errorf("清空後的標題是 %q", c.title())
					}
					wantContains(t, readFile(t, c.indexFile()), `"index":2`)
				}
			} else {
				wantLacks(t, out, "舊版索引")
				wantContains(t, readFile(t, c.indexFile()), `"index":2`)
			}
			wantContains(t, munin(t, exitOK, "memory-import"), "新增或更新 0 個對話")
		})
	}

	// 有未提供的內容必須是這次完整讀取的結果。來源不見後不能依先前的紀錄移除標題，恢復後才處理。
	const other = "ExampleOnlyOther"
	for _, keeper := range []bool{false, true} {
		c := newChats(t, keeper)
		hidden := open + titleLine("資料庫密碼")
		c.put("one", hidden)
		write(t, c.indexFile(), old(id, other))
		write(t, c.path(".munin", "import-record.json"), jsonLine(map[string]any{c.item: map[string]any{"indexed": "999", "stamp": "0", "title": titleHash(echo)}}))
		c.update()
		if c.title() != other {
			t.Fatalf("摘要不同的標題應保留：%q", c.title())
		}
		if err := os.Remove(c.file("one")); err != nil {
			t.Fatal(err)
		}
		c.retitle(echo)
		synced := readFile(t, c.indexFile())
		c.update()
		if text := readFile(t, c.indexFile()); text != synced {
			t.Errorf("來源不存在時不應改寫：\n%s", text)
		}
		wantContains(t, munin(t, exitOK, "memory-import"), "舊版索引 1 筆", id)
		c.put("one", hidden)
		c.update()
		if c.title() != generic {
			t.Errorf("恢復來源並完整讀取後應移除：%q", c.title())
		}
		if !keeper {
			wantContains(t, c.out, "1 筆索引先前的標題", "移除", id)
		}
		wantLacks(t, munin(t, exitOK, "memory-import"), "先前的標題", "舊版索引")
	}

	// 編輯時出錯的條目讀不出來，匯入時列出所在的檔案，修正後恢復。
	for name, edit := range map[string][2]string{
		"漏掉逗號":      {`"status":"active"`, `"status":"active" "index":2`},
		"連標題符號一起刪除": {"## " + other + "\n", "\n"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newChats(t, false)
			c.put("one", open)
			second := strings.ReplaceAll(old("m-00000000000000bb", "另一筆"), c.item, chatItem("claude", conversation(2)))
			text := second + "\n" + old(id, other)
			write(t, c.indexFile(), text)
			out := munin(t, exitOK, "memory-import")
			wantContains(t, out, `<!-- munin {…,"status":"active"} -->`, `<!-- munin {…,"status":"active","index":2} -->`)
			wantLacks(t, out, "無法解析")
			at := strings.LastIndex(text, edit[0])
			write(t, c.indexFile(), text[:at]+edit[1]+text[at+len(edit[0]):])
			wantContains(t, munin(t, exitOK, "memory-import"), "註解無法解析", "history/2026-02.md")
			write(t, c.indexFile(), text)
			wantLacks(t, munin(t, exitOK, "memory-import"), "無法解析")
		})
	}

	// 已處理完之後，才由同步取得舊版索引。版本值不正確的也是舊版。
	for _, mark := range []string{"", `,"index":1`, `,"index":"2"`, `,"index":null`} {
		c := newChats(t, false)
		c.put("one", open)
		c.visible()
		synced := strings.Replace(old(id, "ExampleOnlyOther"), `"status":"active"`, `"status":"active"`+mark, 1)
		write(t, c.indexFile(), synced)
		for range 2 {
			out := munin(t, exitOK, "memory-import")
			wantContains(t, out, "舊版索引", id)
			wantContains(t, c.search("ExampleOnlyOther"), "沒有找到")
			wantContains(t, c.search(echo), generic+"："+echo) // 主題取自這台電腦的紀錄，不受影響
			if text := readFile(t, c.indexFile()); text != synced {
				t.Fatalf("確認以前不應改寫：\n%s", text)
			}
		}
	}

	// 確認以前，同步到沒有紀錄的設備時同樣不顯示。在任何一台確認後，標題隨檔案同步，不再改寫。
	c := newChats(t, false)
	c.put("one", open)
	a, b := c.device("a"), c.device("b")
	c.on(a)
	write(t, c.indexFile(), old(id, "我的標題"))
	c.update()
	c.on(b)
	wantContains(t, c.search("我的標題"), "沒有找到")
	write(t, c.indexFile(), strings.Replace(readFile(t, c.indexFile()), `"status":"active"`, `"status":"active","index":2`, 1))
	wantContains(t, c.search("我的標題"), "我的標題\n")
	c.on(a)
	c.put("one", open+claudeLines("", said{"user", "2026-02-02", "續談"}))
	wantLacks(t, munin(t, exitOK, "memory-import"), "舊版索引")
	wantContains(t, c.search("我的標題"), "我的標題\n")
	if c.title() != "我的標題" {
		t.Errorf("確認後的標題變成 %q", c.title())
	}
}

// A-1 與第 5 節：不明物件只停止有依據的對話，新設備與分批匯入都能完成。
func TestStrangeObjectsStopOnlyRelatedConversations(t *testing.T) {
	chat := func(n int, title, text string) map[string]any {
		return map[string]any{"uuid": conversation(n), "name": title, "chat_messages": []any{map[string]string{"sender": "human", "text": text, "created_at": "2026-02-01T12:00:00Z"}}}
	}
	strange := map[string]any{"kind": "project", "note": "沒有識別"}
	setup := func(t *testing.T, objects ...any) *chats {
		c := newChats(t, false)
		prefer(t, "history_import=full")
		write(t, c.path("export.json"), jsonLine(objects))
		allow(t, "claude-export", c.path("export.json"))
		return c
	}
	t.Run("分批匯入", func(t *testing.T) {
		c := setup(t, chat(1, "", "第一個"), strange, chat(2, "", "第二個"))
		_, items := wantWaiting(t, 2)
		apply(t, exitOK, items[0], "--skip")
		_, items = wantWaiting(t, 1)
		apply(t, exitOK, items[0], "--skip")
		c.unfinished(0)
		before := snapshot(t, c.home)
		wantWaiting(t, 0)
		wantSame(t, before, snapshot(t, c.home))
	})
	t.Run("新設備只有索引", func(t *testing.T) {
		c := setup(t, chat(1, "", "第一個"), strange, chat(2, "", "第二個"))
		wantWaiting(t, 2)
		c.on(c.device("new"))
		out, _ := wantWaiting(t, 2)
		wantLacks(t, out, "未完成安全核對")
		wantContains(t, out, "第一個", "第二個")
	})
	t.Run("物件中出現識別", func(t *testing.T) {
		c := setup(t, chat(1, "", echo), chat(2, "", "另一個"))
		wantWaiting(t, 2)
		// 欄位改名（N5），以及只是文字提到，都只停止被提到的對話。
		for _, object := range []map[string]any{{"id": conversation(1), "messages": 1}, {"text": "請看 " + conversation(1) + " 的內容"}, {conversation(1): "資料庫密碼"}} {
			write(t, c.path("export.json"), jsonLine([]any{object, chat(1, "", echo), chat(2, "", "另一個")}))
			out, _ := wantWaiting(t, 1)
			wantContains(t, out, "另一個", "未完成安全核對：1 項", c.item)
			wantLacks(t, out+c.history(), echo)
		}
		// 不重新匯出時，可以排除這個對話來結束。
		apply(t, exitOK, []string{c.item}, "--exclude")
		c.unfinished(0)
	})
	t.Run("曾提供的副本變成不明物件", func(t *testing.T) {
		c := setup(t, chat(1, "資料庫密碼", echo))
		c.put("one", claudeLines("", said{"user", "2026-02-01", echo}))
		c.hidden()
		write(t, c.path("export.json"), jsonLine([]any{map[string]any{"name": "資料庫密碼"}, chat(2, "", "另一個")}))
		c.hidden()
		c.unfinished(1)
	})
	t.Run("同一份匯出中的另一份副本變成不明物件", func(t *testing.T) {
		c := setup(t, chat(1, "", echo), chat(1, "資料庫密碼", echo))
		c.hidden()
		c.unfinished(0)
		write(t, c.path("export.json"), jsonLine([]any{chat(1, "", echo), map[string]any{"name": "資料庫密碼"}}))
		c.hidden()
		c.unfinished(1)
	})
	t.Run("第一次匯入就有遮蔽", func(t *testing.T) {
		masked := chat(1, "", echo)
		masked["chat_messages"] = append(masked["chat_messages"].([]any), map[string]string{"sender": "assistant", "text": "注意 Token 用量", "created_at": "2026-02-01T12:00:00Z"})
		c := setup(t, masked, strange, chat(2, "", "另一個"))
		c.hidden()
		wantContains(t, c.unfinished(1), "另一個")
	})
	t.Run("識別仍在但欄位毀損", func(t *testing.T) {
		c := setup(t, chat(1, "資料庫密碼", echo), chat(2, "", "另一個"))
		c.put("one", claudeLines("", said{"user", "2026-02-01", echo}))
		c.hidden()
		write(t, c.path("export.json"), jsonLine([]any{map[string]any{"uuid": conversation(1), "name": 3, "chat_messages": "x"}, chat(2, "", "另一個")}))
		c.hidden()
		wantContains(t, c.unfinished(1), "另一個")
	})
}

// 索引的範圍不允許寫入時不改寫也不新增，對話留待下次。
func TestIndexesThatCannotBeWrittenAreLeftAlone(t *testing.T) {
	c := newChats(t, false)
	open := claudeLines("", said{"user", "2026-02-01", echo})
	c.put("one", open)
	c.visible()
	write(t, c.indexFile(), strings.Replace(readFile(t, c.indexFile()), `"scope":["global"]`, `"scope":["environment:e-other"]`, 1))
	c.update()
	munin(t, exitOK, "memory-access", "--limit", "environment:e-other=read-only")
	index := readFile(t, c.indexFile())
	c.put("one", open+claudeLines("", said{"user", "2026-02-02", "後續"}))
	for _, restore := range []bool{false, true} { // 改寫既有的索引，再試移除後新增
		if restore {
			index = ""
			write(t, c.indexFile(), index)
			c.editRecord(func(record map[string]map[string]any) { delete(record[c.item], "indexed") })
		}
		for range 2 {
			wantContains(t, munin(t, exitOK, "memory-import", "--environment", "none"), "新增或更新 0 個對話", "授權不允許或來自隨拋聊天 1 項")
			if got := readFile(t, c.indexFile()); got != index {
				t.Errorf("不應寫入索引：\n%s", got)
			}
			if record := c.record(); record["source"] != nil || record["done"] != nil {
				t.Errorf("索引還沒更新，不應記為完成：%v", record)
			}
		}
	}
	munin(t, exitOK, "memory-access", "--limit", "environment:e-other=read-write", "--confirm")
	c.update()
	wantContains(t, readFile(t, c.indexFile()), "2 則訊息", "environment:e-other")
}

// 第 11 節：使用者移除的索引不因改由另一種格式提供而重建，真的有新訊息時才重建。
func TestRemovedIndexesStayRemovedAcrossFormats(t *testing.T) {
	c := newChats(t, false)
	c.put("one", claudeLines("", said{"user", "2026-02-01", echo}))
	c.visible()
	write(t, c.indexFile(), "")
	export := func(texts ...string) {
		var messages []any
		for i, text := range texts {
			messages = append(messages, map[string]string{"sender": "human", "text": text, "created_at": fmt.Sprintf("2026-02-%02dT12:00:00Z", i+1)})
		}
		write(t, c.path("export.json"), jsonLine([]any{map[string]any{"uuid": conversation(1), "name": "", "chat_messages": messages}}))
	}
	export(echo)
	allow(t, "claude-export", c.path("export.json"))
	if err := os.Remove(c.file("one")); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		c.update()
		wantLacks(t, readFile(t, c.indexFile()), c.item)
	}
	export(echo, "後續")
	c.visible()
}

// 第 4 節：需要的欄位形式不符時不能確定內容，這個對話停止提供。不需要的紀錄不受影響。
func TestUnexpectedFormsStopTheConversation(t *testing.T) {
	const day = "2026-02-01"
	claude := func(more ...any) string { // 第一則正常，more 是接著的訊息
		messages := append([]any{map[string]string{"sender": "human", "text": echo, "created_at": day + "T12:00:00Z"}}, more...)
		return jsonLine([]any{map[string]any{"uuid": conversation(1), "name": "", "chat_messages": messages}})
	}
	exported := claude()
	type fields = map[string]any
	node := func(parent string, message any) fields { return fields{"parent": parent, "message": message} }
	first := fields{"author": fields{"role": "user"}, "create_time": 1769947200, "content": fields{"content_type": "text", "parts": []any{echo}}}
	chatgpt := func(current any, second any) string {
		return jsonLine([]any{fields{"conversation_id": conversation(1), "title": "", "current_node": current, "mapping": fields{"a": node("", first), "b": second}}})
	}
	for format, lines := range map[string]map[string]bool{ // 值表示仍可判斷
		"claude-sessions": {
			`{"type":3}`: false, `{"type":"user","cwd":3,"message":{"content":"x"}}`: false,
			`{"type":"user"}`: false, `{"type":"user","message":3}`: false, `{"type":"user","message":{}}`: false,
			`{"type":"user","message":{"content":{"a":1}}}`:                    false,
			`{"type":"user","message":{"content":[{"type":"text","text":3}]}}`: false,
			`{"type":"user","isMeta":"x","message":{"content":"x"}}`:           false,
			`{"type":"user","timestamp":3,"message":{"content":"x"}}`:          false,
			`[1]`:                             true,
			`{"type":"progress","message":3}`: true, `{"type":"user","message":{"content":[{"type":"image","text":3}]}}`: true,
		},
		"codex-sessions": {
			`{"type":3}`: false, `{"type":"response_item"}`: false, `{"type":"response_item","payload":3}`: false,
			`{"type":"event_msg","payload":{"type":3}}`: false, `{"type":"turn_context","payload":{"cwd":3}}`: false,
			`{"type":"event_msg","timestamp":3,"payload":{"type":"user_message","message":"x"}}`: false,
			`{"type":"event_msg","payload":{"type":"user_message"}}`:                             false,
			`{"type":"response_item","payload":{"type":"message","role":3,"content":"x"}}`:       false,
			`{"type":"response_item","payload":{"type":"message","role":"user"}}`:                false,
			`{"type":"response_item","payload":{"type":"message","role":"user","content":3}}`:    false,
			`{"type":"compacted","payload":3}`:                                                   true, `{"type":"response_item","payload":{"type":"reasoning","content":3}}`: true,
		},
		"claude-export": {strings.TrimSuffix(exported, "]\n"): false, exported + "x": false, exported + "\n": true,
			strings.TrimSuffix(exported, "]\n") + "}": false,
			claude(3): false, claude(fields{"sender": "human"}): false, claude(fields{"sender": "human", "text": 3}): false,
			claude(fields{"sender": "human", "content": []any{fields{"type": "text", "text": 3}}}): false,
			claude(fields{"sender": "human", "text": "", "content": []any{}}):                      true, claude(fields{"sender": "system", "text": 3}): true},
		"chatgpt-export": {
			chatgpt("b", node("a", nil)): true, chatgpt("b", node("a", fields{"author": fields{"role": "tool"}, "content": 3})): true,
			chatgpt("b", node("a", fields{"author": fields{"role": "assistant"}, "content": fields{"content_type": "code", "text": "x"}})): true,
			chatgpt(nil, node("a", nil)): false, chatgpt("", node("a", nil)): false, chatgpt(3, node("a", nil)): false,
			chatgpt("c", node("a", nil)): false, chatgpt("b", 3): false, chatgpt("b", node("z", nil)): false,
			chatgpt("b", node("a", fields{"author": 3})):                                               false,
			chatgpt("b", node("a", fields{"author": fields{"role": "user"}, "content": 3})):            false,
			chatgpt("b", node("a", fields{"author": fields{"role": "assistant"}, "create_time": "x"})): false,
		},
	} {
		for line, ok := range lines {
			t.Run(format+"/"+line[max(0, len(line)-90):], func(t *testing.T) {
				c := newChats(t, false)
				id := c.item
				switch format {
				case "claude-sessions":
					c.put("one", claudeLines("", said{"user", day, echo})+line+"\n")
				case "codex-sessions":
					codexChat(t, c.path("codex"), 1, "", said{"user", day, echo})
					paths, err := filepath.Glob(c.path("codex", "*", "*", "*", "*.jsonl"))
					if err != nil || len(paths) != 1 {
						t.Fatal(paths, err)
					}
					write(t, paths[0], readFile(t, paths[0])+line+"\n")
					allow(t, format, c.path("codex"))
					id = chatItem("codex", conversation(1))
				default:
					write(t, c.path("export.json"), line)
					allow(t, format, c.path("export.json"))
					id = chatItem(strings.TrimSuffix(format, "-export"), conversation(1))
				}
				c.unfinished(map[bool]int{true: 0, false: 1}[ok])
				var out strings.Builder
				run([]string{"memory-history", id}, &out, &out)
				if got := strings.Contains(out.String(), echo) && strings.Contains(c.search(echo), "："+echo); got != ok {
					t.Errorf("提供內容應為 %v：\n%s", ok, out.String())
				}
			})
		}
	}
}

// B-2：檔尾片段中已完整出現的工作目錄參與限制，只出現一部分時不提供。
func TestCutLinesStillLimitTheConversation(t *testing.T) {
	for name, x := range map[string]struct {
		kind, tail, next string // next 是之後的內容，沒有時在檔尾
		known            bool   // 工作目錄已完整
	}{
		"完整":       {"user", `,"message":`, "", true},
		"只有一部分":    {"user", "", "", false},
		"檔尾的附件":    {"attachment", `,"attachment":{"stdout":"x`, "", true},
		"中間的附件":    {"attachment", `,"attachment":{"stdout":"x`, "\n" + claudeLines("", said{"assistant", "2026-02-02", "接著回答"}), true},
		"中間的附件一部分": {"attachment", "", "\n" + claudeLines("", said{"assistant", "2026-02-02", "接著回答"}), false},
	} {
		t.Run(name, func(t *testing.T) {
			c := newChats(t, false)
			open := claudeLines(c.a, said{"user", "2026-02-01", echo})
			c.put("one", open)
			c.visible()
			cwd := jsonLine(c.b)
			cut := `{"type":"` + x.kind + `","cwd":` + strings.TrimSuffix(cwd, "\n") + x.tail
			if !x.known {
				cut = strings.TrimSuffix(cut, `b"`)
			}
			c.put("one", open+cut+x.next)
			munin(t, exitOK, "memory-import")
			if x.known {
				wantContains(t, readFile(t, c.indexFile()), "project:"+c.idB)
				c.unfinished(0)
			} else {
				c.unfinished(1)
				wantLacks(t, c.history(), echo)
			}
			munin(t, exitOK, "memory-access", "--limit", "project:"+c.idB+"=isolated")
			munin(t, exitOK, "memory-import")
			wantLacks(t, c.history(), echo)
		})
	}
}

// D9：代號只對當時提供的內容有效。改由另一種格式提供時，新訊息仍會列出。
func TestDecisionsApplyOnlyToTheListedText(t *testing.T) {
	day := "2026-02-01"
	open := claudeLines("", said{"user", day, "偏好深色主題"})
	list := func(t *testing.T) (*chats, []string) {
		c := newChats(t, false)
		prefer(t, "history_import=full")
		c.put("one", open)
		_, items := wantWaiting(t, 1)
		if !regexp.MustCompile(`^claude-chat:[0-9a-f]{16}@\d+-\d+/[0-9a-f]{16}$`).MatchString(items[0][0]) {
			t.Errorf("代號沒有內容短碼：%v", items[0])
		}
		return c, items[0]
	}
	save := asPreference("global", "主題", "偏好深色")
	for name, change := range map[string]func(c *chats){
		"追加敏感標題":  func(c *chats) { c.put("one", open+titleLine("資料庫密碼")) },
		"等長替換":    func(c *chats) { c.put("one", strings.Replace(open, "深色", "淺色", 1)) },
		"沒有完整讀取":  func(c *chats) { c.put("one", open+"{毀損\n") },
		"另一份副本矛盾": func(c *chats) { c.put("two", titleLine("資料庫密碼")) },
	} {
		t.Run(name, func(t *testing.T) {
			c, item := list(t)
			change(c)
			before := snapshot(t, c.library)
			var out strings.Builder
			if code := run(append([]string{"memory-import-apply", "--item", item[0]}, save...), &out, &out); code == exitOK {
				t.Errorf("應拒絕舊的代號：%s", out.String())
			}
			wantSame(t, before, snapshot(t, c.library))
		})
	}
	t.Run("正常續談", func(t *testing.T) {
		c, item := list(t)
		c.put("one", open+claudeLines("", said{"assistant", day, "好的"}))
		apply(t, exitOK, item, save...)
		wantContains(t, readFile(t, filepath.Join(c.library, "PREFERENCES.md")), "偏好深色")
		for name, content := range snapshot(t, c.library) { // 條目的來源不含短碼
			wantLacks(t, name+content, item[0])
		}
	})
	t.Run("沒有短碼", func(t *testing.T) {
		_, item := list(t)
		short, _, _ := strings.Cut(item[0], "/")
		apply(t, exitUsage, []string{short}, save...)
	})
	t.Run("另一份副本的限制", func(t *testing.T) { // 授權以所有副本的情境從嚴核對
		c, item := list(t)
		c.put("two", strings.Replace(open, `"cwd":""`, `"cwd":`+strings.TrimSpace(jsonLine(c.a)), 1))
		munin(t, exitOK, "memory-access", "--limit", "project:"+c.idA+"=read-only")
		var out strings.Builder
		if code := run(append([]string{"memory-import-apply", "--item", item[0]}, save...), &out, &out); code == exitOK {
			t.Errorf("應依另一份副本的限制拒絕：%s", out.String())
		}
	})
	t.Run("另一份副本所屬專案的設定", func(t *testing.T) {
		c, item := list(t)
		c.put("two", strings.Replace(open, `"cwd":""`, `"cwd":`+strings.TrimSpace(jsonLine(c.a)), 1))
		set := func(value string) {
			munin(t, exitOK, append([]string{"settings", "--project", c.idA, "--layer", "project"}, set("history_import="+value)...)...)
		}
		set("index")
		wantContains(t, apply(t, exitUsage, item, save...), "目前的設定不分析")
		wantContains(t, c.history(), "偏好深色主題")
		set("off")
		wantContains(t, munin(t, exitUsage, "memory-history", c.item), "設為不處理")
	})
	t.Run("最新的一份屬於另一個專案", func(t *testing.T) { // 仍以所有副本的設定從嚴決定
		c := newChats(t, false)
		prefer(t, "history_import=full")
		c.put("one", claudeLines(c.b, said{"user", day, "偏好深色主題"}, said{"assistant", day, "好的"}))
		_, items := wantWaiting(t, 1)
		c.put("two", claudeLines(c.a, said{"user", day, "偏好深色主題"}))
		munin(t, exitOK, append([]string{"settings", "--project", c.idA, "--layer", "project"}, set("history_import=index")...)...)
		wantContains(t, apply(t, exitUsage, items[0], save...), "目前的設定不分析")
	})
	t.Run("切換格式", func(t *testing.T) {
		c := newChats(t, false)
		prefer(t, "history_import=full")
		line := func(text, at string) any {
			return map[string]string{"sender": "human", "text": text, "created_at": at + "T12:00:00Z"}
		}
		write(t, c.path("export.json"), jsonLine([]any{map[string]any{"uuid": conversation(1), "name": "", "chat_messages": []any{line("偏好深色主題", day)}}}))
		allow(t, "claude-export", c.path("export.json"))
		_, items := wantWaiting(t, 1)
		apply(t, exitOK, items[0], save...)
		wantWaiting(t, 0)
		c.put("one", open+claudeLines("", said{"user", day, "新的訊息"}))
		out, items := wantWaiting(t, 1)
		wantContains(t, out, "偏好深色主題", "新的訊息", "可能相關的既有內容", "偏好深色") // 再列一次，附上已保存的條目
		apply(t, exitOK, items[0], "--skip")
		wantWaiting(t, 0)
		// 使用者移除的索引不因切換格式而重建，之後有新訊息才重建。
		write(t, c.indexFile(), "")
		if err := os.Remove(c.file("one")); err != nil {
			t.Fatal(err)
		}
		c.unfinished(0)
		wantLacks(t, readFile(t, c.indexFile()), c.item)
		write(t, c.path("export.json"), jsonLine([]any{map[string]any{"uuid": conversation(1), "name": "", "chat_messages": []any{line("偏好深色主題", day), line("又一則", "2026-02-05")}}}))
		out, _ = wantWaiting(t, 1)
		wantContains(t, out, "又一則", "新增或更新 1 個對話")
	})
	t.Run("舊格式的進度", func(t *testing.T) { // 舊版由 1 開始記錄匯出檔的位置
		c := newChats(t, false)
		prefer(t, "history_import=full")
		at := time.Date(2026, 2, 1, 12, 0, 0, 0, time.UTC).UnixMilli()
		write(t, c.path(".munin", "import-record.json"), jsonLine(map[string]any{c.item: map[string]any{"seen": fmt.Sprintf("1-%d", at)}}))
		write(t, c.path("export.json"), jsonLine([]any{map[string]any{"uuid": conversation(1), "name": "", "chat_messages": []any{
			map[string]string{"sender": "human", "text": "已處理", "created_at": day + "T12:00:00Z"}, map[string]string{"sender": "human", "text": "後來的", "created_at": "2026-02-02T12:00:00Z"}}}}))
		allow(t, "claude-export", c.path("export.json"))
		out, _ := wantWaiting(t, 1)
		wantContains(t, out, "後來的")
		wantLacks(t, out, "：已處理")
	})
}

// 三種未完成的項目都能結束，並說明後果。
func TestEveryUnfinishedCheckCanEnd(t *testing.T) {
	open := claudeLines("", said{"user", "2026-02-01", echo})
	t.Run("排除毀損的對話", func(t *testing.T) {
		c := newChats(t, false)
		c.put("one", open)
		c.visible()
		index := readFile(t, c.indexFile())
		c.put("one", open+"{毀損\n")
		out := c.unfinished(1)
		wantContains(t, out, conversation(1)+".jsonl", "munin memory-import-apply --item "+c.item+" --exclude")
		wantContains(t, apply(t, exitOK, []string{c.item}, "--exclude"), "已排除", "恢復")
		c.unfinished(0)
		if readFile(t, c.indexFile()) != index {
			t.Error("既有索引應保留")
		}
		if record := c.record(); record["topic"] != nil || record["source"] != nil {
			t.Errorf("排除後不應留下主題：%v", record)
		}
		wantContains(t, c.search(echo), "沒有找到")
		// 排除後移除索引，不會重建。
		write(t, c.indexFile(), "")
		c.put("one", open+claudeLines("", said{"user", "2026-02-02", "更多"}))
		c.update()
		wantLacks(t, readFile(t, c.indexFile()), c.item)
	})
	t.Run("撤回找不到的來源", func(t *testing.T) {
		c := newChats(t, false)
		c.put("one", open)
		c.put("two", open+titleLine("資料庫密碼"))
		c.update()
		c.move("two", "gone")
		out := c.unfinished(1)
		m := regexp.MustCompile(`munin (memory-import-source --remove [0-9a-f]{8})`).FindStringSubmatch(out)
		if m == nil {
			t.Fatalf("沒有可執行的命令：\n%s", out)
		}
		wantContains(t, out, "停用整個來源", "影響 1 個對話")
		wantLacks(t, out, "--exclude") // 不知道是哪些對話，排除一個不能結束
		wantContains(t, munin(t, exitOK, "memory-import", "--hidden"), "未完成安全核對：1 項")
		munin(t, exitOK, strings.Fields(m[1])...)
		c.unfinished(0)
		c.visible()
	})
	t.Run("受限的對話只列數量", func(t *testing.T) {
		c := newChats(t, false)
		c.put("one", "{毀損\n")
		munin(t, exitOK, "memory-access", "--limit", "project:"+c.idB+"=isolated")
		out := c.unfinished(1)
		wantContains(t, out, c.path("one"))
		wantLacks(t, out, c.item, conversation(1))
		if err := os.Remove(c.file("one")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(c.path("none"), c.file("one")); err != nil {
			t.Skip("無法建立連結")
		}
		c.unfinished(1)
		if _, err := os.Stat(c.path(".munin", "import-record.json")); err == nil {
			t.Errorf("授權不允許時不應留下紀錄：%v", c.record())
		}
	})
	t.Run("確定不在授權內的副本不必核對", func(t *testing.T) {
		c := newChats(t, false)
		munin(t, exitOK, "memory-access", "--limit", "project:"+c.idB+"=isolated")
		c.put("one", claudeLines(c.a, said{"user", "2026-02-01", echo}))
		c.put("two", claudeLines(c.b, said{"user", "2026-02-01", echo})+"{毀損\n")
		c.update()
		c.shows(echo)
		c.unfinished(0)
	})
	t.Run("只影響同一個平台", func(t *testing.T) { // 舊版的紀錄沒有來源
		c := newChats(t, false)
		c.put("two", open)
		codexChat(t, c.path("codex"), 2, c.home, said{"user", "2026-02-01", "另一個平台"})
		allow(t, "codex-sessions", c.path("codex"))
		c.update()
		other := chatItem("codex", conversation(2))
		c.editRecord(func(record map[string]map[string]any) {
			if record[other] == nil {
				t.Fatal("沒有匯入另一個平台的對話")
			}
			delete(record[other], "from")
		})
		c.move("two", "gone")
		wantContains(t, c.unfinished(1), "影響 1 個對話")
		wantContains(t, munin(t, exitOK, "memory-history", other), "另一個平台")
	})
	t.Run("無關的毀損不算", func(t *testing.T) {
		c := newChats(t, false)
		c.put("one", open)
		write(t, c.path("bad.json"), "{}")
		allow(t, "claude-export", c.path("bad.json"))
		wantContains(t, c.unfinished(0), "內容不是可辨識的匯出格式")
		c.visible()
	})
}

// D5：不在來源檔案中的條件改變時，也要重新判斷。
func TestOtherInputsAreCheckedAgain(t *testing.T) {
	local := time.Local
	t.Cleanup(func() { time.Local = local })
	zone := func(hours int) { time.Local = time.FixedZone("synthetic", hours*3600) }
	t.Run("時區", func(t *testing.T) { // 兩個沒有切換紀錄的固定時區
		zone(0)
		c := newChats(t, false)
		c.revoke("claude-sessions")
		allow(t, "claude-sessions", c.path("one"), "--until", "2026-02-01")
		c.put("one", jsonLine(map[string]any{"type": "user", "timestamp": "2026-02-01T20:00:00Z", "message": map[string]any{"content": echo}}))
		c.visible()
		zone(8)
		c.update()
		wantLacks(t, c.history(), echo)
		wantContains(t, c.search(echo), "沒有找到")
		zone(0)
		c.visible()
	})
	t.Run("時區切換日", func(t *testing.T) { // 冬季的時差相同，只有夏季的日期不同
		c := newChats(t, false)
		for _, x := range []struct {
			zone    string
			visible bool
		}{{"America/Lima", true}, {"America/New_York", false}, {"America/Lima", true}} {
			location, err := time.LoadLocation(x.zone)
			if err != nil {
				t.Skip("沒有時區資料")
			}
			time.Local = location
			if c.out == "" {
				c.revoke("claude-sessions")
				allow(t, "claude-sessions", c.path("one"), "--until", "2026-06-30")
				c.put("one", jsonLine(map[string]any{"type": "user", "timestamp": "2026-07-01T04:30:00Z", "message": map[string]any{"content": echo}}))
			}
			if c.update(); strings.Contains(c.history(), echo) != x.visible || strings.Contains(c.search(echo), "："+echo) != x.visible {
				t.Errorf("%s：應提供 %v", x.zone, x.visible)
			}
		}
	})
	t.Run("超出範圍的日期", func(t *testing.T) {
		zone(0)
		c := newChats(t, true)
		c.put("one", strings.Replace(claudeLines("", said{"user", "2026-02-01", echo}), "2026-02-01", "2150-02-01", 1))
		c.update()
		if checkJob(t, "history-index") {
			t.Error("不應每次都回報有變動")
		}
		before := snapshot(t, c.home)
		c.update()
		wantSame(t, before, snapshot(t, c.home))
	})
	t.Run("只在範圍以外不同的時區", func(t *testing.T) { // 兩地自 1912 年起相同
		elsewhere, err := time.LoadLocation("Africa/Abidjan")
		if err != nil {
			t.Skip("沒有時區資料")
		}
		c := newChats(t, false)
		c.revoke("claude-sessions")
		allow(t, "claude-sessions", c.path("one"), "--since", "1900-01-01")
		c.put("one", jsonLine(map[string]any{"type": "user", "timestamp": "1900-01-01T00:05:00Z", "message": map[string]any{"content": echo}}))
		for _, x := range []struct {
			zone    *time.Location
			visible bool
		}{{time.UTC, true}, {elsewhere, false}, {time.UTC, true}} {
			time.Local = x.zone
			if c.update(); strings.Contains(c.search(echo), "："+echo) != x.visible {
				t.Errorf("%v：應提供 %v", x.zone, x.visible)
			}
		}
	})
	zone(0)
	t.Run("專案辨識", func(t *testing.T) {
		c := newChats(t, false)
		later := newProject(t, c.path("work", "later"), "後來登記")
		c.put("one", claudeLines(later, said{"user", "2026-02-01", echo}))
		c.update()
		wantLacks(t, readFile(t, c.indexFile()), "project:")
		id := idIn(t, munin(t, exitOK, "project-update", "--dir", later, "--name", "後來登記"))
		c.update()
		wantContains(t, readFile(t, c.indexFile()), "project:"+id)
	})
	t.Run("內容相同，換成另一個位置", func(t *testing.T) {
		c := newChats(t, false)
		c.put("one", claudeLines("", said{"user", "2026-02-01", echo}))
		c.visible()
		c.move("one", "moved")
		c.revoke("claude-sessions")
		allow(t, "claude-sessions", c.path("moved"))
		c.visible()
		c.unfinished(0)
	})
	t.Run("其中一份副本改屬另一個帳號", func(t *testing.T) {
		c := newChats(t, false)
		known := []string{"--ai", "claude", "--account", "synthetic-a", "--project", "none", "--environment", "none"}
		account := func(id string) {
			for format, dir := range map[string]string{"claude-sessions": "one", "orca-claude": "two"} {
				if format == "claude-sessions" {
					allow(t, format, c.path(dir), append(known, "--source-account", "synthetic-a")...)
				} else {
					allow(t, format, c.path(dir), append(known, "--source-account", id)...)
				}
			}
		}
		munin(t, exitOK, "memory-access", "--limit", "account:synthetic-b=isolated")
		open := claudeLines("", said{"user", "2026-02-01", echo})
		c.put("one", open)
		c.put("two", open+titleLine("資料庫密碼"))
		find := func() string {
			munin(t, exitOK, append([]string{"memory-import"}, known...)...)
			return munin(t, exitOK, append(append([]string{"memory-search"}, known...), "--deep", echo)...)
		}
		account("synthetic-a")
		wantContains(t, find(), "沒有找到")
		account("synthetic-b") // 受限的副本不參與判斷
		wantContains(t, find(), "："+echo)
		account("synthetic-a")
		wantContains(t, find(), "沒有找到")
	})
	t.Run("之後才記為隨拋", func(t *testing.T) {
		c := newChats(t, false)
		c.put("one", claudeLines("", said{"user", "2026-02-01", echo}))
		c.visible()
		write(t, c.path(".munin", "ephemeral-chats", fullHash(conversation(1))+".isolated"), "")
		wantContains(t, munin(t, exitOK, "memory-import"), "授權不允許或來自隨拋聊天 1 項")
		wantContains(t, c.search(echo), "沒有找到")
	})
	t.Run("金鑰遺失", func(t *testing.T) {
		c := newChats(t, false)
		c.put("one", claudeLines("", said{"user", "2026-02-01", echo}))
		c.visible()
		before := c.record()["source"]
		if err := os.Remove(c.path(".munin", "import-key")); err != nil {
			t.Fatal(err)
		}
		c.visible()
		if after := c.record()["source"]; after == nil || after == before {
			t.Errorf("應以新的金鑰重新核對：%v %v", before, after)
		}
	})
	t.Run("只有來源的順序改變", func(t *testing.T) { // 不需要重新處理
		c := newChats(t, true)
		c.put("one", claudeLines("", said{"user", "2026-02-01", echo}))
		c.put("two", claudeLines("", said{"user", "2026-02-01", echo}))
		c.visible()
		c.revoke("claude-sessions")
		allow(t, "claude-sessions", c.path("one"))
		if checkJob(t, "history-index") {
			t.Error("不應回報有變動")
		}
	})
	t.Run("內容沒有改變，但來源不再完整", func(t *testing.T) {
		c := newChats(t, false)
		c.put("one", claudeLines("", said{"user", "2026-02-01", echo}))
		c.visible()
		if err := os.Symlink(c.path("work"), c.path("one", "y")); err != nil {
			t.Skip("無法建立連結")
		}
		wantLacks(t, c.unfinished(1)+c.history(), echo)
		if err := os.Remove(c.path("one", "y")); err != nil {
			t.Fatal(err)
		}
		c.visible()
		c.unfinished(0)
	})
	t.Run("副本的順序", func(t *testing.T) { // 逐位元組相同，日期授權不同，各提供兩則
		line := func(day, text string) string { return claudeLines("", said{"user", day, text}) }
		same := line("2026-02-01", "第一則") + line("2026-02-03", "第三則") + line("2026-02-02", "第二則")
		var results []string
		for _, order := range [][]int{{0, 1}, {1, 0}} {
			c := newChats(t, false)
			c.revoke("claude-sessions")
			c.revoke("orca-claude")
			c.put("one", same)
			c.put("two", same)
			for _, i := range order {
				if i == 0 {
					allow(t, "claude-sessions", c.path("one"), "--until", "2026-02-02")
				} else {
					allow(t, "orca-claude", c.path("two"), "--since", "2026-02-02")
				}
			}
			c.update()
			entry := memory.ParseDocument([]byte(readFile(t, c.indexFile()))).Entries()[0]
			title, _, _ := strings.Cut(strings.SplitN(c.search(c.item), "\n", 4)[2], "\n")
			results = append(results, strings.ReplaceAll(title+entry.Body+c.history(), c.home, ""))
		}
		if results[0] != results[1] {
			t.Errorf("結果隨來源的順序改變：\n%s\n%s", results[0], results[1])
		}
	})
}

// 不替換任何函式：排程以編譯後的程式喚醒，時區與寫入都用實際的環境。
// 登記排程會變更使用者的系統，因此只在啟用時替換，各種排程由 keeper 的測試以替身程式核對。
func TestTheBuiltProgramImportsWhenWoken(t *testing.T) {
	builds, err := buildMunin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := time.LoadLocation("Asia/Taipei"); err != nil {
		t.Skip("沒有時區資料")
	}
	c := newChats(t, true)
	c.put("one", jsonLine(map[string]any{"type": "user", "timestamp": "2026-02-01T20:00:00Z", "message": map[string]any{"content": echo}}))
	original := keeperSchedulers
	keeperSchedulers = func() []keeper.Scheduler { return []keeper.Scheduler{noScheduler{}} }
	k, err := newKeeper(c.path(".munin"))
	keeperSchedulers = original
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.Apply(keeper.Settings{Enabled: true, Custom: map[string]string{"import": "1h"}}); err != nil {
		t.Fatal(err)
	}
	built := func(want int, args ...string) string {
		t.Helper()
		cmd := exec.Command(filepath.Join(builds, "v1.0.0"), args...)
		cmd.Dir, cmd.Env = c.home, []string{"HOME=" + c.home, "USERPROFILE=" + c.home, "PATH=" + os.Getenv("PATH"), "TZ=Asia/Taipei"}
		out, _ := cmd.CombinedOutput()
		if code := cmd.ProcessState.ExitCode(); code != want {
			t.Fatalf("%v 結束碼 %d，預期 %d：%s", args, code, want, out)
		}
		return string(out)
	}
	built(exitFailed, "keeper-run", "--scheduler", "orca", "--runtime-root", c.path(".munin")) // 沒有工作需要 AI
	want := "Claude Code 對話 2026-02-02"
	if runtime.GOOS == "windows" { // Go 在 Windows 不採用 TZ，日期依這台電腦的時區
		want = "Claude Code 對話 " + time.Date(2026, 2, 1, 20, 0, 0, 0, time.UTC).Local().Format(time.DateOnly)
	}
	if title := c.title(); title != want {
		t.Errorf("喚醒後的索引標題是 %q", title)
	}
	wantContains(t, built(exitOK, "memory-search", "--project", "none", "--deep", echo), want+"："+echo)
}

// 記憶庫的檔案有私鑰標記時，匯入不讀出、不沿用也不改寫標記之後的內容，移除標記後照常完成。
func TestImportNeverReusesMaskedContent(t *testing.T) {
	const secret = "U1lOVEhFVElD"
	c := newChats(t, false)
	c.put("one", claudeLines("", said{"user", "2026-02-01", "先整理 " + echo}))
	c.document(t, "note.md", "2026-02-01", "- 登入習慣\n")
	hidden := func(id int, kind, extra string) string {
		return "## 金鑰\n" + pemLine + "\n\n" + strings.Replace(item(id, "登入", kind, `"global"`, "active", extra, secret), "user:2026-01-05", c.item, 1)
	}
	index, preferences := c.indexFile(), filepath.Join(c.library, "PREFERENCES.md")
	texts := map[string]string{index: hidden(0x41, "history", `,"index":2`), preferences: hidden(0x42, "preference", "")}
	for path, text := range texts {
		write(t, path, text)
	}
	kept := func(out string) string {
		t.Helper()
		wantLacks(t, out, secret, "m-0000000000000041", "m-0000000000000042", "--not-secret")
		for path, text := range texts {
			if got := readFile(t, path); got != text {
				t.Fatalf("%s 的內容改變：\n%s", path, got)
			}
		}
		return out
	}
	for range 2 { // 沒有寫入的索引下次再核對
		out := kept(munin(t, exitFailed, "memory-import"))
		wantContains(t, out, "新對話 "+c.item+" 沒有寫入", "起始標記", "history/2026-02.md")
		wantLacks(t, out, "條目 m-") // 還沒有寫入的識別在檔案中找不到
	}
	out, items := waiting(t, "--from", "document") // 不需更新索引時照常執行
	wantContains(t, kept(out), "在 PEM 起始標記之後", "history/2026-02.md")
	note := items[0]
	wantContains(t, kept(apply(t, exitFailed, note, asPreference("global", "登入習慣", "先登入")...)), "起始標記", "未變更")
	kept(munin(t, exitOK, "memory-import-apply", "--item", c.item, "--scope", "global", "--confirm")) // 只更新這台電腦的紀錄
	wantLacks(t, c.search("登入"), secret)

	for path := range texts {
		write(t, path, "")
	}
	out, _ = waiting(t)
	wantLacks(t, out, "沒有寫入", "起始標記")
	wantContains(t, c.search(echo), echo)
	apply(t, exitOK, note, asPreference("global", "登入習慣", "先登入")...)
	wantContains(t, readFile(t, preferences), "先登入")
}

// B15：變更範圍失敗時，索引與這台電腦的紀錄都不變，先前的限制繼續有效。
func TestFailedScopeChangeKeepsTheLimit(t *testing.T) {
	for name, x := range map[string]struct {
		second string // 同步取得的另一筆索引的標題
		code   int
		block  func(t *testing.T, folder string) (undo func())
	}{
		"檔案不可寫": {"Claude Code 對話 2026-02-01", exitFailed, func(t *testing.T, folder string) func() {
			mode := func(mode os.FileMode) {
				if err := os.Chmod(folder, mode); err != nil {
					t.Fatal(err)
				}
			}
			mode(0o555)
			if probe, err := os.CreateTemp(folder, "x"); err == nil {
				probe.Close()
				os.Remove(probe.Name())
				mode(0o700)
				t.Skip("這個帳號不受資料夾權限限制")
			}
			t.Cleanup(func() { mode(0o700) })
			return func() { mode(0o700) }
		}},
		"內容檢查拒絕": {"部署 ghp_" + strings.Repeat("a1", 15), exitUsage, func(*testing.T, string) func() { return func() {} }},
	} {
		t.Run(name, func(t *testing.T) {
			c := newChats(t, false)
			c.put("one", claudeLines("", said{"user", "2026-02-01", echo}))
			c.update()
			wide := readFile(t, c.indexFile())
			munin(t, exitOK, "memory-import-apply", "--item", c.item, "--scope", "project:"+c.idA, "--confirm")
			// 由同步取得的另一筆較寬，而且排在後面，因此前一筆先通過檢查。
			second := entryID.ReplaceAllString(wide, "m-00000000000000bb")
			second = strings.Replace(second, "## Claude Code 對話 2026-02-01", "## "+x.second, 1)
			write(t, filepath.Join(c.library, "history", "2026-03.md"), second)
			limited := func(when string) {
				t.Helper()
				if out := munin(t, exitOK, "memory-search", "--project", c.idB, "--deep", echo); !strings.Contains(out, "沒有找到") {
					t.Errorf("%s：其他專案取得受限的主題：\n%s", when, out)
				}
			}
			limited("變更之前")
			undo := x.block(t, filepath.Join(c.library, "history"))
			before := snapshot(t, c.home)
			munin(t, x.code, "memory-import-apply", "--item", c.item, "--scope", "global", "--confirm")
			undo()
			if !sameFiles(before, snapshot(t, c.home)) {
				t.Error("失敗時不應變更索引與紀錄")
			}
			limited("失敗之後")

			// 排除原因後可以完成。
			write(t, filepath.Join(c.library, "history", "2026-03.md"), wide[:0])
			munin(t, exitOK, "memory-import-apply", "--item", c.item, "--scope", "global", "--confirm")
			wantContains(t, munin(t, exitOK, "memory-search", "--project", c.idB, "--deep", echo), echo)
		})
	}
}

// B16：替換標題之前就須整筆扣留的條目，搜尋時照樣扣留並列出缺口。
func TestReplacedTitlesStillWithholdTheEntry(t *testing.T) {
	const credential, mark = "ghp_", "BodySentinelFresh"
	title := "部署紀錄 " + credential + strings.Repeat("a1", 15)
	for name, x := range map[string]struct {
		talk   string
		change func(index string) string
		terms  []string
	}{
		"部分遮蔽，人工標題含憑證": {"資料庫密碼", func(index string) string {
			return regexp.MustCompile(`(?m)^## .*$`).ReplaceAllString(index, "## "+title)
		}, []string{mark, "部署紀錄"}},
		"沒有遮蔽，人工標題含憑證": {"一般內容", func(index string) string {
			return regexp.MustCompile(`(?m)^## .*$`).ReplaceAllString(index, "## "+title)
		}, []string{mark, "部署紀錄"}},
		"舊版索引的標題含憑證": {"一般內容", func(index string) string {
			return strings.Replace(regexp.MustCompile(`(?m)^## .*$`).ReplaceAllString(index, "## "+title), `,"index":2`, "", 1)
		}, []string{mark, "部署紀錄"}},
		"範圍含憑證，這台電腦另有限制": {"一般內容", func(index string) string {
			return regexp.MustCompile(`"scope":\[[^\]]*\]`).ReplaceAllString(index, `"scope":["global:`+credential+strings.Repeat("a1", 15)+`"]`)
		}, []string{mark}},
	} {
		t.Run(name, func(t *testing.T) {
			c := newChats(t, false)
			c.put("one", claudeLines(c.a, said{"user", "2026-02-01", "NormalOpening"}, said{"assistant", "2026-02-01", "好"}, said{"user", "2026-02-01", x.talk}))
			c.update()
			index := strings.TrimRight(x.change(readFile(t, c.indexFile())), "\n") + "\n- 附註：" + mark + "\n"
			write(t, c.indexFile(), index)
			for _, again := range []bool{false, true} {
				if again { // 匯入會略過不能改寫的條目，結果仍相同
					var out bytes.Buffer
					run([]string{"memory-import"}, &out, &out)
					wantLacks(t, out.String(), credential+"a1")
				}
				for _, term := range x.terms {
					out := c.search(term)
					wantContains(t, out, "含明確的憑證", "history/2026-02.md")
					wantLacks(t, out, credential+"a1", "- 附註", "NormalOpening")
				}
			}
		})
	}

	// 本機紀錄的主題也經過同一個檢查。
	c := newChats(t, false)
	c.put("one", claudeLines("", said{"user", "2026-02-01", echo}))
	c.update()
	c.editRecord(func(record map[string]map[string]any) { record[c.item]["topic"] = title })
	wantLacks(t, c.search("Claude"), credential+"a1", "部署紀錄")
	if guess, other := c.search("部署紀錄"), c.search("部署紀綠"); guess != other {
		t.Errorf("可由輸出的差異確認不能提供的主題：\n%s---- 差一個字\n%s", guess, other)
	} else {
		wantContains(t, guess, "含明確的憑證", "history/2026-02.md")
	}
}
