package memory

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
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

// remoteSection 是 Git 設定檔中一個遠端的段落，configInclude 是引用其他設定檔。
var (
	remoteSection = regexp.MustCompile(`(?im)^\s*\[\s*remote(\s+"|\.)`)
	configInclude = regexp.MustCompile(`(?im)^\s*\[\s*include(if)?[\s\]]`)
)

// remoteConfigured 表示記憶庫自己的 Git 設定有遠端。直接讀取設定檔，因此 Git 無法執行時也分得出來。
// 判斷不出來時（.git 或設定檔讀不到）是錯誤。只有設定檔引用其他檔案、而自己沒有遠端時才由 Git 判斷。
func remoteConfigured(dataRoot string) (bool, error) {
	root := realPath(dataRoot)
	if _, found, err := readState(filepath.Join(root, ".git"), os.Stat); !found || err != nil {
		return false, err
	}
	dir := gitDir(root)
	if _, err := os.Stat(dir); err != nil { // 工作樹或子模組的 Git 目錄不在
		return false, err
	}
	common := dir
	if data, found, err := readState(filepath.Join(dir, "commondir"), readRegular); err != nil && found {
		return false, err
	} else if found {
		if common = filepath.FromSlash(strings.TrimSpace(string(data))); !filepath.IsAbs(common) {
			common = filepath.Join(dir, common)
		}
	}
	unsure := false
	for _, file := range []string{filepath.Join(common, "config"), filepath.Join(dir, "config.worktree")} {
		data, found, err := readState(file, readRegular)
		switch {
		case !found:
		case err != nil:
			return false, err
		case remoteSection.Match(data):
			return true, nil
		default:
			unsure = unsure || configInclude.Match(data)
		}
	}
	if unsure {
		return HasRemote(root)
	}
	return false, nil
}
