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
	_, gitErr := exec.LookPath("git")
	if _, err := os.Lstat(filepath.Join(root, ".git")); err != nil {
		report.Sync = "純本機，未跨設備同步"
		if gitErr != nil {
			report.Gaps = append(report.Gaps, "找不到 Git，無法使用版本管理與同步")
		} else {
			report.Gaps = append(report.Gaps, "記憶庫尚未使用 Git 版本管理")
		}
		return
	}
	remotes, err := git(root, "remote")
	if err != nil {
		report.Sync = "無法確認"
		report.Gaps = append(report.Gaps, "無法讀取記憶庫的 Git 狀態")
		return
	}
	if len(remotes) == 0 {
		report.Sync = "使用本機 Git，未設定遠端，未跨設備同步"
	} else {
		// 只列名稱，遠端網址可能含憑證。
		report.Sync = fmt.Sprintf("已設定遠端 %s，本次未執行同步，無法確認是否最新", strings.Join(remotes, "、"))
	}
	tracked, err := git(root, "ls-files", "--", "private")
	if err != nil {
		report.Gaps = append(report.Gaps, "無法確認 private/ 是否已被 Git 追蹤")
	} else if len(tracked) > 0 {
		report.Gaps = append(report.Gaps, fmt.Sprintf(
			"private/ 已有 %d 個檔案被 Git 追蹤，.gitignore 對它們無效，舊提交與其他設備可能保有副本", len(tracked)))
	}
}

func git(root string, args ...string) ([]string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = root
	// 避免外層 Git 環境或上層目錄的儲存庫被誤認為記憶庫。
	cmd.Env = append(slices.DeleteFunc(os.Environ(), func(v string) bool {
		return strings.HasPrefix(v, "GIT_")
	}), "GIT_CEILING_DIRECTORIES="+filepath.Dir(realPath(root)))
	out, err := cmd.Output()
	if len(out) == 0 {
		return nil, err
	}
	return strings.Split(strings.TrimSpace(string(out)), "\n"), err
}
