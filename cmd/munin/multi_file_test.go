package main

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"milktea-munin/memory"
)

// B26：會寫入一個以上檔案的操作，任何一個檔案不能改寫時，整個使用者環境的檔案、目錄與內容都與執行前相同。

// obstacle 讓 file 不能改寫，path 是完整路徑。
type obstacle struct {
	name  string
	place func(t *testing.T, full string) (undo func())
	fails bool // 一定要失敗。標記只在特定情況拒絕，其他操作照常執行
}

func none() {}

func nearestDir(full string) string {
	dir := filepath.Dir(full)
	for {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			return dir
		}
		dir = filepath.Dir(dir)
	}
}

func blockers(t *testing.T) []obstacle {
	list := []obstacle{
		{"目錄不能寫入", func(t *testing.T, full string) func() {
			dir := nearestDir(full)
			if err := os.Chmod(dir, 0o500); err != nil {
				t.Fatal(err)
			}
			return func() { os.Chmod(dir, 0o700) }
		}, true},
		{"編碼錯誤", func(t *testing.T, full string) func() {
			old, _ := os.ReadFile(full)
			write(t, full, string(old)+"\n\xff\xfe\n")
			return none
		}, true},
		{"同名的目錄", func(t *testing.T, full string) func() {
			if _, err := os.Stat(full); err != nil {
				dir := nearestDir(full)
				os.MkdirAll(full, 0o700)
				first, _, _ := strings.Cut(strings.TrimPrefix(full, dir+string(filepath.Separator)), string(filepath.Separator))
				return func() { os.RemoveAll(filepath.Join(dir, first)) }
			}
			return nil
		}, true},
		{"目錄的位置是檔案", func(t *testing.T, full string) func() {
			if _, err := os.Stat(filepath.Dir(full)); err != nil {
				write(t, filepath.Dir(full), "內容\n")
				return func() { os.Remove(filepath.Dir(full)) }
			}
			return nil
		}, true},
		{"有標記", func(t *testing.T, full string) func() {
			old, _ := os.ReadFile(full)
			write(t, full, strings.TrimRight(string(old), "\n")+"\n"+guardMark)
			return none
		}, false},
	}
	probe := filepath.Join(t.TempDir(), "x")
	os.Mkdir(probe, 0o500)
	if f, err := os.Create(filepath.Join(probe, "x")); err == nil {
		f.Close()
		t.Log("目前帳號不受目錄權限限制，略過「目錄不能寫入」")
		return list[1:]
	}
	return list
}

func TestMultiFileWritesAreAllOrNothing(t *testing.T) {
	onDay(t, "2026-01-05")
	t.Setenv("MUNIN_EPHEMERAL", "0")
	g := newOverviewGuard(t)
	own := "project-overviews/" + g.idA + ".md"
	scope := `"project:` + g.idA + `"`
	target := func(level string) string {
		return strings.Replace(lesson(0x80, level, "檢查", scope, "先備份。"), "2026-01-06", "2026-01-05", 1)
	}
	candidate := strings.NewReplacer("m-0000000000000080", "m-0000000000000081", `"active"`, `"pending","replaces":"m-0000000000000080"`, "先備份。", "先備份再驗證。")
	version := func(text string) string { return memory.ParseDocument([]byte(text)).Entries()[0].Version() }
	overview := version(g.base["agents-memory/"+own])
	raise := []string{"memory-write", "--basis", "requested", "--id", "m-0000000000000080", "--seen", version(target("yellow")), "--level", "orange"}
	accept := func(level string) []string {
		return []string{"memory-pending", "--id", "m-0000000000000081", "--seen", version(candidate.Replace(target(level))), "--current", version(target("yellow")), "--accept"}
	}
	orange := "lessons/orange/project-" + g.idA + ".md"
	existing := []string{orange, lesson(0x82, "orange", "其他", scope, "其他內容。")}
	daily := "daily/2026-01-05.md"

	type operation struct {
		files []string // 先放入的檔案與內容
		args  []string
		gone  string   // 先移除的檔案
		wrote []string // 成功時會改變的檔案
	}
	operations := map[string]operation{
		"更新進度":                     {nil, []string{"project-update", "--seen", overview, "--progress", "新進度"}, "", []string{daily, own}},
		"更新進度，當日摘要不存在":             {nil, []string{"project-update", "--seen", overview, "--progress", "新進度"}, "daily", []string{daily, own}},
		"拆成另一個專案":                  {nil, []string{"project-update", "--new", "--seen", overview, "--progress", "新進度"}, "", nil},
		"登記新專案並記錄進度":               {nil, []string{"project-update", "--new", "--dir", g.other, "--progress", "新進度"}, "", nil},
		"登記新專案，兩個目錄都不存在":           {nil, []string{"project-update", "--new", "--dir", g.other, "--progress", "新進度"}, "daily", nil},
		"採用在另一個檔案的候選":              {[]string{"lessons/yellow/x.md", target("yellow"), "notes.md", candidate.Replace(target("yellow"))}, accept("yellow"), "", []string{"lessons/yellow/x.md", "notes.md"}},
		"採用概覽目錄內的候選":               {[]string{"lessons/yellow/x.md", target("yellow"), own, candidate.Replace(target("yellow"))}, accept("yellow"), "", []string{"lessons/yellow/x.md", own}},
		"採用後候選的檔案變成空白":             {[]string{"lessons/yellow/x.md", target("yellow"), "decisions/y.md", candidate.Replace(target("yellow"))}, accept("yellow"), "", []string{"lessons/yellow/x.md", "decisions/y.md"}},
		"採用後目的檔、來源檔與候選檔都改變，目的檔不存在": {[]string{"lessons/yellow/x.md", target("yellow"), "notes.md", candidate.Replace(target("orange"))}, accept("orange"), "", []string{orange, "lessons/yellow/x.md", "notes.md"}},
	}
	for at, source := range map[string]string{"一般位置": "lessons/yellow/x.md", "概覽檔案": own, "概覽目錄": "project-overviews/copy.md", "其他位置": "notes.md"} {
		for have, files := range map[string][]string{"目的檔存在": existing, "目的檔不存在": nil, "目的目錄不存在": nil} {
			gone := ""
			if have == "目的目錄不存在" {
				gone = "lessons/orange"
			}
			files = append(slices.Clone(files), source, target("yellow"))
			operations["更正等級，來源在"+at+"，"+have] = operation{files, raise, gone, []string{orange, source}}
			if at == "概覽目錄" { // 這個檔名另加了範圍，候選不是它的更正
				continue
			}
			files = append(files, "preferences/z.md", candidate.Replace(target("orange")))
			operations["採用改變等級的候選，來源在"+at+"，"+have] = operation{files, accept("orange"), gone, []string{orange, source, "preferences/z.md"}}
		}
	}
	// 命令依目前內容產生，因此換成這些識別目前的版本。
	owners := map[string]string{overview: g.ids[0], version(target("yellow")): "m-0000000000000080"}
	for _, level := range []string{"yellow", "orange"} {
		owners[version(candidate.Replace(target(level)))] = "m-0000000000000081"
	}
	obstacles, tried, partly, kept := blockers(t), 0, 0, 0
	for name, op := range operations {
		t.Run(name, func(t *testing.T) {
			start := func() map[string]string {
				restore(t, g.home, g.base)
				if op.gone != "" {
					os.RemoveAll(filepath.Join(g.library, op.gone))
				}
				for i := 0; i < len(op.files); i += 2 {
					g.add(t, op.files[i], strings.TrimRight(op.files[i+1], "\n")+"\n") // 結尾與 Munin 寫入時相同，補上空行也看得出來
				}
				return snapshot(t, g.home)
			}
			before := start()
			code, out, after := g.run(t, op.args)
			if code != exitOK {
				t.Fatalf("沒有阻礙時應成功，結束碼 %d\n%s", code, out)
			}
			var wrote []string
			for file := range after {
				if rel, ok := strings.CutPrefix(file, "agents-memory/"); ok && !strings.HasSuffix(file, "/") && before[file] != after[file] {
					wrote = append(wrote, rel)
				}
			}
			for file := range before {
				if rel, ok := strings.CutPrefix(file, "agents-memory/"); ok && !strings.HasSuffix(file, "/") && !slices.Contains(names(after), file) {
					wrote = append(wrote, rel)
				}
			}
			slices.Sort(wrote)
			if want := slices.Sorted(slices.Values(op.wrote)); len(wrote) < 2 || op.wrote != nil && !slices.Equal(wrote, want) {
				t.Fatalf("成功時改變的檔案是 %v，預期 %v", wrote, want)
			}
			for _, file := range wrote {
				for _, o := range obstacles {
					start()
					undo := o.place(t, filepath.Join(g.library, filepath.FromSlash(file)))
					if undo == nil {
						continue // 不適用
					}
					tried++
					before := snapshot(t, g.home)
					code, out, after := g.run(t, op.args)
					temp := leftovers(t, g.home)
					undo()
					if code == exitOK && o.fails {
						t.Errorf("%s %s，仍回報成功：\n%s", file, o.name, out)
					}
					if diff := changes(before, after); code != exitOK && diff != "" {
						t.Errorf("%s %s，結束碼 %d，但有變更：\n%s", file, o.name, code, diff)
					}
					if temp != "" {
						t.Errorf("%s %s，留下暫存檔 %s", file, o.name, temp)
					}
				}
			}

			// 其中一部分檔案的內容已與寫入後相同，因此可能有檔案不需改變，例如現值已與候選相同。
			for done := 1; done < 1<<len(wrote)-1; done++ {
				start()
				var same []string
				for i, file := range wrote {
					if done>>i&1 == 0 {
						continue
					}
					same = append(same, file)
					if text, ok := after["agents-memory/"+file]; ok {
						write(t, filepath.Join(g.library, filepath.FromSlash(file)), text)
					} else {
						os.Remove(filepath.Join(g.library, filepath.FromSlash(file)))
					}
				}
				before, versions := snapshot(t, g.home), map[string]string{}
				for _, text := range before {
					for _, e := range memory.ParseDocument([]byte(text)).Entries() {
						versions[e.ID] = e.Version()
					}
				}
				args := slices.Clone(op.args)
				for i, arg := range args {
					args[i] = cmp.Or(versions[owners[arg]], arg)
				}
				code, out, got := attempt(t, g, args)
				partly++
				label := fmt.Sprintf("%v 已是寫入後的內容，結束碼 %d", same, code)
				switch {
				case code < exitOK || code > exitNeedsConfirm:
					t.Errorf("%s：\n%s\n%s", label, out, changes(before, got))
				case code != exitOK:
					if diff := changes(before, got); diff != "" {
						t.Errorf("%s，但有變更：\n%s", label, diff)
					}
				default:
					kept++
					state, accepted := "無變化", slices.Contains(args, "--accept")
					for _, file := range wrote {
						at := "agents-memory/" + file
						text, ok := got[at]
						want, wanted := after[at]
						old, had := before[at]
						if text != old || ok != had {
							state = "已保存"
						}
						if (text != want || ok != wanted) && (accepted || text != old || ok != had) {
							t.Errorf("%s，但 %s 不是寫入後的內容：\n%s", label, file, text)
						}
					}
					wantContains(t, out, state)
					if accepted {
						wantContains(t, out, "有效內容：檢查")
					}
				}
			}
		})
	}
	t.Logf("%d 種阻礙，%d 種部分檔案已是寫入後的內容（%d 種成功）", tried, partly, kept)
	if tried < 150 || partly < len(operations)*2 || kept == 0 {
		t.Errorf("只檢查了 %d 種阻礙與 %d 種部分寫入，後者 %d 種成功", tried, partly, kept)
	}
}

// attempt 執行命令，程式崩潰時結束碼為負數。
func attempt(t *testing.T, g overviewGuard, args []string) (code int, out string, after map[string]string) {
	t.Helper()
	defer func() {
		if p := recover(); p != nil {
			code, out, after = -1, fmt.Sprint("崩潰：", p), snapshot(t, g.home)
		}
	}()
	return g.run(t, args)
}

// B28：候選與現值的內容相同而在不同檔案時，現值的檔案不需改變，採用只移除候選。
func TestAcceptingWhatIsAlreadyCurrent(t *testing.T) {
	g := newOverviewGuard(t)
	accept := regexp.MustCompile(`採用：munin (.*--accept)`)
	check := func(name, id string) {
		t.Helper()
		offered := accept.FindStringSubmatch(munin(t, exitOK, "memory-pending"))
		if offered == nil {
			t.Fatalf("%s：清單沒有採用命令", name)
		}
		before := snapshot(t, g.home)
		code, out, after := attempt(t, g, strings.Fields(offered[1]))
		if code != exitOK {
			t.Errorf("%s：結束碼 %d\n%s", name, code, out)
			return
		}
		wantContains(t, out, "本機：已保存", "有效內容：檢查", "識別："+id, "先備份再驗證。")
		wantLacks(t, munin(t, exitOK, "memory-pending"), "檢查")
		if diff := changes(before, after); strings.Contains(diff, id) {
			t.Errorf("%s：現值不應改變\n%s", name, diff)
		}
	}
	version := func(out string) string {
		return regexp.MustCompile(`版本：([0-9a-f]{64})`).FindStringSubmatch(out)[1]
	}
	clear := func() {
		restore(t, g.home, g.base)
		os.Remove(filepath.Join(g.library, "notes.md")) // 只留下這裡建立的候選
		os.Remove(filepath.Join(g.library, "preferences", "z.md"))
		os.Remove(filepath.Join(g.library, "project-overviews", g.idB+".md"))
	}

	// 只用命令產生：以舊版本更正另存候選，之後現值搬到另一個檔案並改成相同的內容。
	clear()
	requested := []string{"memory-write", "--basis", "requested"}
	out := munin(t, exitOK, append(requested, "--kind", "lesson", "--level", "yellow", "--reason", "原因", "--scope", "global", "--title", "檢查", "--body", "先備份。")...)
	id := regexp.MustCompile(`m-[0-9a-f]{16}`).FindString(out)
	correct := func(code int, args ...string) string {
		t.Helper()
		return munin(t, code, slices.Concat(requested, []string{"--id", id}, args)...)
	}
	first := version(out)
	second := version(correct(exitOK, "--seen", first, "--body", "先驗證。"))
	correct(exitNeedsConfirm, "--seen", first, "--level", "orange", "--body", "先備份再驗證。")
	third := version(correct(exitOK, "--seen", second, "--level", "orange"))
	correct(exitOK, "--seen", third, "--body", "先備份再驗證。")
	check("由命令產生", id)

	// 手動放置，候選有沒有指定現值都相同。
	for name, replaces := range map[string]string{"指定現值": `,"replaces":"m-0000000000000090"`, "同主題": ""} {
		clear()
		g.add(t, "preferences/a.md", item(0x90, "檢查", "preference", `"global"`, "active", "", "先備份再驗證。"))
		g.add(t, "notes.md", item(0x91, "檢查", "preference", `"global"`, "pending", replaces, "先備份再驗證。"))
		check("手動放置，"+name, "m-0000000000000090")
	}
}

// 沒有完全還原時不能宣稱既有內容未變更。
func TestFailureSaysWhenFilesWereNotRestored(t *testing.T) {
	for err, want := range map[error]string{
		errors.New("合成原因"):                                     "本機：未保存，既有內容未變更",
		errors.Join(errors.New("合成原因"), memory.ErrNotRestored): "本機：未保存，部分檔案可能已變更",
	} {
		var out strings.Builder
		if code := writeFailure(err, &out, &out); code != exitFailed || strings.Count(out.String(), "本機：") != 1 {
			t.Errorf("結束碼 %d\n%s", code, out.String())
		}
		wantContains(t, out.String(), "合成原因", want)
	}
}

func leftovers(t *testing.T, root string) (found string) {
	t.Helper()
	filepath.WalkDir(root, func(at string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.Contains(path.Base(at), ".md.") {
			found = at
		}
		return err
	})
	return found
}
