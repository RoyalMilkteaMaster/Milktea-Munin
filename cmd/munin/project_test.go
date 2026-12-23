package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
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

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid", "-c", "init.defaultBranch=main"}, args...)...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v：%v\n%s", args, err, out)
	}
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
	before := snapshot(t, home)
	munin(t, exitUsage, "project-update", "--dir", home, "--summary", "合成")
	wantSame(t, before, snapshot(t, home))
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
