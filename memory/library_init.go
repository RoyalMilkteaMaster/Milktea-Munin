// Package memory 管理使用者的私人記憶庫。
// 檔案與條目格式見 docs/memory-format.md。
package memory

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"

	"milktea-munin/templates"
)

// privateRule 讓本機限定記憶不進私人 Git。
const privateRule = "/private/"

// InitOptions 指定初始化的位置。除了 DataRoot，路徑必須是絕對路徑。
type InitOptions struct {
	Home        string
	RuntimeRoot string
	DataRoot    string // 使用者指定的位置，保留收到的原值供檢查。空字串表示沿用已接入的位置或預設位置
	Confirmed   bool   // 使用者已確認 DataRoot 屬於本人並要使用該位置
}

// InitReport 只記錄實際完成或偵測到的狀態。
type InitReport struct {
	DataRoot  string
	Created   bool
	Added     []string
	Kept      []string
	Connected []string // 已接入的 AI 帳號
	Sync      string
	Gaps      []string

	Unwritable bool // 記憶庫不存在或無法寫入，新內容無法保存
	Exposed    bool // private/ 已被 Git 追蹤
}

// NeedsConfirmation 表示必須由使用者決定，且尚未變更任何資料。
type NeedsConfirmation struct{ Question string }

func (e *NeedsConfirmation) Error() string { return e.Question }

// Init 連接既有記憶庫或建立新的，只補缺少的根文件。
func Init(o InitOptions) (*InitReport, error) {
	root, exists, err := chooseDataRoot(o)
	if err != nil {
		return nil, err
	}
	// 先確認本機狀態可寫，避免建立了記憶庫卻無法記錄位置。
	for _, dir := range []string{o.RuntimeRoot, root} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	report := &InitReport{DataRoot: root, Created: !exists}
	if err := initLibrary(o.RuntimeRoot, root, report); err != nil {
		return nil, err
	}
	checkAccess(root, report)
	checkPlatforms(o.Home, o.RuntimeRoot, report)
	checkSync(root, report)
	return report, nil
}

// initLibrary 在 config.json 的鎖內補上根文件並接入，途中不會由其他 Munin 程序改接。
func initLibrary(runtimeRoot, root string, report *InitReport) error {
	unlock, err := lockConfig(runtimeRoot)
	if err != nil {
		return err
	}
	defer unlock()
	if err := refreshConfig(runtimeRoot); err != nil {
		return err
	}
	config, err := readConfig(runtimeRoot)
	if err != nil {
		return err
	}
	if err := addMissingFiles(root, report); err != nil {
		return err
	}
	if connected, err := libraryIn(runtimeRoot, config); err == nil && connected == root {
		return nil // 已接入同一個位置，沒有要改寫的設定
	}
	return connect(runtimeRoot, root)
}

// Inspect 檢查已接入的記憶庫與平台，不改動既有內容，只以暫存檔確認能否寫入。尚未接入時 DataRoot 為空字串。
func Inspect(home, runtimeRoot string) (*InitReport, error) {
	root, err := ConnectedDataRoot(runtimeRoot)
	if err != nil {
		return nil, err
	}
	return InspectAt(home, runtimeRoot, root)
}

// InspectAt 同 Inspect，但檢查指定的位置，供尚未改寫本機設定前使用。
func InspectAt(home, runtimeRoot, root string) (*InitReport, error) {
	report := &InitReport{DataRoot: root, Sync: "尚未接入記憶庫"}
	checkPlatforms(home, runtimeRoot, report)
	if root == "" {
		return report, nil
	}
	if exists, err := hasContent(root); err != nil || !exists {
		report.Unwritable, report.Sync = true, "無法確認"
		report.Gaps = append(report.Gaps, "記憶庫位置無法讀取或沒有內容，可能已移動或尚未掛載")
		return report, nil
	}
	checkAccess(root, report)
	checkSync(root, report)
	return report, nil
}

// chooseDataRoot 決定使用哪個位置，exists 表示該處已有資料。
// 只有本機設定的紀錄或使用者確認能證明歸屬，檔名與內容都不行。
func chooseDataRoot(o InitOptions) (root string, exists bool, err error) {
	if o.DataRoot != "" {
		if o.DataRoot, err = EnteredPath("", o.DataRoot, "它在指定的記憶庫位置中，請改用其他位置"); err != nil {
			return "", false, err
		}
	}
	connected, err := ConnectedDataRoot(o.RuntimeRoot)
	if err != nil {
		return "", false, err
	}
	standard := filepath.Join(o.Home, "agents-memory")
	switch {
	case o.DataRoot != "":
		root = o.DataRoot
	case connected != "":
		root = connected
	default:
		root = standard
	}
	if contains(root, o.RuntimeRoot) || contains(o.RuntimeRoot, root) {
		return "", false, fmt.Errorf("記憶庫 %s 與本機狀態目錄 %s 不可互相包含", root, o.RuntimeRoot)
	}
	exists, err = hasContent(root)
	if err != nil {
		return "", false, err
	}

	if connected != "" {
		connectedExists, err := hasContent(connected)
		if err != nil {
			return "", false, err
		}
		same := samePath(root, connected)
		switch {
		case same && exists:
			return connected, true, nil
		case connectedExists && !exists:
			return "", false, &NeedsConfirmation{fmt.Sprintf(
				"已接入記憶庫 %s，不另建第二份。要更換位置，請先將該目錄移到 %s 再重新執行。", connected, root)}
		case !o.Confirmed && !same && !exists:
			return "", false, &NeedsConfirmation{fmt.Sprintf(
				"先前接入的記憶庫 %s 不存在或沒有內容，%s 也沒有資料。要接回既有記憶庫，請核對路徑。確認後會在 %s 建立新的空白記憶庫。", connected, root, root)}
		case !o.Confirmed && same:
			return "", false, &NeedsConfirmation{fmt.Sprintf(
				"先前接入的記憶庫 %s 不存在或沒有內容。它是否已移動、尚未掛載，或要在原處重新建立？", connected)}
		case !o.Confirmed:
			return "", false, &NeedsConfirmation{fmt.Sprintf(
				"目前記錄的記憶庫是 %s。是否改用 %s？原位置的資料不會變更。", connected, root)}
		}
		return root, exists, nil
	}
	if o.Confirmed {
		return root, exists, nil
	}
	if exists {
		return "", false, &NeedsConfirmation{fmt.Sprintf(
			"%s 已有資料，但本機沒有接入紀錄。這是你本人的記憶庫嗎？確認後會保留既有內容，只補缺少的根文件。", root)}
	}
	if standardExists, err := hasContent(standard); err != nil {
		return "", false, err
	} else if standardExists {
		return "", false, &NeedsConfirmation{fmt.Sprintf(
			"%s 已有資料，可能是你既有的記憶庫。要連接它，還是確定在 %s 另外建立？", standard, root)}
	}
	return root, false, nil
}

func hasContent(dir string) (bool, error) {
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) { // Windows 讀取一般檔案的清單也會回報不存在，因此先確認
		return false, nil
	}
	entries, err := os.ReadDir(dir)
	return len(entries) > 0, err
}

func samePath(a, b string) bool {
	infoA, errA := os.Stat(a)
	infoB, errB := os.Stat(b)
	if errA == nil && errB == nil {
		return os.SameFile(infoA, infoB)
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

func contains(parent, child string) bool {
	rel, err := filepath.Rel(realPath(parent), realPath(child))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// realPath 解析符號連結，尚未建立的部分沿用原名稱。
func realPath(path string) string {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	if parent := filepath.Dir(path); parent != path {
		return filepath.Join(realPath(parent), filepath.Base(path))
	}
	return path
}

func addMissingFiles(root string, report *InitReport) error {
	// 先處理可能拒絕的 .gitignore，失敗時不留下只補了一半的記憶庫。
	if err := excludePrivate(root, report); err != nil {
		return err
	}
	files, err := templates.AgentsMemory.ReadDir("agents-memory")
	if err != nil {
		return err
	}
	for _, file := range files {
		content, err := templates.AgentsMemory.ReadFile("agents-memory/" + file.Name())
		if err != nil {
			return err
		}
		added, err := createIfMissing(filepath.Join(root, file.Name()), content)
		if err != nil {
			return err
		}
		if added {
			report.Added = append(report.Added, file.Name())
		} else {
			report.Kept = append(report.Kept, file.Name())
		}
	}
	return nil
}

// createIfMissing 不覆寫任何既有檔案。
func createIfMissing(path string, content []byte) (bool, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, fs.ErrExist) {
		info, err := os.Stat(path)
		if err != nil {
			return false, err
		}
		if !info.Mode().IsRegular() {
			return false, fmt.Errorf("%s 不是一般檔案，未變更", path)
		}
		existing, err := openRegular(path)
		if err != nil {
			return false, err
		}
		return false, existing.Close()
	}
	if err != nil {
		return false, err
	}
	_, err = file.Write(content)
	if err := errors.Join(err, file.Close()); err != nil {
		os.Remove(path) // 半份檔案會被下次執行當成既有內容
		return false, err
	}
	return true, nil
}

// excludePrivate 確保 .gitignore 最終排除 private/，保留既有規則。
func excludePrivate(root string, report *InitReport) error {
	path := filepath.Join(root, ".gitignore")
	if info, err := os.Lstat(path); err == nil && info.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("%s 是符號連結，Git 不會採用，補寫規則還會改到庫外檔案。請改成一般檔案", path)
	}
	added, err := createIfMissing(path, []byte("# 本機限定記憶不進 Git\n"+privateRule+"\n"))
	if err != nil {
		return err
	}
	if added {
		report.Added = append(report.Added, ".gitignore")
		return nil
	}
	data, err := readRegular(path)
	if err != nil {
		return err
	}
	// 後面的規則優先，排除之後若還有反向規則，就在末尾重新排除。
	excluded := false
	for line := range strings.Lines(string(data)) {
		switch rule := strings.TrimRight(line, " \r\n"); {
		case slices.Contains([]string{"private", "private/", "/private", privateRule}, rule):
			excluded = true
		case strings.HasPrefix(rule, "!"):
			excluded = false
		}
	}
	if excluded {
		report.Kept = append(report.Kept, ".gitignore")
		return nil
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY|syscall.O_NONBLOCK, 0) // 檢查之後才被換成具名管道時也不等待
	if err != nil {
		return err
	}
	_, err = file.WriteString("\n" + privateRule + "\n")
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	report.Added = append(report.Added, ".gitignore 的 "+privateRule+" 規則")
	return nil
}

func checkAccess(root string, report *InitReport) {
	probe, err := os.CreateTemp(root, ".munin-write-check-*")
	if err != nil {
		report.Unwritable = true
		report.Gaps = append(report.Gaps, "記憶庫目前無法寫入，只能讀取")
	} else {
		probe.Close()
		os.Remove(probe.Name())
	}
	info, err := os.Stat(root)
	if err == nil && runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		report.Gaps = append(report.Gaps, fmt.Sprintf("記憶庫目錄權限為 %04o，這台電腦的其他帳號可能可以存取", info.Mode().Perm()))
	}
}
