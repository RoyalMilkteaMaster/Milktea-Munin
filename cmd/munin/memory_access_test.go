package main

import (
	"bytes"
	"path/filepath"
	"strings"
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
	wantContains(t, memoryAccess(t, exitOK, "--list"), "account:codex/work=read-only")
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
	if out := memoryAccess(t, exitOK, "--list"); strings.Contains(out, scratch) {
		t.Errorf("隨拋工作目錄未移除：\n%s", out)
	}
}
