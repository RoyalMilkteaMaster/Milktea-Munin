package memory

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"milktea-munin/tests/hosttrap"
)

// 分支的列舉不是完整就是拒絕：branches 沒有回報錯誤時，Git 列出的必須就是原有的全部分支。
// refuse 是必須拒絕的情形，其餘是正常的儲存庫，不能拒絕。連結一律不跟隨，因此即使 Git 讀得到也拒絕。
func TestBranchListingIsCompleteOrRefused(t *testing.T) {
	type library struct{ root, dir, outside string }
	for name, c := range map[string]struct {
		prepare func(t *testing.T, l library) // 正常的操作，之後的分支才是應有的全部
		damage  func(t *testing.T, l library)
		refuse  bool
		rooted  bool // 靠權限，root 不受限制
	}{
		"沒有變動": {},
		"合併存放": {prepare: func(t *testing.T, l library) { run(t, l.root, "pack-refs", "--all") }},
		"合併存放之後又有新的分支": {prepare: func(t *testing.T, l library) {
			run(t, l.root, "pack-refs", "--all")
			run(t, l.root, "update-ref", "refs/remotes/third/main", "HEAD")
		}},
		"遠端的預設分支已經不在": {prepare: func(t *testing.T, l library) {
			run(t, l.root, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/gone")
		}},
		"Git 不看的名稱": {prepare: func(t *testing.T, l library) {
			heads := filepath.Join(l.dir, "refs", "heads")
			must(t, os.Symlink(l.outside, filepath.Join(heads, ".synthetic")))
			must(t, os.Symlink(l.outside, filepath.Join(heads, "synthetic.lock")))
			must(t, os.Mkdir(filepath.Join(heads, ".closed"), 0))
			must(t, os.WriteFile(filepath.Join(heads, "main~"), []byte("備份\n"), 0o600))
		}},
		"標籤的資料夾讀不到": {prepare: func(t *testing.T, l library) { must(t, os.Chmod(filepath.Join(l.dir, "refs", "tags"), 0)) }},

		"已取得的分支讀不到":  {damage: func(t *testing.T, l library) { must(t, os.Chmod(filepath.Join(l.dir, "refs", "remotes", "origin"), 0)) }, refuse: true, rooted: true},
		"全部遠端的分支讀不到": {damage: func(t *testing.T, l library) { must(t, os.Chmod(filepath.Join(l.dir, "refs", "remotes"), 0)) }, refuse: true, rooted: true},
		"本機的分支讀不到":   {damage: func(t *testing.T, l library) { must(t, os.Chmod(filepath.Join(l.dir, "refs", "heads"), 0)) }, refuse: true, rooted: true},
		"分支的子資料夾讀不到": {damage: func(t *testing.T, l library) { must(t, os.Chmod(filepath.Join(l.dir, "refs", "heads", "feature"), 0)) }, refuse: true, rooted: true},
		"分支檔讀不到": {damage: func(t *testing.T, l library) {
			must(t, os.Chmod(filepath.Join(l.dir, "refs", "remotes", "origin", "main"), 0))
		}, refuse: true, rooted: true},
		"分支檔是空的": {damage: func(t *testing.T, l library) {
			must(t, os.WriteFile(filepath.Join(l.dir, "refs", "remotes", "origin", "main"), nil, 0o600))
		}, refuse: true},
		"合併存放的紀錄被清空": {prepare: func(t *testing.T, l library) { run(t, l.root, "pack-refs", "--all") }, damage: func(t *testing.T, l library) { must(t, os.WriteFile(filepath.Join(l.dir, "packed-refs"), nil, 0o600)) }, refuse: true},
		"目前的分支不見":    {damage: func(t *testing.T, l library) { must(t, os.Remove(filepath.Join(l.dir, "refs", "heads", "main"))) }, refuse: true},
		"遠端的分支連到別處，其中一個讀不到": {damage: func(t *testing.T, l library) {
			moveAway(t, filepath.Join(l.dir, "refs", "remotes"), l.outside)
			must(t, os.Chmod(filepath.Join(l.outside, "remotes", "origin"), 0))
		}, refuse: true, rooted: true},
		"遠端的分支連到別處": {damage: func(t *testing.T, l library) { moveAway(t, filepath.Join(l.dir, "refs", "remotes"), l.outside) }, refuse: true},
		"一個遠端連到別處": {damage: func(t *testing.T, l library) {
			moveAway(t, filepath.Join(l.dir, "refs", "remotes", "origin"), l.outside)
		}, refuse: true},
		"全部分支連到別處": {damage: func(t *testing.T, l library) { moveAway(t, filepath.Join(l.dir, "refs"), l.outside) }, refuse: true},
		"分支檔是連到另一個分支的連結": {damage: func(t *testing.T, l library) {
			path := filepath.Join(l.dir, "refs", "remotes", "origin", "main")
			must(t, os.Remove(path))
			must(t, os.Symlink(filepath.Join(l.dir, "refs", "heads", "main"), path))
		}, refuse: true},
		"分支檔是失效的連結": {damage: func(t *testing.T, l library) {
			path := filepath.Join(l.dir, "refs", "remotes", "origin", "main")
			must(t, os.Remove(path))
			must(t, os.Symlink(filepath.Join(l.outside, "missing"), path))
		}, refuse: true},
	} {
		t.Run(name, func(t *testing.T) {
			if c.rooted {
				hosttrap.SkipOnWindows(t, "權限位元不限制讀取")
			}
			if c.rooted && os.Getuid() == 0 {
				t.Skip("root 不受權限限制")
			}
			l := library{root: filepath.Join(t.TempDir(), "library"), outside: t.TempDir()}
			l.dir = filepath.Join(l.root, ".git")
			for _, args := range [][]string{{"init", "-q", "-b", "main", l.root}, {"-C", l.root, "commit", "-q", "--allow-empty", "-m", "synthetic"}} {
				if out, err := exec.Command("git", append([]string{"-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid"}, args...)...).CombinedOutput(); err != nil {
					t.Fatalf("%v\n%s", err, out)
				}
			}
			for _, ref := range []string{"refs/heads/feature/a", "refs/remotes/origin/main", "refs/remotes/origin/topic/x", "refs/remotes/second/main"} {
				run(t, l.root, "update-ref", ref, "HEAD")
			}
			t.Cleanup(func() { // 測試結束後才能清掉暫存目錄
				for _, dir := range []string{l.root, l.outside} {
					filepath.WalkDir(dir, func(path string, _ os.DirEntry, _ error) error {
						if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink == 0 {
							os.Chmod(path, 0o700)
						}
						return nil
					})
				}
			})
			if c.prepare != nil {
				c.prepare(t, l)
			}
			whole := listRefs(l.root)
			if len(whole) < 5 {
				t.Fatalf("應有的分支不完整：%v", whole)
			}
			if c.damage != nil {
				c.damage(t, l)
			}
			_, _, err := openRepository(context.Background(), l.root).branches()
			if listed := listRefs(l.root); err == nil && !slices.Equal(listed, whole) {
				t.Errorf("沒有拒絕，但 Git 只列出 %v，應有 %v", listed, whole)
			}
			if (err != nil) != c.refuse {
				t.Errorf("拒絕應為 %v：%v", c.refuse, err)
			}
		})
	}
}

// 附加的工作樹與 reftable 格式的分支不在 refs 的資料夾中，由 Git 自己回報問題，不能因此拒絕。
func TestBranchListingAcceptsOtherLayouts(t *testing.T) {
	for name, args := range map[string][]string{"附加的工作樹": {"init", "-q", "-b", "main"}, "reftable": {"init", "-q", "-b", "main", "--ref-format=reftable"}} {
		t.Run(name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "main")
			if out, err := exec.Command("git", append(args, root)...).CombinedOutput(); err != nil {
				t.Skipf("這個版本的 Git 不支援：%s", out)
			}
			run(t, root, "-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid", "commit", "-q", "--allow-empty", "-m", "synthetic")
			run(t, root, "update-ref", "refs/remotes/origin/main", "HEAD")
			if name == "附加的工作樹" {
				linked := filepath.Join(filepath.Dir(root), "linked")
				run(t, root, "worktree", "add", "-q", "-b", "other", linked)
				root = linked
			}
			head, tips, err := openRepository(context.Background(), root).branches()
			if err != nil || head == "" || len(tips) != 1 {
				t.Errorf("應列出分支：%q %v %v", head, tips, err)
			}
		})
	}
}

func run(t *testing.T, root string, args ...string) {
	t.Helper()
	if out, err := gitCommand(root, args...).CombinedOutput(); err != nil {
		t.Fatalf("git %v：%v\n%s", args, err, out)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// moveAway 把 path 搬到 outside 並留下連結，Git 仍讀得到。
func moveAway(t *testing.T, path, outside string) {
	t.Helper()
	to := filepath.Join(outside, filepath.Base(path))
	must(t, os.Rename(path, to))
	must(t, os.Symlink(to, path))
}

// listRefs 是 Git 現在列出的本機與遠端分支。
func listRefs(root string) []string {
	out, _ := gitCommand(root, "for-each-ref", "--format=%(refname)", "refs/heads/", "refs/remotes/").Output()
	return strings.Fields(string(out))
}
