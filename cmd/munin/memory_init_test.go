package main

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

var rootFiles = []string{".gitignore", "MEMORY.md", "PREFERENCES.md", "RULES.md", "USER.md"}

// newUser 建立一個與真實環境隔離的使用者環境並切換過去。
func newUser(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	// 有些識別由路徑計算，重播時須使用失敗當時的家目錄。已存在時不使用，不會動到既有內容。
	if replay := os.Getenv("MUNIN_TEST_HOME"); replay != "" {
		if _, err := os.Lstat(replay); os.IsNotExist(err) && os.MkdirAll(replay, 0o700) == nil {
			t.Cleanup(func() { os.RemoveAll(replay) })
			home = replay
		}
	}
	useHome(t, home)
	return home
}

func useHome(t *testing.T, home string) {
	t.Helper()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, name := range []string{"MUNIN_RUNTIME_ROOT", "CODEX_HOME", "CLAUDE_CONFIG_DIR", "CLAUDECODE", "CODEX_THREAD_ID"} {
		t.Setenv(name, "")
	}
}

func memoryInit(t *testing.T, wantCode int, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	if code := run(append([]string{"memory-init"}, args...), &out, &out); code != wantCode {
		t.Fatalf("結束碼 %d，預期 %d\n%s", code, wantCode, out.String())
	}
	return out.String()
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// snapshot 回傳目錄下所有檔案的相對路徑與內容，空目錄以結尾斜線表示。
func snapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == root {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			files[rel+"/"] = ""
			return nil
		}
		if info, err := os.Stat(path); err == nil && info.IsDir() { // 連到目錄的連結
			files[rel], err = os.Readlink(path)
			return err
		}
		if runtime.GOOS == "windows" && strings.HasSuffix(rel, ".lock") { // 持有時其他程式不能開啟，內容一律是空的
			files[rel] = ""
			return nil
		}
		data, err := os.ReadFile(path)
		files[rel] = string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func names(files map[string]string) []string {
	list := []string{}
	for name := range files {
		list = append(list, name)
	}
	slices.Sort(list)
	return list
}

// slashed 統一路徑的寫法。Windows 的輸出使用反斜線，在 JSON 中再跳脫一次。
func slashed(text string) string {
	if runtime.GOOS != "windows" {
		return text
	}
	return strings.NewReplacer(`\\`, "/", `\`, "/").Replace(text)
}

func wantContains(t *testing.T, out string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(slashed(out), slashed(part)) {
			t.Errorf("輸出缺少 %q：\n%s", part, out)
		}
	}
}

func wantSame(t *testing.T, before, after map[string]string) {
	t.Helper()
	if !slices.Equal(names(before), names(after)) {
		t.Fatalf("檔案清單改變：\n前 %v\n後 %v", names(before), names(after))
	}
	for name := range before {
		if before[name] != after[name] {
			t.Errorf("%s 內容改變：\n前 %q\n後 %q", name, before[name], after[name])
		}
	}
}

func TestCleanUsersGetSeparateLibraries(t *testing.T) {
	alice := newUser(t)
	out := memoryInit(t, exitOK)
	wantContains(t, out, "已建立", filepath.Join(alice, "agents-memory"), "已接入 AI：無", "未跨設備同步", "未啟用 Keeper")

	library := snapshot(t, filepath.Join(alice, "agents-memory"))
	if got := names(library); !slices.Equal(got, rootFiles) {
		t.Fatalf("只應建立根文件，實際為 %v", got)
	}
	for name, content := range library {
		if strings.Contains(content, alice) {
			t.Errorf("%s 含本機路徑", name)
		}
	}
	// 只啟用 Memory 時，家目錄只多出記憶庫與本機設定。
	entries, _ := os.ReadDir(alice)
	if len(entries) != 2 {
		t.Errorf("家目錄出現預期外的項目：%v", entries)
	}
	if got := names(snapshot(t, filepath.Join(alice, ".munin"))); !slices.Equal(got, []string{"config.json", "config.json.lock"}) {
		t.Errorf("本機狀態應只有設定檔，實際為 %v", got)
	}

	write(t, filepath.Join(alice, "agents-memory", "USER.md"), "合成使用者甲的資料\n")
	aliceBefore := snapshot(t, alice)

	bob := newUser(t)
	out = memoryInit(t, exitOK)
	if strings.Contains(out, alice) {
		t.Errorf("乙的報告出現甲的路徑：\n%s", out)
	}
	wantSame(t, library, snapshot(t, filepath.Join(bob, "agents-memory")))
	wantSame(t, aliceBefore, snapshot(t, alice))
}

// 已有記憶、指令和偏好的環境：確認歸屬前不變更，確認後只補缺項，重跑無變化。
func TestExistingLibraryIsConfirmedThenOnlyCompleted(t *testing.T) {
	home := newUser(t)
	library := filepath.Join(home, "agents-memory")
	write(t, filepath.Join(library, "MEMORY.md"), "# 我的索引\r\n自訂內容")
	write(t, filepath.Join(library, "PREFERENCES.md"), "")
	write(t, filepath.Join(library, "lessons", "red", "合成教訓.md"), "不得覆寫\n")
	write(t, filepath.Join(library, ".gitignore"), "*.tmp")
	write(t, filepath.Join(home, ".codex", "AGENTS.md"), "既有 Codex 指令\n")
	write(t, filepath.Join(home, ".claude", "CLAUDE.md"), "既有 Claude 指令\n")
	before := snapshot(t, home)

	out := memoryInit(t, exitNeedsConfirm)
	wantContains(t, out, "尚未變更任何資料", library)
	wantSame(t, before, snapshot(t, home))

	out = memoryInit(t, exitOK, "--data-root", library, "--confirm")
	wantContains(t, out, "已連接既有記憶庫", "RULES.md、USER.md", "保留：MEMORY.md、PREFERENCES.md",
		"Codex（"+filepath.Join(home, ".codex")+"）：已偵測到，尚未接入", "已接入 AI：無")
	after := snapshot(t, home)
	for name, content := range before {
		if name == "agents-memory/.gitignore" {
			content += "\n/private/\n"
		}
		if after[name] != content {
			t.Errorf("%s 被改寫為 %q", name, after[name])
		}
	}
	for name := range after {
		_, existed := before[name]
		if !existed && !slices.Contains([]string{"agents-memory/RULES.md", "agents-memory/USER.md", ".munin/", ".munin/config.json", ".munin/config.json.lock"}, name) {
			t.Errorf("建立了預期外的 %s", name)
		}
	}

	out = memoryInit(t, exitOK)
	wantContains(t, out, "已連接既有記憶庫："+library, "新增：無")
	wantSame(t, after, snapshot(t, home))
}

func TestNoSecondLibrary(t *testing.T) {
	home := newUser(t)
	other := filepath.Join(home, "other")
	memoryInit(t, exitOK)
	before := snapshot(t, home)

	// 已接入時，即使確認也不另建空白記憶庫。
	wantContains(t, memoryInit(t, exitNeedsConfirm, "--data-root", other), "不另建第二份")
	wantContains(t, memoryInit(t, exitNeedsConfirm, "--data-root", other, "--confirm"), "不另建第二份")
	wantSame(t, before, snapshot(t, home))

	// 移動後不在原處重建，由使用者指出新位置。
	library := filepath.Join(home, "agents-memory")
	if err := os.Rename(library, other); err != nil {
		t.Fatal(err)
	}
	moved := snapshot(t, home)
	wantContains(t, memoryInit(t, exitNeedsConfirm), library, "不存在或沒有內容")
	wantContains(t, memoryInit(t, exitNeedsConfirm, "--data-root", other), "是否改用")
	wantSame(t, moved, snapshot(t, home))
	memoryInit(t, exitOK, "--data-root", other, "--confirm")
	wantContains(t, memoryInit(t, exitOK), "已連接既有記憶庫："+other, "新增：無")
	if _, err := os.Stat(library); err == nil {
		t.Error("在原位置重建了記憶庫")
	}

	// 尚未接入時，預設位置的既有資料會先提出。
	home = newUser(t)
	write(t, filepath.Join(home, "agents-memory", "MEMORY.md"), "既有\n")
	wantContains(t, memoryInit(t, exitNeedsConfirm, "--data-root", filepath.Join(home, "new")), filepath.Join(home, "agents-memory"))
}

func TestRuntimeRootOverrideAndSharedConfig(t *testing.T) {
	home := newUser(t)
	runtimeRoot, library := filepath.Join(t.TempDir(), "runtime"), filepath.Join(t.TempDir(), "library")
	t.Setenv("MUNIN_RUNTIME_ROOT", runtimeRoot)
	config := filepath.Join(runtimeRoot, "config.json")
	write(t, config, `{"other_module": {"n": 12345678901234567890}}`)
	memoryInit(t, exitOK, "--data-root", library)
	if data, _ := os.ReadFile(config); !strings.Contains(string(data), "12345678901234567890") {
		t.Errorf("其他模組的設定遺失：%s", data)
	}
	if entries, _ := os.ReadDir(home); len(entries) != 0 {
		t.Errorf("家目錄不應有變更：%v", entries)
	}
	wantContains(t, memoryInit(t, exitOK), "已連接既有記憶庫："+library)

	write(t, config, "{壞掉")
	before := snapshot(t, runtimeRoot)
	wantContains(t, memoryInit(t, exitFailed), "無法解析")
	wantSame(t, before, snapshot(t, runtimeRoot))
}

func TestRejectsUnsafeOrIncompleteRequests(t *testing.T) {
	home := newUser(t)
	write(t, filepath.Join(home, "file"), "一般檔案\n")
	before := snapshot(t, home)
	memoryInit(t, exitFailed, "--data-root", filepath.Join(home, ".munin", "memory"))
	memoryInit(t, exitFailed, "--data-root", home, "--confirm")
	memoryInit(t, exitFailed, "--data-root", filepath.Join(home, "file"), "--confirm")
	memoryInit(t, exitUsage, "--data-root", "~/agents-memory")
	memoryInit(t, exitUsage, "--confirm")
	wantSame(t, before, snapshot(t, home))
}

func TestReportsDetectedPlatformsPerAccount(t *testing.T) {
	home := newUser(t)
	second := filepath.Join(t.TempDir(), "second-account")
	t.Setenv("CLAUDE_CONFIG_DIR", second)
	write(t, filepath.Join(home, ".claude", "CLAUDE.md"), "既有指令\n")
	write(t, filepath.Join(second, "CLAUDE.md"), "既有指令\n<!-- munin:begin -->\n<!-- munin:end -->\n")
	write(t, filepath.Join(home, ".munin", "config.json"), fmt.Sprintf(`{"connected_accounts":{%q:"claude/second"}}`, second))
	out := memoryInit(t, exitOK)
	wantContains(t, out, "已接入 AI：Claude Code（"+second+"）\n", "未在此驗證",
		"Claude Code（"+filepath.Join(home, ".claude")+"）：已偵測到，尚未接入", "Codex：未偵測到")
}

// 從終端機查看時沒有平台的環境變數，已登記的其他設定目錄仍要列出，指引區段被其他工具移除時也要看得出來。
func TestReportsEveryRegisteredAccount(t *testing.T) {
	home := newUser(t)
	mark := "<!-- munin:begin -->\n<!-- munin:end -->\n"
	used, reset, gone := filepath.Join(home, "used"), filepath.Join(home, "reset"), filepath.Join(home, "gone")
	write(t, filepath.Join(home, ".claude", "CLAUDE.md"), mark)
	write(t, filepath.Join(used, "CLAUDE.md"), mark)
	write(t, filepath.Join(reset, "CLAUDE.md"), "@~/.claude/CLAUDE.md\n")
	write(t, filepath.Join(home, ".munin", "config.json"), fmt.Sprintf(`{"connected_accounts":{%q:"claude/a",%q:"claude/b",%q:"claude/c",%q:"claude/d"}}`,
		filepath.Join(home, ".claude"), used, reset, gone))
	for _, custom := range []string{"", used} {
		t.Setenv("CLAUDE_CONFIG_DIR", custom)
		out := memoryInit(t, exitOK)
		wantContains(t, out, "已接入 AI：Claude Code（"+filepath.Join(home, ".claude")+"）、Claude Code（"+used+"）\n",
			"Claude Code（"+reset+"）：曾接入，但全域指引已沒有 Munin 區段，目前視為未接入", "Codex：未偵測到")
		if strings.Contains(out, gone) {
			t.Errorf("列出了不存在的目錄：\n%s", out)
		}
	}
}

func TestReportsActualSyncState(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("需要 git")
	}
	home := newUser(t)
	library := filepath.Join(home, "agents-memory")
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = library
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v：%v\n%s", args, err, out)
		}
	}
	wantContains(t, memoryInit(t, exitOK), "同步狀態：純本機", "尚未使用 Git")

	git("init", "-q")
	wantContains(t, memoryInit(t, exitOK), "未設定遠端，未跨設備同步")

	write(t, filepath.Join(library, "private", "合成 內容.md"), "本機限定\n")
	git("add", ".")
	if out := memoryInit(t, exitOK); strings.Contains(out, "追蹤") {
		t.Errorf("private/ 應由 .gitignore 排除：\n%s", out)
	}
	git("add", "-f", "private")
	git("remote", "add", "origin", "https://user:synthetic-token@example.invalid/repo.git")
	out := memoryInit(t, exitOK)
	wantContains(t, out, "已設定遠端 origin，本次未執行同步", "private/ 已有 1 個檔案被 Git 儲存庫 "+library+" 追蹤")
	if strings.Contains(out, "synthetic-token") {
		t.Errorf("報告洩露遠端憑證：\n%s", out)
	}

	t.Setenv("PATH", "")
	wantContains(t, memoryInit(t, exitOK), "同步狀態：無法確認")
	newUser(t)
	wantContains(t, memoryInit(t, exitOK), "找不到 Git")
}

func TestStorageFailureIsNotReportedAsSuccess(t *testing.T) {
	home := newUser(t)
	library := filepath.Join(home, "agents-memory")
	write(t, filepath.Join(library, "MEMORY.md"), "既有\n")
	if err := os.Chmod(library, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(library, 0o700) })
	if f, err := os.Create(filepath.Join(library, "probe")); err == nil {
		f.Close()
		t.Skip("目前帳號不受目錄權限限制")
	}
	before := snapshot(t, library)
	out := memoryInit(t, exitFailed, "--data-root", library, "--confirm")
	if strings.Contains(out, "已連接") {
		t.Errorf("儲存失敗卻回報成功：\n%s", out)
	}
	wantSame(t, before, snapshot(t, library))
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("需要 git")
	}
	// 背景維護在命令返回後仍會增刪 .git 的檔案，測試接著複製儲存庫時會失敗。
	cmd := exec.Command("git", append([]string{"-c", "maintenance.auto=false", "-c", "core.autocrlf=false", "-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid", "-c", "init.defaultBranch=main"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v：%v\n%s", args, err, out)
	}
	return string(out)
}

func TestGitignoreLinkNeverChangesOutsideFile(t *testing.T) {
	home := newUser(t)
	library, outside := filepath.Join(home, "agents-memory"), filepath.Join(home, "instructions")
	write(t, outside, "既有指令\n")
	write(t, filepath.Join(library, "MEMORY.md"), "既有\n")
	if err := os.Symlink(outside, filepath.Join(library, ".gitignore")); err != nil {
		t.Skip("無法建立符號連結：", err)
	}
	before := snapshot(t, library)
	wantContains(t, memoryInit(t, exitFailed, "--data-root", library, "--confirm"), ".gitignore", "符號連結")
	wantSame(t, before, snapshot(t, library))
	if data, _ := os.ReadFile(outside); string(data) != "既有指令\n" {
		t.Errorf("庫外檔案被修改：%q", data)
	}
}

// 以 Git 實際暫存結果確認，不論既有規則如何，private/ 都不會被加入。
func TestPrivateStaysOutOfGitWhateverTheExistingRules(t *testing.T) {
	for _, rules := range []string{
		"", "/private/\n!/private/\n", "private\r\n!private\r\n", "/private/\n!*\n", " /private/\n", "!private/", "/private/\n*.tmp\n",
	} {
		t.Run(rules, func(t *testing.T) {
			library := filepath.Join(newUser(t), "agents-memory")
			write(t, filepath.Join(library, ".gitignore"), rules)
			write(t, filepath.Join(library, "private", "local.md"), "本機限定\n")
			gitIn(t, library, "init", "-q")
			memoryInit(t, exitOK, "--data-root", library, "--confirm")
			gitIn(t, library, "add", ".")
			if tracked := gitIn(t, library, "ls-files", "--", "private"); tracked != "" {
				t.Errorf("private/ 進入 Git：%s", tracked)
			}
			before := snapshot(t, library)
			wantContains(t, memoryInit(t, exitOK), "新增：無")
			wantSame(t, before, snapshot(t, library))
		})
	}
}

func TestRelativeLocationsAreRejected(t *testing.T) {
	home := newUser(t)
	project := filepath.Join(home, "project")
	write(t, filepath.Join(project, "README"), "既有專案\n")
	t.Chdir(project)
	for _, location := range []string{`"."`, `"agents-memory"`, `""`, `null`} {
		write(t, filepath.Join(home, ".munin", "config.json"), `{"data_root":`+location+`}`)
		before := snapshot(t, home)
		wantContains(t, memoryInit(t, exitFailed), "data_root", "完整路徑")
		wantSame(t, before, snapshot(t, home))
	}
	before := snapshot(t, home)
	t.Setenv("MUNIN_RUNTIME_ROOT", "runtime")
	memoryInit(t, exitFailed)
	t.Setenv("MUNIN_RUNTIME_ROOT", filepath.Join(home, "runtime"))
	t.Setenv("HOME", ".")
	t.Setenv("USERPROFILE", ".")
	memoryInit(t, exitFailed)
	wantSame(t, before, snapshot(t, home))
}

func TestReportsLibraryInsideAnotherRepository(t *testing.T) {
	home := newUser(t)
	if err := os.Mkdir(filepath.Join(home, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	wantContains(t, memoryInit(t, exitOK), "同步狀態：純本機")
	gitIn(t, home, "init", "-q")
	gitIn(t, home, "remote", "add", "outer-remote", "https://example.invalid/dotfiles.git")
	out := memoryInit(t, exitOK)
	wantContains(t, out, "位於其他 Git 儲存庫 "+home)
	for _, wrong := range []string{"純本機", "outer-remote", "追蹤"} {
		if strings.Contains(out, wrong) {
			t.Errorf("輸出不應包含 %q：\n%s", wrong, out)
		}
	}
	write(t, filepath.Join(home, "agents-memory", "private", "local.md"), "本機限定\n")
	gitIn(t, home, "add", "-f", "agents-memory/private")
	wantContains(t, memoryInit(t, exitOK), "private/ 已有 1 個檔案被 Git 儲存庫 "+home+" 追蹤")

	t.Setenv("PATH", "")
	wantContains(t, memoryInit(t, exitOK), "位於其他 Git 儲存庫 "+home, "無法確認 private/")
}

func TestExplainsWhenANewEmptyLibraryWouldBeCreated(t *testing.T) {
	home := newUser(t)
	wantContains(t, memoryInit(t, exitOK), "未搜尋其他位置", "--data-root")
	if out := memoryInit(t, exitOK); strings.Contains(out, "未搜尋其他位置") {
		t.Errorf("重跑不需再提示：\n%s", out)
	}
	if err := os.Rename(filepath.Join(home, "agents-memory"), filepath.Join(home, "moved")); err != nil {
		t.Fatal(err)
	}
	out := memoryInit(t, exitNeedsConfirm, "--data-root", filepath.Join(home, "mvoed"))
	wantContains(t, out, filepath.Join(home, "mvoed"), "沒有資料", "新的空白記憶庫")
}

// 記憶庫有自己的 Git，也不會解除任何一層上層儲存庫的既有追蹤。
func TestReportsEveryRepositoryTrackingPrivateFiles(t *testing.T) {
	home := newUser(t)
	middle := filepath.Join(home, "notes [abc]")
	library := filepath.Join(middle, "agents-memory")
	memoryInit(t, exitOK, "--data-root", library)
	write(t, filepath.Join(library, "private", "local.md"), "本機限定\n")
	for _, outer := range []string{home, middle} {
		gitIn(t, outer, "init", "-q")
	}
	gitIn(t, middle, "add", "-f", "agents-memory/private")
	// 外層以索引直接追蹤，因為 git add 不會進入內層儲存庫。
	blob := strings.TrimSpace(gitIn(t, home, "hash-object", "-w", filepath.Join(library, "private", "local.md")))
	gitIn(t, home, "update-index", "--add", "--cacheinfo", "100644,"+blob+",notes [abc]/agents-memory/private/local.md")
	gitIn(t, library, "init", "-q")

	out := memoryInit(t, exitOK)
	wantContains(t, out, "同步狀態：使用本機 Git，未設定遠端")
	for _, outer := range []string{home, middle} {
		wantContains(t, out, "位於其他 Git 儲存庫 "+outer+" 內", "private/ 已有 1 個檔案被 Git 儲存庫 "+outer+" 追蹤")
	}
	if strings.Contains(out, "儲存庫 "+library+" 追蹤") {
		t.Errorf("記憶庫自己的 Git 沒有追蹤 private/：\n%s", out)
	}

	// 解除追蹤後不再回報，上層只記錄內層的 commit 時也不算追蹤。
	gitIn(t, home, "rm", "-rq", "--cached", ".")
	gitIn(t, middle, "rm", "-rq", "--cached", ".")
	gitIn(t, library, "-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid", "commit", "-q", "--allow-empty", "-m", "synthetic")
	gitIn(t, middle, "add", "agents-memory")
	if out := memoryInit(t, exitOK); strings.Contains(out, "追蹤") {
		t.Errorf("沒有 private/ 檔案被追蹤：\n%s", out)
	}
}
