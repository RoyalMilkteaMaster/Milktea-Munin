//go:build unix

// Package offline 驗證兩台設備離線更正、封存與遺忘後，同步與重匯仍保留正確結果。全部為合成資料，結果見 docs/offline-lifecycle.md。
package offline

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"milktea-munin/memory"
	"milktea-munin/tests/hosttrap"
)

var program string

func TestMain(m *testing.M) {
	trap := hosttrap.Set()
	dir, err := os.MkdirTemp("", "munin-offline-")
	if err != nil {
		panic(err)
	}
	program = filepath.Join(dir, "munin")
	out, err := exec.Command("go", "build", "-buildvcs=false", "-ldflags", trap.Flags(), "-o", program, "../../cmd/munin").CombinedOutput()
	if err != nil {
		panic(string(out))
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(trap.Check(code))
}

// device 是一台合成電腦：各自的家目錄、本機狀態、記憶庫位置與專案位置，只共用遠端。
type device struct {
	t             *testing.T
	home, library string
	bin, dir      string // 只有 Git 的 PATH，以及執行命令的目錄
}

func newDevice(t *testing.T, folder, remote string) *device {
	t.Helper()
	d := &device{t: t, home: t.TempDir(), bin: t.TempDir()}
	d.library, d.dir = filepath.Join(d.home, folder), d.home
	git, err := exec.LookPath("git")
	d.must(err)
	d.must(os.Symlink(git, filepath.Join(d.bin, "git")))
	d.munin(0, "memory-init", "--data-root", d.library, "--confirm")
	d.munin(0, "memory-sync", "--remote", remote, "--confirm")
	return d
}

func bareRemote(t *testing.T) string {
	t.Helper()
	remote := filepath.Join(t.TempDir(), "private.git")
	if out, err := exec.Command("git", "init", "-q", "--bare", "-b", "main", remote).CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return remote
}

func (d *device) must(err error) {
	d.t.Helper()
	if err != nil {
		d.t.Fatal(err)
	}
}

// command 不繼承測試程序的環境，避免讀到真實帳號。
func (d *device) command(program string, args ...string) *exec.Cmd {
	cmd := exec.Command(program, args...)
	cmd.Dir = d.dir
	cmd.Env = []string{"HOME=" + d.home, "PATH=" + d.bin, "TMPDIR=" + d.home, "GIT_CONFIG_NOSYSTEM=1", "MUNIN_EPHEMERAL=0"}
	return cmd
}

func (d *device) run(wantCode int, program string, args ...string) string {
	d.t.Helper()
	cmd := d.command(program, args...)
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil {
		d.t.Fatal(err)
	}
	if code := cmd.ProcessState.ExitCode(); code != wantCode {
		d.t.Fatalf("%v 結束碼 %d，預期 %d\n%s", args, code, wantCode, out)
	}
	return string(out)
}

func (d *device) munin(wantCode int, args ...string) string {
	d.t.Helper()
	return d.run(wantCode, program, args...)
}

func (d *device) git(args ...string) string {
	d.t.Helper()
	return d.run(0, filepath.Join(d.bin, "git"), append([]string{"-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid", "-C", d.library}, args...)...)
}

func (d *device) sync() string {
	d.t.Helper()
	return d.munin(0, "memory-sync")
}

func (d *device) prefer(title, body string, more ...string) string {
	d.t.Helper()
	return d.munin(0, append([]string{"memory-write", "--basis", "requested", "--kind", "preference", "--scope", "global", "--title", title, "--body", body}, more...)...)
}

func (d *device) write(path, text string) {
	d.t.Helper()
	d.must(os.MkdirAll(filepath.Dir(path), 0o700))
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	d.must(os.WriteFile(path, []byte(text), 0o600))
}

func (d *device) runtimeRoot() string { return filepath.Join(d.home, ".munin") }

// entries 是記憶庫中指定狀態的條目，status 為空時不限。排除記號不是記憶，另由 marks 列出。
func (d *device) entries(status string) (found []memory.Entry) {
	d.t.Helper()
	d.must(filepath.WalkDir(d.library, func(path string, f fs.DirEntry, err error) error {
		if err != nil || f.IsDir() && f.Name() == ".git" {
			if err == nil {
				err = fs.SkipDir
			}
			return err
		}
		if filepath.Ext(path) == ".md" {
			data, err := os.ReadFile(path)
			d.must(err)
			found = append(found, memory.ParseDocument(data).Entries()...)
		}
		return nil
	}))
	return slices.DeleteFunc(found, func(e memory.Entry) bool { return e.Excluded || status != "" && e.Status != status })
}

// titled 取得唯一一筆有效且標題相同的條目。
func (d *device) titled(title string) memory.Entry {
	d.t.Helper()
	found := slices.DeleteFunc(d.entries("active"), func(e memory.Entry) bool { return e.Title != title })
	if len(found) != 1 {
		d.t.Fatalf("「%s」應恰有一筆有效內容，實際為 %+v", title, found)
	}
	return found[0]
}

// texts 是設備上記憶庫的全部文字，不含 .git。
func (d *device) texts() string {
	d.t.Helper()
	var all strings.Builder
	d.must(filepath.WalkDir(d.library, func(path string, f fs.DirEntry, err error) error {
		if err == nil && f.IsDir() && f.Name() == ".git" {
			return fs.SkipDir
		}
		if err == nil && f.Type().IsRegular() {
			data, readErr := os.ReadFile(path)
			err = readErr
			all.WriteString(path + "\n" + string(data) + "\n")
		}
		return err
	}))
	return all.String()
}

func has(t *testing.T, where, text string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(text, part) {
			t.Errorf("%s 缺少 %q：\n%s", where, part, text)
		}
	}
}

func lacks(t *testing.T, where, text string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if strings.Contains(text, part) {
			t.Errorf("%s 不應含 %q：\n%s", where, part, text)
		}
	}
}
