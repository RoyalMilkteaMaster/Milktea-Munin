package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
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
	custom := []string{`"Owner":"使用者"`, `"":"空"`, `" ":"空白"`, `"` + strings.Repeat("長", 5000) + `":"很長"`} // 不重複時，任何欄名都保留
	fields := []string{"id", "kind", "scope", "sources", "status", "progress_sum", "replaces"}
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
					mine, comment := command == "更新進度", raw // 有自訂欄位的不再是 Munin 的一筆，不會加入進度
					if !mine {
						comment = strings.Replace(raw, `{"id"`, `{`+strings.Join(custom, ",")+`,"id"`, 1)
					}
					for _, field := range fields {
						if name == field || name == "全部" {
							comment = strings.Replace(comment, `"`+field+`":`, `"`+strings.ToUpper(field)+`":`, 1)
						}
					}
					write(t, daily, strings.Replace(readFile(t, daily), raw, comment, 1))
					if got := only(t, dailies(t, f)); got.ID != e.ID || !slices.Equal(got.Scope, e.Scope) {
						t.Fatalf("改名後應仍是同一筆：%+v", got)
					}
					var proposal memory.Entry
					if command == "採用候選" {
						proposal = only(t, stored(t, f.library, "pending"))
					}
					commands[command](t, f, only(t, dailies(t, f)), proposal)
					got := only(t, dailies(t, f))
					if got.ID != e.ID || !slices.Contains(strings.Split(got.Body, "\n"), "- 已完成") || (got.Sum != "") != mine {
						t.Errorf("改寫後應仍是同一筆，使用者的不留下摘要：%+v", got)
					}
					raw = rawOf(t, daily, got.ID)
					for _, field := range fields[:6] {
						if field == "progress_sum" && !mine {
							continue
						}
						if found := regexp.MustCompile(`(?i)"`+field+`":`).FindAllString(raw, -1); !slices.Equal(found, []string{`"` + field + `":`}) {
							t.Errorf("%s 應只有一個正式名稱的欄位，實際 %q：\n%s", field, found, raw)
						}
					}
					if !mine {
						wantContains(t, raw, custom...)
					}
					lifecycle(t, exitOK, "memory-forget", overviewOf(t, f, f.idA))
					if left := dailies(t, f); (len(left) == 0) != mine {
						t.Errorf("遺忘概覽時應整筆移出 %v：%+v", mine, left)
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
		"整筆的摘要":      `"PROGRESS_SUM":"0000000000000001","progress_sum":"0000000000000002",`,
		"自訂欄位":       `"owner":"甲","owner":"乙",`,
		// 任何文字都是合法的欄名，後面的欄位也不能取消前面已發現的重複。
		"空欄名":         `"":1,"":2,`,
		"自訂欄位與空欄名":    `"owner":"甲","owner":"乙","":1,"":2,`,
		"空欄名與自訂欄位":    `"":1,"":2,"owner":"甲","owner":"乙",`,
		"已知欄位與空欄名":    `"STATUS":"active","status":"active","":1,"":2,`,
		"重複後還有其他欄位":   `"owner":"甲","owner":"乙","":1,"other":2,`,
		"只有空白的欄名":     `" ":1," ":2,`,
		"跳脫寫法不同的欄名":   `"owner":"甲","\u006fwner":"乙",`,
		"很長的欄名":       `"` + strings.Repeat("長", 5000) + `":1,"` + strings.Repeat("長", 5000) + `":2,`,
		"三次以上":        `"owner":1,"owner":2,"owner":3,"owner":4,`,
		"空欄名三次":       `"":1,"":2,"":3,`,
		"值都相同的空欄名":    `"":1,"":1,`,
		"已知欄位在最後與空欄名": `,"KIND":"daily","":1,"":2`,
		"自訂欄位夾著空欄名":   `"owner":"甲","":1,"owner":"乙","":2,`,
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
				changed := strings.Replace(raw, `{"id"`, "{"+extra+`"id"`, 1)
				if extra[0] == ',' { // 放在最後，後面沒有原本的欄位
					changed = strings.Replace(raw, "} -->", extra+"} -->", 1)
				}
				write(t, daily, strings.Replace(readFile(t, daily), raw, changed, 1))
				e = only(t, dailies(t, f))
				p := only(t, stored(t, f.library, "pending"))
				before := snapshot(t, f.home)
				refused := func(args ...string) {
					t.Helper()
					wantContains(t, munin(t, exitUsage, args...), "改寫會遺失其中的值", "只保留要使用的一個")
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
				// 再寫入進度時另成一筆，或拒絕，原本的條目都不變。
				var said strings.Builder
				run([]string{"project-update", "--dir", f.a, "--seen", overviewOf(t, f, f.idA)[3], "--progress", "另一項進度"}, &said, &said)
				if !strings.Contains(readFile(t, daily), changed) {
					t.Errorf("寫入進度後，含重複欄位的條目不應改變：%s", said.String())
				}
				putHome(t, f.home, snapshot(t, f.home), before)

				// 遺忘不改寫欄位，可以逐位元組復原。
				target, all := overviewOf(t, f, f.idA), snapshot(t, f.library)
				lifecycle(t, exitOK, "memory-forget", target)
				if left := dailies(t, f); (len(left) == 0) != (where == "候選") { // 註解有重複欄位的不再是 Munin 的一筆
					t.Errorf("遺忘概覽後：%+v", left)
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

// 任意欄名、次數與位置：沒有重複時每個值都保留，有任何一個重複時改寫都拒絕，內容相同的候選也不自動結案。
func TestGeneratedFieldsAreKeptOrRefused(t *testing.T) {
	known := []string{"id", "kind", "scope", "sources", "status", "progress_sum", "replaces"}
	pool := []string{"", "", "", " ", "\t", "\u3000", strings.Repeat("長", 3000), strings.Repeat("長", 3000) + "x", "owner", "Owner", "note", "by", "Status", "progress_Sum", "\x00"}
	repeated := 0
	for seed := range 200 {
		r := rand.New(rand.NewPCG(uint64(seed), 8))
		f := newImport(t)
		progress(t, f, "已完成")
		daily := filepath.Join(f.library, "daily", "2026-01-05.md")
		e := only(t, dailies(t, f))
		revise(t, exitNeedsConfirm, e, "0", "--body", "- 已完成\n- 候選")
		target, where := e.ID, "現值"
		if seed%2 == 1 {
			target, where = only(t, stored(t, f.library, "pending")).ID, "候選"
		}
		raw := rawOf(t, daily, target)
		found, _ := parseSections("", raw)
		comment := parseNode(json.NewDecoder(strings.NewReader(found[0].comment)))
		var values []string
		for i := range 1 + r.IntN(3) {
			name := pool[r.IntN(len(pool))]
			if name == "progress_Sum" && where == "候選" { // 候選沒有這個欄位
				name = "by"
			}
			field := &jnode{name: name, text: fmt.Sprintf(`"值 %d"`, i)}
			if old := comment.all(strings.ToLower(name)); slices.Contains(known, strings.ToLower(name)) && len(old) > 0 {
				field = old[0].clone()
				field.name = name
			}
			if name != "progress_Sum" { // 改寫後是使用者的，摘要隨之清掉
				values = append(values, field.String())
			}
			for range max(1, r.IntN(10)-5) { // 多半一次，有時重複到四次
				comment.kids = slices.Insert(comment.kids, r.IntN(len(comment.kids)+1), field)
			}
		}
		count, twice := map[string]int{}, false
		for _, field := range comment.kids {
			name := field.name
			if lower := strings.ToLower(name); slices.Contains(known, lower) {
				name = lower
			}
			count[name]++
			twice = twice || count[name] > 1
		}
		if twice {
			repeated++
		}
		changed := strings.Replace(raw, found[0].comment, comment.String(), 1)
		write(t, daily, strings.Replace(readFile(t, daily), raw, changed, 1))
		e, p := only(t, dailies(t, f)), only(t, stored(t, f.library, "pending"))
		before := snapshot(t, f.home)
		for _, c := range []struct {
			name    string
			rewrite bool // 會改寫含這些欄位的條目
			args    []string
		}{
			{"採用", true, []string{"memory-pending", "--id", p.ID, "--seen", p.Version(), "--current", e.Version(), "--accept"}},
			{"更正", where == "現值", []string{"memory-write", "--id", e.ID, "--seen", e.Version(), "--basis", "requested", "--confirm", "--body", p.Body}},
			{"封存", where == "現值", []string{"memory-archive", "--id", e.ID, "--seen", e.Version()}},
		} {
			code, out := safely(c.args...)
			after := snapshot(t, f.home)
			var text string
			for _, name := range names(after) {
				if strings.HasSuffix(name, ".md") {
					text += after[name]
				}
			}
			switch {
			case c.rewrite && twice:
				if code != exitUsage || !strings.Contains(out, "改寫會遺失其中的值") || !maps.Equal(before, after) {
					t.Errorf("種子 %d，%s有重複的欄位，%s應拒絕且不變更，結束碼 %d：%s\n%.600s", seed, where, c.name, code, out, comment)
				}
			case code != exitOK:
				t.Errorf("種子 %d，%s，%s應成功，結束碼 %d：%s\n%.600s", seed, where, c.name, code, out, comment)
			case c.rewrite:
				for _, value := range values {
					if !strings.Contains(text, value) {
						t.Errorf("種子 %d，%s，%s遺失 %.80s", seed, where, c.name, value)
					}
				}
			case !strings.Contains(text, changed):
				t.Errorf("種子 %d，%s不應改變%s的條目：%s", seed, c.name, where, out)
			}
			putHome(t, f.home, after, before)
		}
	}
	if repeated < 50 || repeated > 150 {
		t.Errorf("重複與不重複的情況應都有足夠的數量：%d", repeated)
	}
}
