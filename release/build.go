package release

import (
	"archive/zip"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const sumsFile = "SHA256SUMS"

// Build 為每個平台（系統/架構）建立發行包，全部通過檢查才放到 out/version，回傳該目錄。
func Build(root, out, version, source string, platforms []string) (string, error) {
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
	assets := filepath.Join(staging, "assets")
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
		executable := filepath.Join(staging, executableName(goos))
		// -trimpath 與關閉 VCS 資訊，避免把建置者的路徑與工作狀態寫進執行檔。
		cmd := exec.Command("go", "build", "-trimpath", "-buildvcs=false",
			"-ldflags", "-s -w -X main.version="+version+" -X main.updateSource="+source, "-o", executable, "./cmd/munin")
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS="+goos, "GOARCH="+goarch)
		if output, err := cmd.CombinedOutput(); err != nil {
			return "", fmt.Errorf("建置 %s 失敗：%w\n%s", platform, err, output)
		}
		asset := filepath.Join(assets, name)
		if err := pack(asset, root, executable); err != nil {
			return "", err
		}
		_, problems, err := CheckPackage(asset, nil)
		if err != nil {
			return "", err
		}
		if len(problems) > 0 {
			return "", fmt.Errorf("%s 未通過檢查：\n%s", name, strings.Join(problems, "\n"))
		}
		data, err := os.ReadFile(asset)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&sums, "%x  %s\n", sha256.Sum256(data), name)
	}
	if err := os.WriteFile(filepath.Join(assets, sumsFile), []byte(sums.String()), 0o644); err != nil {
		return "", err
	}
	return target, os.Rename(assets, target)
}

// pack 只放入執行檔與核准清單上的檔案。
func pack(asset, root, executable string) error {
	file, err := os.Create(asset)
	if err != nil {
		return err
	}
	archive := zip.NewWriter(file)
	add := func(name, source string, perm os.FileMode) error {
		info, err := os.Lstat(source)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%s 不是一般檔案", source)
		}
		data, err := os.ReadFile(source)
		if err != nil {
			return err
		}
		header := &zip.FileHeader{Name: name, Method: zip.Deflate}
		header.SetMode(perm)
		entry, err := archive.CreateHeader(header)
		if err != nil {
			return err
		}
		_, err = entry.Write(data)
		return err
	}
	err = add(filepath.Base(executable), executable, 0o755)
	for _, name := range listed(packageFiles) {
		err = errors.Join(err, add(name, filepath.Join(root, filepath.FromSlash(name)), 0o644))
	}
	return errors.Join(err, archive.Close(), file.Close())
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
