package main

import (
	"context"
	"os"
	"path/filepath"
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
			out := syncNow(t, exitNeedsConfirm, "--remote", remote, "--confirm")
			wantContains(t, out, "遠端：尚未同步", "--clean-history")
			wantMissing(t, out, "已同步", "隔離標題")
			if refs := gitIn(t, remote, "for-each-ref"); refs != "" {
				t.Fatalf("不應推送：%s", refs)
			}
			wantContains(t, syncNow(t, exitOK, "--clean-history", "--confirm"), "遠端：已同步")
			wantMissing(t, published(t, remote), "SYNTHETIC")
			wantContains(t, d.read(t, name), "SYNTHETIC")
		})
	}
}

// 註解損壞時仍以其中的專案識別核對授權，隔離的專案不列出檔名。
func TestDamagedAnnotationsKeepTheirRestriction(t *testing.T) {
	d := newDevice(t, "agents-memory")
	memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=isolated")
	put(t, d, map[string]string{"decisions/old.md": "# 標題\n" + strings.TrimPrefix(scopedEntry("m-0006", "SYNTHETIC"), "## 隔離標題\n")})
	wantMissing(t, syncNow(t, exitOK), "old.md")
	wantMissing(t, d.git(t, "ls-tree", "-r", "--name-only", "HEAD"), "old.md")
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
	wantContains(t, syncNow(t, exitFailed, "--remote", remote, "--confirm"), "無法讀取本機限定的內容", "private/RULES.md", "條目註解無法解析")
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
	wantContains(t, syncNow(t, exitNeedsConfirm, "--remote", "origin"), one) // 確認前要看得到實際位址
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
