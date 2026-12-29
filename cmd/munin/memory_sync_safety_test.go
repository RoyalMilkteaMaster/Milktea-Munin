package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"milktea-munin/keeper"
	"milktea-munin/memory"
)

func remoteFiles(t *testing.T, remote string) string {
	t.Helper()
	return "\n" + gitIn(t, remote, "ls-tree", "-r", "--name-only", "main")
}

// 三種同步內容各自只送出選擇的類別。
func TestSyncContentChoices(t *testing.T) {
	for choice, want := range map[string]struct{ has, not []string }{
		"standard": {[]string{"RULES.md", "daily/2026-01-05.md", "history/index.md", "environment/common/requirements.yaml", "settings.json", "keeper.json"},
			[]string{"history/full.md"}},
		"memory-only":  {[]string{"RULES.md"}, []string{"daily/", "history/", "environment/", "settings.json", "keeper.json"}},
		"with-history": {[]string{"RULES.md", "daily/2026-01-05.md", "history/index.md", "history/full.md", "settings.json"}, nil},
	} {
		t.Run(choice, func(t *testing.T) {
			d, remote := newDevice(t, "agents-memory"), bareRemote(t)
			for name, text := range map[string]string{
				"RULES.md":                                "# 規則\n\n" + entryText("m-0001", "rule", "規則", "合成規則。", active),
				"daily/2026-01-05.md":                     entryText("m-0002", "daily", "2026-01-05", "- 合成進度", active),
				"history/index.md":                        entryText("m-0003", "history", "合成對話", "關鍵詞", active),
				"history/full.md":                         entryText("m-0005", "history", "合成全文", "已篩選的完整內容", active+`,"filtered":true`),
				"environment/common/requirements.yaml":    "version: 1\nitems: []\n",
				"keeper.json":                             `{"manager": "d-0123456789abcdef"}` + "\n",
				"settings.json":                           `{"preferences":{"sync_content":"` + choice + `","history_import":"full"}}`,
				"private/RULES.md":                        entryText("m-0004", "rule", "私事", "合成私事。", active),
				"environment/machines/d-1/inventory.json": "{}",
				"index.sqlite3":                           "快取",
				"run.log":                                 "日誌",
				".env":                                    "X=1",
				"notes.txt":                               "不認得的檔案",
				".munin/config.json":                      "{}",
				"daily/.munin-write-check-1/unfinished.md": "暫存",
			} {
				write(t, filepath.Join(d.library, filepath.FromSlash(name)), text)
			}
			connectRemote(t, remote)
			files := remoteFiles(t, remote)
			for _, name := range want.has {
				wantContains(t, files, "\n"+name)
			}
			for _, name := range append(want.not, "private/", "environment/machines", "index.sqlite3", "run.log", ".env", "notes.txt", ".munin", "daily/.munin") {
				wantMissing(t, files, "\n"+name)
			}
			wantMissing(t, published(t, remote), "合成私事", d.home)
		})
	}
}

// 只啟用環境需求、未啟用 Memory 時，只同步可攜需求與設定。
func TestRequirementOnlySyncsWithoutMemory(t *testing.T) {
	d, remote := newDevice(t, "agents-memory"), bareRemote(t)
	config := filepath.Join(d.home, ".munin", "config.json")
	write(t, config, strings.Replace(readFile(t, config), `"memory_enabled": true`, `"memory_enabled": false`, 1))
	write(t, filepath.Join(d.library, "environment", "common", "requirements.yaml"), "version: 1\nitems: []\n")
	connectRemote(t, remote)
	files := remoteFiles(t, remote)
	wantContains(t, files, "environment/common/requirements.yaml")
	wantMissing(t, files, "RULES.md", "MEMORY.md")
}

// 不能離開這台電腦的內容留在工作檔，說明原因，修正後才提交。受限的檔案不列檔名。
func TestUnsafeFilesStayOnThisDevice(t *testing.T) {
	d, remote := newDevice(t, "agents-memory"), bareRemote(t)
	memoryAccess(t, exitOK, "--limit", "project:p-00000000000000aa=isolated")
	scoped := strings.Replace(entryText("m-0001", "decision", "隔離標題", "合成隔離內容。", active), `["global"]`, `["project:p-00000000000000aa"]`, 1)
	private := entryText("m-00000000000000ff", "rule", "私事", "合成私事。", active)
	for name, text := range map[string]string{
		"private/RULES.md":        private,
		"decisions/a-secret.md":   entryText("m-0002", "decision", "一", "password"+": synthetic-value-1234", active),
		"decisions/b-path.md":     entryText("m-0003", "decision", "二", "位於 "+filepath.Join(d.home, "work"), active),
		"decisions/c-users.md":    entryText("m-0004", "decision", "三", `位於 C:\Users\someone\work`, active),
		"decisions/d-isolated.md": entryText("m-0005", "decision", "四", "可公開的一筆。", active) + "\n" + scoped,
		"decisions/e-conflict.md": "# 筆記\n<<<<<<< HEAD\n甲\n=======\n乙\n>>>>>>> x\n",
		"decisions/f-ref.md":      entryText("m-0006", "decision", "五", "見 m-00000000000000ff", active),
		"keeper.json":             "{",
		"decisions/ok.md":         entryText("m-0007", "decision", "六", "合成決策。", active),
	} {
		write(t, filepath.Join(d.library, filepath.FromSlash(name)), text)
	}
	out := connectRemote(t, remote)
	// 這台有隔離的專案，所以每一個檔案都不說名稱，只有固定的原因與數量
	wantContains(t, out, unnamedHeld(1, "疑似含憑證"), unnamedHeld(2, "含這台電腦或使用者目錄的路徑"), unnamedHeld(1, "含未處理的 Git 衝突標記"),
		unnamedHeld(1, "引用本機限定的內容"), unnamedHeld(1, "格式無法解析"), "另有 1 個檔案受授權限制", "下一步："+memory.UnnamedAdvice, "遠端：已同步")
	wantMissing(t, out, "d-isolated", "隔離標題", "a-secret", "b-path", "c-users", "e-conflict", "f-ref", "keeper.json")
	files := remoteFiles(t, remote)
	wantContains(t, files, "decisions/ok.md")
	wantMissing(t, files, "a-secret", "b-path", "c-users", "d-isolated", "e-conflict", "f-ref", "keeper.json")
	wantMissing(t, published(t, remote), "可公開的一筆", "合成隔離內容", "synthetic-value")

	write(t, filepath.Join(d.library, "decisions", "a-secret.md"), entryText("m-0002", "decision", "一", "憑證改放在密碼管理工具。", active))
	syncNow(t, exitOK)
	wantContains(t, remoteFiles(t, remote), "a-secret")
}

// 使用者自己的 Git 已提交本機限定內容時，停止追蹤並揭露，舊提交在使用者決定前不推送。
func TestAlreadyTrackedPrivateContentIsDisclosedAndNotPushed(t *testing.T) {
	d, remote := newDevice(t, "agents-memory"), bareRemote(t)
	write(t, filepath.Join(d.library, "private", "RULES.md"), entryText("m-0001", "rule", "私事", "合成私事。", active))
	d.git(t, "init", "-q")
	d.git(t, "add", "-f", ".")
	d.git(t, "commit", "-qm", "使用者自己的提交")
	old := strings.TrimSpace(d.git(t, "rev-parse", "HEAD"))

	out := syncNow(t, exitNeedsConfirm, "--remote", remote, "--confirm")
	wantContains(t, out, "本機 Git：已提交", "遠端：尚未同步", "private/RULES.md", "已停止追蹤", "舊提交、遠端歷史與其他設備仍可能保有副本", "--clean-history --confirm")
	wantMissing(t, d.git(t, "ls-files"), "private/")
	wantContains(t, d.read(t, "private/RULES.md"), "合成私事。")
	if refs := gitIn(t, remote, "for-each-ref"); refs != "" {
		t.Errorf("決定前不應推送：%s", refs)
	}
	wantContains(t, munin(t, exitOK, "notices"), "待決：同步 1 項")

	wantContains(t, syncNow(t, exitOK, "--clean-history", "--confirm"), "遠端：已同步", "refs/munin/")
	wantMissing(t, published(t, remote), "合成私事", "\nprivate/")
	wantContains(t, remoteFiles(t, remote), "RULES.md")
	if !strings.Contains(d.git(t, "rev-list", "--all"), old) {
		t.Error("舊提交應留在這台電腦")
	}
	wantMissing(t, munin(t, exitOK, "notices"), "同步")
}

func TestMovingAnEntryToPrivateDisclosesRemainingCopies(t *testing.T) {
	d, remote := newDevice(t, "agents-memory"), bareRemote(t)
	remember(t, exitOK, preference("改為限定", "合成內容。")...)
	connectRemote(t, remote)
	e := only(t, stored(t, d.library, "active"))
	wantContains(t, remember(t, exitUsage, "--basis", "requested", "--id", e.ID, "--seen", e.Version(), "--private"), "移到 private/", "memory-sync")
	write(t, filepath.Join(d.library, "private", "PREFERENCES.md"), d.read(t, "PREFERENCES.md"))
	write(t, filepath.Join(d.library, "PREFERENCES.md"), "# 長期偏好\n")
	wantContains(t, syncNow(t, exitOK), "1 項已改為本機限定", "舊提交、遠端歷史與其他設備仍可能保有副本", "遠端：已同步")
	wantMissing(t, gitIn(t, remote, "show", "main:PREFERENCES.md"), "合成內容。")
	wantMissing(t, syncNow(t, exitOK), "本機限定") // 只在改變時揭露一次
}

// 遠端帶來的本機限定、狀態檔與經連結離開記憶庫的路徑都不寫入。
func TestIncomingFilesCannotReachLocalState(t *testing.T) {
	a, b, remote := twoDevices(t, nil)
	clone := filepath.Join(t.TempDir(), "other")
	gitIn(t, filepath.Dir(clone), "clone", "-q", remote, clone)
	for _, name := range []string{"private/RULES.md", ".munin/config.json", "config.json", "topics/x.md", "tool.sh"} {
		write(t, filepath.Join(clone, name), "外來內容\n")
	}
	gitIn(t, clone, "add", "-f", ".")
	gitIn(t, clone, "commit", "-qm", "外來")
	gitIn(t, clone, "push", "-q", "origin", "HEAD:main")
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(b.library, "topics")); err != nil {
		t.Skip("無法建立符號連結")
	}
	b.use(t)
	wantContains(t, syncNow(t, exitOK), "遠端含 3 個不應同步的檔案")
	for _, name := range []string{"private/RULES.md", ".munin/config.json", "config.json", "tool.sh"} {
		if _, err := os.Stat(filepath.Join(b.library, name)); err == nil {
			t.Errorf("不應寫入 %s", name)
		}
	}
	if files := snapshot(t, outside); len(files) != 0 {
		t.Errorf("寫到記憶庫以外：%v", files)
	}
	syncNow(t, exitOK)
	wantContains(t, remoteFiles(t, remote), "topics/x.md") // 連結不是刪除
	a.use(t)
	syncNow(t, exitOK)
	wantContains(t, a.read(t, "topics/x.md"), "外來內容")
	wantMissing(t, remoteFiles(t, remote), "\nprivate/", ".munin", "\nconfig.json")
}

func TestUnrelatedRemoteIsNotMerged(t *testing.T) {
	d := newDevice(t, "agents-memory")
	work := newRepo(t, filepath.Join(d.home, "app"), "其他專案", "")
	remote := filepath.Join(t.TempDir(), "app.git")
	gitIn(t, work, "clone", "-q", "--bare", work, remote)
	head := gitIn(t, remote, "rev-parse", "main")
	wantContains(t, syncNow(t, exitNeedsConfirm, "--remote", remote, "--confirm"), "不像 Munin 記憶庫", "遠端：尚未同步")
	if gitIn(t, remote, "rev-parse", "main") != head {
		t.Error("不應變更其他專案的遠端")
	}
	if _, err := os.Stat(filepath.Join(d.library, "docs")); err == nil {
		t.Error("不應帶入其他專案的內容")
	}
}

// 使用者自行加入或改過的遠端，確認前不連線也不推送。
func TestChangedRemoteAddressNeedsConfirmationAgain(t *testing.T) {
	d, remote, other := newDevice(t, "agents-memory"), bareRemote(t), bareRemote(t)
	connectRemote(t, remote)
	d.git(t, "remote", "set-url", "origin", other)
	remember(t, exitOK, preference("新內容", "合成。")...)
	wantContains(t, syncNow(t, exitNeedsConfirm), "尚未確認", `--remote "`+other+`" --confirm`)
	d.git(t, "remote", "set-url", "origin", remote)
	d.git(t, "remote", "set-url", "--push", "origin", other) // 取得與推送的位址不同
	wantContains(t, syncNow(t, exitNeedsConfirm, "--remote", "origin", "--confirm"), "多個位址")
	if refs := gitIn(t, other, "for-each-ref"); refs != "" {
		t.Errorf("確認前不應推送：%s", refs)
	}
	connectRemote(t, other) // 換到新的遠端，兩個位址一併更新
	wantContains(t, gitIn(t, other, "show", "main:PREFERENCES.md"), "合成。")
}

func TestLargeDeletionIsNotPropagatedByAccident(t *testing.T) {
	d, remote := newDevice(t, "agents-memory"), bareRemote(t)
	connectRemote(t, remote)
	for _, name := range []string{"USER.md", "RULES.md", "PREFERENCES.md"} {
		if err := os.Remove(filepath.Join(d.library, name)); err != nil {
			t.Fatal(err)
		}
	}
	wantContains(t, syncNow(t, exitNeedsConfirm), "少了 3 個已追蹤的檔案", "本機 Git：未變更")
	wantContains(t, remoteFiles(t, remote), "USER.md", "RULES.md")
	wantContains(t, syncNow(t, exitOK, "--confirm"), "遠端：已同步")
	wantMissing(t, remoteFiles(t, remote), "USER.md", "RULES.md")
}

// 套用後、移動分支前中斷，重做不會把另一台的修改當成刪除或還原。
func TestInterruptedMergeResumesWithoutReverting(t *testing.T) {
	a, b, remote := twoDevices(t, nil)
	a.use(t)
	remember(t, exitOK, preference("甲機新增", "甲的內容。")...)
	syncNow(t, exitOK)
	hook := filepath.Join(b.library, ".git", "hooks", "reference-transaction")
	write(t, hook, "#!/bin/sh\nif [ \"$1\" = prepared ] && grep -q ' HEAD$\\|refs/heads/'; then exit 1; fi\n")
	if err := os.Chmod(hook, 0o700); err != nil {
		t.Fatal(err)
	}
	b.use(t)
	out := syncNow(t, exitFailed)
	wantContains(t, out, "遠端：尚未同步", "storage", "本機內容仍保留")
	wantContains(t, b.read(t, "PREFERENCES.md"), "甲的內容。")
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	wantContains(t, syncNow(t, exitOK), "遠端：已同步")
	wantContains(t, gitIn(t, remote, "show", "main:PREFERENCES.md"), "甲的內容。")
	if got := len(stored(t, b.library, "active")); got != 1 {
		t.Errorf("重做後應只有一筆，實際 %d 筆", got)
	}
}

// 開始時先取得其他設備的內容，離線時仍提供本機背景。
func TestStartOfWorkBringsInOtherDevices(t *testing.T) {
	a, b, remote := twoDevices(t, nil)
	a.use(t)
	remember(t, exitOK, "--basis", "requested", "--kind", "rule", "--scope", "global", "--title", "甲的規則", "--body", "合成規則。")
	b.use(t)
	wantContains(t, munin(t, exitOK, "memory-read"), "合成規則。")
	if err := os.Rename(remote, remote+"-offline"); err != nil {
		t.Fatal(err)
	}
	wantContains(t, munin(t, exitOK, "memory-read"), "合成規則。")
	wantContains(t, munin(t, exitOK, "notices"), "遠端：尚未同步（offline），本機內容仍保留")
	wantContains(t, settings(t, exitOK), "最近一次完成同步")
}

func TestManualTimingOnlySyncsOnRequest(t *testing.T) {
	d, remote := newDevice(t, "agents-memory"), bareRemote(t)
	connectRemote(t, remote)
	settings(t, exitOK, set("sync_timing=manual")...)
	remember(t, exitOK, preference("手動", "合成。")...)
	before := commits(t, d)
	for _, event := range memory.SyncEvents {
		if event != memory.SyncManual {
			wantContains(t, syncNow(t, exitOK, "--event", string(event)), "只在使用者要求時同步")
		}
	}
	if commits(t, d) != before {
		t.Error("手動模式不應自動提交")
	}
	wantContains(t, syncNow(t, exitOK), "本機 Git：已提交", "遠端：已同步")
}

// 模擬 Windows 與 WSL：兩個 Runtime Root 接到同一份實體記憶庫，只有一個執行 Git。
func TestSharedLibraryHasOneGitExecutor(t *testing.T) {
	first := newDevice(t, "agents-memory")
	remote := bareRemote(t)
	connectRemote(t, remote)
	second := device{home: newUser(t), library: first.library}
	second.use(t)
	memoryInit(t, exitOK, "--data-root", second.library, "--confirm")
	before := commits(t, first)
	config := readFile(t, filepath.Join(first.home, ".munin", "config.json"))

	remember(t, exitOK, preference("由第二個環境保存", "合成。")...)
	wantContains(t, syncNow(t, exitNeedsConfirm), "另一個執行環境", "--take-over")
	wantContains(t, syncNow(t, exitOK, "--event", "end"), "另一個執行環境")
	if commits(t, first) != before {
		t.Error("非執行者不應提交")
	}
	first.use(t)
	wantContains(t, syncNow(t, exitOK), "本機 Git：已提交", "遠端：已同步")

	// 兩個環境同時寫入同一個檔案，不互相覆蓋。
	var wait sync.WaitGroup
	for i, d := range []device{first, second} {
		wait.Go(func() {
			for n := range 15 {
				_, err := memory.Remember(memory.WriteRequest{RuntimeRoot: filepath.Join(d.home, ".munin"), Context: memory.Context{AI: "codex", Account: "codex/a", Project: "none", Environment: "wsl", Ephemeral: "0"},
					Basis: memory.Requested, Entry: memory.Entry{Kind: "preference", Scope: []string{"global"}, Title: fmt.Sprintf("並行 %d-%d", i, n), Body: fmt.Sprintf("內容 %d-%d", i, n)}, Now: time.Now()})
				if err != nil {
					t.Error(err)
				}
			}
		})
	}
	wait.Wait()
	if got := len(stored(t, first.library, "active")); got != 31 {
		t.Errorf("並行寫入後應有 31 筆，實際 %d 筆", got)
	}

	second.use(t)
	wantContains(t, syncNow(t, exitOK, "--take-over"), "遠端：已同步")
	first.use(t)
	wantContains(t, syncNow(t, exitNeedsConfirm), "另一個執行環境")
	if readFile(t, filepath.Join(first.home, ".munin", "config.json")) != config {
		t.Error("另一個環境的本機狀態不應改變")
	}
	wantMissing(t, published(t, remote), first.home, second.home, "munin-executor")
}

func TestKeeperSyncsOnlyWhenNeeded(t *testing.T) {
	a, b, remote := twoDevices(t, nil)
	job := keeperJobs["git-sync"]
	check := func(want bool) {
		t.Helper()
		if got, err := job.Check(context.Background()); err != nil || got != want {
			t.Fatalf("有無增量為 %v（%v），預期 %v", got, err, want)
		}
	}
	b.use(t)
	check(false)
	a.use(t)
	remember(t, exitOK, preference("甲機新增", "甲的內容。")...)
	check(false) // 重要變更已同步
	b.use(t)
	check(true)
	if _, err := job.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantContains(t, b.read(t, "PREFERENCES.md"), "甲的內容。")
	check(false)

	write(t, filepath.Join(b.library, "topics", "note.md"), "# 筆記\n")
	check(true)
	if err := os.Rename(remote, remote+"-offline"); err != nil {
		t.Fatal(err)
	}
	_, err := job.Run(context.Background())
	var failure *keeper.Failure
	if !errors.As(err, &failure) || failure.Kind != "offline" {
		t.Errorf("離線應以類別回報：%v", err)
	}
	if err := os.Rename(remote+"-offline", remote); err != nil {
		t.Fatal(err)
	}
	check(true)
	if outcome, err := job.Run(context.Background()); err != nil || outcome.Decisions != 0 {
		t.Errorf("恢復連線後應完成：%+v %v", outcome, err)
	}
	wantContains(t, remoteFiles(t, remote), "topics/note.md")
}

// 提交後才改窄同步內容，尚未送出的舊類別不隨第一次推送離開。
func TestNarrowerContentAppliesToUnsentHistory(t *testing.T) {
	d, remote := newDevice(t, "agents-memory"), bareRemote(t)
	write(t, filepath.Join(d.library, "daily", "2026-01-05.md"), entryText("m-0001", "daily", "2026-01-05", "- 合成進度", active))
	syncNow(t, exitOK)
	settings(t, exitOK, set("sync_content=memory-only")...)
	wantContains(t, syncNow(t, exitNeedsConfirm, "--remote", remote, "--confirm"), "daily/2026-01-05.md（不在目前選擇的同步內容內）", "--clean-history")
	wantContains(t, syncNow(t, exitOK, "--clean-history", "--confirm"), "遠端：已同步")
	wantMissing(t, published(t, remote), "合成進度")
	wantContains(t, d.read(t, "daily/2026-01-05.md"), "合成進度")
}

// 推送前另一台先更新了遠端時重新合併，不強制覆蓋。
func TestPushOvertakenByAnotherDeviceMergesAgain(t *testing.T) {
	a, b, remote := twoDevices(t, nil)
	a.use(t)
	settings(t, exitOK, set("sync_timing=manual")...)
	b.use(t)
	write(t, filepath.Join(b.library, "topics", "b.md"), "# 乙\n")
	clone := filepath.Join(t.TempDir(), "racer")
	gitIn(t, filepath.Dir(clone), "clone", "-q", remote, clone)
	write(t, filepath.Join(clone, "topics", "a.md"), "# 甲\n")
	gitIn(t, clone, "add", ".")
	gitIn(t, clone, "commit", "-qm", "搶先")
	hook := filepath.Join(b.library, ".git", "hooks", "pre-push")
	write(t, hook, "#!/bin/sh\nrm -f \"$0\"\nunset $(git rev-parse --local-env-vars)\ngit -C '"+clone+"' push -q origin HEAD:main\n")
	if err := os.Chmod(hook, 0o700); err != nil {
		t.Fatal(err)
	}
	wantContains(t, syncNow(t, exitOK), "遠端：已同步")
	if _, err := os.Stat(hook); err == nil {
		t.Fatal("沒有發生搶先推送，測試無效")
	}
	wantContains(t, remoteFiles(t, remote), "topics/a.md", "topics/b.md")
	wantContains(t, b.read(t, "topics/a.md"), "甲")
}

// 兩台各自更新同一專案的進度，保留雙方，之後仍可決定與更新。
func TestProjectProgressConflictStaysUsable(t *testing.T) {
	var repo string
	a, b, _ := twoDevices(t, func(a device) {
		repo = newRepo(t, filepath.Join(a.home, "app"), "甲", "https://git.example.invalid/team/app.git")
		munin(t, exitOK, "project-update", "--dir", repo, "--name", "合成專案", "--progress", "起點")
	})
	b.use(t)
	clone := filepath.Join(b.home, "clone")
	gitIn(t, b.home, "clone", "-q", repo, clone)
	gitIn(t, clone, "remote", "set-url", "origin", "https://git.example.invalid/team/app.git")
	write(t, filepath.Join(b.library, "settings.json"), `{"preferences":{"sync_timing":"manual"}}`)
	munin(t, exitOK, "project-update", "--dir", clone, "--seen", seen(t, clone), "--progress", "乙的進度")
	a.use(t)
	munin(t, exitOK, "project-update", "--dir", repo, "--seen", seen(t, repo), "--progress", "甲的進度")
	b.use(t)
	wantContains(t, syncNow(t, exitOK), "遠端：已同步", "待確認：1 項")
	pending := only(t, stored(t, b.library, "pending"))
	wantContains(t, pending.Body, "乙的進度")
	wantContains(t, munin(t, exitOK, "project-show", "--dir", clone), "甲的進度")
	wantContains(t, munin(t, exitOK, "memory-pending"), "乙的進度", "甲的進度", "--accept")
	munin(t, exitOK, "project-update", "--dir", clone, "--seen", seen(t, clone), "--progress", "合併後的進度")
	munin(t, exitOK, "memory-pending", "--id", pending.ID, "--seen", pending.Version(), "--current", seen(t, clone), "--accept")
	wantContains(t, munin(t, exitOK, "project-show", "--dir", clone), "乙的進度")
	wantMissing(t, syncNow(t, exitOK), "待確認：")
	wantContains(t, b.read(t, "daily/2026-01-05.md"), "甲的進度", "乙的進度")
}
