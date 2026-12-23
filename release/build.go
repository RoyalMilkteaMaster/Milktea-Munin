package release

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

const sumsFile = "SHA256SUMS"

// Build 為每個平台（系統/架構）建立發行包，全部通過檢查才放到 out/version，回傳該目錄。
func Build(root, out, version, source string, platforms, markers []string) (string, error) {
	if !versionPattern.MatchString(version) {
		return "", fmt.Errorf("版本 %q 不是 vX.Y.Z", version)
	}
	if err := checkSourceURL(source); err != nil {
		return "", err
	}
	target := filepath.Join(out, version)
	if _, err := os.Lstat(target); err == nil {
		return "", fmt.Errorf("%s 已存在，未覆寫", target)
	}
	names, problems, err := CheckSource(root, markers)
	if err != nil {
		return "", err
	}
	if len(problems) > 0 {
		return "", fmt.Errorf("公開原始碼未通過檢查：\n%s", strings.Join(problems, "\n"))
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		return "", err
	}
	staging, err := os.MkdirTemp(out, ".build-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(staging)
	if staging, err = filepath.Abs(staging); err != nil {
		return "", err
	}
	// 只用檢查過的檔案建置，否則被 Git 排除的檔案仍可能經 go:embed 編入執行檔。
	checked, assets := filepath.Join(staging, "source"), filepath.Join(staging, "assets")
	for _, name := range names {
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name)))
		if errors.Is(err, fs.ErrNotExist) {
			continue // 已從工作目錄刪除，尚未提交
		}
		if err != nil {
			return "", err
		}
		copied := filepath.Join(checked, filepath.FromSlash(name))
		if err := errors.Join(os.MkdirAll(filepath.Dir(copied), 0o755), os.WriteFile(copied, data, 0o644)); err != nil {
			return "", err
		}
	}
	files := map[string][]byte{}
	for _, name := range listed(packageFiles) {
		if files[name], err = os.ReadFile(filepath.Join(checked, filepath.FromSlash(name))); err != nil {
			return "", err
		}
	}
	if err := os.Mkdir(assets, 0o755); err != nil {
		return "", err
	}
	var sums strings.Builder
	for _, platform := range platforms {
		goos, goarch, _ := strings.Cut(platform, "/")
		name := fmt.Sprintf("munin_%s_%s_%s.zip", version, goos, goarch)
		if !assetPattern.MatchString(name) {
			return "", fmt.Errorf("平台 %q 不是 系統/架構", platform)
		}
		executable := executableName(goos)
		output := filepath.Join(staging, executable)
		// -trimpath 與關閉 VCS 資訊，避免把建置者的路徑與工作狀態寫進執行檔。
		cmd := exec.Command("go", "build", "-trimpath", "-buildvcs=false",
			"-ldflags", "-s -w -X main.version="+version+" -X main.updateSource="+source, "-o", output, "./cmd/munin")
		cmd.Dir = checked
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOWORK=off", "GOOS="+goos, "GOARCH="+goarch)
		if message, err := cmd.CombinedOutput(); err != nil {
			return "", fmt.Errorf("建置 %s 失敗：%w\n%s", platform, err, message)
		}
		content := maps.Clone(files)
		if content[executable], err = os.ReadFile(output); err != nil {
			return "", err
		}
		data, err := pack(content, executable)
		if err != nil {
			return "", err
		}
		asset := filepath.Join(assets, name)
		if err := os.WriteFile(asset, data, 0o644); err != nil {
			return "", err
		}
		_, problems, err := CheckPackage(asset, markers)
		if err != nil {
			return "", err
		}
		if len(problems) > 0 {
			return "", fmt.Errorf("%s 未通過檢查：\n%s", name, strings.Join(problems, "\n"))
		}
		fmt.Fprintf(&sums, "%x  %s\n", sha256.Sum256(data), name)
	}
	if err := os.WriteFile(filepath.Join(assets, sumsFile), []byte(sums.String()), 0o644); err != nil {
		return "", err
	}
	return target, os.Rename(assets, target)
}

// pack 的輸出只由內容決定，供建置與檢查共用。
func pack(files map[string][]byte, executable string) ([]byte, error) {
	var buffer bytes.Buffer
	archive := zip.NewWriter(&buffer)
	for _, name := range slices.Sorted(maps.Keys(files)) {
		header := &zip.FileHeader{Name: name, Method: zip.Deflate}
		header.SetMode(0o644)
		if name == executable {
			header.SetMode(0o755)
		}
		entry, err := archive.CreateHeader(header)
		if err != nil {
			return nil, err
		}
		if _, err := entry.Write(files[name]); err != nil {
			return nil, err
		}
	}
	err := archive.Close()
	return buffer.Bytes(), err
}

// checkSourceURL 要求 HTTPS，因為校驗碼與發行包來自同一來源。本機位址供測試與離線來源使用。
func checkSourceURL(source string) error {
	address, err := url.Parse(source)
	if err != nil || address.Host == "" || address.User != nil || address.RawQuery != "" || strings.ContainsAny(source, " '\"") {
		return errors.New("版本來源網址無效，須為不含帳號與參數的 HTTPS 網址")
	}
	ip := net.ParseIP(address.Hostname())
	if address.Scheme == "https" || address.Scheme == "http" && ip != nil && ip.IsLoopback() {
		return nil
	}
	return errors.New("版本來源必須使用 HTTPS")
}
