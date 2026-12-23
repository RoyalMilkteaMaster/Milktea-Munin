package memory

import (
	"os"
	"path/filepath"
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
