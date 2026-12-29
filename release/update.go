package release

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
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
	ResultRestoreFailed  = "restore_failed"  // 上版仍保留但未能放回
	ResultRolledBack     = "rolled_back"     // 使用者回復上版
)

const (
	checkInterval = 24 * time.Hour
	retryInterval = time.Hour // 上次無法檢查（例如離線）時提早重試
	recordFile    = "record.json"
	applying      = "applying" // 尚未完成的更新，內含完整備份
	previous      = "previous" // 可回復的上一版
)

// tokenPattern 是 rand.Text 的格式：至少 26 個 base32 字元。
var tokenPattern = regexp.MustCompile(`^[A-Z2-7]{26,}$`)

// State 是 .munin/update/state.json 的內容，供設定中心與 Keeper 顯示版本狀態。
type State struct {
	CheckedAt time.Time `json:"checked_at"`
	Current   string    `json:"current"` // 安裝位置實際的版本，無法執行時為空
	Latest    string    `json:"latest"`  // 最近一次成功檢查取得的版本
	Result    string    `json:"result"`
	Skipped   string    `json:"skipped"` // 套用失敗或使用者回復過的版本，不再自動套用
}

// LoadState 讀取最近一次更新的狀態，尚未檢查過時為零值。
func LoadState(runtimeRoot string) (State, error) {
	var state State
	data, err := memory.ReadRegular(filepath.Join(runtimeRoot, "update", "state.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	return state, json.Unmarshal(data, &state)
}

const settingsKey = "update"

// Settings 是 config.json 的 update 鍵。
type Settings struct {
	Mode      string `json:"mode,omitempty"`       // confirm、manual 或 auto
	AutoAllow string `json:"auto_allow,omitempty"` // auto 模式可自動套用的範圍：patch 或 minor
	Source    string `json:"source,omitempty"`
}

// ReadSettings 讀取更新設定並補上預設值，source 是未指定來源時使用的網址。
func ReadSettings(runtimeRoot, source string) (Settings, error) {
	s := Settings{Mode: "confirm", AutoAllow: "patch", Source: source}
	if err := memory.ReadConfigKey(runtimeRoot, settingsKey, &s); err != nil {
		return s, err
	}
	return s, s.validate()
}

func (s Settings) validate() error {
	if !slices.Contains([]string{"confirm", "manual", "auto"}, s.Mode) || !slices.Contains([]string{"patch", "minor"}, s.AutoAllow) {
		return fmt.Errorf("本機設定的 update 無效：mode=%q，auto_allow=%q", s.Mode, s.AutoAllow)
	}
	return nil
}

// ChangeSettings 修改更新設定。change 取得的內容不含預設值，改成空字串表示恢復預設。
func ChangeSettings(runtimeRoot string, change func(*Settings)) error {
	if err := os.MkdirAll(runtimeRoot, 0o700); err != nil {
		return err
	}
	return memory.UpdateConfig(runtimeRoot, func(config map[string]json.RawMessage) (err error) {
		var s Settings
		if raw := config[settingsKey]; raw != nil {
			if err := json.Unmarshal(raw, &s); err != nil {
				return fmt.Errorf("本機設定的 %s 無效，未變更：%w", settingsKey, err)
			}
		}
		change(&s)
		if s.Source != "" {
			if err := checkSourceURL(s.Source); err != nil {
				return err
			}
		}
		if err := (Settings{Mode: cmp.Or(s.Mode, "confirm"), AutoAllow: cmp.Or(s.AutoAllow, "patch")}).validate(); err != nil {
			return err
		}
		config[settingsKey], err = json.Marshal(s)
		return err
	})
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
// Token 是本次更新的隨機識別，用於暫存檔名，藉此分辨哪些檔案由 Munin 建立、可以清除。
type record struct {
	From       string   `json:"from"`
	To         string   `json:"to"`
	InstallDir string   `json:"install_dir"`
	Files      []string `json:"files"`
	Added      []string `json:"added"`
	Token      string   `json:"token"`
}

// Update 檢查、套用或回復版本。回傳的 State.Result 說明安裝狀態，err 為失敗原因。
func Update(o UpdateOptions) (State, error) {
	if !versionPattern.MatchString(o.Version) {
		if o.Auto {
			return State{}, nil
		}
		return State{}, fmt.Errorf("目前的執行檔（%s）不是發行版本，請以原來的方式更新原始碼並重新建置", o.Version)
	}
	config, err := ReadSettings(o.RuntimeRoot, o.Source)
	if err != nil {
		return State{}, err
	}

	dir := filepath.Join(o.RuntimeRoot, "update")
	_, err = os.Lstat(filepath.Join(dir, applying))
	if o.Auto && config.Mode == "manual" && err != nil {
		return State{}, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return State{}, err
	}
	unlock, err := memory.TryLock(filepath.Join(dir, "lock"))
	if errors.Is(err, memory.ErrLocked) {
		if o.Auto {
			return State{}, nil
		}
		return State{}, errors.New("另一個更新正在進行")
	}
	if err != nil {
		return State{}, err
	}
	defer unlock()
	store, err := os.OpenRoot(dir)
	if err != nil {
		return State{}, err
	}
	defer store.Close()

	state, err := LoadState(o.RuntimeRoot)
	if err != nil {
		state = State{} // 狀態可由下次檢查重建，損壞時不阻擋更新
	}
	state.Current = o.Version
	finish := func(result string, err error) (State, error) {
		state.Result = result
		data, _ := json.MarshalIndent(state, "", "  ")
		if saveErr := replaceFile(store, "state.json", append(data, '\n'), 0o600); saveErr != nil {
			err = errors.Join(err, fmt.Errorf("版本狀態未能記錄：%w", saveErr))
		}
		return state, err
	}
	restoreFailed := func(saved string, r record, err error) (State, error) {
		state.Current = ""
		installed := filepath.Join(r.InstallDir, executableName(runtime.GOOS))
		if actual, err := reportedVersion(installed); err == nil && versionPattern.MatchString(actual) {
			state.Current = actual
		}
		retry := filepath.Join(dir, saved, "files", executableName(runtime.GOOS)) + " update"
		if saved == previous {
			retry += " --rollback"
		}
		return finish(ResultRestoreFailed, fmt.Errorf("%w\n%s 仍保留在本機，排除原因後執行：%s", err, r.From, retry))
	}

	// 取得鎖之後才確認，另一個程序可能剛完成更新。
	if _, err := store.Lstat(applying); err == nil {
		r, err := loadBackup(o, store, applying)
		if err != nil {
			return State{}, fmt.Errorf("有尚未完成的更新：%w", err)
		}
		if err := restore(store, applying, r); err != nil {
			return restoreFailed(applying, r, err)
		}
		state.Current, state.Skipped = r.From, r.To
		return finish(ResultRestored, errors.Join(errors.New("上次更新中斷"), store.RemoveAll(applying)))
	}
	if o.Rollback {
		r, err := loadBackup(o, store, previous)
		if errors.Is(err, fs.ErrNotExist) {
			return State{}, errors.New("沒有保留的上一版")
		}
		if err != nil {
			return State{}, err
		}
		if err := restore(store, previous, r); err != nil {
			return restoreFailed(previous, r, err)
		}
		state.Current, state.Skipped = r.From, r.To
		return finish(ResultRolledBack, store.RemoveAll(previous))
	}
	if sameDir(filepath.Dir(o.Executable), filepath.Join(dir, previous, "files")) {
		return State{}, errors.New("這是備份中的執行檔，只能用來回復上一版")
	}

	interval := checkInterval
	if state.Result == ResultCheckFailed {
		interval = retryInterval
	}
	if since := time.Since(state.CheckedAt); o.Auto && since >= 0 && since < interval {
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

	files, err := download(config.Source, latest, sum, store, dir)
	if err != nil {
		return finish(ResultDownloadFailed, err)
	}
	install, err := os.OpenRoot(filepath.Dir(o.Executable))
	if err != nil {
		return finish(ResultDownloadFailed, err)
	}
	defer install.Close()
	r, err := backup(o, latest, files, store, install)
	if err != nil {
		return finish(ResultDownloadFailed, err)
	}
	if err := apply(o.Executable, r, files, store, install); err != nil {
		if restoreErr := restore(store, applying, r); restoreErr != nil {
			return restoreFailed(applying, r, errors.Join(err, restoreErr))
		}
		state.Skipped = latest
		return finish(ResultRestored, errors.Join(err, store.RemoveAll(applying)))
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
func download(source, version, sum string, store *os.Root, dir string) (map[string][]byte, error) {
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
	defer store.RemoveAll("trial")
	if err := replaceFile(store, "trial/"+executable, files[executable], 0o755); err != nil {
		return nil, err
	}
	return files, checkRuns(filepath.Join(dir, "trial", executable), version)
}

func checkRuns(executable, version string) error {
	got, err := reportedVersion(executable)
	if err != nil {
		return fmt.Errorf("%s 無法執行：%w", version, err)
	}
	if got != version {
		return fmt.Errorf("執行檔回報的版本是 %.40q，預期 %s", got, version)
	}
	return nil
}

func reportedVersion(executable string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, "version")
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

// backup 保存目前安裝的檔案。applying 只在備份完整後出現，存在即表示更新尚未完成。
func backup(o UpdateOptions, version string, files map[string][]byte, store, install *os.Root) (record, error) {
	executable := executableName(runtime.GOOS)
	r := record{From: o.Version, To: version, InstallDir: filepath.Dir(o.Executable), Token: rand.Text()}
	names := append(listed(packageFiles), executable)
	for _, name := range names {
		if info, err := install.Lstat(name); err != nil || !info.Mode().IsRegular() || filepath.Base(o.Executable) != executable {
			return r, fmt.Errorf("%s 不是完整的發行包安裝位置（檢查 %s），請重新解壓發行包", r.InstallDir, name)
		}
	}
	// 執行中的這份可能已被另一個程序更新，備份錯誤的版本會失去真正的上版。
	if err := checkRuns(o.Executable, o.Version); err != nil {
		return r, fmt.Errorf("安裝內容與執行中的版本不同，請重新執行：%w", err)
	}
	if last, err := loadBackup(o, store, previous); err == nil {
		removeTemps(install, last) // Windows 上次更新時仍在執行而未能刪除的舊執行檔
	}
	const staging = applying + ".new"
	if err := store.RemoveAll(staging); err != nil {
		return r, err
	}
	for name := range files {
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	for _, name := range names {
		info, err := install.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			r.Added = append(r.Added, name)
			continue
		}
		if err != nil {
			return r, err
		}
		if !info.Mode().IsRegular() {
			return r, fmt.Errorf("%s 不是一般檔案", name)
		}
		data, err := readIn(install, name)
		if err != nil {
			return r, err
		}
		if err := replaceFile(store, staging+"/files/"+name, data, info.Mode().Perm()); err != nil {
			return r, err
		}
		r.Files = append(r.Files, name)
	}
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return r, err
	}
	if err := replaceFile(store, staging+"/"+recordFile, data, 0o600); err != nil {
		return r, err
	}
	return r, store.Rename(staging, applying)
}

// apply 套用新版並確認可執行，成功後把備份轉為可回復的上版。
func apply(executable string, r record, files map[string][]byte, store, install *os.Root) error {
	var changes []change
	for name, data := range files {
		perm := os.FileMode(0o644)
		if name == executableName(runtime.GOOS) {
			perm = 0o755
		}
		changes = append(changes, change{name, data, perm})
	}
	var obsolete []string
	for _, name := range listed(packageFiles) {
		if files[name] == nil {
			obsolete = append(obsolete, name)
		}
	}
	if err := applyChanges(install, r.Token, changes, obsolete); err != nil {
		return err
	}
	if err := checkRuns(executable, r.To); err != nil {
		return err
	}
	if err := store.RemoveAll(previous); err != nil {
		return err
	}
	return store.Rename(applying, previous)
}

func sameDir(a, b string) bool {
	infoA, errA := os.Stat(a)
	infoB, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(infoA, infoB)
}

// readIn 與 root.ReadFile 相同，但遇到具名管道等特殊檔案時不等待，作法同 memory.ReadRegular。
func readIn(root *os.Root, name string) ([]byte, error) {
	regular := func(info fs.FileInfo, err error) error {
		if err == nil && !info.Mode().IsRegular() {
			err = &fs.PathError{Op: "read", Path: filepath.Join(root.Name(), name), Err: errors.New("不是一般檔案，未讀取")}
		}
		return err
	}
	if err := regular(root.Stat(name)); err != nil {
		return nil, err
	}
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0) // 辨識之後才被換成具名管道時也不等待
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if err := regular(file.Stat()); err != nil {
		return nil, err
	}
	return io.ReadAll(file)
}

// loadBackup 讀取備份紀錄，並確認備份屬於目前的安裝位置。
// 從備份中的執行檔啟動時，目前位置就是備份本身，只要求原安裝位置仍在。
func loadBackup(o UpdateOptions, store *os.Root, saved string) (record, error) {
	var r record
	data, err := readIn(store, saved+"/"+recordFile)
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return r, err
	}
	if !tokenPattern.MatchString(r.Token) {
		r.Token = rand.Text() // 無法證明哪些暫存檔由 Munin 建立，改用新識別，不清除任何既有檔案
	}
	current, rescue := filepath.Dir(o.Executable), filepath.Join(store.Name(), saved, "files")
	_, missing := os.Stat(r.InstallDir)
	if sameDir(current, r.InstallDir) || sameDir(current, rescue) && missing == nil {
		return r, nil
	}
	return r, fmt.Errorf("備份屬於安裝位置 %s，不是目前使用的 %s。請從原位置執行，已搬移時先移回原位置", r.InstallDir, current)
}

// restore 把備份放回安裝位置並確認可執行，不刪除備份，可重複執行。
func restore(store *os.Root, saved string, r record) error {
	install, err := os.OpenRoot(r.InstallDir)
	if err != nil {
		return err
	}
	defer install.Close()
	removeTemps(install, r)
	var changes []change
	for _, name := range r.Files {
		source := saved + "/files/" + name
		data, err := readIn(store, source)
		if err != nil {
			return err
		}
		info, err := store.Stat(source)
		if err != nil {
			return err
		}
		if current, err := readIn(install, name); err == nil && bytes.Equal(current, data) {
			continue
		}
		changes = append(changes, change{name, data, info.Mode().Perm()})
	}
	if err := applyChanges(install, r.Token, changes, r.Added); err != nil {
		return err
	}
	return checkRuns(filepath.Join(r.InstallDir, executableName(runtime.GOOS)), r.From)
}

type change struct {
	name string
	data []byte
	perm os.FileMode
}

// applyChanges 先寫好所有暫存檔，目錄不可寫或空間不足時不會留下新舊混雜的內容。
// 執行檔最後才替換，中斷時較可能仍是原本可用的版本。
func applyChanges(install *os.Root, token string, changes []change, remove []string) error {
	executable := executableName(runtime.GOOS)
	if i := slices.IndexFunc(changes, func(c change) bool { return c.name == executable }); i >= 0 {
		last := changes[i]
		changes = append(slices.Delete(changes, i, i+1), last)
	}
	for _, c := range changes {
		if err := writeNew(install, c.name, token, c.data, c.perm); err != nil {
			return err
		}
		defer install.Remove(newName(c.name, token))
	}
	for _, name := range remove {
		if err := removeFile(install, name); err != nil {
			return err
		}
	}
	for _, c := range changes {
		if err := commitNew(install, c.name, token); err != nil {
			return err
		}
	}
	return nil
}

// removeFile 刪除發行檔案，以及因此變空的資源目錄。
func removeFile(install *os.Root, name string) error {
	if err := install.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
		// 使用者可能以符號連結代替目錄，只移除真正的空目錄。
		if info, err := install.Lstat(parent); err != nil || !info.IsDir() || install.Remove(parent) != nil {
			break
		}
	}
	return nil
}

// replaceFile 先寫暫存檔再更名，中斷時保留原檔。
func replaceFile(root *os.Root, name string, data []byte, perm os.FileMode) error {
	token := rand.Text()
	if err := writeNew(root, name, token, data, perm); err != nil {
		return err
	}
	defer root.Remove(newName(name, token))
	return commitNew(root, name, token)
}

func newName(name, token string) string { return name + "." + token + ".munin-new" }
func oldName(name, token string) string { return name + "." + token + ".munin-old" }

// removeTemps 清除該次更新留下的暫存檔，只刪除帶有其隨機識別的檔名。
func removeTemps(install *os.Root, r record) {
	for _, name := range slices.Concat(r.Files, r.Added) {
		install.Remove(newName(name, r.Token))
		install.Remove(oldName(name, r.Token))
	}
}

// writeNew 建立暫存檔。檔名已存在時失敗，不覆寫，寫入失敗時只移除自己建立的檔案。
func writeNew(root *os.Root, name, token string, data []byte, perm os.FileMode) error {
	if err := root.MkdirAll(path.Dir(name), 0o755); err != nil {
		return err
	}
	file, err := root.OpenFile(newName(name, token), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = file.Write(data)
	if err := errors.Join(err, file.Chmod(perm), file.Sync(), file.Close()); err != nil {
		root.Remove(newName(name, token))
		return err
	}
	return nil
}

func commitNew(root *os.Root, name, token string) error {
	err := root.Rename(newName(name, token), name)
	if err == nil || runtime.GOOS != "windows" {
		return err
	}
	// Windows 不能覆寫執行中的檔案，但可以先把它改名。
	old := oldName(name, token)
	if root.Rename(name, old) != nil {
		return err
	}
	if err := root.Rename(newName(name, token), name); err != nil {
		return errors.Join(err, root.Rename(old, name))
	}
	root.Remove(old) // 仍在執行時會失敗，由下次更新的 removeTemps 清除
	return nil
}
