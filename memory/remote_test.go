package memory

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// 記憶庫路徑是符號連結時，不得把上層儲存庫的遠端當成記憶庫的遠端。
func TestHasRemoteIgnoresEnclosingRepository(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("需要 git")
	}
	outer, link := t.TempDir(), filepath.Join(t.TempDir(), "library")
	library := filepath.Join(outer, "library")
	for _, args := range [][]string{{"init", "-q", outer}, {"-C", outer, "remote", "add", "origin", filepath.Join(outer, "synthetic.git")}} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git：%v %s", err, out)
		}
	}
	if err := os.MkdirAll(filepath.Join(library, ".git"), 0o700); err != nil { // 未完成的 .git
		t.Fatal(err)
	}
	if err := os.Symlink(library, link); err != nil {
		t.Skip("無法建立符號連結")
	}
	for _, path := range []string{library, link} {
		if found, _ := HasRemote(path); found {
			t.Errorf("%s 誤用上層儲存庫的遠端", path)
		}
	}
}
