package memory

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// GuidanceMarker 是平台全域指引中 Munin 區段的起始標記。
// 平台安裝程式只更新自己的區段，初始化以此判斷是否已接入。
const GuidanceMarker = "<!-- munin:begin"

var platforms = []struct{ name, homeVar, folder, guidance string }{
	{"Codex", "CODEX_HOME", ".codex", "AGENTS.md"},
	{"Claude Code", "CLAUDE_CONFIG_DIR", ".claude", "CLAUDE.md"},
}

// checkPlatforms 只讀取平台指引，不修改平台檔案。不同帳號的設定目錄分別列出。
func checkPlatforms(home string, report *InitReport) {
	for _, p := range platforms {
		folders := []string{filepath.Join(home, p.folder)}
		if custom := os.Getenv(p.homeVar); custom != "" && !samePath(custom, folders[0]) {
			folders = append(folders, custom)
		}
		found := false
		for _, folder := range folders {
			if info, err := os.Stat(folder); err != nil || !info.IsDir() {
				continue
			}
			found = true
			account := fmt.Sprintf("%s（%s）", p.name, folder)
			guidance, err := os.ReadFile(filepath.Join(folder, p.guidance))
			switch {
			case err != nil && !errors.Is(err, fs.ErrNotExist):
				report.Gaps = append(report.Gaps, account+"：無法讀取全域指引，不能確認是否接入")
			case strings.Contains(string(guidance), GuidanceMarker):
				report.Connected = append(report.Connected, account)
			default:
				report.Gaps = append(report.Gaps, account+"：已偵測到，尚未接入")
			}
		}
		if !found {
			report.Gaps = append(report.Gaps, p.name+"：未偵測到")
		}
	}
}

// checkSync 只讀取 Git 狀態，不提交、不連線。
func checkSync(root string, report *InitReport) {
	root = realPath(root)
	repositories := enclosingRepositories(root)
	if !slices.Contains(repositories, root) {
		if _, err := exec.LookPath("git"); err != nil {
			report.Gaps = append(report.Gaps, "找不到 Git，無法使用版本管理與同步")
		} else {
			report.Gaps = append(report.Gaps, "記憶庫尚未使用 Git 版本管理")
		}
		report.Sync = "純本機，未跨設備同步"
		if len(repositories) > 0 {
			report.Sync = "記憶庫沒有自己的 Git，是否隨上層儲存庫同步無法確認"
		}
	} else if remotes, err := git(root, "remote"); err != nil {
		report.Sync = "無法確認"
		report.Gaps = append(report.Gaps, "無法讀取記憶庫的 Git 狀態")
	} else if len(remotes) == 0 {
		report.Sync = "使用本機 Git，未設定遠端，未跨設備同步"
	} else {
		// 只列名稱，遠端網址可能含憑證。
		report.Sync = fmt.Sprintf("已設定遠端 %s，本次未執行同步，無法確認是否最新", strings.Join(remotes, "、"))
	}

	// 記憶庫有自己的 Git，也不會解除上層儲存庫的既有追蹤，因此逐一檢查。
	for _, repository := range repositories {
		if repository != root {
			report.Gaps = append(report.Gaps, fmt.Sprintf(
				"記憶庫位於其他 Git 儲存庫 %s 內，可能被一併提交或推送，請確認該儲存庫已排除記憶庫", repository))
		}
		tracked, err := git(repository, "ls-files", "--", filepath.Join(root, "private"))
		if err != nil {
			report.Gaps = append(report.Gaps, fmt.Sprintf("無法確認 private/ 是否已被 Git 儲存庫 %s 追蹤", repository))
		} else if len(tracked) > 0 {
			report.Exposed = true
			report.Gaps = append(report.Gaps, fmt.Sprintf(
				"private/ 已有 %d 個檔案被 Git 儲存庫 %s 追蹤，.gitignore 對它們無效，舊提交與其他設備可能保有副本", len(tracked), repository))
		}
	}
}

// enclosingRepositories 由內而外列出包含 root 的所有 Git 儲存庫，可能包括 root 本身。
func enclosingRepositories(root string) []string {
	var repositories []string
	for dir := root; ; dir = filepath.Dir(dir) {
		// 工作樹的 .git 是檔案，一般儲存庫則有 HEAD。空的 .git 目錄不算。
		marker := filepath.Join(dir, ".git")
		info, err := os.Stat(marker)
		_, headErr := os.Lstat(filepath.Join(marker, "HEAD"))
		if headErr == nil || err == nil && info.Mode().IsRegular() {
			repositories = append(repositories, dir)
		}
		if dir == filepath.Dir(dir) {
			return repositories
		}
	}
}

// git 對指定的 repository 執行唯讀命令。
func git(repository string, args ...string) ([]string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = repository
	// 避免採用外層 Git 環境或更上層的儲存庫。
	cmd.Env = append(slices.DeleteFunc(os.Environ(), func(v string) bool {
		return strings.HasPrefix(v, "GIT_")
	}), "GIT_CEILING_DIRECTORIES="+filepath.Dir(repository))
	out, err := cmd.Output()
	if len(out) == 0 {
		return nil, err
	}
	return strings.Split(strings.TrimSpace(string(out)), "\n"), err
}
