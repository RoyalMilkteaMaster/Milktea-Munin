package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
)

func memoryAccess(t *testing.T, wantCode int, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	if code := run(append([]string{"memory-access"}, args...), &out, &out); code != wantCode {
		t.Fatalf("結束碼 %d，預期 %d\n%s", code, wantCode, out.String())
	}
	return out.String()
}

func TestAccessLimitsFromCommandLine(t *testing.T) {
	home := newUser(t)
	t.Setenv("MUNIN_EPHEMERAL", "0")
	memoryInit(t, exitOK)
	chat := []string{"--ai", "codex", "--account", "codex/work", "--project", "p-a", "--environment", "wsl"}
	wantContains(t, memoryAccess(t, exitOK, chat...), "目前授權：read-write")

	wantContains(t, memoryAccess(t, exitOK, "--limit", "account:codex/work=read-only"), "已更新", "既有對話", "Git 歷史")
	wantContains(t, memoryAccess(t, exitOK, chat...), "目前授權：read-only")
	wantContains(t, memoryAccess(t, exitOK), "目前授權：read-only", "無法辨識帳號")
	memoryAccess(t, exitOK, "--limit", "project:p-a=isolated")
	out := memoryAccess(t, exitOK, chat...)
	wantContains(t, out, "目前授權：isolated")
	if strings.Contains(out, "p-a") {
		t.Errorf("一般查詢不應列出受限對象：\n%s", out)
	}
	wantContains(t, memoryAccess(t, exitOK, "--list"), "account:codex/work=read-only", "project:p-a=isolated", "隨拋聊天：read-only")

	// 放寬須確認，確認前不變更。
	before := snapshot(t, home)
	wantContains(t, memoryAccess(t, exitNeedsConfirm, "--limit", "project:p-a=read-write"), "尚未變更任何資料", "--confirm")
	memoryAccess(t, exitUsage, "--limit", "project:p-a")
	memoryAccess(t, exitUsage, "--limit", "project:p-a=readonly")
	memoryAccess(t, exitUsage, "--ephemeral", "maybe")
	memoryAccess(t, exitUsage, "--confirm")
	memoryAccess(t, exitUsage, "extra")
	memoryAccess(t, exitFailed, "--limit", "projct:p-a=isolated")
	wantSame(t, before, snapshot(t, home))
	memoryAccess(t, exitOK, "--limit", "project:p-a=read-write", "--confirm")
	wantContains(t, memoryAccess(t, exitOK, chat...), "目前授權：read-only")
	wantContains(t, memoryInit(t, exitOK), "新增：無")
	list := memoryAccess(t, exitOK, "--list")
	wantContains(t, list, "account:codex/work=read-only", "受限期間")
	for _, period := range []string{`project:p-a：\d{4}-\d\d-\d\d \d\d:\d\d:\d\d 至 \d{4}-`, `account:codex/work：\d{4}-\d\d-\d\d \d\d:\d\d:\d\d 至 仍受限`} {
		if !regexp.MustCompile(period).MatchString(list) {
			t.Errorf("沒有列出受限期間 %s：\n%s", period, list)
		}
	}
}

func TestEphemeralChatFromCommandLine(t *testing.T) {
	newUser(t)
	memoryInit(t, exitOK)
	t.Setenv("MUNIN_EPHEMERAL", "1")
	wantContains(t, memoryAccess(t, exitOK, "--conversation", "chat-1"), "目前授權：read-only")
	memoryAccess(t, exitOK, "--ephemeral", "isolated")
	wantContains(t, memoryAccess(t, exitOK, "--conversation", "chat-2"), "目前授權：isolated")
	memoryAccess(t, exitNeedsConfirm, "--ephemeral", "read-write")
	memoryAccess(t, exitOK, "--ephemeral", "read-write", "--confirm")
	wantContains(t, memoryAccess(t, exitOK, "--conversation", "chat-3"), "目前授權：read-write")
	wantContains(t, memoryAccess(t, exitOK, "--conversation", "chat-2"), "目前授權：isolated")

	// 未提供標識時回報限制，指定的工作目錄可作為另一種標識。
	t.Setenv("MUNIN_EPHEMERAL", "")
	wantContains(t, memoryAccess(t, exitOK), "目前授權：read-write", "環境未提供隨拋標識")
	memoryAccess(t, exitOK, "--ephemeral", "read-only")
	scratch := t.TempDir()
	memoryAccess(t, exitOK, "--ephemeral-dir", scratch)
	t.Chdir(scratch)
	wantContains(t, memoryAccess(t, exitOK, "--conversation", "chat-4"), "目前授權：read-only")
	t.Chdir(filepath.Dir(scratch))
	wantContains(t, memoryAccess(t, exitOK, "--conversation", "chat-5"), "目前授權：read-write")
	memoryAccess(t, exitNeedsConfirm, "--remove-ephemeral-dir", scratch)
	memoryAccess(t, exitOK, "--remove-ephemeral-dir", scratch, "--confirm")
	list := memoryAccess(t, exitOK, "--list")
	wantContains(t, list, "隨拋工作目錄：無")
	// 受限過的期間仍列出。隨拋聊天預設唯讀，不知道何時開始。
	for _, period := range []string{`隨拋聊天：開始時間不明 至 \d{4}-`, `隨拋聊天：\d{4}-\S+ \S+ 至 仍受限`, "隨拋工作目錄 " + regexp.QuoteMeta(scratch) + `：\d{4}-\S+ \S+ 至 \d{4}-`} {
		if !regexp.MustCompile(period).MatchString(list) {
			t.Errorf("沒有列出受限期間 %s：\n%s", period, list)
		}
	}
}

// 兩個程序同時收緊授權時，回報成功的限制都要保留。
func TestConcurrentLimitsAreKept(t *testing.T) {
	newUser(t)
	memoryInit(t, exitOK)
	var wait sync.WaitGroup
	for i := range 20 {
		wait.Go(func() {
			var out bytes.Buffer
			if code := run([]string{"memory-access", "--limit", fmt.Sprintf("project:p-%d=isolated", i)}, &out, &out); code != exitOK {
				t.Errorf("結束碼 %d：%s", code, out.String())
			}
		})
	}
	wait.Wait()
	list := memoryAccess(t, exitOK, "--list")
	for i := range 20 {
		wantContains(t, list, fmt.Sprintf("project:p-%d=isolated\n", i))
	}
}

func TestEquivalentTargetsAreTheSameLimit(t *testing.T) {
	home := newUser(t)
	t.Setenv("MUNIN_EPHEMERAL", "0")
	memoryInit(t, exitOK)
	chat := []string{"--ai", "codex", "--account", "codex/work", "--project", "p-a", "--environment", "wsl"}
	memoryAccess(t, exitOK, "--limit", "Project: P-A=isolated")
	memoryAccess(t, exitOK, "--limit", "project:p-a=read-write", "--confirm")
	if out := memoryAccess(t, exitOK, "--list"); strings.Contains(strings.ToLower(out), "p-a=") { // 受限過的期間仍會列出
		t.Errorf("解除後仍有等價的限制：\n%s", out)
	}
	wantContains(t, memoryAccess(t, exitOK, chat...), "目前授權：read-write")

	// 手動編輯留下的等價寫法取最嚴，也能一次解除。
	write(t, filepath.Join(home, ".munin", "config.json"), `{"access_limits": {"Project:P-A": "read-only", "project:p-a": "isolated"}}`)
	wantContains(t, memoryAccess(t, exitOK, chat...), "目前授權：isolated")
	wantContains(t, memoryAccess(t, exitNeedsConfirm, "--limit", "PROJECT:p-a=read-only"), "尚未變更任何資料")
	memoryAccess(t, exitOK, "--limit", "PROJECT:p-a=read-write", "--confirm")
	wantContains(t, memoryAccess(t, exitOK, chat...), "目前授權：read-write")

	// 隨拋工作目錄以實際位置比對，經連結加入後可用原路徑移除。
	scratch, link := t.TempDir(), filepath.Join(home, "link")
	if err := os.Symlink(scratch, link); err != nil {
		t.Skip("無法建立符號連結")
	}
	memoryAccess(t, exitOK, "--ephemeral-dir", link)
	memoryAccess(t, exitOK, "--ephemeral-dir", scratch)
	memoryAccess(t, exitOK, "--remove-ephemeral-dir", scratch, "--confirm")
	wantContains(t, memoryAccess(t, exitOK, "--list"), "隨拋工作目錄：無")
}

// 使用者明確指定的每個路徑都要保留，連結之後移動也不影響其他路徑。
func TestEphemeralDirsSurviveMovedLinks(t *testing.T) {
	home := newUser(t)
	memoryInit(t, exitOK)
	scratch, alias := t.TempDir(), filepath.Join(home, "alias")
	if err := os.Symlink(scratch, alias); err != nil {
		t.Skip("無法建立符號連結")
	}
	memoryAccess(t, exitOK, "--ephemeral", "isolated", "--ephemeral-dir", alias, "--ephemeral-dir", scratch, "--ephemeral-dir", scratch)
	if _, out, _ := strings.Cut(memoryAccess(t, exitOK, "--list"), "隨拋工作目錄："); strings.Count(out, scratch) != 1 {
		t.Errorf("應保留明確指定的路徑，且相同路徑只列一次：\n%s", out)
	}
	t.Chdir(scratch)
	wantContains(t, memoryAccess(t, exitOK), "目前授權：isolated")
	if err := os.Rename(alias, alias+"-moved"); err != nil {
		t.Fatal(err)
	}
	wantContains(t, memoryAccess(t, exitOK), "目前授權：isolated")
}
