package release_test

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// 可控的版本來源：發行包內建的網址固定指向 server，各測試自行切換提供的內容。
var (
	server   *httptest.Server
	handler  atomic.Pointer[http.Handler]
	requests atomic.Int64
	buildDir string
)

func serve(h http.Handler) {
	handler.Store(&h)
	requests.Store(0)
}

func skillText(version string) string {
	return "---\nname: munin-memory-init\ndescription: 合成\n---\n\n合成 Skill " + version + "\n"
}

// published 回傳指定版本的真實發行目錄，同一版本只建置一次。各版的 Skill 內容不同。
func published(t *testing.T, version string) string {
	t.Helper()
	dist := filepath.Join(buildDir, version)
	if _, err := os.Stat(dist); err == nil {
		return dist
	}
	root := checkout(t)
	write(t, filepath.Join(root, skillFile), skillText(version))
	entry := filepath.Join(root, "ai-platforms", "codex", "entry.md")
	write(t, entry, read(t, entry)+"入口外殼 "+version+"\n")
	return build(t, root, buildDir, version, server.URL)
}

// fakeRelease 以腳本代替執行檔，製造能通過下載檢查但套用後失效的版本。
func fakeRelease(t *testing.T, version, script string, extra map[string]string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("以 shell 腳本模擬損壞的新版")
	}
	dist := t.TempDir()
	files := map[string]string{exeName: "#!/bin/sh\n" + script, skillFile: skillText(version)}
	for name, content := range extra {
		if files[name] = content; content == "" {
			delete(files, name)
		}
	}
	asset := filepath.Join(dist, assetName(version))
	writeZip(t, asset, files)
	write(t, filepath.Join(dist, "SHA256SUMS"), fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte(read(t, asset))), assetName(version)))
	return dist
}

type user struct {
	t                  *testing.T
	home, install, exe string
	private            map[string]string
}

// installed 建立已安裝指定版本、且有私人資料與設定的使用者。
func installed(t *testing.T, version, updateSettings string) *user {
	t.Helper()
	home := t.TempDir()
	u := &user{t: t, home: home, install: filepath.Join(home, "apps", "munin")}
	u.exe = filepath.Join(u.install, exeName)
	for name, content := range readZip(t, filepath.Join(published(t, version), assetName(version))) {
		write(t, filepath.Join(u.install, name), content)
	}
	if err := os.Chmod(u.exe, 0o755); err != nil {
		t.Fatal(err)
	}
	// 使用者放在同一目錄的檔案，包含名稱近似暫存檔者，任何情況都不得改動。
	for _, name := range []string{"my-own-file.txt", exeName + ".munin-new", exeName + ".old", skillFile + ".munin-new", skillFile + ".old"} {
		write(t, filepath.Join(u.install, name), "使用者的 "+name+"\n")
	}
	execute(t, u.exe, home, 0, "memory-init")
	write(t, filepath.Join(home, "agents-memory", "private", "note.md"), marker)
	if err := os.Chmod(filepath.Join(home, "agents-memory", "private", "note.md"), 0o600); err != nil {
		t.Fatal(err)
	}
	if updateSettings != "" {
		config := filepath.Join(home, ".munin", "config.json")
		write(t, config, strings.Replace(read(t, config), "{", `{"access":{"synthetic":"deny"},"update":`+updateSettings+",", 1))
	}
	u.private = u.privateData()
	return u
}

// leftover 是 Windows 更新時仍在執行而不能刪除的舊執行檔，由下次更新清除。
var leftover = regexp.MustCompile(`^apps/munin/munin\.exe\.[A-Z2-7]{26}\.munin-old$`)

// privateData 是更新不得改動的部分：安裝目錄中的發行檔案與 .munin/update/ 以外的一切。
func (u *user) privateData() map[string]string {
	files := snapshot(u.t, u.home)
	for name := range files {
		if strings.HasPrefix(name, ".munin/update/") || strings.HasPrefix(name, "apps/munin/skills/new-skill/") ||
			name == "apps/munin/"+skillFile || name == "apps/munin/"+exeName || leftover.MatchString(name) {
			delete(files, name)
		}
	}
	return files
}

func (u *user) munin(wantCode int, args ...string) string {
	u.t.Helper()
	return execute(u.t, u.exe, u.home, wantCode, args...)
}

// rescue 改用備份中的執行檔。
func (u *user) rescue(wantCode int, backup string, args ...string) string {
	u.t.Helper()
	return execute(u.t, backup, u.home, wantCode, args...)
}

// wantVersion 確認可執行的版本、對應資源與私人資料。
func (u *user) wantVersion(version string) {
	u.t.Helper()
	if got := strings.TrimSpace(u.munin(0, "version")); got != version {
		u.t.Errorf("執行檔版本 %s，預期 %s", got, version)
	}
	if got := read(u.t, filepath.Join(u.install, skillFile)); got != skillText(version) {
		u.t.Errorf("Skill 內容為 %q，預期 %s", got, version)
	}
	now := u.privateData()
	if len(now) != len(u.private) {
		u.t.Errorf("更新增減了私人資料或設定：前 %d 個檔案，後 %d 個", len(u.private), len(now))
	}
	for name, content := range u.private {
		if now[name] != content {
			u.t.Errorf("更新改動了 %s", name)
		}
	}
}

func (u *user) statePath() string { return filepath.Join(u.home, ".munin", "update", "state.json") }

func (u *user) wantResult(want string) {
	u.t.Helper()
	var state struct{ Result, Current string }
	if err := json.Unmarshal([]byte(read(u.t, u.statePath())), &state); err != nil {
		u.t.Fatal(err)
	}
	if state.Result != want {
		u.t.Errorf("記錄的結果為 %q，預期 %q", state.Result, want)
	}
	// 記錄的版本必須是安裝位置實際可執行的版本，無法執行時留空。
	cmd := exec.Command(u.exe, "version")
	cmd.Env = isolated(u.home)
	out, err := cmd.Output()
	if actual := strings.TrimSpace(string(out)); (err == nil && state.Current != actual) || (err != nil && state.Current != "") {
		u.t.Errorf("記錄的版本為 %q，實際為 %q（%v）", state.Current, actual, err)
	}
}

func (u *user) aDayLater() { u.t.Helper(); u.later(25 * time.Hour) }

// later 讓上次檢查時間往前移，等同經過一段時間。
func (u *user) later(elapsed time.Duration) {
	u.t.Helper()
	var state map[string]any
	if err := json.Unmarshal([]byte(read(u.t, u.statePath())), &state); err != nil {
		u.t.Fatal(err)
	}
	state["checked_at"] = time.Now().Add(-elapsed)
	data, _ := json.Marshal(state)
	write(u.t, u.statePath(), string(data))
}

func TestDefaultChecksAutomaticallyAndUpdatesOnlyAfterConfirmation(t *testing.T) {
	u := installed(t, "v1.0.0", "")
	serve(http.FileServer(http.Dir(published(t, "v1.0.0"))))
	if out := u.munin(0, "update", "--auto"); out != "" {
		t.Errorf("已是最新版本仍輸出：%s", out)
	}
	u.wantResult("current")

	serve(http.FileServer(http.Dir(published(t, "v1.0.1"))))
	if out := u.munin(0, "update", "--auto"); out != "" || requests.Load() != 0 {
		t.Errorf("一天內重複檢查：%d 次請求 %s", requests.Load(), out)
	}
	u.aDayLater()
	wantContains(t, u.munin(3, "update", "--auto"), "v1.0.1", "v1.0.0", "尚未變更", "--confirm v1.0.1")
	u.wantResult("available")
	u.wantVersion("v1.0.0")

	// 確認的版本與目前提供的不同時重新詢問。
	wantContains(t, u.munin(3, "update", "--confirm", "v1.0.9"), "--confirm v1.0.1")
	u.wantVersion("v1.0.0")

	wantContains(t, u.munin(0, "update", "--confirm", "v1.0.1"), "v1.0.0", "v1.0.1", "--rollback")
	u.wantResult("updated")
	u.wantVersion("v1.0.1")
	wantContains(t, u.munin(0, "update"), "已是最新版本")
}

func TestManualModeNeverChecksByItself(t *testing.T) {
	u := installed(t, "v1.0.0", `{"mode":"manual","source":"`+server.URL+`/other"}`)
	serve(http.StripPrefix("/other", http.FileServer(http.Dir(published(t, "v1.0.1")))))
	if out := u.munin(0, "update", "--auto"); out != "" || requests.Load() != 0 {
		t.Errorf("手動模式自行檢查：%d 次請求 %s", requests.Load(), out)
	}
	wantContains(t, u.munin(3, "update"), "v1.0.1")
	u.wantVersion("v1.0.0")
	u.munin(0, "update", "--confirm", "v1.0.1")
	u.wantVersion("v1.0.1")
}

func TestAutomaticUpdateOnlyWithinCondition(t *testing.T) {
	for _, test := range []struct {
		settings, latest string
		applied          bool
	}{
		{`{"mode":"auto"}`, "v1.0.1", true}, // 預設條件只含修正版
		{`{"mode":"auto"}`, "v1.1.0", false},
		{`{"mode":"auto","auto_allow":"minor"}`, "v1.1.0", true},
		{`{"mode":"auto","auto_allow":"minor"}`, "v2.0.0", false},
	} {
		u := installed(t, "v1.0.0", test.settings)
		serve(http.FileServer(http.Dir(published(t, test.latest))))
		if test.applied {
			wantContains(t, u.munin(0, "update", "--auto"), "已更新", test.latest)
			u.wantVersion(test.latest)
		} else {
			wantContains(t, u.munin(3, "update", "--auto"), "尚未變更", test.latest)
			u.wantVersion("v1.0.0")
		}
	}

	// 使用者回復過的版本不再自動套用。
	u := installed(t, "v1.0.0", `{"mode":"auto"}`)
	serve(http.FileServer(http.Dir(published(t, "v1.0.1"))))
	u.munin(0, "update", "--auto")
	wantContains(t, u.munin(0, "update", "--rollback"), "已回復", "v1.0.0")
	u.wantResult("rolled_back")
	u.wantVersion("v1.0.0")
	wantContains(t, u.munin(1, "update", "--rollback"), "沒有保留的上一版")
	u.aDayLater()
	u.munin(3, "update", "--auto")
	u.wantVersion("v1.0.0")

	// 無效設定不得當成允許更新。
	for _, settings := range []string{`{"mode":"always"}`, `{"mode":"auto","auto_allow":"any"}`, `{"source":"http://example.invalid"}`} {
		u := installed(t, "v1.0.0", settings)
		serve(http.FileServer(http.Dir(published(t, "v1.0.1"))))
		u.munin(1, "update", "--auto")
		u.wantVersion("v1.0.0")
	}
}

func TestDownloadFailuresLeaveInstalledVersion(t *testing.T) {
	good := published(t, "v1.0.1")
	sums, asset := read(t, filepath.Join(good, "SHA256SUMS")), read(t, filepath.Join(good, assetName("v1.0.1")))
	source := func(sums, asset string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/SHA256SUMS") {
				fmt.Fprint(w, sums)
			} else if asset == "" {
				http.Error(w, "x", http.StatusBadGateway)
			} else {
				fmt.Fprint(w, asset)
			}
		})
	}
	wrongVersion := fakeRelease(t, "v1.0.1", "echo v9.9.9\n", nil)
	outside := fakeRelease(t, "v1.0.1", "echo v1.0.1\n", map[string]string{"../../.munin/config.json": "{}"})
	settings := fakeRelease(t, "v1.0.1", "echo v1.0.1\n", map[string]string{"config.json": "{}"})
	for name, test := range map[string]struct {
		handler http.Handler
		result  string
	}{
		"來源異常":     {http.NotFoundHandler(), "check_failed"},
		"沒有此平台":    {source(strings.ReplaceAll(sums, runtime.GOOS, "plan9"), asset), "check_failed"},
		"下載失敗":     {source(sums, ""), "download_failed"},
		"下載不完整":    {source(sums, asset[:len(asset)/2]), "download_failed"},
		"內容與校驗碼不符": {source(strings.Repeat("0", 64)+"  "+assetName("v1.0.1")+"\n", asset), "download_failed"},
		"新版無法使用":   {http.FileServer(http.Dir(wrongVersion)), "download_failed"},
		"路徑越界":     {http.FileServer(http.Dir(outside)), "download_failed"},
		"夾帶設定":     {http.FileServer(http.Dir(settings)), "download_failed"},
	} {
		t.Run(name, func(t *testing.T) {
			u := installed(t, "v1.0.0", "")
			serve(test.handler)
			out := u.munin(1, "update", "--confirm", "v1.0.1")
			wantContains(t, out, "未變更", "v1.0.0")
			if strings.Contains(out, "已更新") {
				t.Errorf("失敗卻回報成功：%s", out)
			}
			u.wantResult(test.result)
			u.wantVersion("v1.0.0")
		})
	}
}

// 新版在暫存區正常，放到安裝位置後失效。
const brokenAfterInstall = `case "$0" in */apps/munin/*) %s ;; esac
echo v1.0.1
`

func TestFailedInstallRestoresPreviousVersion(t *testing.T) {
	u := installed(t, "v1.0.0", `{"mode":"auto"}`)
	serve(http.FileServer(http.Dir(fakeRelease(t, "v1.0.1", fmt.Sprintf(brokenAfterInstall, "exit 7"),
		map[string]string{"skills/new-skill/SKILL.md": "新增\n"}))))
	wantContains(t, u.munin(1, "update", "--auto"), "更新失敗，已恢復 v1.0.0")
	u.wantResult("restored")
	u.wantVersion("v1.0.0")
	if _, err := os.Stat(filepath.Join(u.install, "skills", "new-skill")); err == nil {
		t.Error("恢復後仍留下新版才有的資源")
	}
	// 套用失敗過的版本不每天自動重試，改由使用者決定。
	u.aDayLater()
	u.munin(3, "update", "--auto")
	u.wantVersion("v1.0.0")
	serve(http.FileServer(http.Dir(published(t, "v1.0.1"))))
	u.munin(0, "update", "--confirm", "v1.0.1")
	u.wantVersion("v1.0.1")
}

func TestResourcesFollowTheVersion(t *testing.T) {
	u := installed(t, "v1.0.0", "")
	added := filepath.Join(u.install, "skills", "new-skill", "SKILL.md")
	serve(http.FileServer(http.Dir(fakeRelease(t, "v1.0.1", "echo v1.0.1\n",
		map[string]string{"skills/new-skill/SKILL.md": "新增\n", skillFile: ""}))))
	u.munin(0, "update", "--confirm", "v1.0.1")
	if _, err := os.Stat(filepath.Join(u.install, skillFile)); err == nil || read(t, added) != "新增\n" {
		t.Error("資源未隨新版增減")
	}
	// 新版無法使用時，保留的上版可以自行回復。
	previous := filepath.Join(u.home, ".munin", "update", "previous", "files", exeName)
	wantContains(t, u.rescue(1, previous, "update", "--confirm", "v1.0.1"), "未變更") // 備份本身不是安裝位置
	u.rescue(0, previous, "update", "--rollback")
	u.wantVersion("v1.0.0")
	if _, err := os.Stat(filepath.Dir(added)); err == nil {
		t.Error("回復後仍留下新版才有的資源")
	}
}

func TestUnwritableInstallKeepsVersion(t *testing.T) {
	u := installed(t, "v1.0.0", "")
	dir := filepath.Dir(filepath.Join(u.install, skillFile))
	readOnly(t, dir)
	serve(http.FileServer(http.Dir(published(t, "v1.0.1"))))
	wantContains(t, u.munin(1, "update", "--confirm", "v1.0.1"), "已恢復 v1.0.0")
	u.wantVersion("v1.0.0")
}

func readOnly(t *testing.T, dir string) {
	t.Helper()
	if os.Geteuid() <= 0 {
		t.Skip("目前帳號或系統不受目錄權限限制")
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
}

func TestFailedRestoreIsReportedAndRetried(t *testing.T) {
	u := installed(t, "v1.0.0", "")
	readOnly(t, t.TempDir())
	t.Cleanup(func() { os.Chmod(u.install, 0o755) })
	serve(http.FileServer(http.Dir(fakeRelease(t, "v1.0.1",
		fmt.Sprintf(brokenAfterInstall, `chmod 555 "${0%/*}"; exit 7`), nil))))
	backup := filepath.Join(u.home, ".munin", "update", "applying", "files", exeName)
	wantContains(t, u.munin(1, "update", "--confirm", "v1.0.1"), "未能恢復", backup+" update")
	u.wantResult("restore_failed")
	// 帶 --rollback 時仍先處理未完成的更新，提示須指向實際存在的備份。
	wantContains(t, u.rescue(1, backup, "update", "--rollback"), "未能恢復", backup+" update\n")

	// 安裝位置的執行檔已失效，排除原因後依提示用保留的上版恢復。
	os.Chmod(u.install, 0o755)
	wantContains(t, u.rescue(1, backup, "update"), "已恢復 v1.0.0")
	u.wantResult("restored")
	u.wantVersion("v1.0.0")
}

// 套用途中程序被強制結束，下次執行時恢復，不會卡在鎖定狀態。
func TestInterruptedUpdateIsRecovered(t *testing.T) {
	u := installed(t, "v1.0.0", `{"mode":"auto"}`)
	other := filepath.Join(u.home, "apps", "other")
	if err := os.CopyFS(other, os.DirFS(u.install)); err != nil {
		t.Fatal(err)
	}
	u.private = u.privateData()
	serve(http.FileServer(http.Dir(fakeRelease(t, "v1.0.1", fmt.Sprintf(brokenAfterInstall, "kill -9 $PPID"), nil))))
	u.munin(-1, "update", "--confirm", "v1.0.1")
	backup := filepath.Join(u.home, ".munin", "update", "applying", "files", exeName)
	// 寫入暫存檔時中斷會留下帶有本次識別的檔案，恢復時一併清除。
	var record struct{ Token string }
	if err := json.Unmarshal([]byte(read(t, filepath.Join(u.home, ".munin", "update", "applying", "record.json"))), &record); err != nil || record.Token == "" {
		t.Fatalf("備份沒有更新識別：%v", err)
	}
	write(t, u.exe+"."+record.Token+".munin-new", "寫到一半")
	// 另一份安裝不代為處理，也不當成自己的更新。
	wantContains(t, execute(t, filepath.Join(other, exeName), u.home, 1, "update"), "未變更", u.install)
	wantContains(t, u.rescue(1, backup, "update", "--auto"), "中斷", "已恢復 v1.0.0")
	u.wantResult("restored")
	u.wantVersion("v1.0.0")
	u.aDayLater()
	u.munin(3, "update", "--auto")
	u.wantVersion("v1.0.0")
}

func TestRefusesToOverwriteOutsideAnInstalledPackage(t *testing.T) {
	serve(http.FileServer(http.Dir(published(t, "v1.0.1"))))
	// 自行建置的版本沒有可比較的版本，也可能就在原始碼目錄中。
	home := t.TempDir()
	wantContains(t, execute(t, muninPath, home, 1, "update", "--confirm", "v1.0.1"), "不是發行版本")
	if out := execute(t, muninPath, home, 0, "update", "--auto"); out != "" || requests.Load() != 0 {
		t.Errorf("開發版自行檢查更新：%s", out)
	}
	if files := snapshot(t, home); len(files) != 0 {
		t.Errorf("開發版留下檔案：%v", files)
	}

	// 只有執行檔、沒有隨附資源時，不在該目錄建立或覆寫其他檔案。
	u := installed(t, "v1.0.0", "")
	if err := os.RemoveAll(filepath.Join(u.install, "skills")); err != nil {
		t.Fatal(err)
	}
	wantContains(t, u.munin(1, "update", "--confirm", "v1.0.1"), "不是完整的發行包", "未變更")
	if _, err := os.Stat(filepath.Join(u.install, "skills")); err == nil {
		t.Error("在非安裝目錄建立了資源")
	}
}

func TestConcurrentUpdateIsRefused(t *testing.T) {
	u := installed(t, "v1.0.0", "")
	files := http.FileServer(http.Dir(published(t, "v1.0.1")))
	arrived, release := make(chan struct{}), make(chan struct{})
	serve(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Load() == 1 {
			close(arrived)
			<-release
		}
		files.ServeHTTP(w, r)
	}))
	first := exec.Command(u.exe, "update", "--confirm", "v1.0.1")
	first.Env = isolated(u.home)
	if err := first.Start(); err != nil {
		t.Fatal(err)
	}
	<-arrived
	wantContains(t, u.munin(1, "update", "--confirm", "v1.0.1"), "正在進行")
	if out := u.munin(0, "update", "--auto"); out != "" {
		t.Errorf("自動檢查遇到進行中的更新應安靜結束：%s", out)
	}
	close(release)
	if err := first.Wait(); err != nil {
		t.Fatal(err)
	}
	u.wantVersion("v1.0.1")
}

func updated(t *testing.T) *user {
	t.Helper()
	u := installed(t, "v1.0.0", "")
	serve(http.FileServer(http.Dir(published(t, "v1.0.1"))))
	u.munin(0, "update", "--confirm", "v1.0.1")
	return u
}

// move 搬移安裝目錄。Windows 上剛執行過的程式可能暫時仍被占用，因此重試一段時間。
func move(t *testing.T, from, to string) {
	t.Helper()
	err := os.Rename(from, to)
	for i := 0; err != nil && runtime.GOOS == "windows" && i < 50; i++ {
		time.Sleep(100 * time.Millisecond)
		err = os.Rename(from, to)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func TestRollbackOnlyAffectsTheCurrentInstallation(t *testing.T) {
	u := updated(t)
	moved := filepath.Join(u.home, "apps", "moved")
	move(t, u.install, moved)
	previous := filepath.Join(u.home, ".munin", "update", "previous", "files", exeName)
	for _, exe := range []string{filepath.Join(moved, exeName), previous} {
		wantContains(t, execute(t, exe, u.home, 1, "update", "--rollback"), "未變更", u.install)
	}
	if got := strings.TrimSpace(execute(t, filepath.Join(moved, exeName), u.home, 0, "version")); got != "v1.0.1" {
		t.Errorf("搬移後的安裝被改為 %s", got)
	}
	if _, err := os.Stat(u.install); err == nil {
		t.Error("在舊位置重建了安裝")
	}
	// 備份仍保留，移回後可以回復。
	move(t, moved, u.install)
	u.munin(0, "update", "--rollback")
	u.wantVersion("v1.0.0")
}

func TestPartialRollbackChangesNothing(t *testing.T) {
	u := updated(t)
	dir := filepath.Dir(filepath.Join(u.install, skillFile))
	readOnly(t, dir)
	wantContains(t, u.munin(1, "update", "--rollback"), "未能恢復", "update --rollback\n")
	u.wantResult("restore_failed")
	u.wantVersion("v1.0.1")
	os.Chmod(dir, 0o755)
	u.munin(0, "update", "--rollback")
	u.wantResult("rolled_back")
	u.wantVersion("v1.0.0")
}

// 資源目錄是符號連結時，不得經由它讀寫安裝位置以外的檔案。
func TestLinkedResourceDirectoryIsNotFollowed(t *testing.T) {
	link := func(u *user) string {
		private := filepath.Join(u.home, "my-skills")
		if err := os.Rename(filepath.Join(u.install, "skills"), private); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(private, filepath.Join(u.install, "skills")); err != nil {
			t.Skip("無法建立符號連結：", err)
		}
		file := filepath.Join(private, strings.TrimPrefix(skillFile, "skills/"))
		write(t, file, marker)
		return file
	}
	u := installed(t, "v1.0.0", "")
	private := link(u)
	serve(http.FileServer(http.Dir(published(t, "v1.0.1"))))
	wantContains(t, u.munin(1, "update", "--confirm", "v1.0.1"), "未變更")
	u.wantResult("download_failed")
	if read(t, private) != marker {
		t.Error("更新改動了安裝位置以外的檔案")
	}

	u = updated(t)
	private = link(u)
	u.munin(1, "update", "--rollback")
	u.wantResult("restore_failed")
	if read(t, private) != marker {
		t.Error("回復改動了安裝位置以外的檔案")
	}
}

func TestFailedCheckIsRetriedSooner(t *testing.T) {
	u := installed(t, "v1.0.0", "")
	serve(http.NotFoundHandler())
	u.munin(1, "update", "--auto")
	serve(http.FileServer(http.Dir(published(t, "v1.0.1"))))
	if out := u.munin(0, "update", "--auto"); out != "" || requests.Load() != 0 {
		t.Errorf("失敗後立即重試：%s", out)
	}
	u.later(2 * time.Hour)
	u.munin(3, "update", "--auto")
	u.later(2 * time.Hour)
	if out := u.munin(0, "update", "--auto"); out != "" {
		t.Errorf("成功檢查後一天內重複檢查：%s", out)
	}
}

// 備份紀錄的識別缺少或無效時，不得用它推算檔名去清除或寫入。
func TestBackupWithoutValidTokenDeletesNothing(t *testing.T) {
	store := func(u *user, name string) string { return filepath.Join(u.home, ".munin", "update", name) }
	for reason, token := range map[string]any{
		"缺少":   nil,
		"空字串":  "",
		"可預測":  "backup",
		"長度不足": strings.Repeat("A", 25),
		"字元無效": strings.Repeat("a", 26),
		"含路徑":  "/../my",
	} {
		t.Run(reason, func(t *testing.T) {
			for action, run := range map[string]func(*user) string{
				"回復": func(u *user) string { u.munin(0, "update", "--rollback"); return "v1.0.0" },
				"中斷恢復": func(u *user) string {
					if err := os.Rename(store(u, "previous"), store(u, "applying")); err != nil {
						t.Fatal(err)
					}
					u.munin(1, "update")
					return "v1.0.0"
				},
				"再次更新": func(u *user) string {
					serve(http.FileServer(http.Dir(published(t, "v1.1.0"))))
					u.munin(0, "update", "--confirm", "v1.1.0")
					return "v1.1.0"
				},
			} {
				u := updated(t)
				path := filepath.Join(store(u, "previous"), "record.json")
				var record map[string]any
				if err := json.Unmarshal([]byte(read(t, path)), &record); err != nil {
					t.Fatal(err)
				}
				record["token"] = token
				if token == nil {
					delete(record, "token")
					token = ""
				}
				data, _ := json.Marshal(record)
				write(t, path, string(data))
				for _, name := range []string{exeName, skillFile} {
					for _, suffix := range []string{".munin-new", ".munin-old"} {
						// 含路徑的識別會指向 my.munin-new 這類同層檔案。
						target := filepath.Join(u.install, filepath.FromSlash(name+"."+token.(string)+suffix))
						write(t, target, "使用者的檔案\n")
					}
				}
				u.private = u.privateData()
				version := run(u)
				u.wantVersion(version)
				if t.Failed() {
					t.Fatalf("%s時改動了使用者檔案", action)
				}
			}
		})
	}
}

// 平台安裝把發行包複製到固定位置，之後由該位置更新，入口指向的流程隨之更新。
func TestPlatformInstallCanUpdateAndIsNotDowngraded(t *testing.T) {
	home, download := t.TempDir(), filepath.Join(t.TempDir(), "download")
	for name, content := range readZip(t, filepath.Join(published(t, "v1.0.0"), assetName("v1.0.0"))) {
		write(t, filepath.Join(download, name), content)
	}
	if err := os.Chmod(filepath.Join(download, exeName), 0o755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && !strings.Contains(read(t, filepath.Join(download, exeName)), trap.SystemSkills) {
		t.Fatal("執行檔會搜尋這台電腦的系統 Skills，沒有使用 hosttrap 的替身")
	}
	write(t, filepath.Join(home, ".codex", "config.toml"), "")
	execute(t, filepath.Join(download, exeName), home, 0, "codex-install")

	app := filepath.Join(home, ".munin", "app")
	// 同版本重裝可以補回遺失的檔案。
	if err := os.Remove(filepath.Join(app, skillFile)); err != nil {
		t.Fatal(err)
	}
	execute(t, filepath.Join(download, exeName), home, 0, "codex-install")
	serve(http.FileServer(http.Dir(published(t, "v1.0.1"))))
	execute(t, filepath.Join(app, exeName), home, 0, "update", "--confirm", "v1.0.1")
	wantNew := func() {
		t.Helper()
		if got := strings.TrimSpace(execute(t, filepath.Join(app, exeName), home, 0, "version")); got != "v1.0.1" {
			t.Errorf("安裝的版本 %s", got)
		}
		if got := read(t, filepath.Join(app, skillFile)); got != skillText("v1.0.1") {
			t.Errorf("流程內容 %q", got)
		}
	}
	wantNew()
	// 舊下載檔保留新版程式，入口也由新版產生，不混用兩個版本。
	execute(t, filepath.Join(download, exeName), home, 0, "codex-install")
	wantNew()
	wantContains(t, read(t, filepath.Join(home, ".codex", skillFile)), "入口外殼 v1.0.1")

	other := t.TempDir()
	write(t, filepath.Join(other, ".codex", "config.toml"), "")
	if err := os.Remove(filepath.Join(download, skillFile)); err != nil {
		t.Fatal(err)
	}
	wantContains(t, execute(t, filepath.Join(download, exeName), other, 1, "codex-install"), "缺少 "+skillFile)
}
