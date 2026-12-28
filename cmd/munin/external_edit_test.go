package main

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/cryptotest"

	"milktea-munin/memory"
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
	t    *testing.T
	home string
	args []string
	base map[string]string
}

func newSceneRun(t *testing.T, s writeScene) sceneRun {
	t.Helper()
	library, args := s.prepare(t)
	write(t, filepath.Join(library, "notes.md"), "無關的筆記\n")
	home := filepath.Dir(library)
	return sceneRun{t, home, args, snapshot(t, home)}
}

// play 在每次寫入或移除以前呼叫 hook，n 由 1 起算。
func (r sceneRun) play(hook func(n int) error) (code int, out string, after map[string]string, writes int) {
	r.t.Helper()
	restore(r.t, r.home, r.base)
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
	code, out = safely(r.args...)
	return code, out, snapshot(r.t, r.home), writes
}

func inLibrary(files map[string]string) map[string]string {
	files = maps.Clone(files)
	maps.DeleteFunc(files, func(name, _ string) bool { return !strings.HasPrefix(name, "agents-memory/") })
	return files
}

// 在每一個寫入點，對這次要寫的每一個檔案與一個無關的檔案各做一次外部改寫，同時或之後另有寫入失敗。
func TestExternalEditsAreNeverLost(t *testing.T) {
	seen := map[string]int{}
	for _, s := range writeScenes {
		t.Run(s.name, func(t *testing.T) {
			r := newSceneRun(t, s)
			fine := func(int) error { return nil }
			code, out, clean, points := r.play(fine)
			if code != exitOK || points == 0 || maps.Equal(inLibrary(r.base), inLibrary(clean)) {
				t.Fatalf("munin %q 應成功並改變記憶庫，結束碼 %d，寫入 %d 次：\n%s", r.args, code, points, out)
			}
			targets := []string{"agents-memory/notes.md"}
			for name := range maps.Keys(inLibrary(clean)) {
				if old, ok := r.base[name]; !strings.HasSuffix(name, "/") && (!ok || old != clean[name]) {
					targets = append(targets, name)
				}
			}
			for name := range maps.Keys(inLibrary(r.base)) {
				if _, ok := clean[name]; !strings.HasSuffix(name, "/") && !ok {
					targets = append(targets, name)
				}
			}
			slices.Sort(targets)
			for _, target := range targets {
				for _, action := range []string{"新增文字", "移除檔案"} {
					for at := 1; at <= points; at++ {
						for from := at; from <= points+1; from++ { // points+1 表示沒有寫入失敗
							for _, how := range []string{once, onwards} {
								if from > points && how == onwards {
									continue
								}
								var edited string
								did := false
								code, out, after, _ := r.play(func(n int) error {
									path := filepath.Join(r.home, filepath.FromSlash(target))
									if n == at {
										data, err := os.ReadFile(path)
										switch {
										case action == "新增文字":
											edited, did = string(data)+"\n"+externalLine+"\n", true
											write(t, path, edited)
										case err == nil:
											did = true
											if err := os.Remove(path); err != nil {
												t.Fatal(err)
											}
										}
									}
									if from <= points && (n == from || n > from && how == onwards) {
										return errors.New("測試：磁碟不能寫入")
									}
									return nil
								})
								if !did {
									continue
								}
								seen["執行"]++
								where := fmt.Sprintf("第 %d 次寫入時%s（%s），第 %d 次起寫入失敗（%s，共 %d 次）", at, action, target, from, how, points)
								if problem := externalProblem(r, clean, after, target, action, edited, code, out, seen); problem != "" {
									seen["不符"]++
									t.Errorf("%s：%s\n結束碼 %d\n%s", where, problem, code, out)
								}
							}
						}
					}
				}
			}
		})
	}
	t.Log(seen)
	if seen["成功"] == 0 || seen["失敗而沒有變更"] == 0 || seen["失敗而沒有完全還原"] == 0 {
		t.Error("三種結果都要測到")
	}
}

// externalProblem 說明結果哪裡不對，沒有問題時為空字串。edited 是外部改寫當時存成的內容。
func externalProblem(r sceneRun, clean, after map[string]string, target, action, edited string, code int, out string, seen map[string]int) string {
	text, exists := after[target]
	if action == "移除檔案" && exists {
		return "使用者移除的檔案又出現"
	}
	if action == "新增文字" && !strings.Contains(text, externalLine) {
		return "使用者新增的文字消失"
	}
	want := func(files map[string]string) map[string]string { // files 加上外部的改寫
		files = inLibrary(files)
		if old, ok := files[target]; action == "移除檔案" {
			delete(files, target)
		} else if files[target] = old + "\n" + externalLine + "\n"; !ok {
			for dir := filepath.ToSlash(filepath.Dir(target)); dir != "."; dir = filepath.ToSlash(filepath.Dir(dir)) {
				files[dir+"/"] = ""
			}
		}
		delete(files, "agents-memory/")
		return files
	}
	now := inLibrary(after)
	delete(now, "agents-memory/")
	switch {
	case code == exitOK:
		seen["成功"]++
		if expected := want(clean); sortedLines(expected[target]) != sortedLines(now[target]) || !maps.Equal(without(expected, target), without(now, target)) { // 在命令讀取以前改寫的，新內容會接在它之後
			return "成功時應是原本的結果加上外部的改寫：\n" + changes(expected, now)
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
				if name != target && !strings.Contains(kept, e.ID) {
					return "條目消失而且沒有復原的依據：" + e.Title
				}
			}
		}
	}
	return ""
}

func sortedLines(text string) string {
	lines := slices.DeleteFunc(strings.Split(text, "\n"), func(line string) bool { return line == "" })
	slices.Sort(lines)
	return strings.Join(lines, "\n")
}

func without(files map[string]string, name string) map[string]string {
	files = maps.Clone(files)
	delete(files, name)
	return files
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
		code, out = safely(args...)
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
