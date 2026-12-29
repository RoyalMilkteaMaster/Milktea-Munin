package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"milktea-munin/environment"
	"milktea-munin/memory"
)

// 使用者指定的檔案與 Munin 的狀態檔被換成具名管道時，命令不等待，照各自讀不到的方式回報。
// makePipe 發現等待時會放行並記下，因此卡住時失敗，不會掛住整個套件。
func TestCommandsDoNotWaitForPipes(t *testing.T) {
	if !hasPipes {
		t.Skip("沒有具名管道的檔案")
	}
	const refused = "不是一般檔案"
	const argument = "指定的檔案"
	state := func(name string) string { return filepath.Join(".munin", filepath.FromSlash(name)) }
	library := func(name string) string { return filepath.Join("agents-memory", filepath.FromSlash(name)) }
	device := "本機設備識別"
	for _, c := range []struct {
		file string // 換成具名管道的檔案，相對於家目錄
		args []string
		code int
		want string // 輸出須包含的說明
	}{
		{argument, []string{"requirement-setup", "--apply", argument}, exitFailed, refused},
		{argument, []string{"requirement-backup", "--apply", argument}, exitFailed, refused},
		{argument, []string{"requirement-backup", "--list", argument}, exitFailed, refused},
		{state("environment/baseline.json"), []string{"requirement-backup"}, exitFailed, refused},
		{state("environment/setup.json"), []string{"requirement-setup"}, exitFailed, refused},
		{library("environment/common/requirements.yaml"), []string{"requirement-backup"}, exitFailed, refused},
		{library("environment/common/requirements.yaml"), []string{"requirement-setup"}, exitFailed, refused},
		{library("environment/profiles/synthetic.yaml"), []string{"requirement-backup", "--profile", "synthetic"}, exitFailed, refused},
		{library("environment/profiles/synthetic.yaml"), []string{"requirement-setup", "--profile", "synthetic"}, exitFailed, refused},
		{"munin_v1.0.0_linux_amd64.zip", []string{"release-check-package", "munin_v1.0.0_linux_amd64.zip"}, exitFailed, refused},
		{state("update/state.json"), []string{"settings"}, exitOK, "無法讀取更新狀態"},
		{state("update/state.json"), []string{"notices"}, exitOK, ""},
		{state("notices.json"), []string{"notices"}, exitOK, ""}, // 紀錄可重建，重新告知
		{state("device.json"), []string{"keeper-status"}, exitFailed, refused},
		{state("device.json"), []string{"keeper-run", "--scheduler", "orca"}, exitFailed, ""},
		{state("device.json"), []string{"settings"}, exitFailed, refused},
		{state("device.json"), []string{"settings", "--set", "keeper=off"}, exitFailed, refused},
		{state("device.json"), []string{"memory-sync"}, exitFailed, "無法準備同步"}, // 同步的錯誤只輸出固定分類，見 docs/git-sync.md
		{state("keeper/state.json"), []string{"keeper-status"}, exitFailed, refused},
		{state("keeper/state.json"), []string{"keeper-run", "--scheduler", "orca"}, exitFailed, ""},
		{state("keeper/state.json"), []string{"keeper-done", memory.TidyConflicts}, exitFailed, refused},
		{state("keeper/state.json"), []string{"settings"}, exitFailed, refused},
		{state("keeper/state.json"), []string{"notices"}, exitOK, ""},
		{state("logs/keeper.jsonl"), []string{"keeper-run", "--scheduler", "orca"}, exitFailed, ""},
		{library("keeper.json"), []string{"keeper-status"}, exitOK, refused},
		{library("keeper.json"), []string{"keeper-run", "--scheduler", "orca"}, exitFailed, ""},
		{library("keeper.json"), []string{"settings", "--set", "keeper.manager=this", "--confirm"}, exitFailed, refused},
		{library("keeper-devices/" + device + ".json"), []string{"keeper-run", "--scheduler", "orca"}, exitOK, ""}, // 換成目前的紀錄
		{library("keeper-devices/d-0123456789abcdef.json"), []string{"requirement-setup"}, exitOK, refused},
	} {
		t.Run(strings.Join(c.args, " ")+"／"+filepath.ToSlash(c.file), func(t *testing.T) {
			f := newKeeperFixture(t, memory.TidyConflicts)
			(&machine{t: t, home: f.home, items: []environment.Item{apt("ripgrep", "14.1.0")}}).use()
			f.add("PREFERENCES.md", item(1, "瀏覽器", "preference", `"global"`, "active", "", "甲的正文"))
			f.add("PREFERENCES.md", item(2, "瀏覽器", "preference", `"global"`, "active", "", "乙的正文"))
			file := c.file
			if strings.Contains(file, device) {
				own, err := filepath.Glob(filepath.Join(f.library, "keeper-devices", "d-*.json"))
				if err != nil || len(own) != 1 {
					t.Fatalf("前提不成立：%v %v", own, err)
				}
				file = library("keeper-devices/" + filepath.Base(own[0]))
			} else if strings.Contains(file, "keeper-devices") { // 換機：只有另一台啟用，這台沒有設定過
				write(t, filepath.Join(f.library, "environment", "common", "requirements.yaml"), "version: 1\n")
				if err := os.RemoveAll(filepath.Join(f.library, "keeper-devices")); err != nil {
					t.Fatal(err)
				}
				if err := memory.UpdateConfig(filepath.Join(f.home, ".munin"), func(config map[string]json.RawMessage) error {
					delete(config, "keeper")
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			path := filepath.Join(f.home, file)
			os.Remove(path)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			stop := makePipe(t, path)
			code, out := call(c.args...)
			if stop() {
				t.Error("等待具名管道")
			}
			if code != c.code || !strings.Contains(out, c.want) {
				t.Errorf("結束碼 %d，預期 %d 並說明「%s」：\n%s", code, c.code, c.want, out)
			}
		})
	}
	for _, args := range [][]string{{"requirement-setup", "--apply"}, {"requirement-backup", "--apply"}, {"requirement-backup", "--list"}} {
		newMachine(t, apt("ripgrep", "14.1.0"))
		if code, out := call(append(args, os.DevNull)...); code != exitFailed || !strings.Contains(out, refused) {
			t.Errorf("%v 裝置檔：結束碼 %d\n%s", args, code, out)
		}
	}
}

// 平台設定、指引、Skill 與已安裝的流程被換成具名管道時，安裝命令不等待，也不當成空白或不存在而覆寫。
func TestPlatformInstallDoesNotWaitForPipes(t *testing.T) {
	if !hasPipes {
		t.Skip("沒有具名管道的檔案")
	}
	const refused = "不是一般檔案"
	const flow = ".munin/app/skills/munin-settings/SKILL.md"
	claude, claudeDownload := connected(t)
	codex := newCodexUser(t)
	codex.run(filepath.Join(codex.download, exeFile()), exitOK, "memory-init")
	codex.install(exitOK, "--connect", "default")
	inCodex := func(name string) string { return ".codex/" + name }
	for _, c := range []struct {
		run  func(exe string, wantCode int, args ...string) string
		home string
		exe  string
		args []string
		file string // 換成具名管道的檔案，相對於家目錄
		code int
		want string
	}{
		{claude.run, claude.home, claude.installed(), []string{"claude-install", "--connect", "default"}, ".claude/CLAUDE.md", exitFailed, refused},
		{claude.run, claude.home, claude.installed(), []string{"claude-install", "--connect", "default"}, ".claude/settings.json", exitFailed, refused},
		{claude.run, claude.home, claude.installed(), []string{"claude-install"}, ".claude/skills/munin-settings/SKILL.md", exitFailed, refused},
		{claude.run, claude.home, claude.installed(), []string{"claude-install"}, flow, exitFailed, refused},
		{claude.run, claude.home, claudeDownload, []string{"claude-install"}, "Downloads/munin-v1.0.0/skills/munin-settings/SKILL.md", exitFailed, refused},
		{codex.run, codex.home, codex.app(), []string{"codex-install", "--connect", "default"}, inCodex("AGENTS.md"), exitFailed, refused},
		{codex.run, codex.home, codex.app(), []string{"codex-install", "--connect", "default"}, inCodex("AGENTS.override.md"), exitFailed, refused},
		{codex.run, codex.home, codex.app(), []string{"codex-install", "--connect", "default"}, inCodex("config.toml"), exitFailed, refused},
		{codex.run, codex.home, codex.app(), []string{"codex-install"}, inCodex("skills/munin-settings/SKILL.md"), exitFailed, refused},
		{codex.run, codex.home, codex.app(), []string{"codex-install"}, inCodex("skills/munin-settings/agents/openai.yaml"), exitFailed, refused},
		{codex.run, codex.home, codex.app(), []string{"codex-install"}, inCodex("skills/my-skill/SKILL.md"), exitOK, ""}, // Codex 同樣不會載入
		{codex.run, codex.home, codex.app(), []string{"codex-install"}, flow, exitFailed, refused},
	} {
		t.Run(strings.Join(c.args, " ")+"／"+c.file, func(t *testing.T) {
			claude.t, codex.t = t, t
			path := filepath.Join(c.home, filepath.FromSlash(c.file))
			saved := path + ".synthetic-saved"
			if err := os.Rename(path, saved); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			defer func() {
				os.Remove(path)
				os.Rename(saved, path)
			}()
			stop := makePipe(t, path)
			defer func() {
				if stop() {
					t.Error("等待具名管道")
				}
			}()
			out := c.run(c.exe, c.code, c.args...)
			if !strings.Contains(out, c.want) {
				t.Errorf("應說明「%s」：\n%s", c.want, out)
			}
			if info, err := os.Lstat(path); err != nil || info.Mode()&os.ModeNamedPipe == 0 {
				t.Errorf("具名管道被取代：%v %v", info, err)
			}
		})
	}
}
