package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 同步沿用共用寫入處的保證：起始標記、概覽保護與全有或全無，都不因內容來自其他設備而不同。

const (
	maskedKey    = pemBegin + " PRIVATE KEY-----\nU1lOVEhF\n"
	untouched    = "未套用其他設備的變更："
	maskedNotice = "PEM 的起始標記"
)

// 起始標記之後的內容仍是本機限定的內容，不因讀取不提供就失去保護，也不使整個同步停止。
func TestMaskedPrivateContentStaysPrivate(t *testing.T) {
	a, _, remote := twoDevices(t, nil)
	a.use(t)
	put(t, a, map[string]string{
		"private/topics/key.md": "# 私事\n" + maskedKey + "\n" + entryText("m-0a01", "decision", "私事", "只留在這台的合成文字", active),
		"topics/id.md":          "# 一般\n見 m-0a01\n",
		"topics/text.md":        "# 一般\n\n## 摘要\n只留在這台的合成文字\n",
		"topics/open.md":        "# 可同步\n",
	})
	out := syncNow(t, exitOK)
	wantContains(t, out, "遠端：已同步", "未納入同步：topics/id.md", "未納入同步：topics/text.md")
	wantMissing(t, out, "U1lOVEhF")
	wantContains(t, remoteFiles(t, remote), "topics/open.md")
	wantMissing(t, published(t, remote), "m-0a01", "只留在這台", "U1lOVEhF")
}

// 移入 private/ 後，標記之後的條目同樣要說明仍有副本。
func TestMaskedPrivateCopiesAreDisclosed(t *testing.T) {
	entry := entryText("m-0a02", "decision", "移入", "合成內容", active)
	a, _, _ := twoDevices(t, func(a device) { put(t, a, map[string]string{"topics/x.md": "# 一般\n\n" + entry}) })
	a.use(t)
	put(t, a, map[string]string{"topics/x.md": "# 一般\n", "private/topics/y.md": "# 私事\n" + maskedKey + "\n" + entry})
	wantContains(t, syncNow(t, exitOK), "1 項已改為本機限定")
}

// 使用者自己的提交含起始標記時，標記之後的條目仍算在歷史的副本與同步範圍內。
func TestMaskedHistoryIsStillRecognized(t *testing.T) {
	entry := entryText("m-0a04", "decision", "移入", "合成內容", active)
	d := newDevice(t, "agents-memory")
	put(t, d, map[string]string{
		"topics/x.md":     "# 一般\n" + maskedKey + "\n" + entry,
		"topics/daily.md": "# 一般\n" + maskedKey + "\n" + entryText("m-0a05", "daily", "2026-01-05", "- 進度", active),
	})
	ownGit(t, d)
	settings(t, exitOK, set("sync_content=memory-only")...)
	put(t, d, map[string]string{"topics/x.md": "# 一般\n", "private/topics/x.md": entry})
	remove(t, d, "topics/daily.md")
	wantContains(t, syncNow(t, exitOK), "1 項已改為本機限定", "2 個檔案的修改不在目前選擇的同步內容內") // 另一個是設定
}

// 其他設備在檔案中加入起始標記，不代表標記之後的條目已刪除。這台搬到別處的同一筆維持原狀，等標記移除後才送出，否則遠端會有兩筆。
func TestIncomingMarkDoesNotDeleteEntries(t *testing.T) {
	entry := entryText("m-0a06", "decision", "搬移", "合成內容", active)
	_, b, remote := twoDevices(t, func(a device) { put(t, a, map[string]string{"topics/x.md": "# 一般\n\n" + entry}) })
	clone := filepath.Join(t.TempDir(), "other")
	gitIn(t, filepath.Dir(clone), "clone", "-q", remote, clone)
	write(t, filepath.Join(clone, "topics", "x.md"), "# 一般\n"+maskedKey+"\n"+entry)
	gitIn(t, clone, "commit", "-qam", "其他工具")
	gitIn(t, clone, "push", "-q", "origin", "HEAD:main")
	b.use(t)
	put(t, b, map[string]string{"topics/x.md": "# 一般\n", "topics/y.md": entry})
	out := syncNow(t, exitOK)
	wantContains(t, out, untouched+"topics/x.md")
	wantContains(t, out, "未納入同步：topics/y.md，與未套用的 topics/x.md 有相同的條目")
	wantMissing(t, out, untouched+"topics/y.md", "待確認")
	wantTrimmed(t, b.read(t, "topics/x.md"), "# 一般\n")
	wantTrimmed(t, b.read(t, "topics/y.md"), entry)
	wantOnce(t, remote)
	write(t, filepath.Join(clone, "topics", "x.md"), "# 一般\n\n"+entry)
	gitIn(t, clone, "commit", "-qam", "移除標記")
	gitIn(t, clone, "pull", "-q", "--no-rebase", "origin", "main")
	gitIn(t, clone, "push", "-q", "origin", "HEAD:main")
	for range 2 { // 先取得，再送出原本等待的修改
		syncNow(t, exitOK)
		wantOnce(t, remote)
	}
	wantTrimmed(t, b.read(t, "topics/y.md"), entry)
	wantTrimmed(t, gitIn(t, remote, "show", "main:topics/y.md"), entry)
}

// 標記之後的範圍決定能不能說出檔名，以跳脫字元寫成時也一樣。
func TestMaskedScopeHidesTheFileName(t *testing.T) {
	a, _, _ := twoDevices(t, nil)
	a.use(t)
	memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=isolated")
	put(t, a, map[string]string{"topics/hidden.md": "# 一般\n" + maskedKey + "\n" + strings.Replace(scopedEntry("m-0a03", "SYNTHETIC"), isolatedProject, isolatedProject[:17]+`\u0061`, 1)})
	out := syncNow(t, exitOK, "--project", "none")
	wantContains(t, out, "1 個檔案受授權限制")
	wantMissing(t, out, "hidden.md", "SYNTHETIC")
}

// 這台的檔案含起始標記時，其他設備的修改與刪除都不改寫它，其他檔案照常。使用者移除整段後補上。
func TestReceivingLeavesMaskedFilesAlone(t *testing.T) {
	const name = "decisions/a.md"
	first, second := entryText("m-0b01", "decision", "甲題", "原文", active), entryText("m-0b02", "decision", "乙題", "原文", active)
	for kind, change := range map[string]func(t *testing.T, a device){
		"修改": func(t *testing.T, a device) {
			put(t, a, map[string]string{name: first + "\n" + strings.Replace(second, "原文", "新文", 1)})
		},
		"刪除": func(t *testing.T, a device) { remove(t, a, name) },
		"搬移": func(t *testing.T, a device) { put(t, a, map[string]string{name: first, "decisions/b.md": second}) },
		"清空": func(t *testing.T, a device) { put(t, a, map[string]string{name: ""}) },
	} {
		for place, mask := range map[string]string{"結尾": first + "\n" + second + "\n## 筆記\n" + maskedKey, "兩筆之間": first + "\n## 筆記\n" + maskedKey + "\n" + second} {
			for _, receive := range []string{"memory-sync", "memory-read"} {
				t.Run(kind+"/"+place+"/"+receive, func(t *testing.T) {
					a, b, remote := twoDevices(t, func(a device) { put(t, a, map[string]string{name: first + "\n" + second}) })
					a.use(t)
					change(t, a)
					put(t, a, map[string]string{"topics/open.md": "# 甲的新檔\n"})
					syncNow(t, exitOK)
					head := gitIn(t, remote, "rev-parse", "main")

					b.use(t)
					put(t, b, map[string]string{name: mask})
					for range 2 {
						out := munin(t, exitOK, receive)
						if receive == "memory-sync" {
							wantContains(t, out, "遠端：已同步", untouched+name, maskedNotice)
							wantMissing(t, out, "需要使用者決定", b.library)
						}
						wantMissing(t, out, "U1lOVEhF")
						wantTrimmed(t, b.read(t, name), mask)
						wantContains(t, b.read(t, "topics/open.md"), "甲的新檔")
						if _, err := os.Stat(filepath.Join(b.library, "decisions", "b.md")); err == nil {
							t.Error("搬移涉及的檔案應一起等待")
						}
					}
					if needed, err := keeperJobs["git-sync"].Check(context.Background()); receive == "memory-sync" && (err != nil || needed) {
						t.Errorf("等待使用者處理時沒有可做的工作：%v %v", needed, err)
					}
					syncNow(t, exitOK)
					wantTrimmed(t, gitIn(t, remote, "rev-parse", "main"), head) // 這台的舊內容不會被當成修改送出

					put(t, b, map[string]string{name: first + "\n" + second})
					wantMissing(t, syncNow(t, exitOK), untouched)
					wantSame(t, map[string]string{name: a.state(name), "b": a.state("decisions/b.md")}, map[string]string{name: b.state(name), "b": b.state("decisions/b.md")})
				})
			}
		}
	}
}

// state 是檔案內容，不存在時與空檔不同。
func (d device) state(name string) string {
	text, exists := d.text(name)
	if !exists {
		return "（不存在）"
	}
	return text
}

// 其他設備送來的檔案含起始標記或明確的憑證時不寫入，判定與保存記憶相同。
func TestReceivingRefusesMaskedAndExplicitSecrets(t *testing.T) {
	_, b, remote := twoDevices(t, nil)
	clone := filepath.Join(t.TempDir(), "other")
	gitIn(t, filepath.Dir(clone), "clone", "-q", remote, clone)
	bad := map[string]string{
		"topics/key.md":   "# 筆記\n" + maskedKey,
		"topics/wide.md":  "# 筆記\n" + strings.Replace(maskedKey, "-----BEGIN", "－－－－－ＢＥ\u200bＧＩＮ", 1),
		"topics/field.md": strings.Replace(entryText("m-0e01", "decision", "欄位", "正文", active), "user:2026-01-05", "user:"+pemBegin, 1),
		"topics/label.md": "# 筆記\n密碼：U1lOVEhF\n",
	}
	for name, text := range bad {
		write(t, filepath.Join(clone, name), text)
	}
	gitIn(t, clone, "add", ".")
	gitIn(t, clone, "commit", "-qm", "其他工具")
	gitIn(t, clone, "push", "-q", "origin", "HEAD:main")
	b.use(t)
	out := syncNow(t, exitOK) + munin(t, exitOK, "memory-read")
	for name := range bad {
		wantContains(t, out, untouched+name)
		if _, exists := b.text(name); exists {
			t.Errorf("不應寫入 %s", name)
		}
	}
	wantMissing(t, out, "U1lOVEhF")
}

// 概覽的整檔保護與 project-update 相同：這台可能放有同專案概覽的檔案含標記時，不套用其他設備的概覽。
func TestReceivingGuardsMaskedOverviews(t *testing.T) {
	const project, masked = "p-00000000000000bb", "private/notes.md"
	overview := func(body string) string {
		return strings.Replace(entryText("m-0c01", "overview", "合成專案", "- 簡介："+body, active), `["global"]`, `["project:`+project+`"]`, 1)
	}
	name := "project-overviews/" + project + ".md"
	a, b, _ := twoDevices(t, func(a device) { put(t, a, map[string]string{name: overview("原文")}) })
	b.use(t)
	put(t, b, map[string]string{masked: "# 私事\n" + maskedKey})
	wantContains(t, munin(t, exitFailed, "project-update", "--project", project, "--summary", "新"), maskedNotice) // 對照：主線的寫入也被拒

	a.use(t)
	put(t, a, map[string]string{name: overview("新文"), "topics/open.md": "# 甲的新檔\n"})
	syncNow(t, exitOK)
	b.use(t)
	out := syncNow(t, exitOK)
	wantContains(t, out, untouched+name, maskedNotice)
	wantMissing(t, out, masked)
	wantTrimmed(t, b.read(t, name), overview("原文"))
	wantContains(t, b.read(t, "topics/open.md"), "甲的新檔")

	remove(t, b, masked)
	wantMissing(t, syncNow(t, exitOK), untouched)
	wantTrimmed(t, b.read(t, name), overview("新文"))
}

// 一個檔案無法寫入時，這次的檔案都不變更，也不留下暫存檔與目錄。排除後重新同步即可。
func TestReceivingIsAllOrNothing(t *testing.T) {
	a, b, _ := twoDevices(t, func(a device) {
		put(t, a, map[string]string{"decisions/a.md": "# 原文\n", "topics/gone.md": "# 待刪\n", "zz/z.md": "# 原文\n"})
	})
	a.use(t)
	remove(t, a, "topics/gone.md")
	put(t, a, map[string]string{"decisions/a.md": "# 新文\n", "new/deep/n.md": "# 新檔\n", "zz/z.md": "# 新文\n", "zz/empty.md": ""})
	syncNow(t, exitOK)

	b.use(t)
	folder := filepath.Join(b.library, "zz")
	if err := os.Chmod(folder, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(folder, 0o700) })
	if os.WriteFile(filepath.Join(folder, "probe"), nil, 0o600) == nil {
		t.Skip("以系統管理員執行時仍可寫入")
	}
	files := func() map[string]string {
		found := snapshot(t, b.library)
		for name := range found {
			if strings.HasPrefix(name, ".git/") {
				delete(found, name)
			}
		}
		return found
	}
	before := files()
	wantContains(t, syncNow(t, exitFailed), "遠端：尚未同步", "重新同步即可續做")
	wantSame(t, before, files())
	if _, err := os.Stat(filepath.Join(b.library, "new")); err == nil {
		t.Error("失敗時不應留下目錄")
	}

	if err := os.Chmod(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	wantContains(t, syncNow(t, exitOK), "遠端：已同步")
	wantTrimmed(t, b.read(t, "decisions/a.md"), "# 新文\n")
	wantTrimmed(t, b.read(t, "new/deep/n.md"), "# 新檔\n")
	if text, exists := b.text("zz/empty.md"); !exists || text != "" {
		t.Error("空檔也要寫入")
	}
	if _, err := os.Stat(filepath.Join(b.library, "topics")); err == nil {
		t.Error("刪除後不留下空目錄")
	}
}

// 需求備份的輸出不經過遮蔽，之後的同步結果仍須遮蔽。
func TestSyncAfterABackupIsMasked(t *testing.T) {
	m := newMachine(t, apt("needed", "1.0"))
	m.apply(exitOK, "items:\n  - id: apt:needed\n    category: required\n    purpose: 合成用途\n")
	library := m.path("agents-memory")
	secret := "password=U1lOVEhVElDVEVT"
	private := filepath.Join(library, "private", secret+".md")
	write(t, private, "\xff\n") // 讀不到本機限定的內容時，同步的錯誤會寫出檔名
	munin(t, exitFailed, "memory-sync")
	if out := m.apply(exitOK, "items:\n  - id: apt:needed\n    category: optional\n    purpose: 合成用途\n    scope: common\n"); !strings.Contains(out, "同步：") || strings.Contains(out, "U1lO") {
		t.Errorf("同步結果未遮蔽或沒有輸出：\n%s", out)
	}
}

// 同一個記憶衝突由待確認記憶告知一次，不再計入同步。設定的衝突仍由同步告知。
func TestMemoryConflictIsAnnouncedOnce(t *testing.T) {
	entry := func(body string) string { return entryText("m-0d01", "decision", "同題", body, active) }
	a, b, _ := twoDevices(t, func(a device) { put(t, a, map[string]string{"decisions/a.md": entry("原文")}) })
	a.use(t)
	put(t, a, map[string]string{"decisions/a.md": entry("甲的版本"), "settings.json": `{"preferences":{"write_density":"full"}}`})
	syncNow(t, exitOK)
	b.use(t)
	put(t, b, map[string]string{"decisions/a.md": entry("乙的版本")})
	wantContains(t, syncNow(t, exitOK), "待確認：1 項")
	out := munin(t, exitOK, "notices")
	wantContains(t, out, "待決：記憶待確認 1 項")
	wantMissing(t, out, "待決：同步")
	if outcome, err := keeperJobs["git-sync"].Run(context.Background()); err != nil || outcome.Decisions != 0 {
		t.Errorf("Keeper 不應重複計算記憶的衝突：%+v %v", outcome, err)
	}

	put(t, b, map[string]string{"settings.json": `{"preferences":{"write_density":"minimal"}}`})
	a.use(t)
	put(t, a, map[string]string{"settings.json": `{"preferences":{"write_density":"balanced"}}`})
	syncNow(t, exitOK)
	b.use(t)
	wantContains(t, syncNow(t, exitOK), "待確認：2 項")
	wantContains(t, munin(t, exitOK, "notices"), "待決：同步 1 項")
}
