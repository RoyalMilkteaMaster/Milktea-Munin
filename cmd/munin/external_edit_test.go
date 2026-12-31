package main

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/cryptotest"
	"time"

	"milktea-munin/memory"
	"milktea-munin/tests/hosttrap"
)

// 記憶庫的鎖擋不住使用者的編輯器。命令執行期間檔案被改過時，不能蓋掉使用者的內容，回報也要如實。

const externalLine = "使用者在命令執行期間新增的一行"

// writeScene 是一個會改寫記憶庫的命令，prepare 回傳記憶庫與可以成功執行的參數。
type writeScene struct {
	name    string
	prepare func(t *testing.T) (library string, args []string)
}

var writeScenes = []writeScene{
	{"新增", func(t *testing.T) (string, []string) {
		return newMemory(t), append([]string{"memory-write", "--confirm"}, preference("編輯器", "使用甲。")...)
	}},
	{"新增到新目錄", func(t *testing.T) (string, []string) {
		return newMemory(t), []string{"memory-write", "--basis", "requested", "--confirm", "--kind", "lesson", "--level", "yellow", "--scope", "global", "--reason", "原因", "--title", "教訓", "--body", "正文"}
	}},
	{"更正", func(t *testing.T) (string, []string) {
		library := newMemory(t)
		return library, append(append([]string{"memory-write"}, saved(t, "編輯器", "使用甲。")...), "--basis", "requested", "--confirm", "--body", "使用乙。")
	}},
	{"更正等級而搬到另一個檔案", func(t *testing.T) (string, []string) {
		library := newMemory(t)
		out := remember(t, exitOK, "--basis", "requested", "--confirm", "--kind", "lesson", "--level", "yellow", "--scope", "global", "--reason", "原因", "--title", "教訓", "--body", "正文")
		return library, []string{"memory-write", "--id", idOf(t, out), "--seen", versionOf(t, out), "--basis", "requested", "--confirm", "--level", "orange"}
	}},
	{"採用候選", func(t *testing.T) (string, []string) {
		return candidateScene(t, "--accept")
	}},
	{"捨棄候選", func(t *testing.T) (string, []string) {
		return candidateScene(t, "--discard")
	}},
	{"更新概覽與每日摘要", func(t *testing.T) (string, []string) {
		f := newImport(t)
		return f.library, []string{"project-update", "--dir", f.a, "--seen", overviewOf(t, f, f.idA)[3], "--progress", "已完成"}
	}},
	{"匯入對話的索引", func(t *testing.T) (string, []string) {
		f := newImport(t)
		prefer(t, "history_import=full")
		root := f.path(".claude", "projects")
		claudeChat(t, root, 1, f.a, said{"user", "2026-01-02", "選用單檔資料庫"})
		claudeChat(t, root, 2, f.a, said{"user", "2026-02-02", "討論快取"})
		allow(t, "claude-sessions", root)
		return f.library, []string{"memory-import"}
	}},
	{"匯入另存", func(t *testing.T) (string, []string) {
		f := newImport(t)
		f.document(t, "notes.md", "2026-01-02", "- 偏好深色主題\n")
		_, items := wantWaiting(t, 1)
		return f.library, append([]string{"memory-import-apply", "--item", items[0][0]}, asPreference("global", "主題", "偏好深色主題")...)
	}},
	{"匯入併入", func(t *testing.T) (string, []string) {
		f := newImport(t)
		target := saved(t, "主題", "偏好深色主題與合成字型")
		f.document(t, "notes.md", "2026-01-02", "- 偏好深色主題\n")
		_, items := wantWaiting(t, 1)
		return f.library, []string{"memory-import-apply", "--item", items[0][0], "--into", target[1], "--seen", target[3]}
	}},
	{"調整索引範圍", func(t *testing.T) (string, []string) {
		f, target := chatDecision(t)
		source, _, _ := strings.Cut(target[4], "@")
		write(t, f.path(".claude", "projects", "synthetic", conversation(1)+".jsonl"), claudeLines(f.home, said{"user", "2026-01-02", "選用單檔資料庫"}))
		return f.library, []string{"memory-import-apply", "--item", source, "--scope", "global", "--confirm"}
	}},
	{"封存", func(t *testing.T) (string, []string) {
		library := newMemory(t)
		return library, append([]string{"memory-archive"}, saved(t, "編輯器", "使用甲。")...)
	}},
	{"恢復使用", func(t *testing.T) (string, []string) {
		library := newMemory(t)
		target := saved(t, "編輯器", "使用甲。")
		target[3] = versionOf(t, lifecycle(t, exitOK, "memory-archive", target))
		return library, append([]string{"memory-archive", "--undo"}, target...)
	}},
	{"遺忘一筆", func(t *testing.T) (string, []string) {
		library := newMemory(t)
		saved(t, "字型", "使用乙。")
		return library, append([]string{"memory-forget"}, saved(t, "編輯器", "使用甲。")...)
	}},
	{"遺忘決策與索引", func(t *testing.T) (string, []string) {
		f, target := chatDecision(t)
		return f.library, append([]string{"memory-forget"}, target[:4]...)
	}},
	{"遺忘概覽與摘要", func(t *testing.T) (string, []string) {
		f := newImport(t)
		progress(t, f, "已完成")
		return f.library, append([]string{"memory-forget"}, overviewOf(t, f, f.idA)...)
	}},
	{"復原一筆", func(t *testing.T) (string, []string) {
		library := newMemory(t)
		saved(t, "字型", "使用乙。")
		target := saved(t, "編輯器", "使用甲。")
		lifecycle(t, exitOK, "memory-forget", target)
		return library, []string{"memory-restore", "--id", target[1]}
	}},
	{"復原到已移除的目錄", func(t *testing.T) (string, []string) {
		f, target := chatDecision(t)
		lifecycle(t, exitOK, "memory-forget", target[:4])
		for _, dir := range []string{"decisions", "history"} {
			if err := os.Remove(filepath.Join(f.library, dir)); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
		}
		return f.library, []string{"memory-restore", "--id", target[1]}
	}},
	{"徹底刪除", func(t *testing.T) (string, []string) {
		library := newMemory(t)
		target, other := saved(t, "編輯器", "使用甲。"), saved(t, "字型", "使用乙。")
		lifecycle(t, exitOK, "memory-forget", other)
		return library, []string{"memory-purge", "--id", target[1], "--confirm", field(t, munin(t, exitNeedsConfirm, "memory-purge", "--id", target[1]), "範圍代碼：")}
	}},
	{"徹底刪除概覽與摘要", func(t *testing.T) (string, []string) {
		f := newImport(t)
		progress(t, f, "已完成")
		id := overviewOf(t, f, f.idA)[1]
		return f.library, []string{"memory-purge", "--id", id, "--confirm", field(t, munin(t, exitNeedsConfirm, "memory-purge", "--id", id), "範圍代碼：")}
	}},
	{"復原到經由連結共用的新目錄", sharedFolderScene},
}

// candidateScene 的候選與現值在不同的檔案，由使用者移到那裡。
func candidateScene(t *testing.T, decide string) (string, []string) {
	library := newMemory(t)
	munin(t, exitOK, "memory-policy", "--density", "balanced")
	saved(t, "編輯器", "使用甲。")
	remember(t, exitNeedsConfirm, "--basis", "inferred", "--source", "chat:synthetic-1", "--kind", "preference", "--scope", "global", "--title", "編輯器", "--body", "使用乙。")
	proposal := only(t, stored(t, library, "pending"))
	path := filepath.Join(library, "PREFERENCES.md")
	data := readFile(t, path)
	at := strings.LastIndex(data, "\n## ") + 1
	write(t, path, data[:at])
	write(t, filepath.Join(library, "preferences", "candidate.md"), data[at:])
	args := []string{"memory-pending", decide, "--id", proposal.ID, "--seen", proposal.Version()}
	if decide == "--accept" {
		args = append(args, "--current", only(t, stored(t, library, "active")).Version())
	}
	return library, args
}

// sceneRun 每次都由相同的檔案與相同的識別執行同一個命令。
type sceneRun struct {
	t      *testing.T
	home   string
	args   []string
	base   map[string]string
	links  map[string]string // 開始時是符號連結的檔案與它指向的完整路徑
	listed func(n int)       // 命令每一次列舉記憶庫的檔案之後呼叫，n 由 1 起算
	report testing.TB        // panic 回報的對象。只有驗證判準本身的測試會換掉，其餘都是 t
}

// tb 是 panic 回報的對象。
func (r sceneRun) tb() testing.TB {
	if r.report != nil {
		return r.report
	}
	return r.t
}

func newSceneRun(t *testing.T, s writeScene) sceneRun {
	t.Helper()
	library, args := s.prepare(t)
	write(t, filepath.Join(library, "notes.md"), "無關的筆記\n")
	home := filepath.Dir(library)
	r := sceneRun{t: t, home: home, args: args, base: snapshot(t, home), links: startLinks}
	startLinks = nil
	return r
}

// startLinks 是情境開始時的符號連結，由 prepare 指定，每次執行前才建立。
var startLinks map[string]string

// locked 表示命令正持有記憶庫的鎖。
func (r sceneRun) locked() bool { return libraryLocked(r.home) }

func libraryLocked(home string) bool {
	unlock, err := memory.TryLock(filepath.Join(home, ".munin", "library.lock"))
	if err == nil {
		unlock()
	}
	return err != nil
}

// calm 執行命令，panic 一律是測試失敗。safely 把 panic 轉成結束碼 -1，之後的判斷可能在看到它以前就略過這次結果，
// 例如預跑、外部動作沒有觸發的那一次，或只看特定命令結束碼的迴圈。
func calm(t testing.TB, args ...string) (code int, out string) {
	t.Helper()
	if code, out = safely(args...); code < 0 {
		t.Errorf("munin %q 發生 panic：\n%s", args, out)
	}
	return code, out
}

// outsideChange 是其他程式在命令列舉檔案之後的一次改動。
type outsideChange struct {
	library string
	args    []string
	change  func() error
	// stops 表示持有記憶庫鎖之後才改動時，命令一定要以非零的結束碼停止。只搬移內容而名稱與位置不變的改動，
	// 如果發生在命令讀取內容以前，命令可以依改動後的內容正確完成。
	stops bool
	// check 核對這次改動之後一定成立的事。held 表示改動時命令已持有記憶庫的鎖。
	check func(at, code int, out string, held bool)
}

// atEveryListing 在命令每一次列舉檔案之後各做一次改動，每次都由 scene 建立全新的情境。寫入完成之後的改動與命令結束後的相同，不在範圍內。
// 任何時點都不得 panic，至少要有一次以結束碼 1 停止並說明檔案被改過。命令讀取內容以前的改動也可能由既有的檢查拒絕，例如兩個檔案有相同的識別。
func atEveryListing(t *testing.T, scene func(t *testing.T) outsideChange) {
	t.Helper()
	stopped := 0
	for at, total := 0, 0; at <= total; at++ { // 第 0 次只計算列舉的次數
		c := scene(t)
		listing, write := memory.AfterListing, memory.BeforeWrite
		calls, written, changed, held := 0, false, false, false
		memory.BeforeWrite = func(path string, _ bool) error {
			written = written || strings.HasPrefix(path, c.library+string(filepath.Separator))
			return nil
		}
		memory.AfterListing = func(string) {
			if calls++; calls != at || written {
				return
			}
			changed, held = true, libraryLocked(filepath.Dir(c.library))
			if err := c.change(); err != nil {
				t.Fatal(err)
			}
		}
		code, out := calm(t, c.args...)
		memory.AfterListing, memory.BeforeWrite = listing, write
		if at == 0 {
			total = calls
			continue
		}
		if !changed || code < 0 {
			continue
		}
		normal := code == exitFailed && strings.Contains(out, "被其他程式改過")
		if held && normal {
			stopped++
		}
		if held && c.stops && code == exitOK {
			t.Errorf("第 %d 次列舉之後改動（已持有記憶庫的鎖），命令沒有停止：\n%s", at, out)
		}
		c.check(at, code, out, held)
	}
	if stopped == 0 {
		t.Error("沒有一次因為被其他程式改過而停止")
	}
}

// stillReads 回報成功之後仍提供 text 的讀取命令。
func stillReads(t *testing.T, text string) (served []string) {
	t.Helper()
	for _, read := range [][]string{{"memory-read"}, {"memory-search", "--deep", text}} {
		if strings.Contains(munin(t, exitOK, read...), text) {
			served = append(served, read[0])
		}
	}
	return served
}

// forgetOrPurge 是遺忘或已確認的徹底刪除的參數，target 是 saved 的結果。
func forgetOrPurge(t *testing.T, command string, target []string) []string {
	t.Helper()
	if command == "memory-forget" {
		return append([]string{command}, target...)
	}
	return []string{command, "--id", target[1], "--confirm", field(t, munin(t, exitNeedsConfirm, command, "--id", target[1]), "範圍代碼：")}
}

// sharedFolderScene 復原現值與一併停用的候選。它們原本在 left/batch 與 right/batch，現在 right 是指向 left 的連結，
// 兩個檔案因此經由不同的名稱寫進同一個新建的目錄。
func sharedFolderScene(t *testing.T) (library string, args []string) {
	library, _ = candidateScene(t, "--accept")
	current := only(t, stored(t, library, "active"))
	left, right := filepath.Join(library, "left"), filepath.Join(library, "right")
	one, two := filepath.Join(left, "batch", "one.md"), filepath.Join(right, "batch", "two.md")
	must := func(errs ...error) {
		t.Helper()
		if err := errors.Join(errs...); err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Dir(one), 0o700), os.MkdirAll(filepath.Dir(two), 0o700))
	must(os.Rename(filepath.Join(library, "PREFERENCES.md"), one), os.Rename(filepath.Join(library, "preferences", "candidate.md"), two))
	raw := readFile(t, one)
	write(t, one, raw[strings.Index(raw, "## "):])
	munin(t, exitOK, "memory-forget", "--id", current.ID, "--seen", current.Version())
	for _, path := range []string{one, two} {
		os.Remove(path) // 已經沒有內容的檔案可能還在
		must(os.Remove(filepath.Dir(path)))
	}
	must(os.Remove(right))
	startLinks = map[string]string{"agents-memory/right": left}
	return library, []string{"memory-restore", "--id", current.ID}
}

func (r sceneRun) path(name string) string { return filepath.Join(r.home, filepath.FromSlash(name)) }

// reset 放回開始時的檔案。先移除連結與特殊檔案，才不會寫到別處，也不會讀取具名管道。
func (r sceneRun) reset() {
	r.t.Helper()
	for name, entry := range look(r.t, r.home) {
		if name, special := strings.CutSuffix(name, "@"); special || strings.HasSuffix(name, "/") && r.base[strings.TrimSuffix(name, "/")] != entry {
			if err := os.RemoveAll(r.path(name)); err != nil {
				r.t.Fatal(err)
			}
		}
	}
	restore(r.t, r.home, r.base)
	for name, dest := range r.links {
		os.Remove(r.path(name)) // 另一個名稱開始時沒有檔案
		if err := os.Symlink(dest, r.path(name)); err != nil {
			r.t.Fatal("無法建立符號連結", name, err)
		}
	}
}

// sameFile 是開始時與 name 指到同一個檔案的其他名稱，含實際的檔案。name 不是連結時沒有。
func (r sceneRun) sameFile(name string) (names []string) {
	dest, linked := r.links[name]
	if !linked {
		return nil
	}
	real, _ := filepath.Rel(r.home, dest)
	names = append(names, filepath.ToSlash(real))
	for other, to := range r.links {
		if to == dest && other != name {
			names = append(names, other)
		}
	}
	return names
}

// play 在每次寫入或移除以前呼叫 hook，n 由 1 起算。
func (r sceneRun) play(hook func(n int) error) (code int, out string, after map[string]string, writes int) {
	r.t.Helper()
	r.reset()
	cryptotest.SetGlobalRandom(r.t, 13)
	old, inside := memory.BeforeWrite, false
	defer func() { memory.BeforeWrite = old }()
	memory.BeforeWrite = func(string, bool) error {
		if inside {
			return nil
		}
		inside = true
		defer func() { inside = false }()
		writes++
		return hook(writes)
	}
	lists, listing := 0, memory.AfterListing
	defer func() { memory.AfterListing = listing }()
	memory.AfterListing = func(string) {
		if lists++; r.listed != nil && !inside {
			inside = true
			defer func() { inside = false }()
			r.listed(lists)
		}
	}
	code, out = calm(r.tb(), r.args...)
	memory.AfterListing = listing
	return code, out, look(r.t, r.home), writes
}

const pipeEntry = "具名管道"

// look 與 snapshot 相同，另以「名稱@」記下符號連結的指向與特殊檔案，不讀取特殊檔案。
func look(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == root {
			return err
		}
		name, _ := filepath.Rel(root, path)
		name = filepath.ToSlash(name)
		switch {
		case d.IsDir():
			files[name+"/"] = ""
			return nil
		case d.Type()&fs.ModeSymlink != 0:
			if files[name+"@"], err = os.Readlink(path); err != nil {
				return err
			}
			if info, err := os.Stat(path); err == nil && info.IsDir() { // 連結的目錄只記下指向
				return nil
			}
		case !d.Type().IsRegular():
			files[name+"@"] = pipeEntry
			return nil
		}
		if runtime.GOOS == "windows" && strings.HasSuffix(name, ".lock") { // 與 snapshot 相同
			files[name] = ""
			return nil
		}
		data, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) { // 失效的連結
			return nil
		}
		files[name] = string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func inLibrary(files map[string]string) map[string]string {
	files = maps.Clone(files)
	maps.DeleteFunc(files, func(name, _ string) bool { return !strings.HasPrefix(name, "agents-memory/") })
	return files
}

const (
	spareName    = "agents-memory/spare.txt"  // 外部動作另外建立的檔案
	linkedName   = "agents-memory/linked.txt" // 開始時的連結所指向的檔案
	existingText = "既有的文字\n"
)

// outsideAction 是其他程式在命令執行期間的一個動作。
type outsideAction struct {
	name string
	// act 執行動作，沒有適用的對象時為 false。
	act func(r sceneRun, target string) bool
	// want 將動作的結果加進 files，也就是沒有這個動作時的檔案。
	want func(r sceneRun, files map[string]string, target string)
	ends bool // 動作之後目標不再有內容
}

func (r sceneRun) kind(name string) fs.FileMode {
	info, err := os.Lstat(r.path(name))
	if err != nil {
		return fs.ModeIrregular
	}
	return info.Mode().Type()
}

func (r sceneRun) must(errs ...error) bool {
	r.t.Helper()
	if err := errors.Join(errs...); err != nil {
		r.t.Fatal(err)
	}
	return true
}

func (r sceneRun) symlink(dest, name string) bool {
	r.t.Helper()
	return r.must(os.MkdirAll(filepath.Dir(r.path(name)), 0o700), os.Symlink(dest, r.path(name)))
}

// stopPipe 是目前的具名管道，由 TestExternalEditsAreNeverLost 結束。
var stopPipe func() bool

// heldFolders 表示命令新建的目錄在它結束以前都開著，其他程式不能搬走。
const heldFolders = runtime.GOOS == "windows"

// copied 是外部動作放進新目錄的檔案。
var copied map[string]string

var outsideActions = []outsideAction{
	{"新增文字", func(r sceneRun, target string) bool {
		if kind := r.kind(target); kind.IsDir() || kind&fs.ModeNamedPipe != 0 {
			return false
		}
		data, _ := os.ReadFile(r.path(target))
		write(r.t, r.path(target), string(data)+"\n"+externalLine+"\n")
		return true
	}, func(r sceneRun, files map[string]string, target string) {
		files[target] += "\n" + externalLine + "\n"
		for _, name := range r.sameFile(target) {
			files[name] = files[target]
		}
	}, false},
	{"移除檔案", func(r sceneRun, target string) bool {
		return r.kind(target)&fs.ModeIrregular == 0 && r.must(os.Remove(r.path(target)))
	}, func(_ sceneRun, files map[string]string, target string) {
		delete(files, target)
		delete(files, target+"@")
	}, true},
	{"一般檔案換成內容相同的連結", func(r sceneRun, target string) bool {
		return r.kind(target).IsRegular() && r.must(os.Rename(r.path(target), r.path(spareName))) && r.symlink(r.path(spareName), target)
	}, func(r sceneRun, files map[string]string, target string) {
		files[target+"@"], files[spareName] = r.path(spareName), files[target]
	}, false},
	{"一般檔案換成具名管道", func(r sceneRun, target string) bool {
		if !hasPipes || !r.kind(target).IsRegular() {
			return false
		}
		r.must(os.Remove(r.path(target)))
		stopPipe = makePipe(r.t, r.path(target))
		return true
	}, func(_ sceneRun, files map[string]string, target string) {
		delete(files, target)
		files[target+"@"] = pipeEntry
	}, true},
	{"一般檔案換成目錄", func(r sceneRun, target string) bool {
		return r.kind(target).IsRegular() && r.must(os.Remove(r.path(target)), os.Mkdir(r.path(target), 0o700))
	}, func(_ sceneRun, files map[string]string, target string) {
		delete(files, target)
		files[target+"/"] = ""
	}, true},
	{"原本沒有而建立失效的連結", func(r sceneRun, target string) bool {
		return r.kind(target)&fs.ModeIrregular != 0 && r.symlink("missing-target", target)
	}, func(_ sceneRun, files map[string]string, target string) {
		files[target+"@"] = "missing-target"
	}, false},
	{"原本沒有而建立連到既有檔案的連結", func(r sceneRun, target string) bool {
		if r.kind(target)&fs.ModeIrregular == 0 {
			return false
		}
		write(r.t, r.path(spareName), existingText)
		return r.symlink(r.path(spareName), target)
	}, func(r sceneRun, files map[string]string, target string) {
		files[target+"@"] = r.path(spareName)
		files[target] += existingText
		files[spareName] = files[target]
	}, false},
	{"連結換成內容相同的一般檔案", func(r sceneRun, target string) bool {
		if r.kind(target)&fs.ModeSymlink == 0 {
			return false
		}
		data := readFile(r.t, r.path(target))
		r.must(os.Remove(r.path(target)))
		write(r.t, r.path(target), data)
		return true
	}, func(_ sceneRun, files map[string]string, target string) {
		delete(files, target+"@")
	}, false},
	{"連結改指到內容相同的另一個檔案", func(r sceneRun, target string) bool {
		if r.kind(target)&fs.ModeSymlink == 0 {
			return false
		}
		write(r.t, r.path(spareName), readFile(r.t, r.path(target)))
		return r.must(os.Remove(r.path(target))) && r.symlink(r.path(spareName), target)
	}, func(r sceneRun, files map[string]string, target string) {
		files[target+"@"], files[spareName] = r.path(spareName), files[target]
	}, false},
	{"新建的目錄換成另一個空目錄", func(r sceneRun, target string) bool {
		if _, old := r.base[target]; heldFolders || old || !strings.HasSuffix(target, "/") || !r.kind(target).IsDir() {
			return false
		}
		return r.must(os.Rename(r.path(target), r.path("away")), os.Mkdir(r.path(target), 0o700))
	}, func(_ sceneRun, files map[string]string, target string) {
		maps.DeleteFunc(files, func(name, _ string) bool { return strings.HasPrefix(name, target) })
		files[target] = ""
	}, true},
	{"寫入後，新建的目錄換成內含相同檔案的另一個目錄", func(r sceneRun, target string) bool {
		if _, old := r.base[target]; heldFolders || old || !strings.HasSuffix(target, "/") || !r.kind(target).IsDir() {
			return false
		}
		entries, err := os.ReadDir(r.path(target))
		r.must(err)
		files := map[string]string{}
		for _, e := range entries {
			if e.Type().IsRegular() && strings.HasSuffix(e.Name(), ".md") {
				files[target+e.Name()] = readFile(r.t, r.path(target+e.Name()))
			}
		}
		if len(files) == 0 {
			return false
		}
		r.must(os.Rename(r.path(target), r.path("away")), os.Mkdir(r.path(target), 0o700))
		for name, text := range files {
			write(r.t, r.path(name), text)
		}
		copied = files
		return true
	}, func(_ sceneRun, files map[string]string, target string) {
		maps.DeleteFunc(files, func(name, _ string) bool { return strings.HasPrefix(name, target) })
		files[target] = ""
		maps.Copy(files, copied)
	}, false},
}

// 在每一個寫入點，對這次會改變的每一個檔案、新建的目錄與一個無關的檔案，各做一次外部的動作，同時或之後另有寫入失敗。
// 檔案開始時是符號連結的情況另做一輪。
func TestExternalEditsAreNeverLost(t *testing.T) {
	seen, kinds, wrong, ran, skipped := map[string]int{}, map[string]int{}, map[string]int{}, map[string]int{}, map[string]int{}
	for _, s := range writeScenes {
		t.Run(s.name, func(t *testing.T) {
			r := newSceneRun(t, s)
			for _, target := range r.injectEverywhere(seen, kinds, wrong) {
				if _, old := r.base[target]; !old || strings.HasSuffix(target, "/") {
					continue
				}
				dir, elsewhere := path.Dir(target), "agents-memory/preferences/linked-real.md"
				if dir == path.Dir(elsewhere) {
					elsewhere = "agents-memory/linked-real.md"
				}
				for _, form := range []struct{ name, real, second string }{
					{"目標不是 Markdown", linkedName, ""},
					{"目標在同一個目錄而不是 Markdown", dir + "/linked-same.txt", ""},
					{"目標是同一個目錄的 Markdown", dir + "/linked-real.md", ""},
					{"目標是另一個目錄的 Markdown", elsewhere, ""},
					{"兩個名稱指到同一個檔案", linkedName, dir + "/second-name.md"},
				} {
					linked, only := r, []string{target}
					linked.base = maps.Clone(r.base)
					linked.base[form.real], linked.base[path.Dir(form.real)+"/"] = r.base[target], ""
					linked.links = map[string]string{target: r.path(form.real)}
					maps.Copy(linked.links, r.links)
					if form.second != "" {
						linked.links[form.second], only = r.path(form.real), append(only, form.second)
					}
					linked.args = slices.Clone(r.args)
					linked.reset()
					code := exitOK
					if i := slices.Index(r.args, "--confirm"); r.args[0] == "memory-purge" { // 範圍含檔案的位置，因此代碼不同
						out := ""
						if code, out = calm(t, r.args[:i]...); code == exitNeedsConfirm {
							linked.args[i+1], code = field(t, out, "範圍代碼："), exitOK
						}
					}
					var out string
					if code == exitOK {
						code, out, _, _ = linked.play(func(int) error { return nil })
					}
					if code != exitOK { // 這個位置的 Markdown 另有規則，例如專案概覽與每日摘要的檔名
						skipped[form.name]++
						t.Logf("略過 %s（%s）：結束碼 %d，%.300s", form.name, target, code, out)
						continue
					}
					ran[form.name]++
					ran[s.name+"／"+form.name]++
					linked.injectEverywhere(seen, kinds, wrong, only...)
				}
			}
			r.reset()
		})
	}
	t.Log(seen)
	t.Log("開始時是連結的各種寫法，可以執行的檔案數", ran, "命令不接受而略過", skipped)
	for _, must := range []string{"遺忘一筆", "徹底刪除"} { // Reviewer B 第 19 輪的反例 A
		for _, form := range []string{"目標是另一個目錄的 Markdown", "兩個名稱指到同一個檔案"} {
			if ran[must+"／"+form] == 0 {
				t.Error("沒有測到", must, form)
			}
		}
	}
	t.Log("各動作的次數", kinds)
	t.Log("各動作的不符", wrong)
	if seen["成功"] == 0 || seen["失敗而沒有變更"] == 0 || seen["失敗而沒有完全還原"] == 0 || seen["遺忘成功後讀取"] == 0 {
		t.Error("每種結果都要測到")
	}
	for _, a := range outsideActions {
		if kinds[a.name] == 0 && (hasPipes || a.name != "一般檔案換成具名管道") && !(heldFolders && strings.Contains(a.name, "新建的目錄")) {
			t.Error("沒有測到", a.name)
		}
	}
}

// injectEverywhere 列舉全部外部動作，回傳這次會改變的檔案與新建的目錄。only 不為空字串時只對它執行。
func (r sceneRun) injectEverywhere(seen, kinds, wrong map[string]int, only ...string) (targets []string) {
	t := r.t
	t.Helper()
	var held, started []bool // 每一次列舉時，命令是否已持有記憶庫的鎖、是否已開始寫入
	first, wrote := r, false
	first.listed = func(int) { held, started = append(held, r.locked()), append(started, wrote) }
	code, out, clean, points := first.play(func(int) error { wrote = true; return nil })
	if code != exitOK || points == 0 || maps.Equal(inLibrary(r.base), inLibrary(clean)) {
		t.Fatalf("munin %q 應成功並改變記憶庫，結束碼 %d，寫入 %d 次：\n%s", r.args, code, points, out)
	}
	if gone[r.args[0]] != "" { // 判準本身要看得到遺忘以前的內容
		r.reset()
		served := strings.Join(r.stillServed(clean, nil), "\n")
		// 概覽的檔案是連到其他目錄的連結時，一般讀取不提供那裡的進度，只有搜尋找得到。
		if only == nil && !strings.Contains(served, "memory-read") && !strings.Contains(served, "memory-history") || !strings.Contains(served, "memory-search --deep") {
			t.Fatalf("遺忘以前應讀得到，開始時的連結 %v：%q", r.links, served)
		}
		if !strings.Contains(served, "memory-read") && !strings.Contains(served, "memory-history") {
			seen["這種寫法在遺忘以前只有搜尋讀得到"]++
		}
	}
	for name, text := range inLibrary(clean) {
		if old, ok := r.base[name]; !strings.HasSuffix(name, "@") && (!ok || old != text) {
			targets = append(targets, name)
		}
	}
	for name := range inLibrary(r.base) {
		if _, ok := clean[name]; !strings.HasSuffix(name, "/") && !ok {
			targets = append(targets, name)
		}
	}
	slices.Sort(targets)
	tries := append(slices.Clone(targets), "agents-memory/notes.md")
	if only != nil {
		tries = only
	}
	for _, target := range tries {
		for _, action := range outsideActions {
			if strings.HasSuffix(target, "/") != strings.Contains(action.name, "新建的目錄") {
				continue
			}
			// try 在第 listing 次列舉之後（讀取與準備之間），或第 at 次寫入以前，執行外部動作。
			try := func(listing, at, from int, how string) {
				did, done, began := false, false, time.Now()
				act := func() {
					now, there := look(t, r.home)[target]
					want, kept := clean[target]
					done = there == kept && now == want
					did = action.act(r, target)
				}
				run := r
				run.listed = func(n int) {
					if n == listing {
						act()
					}
				}
				code, out, after, _ := run.play(func(n int) error {
					if listing == 0 && n == at {
						act()
					}
					if from <= points && (n == from || n > from && how == onwards) {
						return errors.New("測試：磁碟不能寫入")
					}
					return nil
				})
				if !did {
					return
				}
				if listing > 0 {
					seen["其中在讀取與準備之間"]++
				}
				seen["執行"]++
				kinds[action.name]++
				problem := r.problem(clean, after, target, action, done, listing > 0, listing > 0 && started[listing-1], code, out, seen)
				if stopPipe != nil && problem == "" { // 鎖已釋放，之後的命令能照常執行
					other := preference("之後的命令", "照常執行。")
					if strings.HasSuffix(target, "/PREFERENCES.md") {
						other = []string{"--basis", "requested", "--kind", "decision", "--scope", "global", "--title", "之後的命令", "--body", "照常執行。"}
					}
					if code, out := calm(t, append([]string{"memory-write"}, other...)...); code != exitOK {
						problem = fmt.Sprintf("之後的命令不能執行，結束碼 %d：\n%s", code, out)
					}
				}
				if stopPipe != nil {
					if stopPipe() {
						problem = "讀取具名管道而等待\n" + problem
					}
					stopPipe = nil
				}
				limit := 5 * time.Second
				if runtime.GOOS == "windows" { // 每個命令較慢
					limit = time.Minute
				}
				if took := time.Since(began); took > limit {
					problem = fmt.Sprintf("花了 %v\n%s", took, problem)
				}
				if problem != "" {
					seen["不符"]++
					wrong[action.name]++
					t.Errorf("第 %d 次列舉之後、第 %d 次寫入時%s（%s），第 %d 次起寫入失敗（%s，共 %d 次），開始時的連結 %v：%s\n結束碼 %d\n%s", listing, at, action.name, target, from, how, points, r.links, problem, code, out)
				}
			}
			for at := 1; at <= points; at++ {
				for from := at; from <= points+1; from++ { // points+1 表示沒有寫入失敗
					for _, how := range []string{once, onwards} {
						if from <= points || how == once {
							try(0, at, from, how)
						}
					}
				}
			}
			for n, locked := range held { // 持鎖以前的改動，命令看到的就是改動後的狀態
				if locked {
					try(n+1, 0, points+1, once)
				}
			}
		}
	}
	return targets
}

// problem 說明結果哪裡不對，沒有問題時為空字串。done 表示外部動作以前，目標已是命令完成後的內容。
// early 表示外部動作在命令讀取內容以前。命令讀到的就是改動後的狀態，結果不一定是原本的結果加上改動，例如加在條目內的文字會隨條目移出，
// 因此只核對不論何時都成立的事：外部的目錄項目還在、不留暫存檔、遺忘與徹底刪除成功後讀不到那一筆。
// started 表示那一次列舉時命令已經開始寫入。寫入完成之後的改動與命令結束後的相同，命令的回報不必反映它。
func (r sceneRun) problem(clean, after map[string]string, target string, action outsideAction, done, early, started bool, code int, out string, seen map[string]int) string {
	want := func(files map[string]string) map[string]string { // files 加上外部的動作
		files = inLibrary(files)
		for name, dest := range r.links {
			files[name+"@"] = dest
			if text, ok := files[r.sameFile(name)[0]]; ok {
				files[name] = text
			}
		}
		action.want(r, files, target)
		for name := range maps.Clone(files) {
			for dir := path.Dir(strings.TrimSuffix(name, "/")); dir != "."; dir = path.Dir(dir) {
				files[dir+"/"] = ""
			}
		}
		return files
	}
	if code < 0 { // safely 把 panic 轉成 -1，不能當成一般的非零結束碼略過
		return "命令發生 panic，沒有正常回報"
	}
	now := inLibrary(after)
	now["agents-memory/"] = ""
	left := map[string]string{} // 外部動作留下的目錄項目
	if action.want(r, left, target); action.ends && now[target] != "" {
		return "使用者移除或換掉的檔案又出現"
	}
	for name, entry := range left {
		if got, ok := now[name]; (strings.HasSuffix(name, "@") || strings.HasSuffix(name, "/")) && (!ok || got != entry) {
			return "使用者建立的 " + name + " 消失或改變"
		}
	}
	if action.name == "新增文字" && !early && !strings.Contains(now[target], externalLine) {
		return "使用者新增的文字消失"
	}
	if strings.Contains(action.name, "內含相同檔案") {
		for name, text := range copied {
			if got, ok := now[name]; !ok || got != text {
				return "使用者放進新目錄的 " + name + " 消失或改變"
			}
		}
	}
	for name := range now {
		if _, old := r.base[name]; !old && strings.Contains(path.Base(name), ".md.") {
			return "留下暫存檔 " + name
		}
	}
	for name := range after {
		if strings.HasPrefix(name, "away/") && strings.Contains(path.Base(name), ".md.") {
			return "在使用者搬走的目錄留下暫存檔 " + name
		}
	}
	switch {
	case early:
		seen["讀取內容以前的改動，只核對一定成立的事"]++
		// 外部新增的文字不是留在記憶庫，就是隨條目移進復原紀錄。
		if action.name == "新增文字" && !strings.Contains(strings.Join(slices.Collect(maps.Values(now)), "\n")+after[recordName], externalLine) {
			return "使用者新增的文字不在記憶庫，也不在復原紀錄"
		}
		switch {
		case strings.Contains(out, "有使用者的改動，整筆保留"): // 文字加在每日摘要內，命令依說明保留那一筆並列出
			seen["其中依說明保留使用者改過的摘要"]++
		case code == exitOK:
			if what := gone[r.args[0]]; what != "" {
				seen[what+"成功後讀取"]++
				if served := r.stillServed(clean, now); served != nil {
					return fmt.Sprintf("%s成功後仍提供那一筆：%q", what, served)
				}
			}
		case code == exitNeedsConfirm: // 版本已經不同，命令依說明把這次的內容另存為待確認
			seen["其中因版本不同而另存待確認"]++
		case !started && !strings.Contains(out, "未能全部還原") && !strings.Contains(out, "沒有寫入") && !strings.Contains(out, "無法寫入"):
			seen["其中失敗而沒有變更"]++
			if expected := want(r.base); !maps.Equal(expected, now) {
				return "沒有說明已有變更，實際不同：\n" + changes(expected, now)
			}
		}
	case code == exitOK:
		seen["成功"]++
		if text, kept := clean[target]; action.ends && !done && (!kept || text != r.base[target]) && target != "agents-memory/notes.md" {
			return "回報成功，但外部的動作在寫入以前，沒有寫入結果"
		}
		if _, rest, ok := strings.Cut(out, "修正以前查不到也不更新："); ok { // 這個檔案沒有寫入，而且已經說明
			if line, _, _ := strings.Cut(rest, "\n"); strings.Contains(line, strings.TrimPrefix(target, "agents-memory/")) {
				clean = maps.Clone(clean)
				delete(clean, target)
			}
		}
		expected := want(clean)
		same := r.sameFile(target)
		if dest, linked := r.links[target]; linked && now[same[0]] == r.base[same[0]] && expected[target+"@"] != dest {
			for _, name := range same { // 命令讀取以前就換掉，因此原本的目標不變
				expected[name] = r.base[same[0]]
			}
		}
		for _, files := range []map[string]string{expected, now} { // 在命令讀取以前改寫的，新內容會接在它之後
			for _, name := range append(same, target, spareName) {
				if text, ok := files[name]; ok {
					files[name] = sortedLines(text)
				}
			}
		}
		if !maps.Equal(expected, now) {
			return "成功時應是原本的結果加上外部的改寫：\n" + changes(expected, now)
		}
		if what := gone[r.args[0]]; what != "" {
			seen[what+"成功後讀取"]++
			if served := r.stillServed(clean, now); served != nil {
				return fmt.Sprintf("%s成功後仍提供那一筆：%q", what, served)
			}
		}
	case !strings.Contains(out, "未能全部還原") && !strings.Contains(out, "沒有寫入") && !strings.Contains(out, "無法寫入"):
		seen["失敗而沒有變更"]++
		if expected := want(r.base); !maps.Equal(expected, now) {
			return "沒有說明已有變更，實際不同：\n" + changes(expected, now)
		}
	default:
		seen["失敗而沒有完全還原"]++
		if strings.Contains(out, "既有內容未變更") {
			return "已說明有變更，又回報沒有變更"
		}
		if r.args[0] == "memory-purge" { // 使用者已確認移除
			return ""
		}
		kept := strings.Join(slices.Collect(maps.Values(now)), "\n") + after[recordName]
		for name, text := range inLibrary(r.base) {
			for _, e := range memory.ParseDocument([]byte(text)).Entries() {
				if name != target && !slices.Contains(r.sameFile(target), name) && !strings.Contains(kept, e.ID) {
					return "條目消失而且沒有復原的依據：" + e.Title
				}
			}
		}
	}
	return ""
}

// gone 是命令成功後，任何名稱與任何讀取路徑都不得再提供那一筆的命令。
var gone = map[string]string{"memory-forget": "遺忘", "memory-purge": "徹底刪除"}

// stillServed 列出遺忘或徹底刪除之後仍提供那一筆的檔案名稱與命令，每一條讀取與匯入的路徑都要執行。now 是之後的全部檔案，含連結的每一個名稱。
func (r sceneRun) stillServed(clean, now map[string]string) (served []string) {
	left := strings.Join(slices.Collect(maps.Values(inLibrary(clean))), "\n")
	contexts := [][]string{nil}
	var gone, words []string
	commands := [][]string{{"memory-pending"}, {"memory-import"}}
	for _, text := range inLibrary(r.base) {
		for _, e := range memory.ParseDocument([]byte(text)).Entries() {
			if strings.Contains(left, e.ID) {
				continue
			}
			gone, words = append(gone, e.ID), append(words, e.Title)
			for line := range strings.Lines(e.Body) {
				if line = strings.Trim(line, "- \n"); line != "" && !strings.HasPrefix(line, "來源：") && !strings.Contains(left, line) {
					gone, words = append(gone, line), append(words, line)
				}
			}
			for _, scope := range e.Scope {
				if id, ok := strings.CutPrefix(scope, "project:"); ok {
					contexts = append(contexts, []string{"--project", id})
				}
			}
			for _, source := range e.Sources {
				if id, _, _ := strings.Cut(source, "@"); strings.HasPrefix(id, "claude-chat:") {
					commands = append(commands, []string{"memory-history", id})
				}
			}
		}
	}
	for _, context := range contexts {
		commands = append(commands, slices.Concat([]string{"memory-read", "--budget", "100000"}, context))
		for _, word := range words {
			commands = append(commands, slices.Concat([]string{"memory-search"}, context, []string{word}), slices.Concat([]string{"memory-search", "--deep", "--budget", "100000"}, context, []string{word}))
		}
	}
	for name, text := range now {
		if slices.ContainsFunc(gone, func(piece string) bool { return strings.Contains(text, piece) }) {
			served = append(served, "檔案 "+name)
		}
	}
	for _, args := range commands {
		// panic 由 calm 直接記為測試失敗，不放進回傳的清單：清單中的文字會被預跑當成「讀得到」，也可能被當成一般的不符。
		code, out := calm(r.tb(), args...)
		if code < 0 {
			continue
		}
		out = strings.ReplaceAll(out, args[len(args)-1], "") // 命令會重複查詢的文字
		if args[0] == "memory-history" && code == exitOK || slices.ContainsFunc(gone, func(text string) bool { return strings.Contains(out, text) }) {
			served = append(served, strings.Join(args, " "))
		}
	}
	return served
}

func sortedLines(text string) string {
	lines := slices.DeleteFunc(strings.Split(text, "\n"), func(line string) bool { return line == "" })
	slices.Sort(lines)
	return strings.Join(lines, "\n")
}

// Reviewer B 的三個重現（B24）與目錄的還原（B26）。
func TestLateFailuresKeepExternalEdits(t *testing.T) {
	const note = "\n## 手動新增\n此行必須保留\n"
	// during 在保存或移除復原紀錄以前另加手寫段落，fail 時那一次寫入失敗。
	during := func(t *testing.T, library string, fail bool, args ...string) (code int, out string) {
		t.Helper()
		path, hit, old := filepath.Join(library, "PREFERENCES.md"), false, memory.BeforeWrite
		defer func() { memory.BeforeWrite = old }()
		memory.BeforeWrite = func(at string, _ bool) error {
			if hit || filepath.Base(at) != "forgotten.json" {
				return nil
			}
			hit = true
			write(t, path, readFile(t, path)+note)
			if fail {
				return errors.New("測試：磁碟不能寫入")
			}
			return nil
		}
		code, out = calm(t, args...)
		if !hit {
			t.Fatal("沒有經過預期的寫入")
		}
		if !strings.HasSuffix(readFile(t, path), note) {
			t.Errorf("手寫段落消失，結束碼 %d：\n%s", code, out)
		}
		return code, out
	}
	t.Run("遺忘", func(t *testing.T) {
		library := newMemory(t)
		target := saved(t, "甲", "舊文字甲")
		record := filepath.Join(filepath.Dir(library), ".munin")
		before := snapshot(t, record)
		code, out := during(t, library, false, append([]string{"memory-forget"}, target...)...)
		if code != exitFailed {
			t.Errorf("結束碼 %d，預期 %d", code, exitFailed)
		}
		wantContains(t, out, "PREFERENCES.md", "被其他程式改過", "既有內容未變更")
		wantSame(t, before, snapshot(t, record))
		lifecycle(t, exitOK, "memory-forget", target) // 重新執行就能完成
		wantContains(t, readFile(t, filepath.Join(library, "PREFERENCES.md")), "此行必須保留")
	})
	for _, name := range []string{"復原", "徹底刪除"} {
		t.Run(name, func(t *testing.T) {
			library := newMemory(t)
			a, b := saved(t, "甲", "舊文字甲"), saved(t, "乙", "舊文字乙")
			lifecycle(t, exitOK, "memory-forget", b)
			args := []string{"memory-restore", "--id", b[1]}
			if name == "徹底刪除" {
				args = []string{"memory-purge", "--id", a[1], "--confirm", field(t, munin(t, exitNeedsConfirm, "memory-purge", "--id", a[1]), "範圍代碼：")}
			}
			record := forgottenFile(library)
			before := readFile(t, record)
			code, out := during(t, library, true, args...)
			if code != exitFailed {
				t.Errorf("結束碼 %d，預期 %d", code, exitFailed)
			}
			wantContains(t, out, "未能全部還原", "PREFERENCES.md", "部分檔案可能已變更")
			wantLacks(t, out, "既有內容未變更")
			wantText(t, before, readFile(t, record)) // 復原的依據仍在
		})
	}
	t.Run("新建的目錄", func(t *testing.T) {
		f, target := chatDecision(t)
		lifecycle(t, exitOK, "memory-forget", target[:4])
		for _, dir := range []string{"decisions", "history"} {
			if err := os.Remove(filepath.Join(f.library, dir)); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
		}
		before := snapshot(t, f.home)
		old := memory.BeforeWrite
		defer func() { memory.BeforeWrite = old }()
		memory.BeforeWrite = func(path string, remove bool) error {
			if remove && filepath.Base(path) == "forgotten.json" {
				return errors.New("測試：磁碟不能寫入")
			}
			return nil
		}
		wantContains(t, munin(t, exitFailed, "memory-restore", "--id", target[1]), "既有內容未變更")
		wantSame(t, before, snapshot(t, f.home))
	})
}

// 使用者的編輯器把符號連結換成一般檔案時，原本的目標沒有改變，但使用者的新內容在連結的位置。
func TestReplacedLinksAreExternalEdits(t *testing.T) {
	library := newMemory(t)
	target := saved(t, "甲", "舊文字甲")
	path, real := filepath.Join(library, "PREFERENCES.md"), filepath.Join(library, "preferences", "real.txt")
	if os.MkdirAll(filepath.Dir(real), 0o700) != nil || os.Rename(path, real) != nil || os.Symlink(real, path) != nil {
		t.Skip("無法建立符號連結")
	}
	old, before := memory.BeforeWrite, readFile(t, real)
	defer func() { memory.BeforeWrite = old }()
	memory.BeforeWrite = func(at string, _ bool) error {
		if filepath.Base(at) == "forgotten.json" {
			if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
				os.Remove(path)
				write(t, path, before+externalLine)
			}
		}
		return nil
	}
	wantContains(t, munin(t, exitFailed, append([]string{"memory-forget"}, target...)...), "被其他程式改過")
	wantText(t, before, readFile(t, real))
	wantText(t, before+externalLine, readFile(t, path))
}

// Reviewer B 第 18 輪的重現：保存復原紀錄時，要遺忘的檔案被換成另一種目錄項目（B24 反例 A、B27）。
func TestForgettingStopsWhenTheEntryIsReplaced(t *testing.T) {
	for _, name := range []string{"目錄", "具名管道", "連結換成內容相同的一般檔案", "一般檔案換成內容相同的連結", "失效的連結", "只改時間與權限"} {
		t.Run(name, func(t *testing.T) {
			if name == "具名管道" && !hasPipes {
				t.Skip("沒有具名管道的檔案")
			}
			library := newMemory(t)
			target := saved(t, "合成標題", "合成正文")
			path, real := filepath.Join(library, "PREFERENCES.md"), filepath.Join(library, "preferences", "real.txt")
			before := readFile(t, path)
			if name == "連結換成內容相同的一般檔案" && (os.MkdirAll(filepath.Dir(real), 0o700) != nil || os.Rename(path, real) != nil || os.Symlink(real, path) != nil) {
				t.Skip("無法建立符號連結")
			}
			var stop func() bool
			old, hit := memory.BeforeWrite, false
			defer func() { memory.BeforeWrite = old }()
			memory.BeforeWrite = func(at string, _ bool) error {
				if hit || filepath.Base(at) != "forgotten.json" {
					return nil
				}
				hit = true
				if name == "只改時間與權限" {
					return errors.Join(os.Chmod(path, 0o640), os.Chtimes(path, time.Unix(1000, 0), time.Unix(1000, 0)))
				}
				if name == "一般檔案換成內容相同的連結" {
					return errors.Join(os.MkdirAll(filepath.Dir(real), 0o700), os.Rename(path, real), os.Symlink(real, path))
				}
				if err := os.Remove(path); err != nil {
					return err
				}
				switch name {
				case "目錄":
					return os.Mkdir(path, 0o700)
				case "具名管道":
					stop = makePipe(t, path)
				case "失效的連結":
					return os.Symlink("absent.txt", path)
				default:
					write(t, path, before)
				}
				return nil
			}
			code, out := calm(t, append([]string{"memory-forget"}, target...)...)
			if stop != nil && stop() {
				t.Error("等待具名管道")
			}
			if !hit {
				t.Fatal("沒有經過預期的寫入")
			}
			if name == "只改時間與權限" {
				if code != exitOK || strings.Contains(readFile(t, path), "合成正文") {
					t.Errorf("應照常遺忘，結束碼 %d：\n%s", code, out)
				}
				return
			}
			if code != exitFailed {
				t.Errorf("結束碼 %d，預期 %d", code, exitFailed)
			}
			wantContains(t, out, "被其他程式改過", "既有內容未變更")
			if strings.Contains(name, "相同") { // 沒有遺忘，因此兩邊都不變，仍讀得到
				wantText(t, before, readFile(t, path))
				wantText(t, before, readFile(t, real))
				wantContains(t, munin(t, exitOK, "memory-search", "--deep", "合成正文"), target[1])
				lifecycle(t, exitOK, "memory-forget", target) // 重新執行就能完成
				wantLacks(t, munin(t, exitOK, "memory-search", "--deep", "合成正文"), target[1])
			}
			munin(t, exitOK, append([]string{"memory-write", "--basis", "requested"}, "--kind", "decision", "--scope", "global", "--title", "之後", "--body", "鎖已釋放")...)
		})
	}
}

// 新增時，原本沒有的檔案或目錄由其他程式建立或換掉（B24 反例 B、B28）。
func TestSavingStopsWhenTheEntryIsReplaced(t *testing.T) {
	for _, name := range []string{"一般檔案", "空檔", "失效的連結", "目錄內有其他檔案", "目錄被換掉", "寫入第二個檔案以前", "還原期間"} {
		t.Run(name, func(t *testing.T) {
			if name == "目錄被換掉" {
				hosttrap.SkipOnWindows(t, "使用中的目錄不能搬走或換掉")
			}
			scene := map[string]string{"寫入第二個檔案以前": "更新概覽與每日摘要", "還原期間": "復原一筆"}[name]
			i := slices.IndexFunc(writeScenes, func(s writeScene) bool { return s.name == cmp.Or(scene, "新增到新目錄") })
			library, args := writeScenes[i].prepare(t)
			old, count, changed := memory.BeforeWrite, 0, ""
			defer func() { memory.BeforeWrite = old }()
			memory.BeforeWrite = func(at string, _ bool) error {
				if name == "還原期間" && filepath.Base(at) == "forgotten.json" {
					return errors.New("測試：磁碟不能寫入")
				}
				if !strings.HasPrefix(at, library+string(filepath.Separator)) || changed != "" {
					return nil
				}
				if count++; scene != "" && count < 2 {
					return nil
				}
				changed = at
				switch name {
				case "空檔":
					write(t, at, "")
				case "失效的連結":
					return os.Symlink("missing-target", at)
				case "目錄內有其他檔案":
					changed = filepath.Join(filepath.Dir(at), "mine.txt")
					write(t, changed, externalLine)
					return errors.New("測試：磁碟不能寫入")
				case "目錄被換掉":
					changed = filepath.Dir(at)
					return errors.Join(os.Rename(changed, changed+".away"), os.Mkdir(changed, 0o700), errors.New("測試：磁碟不能寫入"))
				default:
					write(t, at, externalLine)
				}
				return nil
			}
			code, out := calm(t, args...)
			if changed == "" || code != exitFailed {
				t.Fatalf("結束碼 %d，預期 %d，改變 %q：\n%s", code, exitFailed, changed, out)
			}
			info, err := os.Lstat(changed)
			switch {
			case err != nil:
				t.Error("外部建立的項目消失", err)
			case name == "失效的連結":
				if info.Mode()&fs.ModeSymlink == 0 {
					t.Error("連結被換掉")
				}
			case name == "目錄被換掉":
				left, err := os.ReadDir(changed + ".away")
				if !info.IsDir() || err != nil || len(left) > 0 {
					t.Errorf("目錄消失，或搬走的目錄留有暫存檔：%v %v", left, err)
				}
				wantContains(t, out, "被其他程式換過")
			default:
				wantText(t, map[bool]string{true: "", false: externalLine}[name == "空檔"], readFile(t, changed))
			}
		})
	}
}

// 開始以前就有的失效連結與具名管道，同樣不取代，也不讀取。
func TestSavingRefusesSpecialEntries(t *testing.T) {
	for _, name := range []string{"失效的連結", "具名管道"} {
		t.Run(name, func(t *testing.T) {
			if name == "具名管道" && !hasPipes {
				t.Skip("沒有具名管道的檔案")
			}
			library := newMemory(t)
			path := filepath.Join(library, "PREFERENCES.md")
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if name == "具名管道" {
				defer func(stop func() bool) {
					if stop() {
						t.Error("等待具名管道")
					}
				}(makePipe(t, path))
			} else if os.Symlink("absent.txt", path) != nil {
				t.Skip("無法建立符號連結")
			}
			before := look(t, library)
			for _, args := range [][]string{append([]string{"memory-write"}, preference("甲", "值甲")...), {"memory-read"}, {"memory-search", "--deep", "甲"}, {"memory-init"}} {
				code, out := calm(t, args...)
				if args[0] == "memory-write" && code != exitFailed {
					t.Errorf("%q 結束碼 %d，預期 %d：\n%s", args, code, exitFailed, out)
				}
			}
			after := look(t, library)
			delete(after, ".gitignore")
			delete(before, ".gitignore")
			wantSame(t, before, after)
		})
	}
}

// 條目也能由另一個名稱讀到時，那個名稱變成獨立的檔案後不能回報成功，否則它仍提供那一筆（Reviewer B 第 19 輪的反例 A）。
func TestStopsWhenAnotherNameOfTheFileIsReplaced(t *testing.T) {
	for _, command := range []string{"memory-forget", "memory-purge"} {
		for _, form := range []string{"連結的目標也是 Markdown", "另一個連結指到同一個檔案", "經由連結的目錄"} {
			t.Run(command+"／"+form, func(t *testing.T) {
				library := newMemory(t)
				target := saved(t, "合成標題", "合成正文")
				root, real := filepath.Join(library, "PREFERENCES.md"), filepath.Join(library, "preferences", "real.md")
				data, other, written := readFile(t, root), root, real // other 是被換掉的名稱，written 是命令改寫的檔案
				var err error
				switch form {
				case "連結的目標也是 Markdown":
					err = errors.Join(os.MkdirAll(filepath.Dir(real), 0o700), os.Rename(root, real), os.Symlink(real, root))
				case "另一個連結指到同一個檔案":
					other, written = filepath.Join(library, "preferences", "second.md"), root
					err = errors.Join(os.MkdirAll(filepath.Dir(other), 0o700), os.Symlink(root, other))
				default:
					other = filepath.Join(library, "also")
					err = errors.Join(os.MkdirAll(filepath.Dir(real), 0o700), os.Rename(root, real), os.Symlink("preferences", other))
				}
				if err != nil {
					t.Skip("無法建立符號連結", err)
				}
				args := append([]string{command}, target...)
				if command == "memory-purge" {
					args = []string{command, "--id", target[1], "--confirm", field(t, munin(t, exitNeedsConfirm, command, "--id", target[1]), "範圍代碼：")}
				}
				old, hit := memory.BeforeWrite, false
				defer func() { memory.BeforeWrite = old }()
				memory.BeforeWrite = func(at string, _ bool) error {
					if hit || command == "memory-forget" && filepath.Base(at) != "forgotten.json" || command == "memory-purge" && at != written {
						return nil
					}
					hit = true
					if err := os.Remove(other); err != nil {
						return err
					}
					if form == "經由連結的目錄" {
						write(t, filepath.Join(other, "real.md"), data)
					} else {
						write(t, other, data)
					}
					return nil
				}
				code, out := calm(t, args...)
				if !hit {
					t.Fatal("沒有經過預期的寫入")
				}
				if code != exitFailed {
					t.Errorf("結束碼 %d，預期 %d：\n%s", code, exitFailed, out)
				}
				wantContains(t, out, "被其他程式改過")
				if readFile(t, written) != data {
					t.Errorf("回報失敗，但已經改寫：\n%s", out)
				}
				memory.BeforeWrite = old
				if code == exitOK { // 回報成功時，任何名稱都不得再提供
					for _, read := range [][]string{{"memory-read"}, {"memory-search", "--deep", "合成正文"}} {
						wantLacks(t, munin(t, exitOK, read...), "合成正文")
					}
				}
			})
		}
	}
}

// 復原把檔案寫進新建的目錄之後，目錄被換成另一個同名目錄，裡面是內容相同的檔案（Reviewer B 第 19 輪的反例 B）。
// 那個檔案不是這次寫的，還原時不能移除，也不能回報成功。
func TestRestoringLeavesAReplacedFolderAlone(t *testing.T) {
	hosttrap.SkipOnWindows(t, "使用中的目錄不能搬走或換掉")
	scene := writeScenes[slices.IndexFunc(writeScenes, func(s writeScene) bool { return s.name == "復原到已移除的目錄" })]
	for _, when := range []string{"寫入第二個檔案以前", "寫入第二個檔案以前，之後寫入失敗", "保存復原紀錄以前，之後寫入失敗"} {
		t.Run(when, func(t *testing.T) {
			library, args := scene.prepare(t)
			old := memory.BeforeWrite
			defer func() { memory.BeforeWrite = old }()
			var first, text string
			writes, swapped := 0, false
			memory.BeforeWrite = func(at string, _ bool) error {
				if strings.HasPrefix(at, library+string(filepath.Separator)) {
					if writes++; writes == 1 {
						first = at
						return nil
					}
				}
				late := strings.HasPrefix(when, "保存復原紀錄以前")
				if swapped || late && filepath.Base(at) != "forgotten.json" || !late && writes != 2 {
					return nil
				}
				swapped, text = true, readFile(t, first)
				dir := filepath.Dir(first)
				if err := errors.Join(os.Rename(dir, dir+".away"), os.Mkdir(dir, 0o700)); err != nil {
					t.Fatal(err)
				}
				write(t, first, text)
				if strings.HasSuffix(when, "之後寫入失敗") {
					return errors.New("測試：磁碟不能寫入")
				}
				return nil
			}
			code, out := calm(t, args...)
			if !swapped {
				t.Fatal("沒有經過預期的寫入")
			}
			if data, err := os.ReadFile(first); err != nil || string(data) != text {
				t.Errorf("其他程式放進新目錄的檔案消失或改變：%v\n%s", err, out)
			}
			if code != exitFailed {
				t.Errorf("結束碼 %d，預期 %d：\n%s", code, exitFailed, out)
			}
			wantContains(t, out, "被其他程式換過", "未能全部還原")
		})
	}
}

// 讀取之後、準備以前，條目的另一個名稱被換掉（Reviewer B 第 20 輪的反例 A）。命令每一次列舉檔案之後各試一次。
// 核對的基準是持鎖後第一次讀到的名稱與指向，因此不能把換掉以後的狀態當成原本就是那樣。
// 連結的目標不是 Markdown 時，原本會在確認能否復原時 panic（第 21 輪的 B29）。
func TestStopsWhenANameChangesBetweenReadingAndPreparing(t *testing.T) {
	for _, command := range []string{"memory-forget", "memory-purge"} {
		for _, form := range []string{"事先備妥的一般檔案更名到連結的位置", "連結改指到既有的檔案"} {
			for _, real := range []string{"preferences/real.md", "original.txt"} {
				t.Run(command+"／"+form+"／"+real, func(t *testing.T) {
					atEveryListing(t, func(t *testing.T) outsideChange {
						library := newMemory(t)
						target := saved(t, "合成標題", "合成正文")
						root, real := filepath.Join(library, "PREFERENCES.md"), filepath.Join(library, filepath.FromSlash(real))
						spare, existing, data := filepath.Join(filepath.Dir(library), "spare.md"), filepath.Join(library, "existing.txt"), readFile(t, root)
						write(t, spare, data)
						write(t, existing, data)
						if err := errors.Join(os.MkdirAll(filepath.Dir(real), 0o700), os.Rename(root, real), os.Symlink(real, root)); err != nil {
							t.Skip("無法建立符號連結", err)
						}
						return outsideChange{library, forgetOrPurge(t, command, target), func() error {
							if form == "連結改指到既有的檔案" {
								return errors.Join(os.Remove(root), os.Symlink(existing, root))
							}
							return os.Rename(spare, root)
						}, true, func(at, code int, out string, _ bool) {
							if served := stillReads(t, "合成正文"); code == exitOK && served != nil {
								t.Errorf("第 %d 次列舉之後換掉，命令回報成功，%q 仍提供正文：\n%s", at, served, out)
							}
						}}
					})
				})
			}
		}
	}
}

// 條目被搬到另一個原本就有的檔案：兩個檔案以更名互換，沒有新增複本（Reviewer B 第 21 輪的 A-1）。
// 命令讀到條目之後才互換時，原本的位置已經沒有那一筆，不能當成已經移除而回報成功。
func TestStopsWhenTheEntryMovesToAnotherKnownFile(t *testing.T) {
	for _, command := range []string{"memory-forget", "memory-purge", "memory-pending"} {
		t.Run(command, func(t *testing.T) {
			atEveryListing(t, func(t *testing.T) outsideChange {
				library, text := newMemory(t), "合成正文"
				var args []string
				if command == "memory-pending" {
					library, args = candidateScene(t, "--discard")
					text = "使用乙。"
				} else {
					args = forgetOrPurge(t, command, saved(t, "合成標題", text))
				}
				holder, notes := filepath.Join(library, "PREFERENCES.md"), filepath.Join(library, "notes.md")
				if command == "memory-pending" {
					holder = filepath.Join(library, "preferences", "candidate.md")
				}
				write(t, notes, "")
				before := readFile(t, holder)
				return outsideChange{library, args, func() error {
					return errors.Join(os.Rename(holder, holder+".swap"), os.Rename(notes, holder), os.Rename(holder+".swap", notes))
				}, false, func(at, code int, out string, _ bool) {
					if code != exitOK {
						if readFile(t, notes) != before || readFile(t, holder) != "" {
							t.Errorf("第 %d 次列舉之後互換，命令沒有成功卻改寫了檔案：\n%s", at, out)
						}
						return
					}
					if served := stillReads(t, text); served != nil || strings.Contains(readFile(t, notes)+readFile(t, holder), text) {
						t.Errorf("第 %d 次列舉之後互換，命令回報成功，那一筆仍在記憶庫，%q 仍提供：\n%s", at, served, out)
					}
				}}
			})
		})
	}
}

// 另一個原本就有的連結改指到含相同條目的既有檔案（Reviewer B 第 21 輪的 A-2）。它不指到這次改寫的檔案，但改指之後會再次提供那一筆。
func TestStopsWhenAnotherKnownLinkIsRepointed(t *testing.T) {
	for _, command := range []string{"memory-forget", "memory-purge"} {
		scene := func(t *testing.T) (c outsideChange, root, data string) {
			library := newMemory(t)
			target := saved(t, "合成標題", "合成正文")
			root, notes := filepath.Join(library, "PREFERENCES.md"), filepath.Join(library, "notes.md")
			empty, existing := filepath.Join(library, "empty.txt"), filepath.Join(library, "existing.txt")
			data = readFile(t, root)
			write(t, empty, "")
			write(t, existing, data)
			if err := os.Symlink(empty, notes); err != nil {
				t.Skip("無法建立符號連結", err)
			}
			return outsideChange{library: library, args: forgetOrPurge(t, command, target), stops: true, change: func() error {
				return errors.Join(os.Remove(notes), os.Symlink(existing, notes))
			}}, root, data
		}
		t.Run(command+"／列舉之後", func(t *testing.T) {
			atEveryListing(t, func(t *testing.T) outsideChange {
				c, root, data := scene(t)
				c.check = func(at, code int, out string, held bool) {
					if served := stillReads(t, "合成正文"); code == exitOK && served != nil {
						t.Errorf("第 %d 次列舉之後改指，命令回報成功，%q 仍提供正文：\n%s", at, served, out)
					}
					if held && readFile(t, root) != data {
						t.Errorf("第 %d 次列舉之後改指，命令停止卻已經改寫：\n%s", at, out)
					}
				}
				return c
			})
		})
		t.Run(command+"／取代檔案以前", func(t *testing.T) {
			c, root, data := scene(t)
			old, hit := memory.BeforeWrite, false
			defer func() { memory.BeforeWrite = old }()
			memory.BeforeWrite = func(at string, _ bool) error {
				if hit || at != root {
					return nil
				}
				hit = true
				return c.change()
			}
			code, out := calm(t, c.args...)
			memory.BeforeWrite = old
			if !hit || code != exitFailed || readFile(t, root) != data {
				t.Errorf("結束碼 %d，預期 %d 而且沒有改寫：\n%s", code, exitFailed, out)
			}
			wantContains(t, out, "被其他程式改過")
		})
	}
}

// 記憶庫的目錄被搬走，原位置換成事先備妥、內容相同的另一個記憶庫（Reviewer B 第 21 輪的 A-3）。
// 命令持鎖後看到的是原本的記憶庫，不能改寫換上來的那一個。
func TestStopsWhenTheLibraryIsReplaced(t *testing.T) {
	for _, command := range []string{"memory-forget", "memory-purge"} {
		for _, form := range []string{"換成指向另一個目錄的連結", "換成另一個目錄"} {
			t.Run(command+"／"+form, func(t *testing.T) {
				atEveryListing(t, func(t *testing.T) outsideChange {
					library := newMemory(t)
					target := saved(t, "合成標題", "合成正文")
					prepared, away := library+".prepared", library+".away"
					copied := snapshot(t, library)
					if err := os.Mkdir(prepared, 0o700); err != nil {
						t.Fatal(err)
					}
					restore(t, prepared, copied)
					return outsideChange{library, forgetOrPurge(t, command, target), func() error {
						if form == "換成另一個目錄" {
							return errors.Join(os.Rename(library, away), os.Rename(prepared, library))
						}
						return errors.Join(os.Rename(library, away), os.Symlink(prepared, library))
					}, true, func(at, code int, out string, held bool) {
						if !held {
							return
						}
						for name, text := range copied { // 兩個記憶庫都不得改寫
							for _, root := range []string{library, away} {
								if data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name))); !strings.HasSuffix(name, "/") && (err != nil || string(data) != text) {
									t.Errorf("第 %d 次列舉之後換掉記憶庫，%s 的 %s 被改寫或消失：%v\n%s", at, root, name, err, out)
								}
							}
						}
					}}
				})
			})
		}
	}
}

// 兩個檔案經由不同的名稱寫進同一個新建的目錄，之後目錄被換成事先備妥、內容相同的另一個目錄（Reviewer B 第 20 輪的反例 B）。
func TestRestoringThroughALinkedFolderLeavesAReplacedFolderAlone(t *testing.T) {
	hosttrap.SkipOnWindows(t, "使用中的目錄不能搬走或換掉")
	library, args := sharedFolderScene(t)
	left := startLinks["agents-memory/right"]
	startLinks = nil
	if err := os.Symlink(left, filepath.Join(library, "right")); err != nil {
		t.Skip("無法建立符號連結", err)
	}
	batch, other := filepath.Join(left, "batch"), filepath.Join(filepath.Dir(library), "prepared")
	files := map[string]string{}
	old, hit := memory.BeforeWrite, false
	defer func() { memory.BeforeWrite = old }()
	memory.BeforeWrite = func(at string, _ bool) error {
		if hit || filepath.Base(at) != "forgotten.json" {
			return nil
		}
		hit = true
		if err := os.Mkdir(other, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"one.md", "two.md"} {
			files[name] = readFile(t, filepath.Join(batch, name))
			write(t, filepath.Join(other, name), files[name])
		}
		if err := errors.Join(os.Rename(batch, batch+".previous"), os.Rename(other, batch)); err != nil {
			t.Fatal(err)
		}
		return errors.New("測試：磁碟不能寫入")
	}
	code, out := calm(t, args...)
	if !hit || code != exitFailed {
		t.Fatalf("結束碼 %d，預期 %d：\n%s", code, exitFailed, out)
	}
	for name, text := range files {
		if data, err := os.ReadFile(filepath.Join(batch, name)); err != nil || string(data) != text {
			t.Errorf("其他程式的 %s 消失或改變：%v\n%s", name, err, out)
		}
	}
	wantContains(t, out, "被其他程式換過", "未能全部還原")
}

// 多個檔案寫到一半時記憶庫被換成另一個內容相同的記憶庫（Reviewer B 第 22 輪的 A-3）。
// 換上來的檔案恰好是原本的內容，還原時不能當成已經改回：原本的記憶庫已經改寫，復原紀錄必須留著，也不能寫入換上來的記憶庫。
func TestRollbackLeavesAReplacedLibraryAlone(t *testing.T) {
	hosttrap.SkipOnWindows(t, "使用中的目錄不能搬走或換掉")
	for _, when := range []string{"遺忘決策與索引／寫入第二個檔案以前", "復原一筆／保存復原紀錄以前，之後寫入失敗"} {
		for _, form := range []string{"換成另一個目錄", "換成指向另一個目錄的連結"} {
			t.Run(when+"／"+form, func(t *testing.T) {
				name, _, _ := strings.Cut(when, "／")
				library, args := writeScenes[slices.IndexFunc(writeScenes, func(s writeScene) bool { return s.name == name })].prepare(t)
				prepared, away, record := library+".prepared", library+".away", filepath.Join(filepath.Dir(library), filepath.FromSlash(recordName))
				copied := look(t, library)
				if err := os.Mkdir(prepared, 0o700); err != nil {
					t.Fatal(err)
				}
				restore(t, prepared, snapshot(t, library))
				kept, _ := os.ReadFile(record) // 復原以前的紀錄，遺忘的情境還沒有
				old, writes, swapped := memory.BeforeWrite, 0, false
				defer func() { memory.BeforeWrite = old }()
				memory.BeforeWrite = func(at string, _ bool) error {
					if strings.HasPrefix(at, library+string(filepath.Separator)) {
						writes++
					}
					late := strings.HasPrefix(name, "復原")
					if swapped || late && (writes == 0 || filepath.Base(at) != "forgotten.json") || !late && writes != 2 {
						return nil
					}
					swapped = true
					err := os.Rename(library, away)
					if form == "換成另一個目錄" {
						err = errors.Join(err, os.Rename(prepared, library))
					} else {
						err = errors.Join(err, os.Symlink(prepared, library))
					}
					if err != nil {
						t.Fatal(err)
					}
					if late {
						return errors.New("測試：磁碟不能寫入")
					}
					return nil
				}
				code, out := calm(t, args...)
				memory.BeforeWrite = old
				if !swapped {
					t.Fatal("沒有經過預期的寫入")
				}
				if code != exitFailed {
					t.Errorf("結束碼 %d，預期 %d：\n%s", code, exitFailed, out)
				}
				wantContains(t, out, "未能全部還原")
				wantLacks(t, out, "既有內容未變更")
				replaced := library // 換上來的記憶庫，沒有被寫入，也沒有留下暫存檔
				if form != "換成另一個目錄" {
					replaced = prepared
				}
				wantSame(t, copied, look(t, replaced))
				now, err := os.ReadFile(record)
				if err != nil || kept != nil && string(now) != string(kept) {
					t.Errorf("復原紀錄必須留著：%v\n%s", err, out)
				}
				if kept == nil && !strings.Contains(out, "復原內容已保留") {
					t.Errorf("應說明復原內容已保留：\n%s", out)
				}
			})
		}
	}
}

// 還原已經開始、即將移除寫回的檔案時，記憶庫才被換成另一個內容相同的記憶庫（Reviewer B 第 22 輪補修複驗的 A-3）。
// 只在還原開始時核對不夠：換上來的檔案與這次寫回的內容相同，還原會把它當成自己寫的而移除。
func TestRollbackStopsWhenTheLibraryIsReplacedMidway(t *testing.T) {
	hosttrap.SkipOnWindows(t, "使用中的目錄不能搬走或換掉")
	for _, form := range []string{"換成另一個目錄", "換成指向另一個目錄的連結"} {
		t.Run(form, func(t *testing.T) {
			f, target := chatDecision(t)
			library, prepared, away := f.library, f.library+".prepared", f.library+".away"
			copied := look(t, library)
			if err := os.Mkdir(prepared, 0o700); err != nil {
				t.Fatal(err)
			}
			restore(t, prepared, snapshot(t, library))
			lifecycle(t, exitOK, "memory-forget", target[:4])
			record := readFile(t, forgottenFile(library))
			old, writes, first := memory.BeforeWrite, 0, ""
			defer func() { memory.BeforeWrite = old }()
			memory.BeforeWrite = func(at string, remove bool) error {
				if !strings.HasPrefix(at, library+string(filepath.Separator)) {
					return nil
				}
				switch writes++; writes {
				case 1: // 寫回第一個檔案
					first = at
				case 2: // 第二個檔案寫不進去，開始還原
					return errors.New("測試：磁碟不能寫入")
				case 3: // 還原即將移除第一個檔案
					if at != first || !remove {
						t.Fatalf("預期還原 %s，實際是 %s（移除 %v）", first, at, remove)
					}
					err := os.Rename(library, away)
					if form == "換成另一個目錄" {
						err = errors.Join(err, os.Rename(prepared, library))
					} else {
						err = errors.Join(err, os.Symlink(prepared, library))
					}
					if err != nil {
						t.Fatal(err)
					}
				}
				return nil
			}
			code, out := calm(t, "memory-restore", "--id", target[1])
			memory.BeforeWrite = old
			if writes != 3 || code != exitFailed {
				t.Fatalf("寫入 %d 次，結束碼 %d：\n%s", writes, code, out)
			}
			wantContains(t, out, "未能全部還原")
			wantLacks(t, out, "既有內容未變更")
			replaced := library // 換上來的記憶庫，原有的檔案都還在，也沒有被寫入
			if form != "換成另一個目錄" {
				replaced = prepared
			}
			wantSame(t, copied, look(t, replaced))
			if now := readFile(t, forgottenFile(library)); now != record {
				t.Errorf("復原紀錄必須原樣留著：\n%s", out)
			}
		})
	}
}

// 測試不得吞掉 panic（Reviewer B 第 22 輪的 B30）。safely 把 panic 轉成 -1，下列兩處原本會把它當成一般的結果。
func TestPanicsAreNeverSwallowed(t *testing.T) {
	hosttrap.SkipOnWindows(t, "panic 之後仍持有鎖，不能再開啟或移除")
	r := newSceneRun(t, writeScenes[slices.IndexFunc(writeScenes, func(s writeScene) bool { return s.name == "遺忘一筆" })])
	code, out, clean, _ := r.play(func(int) error { return nil })
	if code != exitOK {
		t.Fatalf("結束碼 %d：\n%s", code, out)
	}
	old := memory.AfterListing
	defer func() { memory.AfterListing = old }()
	// 遺忘以前的預跑與遺忘成功後的讀回都經過 stillServed。每個命令都 panic 時，每一個都要記為測試失敗，清單則是空的。
	memory.AfterListing = func(string) { panic("測試：讀取時 panic") }
	caught := &caughtFailures{TB: t}
	r.report = caught
	r.reset()
	if served := r.stillServed(clean, nil); len(served) != 0 || caught.count == 0 {
		t.Errorf("讀取發生 panic，應記為測試失敗而且不列為讀得到：記下 %d 次，清單 %q", caught.count, served)
	}
	caught.count = 0
	r.listed = func(int) { panic("測試：命令執行時 panic") } // play 會換掉 AfterListing，由它的列舉時點注入
	if code, _, _, _ := r.play(func(int) error { return nil }); code >= 0 || caught.count != 1 {
		t.Errorf("命令發生 panic，應記為測試失敗：結束碼 %d，記下 %d 次", code, caught.count)
	}
}

// caughtFailures 記下測試失敗的次數，不讓外層的測試失敗，只用來測試 calm。
type caughtFailures struct {
	testing.TB
	count int
}

func (f *caughtFailures) Errorf(string, ...any) { f.count++ }
func (f *caughtFailures) Helper()               {}

// 授權的匯出檔被換成具名管道時，匯入不等待，並如實說明沒有讀取。
func TestImportDoesNotWaitForAPipe(t *testing.T) {
	if !hasPipes {
		t.Skip("沒有具名管道的檔案")
	}
	f := newImport(t)
	path := f.path("claude.json")
	write(t, path, "[]")
	allow(t, "claude-export", path)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	stop := makePipe(t, path)
	_, out := calm(t, "memory-import")
	if stop() {
		t.Error("等待具名管道")
	}
	wantContains(t, out, "無法讀取")
	munin(t, exitOK, "memory-read")
}

// 訊息中的位置照樣遮蔽隔離的專案識別。
func TestReplacedEntriesDoNotRevealAnIsolatedProject(t *testing.T) {
	f := newImport(t)
	target := saved(t, "合成標題", "合成正文")
	path := filepath.Join(f.library, "preferences", f.idB+".md")
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.Rename(filepath.Join(f.library, "PREFERENCES.md"), path)); err != nil {
		t.Fatal(err)
	}
	munin(t, exitOK, "memory-access", "--limit", "project:"+f.idB+"=isolated")
	old, hit := memory.BeforeWrite, false
	defer func() { memory.BeforeWrite = old }()
	memory.BeforeWrite = func(at string, _ bool) error {
		if !hit && at == path {
			hit = true
			write(t, path, externalLine)
		}
		return nil
	}
	out := munin(t, exitFailed, append([]string{"memory-forget", "--project", f.idA}, target...)...)
	if !hit {
		t.Fatal("沒有經過預期的寫入")
	}
	wantContains(t, out, "被其他程式改過")
	wantLacks(t, out, f.idB, "合成正文")
}
