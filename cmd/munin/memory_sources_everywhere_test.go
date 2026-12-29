package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"milktea-munin/memory"
)

// 同一個來源在讀取、寫入、送出與接收得到同一個答案，不論怎麼寫、經過幾手、限制的是哪一種對象。

// asHome 是不受這些測試的限制影響的對話。
var asHome = []string{"--ai", "codex", "--account", "codex/home", "--environment", "none"}

// syncHome 以 asHome 同步，第一次時接上 remote。
func syncHome(t *testing.T, remote string) {
	t.Helper()
	syncNow(t, exitOK, append([]string{"--project", "none", "--remote", remote, "--confirm"}, asHome...)...)
}

// everyForm 是引用第 1 個對話的每一種寫法。直接的，經匯入建立的索引、經另一筆條目、經不是 Markdown 的檔案，以及它們所在的檔案。
func everyForm(t *testing.T, f importFixture) (names []string, forms map[string]string) {
	t.Helper()
	id := chatItem("claude", conversation(1))
	var index memory.Entry
	for _, e := range stored(t, f.library, "active") {
		if e.Kind == "history" && slices.Contains(e.Sources, id) {
			index = e
		}
	}
	if index.ID == "" {
		t.Fatal("前提不成立，沒有建立索引")
	}
	_, hash, _ := strings.Cut(id, ":")
	forms = map[string]string{
		"項目識別": id, "匯入的寫法": id + "@1-220", "平台的對話": "claude:" + conversation(1), "短雜湊": "claude:" + hash, "對話檔的路徑": "file:chats/" + conversation(1) + ".jsonl",
		"索引": "memory:" + index.ID, "索引檔": "file:history/2026-01.md",
		"條目": "memory:m-00000000000000c1", "條目檔": "file:decisions/first.md", "再轉一手": "memory:m-00000000000000c2",
		"其他檔案": "file:decisions/source.txt", "其他檔案中的識別": "memory:m-00000000000000c3",
	}
	put(t, device{f.home, f.library}, map[string]string{
		"decisions/first.md":   sourceOf(0xc1, "第一手", "DERIVED 第一手", id),
		"decisions/second.md":  sourceOf(0xc2, "第二手", "DERIVED 第二手", "file:decisions/first.md"),
		"decisions/source.txt": sourceOf(0xc3, "文字檔", "文字檔的正文", id),
	})
	for name := range forms {
		names = append(names, name)
	}
	slices.Sort(names)
	return names, forms
}

func TestEverySourceGivesTheSameAnswerEverywhere(t *testing.T) {
	limit := func(target string) func(t *testing.T, f importFixture) {
		return func(t *testing.T, f importFixture) {
			memoryAccess(t, exitOK, "--limit", strings.ReplaceAll(target, "甲", f.idA)+"=isolated")
		}
	}
	for target, restrict := range map[string]func(t *testing.T, f importFixture){
		"專案": limit("project:甲"), "帳號": limit("account:claude/work"), "AI": limit("ai:claude"),
		"隨拋目錄": func(t *testing.T, f importFixture) {
			memoryAccess(t, exitOK, "--ephemeral-dir", f.a, "--ephemeral", "isolated")
		},
		"隨拋對話": func(t *testing.T, f importFixture) {
			memoryAccess(t, exitOK, "--ephemeral", "isolated")
			t.Setenv(memory.EphemeralEnv, "1")
			munin(t, exitFailed, "memory-read", "--project", "none", "--conversation", conversation(1))
			t.Setenv(memory.EphemeralEnv, "0")
		},
	} {
		t.Run(target, func(t *testing.T) {
			f := newImport(t)
			onDay(t, "2026-01-05")
			t.Setenv(memory.EphemeralEnv, "0")
			claudeChat(t, f.path("chats"), 1, f.a, said{"user", "2026-01-02", "甲的對話"})
			codexChat(t, f.path("codex-chats"), 2, f.b, said{"user", "2026-01-02", "乙的對話"})
			allow(t, "claude-sessions", f.path("chats"), "--source-account", "claude/work")
			allow(t, "codex-sessions", f.path("codex-chats"), "--source-account", "codex/home")
			munin(t, exitOK, "memory-import")
			here := device{f.home, f.library}
			names, forms := everyForm(t, f)
			ordinary := chatItem("codex", conversation(2))
			files := map[string]string{"decisions/plain.md": sourceOf(0xff, "一般", "PLAIN", ordinary)}
			for i, name := range names {
				files[fmt.Sprintf("decisions/form-%02d.md", i)] = sourceOf(0xe00+i, "引用", "DERIVED "+name+"。", forms[name])
			}
			put(t, here, files)
			open := told(t, "DERIVED", asHome...)
			for _, name := range names {
				wantContains(t, open, "DERIVED "+name+"。")
			}

			restrict(t, f)
			lacks := func(step, text, mark string) {
				t.Helper()
				for _, name := range append(slices.Clone(names), "第一手", "第二手") {
					if strings.Contains(text, mark+" "+name) {
						t.Errorf("%s：%s", step, name)
					}
				}
			}
			lacks("讀取", told(t, "DERIVED", asHome...), "DERIVED")
			wantContains(t, told(t, "PLAIN", asHome...), "PLAIN")
			save := func(source string) (int, string) {
				return call(append([]string{"memory-write", "--project", "none", "--basis", "requested", "--kind", "decision", "--scope", "global", "--title", "新的 " + source, "--body", "NEWTEXT " + source, "--source", source}, asHome...)...)
			}
			before := snapshot(t, f.library)
			for _, name := range names {
				if code, out := save(forms[name]); code != exitFailed || !strings.Contains(out, "受限") && !strings.Contains(out, "不允許") {
					t.Errorf("寫入：%s 結束碼 %d：%s", name, code, out)
				}
			}
			wantSame(t, before, snapshot(t, f.library))
			if code, out := save(ordinary); code != exitOK {
				t.Errorf("一般的來源，結束碼 %d：%s", code, out)
			}

			remote := bareRemote(t)
			syncHome(t, remote) // 限制之後的第一次同步
			sent := published(t, remote)
			lacks("送出", sent, "DERIVED")
			wantContains(t, sent, "PLAIN")

			other := newDevice(t, "agents-memory")
			connectRemote(t, remote)
			for name, text := range other.work(t) {
				lacks("第二台的 "+name, text, "DERIVED")
			}
			incoming := map[string]string{"decisions/arrives.md": sourceOf(0xfe, "一般", "ARRIVES", "user:2026-01-05")}
			for i, name := range names {
				incoming[fmt.Sprintf("decisions/incoming-%02d.md", i)] = sourceOf(0xf00+i, "另一台", "INCOMING "+name+"。", forms[name])
			}
			put(t, other, incoming)
			syncNow(t, exitOK, "--project", "none")
			for _, name := range names {
				wantContains(t, published(t, remote), "INCOMING "+name+"。")
			}
			here.use(t)
			t.Chdir(f.home)
			syncHome(t, remote)
			for name, text := range here.work(t) {
				lacks("接收 "+name, text, "INCOMING")
			}
			wantContains(t, here.read(t, "decisions/arrives.md"), "ARRIVES")
		})
	}
}

// 每日摘要依據的概覽在同一次接收中被拒絕時，摘要也不接收。
func TestReceivedDailyFollowsTheRefusedOverview(t *testing.T) {
	f := newImport(t)
	onDay(t, "2026-01-05")
	t.Setenv(memory.EphemeralEnv, "0")
	remote := bareRemote(t)
	connectRemote(t, remote)
	write(t, filepath.Join(f.b, f.idA+".md"), "# 合成\n")
	munin(t, exitOK, "project-update", "--dir", f.b, "--seen", seen(t, f.b), "--doc", f.idA+".md", "--progress", "INCOMINGDAILY")
	syncNow(t, exitOK)

	other := newDevice(t, "agents-memory")
	setLimits(t, other.home, limitTo("project:"+f.idA, memory.Isolated))
	for range 2 {
		connectRemote(t, remote)
		for name, text := range other.work(t) {
			if strings.Contains(text, "INCOMINGDAILY") {
				t.Errorf("%s 不應接收", name)
			}
		}
		wantLacks(t, munin(t, exitOK, "memory-search", "--project", f.idB, "--deep", "INCOMINGDAILY"), "- INCOMINGDAILY", "INCOMINGDAILY\n")
	}
	memoryAccess(t, exitOK, "--limit", "project:"+f.idA+"=read-write", "--confirm")
	syncNow(t, exitOK)
	wantContains(t, other.read(t, "daily/2026-01-05.md"), "INCOMINGDAILY")
}

// 隔離之後再撤回來源或失去匯入紀錄，原本隱藏的條目都不會重新提供或送出。
func TestLosingTheAccountDoesNotWiden(t *testing.T) {
	for name, lose := range map[string]func(t *testing.T, f importFixture){
		"撤回來源": func(t *testing.T, _ importFixture) {
			munin(t, exitOK, append([]string{"memory-import-source", "--remove", regexp.MustCompile(`[0-9a-f]{8,}`).FindString(munin(t, exitOK, append([]string{"memory-import-source"}, asHome...)...))}, asHome...)...)
		},
		"同步之後失去匯入紀錄": func(t *testing.T, f importFixture) { os.Remove(f.path(".munin", "import-record.json")) },
	} {
		for _, synced := range []bool{false, true} {
			if !synced && strings.HasPrefix(name, "同步之後") {
				continue
			}
			t.Run(fmt.Sprint(name, "／同步過 ", synced), func(t *testing.T) {
				f := newImport(t)
				t.Setenv(memory.EphemeralEnv, "0")
				claudeChat(t, f.path("chats"), 1, f.a, said{"user", "2026-01-02", "甲的對話"})
				allow(t, "claude-sessions", f.path("chats"), "--source-account", "claude/work")
				munin(t, exitOK, "memory-import")
				put(t, device{f.home, f.library}, map[string]string{
					"decisions/direct.md": sourceOf(0xa1, "直接", "DERIVED 一", chatItem("claude", conversation(1))),
					"decisions/path.md":   sourceOf(0xa2, "路徑", "DERIVED 二", "file:chats/"+conversation(1)+".jsonl"),
					"decisions/relay.md":  sourceOf(0xa3, "轉手", "DERIVED 三", "memory:m-00000000000000a1"),
					"decisions/plain.md":  sourceOf(0xa4, "一般", "PLAIN", "user:2026-01-05"),
				})
				memoryAccess(t, exitOK, "--limit", "account:claude/work=isolated")
				remote := bareRemote(t)
				if synced {
					syncHome(t, remote)
				}
				lose(t, f)
				wantLacks(t, told(t, "DERIVED", asHome...), "DERIVED 一", "DERIVED 二", "DERIVED 三")
				wantContains(t, told(t, "PLAIN", asHome...), "PLAIN")
				for range 2 {
					syncHome(t, remote)
				}
				wantMissing(t, published(t, remote), "DERIVED")
				wantContains(t, published(t, remote), "PLAIN")
				memoryAccess(t, exitOK, "--limit", "account:claude/work=read-write", "--confirm")
				wantContains(t, told(t, "DERIVED", asHome...), "DERIVED 一", "DERIVED 二", "DERIVED 三")
			})
		}
	}
}

// 排除之後紀錄不留下對話的帳號，因此有帳號受限時，引用它的條目當成無法確認。索引的範圍不受影響。
func TestExcludedChatHasAnUnknownAccount(t *testing.T) {
	f := newImport(t)
	t.Setenv(memory.EphemeralEnv, "0")
	claudeChat(t, f.path("chats"), 1, f.a, said{"user", "2026-01-02", "甲的對話"})
	allow(t, "claude-sessions", f.path("chats"), "--source-account", "claude/work")
	munin(t, exitOK, "memory-import")
	put(t, device{f.home, f.library}, map[string]string{"decisions/a.md": sourceOf(0xa1, "要遺忘的", "FORGET", chatItem("claude", conversation(1))), "decisions/b.md": sourceOf(0xa2, "留下的", "DERIVED", "claude:"+conversation(1))})
	for _, e := range stored(t, f.library, "active") {
		if e.ID == "m-00000000000000a1" {
			munin(t, exitOK, "memory-forget", "--project", "none", "--id", e.ID, "--seen", e.Version(), "--confirm")
		}
	}
	wantContains(t, told(t, "DERIVED", asHome...), "留下的")
	memoryAccess(t, exitOK, "--limit", "account:claude/work=isolated")
	wantLacks(t, told(t, "DERIVED", asHome...), "留下的")
	memoryAccess(t, exitOK, "--limit", "account:claude/work=read-write", "--confirm")
	wantContains(t, told(t, "DERIVED", asHome...), "留下的")
}

// 決定原生記憶時不知道帳號，之後限制任何帳號，由它而來的條目也當成無法確認。
func TestNoteWithAnUnknownAccountIsUnsettled(t *testing.T) {
	f := newImport(t)
	t.Setenv(memory.EphemeralEnv, "0")
	root := f.path("claude", "projects")
	write(t, filepath.Join(root, "synthetic", "memory", "note.md"), "---\nname: 合成\n---\n合成的筆記\n")
	allow(t, "claude-memory", root)
	_, items := waiting(t)
	if len(items) != 1 {
		t.Fatal("前提不成立，待分類：", items)
	}
	apply(t, exitOK, items[0], "--kind", "decision", "--scope", "global", "--title", "由筆記", "--body", "DERIVED")
	wantContains(t, told(t, "DERIVED", asHome...), "由筆記")
	memoryAccess(t, exitOK, "--limit", "account:claude/work=isolated")
	wantLacks(t, told(t, "DERIVED", asHome...), "由筆記")
}

// 匯入紀錄讀不出來時，同一個對話的每一種寫法都不能確認。
func TestUnreadableRecordHidesEveryForm(t *testing.T) {
	f, _ := sourceChats(t)
	munin(t, exitOK, "memory-import")
	_, forms := everyForm(t, f)
	files := map[string]string{}
	for name, source := range forms {
		n := len(files)
		files[fmt.Sprintf("decisions/form-%02d.md", n)] = sourceOf(0xe00+n, "引用", "DERIVED "+name+"。", source)
	}
	put(t, device{f.home, f.library}, files)
	write(t, f.path(".munin", "import-record.json"), "{")
	wantContains(t, told(t, "DERIVED", asHome...), "DERIVED 對話檔的路徑。")
	setLimits(t, f.home, limitTo("project:"+f.idB, memory.Isolated))
	out := told(t, "DERIVED", asHome...)
	for name := range forms {
		wantLacks(t, out, "DERIVED "+name+"。")
	}
}

// 無法確定目錄屬於哪個專案時，來源受限的概覽不列出名稱與識別，與直接查詢時相同。
func TestCandidatesWithRestrictedSourcesAreNotNamed(t *testing.T) {
	f := newImport(t)
	t.Setenv(memory.EphemeralEnv, "0")
	dir, moved := f.path("work", "c"), f.path("work", "HIDDENCANDIDATE")
	write(t, filepath.Join(dir, f.idA+".md"), "# 合成\n")
	id := idIn(t, munin(t, exitOK, "project-update", "--dir", dir, "--name", "HIDDENCANDIDATE", "--doc", f.idA+".md"))
	if err := os.Rename(dir, moved); err != nil {
		t.Fatal(err)
	}
	other := f.path("work", "d")
	if err := os.Mkdir(other, 0o700); err != nil {
		t.Fatal(err)
	}
	ask := func(dir string) string {
		return munin(t, exitNeedsConfirm, "project-show", "--dir", dir) + munin(t, exitNeedsConfirm, "project-update", "--dir", dir, "--progress", "MARK")
	}
	wantContains(t, ask(other), "HIDDENCANDIDATE（"+id+"）")
	setLimits(t, f.home, limitTo("project:"+f.idA, memory.Isolated))
	munin(t, exitFailed, "project-show", "--project", id)
	for _, at := range []string{other, moved} {
		out := strings.ReplaceAll(ask(at), at, "")
		wantLacks(t, out, "HIDDENCANDIDATE", id, "名稱相同")
		wantContains(t, out, "另一個專案")
	}
	munin(t, exitOK, "project-update", "--dir", other, "--new", "--name", "新的")
}

// 遺忘時一併停用同一個對話的索引與候選，但略過授權受限的，並說明還有沒處理的。
func TestForgetSkipsRestrictedRelatedEntries(t *testing.T) {
	f, _ := sourceChats(t)
	source := chatItem("claude", conversation(2))
	put(t, device{f.home, f.library}, map[string]string{
		"decisions/a.md": sourceOf(0xa1, "要遺忘的", "FORGET", source),
		"history/b.md":   cites(item(0xa2, "索引", "history", `"project:`+f.idA+`"`, "active", "", "KEEP 索引"), source),
		"history/c.md":   cites(item(0xa3, "索引", "history", `"global"`, "active", "", "TOGETHER"), source),
		"decisions/d.md": item(0xa4, "候選", "decision", `"project:`+f.idA+`"`, "pending", `,"replaces":"m-00000000000000a1"`, "KEEP 候選"),
	})
	forget := func() string {
		for _, e := range stored(t, f.library, "active") {
			if e.ID == "m-00000000000000a1" {
				return munin(t, exitOK, "memory-forget", "--project", "none", "--id", e.ID, "--seen", e.Version(), "--confirm")
			}
		}
		t.Fatal("找不到條目")
		return ""
	}
	setLimits(t, f.home, limitTo("project:"+f.idA, memory.Isolated))
	out := forget()
	wantLacks(t, out, "KEEP", "m-00000000000000a2", "m-00000000000000a4")
	wantContains(t, out, "因授權限制而沒有停用")
	all := fmt.Sprint(snapshot(t, f.library))
	wantContains(t, all, "KEEP 索引", "KEEP 候選")
	wantLacks(t, all, "FORGET", "TOGETHER")
}

// 這台沒有匯入過的對話，不影響「現在仍看得到的以現在的範圍為準」：條目自己的範圍改寬之後照常提供與送出。
func TestRescopedEntryIsNotHeldByOldRecords(t *testing.T) {
	d := newDevice(t, "agents-memory")
	const project = "p-00000000000000aa"
	entry := func(scope string) map[string]string {
		return map[string]string{"decisions/a.md": cites(item(0xa1, "條目", "decision", `"`+scope+`"`, "active", "", "RESCOPED"), chatItem("claude", conversation(9)))}
	}
	setLimits(t, d.home, limitTo("project:"+project, memory.Isolated))
	put(t, d, entry("project:"+project))
	remote := bareRemote(t)
	connectRemote(t, remote)
	wantMissing(t, published(t, remote), "RESCOPED")
	put(t, d, entry("global"))
	wantContains(t, told(t, "RESCOPED"), "條目")
	syncNow(t, exitOK)
	wantContains(t, published(t, remote), "RESCOPED")
}

// 匯入紀錄是指向不存在檔案的連結時，它是無法讀取，不是沒有紀錄。
func TestDanglingRecordIsNotAnAbsentOne(t *testing.T) {
	f, save := sourceChats(t)
	munin(t, exitOK, "memory-import")
	direct, path := chatItem("claude", conversation(1)), "file:chats/"+conversation(1)+".jsonl"
	put(t, device{f.home, f.library}, map[string]string{
		"decisions/direct.md": sourceOf(0xa1, "直接", "DERIVED 一", direct), "decisions/path.md": sourceOf(0xa2, "路徑", "DERIVED 二", path), "decisions/plain.md": sourceOf(0xa3, "一般", "PLAIN", "user:2026-01-05"),
	})
	setLimits(t, f.home, limitTo("project:"+f.idA, memory.Isolated))
	wantLacks(t, told(t, "DERIVED"), "DERIVED 一", "DERIVED 二")
	record := f.path(".munin", "import-record.json")
	if err := os.Remove(record); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(f.path("沒有這個檔案"), record); err != nil {
		t.Skip("無法建立符號連結")
	}
	before := device{f.home, f.library}.work(t)
	wantLacks(t, told(t, "DERIVED"), "DERIVED 一", "DERIVED 二")
	wantContains(t, told(t, "PLAIN"), "PLAIN")
	for _, source := range []string{direct, path, "memory:m-00000000000000a1"} {
		if code, out := save(source); code == exitOK {
			t.Errorf("引用 %s 仍能寫入：%s", source, out)
		}
	}
	for _, command := range []string{"memory-sync", "memory-restore", "memory-import"} {
		wantContains(t, munin(t, exitFailed, command, "--project", "none"), "import-record.json", "無法讀取")
	}
	wantSame(t, before, device{f.home, f.library}.work(t))
}

// 同步記下一個對話受限之後，匯入紀錄不見了：引用同一個對話的每一筆仍然受限，包括之後才出現的。解除之後照常。
func TestLostRecordKeepsWhatSyncKnew(t *testing.T) {
	limit := func(target string) func(t *testing.T, f importFixture, level string) {
		return func(t *testing.T, f importFixture, level string) {
			memoryAccess(t, exitOK, "--limit", strings.ReplaceAll(target, "甲", f.idA)+"="+level, "--confirm")
		}
	}
	for target, set := range map[string]func(t *testing.T, f importFixture, level string){
		"帳號": limit("account:claude/work"), "專案": limit("project:甲"),
		"隨拋目錄": func(t *testing.T, f importFixture, level string) {
			if level == "isolated" {
				memoryAccess(t, exitOK, "--ephemeral-dir", f.a, "--ephemeral", level)
			} else { // 等級不變，只移除這個目錄
				memoryAccess(t, exitOK, "--remove-ephemeral-dir", f.a, "--confirm")
			}
		},
	} {
		t.Run(target, func(t *testing.T) {
			f := newImport(t)
			onDay(t, "2026-01-05")
			t.Setenv(memory.EphemeralEnv, "0")
			claudeChat(t, f.path("chats"), 1, f.a, said{"user", "2026-01-02", "甲的對話"})
			allow(t, "claude-sessions", f.path("chats"), "--source-account", "claude/work")
			munin(t, exitOK, "memory-import")
			here, id, path := device{f.home, f.library}, chatItem("claude", conversation(1)), "file:chats/"+conversation(1)+".jsonl"
			put(t, here, map[string]string{
				"decisions/direct.md": sourceOf(0xa1, "直接", "DERIVED 一", id), "decisions/relay.md": sourceOf(0xa2, "轉手", "DERIVED 二", "memory:m-00000000000000a1"),
				"decisions/plain.md": sourceOf(0xa3, "一般", "PLAIN", "user:2026-01-05"),
			})
			set(t, f, "isolated")
			remote := bareRemote(t)
			syncHome(t, remote)
			if err := os.Remove(f.path(".munin", "import-record.json")); err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(f.path("chats")); err != nil { // 寫入時不能靠重新讀取對話
				t.Fatal(err)
			}
			put(t, here, map[string]string{"decisions/later.md": sourceOf(0xa4, "之後", "DERIVED 三", id), "decisions/bypath.md": sourceOf(0xa5, "路徑", "DERIVED 四", path)})

			all := []string{"DERIVED 一", "DERIVED 二", "DERIVED 三", "DERIVED 四", "DERIVED 五"}
			save := func(source string) (int, string) {
				return call(append([]string{"memory-write", "--project", "none", "--basis", "requested", "--kind", "decision", "--scope", "global", "--title", "新的 " + source, "--body", "NEWTEXT", "--source", source}, asHome...)...)
			}
			other := newDevice(t, "agents-memory") // 沒有設限制的另一台，引用同一個對話
			connectRemote(t, remote)
			put(t, other, map[string]string{"decisions/received.md": sourceOf(0xb1, "另一台", "DERIVED 五", id), "decisions/control.md": sourceOf(0xb2, "另一台的一般", "CONTROL", "user:2026-01-05")})
			syncNow(t, exitOK)
			here.use(t)
			for range 2 { // 第二次以重新保存過的紀錄判定
				wantLacks(t, told(t, "DERIVED", asHome...), all...)
				for _, source := range []string{id, path, "memory:m-00000000000000a1", "memory:m-00000000000000a4"} {
					if code, out := save(source); code != exitFailed {
						t.Errorf("引用 %s，結束碼 %d：%s", source, code, out)
					}
				}
				wantLacks(t, fmt.Sprint(here.work(t)), "NEWTEXT")
				syncHome(t, remote)
				wantMissing(t, published(t, remote), all[:4]...)
				work := fmt.Sprint(here.work(t))
				wantLacks(t, work, "DERIVED 五")
				wantContains(t, work, "CONTROL")
			}
			wantContains(t, published(t, remote), "PLAIN")

			set(t, f, "read-write")
			wantContains(t, told(t, "DERIVED", asHome...), all[:4]...)
			syncHome(t, remote)
			wantContains(t, published(t, remote), all[:4]...)
		})
	}
}

// 同步記下的限制中，只有由對話而來的才適用於引用它的其他條目，條目自己的範圍不沿著對話傳遞。
func TestOwnScopeDoesNotFollowTheChat(t *testing.T) {
	f := newImport(t)
	t.Setenv(memory.EphemeralEnv, "0")
	claudeChat(t, f.path("chats"), 1, f.a, said{"user", "2026-01-02", "甲的對話"})
	allow(t, "claude-sessions", f.path("chats"), "--source-account", "claude/work")
	munin(t, exitOK, "memory-import")
	id := chatItem("claude", conversation(1))
	put(t, device{f.home, f.library}, map[string]string{
		"decisions/own.md":   cites(item(0xa1, "自己的範圍", "decision", `"project:`+f.idB+`"`, "active", "", "DERIVED 一"), id),
		"decisions/other.md": sourceOf(0xa2, "同一個對話", "DERIVED 二", id),
	})
	memoryAccess(t, exitOK, "--limit", "account:claude/work=isolated")
	memoryAccess(t, exitOK, "--limit", "project:"+f.idB+"=isolated")
	remote := bareRemote(t)
	syncHome(t, remote)
	if err := os.Remove(f.path(".munin", "import-record.json")); err != nil {
		t.Fatal(err)
	}
	wantLacks(t, told(t, "DERIVED", asHome...), "DERIVED 一", "DERIVED 二")
	memoryAccess(t, exitOK, "--limit", "account:claude/work=read-write", "--confirm")
	out := told(t, "DERIVED", asHome...)
	wantLacks(t, out, "DERIVED 一")
	wantContains(t, out, "DERIVED 二")
}

// 排除對話之後紀錄不留下它的工作目錄，同步先前記下的隨拋目錄仍然算數。
func TestExcludedChatKeepsWhatSyncKnew(t *testing.T) {
	f := newImport(t)
	t.Setenv(memory.EphemeralEnv, "0")
	claudeChat(t, f.path("chats"), 1, f.a, said{"user", "2026-01-02", "甲的對話"})
	allow(t, "claude-sessions", f.path("chats"), "--source-account", "claude/work")
	munin(t, exitOK, "memory-import")
	id := chatItem("claude", conversation(1))
	put(t, device{f.home, f.library}, map[string]string{"decisions/a.md": sourceOf(0xa1, "條目", "DERIVED", id)})
	munin(t, exitOK, "settings", "--set", "sync_timing=manual")
	memoryAccess(t, exitOK, "--ephemeral-dir", f.a, "--ephemeral", "isolated")
	syncNow(t, exitOK, append([]string{"--project", "none"}, asHome...)...)
	memoryAccess(t, exitOK, "--remove-ephemeral-dir", f.a, "--confirm")
	munin(t, exitOK, "memory-import-apply", "--project", "none", "--item", id, "--exclude")
	wantContains(t, told(t, "DERIVED", asHome...), "條目")
	memoryAccess(t, exitOK, "--ephemeral-dir", f.a)
	wantLacks(t, told(t, "DERIVED", asHome...), "條目")
	memoryAccess(t, exitOK, "--remove-ephemeral-dir", f.a, "--confirm")
	wantContains(t, told(t, "DERIVED", asHome...), "條目")
}

// 只有隨拋受限，而同步在追蹤來源以前就停止時，同樣不說出檔名。
func TestEarlyStopHidesNamesWithOnlyEphemeralLimits(t *testing.T) {
	for name, c := range map[string]struct {
		restrict func(t *testing.T, f importFixture)
		named    bool
	}{
		"沒有限制": {func(*testing.T, importFixture) {}, true},
		"隨拋目錄": {func(t *testing.T, f importFixture) {
			memoryAccess(t, exitOK, "--ephemeral-dir", f.a, "--ephemeral", "isolated")
		}, false},
		"隨拋對話": {func(t *testing.T, f importFixture) {
			memoryAccess(t, exitOK, "--ephemeral", "isolated")
			t.Setenv(memory.EphemeralEnv, "1")
			munin(t, exitFailed, "memory-read", "--project", "none", "--conversation", conversation(1))
			t.Setenv(memory.EphemeralEnv, "0")
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newImport(t)
			t.Setenv(memory.EphemeralEnv, "0")
			here := device{f.home, f.library}
			put(t, here, map[string]string{"private/HIDDENNAME.md": sourceOf(0xa1, "條目", "DERIVED", chatItem("claude", conversation(1)))})
			c.restrict(t, f)
			lock(t, here, "private/HIDDENNAME.md")
			out := syncNow(t, exitFailed, append([]string{"--project", "none"}, asHome...)...)
			if strings.Contains(out, "HIDDENNAME") != c.named || !c.named && strings.Contains(out, f.library) {
				t.Errorf("應說出名稱：%v\n%s", c.named, out)
			}
		})
	}
}

// 同一個對話以兩種寫法一起作為來源，與各自單獨使用的結果相同，更正時合併也一樣。
func TestSameChatInTwoFormsIsOneSource(t *testing.T) {
	f, save := sourceChats(t)
	munin(t, exitOK, "memory-import")
	setLimits(t, f.home, limitTo("project:"+f.idB, memory.Isolated)) // 第 1 個對話不受限，第 2 個受限
	forms := func(n int) (tagged []string, path string) {
		id := chatItem("claude", conversation(n))
		_, hash, _ := strings.Cut(id, ":")
		return []string{id, "claude:" + conversation(n), "claude:" + hash}, "file:chats/" + conversation(n) + ".jsonl"
	}
	tagged, path := forms(1)
	limited, limitedPath := forms(2)
	for i, form := range tagged {
		for _, pair := range [][2]string{{form, path}, {path, form}} {
			if code, out := save(pair[0], "--source", pair[1]); code != exitOK {
				t.Errorf("%v，結束碼 %d：%s", pair, code, out)
			}
			id := fmt.Sprintf("m-%016x", 0xd1)
			put(t, device{f.home, f.library}, map[string]string{"decisions/fix.md": sourceOf(0xd1, "更正", "原文", pair[0])})
			for _, e := range stored(t, f.library, "active") {
				if e.ID == id {
					munin(t, exitOK, "memory-write", "--project", "none", "--basis", "requested", "--id", id, "--seen", e.Version(), "--body", "改過", "--source", pair[1])
				}
			}
		}
		for _, pair := range [][2]string{{limited[i], limitedPath}, {limitedPath, limited[i]}} {
			if code, out := save(pair[0], "--source", pair[1]); code != exitFailed {
				t.Errorf("受限的 %v，結束碼 %d：%s", pair, code, out)
			}
		}
	}
	// 明白寫成另一個平台的對話不因此算是核對過。
	_, hash, _ := strings.Cut(tagged[0], ":")
	if code, out := save(path, "--source", "codex-chat:"+hash); code != exitUsage {
		t.Errorf("另一個平台的對話，結束碼 %d：%s", code, out)
	}
	// 不是對話的 UUID 說明原因與做法。
	code, out := save("jira:" + conversation(8))
	if code != exitUsage {
		t.Errorf("結束碼 %d：%s", code, out)
	}
	wantContains(t, out, "UUID", "說明文字")
	if _, out := save("codex-chat:" + hash); strings.Contains(out, "UUID") {
		t.Errorf("沒有寫 UUID，不應提到它：%s", out)
	}
}

// 同步記下的限制紀錄是指向不存在檔案的連結時，它是無法讀取，不是沒有紀錄：有對象受限時讀取、寫入與同步都停止並說明。
func TestDanglingLimitsAreNotAbsentOnes(t *testing.T) {
	const source = "memory:m-00000000000000a1"
	type step func(t *testing.T, f importFixture)
	remove := func(t *testing.T, path string) {
		t.Helper()
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	for name, c := range map[string]struct {
		cite          func(f importFixture) string // 引用的來源
		files         func(f importFixture) map[string]string
		restrict      step
		before, after step // 換成失效連結以前與以後
	}{
		"已刪除的 .txt": {
			cite: func(importFixture) string { return "file:decisions/source.txt" },
			files: func(f importFixture) map[string]string {
				return map[string]string{"decisions/source.txt": item(0xa9, "來源", "decision", `"project:`+f.idA+`"`, "active", "", "ORIGIN")}
			},
			restrict: func(t *testing.T, f importFixture) { memoryAccess(t, exitOK, "--limit", "project:"+f.idA+"=isolated") },
			before:   func(t *testing.T, f importFixture) { remove(t, filepath.Join(f.library, "decisions", "source.txt")) },
		},
		"已刪除的 .md": {
			cite: func(importFixture) string { return "file:decisions/source.md" },
			files: func(f importFixture) map[string]string {
				return map[string]string{"decisions/source.md": item(0xa9, "來源", "decision", `"project:`+f.idA+`"`, "active", "", "ORIGIN")}
			},
			restrict: func(t *testing.T, f importFixture) { memoryAccess(t, exitOK, "--limit", "project:"+f.idA+"=isolated") },
			before:   func(t *testing.T, f importFixture) { remove(t, filepath.Join(f.library, "decisions", "source.md")) },
		},
		"對話，之後失去匯入紀錄": {
			cite: func(importFixture) string { return chatItem("claude", conversation(1)) },
			restrict: func(t *testing.T, _ importFixture) {
				memoryAccess(t, exitOK, "--limit", "account:claude/work=isolated")
			},
			after: func(t *testing.T, f importFixture) { remove(t, f.path(".munin", "import-record.json")) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newImport(t)
			t.Setenv(memory.EphemeralEnv, "0")
			claudeChat(t, f.path("chats"), 1, f.a, said{"user", "2026-01-02", "甲的對話"})
			allow(t, "claude-sessions", f.path("chats"), "--source-account", "claude/work")
			munin(t, exitOK, "memory-import")
			here := device{f.home, f.library}
			put(t, here, map[string]string{"decisions/prior.md": sourceOf(0xa1, "先前", "PRIOR", c.cite(f)), "decisions/plain.md": sourceOf(0xa2, "一般", "PLAIN", "user:2026-01-05")})
			if c.files != nil {
				put(t, here, c.files(f))
			}
			who := append([]string{"--project", "none"}, asHome...)
			wantContains(t, told(t, "PRIOR", asHome...), "PRIOR")
			c.restrict(t, f)
			syncNow(t, exitOK, who...)
			if c.before != nil {
				c.before(t, f)
			}
			wantLacks(t, told(t, "先前", asHome...), "PRIOR")

			limits := f.path(".munin", "sync-limits.json")
			remove(t, limits)
			if err := os.Symlink(f.path("沒有這個檔案"), limits); err != nil {
				t.Skip("無法建立符號連結")
			}
			if c.after != nil {
				c.after(t, f)
			}
			before := here.work(t)
			for _, args := range [][]string{{"memory-read"}, {"memory-check", "先前"}, {"memory-search", "先前"}, {"memory-search", "--deep", "先前"}} {
				code, out := call(slices.Concat(args[:1], who, args[1:])...)
				if code != exitFailed || !strings.Contains(out, "sync-limits.json") || strings.Contains(out, "PRIOR") {
					t.Errorf("%v，結束碼 %d：%s", args, code, out)
				}
			}
			for _, cite := range []string{c.cite(f), source} {
				code, out := call(append(append([]string{"memory-write"}, who...), "--basis", "requested", "--kind", "decision", "--scope", "global", "--title", "之後", "--body", "AFTER", "--source", cite)...)
				if code != exitFailed {
					t.Errorf("引用 %s，結束碼 %d：%s", cite, code, out)
				}
			}
			wantSame(t, before, here.work(t))
			remote := bareRemote(t)
			code, out := call(append(append([]string{"memory-sync"}, who...), "--remote", remote, "--confirm")...)
			if code != exitFailed || !strings.Contains(out, "sync-limits.json") {
				t.Errorf("同步，結束碼 %d：%s", code, out)
			}
			wantMissing(t, gitIn(t, remote, "cat-file", "--batch-all-objects", "--batch"), "PRIOR", "AFTER", "ORIGIN")
			other := newDevice(t, "agents-memory")
			connectRemote(t, remote)
			wantLacks(t, fmt.Sprint(other.work(t)), "PRIOR", "AFTER", "ORIGIN")

			here.use(t)
			if _, err := os.Lstat(limits); err != nil {
				t.Error("連結應保持原狀：", err)
			}
			remove(t, limits) // 名稱確實不存在時照常執行
			wantContains(t, munin(t, exitOK, append([]string{"memory-search"}, append(who, "一般")...)...), "PLAIN")
		})
	}
}

// isolatedChat 是一個隔離的隨拋對話，以及以各種寫法引用它的條目。以 level 記下它，再把隨拋的等級設為隔離。
func isolatedChat(t *testing.T, level string) (f importFixture, forms map[string]string) {
	t.Helper()
	f = newImport(t)
	t.Setenv(memory.EphemeralEnv, "0")
	claudeChat(t, f.path("chats"), 1, f.a, said{"user", "2026-01-02", "甲的對話"})
	claudeChat(t, f.path("chats"), 2, f.a, said{"user", "2026-01-02", "沒有隔離的對話"})
	allow(t, "claude-sessions", f.path("chats"), "--source-account", "claude/work")
	munin(t, exitOK, "memory-import")
	_, forms = everyForm(t, f)
	files := map[string]string{"decisions/plain.md": sourceOf(0xff, "一般", "PLAIN", "user:2026-01-05"),
		"decisions/other.md": sourceOf(0xfe, "另一個對話", "OTHER", chatItem("claude", conversation(2)))}
	for name, source := range forms {
		files[fmt.Sprintf("decisions/form-%02d.md", len(files))] = sourceOf(0xe00+len(files), "引用", "DERIVED "+name+"。", source)
	}
	put(t, device{f.home, f.library}, files)
	memoryAccess(t, exitOK, "--ephemeral", level)
	t.Setenv(memory.EphemeralEnv, "1")
	call("memory-read", "--project", "none", "--conversation", conversation(1))
	t.Setenv(memory.EphemeralEnv, "0")
	memoryAccess(t, exitOK, "--ephemeral", "isolated")
	wantLacks(t, told(t, "DERIVED", asHome...), "DERIVED ")
	return f, forms
}

// staysIsolated 確認引用那個對話的條目不提供、不能再引用，也不在新的裸庫與第二台。一般的條目照常。
func staysIsolated(t *testing.T, f importFixture, forms map[string]string) {
	t.Helper()
	here := device{f.home, f.library}
	wantLacks(t, told(t, "DERIVED", asHome...), "DERIVED ")
	wantContains(t, told(t, "PLAIN", asHome...), "PLAIN")
	for name, source := range forms {
		code, out := call(append([]string{"memory-write", "--project", "none", "--basis", "requested", "--kind", "decision", "--scope", "global", "--title", "新的 " + name, "--body", "NEWTEXT " + name, "--source", source}, asHome...)...)
		if code != exitFailed {
			t.Errorf("寫入：%s 結束碼 %d：%s", name, code, out)
		}
	}
	wantLacks(t, fmt.Sprint(here.work(t)), "NEWTEXT")
	remote := bareRemote(t)
	syncHome(t, remote)
	sent := published(t, remote)
	wantMissing(t, sent, "DERIVED ", "NEWTEXT")
	wantContains(t, sent, "PLAIN")
	other := newDevice(t, "agents-memory")
	connectRemote(t, remote)
	wantLacks(t, fmt.Sprint(other.work(t)), "DERIVED ", "NEWTEXT")
	here.use(t)
}

// 隨拋對話的紀錄讀不到時當成隔離，不是沒有紀錄。整個目錄是失效連結與沒有權限的結果相同。
func TestUnreadableChatRecordsStayIsolated(t *testing.T) {
	link := func(t *testing.T, path string) {
		t.Helper()
		if err := os.Rename(path, path+"-移走"); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(path+"-沒有", path); err != nil {
			t.Skip("無法建立符號連結")
		}
	}
	for name, spoil := range map[string]func(t *testing.T, dir string){
		"整個目錄是失效連結": link,
		"其中一筆是失效連結": func(t *testing.T, dir string) {
			records, _ := filepath.Glob(filepath.Join(dir, "*.isolated"))
			if len(records) != 1 {
				t.Fatal("前提不成立：", records)
			}
			link(t, records[0])
		},
		"沒有權限": func(t *testing.T, dir string) {
			if err := os.Chmod(dir, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(dir, 0o700) })
			if _, err := os.ReadDir(dir); err == nil {
				t.Skip("這個身分不受檔案權限限制")
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, forms := isolatedChat(t, "isolated")
			dir := f.path(".munin", "ephemeral-chats")
			spoil(t, dir)
			munin(t, exitFailed, "memory-read", "--project", "none", "--conversation", conversation(1))
			staysIsolated(t, f, forms)
			if made, _ := filepath.Glob(filepath.Join(f.home, ".munin", "*沒有*")); len(made) > 0 {
				t.Error("經由失效連結建立了檔案：", made)
			}
			if name != "整個目錄是失效連結" {
				return
			}
			// 讀不到的期間每個對話都視為隔離。紀錄恢復之後只剩真正隔離的那一個，期間的同步沒有留下多餘的限制。
			if err := errors.Join(os.Remove(dir), os.Rename(dir+"-移走", dir)); err != nil {
				t.Fatal(err)
			}
			wantContains(t, told(t, "OTHER", asHome...), "OTHER")
			wantLacks(t, told(t, "DERIVED", asHome...), "DERIVED ")
		})
	}
}

// 同步記下隨拋對話受限之後，對話的紀錄不見了，引用它的條目仍然受限。等級照原本記下的判定。
func TestLostChatRecordKeepsWhatSyncKnew(t *testing.T) {
	for _, level := range []string{"isolated", "read-only"} { // 對話當時的等級
		for _, both := range []bool{false, true} {
			t.Run(fmt.Sprint(level, "／也失去匯入紀錄 ", both), func(t *testing.T) {
				f, forms := isolatedChat(t, level)
				syncNow(t, exitOK, append([]string{"--project", "none"}, asHome...)...)
				if err := os.RemoveAll(f.path(".munin", "ephemeral-chats")); err != nil {
					t.Fatal(err)
				}
				if both {
					if err := os.Remove(f.path(".munin", "import-record.json")); err != nil {
						t.Fatal(err)
					}
				}
				put(t, device{f.home, f.library}, map[string]string{"decisions/later.md": sourceOf(0xf00, "之後", "DERIVED 之後的", chatItem("claude", conversation(1)))})
				if !both { // 沒有隔離的對話不受影響
					wantContains(t, told(t, "OTHER", asHome...), "OTHER")
				}
				staysIsolated(t, f, forms)
				syncNow(t, exitOK, append([]string{"--project", "none"}, asHome...)...) // 以重新保存過的紀錄再判定一次
				wantLacks(t, told(t, "DERIVED", asHome...), "DERIVED ")

				memoryAccess(t, exitOK, "--ephemeral", "read-only", "--confirm")
				out := told(t, "DERIVED", asHome...)
				if level == "isolated" { // 維持最嚴的一次
					wantLacks(t, out, "DERIVED ")
				} else {
					wantContains(t, out, "DERIVED 之後的", "DERIVED 項目識別。")
				}
			})
		}
	}
}
