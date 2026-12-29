package main

import (
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// 改寫 config.json 或環境清單的命令。新增命令改寫其中之一時須列入。
var (
	configWriters = []string{"claude-install", "codex-install", "memory-access", "memory-import-source", "memory-init", "memory-policy", "project-update", "requirement-backup", "requirement-setup", "settings"}
	listWriters   = []string{"requirement-backup", "settings"}
)

// 每個命令寫入 config.json 與環境清單時都持有設定的鎖。會還原的命令從第一次寫入到還原完成都沒有放開。
// 逐時點測試的每一次執行也會核對前者，見 pointHome.run。
func TestWritesHoldConfigLock(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("時點以 Unix 的系統呼叫記錄")
	}
	f := newPointFixture(t)
	h := f.homes(t, onlyGit(t))()
	table := pointCommands(f)
	independent := []string{"--apply", filepath.Join(f.home, "決定.yaml"), "--mode", "independent", "--profile", "synthetic"}
	table["requirement-backup"] = append(table["requirement-backup"], independent)
	first := func(args ...string) []string { // 尚未接入時執行
		return append(slices.Clone(args), "--data-root", filepath.Join(f.home, "記憶庫甲"), "--confirm")
	}
	fresh := map[string][][]string{
		"memory-init":        {first()},
		"requirement-backup": {first(independent...)},
		"requirement-setup":  {first("--apply", filepath.Join(f.home, "確認.yaml"), "--profile", "other")},
	}
	config, profiles := filepath.Join(h.home, ".munin", "config.json"), filepath.Join(h.home, "記憶庫甲", "environment", "profiles")
	toConfig, toLists, restored := map[string]bool{}, map[string]bool{}, map[string]bool{}
	run := func(name string, args []string, prepare func()) {
		h.prepare = prepare
		r := h.run(t, append([]string{name}, args...), f.configA, f.configB, 0)
		os.Chmod(profiles, 0o700)
		first, last, configs := -1, -1, 0
		for i, line := range r.held {
			at, ok := strings.CutPrefix(line, "持有鎖 ")
			if !ok {
				continue
			}
			if last = i; first < 0 {
				first = i
			}
			if strings.HasPrefix(at, config+".") {
				toConfig[name], configs = true, configs+1
			} else {
				toLists[name] = true
			}
		}
		if r.code == exitFailed && configs > 1 {
			restored[name] = true
			if slices.Contains(r.held[first:last], "取得鎖") {
				t.Errorf("munin %s %v 從寫入到還原之間重新取得鎖：\n%s", name, args, strings.Join(r.held, "\n"))
			}
			if !strings.Contains(r.out, "permission denied") || strings.Contains(r.out, "未能還原") {
				t.Errorf("munin %s %v 沒有還原：\n%s", name, args, r.out)
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(table)) {
		for _, args := range table[name] {
			run(name, args, nil)
			run(name, args, func() { os.Chmod(profiles, 0o500) }) // 個別清單寫入失敗
		}
		for _, args := range fresh[name] {
			run(name, args, func() { os.Remove(config) })
			run(name, args, func() { os.Remove(config); os.Chmod(profiles, 0o500) })
		}
	}
	for what, c := range map[string]struct {
		got  map[string]bool
		want []string
	}{"config.json": {toConfig, configWriters}, "環境清單": {toLists, listWriters}, "還原": {restored, listWriters}} {
		if got := slices.Sorted(maps.Keys(c.got)); !slices.Equal(got, c.want) && (what != "還原" || os.Getuid() != 0) {
			t.Errorf("%s：實際為 %q，預期 %q", what, got, c.want)
		}
	}
}

// 失敗後還原時，其他程式可能剛在同一個位置保存了內容。environment、cmd/munin 與本機設定直接改變檔案的呼叫只有以下這些，
// 多一個或移到別的函式都要先確認不會取代或刪除其他程式的內容，再更新這份清單。
func TestRestoreNeverReplacesDirectly(t *testing.T) {
	want := map[string][]string{
		"environment/requirements.go": {
			"document.restore CreateTemp", "document.restore Link", // 原本的內容與試連結，都是剛建立的名稱
			"document.restore Rename",          // 把目前的檔案移開，只取代試連結的檔案
			"document.restore Remove",          // 只移除 mine 列出、這次寫出的內容
			"placeNew Link", "placeNew Remove", // 唯一放回的方式，已有檔案時不取代
			"removeEmptyDir Rmdir",          // 唯一移除目錄的方式，不會刪除檔案
			"document.save WriteFileAtomic", // 首次寫入，不是還原
			"writeFile WriteFileAtomic",     // 只寫本機基準與建置紀錄
		},
		"memory/local_config.go": {
			"editConfig WriteFileAtomic", // 設定的首次寫入與還原，保證的範圍見 docs/environment-format.md
			"WriteFileAtomic Remove", "WriteFileAtomic Rename", "writeTemp CreateTemp", "writeTemp Remove",
			// Ticket 07：只移除 Munin 自己在 Runtime Root 的三種紀錄。復原紀錄與它的金鑰；以及設定來源排除（exclude）之後的步驟失敗、
			// 要放回原狀時，這次才建立的匯入紀錄 import-record.json。原本就有匯入紀錄時是寫回原本的內容，不移除
			"removeFile Remove",
		},
		"cmd/munin/notices.go": {"tellOnce WriteFileAtomic"},
	}
	root, got := filepath.Join("..", ".."), map[string][]string{}
	for _, dir := range []string{"environment", "cmd/munin", "memory"} {
		files, err := filepath.Glob(filepath.Join(root, dir, "*.go"))
		if err != nil || len(files) == 0 {
			t.Fatalf("找不到 %s：%v", dir, err)
		}
		for _, file := range files {
			name := dir + "/" + filepath.Base(file)
			if strings.HasSuffix(name, "_test.go") || dir == "memory" && name != "memory/local_config.go" {
				continue
			}
			if found := directWrites(t, file, nil, "milktea-munin/"+dir); len(found) > 0 {
				slices.Sort(found)
				got[name] = found
			}
		}
	}
	for name := range want {
		slices.Sort(want[name])
	}
	if !maps.EqualFunc(got, want, slices.Equal) {
		t.Errorf("直接改變檔案的呼叫為 %q，預期 %q", got, want)
	}
}

// 清單的寫入與還原只由持有鎖的 saveLists 呼叫。
func TestOnlySaveListsWritesLists(t *testing.T) {
	calls := regexp.MustCompile(`\.(save|restore)\b`)
	err := filepath.WalkDir(filepath.Join("..", "..", "environment"), func(file string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(file, ".go") || strings.HasSuffix(file, "_test.go") {
			return err
		}
		in := ""
		for line := range strings.Lines(readFile(t, file)) {
			if strings.HasPrefix(line, "func ") {
				in = line
			} else if calls.MatchString(line) && !strings.HasPrefix(in, "func saveLists(") && !strings.Contains(line, "s.save(statePath)") { // 建置紀錄
				t.Errorf("%s 在 saveLists 以外寫入或還原清單：%s", file, line)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
