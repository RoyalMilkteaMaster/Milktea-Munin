package memory

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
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

// possibleRemote 是設定檔有遠端或引用其他設定檔的必要條件，註解與空的段落也算。Git 的段落名稱不能轉義，也不必在行首。
// 有 NUL 表示內容已損壞。wholeConfig 是 Git 建立儲存庫時一定寫入的項目。
var (
	possibleRemote = regexp.MustCompile(`(?i)\[(remote[\s.]|include)|\x00`)
	wholeConfig    = regexp.MustCompile(`(?i)repositoryformatversion\s*=`)
)

// remoteConfigured 表示要不要讀取排除標記。只有直接由設定檔就能確定沒有遠端時才不執行 Git，不能確定時一律不當成沒有：
// 誤判為沒有會讓遺忘的內容回來，誤判為有只是需要 Git。
// shortcut: 不解析設定檔，只有引用、註解或空的遠端段落時由 Git 判斷，因此需要 Git。這種設定變得常見時才需要解析。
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
	config, found, err := readState(filepath.Join(common, "config"), readRegular)
	if err != nil {
		return false, err
	}
	if !found || !wholeConfig.Match(config) { // 遺失或被清空，Git 不回報，看起來像沒有遠端
		return true, nil
	}
	own, _, err := readState(filepath.Join(dir, "config.worktree"), readRegular)
	if err != nil {
		return false, err
	}
	if possibleRemote.Match(config) || possibleRemote.Match(own) {
		remotes, err := openRepository(context.Background(), root).line("remote")
		return remotes != "", err
	}
	return false, nil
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
