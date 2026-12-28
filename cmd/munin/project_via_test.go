package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// 對話的工作目錄是經由甲登記的路徑記下來的，而那個路徑現在是連結，連到另有歸屬的位置（乙的根目錄、子目錄或複本）。
// 這樣的對話仍歸給甲，與主線 fbe80ee 相同；那個位置現在認定的專案與候選只加上限制。
// 列舉：連結的目標 × 乙的 Git 紀錄（相符、已不相符、沒有 Git）× 工作目錄的寫法（經由連結、實際路徑）× 限制 × 對話在連結之前是否已匯入。
// 每一格量測是否顯示原文、索引的範圍集合、甲／乙／無關的專案能否搜到、既有的限制能否移除或改成乙，
// 與主線的實際結果比較（testdata/via_main.txt，以 MUNIN_VIA_RECORD 在主線執行產生）：每一項都不比主線寬。
// 另外核對第 13、14 輪修好的隔離：乙或甲受隔離時，連到乙的位置的對話不顯示原文，任何專案都搜不到。
func TestChatsRecordedThroughALinkedPathStayWithItsProject(t *testing.T) {
	const topic = "經由連結記下的合成主題"
	baseline := map[string]string{}
	if text, err := os.ReadFile(filepath.Join(sourceDir(t), "testdata", "via_main.txt")); err == nil {
		for _, line := range strings.Split(strings.TrimSpace(string(text)), "\n") {
			cell, result, _ := strings.Cut(line, "\t")
			baseline[cell] = result
		}
	} else if os.Getenv("MUNIN_VIA_RECORD") == "" {
		t.Fatal(err)
	}
	// 以實際路徑記下、位置依自己的登記或 Git 紀錄認定為乙的 42 格，以目前主線 55f2f35 的實際結果為準
	// （testdata/via_55f2f35.txt，同樣以 MUNIN_VIA_RECORD 在 55f2f35 執行產生）：每一項都要完全相同，並符合下面寫明的預期。
	current := map[string]string{}
	if text, err := os.ReadFile(filepath.Join(sourceDir(t), "testdata", "via_55f2f35.txt")); err == nil {
		for _, line := range strings.Split(strings.TrimSpace(string(text)), "\n") {
			cell, result, _ := strings.Cut(line, "\t")
			current[cell] = result
		}
	} else if os.Getenv("MUNIN_VIA_RECORD") == "" {
		t.Fatal(err)
	}
	var lines []string
	cells, exempt, failed := 0, 0, map[string]int{}
	for _, target := range []string{"乙的根目錄", "乙的子目錄", "已登記為乙的複本", "沒有登記的複本"} {
		for _, git := range []string{"相符", "已不相符", "沒有 Git"} {
			for _, through := range []bool{true, false} {
				for _, limit := range []string{"沒有限制", "甲隔離", "乙隔離"} {
					for _, existing := range []bool{false, true} {
						cell := fmt.Sprintf("%s｜乙的 Git 紀錄：%s｜經由連結：%v｜%s｜連結之前已匯入：%v", target, git, through, limit, existing)
						w := newTierWorld(t)
						a := newProject(t, w.path("work", "a"), "甲")
						b := w.path("work", "b")
						if git == "沒有 Git" {
							newProject(t, b, "乙")
						} else {
							newRepo(t, b, "乙", "https://example.invalid/group/b.git")
						}
						idA, idB := w.register(a, "甲"), w.register(b, "乙")
						ask := newRepo(t, w.path("ask"), "詢問", "") // 未登記、沒有候選：在這裡宣告專案，就是以那個專案的身分搜尋
						place := map[string]string{"乙的根目錄": b, "乙的子目錄": filepath.Join(b, "inside")}[target]
						if place == "" {
							place = w.path("copy")
							w.must(os.CopyFS(place, os.DirFS(b)))
							if target == "已登記為乙的複本" {
								if code, out := w.call(place, "project-update", "--project", idB); code != exitOK {
									t.Fatal(cell, out)
								}
							}
						}
						if git == "已不相符" { // 登記時有 Git 紀錄，之後換成沒有 Git 的內容
							for _, dir := range []string{b, w.path("copy")} {
								w.must(os.RemoveAll(filepath.Join(dir, ".git")))
							}
						}
						dir := place
						if through {
							dir = a
						}
						w.chat(dir, topic)
						var chat string
						if existing {
							w.imported()
							record := map[string]json.RawMessage{}
							json.Unmarshal([]byte(readFile(t, w.path(".munin", "import-record.json"))), &record)
							for chat = range record {
							}
						}
						if target == "乙的子目錄" { // 甲搬進乙之內
							w.must(os.Rename(a, place))
						} else {
							w.must(os.Rename(a, a+"-former"))
						}
						w.must(os.Symlink(place, a))
						if id := map[string]string{"甲隔離": idA, "乙隔離": idB}[limit]; id != "" {
							if code, out := w.call(w.caller, "memory-access", "--limit", "project:"+id+"=isolated"); code != exitOK {
								t.Fatal(cell, out)
							}
						}
						shown := strings.Contains(w.imported(), topic)
						scopes := canonScopes(w.scopes(), strings.NewReplacer(idA, "甲", idB, "乙", `"`, ""))
						moved, dropped := false, false
						if chat != "" {
							code, _ := w.call(w.caller, "memory-import-apply", "--item", chat, "--scope", "project:"+idB, "--confirm")
							moved = code == exitOK
							code, _ = w.call(w.caller, "memory-import-apply", "--item", chat, "--scope", "global", "--confirm")
							dropped = code == exitOK
						}
						var finders []string
						for who, args := range map[string][]string{"甲": {"--ai", "none", "--account", "none", "--project", idA}, "乙": {"--ai", "none", "--account", "none", "--project", idB}, "丙": nil} {
							from := ask
							if args == nil {
								from = w.caller
							}
							if _, out := w.call(from, slices.Concat([]string{"memory-search"}, args, []string{"--deep", topic})...); strings.Contains(out, topic) {
								finders = append(finders, who)
							}
						}
						slices.Sort(finders)
						result := fmt.Sprintf("%v|%s|%s|%v|%v", shown, scopes, strings.Join(finders, ","), moved, dropped)
						lines = append(lines, cell+"\t"+result)
						cells++
						bad := func(kind, format string, args ...any) {
							failed[kind]++
							t.Errorf("%s：%s（%s）", cell, fmt.Sprintf(format, args...), result)
						}
						// 沒有登記、也沒有相符 Git 紀錄的複本與乙之間沒有任何證據，是文件記載的界線，不在這項核對之內。
						related := target != "沒有登記的複本" || git == "相符"
						if limit != "沒有限制" && through && related && (shown || len(finders) > 0 && !existing) {
							bad("隔離失效", "甲或乙受隔離時，經由連結的對話不應顯示或建立可搜尋的索引")
						}
						want, ok := baseline[cell]
						if !ok {
							continue
						}
						parts := strings.Split(want, "|")
						// 以實際路徑記下的對話，位置依自己的登記或 Git 紀錄認定為乙：這是乙自己的目錄，索引屬於乙。
						// fbe80ee 因為甲的路徑連過來而把它歸給甲（第 13、14 輪修正的問題）。這 42 格改以目前主線 55f2f35 為準，
						// 整格的結果必須完全相同，另外直接核對預期：沒有限制時只有乙的索引、只有乙搜得到；
						// 甲或乙受隔離時，連結之後才匯入的對話不顯示、沒有索引；沒有登記的複本另有甲的路徑連過來，暫不匯入。
						own := !through && git != "已不相符" && (target != "沒有登記的複本" || git == "相符")
						if own {
							exempt++
							if expected, ok := current[cell]; ok && result != expected {
								bad("與 55f2f35 不同", "55f2f35 是 %s", expected)
							}
							registered := target != "沒有登記的複本"
							switch {
							case limit == "沒有限制" && registered:
								if !existing && !shown || scopes != "project:乙" || !slices.Equal(finders, []string{"乙"}) || dropped {
									bad("不符預期", "乙實際登記的位置，沒有限制：應只有乙的索引、只有乙搜得到")
								}
							case !existing && (shown || scopes != "" || len(finders) > 0):
								bad("不符預期", "受隔離或暫不匯入時，連結之後才匯入的對話不應顯示或建立索引")
							case existing && (shown || slices.Contains(finders, "甲") || slices.Contains(finders, "丙") || dropped):
								bad("不符預期", "連結之前已匯入、屬於乙的對話，不應再顯示，也不應讓甲或無關的專案搜到")
							}
						}
						if shown && parts[0] != "true" {
							bad("比主線寬", "主線不顯示原文")
						}
						for _, who := range finders {
							if !slices.Contains(strings.Split(parts[2], ","), who) && !(own && who == "乙") {
								bad("比主線寬", "%s 在主線搜不到", who)
							}
						}
						if moved && parts[3] != "true" && !own || dropped && parts[4] != "true" {
							bad("比主線寬", "主線不允許移除或改掉既有的限制")
						}
						// 暫不匯入的對話不顯示原文，任何專案也搜不到：既有的索引留在原狀，不算比主線寬，範圍集合不比較。
						hidden := !shown && len(finders) == 0
						for _, entry := range strings.Split(parts[1], ";") { // 主線每一筆的限制，這裡都要有一筆至少一樣嚴的
							if scopes == "" || entry == "" || strings.Contains(entry, "global") || own || hidden {
								continue
							}
							if !slices.ContainsFunc(strings.Split(scopes, ";"), func(ours string) bool {
								return !slices.ContainsFunc(strings.Split(entry, ","), func(tag string) bool { return !slices.Contains(strings.Split(ours, ","), tag) })
							}) {
								bad("比主線寬", "索引少了主線的限制 %s", entry)
							}
						}
						if strings.Contains(scopes, "global") && !strings.Contains(parts[1], "global") && !hidden {
							bad("比主線寬", "主線沒有全域索引")
						}
					}
				}
			}
		}
	}
	if path := os.Getenv("MUNIN_VIA_RECORD"); path != "" {
		slices.Sort(lines)
		write(t, path, strings.Join(lines, "\n")+"\n")
	}
	t.Logf("共 %d 格（其中 %d 格是乙自己的目錄，以 55f2f35 與寫明的預期核對），不成立：%v", cells, exempt, failed)
}
