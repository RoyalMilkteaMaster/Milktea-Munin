package main

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"milktea-munin/environment"
	"milktea-munin/keeper"
)

// target 是要建置的電腦。安裝指令只會改動合成的盤點內容，不執行任何真實程式。
type target struct {
	*machine
	ran     []string                // 執行過的指令，前面加上環境
	effects map[string]func() error // 指令內容片段對應的結果，沒有列出的一律失敗
	status  map[string]error        // 登入檢查的結果，沒有列出表示已登入
	entries map[string]keeper.Entry // 排程中的項目
}

func newTarget(t *testing.T, items ...environment.Item) *target {
	t.Helper()
	p := &target{machine: newMachine(t, items...), effects: map[string]func() error{}, status: map[string]error{}, entries: map[string]keeper.Entry{}}
	runner, schedulers := runCommand, keeperSchedulers
	t.Cleanup(func() { runCommand, keeperSchedulers = runner, schedulers })
	keeperSchedulers = func() []keeper.Scheduler { return []keeper.Scheduler{memoryScheduler(p.entries)} }
	runCommand = func(_ context.Context, env string, command []string, terminal bool) error {
		line := env + " " + strings.Join(command, " ")
		if strings.HasSuffix(line, " status") {
			return p.status[line]
		}
		if terminal {
			line += "（本人操作）"
		}
		p.ran = append(p.ran, line)
		for part, effect := range p.effects {
			if strings.Contains(line, part) {
				return effect()
			}
		}
		return errors.New("合成的安裝失敗")
	}
	return p
}

// installs 表示指令成功後，盤點會看到 item。
func (p *target) installs(part string, item environment.Item) {
	p.effects[part] = func() error {
		p.items = slices.DeleteFunc(p.items, func(i environment.Item) bool { return i.ID == item.ID && i.Environment == item.Environment })
		p.items = append(p.items, item)
		return nil
	}
}

func (p *target) setup(wantCode int, args ...string) string {
	p.t.Helper()
	p.ran = nil
	var out bytes.Buffer
	if code := run(append([]string{"requirement-setup"}, args...), &out, &out); code != wantCode {
		p.t.Fatalf("結束碼 %d，預期 %d\n%s", code, wantCode, out.String())
	}
	return out.String()
}

func (p *target) confirm(wantCode int, confirmation string, args ...string) string {
	p.t.Helper()
	path := filepath.Join(p.t.TempDir(), "confirmed.yaml")
	write(p.t, path, confirmation)
	return p.setup(wantCode, append([]string{"--apply", path}, args...)...)
}

// library 放入舊電腦帶來的私人資料，回傳接入它所需的參數。
func (p *target) library(files map[string]string) []string {
	p.t.Helper()
	for name, content := range files {
		write(p.t, p.path("agents-memory", name), content)
	}
	return []string{"--data-root", p.path("agents-memory"), "--confirm"}
}

func (p *target) wantRan(want ...string) {
	p.t.Helper()
	if !slices.Equal(p.ran, want) {
		p.t.Fatalf("執行的指令：\n%s\n預期：\n%s", strings.Join(p.ran, "\n"), strings.Join(want, "\n"))
	}
}

type memoryScheduler map[string]keeper.Entry

func (memoryScheduler) Name() string                        { return "synthetic" }
func (memoryScheduler) Available(keeper.Entry) error        { return nil }
func (s memoryScheduler) Install(e keeper.Entry) error      { s[e.ID] = e; return nil }
func (s memoryScheduler) Remove(id string) error            { delete(s, id); return nil }
func (s memoryScheduler) Installed(id string) (bool, error) { _, ok := s[id]; return ok, nil }

func npm(name, version string) environment.Item {
	return environment.Item{ID: "npm:" + name, Name: name, Kind: "cli", Environment: "wsl", Version: version, Source: "npm:" + name}
}

func gitConfig(name, value string) environment.Item {
	return environment.Item{ID: "git-config:" + name, Name: name, Kind: "git", Environment: "wsl", Value: value, Source: "git-config:" + name}
}

const requirementsFile = "environment/common/requirements.yaml"

// oldComputer 是舊電腦確認過的合成需求，涵蓋每一種分類與處理方式。
const oldComputer = `version: 1
items:
  - {id: "npm:needed", name: needed, kind: cli, purpose: 必要工具, source: "npm:needed", category: required, environments: [wsl], version: ">=2,<3"}
  - {id: "npm:present", name: present, kind: cli, purpose: 已安裝的工具, source: "npm:present", category: required, environments: [wsl], version: ">=1.2"}
  - {id: "winget:Synthetic.Editor", name: Editor, kind: app, purpose: 編輯文件, source: "winget:Synthetic.Editor", category: optional, recommended: true, environments: [windows]}
  - {id: "npm:extra", name: extra, kind: cli, purpose: 其他工具, source: "npm:extra", category: optional, environments: [wsl]}
  - {id: "npm:project-only", name: project-only, kind: cli, purpose: 特定專案, source: "npm:project-only", category: project, environments: [wsl]}
  - {id: "npm:noise", category: ignored}
  - {id: "cask:mac-tool", name: mac-tool, kind: app, purpose: 只在 Mac 使用, source: "cask:mac-tool", category: required, environments: [macos]}
  - {id: "user:Portal", name: Portal, kind: app, purpose: 官方下載, source: "https://portal.example.com", category: required, environments: [windows]}
  - {id: "apt:ripgrep", name: ripgrep, kind: cli, purpose: 搜尋文字, source: "apt:ripgrep", category: required, environments: [wsl]}
`

// A11：先列建議清單且不變更資料，確認後部分失敗，重跑只補缺項。
func TestSetupConfirmsThenOnlyFillsGaps(t *testing.T) {
	p := newTarget(t, npm("present", "1.10.0"))
	p.library(map[string]string{requirementsFile: oldComputer})
	before := snapshot(t, p.home)
	wantContains(t, p.setup(exitNeedsConfirm), "本人的記憶庫嗎")
	location := []string{"--data-root", p.path("agents-memory"), "--confirm"}
	out := p.setup(exitNeedsConfirm, location...)
	wantContains(t, out, "尚未變更任何資料",
		"[v] npm:needed（wsl）", "[v] winget:Synthetic.Editor（windows）", "[ ] npm:extra（wsl）",
		"npm:project-only", "npm:noise", "cask:mac-tool｜只在 Mac 使用｜只適用 macos",
		"user:Portal（windows）", "https://portal.example.com", "sudo apt-get install -y ripgrep",
		"install:\n  - \"npm:needed\"\n  - \"winget:Synthetic.Editor\"\n  - \"apt:ripgrep\"\n")
	p.wantRan()
	wantSame(t, before, snapshot(t, p.home))

	p.installs("npm install -g needed@>= 2 < 3", npm("needed", "2.4.0"))
	selected := `install: ["npm:needed", "winget:Synthetic.Editor", "apt:ripgrep"]`
	out = p.confirm(exitFailed, selected, location...)
	p.wantRan("wsl npm install -g needed@>= 2 < 3", "windows winget install --id Synthetic.Editor --exact --disable-interactivity")
	wantContains(t, out, "本次完成：\n  - npm:needed", "已符合，未重裝：\n  - npm:present",
		"失敗，重跑會再處理：\n  - winget:Synthetic.Editor", "需本人授權：\n  - apt:ripgrep", "sudo apt-get install -y ripgrep",
		"略過，未勾選：\n  - npm:extra", "專案限定，延後處理：\n  - npm:project-only", "不相容：\n  - cask:mac-tool", "需人工處理：\n  - user:Portal")

	// 使用者自行完成授權與人工項目，重跑只補失敗的一項。
	p.items = append(p.items, apt("ripgrep", "14.1.0"))
	wantContains(t, p.setup(exitNeedsConfirm), "[v] winget:Synthetic.Editor（windows）", "上次失敗", "[ ] npm:extra（wsl）")
	p.installs("winget install --id Synthetic.Editor", winget("Synthetic.Editor", "Editor"))
	out = p.confirm(exitOK, selected+"\ndone: [\"user:Portal\"]\n")
	p.wantRan("windows winget install --id Synthetic.Editor --exact --disable-interactivity")
	wantContains(t, out, "本次完成：\n  - winget:Synthetic.Editor", "本人回報已完成")

	out = p.confirm(exitOK, selected)
	p.wantRan()
	if strings.Contains(out, "本次完成") || strings.Contains(out, "需人工處理：") {
		t.Fatalf("沒有缺項時不應再處理：\n%s", out)
	}
	if got := p.read("agents-memory", requirementsFile); got != oldComputer {
		t.Fatalf("建置不應改動可攜需求：\n%s", got)
	}
}

// 可只裝必要或自行挑選。確認檔有任何不認得的內容時全部不執行。
func TestSetupInstallsOnlyWhatIsConfirmed(t *testing.T) {
	p := newTarget(t)
	location := p.library(map[string]string{requirementsFile: oldComputer})
	before := snapshot(t, p.path("agents-memory"))
	for _, refused := range []string{`install: ["npm:needed", "npm:unlisted"]`, "install: [\"npm:needed\"]\nrestore: [memory]", "everything: true"} {
		p.confirm(exitFailed, refused, location...)
		p.wantRan()
	}
	wantContains(t, p.confirm(exitOK, "", location...), "略過，未勾選：\n  - npm:needed（wsl）")
	p.wantRan()
	wantContains(t, p.setup(exitNeedsConfirm), "[ ] npm:needed（wsl）", "install: []") // 上次沒有勾選的不再預選

	p.installs("needed@", npm("needed", "2.0.0"))
	p.installs("present@", npm("present", "1.2"))
	p.confirm(exitOK, `install: ["npm:needed", "npm:present"]`) // 只裝必要，沿用已接入的位置
	p.wantRan("wsl npm install -g needed@>= 2 < 3", "wsl npm install -g present@>= 1.2")

	p.installs("extra", npm("extra", "1.0"))
	p.confirm(exitOK, `install: ["npm:extra", "npm:project-only", "npm:noise", "cask:mac-tool"]`) // 自行挑選
	p.wantRan("wsl npm install -g extra")
	wantSame(t, before, snapshot(t, p.path("agents-memory")))
}

func TestSetupReportsMissingPrivateSource(t *testing.T) {
	p := newTarget(t)
	before := snapshot(t, p.home)
	wantContains(t, p.setup(exitNeedsConfirm), "缺少私人來源", "agents-memory", "舊電腦")
	p.confirm(exitFailed, "install: []")
	wantSame(t, before, snapshot(t, p.home))

	// 只有個別清單時列出名稱，由使用者指定要沿用哪一份。
	location := p.library(map[string]string{"environment/profiles/laptop.yaml": strings.Replace(oldComputer, "version: 1", "version: 1\nbase: none", 1)})
	wantContains(t, p.setup(exitNeedsConfirm, location...), "缺少私人來源", "laptop")
	p.setup(exitFailed, append(location, "--profile", "desktop")...)
	wantContains(t, p.setup(exitNeedsConfirm, append(location, "--profile", "laptop")...), "independent", "[v] npm:needed")
}

// 沿用已符合的版本與既有設定。更新、降版與其他安裝方式分開處理。
func TestSetupKeepsWhatAlreadyWorks(t *testing.T) {
	command := environment.Item{ID: "command:node", Name: "node", Kind: "language", Environment: "wsl", Version: "22.1.0"}
	p := newTarget(t, command, npm("old", "1.9.0"), npm("new", "3.0"), npm("odd", "nightly"), apt("jq", "1:1.7.1-3"),
		environment.Item{ID: "command:tmux", Name: "tmux", Kind: "terminal", Environment: "wsl", Version: "3.0"},
		environment.Item{ID: "command:claude", Name: "claude", Kind: "ai", Environment: "wsl", Version: "2.1"},
		gitConfig("pull.rebase", "false"))
	item := func(id, extra string) string {
		return "  - {id: \"" + id + "\", name: x, kind: cli, purpose: 測試, source: \"" + id + "\", category: required, environments: [wsl]" + extra + "}\n"
	}
	location := p.library(map[string]string{requirementsFile: "version: 1\nitems:\n" +
		item("npm:node", `, version: ">=20"`) + item("npm:old", `, version: ">=1.10"`) + item("npm:new", `, version: ">=1,<3"`) +
		item("npm:odd", `, version: ">=1"`) + item("apt:jq", `, version: ">=1.7"`) + item("apt:tmux", `, version: ">=3.4"`) +
		item("npm:@anthropic-ai/claude-code", "") + item("git-config:pull.rebase", `, value: "true"`) + item("git-config:fetch.prune", `, value: "true"`) +
		item("brew:pinned", `, version: "=1.2"`) + item("orca-setting:theme", `, value: dark`) + item("wsl:Synthetic", "")})
	out := p.setup(exitNeedsConfirm, location...)
	wantContains(t, out,
		"[v] npm:old（wsl）｜測試｜已安裝 1.9.0，需求為 >=1.10，將更新",
		"[ ] git-config:pull.rebase（wsl）｜測試｜目前為 false，需求為 true，勾選才會改寫",
		"[v] git-config:fetch.prune", "npm:new（wsl）｜測試｜已安裝 3.0，需求為 >=1,<3，需要降版", "npm:odd（wsl）｜測試｜已安裝 nightly", "請本人確認版本",
		"apt:tmux（wsl）｜測試｜已安裝 3.0，需求為 >=3.4，由其他方式安裝", "brew 只能安裝最新版", "設定為 dark", "wsl --install -d Synthetic",
		"已符合，未重裝：\n  - npm:node（wsl）｜測試\n  - apt:jq（wsl）｜測試\n  - npm:@anthropic-ai/claude-code（wsl）")

	p.installs("old@", npm("old", "1.10.0"))
	p.installs("fetch.prune", gitConfig("fetch.prune", "true"))
	p.installs("pull.rebase", gitConfig("pull.rebase", "true"))
	p.confirm(exitOK, `install: ["npm:old", "git-config:fetch.prune"]`, location...)
	p.wantRan("wsl npm install -g old@>= 1.10", "wsl git config --global fetch.prune true")
	p.confirm(exitOK, `install: ["git-config:pull.rebase"]`)
	p.wantRan("wsl git config --global pull.rebase true")
}

// 來源無法盤點時不安裝。來源尚未安裝時排在後面，同一次確認即可補齊。
func TestSetupChecksInstallSources(t *testing.T) {
	p := newTarget(t)
	p.failed = []string{"npm"}
	location := p.library(map[string]string{requirementsFile: `version: 1
items:
  - {id: "uv:lint", name: lint, kind: cli, purpose: 檢查, source: "uv:lint", category: required, environments: [wsl], version: "=1.2"}
  - {id: "npm:needed", name: needed, kind: cli, purpose: 工具, source: "npm:needed", category: required, environments: [wsl]}
  - {id: "git-config:core.eol", name: eol, kind: git, purpose: 換行, source: "git-config:core.eol", category: required, environments: [wsl], value: lf}
`})
	out := p.setup(exitNeedsConfirm, location...)
	wantContains(t, out, "[v] uv:lint（wsl）｜檢查｜缺少安裝來源 uv", "需人工處理：\n  - npm:needed（wsl）｜工具｜npm 無法盤點", "盤點缺口：npm")

	p.effects["uv tool install lint==1.2.*"] = func() error { return environment.ErrIncompatible }
	p.effects["core.eol"] = func() error { return nil } // 回報成功但實際沒有生效
	out = p.confirm(exitFailed, `install: ["uv:lint", "npm:needed", "git-config:core.eol"]`, location...)
	p.wantRan("wsl git config --global core.eol lf", "wsl uv tool install lint==1.2.*")
	wantContains(t, out, "不相容：\n  - uv:lint", "失敗，重跑會再處理：\n  - git-config:core.eol（wsl）｜換行｜指令已結束，但重新盤點仍未符合需求")
}

// 可攜需求可能被手動改動，不能藉由名稱或設定值執行其他內容，也不顯示憑證。
func TestSetupRejectsUnsafeRequirements(t *testing.T) {
	p := newTarget(t)
	content := "version: 1\nitems:\n"
	ids := []string{"npm:--force", "npm:../local", "npm:user/repository", "pip:x;reboot", "git-config:core.sshcommand", "git-config:alias.x"}
	for _, id := range ids {
		content += "  - {id: \"" + id + "\", name: x, kind: cli, purpose: x, source: \"" + id + "\", category: required, environments: [wsl], value: \"!reboot\"}\n"
	}
	content += "  - {id: \"git-config:core.eol\", name: x, kind: git, purpose: x, source: x, category: required, environments: [wsl], value: \"--global\"}\n"
	content += "  - {id: \"git-config:core.pager\", name: x, kind: git, purpose: x, source: x, category: required, environments: [wsl], value: reboot}\n"
	content += "  - {id: \"user:x\", name: x, kind: app, purpose: x, source: \"https://name:synthetic-password@example.com\", category: required}\n"
	out := p.setup(exitOK, p.library(map[string]string{requirementsFile: content})...)
	p.wantRan()
	wantContains(t, out, "需求疑似含憑證")
	if strings.Contains(out, "synthetic-password") || strings.Contains(out, "[v]") {
		t.Fatalf("不應顯示憑證或列為可安裝：\n%s", out)
	}
}

// 登入由本人在官方頁面完成，指令維持到結束。未完成時仍列為待登入。
func TestSetupLeavesLoginToTheUser(t *testing.T) {
	p := newTarget(t, npm("@openai/codex", "1.0"), winget("Synthetic.Chat", "Chat"))
	p.status["wsl codex login status"] = errors.New("尚未登入")
	location := p.library(map[string]string{requirementsFile: `version: 1
items:
  - {id: "npm:@openai/codex", name: codex, kind: ai, purpose: AI, source: "npm:@openai/codex", category: required, environments: [wsl]}
  - {id: "winget:Synthetic.Chat", name: Chat, kind: ai, purpose: AI, source: "winget:Synthetic.Chat", category: required, environments: [windows]}
`})
	wantContains(t, p.setup(exitOK, location...), "待登入", "munin requirement-setup --login npm:@openai/codex", "登入狀態無法查詢，請本人確認：\n  - winget:Synthetic.Chat")
	p.wantRan()

	login := append([]string{"--login", "npm:@openai/codex"}, location...)
	p.effects["codex login"] = func() error { return nil }
	wantContains(t, p.setup(exitFailed, login...), "仍回報未登入")
	p.effects["codex login"] = func() error { delete(p.status, "wsl codex login status"); return nil }
	wantContains(t, p.setup(exitOK, login...), "已登入：npm:@openai/codex")
	p.wantRan("wsl codex login（本人操作）")
	p.setup(exitOK, login...)
	p.wantRan() // 已登入時不重做
	p.setup(exitFailed, append([]string{"--login", "winget:Synthetic.Chat"}, location...)...)

	out := p.confirm(exitOK, `done: ["winget:Synthetic.Chat"]`, location...)
	if strings.Contains(out, "待登入") || strings.Contains(out, "登入狀態無法查詢") {
		t.Fatalf("已完成的登入不應再列出：\n%s", out)
	}
}

const managerFile = "{\"manager\": \"d-0123456789abcdef\"}\n"

// 只接回私人資料顯示曾啟用的功能，重跑不重複建立記憶庫或排程。
func TestSetupRestoresOnlyPreviousFeatures(t *testing.T) {
	p := newTarget(t)
	location := p.library(map[string]string{"MEMORY.md": "# 合成記憶\n", "keeper.json": managerFile, requirementsFile: "version: 1\n"})
	wantContains(t, p.setup(exitNeedsConfirm, location...), "[v] Memory", "[v] Keeper", "restore:\n  - memory\n  - keeper")
	if entries := names(snapshot(t, p.home)); slices.Contains(entries, ".munin/") || len(p.entries) != 0 {
		t.Fatalf("確認前不應變更：%v", entries)
	}

	wantContains(t, p.confirm(exitOK, "restore: [memory]", location...), "Memory｜已接回", "Keeper｜未勾選")
	if len(p.entries) != 0 {
		t.Fatal("沒有勾選的功能不應啟用")
	}
	wantContains(t, p.confirm(exitOK, "restore: [memory, keeper]\nkeeper: {frequency: low}"), "Memory｜已接入，不重建", "排程 synthetic，頻率 low", "管理電腦仍是其他設備")
	config := p.read(".munin/config.json")
	wantContains(t, config, `"memory_enabled": true`)
	wantContains(t, p.setup(exitOK), "Memory｜已接入，不重建", "Keeper｜排程已登記，不重複建立")
	p.confirm(exitOK, "restore: [memory, keeper]")
	if len(p.entries) != 1 || p.read(".munin/config.json") != config || p.read("agents-memory/keeper.json") != managerFile || p.read("agents-memory/MEMORY.md") != "# 合成記憶\n" {
		t.Fatal("重跑不應改變排程、設定或記憶")
	}

	// 排程遺失時依原設定重新登記，不改變頻率。
	clear(p.entries)
	wantContains(t, p.setup(exitNeedsConfirm), "[v] Keeper")
	wantContains(t, p.confirm(exitOK, "restore: [keeper]"), "頻率 low")

	// 使用者在這台停用後不再接回。
	write(t, p.path(".munin/config.json"), strings.Replace(p.read(".munin/config.json"), `"enabled": true`, `"enabled": false`, 1))
	wantContains(t, p.setup(exitOK), "Keeper｜這台電腦已停用，不接回")
	p.confirm(exitFailed, "restore: [keeper]")

	// 原本只使用 Requirement 時，不啟用其他功能。
	q := newTarget(t)
	q.confirm(exitOK, "", q.library(map[string]string{requirementsFile: "version: 1\n"})...)
	if config := q.read(".munin/config.json"); strings.Contains(config, "memory_enabled") || strings.Contains(config, "keeper") || len(q.entries) != 0 {
		t.Fatalf("不應啟用原本沒有使用的功能：%s", config)
	}
}
