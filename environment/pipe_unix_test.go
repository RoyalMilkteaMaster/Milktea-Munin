//go:build !windows

package environment

import (
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"
)

// 盤點讀取的每一個設定檔都可能被換成具名管道。不等待，照無法讀取回報。
func TestScanDoesNotWaitForPipes(t *testing.T) {
	here, config := "wsl", ".config/"
	if Current() == "macos" {
		here, config = "macos", "Library/Application Support/"
	}
	orca := config + "orca/"
	for _, c := range []struct{ file, source, status string }{
		{".claude.json", "claude-mcp", Failed},
		{"account/.claude.json", "claude-mcp", Failed},
		{config + "Claude/claude_desktop_config.json", "claude-desktop-mcp", Failed},
		{".gemini/settings.json", "gemini-mcp", Failed},
		{".gemini/antigravity/mcp_config.json", "antigravity-mcp", Failed},
		{".codex/config.toml", "codex-mcp", Failed},
		{".codex/config.toml", "codex-plugin", Failed},
		{".claude/plugins/installed_plugins.json", "claude-plugin", Failed},
		{".claude/plugins/known_marketplaces.json", "claude-plugin", Failed},
		{".claude/skills", "claude-skill", Failed},
		{".claude/skills/munin-settings/SKILL.md", "claude-skill", Scanned}, // 分不出是不是 Munin 的入口，照常列出
		{orca + "orca-profile-index.json", "orca-setting", Failed},
		{orca + "orca-data.json", "orca-setting", Failed},
	} {
		t.Run(c.file+"／"+c.source, func(t *testing.T) {
			home, bin := t.TempDir(), t.TempDir()
			for name, value := range map[string]string{"HOME": home, "PATH": bin, "WSL_DISTRO_NAME": "Synthetic", "CLAUDE_CONFIG_DIR": filepath.Join(home, "account"), "CODEX_HOME": "", "XDG_CONFIG_HOME": "", "ORCA_CLI_COMMAND": ""} {
				t.Setenv(name, value)
			}
			fakeTool(t, bin, "powershell.exe", "USERPROFILE", "!1")
			put(t, filepath.Join(home, ".claude", "plugins", "installed_plugins.json"), `{"plugins":{}}`)
			put(t, filepath.Join(home, orca, "orca-data.json"), `{"settings":{}}`)
			path := filepath.Join(home, c.file)
			os.Remove(path)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Mkfifo(path, 0o600); err != nil {
				t.Fatal(err)
			}
			done := make(chan Inventory, 1)
			go func() { done <- ScanMachine() }()
			select {
			case found := <-done:
				if !slices.ContainsFunc(found.Sources, func(s SourceStatus) bool {
					return s.Environment == here && s.Source == c.source && s.Status == c.status
				}) {
					t.Errorf("%s 應為 %s：%+v", c.source, c.status, found.Sources)
				}
				if c.status == Scanned && !slices.ContainsFunc(found.Items, func(i Item) bool { return i.Name == "munin-settings" }) {
					t.Errorf("應列出這個 Skill：%+v", found.Items)
				}
			case <-time.After(20 * time.Second):
				t.Fatal("盤點等待具名管道")
			}
		})
	}
}
