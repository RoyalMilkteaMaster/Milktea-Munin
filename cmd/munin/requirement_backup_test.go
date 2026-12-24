package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"milktea-munin/environment"
)

// machine 是可替換的合成盤點來源，每個測試自行調整內容。
type machine struct {
	t      *testing.T
	home   string
	items  []environment.Item
	failed []string
}

func newMachine(t *testing.T, items ...environment.Item) *machine {
	t.Helper()
	m := &machine{t: t, home: newUser(t), items: slices.Clone(items)}
	m.use()
	return m
}

// use 切換到這台電腦。
func (m *machine) use() {
	m.t.Helper()
	useHome(m.t, m.home)
	scan, clock := scanEnvironment, now
	m.t.Cleanup(func() { scanEnvironment, now = scan, clock })
	now = func() time.Time { return time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC) }
	scanEnvironment = func() environment.Inventory {
		inventory := environment.Inventory{Items: slices.Clone(m.items)}
		for _, source := range []string{"apt", "npm", "pip", "command", "git-config", "claude-mcp", "winget", "windows-app"} {
			env, status := "wsl", environment.Scanned
			if strings.HasPrefix(source, "win") {
				env = "windows"
			}
			if slices.Contains(m.failed, source) {
				status = environment.Failed
				inventory.Items = slices.DeleteFunc(inventory.Items, func(i environment.Item) bool {
					return strings.HasPrefix(i.ID, source+":")
				})
			}
			inventory.Sources = append(inventory.Sources, environment.SourceStatus{Environment: env, Source: source, Status: status})
		}
		return inventory
	}
}

func (m *machine) remove(id string) {
	m.items = slices.DeleteFunc(m.items, func(i environment.Item) bool { return i.ID == id })
}

func (m *machine) backup(wantCode int, args ...string) string {
	m.t.Helper()
	var out bytes.Buffer
	if code := run(append([]string{"requirement-backup"}, args...), &out, &out); code != wantCode {
		m.t.Fatalf("結束碼 %d，預期 %d\n%s", code, wantCode, out.String())
	}
	return out.String()
}

func (m *machine) apply(wantCode int, decisions string, args ...string) string {
	m.t.Helper()
	path := filepath.Join(m.t.TempDir(), "decisions.yaml")
	write(m.t, path, decisions)
	return m.backup(wantCode, append([]string{"--apply", path}, args...)...)
}

func (m *machine) path(parts ...string) string {
	return filepath.Join(append([]string{m.home}, parts...)...)
}

func (m *machine) read(parts ...string) string {
	m.t.Helper()
	data, err := os.ReadFile(m.path(parts...))
	if err != nil {
		m.t.Fatal(err)
	}
	return string(data)
}

func apt(name, version string) environment.Item {
	return environment.Item{ID: "apt:" + name, Name: name, Kind: "cli", Environment: "wsl", Version: version, Source: "apt:" + name, Location: "/home/synthetic/bin/" + name}
}

func winget(id, name string) environment.Item {
	return environment.Item{ID: "winget:" + id, Name: name, Kind: "app", Environment: "windows", Version: "3.0", Source: "winget:" + id}
}

const commonFile = "agents-memory/environment/common/requirements.yaml"

const firstDecisions = `items:
  - id: apt:ripgrep
    purpose: 搜尋文字
    category: required
    version: ">=14"
  - id: winget:Synthetic.Editor
    purpose: 編輯文件
    category: optional
    recommended: true
ignore: [apt:noise]
`

// 首次盤點先列待決且不變更資料，確認後保存可攜需求，本機資訊只留在 Runtime Root。
func TestBackupConfirmsBeforeSaving(t *testing.T) {
	m := newMachine(t, apt("ripgrep", "14.1.0"), apt("noise", "1.0"), winget("Synthetic.Editor", "Editor"))
	out := m.backup(exitNeedsConfirm)
	wantContains(t, out, "尚未變更任何資料", "apt:ripgrep", "apt:noise", "winget:Synthetic.Editor")
	if entries, _ := os.ReadDir(m.home); len(entries) != 0 {
		t.Fatalf("確認前不應寫入：%v", entries)
	}

	wantContains(t, m.apply(exitOK, firstDecisions), "2026-01-05", "必要 1", "選用 1", "忽略 1")
	want := `version: 1
items:
  - id: apt:ripgrep
    name: ripgrep
    kind: cli
    purpose: 搜尋文字
    source: apt:ripgrep
    category: required
    environments: [wsl]
    version: '>=14'
  - id: winget:Synthetic.Editor
    name: Editor
    kind: app
    purpose: 編輯文件
    source: winget:Synthetic.Editor
    category: optional
    recommended: true
    environments: [windows]
  - id: apt:noise
    name: noise
    kind: cli
    source: apt:noise
    category: ignored
    environments: [wsl]
`
	if got := m.read(commonFile); got != want {
		t.Errorf("可攜需求內容不符：\n%s", got)
	}
	// 只啟用 Requirement：不建記憶根文件、不啟用 Memory 或 Keeper。
	if got := names(snapshot(t, m.path("agents-memory"))); !slices.Equal(got, []string{"environment/", "environment/common/", "environment/common/requirements.yaml"}) {
		t.Errorf("建立了預期外的內容：%v", got)
	}
	if config := m.read(".munin/config.json"); strings.Contains(config, "memory_enabled") || strings.Contains(config, "keeper") {
		t.Errorf("啟用了其他模組：%s", config)
	}
	wantContains(t, m.read(".munin/environment/baseline.json"), "2026-01-05T09:00:00Z", "14.1.0", "/home/synthetic/bin/ripgrep")

	// 已分類與永久忽略的項目不再詢問，重跑不改寫可攜需求。
	before := snapshot(t, m.path("agents-memory"))
	if out := m.backup(exitOK); strings.Contains(out, "noise") {
		t.Errorf("再次提出已忽略的項目：\n%s", out)
	}
	wantSame(t, before, snapshot(t, m.path("agents-memory")))
}

// secondDevice 模擬另一台電腦取得同一份已同步的私人資料。
func secondDevice(t *testing.T, first *machine, items ...environment.Item) *machine {
	t.Helper()
	second := newMachine(t, items...)
	if err := os.CopyFS(second.path("agents-memory"), os.DirFS(first.path("agents-memory"))); err != nil {
		t.Fatal(err)
	}
	second.backup(exitOK, "--data-root", second.path("agents-memory"), "--confirm")
	return second
}

// A10：新增項目可辨識分類，單機移除不改其他電腦的需求，忽略不再詢問。
func TestOneMachineChangeKeepsOtherMachines(t *testing.T) {
	desk := newMachine(t, apt("ripgrep", "14.1.0"), apt("noise", "1.0"), winget("Synthetic.Editor", "Editor"))
	desk.apply(exitOK, firstDecisions)
	laptop := secondDevice(t, desk, apt("ripgrep", "14.1.0"), apt("noise", "1.0"), winget("Synthetic.Editor", "Editor"))
	common := laptop.read(commonFile)

	// 手動新增一項，另移除一項。新增不會自動成為需求。
	laptop.items = append(laptop.items, apt("jq", "1.7"))
	laptop.remove("winget:Synthetic.Editor")
	before := snapshot(t, laptop.home)
	out := laptop.backup(exitNeedsConfirm)
	wantContains(t, out, "有 2 項待決", "新發現，尚未分類：\n  - apt:jq", "這次未偵測到，需求未變更：\n  - winget:Synthetic.Editor")
	wantSame(t, before, snapshot(t, laptop.home))

	// 沒有指明範圍時不改共用需求，先詢問。
	remove := "ignore: [winget:Synthetic.Editor]\n"
	wantContains(t, laptop.apply(exitNeedsConfirm, remove), "winget:Synthetic.Editor 是共用需求", "--profile")
	wantSame(t, before, snapshot(t, laptop.home))

	// 只處理移除項，未決的新增項下次仍會提出。
	wantContains(t, laptop.apply(exitOK, remove, "--profile", "laptop"), "apt:jq", "個別清單 laptop")
	if got := laptop.read(commonFile); got != common {
		t.Errorf("單機移除改動了共用需求：\n%s", got)
	}
	profile := laptop.read("agents-memory/environment/profiles/laptop.yaml")
	wantContains(t, profile, "base: common", "winget:Synthetic.Editor", "category: ignored")
	if strings.Contains(profile, "ripgrep") {
		t.Errorf("個別清單應只有差異：\n%s", profile)
	}
	out = laptop.backup(exitNeedsConfirm)
	wantContains(t, out, "有 1 項待決", "apt:jq")
	laptop.apply(exitOK, "items: [{id: apt:jq, purpose: 處理 JSON, category: project}]\n")
	laptop.backup(exitOK)

	// 永久忽略的項目出現在其他環境也不再詢問。
	noise := apt("noise", "1.0")
	noise.Environment = "windows"
	laptop.items = append(laptop.items, noise)
	laptop.backup(exitOK)

	// 回到第一台，同步後原需求仍在，沒有因另一台移除而消失。
	desk.use()
	if err := os.WriteFile(desk.path(commonFile), []byte(laptop.read(commonFile)), 0o600); err != nil {
		t.Fatal(err)
	}
	out = desk.backup(exitOK)
	wantContains(t, out, "必要 1、選用 1、專案限定 1、忽略 1")
}

func TestRemovalDecisions(t *testing.T) {
	m := newMachine(t, apt("ripgrep", "14.1.0"), winget("Synthetic.Editor", "Editor"))
	m.apply(exitOK, strings.Replace(firstDecisions, "ignore: [apt:noise]\n", "", 1))
	common := m.read(commonFile)

	// 來源盤點失敗時，不能當成已移除，基準也不能遺失。
	m.failed = []string{"apt"}
	wantContains(t, m.backup(exitOK), "不能判斷是否已移除：\n  - apt:ripgrep（wsl）", "盤點缺口：\n  - apt（wsl）")
	m.failed = nil
	m.remove("apt:ripgrep")
	wantContains(t, m.backup(exitNeedsConfirm), "這次未偵測到，需求未變更：\n  - apt:ripgrep")

	// 未決項目跨次保留，維持需求後不再詢問。
	wantContains(t, m.apply(exitOK, "keep: []\n"), "這次未偵測到")
	wantContains(t, m.backup(exitNeedsConfirm), "apt:ripgrep")
	m.apply(exitOK, "keep: [apt:ripgrep]\n")
	wantContains(t, m.backup(exitOK), "本機未偵測到（未安裝，或不在自動盤點範圍）：\n  - apt:ripgrep")

	// 重新安裝不需再分類，再次移除會再問。使用者可明示影響所有電腦。
	m.items = append(m.items, apt("ripgrep", "15.0"))
	m.backup(exitOK)
	if got := m.read(commonFile); got != common {
		t.Errorf("需求不應改變：\n%s", got)
	}
	m.remove("apt:ripgrep")
	m.apply(exitOK, "items: [{id: apt:ripgrep, category: optional, scope: common}]\nkeep: []\n")
	wantContains(t, m.read(commonFile), "id: apt:ripgrep", "purpose: 搜尋文字", "category: optional")
}

func TestVersionAndSettingChanges(t *testing.T) {
	setting := environment.Item{ID: "git-config:pull.rebase", Name: "pull.rebase", Kind: "git", Environment: "wsl", Value: "true", Source: "git-config:pull.rebase"}
	m := newMachine(t, apt("ripgrep", "14.1.0"), setting)
	m.apply(exitOK, `items:
  - {id: apt:ripgrep, purpose: 搜尋文字, category: required}
  - {id: git-config:pull.rebase, purpose: 保持線性歷史, category: required}
`)
	wantContains(t, m.read(commonFile), `value: "true"`)
	m.items[0].Version = "15.0"
	wantContains(t, m.backup(exitOK), "apt:ripgrep（wsl）14.1.0 → 15.0")

	m.items[1].Value = "false"
	wantContains(t, m.backup(exitNeedsConfirm), "設定值或來源與需求不同，需求未變更：\n  - git-config:pull.rebase", "設定值 false")
	m.apply(exitOK, "keep: [git-config:pull.rebase]\n")
	m.backup(exitOK)
	wantContains(t, m.read(commonFile), `value: "true"`)

	// 同一項目出現在另一個環境，由使用者決定是否擴大適用範圍。
	windows := setting
	windows.Environment = "windows"
	m.items = append(m.items, windows)
	wantContains(t, m.backup(exitNeedsConfirm), "出現在未列入的環境：\n  - git-config:pull.rebase")
	m.apply(exitOK, "items: [{id: git-config:pull.rebase, scope: common}]\n")
	wantContains(t, m.read(commonFile), "environments: [wsl, windows]")
	m.backup(exitOK)
}

func TestSingleAndIndependentLists(t *testing.T) {
	m := newMachine(t, apt("ripgrep", "14.1.0"))
	decision := "items: [{id: apt:ripgrep, purpose: 搜尋文字, category: required}]\n"
	m.apply(exitOK, decision, "--mode", "single")
	m.remove("apt:ripgrep")
	wantContains(t, m.apply(exitNeedsConfirm, "ignore: [apt:ripgrep]\n"), "會影響使用同一份清單的所有電腦")
	if _, err := os.Stat(m.path("agents-memory/environment/profiles")); err == nil {
		t.Error("單一共用不應建立個別清單")
	}

	// 完全獨立的電腦不讀也不寫共用清單。
	other := newMachine(t, apt("fd", "10.0"))
	if err := os.CopyFS(other.path("agents-memory"), os.DirFS(m.path("agents-memory"))); err != nil {
		t.Fatal(err)
	}
	common := other.read(commonFile)
	place := []string{"--data-root", other.path("agents-memory"), "--confirm", "--mode", "independent"}
	wantContains(t, other.backup(exitNeedsConfirm, place...), "需要名稱")
	out := other.apply(exitOK, "items: [{id: apt:fd, purpose: 找檔案, category: required}]\n", append(place, "--profile", "lab")...)
	wantContains(t, out, "清單模式：independent，個別清單 lab", "必要 1、")
	wantContains(t, other.read("agents-memory/environment/profiles/lab.yaml"), "base: none", "apt:fd")
	if got := other.read(commonFile); got != common {
		t.Errorf("獨立清單改動了共用清單：\n%s", got)
	}
	wantContains(t, other.apply(exitFailed, "items: [{id: apt:fd, scope: common}]\n"), "不寫入共用清單")

	// 改回共用加差異後，保留自己的項目並取得共用需求。
	wantContains(t, other.backup(exitOK, "--mode", "layered"), "清單模式：layered，個別清單 lab", "必要 2、")

	// 由共用改為獨立時帶入目前生效的需求。
	wantContains(t, other.backup(exitOK, "--mode", "independent"), "必要 2、")
	wantContains(t, other.read("agents-memory/environment/profiles/lab.yaml"), "base: none", "apt:ripgrep")

	// 其他電腦不得順手改變既有清單的模式。
	third := newMachine(t, apt("fd", "10.0"))
	if err := os.CopyFS(third.path("agents-memory"), os.DirFS(other.path("agents-memory"))); err != nil {
		t.Fatal(err)
	}
	wantContains(t, third.backup(exitNeedsConfirm, "--data-root", third.path("agents-memory"), "--confirm", "--profile", "lab", "--mode", "layered"), "可能由其他電腦使用")
	wantContains(t, third.backup(exitOK, "--data-root", third.path("agents-memory"), "--confirm", "--profile", "lab"), "清單模式：independent，個別清單 lab")
}

// 本人清單與盤點合併，無法由程式判斷的改名、合併或替代只標示、不自行決定。
func TestUserListAndItemsNeedingJudgment(t *testing.T) {
	m := newMachine(t, apt("ripgrep", "14.1.0"), winget("Synthetic.OldNotes", "OldNotes"))
	list := filepath.Join(t.TempDir(), "list.yaml")
	write(t, list, `items:
  - {name: RipGrep, purpose: 搜尋文字, category: required}
  - {name: 合成錄音程式, purpose: 會議錄音}
`)
	out := m.backup(exitNeedsConfirm, "--list", list)
	wantContains(t, out, "apt:ripgrep｜名稱 RipGrep｜類型 cli｜環境 wsl｜版本 14.1.0｜用途 搜尋文字｜分類 required",
		"未能對應到盤點結果：\n  - user:合成錄音程式", "來源不明")
	out = m.apply(exitOK, `items:
  - {id: apt:ripgrep}
  - {id: winget:Synthetic.OldNotes, purpose: 筆記, category: required}
  - id: user:合成錄音程式
    kind: app
    source: https://example.invalid/recorder
    category: optional
    environments: [windows]
`, "--list", list)
	wantContains(t, out, "必要 2、選用 1")
	wantContains(t, m.backup(exitOK, "--list", list), "必要 2、選用 1")

	m.remove("winget:Synthetic.OldNotes")
	m.items = append(m.items, winget("Synthetic.OldNotes.Next", "OldNotes.Next"))
	out = m.backup(exitNeedsConfirm)
	wantContains(t, out, "winget:Synthetic.OldNotes.Next｜名稱 OldNotes.Next｜類型 app｜環境 windows｜版本 3.0｜需判斷是否相關 winget:Synthetic.OldNotes")
	m.apply(exitOK, "items: [{id: winget:Synthetic.OldNotes, source: winget:Synthetic.OldNotes.Next, scope: common}]\n")
	wantContains(t, m.backup(exitOK), "必要 2、選用 1")
}

// 使用者確認合併後，兩個識別視為同一項需求。
func TestMergedItemsAreOneRequirement(t *testing.T) {
	manual := environment.Item{ID: "command:rg", Name: "rg", Kind: "cli", Environment: "wsl"}
	m := newMachine(t, apt("ripgrep", "14.1.0"), manual)
	wantContains(t, m.apply(exitOK, "items: [{id: apt:ripgrep, purpose: 搜尋文字, category: required, aliases: [command:rg]}]\n"), "必要 1、")
	m.remove("apt:ripgrep")
	m.backup(exitOK)
	m.remove("command:rg")
	wantContains(t, m.backup(exitNeedsConfirm), "這次未偵測到，需求未變更：\n  - apt:ripgrep")
}

func TestUnsafeOrIncompleteDecisionsChangeNothing(t *testing.T) {
	m := newMachine(t, apt("ripgrep", "14.1.0"), apt("jq", "1.7"))
	for _, c := range []struct{ decisions, want string }{
		{"items: [{id: apt:ripgrep, category: required}]", "缺少 purpose"},
		{"items: [{id: apt:ripgrep, purpose: a, category: must}]", "category 必須是"},
		{"items: [{id: apt:ripgrep, purpose: a, category: required, version: 14.1.0}]", "version 必須是條件"},
		{"items: [{id: apt:ripgrep, purpose: 位於 /home/synthetic/bin, category: required}]", "含本機路徑"},
		{`items: [{id: apt:ripgrep, purpose: a, category: required, value: 'D:\tools'}]`, "含本機路徑"},
		{"items: [{id: apt:ripgrep, purpose: a, category: required, source: 'https://u:synthetic@example.invalid/x'}]", "疑似含憑證"},
		{"items: [{id: apt:ripgrep, purpose: a, category: required, value: 'token=synthetic-value'}]", "疑似含憑證"},
		{"items: [{id: apt:ripgrep, purpos: a}]", "purpos"},
		{"ignore: [apt:jq]\nkeep: [apt:ripgrep]", "新項目需要分類"},
		{"ignore: [apt:jq, apt:jq]", "重複決定"},
	} {
		out := m.apply(exitFailed, "ignore: [apt:jq]\n"+c.decisions)
		if strings.HasPrefix(c.decisions, "ignore") {
			out = m.apply(exitFailed, c.decisions)
		}
		wantContains(t, out, c.want, "未完成")
		if strings.Contains(out, "synthetic-value") {
			t.Errorf("輸出洩露內容：%s", out)
		}
	}
	m.backup(exitUsage, "extra")
	m.backup(exitFailed, "--profile", "../outside")
	m.backup(exitFailed, "--mode", "other")
	if entries, _ := os.ReadDir(m.home); len(entries) != 0 {
		t.Errorf("失敗時不應寫入：%v", entries)
	}
}

func TestKeepsManualEditsAndUnknownFields(t *testing.T) {
	m := newMachine(t, apt("ripgrep", "14.1.0"), apt("jq", "1.7"))
	m.apply(exitOK, "items: [{id: apt:ripgrep, purpose: 搜尋文字, category: required}]\n")
	edited := `# 我的說明
version: 1
future: {keep: 1}
items:
  # 手動加上的註解
  - id: apt:ripgrep
    login: https://example.invalid/login # 其他模組的欄位
    name: ripgrep
    kind: cli
    purpose: 搜尋文字
    source: apt:ripgrep
    category: required
    environments: [wsl]
`
	write(t, m.path(commonFile), strings.ReplaceAll(edited, "\n", "\r\n"))
	m.apply(exitOK, "items: [{id: apt:ripgrep, category: optional, scope: common}]\nignore: [apt:jq]\n")
	got := m.read(commonFile)
	want := strings.Replace(edited, "required", "optional", 1)
	if !strings.HasPrefix(strings.ReplaceAll(got, "\r\n", "\n"), want) {
		t.Errorf("手動內容未保留：\n%s", got)
	}

	// 盤點期間檔案被修改時不覆寫。
	scan := scanEnvironment
	m.items = append(m.items, apt("fd", "10.0"))
	scanEnvironment = func() environment.Inventory {
		write(t, m.path(commonFile), got+"# 同時修改\n")
		return scan()
	}
	wantContains(t, m.apply(exitFailed, "ignore: [apt:fd]\n"), "已被修改，未覆寫")
	wantContains(t, m.read(commonFile), "# 同時修改")

	write(t, m.path(commonFile), "<<<<<<< 衝突\n")
	wantContains(t, m.backup(exitFailed), "未變更")
}

func TestBackupRespectsDataOwnershipAndMemory(t *testing.T) {
	m := newMachine(t, apt("ripgrep", "14.1.0"))
	library := m.path("agents-memory")
	write(t, filepath.Join(library, "MEMORY.md"), "既有\n")
	before := snapshot(t, m.home)
	wantContains(t, m.backup(exitNeedsConfirm), "這是你本人的記憶庫嗎")
	wantSame(t, before, snapshot(t, m.home))

	// 先用 Requirement，之後再啟用 Memory，接到同一個位置。
	m = newMachine(t, apt("ripgrep", "14.1.0"))
	m.apply(exitOK, "ignore: [apt:ripgrep]\n")
	wantContains(t, memoryInit(t, exitOK), "已連接既有記憶庫："+m.path("agents-memory"))
	m.backup(exitOK)
	wantContains(t, m.read(".munin/config.json"), `"memory_enabled": true`, `"mode": "layered"`)
}

// 只啟用 Requirement 時已有記憶庫位置，記憶功能仍不得寫入，啟用 Memory 後才可使用。
func TestRequirementAloneDoesNotOpenMemory(t *testing.T) {
	m := newMachine(t, apt("ripgrep", "14.1.0"), apt("noise", "1.0"), winget("Synthetic.Editor", "Editor"))
	m.apply(exitOK, firstDecisions)
	project := newProject(t, m.path("甲"), "甲")
	before := snapshot(t, m.home)
	for _, command := range []string{"project-show", "project-update"} {
		wantContains(t, munin(t, exitFailed, command, "--dir", project), "尚未啟用 Memory", "memory-init")
	}
	wantSame(t, before, snapshot(t, m.home))

	memoryInit(t, exitOK)
	munin(t, exitOK, "project-update", "--dir", project, "--summary", "甲簡介")
}

func mcp(name, env, source string) environment.Item {
	return environment.Item{ID: "claude-mcp:" + name, Name: name, Kind: "mcp", Environment: env, Source: source}
}

func gitSetting(name, env, value string) environment.Item {
	id := "git-config:" + name
	return environment.Item{ID: id, Name: name, Kind: "git", Environment: env, Value: value, Source: id}
}

// entry 取出 YAML 中一筆需求的文字。
func entry(t *testing.T, content, id string) string {
	t.Helper()
	_, rest, found := strings.Cut(content, "  - id: "+id+"\n")
	if !found {
		t.Fatalf("缺少 %s：\n%s", id, content)
	}
	body, _, _ := strings.Cut(rest, "  - id: ")
	return body
}

// MCP 的取得來源與全域套件的識別相同時，仍是兩項需求。
func TestInstallSourceIsNotIdentity(t *testing.T) {
	docs := mcp("docs", "wsl", "npm:docs-mcp")
	pkg := environment.Item{ID: "npm:docs-mcp", Name: "docs-mcp", Kind: "package", Environment: "wsl", Source: "npm:docs-mcp"}
	a := "  - {id: claude-mcp:docs, purpose: 查文件, category: required}\n"
	b := "  - {id: npm:docs-mcp, purpose: 指令, category: optional}\n"
	for _, decisions := range []string{"items:\n" + a + b, "items:\n" + b + a} {
		m := newMachine(t, docs, pkg)
		m.apply(exitOK, decisions)
		content := m.read(commonFile)
		wantContains(t, entry(t, content, "claude-mcp:docs"), "purpose: 查文件", "category: required")
		wantContains(t, entry(t, content, "npm:docs-mcp"), "purpose: 指令", "category: optional")
		m.remove("claude-mcp:docs")
		wantContains(t, m.backup(exitNeedsConfirm), "這次未偵測到，需求未變更：\n  - claude-mcp:docs")
	}

	// 同一份決定中，明列的識別只影響自己，不會改到以它為別名的另一項。
	m := newMachine(t, docs, pkg)
	m.apply(exitOK, "items: [{id: claude-mcp:docs, purpose: 查文件, category: required, aliases: [npm:docs-mcp]}]\nignore: [npm:docs-mcp]\n")
	wantContains(t, entry(t, m.read(commonFile), "claude-mcp:docs"), "category: required")
	wantContains(t, entry(t, m.read(commonFile), "npm:docs-mcp"), "category: ignored")

	m = newMachine(t, docs, pkg)
	wantContains(t, m.apply(exitOK, "items:\n"+a), "有 1 項待決", "npm:docs-mcp")
	wantContains(t, m.apply(exitOK, "ignore: [npm:docs-mcp]\n", "--profile", "p"), "必要 1、選用 0、專案限定 0、忽略 1")
}

// 同一設定在各環境的值不同時，逐一列出並分別保存。
func TestSettingValuesDifferByEnvironment(t *testing.T) {
	both := []environment.Item{gitSetting("core.autocrlf", "wsl", "input"), gitSetting("core.autocrlf", "windows", "true")}
	m := newMachine(t, both...)
	wantContains(t, m.backup(exitNeedsConfirm), "設定值 wsl=input、windows=true")
	m.apply(exitOK, "items: [{id: git-config:core.autocrlf, purpose: 換行, category: required}]\n")
	wantContains(t, m.read(commonFile), `values: {windows: "true", wsl: input}`, "environments: [wsl, windows]")
	m.backup(exitOK)

	// 只有一個環境改變時，不影響另一個環境的值。
	m.items[1].Value = "false"
	wantContains(t, m.backup(exitNeedsConfirm), "設定值 false", "需求為 true", "環境 windows")
	m.apply(exitOK, "items: [{id: git-config:core.autocrlf, scope: common}]\n")
	wantContains(t, m.read(commonFile), `values: {windows: "false", wsl: input}`)

	// 使用者可以只確認其中一個環境，另一個仍待決。
	m = newMachine(t, both...)
	wantContains(t, m.apply(exitOK, "items: [{id: git-config:core.autocrlf, purpose: 換行, category: required, environments: [wsl]}]\n"),
		"有 1 項待決", "設定值 true")
	wantContains(t, m.read(commonFile), "value: input", "environments: [wsl]")
	m.apply(exitOK, "items: [{id: git-config:core.autocrlf, scope: common}]\n")
	wantContains(t, m.read(commonFile), `values: {windows: "true", wsl: input}`)

	// 也可以指定所有環境使用同一個值。
	m = newMachine(t, both...)
	m.apply(exitOK, "items: [{id: git-config:core.autocrlf, purpose: 換行, category: required, value: input}]\n")
	if content := m.read(commonFile); !strings.Contains(content, "value: input") || strings.Contains(content, "values:") {
		t.Errorf("應只有一個值：\n%s", content)
	}
	m = newMachine(t, both...)
	wantContains(t, m.apply(exitFailed, "items: [{id: git-config:core.autocrlf, purpose: a, category: required, values: {mac: x}}]\n"), "values")
	wantContains(t, m.apply(exitFailed, "items: [{id: git-config:core.autocrlf, purpose: a, category: required, values: {wsl: /home/synthetic/x}}]\n"), "含本機路徑")
}

func TestChangedSourceNeedsConfirmation(t *testing.T) {
	m := newMachine(t, mcp("notes", "wsl", "https://old.example.invalid"))
	m.apply(exitOK, "items: [{id: claude-mcp:notes, purpose: 筆記, category: required}]\n")
	common := m.read(commonFile)
	m.items[0].Source = "https://new.example.invalid"
	for range 2 { // 未決時每次都會再提出
		wantContains(t, m.backup(exitNeedsConfirm), "claude-mcp:notes", "來源 https://new.example.invalid", "需求為 https://old.example.invalid")
		m.apply(exitOK, "keep: []\n")
	}
	if m.read(commonFile) != common {
		t.Error("確認前不應改變需求")
	}
	m.apply(exitOK, "keep: [claude-mcp:notes]\n")
	m.backup(exitOK)
	m.items[0].Source = "" // 改用無法辨識來源的寫法
	wantContains(t, m.backup(exitNeedsConfirm), "來源不明", "需求為 https://old.example.invalid")
	wantContains(t, m.apply(exitFailed, "items: [{id: claude-mcp:notes, scope: common}]\n"), "缺少 source")
	m.apply(exitOK, "items: [{id: claude-mcp:notes, source: 'https://third.example.invalid', scope: common}]\n")
	wantContains(t, m.read(commonFile), "source: https://third.example.invalid")
	m.backup(exitOK)

	// 已確認的項目以不同來源出現在另一個環境時，不得沿用原來源擴大適用範圍。
	m.items = append(m.items, mcp("notes", "windows", "https://b.example.invalid"))
	wantContains(t, m.backup(exitNeedsConfirm), "出現在未列入的環境", "來源 https://b.example.invalid")
	wantContains(t, m.apply(exitFailed, "items: [{id: claude-mcp:notes, scope: common}]\n"), "缺少 source")

	// 各環境同名但來源不同，逐一列出，由使用者指明。
	m = newMachine(t, mcp("notes", "wsl", "https://a.example.invalid"), mcp("notes", "windows", "https://b.example.invalid"))
	wantContains(t, m.backup(exitNeedsConfirm), "來源 wsl=https://a.example.invalid、windows=https://b.example.invalid")
	wantContains(t, m.apply(exitFailed, "items: [{id: claude-mcp:notes, purpose: 筆記, category: required}]\n"), "缺少 source")
	wantContains(t, m.apply(exitOK, `items:
  - {id: claude-mcp:notes, purpose: 筆記, category: required, source: 'https://a.example.invalid', environments: [wsl]}
  - {id: claude-mcp:notes-windows, name: notes, kind: mcp, purpose: 筆記, category: required, source: 'https://b.example.invalid', environments: [windows], aliases: [claude-mcp:notes]}
`), "必要 2、")
	m.backup(exitOK)
}

// 本人清單明列的欄位不得無聲丟棄。
func TestUserListFieldsAreKeptOrAsked(t *testing.T) {
	list := filepath.Join(t.TempDir(), "list.yaml")
	manual := environment.Item{ID: "command:rg", Name: "rg", Kind: "cli", Environment: "wsl"}
	m := newMachine(t, apt("ripgrep", "14.1.0"), manual, apt("jq", "1.7"))
	write(t, list, "items: [{name: ripgrep, purpose: 搜尋文字, category: required, environments: [wsl, linux], aliases: [command:rg], version: '>=14'}]\n")
	wantContains(t, m.backup(exitNeedsConfirm, "--list", list), "適用 wsl、linux", "別名 command:rg", "版本條件 >=14")
	m.apply(exitOK, "items: [{id: apt:ripgrep}]\nignore: [apt:jq]\n", "--list", list)
	wantContains(t, entry(t, m.read(commonFile), "apt:ripgrep"), "environments: [wsl, linux]", "aliases: ['command:rg']", "version: '>=14'")

	// 內容相同就不再詢問，與已確認的需求不同時列為待決。
	m.backup(exitOK, "--list", list)
	write(t, list, "items: [{name: jq, purpose: 處理 JSON, category: required}, {name: RipGrep, category: optional, version: '>=15'}]\n")
	before := snapshot(t, m.home)
	out := m.backup(exitNeedsConfirm, "--list", list)
	wantContains(t, out, "有 2 項待決", "本人清單與已確認的需求不同，需求未變更：\n  - apt:jq", "分類 required", "  - apt:ripgrep", "分類 optional")
	wantSame(t, before, snapshot(t, m.home))
	out = m.apply(exitOK, "items: [{id: apt:jq, scope: common}]\nkeep: [apt:ripgrep]\n", "--list", list)
	wantContains(t, out, "必要 2、選用 0、專案限定 0、忽略 0")
	if strings.Contains(out, "項待決") {
		t.Errorf("已決定的項目仍列為待決：\n%s", out)
	}
	// 只列名稱也算要帶走，不能因先前忽略而略過。
	m.apply(exitOK, "items: [{id: apt:jq, category: ignored, scope: common}]\n")
	write(t, list, "items: [{name: jq}]\n")
	wantContains(t, m.backup(exitNeedsConfirm, "--list", list), "有 1 項待決", "apt:jq")
}

func TestEditAndKeepTogether(t *testing.T) {
	m := newMachine(t, apt("ripgrep", "14.1.0"), gitSetting("pull.rebase", "wsl", "true"))
	m.apply(exitOK, `items:
  - {id: apt:ripgrep, purpose: 搜尋文字, category: required}
  - {id: git-config:pull.rebase, purpose: 線性歷史, category: required}
`)
	m.remove("apt:ripgrep")
	m.items[0].Value = "false"
	m.apply(exitOK, `items:
  - {id: apt:ripgrep, category: optional, scope: common}
  - {id: git-config:pull.rebase, category: optional, scope: common}
keep: [apt:ripgrep, git-config:pull.rebase]
`)
	wantContains(t, m.backup(exitOK), "必要 0、選用 2")
	wantContains(t, m.read(commonFile), `value: "true"`) // 維持需求的值
}

// 同一項在不同環境各有變動時，一次確認要套用全部變動，否則未套用的部分必須維持待決。
func TestSimultaneousChangesOfOneItem(t *testing.T) {
	const id = "git-config:core.autocrlf"
	wsl, windows := gitSetting("core.autocrlf", "wsl", "input"), gitSetting("core.autocrlf", "windows", "false")
	start := func(items ...environment.Item) *machine {
		m := newMachine(t, gitSetting("core.autocrlf", "windows", "true"))
		m.apply(exitOK, "items: [{id: "+id+", purpose: 換行, category: required}]\n")
		m.items = items
		wantContains(t, m.backup(exitNeedsConfirm), "有 2 項待決", "設定值 input", "設定值 false")
		return m
	}
	for _, order := range [][]environment.Item{{wsl, windows}, {windows, wsl}} {
		m := start(order...)
		m.apply(exitOK, "items: [{id: "+id+", scope: common}]\n")
		wantContains(t, m.read(commonFile), `values: {windows: "false", wsl: input}`)
		m.backup(exitOK)

		// 只確認其中一個環境時，另一個仍待決。
		m = start(order...)
		wantContains(t, m.apply(exitOK, "items: [{id: "+id+", scope: common, environments: [windows]}]\n"), "仍有 1 項待決", "設定值 input")
		wantContains(t, m.read(commonFile), `value: "false"`, "environments: [windows]")

		m = start(order...)
		m.apply(exitOK, "keep: ["+id+"]\n")
		wantContains(t, m.read(commonFile), `value: "true"`, "environments: [windows]")
		m.backup(exitOK)
	}
}

// 來源只有一個欄位，任一環境的來源不同時都不能代為選擇。
func TestSimultaneousSourceChanges(t *testing.T) {
	const a, b, c = "https://a.example.invalid", "https://b.example.invalid", "https://c.example.invalid"
	confirm := "items: [{id: claude-mcp:notes, scope: common}]\n"
	start := func(items ...environment.Item) *machine {
		m := newMachine(t, items...)
		m.apply(exitOK, "items: [{id: claude-mcp:notes, purpose: 筆記, category: required}]\n")
		return m
	}
	for _, reversed := range []bool{false, true} {
		m := start(mcp("notes", "windows", a))
		m.items = []environment.Item{mcp("notes", "wsl", b), mcp("notes", "windows", c)}
		if reversed {
			slices.Reverse(m.items)
		}
		wantContains(t, m.apply(exitFailed, confirm), "缺少 source")

		// 兩個環境改成同一個來源時可以直接確認。
		m.items[0].Source, m.items[1].Source = b, b
		m.apply(exitOK, confirm)
		wantContains(t, m.read(commonFile), "source: "+b, "windows, wsl")
		m.backup(exitOK)
	}

	// 只有一個環境改變時，不能讓仍使用原來源的環境一併改掉。
	m := start(mcp("notes", "wsl", a), mcp("notes", "windows", a))
	m.items[1].Source = b
	wantContains(t, m.backup(exitNeedsConfirm), "環境 windows", "來源 "+b, "需求為 "+a)
	wantContains(t, m.apply(exitFailed, confirm), "缺少 source")
}

// 可攜需求與本人清單可以手動編輯，報告與錯誤訊息都不顯示其中的憑證。
func TestBackupHidesCredentials(t *testing.T) {
	setting := environment.Item{ID: "git-config:core.eol", Name: "core.eol", Kind: "git", Environment: "wsl", Value: "lf", Source: "git-config:core.eol"}
	m := newMachine(t, apt("ripgrep", "14.1.0"), setting)
	m.apply(exitOK, `items:
  - {id: apt:ripgrep, purpose: 搜尋文字, category: required}
  - {id: "git-config:core.eol", purpose: 換行, category: required}
`)
	good := m.read(commonFile)
	write(t, m.path(commonFile), strings.Replace(strings.Replace(good, "搜尋文字", "token=synthetic-secret-1", 1), "value: lf", "value: password=synthetic-secret-2", 1)+
		`  - {id: "user:https://name:synthetic-secret-3@a.example.com", name: x, kind: app, purpose: x, source: x, category: required, environments: [wsl]}
  - {id: "npm:quiet", name: x, kind: cli, purpose: x, source: "https://name:synthetic-secret-4@b.example.com", category: ignored}
  - {id: "claude-mcp:token=synthetic-secret-8", name: odd, kind: mcp, purpose: x, source: x, category: required, environments: [windows]}
`)
	m.items[1].Value = "crlf"
	list := filepath.Join(t.TempDir(), "list.yaml")
	write(t, list, `items: [{name: other, purpose: "api_key: synthetic-secret-5"}, {id: "apt:ripgrep", aliases: ["secret=synthetic-secret-6"]}]`)
	m.remove("apt:ripgrep")
	out := m.backup(exitNeedsConfirm, "--list", list)
	out += m.apply(exitFailed, `items: [{id: "user:https://name:synthetic-secret-7@c.example.com", category: optional}, {id: "user:https://name:synthetic-secret-7@c.example.com", category: optional}]`)
	if strings.Contains(out, "synthetic-secret") {
		t.Errorf("不應顯示憑證：\n%s", out)
	}
	wantContains(t, out, "可攜需求疑似含憑證，會隨私人資料同步，請移除：\n  - apt:ripgrep\n  - git-config:core.eol\n  - （疑似含憑證，已隱藏）\n  - npm:quiet\n  - （疑似含憑證，已隱藏）\n",
		"用途 （疑似含憑證，已隱藏）", "- git-config:core.eol｜")

	// 只隱藏顯示內容，識別仍可用來修正，未決項目下次仍會列出。
	m.items = append(m.items, environment.Item{ID: "claude-mcp:token=synthetic-secret-8", Name: "odd", Kind: "mcp", Environment: "wsl"}, npm("odd", "1.0"))
	m.apply(exitOK, `{items: [{id: "git-config:core.eol", value: crlf, scope: common}], keep: [apt:ripgrep]}`)
	wantContains(t, m.read(commonFile), "value: crlf", "token=synthetic-secret-1")
	out = m.backup(exitNeedsConfirm)
	wantContains(t, out, "出現在未列入的環境：\n  - （疑似含憑證，已隱藏）｜名稱 odd", "npm:odd｜", "需判斷是否相關 （疑似含憑證，已隱藏）")
	if strings.Contains(out, "synthetic-secret") {
		t.Errorf("不應顯示憑證：\n%s", out)
	}
}

// 要帶走或待決的項目都提醒，忽略的不提醒。只在其中一個環境找不到時仍要提醒，因此不以未偵測到排除。
func TestInstructionsNotSaved(t *testing.T) {
	item := func(id, category string) environment.Requirement {
		return environment.Requirement{ID: id, Category: category}
	}
	kept, ignored := item("orca-automation:保留", environment.Required), item("orca-automation:忽略", environment.Ignored)
	partly, removed := item("orca-automation:只在 WSL", environment.Required), item("orca-automation:由 Windows 移除", environment.Required)
	got := instructionsNotSaved(&environment.Report{
		Requirements: []environment.Requirement{kept, ignored, partly, removed, item("orca-setting:theme", environment.Required)},
		Missing:      []environment.Requirement{partly},
		Pending: []environment.Pending{
			{Reason: environment.RemovedItem, Item: removed},
			{Reason: environment.Changed, Item: kept},
			{Reason: environment.NewItem, Item: item("orca-bot:新的", "")},
		},
	})
	if want := []string{"orca-automation:保留", "orca-automation:只在 WSL", "orca-automation:由 Windows 移除", "orca-bot:新的"}; !slices.Equal(got, want) {
		t.Errorf("得到 %v，預期 %v", got, want)
	}
}
