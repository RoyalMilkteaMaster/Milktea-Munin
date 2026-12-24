package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// 狀態無法辨識的缺口列出條目的名稱，但標題與識別都是檔案的內容。隔離時只列 Munin 產生的識別。
func TestStatusGapsNeverQuoteTheEntry(t *testing.T) {
	const own = "m-0000000000000500"
	full := func(id string) string { return strings.NewReplacer("p-", "ｐ－", "0", "０").Replace(id) }
	for name, write := range map[string]func(id string) string{
		"標題": func(id string) string {
			return item(0x500, "個案 "+id, "rule", `"global"`, "bad-status", "", "正文")
		},
		"大寫的標題": func(id string) string {
			return item(0x500, "個案 "+strings.ToUpper(id), "rule", `"global"`, "bad-status", "", "正文")
		},
		"全形的標題": func(id string) string {
			return item(0x500, "個案 "+full(id), "rule", `"global"`, "bad-status", "", "正文")
		},
		"沒有標題的識別": func(id string) string {
			return strings.Replace(item(0x500, "", "rule", `"global"`, "bad-status", "", "正文"), own, id, 1)
		},
	} {
		f := newReadFixture(t)
		f.add(t, "decisions/x.md", write(f.idB))
		commands := [][]string{{"memory-read", "--budget", "5000"}, {"memory-check", "正文"}, {"memory-search", "正文"}, {"memory-search", "--deep", "正文"}}
		if name == "標題" {
			wantContains(t, munin(t, exitOK, commands[0]...), "未當成有效內容：個案 "+f.idB) // 沒有隔離時照常列出標題
		}
		memoryAccess(t, exitOK, "--limit", "project:"+f.idB+"=isolated")
		for _, args := range commands {
			out := munin(t, exitOK, args...)
			wantContains(t, out, "decisions：條目的狀態無法辨識，未當成有效內容")
			if name != "沒有標題的識別" {
				wantContains(t, out, own)
			}
			if args[0] != "memory-search" { // 查找會提供這一筆本身，它已授權給這個對話
				wantLacks(t, strings.ToLower(out), f.idB, full(f.idB))
			} else {
				gap, _, _ := strings.Cut(out[strings.Index(out, "- 缺口：decisions"):], "\n")
				wantLacks(t, strings.ToLower(gap), f.idB, full(f.idB))
			}
		}
	}
}

// 含憑證的條目合併成一項缺口時，位置與單獨列出時相同，不說出隔離專案。
func TestMergedSecretGapsHideThePlace(t *testing.T) {
	f := newReadFixture(t)
	for i, name := range []string{"%s.md", "%s/內容.md", "代號 %s.md", "一般.md"} {
		f.add(t, "decisions/"+strings.Replace(name, "%s", f.idB, 1), item(0x510+i, "連線", "decision", `"global"`, "active", "", "token="+"abcdefgh12345678"))
	}
	f.add(t, "lessons/red/"+f.idB+".md", lesson(0x520, "red", "紅燈一", `"global"`, "token="+"abcdefgh12345678")+lesson(0x521, "red", "紅燈二", `"global"`, "token="+"abcdefgh12345678"))
	commands := [][]string{{"memory-read", "--budget", "5000"}, {"memory-check", "連線"}, {"memory-search", "連線"}}
	wantContains(t, munin(t, exitOK, commands[2]...), f.idB+".md", "共 4 筆有內容含明確的憑證", "共 2 筆有內容含明確的憑證")
	memoryAccess(t, exitOK, "--limit", "project:"+f.idB+"=isolated")
	for _, args := range commands {
		out := munin(t, exitOK, args...)
		wantContains(t, out, "lessons/red：必讀的紅燈教訓未提供")
		wantLacks(t, out, f.idB)
	}
	wantContains(t, munin(t, exitOK, commands[2]...), "decisions、decisions/一般.md：", "共 4 筆有內容含明確的憑證")
}

// 匯入的四個命令列出記憶庫的內容時，也不說出隔離專案。主題另由紀錄加上，寫在檔案中會整筆停供的文字，同樣不顯示也不比對。
func TestImportCommandsKeepIsolatedProjectsOut(t *testing.T) {
	f := newImport(t)
	sessions := f.path("sessions")
	topics := map[int]string{1: "一般主題", 2: "看 project:" + f.idB + " 的主題", 3: "看 pro\u200bject：" + strings.ToUpper(f.idB) + " 的主題", 4: `主題 {"id":"m-0123456789abcdef","scop":["account:x"]}`}
	for n, text := range topics {
		claudeChat(t, sessions, n, f.home, said{"user", "2026-02-01", text}, said{"assistant", "2026-02-02", "好"})
	}
	allow(t, "claude-sessions", sessions)
	munin(t, exitOK, "memory-import")
	write(t, filepath.Join(f.library, "decisions", "代號 "+f.idB+".md"), item(0x530, "連線逾時的處理", "decision", `"global"`, "active", "", "連線逾時設為三十秒並且重試三次"))
	f.document(t, "note.md", "2026-02-03", "# 連線逾時的處理\n連線逾時設為三十秒並且重試三次，另外記錄原因\n")
	undo := denied(t, filepath.Join(f.library, "project-overviews", f.idB+".md"), 0) // 乙沒有隔離時，甲也無權得知它的概覽有問題
	out := munin(t, exitFailed, "memory-import", "--project", f.idA)
	undo()
	wantContains(t, out, "無法讀取，不能確認既有內容：另一個檔案（這次對話無權得知）")
	wantLacks(t, out, f.idB)
	write(t, filepath.Join(f.library, "decisions", "一般.md"), "## 一般\n內容\n")
	undo = denied(t, filepath.Join(f.library, "decisions", "一般.md"), 0)
	wantContains(t, munin(t, exitFailed, "memory-import", "--project", f.idA), "不能確認既有內容：decisions/一般.md")
	undo()
	broken := item(0x531, "見 project:"+f.idB, "history", `"global"`, "active", "", "- 來源：Claude Code 對話")
	write(t, filepath.Join(f.library, "history", f.idB+".md"), broken)
	write(t, filepath.Join(f.library, "history", "b", "手動.md"), broken)

	out = munin(t, exitOK, "memory-import")
	wantContains(t, out, "可能相關的既有內容：連線逾時的處理（", f.idB+".md", "內容含其他專案的正式識別")
	memoryAccess(t, exitOK, "--limit", "project:"+f.idB+"=isolated")
	out = munin(t, exitOK, "memory-import")
	wantContains(t, out, "可能相關的既有內容：連線逾時的處理（decisions）", "修正以前查不到也不更新：history\n")
	wantLacks(t, strings.ToLower(out), f.idB)

	out = munin(t, exitOK, "memory-search", "--deep", "--budget", "9999", "主題")
	wantContains(t, out, "一般主題")
	wantLacks(t, strings.ToLower(out), f.idB, "account:x", " 的主題")
	wantContains(t, munin(t, exitOK, "memory-search", "--deep", "--budget", "9999", "Claude"), "Claude Code 對話 2026-02-01")
}

// 合併過的索引含隔離專案的對話時，調整範圍的錯誤不說出它的識別。
func TestScopeErrorsKeepIsolatedProjectsOut(t *testing.T) {
	f := newImport(t)
	sessions := f.path("sessions")
	claudeChat(t, sessions, 1, f.home, said{"user", "2026-02-01", "甲"})
	claudeChat(t, sessions, 2, f.b, said{"user", "2026-02-01", "乙"})
	allow(t, "claude-sessions", sessions)
	munin(t, exitOK, "memory-import")
	one, two := chatItem("claude", conversation(1)), chatItem("claude", conversation(2))
	path := filepath.Join(f.library, "history", "2026-02.md")
	write(t, path, strings.NewReplacer(`"sources":["`+one+`"]`, `"sources":["`+one+`","`+two+`"]`).Replace(readFile(t, path)))
	args := []string{"memory-import-apply", "--project", f.idA, "--item", one, "--scope", "domain:web", "--confirm"}
	wantContains(t, munin(t, exitUsage, args...), "這筆索引還包含其他對話", f.idB)
	memoryAccess(t, exitOK, "--limit", "project:"+f.idB+"=isolated")
	wantLacks(t, munin(t, exitFailed, args...), f.idB)
}
