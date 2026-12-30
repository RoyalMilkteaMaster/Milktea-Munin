// Package claude 把 Munin 的四個管理入口、記憶指引與啟動 Hook 接到 Claude Code。
// 安裝位置、呼叫方式與實測限制見同目錄的 README.md。
package claude

import (
	"bytes"
	"cmp"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"milktea-munin/memory"
	"milktea-munin/templates"
)

var (
	//go:embed entry.md
	entry string
	//go:embed connect.md
	connectStep string
	//go:embed guidance.md
	guidance string

	accountName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@-]*$`)
	plainPath   = regexp.MustCompile(`^[\pL\pN/:._@+-]+$`)

	muninPart = regexp.MustCompile(`(?s)` + regexp.QuoteMeta(memory.GuidanceMarker) + `.*?(?:` + regexp.QuoteMeta(end) + `|\z)`)
	comment   = regexp.MustCompile(`(?s)<!--.*?-->`)
	fence     = regexp.MustCompile("^ {0,3}(?:(?:[-*+>]|\\d+[.)]) *)*(`{3,}|~{3,})([^`]*)$") // 可在清單或引言內，``` 後另有反引號的是行內程式碼
	codeSpan  = regexp.MustCompile("`+[^`]*`+")
	reference = regexp.MustCompile(`(?:^|\s)@((?:\\ |\S)+)`)
)

const (
	end        = "<!-- munin:end -->"
	entryMark  = "<!-- munin:entry" // 用來辨認入口是否由 Munin 安裝
	memoryInit = "munin-memory-init"
	newPC      = "munin-newpc-requirement-setup"

	// connectedByReference 只有註解，Claude Code 載入時會移除，不占用對話。
	connectedByReference = "<!-- 這個帳號已接入。完整指引由這個檔案引用的指示檔提供，該檔移除 Munin 後，須在這個帳號重新執行 munin claude-install -->\n"
	maxHops              = 4 // Claude Code 載入引用的層數上限
)

// Entries 是公開的四個管理入口。
var Entries = []string{memoryInit, "munin-make-a-requirement-backup", newPC, "munin-settings"}

// Options 指定要安裝的內容，帳號由 CLAUDE_CONFIG_DIR 或預設設定目錄決定。
type Options struct {
	Home, RuntimeRoot string
	Executable        string // 安裝後的執行檔，同一目錄須有 skills/
	Connect           string // 要接入的帳號名稱，空字串表示維持現狀
}

// Report 說明安裝後的狀態。
type Report struct {
	Folder        string
	Account       string   // 已接入的帳號識別，空字串表示尚未接入
	Changed       []string // 這次寫入的檔案
	HooksDisabled bool     // 使用者的設定停用了所有 Hook
}

// ValidAccount 限制帳號名稱，它會用在授權設定。
func ValidAccount(name string) bool { return accountName.MatchString(name) }

// folder 回傳目前帳號的設定目錄，不同帳號以 CLAUDE_CONFIG_DIR 區分。
func folder(home string) (string, error) {
	dir := os.Getenv("CLAUDE_CONFIG_DIR")
	if dir == "" {
		dir = filepath.Join(home, ".claude")
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil || !filepath.IsAbs(real) {
		return "", fmt.Errorf("找不到 Claude Code 設定目錄 %s，請先啟動一次 Claude Code", dir)
	}
	return real, nil
}

// Account 回傳目前設定目錄已接入的帳號識別，其他情況一律為 memory.Unconnected。
func Account(home, runtimeRoot string) string {
	dir, err := folder(home)
	if err != nil {
		return memory.Unconnected
	}
	return cmp.Or(memory.ConnectedAccount(runtimeRoot, filepath.Join(dir, "CLAUDE.md")), memory.Unconnected)
}

// Install 安裝或更新四個入口，接入時另外寫入指引區段與啟動 Hook。
// 可重複執行，只更新 Munin 自己的部分。全部檢查通過才寫入。
func Install(o Options) (*Report, error) {
	dir, err := folder(o.Home)
	if err != nil {
		return nil, err
	}
	report := &Report{Folder: dir}
	if id := Account(o.Home, o.RuntimeRoot); id != memory.Unconnected {
		report.Account = id
	}
	if o.Connect != "" {
		id := "claude/" + strings.ToLower(o.Connect) // 授權設定不分大小寫
		if report.Account != "" && report.Account != id {
			return nil, &memory.NeedsConfirmation{Question: fmt.Sprintf(
				"這個 Claude Code 帳號已接入為 %s。改名會讓原識別的授權限制失效，確定要改時，請本人先移除 %s 的 Munin 區段再重新接入。",
				report.Account, filepath.Join(dir, "CLAUDE.md"))}
		}
		report.Account = id
	}

	app := filepath.Dir(o.Executable)
	fill := func(text, flow string) string {
		return strings.NewReplacer("{{munin}}", quote(o.Executable), "{{folder}}", dir, "{{flow}}", flow,
			"{{settings}}", filepath.Join(app, "skills", "munin-settings", "SKILL.md")).Replace(lf(text))
	}
	type file struct {
		path string
		data []byte
	}
	var files []file
	add := func(path string, render func(current []byte) ([]byte, error)) error {
		if _, err := os.Lstat(path); err == nil {
			// 更名寫入會取代符號連結，因此寫到它指向的檔案。
			if path, err = filepath.EvalSymlinks(path); err != nil {
				return err
			}
		}
		current, err := memory.ReadRegular(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		data, err := render(current)
		if err != nil {
			return fmt.Errorf("%s：%w", path, err)
		}
		if !bytes.Equal(current, data) {
			files = append(files, file{path, data})
		}
		return nil
	}
	for _, name := range Entries {
		flow, body := filepath.Join(app, "skills", name, "SKILL.md"), entry
		if name == memoryInit || name == newPC { // 兩者都可能啟用 Memory
			body += connectStep
		}
		header, err := frontmatter(flow)
		if err == nil {
			err = add(filepath.Join(dir, "skills", name, "SKILL.md"), func(current []byte) ([]byte, error) {
				if current != nil && !bytes.Contains(current, []byte(entryMark)) {
					return nil, errors.New("不是由 Munin 安裝，為避免覆寫已停止。請先移走或改名")
				}
				return []byte(header + fill(body, flow)), nil
			})
		}
		if err != nil {
			return nil, err
		}
	}
	if report.Account != "" {
		text := strings.TrimSpace(lf(templates.MemoryGuidance)) + "\n" + fill(guidance, "")
		if loadsGuidance(o.Home, filepath.Join(dir, "CLAUDE.md"), 0, map[string]bool{}) {
			text = connectedByReference
		}
		err := add(filepath.Join(dir, "CLAUDE.md"), func(current []byte) ([]byte, error) {
			return updateSection(string(current), text)
		})
		if err == nil {
			err = add(filepath.Join(dir, "settings.json"), func(current []byte) (data []byte, err error) {
				data, report.HooksDisabled, err = addHooks(current, o.Executable)
				return data, err
			})
		}
		if err != nil {
			return nil, err
		}
	}

	if report.Account != "" {
		// 寫入標記前只是登記，尚不算接入。先登記才能在變更平台設定前發現名稱衝突或紀錄無效。
		if err := memory.ConnectAccount(o.RuntimeRoot, filepath.Join(dir, "CLAUDE.md"), report.Account); err != nil {
			return nil, err
		}
	}
	for _, f := range files {
		mode := fs.FileMode(0o644)
		if info, err := os.Stat(f.path); err == nil {
			mode = info.Mode().Perm()
		}
		err := os.MkdirAll(filepath.Dir(f.path), 0o755)
		if err == nil {
			err = memory.WriteFileAtomic(f.path, f.data)
		}
		if err == nil {
			err = os.Chmod(f.path, mode)
		}
		if err != nil {
			return nil, fmt.Errorf("只完成一部分，排除問題後可直接重跑：%w", err)
		}
		report.Changed = append(report.Changed, f.path)
	}
	return report, nil
}

// frontmatter 取得共用流程的名稱與說明，並加上只能手動呼叫，以及免確認讀取該流程檔案。
func frontmatter(flow string) (string, error) {
	data, err := memory.ReadRegular(flow)
	if err != nil {
		return "", fmt.Errorf("已安裝的程式不完整，請從相同或較新版本的發行包重新安裝：%w", err)
	}
	header, _, found := strings.Cut(strings.TrimPrefix(lf(string(data)), "---\n"), "\n---\n")
	if !found {
		return "", fmt.Errorf("%s 沒有 Skill 的名稱與說明", flow)
	}
	// 許可規則的絕對路徑以 // 開頭，Windows 的 C:\ 寫成 //c/。
	rule := filepath.ToSlash(flow)
	if volume := filepath.VolumeName(flow); volume != "" {
		rule = "/" + strings.ToLower(strings.TrimSuffix(volume, ":")) + rule[len(volume):]
	}
	allowed, err := json.Marshal("Read(/" + rule + ")") // JSON 字串也是有效的 YAML 字串
	return "---\n" + header + "\ndisable-model-invocation: true\nallowed-tools:\n  - " + string(allowed) + "\n---\n", err
}

// loadsGuidance 判斷 Claude Code 載入 path 時，是否會經由引用帶入完整的 Munin 指引。
// path 自己的區段只在它是被引用的檔案（hops > 0）時計入。讀不到的檔案 Claude Code 也不會載入。
func loadsGuidance(home, path string, hops int, seen map[string]bool) bool {
	path, err := filepath.EvalSymlinks(path)
	if err != nil || seen[path] {
		return false
	}
	seen[path] = true
	data, err := memory.ReadRegular(path)
	if err != nil {
		return false
	}
	text := lf(string(data))
	// 只有註解的區段是 connectedByReference，不是完整指引。
	if hops > 0 && strings.TrimSpace(comment.ReplaceAllString(muninPart.FindString(text), "")) != "" {
		return true
	}
	if hops == maxHops {
		return false
	}
	for _, target := range references(muninPart.ReplaceAllString(text, "")) {
		if rest, found := strings.CutPrefix(target, "~/"); found {
			target = filepath.Join(home, rest)
		} else if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(path), target)
		}
		if loadsGuidance(home, target, hops+1, seen) {
			return true
		}
	}
	return false
}

// references 列出 text 以 @路徑 引用的檔案，略過註解與程式碼。
func references(text string) (targets []string) {
	open := "" // 所在程式碼區塊的起始符號
	for line := range strings.Lines(comment.ReplaceAllString(text, "")) {
		if m := fence.FindStringSubmatch(line); m != nil {
			if open == "" {
				open = m[1]
			} else if strings.HasPrefix(m[1], open) && strings.TrimSpace(m[2]) == "" {
				open = ""
			}
			continue
		}
		if open != "" || strings.HasPrefix(line, "    ") || strings.HasPrefix(line, "\t") { // 縮排也可能是程式碼，寧可多寫一份指引
			continue
		}
		for _, m := range reference.FindAllStringSubmatch(codeSpan.ReplaceAllString(line, "`"), -1) {
			targets = append(targets, strings.ReplaceAll(m[1], `\ `, " "))
		}
	}
	return targets
}

// updateSection 只更新標記之間的內容，沒有標記時加在最後。標記不成對時不猜測範圍。
func updateSection(current, text string) ([]byte, error) {
	section := memory.GuidanceMarker + " -->\n" + text + end
	newline := "\n"
	if strings.Contains(current, "\r\n") {
		newline = "\r\n"
	}
	section = strings.ReplaceAll(section, "\n", newline)
	starts, ends := strings.Count(current, memory.GuidanceMarker), strings.Count(current, end)
	from, to := strings.Index(current, memory.GuidanceMarker), strings.Index(current, end)
	switch {
	case starts == 1 && ends == 1 && from < to:
		return []byte(current[:from] + section + current[to+len(end):]), nil
	case starts+ends > 0:
		return nil, errors.New("Munin 標記不完整或重複，未變更。請先修正，只保留一組完整的起始與結束標記")
	case current != "" && !strings.HasSuffix(current, "\n"):
		current += newline
	}
	if current != "" {
		current += newline
	}
	return []byte(current + section + newline), nil
}

// quote 是 Claude Code 的 Bash 執行 munin 的寫法，Windows 的 Git Bash 也接受正斜線路徑。
func quote(path string) string {
	path = filepath.ToSlash(path)
	if plainPath.MatchString(path) {
		return path
	}
	return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
}

// lf 統一換行，Windows 取出的原始碼可能是 CRLF。
func lf(text string) string { return strings.ReplaceAll(text, "\r\n", "\n") }
