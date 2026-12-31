package main

import (
	"bytes"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"milktea-munin/memory"
)

// placeFaults 讓一個位置無法正常讀寫。text 是該檔案原本的內容，回傳的函式還原權限，才能清理。
var placeFaults = map[string]func(t *testing.T, path, text string) (undo func()){
	"沒有問題": func(t *testing.T, path, text string) func() { write(t, path, text); return nil },
	"檔案無法讀取": func(t *testing.T, path, text string) func() {
		write(t, path, text)
		return denied(t, path, 0)
	},
	"資料夾無法讀取": func(t *testing.T, path, text string) func() {
		write(t, path, text)
		return denied(t, filepath.Dir(path), 0)
	},
	"資料夾無法寫入": func(t *testing.T, path, text string) func() {
		write(t, path, text)
		return denied(t, filepath.Dir(path), 0o500)
	},
	"是連結": func(t *testing.T, path, text string) func() {
		real := filepath.Join(filepath.Dir(path), "真正的檔案.txt") // 只有連結的名稱會被讀取
		write(t, real, text)
		linked(t, real, path)
		return nil
	},
	"所在的資料夾是連結": func(t *testing.T, path, text string) func() {
		dir := filepath.Dir(path)
		real := dir + "-真正的資料夾"
		write(t, filepath.Join(real, filepath.Base(path)), text)
		if _, err := os.Lstat(dir); err == nil {
			return nil // 固定的分類目錄已存在，不替換
		}
		linked(t, real, dir)
		return nil
	},
	"連到記憶庫以外": func(t *testing.T, path, text string) func() {
		real := filepath.Join(t.TempDir(), filepath.Base(path))
		write(t, real, text)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		linked(t, real, path)
		return denied(t, filepath.Dir(real), 0o500)
	},
	"是資料夾": func(t *testing.T, path, text string) func() {
		write(t, filepath.Join(path, "內層.md"), text)
		return nil
	},
	"註解損壞": func(t *testing.T, path, text string) func() {
		write(t, path, text+"## 壞掉的\n<!-- munin {\"id\":} -->\n正文\n")
		return nil
	},
	"編碼錯誤": func(t *testing.T, path, text string) func() { write(t, path, text+"\xff\xfe"); return nil },
	"含私鑰標記": func(t *testing.T, path, text string) func() {
		write(t, path, text+"## 後面\n-----BEGIN "+"RSA PRIVATE KEY-----\n合成\n")
		return nil
	},
}

func linked(t *testing.T, real, path string) {
	t.Helper()
	if err := os.Symlink(real, path); err != nil {
		t.Skip("無法建立符號連結：", err)
	}
}

func denied(t *testing.T, path string, mode os.FileMode) func() {
	t.Helper()
	if os.Getuid() <= 0 {
		t.Skip("這個環境的權限設定擋不住存取")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return func() { os.Chmod(path, info.Mode()) }
}

// 每個命令遇到每種失敗時，輸出與錯誤都不能說出隔離專案：位置的檔名或任何一層資料夾都可能含有它的識別。
// 結束碼與沒有隔離時相同，表示只換掉了位置，沒有改變結果。
func TestNoFailureNamesIsolatedProjects(t *testing.T) {
	dirs := []string{"private", "decisions", "preferences", "lessons/red", "private/decisions", "project-overviews", "private/project-overviews", "history", "daily"}
	names := []string{"%s.md", "%s/內容.md", "一層/%s/二層/內容.md", "代號 %s：副本、一.md"}
	reached := map[string]bool{"無法讀取": false, "permission denied": false, "是連結或特殊檔案": false, "份概覽": false, "同時有可同步與本機限定的概覽": false,
		"這個專案已有概覽，但不是": false, "PEM 的起始標記": false, "條目註解無法解析": false, "已保存": false, "UTF-8": false}
	if runtime.GOOS == "windows" { // 權限位元不限制存取
		delete(reached, "permission denied")
	}
	runs := 0
	for _, fault := range slices.Sorted(maps.Keys(placeFaults)) {
		t.Run(fault, func(t *testing.T) {
			for i, dir := range dirs {
				for j, name := range names {
					id := func(f readFixture) string {
						if (i+j)%4 == 3 {
							return strings.ToUpper(f.idB)
						}
						return f.idB
					}
					codes := map[bool][]int{}
					for _, isolated := range []bool{false, true} {
						f := newReadFixture(t)
						inA := `"project:` + f.idA + `"`
						rel := dir + "/" + fmt.Sprintf(name, id(f))
						path := filepath.Join(f.library, filepath.FromSlash(rel))
						entry := item(0x31, "共用決策", "decision", inA, "active", "", "原本的內容。")
						text := entry + item(0x32, "候選決策", "decision", inA, "pending", "", "候選的內容。") + item(0x33, "甲", "overview", inA, "active", "", "- 簡介：副本")
						version := memory.ParseDocument([]byte(entry)).Entries()[0].Version()
						pending := memory.ParseDocument([]byte(item(0x32, "候選決策", "decision", inA, "pending", "", "候選的內容。"))).Entries()[0].Version()
						sessions := filepath.Join(f.home, "sessions")
						claudeChat(t, sessions, 1, f.a, said{"user", "2026-02-01", "整理共用決策"}, said{"assistant", "2026-02-02", "好"})
						allow(t, "claude-sessions", sessions)
						chat := chatItem("claude", conversation(1))
						if isolated {
							memoryAccess(t, exitOK, "--limit", "project:"+f.idB+"=isolated")
						}
						if err := os.Remove(path); err != nil && !os.IsNotExist(err) { // 乙自己的概覽，改由這個位置的內容代替
							t.Fatal(err)
						}
						if (i+j)%2 == 1 { // 甲只剩這個位置的概覽
							os.Remove(filepath.Join(f.library, "project-overviews", f.idA+".md"))
						}
						undo := placeFaults[fault](t, path, text)
						if undo != nil {
							t.Cleanup(undo)
						}
						mine := []string{"--project", f.idA}
						change := append([]string{"memory-write", "--basis", "requested"}, mine...)
						zero := strings.Repeat("0", 64)
						for _, args := range [][]string{
							{"memory-read", "--budget", "5000"}, {"memory-check", "--budget", "5000", "決策"}, {"memory-search", "--budget", "5000", "--deep", "決策"},
							append([]string{"memory-pending"}, mine...),
							append(slices.Clone(change), "--id", "m-0000000000000031", "--seen", zero, "--body", "新值甲"),
							append(slices.Clone(change), "--id", "m-0000000000000031", "--seen", version, "--body", "新值"),
							append(slices.Clone(change), "--id", "m-0000000000000031", "--seen", version, "--title", "乾淨的標題"),
							append(slices.Clone(change), "--kind", "decision", "--scope", "project:"+f.idA, "--title", "共用決策", "--body", "不同的內容"),
							append(slices.Clone(change), "--kind", "lesson", "--scope", "global", "--level", "red", "--reason", "原因", "--title", "新的紅燈", "--body", "內容"),
							append(append([]string{"memory-pending"}, mine...), "--id", "m-0000000000000032", "--seen", pending, "--accept"),
							append(append([]string{"memory-pending"}, mine...), "--id", "m-0000000000000032", "--seen", pending, "--discard"),
							{"project-show"}, {"project-show", "--project", f.idA},
							{"project-update", "--progress", "新進度"}, {"project-update", "--project", f.idA, "--progress", "新進度"},
							{"memory-import"}, {"memory-import", "--hidden"}, {"memory-history", chat}, {"memory-import-source"},
							{"memory-import-apply", "--item", chat, "--scope", "global", "--confirm"}, {"memory-import-apply", "--item", chat, "--exclude"},
						} {
							var out bytes.Buffer
							code := run(args, &out, &out)
							runs++
							// 列出來源要有不受限的授權，排除項目要能寫入來源的範圍，有隔離對象時本來就不允許。
							if args[0] != "memory-import-source" && args[len(args)-1] != "--exclude" {
								codes[isolated] = append(codes[isolated], code)
							}
							for part := range reached {
								reached[part] = reached[part] || isolated && strings.Contains(out.String(), part)
							}
							if !isolated {
								continue
							}
							for _, part := range []string{f.idB, "乙", strings.ToLower(path)} {
								if strings.Contains(strings.ToLower(out.String()), part) {
									t.Errorf("%s 的 munin %v 說出 %q：\n%s", rel, args, part, out.String())
									break
								}
							}
						}
						if undo != nil {
							undo()
						}
					}
					// 概覽目錄的檔名就是歸屬，屬於乙的檔案隔離後本來就不能讀寫。
					if !strings.HasSuffix(dir, "project-overviews") && !slices.Equal(codes[false], codes[true]) {
						t.Errorf("%s/%s：隔離改變了結束碼 %v → %v", dir, name, codes[false], codes[true])
					}
				}
			}
		})
	}
	t.Logf("共執行 %d 次命令", runs)
	for part, ok := range reached { // 確認真的走到各種失敗的訊息
		if !ok {
			t.Errorf("沒有任何輸出含 %q", part)
		}
	}
}

// 錯誤訊息的文字也不能引用檔案的內容：甲有權讀寫的條目，欄名、識別或欄位的值可能寫著乙的識別。
func TestFailuresNeverQuoteWhatTheFileSays(t *testing.T) {
	const own = "m-0000000000000100"
	zero := strings.Repeat("0", 64)
	refused := 0
	for name, change := range map[string]func(entry, id string) string{
		"重複的欄名": func(e, id string) string { return strings.Replace(e, "} -->", `,"`+id+`":1,"`+id+`":2} -->`, 1) },
		"含空白的重複欄名": func(e, id string) string {
			return strings.Replace(e, "} -->", `,"private/代號 `+id+` 副本.md":1,"private/代號 `+id+` 副本.md":2} -->`, 1)
		},
		"含已知欄位的重複": func(e, id string) string {
			return strings.Replace(e, "} -->", `,"`+id+`":1,"`+id+`":2,"Status":"active"} -->`, 1)
		},
		"種類": func(e, id string) string { return strings.Replace(e, `"kind":"decision"`, `"kind":"`+id+`"`, 1) },
		"狀態": func(e, id string) string { return strings.Replace(e, `"status":"active"`, `"status":"`+id+`"`, 1) },
		"等級": func(e, id string) string { return strings.Replace(e, "} -->", `,"level":"`+id+`"} -->`, 1) },
		"要更新的識別": func(e, id string) string {
			return strings.Replace(e, `"status":"active"`, `"status":"pending","replaces":"`+id+`"`, 1)
		},
		"自訂欄位的值":    func(e, id string) string { return strings.Replace(e, "} -->", `,"note":"project:`+id+`"} -->`, 1) },
		"正文提到專案的識別": func(e, id string) string { return e + "見 project:" + id + "\n" },
		"另有相同識別的條目": func(e, id string) string { return e + "\n" + strings.Replace(e, "}", `,"`+id+`":1}`, 1) },
	} {
		f := newReadFixture(t)
		memoryAccess(t, exitOK, "--limit", "project:"+f.idB+"=isolated")
		f.add(t, "decisions/quoted.md", change(item(0x100, "甲的決策", "decision", `"project:`+f.idA+`"`, "active", "", "舊值")+"\n", f.idB))
		data, _ := os.ReadFile(filepath.Join(f.library, "decisions", "quoted.md"))
		seen := zero
		if entries := memory.ParseDocument(data).Entries(); len(entries) > 0 {
			seen = entries[0].Version()
		}
		for _, args := range [][]string{
			{"memory-write", "--project", f.idA, "--basis", "requested", "--id", own, "--seen", seen, "--body", "新值"},
			{"memory-write", "--project", f.idA, "--basis", "requested", "--id", own, "--seen", seen, "--title", "新標題", "--confirm"},
			{"memory-pending", "--project", f.idA, "--id", own, "--seen", seen, "--accept"},
			{"memory-pending", "--project", f.idA, "--id", own, "--seen", zero, "--discard"},
			{"project-update", "--progress", "新進度"}, {"project-show"},
		} {
			var out bytes.Buffer
			code := run(args, &out, &out)
			if code != exitOK {
				refused++
			}
			if strings.Contains(strings.ToLower(out.String()), f.idB) {
				t.Errorf("%s：munin %v（%d）說出乙的識別：\n%s", name, args, code, out.String())
			}
			if code != exitOK && strings.HasPrefix(name, "重複的") && args[0] == "memory-write" {
				wantContains(t, out.String(), "條目 "+own, "有重複的自訂欄位", "每個欄位只保留要使用的一個")
			}
		}
	}
	if refused < 20 {
		t.Errorf("只有 %d 個命令失敗，沒有測到錯誤訊息", refused)
	}
}
