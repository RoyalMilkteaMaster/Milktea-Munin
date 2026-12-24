package main

import (
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"milktea-munin/memory"
)

// 註解的已知欄位不分大小寫，只有一種意義。任何改寫都只留下一個正式名稱的欄位，自訂欄位與它的大小寫維持原樣。
func TestKnownFieldsHaveOneNameInAnyCase(t *testing.T) {
	commands := map[string]func(t *testing.T, f importFixture, current, proposal memory.Entry){
		"採用候選": func(t *testing.T, f importFixture, current, proposal memory.Entry) {
			munin(t, exitOK, "memory-pending", "--id", proposal.ID, "--seen", proposal.Version(), "--current", current.Version(), "--accept")
			if len(stored(t, f.library, "pending")) != 0 {
				t.Error("採用後不應仍有待確認內容")
			}
		},
		"更正": func(t *testing.T, _ importFixture, current, _ memory.Entry) {
			revise(t, exitOK, current, current.Version(), "--body", current.Body+"\n- 補充")
		},
		"封存再恢復": func(t *testing.T, f importFixture, current, _ memory.Entry) {
			munin(t, exitOK, "memory-archive", "--id", current.ID, "--seen", current.Version())
			e := only(t, stored(t, f.library, "archived"))
			munin(t, exitOK, "memory-archive", "--id", e.ID, "--seen", e.Version(), "--undo")
		},
		"更新進度": func(t *testing.T, f importFixture, _, _ memory.Entry) { progress(t, f, "進行中") },
	}
	fields := []string{"id", "kind", "scope", "sources", "status", "progress_marks", "replaces"}
	for _, command := range slices.Sorted(maps.Keys(commands)) {
		for _, name := range append(fields, "全部") {
			for _, where := range []string{"現值", "候選"} {
				if name == "replaces" && where == "現值" || where == "候選" && command != "採用候選" {
					continue
				}
				t.Run(command+"/"+where+"/"+name, func(t *testing.T) {
					f := newImport(t)
					progress(t, f, "已完成")
					daily := filepath.Join(f.library, "daily", "2026-01-05.md")
					e := only(t, dailies(t, f))
					if command == "採用候選" {
						revise(t, exitNeedsConfirm, e, "0", "--body", "- 已完成\n- 候選")
					}
					target := map[string]string{"現值": e.ID}[where]
					if target == "" {
						target = only(t, stored(t, f.library, "pending")).ID
					}
					raw := rawOf(t, daily, target)
					comment := strings.Replace(raw, `{"id"`, `{"Owner":"使用者","id"`, 1)
					for _, field := range fields {
						if name == field || name == "全部" {
							comment = strings.Replace(comment, `"`+field+`":`, `"`+strings.ToUpper(field)+`":`, 1)
						}
					}
					write(t, daily, strings.Replace(readFile(t, daily), raw, comment, 1))
					if got := only(t, dailies(t, f)); got.ID != e.ID || !slices.Equal(got.Progress, e.Progress) || !slices.Equal(got.Scope, e.Scope) {
						t.Fatalf("改名後應仍是同一筆：%+v", got)
					}
					var proposal memory.Entry
					if command == "採用候選" {
						proposal = only(t, stored(t, f.library, "pending"))
					}
					commands[command](t, f, only(t, dailies(t, f)), proposal)
					got := only(t, dailies(t, f))
					if got.ID != e.ID || !slices.Contains(strings.Split(got.Body, "\n"), "- 已完成") || !slices.Contains(got.Progress, e.Progress[0]) {
						t.Errorf("改寫後應仍是同一筆，歸屬不變：%+v", got)
					}
					raw = rawOf(t, daily, got.ID)
					for _, field := range fields[:6] {
						if found := regexp.MustCompile(`(?i)"`+field+`":`).FindAllString(raw, -1); !slices.Equal(found, []string{`"` + field + `":`}) {
							t.Errorf("%s 應只有一個正式名稱的欄位，實際 %q：\n%s", field, found, raw)
						}
					}
					wantContains(t, raw, `"Owner":"使用者"`)
					target2 := overviewOf(t, f, f.idA) // 仍認得自動寫入的進度
					lifecycle(t, exitOK, "memory-forget", target2)
					if line := "- " + map[bool]string{true: "進行中", false: "已完成"}[command == "更新進度"]; strings.Contains(readFile(t, daily), line+"\n") {
						t.Errorf("遺忘概覽後不應仍有 %q：\n%s", line, readFile(t, daily))
					}
				})
			}
		}
	}
}

// 同一欄位有兩個值時，改寫只能留下一個。讀取仍以最後一個為準，改寫則在變更任何資料以前拒絕。
func TestEntriesWithARepeatedFieldAreNotRewritten(t *testing.T) {
	for name, extra := range map[string]string{
		"已知欄位的大小寫不同": `"STATUS":"active",`,
		"已知欄位的名稱相同":  `"kind":"daily",`,
		"識別":         `"Id":"m-0000000000000001",`,
		"來源":         `"Sources":["user:2026-01-01"],`,
		"進度的標記":      `"PROGRESS_MARKS":["0000000000000001"],`,
		"自訂欄位":       `"owner":"甲","owner":"乙",`,
	} {
		for _, where := range []string{"現值", "候選"} {
			t.Run(name+"/"+where, func(t *testing.T) {
				f := newImport(t)
				progress(t, f, "已完成")
				daily := filepath.Join(f.library, "daily", "2026-01-05.md")
				e := only(t, dailies(t, f))
				revise(t, exitNeedsConfirm, e, "0", "--body", "- 已完成\n- 候選")
				raw := rawOf(t, daily, e.ID)
				if where == "候選" {
					raw = rawOf(t, daily, only(t, stored(t, f.library, "pending")).ID)
				}
				write(t, daily, strings.Replace(readFile(t, daily), raw, strings.Replace(raw, `{"id"`, "{"+extra+`"id"`, 1), 1))
				e = only(t, dailies(t, f))
				p := only(t, stored(t, f.library, "pending"))
				before := snapshot(t, f.home)
				refused := func(args ...string) {
					t.Helper()
					wantContains(t, munin(t, exitUsage, args...), "不只一個", "只保留要使用的一個")
					wantSame(t, before, snapshot(t, f.home))
				}
				refused("memory-pending", "--id", p.ID, "--seen", p.Version(), "--current", e.Version(), "--accept")
				if where == "現值" {
					refused("memory-write", "--id", e.ID, "--seen", e.Version(), "--basis", "requested", "--confirm", "--title", "新標題")
					refused("memory-archive", "--id", e.ID, "--seen", e.Version())
				}
				if where == "候選" { // 現值可以更正。內容相同的候選還有另一個值，因此不自動結案
					file := readFile(t, daily)
					revise(t, exitOK, e, e.Version(), "--body", p.Body)
					if left := only(t, stored(t, f.library, "pending")); left.Version() != p.Version() {
						t.Errorf("候選不應改變：%+v", left)
					}
					write(t, daily, file)
				}
				// 遺忘不改寫欄位，可以逐位元組復原。
				target, all := overviewOf(t, f, f.idA), snapshot(t, f.library)
				lifecycle(t, exitOK, "memory-forget", target)
				if name != "進度的標記" {
					wantLacks(t, readFile(t, daily), "- 已完成\n")
				}
				munin(t, exitOK, "memory-restore", "--id", target[1])
				wantSame(t, all, snapshot(t, f.library))

				// 整筆遺忘時，不能放回原處就要另外寫入，因此先請使用者修正。徹底刪除不受影響。
				target, before = []string{"--id", e.ID, "--seen", e.Version()}, snapshot(t, f.home)
				wantContains(t, munin(t, exitNeedsConfirm, append([]string{"memory-forget"}, target...)...), "請使用者修正檔案後再遺忘", "memory-purge --id "+e.ID)
				wantSame(t, before, snapshot(t, f.home))
				out := lifecycle(t, exitNeedsConfirm, "memory-purge", target[:2])
				lifecycle(t, exitOK, "memory-purge", target[:2], "--confirm", field(t, out, "範圍代碼："))
				if left := append(dailies(t, f), stored(t, f.library, "pending")...); len(left) != 0 {
					t.Errorf("徹底刪除後不應仍有內容：%+v", left)
				}
			})
		}
	}
}

// 寫入前最後以整個檔案的文字重新解析，與預期不同就不變更。採用時移除候選會讓前面未關閉的圍欄涵蓋後面的手寫標題。
func TestWritesThatWouldReadBackDifferentlyAreRefused(t *testing.T) {
	f := newImport(t)
	progress(t, f, "已完成")
	daily := filepath.Join(f.library, "daily", "2026-01-05.md")
	e := only(t, dailies(t, f))
	revise(t, exitNeedsConfirm, e, "0", "--body", "- 已完成\n- 候選")
	p := only(t, stored(t, f.library, "pending"))
	current, proposal := rawOf(t, daily, e.ID), rawOf(t, daily, p.ID)
	write(t, daily, current+"\n\n## 手寫\n```text\n沒有關閉的圍欄\n\n"+proposal+"\n\n## 手寫的標題\n內容\n")
	before := snapshot(t, f.home)
	for _, args := range [][]string{
		{"memory-pending", "--id", p.ID, "--seen", p.Version(), "--current", e.Version(), "--accept"},
		{"memory-write", "--id", e.ID, "--seen", e.Version(), "--basis", "requested", "--confirm", "--body", p.Body},
	} {
		wantContains(t, munin(t, exitUsage, args...), "寫入後的內容會與預期不同，未變更")
		wantSame(t, before, snapshot(t, f.home))
	}
}

// 使用者的摘要不論先後，同一天都不能有兩份同名的。仍是自動的摘要不算，可以與使用者的同名摘要並存。
func TestUsersSummariesNeverShareATitleInEitherOrder(t *testing.T) {
	const own = "使用者的摘要"
	setup := func(t *testing.T) (f importFixture, daily string, automatic memory.Entry) {
		f = newImport(t)
		munin(t, exitOK, "project-update", "--dir", f.a, "--seen", overviewOf(t, f, f.idA)[3], "--name", "Synth", "--progress", "已完成")
		return f, filepath.Join(f.library, "daily", "2026-01-05.md"), only(t, dailies(t, f))
	}
	add := func(t *testing.T, f importFixture, code int, title string) string {
		t.Helper()
		return remember(t, code, "--basis", "requested", "--confirm", "--kind", "daily", "--scope", "project:"+f.idA, "--title", title, "--body", own)
	}
	mine := func(t *testing.T, f importFixture) memory.Entry {
		t.Helper()
		return only(t, slices.DeleteFunc(dailies(t, f), func(e memory.Entry) bool { return e.Body != own }))
	}
	for name, change := range map[string]func(t *testing.T, f importFixture, daily string, e memory.Entry){
		"更正標題與正文": func(t *testing.T, _ importFixture, _ string, e memory.Entry) {
			revise(t, exitOK, e, e.Version(), "--title", "原有摘要", "--body", "- 已完成\n手寫")
		},
		"只更正標題": func(t *testing.T, _ importFixture, _ string, e memory.Entry) {
			revise(t, exitOK, e, e.Version(), "--title", "原有摘要")
		},
		"採用候選": func(t *testing.T, f importFixture, _ string, e memory.Entry) {
			revise(t, exitNeedsConfirm, e, "0", "--title", "原有摘要", "--body", "- 已完成\n手寫")
			p := only(t, stored(t, f.library, "pending"))
			munin(t, exitOK, "memory-pending", "--id", p.ID, "--seen", p.Version(), "--current", e.Version(), "--accept")
		},
		"手動加上一行與改標題": func(t *testing.T, _ importFixture, daily string, _ memory.Entry) {
			write(t, daily, strings.Replace(readFile(t, daily), "## Synth", "## 原有摘要", 1)+"手寫\n")
		},
		"手動加上自訂欄位與改標題": func(t *testing.T, _ importFixture, daily string, _ memory.Entry) {
			write(t, daily, strings.NewReplacer("## Synth", "## 原有摘要", `{"id"`, `{"owner":"使用者","id"`).Replace(readFile(t, daily)))
		},
	} {
		t.Run("後來才更名/"+name, func(t *testing.T) {
			f, daily, e := setup(t)
			change(t, f, daily, e)
			add(t, f, exitOK, "另一份")
			second, before := mine(t, f), snapshot(t, f.library)
			wantContains(t, revise(t, exitUsage, second, second.Version(), "--title", "原有摘要"), "同主題", "使用不同標題", e.ID)
			wantSame(t, before, snapshot(t, f.library))
			// 更名的候選也一樣。
			revise(t, exitNeedsConfirm, second, "0", "--title", "原有摘要")
			p := only(t, stored(t, f.library, "pending"))
			before = snapshot(t, f.library)
			wantContains(t, munin(t, exitUsage, "memory-pending", "--id", p.ID, "--seen", p.Version(), "--current", second.Version(), "--accept"), "同主題", e.ID)
			wantSame(t, before, snapshot(t, f.library))
			// 新增同名的內容時，原有的那一份就是現值。
			add(t, f, exitNeedsConfirm, "原有摘要")
			if n := len(dailies(t, f)); n != 2 {
				t.Errorf("有效摘要應仍為兩份，實際 %d", n)
			}
		})
	}
	t.Run("仍是自動的可以並存", func(t *testing.T) {
		f, daily, e := setup(t)
		add(t, f, exitOK, "另一份")
		second := mine(t, f)
		revise(t, exitOK, second, second.Version(), "--title", "Synth")
		progressNamed := overviewOf(t, f, f.idA)
		munin(t, exitOK, "project-update", "--dir", f.a, "--seen", progressNamed[3], "--progress", "進行中")
		if got := rawOf(t, daily, e.ID); !strings.HasSuffix(got, "-->\n- 已完成\n- 進行中") {
			t.Errorf("新的進度應加入自動的那一份：\n%s", got)
		}
		if got := mine(t, f); got.Title != "Synth" {
			t.Errorf("使用者的摘要不應改變：%+v", got)
		}
		archived := mine(t, f) // 封存再恢復也不改變並存
		munin(t, exitOK, "memory-archive", "--id", archived.ID, "--seen", archived.Version())
		archived = only(t, stored(t, f.library, "archived"))
		munin(t, exitOK, "memory-archive", "--id", archived.ID, "--seen", archived.Version(), "--undo")

		// 手動加入內容後成為使用者的。早已並存的不要求改名就能封存，但不能再恢復成兩份。
		write(t, daily, strings.Replace(readFile(t, daily), "- 進行中\n", "- 進行中\n手寫\n", 1))
		mixed := only(t, slices.DeleteFunc(dailies(t, f), func(x memory.Entry) bool { return x.ID != e.ID }))
		munin(t, exitOK, "memory-archive", "--id", mixed.ID, "--seen", mixed.Version())
		mixed = only(t, stored(t, f.library, "archived"))
		before := snapshot(t, f.library)
		wantContains(t, munin(t, exitUsage, "memory-archive", "--id", mixed.ID, "--seen", mixed.Version(), "--undo"), "同主題")
		wantSame(t, before, snapshot(t, f.library))
	})
}
