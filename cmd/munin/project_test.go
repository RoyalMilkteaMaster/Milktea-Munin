package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func munin(t *testing.T, wantCode int, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	if code := run(args, &out, &out); code != wantCode {
		t.Fatalf("munin %v\n結束碼 %d，預期 %d\n%s", args, code, wantCode, out.String())
	}
	return out.String()
}

// newProject 建立含同名正式文件的合成專案，內容以 label 區分。
func newProject(t *testing.T, dir, label string) string {
	t.Helper()
	write(t, filepath.Join(dir, "CONTEXT.md"), label+" 的術語\n")
	write(t, filepath.Join(dir, "docs", "planning", "requirements.md"), label+" 的需求\n")
	return dir
}

func newRepo(t *testing.T, dir, label, remote string) string {
	t.Helper()
	newProject(t, dir, label)
	gitIn(t, dir, "init", "-q")
	gitIn(t, dir, "add", ".")
	gitIn(t, dir, "commit", "-qm", label)
	if remote != "" {
		gitIn(t, dir, "remote", "add", "origin", remote)
	}
	return dir
}

var packageDir, _ = os.Getwd()

// chdir 與 t.Chdir 相同，但不占用離開的目錄。t.Chdir 直到測試結束都開著它，在 Windows 因此不能再搬移或移除。
func chdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PWD", dir)
	t.Cleanup(func() { os.Chdir(packageDir) })
}

func onDay(t *testing.T, day string) {
	t.Helper()
	date, err := time.ParseInLocation(time.DateOnly, day, time.Local)
	if err != nil {
		t.Fatal(err)
	}
	now = func() time.Time { return date }
	t.Cleanup(func() { now = time.Now })
}

var (
	projectID = regexp.MustCompile(`p-[0-9a-f]{16}`)
	versionID = regexp.MustCompile(`[0-9a-f]{64}`)
)

func idIn(t *testing.T, out string) string {
	t.Helper()
	id := projectID.FindString(out)
	if id == "" {
		t.Fatalf("輸出沒有專案識別：\n%s", out)
	}
	return id
}

func seen(t *testing.T, dir string) string {
	t.Helper()
	return versionID.FindString(munin(t, exitOK, "project-show", "--dir", dir))
}

// wantNoLocalPaths 確認會同步的檔案不含本機路徑。
func wantNoLocalPaths(t *testing.T, home string) {
	t.Helper()
	for name, content := range snapshot(t, filepath.Join(home, "agents-memory")) {
		if strings.Contains(content, home) || strings.Contains(content, "token") {
			t.Errorf("%s 含本機路徑或憑證：\n%s", name, content)
		}
	}
}

func TestSameNamedDocumentsStayWithTheirProject(t *testing.T) {
	home := newUser(t)
	memoryInit(t, exitOK)
	a := newProject(t, filepath.Join(home, "甲"), "甲")
	b := newProject(t, filepath.Join(home, "乙"), "乙")
	idA := idIn(t, munin(t, exitOK, "project-update", "--dir", a, "--summary", "甲簡介", "--progress", "甲進度"))
	idB := idIn(t, munin(t, exitOK, "project-update", "--dir", b, "--summary", "乙簡介"))
	if idA == idB {
		t.Fatal("兩個專案取得相同識別")
	}
	beforeB, filesA := snapshot(t, b), snapshot(t, a)
	overviewB := filepath.Join(home, "agents-memory", "project-overviews", idB+".md")
	contentB, _ := os.ReadFile(overviewB)

	out := munin(t, exitOK, "project-show", "--dir", filepath.Join(a, "docs"))
	wantContains(t, out, idA, "甲簡介", "甲進度",
		filepath.Join(a, "CONTEXT.md"), filepath.Join(a, "docs", "planning", "requirements.md"))
	if strings.Contains(out, "乙") {
		t.Errorf("甲的查找結果含乙的資料：\n%s", out)
	}
	munin(t, exitOK, "project-update", "--dir", a, "--progress", "甲新進度", "--seen", seen(t, a))

	wantSame(t, beforeB, snapshot(t, b))
	wantSame(t, filesA, snapshot(t, a)) // 正式文件只由原專案維護
	if now, _ := os.ReadFile(overviewB); !bytes.Equal(now, contentB) {
		t.Error("更新甲改變了乙的概覽")
	}
	library := snapshot(t, filepath.Join(home, "agents-memory"))
	overviewA := library["project-overviews/"+idA+".md"]
	wantContains(t, overviewA, `"project:`+idA+`/CONTEXT.md"`, `"project:`+idA+`/docs/planning/requirements.md"`, "甲新進度")
	if strings.Contains(overviewA, "甲 的") || strings.Contains(overviewA, "- 進度：甲進度") {
		t.Errorf("概覽含正式文件內容或舊進度：\n%s", overviewA)
	}
	wantNoLocalPaths(t, home)

	// 在別處也能由概覽中的識別找回原專案文件。
	wantContains(t, munin(t, exitOK, "project-show", "--project", idA), filepath.Join(a, "CONTEXT.md"))
}

func TestProjectIsRecognisedAcrossPathsWorktreesAndMachines(t *testing.T) {
	const remote = "https://someone:token@git.example.invalid/team/app.git"
	for name, url := range map[string]string{"有遠端": remote, "無遠端": ""} {
		t.Run(name, func(t *testing.T) {
			home := newUser(t)
			memoryInit(t, exitOK)
			repo := newRepo(t, filepath.Join(home, "work", "app"), "甲", url)
			id := idIn(t, munin(t, exitOK, "project-update", "--dir", repo, "--summary", "合成簡介"))
			same := func(dir string) {
				t.Helper()
				out := munin(t, exitOK, "project-show", "--dir", dir)
				wantContains(t, out, id, "合成簡介", filepath.Join(dir, "CONTEXT.md"))
			}

			worktree := filepath.Join(home, "elsewhere", "feature")
			gitIn(t, repo, "worktree", "add", "-q", "-b", "feature", worktree)
			same(worktree)
			orphan := filepath.Join(home, "elsewhere", "orphan")
			gitIn(t, repo, "worktree", "add", "-q", "--orphan", "-b", "pages", orphan)
			wantContains(t, munin(t, exitOK, "project-show", "--dir", orphan), id)

			moved := filepath.Join(home, "moved", "renamed")
			os.MkdirAll(filepath.Dir(moved), 0o700)
			if err := os.Rename(repo, moved); err != nil {
				t.Fatal(err)
			}
			same(moved)
			wantNoLocalPaths(t, home)

			// 另一台電腦：只有同步來的記憶庫，專案路徑與遠端寫法都不同。
			other := newUser(t)
			if err := os.CopyFS(filepath.Join(other, "agents-memory"), os.DirFS(filepath.Join(home, "agents-memory"))); err != nil {
				t.Fatal(err)
			}
			memoryInit(t, exitOK, "--data-root", filepath.Join(other, "agents-memory"), "--confirm")
			clone := filepath.Join(other, "src", "clone")
			gitIn(t, other, "clone", "-q", moved, clone)
			if url != "" {
				gitIn(t, clone, "remote", "set-url", "origin", "git@git.example.invalid:team/app.git")
			} else {
				// 只有根提交相同，每台電腦由使用者確認一次，之後自動辨識。
				wantContains(t, munin(t, exitNeedsConfirm, "project-show", "--dir", clone), id)
				munin(t, exitOK, "project-update", "--dir", clone, "--project", id)
			}
			same(clone)
		})
	}
}

func TestUnclearOwnershipIsNeverMergedByFolderName(t *testing.T) {
	home := newUser(t)
	memoryInit(t, exitOK)
	old := newProject(t, filepath.Join(home, "one", "app"), "甲")
	id := idIn(t, munin(t, exitOK, "project-update", "--dir", old, "--summary", "甲簡介"))
	same := newProject(t, filepath.Join(home, "two", "app"), "乙")

	before := snapshot(t, home)
	for _, args := range [][]string{{"project-show"}, {"project-update", "--summary", "乙簡介"}} {
		out := munin(t, exitNeedsConfirm, append(args, "--dir", same)...)
		wantContains(t, out, "尚未變更", id, "--new", "--project")
	}
	wantSame(t, before, snapshot(t, home))

	// 使用者說明是另一個專案。
	if other := idIn(t, munin(t, exitOK, "project-update", "--dir", same, "--new", "--summary", "乙簡介")); other == id {
		t.Error("另立的專案沿用了舊識別")
	}
	// 使用者說明是搬移後的舊專案。
	moved := filepath.Join(home, "three", "app")
	os.MkdirAll(filepath.Dir(moved), 0o700)
	os.Rename(old, moved)
	munin(t, exitNeedsConfirm, "project-show", "--dir", moved)
	munin(t, exitOK, "project-update", "--dir", moved, "--project", id)
	wantContains(t, munin(t, exitOK, "project-show", "--dir", moved), id, "甲簡介")
}

func TestGitEvidenceThatDisagreesNeedsConfirmation(t *testing.T) {
	home := newUser(t)
	memoryInit(t, exitOK)
	repo := newRepo(t, filepath.Join(home, "app"), "甲", "https://git.example.invalid/team/template.git")
	id := idIn(t, munin(t, exitOK, "project-update", "--dir", repo, "--summary", "甲簡介"))

	// 由同一範本開始的另一個專案：根提交相同，遠端不同。
	fork := filepath.Join(home, "fork")
	gitIn(t, home, "clone", "-q", repo, fork)
	gitIn(t, fork, "remote", "set-url", "origin", "https://git.example.invalid/team/product.git")
	wantContains(t, munin(t, exitNeedsConfirm, "project-show", "--dir", fork), id)
	forkID := idIn(t, munin(t, exitOK, "project-update", "--dir", fork, "--new"))
	if forkID == id {
		t.Fatal("應為不同專案")
	}
	wantContains(t, munin(t, exitOK, "project-show", "--dir", fork), forkID)
	wantContains(t, munin(t, exitOK, "project-show", "--dir", repo), id)

	// 原路徑換成無關的專案，不沿用舊識別。
	os.RemoveAll(repo)
	newRepo(t, repo, "丙", "https://git.example.invalid/team/unrelated.git")
	wantContains(t, munin(t, exitNeedsConfirm, "project-show", "--dir", repo), id)

	// 證據明確不同時，同名資料夾不需詢問。
	clear := newRepo(t, filepath.Join(home, "x", "app"), "丁", "https://git.example.invalid/team/clear.git")
	munin(t, exitOK, "project-update", "--dir", clear)
}

func TestOnlyRealProgressIsWrittenAndIdlenessDeletesNothing(t *testing.T) {
	home := newUser(t)
	memoryInit(t, exitOK)
	repo := newRepo(t, filepath.Join(home, "app"), "甲", "")
	library := filepath.Join(home, "agents-memory")
	onDay(t, "2026-01-05")
	id := idIn(t, munin(t, exitOK, "project-update", "--dir", repo, "--summary", "合成簡介"))
	if _, err := os.Stat(filepath.Join(library, "daily")); err == nil {
		t.Error("沒有進度時不應建立每日摘要")
	}
	munin(t, exitOK, "project-update", "--dir", repo, "--progress", "完成甲一", "--seen", seen(t, repo))
	day := filepath.Join(library, "daily", "2026-01-05.md")
	first, err := os.ReadFile(day)
	if err != nil {
		t.Fatal(err)
	}
	wantContains(t, string(first), `"kind":"daily"`, "project:"+id, "完成甲一")
	munin(t, exitOK, "project-update", "--dir", repo, "--progress", "完成甲二", "--seen", seen(t, repo))
	if both, _ := os.ReadFile(day); strings.Count(string(both), "<!-- munin ") != 1 || !strings.Contains(string(both), "完成甲一") || !strings.Contains(string(both), "完成甲二") {
		t.Errorf("同日同專案應合為一筆：\n%s", both)
	}

	// 閒置一年後查閱及重送相同進度，沒有任何檔案變動。
	before := snapshot(t, home)
	onDay(t, "2027-01-05")
	wantContains(t, munin(t, exitOK, "project-show", "--dir", repo), "合成簡介", "進行中")
	wantContains(t, munin(t, exitOK, "project-update", "--dir", repo, "--progress", "完成甲二", "--seen", seen(t, repo)), "無變化")
	wantSame(t, before, snapshot(t, home))

	// 完成或封存需有依據。
	munin(t, exitUsage, "project-update", "--dir", repo, "--state", "已完成", "--seen", seen(t, repo))
	munin(t, exitOK, "project-update", "--dir", repo, "--state", "已完成", "--basis", "使用者確認", "--seen", seen(t, repo))
	wantContains(t, munin(t, exitOK, "project-show", "--dir", repo), "已完成（依據：使用者確認）")

	// 封存只改狀態，恢復工作時內容仍在。
	overview := filepath.Join(library, "project-overviews", id+".md")
	munin(t, exitOK, "project-update", "--dir", repo, "--state", "已封存", "--basis", "使用者確認", "--seen", seen(t, repo))
	if data, _ := os.ReadFile(overview); !strings.Contains(string(data), `"status":"archived"`) {
		t.Errorf("封存狀態未記錄：\n%s", data)
	}
	munin(t, exitOK, "project-update", "--dir", repo, "--state", "進行中", "--seen", seen(t, repo))
	if data, _ := os.ReadFile(overview); !strings.Contains(string(data), `"status":"active"`) || !strings.Contains(string(data), "合成簡介") {
		t.Errorf("恢復工作後內容不完整：\n%s", data)
	}
}

func TestOverviewStaysBriefAndKeepsManualEdits(t *testing.T) {
	home := newUser(t)
	memoryInit(t, exitOK)
	repo := newProject(t, filepath.Join(home, "app"), "甲")
	id := idIn(t, munin(t, exitOK, "project-update", "--dir", repo, "--summary", "合成簡介", "--progress", "第一步"))
	path := filepath.Join(home, "agents-memory", "project-overviews", id+".md")
	old := seen(t, repo)

	data, _ := os.ReadFile(path)
	write(t, path, string(data)+"- 使用者手寫的提醒\n")
	edited := snapshot(t, home)
	wantContains(t, munin(t, exitNeedsConfirm, "project-update", "--dir", repo, "--progress", "第二步", "--seen", old), "使用者手寫的提醒")
	munin(t, exitNeedsConfirm, "project-update", "--dir", repo, "--progress", "第二步")
	wantSame(t, edited, snapshot(t, home))
	munin(t, exitOK, "project-update", "--dir", repo, "--progress", "第二步", "--seen", seen(t, repo))
	wantContains(t, munin(t, exitOK, "project-show", "--dir", repo), "使用者手寫的提醒", "第二步", "合成簡介")

	before := snapshot(t, home)
	version := seen(t, repo)
	for _, bad := range [][]string{
		{"--summary", "一\n二"},
		{"--summary", strings.Repeat("長", 301)},
		{"--progress", "檔案在 " + repo},
		{"--doc", "../outside.md"},
		{"--doc", "missing.md"},
		{"--state", "不明"},
	} {
		munin(t, exitUsage, append([]string{"project-update", "--dir", repo, "--seen", version}, bad...)...)
	}
	wantSame(t, before, snapshot(t, home))
}

// 使用者移到 private/ 的概覽，其更新與每日摘要都不能回到會同步的位置。
func TestPrivateOverviewStaysPrivate(t *testing.T) {
	home := newUser(t)
	memoryInit(t, exitOK)
	repo := newRepo(t, filepath.Join(home, "app"), "甲", "")
	id := idIn(t, munin(t, exitOK, "project-update", "--dir", repo, "--summary", "合成簡介"))
	library := filepath.Join(home, "agents-memory")
	os.MkdirAll(filepath.Join(library, "private"), 0o700)
	if err := os.Rename(filepath.Join(library, "project-overviews"), filepath.Join(library, "private", "project-overviews")); err != nil {
		t.Fatal(err)
	}
	munin(t, exitOK, "project-update", "--dir", repo, "--progress", "只留本機", "--seen", seen(t, repo))
	for name, content := range snapshot(t, library) {
		if !strings.HasPrefix(name, "private/") && (strings.Contains(content, id) || strings.Contains(content, "只留本機")) {
			t.Errorf("本機限定內容出現在 %s", name)
		}
	}
}

func TestProjectCommandsNeedAConnectedLibrary(t *testing.T) {
	home := newUser(t)
	repo := newProject(t, filepath.Join(home, "app"), "甲")
	before := snapshot(t, home)
	wantContains(t, munin(t, exitFailed, "project-update", "--dir", repo, "--summary", "合成"), "memory-init")
	wantSame(t, before, snapshot(t, home))

	memoryInit(t, exitOK)
	os.Rename(filepath.Join(home, "agents-memory"), filepath.Join(home, "unmounted"))
	munin(t, exitFailed, "project-update", "--dir", repo, "--summary", "合成")
	if _, err := os.Stat(filepath.Join(home, "agents-memory")); err == nil {
		t.Error("記憶庫不存在時不應另建一份")
	}
}

func TestHomeIsNotAProject(t *testing.T) {
	home := newUser(t)
	memoryInit(t, exitOK)
	library := filepath.Join(home, "agents-memory")
	before := snapshot(t, library)
	munin(t, exitUsage, "project-update", "--dir", home, "--summary", "合成")
	wantSame(t, before, snapshot(t, library))
}

// 註解被手動改壞的概覽可能就是同一專案，不自動另立，也不覆寫。
func TestUnreadableOverviewIsReportedNotReplaced(t *testing.T) {
	home := newUser(t)
	memoryInit(t, exitOK)
	repo := newRepo(t, filepath.Join(home, "app"), "甲", "")
	id := idIn(t, munin(t, exitOK, "project-update", "--dir", repo, "--summary", "合成簡介"))
	path := filepath.Join(home, "agents-memory", "project-overviews", id+".md")
	data, _ := os.ReadFile(path)
	write(t, path, strings.Replace(string(data), `"kind"`, `kind`, 1))

	clone := filepath.Join(home, "clone")
	gitIn(t, home, "clone", "-q", repo, clone)
	before := snapshot(t, home)
	wantContains(t, munin(t, exitNeedsConfirm, "project-update", "--dir", clone, "--summary", "新簡介"), path)
	wantContains(t, munin(t, exitNeedsConfirm, "project-update", "--dir", repo, "--summary", "新簡介"), path)
	wantSame(t, before, snapshot(t, home))
}

// copyDir 模擬使用者直接複製專案資料夾。
func copyDir(t *testing.T, from, to string) string {
	t.Helper()
	if err := os.CopyFS(to, os.DirFS(from)); err != nil {
		t.Fatal(err)
	}
	return to
}

func commitContext(t *testing.T, repo, label string) {
	t.Helper()
	write(t, filepath.Join(repo, "CONTEXT.md"), label+" 的術語\n")
	gitIn(t, repo, "commit", "-qam", label)
}

// 同一範本、都沒有遠端的兩個專案，根提交相同不足以證明是同一專案。
func TestTemplateCopiesWithoutRemoteAreNotMerged(t *testing.T) {
	home := newUser(t)
	memoryInit(t, exitOK)
	template := newRepo(t, filepath.Join(home, "template"), "範本", "")
	a := copyDir(t, template, filepath.Join(home, "甲"))
	b := copyDir(t, template, filepath.Join(home, "乙"))
	commitContext(t, a, "甲")
	commitContext(t, b, "乙")
	id := idIn(t, munin(t, exitOK, "project-update", "--dir", a, "--summary", "甲簡介", "--progress", "甲進度"))

	before := snapshot(t, home)
	wantContains(t, munin(t, exitNeedsConfirm, "project-show", "--dir", b), id)
	munin(t, exitNeedsConfirm, "project-update", "--dir", b)
	munin(t, exitNeedsConfirm, "project-update", "--dir", b, "--progress", "乙進度", "--seen", seen(t, a))
	wantSame(t, before, snapshot(t, home))
	if idIn(t, munin(t, exitOK, "project-update", "--dir", b, "--new", "--progress", "乙進度")) == id {
		t.Error("另立的專案沿用了舊識別")
	}
	wantContains(t, munin(t, exitOK, "project-show", "--project", id), filepath.Join(a, "CONTEXT.md"), "甲進度")
}

// 另一台電腦只有同範本的乙，沒有甲的位置紀錄可供佐證。
func TestTemplateCopyOnAnotherMachineIsNotMerged(t *testing.T) {
	home := newUser(t)
	memoryInit(t, exitOK)
	a := newRepo(t, filepath.Join(home, "甲"), "範本", "")
	id := idIn(t, munin(t, exitOK, "project-update", "--dir", a, "--summary", "甲簡介"))
	b := copyDir(t, a, filepath.Join(t.TempDir(), "乙"))
	commitContext(t, b, "乙")

	other := newUser(t)
	library := copyDir(t, filepath.Join(home, "agents-memory"), filepath.Join(other, "agents-memory"))
	memoryInit(t, exitOK, "--data-root", library, "--confirm")
	wantContains(t, munin(t, exitNeedsConfirm, "project-show", "--dir", b), id)
}

// 原路徑換成同範本、遠端不同的專案。
func TestReplacedPathWithAnotherRemoteNeedsConfirmation(t *testing.T) {
	home := newUser(t)
	memoryInit(t, exitOK)
	repo := newRepo(t, filepath.Join(home, "app"), "甲", "https://git.example.invalid/team/a.git")
	id := idIn(t, munin(t, exitOK, "project-update", "--dir", repo, "--summary", "甲簡介"))
	version := seen(t, repo)
	gitIn(t, repo, "remote", "set-url", "origin", "https://git.example.invalid/team/b.git")

	before := snapshot(t, home)
	wantContains(t, munin(t, exitNeedsConfirm, "project-show", "--dir", repo), id)
	munin(t, exitNeedsConfirm, "project-update", "--dir", repo)
	munin(t, exitNeedsConfirm, "project-update", "--dir", repo, "--progress", "乙進度", "--seen", version)
	wantSame(t, before, snapshot(t, home))

	// 其實是同一專案更換遠端時，確認一次即可。
	munin(t, exitOK, "project-update", "--dir", repo, "--project", id, "--seen", version)
	wantContains(t, munin(t, exitOK, "project-show", "--dir", repo), id, "甲簡介")
}

// 誤登記後可直接拆開，不需手動編輯設定。重跑 --new 不會多建一個。
func TestWronglyLinkedProjectCanBeSplit(t *testing.T) {
	home := newUser(t)
	memoryInit(t, exitOK)
	a := newProject(t, filepath.Join(home, "甲"), "甲")
	b := newProject(t, filepath.Join(home, "乙"), "乙")
	id := idIn(t, munin(t, exitOK, "project-update", "--dir", a, "--summary", "甲簡介"))
	munin(t, exitOK, "project-update", "--dir", b, "--project", id)

	munin(t, exitNeedsConfirm, "project-update", "--dir", b, "--new")
	split := []string{"project-update", "--dir", b, "--new", "--summary", "乙簡介", "--seen", seen(t, b)}
	if idIn(t, munin(t, exitOK, split...)) == id {
		t.Error("沒有拆成另一個專案")
	}
	munin(t, exitNeedsConfirm, split...)
	wantContains(t, munin(t, exitOK, "project-show", "--dir", a), id, "甲簡介")
}

func TestLinkedPathIsNotWrittenToOverview(t *testing.T) {
	home := newUser(t)
	memoryInit(t, exitOK)
	repo := newRepo(t, filepath.Join(home, "app"), "甲", "")
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(repo, link); err != nil {
		t.Skip(err)
	}
	for _, dir := range []string{link, filepath.Join(link, "docs")} {
		munin(t, exitUsage, "project-update", "--dir", dir, "--summary", "位於 "+link)
	}
}

// private/ 的符號連結不論層數與去向，都不能把本機限定內容帶到會同步的位置。
func TestPrivateContentDoesNotFollowLinksOutOfPrivate(t *testing.T) {
	// 每組連結由最終目的地往回建立，路徑以記憶庫為準。
	for name, links := range map[string][][2]string{
		"每日摘要":        {{"private/daily", "../daily"}},
		"概覽檔案":        {{"private/project-overviews/ID.md", "../../notes.md"}},
		"整個目錄":        {{"private", "notes"}},
		"上層再連回":       {{"../daily", "agents-memory/daily"}, {"private", ".."}},
		"庫外多層再連回":     {{"../c/daily", "../agents-memory/daily"}, {"../b", "c"}, {"../a", "b"}, {"private", "../a"}},
		"摘要經多層連結":     {{"../b", "agents-memory/daily"}, {"private/a", "../../b"}, {"private/daily", "a"}},
		"private 內互連": {{"private/daily", "other"}},
		"目的地為記憶庫外":    {{"private/daily", "../../outside"}},
	} {
		t.Run(name, func(t *testing.T) {
			home := newUser(t)
			memoryInit(t, exitOK)
			repo := newRepo(t, filepath.Join(home, "app"), "甲", "")
			id := idIn(t, munin(t, exitOK, "project-update", "--dir", repo, "--summary", "合成簡介"))
			library := filepath.Join(home, "agents-memory")
			overview := filepath.Join(library, "private", "project-overviews", id+".md")
			for _, link := range links {
				from := filepath.Join(library, strings.ReplaceAll(link[0], "ID", id))
				to := filepath.Join(filepath.Dir(from), filepath.FromSlash(link[1]))
				if strings.HasSuffix(to, ".md") {
					write(t, to, "")
				} else {
					os.MkdirAll(to, 0o700)
				}
				os.MkdirAll(filepath.Dir(from), 0o700)
				if err := os.Symlink(link[1], from); err != nil {
					t.Skip(err)
				}
			}
			os.MkdirAll(filepath.Dir(overview), 0o700)
			data, _ := os.ReadFile(filepath.Join(library, "project-overviews", id+".md"))
			os.RemoveAll(filepath.Join(library, "project-overviews"))
			if err := os.WriteFile(overview, data, 0o600); err != nil {
				t.Fatal(err)
			}

			version := seen(t, repo)
			munin(t, exitFailed, "project-update", "--dir", repo, "--progress", "只留本機", "--seen", version)
			filepath.WalkDir(home, func(path string, d os.DirEntry, _ error) error {
				if data, _ := os.ReadFile(path); strings.Contains(string(data), "只留本機") {
					t.Errorf("越界後仍寫入 %s", path)
				}
				return nil
			})
		})
	}
}

func TestConcurrentProjectUpdatesAreAllKept(t *testing.T) {
	home := newUser(t)
	memoryInit(t, exitOK)
	onDay(t, "2026-01-05")
	count := 12
	if runtime.GOOS == "windows" { // 每個命令較慢，太多個同時執行會超過等鎖的十秒
		count = 4
	}
	commands := make([][]string, count)
	for i := range commands {
		label := fmt.Sprintf("repo%02d", i)
		repo := newRepo(t, filepath.Join(home, label), label, "")
		munin(t, exitOK, "project-update", "--dir", repo)
		commands[i] = []string{"project-update", "--dir", repo, "--progress", label + "-done", "--seen", seen(t, repo)}
	}
	var wait sync.WaitGroup
	for _, args := range commands {
		wait.Go(func() {
			var out bytes.Buffer
			if code := run(args, &out, &out); code != exitOK {
				t.Errorf("結束碼 %d：%s", code, out.String())
			}
		})
	}
	wait.Wait()
	daily, _ := os.ReadFile(filepath.Join(home, "agents-memory", "daily", "2026-01-05.md"))
	for i := range count {
		if want := fmt.Sprintf("- repo%02d-done", i); !strings.Contains(string(daily), want) {
			t.Errorf("每日摘要遺失 %s", want)
		}
	}
}

func TestSourceOnlyUpdateChecksSeenVersion(t *testing.T) {
	home := newUser(t)
	memoryInit(t, exitOK)
	repo := newProject(t, filepath.Join(home, "app"), "甲")
	write(t, filepath.Join(repo, "example.md"), "合成\n")
	write(t, filepath.Join(repo, "other.md"), "合成\n")
	munin(t, exitOK, "project-update", "--dir", repo)
	old := seen(t, repo)
	munin(t, exitOK, "project-update", "--dir", repo, "--doc", "example.md", "--seen", old)

	before := snapshot(t, home)
	munin(t, exitNeedsConfirm, "project-update", "--dir", repo, "--doc", "other.md", "--seen", old)
	munin(t, exitNeedsConfirm, "project-update", "--dir", repo, "--doc", "other.md")
	wantSame(t, before, snapshot(t, home))
	munin(t, exitOK, "project-update", "--dir", repo, "--doc", "other.md", "--seen", seen(t, repo))
}

// 專案的目錄換成連到另一個專案的連結時，兩個路徑都屬於實際所在的專案，受限的專案不能藉此脫離限制。
func TestRelinkedProjectDirectoryBelongsToItsTarget(t *testing.T) {
	home := filepath.Dir(newMemory(t))
	a, b := newProject(t, filepath.Join(home, "work", "a"), "甲"), newProject(t, filepath.Join(home, "work", "b"), "乙")
	munin(t, exitOK, "project-update", "--dir", a, "--name", "甲")
	idB := idIn(t, munin(t, exitOK, "project-update", "--dir", b, "--name", "乙"))
	if err := os.Rename(a, a+"-former"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(b, a); err != nil {
		t.Skip("無法建立連結")
	}
	for _, dir := range []string{a, b} {
		if id := idIn(t, munin(t, exitOK, "project-show", "--dir", dir)); id != idB {
			t.Errorf("%s 應屬於 %s，得到 %s", dir, idB, id)
		}
	}
}
