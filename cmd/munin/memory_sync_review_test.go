package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"milktea-munin/memory"
)

func put(t *testing.T, d device, files map[string]string) {
	t.Helper()
	for name, text := range files {
		write(t, filepath.Join(d.library, filepath.FromSlash(name)), text)
	}
}

// ownGit 以使用者自己的 Git 提交記憶庫目前的全部內容。
func ownGit(t *testing.T, d device) {
	t.Helper()
	if !memory.HasRepository(d.library) {
		d.git(t, "init", "-q")
	}
	d.git(t, "add", "-f", ".")
	d.git(t, "commit", "-qm", "使用者自己的提交")
}

const isolatedProject = "p-00000000000000aa"

func scopedEntry(id, body string) string {
	return strings.Replace(entryText(id, "decision", "隔離標題", body, active), `["global"]`, `["project:`+isolatedProject+`"]`, 1)
}

// 既有提交與目前內容用同一個判定：不能明確判定為可同步的，不論由誰加入都不推送。
func TestExistingCommitsPassTheSameCheck(t *testing.T) {
	for name, text := range map[string]string{
		"decisions/broken.md":                     "## 隔離標題\n<!-- munin {\"id\":\"m-bad1\",\"scope\":[\"project:" + isolatedProject + "\"] -->\nSYNTHETIC\n",
		"decisions/title.md":                      "# 隔離標題\n<!-- munin {\"id\":\"m-bad1\",\"scope\":[\"project:" + isolatedProject + "\"] -->\nSYNTHETIC\n",
		"decisions/misplaced.md":                  "# 隔離標題\n\n<!--Munin {\"id\":\"m-0003\",\"scope\":[\"project:" + isolatedProject + "\"]} -->\nSYNTHETIC\n",
		"decisions/nested.md":                     entryText("m-0004", "decision", "一般", "正文\n\n### 隔離標題\n<!-- munin {\"id\":\"m-0005\"} -->\nSYNTHETIC", active),
		"decisions/marks.md":                      "# 筆記\n<<<<<<< HEAD\nSYNTHETIC\n=======\n乙\n>>>>>>> x\n",
		"topics/kind.md":                          entryText("m-0001", "ruel", "種類不明", "SYNTHETIC", active),
		"decisions/isolated.md":                   scopedEntry("m-0002", "SYNTHETIC"),
		"environment/machines/d-1/inventory.json": `{"x":"SYNTHETIC"}`,
		"notes.txt":                               "SYNTHETIC",
		"keeper.json":                             `{"note":"SYNTHETIC"}`,
	} {
		t.Run(name, func(t *testing.T) {
			d, remote := newDevice(t, "agents-memory"), bareRemote(t)
			memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=isolated")
			put(t, d, map[string]string{name: text})
			ownGit(t, d)
			// 無法確定身分的四種還在工作檔時，整個同步先停止，而且不說出隔離專案的檔案；移走工作檔後只剩提交裡的版本，照原本的判定不推送。
			// nested.md 的文字沒有寫出隔離的專案，所以說明會指出它的位置，但不引用標題。
			unsure := slices.Contains([]string{"decisions/broken.md", "decisions/title.md", "decisions/misplaced.md", "decisions/nested.md"}, name)
			if unsure {
				stopped := syncNow(t, exitFailed, "--remote", remote, "--confirm")
				if wantContains(t, stopped, stoppedUnsure); name == "decisions/nested.md" {
					wantContains(t, stopped, "decisions/nested.md 第 1 行起的段落")
				} else {
					wantContains(t, stopped, "另有 1 處在授權受限的內容中，不列出位置")
					wantMissing(t, stopped, name)
				}
				wantMissing(t, stopped, "隔離標題")
				remove(t, d, name)
			}
			out := syncNow(t, exitNeedsConfirm, "--remote", remote, "--confirm")
			wantContains(t, out, "遠端：尚未同步", "--clean-history")
			wantMissing(t, out, "已同步", "隔離標題")
			if refs := gitIn(t, remote, "for-each-ref"); refs != "" {
				t.Fatalf("不應推送：%s", refs)
			}
			wantContains(t, syncNow(t, exitOK, "--clean-history", "--confirm"), "遠端：已同步")
			wantMissing(t, published(t, remote), "SYNTHETIC")
			if !unsure {
				wantContains(t, d.read(t, name), "SYNTHETIC")
			}
		})
	}
}

// 註解損壞時仍以其中的專案識別核對授權，隔離的專案不列出檔名。工作檔有這種註解時整個同步停止，說明中同樣只列數量。
func TestDamagedAnnotationsKeepTheirRestriction(t *testing.T) {
	d := newDevice(t, "agents-memory")
	memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=isolated")
	put(t, d, map[string]string{"decisions/old.md": "# 標題\n" + strings.TrimPrefix(scopedEntry("m-0006", "SYNTHETIC"), "## 隔離標題\n")})
	out := syncNow(t, exitFailed)
	wantContains(t, out, stoppedUnsure, "另有 1 處在授權受限的內容中，不列出位置")
	wantMissing(t, out, "old.md")
	wantMissing(t, gitText(d.library, "log", "--all", "--name-only"), "old.md") // 同步停止，還沒有任何提交
}

// 其他設備收窄同步內容後，這台尚未送出的內容以合併後的最新設定重新核對。
func TestPushUsesTheMergedSettings(t *testing.T) {
	shared := func(more string) map[string]string {
		return map[string]string{"settings.json": `{"preferences":{"history_import":"full",` + more + `}}`}
	}
	a, b, remote := twoDevices(t, func(a device) { put(t, a, shared(`"sync_content":"with-history"`)) })
	b.use(t)
	put(t, b, map[string]string{"history/full.md": entryText("m-0001", "history", "合成對話", "SYNTHETIC", active+`,"filtered":true`)})
	a.use(t)
	put(t, a, shared(`"sync_content":"standard"`))
	syncNow(t, exitOK)
	b.use(t)
	out := syncNow(t, exitNeedsConfirm)
	wantContains(t, out, "遠端：尚未同步", "history/full.md（不在目前選擇的同步內容內）")
	wantMissing(t, published(t, remote), "SYNTHETIC")
	wantContains(t, syncNow(t, exitOK, "--clean-history", "--confirm"), "遠端：已同步")
	wantMissing(t, published(t, remote), "SYNTHETIC")
	wantContains(t, b.read(t, "history/full.md"), "SYNTHETIC")

	// 改為手動時，這次自動同步取得設定後就不再推送。
	put(t, b, map[string]string{"topics/b.md": "# UNSENT\n"})
	a.use(t)
	put(t, a, shared(`"sync_content":"standard","sync_timing":"manual"`))
	syncNow(t, exitOK)
	b.use(t)
	wantContains(t, syncNow(t, exitOK, "--event", "end"), "遠端：尚未同步", "沒有推送")
	wantMissing(t, published(t, remote), "UNSENT")
	wantContains(t, syncNow(t, exitOK), "遠端：已同步")
}

func TestUnreadablePrivateContentStopsTheSync(t *testing.T) {
	d, remote := newDevice(t, "agents-memory"), bareRemote(t)
	put(t, d, map[string]string{"private/RULES.md": entryText("m-priv0001", "rule", "私事", "合成。", active),
		"decisions/derived.md": entryText("m-0001", "decision", "衍生", "SYNTHETIC 見 m-priv0001", active)})
	private := filepath.Join(d.library, "private")
	if err := os.Chmod(private, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(private, 0o700) })
	if _, err := os.ReadDir(private); err == nil {
		t.Skip("目前帳號不受目錄權限限制")
	}
	out := syncNow(t, exitFailed, "--remote", remote, "--confirm")
	wantContains(t, out, "無法讀取本機限定的內容", "本機 Git：未完成")
	if refs := gitIn(t, remote, "for-each-ref"); refs != "" {
		t.Errorf("不應推送：%s", refs)
	}
}

// 本機限定的註解損壞時讀不出識別，同樣不能確認其他檔案是否衍生自它。
func TestDamagedPrivateAnnotationStopsTheSync(t *testing.T) {
	d, remote := newDevice(t, "agents-memory"), bareRemote(t)
	put(t, d, map[string]string{"private/RULES.md": "# 私事\n<!-- munin {\"id\":\"m-priv0001\"} -->\n合成。\n",
		"decisions/derived.md": entryText("m-0001", "decision", "衍生", "SYNTHETIC 見 m-priv0001", active)})
	wantContains(t, syncNow(t, exitFailed, "--remote", remote, "--confirm"), stoppedUnsure, "private/RULES.md 第 1 行起的段落（註解不在二級標題的下一行）")
	if refs := gitIn(t, remote, "for-each-ref"); refs != "" {
		t.Errorf("不應推送：%s", refs)
	}
}

// 概覽改為本機限定後，先前寫在可同步位置的每日摘要也是衍生內容。引用與複製同樣不送出。
func TestContentDerivedFromPrivateStays(t *testing.T) {
	d, remote := newDevice(t, "agents-memory"), bareRemote(t)
	repo := newRepo(t, filepath.Join(d.home, "app"), "甲", "")
	id := idIn(t, munin(t, exitOK, "project-update", "--dir", repo, "--name", "Synthetic", "--progress", "SYNTHETIC_PROGRESS"))
	put(t, d, map[string]string{"private/project-overviews/" + id + ".md": d.read(t, "project-overviews/"+id+".md"),
		"private/topics/note.md": "# 私人筆記\nSYNTHETIC_NOTE\n",
		"private/data.txt":       "x",
		"decisions/path.md":      "# 決策\nSYNTHETIC_PATH 見 private\\topics\\note.md\n",
		"decisions/other.md":     "# 決策\nSYNTHETIC_OTHER 見 private/data.txt\n"})
	if err := os.Remove(filepath.Join(d.library, "project-overviews", id+".md")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(d.library, "topics"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(d.library, "private", "topics", "note.md"), filepath.Join(d.library, "topics", "note.md")); err != nil {
		t.Skip("無法建立硬連結")
	}
	out := connectRemote(t, remote)
	wantContains(t, out, "未納入同步：daily/", "未納入同步：topics/note.md", "未納入同步：decisions/path.md", "未納入同步：decisions/other.md")
	wantMissing(t, published(t, remote), "SYNTHETIC")
}

// 同步範圍作用於整個記憶庫，專案層的值不採用，也不會被送出。
func TestProjectPreferenceCannotWidenTheSync(t *testing.T) {
	d, remote := newDevice(t, "agents-memory"), bareRemote(t)
	put(t, d, map[string]string{"daily/2026-01-05.md": entryText("m-0001", "daily", "2026-01-05", "- SYNTHETIC", active),
		"settings.json": `{"preferences":{"sync_content":"memory-only"},"project_preferences":{"` + isolatedProject + `":{"sync_content":"standard"}}}`})
	syncNow(t, exitOK, "--remote", remote, "--confirm", "--project", isolatedProject)
	wantMissing(t, published(t, remote), "SYNTHETIC")
}

func TestHistoryNeedsRecognizableEvidence(t *testing.T) {
	index := entryText("m-0001", "history", "合成對話", "INDEXED", active)
	filtered := entryText("m-0002", "history", "合成全文", "FILTERED", active+`,"filtered":true`)
	raw := map[string]string{
		"history/index.md": index, "history/full.md": filtered,
		"history/chat.md":   "## user: RAW_ONE\n## assistant: RAW_TWO\n",
		"history/title.md":  "# RAW_THREE\n\n" + index,
		"history/plain.md":  "RAW_FOUR\n",
		"topics/history.md": strings.Replace(filtered, "FILTERED", "RAW_FIVE", 1), // 放在其他目錄也是歷史
	}
	for _, c := range []struct {
		content, history string
		has              []string
		not              []string
	}{
		{"standard", "index", []string{"INDEXED"}, []string{"FILTERED", "RAW_FIVE"}},
		{"with-history", "off", []string{"INDEXED"}, []string{"FILTERED", "RAW_FIVE"}},
		{"with-history", "full", []string{"INDEXED", "FILTERED", "RAW_FIVE"}, nil},
		{"memory-only", "full", nil, []string{"INDEXED", "FILTERED", "RAW_FIVE"}},
	} {
		t.Run(c.content+" "+c.history, func(t *testing.T) {
			d, remote := newDevice(t, "agents-memory"), bareRemote(t)
			put(t, d, raw)
			put(t, d, map[string]string{"settings.json": `{"preferences":{"sync_content":"` + c.content + `","history_import":"` + c.history + `"}}`})
			connectRemote(t, remote)
			all := published(t, remote)
			wantContains(t, all, c.has...)
			wantMissing(t, all, append(c.not, "RAW_ONE", "RAW_TWO", "RAW_THREE", "RAW_FOUR")...)
		})
	}
}

// 可攜設定與需求解碼後逐欄檢查，不認得的欄位、機器資料與憑證都不送出。
func TestPortableFilesAreCheckedAfterDecoding(t *testing.T) {
	requirement := func(value string) string {
		return "version: 1\nitems:\n  - id: user:demo\n    name: demo\n    kind: cli\n    purpose: 合成\n    source: " + value + "\n    category: required\n    environments: [linux]\n"
	}
	const requirements = "environment/common/requirements.yaml"
	for _, c := range []struct{ name, text string }{
		{"settings.json", `{"preferences":{},"device_id":"SYNTHETIC"}`},
		{"settings.json", `{"preferences":{"last_run":"SYNTHETIC"}}`},
		{"settings.json", `{"preferences":{"notify_mode":"SYNTHETIC"}}`},
		{"settings.json", `{"preferences":{},"sync_conflicts":{"pass\u0077ord":"SYNTHETIC"}}`},
		{"keeper.json", `{"manager":"d-0123456789abcdef","pass\u0077ord":"SYNTHETIC"}`},
		{"keeper.json", `{"manager":"SYNTHETIC","manager":"d-0123456789abcdef"}`},
		{"keeper-devices/d-0123456789abcdef.json", `{"enabled":true,"frequency":"low","agent_path":"SYNTHETIC"}`},
		{requirements, requirement(`'D:\Machines\SYNTHETIC\demo.exe'`)},
		{requirements, requirement(`"\x44:\\Machines\\SYNTHETIC"`)},
		{requirements, requirement("demo") + "    host: SYNTHETIC\n"},
		{requirements, requirement("demo") + "---\nhost: SYNTHETIC\n"},
	} {
		t.Run(c.text, func(t *testing.T) {
			d, remote := newDevice(t, "agents-memory"), bareRemote(t)
			put(t, d, map[string]string{c.name: c.text})
			wantContains(t, connectRemote(t, remote), "未納入同步："+c.name)
			wantMissing(t, published(t, remote), "SYNTHETIC")
		})
	}
	d, remote := newDevice(t, "agents-memory"), bareRemote(t)
	put(t, d, map[string]string{requirements: "# 本人說明\n" + requirement("demo"), "keeper.json": `{"manager":"d-0123456789abcdef"}`,
		"keeper-devices/d-0123456789abcdef.json": `{"enabled":true,"frequency":"low"}`, "settings.json": `{"preferences":{"notify_mode":"quiet"}}`})
	wantMissing(t, connectRemote(t, remote), "未納入")
}

// 一個名稱對應多個位址時不算確認過，任何位址都不會收到內容。
func TestRemoteWithSeveralAddressesIsNeverConfirmed(t *testing.T) {
	d, one, two := newDevice(t, "agents-memory"), bareRemote(t), bareRemote(t)
	syncNow(t, exitOK)
	d.git(t, "remote", "add", "origin", one)
	wantContains(t, syncNow(t, exitNeedsConfirm, "--remote", "origin"), one, `--remote "`+one+`" --confirm`) // 確認前要看得到實際位址
	d.git(t, "remote", "set-url", "--add", "origin", two)
	wantContains(t, syncNow(t, exitNeedsConfirm, "--remote", "origin", "--confirm"), "多個位址", one, two)
	for _, remote := range []string{one, two} {
		if refs := gitIn(t, remote, "for-each-ref"); refs != "" {
			t.Errorf("不應推送：%s", refs)
		}
	}
	wantContains(t, connectRemote(t, one), "遠端：已同步") // 指定位址會取代全部
	if refs := gitIn(t, two, "for-each-ref"); refs != "" {
		t.Errorf("不應推送：%s", refs)
	}
}

// 使用者暫存但尚未提交的內容不屬於 Munin。
func TestStagedWorkOfTheOwnerIsKept(t *testing.T) {
	a, b, _ := twoDevices(t, nil)
	b.use(t)
	put(t, b, map[string]string{"staged.txt": "第一版\n", "topics/note.md": "# 暫存\n"})
	b.git(t, "add", "staged.txt", "topics/note.md")
	put(t, b, map[string]string{"staged.txt": "第二版\n", "topics/note.md": "# 工作檔\n", "USER.md": "# 使用者\n已修改\n"})
	a.use(t)
	put(t, a, map[string]string{"topics/a.md": "# 甲\n"})
	syncNow(t, exitOK)
	b.use(t)
	wantContains(t, syncNow(t, exitOK), "遠端：已同步")
	if got := b.git(t, "show", ":staged.txt") + b.git(t, "show", ":topics/note.md"); got != "第一版\n# 暫存\n" {
		t.Errorf("暫存內容改變：%q", got)
	}
	wantContains(t, b.git(t, "status", "--porcelain"), "AM staged.txt")
	wantMissing(t, b.git(t, "status", "--porcelain"), "USER.md", "topics/a.md")
}

func TestRepeatedFieldConflictKeepsEveryVersion(t *testing.T) {
	mode := func(value string) string { return `{"preferences":{"notify_mode":"` + value + `"}}` }
	a, b, _ := twoDevices(t, func(a device) { put(t, a, map[string]string{"settings.json": mode("important")}) })
	change := func(d device, from, to string) {
		text := d.read(t, "settings.json")
		put(t, d, map[string]string{"settings.json": strings.Replace(text, `"notify_mode": "`+from, `"notify_mode": "`+to, 1)})
	}
	put(t, a, map[string]string{"settings.json": mode("quiet")})
	put(t, b, map[string]string{"settings.json": mode("instant")})
	for _, d := range []device{a, b, a} {
		d.use(t)
		syncNow(t, exitOK)
	}
	change(a, "quiet", "instant")
	change(b, "quiet", "important")
	for _, d := range []device{a, b, a} {
		d.use(t)
		syncNow(t, exitOK)
	}
	text := a.read(t, "settings.json")
	wantContains(t, text, `"notify_mode": "instant"`, `"preferences.notify_mode": "instant"`, `"important"`)
}

// 隔離之後，刪除或取代原有內容同樣是處理該範圍，不由其他情境傳出。
func TestIsolatedContentIsNotDeletedElsewhere(t *testing.T) {
	d, remote := newDevice(t, "agents-memory"), bareRemote(t)
	put(t, d, map[string]string{"decisions/one.md": scopedEntry("m-0001", "SYNTHETIC"), "decisions/two.md": scopedEntry("m-0002", "SYNTHETIC")})
	connectRemote(t, remote)
	before := strings.TrimSpace(gitIn(t, remote, "rev-parse", "main"))
	memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=isolated")
	if err := os.Remove(filepath.Join(d.library, "decisions", "one.md")); err != nil {
		t.Fatal(err)
	}
	put(t, d, map[string]string{"decisions/two.md": "# 空白\n"})
	out := syncNow(t, exitOK, "--project", "none")
	wantContains(t, out, "2 個檔案受授權限制")
	if after := strings.TrimSpace(gitIn(t, remote, "rev-parse", "main")); after != before {
		t.Error("不應傳出隔離內容的變更")
	}
	d.git(t, "rm", "-q", "--cached", "decisions/one.md") // 使用者自己提交的刪除也不代為推送
	d.git(t, "commit", "-qm", "刪除")
	wantContains(t, syncNow(t, exitNeedsConfirm, "--project", "none"), "授權受限的內容")
}

// 自動同步沒有對象可說明，提醒保留到使用者實際看到為止。
func TestAutomaticSyncKeepsTheRemainingCopiesReminder(t *testing.T) {
	d, remote := newDevice(t, "agents-memory"), bareRemote(t)
	remember(t, exitOK, preference("改為限定", "合成內容。")...)
	connectRemote(t, remote)
	put(t, d, map[string]string{"private/PREFERENCES.md": d.read(t, "PREFERENCES.md"), "PREFERENCES.md": "# 長期偏好\n"})
	munin(t, exitOK, "memory-read")
	syncNow(t, exitOK, "--event", "schedule")
	const reminder = "仍可能保有副本"
	munin(t, exitOK, "memory-read")
	remember(t, exitOK, "--basis", "requested", "--kind", "rule", "--scope", "global", "--title", "其他", "--body", "其他內容。")
	wantContains(t, munin(t, exitOK, "notices"), reminder)
	wantContains(t, settings(t, exitOK), reminder)
	wantContains(t, syncNow(t, exitOK), reminder)
	wantMissing(t, syncNow(t, exitOK), reminder)
	wantMissing(t, settings(t, exitOK), reminder)
}

// 任何連線都先核對遠端是否確認過，包含排程的預檢。
func TestKeeperCheckDoesNotContactUnconfirmedRemotes(t *testing.T) {
	d, remote := newDevice(t, "agents-memory"), bareRemote(t)
	connectRemote(t, remote)
	marker := filepath.Join(t.TempDir(), "contacted")
	script := filepath.Join(t.TempDir(), "ssh")
	write(t, script, "#!/bin/sh\necho x > '"+marker+"'\nexit 1\n")
	if err := os.Chmod(script, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_SSH_COMMAND", script)
	d.git(t, "remote", "set-url", "origin", "git@example.invalid:x.git")
	if _, err := keeperJobs["git-sync"].Check(context.Background()); err != nil {
		t.Errorf("未確認不是連線失敗：%v", err)
	}
	if outcome, err := keeperJobs["git-sync"].Run(context.Background()); err != nil || outcome.Decisions != 1 {
		t.Errorf("應回報待決：%+v %v", outcome, err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("確認前不應連線")
	}
}

// 唯讀命令不提交也不推送，回報只說實際發生的事。
func TestReadingNeverCommitsAndReportsAreExact(t *testing.T) {
	d, remote := newDevice(t, "agents-memory"), bareRemote(t)
	connectRemote(t, remote)
	put(t, d, map[string]string{"RULES.md": "# 規則\n手動修改\n"})
	before := commits(t, d)
	for _, name := range []string{"memory-read", "memory-pending", "memory-policy"} {
		wantMissing(t, munin(t, exitOK, name), "已提交", "同步：")
	}
	if commits(t, d) != before {
		t.Fatal("唯讀命令不應提交")
	}
	if err := os.Rename(remote, remote+"-offline"); err != nil {
		t.Fatal(err)
	}
	syncNow(t, exitFailed)
	if err := os.Rename(remote+"-offline", remote); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(d.home, ".munin", "sync.json")); err != nil { // 不等待重試間隔
		t.Fatal(err)
	}
	out := remember(t, exitOK, preference("私密", "只留本機。", "--private")...)
	wantContains(t, out, "先前尚未送出的內容已同步")
	wantMissing(t, out, "已提交")
}

// 開始讀取時仍取得其他設備的內容。這台有尚未送出的提交時不合併，並說明原因。
func TestReadingReceivesOtherDevicesWithoutCommitting(t *testing.T) {
	a, b, _ := twoDevices(t, nil)
	a.use(t)
	put(t, a, map[string]string{"RULES.md": "# 規則\n甲的規則\n"})
	syncNow(t, exitOK)
	b.use(t)
	put(t, b, map[string]string{"USER.md": "# 使用者\n尚未提交\n"})
	wantContains(t, munin(t, exitOK, "memory-read"), "甲的規則", "尚未提交")
	wantContains(t, b.git(t, "status", "--porcelain"), "USER.md")

	ownGit(t, b)
	a.use(t)
	put(t, a, map[string]string{"RULES.md": "# 規則\n甲的新規則\n"})
	syncNow(t, exitOK)
	b.use(t)
	before := commits(t, b)
	munin(t, exitOK, "memory-read")
	if commits(t, b) != before {
		t.Error("讀取不應建立合併提交")
	}
	wantContains(t, munin(t, exitOK, "notices"), "尚未合併")
	syncNow(t, exitOK)
	wantContains(t, b.read(t, "RULES.md"), "甲的新規則")
	wantMissing(t, munin(t, exitOK, "notices"), "尚未合併")
}

// 遠端把檔案換成連結時沒有可寫入的正文，這台的內容維持原狀。
func TestIncomingLinkDoesNotEmptyTheFile(t *testing.T) {
	_, b, remote := twoDevices(t, func(a device) { put(t, a, map[string]string{"topics/note.md": "# 筆記\n原文\n"}) })
	clone := filepath.Join(t.TempDir(), "other")
	gitIn(t, filepath.Dir(clone), "clone", "-q", remote, clone)
	note := filepath.Join(clone, "topics", "note.md")
	if err := os.Remove(note); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../USER.md", note); err != nil {
		t.Skip("無法建立符號連結")
	}
	gitIn(t, clone, "add", ".")
	gitIn(t, clone, "commit", "-qm", "換成連結")
	gitIn(t, clone, "push", "-q", "origin", "HEAD:main")
	b.use(t)
	syncNow(t, exitOK)
	wantContains(t, b.read(t, "topics/note.md"), "原文")
}

// 推送會連同使用者自己的提交訊息一起送出。
func TestCommitMessagesAreCheckedBeforePush(t *testing.T) {
	d, remote := newDevice(t, "agents-memory"), bareRemote(t)
	d.git(t, "init", "-q")
	d.git(t, "add", "RULES.md")
	d.git(t, "commit", "-qm", "搬自 "+d.home+"/SYNTHETIC")
	wantContains(t, syncNow(t, exitNeedsConfirm, "--remote", remote, "--confirm"), "提交訊息（含這台電腦")
	syncNow(t, exitOK, "--clean-history", "--confirm")
	wantMissing(t, published(t, remote), "SYNTHETIC")
}

func link(t *testing.T, d device, from, to string) {
	t.Helper()
	to = filepath.Join(d.library, filepath.FromSlash(to))
	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(d.library, filepath.FromSlash(from)), to); err != nil {
		t.Skip("無法建立硬連結")
	}
}

func remove(t *testing.T, d device, name string) {
	t.Helper()
	if err := os.Remove(filepath.Join(d.library, filepath.FromSlash(name))); err != nil {
		t.Fatal(err)
	}
}

// 本機限定以檔案本身與內容辨識，不只看手寫正文：只有標題、不是 Markdown、條目正文與可攜檔案都算。
func TestPrivateFilesAreRecognizedByIdentityAndContent(t *testing.T) {
	d, remote := newDevice(t, "agents-memory"), bareRemote(t)
	put(t, d, map[string]string{
		"private/title.md": "## SYNTHETIC_TITLE\n", "private/plain.txt": "SYNTHETIC_PLAIN\n",
		"private/entry.md":      entryText("m-priv0002", "decision", "私事", "SYNTHETIC_ENTRY", active),
		"private/settings.json": `{"preferences":{"notify_mode":"quiet"}}`,
		"topics/copied.md":      "# 摘錄\nSYNTHETIC_ENTRY\n",
		"topics/text.md":        "# 摘錄\r\nSYNTHETIC_PLAIN\r\n",
		"private/RULES.md":      "# 共同規則\n", // 預設標題不是本機限定的內容
	})
	link(t, d, "private/title.md", "topics/title.md")
	link(t, d, "private/plain.txt", "topics/plain.md")
	link(t, d, "private/settings.json", "settings.json")
	out := connectRemote(t, remote)
	for _, name := range []string{"topics/title.md", "topics/plain.md", "topics/copied.md", "topics/text.md", "settings.json"} {
		wantContains(t, out, "未納入同步："+name)
	}
	wantMissing(t, out, "未納入同步：RULES.md")
	wantMissing(t, published(t, remote), "SYNTHETIC", "notify_mode")
}

// 歷史需要真正的來源，完整內容另依該筆所屬專案的有效設定。
func TestHistoryFollowsItsSourceAndProject(t *testing.T) {
	const other = "p-00000000000000bb"
	full := func(id, project, body string) string {
		return strings.Replace(entryText(id, "history", "合成 "+id, body, active+`,"filtered":true`), `["global"]`, `["project:`+project+`"]`, 1)
	}
	source := func(value string) string {
		return strings.Replace(entryText("m-0001", "history", "合成", "NO_SOURCE", active), `["user:2026-01-05"]`, value, 1)
	}
	d, remote := newDevice(t, "agents-memory"), bareRemote(t)
	put(t, d, map[string]string{
		"history/empty.md": source(`[""]`), "history/kind.md": source(`["user:"]`), "history/mixed.md": source(`["user:2026-01-05"," "]`),
		"history/self.md": source(`["sync:conflict"]`), // 同步自己加上的來源不是證據
		"history/off.md":  full("m-0002", isolatedProject, "PROJECT_OFF"),
		"history/on.md":   full("m-0003", other, "PROJECT_ON"),
		"settings.json":   `{"preferences":{"sync_content":"with-history","history_import":"full"},"project_preferences":{"` + isolatedProject + `":{"history_import":"off"}}}`,
	})
	connectRemote(t, remote)
	all := published(t, remote)
	wantContains(t, all, "PROJECT_ON")
	wantMissing(t, all, "NO_SOURCE", "PROJECT_OFF")
}

// sync_conflicts 由同步產生，仍以格式擁有者的規則逐項檢查。
func TestConflictRecordsAreCheckedLikeTheFieldsTheyReplace(t *testing.T) {
	const requirements = "environment/common/requirements.yaml"
	item := "version: 1\nitems:\n  - id: user:demo.x\n    name: demo\n    kind: cli\n    purpose: 合成\n    source: demo\n    category: required\n    environments: [linux]\n"
	settings := func(conflicts string) string {
		return `{"preferences":{"notify_mode":"important"},"sync_conflicts":{` + conflicts + `}}`
	}
	for _, c := range []struct {
		name, text string
		held       bool
	}{
		{"settings.json", settings(`"device_id":"SYNTHETIC"`), true},
		{"settings.json", settings(`"device_id":"（已刪除）"`), true},
		{"settings.json", settings(`"state":{"host":"SYNTHETIC"}`), true},
		{"settings.json", settings(`"preferences.last_run":"SYNTHETIC"`), true},
		{"settings.json", settings(`"preferences.notify_mode":"SYNTHETIC"`), true},
		{"settings.json", settings(`"preferences.notify_mode":{"host":"SYNTHETIC"}`), true},
		{"settings.json", settings(`"preferences.notify_mode (2)":"SYNTHETIC"`), true},
		{"keeper.json", `{"manager":"d-0123456789abcdef","sync_conflicts":{"manager":"SYNTHETIC"}}`, true},
		{requirements, item + "sync_conflicts:\n  user:demo.x.host: SYNTHETIC\n", true},
		{requirements, item + "sync_conflicts:\n  user:other.purpose: SYNTHETIC\n", true},
		{"settings.json", settings(`"":"SYNTHETIC"`), true},
		{"settings.json", settings(`"SYNTHETIC.":"（已刪除）"`), true},
		{requirements, item + "sync_conflicts:\n  user:demo.x: SYNTHETIC\n", true},
		{"settings.json", settings(`"":"（已刪除）"`), false},
		{"settings.json", settings(`"preferences.notify_mode":"quiet","preferences.notify_mode (2)":"instant"`), false},
		{"settings.json", settings(`"preferences.notify_mode":"（已刪除）"`), false},
		{"keeper.json", `{"manager":"d-0123456789abcdef","sync_conflicts":{"manager":"d-0123456789abcdee"}}`, false},
		{requirements, item + "sync_conflicts:\n  user:demo.x.purpose: 另一個用途\n  user:demo.x: （已刪除）\n", false},
	} {
		t.Run(c.text, func(t *testing.T) {
			d, remote := newDevice(t, "agents-memory"), bareRemote(t)
			put(t, d, map[string]string{c.name: c.text})
			out := connectRemote(t, remote)
			if c.held {
				wantContains(t, out, "未納入同步："+c.name)
			} else {
				wantMissing(t, out, "未納入")
			}
			wantMissing(t, published(t, remote), "SYNTHETIC", "device_id")
		})
	}
}

// 一方清掉整組待決紀錄、另一方又新增一項時，紀錄本身不會變成一項衝突。
func TestResolvedConflictRecordsStayValid(t *testing.T) {
	text := func(mode, density, conflicts string) string {
		return `{"preferences":{"notify_mode":"` + mode + `","write_density":"` + density + `"}` + conflicts + `}`
	}
	record := `,"sync_conflicts":{"preferences.notify_mode":"instant"}`
	got, _ := meet(t, "settings.json", text("quiet", "full", record), text("quiet", "full", ""),
		text("quiet", "full", `,"sync_conflicts":{"preferences.notify_mode":"instant","preferences.write_density":"minimal"}`))
	wantContains(t, got, `"preferences.write_density": "minimal"`)
	wantMissing(t, got, "已刪除", `"preferences.notify_mode"`)
}

// 確認的是 Git 改寫後實際連線的位址。名稱與改寫前的位址都不算確認過。
func TestConfirmationCoversTheActualAddress(t *testing.T) {
	d, shown, actual := newDevice(t, "agents-memory"), bareRemote(t), bareRemote(t)
	empty := func(remotes ...string) {
		t.Helper()
		for _, remote := range remotes {
			if refs := gitIn(t, remote, "for-each-ref"); refs != "" {
				t.Errorf("不應推送：%s", refs)
			}
		}
	}
	syncNow(t, exitOK)
	const ssh = "ssh://git@example.invalid/x.git"
	wantContains(t, syncNow(t, exitNeedsConfirm, "--remote", ssh), `--remote "`+ssh+`" --confirm`) // 帳號是位址的一部分
	d.git(t, "config", "url."+actual+".insteadOf", shown)
	command := `--remote "` + actual + `" --confirm`
	wantContains(t, syncNow(t, exitNeedsConfirm, "--remote", shown), actual, command)
	wantContains(t, syncNow(t, exitNeedsConfirm, "--remote", shown, "--confirm"), actual, command)
	d.git(t, "remote", "add", "origin", shown)
	wantContains(t, syncNow(t, exitNeedsConfirm, "--remote", "origin", "--confirm"), command)
	wantContains(t, syncNow(t, exitNeedsConfirm), command)
	empty(shown, actual)

	d.git(t, "config", "--unset", "url."+actual+".insteadOf")
	d.git(t, "config", "url."+actual+".pushInsteadOf", shown) // 只改寫推送
	wantContains(t, syncNow(t, exitNeedsConfirm, "--remote", shown, "--confirm"), "多個位址", shown, actual)
	empty(shown, actual)

	connectRemote(t, actual)
	empty(shown)
	d.git(t, "config", "url."+shown+".insteadOf", actual) // 確認後才改寫，須重新確認
	put(t, d, map[string]string{"topics/new.md": "# 新內容\n"})
	wantContains(t, syncNow(t, exitNeedsConfirm), "尚未確認", shown)
	empty(shown)
}

// 接收與送出用同一個判定：受限的變更不寫入，取得授權後才以原本的共同版本補上。
func TestIncomingChangesNeedTheSameAuthorization(t *testing.T) {
	for _, receive := range [][]string{{"memory-sync", "--project", "none"}, {"memory-read", "--project", "none"}} {
		t.Run(receive[0], func(t *testing.T) {
			a, b, remote := twoDevices(t, func(a device) {
				put(t, a, map[string]string{"decisions/gone.md": scopedEntry("m-0001", "保留甲"), "decisions/edited.md": scopedEntry("m-0002", "原文"), "topics/open.md": "# 一般\n"})
			})
			b.use(t)
			memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=isolated")
			a.use(t)
			remove(t, a, "decisions/gone.md")
			put(t, a, map[string]string{"decisions/edited.md": scopedEntry("m-0002", "甲的修改"), "decisions/added.md": scopedEntry("m-0003", "甲的新增"), "topics/open.md": "# 一般\n甲的補充\n"})
			syncNow(t, exitOK)
			head := gitIn(t, remote, "rev-parse", "main")

			b.use(t)
			for range 2 { // 重做也不會把這台的舊版本當成修改送出
				if out := munin(t, exitOK, receive...); receive[0] == "memory-sync" {
					wantContains(t, out, "3 個檔案受授權限制") // 同一個檔案只算一次
				}
				out := syncNow(t, exitOK, "--project", "none")
				wantContains(t, out, "3 個檔案受授權限制")
				wantMissing(t, out, "gone.md", "edited.md", "added.md")
				wantContains(t, b.read(t, "decisions/gone.md"), "保留甲")
				wantContains(t, b.read(t, "decisions/edited.md"), "原文")
				wantContains(t, b.read(t, "topics/open.md"), "甲的補充")
				if _, err := os.Stat(filepath.Join(b.library, "decisions", "added.md")); err == nil {
					t.Error("受限的新內容不應寫入")
				}
			}
			put(t, b, map[string]string{"topics/b.md": "# 乙的新檔\n"}) // 之後的提交仍記得尚未套用的變更
			syncNow(t, exitOK, "--project", "none")
			wantMissing(t, gitIn(t, remote, "diff", "--name-only", strings.TrimSpace(head), "main"), "decisions/")

			memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=read-write", "--confirm")
			if needed, err := keeperJobs["git-sync"].Check(context.Background()); err != nil || !needed {
				t.Errorf("取得授權後應補上：%v %v", needed, err)
			}
			wantMissing(t, syncNow(t, exitOK), "受授權限制")
			wantContains(t, b.read(t, "decisions/edited.md"), "甲的修改")
			wantContains(t, b.read(t, "decisions/added.md"), "甲的新增")
			if _, err := os.Stat(filepath.Join(b.library, "decisions", "gone.md")); err == nil {
				t.Error("取得授權後應套用刪除")
			}
			wantMissing(t, gitIn(t, remote, "diff", "--name-only", strings.TrimSpace(head), "main"), "decisions/")
			wantMissing(t, b.git(t, "for-each-ref"), "refs/munin/received")
		})
	}
}

// 其他設備送來的內容也經過同一個內容判定，不合格的不寫入這台電腦。
func TestIncomingContentPassesTheSameVerdict(t *testing.T) {
	_, b, remote := twoDevices(t, nil)
	clone := filepath.Join(t.TempDir(), "other")
	gitIn(t, filepath.Dir(clone), "clone", "-q", remote, clone)
	for name, text := range map[string]string{
		"RULES.md":            "# 共同規則\n見 /home/" + "synthetic/notes\n",
		"history/raw.md":      "## user: SYNTHETIC\n",
		"topics/damaged.md":   "# 標題\n<!-- munin {\"id\":\"m-1\" -->\n正文\n",
		"settings.json":       `{"preferences":{"sync_content":"with-history","last_run":"SYNTHETIC"}}`,
		"topics/ordinary.md":  "# 一般內容\n",
		"daily/2026-01-05.md": entryText("m-0001", "daily", "2026-01-05", "- 進度", active),
	} {
		write(t, filepath.Join(clone, filepath.FromSlash(name)), text)
	}
	gitIn(t, clone, "add", ".")
	gitIn(t, clone, "commit", "-qm", "其他工具")
	gitIn(t, clone, "push", "-q", "origin", "HEAD:main")
	b.use(t)
	before := b.read(t, "RULES.md")
	out := syncNow(t, exitOK)
	for _, name := range []string{"RULES.md", "history/raw.md", "topics/damaged.md", "settings.json"} {
		wantContains(t, out, "未套用其他設備的變更："+name)
	}
	wantSame(t, map[string]string{"": before}, map[string]string{"": b.read(t, "RULES.md")})
	wantContains(t, b.read(t, "topics/ordinary.md"), "一般內容")
	wantContains(t, b.read(t, "daily/2026-01-05.md"), "進度")
	for _, name := range []string{"history/raw.md", "topics/damaged.md", "settings.json"} {
		if _, err := os.Stat(filepath.Join(b.library, filepath.FromSlash(name))); err == nil {
			t.Errorf("不應寫入 %s", name)
		}
	}

	// 這台同時修改不合格的檔案時，兩邊的內容都還在，遠端修正後再合併。
	put(t, b, map[string]string{"RULES.md": before + "\n乙的補充\n"})
	syncNow(t, exitOK)
	write(t, filepath.Join(clone, "RULES.md"), before+"\n甲的補充\n")
	gitIn(t, clone, "commit", "-qam", "修正")
	gitIn(t, clone, "push", "-q", "origin", "HEAD:main")
	syncNow(t, exitOK)
	wantContains(t, b.read(t, "RULES.md"), "甲的補充", "乙的補充")
	syncNow(t, exitOK)
	wantContains(t, gitIn(t, remote, "show", "main:RULES.md"), "甲的補充", "乙的補充")
}

// 不論由提交或接收移動版本，改為本機限定的提醒都會記下。
func TestReceivingKeepsTheRemainingCopiesReminder(t *testing.T) {
	const reminder = "仍可能保有副本"
	a, b, remote := twoDevices(t, func(a device) { remember(t, exitOK, preference("改為限定", "合成內容。")...) })
	b.use(t)
	put(t, b, map[string]string{"private/PREFERENCES.md": b.read(t, "PREFERENCES.md")})
	remove(t, b, "PREFERENCES.md")
	a.use(t)
	remove(t, a, "PREFERENCES.md")
	syncNow(t, exitOK)
	b.use(t)
	munin(t, exitOK, "memory-read")
	wantContains(t, gitIn(t, remote, "show", "main~1:PREFERENCES.md"), "合成內容。")
	wantContains(t, munin(t, exitOK, "notices"), reminder)
	munin(t, exitOK, "memory-read")
	syncNow(t, exitOK, "--event", "end")
	wantContains(t, syncNow(t, exitOK), reminder)
	wantMissing(t, syncNow(t, exitOK), reminder)
}

// 每種結果各自記錄，時間只在該動作完成時更新。
func TestEachOutcomeHasItsOwnTime(t *testing.T) {
	a, b, remote := twoDevices(t, nil)
	b.use(t)
	state := func() (s memory.SyncState) {
		t.Helper()
		if err := json.Unmarshal([]byte(readFile(t, filepath.Join(b.home, ".munin", "sync.json"))), &s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	check := func(step string, before memory.SyncState, success, fetched, committed, pushed bool) memory.SyncState {
		t.Helper()
		after := state()
		for name, c := range map[string]struct{ got, want bool }{
			"完成同步": {!after.Success.Equal(before.Success), success}, "取得": {!after.Fetched.Equal(before.Fetched), fetched},
			"提交": {!after.Committed.Equal(before.Committed), committed}, "推送": {!after.Pushed.Equal(before.Pushed), pushed},
		} {
			if c.got != c.want {
				t.Errorf("%s：%s的時間更新為 %v，預期 %v", step, name, c.got, c.want)
			}
		}
		return after
	}
	s := state()
	put(t, b, map[string]string{"USER.md": "# 使用者\n尚未送出\n"})
	munin(t, exitOK, "memory-read")
	s = check("只取得", s, false, true, false, false)
	wantContains(t, settings(t, exitOK), "最近一次取得其他設備的內容")

	if err := os.Rename(remote, remote+"-offline"); err != nil {
		t.Fatal(err)
	}
	syncNow(t, exitFailed)
	s = check("只提交", s, false, false, true, false)
	munin(t, exitOK, "memory-read")
	if again := check("等待重試", s, false, false, false, false); !again.Time.Equal(s.Time) || again.Error != "offline" {
		t.Errorf("沒有嘗試連線時不應延後重試：%+v", again)
	}
	if err := os.Rename(remote+"-offline", remote); err != nil {
		t.Fatal(err)
	}
	syncNow(t, exitOK)
	s = check("推送", s, true, true, false, true)
	syncNow(t, exitOK)
	s = check("無變更", s, true, true, false, false)

	a.use(t)
	syncNow(t, exitOK)
	put(t, a, map[string]string{"topics/a.md": "# 甲\n"})
	syncNow(t, exitOK)
	b.use(t)
	put(t, b, map[string]string{"topics/b.md": "# 乙\n"})
	ownGit(t, b)
	munin(t, exitOK, "memory-read")
	if s = check("落後", s, false, false, false, false); !s.Behind {
		t.Error("應記錄尚未合併")
	}
}

// 判定的是實際會寫入的結果：這台已移到 private/ 的條目不會擋住同一檔案的其他變更，移除也仍會送出。
func TestReceivingKeepsALocalMoveToPrivate(t *testing.T) {
	a, b, remote := twoDevices(t, func(a device) {
		put(t, a, map[string]string{"PREFERENCES.md": entryText("m-0001", "preference", "改為限定", "合成私事。", active) + "\n" + entryText("m-0002", "preference", "一般", "原文。", active)})
	})
	b.use(t)
	put(t, b, map[string]string{"private/PREFERENCES.md": entryText("m-0001", "preference", "改為限定", "合成私事。", active), "PREFERENCES.md": entryText("m-0002", "preference", "一般", "原文。", active)})
	a.use(t)
	put(t, a, map[string]string{"PREFERENCES.md": strings.Replace(a.read(t, "PREFERENCES.md"), "原文。", "甲的修改。", 1)})
	syncNow(t, exitOK)
	b.use(t)
	munin(t, exitOK, "memory-read")
	wantContains(t, b.read(t, "PREFERENCES.md"), "甲的修改。")
	wantMissing(t, b.read(t, "PREFERENCES.md"), "合成私事。")
	wantContains(t, syncNow(t, exitOK), "1 項已改為本機限定")
	wantMissing(t, gitIn(t, remote, "show", "main:PREFERENCES.md"), "合成私事。")
}

// 這台選擇較少的同步內容時也不接收其餘內容，之後放寬再補上，期間不會當成這台刪除。
func TestContentChoiceAppliesToReceiving(t *testing.T) {
	a, b, remote := twoDevices(t, nil)
	b.use(t)
	settings(t, exitOK, "--layer", "local", "--set", "sync_content=memory-only")
	a.use(t)
	put(t, a, map[string]string{"daily/2026-01-05.md": entryText("m-0001", "daily", "2026-01-05", "- 進度", active), "topics/a.md": "# 甲\n"})
	syncNow(t, exitOK)
	b.use(t)
	for range 2 {
		wantContains(t, syncNow(t, exitOK), "1 個其他設備的變更不在目前選擇的同步內容內")
	}
	wantContains(t, b.read(t, "topics/a.md"), "甲")
	if _, err := os.Stat(filepath.Join(b.library, "daily")); err == nil {
		t.Error("不應寫入選擇以外的內容")
	}
	settings(t, exitOK, "--layer", "local", "--set", "sync_content=standard", "--confirm")
	syncNow(t, exitOK)
	wantContains(t, b.read(t, "daily/2026-01-05.md"), "進度")
	wantContains(t, remoteFiles(t, remote), "daily/2026-01-05.md")
}

func wantTrimmed(t *testing.T, got, want string) {
	t.Helper()
	if strings.TrimSpace(got) != strings.TrimSpace(want) {
		t.Errorf("內容不同：\n%s\n預期：\n%s", got, want)
	}
}

// sync_conflicts 只取出最上層的一個。其他位置的同名欄位與大小寫不同的欄位由格式擁有者拒絕。
func TestSettingsFieldsNeverBypassTheirOwner(t *testing.T) {
	const device = `{"device_id":"SYNTHETIC_DEVICE","last_run":123}`
	for name, text := range map[string]string{
		"衝突指向自己":     `{"preferences":{"notify_mode":"quiet"},"sync_conflicts":{"sync_conflicts":` + device + `}}`,
		"衝突指向自己的子路徑": `{"preferences":{"notify_mode":"quiet"},"sync_conflicts":{"sync_conflicts.device_id":"SYNTHETIC_DEVICE"}}`,
		"衝突欄位大小寫不同":  `{"preferences":{"notify_mode":"quiet"},"sync_conflicts":{"Preferences.notify_mode":"SYNTHETIC_DEVICE"}}`,
		"欄位大小寫不同":    `{"Preferences":{"notify_mode":"SYNTHETIC_DEVICE"},"preferences":{"notify_mode":"quiet"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			d, remote := newDevice(t, "agents-memory"), bareRemote(t)
			put(t, d, map[string]string{"settings.json": text})
			wantContains(t, connectRemote(t, remote), "未納入同步：settings.json")
			wantMissing(t, d.git(t, "log", "-p", "--all"), "SYNTHETIC_DEVICE")
			wantMissing(t, gitIn(t, remote, "log", "-p", "--all"), "SYNTHETIC_DEVICE")
		})
	}
}

// 雙方各自合法、合併後無效的需求不寫入工作檔。使用者修正後，兩邊的內容都還在。
func TestReceivingRefusesAnInvalidCombination(t *testing.T) {
	const list = "version: 1\nitems:\n  - id: user:demo\n    name: demo\n    kind: cli\n    purpose: 合成\n    source: demo\n    category: required\n    environments: [linux, windows]\n"
	for name, receive := range map[string][]string{"只取得": {"memory-read", "--project", "none"}, "完整同步": {"memory-sync"}} {
		t.Run(name, func(t *testing.T) {
			a, b, remote := twoDevices(t, func(a device) { put(t, a, map[string]string{propertyRequirements: list}) })
			b.use(t)
			mine := list + "    values: {windows: demo}\n"
			put(t, b, map[string]string{propertyRequirements: mine})
			a.use(t)
			theirs := strings.Replace(list, "[linux, windows]", "[linux]", 1)
			put(t, a, map[string]string{propertyRequirements: theirs})
			syncNow(t, exitOK)
			b.use(t)
			munin(t, exitOK, receive...)
			for range 2 {
				wantContains(t, syncNow(t, exitOK), "未套用其他設備的變更："+propertyRequirements+"，與這台的修改合併後", "values 的環境必須列在 environments")
				wantTrimmed(t, b.read(t, propertyRequirements), mine)
				wantTrimmed(t, b.git(t, "show", "HEAD:"+propertyRequirements), theirs)
				wantTrimmed(t, gitIn(t, remote, "show", "main:"+propertyRequirements), theirs)
			}
			put(t, b, map[string]string{propertyRequirements: list + "    values: {linux: demo}\n"})
			wantMissing(t, syncNow(t, exitOK), "未套用", "未納入")
			got := b.read(t, propertyRequirements)
			wantContains(t, got, "linux: demo")
			wantMissing(t, got, "windows")
			wantTrimmed(t, gitIn(t, remote, "show", "main:"+propertyRequirements), got)
		})
	}
}

// 條目搬到另一個檔案時兩個檔案一起等待，不會遺失或重複。
func TestMovedEntryWaitsWithItsRefusedFile(t *testing.T) {
	moving := entryText("m-0001", "decision", "搬移", "搬移的內容。", active)
	stays := entryText("m-0002", "decision", "留下", "原文。", active)
	a, b, remote := twoDevices(t, func(a device) {
		put(t, a, map[string]string{"topics/a.md": moving + "\n" + stays, "topics/b.md": "# 乙\n"})
	})
	b.use(t)
	secret := strings.Replace(stays, "原文。", "pass"+"word=synthetic-value-123456", 1)
	put(t, b, map[string]string{"topics/a.md": moving + "\n" + secret})
	a.use(t)
	put(t, a, map[string]string{"topics/a.md": stays, "topics/b.md": "# 乙\n\n" + moving})
	syncNow(t, exitOK)
	b.use(t)
	munin(t, exitOK, "memory-read")
	wantContains(t, syncNow(t, exitOK), "未套用其他設備的變更：topics/a.md", "未套用其他設備的變更：topics/b.md，與未套用的 topics/a.md 有相同的條目")
	wantContains(t, b.read(t, "topics/a.md"), "搬移的內容。")
	wantMissing(t, b.read(t, "topics/b.md"), "搬移的內容。")
	put(t, b, map[string]string{"topics/a.md": moving + "\n" + stays})
	wantMissing(t, syncNow(t, exitOK), "未套用", "未納入")
	wantMissing(t, b.read(t, "topics/a.md"), "搬移的內容。")
	wantContains(t, b.read(t, "topics/b.md"), "搬移的內容。")
	wantMissing(t, published(t, remote), "synthetic-value")
}

// 接收其他檔案的變更時，不改動使用者重新排列過的檔案。
func TestReceivingKeepsTheLocalOrder(t *testing.T) {
	first, second := entryText("m-0001", "decision", "一", "第一。", active), entryText("m-0002", "decision", "二", "第二。", active)
	a, b, _ := twoDevices(t, func(a device) {
		put(t, a, map[string]string{"topics/a.md": first + "\n" + second, "topics/b.md": "# 乙\n"})
	})
	b.use(t)
	reordered := second + "\n\n\n" + first
	put(t, b, map[string]string{"topics/a.md": reordered})
	a.use(t)
	put(t, a, map[string]string{"topics/b.md": "# 乙\n甲的修改\n"})
	syncNow(t, exitOK)
	b.use(t)
	munin(t, exitOK, "memory-read")
	wantContains(t, b.read(t, "topics/b.md"), "甲的修改")
	wantTrimmed(t, b.read(t, "topics/a.md"), reordered)
}

// 刪除因同步內容選擇而延後套用，期間移入 private/ 的舊副本仍要說明。
func TestDelayedDeletionStillDisclosesCopies(t *testing.T) {
	daily := entryText("m-0001", "daily", "2026-01-05", "- 合成進度", active)
	a, b, remote := twoDevices(t, func(a device) { put(t, a, map[string]string{"daily/2026-01-05.md": daily}) })
	b.use(t)
	settings(t, exitOK, "--layer", "local", "--set", "sync_content=memory-only")
	a.use(t)
	remove(t, a, "daily/2026-01-05.md")
	syncNow(t, exitOK)
	b.use(t)
	syncNow(t, exitOK)
	put(t, b, map[string]string{"private/daily/2026-01-05.md": daily})
	remove(t, b, "daily/2026-01-05.md")
	wantContains(t, munin(t, exitOK, "notices"), "隱私：1 項內容已停止同步") // 移入後還沒有同步過
	settings(t, exitOK, "--layer", "local", "--set", "sync_content=standard", "--confirm")
	munin(t, exitOK, "memory-read", "--project", "none")
	record, err := os.ReadFile(filepath.Join(b.home, ".munin", "sync.json"))
	if err != nil {
		t.Fatal(err)
	}
	wantContains(t, string(record), `"copies":1`)
	wantMissing(t, string(record), "2026-01-05.md", "合成進度", "m-0001")
	wantContains(t, gitIn(t, remote, "log", "-p", "main"), "合成進度")
	wantContains(t, syncNow(t, exitOK), "1 項已改為本機限定", "仍可能保有副本")
	wantMissing(t, syncNow(t, exitOK), "仍可能保有副本")
	wantMissing(t, munin(t, exitOK, "notices"), "停止同步")
	put(t, b, map[string]string{"private/daily/2026-01-05.md": strings.Replace(daily, "合成進度", "改寫後", 1)})
	wantMissing(t, syncNow(t, exitOK), "仍可能保有副本") // 同一項不因之後的修改重複說明
}

// 改為純本機後不再使用 Git，先前送出的副本仍由使用者要求的同步說明一次。
func TestCopiesAreDisclosedAfterSwitchingToLocal(t *testing.T) {
	_, b, _ := twoDevices(t, func(a device) { put(t, a, map[string]string{"topics/a.md": "# 甲\n合成內容\n"}) })
	b.use(t)
	settings(t, exitOK, "--layer", "local", "--set", "sync_storage=local")
	put(t, b, map[string]string{"private/topics/a.md": "# 甲\n合成內容\n"})
	remove(t, b, "topics/a.md")
	wantContains(t, munin(t, exitOK, "notices"), "隱私：1 項內容已停止同步")
	wantContains(t, syncNow(t, exitOK), "仍可能保有副本")
	wantMissing(t, syncNow(t, exitOK), "仍可能保有副本")
}

// 整理後與遠端相同時沒有推送，不更新推送時間。
func TestCleaningWithoutPushKeepsThePushTime(t *testing.T) {
	_, b, remote := twoDevices(t, nil)
	b.use(t)
	state := func() memory.SyncState {
		s, err := memory.ReadSyncState(filepath.Join(b.home, ".munin"))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	if err := os.Rename(remote, remote+"-offline"); err != nil {
		t.Fatal(err)
	}
	put(t, b, map[string]string{"topics/demo.md": "# 合成\n內容\n"})
	syncNow(t, exitFailed)
	if err := os.Rename(remote+"-offline", remote); err != nil {
		t.Fatal(err)
	}
	put(t, b, map[string]string{"private/topics/demo.md": "# 合成\n內容\n"})
	remove(t, b, "topics/demo.md")
	syncNow(t, exitNeedsConfirm)
	before, tip := state(), gitIn(t, remote, "rev-parse", "main")
	syncNow(t, exitOK, "--clean-history", "--confirm")
	after := state()
	wantTrimmed(t, gitIn(t, remote, "rev-parse", "main"), tip)
	if !after.Pushed.Equal(before.Pushed) || !after.Committed.Equal(before.Committed) || !after.Success.After(before.Success) || !after.Fetched.After(before.Fetched) {
		t.Errorf("整理前 %+v\n整理後 %+v", before, after)
	}
}

// 每次推送都被搶先時，遠端還有這台沒有的提交，不能記為已取得全部。
func TestOvertakenPushDoesNotCountAsFetched(t *testing.T) {
	_, b, remote := twoDevices(t, nil)
	b.use(t)
	before, err := memory.ReadSyncState(filepath.Join(b.home, ".munin"))
	if err != nil {
		t.Fatal(err)
	}
	put(t, b, map[string]string{"topics/b.md": "# 乙\n"})
	hook := filepath.Join(b.library, ".git", "hooks", "pre-push")
	write(t, hook, "#!/bin/sh\nunset $(git rev-parse --local-env-vars)\ncd '"+remote+"' && git update-ref refs/heads/main $(git -c user.name=a -c user.email=a@example.invalid commit-tree main^{tree} -p main -m x)\n")
	if err := os.Chmod(hook, 0o700); err != nil {
		t.Fatal(err)
	}
	syncNow(t, exitFailed)
	after, err := memory.ReadSyncState(filepath.Join(b.home, ".munin"))
	if err != nil || !after.Fetched.Equal(before.Fetched) || !after.Pushed.Equal(before.Pushed) || !after.Success.Equal(before.Success) {
		t.Errorf("之前 %+v\n之後 %+v %v", before, after, err)
	}
}

// 合併結果與遠端相同時直接採用遠端的提交，沒有留下這台的新提交。
func TestSameChangeOnBothDevicesIsNotCommitted(t *testing.T) {
	a, b, _ := twoDevices(t, nil)
	b.use(t)
	put(t, b, map[string]string{"topics/a.md": "# 甲\n"})
	a.use(t)
	put(t, a, map[string]string{"topics/a.md": "# 甲\n", "topics/other.md": "# 其他\n"})
	syncNow(t, exitOK)
	b.use(t)
	wantMissing(t, syncNow(t, exitOK), "本機 Git：已提交")
	wantContains(t, b.read(t, "topics/other.md"), "其他")
}

// 還沒說明就移回共用的內容，再次改為本機限定時重新提醒。
func TestCopiesAreDisclosedAgainAfterMovingBack(t *testing.T) {
	const text = "# 甲\n合成內容\n"
	_, b, _ := twoDevices(t, func(a device) { put(t, a, map[string]string{"topics/a.md": text}) })
	b.use(t)
	hide := func() {
		put(t, b, map[string]string{"private/topics/a.md": text})
		remove(t, b, "topics/a.md")
	}
	hide()
	munin(t, exitOK, "memory-sync", "--event", "end")
	put(t, b, map[string]string{"topics/a.md": text})
	remove(t, b, "private/topics/a.md")
	wantContains(t, syncNow(t, exitOK), "仍可能保有副本")
	hide()
	wantContains(t, munin(t, exitOK, "notices"), "隱私：1 項內容已停止同步")
	wantContains(t, syncNow(t, exitOK), "1 項已改為本機限定")
}

// 移入 private/ 並改寫後，另一台的修改又讓共用的位置重新出現。只看同步後的狀態會漏掉這一項。
func TestCopiesAreDisclosedWhenTheSharedFileReturns(t *testing.T) {
	a, b, _ := twoDevices(t, func(a device) { put(t, a, map[string]string{"topics/a.md": "# 甲\n合成內容\n"}) })
	b.use(t)
	put(t, b, map[string]string{"private/topics/a.md": "# 甲\n改寫後\n"})
	remove(t, b, "topics/a.md")
	a.use(t)
	put(t, a, map[string]string{"topics/a.md": "# 甲\n甲的修改\n"})
	syncNow(t, exitOK)
	b.use(t)
	wantContains(t, syncNow(t, exitOK), "仍可能保有副本")
	wantContains(t, b.read(t, "topics/a.md"), "甲的修改")
}

// 這次才取得的歷史含有這台原本就屬於本機限定的內容，當次就說明。
func TestCopiesInFetchedHistoryAreDisclosedAtOnce(t *testing.T) {
	a, b, _ := twoDevices(t, nil)
	b.use(t)
	put(t, b, map[string]string{"private/topics/a.md": "# 甲\n合成內容\n"})
	wantMissing(t, syncNow(t, exitOK), "仍可能保有副本")
	a.use(t)
	put(t, a, map[string]string{"topics/a.md": "# 甲\n合成內容\n"})
	syncNow(t, exitOK)
	b.use(t)
	wantContains(t, syncNow(t, exitOK), "1 項已改為本機限定")
}

// 純本機時移回再移入，仍要重新提醒。期間由哪一種命令經手都一樣。
func TestCopiesAreDisclosedAgainInLocalMode(t *testing.T) {
	const text = "# 甲\n合成內容\n"
	for name, between := range map[string][]string{"要求同步": {"memory-sync"}, "只讀取": {"memory-read", "--project", "none"}} {
		t.Run(name, func(t *testing.T) {
			_, b, _ := twoDevices(t, func(a device) { put(t, a, map[string]string{"topics/a.md": text}) })
			b.use(t)
			settings(t, exitOK, "--layer", "local", "--set", "sync_storage=local")
			for range 2 {
				put(t, b, map[string]string{"private/topics/a.md": text})
				remove(t, b, "topics/a.md")
				wantContains(t, munin(t, exitOK, "notices"), "隱私：1 項內容已停止同步")
				wantContains(t, syncNow(t, exitOK), "1 項已改為本機限定")
				put(t, b, map[string]string{"topics/a.md": text})
				remove(t, b, "private/topics/a.md")
				wantMissing(t, munin(t, exitOK, between...), "仍可能保有副本")
			}
		})
	}
}

// 說明過一項後，另一項移入時數量相同，仍須告知。同一件事不重複，紀錄不含檔名與內容。
func TestNoticesDistinguishCopiesWithTheSameCount(t *testing.T) {
	_, b, _ := twoDevices(t, func(a device) {
		put(t, a, map[string]string{"topics/a.md": "# 甲\n合成一\n", "topics/b.md": "# 乙\n合成二\n"})
	})
	b.use(t)
	hide := func(name, text string) {
		put(t, b, map[string]string{"private/" + name: text})
		remove(t, b, name)
	}
	hide("topics/a.md", "# 甲\n合成一\n")
	wantContains(t, munin(t, exitOK, "notices"), "隱私：1 項內容已停止同步")
	wantTrimmed(t, munin(t, exitOK, "notices"), "")
	put(t, b, map[string]string{"topics/a.md": "# 甲\n合成一\n"}) // 還沒同步就換成另一項
	remove(t, b, "private/topics/a.md")
	hide("topics/b.md", "# 乙\n合成二\n")
	wantContains(t, munin(t, exitOK, "notices"), "隱私：1 項內容已停止同步")
	wantContains(t, syncNow(t, exitOK), "1 項已改為本機限定")
	put(t, b, map[string]string{"topics/b.md": "# 乙\n合成二\n"})
	remove(t, b, "private/topics/b.md")
	syncNow(t, exitOK)
	hide("topics/a.md", "# 甲\n合成一\n")
	wantContains(t, munin(t, exitOK, "notices"), "隱私：1 項內容已停止同步")
	wantTrimmed(t, munin(t, exitOK, "notices"), "")
	wantContains(t, syncNow(t, exitOK), "1 項已改為本機限定")
	hide("topics/b.md", "# 乙\n合成二\n")
	wantContains(t, munin(t, exitOK, "notices"), "隱私：1 項內容已停止同步")
	wantTrimmed(t, munin(t, exitOK, "notices"), "")
	wantMissing(t, readFile(t, filepath.Join(b.home, ".munin", "notices.json")), "topics", "a.md", "b.md", "合成")
}

// 只由 notices 告知過的項目沒有存檔。移回並經過讀取或同步後再次移入，仍是新的一次。
func TestNoticesRepeatAfterMovingBack(t *testing.T) {
	const text = "# 甲\n合成內容\n"
	for _, storage := range []string{"git", "local"} {
		for _, between := range [][]string{{"memory-read", "--project", "none"}, {"memory-sync"}, {"memory-sync", "--event", "end"}} {
			t.Run(storage+" "+strings.Join(between, " "), func(t *testing.T) {
				_, b, _ := twoDevices(t, func(a device) { put(t, a, map[string]string{"topics/a.md": text}) })
				b.use(t)
				settings(t, exitOK, "--layer", "local", "--set", "sync_storage="+storage)
				for range 3 {
					put(t, b, map[string]string{"private/topics/a.md": text})
					remove(t, b, "topics/a.md")
					wantContains(t, munin(t, exitOK, "notices"), "隱私：1 項內容已停止同步")
					wantTrimmed(t, munin(t, exitOK, "notices"), "")
					put(t, b, map[string]string{"topics/a.md": text})
					remove(t, b, "private/topics/a.md")
					munin(t, exitOK, between...)
				}
				put(t, b, map[string]string{"private/topics/a.md": text})
				remove(t, b, "topics/a.md")
				munin(t, exitOK, "notices")
				munin(t, exitOK, "memory-read") // 存檔不改變項目的身分，不重複通知
				wantTrimmed(t, munin(t, exitOK, "notices"), "")
			})
		}
	}
}

// 改為純本機時只在取得 sync.lock 後整理狀態，不清掉進行中的同步所需的紀錄。
func TestSwitchingToLocalWaitsForARunningSync(t *testing.T) {
	_, b, _ := twoDevices(t, nil)
	b.use(t)
	settings(t, exitOK, "--layer", "local", "--set", "sync_storage=local")
	name := filepath.Join(b.home, ".munin", "sync.json")
	before := readFile(t, name)
	unlock, err := memory.TryLock(filepath.Join(b.home, ".munin", "sync.lock"))
	if err != nil {
		t.Fatal(err)
	}
	syncNow(t, exitOK)
	unlock()
	wantTrimmed(t, readFile(t, name), before)
	syncNow(t, exitOK)
	wantMissing(t, readFile(t, name), "success", "fetched")
}

// 還沒說明就移回時，項目沒有增加，不重複通知，但仍等使用者要求的同步說明。
func TestMovingBackDoesNotRepeatTheNotice(t *testing.T) {
	const text = "# 甲\n合成內容\n"
	_, b, _ := twoDevices(t, func(a device) { put(t, a, map[string]string{"topics/a.md": text}) })
	b.use(t)
	put(t, b, map[string]string{"private/topics/a.md": text})
	remove(t, b, "topics/a.md")
	munin(t, exitOK, "memory-read")
	wantContains(t, munin(t, exitOK, "notices"), "隱私：1 項內容已停止同步")
	put(t, b, map[string]string{"topics/a.md": text})
	remove(t, b, "private/topics/a.md")
	munin(t, exitOK, "memory-read")
	wantTrimmed(t, munin(t, exitOK, "notices"), "")
	wantContains(t, syncNow(t, exitOK), "仍可能保有副本")
}

// 同步中停止追蹤的檔案沒有對應的 private/ 內容，說明過後再次發生時同樣重新通知。
func TestNoticesRepeatForEachStoppedFile(t *testing.T) {
	_, b, _ := twoDevices(t, nil)
	b.use(t)
	for _, name := range []string{"private/one.md", "private/two.md"} {
		put(t, b, map[string]string{name: "# " + name + "\n"})
		gitIn(t, b.library, "add", "-f", name)
		gitIn(t, b.library, "commit", "-qm", "誤加")
		munin(t, exitNeedsConfirm, "memory-sync", "--event", "schedule")
		wantContains(t, munin(t, exitOK, "notices"), "內容已停止同步")
		runMunin("memory-sync")
	}
}

// 由另一個執行環境負責 Git 時，使用者要求的同步會先詢問，仍有副本的提醒同時說明。
func TestCopiesAreDisclosedWithAQuestion(t *testing.T) {
	const text = "# 甲\n合成內容\n"
	_, b, _ := twoDevices(t, func(a device) { put(t, a, map[string]string{"topics/a.md": text}) })
	b.use(t)
	put(t, b, map[string]string{".git/munin-executor": "d-0000000000000000\n", "private/topics/a.md": text})
	remove(t, b, "topics/a.md")
	wantContains(t, syncNow(t, exitNeedsConfirm), "--take-over", "1 項已改為本機限定")
	wantTrimmed(t, munin(t, exitOK, "notices"), "")
}
