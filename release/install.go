package release

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"

	"milktea-munin/memory"
)

// Install 把執行檔所在的發行包複製到 target，之後不再需要下載目錄，回傳安裝後的執行檔。
// 已安裝較新的發行版本時保留該版，避免用舊下載檔為其他帳號安裝時降版。
func Install(executable, version, target string) (string, error) {
	source, name := filepath.Dir(executable), executableName(runtime.GOOS)
	installed := filepath.Join(target, name)
	if sameDir(source, target) {
		return installed, nil
	}
	if current, err := reportedVersion(installed); err == nil && versionPattern.MatchString(current) &&
		versionPattern.MatchString(version) && slices.Compare(numbers(current), numbers(version)) > 0 {
		return installed, nil
	}
	data, err := memory.ReadRegular(executable)
	if err != nil {
		return "", err
	}
	changes := []change{{name, data, 0o755}}
	for _, name := range listed(packageFiles) {
		data, err := memory.ReadRegular(filepath.Join(source, filepath.FromSlash(name)))
		if errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("%s 缺少 %s，請從完整的發行包或原始碼目錄執行", source, name)
		}
		if err != nil {
			return "", err
		}
		changes = append(changes, change{name, data, 0o644})
	}
	if err := os.MkdirAll(target, 0o700); err != nil {
		return "", err
	}
	root, err := os.OpenRoot(target)
	if err != nil {
		return "", err
	}
	defer root.Close()
	return installed, applyChanges(root, rand.Text(), changes, nil)
}
