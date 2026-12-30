package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"milktea-munin/memory"
	"milktea-munin/tests/hosttrap"
)

// 條目引用的對話、原生記憶與文件，歸屬由匯入紀錄得知；要寫入的每一筆、提供與送出的每一筆都由同一個判定核對。

// told 是每一個提供記憶的命令的輸出。
func told(t *testing.T, word string, who ...string) string {
	t.Helper()
	var all strings.Builder
	for _, args := range [][]string{{"memory-read", "--budget", "8000"}, {"memory-check", "--budget", "8000", word}, {"memory-search", "--budget", "8000", word}, {"memory-search", "--deep", "--budget", "8000", word}, {"memory-pending"}} {
		all.WriteString(munin(t, exitOK, slices.Concat(args[:1], []string{"--project", "none"}, who, args[1:])...))
	}
	return all.String()
}

func sourceOf(n int, title, body string, sources ...string) string {
	return cites(item(n, title, "decision", `"global"`, "active", "", body), sources...)
}

// withdraw 撤回唯一授權的來源。
func withdraw(t *testing.T) {
	t.Helper()
	m := regexp.MustCompile(`[0-9a-f]{8,}`).FindString(munin(t, exitOK, "memory-import-source"))
	munin(t, exitOK, "memory-import-source", "--remove", m)
}

// 引用對話而保存的條目，在那個對話的專案隔離之後不提供、不送出，另一台引用它的也不接收，轉幾手都一樣。解除之後照常。
func TestEntriesFollowTheOwnerOfTheirChat(t *testing.T) {
	for name, form := range map[string]func(n int) string{
		"項目識別":   func(n int) string { return chatItem("claude", conversation(n)) },
		"匯入的寫法":  func(n int) string { return chatItem("claude", conversation(n)) + "@1-220" },
		"平台的對話":  func(n int) string { return "claude:" + conversation(n) },
		"對話檔的路徑": func(n int) string { return "file:chats/" + conversation(n) + ".jsonl" },
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := sourceChats(t)
			onDay(t, "2026-01-05")
			here := device{f.home, f.library}
			munin(t, exitOK, "memory-import")
			put(t, here, map[string]string{
				"decisions/derived.md": sourceOf(0xa1, "衍生", "DERIVED 一", form(1)),
				"decisions/relay.md":   sourceOf(0xa2, "衍生再引用", "DERIVED 二", "memory:m-00000000000000a1"),
				"decisions/again.md":   sourceOf(0xa3, "衍生三手", "DERIVED 三", "file:decisions/relay.md"),
				"decisions/plain.md":   sourceOf(0xa4, "一般", "PLAIN", form(2)),
			})
			wantContains(t, told(t, "DERIVED"), "DERIVED 一", "DERIVED 二", "DERIVED 三")
			memoryAccess(t, exitOK, "--limit", "project:"+f.idA+"=isolated")
			wantLacks(t, told(t, "DERIVED"), "DERIVED 一", "DERIVED 二", "DERIVED 三", "derived.md")
			wantContains(t, told(t, "PLAIN"), "PLAIN")

			remote := bareRemote(t)
			connectRemote(t, remote) // 隔離之後的第一次同步
			wantMissing(t, published(t, remote), "DERIVED")
			wantContains(t, published(t, remote), "PLAIN")

			other := newDevice(t, "agents-memory")
			connectRemote(t, remote)
			wantLacks(t, told(t, "DERIVED"), "DERIVED 一")
			put(t, other, map[string]string{"decisions/incoming.md": sourceOf(0xa5, "另一台", "INCOMING", form(1))})
			syncNow(t, exitOK, "--project", "none")
			wantContains(t, published(t, remote), "INCOMING")

			here.use(t)
			t.Chdir(f.home)
			syncNow(t, exitOK, "--project", "none")
			if _, err := os.Stat(filepath.Join(here.library, "decisions", "incoming.md")); err == nil {
				t.Error("引用隔離對話的條目不應由另一台接收")
			}
			memoryAccess(t, exitOK, "--limit", "project:"+f.idA+"=read-write", "--confirm")
			wantContains(t, told(t, "DERIVED"), "DERIVED 一", "DERIVED 二", "DERIVED 三")
			syncNow(t, exitOK, "--project", "none")
			wantContains(t, here.read(t, "decisions/incoming.md"), "INCOMING")
			wantContains(t, published(t, remote), "DERIVED 三")
		})
	}
}

// 由文件與原生記憶匯入的條目也一樣，匯入時記下它們屬於哪個專案。
func TestEntriesFollowTheOwnerOfTheirNote(t *testing.T) {
	for _, format := range []string{"document", "claude-memory"} {
		t.Run(format, func(t *testing.T) {
			f := newImport(t)
			t.Setenv(memory.EphemeralEnv, "0")
			if format == "document" {
				write(t, filepath.Join(f.a, "note.md"), "合成的筆記\n")
				allow(t, format, filepath.Join(f.a, "note.md"))
			} else {
				root := f.path("claude", "projects")
				claudeChat(t, root, 1, f.a, said{"user", "2026-01-02", "甲的對話"})
				write(t, filepath.Join(root, "synthetic", "memory", "note.md"), "---\nname: 合成\noriginSessionId: "+conversation(1)+"\n---\n合成的筆記\n")
				allow(t, format, root)
				allow(t, "claude-sessions", root)
			}
			_, items := waiting(t)
			if len(items) != 1 {
				t.Fatal("前提不成立，待分類：", items)
			}
			apply(t, exitOK, items[0], "--kind", "decision", "--scope", "global", "--title", "由筆記", "--body", "DERIVED")
			id, _, _ := strings.Cut(items[0][0], "@")
			write(t, filepath.Join(f.library, "decisions", "cites.md"), sourceOf(0xa1, "手寫", "DERIVED 手寫", id))
			wantContains(t, told(t, "DERIVED"), "由筆記", "DERIVED 手寫")
			memoryAccess(t, exitOK, "--limit", "project:"+f.idA+"=isolated")
			wantLacks(t, told(t, "DERIVED"), "由筆記", "DERIVED 手寫")
			remote := bareRemote(t)
			connectRemote(t, remote)
			wantMissing(t, published(t, remote), "DERIVED")
		})
	}
}

// 匯入紀錄讀不出來而且有對象受限時，引用對話的條目不提供，並說明原因。
func TestUnreadableRecordHidesEntriesFromChats(t *testing.T) {
	f, _ := sourceChats(t)
	munin(t, exitOK, "memory-import")
	write(t, filepath.Join(f.library, "decisions", "derived.md"), sourceOf(0xa1, "衍生", "DERIVED 一", chatItem("claude", conversation(2))))
	write(t, f.path(".munin", "import-record.json"), "{")
	wantContains(t, told(t, "DERIVED"), "DERIVED 一") // 沒有限制
	setLimits(t, f.home, limitTo("project:"+f.idA, memory.Isolated))
	out := munin(t, exitOK, "memory-search", "--project", "none", "DERIVED")
	wantLacks(t, out, "DERIVED 一")
	wantContains(t, out, "import-record.json：匯入紀錄無法讀取")
}

// 判定不出來的對話，不論怎麼寫、有沒有匯入過，都不能新加為來源。只有原本就引用它的那一筆可以更正。
func TestUndecidedChatIsRefusedInEveryForm(t *testing.T) {
	id := chatItem("claude", conversation(2))
	forms := []string{id, id + "@1-220", "claude:" + conversation(2), "claude-chat:" + conversation(2), "claude-sessions:" + strings.ToUpper(conversation(2)), "file:/合成/claude:" + conversation(2) + ".jsonl", "file:chats/" + conversation(2) + ".jsonl", "claude:" + strings.TrimPrefix(id, "claude-chat:")}
	for _, recorded := range []bool{false, true} {
		for scene, hide := range map[string]func(t *testing.T, f importFixture){
			"撤回": func(t *testing.T, _ importFixture) { withdraw(t) },
			"讀不到": func(t *testing.T, f importFixture) {
				hosttrap.SkipOnWindows(t, "權限位元不限制存取")
				path := f.path("chats", "synthetic", conversation(2)+".jsonl")
				if os.Chmod(path, 0); os.Getuid() == 0 {
					t.Skip("這個身分不受檔案權限限制")
				}
			},
			"已清除": func(_ *testing.T, f importFixture) { os.Remove(f.path("chats", "synthetic", conversation(2)+".jsonl")) },
		} {
			t.Run(fmt.Sprint(scene, "／匯入過 ", recorded), func(t *testing.T) {
				f, save := sourceChats(t)
				if recorded {
					munin(t, exitOK, "memory-import")
				}
				write(t, filepath.Join(f.library, "decisions", "global.md"), sourceOf(0xa1, "引用它的", "舊", id)+sourceOf(0xa2, "另一筆", "舊", "user:2026-01-05"))
				hide(t, f)
				setLimits(t, f.home, limitTo("project:"+f.idA, memory.Isolated))
				fix := func(n int, more ...string) (int, string) {
					for _, e := range stored(t, f.library, "active") {
						if e.ID == fmt.Sprintf("m-%016x", n) {
							return call(append([]string{"memory-write", "--project", "none", "--basis", "requested", "--id", e.ID, "--seen", e.Version()}, more...)...)
						}
					}
					t.Fatal("找不到條目")
					return 0, ""
				}
				before := snapshot(t, f.library)
				for _, source := range forms {
					if code, out := save(source); code == exitOK || code == exitNeedsConfirm {
						t.Errorf("新的條目 %s 結束碼 %d：%s", source, code, out)
					}
					if code, out := fix(0xa2, "--body", "新", "--source", source); code == exitOK || code == exitNeedsConfirm {
						t.Errorf("另一筆 %s 結束碼 %d：%s", source, code, out)
					}
				}
				wantSame(t, before, snapshot(t, f.library))
				if code, out := fix(0xa1, "--body", "更正"); code != exitOK {
					t.Errorf("原本就引用它的那一筆，結束碼 %d：%s", code, out)
				}
			})
		}
	}
}

// 所見的版本已過期時不更正，但另存的候選同樣要核對，包含等待鎖的期間才收緊的授權。
func TestStaleCorrectionDoesNotKeepARestrictedSource(t *testing.T) {
	for _, late := range []bool{false, true} {
		for name, source := range map[string]string{"條目": "memory:m-00000000000000b1", "對話": chatItem("claude", conversation(1))} {
			t.Run(fmt.Sprint(name, "／等待鎖的期間才限制 ", late), func(t *testing.T) {
				f, _ := sourceChats(t)
				munin(t, exitOK, "memory-import")
				write(t, filepath.Join(f.library, "decisions", "a.md"), item(0xb1, "甲的", "decision", `"project:`+f.idA+`"`, "active", "", "甲的正文"))
				path := filepath.Join(f.library, "decisions", "global.md")
				write(t, path, sourceOf(0xa1, "既有", "第一版", "user:2026-01-05"))
				old := only(t, slices.DeleteFunc(stored(t, f.library, "active"), func(e memory.Entry) bool { return e.Title != "既有" })).Version()
				write(t, path, sourceOf(0xa1, "既有", "第二版", "user:2026-01-05"))
				limit := func() { setLimits(t, f.home, limitTo("project:"+f.idA, memory.Isolated)) }
				if !late {
					limit()
				}
				before := snapshot(t, f.library)
				if late {
					listing, done := memory.AfterListing, false
					defer func() { memory.AfterListing = listing }()
					memory.AfterListing = func(string) {
						if !done && libraryLocked(f.home) {
							done = true
							limit()
						}
					}
				}
				code, out := call("memory-write", "--project", "none", "--basis", "requested", "--id", "m-00000000000000a1", "--seen", old, "--body", "STALE", "--source", source)
				if code != exitFailed || !strings.Contains(out, "受限") && !strings.Contains(out, "重新執行") {
					t.Errorf("結束碼 %d：%s", code, out)
				}
				wantSame(t, before, snapshot(t, f.library))
			})
		}
	}
}

// 專案的概覽依據受限的對話時不能更新，也不留下每日摘要。先前留下的每日摘要隨概覽一起不提供、不送出。
func TestProjectUpdateChecksWhatTheOverviewCites(t *testing.T) {
	for _, imported := range []bool{true, false} {
		t.Run(fmt.Sprint("匯入過 ", imported), func(t *testing.T) {
			f, _ := sourceChats(t)
			onDay(t, "2026-01-05")
			if imported {
				munin(t, exitOK, "memory-import")
			}
			t.Chdir(f.b)
			munin(t, exitOK, "project-update", "--progress", "EARLIER", "--seen", seen(t, f.b))
			path := filepath.Join(f.library, "project-overviews", f.idB+".md")
			write(t, path, strings.Replace(readFile(t, path), `"sources":[`, `"sources":["`+chatItem("claude", conversation(1))+`",`, 1))
			version := seen(t, f.b)
			setLimits(t, f.home, limitTo("project:"+f.idA, memory.Isolated))
			before := snapshot(t, f.library)
			code, out := call("project-update", "--progress", "LATER", "--seen", version)
			if code != exitFailed || !strings.Contains(out, "受限") {
				t.Errorf("結束碼 %d：%s", code, out)
			}
			wantSame(t, before, snapshot(t, f.library))
			if imported {
				wantLacks(t, munin(t, exitOK, "memory-search", "--deep", "EARLIER"), "- EARLIER", "EARLIER\n")
				t.Chdir(f.home)
				remote := bareRemote(t)
				connectRemote(t, remote)
				wantMissing(t, published(t, remote), "EARLIER")
			}
		})
	}
}

// 指定文件的名稱含隔離專案的識別時，它也是概覽的來源。
func TestProjectUpdateChecksItsDocuments(t *testing.T) {
	f := newImport(t)
	t.Setenv(memory.EphemeralEnv, "0")
	write(t, filepath.Join(f.b, f.idA+".md"), "# 合成\n")
	t.Chdir(f.b)
	version := seen(t, f.b)
	setLimits(t, f.home, limitTo("project:"+f.idA, memory.Isolated))
	before := snapshot(t, f.library)
	code, out := call("project-update", "--doc", f.idA+".md", "--progress", "MARK", "--seen", version)
	if code != exitFailed || !strings.Contains(out, "受限") {
		t.Errorf("結束碼 %d：%s", code, out)
	}
	wantSame(t, before, snapshot(t, f.library))
}

// 同步認得的來源，讀取與寫入也認得：不是 Markdown 的檔案、其中的識別，以及經連結的位置。
func TestSourcesInOtherFiles(t *testing.T) {
	for name, source := range map[string]string{
		"檔案": "file:decisions/source.txt", "其中的識別": "memory:m-00000000000000b1", "連結": "file:decisions/alias.txt", "沒有條目的檔案": "file:decisions/notes.txt",
	} {
		t.Run(name, func(t *testing.T) {
			f := newImport(t)
			onDay(t, "2026-01-05")
			t.Setenv(memory.EphemeralEnv, "0")
			here := device{f.home, f.library}
			put(t, here, map[string]string{
				"decisions/source.txt":  item(0xb1, "甲的", "decision", `"project:`+f.idA+`"`, "active", "", "甲的正文"),
				"decisions/notes.txt":   "甲 " + f.idA + " 的筆記\n",
				"decisions/derived.md":  sourceOf(0xa1, "衍生", "DERIVED 一", source),
				"decisions/relay.md":    sourceOf(0xa2, "衍生再引用", "DERIVED 二", "memory:m-00000000000000a1"),
				"decisions/ordinary.md": sourceOf(0xa3, "一般", "PLAIN", "file:decisions/other.txt"),
				"decisions/other.txt":   "一般的筆記\n",
			})
			if err := os.Symlink("source.txt", filepath.Join(f.library, "decisions", "alias.txt")); err != nil {
				t.Skip("這個環境不能建立符號連結：", err)
			}
			write := func(source string) (int, string) {
				return call("memory-write", "--project", "none", "--basis", "requested", "--kind", "decision", "--scope", "global", "--title", "新的", "--body", "NEWTEXT", "--source", source)
			}
			wantContains(t, told(t, "DERIVED"), "DERIVED 一", "DERIVED 二")
			setLimits(t, f.home, limitTo("project:"+f.idA, memory.Isolated))
			wantLacks(t, told(t, "DERIVED"), "DERIVED 一", "DERIVED 二")
			before := snapshot(t, f.library)
			for _, source := range []string{source, "memory:m-00000000000000a1"} {
				if code, out := write(source); code != exitFailed || !strings.Contains(out, "受限") {
					t.Errorf("%s 結束碼 %d：%s", source, code, out)
				}
			}
			wantSame(t, before, snapshot(t, f.library))
			remote := bareRemote(t)
			connectRemote(t, remote)
			wantMissing(t, published(t, remote), "DERIVED")
			wantContains(t, published(t, remote), "PLAIN")
			if code, out := write("file:decisions/other.txt"); code != exitOK {
				t.Errorf("一般的檔案，結束碼 %d：%s", code, out)
			}
		})
	}
}

// 含私鑰標記或註解有問題的檔案，來源受限時與範圍受限時相同，不說出檔名。
func TestUnreadableEntriesWithRestrictedSourcesAreNotNamed(t *testing.T) {
	entry := func(scope, source string) string {
		return cites(item(0xa1, "合成標題", "decision", `"`+scope+`"`, "active", "", "合成正文"), source)
	}
	for name, spoil := range map[string]func(text string) string{
		"私鑰標記在條目中": func(text string) string { return text + "\n-----BEGIN " + "PRIVATE KEY-----\nAAAA\n" },
		"另有一個註解":   func(text string) string { return text + "\n<!-- munin {} -->\n" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newImport(t)
			t.Setenv(memory.EphemeralEnv, "0")
			path := filepath.Join(f.library, "decisions", "zz5.md")
			ask := func() string {
				return munin(t, exitOK, "memory-read", "--project", "none") + munin(t, exitOK, "memory-pending", "--project", "none")
			}
			setLimits(t, f.home, limitTo("project:"+f.idA, memory.Isolated))
			write(t, path, spoil(entry("global", "user:2026-01-05")))
			open := ask()
			write(t, path, spoil(entry("project:"+f.idA, "user:2026-01-05")))
			scoped := ask()
			if open == scoped {
				t.Fatal("前提不成立，沒有受限時應說明位置：", open)
			}
			write(t, path, spoil(entry("global", "project:"+f.idA)))
			if cited := ask(); cited != scoped {
				t.Errorf("來源受限：\n%s\n範圍受限：\n%s", cited, scoped)
			}
		})
	}
}
