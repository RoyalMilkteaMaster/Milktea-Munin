// Package codex 把 Munin 的四個管理入口與記憶指引接到 Codex。
// 安裝位置、呼叫方式與實測限制見同目錄的 README.md。
package codex

import (
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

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
	plainPath   = regexp.MustCompile(`^[A-Za-z0-9_./:-]+$`)
	accountFlag = regexp.MustCompile(`--account codex/([A-Za-z0-9][A-Za-z0-9._@-]*)`)
)

const (
	begin      = memory.GuidanceMarker + " -->"
	end        = "<!-- munin:end -->"
	entryMark  = "<!-- munin:entry"
	memoryInit = "munin-memory-init"
)

// Entries 是公開的四個管理入口。
var Entries = []string{memoryInit, "munin-make-a-requirement-backup", "munin-newpc-requirement-setup", "munin-settings"}

// Options 指定要安裝的 Codex 帳號。路徑必須是絕對路徑。
type Options struct {
	Home        string // 使用者家目錄
	Folder      string // Codex 設定目錄，不同帳號各有一個
	App         string // 已安裝的發行包，含執行檔與 skills/
	Executable  string
	Environment string
	Connect     string // 要接入的帳號名稱，空字串表示維持現狀
}

// Report 說明安裝後的狀態。
type Report struct {
	Account  string // 已接入的帳號識別，空字串表示尚未接入
	Warnings []string
}

// ValidAccount 限制帳號名稱，它會寫進命令列與授權設定。
func ValidAccount(name string) bool { return accountName.MatchString(name) }

type file struct{ path, content string }

// Install 安裝或更新四個入口，已接入時一併更新指引區段。全部檢查通過才寫入，不改動其他內容。
func Install(o Options) (*Report, error) {
	if info, err := os.Stat(o.Folder); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("找不到 Codex 設定目錄 %s，請先啟動一次 Codex，或以 --codex-home 指定", o.Folder)
	}
	agents := filepath.Join(o.Folder, "AGENTS.md")
	existing, err := readOptional(agents)
	if err != nil {
		return nil, err
	}
	before, section, after, err := splitSection(existing)
	if err != nil {
		return nil, fmt.Errorf("%s：%w", agents, err)
	}
	account := ""
	if match := accountFlag.FindStringSubmatch(section); match != nil {
		account = match[1]
	}
	if section != "" && account == "" && o.Connect == "" {
		return nil, fmt.Errorf("%s 的 Munin 區段沒有帳號識別，請以 --connect 指定", agents)
	}
	override, err := readOptional(filepath.Join(o.Folder, "AGENTS.override.md"))
	if err != nil {
		return nil, err
	}
	shadowed := strings.TrimSpace(override) != ""
	if o.Connect != "" {
		if account != "" && account != o.Connect {
			return nil, &memory.NeedsConfirmation{Question: fmt.Sprintf(
				"這個 Codex 帳號已接入為 codex/%s。改名會讓原識別的授權限制失效，確定要改時，請本人先移除 %s 的 Munin 區段再重新接入。", account, agents)}
		}
		if shadowed {
			return nil, &memory.NeedsConfirmation{Question: fmt.Sprintf(
				"%s 內有 AGENTS.override.md，Codex 不會讀取 AGENTS.md，接入不會生效。請先合併或移除該檔案。", o.Folder)}
		}
		account = o.Connect
	}

	report := &Report{}
	context := fmt.Sprintf("--ai codex --environment %s", o.Environment)
	status := "這個 Codex 帳號尚未接入共同記憶，不填 `--account`，也不借用其他帳號識別。"
	if account != "" {
		report.Account = "codex/" + account
		context = fmt.Sprintf("--ai codex --account %s --environment %s", report.Account, o.Environment)
		status = "不改用其他帳號識別。"
		if shadowed {
			report.Warnings = append(report.Warnings, "AGENTS.override.md 取代了 AGENTS.md，新對話不會載入 Munin 指引，請合併或移除該檔案")
		}
	}

	var files []file
	for _, name := range Entries {
		flow := filepath.Join(o.App, "skills", name, "SKILL.md")
		header, err := frontmatter(flow)
		if err != nil {
			return nil, err
		}
		folder := filepath.Join(o.Folder, "skills", name)
		skill := filepath.Join(folder, "SKILL.md")
		if current, err := readOptional(skill); err != nil {
			return nil, err
		} else if current != "" && !strings.Contains(current, entryMark) {
			return nil, fmt.Errorf("%s 不是由 Munin 安裝，為避免覆寫已停止。請先移走或改名", skill)
		}
		body := entry
		if name == memoryInit && account == "" {
			body += connectStep
		}
		files = append(files,
			file{skill, header + "\n" + o.fill(body, "{{flow}}", flow, "{{context}}", context, "{{account}}", status, "{{agents}}", agents)},
			file{filepath.Join(folder, "agents", "openai.yaml"), manualOnly})

		// Codex 不合併同名 Skill，兩處都會列出。
		if shared := filepath.Join(o.Home, ".agents", "skills", name); exists(shared) {
			report.Warnings = append(report.Warnings, shared+" 有同名 Skill，Codex 會重複列出，確認不需要後請自行移除")
		}
	}
	if account != "" {
		if section == "" && before != "" {
			if !strings.HasSuffix(before, "\n") {
				before += "\n"
			}
			before += "\n"
		}
		if section == "" {
			after = "\n"
		}
		text := strings.TrimSpace(lf(templates.MemoryGuidance)) + "\n" + o.fill(guidance, "{{context}}", context,
			"{{settings}}", filepath.Join(o.App, "skills", "munin-settings", "SKILL.md"))
		files = append(files, file{agents, before + begin + "\n" + text + end + after})
	}
	for _, f := range files {
		if err := f.write(); err != nil {
			return nil, err
		}
	}
	return report, nil
}

// fill 代入路徑與參數。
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
	data, err := os.ReadFile(path)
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

func readOptional(path string) (string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	return string(data), err
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// write 只在內容不同時寫入，並保留符號連結與原權限。
func (f file) write() error {
	path, mode := f.path, fs.FileMode(0o644)
	if info, err := os.Lstat(path); err == nil {
		if path, err = filepath.EvalSymlinks(path); err != nil {
			return err
		}
		if info, err = os.Stat(path); err != nil {
			return err
		}
		mode = info.Mode().Perm()
	}
	if current, err := os.ReadFile(path); err == nil && string(current) == f.content {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := memory.WriteFileAtomic(path, []byte(f.content)); err != nil {
		return err
	}
	return os.Chmod(path, mode)
}
