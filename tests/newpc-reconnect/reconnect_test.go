package newpc

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	memoryBody = "合成專案每次交付前先執行檢查。"
	privateOne = "只留在舊電腦的合成內容"
	secret     = "synthetic-token-value"
)

// oldComputer 建立一台使用中的電腦，memory 與 keeper 決定啟用哪些功能。
func oldComputer(t *testing.T, memory, keeper bool) *machine {
	t.Helper()
	m := newMachine(t)
	m.write(filepath.Join(m.state, "npm"), "@openai/codex 2.4.0\nsynthetic-lint 2.4.0\nsynthetic-format 2.4.0\nsynthetic-extra 2.4.0\n")
	m.write(filepath.Join(m.state, "apt"), "synthetic-tree 1.0\n")
	m.write(filepath.Join(m.state, "winget"), "Synthetic.Editor 3.0\n")
	m.write(filepath.Join(m.state, "automations"), "a-1|每週整理|codex|FREQ=WEEKLY\n")
	m.stub(filepath.Join(m.programs, "codex"), codexStub)
	m.write(m.path(".gitconfig"), "[pull]\n\trebase = true\n[fetch]\n\tprune = true\n")
	m.write(m.path(".config/orca/orca-data.json"), `{"settings":{"theme":"dark","terminalFontSize":15,"workspaceDir":"`+m.home+`/work","httpProxyUrl":"`+secret+`"}}`)
	m.write(m.path(".claude.json"), `{"mcpServers":{"docs":{"command":"npx","args":["-y","@synthetic/docs-mcp"],"env":{"KEY":"`+secret+`"}}}}`)
	m.write(m.path(".codex/auth.json"), secret)
	m.write(m.path(".claude/.credentials.json"), secret)
	m.installMunin()
	if memory {
		m.munin(0, "memory-init")
		m.munin(0, "claude-install", "--connect", "work")
		m.munin(0, "memory-write", "--basis", "requested", "--kind", "preference", "--scope", "global", "--source", "user:2026-01-05", "--title", "交付前檢查", "--body", memoryBody)
		m.write(filepath.Join(m.library(), "private", "note.md"), privateOne)
	}
	if keeper {
		m.munin(0, "settings", "--set", "keeper=on", "--set", "keeper.agent=codex", "--set", "keeper.frequency=active", "--set", "keeper.scheduler=orca", "--set", "keeper.workspace=active")
	}
	return m
}

// decisions 是使用者批次確認的結果。Munin 自己的入口由安裝程式提供，不必帶走。
const decisions = `items:
  - {id: "npm:@openai/codex", purpose: AI, category: required}
  - {id: "npm:synthetic-lint", purpose: 檢查, category: required}
  - {id: "npm:synthetic-format", purpose: 排版, category: required}
  - {id: "npm:synthetic-extra", purpose: 其他工具, category: optional}
  - {id: "apt:synthetic-tree", purpose: 列出目錄, category: required}
  - {id: "winget:Synthetic.Editor", purpose: 編輯文件, category: optional, recommended: true}
  - {id: "git-config:pull.rebase", purpose: Git 偏好, category: required}
  - {id: "git-config:fetch.prune", purpose: Git 偏好, category: required}
  - {id: "orca-setting:theme", purpose: ORCA 外觀, category: required}
  - {id: "orca-setting:terminalFontSize", purpose: ORCA 終端機, category: required}
  - {id: "orca-automation:每週整理", purpose: 固定工作, category: required}
  - {id: "claude-mcp:docs", purpose: 查文件, category: required}
  - {id: "cask:synthetic-mac", name: synthetic-mac, kind: app, purpose: 只在 Mac 使用, source: "cask:synthetic-mac", category: required, environments: [macos]}
`

// instructions 是清除舊電腦前必須由本人處理的提醒。
const instructions = "ORCA 自動化與 Bot 的指示內容不會保存，清除這台電腦前請本人另行保存"

const macOnly = "items:\n  - {id: \"cask:synthetic-mac\", name: synthetic-mac, purpose: 只在 Mac 使用, category: required}\n"

// backUp 保存已確認的需求，回傳盤點時列出的內容。
func (m *machine) backUp() string {
	m.t.Helper()
	list := filepath.Join(m.t.TempDir(), "list.yaml")
	m.write(list, macOnly)
	out := m.munin(3, "requirement-backup", "--list", list)
	saved := m.apply(0, "requirement-backup", decisions, "--list", list)
	has(m.t, "備份", saved, "已保存本機基準")
	has(m.t, "備份", group(saved, instructions), "orca-automation:每週整理")
	return out
}

// newComputer 是只安裝了 Munin 的電腦，已有自己的設定與一個工具。
func newComputer(t *testing.T) *machine {
	t.Helper()
	m := newMachine(t)
	m.write(filepath.Join(m.state, "npm"), "synthetic-format 2.4.0\n")
	m.write(m.path(".gitconfig"), "[pull]\n\trebase = false\n")
	m.write(m.path(".config/orca/orca-data.json"), `{"settings":{"theme":"light"}}`)
	m.installMunin()
	return m
}

// A11、A12：舊電腦保存需求，新電腦確認後部分失敗、待登入，重跑只補缺項，接回 Memory、Keeper 與 ORCA 設定。
func TestOldComputerToNewComputer(t *testing.T) {
	t.Parallel()
	old := oldComputer(t, true, true)
	listed := old.backUp()
	lacks(t, "舊電腦盤點", listed, "skill:munin-") // 入口由 Munin 的安裝帶入
	has(t, "舊電腦盤點", listed, "orca-setting:theme", "orca-automation:每週整理")
	// Keeper 的喚醒項目由接回 Keeper 重建，當成需求帶走會多出一份舊設備的排程。
	lacks(t, "舊電腦盤點", listed, "Munin Keeper")
	has(t, "舊電腦盤點", group(listed, instructions), "orca-automation:每週整理")
	if log := old.log(); len(log) > 0 {
		t.Errorf("備份不應改變舊電腦：%v", log)
	}
	remote := old.push()

	// 旁觀的第三台電腦使用同一份記憶庫，不應受新電腦影響。
	other := newComputer(t)
	other.clone(remote)
	other.stub(filepath.Join(other.programs, "claude"), "exit 1")
	other.apply(0, "requirement-setup", "restore: [memory, keeper]\nkeeper: {agent: claude}\n", other.at()...)
	oldBefore, otherBefore := old.everything(), other.everything()

	pc := newComputer(t)
	pc.clone(remote)
	pc.mark("winget-broken", true)
	before := pc.everything()

	// 資料歸屬與清單都要先確認，之前不變更任何資料。
	has(t, "首次執行", pc.munin(3, "requirement-setup"), "本人的記憶庫嗎", "尚未變更任何資料")
	out := pc.munin(3, append([]string{"requirement-setup"}, pc.at()...)...)
	pc.unchanged("確認前", before)
	has(t, "必要", group(out, "必要"), "[v] npm:@openai/codex（wsl）", "[v] npm:synthetic-lint（wsl）", "[v] apt:synthetic-tree（wsl）", "[v] git-config:fetch.prune（wsl）",
		"[ ] git-config:pull.rebase（wsl）｜Git 偏好｜目前為 false，需求為 true，勾選才會改寫")
	has(t, "推薦", group(out, "推薦選用"), "[v] winget:Synthetic.Editor（windows）")
	has(t, "其他選用", group(out, "其他選用"), "[ ] npm:synthetic-extra（wsl）")
	has(t, "已符合", group(out, "已符合，未重裝"), "npm:synthetic-format（wsl）")
	has(t, "不相容", group(out, "不相容"), "cask:synthetic-mac｜只在 Mac 使用｜只適用 macos")
	has(t, "人工", group(out, "需人工處理"), "orca-setting:theme（wsl）｜ORCA 外觀｜目前為 light，需求為 dark", "orca-setting:terminalFontSize（wsl）｜ORCA 終端機｜設定為 15",
		"orca-automation:每週整理（wsl）｜固定工作｜在 ORCA 重新建立，需求為 FREQ=WEEKLY codex", "claude-mcp:docs（wsl）｜查文件｜從 npm:@synthetic/docs-mcp 重新設定")
	has(t, "功能", group(out, "原先啟用的功能"), "[v] Memory", "[v] Keeper", "頻率 active，AI codex", "喚醒方式依這台電腦決定", "scheduler: orca")

	// 部分失敗：Windows 的安裝失敗，apt 需要授權，Codex 尚未登入，其餘完成。
	confirmed := defaults(t, out)
	out = pc.apply(1, "requirement-setup", confirmed, pc.at()...)
	if got, want := pc.log(), []string{"npm @openai/codex", "npm synthetic-lint", "winget Synthetic.Editor"}; !slices.Equal(sorted(got), want) {
		t.Errorf("執行的安裝：%v，預期 %v", got, want)
	}
	has(t, "完成", group(out, "本次完成"), "npm:@openai/codex（wsl）", "npm:synthetic-lint（wsl）", "git-config:fetch.prune（wsl）")
	has(t, "失敗", group(out, "失敗，重跑會再處理"), "winget:Synthetic.Editor（windows）")
	has(t, "授權", group(out, "需本人授權"), "apt:synthetic-tree（wsl）", "sudo apt-get install -y synthetic-tree")
	has(t, "略過", group(out, "略過，未勾選"), "npm:synthetic-extra（wsl）", "git-config:pull.rebase（wsl）")
	has(t, "登入", group(out, "待登入或無法確認登入，由本人完成"), "npm:@openai/codex（wsl）")
	restored := group(out, "原先啟用的功能")
	has(t, "接回", restored, "Memory｜已接回 "+pc.library(), "Keeper｜已接回，排程 crontab，頻率 active，AI codex", "memory-access")
	has(t, "既有設定", pc.read(pc.path(".gitconfig")), "rebase = false", "prune = true")

	// 接回 Memory 後，同一個入口就會引導接入目前的 AI 帳號，不必另外呼叫初始化。
	entry := pc.read(pc.path(".claude/skills/munin-newpc-requirement-setup/SKILL.md"))
	has(t, "建置入口", entry, "claude-install --connect")
	has(t, "接回時的缺口", restored, "尚未接入")
	pc.munin(0, "claude-install", "--connect", "work")
	has(t, "新對話", pc.munin(0, "memory-read"), memoryBody)
	pc.write(pc.path(".codex/AGENTS.md"), "我的 Codex 指令\n")
	pc.munin(0, "codex-install")
	has(t, "Codex 的建置入口", pc.read(pc.path(".codex/skills/munin-newpc-requirement-setup/SKILL.md")), "codex-install --codex-home", "--connect")

	// 本人完成登入、授權與 ORCA 設定，重跑只補失敗的一項。
	has(t, "本人未完成登入", pc.munin(1, "requirement-setup", "--login", "npm:@openai/codex"), "登入未完成")
	pc.mark("person", true)
	has(t, "登入", pc.munin(0, "requirement-setup", "--login", "npm:@openai/codex"), "已登入：npm:@openai/codex")
	pc.write(filepath.Join(pc.state, "apt"), "synthetic-tree 1.0\n")
	pc.write(pc.path(".config/orca/orca-data.json"), `{"settings":{"theme":"dark","terminalFontSize":15}}`)
	pc.write(filepath.Join(pc.state, "automations"), "a-7|每週整理|codex|FREQ=WEEKLY\n")
	pc.mark("winget-broken", false)
	pc.log()
	out = pc.munin(3, "requirement-setup")
	has(t, "重跑清單", out, "上次失敗", "Memory｜已接入，不重建", "Claude Code（"+pc.path(".claude")+"）", "Keeper｜排程已登記，不重複建立")
	has(t, "本人設定後核對相符", group(out, "已符合，未重裝"), "orca-setting:theme（wsl）", "orca-setting:terminalFontSize（wsl）", "orca-automation:每週整理（wsl）")
	has(t, "重跑預設", defaults(t, out), "wsl: []", "winget:Synthetic.Editor", "restore: []")
	out = pc.apply(0, "requirement-setup", defaults(t, out)+"done: {wsl: [\"claude-mcp:docs\"]}\n")
	if got := pc.log(); !slices.Equal(got, []string{"winget Synthetic.Editor"}) {
		t.Errorf("重跑只應補失敗的一項：%v", got)
	}

	// 全部補齊後再執行，連同功能一起勾選也不改變任何檔案。
	settled := pc.everything()
	pc.munin(3, "requirement-setup") // 仍列出上次未勾選的選用項目
	pc.apply(0, "requirement-setup", "restore: [memory, keeper]\n")
	pc.unchanged("再次執行", settled)
	if got := pc.libraries(); !slices.Equal(got, []string{pc.library()}) {
		t.Errorf("記憶庫應只有一份：%v", got)
	}
	if cron := pc.schedules("crontab"); len(cron) != 1 || !strings.Contains(cron[0], pc.installApp+" keeper-run") || pc.schedules("automations") != nil {
		t.Errorf("Keeper 應只有一個使用已安裝程式的排程：%v", cron)
	}

	// 舊電腦與第三台完全不變。新電腦沒有舊機路徑、憑證與本機限定內容。
	old.unchanged("建置新電腦", oldBefore)
	other.unchanged("建置新電腦", otherBefore)
	for path, text := range pc.files(pc.home, pc.state) {
		if strings.Contains(path, "/.git/") {
			continue // 物件已壓縮，內容由下方的工作目錄涵蓋
		}
		lacks(t, path, text, old.home, secret, privateOne)
	}
}

// A10：兩個平台的入口由 Munin 的安裝命令帶入，不進入盤點，也不成為另一台電腦的缺項。使用者自己的 Skill 照常列出。
func TestMuninEntriesAreNotRequirements(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	m.installMunin()
	m.write(m.path(".codex/AGENTS.md"), "我的 Codex 指令\n")
	m.munin(0, "codex-install")
	entry := m.read(m.path(".codex/skills/munin-settings/SKILL.md"))
	m.write(m.path(".codex/skills/my-settings/SKILL.md"), entry) // 由入口改名的副本，重新安裝不會帶回

	out := m.munin(3, "requirement-backup")
	has(t, "盤點", out, "有 2 項待決", "command:git", "codex-skill:my-settings｜類型 skill｜環境 wsl｜來源不明")
	m.apply(0, "requirement-backup", "ignore: [\"codex-skill:my-settings\", \"command:git\"]\n")
	for _, saved := range []string{filepath.Join(m.library(), "environment/common/requirements.yaml"), m.path(".munin/environment/baseline.json")} {
		lacks(t, saved, m.read(saved), "skill:munin-")
	}
	lacks(t, "再次盤點", m.munin(0, "requirement-backup"), "skill:munin-")

	pc := newComputer(t)
	m.must(os.CopyFS(pc.library(), os.DirFS(m.library())))
	lacks(t, "另一台電腦", pc.munin(0, append([]string{"requirement-setup"}, pc.at()...)...), "skill:munin-")
	pc.apply(0, "requirement-setup", "install: {}\n", pc.at()...)
	lacks(t, "另一台電腦盤點", pc.munin(3, "requirement-backup"), "skill:munin-")

	// 同名但不是由 Munin 安裝的 Skill 是使用者自己的，仍要確認。
	m.write(m.path(".codex/skills/munin-settings/SKILL.md"), "我的 Skill\n")
	has(t, "自己的同名 Skill", m.munin(3, "requirement-backup"), "有 1 項待決", "codex-skill:munin-settings｜類型 skill｜環境 wsl｜來源不明")
	m.write(m.path(".codex/skills/munin-settings/SKILL.md"), entry)

	// 先前曾把入口確認為需求時如實列為缺少，改為忽略後不再提出。
	common, baseline := filepath.Join(m.library(), "environment/common/requirements.yaml"), m.path(".munin/environment/baseline.json")
	m.write(common, m.read(common)+"  - {id: \"codex-skill:munin-settings\", name: munin-settings, kind: skill, purpose: 設定, source: \"https://example.invalid/munin\", category: required, environments: [wsl]}\n")
	m.write(baseline, strings.Replace(m.read(baseline), `"items": [`, `"items": [{"id": "codex-skill:munin-settings", "name": "munin-settings", "kind": "skill", "environment": "wsl"},`, 1))
	has(t, "先前的需求", group(m.munin(3, "requirement-backup"), "待決｜上次基準有、這次未偵測到，需求未變更"), "codex-skill:munin-settings")
	m.apply(0, "requirement-backup", "items:\n  - {id: \"codex-skill:munin-settings\", category: ignored, scope: common}\n")
	lacks(t, "改為忽略後", m.munin(0, "requirement-backup"), "skill:munin-")
}

// A10、A11：識別為入口名稱的需求指使用者自己寫的那一個，Munin 的入口不能代替它。結果須與名稱普通的 Skill 相同。
func TestMuninEntryDoesNotStandInForOwnSkill(t *testing.T) {
	t.Parallel()
	const removed, missing, manual, met = "待決｜上次基準有、這次未偵測到，需求未變更", "需求中有、本機未偵測到（未安裝，或不在自動盤點範圍）", "需人工處理", "已符合，未重裝"
	for _, name := range []string{"munin-settings", "review"} {
		id := "claude-skill:" + name
		withBoth := func() (m *machine, own string) { // 預設帳號有 Munin 的入口，另一個帳號有自己的 Skill
			m = newMachine(t)
			m.installMunin()
			m.env = []string{"CLAUDE_CONFIG_DIR=" + m.path("other")}
			return m, m.path("other/skills/" + name + "/SKILL.md")
		}
		old, own := withBoth()
		old.write(own, "我的 Skill\n")
		old.munin(3, "requirement-backup")
		old.apply(0, "requirement-backup", "items:\n  - {id: \""+id+"\", purpose: 我的設定, category: required, source: \"https://example.invalid/mine\"}\nignore: [\"command:git\"]\n")

		// 移除自己的那一個，保留 Munin 的入口。
		old.must(os.RemoveAll(filepath.Dir(own)))
		has(t, name+" 移除後", group(old.munin(3, "requirement-backup"), removed), id)

		// 新電腦只有 Munin 的入口：缺少的由本人處理，放好之後才算具備，不需要再確認一次。
		pc, own := withBoth()
		pc.must(os.CopyFS(pc.library(), os.DirFS(old.library())))
		out := pc.munin(0, append([]string{"requirement-setup"}, pc.at()...)...)
		has(t, name+" 新電腦", group(out, manual), id+"（wsl）")
		lacks(t, name+" 新電腦", group(out, met), id)
		has(t, name+" 新電腦盤點", group(pc.munin(0, append([]string{"requirement-backup"}, pc.at()...)...), missing), id)
		pc.write(own, "我的 Skill\n")
		has(t, name+" 放好之後", group(pc.munin(0, "requirement-setup"), met), id+"（wsl）")
		lacks(t, name+" 放好之後盤點", pc.munin(0, "requirement-backup"), id)
	}
}

// A10：一個帳號有 Munin 的入口、另一個帳號有自己寫的同名 Skill 時，確認過自己的那一份，沒有變動就不再詢問。
func TestOwnSkillBesideMuninEntryIsAskedOnce(t *testing.T) {
	t.Parallel()
	for _, own := range []string{"預設帳號", "另一個帳號"} { // 盤點先讀預設帳號，兩種先後都要成立
		m := newMachine(t)
		m.installMunin() // 預設帳號
		if own == "預設帳號" {
			m.must(os.Rename(m.path(".claude"), m.path("other")))
		}
		skill := map[string]string{"預設帳號": ".claude", "另一個帳號": "other"}[own] + "/skills/munin-settings/SKILL.md"
		m.write(m.path(skill), "我的 Skill\n")
		m.env = []string{"CLAUDE_CONFIG_DIR=" + m.path("other")}

		has(t, own, m.munin(3, "requirement-backup"), "有 2 項待決", "claude-skill:munin-settings｜類型 skill｜環境 wsl｜來源不明")
		m.apply(0, "requirement-backup", "items:\n  - {id: \"claude-skill:munin-settings\", purpose: 我的設定, category: required, source: \"https://example.invalid/mine\"}\nignore: [\"command:git\"]\n")
		for range 2 {
			m.munin(0, "requirement-backup")
		}
	}
}

// A12：四種組合都只接回原先啟用的功能，不需另外初始化，重跑沒有第二份庫或重複排程。
func TestRestoresOnlyWhatWasEnabled(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ memory, keeper bool }{
		"都沒有啟用": {}, "只有 Memory": {memory: true}, "只有 Keeper": {keeper: true}, "兩者都啟用": {true, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			old := oldComputer(t, c.memory, c.keeper)
			old.backUp()
			pc := newComputer(t)
			pc.clone(old.push())
			library := pc.files(pc.library())

			out := pc.munin(3, append([]string{"requirement-setup"}, pc.at()...)...)
			features := group(out, "原先啟用的功能")
			for label, enabled := range map[string]bool{"Memory": c.memory, "Keeper": c.keeper} {
				if strings.Contains(features, "[v] "+label) != enabled {
					t.Errorf("%s 原先啟用=%v：\n%s", label, enabled, features)
				}
			}
			for range 2 {
				out = pc.apply(0, "requirement-setup", defaults(t, out), pc.at()...)
				out = pc.munin(3, "requirement-setup") // 未勾選的選用項目仍可補裝
			}

			config := pc.read(pc.path(".munin/config.json"))
			if strings.Contains(config, `"memory_enabled": true`) != c.memory || strings.Contains(config, `"keeper"`) != c.keeper {
				t.Errorf("啟用狀態不符：%s", config)
			}
			if want, cron := map[bool]int{true: 1}[c.keeper], pc.schedules("crontab"); len(cron) != want || pc.schedules("automations") != nil {
				t.Errorf("排程 %v，預期 %d 個", cron, want)
			}
			if want := map[bool]int{true: 1}[c.memory]; len(pc.libraries()) != want {
				t.Errorf("記憶庫：%v", pc.libraries())
			}
			// 除了這台設備自己的 Keeper 紀錄，帶來的私人資料完全不變。
			for path, text := range pc.files(pc.library()) {
				if old, ok := library[path]; (!ok || old != text) && !strings.Contains(path, "keeper-devices") {
					t.Errorf("私人資料被改變：%s", path)
				}
			}
		})
	}
}

// 新版 ORCA 的偏好無法盤點，由本人清單保存。新電腦仍要列出核准的值，本人設定後才算完成。
func TestUnreadableOrcaPreferencesStayActionable(t *testing.T) {
	t.Parallel()
	old, pc := newMachine(t), newMachine(t)
	for _, m := range []*machine{old, pc} {
		m.write(m.path(".config/orca/profile-state.db"), "合成")
		m.mark("orca-stopped", true) // ORCA 沒有執行時，自動化也無法查詢
		m.installMunin()
	}
	list := filepath.Join(t.TempDir(), "list.yaml")
	old.write(list, `items:
  - {id: "orca-setting:theme", name: theme, kind: orca, purpose: 外觀, source: "orca-setting:theme", category: required, environments: [wsl], value: dark}
  - {id: "orca-automation:每週整理", name: 每週整理, kind: orca, purpose: 固定工作, source: "orca-automation:每週整理", category: required, environments: [wsl], value: FREQ=WEEKLY codex}
`)
	old.munin(3, "requirement-backup", "--list", list)
	old.apply(0, "requirement-backup", "items: [{id: \"orca-setting:theme\"}, {id: \"orca-automation:每週整理\"}]", "--list", list)
	pc.clone(old.push())
	manual := group(pc.munin(0, append([]string{"requirement-setup"}, pc.at()...)...), "需人工處理")
	has(t, "人工", manual, "orca-setting 無法盤點", "設定為 dark", "orca-automation 無法盤點", "需求為 FREQ=WEEKLY codex")
	// 無法盤點不代表沒有，直接重建可能多出一份相同的自動化。
	for line := range strings.Lines(manual) {
		if strings.Contains(line, "無法盤點") {
			has(t, "先核對", line, "不能確認是否已有相同設定。請先核對，確認缺少或不同時才處理：")
		}
	}

	out := pc.apply(0, "requirement-setup", "done: {wsl: [\"orca-setting:theme\", \"orca-automation:每週整理\"]}", pc.at()...)
	has(t, "本人已設定", group(out, "已符合，未重裝"), "orca-setting:theme（wsl）｜外觀｜本人回報已完成", "orca-automation:每週整理（wsl）｜固定工作｜本人回報已完成")
}

// 記憶庫搬到新位置後，狀態依本次選定的位置檢查，不回報已不存在的舊位置。
func TestMovedLibraryIsInspectedAtItsNewLocation(t *testing.T) {
	t.Parallel()
	old, pc := oldComputer(t, true, false), newComputer(t)
	old.backUp()
	pc.clone(old.push())
	pc.apply(0, "requirement-setup", "restore: [memory]\n", pc.at()...)
	moved := pc.path("moved-memory")
	pc.must(os.Rename(pc.library(), moved))
	features := group(pc.munin(3, "requirement-setup", "--data-root", moved, "--confirm"), "原先啟用的功能")
	has(t, "新位置", features, "Memory｜已接入，不重建")
	lacks(t, "新位置", features, "同步狀態：無法確認", "可能已移動")
}

// 安裝途中被強制中止後重跑，沿用已確認的選擇，不留下第二份庫或排程。
func TestInterruptedSetupResumes(t *testing.T) {
	t.Parallel()
	old, pc := oldComputer(t, true, true), newComputer(t)
	old.backUp()
	pc.clone(old.push())
	pc.mark("slow", true)
	file := filepath.Join(t.TempDir(), "confirmed.yaml")
	pc.write(file, "install: {wsl: [\"npm:synthetic-lint\"]}\nrestore: [memory]\n")
	cmd := pc.command(pc.installApp, append([]string{"requirement-setup", "--apply", file}, pc.at()...)...)
	pc.must(cmd.Start())
	for deadline := time.Now().Add(30 * time.Second); !strings.Contains(pc.read(filepath.Join(pc.state, "log")), "npm synthetic-lint"); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Error("沒有開始安裝")
			break
		}
	}
	pc.must(cmd.Process.Kill())
	cmd.Wait()
	pid, err := strconv.Atoi(strings.TrimSpace(pc.read(filepath.Join(pc.state, "slow"))))
	pc.must(err)
	child, err := os.FindProcess(pid) // 安裝指令不會隨 munin 結束
	pc.must(err)
	pc.must(child.Kill())

	pc.mark("slow", false)
	pc.log()
	out := pc.munin(3, "requirement-setup")
	has(t, "沿用的選擇", out, "[v] npm:synthetic-lint（wsl）", "[ ] npm:@openai/codex（wsl）", "[v] Memory", "[v] Keeper")
	pc.apply(0, "requirement-setup", "install: {wsl: [\"npm:synthetic-lint\", \"npm:@openai/codex\"]}\nrestore: [memory, keeper]\n")
	if got := sorted(pc.log()); !slices.Equal(got, []string{"npm @openai/codex", "npm synthetic-lint"}) {
		t.Errorf("執行的安裝：%v", got)
	}
	if len(pc.libraries()) != 1 || len(pc.schedules("crontab")) != 1 {
		t.Errorf("記憶庫 %v，排程 %v", pc.libraries(), pc.schedules("crontab"))
	}
}

// 新電腦選擇由 ORCA 喚醒 Keeper 時，重跑、ORCA 沒有執行與再次備份都不會多出排程。
func TestKeeperReturnsToOrca(t *testing.T) {
	t.Parallel()
	old, pc := oldComputer(t, true, true), newComputer(t)
	old.backUp()
	pc.clone(old.push())
	const install = "install: {wsl: [\"npm:@openai/codex\"]}\n"
	const confirmed = install + "restore: [memory, keeper]\nkeeper: {scheduler: orca, workspace: active}\n"
	once := func(when string) {
		t.Helper()
		if len(pc.schedules("automations")) != 1 || pc.schedules("crontab") != nil {
			t.Errorf("%s：ORCA %v，crontab %v", when, pc.schedules("automations"), pc.schedules("crontab"))
		}
	}
	has(t, "接回", pc.apply(0, "requirement-setup", confirmed, pc.at()...), "Keeper｜已接回，排程 orca")
	once("接回")
	pc.apply(0, "requirement-setup", confirmed)
	once("重跑")
	lacks(t, "再次備份", pc.munin(3, "requirement-backup"), "Munin Keeper")

	pc.mark("orca-stopped", true)
	has(t, "ORCA 未執行", pc.munin(3, "requirement-setup"), "[v] Keeper｜已啟用，但未確認排程存在")
	has(t, "無法確認時", pc.apply(1, "requirement-setup", confirmed), "接回失敗")
	once("ORCA 未執行")
	pc.mark("orca-stopped", false)
	has(t, "恢復後", pc.munin(3, "requirement-setup"), "Keeper｜排程已登記")
	once("恢復後")
}

func sorted(list []string) []string { slices.Sort(list); return list }
