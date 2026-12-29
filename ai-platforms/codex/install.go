// Package codex 把 Munin 的四個管理入口與記憶指引接到 Codex。
// 安裝位置、呼叫方式與實測限制見同目錄的 README.md。
package codex

import (
	"cmp"
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"milktea-munin/memory"
	"milktea-munin/templates"
)

var (
	//go:embed openai.yaml
	manualOnly string
	//go:embed entry.md
	entry string
	//go:embed connect.md
	connectStep string
	//go:embed guidance.md
	guidance string

	accountName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@-]*$`)
	keyValue    = regexp.MustCompile(`^([ \t]*[^ \t#:][^:]*:[ \t]+)([^ \t"'|>*%].*)$`)
	plainPath   = regexp.MustCompile(`^[A-Za-z0-9_./:-]+$`)
)

const (
	begin      = memory.GuidanceMarker + " -->"
	end        = "<!-- munin:end -->"
	entryMark  = "<!-- munin:entry"
	memoryInit = "munin-memory-init"
	newPC      = "munin-newpc-requirement-setup"
)

// Entries 是公開的四個管理入口。
var Entries = []string{memoryInit, "munin-make-a-requirement-backup", newPC, "munin-settings"}

// Options 指定要安裝的 Codex 帳號。路徑必須是絕對路徑。
type Options struct {
	Home, RuntimeRoot string
	Folder            string // Codex 設定目錄，不同帳號各有一個
	Executable        string // 安裝後的執行檔，同一目錄須有 skills/
	Connect           string // 要接入的帳號名稱，空字串表示維持現狀
}

// Report 說明安裝後的狀態。
type Report struct {
	Account  string // 已接入的帳號識別，空字串表示尚未接入
	Warnings []string
}

// ValidAccount 限制帳號名稱，它會用在授權設定。
func ValidAccount(name string) bool { return accountName.MatchString(name) }

// Folder 回傳目前的 Codex 設定目錄，判斷方式與 Codex 相同。
func Folder(home string) string {
	return cmp.Or(os.Getenv("CODEX_HOME"), filepath.Join(home, ".codex"))
}

// Account 回傳目前設定目錄已接入的帳號識別，其他情況一律為 memory.Unconnected。
func Account(home, runtimeRoot string) string {
	return cmp.Or(memory.ConnectedAccount(runtimeRoot, filepath.Join(Folder(home), "AGENTS.md")), memory.Unconnected)
}

// Install 安裝或更新四個入口，已接入時一併更新指引區段。全部檢查通過才寫入，不改動其他內容。
func Install(o Options) (*Report, error) {
	if info, err := os.Stat(o.Folder); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("找不到 Codex 設定目錄 %s，請先啟動一次 Codex，或以 --codex-home 指定", o.Folder)
	}
	agents := filepath.Join(o.Folder, "AGENTS.md")
	guide, err := open(agents)
	if err != nil {
		return nil, err
	}
	before, section, after, err := splitSection(guide.content)
	if err != nil {
		return nil, fmt.Errorf("%s：%w", agents, err)
	}
	override, err := open(filepath.Join(o.Folder, "AGENTS.override.md"))
	if err != nil {
		return nil, err
	}
	config, err := open(filepath.Join(o.Folder, "config.toml"))
	if err != nil {
		return nil, err
	}
	shadowed := strings.TrimSpace(override.content) != ""
	report := &Report{Account: memory.ConnectedAccount(o.RuntimeRoot, agents)}
	if o.Connect != "" {
		id := "codex/" + strings.ToLower(o.Connect) // 授權設定不分大小寫
		if report.Account != "" && report.Account != id {
			return nil, &memory.NeedsConfirmation{Question: fmt.Sprintf(
				"這個 Codex 帳號已接入為 %s。改名會讓原識別的授權限制失效，確定要改時，請本人先移除 %s 的 Munin 區段再重新接入。", report.Account, agents)}
		}
		if shadowed {
			return nil, &memory.NeedsConfirmation{Question: fmt.Sprintf(
				"%s 內有 AGENTS.override.md，Codex 不會讀取 AGENTS.md，接入不會生效。請先合併或移除該檔案。", o.Folder)}
		}
		report.Account = id
	}
	switch {
	case report.Account == "" && section != "":
		report.Warnings = append(report.Warnings, agents+" 已有 Munin 指引，可能與其他帳號共用。這個帳號尚未接入，不能讀寫共同記憶")
	case report.Account != "" && shadowed:
		report.Warnings = append(report.Warnings, "AGENTS.override.md 取代了 AGENTS.md，新對話不會載入 Munin 指引，請合併或移除該檔案")
	}
	if !samePath(o.Folder, filepath.Join(o.Home, ".codex")) &&
		strings.Contains(config.content, "shell_environment_policy") && !strings.Contains(config.content, "CODEX_HOME") {
		report.Warnings = append(report.Warnings, "config.toml 調整了傳給工具的環境變數。若因此缺少 CODEX_HOME，Munin 會把這個帳號當成預設帳號，請在 shell_environment_policy.set 加入 CODEX_HOME")
	}

	var files []file
	add := func(path, content string) error {
		f, err := open(path)
		if err == nil && f.content != content {
			f.content = content
			files = append(files, f)
		}
		return err
	}
	existing := o.skills()
	app := filepath.Dir(o.Executable)
	for _, name := range Entries {
		flow, folder := filepath.Join(app, "skills", name, "SKILL.md"), filepath.Join(o.Folder, "skills", name)
		header, err := frontmatter(flow)
		if err != nil {
			return nil, err
		}
		skill := filepath.Join(folder, "SKILL.md")
		current, err := open(skill)
		if err != nil {
			return nil, err
		}
		if current.content != "" && !strings.Contains(current.content, entryMark) {
			return nil, fmt.Errorf("%s 不是由 Munin 安裝，為避免覆寫已停止。請先移走或改名", skill)
		}
		others := slices.DeleteFunc(existing[name], func(path string) bool { return samePath(path, skill) })
		if len(others) > 0 {
			return nil, &memory.NeedsConfirmation{Question: fmt.Sprintf(
				"已有同名或無法確認名稱的 Skill：%s。Codex 不會合併同名項目，會列出兩份。請本人確認後移走或改名，再重新安裝。", strings.Join(others, "、"))}
		}
		body := entry
		if name == memoryInit || name == newPC { // 兩者都可能啟用 Memory
			body += connectStep
		}
		err = errors.Join(
			add(skill, header+"\n"+o.fill(body, "{{flow}}", flow, "{{agents}}", agents, "{{home}}", o.Folder)),
			add(filepath.Join(folder, "agents", "openai.yaml"), manualOnly))
		if err != nil {
			return nil, err
		}
	}
	if report.Account != "" {
		if section == "" {
			if before != "" && !strings.HasSuffix(before, "\n") {
				before += "\n"
			}
			if before != "" {
				before += "\n"
			}
			after = "\n"
		}
		text := strings.TrimSpace(lf(templates.MemoryGuidance)) + "\n" + o.fill(guidance, "{{settings}}", filepath.Join(app, "skills", "munin-settings", "SKILL.md"))
		if err := add(agents, before+begin+"\n"+text+end+after); err != nil {
			return nil, err
		}
		// 寫入標記前只是登記，尚不算接入。先登記才能在變更平台設定前發現名稱衝突。
		if err := memory.ConnectAccount(o.RuntimeRoot, agents, report.Account); err != nil {
			return nil, err
		}
	}
	for _, f := range files {
		if err := f.write(); err != nil {
			return nil, fmt.Errorf("只完成一部分，排除問題後可直接重跑：%w", err)
		}
	}
	return report, nil
}

// SystemSkills 是 Codex 在整台電腦共用的 Skills 位置，供測試替換。
var SystemSkills = "/etc/codex/skills"

// skillDepth 是 Codex 由各個 skills 目錄往下搜尋的層數。
const skillDepth = 6

// skills 依名稱列出 Codex 在任何專案都會載入的 Skill。
// 範圍依 Codex CLI 0.179.0 實測：略過隱藏目錄，跟隨目錄連結，不讀取本身是連結的 SKILL.md。
func (o Options) skills() map[string][]string {
	found := map[string][]string{}
	for _, root := range []string{filepath.Join(o.Folder, "skills"), filepath.Join(o.Home, ".agents", "skills"), SystemSkills} {
		seen := map[string]bool{} // 逐層搜尋，同一目錄經由連結重複出現時以最淺的為準
		for depth, level := 0, []string{root}; depth <= skillDepth; depth++ {
			var next []string
			for _, dir := range level {
				real, err := filepath.EvalSymlinks(dir)
				if err != nil || seen[real] {
					continue
				}
				seen[real] = true
				entries, _ := os.ReadDir(real) // 無法讀取時 Codex 同樣不會載入
				for _, e := range entries {
					path := filepath.Join(dir, e.Name())
					if e.Name() == "SKILL.md" && e.Type().IsRegular() {
						data, _ := memory.ReadRegular(path) // 無法讀取時 Codex 同樣不會載入
						for _, name := range names(filepath.Base(real), string(data)) {
							found[name] = append(found[name], path)
						}
					} else if info, err := os.Stat(path); err == nil && info.IsDir() && !strings.HasPrefix(e.Name(), ".") {
						next = append(next, path)
					}
				}
			}
			level = next
		}
	}
	return found
}

// names 回傳 Codex 會顯示的 Skill 名稱，不是 Skill 時為空。無法確認時回傳可能相同的入口。
// 規則依 Codex CLI 0.179.0 實測，install_test.go 可與實際的 Codex 核對。
func names(folder, skill string) []string {
	lines := strings.Split(skill, "\n")
	fence := func(line string) bool { return strings.TrimSpace(line) == "---" }
	if !fence(lines[0]) {
		return nil
	}
	lines = lines[1:]
	end := slices.IndexFunc(lines, fence)
	if end < 0 {
		return nil
	}
	lines = lines[:end]
	root, err := parse(strings.Join(lines, "\n"))
	if err != nil {
		// 例如「description: 用途: 說明」不是有效的 YAML，Codex 會替這類值補上引號再試一次。
		root, err = parse(quoteInvalid(lines))
	}
	if err != nil {
		text := strings.Join(lines, "\n")
		return slices.DeleteFunc(slices.Clone(Entries), func(name string) bool {
			// 名稱不是逐字出現，就只可能以跳脫字元寫成。
			return name != folder && !strings.Contains(text, name) && !strings.Contains(text, `\`)
		})
	}
	if root.Kind != yaml.MappingNode {
		return nil
	}
	var found []string
	for i := 0; i+1 < len(root.Content); i += 2 {
		if key, value := resolve(root.Content[i]), resolve(root.Content[i+1]); key.Kind == yaml.ScalarNode && key.Value == "name" {
			name := ""
			if value.Kind != yaml.ScalarNode {
				name = value.Tag // 不是文字，不會與入口同名
			} else if value.Tag != "!!null" {
				name = strings.Join(strings.Fields(value.Value), " ")
			}
			found = append(found, cmp.Or(name, folder))
		}
	}
	if found == nil {
		found = []string{folder}
	}
	return found
}

func parse(text string) (*yaml.Node, error) {
	var document yaml.Node
	if err := yaml.Unmarshal([]byte(text), &document); err != nil || len(document.Content) == 0 {
		return &document, err
	}
	return document.Content[0], nil
}

func resolve(node *yaml.Node) *yaml.Node {
	if node.Kind == yaml.AliasNode {
		return node.Alias
	}
	return node
}

// quoteInvalid 逐行替不能作為值的內容加上引號。引號、區塊與別名開頭的值 Codex 不修補。
func quoteInvalid(lines []string) string {
	fixed := make([]string, len(lines))
	for i, line := range lines {
		fixed[i] = strings.TrimSuffix(line, "\r")
		if m := keyValue.FindStringSubmatch(fixed[i]); m != nil {
			if _, err := parse("name: " + m[2]); err != nil {
				fixed[i] = m[1] + "'" + strings.ReplaceAll(m[2], "'", "''") + "'"
			}
		}
	}
	return strings.Join(fixed, "\n")
}

// fill 代入路徑。
func (o Options) fill(text string, pairs ...string) string {
	pairs = append(pairs, "{{munin}}", command(o.Executable), "{{folder}}", quote(o.Folder))
	return strings.NewReplacer(pairs...).Replace(lf(text))
}

// command 是 Codex 在這個系統的 shell 中執行 munin 的寫法，Windows 使用 PowerShell。
func command(executable string) string {
	if quoted := quote(executable); runtime.GOOS == "windows" && quoted != executable {
		return "& " + quoted
	}
	return quote(executable)
}

// quote 只在必要時加引號，因為 Codex 的允許規則不比對加了引號的執行檔。
func quote(path string) string {
	if plainPath.MatchString(filepath.ToSlash(path)) {
		return path
	}
	escaped := `'\''`
	if runtime.GOOS == "windows" {
		escaped = "''"
	}
	return "'" + strings.ReplaceAll(path, "'", escaped) + "'"
}

// splitSection 找出 Munin 區段。標記不成對時不猜測範圍，以免刪到使用者的內容。
func splitSection(text string) (before, section, after string, err error) {
	starts, ends := strings.Count(text, memory.GuidanceMarker), strings.Count(text, end)
	if starts == 0 && ends == 0 {
		return text, "", "", nil
	}
	from, to := strings.Index(text, memory.GuidanceMarker), strings.Index(text, end)
	if starts != 1 || ends != 1 || to < from {
		return "", "", "", errors.New("Munin 標記不完整或重複，未變更。請先修正，只保留一組完整的起始與結束標記")
	}
	to += len(end)
	return text[:from], text[from:to], text[to:], nil
}

func frontmatter(path string) (string, error) {
	data, err := memory.ReadRegular(path)
	if err != nil {
		return "", err
	}
	header, _, found := strings.Cut(strings.TrimPrefix(lf(string(data)), "---\n"), "\n---\n")
	if !found {
		return "", fmt.Errorf("%s 沒有 Skill 的名稱與說明", path)
	}
	return "---\n" + header + "\n---\n", nil
}

// lf 統一換行，Windows 取出的原始碼可能是 CRLF。
func lf(text string) string { return strings.ReplaceAll(text, "\r\n", "\n") }

func samePath(a, b string) bool {
	infoA, errA := os.Stat(a)
	infoB, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(infoA, infoB)
}

// file 是要寫入的檔案。path 已解析符號連結，因為更名寫入會取代連結本身。
type file struct {
	path, content string
	mode          fs.FileMode
}

// open 讀取現有內容，不存在時為空。連結的目標不存在時回報錯誤，不猜測要寫到哪裡。
func open(path string) (file, error) {
	f := file{path: path, mode: 0o644}
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return f, nil
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return f, fmt.Errorf("%s 是失效的連結或無法讀取，請先修正：%w", path, err)
	}
	info, err := os.Stat(real)
	if err != nil {
		return f, err
	}
	data, err := memory.ReadRegular(real)
	return file{real, string(data), info.Mode().Perm()}, err
}

func (f file) write() error {
	if err := os.MkdirAll(filepath.Dir(f.path), 0o755); err != nil {
		return err
	}
	if err := memory.WriteFileAtomic(f.path, []byte(f.content)); err != nil {
		return err
	}
	return os.Chmod(f.path, f.mode)
}
