// Package release 負責公開內容的檢查、發行包建置與版本更新。
// 流程、設定與狀態格式見 docs/release-update.md。
package release

import (
	"archive/zip"
	"bytes"
	"debug/buildinfo"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"milktea-munin/memory"
)

var (
	//go:embed package-files.txt
	packageFiles string
	//go:embed source-paths.txt
	sourcePaths string

	versionPattern = regexp.MustCompile(`^v(0|[1-9]\d{0,5})\.(0|[1-9]\d{0,5})\.(0|[1-9]\d{0,5})$`)
	assetPattern   = regexp.MustCompile(`^munin_(v\d+\.\d+\.\d+)_([a-z0-9]+)_([a-z0-9]+)\.zip$`)
)

const maxPackageSize = 200 << 20 // 下載與解壓後各自的上限

func listed(text string) []string {
	var names []string
	for line := range strings.Lines(text) {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			names = append(names, line)
		}
	}
	return names
}

// blockedNames 不論 .gitignore 是否排除都不得公開，比對小寫檔名。
var blockedNames = []struct{ pattern, reason string }{
	{"*.local.*", "本機限定檔或私人附錄"},
	{".env", "憑證"}, {".env.*", "憑證"}, {".netrc", "憑證"}, {".git-credentials", "憑證"},
	{"auth.json", "憑證"}, {".credentials.json", "憑證"}, {"id_rsa", "憑證"}, {"id_ed25519", "憑證"},
	{"*.key", "憑證"}, {"*.pem", "憑證"}, {"*.p12", "憑證"}, {"*.pfx", "憑證"},
	{"*.sqlite*", "執行狀態"}, {"*.db", "執行狀態"}, {"*.db-*", "執行狀態"}, {"*.log", "執行狀態"},
	{"*.test", "建置產物"}, {"*.exe", "建置產物"}, {"coverage.out", "建置產物"},
}

func pathProblem(name string) string {
	lower := strings.ToLower(name)
	parts := strings.Split(lower, "/")
	base := path.Base(lower)
	switch {
	case strings.HasPrefix(lower, "docs/work/"):
		return "開發工作包"
	case slices.Contains(parts, ".munin"):
		return "執行狀態"
	case slices.Contains(parts, "private"),
		slices.Contains(parts, "agents-memory") && !strings.HasPrefix(lower, "templates/agents-memory/"):
		return "使用者資料"
	case strings.HasSuffix(base, ".jsonl") && !slices.Contains(parts, "tests") && !slices.Contains(parts, "testdata"):
		return "對話或執行紀錄"
	case base == ".env.example":
		return ""
	}
	for _, blocked := range blockedNames {
		if ok, _ := path.Match(blocked.pattern, base); ok {
			return blocked.reason
		}
	}
	return ""
}

var credentialPattern = regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----` +
	`|\bgh[pousr]_[A-Za-z0-9]{36}|\bgithub_pat_[A-Za-z0-9_]{60}` +
	`|\bsk-(ant|proj)-[A-Za-z0-9_-]{20}|\bAKIA[0-9A-Z]{16}\b` +
	`|\bAIza[0-9A-Za-z_-]{35}|\bxox[abprs]-[0-9A-Za-z-]{20}`)

// contentProblem 只回報原因，不回報命中的內容。
func contentProblem(data []byte, markers []string) string {
	if credentialPattern.Match(data) {
		return "內容疑似含憑證"
	}
	for _, marker := range markers {
		if marker != "" && bytes.Contains(data, []byte(marker)) {
			return "內容含指定的私人標記"
		}
	}
	// 家目錄直接位於根目錄下（例如 /root）時太短，會誤判一般文字。
	if home, err := os.UserHomeDir(); err == nil && filepath.Dir(filepath.Dir(home)) != filepath.Dir(home) &&
		bytes.Contains(data, []byte(home+string(filepath.Separator))) {
		return "內容含這台電腦的家目錄路徑"
	}
	return ""
}

func textProblem(data []byte, markers []string) string {
	if bytes.IndexByte(data, 0) >= 0 {
		return "二進位檔，可能是建置產物或資料庫"
	}
	return contentProblem(data, markers)
}

// CheckSource 檢查會公開的原始碼，回傳檢查的檔案與問題。
// root 是 Git 工作目錄時檢查待提交清單，否則（例如解壓的 ZIP）檢查目錄內所有檔案。
func CheckSource(root string, markers []string) (names, problems []string, err error) {
	names, staged, err := sourceList(root)
	if err != nil {
		return nil, nil, err
	}
	if len(names) == 0 {
		return nil, nil, fmt.Errorf("%s 沒有可檢查的檔案", root)
	}
	approved := listed(sourcePaths)
	for _, name := range names {
		problem := pathProblem(name)
		if problem == "" && !slices.ContainsFunc(approved, func(entry string) bool {
			return name == entry || strings.HasSuffix(entry, "/") && strings.HasPrefix(name, entry)
		}) {
			problem = "不在核准的公開位置（release/source-paths.txt）"
		}
		if problem == "" && slices.ContainsFunc(markers, func(marker string) bool {
			return marker != "" && strings.Contains(name, marker)
		}) {
			problem = "檔名含指定的私人標記"
		}
		if problem == "" && slices.Contains(staged, name) {
			// 已暫存的版本會被提交，與工作目錄不同時兩者都要檢查。
			data, err := gitOutput(root, "show", ":"+name)
			if err != nil {
				return nil, nil, err
			}
			problem = textProblem(data, markers)
		}
		if problem == "" {
			full := filepath.Join(root, filepath.FromSlash(name))
			info, err := os.Lstat(full)
			switch {
			case errors.Is(err, fs.ErrNotExist) && slices.Contains(staged, name):
			case err != nil:
				return nil, nil, err
			case !info.Mode().IsRegular():
				problem = "不是一般檔案"
			default:
				data, err := os.ReadFile(full)
				if err != nil {
					return nil, nil, err
				}
				problem = textProblem(data, markers)
			}
		}
		if problem != "" {
			problems = append(problems, name+"："+problem)
		}
	}
	return names, problems, nil
}

// sourceList 回傳會公開的檔案，staged 是暫存內容與工作目錄不同的部分。
func sourceList(root string) (names, staged []string, err error) {
	// 只看 root 自己的 .git，避免 ZIP 解壓在其他 Git 工作目錄內時套用外層清單。
	if _, err := os.Lstat(filepath.Join(root, ".git")); err == nil {
		all, err := gitOutput(root, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
		if err != nil {
			return nil, nil, err
		}
		changed, err := gitOutput(root, "diff", "--name-only", "--no-ext-diff", "-z")
		if err != nil {
			return nil, nil, err
		}
		split := func(data []byte) []string {
			return slices.Compact(strings.FieldsFunc(string(data), func(r rune) bool { return r == 0 }))
		}
		return split(all), split(changed), nil
	}
	err = filepath.WalkDir(root, func(full string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(root, full)
		names = append(names, filepath.ToSlash(rel))
		return err
	})
	return names, nil, err
}

func gitOutput(root string, args ...string) ([]byte, error) {
	cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s 失敗：%w %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

func executableName(goos string) string {
	if goos == "windows" {
		return "munin.exe"
	}
	return "munin"
}

// packagePathProblem 限制發行包能寫入的位置。新版可以增加資源，但不能碰到設定、狀態或使用者資料。
func packagePathProblem(name, executable string) string {
	if !fs.ValidPath(name) || strings.ContainsAny(name, `\:`) {
		return "路徑無效"
	}
	if name == executable {
		return ""
	}
	if name != "README.md" && name != "LICENSE" && name != "NOTICE" && !strings.HasPrefix(name, "skills/") && !strings.HasPrefix(name, "ai-platforms/") {
		return "不是發行包允許的位置"
	}
	return pathProblem(name)
}

// readPackage 讀出發行包，並拒絕任何可能寫到安裝範圍以外的項目。
func readPackage(data []byte, executable string) (map[string][]byte, error) {
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, fmt.Errorf("發行包無法讀取：%w", err)
	}
	files := map[string][]byte{}
	remaining := int64(maxPackageSize)
	for _, entry := range archive.File {
		if problem := packagePathProblem(entry.Name, executable); problem != "" {
			return nil, fmt.Errorf("%s：%s", entry.Name, problem)
		}
		if _, exists := files[entry.Name]; exists || !entry.Mode().IsRegular() {
			return nil, fmt.Errorf("%s：重複或不是一般檔案", entry.Name)
		}
		content, err := entry.Open()
		if err != nil {
			return nil, err
		}
		body, err := io.ReadAll(io.LimitReader(content, remaining+1))
		content.Close()
		if err != nil {
			return nil, fmt.Errorf("%s：%w", entry.Name, err)
		}
		if remaining -= int64(len(body)); remaining < 0 {
			return nil, errors.New("發行包內容過大")
		}
		files[entry.Name] = body
	}
	if files[executable] == nil {
		return nil, fmt.Errorf("發行包缺少 %s", executable)
	}
	return files, nil
}

// CheckPackage 確認待發行包只含檔名指定平台的執行檔與核准資源。
func CheckPackage(file string, markers []string) (names, problems []string, err error) {
	asset := assetPattern.FindStringSubmatch(filepath.Base(file))
	if asset == nil {
		return nil, nil, fmt.Errorf("%s 不是 munin_<版本>_<系統>_<架構>.zip", filepath.Base(file))
	}
	data, err := memory.ReadRegular(file)
	if err != nil {
		return nil, nil, err
	}
	executable := executableName(asset[2])
	files, err := readPackage(data, executable)
	if err != nil {
		return nil, []string{err.Error()}, nil
	}
	approved := append(listed(packageFiles), executable)
	for _, name := range approved {
		if files[name] == nil {
			problems = append(problems, name+"：缺少核准資源")
		}
	}
	names = slices.Sorted(maps.Keys(files))
	for _, name := range names {
		var problem string
		switch {
		case !slices.Contains(approved, name):
			problem = "不在核准清單（release/package-files.txt）"
		case name == executable:
			if problem = executableProblem(files[name], asset[2], asset[3]); problem == "" {
				problem = contentProblem(files[name], markers)
			}
		default:
			problem = textProblem(files[name], markers)
		}
		if problem != "" {
			problems = append(problems, name+"："+problem)
		}
	}
	if len(problems) == 0 {
		// 逐位元組重建比對，擋下 ZIP 註解、額外欄位與前後夾帶的資料。
		rebuilt, err := pack(files, executable)
		if err != nil {
			return nil, nil, err
		}
		if !bytes.Equal(rebuilt, data) {
			problems = append(problems, "封裝與 release-build 的輸出不同，可能含註解或額外資料（須使用建置時的 Go 版本檢查）")
		}
	}
	return names, problems, nil
}

func executableProblem(data []byte, goos, goarch string) string {
	info, err := buildinfo.Read(bytes.NewReader(data))
	if err != nil {
		return "不是 Go 執行檔"
	}
	settings := map[string]string{}
	for _, setting := range info.Settings {
		settings[setting.Key] = setting.Value
	}
	if info.Path != "milktea-munin/cmd/munin" || settings["GOOS"] != goos || settings["GOARCH"] != goarch {
		return fmt.Sprintf("不是 %s/%s 的 munin 執行檔", goos, goarch)
	}
	return ""
}
