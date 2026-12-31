package memory

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// GuidanceMarker 是平台全域指引中 Munin 區段的起始標記。
// 平台安裝程式只更新自己的區段，初始化以此判斷是否已接入。
const GuidanceMarker = "<!-- munin:begin"

type platform struct{ name, homeVar, folder, guidance string }

var platforms = []platform{
	{"Codex", "CODEX_HOME", ".codex", "AGENTS.md"},
	{"Claude Code", "CLAUDE_CONFIG_DIR", ".claude", "CLAUDE.md"},
}

const keyConnectedAccounts = "connected_accounts" // 設定目錄與帳號識別的對照

// ConnectedAccount 回傳指引檔所在的設定目錄已接入的帳號識別，尚未接入時為空字串。
// 本機登記與該檔案自己的標記須同時存在，因此引用或複製其他帳號的指引不算接入。
func ConnectedAccount(runtimeRoot, guidance string) string {
	var accounts map[string]string
	if ReadConfigKey(runtimeRoot, keyConnectedAccounts, &accounts) != nil || !hasMarker(guidance) {
		return ""
	}
	return accounts[realPath(filepath.Dir(guidance))]
}

func hasMarker(guidance string) bool {
	text, err := readRegular(guidance)
	return err == nil && strings.Contains(string(text), GuidanceMarker)
}

// ConnectAccount 登記設定目錄的帳號識別，寫入標記後才生效。
// 識別已由另一個接入中的目錄使用時不變更，否則兩個帳號無法分別限制。
func ConnectAccount(runtimeRoot, guidance, id string) error {
	folder := realPath(filepath.Dir(guidance))
	return UpdateConfig(runtimeRoot, func(config map[string]json.RawMessage) (err error) {
		var accounts map[string]string
		if raw := config[keyConnectedAccounts]; raw != nil {
			if err := json.Unmarshal(raw, &accounts); err != nil {
				return fmt.Errorf("本機設定的 %s 無效，未變更：%w", keyConnectedAccounts, err)
			}
		}
		next := map[string]string{folder: id}
		was, connected := accounts[folder]
		if connected && was != id {
			if err := keepAccount(config, folder, was, id); err != nil {
				return err
			}
		}
		for other, used := range accounts {
			if used == id && other != folder {
				if hasMarker(filepath.Join(other, filepath.Base(guidance))) {
					return &NeedsConfirmation{fmt.Sprintf("%s 已由 %s 使用。請為這個帳號指定不同的名稱，才能分別限制。", id, other)}
				}
				if err := keepAccount(config, other, used, ""); err != nil {
					return err
				}
				continue // 原目錄已移走或不再接入，由新位置接手
			}
			if other != folder {
				next[other] = used
			}
			// 同一個平台的設定目錄已不存在時，可能是它搬到這裡。
			if _, err := os.Stat(other); !connected && used != id && errors.Is(err, fs.ErrNotExist) && path.Dir(used) == path.Dir(id) {
				if err := keepAccount(config, folder, used, id); err != nil {
					return err
				}
			}
		}
		sources, err := importSources(config)
		if err != nil {
			return err
		}
		for _, src := range sources { // 接入以前由使用者指明或不明的帳號，接入之後不再採用。已接入時沒有指明的就是 was，上面已處理
			if src.Account != id && (src.Account != "" || !connected && importFormats[src.Format].ai != None) && contains(folder, src.Path) {
				if err := keepAccount(config, src.Path, src.Account, id); err != nil {
					return err
				}
			}
		}
		config[keyConnectedAccounts], err = json.Marshal(next)
		return err
	})
}

// checkPlatforms 只讀取平台指引，不修改平台檔案。不同帳號的設定目錄分別列出，包含這次環境變數沒有指到的已登記目錄。
func checkPlatforms(home, runtimeRoot string, report *InitReport) {
	var accounts map[string]string
	_ = ReadConfigKey(runtimeRoot, keyConnectedAccounts, &accounts) // 讀不到時視為沒有登記，與 ConnectedAccount 一致
	for _, p := range platforms {
		folders := []string{filepath.Join(home, p.folder)}
		if custom := os.Getenv(p.homeVar); custom != "" && !samePath(custom, folders[0]) {
			folders = append(folders, custom)
		}
		for _, folder := range slices.Sorted(maps.Keys(accounts)) {
			if "."+path.Dir(accounts[folder]) == p.folder && !slices.ContainsFunc(folders, func(f string) bool { return samePath(f, folder) }) {
				folders = append(folders, folder)
			}
		}
		found := false
		for _, folder := range folders {
			if info, err := os.Stat(folder); err != nil || !info.IsDir() {
				continue
			}
			found = true
			account := fmt.Sprintf("%s（%s）", p.name, folder)
			guidance, err := readRegular(filepath.Join(folder, p.guidance))
			switch {
			case err != nil && !errors.Is(err, fs.ErrNotExist):
				report.Gaps = append(report.Gaps, account+"：無法讀取全域指引，不能確認是否接入")
			case strings.Contains(string(guidance), GuidanceMarker) &&
				ConnectedAccount(runtimeRoot, filepath.Join(folder, p.guidance)) == "":
				report.Gaps = append(report.Gaps, account+"：有 Munin 指引，但尚未在這台電腦接入")
			case strings.Contains(string(guidance), GuidanceMarker):
				report.Connected = append(report.Connected, account)
			case accounts[realPath(folder)] != "":
				report.Gaps = append(report.Gaps, account+"：曾接入，但全域指引已沒有 Munin 區段，目前視為未接入")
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
	out, err := gitCommand(repository, args...).Output()
	if len(out) == 0 {
		return nil, err
	}
	return strings.Split(strings.TrimSpace(string(out)), "\n"), err
}

// gitCommand 的參數其他程序看得到，不可含記憶的內容。
func gitCommand(repository string, args ...string) *exec.Cmd {
	cmd := exec.Command("git", args...)
	cmd.Dir = repository
	// 避免採用外層 Git 環境或更上層的儲存庫。
	cmd.Env = append(slices.DeleteFunc(os.Environ(), func(v string) bool {
		return strings.HasPrefix(v, "GIT_")
	}), "GIT_CEILING_DIRECTORIES="+filepath.Dir(repository))
	return cmd
}
