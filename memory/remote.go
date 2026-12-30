package memory

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
)

// HasRemote 回傳記憶庫是否已設定 Git 遠端。只讀取本機 Git 設定，不連線。
func HasRemote(dataRoot string) (bool, error) {
	dataRoot = realPath(dataRoot) // git 以實際路徑排除上層儲存庫
	if _, err := os.Lstat(filepath.Join(dataRoot, ".git")); err != nil {
		return false, nil
	}
	remotes, err := git(dataRoot, "remote")
	return len(remotes) > 0, err
}

// remoteState 是由設定檔判斷的結果，越後面越優先。
type remoteState int

const (
	remoteNone    remoteState = iota
	remoteUnknown             // 讀檔不能判定，例如條件式引用的檔案有遠端，或內容不符合 Git 的格式
	remoteFound
)

// remoteConfigured 表示要不要讀取排除標記，也就是記憶庫自己的 Git 設定有沒有遠端。結果與 git remote 相同，但直接讀取設定檔，
// 因此 Git 無法執行時也分得出來。只有讀檔不能判定時才由 Git 判斷，這時 Git 無法執行就是錯誤，不當成沒有：那會讓遺忘的內容回來。
func remoteConfigured(dataRoot string) (bool, error) {
	root := realPath(dataRoot)
	if noRepository(root) {
		return false, nil
	}
	dir := gitDir(root)
	common, err := commonDir(dir)
	if err != nil {
		return false, err
	}
	file := filepath.Join(common, "config")
	data, _, err := readState(file, readRegular)
	if err != nil {
		return false, err
	}
	items, err := parseGitConfig(data)
	if err == nil && len(items) == 0 { // 不見或被清空，看不出原本有沒有遠端。Git 當成沒有，不回報
		return true, nil
	}
	state := remoteIn(file, data, 0)
	own, enabled, versioned := filepath.Join(dir, "config.worktree"), false, false
	for _, item := range items { // Git 只看這個檔案自己的，不含引用的。沒有版本時不採用延伸設定
		switch item.name {
		case "core.repositoryformatversion":
			versioned = true
			if _, err := strconv.Atoi(item.value); err != nil { // Git 不接受，例如後面的內容接到了同一行
				state = max(state, remoteUnknown)
			}
		case "extensions.worktreeconfig":
			if enabled, err = item.bool(); err != nil {
				state = max(state, remoteUnknown)
			}
		}
	}
	if enabled && versioned && state == remoteNone {
		if data, _, err = readState(own, readRegular); err != nil {
			return false, err
		}
		state = remoteIn(own, data, 0)
	}
	if state == remoteUnknown {
		remotes, err := openRepository(context.Background(), root).line("remote")
		return remotes != "", err
	}
	return state == remoteFound, nil
}

// remoteIn 判斷一個設定檔與它引用的檔案有沒有遠端。只有段落、沒有任何項目的不是遠端，與 Git 相同。
func remoteIn(file string, data []byte, depth int) remoteState {
	items, err := parseGitConfig(data)
	if err != nil {
		return remoteUnknown
	}
	for _, item := range items {
		section, rest, _ := strings.Cut(item.name, ".")
		dot := strings.LastIndex(rest, ".") // 子段落名稱本身可以含句點
		switch {
		case section == "remote" && dot >= 0 && !strings.HasPrefix(rest, "/"): // Git 不接受 / 開頭的名稱
			return remoteFound
		case item.name == "include.path", section == "includeif" && dot >= 0 && rest[dot+1:] == "path":
			state := includedRemote(file, item, depth+1)
			if state == remoteFound && section == "includeif" { // 條件成不成立只有 Git 知道
				state = remoteUnknown
			}
			if state != remoteNone {
				return state
			}
		}
	}
	return remoteNone
}

// includedRemote 判斷 file 以 item 引用的檔案。與 Git 相同，不存在的略過，超過 10 層是錯誤。
func includedRemote(file string, item configItem, depth int) remoteState {
	if item.value == "" || depth > 10 {
		return remoteUnknown
	}
	path := filepath.FromSlash(item.value)
	if home, inHome := strings.CutPrefix(item.value, "~/"); inHome {
		base := os.Getenv("HOME")
		if base == "" {
			base, _ = os.UserHomeDir()
		}
		if base == "" {
			return remoteUnknown
		}
		path = filepath.Join(base, home)
	} else if strings.ContainsAny(item.value[:1], "~%:") || !filepath.IsAbs(path) && os.IsPathSeparator(path[0]) {
		return remoteUnknown // 其他使用者的家目錄、Git 的安裝位置等寫法
	} else if !filepath.IsAbs(path) {
		path = filepath.Join(filepath.Dir(file), path)
	}
	data, err := readRegular(path)
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
		return remoteNone
	case err != nil:
		return remoteUnknown
	}
	return remoteIn(path, data, depth)
}

// configItem 是 Git 設定檔的一項，名稱是「段落.子段落.鍵」，段落與鍵為小寫。
type configItem struct {
	name, value string
	flag        bool // 沒有等號，布林值時等於 true
}

func (c configItem) bool() (bool, error) {
	switch strings.ToLower(c.value) {
	case "true", "yes", "on":
		return true, nil
	case "", "false", "no", "off":
		return c.flag, nil
	}
	n, err := strconv.Atoi(c.value)
	return n != 0, err
}

var (
	configSection = regexp.MustCompile(`^\[([0-9A-Za-z.-]+)(?:[ \t\r]+"((?:[^"\\\n]|\\[^\n])*)")?\]`)
	configKey     = regexp.MustCompile(`^([A-Za-z][0-9A-Za-z-]*)[ \t]*([=\n])`)
	configEscape  = regexp.MustCompile(`(?s)\\(.)`)
)

// parseGitConfig 依 Git 的格式（git help config 的 Syntax）取出全部項目，不符合時是錯誤。
func parseGitConfig(data []byte) (items []configItem, err error) {
	invalid := errors.New("Git 設定檔的格式無法判讀")
	text := strings.ReplaceAll(strings.TrimPrefix(string(data), "\ufeff"), "\r\n", "\n") + "\n\n" // Git 在檔尾視為換行，結尾的反斜線也接得上
	if strings.Contains(text, "\x00") {
		return nil, invalid
	}
	section := ""
	for text != "" {
		switch text[0] {
		case ' ', '\t', '\r', '\n':
			text = text[1:]
			continue
		case '#', ';':
			_, text, _ = strings.Cut(text, "\n")
			continue
		}
		if m := configSection.FindStringSubmatchIndex(text); m != nil {
			section = strings.ToLower(text[m[2]:m[3]]) + "."
			if m[4] >= 0 {
				section += configEscape.ReplaceAllString(text[m[4]:m[5]], "$1") + "."
			}
			text = text[m[1]:]
			continue
		}
		m := configKey.FindStringSubmatch(text)
		if m == nil {
			return nil, invalid
		}
		item := configItem{name: section + strings.ToLower(m[1]), flag: m[2] == "\n"}
		if text = text[len(m[0]):]; !item.flag {
			var ok bool
			if item.value, text, ok = configValue(text); !ok {
				return nil, invalid
			}
		}
		items = append(items, item)
	}
	return items, nil
}

// configValue 取出等號之後的值，到沒有接續的行尾為止。引號以外的頭尾空白與註解不算。
func configValue(text string) (value, rest string, ok bool) {
	var out []byte
	kept, quoted := 0, false // kept 是去掉尾端空白後的長度
	for i := 0; i < len(text); i++ {
		c := text[i]
		switch {
		case c == '\n':
			return string(out[:kept]), text[i+1:], !quoted
		case !quoted && (c == ' ' || c == '\t' || c == '\r'):
			if len(out) > 0 {
				out = append(out, c)
			}
			continue
		case !quoted && (c == '#' || c == ';'):
			_, rest, _ = strings.Cut(text[i:], "\n")
			return string(out[:kept]), rest, true
		case c == '"':
			quoted = !quoted
		case c == '\\':
			i++
			if i == len(text) {
				return "", "", false
			}
			if text[i] == '\n' { // 接續之前的空白保留，與 Git 相同
				kept = len(out)
				continue
			}
			at := strings.IndexByte(`tbn\"`, text[i])
			if at < 0 {
				return "", "", false
			}
			out = append(out, "\t\b\n\\\""[at])
		default:
			out = append(out, c)
		}
		kept = len(out)
	}
	return "", "", false
}

// noRepository 表示確定沒有儲存庫：沒有 .git，或只是空的資料夾。讀不到或不完整的不算。
func noRepository(root string) bool {
	path := filepath.Join(root, ".git")
	if _, found, _ := readState(path, os.Stat); !found {
		return true
	}
	inside, err := os.ReadDir(path)
	return err == nil && len(inside) == 0
}
