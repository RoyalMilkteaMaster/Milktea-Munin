package release

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"milktea-munin/memory"
)

// 更新的結果，記錄在 State.Result。
const (
	ResultNone           = ""                // 依設定不需檢查
	ResultCurrent        = "current"         // 已是最新版本
	ResultAvailable      = "available"       // 有新版本，等待使用者決定
	ResultUpdated        = "updated"         // 已更新
	ResultCheckFailed    = "check_failed"    // 無法檢查，未變更
	ResultDownloadFailed = "download_failed" // 新版無法取得或使用，未變更
	ResultRestored       = "restored"        // 套用失敗或中斷，已恢復上版
	ResultRestoreFailed  = "restore_failed"  // 套用失敗，上版仍保留但未能放回
	ResultRolledBack     = "rolled_back"     // 使用者回復上版
)

const (
	checkInterval = 24 * time.Hour
	recordFile    = "record.json"
)

var errBusy = errors.New("另一個更新正在進行")

// State 是 .munin/update/state.json 的內容，供設定中心與 Keeper 顯示版本狀態。
type State struct {
	CheckedAt time.Time `json:"checked_at"`
	Current   string    `json:"current"`
	Latest    string    `json:"latest"` // 最近一次成功檢查取得的版本
	Result    string    `json:"result"`
	Skipped   string    `json:"skipped"` // 套用失敗或使用者回復過的版本，不再自動套用
}

// LoadState 讀取最近一次更新的狀態，尚未檢查過時為零值。
func LoadState(runtimeRoot string) (State, error) {
	var state State
	data, err := os.ReadFile(filepath.Join(runtimeRoot, "update", "state.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	return state, json.Unmarshal(data, &state)
}

// settings 是 config.json 的 update 鍵。
type settings struct {
	Mode      string `json:"mode"`       // confirm、manual 或 auto
	AutoAllow string `json:"auto_allow"` // auto 模式可自動套用的範圍：patch 或 minor
	Source    string `json:"source"`
}

// UpdateOptions 指定一次更新。Auto、Confirm、Rollback 都未指定時只檢查。
type UpdateOptions struct {
	RuntimeRoot string
	Executable  string // 目前執行檔，須與發行包資源放在同一目錄
	Version     string
	Source      string // 設定未指定來源時使用
	Auto        bool   // 由排程或平台觸發，依設定決定是否檢查及套用
	Confirm     string // 使用者確認要套用的版本
	Rollback    bool
}

// record 描述一份上版備份。Files 有備份內容，Added 是新版才有的檔案。
type record struct {
	From       string   `json:"from"`
	To         string   `json:"to"`
	InstallDir string   `json:"install_dir"`
	Files      []string `json:"files"`
	Added      []string `json:"added"`
}

// Update 檢查、套用或回復版本。回傳的 State.Result 說明安裝狀態，err 為失敗原因。
func Update(o UpdateOptions) (State, error) {
	if !versionPattern.MatchString(o.Version) {
		if o.Auto {
			return State{}, nil
		}
		return State{}, fmt.Errorf("目前的執行檔（%s）不是發行版本，請以原來的方式更新原始碼並重新建置", o.Version)
	}
	config := settings{Mode: "confirm", AutoAllow: "patch", Source: o.Source}
	if err := memory.ReadSetting(o.RuntimeRoot, "update", &config); err != nil {
		return State{}, err
	}
	if !slices.Contains([]string{"confirm", "manual", "auto"}, config.Mode) || !slices.Contains([]string{"patch", "minor"}, config.AutoAllow) {
		return State{}, fmt.Errorf("本機設定的 update 無效：mode=%q，auto_allow=%q", config.Mode, config.AutoAllow)
	}

	dir := filepath.Join(o.RuntimeRoot, "update")
	applying, previous := filepath.Join(dir, "applying"), filepath.Join(dir, "previous")
	_, err := os.Lstat(applying)
	interrupted := err == nil
	if o.Auto && config.Mode == "manual" && !interrupted {
		return State{}, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return State{}, err
	}
	unlock, err := lock(filepath.Join(dir, "lock"))
	if o.Auto && errors.Is(err, errBusy) {
		return State{}, nil
	}
	if err != nil {
		return State{}, err
	}
	defer unlock()

	state, err := LoadState(o.RuntimeRoot)
	if err != nil {
		state = State{} // 狀態可由下次檢查重建，損壞時不阻擋更新
	}
	state.Current = o.Version
	finish := func(result string, err error) (State, error) {
		state.Result = result
		data, _ := json.MarshalIndent(state, "", "  ")
		if saveErr := replaceFile(filepath.Join(dir, "state.json"), append(data, '\n'), 0o600); saveErr != nil {
			err = errors.Join(err, fmt.Errorf("版本狀態未能記錄：%w", saveErr))
		}
		return state, err
	}

	// 取得鎖之後才確認，另一個程序可能剛完成更新。
	if _, err := os.Lstat(applying); err == nil {
		from, err := restore(applying)
		state.Current = from
		if err != nil {
			return finish(ResultRestoreFailed, err)
		}
		return finish(ResultRestored, errors.Join(errors.New("上次更新中斷"), os.RemoveAll(applying)))
	}
	if o.Rollback {
		var backup record
		data, err := os.ReadFile(filepath.Join(previous, recordFile))
		if errors.Is(err, fs.ErrNotExist) {
			return State{}, errors.New("沒有保留的上一版")
		}
		if err := errors.Join(err, json.Unmarshal(data, &backup)); err != nil {
			return State{}, err
		}
		if _, err := restore(previous); err != nil {
			return finish(ResultRestoreFailed, err)
		}
		state.Current, state.Skipped = backup.From, backup.To
		os.RemoveAll(previous)
		return finish(ResultRolledBack, nil)
	}

	if since := time.Since(state.CheckedAt); o.Auto && since >= 0 && since < checkInterval {
		return State{}, nil
	}
	state.CheckedAt = time.Now().UTC()
	if err := checkSourceURL(config.Source); err != nil {
		return finish(ResultCheckFailed, err)
	}
	latest, sum, err := latestRelease(config.Source)
	if err != nil {
		return finish(ResultCheckFailed, err)
	}
	state.Latest = latest
	if slices.Compare(numbers(latest), numbers(o.Version)) <= 0 {
		return finish(ResultCurrent, nil)
	}
	allowed := o.Confirm == latest ||
		o.Auto && config.Mode == "auto" && latest != state.Skipped && withinCondition(o.Version, latest, config.AutoAllow)
	if !allowed {
		return finish(ResultAvailable, nil)
	}

	files, err := download(config.Source, latest, sum, dir)
	if err != nil {
		return finish(ResultDownloadFailed, err)
	}
	if err := backup(o, latest, files, applying); err != nil {
		return finish(ResultDownloadFailed, err)
	}
	if err := install(o, latest, files, applying, previous); err != nil {
		if _, restoreErr := restore(applying); restoreErr != nil {
			return finish(ResultRestoreFailed, errors.Join(err, restoreErr))
		}
		state.Skipped = latest
		return finish(ResultRestored, errors.Join(err, os.RemoveAll(applying)))
	}
	state.Current = latest
	return finish(ResultUpdated, nil)
}

func numbers(version string) []int {
	parts := []int{}
	for part := range strings.SplitSeq(strings.TrimPrefix(version, "v"), ".") {
		n, _ := strconv.Atoi(part) // 呼叫前已由 versionPattern 驗證
		parts = append(parts, n)
	}
	return parts
}

func withinCondition(current, latest, allow string) bool {
	same := 2 // patch：主、次版本相同
	if allow == "minor" {
		same = 1
	}
	return slices.Equal(numbers(current)[:same], numbers(latest)[:same])
}

// latestRelease 從來源的校驗清單取得適用本平台的版本。
func latestRelease(source string) (version, sum string, err error) {
	data, err := fetch(source, sumsFile, 1<<20, 30*time.Second)
	if err != nil {
		return "", "", err
	}
	for line := range strings.Lines(string(data)) {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		asset := assetPattern.FindStringSubmatch(fields[1])
		if asset != nil && versionPattern.MatchString(asset[1]) && asset[2] == runtime.GOOS && asset[3] == runtime.GOARCH {
			return asset[1], fields[0], nil
		}
	}
	return "", "", fmt.Errorf("版本來源沒有適用 %s/%s 的發行包", runtime.GOOS, runtime.GOARCH)
}

func fetch(source, name string, limit int64, timeout time.Duration) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(source, "/")+"/"+name, nil)
	if err != nil {
		return nil, err
	}
	client := http.Client{CheckRedirect: func(next *http.Request, via []*http.Request) error {
		if len(via) >= 10 || via[0].URL.Scheme == "https" && next.URL.Scheme != "https" {
			return errors.New("版本來源的轉址不安全")
		}
		return nil
	}}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("取得 %s 失敗：%s", name, response.Status)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("取得 %s 中斷：%w", name, err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s 過大", name)
	}
	return data, nil
}

// download 取得並驗證新版，包含在暫存位置實際執行一次。尚未碰觸安裝目錄。
func download(source, version, sum, dir string) (map[string][]byte, error) {
	name := fmt.Sprintf("munin_%s_%s_%s.zip", version, runtime.GOOS, runtime.GOARCH)
	data, err := fetch(source, name, maxPackageSize, 10*time.Minute)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(fmt.Sprintf("%x", sha256.Sum256(data)), sum) {
		return nil, fmt.Errorf("%s 校驗碼不符", name)
	}
	executable := executableName(runtime.GOOS)
	files, err := readPackage(data, executable)
	if err != nil {
		return nil, err
	}
	trial := filepath.Join(dir, "trial")
	defer os.RemoveAll(trial)
	if err := replaceFile(filepath.Join(trial, executable), files[executable], 0o755); err != nil {
		return nil, err
	}
	return files, checkRuns(filepath.Join(trial, executable), version)
}

func checkRuns(executable, version string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, "version")
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("%s 無法執行：%w", version, err)
	}
	if got := strings.TrimSpace(string(out)); got != version {
		return fmt.Errorf("執行檔回報的版本是 %.40q，預期 %s", got, version)
	}
	return nil
}

// backup 保存目前安裝的檔案。applying 只在備份完整後出現，存在即表示更新尚未完成。
func backup(o UpdateOptions, version string, files map[string][]byte, applying string) error {
	executable := executableName(runtime.GOOS)
	r := record{From: o.Version, To: version, InstallDir: filepath.Dir(o.Executable)}
	shipped := append(listed(packageFiles), executable)
	for _, name := range shipped {
		if info, err := os.Lstat(filepath.Join(r.InstallDir, filepath.FromSlash(name))); err != nil || !info.Mode().IsRegular() ||
			filepath.Base(o.Executable) != executable {
			return fmt.Errorf("%s 不是完整的發行包安裝位置（檢查 %s），請重新解壓發行包", r.InstallDir, name)
		}
	}
	// 執行中的這份可能已被另一個程序更新，備份錯誤的版本會失去真正的上版。
	if err := checkRuns(o.Executable, o.Version); err != nil {
		return fmt.Errorf("安裝內容與執行中的版本不同，請重新執行：%w", err)
	}
	staging := applying + ".new"
	if err := os.RemoveAll(staging); err != nil {
		return err
	}
	for name := range files {
		if !slices.Contains(shipped, name) {
			shipped = append(shipped, name)
		}
	}
	for _, name := range shipped {
		source := filepath.Join(r.InstallDir, filepath.FromSlash(name))
		info, err := os.Lstat(source)
		if errors.Is(err, fs.ErrNotExist) {
			r.Added = append(r.Added, name)
			continue
		}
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
		if err := replaceFile(filepath.Join(staging, "files", filepath.FromSlash(name)), data, info.Mode().Perm()); err != nil {
			return err
		}
		r.Files = append(r.Files, name)
	}
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	if err := replaceFile(filepath.Join(staging, recordFile), data, 0o600); err != nil {
		return err
	}
	return os.Rename(staging, applying)
}

// install 套用新版並確認可執行，成功後把備份轉為可回復的上版。
func install(o UpdateOptions, version string, files map[string][]byte, applying, previous string) error {
	dir, executable := filepath.Dir(o.Executable), executableName(runtime.GOOS)
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if name == executable {
			continue // 最後才換執行檔，中斷時較可能仍是可用的舊版
		}
		if err := replaceFile(filepath.Join(dir, filepath.FromSlash(name)), files[name], 0o644); err != nil {
			return err
		}
	}
	for _, name := range listed(packageFiles) {
		if files[name] == nil {
			if err := removeFile(dir, name); err != nil {
				return err
			}
		}
	}
	if err := replaceFile(o.Executable, files[executable], 0o755); err != nil {
		return err
	}
	if err := checkRuns(o.Executable, version); err != nil {
		return err
	}
	if err := os.RemoveAll(previous); err != nil {
		return err
	}
	return os.Rename(applying, previous)
}

// restore 把備份放回安裝目錄並確認可執行，不刪除備份，可重複執行。
func restore(dir string) (version string, err error) {
	var r record
	data, err := os.ReadFile(filepath.Join(dir, recordFile))
	if err != nil {
		return "", err
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return "", err
	}
	var failures error
	for _, name := range r.Files {
		source := filepath.Join(dir, "files", filepath.FromSlash(name))
		target := filepath.Join(r.InstallDir, filepath.FromSlash(name))
		data, err := os.ReadFile(source)
		if err != nil {
			failures = errors.Join(failures, err)
			continue
		}
		info, err := os.Stat(source)
		if err != nil {
			failures = errors.Join(failures, err)
			continue
		}
		if current, err := os.ReadFile(target); err == nil && bytes.Equal(current, data) {
			continue
		}
		failures = errors.Join(failures, replaceFile(target, data, info.Mode().Perm()))
	}
	for _, name := range r.Added {
		failures = errors.Join(failures, removeFile(r.InstallDir, name))
	}
	if failures == nil {
		failures = checkRuns(filepath.Join(r.InstallDir, executableName(runtime.GOOS)), r.From)
	}
	return r.From, failures
}

// removeFile 刪除發行檔案，以及因此變空的資源目錄。
func removeFile(dir, name string) error {
	target := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.Remove(target); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for parent := filepath.Dir(target); parent != dir && os.Remove(parent) == nil; {
		parent = filepath.Dir(parent)
	}
	return nil
}

// replaceFile 先寫暫存檔再更名，中斷時保留原檔。
func replaceFile(target string, data []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(target), ".munin-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	_, err = temp.Write(data)
	if err := errors.Join(err, temp.Chmod(perm), temp.Sync(), temp.Close()); err != nil {
		return err
	}
	err = os.Rename(temp.Name(), target)
	if err == nil || runtime.GOOS != "windows" {
		return err
	}
	// Windows 不能覆寫執行中的檔案，但可以先把它改名。
	old := target + ".old"
	os.Remove(old)
	if os.Rename(target, old) != nil {
		return err
	}
	if err := os.Rename(temp.Name(), target); err != nil {
		return errors.Join(err, os.Rename(old, target))
	}
	os.Remove(old) // 仍在執行時會失敗，下次更新再清除
	return nil
}
