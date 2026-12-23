package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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
	checks  map[string]error        // 安裝前查詢的結果，沒有列出表示來源有此項目且相容
	checked []string                // 執行過的查詢
}

func newTarget(t *testing.T, items ...environment.Item) *target {
	t.Helper()
	p := &target{machine: newMachine(t, items...), effects: map[string]func() error{}, status: map[string]error{}, checks: map[string]error{}, entries: map[string]keeper.Entry{}}
	runner, schedulers := runCommand, keeperSchedulers
	t.Cleanup(func() { runCommand, keeperSchedulers = runner, schedulers })
	keeperSchedulers = func() []keeper.Scheduler { return []keeper.Scheduler{memoryScheduler(p.entries)} }
	var lock sync.Mutex
	runCommand = func(_ context.Context, env string, command []string, terminal bool) error {
		line := env + " " + strings.Join(command, " ")
		for _, query := range []string{" --dry-run", " show ", " install -s "} {
			if strings.Contains(line, query) {
				lock.Lock() // 查詢會同時進行
				defer lock.Unlock()
				p.checked = append(p.checked, line)
				return p.checks[line]
			}
		}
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
	p.ran, p.checked = nil, nil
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
		"install:\n  wsl:\n    - \"npm:needed\"\n    - \"apt:ripgrep\"\n  windows:\n    - \"winget:Synthetic.Editor\"\n")
	p.wantRan()
	wantSame(t, before, snapshot(t, p.home))

	p.installs("npm install -g needed@>= 2 < 3", npm("needed", "2.4.0"))
	selected := `install: {wsl: ["npm:needed", "apt:ripgrep"], windows: ["winget:Synthetic.Editor"]}`
	out = p.confirm(exitFailed, selected, location...)
	p.wantRan("wsl npm install -g needed@>= 2 < 3", "windows winget install --id Synthetic.Editor --exact --disable-interactivity")
	wantContains(t, out, "本次完成：\n  - npm:needed", "已符合，未重裝：\n  - npm:present",
		"失敗，重跑會再處理：\n  - winget:Synthetic.Editor", "需本人授權：\n  - apt:ripgrep", "sudo apt-get install -y ripgrep",
		"略過，未勾選：\n  - npm:extra", "專案限定，延後處理：\n  - npm:project-only", "不相容：\n  - cask:mac-tool", "需人工處理：\n  - user:Portal")

	// 使用者自行完成授權與人工項目，重跑只補失敗的一項。
	p.items = append(p.items, apt("ripgrep", "14.1.0"))
	wantContains(t, p.setup(exitNeedsConfirm), "[v] winget:Synthetic.Editor（windows）", "上次失敗", "[ ] npm:extra（wsl）")
	p.installs("winget install --id Synthetic.Editor", winget("Synthetic.Editor", "Editor"))
	out = p.confirm(exitOK, selected+"\ndone: {windows: [\"user:Portal\"]}\n")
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
	for _, refused := range []string{
		`install: {wsl: ["npm:needed", "npm:unlisted"]}`, `install: {windows: ["npm:needed"]}`, `install: {wsl: ["npm:needed", "npm:project-only"]}`,
		`install: ["npm:needed"]`, "install: {wsl: [\"npm:needed\"]}\nrestore: [memory]", "everything: true",
	} {
		p.confirm(exitFailed, refused, location...)
		p.wantRan()
	}
	wantContains(t, p.confirm(exitOK, "", location...), "略過，未勾選：\n  - npm:needed（wsl）")
	p.wantRan()
	wantContains(t, p.setup(exitNeedsConfirm), "[ ] npm:needed（wsl）", "install:\n  wsl: []\n  windows: []") // 上次沒有勾選的不再預選

	p.installs("needed@", npm("needed", "2.0.0"))
	p.installs("present@", npm("present", "1.2"))
	p.confirm(exitOK, `install: {wsl: ["npm:needed", "npm:present"]}`) // 只裝必要，沿用已接入的位置
	p.wantRan("wsl npm install -g needed@>= 2 < 3", "wsl npm install -g present@>= 1.2")

	p.installs("extra", npm("extra", "1.0"))
	p.confirm(exitOK, `install: {wsl: ["npm:extra"]}`) // 自行挑選
	p.wantRan("wsl npm install -g extra")
	wantSame(t, before, snapshot(t, p.path("agents-memory")))
}

func TestSetupReportsMissingPrivateSource(t *testing.T) {
	p := newTarget(t)
	before := snapshot(t, p.home)
	wantContains(t, p.setup(exitNeedsConfirm), "缺少私人來源", "agents-memory", "舊電腦")
	p.confirm(exitFailed, "")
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
		"已符合，未重裝：\n  - npm:node（wsl）｜測試｜依名稱判斷，由其他方式安裝：node 22.1.0\n  - apt:jq（wsl）｜測試\n  - npm:@anthropic-ai/claude-code（wsl）")

	p.installs("old@", npm("old", "1.10.0"))
	p.installs("fetch.prune", gitConfig("fetch.prune", "true"))
	p.installs("pull.rebase", gitConfig("pull.rebase", "true"))
	p.confirm(exitOK, `install: {wsl: ["npm:old", "git-config:fetch.prune"]}`, location...)
	p.wantRan("wsl npm install -g old@>= 1.10", "wsl git config --global fetch.prune true")
	p.confirm(exitOK, `install: {wsl: ["git-config:pull.rebase"]}`)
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
	out = p.confirm(exitFailed, `install: {wsl: ["uv:lint", "npm:needed", "git-config:core.eol"]}`, location...)
	p.wantRan("wsl git config --global core.eol lf", "wsl uv tool install lint==1.2.*")
	wantContains(t, out, "不相容：\n  - uv:lint（wsl）｜檢查", "失敗，重跑會再處理：\n  - git-config:core.eol（wsl）｜換行｜指令已結束，但重新盤點仍未符合需求")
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
	for i, r := range []string{
		`id: "npm:a", purpose: "token=synthetic-secret", source: "npm:a", category: required`,
		`id: "user:https://name:synthetic-secret@a.example.com", purpose: x, source: x, category: project`,
		`id: "user:https://name:synthetic-secret@b.example.com", purpose: x, source: x, category: required, environments: [macos]`,
		`id: "user:c", purpose: x, source: x, category: ignored, aliases: ["password=synthetic-secret"]`,
		`id: "user:d", purpose: x, source: x, category: required, values: {windows: "token=synthetic-secret"}`,
	} {
		content += fmt.Sprintf("  - {name: x%d, kind: app, %s}\n", i, r)
	}
	out := p.setup(exitOK, p.library(map[string]string{requirementsFile: content})...)
	p.wantRan()
	if len(p.checked) > 0 {
		t.Fatalf("不應查詢：%v", p.checked)
	}
	if got := strings.Count(out, "需求疑似含憑證"); got != 6 {
		t.Errorf("應有 6 項疑似含憑證，得到 %d\n%s", got, out)
	}
	if strings.Contains(out, "synthetic-") || strings.Contains(out, "[v]") {
		t.Fatalf("不應顯示憑證或列為可安裝：\n%s", out)
	}
}

// 清單格式錯誤時，訊息同樣不顯示憑證。
func TestSetupHidesCredentialsInErrors(t *testing.T) {
	p := newTarget(t)
	item := `  - {id: "user:https://name:synthetic-secret@example.com", category: `
	for _, content := range []string{item + "wrong}\n", item + "ignored}\n" + item + "ignored}\n"} {
		out := p.setup(exitFailed, p.library(map[string]string{requirementsFile: "version: 1\nitems:\n" + content})...)
		if strings.Contains(out, "synthetic-secret") || !strings.Contains(out, "已隱藏") {
			t.Errorf("不應顯示憑證：\n%s", out)
		}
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

	out := p.confirm(exitOK, `done: {windows: ["winget:Synthetic.Chat"]}`, location...)
	if strings.Contains(out, "待登入") || strings.Contains(out, "登入狀態無法查詢") {
		t.Fatalf("已完成的登入不應再列出：\n%s", out)
	}

	// 登入紀錄不代表仍然安裝。移除後重跑必須列為缺項。
	p.remove("winget:Synthetic.Chat")
	wantContains(t, p.setup(exitNeedsConfirm), "[v] winget:Synthetic.Chat（windows）｜AI｜本人回報已完成，但盤點未找到")
}

const managerFile = "{\"manager\": \"d-0123456789abcdef\"}\n"

// syncFrom 模擬這台電腦取得另一台已同步的私人資料。
func (p *target) syncFrom(other *target) []string {
	p.t.Helper()
	if err := os.CopyFS(p.path("agents-memory"), os.DirFS(other.path("agents-memory"))); err != nil {
		p.t.Fatal(err)
	}
	useHome(p.t, p.home)
	return p.library(nil)
}

func (p *target) keeper(s keeper.Settings) {
	p.t.Helper()
	k, err := newKeeper("")
	if err != nil {
		p.t.Fatal(err)
	}
	if warnings, err := k.Apply(s); err != nil || len(warnings) > 0 {
		p.t.Fatal(warnings, err)
	}
}

// 只接回舊電腦確實啟用的功能，重跑不重複建立記憶庫或排程。
func TestSetupRestoresOnlyPreviousFeatures(t *testing.T) {
	old := newTarget(t)
	old.confirm(exitOK, "restore: [memory]", old.library(map[string]string{"MEMORY.md": "# 合成記憶\n", requirementsFile: "version: 1\n"})...)
	old.keeper(keeper.Settings{Enabled: true, Frequency: "active", Workspace: "只在舊電腦"}) // 沒有指定管理電腦

	p := newTarget(t)
	location := p.syncFrom(old)
	before := snapshot(t, p.home)
	wantContains(t, p.setup(exitNeedsConfirm, location...), "[v] Memory", "[v] Keeper｜其他設備已啟用", "頻率 active", "restore:\n  - memory\n  - keeper")
	wantSame(t, before, snapshot(t, p.home))
	wantContains(t, p.confirm(exitOK, "restore: [memory]", location...), "Memory｜已接回", "Keeper｜未勾選")
	if len(p.entries) != 0 {
		t.Fatal("沒有勾選的功能不應啟用")
	}
	write(t, p.path("agents-memory/keeper.json"), managerFile)
	wantContains(t, p.confirm(exitOK, "restore: [memory, keeper]"), "Memory｜已接入，不重建", "排程 synthetic，頻率 active", "管理電腦仍是其他設備")
	config, library := p.read(".munin/config.json"), snapshot(t, p.path("agents-memory"))
	wantContains(t, config, `"memory_enabled": true`)
	for name, content := range library {
		if strings.Contains(content, "只在舊電腦") {
			t.Errorf("%s 不應含舊電腦的本機設定", name)
		}
	}
	wantContains(t, p.setup(exitOK), "Memory｜已接入，不重建", "Keeper｜排程已登記，不重複建立")
	p.confirm(exitOK, "restore: [memory, keeper]")
	if len(p.entries) != 1 || p.read(".munin/config.json") != config {
		t.Fatal("重跑不應改變排程或設定")
	}
	wantSame(t, library, snapshot(t, p.path("agents-memory")))

	// 排程遺失時依原設定重新登記，不改變頻率。
	clear(p.entries)
	wantContains(t, p.setup(exitNeedsConfirm), "[v] Keeper")
	wantContains(t, p.confirm(exitOK, "restore: [keeper]\nkeeper: {frequency: low}"), "頻率 low")

	// 使用者在這台停用後不再接回，其他設備仍啟用也一樣。
	p.keeper(keeper.Settings{})
	wantContains(t, p.setup(exitOK), "Keeper｜這台電腦已停用，不接回")
	p.confirm(exitFailed, "restore: [keeper]")

	// 所有設備都停用後，只剩管理電腦紀錄也不接回。
	useHome(t, old.home)
	old.keeper(keeper.Settings{})
	write(t, old.path("agents-memory/keeper.json"), managerFile)
	third := newTarget(t)
	out := third.setup(exitNeedsConfirm, third.syncFrom(old)...)
	wantContains(t, out, "[v] Memory", "Keeper｜私人資料中沒有設備啟用 Keeper 的紀錄")
	if strings.Contains(out, "[v] Keeper") {
		t.Fatalf("停用後不應建議接回：\n%s", out)
	}

	// 原本只使用 Requirement 時，不啟用其他功能。
	q := newTarget(t)
	q.confirm(exitOK, "", q.library(map[string]string{requirementsFile: "version: 1\n"})...)
	if config := q.read(".munin/config.json"); strings.Contains(config, "memory_enabled") || strings.Contains(config, "keeper") || len(q.entries) != 0 {
		t.Fatalf("不應啟用原本沒有使用的功能：%s", config)
	}
}

// A-01：每個環境分開勾選，套用預設清單不會改寫另一個環境的既有設定。
func TestSetupSelectsEachEnvironment(t *testing.T) {
	existing := gitConfig("pull.rebase", "false")
	existing.Environment = "windows"
	p := newTarget(t, existing)
	location := p.library(map[string]string{requirementsFile: `version: 1
items:
  - {id: "git-config:pull.rebase", name: x, kind: git, purpose: 設定, source: "git-config:pull.rebase", category: required, environments: [wsl, windows], value: "true"}
  - {id: "user:Portal", name: Portal, kind: app, purpose: 官方下載, source: "https://portal.example.com", category: required, environments: [wsl, windows]}
`})
	out := p.setup(exitNeedsConfirm, location...)
	wantContains(t, out, "[v] git-config:pull.rebase（wsl）", "[ ] git-config:pull.rebase（windows）｜設定｜目前為 false")
	_, defaults, _ := strings.Cut(out, "才能套用）：\n")

	p.installs("wsl git config", gitConfig("pull.rebase", "true"))
	out = p.confirm(exitOK, defaults+"done: {windows: [\"user:Portal\"]}\n", location...)
	p.wantRan("wsl git config --global pull.rebase true")
	wantContains(t, out, "本次完成：\n  - git-config:pull.rebase（wsl）", "略過，未勾選：\n  - git-config:pull.rebase（windows）",
		"user:Portal（windows）｜官方下載｜本人回報已完成", "需人工處理：\n  - user:Portal（wsl）")
	p.confirm(exitFailed, `install: {windows: ["git-config:pull.rebase"]}`) // 明確勾選才執行，合成指令回報失敗
	p.wantRan("windows git config --global pull.rebase true")
}

// B1：只有名稱相同的工具不能證明套件已安裝。
func TestSetupDoesNotTrustNamesOfLibraries(t *testing.T) {
	tool := func(name, version string) environment.Item {
		return environment.Item{ID: "command:" + name, Name: name, Kind: "cli", Environment: "wsl", Version: version}
	}
	p := newTarget(t, tool("docker", "27.1"), tool("node", "22.0"))
	location := p.library(map[string]string{requirementsFile: `version: 1
items:
  - {id: "pip:docker", name: docker, kind: package, purpose: 函式庫, source: "pip:docker", category: required, environments: [wsl], version: ">=7"}
  - {id: "npm:@types/node", name: "@types/node", kind: cli, purpose: 型別, source: "npm:@types/node", category: required, environments: [wsl]}
`})
	wantContains(t, p.setup(exitNeedsConfirm, location...), "[ ] pip:docker（wsl）｜函式庫｜已有同名工具 docker 27.1，不能確認是同一項",
		"[ ] npm:@types/node（wsl）｜型別｜已有同名工具 node 22.0")
	p.installs("@types/node", npm("@types/node", "22.0"))
	out := p.confirm(exitOK, `{install: {wsl: ["npm:@types/node"]}, done: {wsl: ["pip:docker"]}}`, location...)
	wantContains(t, out, "本次完成：\n  - npm:@types/node", "pip:docker（wsl）｜函式庫｜本人回報已完成，盤點無法確認")
	p.remove("command:docker")
	wantContains(t, p.setup(exitNeedsConfirm), "[v] pip:docker（wsl）")
}

// B2：安裝時得知的不相容會保留，不再預選，使用者仍可主動重試。
func TestSetupRemembersIncompatible(t *testing.T) {
	p := newTarget(t)
	location := p.library(map[string]string{requirementsFile: oldComputer})
	p.effects["needed@"] = func() error { return environment.ErrIncompatible }
	selected := `install: {wsl: ["npm:needed"]}`
	wantContains(t, p.confirm(exitOK, selected, location...), "不相容：\n  - npm:needed（wsl）")
	for range 2 { // 處理其他項目後仍保留
		out := p.setup(exitNeedsConfirm)
		wantContains(t, out, "不相容：\n  - npm:needed（wsl）｜必要工具｜安裝工具回報與這台電腦不相容，主動勾選才會重試")
		if strings.Contains(out, `- "npm:needed"`) {
			t.Fatalf("不應預選：\n%s", out)
		}
		p.installs("extra", npm("extra", "1.0"))
		p.confirm(exitOK, `install: {wsl: ["npm:extra"]}`)
	}
	p.installs("needed@", npm("needed", "2.1"))
	wantContains(t, p.confirm(exitOK, selected), "本次完成：\n  - npm:needed")
	p.remove("npm:needed")
	p.confirm(exitOK, "")
	wantContains(t, p.setup(exitNeedsConfirm), "[ ] npm:needed（wsl）")
}

// A-04：確認前以唯讀查詢驗證來源與硬體相容性，不能確認時明示。
func TestSetupChecksCompatibilityBeforeConfirmation(t *testing.T) {
	p := newTarget(t)
	location := p.library(map[string]string{requirementsFile: oldComputer + `  - {id: "npm:gone", name: gone, kind: cli, purpose: 已下架, source: "npm:gone", category: required, environments: [wsl]}
`})
	p.checks["wsl npm install -g needed@>= 2 < 3 --dry-run"] = environment.ErrIncompatible
	p.checks["wsl npm install -g gone --dry-run"] = errors.New("執行失敗，結束碼 1")
	out := p.setup(exitNeedsConfirm, location...)
	p.wantRan()
	wantContains(t, out, "不相容：\n  - npm:needed（wsl）", "npm:gone（wsl）｜已下架｜未能確認來源有此項目",
		"硬體相容性未能事先確認，安裝時才由工具回報：\n  - winget:Synthetic.Editor（windows）\n  - npm:gone（wsl）\n")
	if strings.Contains(out, `- "npm:needed"`) {
		t.Fatalf("不相容的項目不應預選：\n%s", out)
	}
	slices.Sort(p.checked)
	want := []string{"windows winget show --id Synthetic.Editor --exact --disable-interactivity", "wsl apt-get install -s ripgrep", "wsl npm install -g extra --dry-run",
		"wsl npm install -g gone --dry-run", "wsl npm install -g needed@>= 2 < 3 --dry-run", "wsl npm install -g present@>= 1.2 --dry-run"}
	if !slices.Equal(p.checked, want) {
		t.Fatalf("查詢：\n%s", strings.Join(p.checked, "\n"))
	}
	wantContains(t, p.confirm(exitOK, "", location...), "不相容：\n  - npm:needed（wsl）") // 結果報告仍分開列出
	p.wantRan()
}

// 舊電腦備份時會核對啟用紀錄，先前未能寫入或移除的狀態都會補正。
func TestBackupCorrectsKeeperRecord(t *testing.T) {
	old := newTarget(t)
	old.keeper(keeper.Settings{Enabled: true}) // 尚未接入記憶庫
	old.backup(exitOK, old.library(map[string]string{requirementsFile: "version: 1\n"})...)
	next := newTarget(t)
	wantContains(t, next.setup(exitNeedsConfirm, next.syncFrom(old)...), "[v] Keeper")

	useHome(t, old.home)
	library := old.path("agents-memory")
	if err := os.Rename(library, library+"-offline"); err != nil {
		t.Fatal(err)
	}
	k, err := newKeeper("")
	if err != nil {
		t.Fatal(err)
	}
	if warnings, err := k.Apply(keeper.Settings{}); err != nil || len(warnings) != 1 {
		t.Fatal(warnings, err)
	}
	if err := os.Rename(library+"-offline", library); err != nil {
		t.Fatal(err)
	}
	old.backup(exitOK)
	last := newTarget(t)
	if out := last.setup(exitOK, last.syncFrom(old)...); strings.Contains(out, "[v] Keeper") {
		t.Fatalf("停用後不應建議接回：\n%s", out)
	}
}
