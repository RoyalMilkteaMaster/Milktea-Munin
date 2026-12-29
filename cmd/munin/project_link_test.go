package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 一個目錄實際位在哪個已登記專案的目錄樹裡，那個專案的限制就一定適用。另一個專案登記的路徑改成連到這個目錄樹的
// 任何一層，都不能讓限制消失：每一格的結果不能比沒有那個連結時寬。兩個專案同時適用時取最嚴的。
// 甲、乙都已登記。對照組是甲的路徑仍是實際目錄，另外四組把甲移開，原路徑改成連到乙的根目錄、子目錄、更深一層或乙的上層。
func TestLinkedRegistrationNeverHidesTheRealProject(t *testing.T) {
	entrances := []string{"甲的路徑", "乙", "乙/sub", "乙/sub/x"}
	operations := []string{"讀取", "寫入", "匯入其中的對話"}
	try := func(args ...string) (int, string) {
		var out bytes.Buffer
		code := run(args, &out, &out)
		return code, out.String()
	}
	// world 建立一組情境，回傳各個實際目錄能做的事。link 為空字串時是對照組。
	world := func(t *testing.T, git bool, who, level, link string) map[string]bool {
		home := filepath.Dir(newMemory(t))
		work := filepath.Join(home, "work")
		a, b := filepath.Join(work, "a"), filepath.Join(work, "b")
		for name, dir := range map[string]string{"甲": a, "乙": b} {
			if newProject(t, dir, name); git {
				newRepo(t, dir, name, "https://example.invalid/"+filepath.Base(dir)+".git")
			}
		}
		if err := os.MkdirAll(filepath.Join(b, "sub", "x"), 0o700); err != nil {
			t.Fatal(err)
		}
		ids := map[string]string{
			"甲": idIn(t, munin(t, exitOK, "project-update", "--dir", a, "--name", "甲")),
			"乙": idIn(t, munin(t, exitOK, "project-update", "--dir", b, "--name", "乙")),
		}
		places := map[string]string{"乙": b, "乙/sub": filepath.Join(b, "sub"), "乙/sub/x": filepath.Join(b, "sub", "x"), "上層": work}
		enter := map[string]string{} // 進入的路徑與它實際的目錄
		for name, dir := range places {
			enter[dir] = name
		}
		if link != "" {
			if err := os.Rename(a, filepath.Join(home, "former")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(places[link], a); err != nil {
				t.Skip("無法建立連結")
			}
			enter[a] = link
		}
		chats := filepath.Join(home, "chats")
		n := 0
		topics, letters := map[string]string{}, map[string]string{}
		for dir := range enter {
			n++
			letters[dir] = string(rune('k' + n))
			topics[dir] = fmt.Sprintf("合成主題%d號", n)
			claudeChat(t, chats, n, dir, said{"user", "2026-02-02", topics[dir]})
		}
		t.Chdir(home)
		allow(t, "claude-sessions", chats)
		prefer(t, "history_import=full")
		munin(t, exitOK, "memory-access", "--limit", "project:"+ids[who]+"="+level)

		can := map[string]bool{}
		none := []string{"--ai", "none", "--account", "none"}
		_, listed := try(append([]string{"memory-import", "--project", "none"}, none...)...)
		for dir, name := range enter {
			if dir == a {
				name = "甲的路徑"
			}
			none := none
			if enter[dir] == "上層" { // 不屬於任何專案的目錄須明確宣告才能寫入，已登記的目錄不採用宣告
				none = append([]string{"--project", "none"}, none...)
			}
			t.Chdir(dir)
			code, _ := try(append([]string{"memory-read"}, none...)...)
			can[name+"：讀取"] = code == exitOK
			code, _ = try(append([]string{"memory-write"}, append(preference(strings.Repeat(letters[dir], 8), strings.Repeat(letters[dir], 12)+"。"), none...)...)...) // 文字互不相近，才不會被當成同一個主題
			can[name+"：寫入"] = code == exitOK
			can[name+"：匯入其中的對話"] = strings.Contains(listed, topics[dir])
		}
		t.Chdir(home)
		return can
	}
	cells, wider, both, escaped := 0, map[string]int{}, 0, 0
	for _, git := range []bool{false, true} {
		for _, who := range []string{"甲", "乙"} {
			for _, level := range []string{"isolated", "read-only"} {
				name := fmt.Sprintf("Git=%v，%s %s", git, who, level)
				var plain map[string]bool
				t.Run(name+"，對照組", func(t *testing.T) { plain = world(t, git, who, level, "") })
				if plain == nil {
					t.Fatal("對照組沒有完成")
				}
				for _, link := range []string{"乙", "乙/sub", "乙/sub/x", "上層"} {
					t.Run(name+"，連到"+link, func(t *testing.T) {
						linked := world(t, git, who, level, link)
						for _, entrance := range entrances {
							real := entrance // 沒有連結時，同一個實際目錄能做的事
							if entrance == "甲的路徑" {
								real = link
							}
							// 連結所指的目錄與其下，同時套用登記那個連結的專案（甲）的限制。乙的上層不屬於乙，乙本身仍只是乙。
							claimed := entrance == "甲的路徑" || link != "上層" && strings.HasPrefix(entrance, link)
							for _, operation := range operations {
								cells++
								if linked[entrance+"："+operation] && !plain[real+"："+operation] {
									wider["連到"+link]++
									t.Errorf("由%s%s：沒有連結時 %s 不能這麼做", entrance, operation, real)
								}
								if claimed && who == "甲" {
									both++
									if linked[entrance+"："+operation] && (level == "isolated" || operation != "讀取") {
										escaped++
										t.Errorf("由%s%s：甲登記的路徑連到這裡，甲的限制也要套用", entrance, operation)
									}
								}
							}
						}
					})
				}
			}
		}
	}
	sum := 0
	for _, n := range wider {
		sum += n
	}
	t.Logf("共 %d 格，%d 格比沒有連結時寬：%v。其中 %d 格另須套用甲的限制，%d 格沒有套用", cells, sum, wider, both, escaped)
}

// 一般的搬移不變：專案搬走後在原處留下連結，新位置不在其他已登記專案內時，兩個路徑都仍是它。
func TestMovedProjectWithLinkLeftBehindStaysItself(t *testing.T) {
	for _, into := range []string{"moved", filepath.Join("repo", "sub")} { // 後者搬進一個沒有登記的 Git 儲存庫
		home := filepath.Dir(newMemory(t))
		a := newProject(t, filepath.Join(home, "work", "a"), "甲")
		id := idIn(t, munin(t, exitOK, "project-update", "--dir", a, "--name", "甲"))
		target := filepath.Join(home, into)
		if into != "moved" {
			newRepo(t, filepath.Join(home, "repo"), "無關", "")
		}
		if err := os.Rename(a, target); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, a); err != nil {
			t.Skip("無法建立連結")
		}
		if err := os.MkdirAll(filepath.Join(target, "deeper"), 0o700); err != nil {
			t.Fatal(err)
		}
		for _, dir := range []string{a, target, filepath.Join(target, "deeper")} {
			if got := idIn(t, munin(t, exitOK, "project-show", "--dir", dir)); got != id {
				t.Errorf("%s 應仍是 %s，得到 %s", dir, id, got)
			}
		}
	}
}

// 兩個專案登記的路徑都連到同一個未登記的目錄時，看不出它屬於誰：歸屬不明，由使用者決定，不依登記的先後挑一個。
func TestSeveralLinkedRegistrationsAtOnePlaceAreUnclear(t *testing.T) {
	home := filepath.Dir(newMemory(t))
	free := filepath.Join(home, "free", "sub")
	if err := os.MkdirAll(free, 0o700); err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{}
	for _, name := range []string{"甲", "乙"} { // 先都登記。專案的位置成為連結後，新的目錄可能就是它搬去的地方，須由使用者決定
		ids[name] = idIn(t, munin(t, exitOK, "project-update", "--dir", newProject(t, filepath.Join(home, "work", name), name), "--name", name))
	}
	for _, name := range []string{"甲", "乙"} {
		dir := filepath.Join(home, "work", name)
		if err := os.Rename(dir, dir+"-former"); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Dir(free), dir); err != nil {
			t.Skip("無法建立連結")
		}
	}
	for _, dir := range []string{filepath.Dir(free), free, filepath.Join(home, "work", "甲"), filepath.Join(home, "work", "乙", "sub")} {
		out := munin(t, exitNeedsConfirm, "project-show", "--dir", dir)
		wantContains(t, out, ids["甲"], ids["乙"])
	}
}

// Reviewer 的三個案例：隔離的 Git 專案被複製或搬到沒有登記的新位置時，由 Git 紀錄辨識而受限。
// 另一個專案登記的路徑改成連到那裡之後，讀取、查詢歸屬與匯入其中的對話都仍然被拒絕。
func TestLinkToACopiedOrMovedGitProjectKeepsItsIsolation(t *testing.T) {
	for _, how := range []string{"複製", "搬移"} {
		t.Run(how, func(t *testing.T) {
			home := filepath.Dir(newMemory(t))
			t.Chdir(home)
			a := newProject(t, filepath.Join(home, "work", "a"), "甲")
			munin(t, exitOK, "project-update", "--dir", a, "--name", "甲")
			b := newRepo(t, filepath.Join(home, "work", "b"), "乙", "")
			idB := idIn(t, munin(t, exitOK, "project-update", "--dir", b, "--name", "乙"))
			munin(t, exitOK, "memory-access", "--limit", "project:"+idB+"=isolated")
			target := filepath.Join(home, "elsewhere")
			var err error
			if how == "搬移" {
				err = os.Rename(b, target)
			} else {
				err = os.CopyFS(target, os.DirFS(b))
			}
			if err == nil {
				err = os.MkdirAll(filepath.Join(target, "sub"), 0o700)
			}
			if err != nil {
				t.Fatal(err)
			}
			const topic = "乙新位置的合成主題"
			claudeChat(t, filepath.Join(home, "chats"), 1, filepath.Join(target, "sub"), said{"user", "2026-02-02", topic})
			none := []string{"--ai", "none", "--account", "none", "--project", "none"}
			munin(t, exitOK, append([]string{"memory-import-source", "--allow", "claude-sessions", "--path", filepath.Join(home, "chats"), "--confirm"}, none...)...)
			munin(t, exitOK, append([]string{"settings", "--set", "history_import=full", "--confirm"}, none...)...)
			refused := func(when string, entrances ...string) {
				t.Helper()
				for _, dir := range entrances {
					t.Chdir(dir)
					for _, args := range [][]string{{"memory-read", "--ai", "none", "--account", "none"}, {"project-show"}} {
						var out bytes.Buffer
						if code := run(args, &out, &out); code == exitOK {
							t.Errorf("%s，在 %s 執行 %v 應被拒絕：\n%s", when, dir[len(home):], args, out.String())
						}
					}
				}
				t.Chdir(home)
				wantLacks(t, munin(t, exitOK, append([]string{"memory-import"}, none...)...), topic)
			}
			refused("建立連結前", target, filepath.Join(target, "sub"))
			if err := os.Rename(a, filepath.Join(home, "former-a")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, a); err != nil {
				t.Skip("無法建立連結")
			}
			refused("建立連結後", target, filepath.Join(target, "sub"), a, filepath.Join(a, "sub"))
			if err := os.Remove(a); err != nil {
				t.Fatal(err)
			}
			refused("移除連結後", target, filepath.Join(target, "sub"))
		})
	}
}

// movedCheck 確認一個搬移後的專案在 dir 仍被認得：辨識結果、專案記憶，以及匯入時的索引範圍都屬於它。
func movedCheck(t *testing.T, when, dir, id, memo string) {
	t.Helper()
	t.Chdir(dir)
	var out bytes.Buffer
	if code := run([]string{"project-show"}, &out, &out); code != exitOK || !strings.Contains(out.String(), id) {
		t.Errorf("%s：%s 應辨識為 %s，結束碼 %d：\n%s", when, dir, id, code, out.String())
	}
	out.Reset()
	if code := run([]string{"memory-read", "--ai", "none", "--account", "none"}, &out, &out); code != exitOK || !strings.Contains(out.String(), memo) {
		t.Errorf("%s：在 %s 應讀得到專案的記憶，結束碼 %d：\n%s", when, dir, code, out.String())
	}
}

// P2：專案搬走並在原處留下連結之後，不論一個、多個或整個上層目錄一起搬，每個專案在新位置、子目錄與連結路徑上都仍被認得，
// 新匯入的索引屬於它，既有索引的專案限制不能移除。無關的未登記目錄仍是未登記，其他專案受不受限不影響它們。
func TestMovedProjectsAreRecognisedLikeBefore(t *testing.T) {
	none := []string{"--ai", "none", "--account", "none", "--project", "none"}
	for name, c := range map[string]struct {
		folders map[string]string // 專案與它原本的資料夾名稱
		git     bool
		move    func(home string) map[string]string // 回傳各專案的新位置
	}{
		"一個專案，資料夾改名": {map[string]string{"甲": "a"}, false, func(home string) map[string]string {
			return map[string]string{"甲": filepath.Join(home, "moved", "a2")}
		}},
		"一個專案，資料夾名稱不變": {map[string]string{"甲": "甲"}, false, func(home string) map[string]string {
			return map[string]string{"甲": filepath.Join(home, "moved", "甲")}
		}},
		"兩個專案": {map[string]string{"甲": "a", "丙": "c"}, false, func(home string) map[string]string {
			return map[string]string{"甲": filepath.Join(home, "moved", "a2"), "丙": filepath.Join(home, "moved", "c2")}
		}},
		"上層目錄一起搬": {map[string]string{"甲": "a", "丙": "c"}, false, nil},
		"使用 Git 的專案": {map[string]string{"甲": "a"}, true, func(home string) map[string]string {
			return map[string]string{"甲": filepath.Join(home, "moved", "a2")}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			home := filepath.Dir(newMemory(t))
			t.Chdir(home)
			work := filepath.Join(home, "work")
			ids, old := map[string]string{}, map[string]string{}
			for project, folder := range c.folders {
				old[project] = newProject(t, filepath.Join(work, folder), project)
				if c.git {
					newRepo(t, old[project], project, "")
				}
				ids[project] = idIn(t, munin(t, exitOK, "project-update", "--dir", old[project], "--name", project))
				munin(t, exitOK, "memory-write", "--ai", "none", "--account", "none", "--project", ids[project], "--basis", "requested", "--kind", "preference",
					"--scope", "project:"+ids[project], "--title", project+"的偏好", "--body", project+"專案限定的合成內容。")
			}
			idB := idIn(t, munin(t, exitOK, "project-update", "--dir", newProject(t, filepath.Join(home, "other", "b"), "乙"), "--name", "乙"))
			free := filepath.Join(home, "free")
			moved := map[string]string{}
			if c.move == nil { // 整個上層目錄搬走，原處留下連結
				if err := os.Rename(work, filepath.Join(home, "real-work")); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(home, "real-work"), work); err != nil {
					t.Skip("無法建立連結")
				}
				for project, folder := range c.folders {
					moved[project] = filepath.Join(home, "real-work", folder)
				}
			} else {
				moved = c.move(home)
				for project, to := range moved {
					if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.Rename(old[project], to); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(to, old[project]); err != nil {
						t.Skip("無法建立連結")
					}
				}
			}
			chats := filepath.Join(home, "chats")
			n := 0
			for project, to := range moved {
				n++
				if err := os.MkdirAll(filepath.Join(to, "sub"), 0o700); err != nil {
					t.Fatal(err)
				}
				claudeChat(t, chats, n, filepath.Join(to, "sub"), said{"user", "2026-02-02", project + "搬移後的合成對話"})
			}
			if err := os.MkdirAll(free, 0o700); err != nil {
				t.Fatal(err)
			}
			munin(t, exitOK, append([]string{"memory-import-source", "--allow", "claude-sessions", "--path", chats, "--confirm"}, none...)...)
			check := func(when string) {
				t.Helper()
				for project, to := range moved {
					for _, dir := range []string{to, filepath.Join(to, "sub"), old[project]} {
						movedCheck(t, name+"，"+when, dir, ids[project], project+"專案限定的合成內容。")
					}
				}
				// 無關的未登記目錄仍是未登記：宣告不屬於任何專案時可以讀寫。
				t.Chdir(free)
				munin(t, exitOK, append([]string{"memory-read"}, none...)...)
				t.Chdir(home)
			}
			check("搬移後")
			// 匯入：索引屬於搬移後的專案，既有的專案限制不能移除。
			munin(t, exitOK, append([]string{"memory-import"}, none...)...)
			index, _ := filepath.Glob(filepath.Join(home, "agents-memory", "history", "*.md"))
			if len(index) != 1 {
				t.Fatalf("索引：%q", index)
			}
			n = 0
			for project := range moved {
				n++
				wantContains(t, readFile(t, index[0]), `"scope":["project:`+ids[project]+`"]`)
				_ = project
			}
			for i := range n {
				item := chatItem("claude", conversation(i+1))
				out := munin(t, exitUsage, append([]string{"memory-import-apply"}, append(none, "--item", item, "--scope", "global", "--confirm")...)...)
				wantContains(t, out, "目前的來源仍屬於")
			}
			// 隔離無關的專案不影響搬移後的專案。
			munin(t, exitOK, append([]string{"memory-access", "--limit", "project:" + idB + "=isolated"}, none...)...)
			check("隔離無關的專案後")
			// 搬移的專案本身已隔離時，無關的未登記目錄照常可用。
			munin(t, exitOK, append([]string{"memory-access", "--limit", "project:" + idB + "=read-write", "--confirm"}, none...)...)
			for _, id := range ids {
				munin(t, exitOK, append([]string{"memory-access", "--limit", "project:" + id + "=isolated"}, none...)...)
			}
			t.Chdir(free)
			munin(t, exitOK, append([]string{"memory-read"}, none...)...)
			munin(t, exitOK, append(append([]string{"memory-write"}, none...), preference("無關目錄的偏好", "無關目錄寫入的合成內容。")...)...)
			munin(t, exitOK, append([]string{"memory-import"}, none...)...)
			t.Chdir(home)
		})
	}
}

// 甲、乙出自同一個 Git 範本，都沒有遠端。乙已隔離，它的複本 D 靠 Git 紀錄受限。
// 甲搬到別處並留下連結（沒有指到 D）之後，甲仍有位置，不是「已搬移」，D 不能因此被認成甲而失去限制。
func TestTemplateSiblingMovedWithLinkDoesNotClaimACopy(t *testing.T) {
	home := filepath.Dir(newMemory(t))
	t.Chdir(home)
	template := newRepo(t, filepath.Join(home, "template"), "範本", "")
	dirs := map[string]string{}
	for _, name := range []string{"甲", "乙"} {
		dirs[name] = filepath.Join(home, "work", name)
		if err := os.CopyFS(dirs[name], os.DirFS(template)); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(dirs[name], name+".txt"), name)
		gitIn(t, dirs[name], "add", ".")
		gitIn(t, dirs[name], "commit", "-qm", name)
	}
	munin(t, exitOK, "project-update", "--dir", dirs["甲"], "--name", "甲")
	idB := idIn(t, munin(t, exitOK, "project-update", "--dir", dirs["乙"], "--name", "乙", "--new"))
	munin(t, exitOK, "memory-access", "--limit", "project:"+idB+"=isolated")
	copied := filepath.Join(home, "copy")
	if err := os.CopyFS(copied, os.DirFS(dirs["乙"])); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(copied, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	const topic = "乙的複本裡的合成主題"
	claudeChat(t, filepath.Join(home, "chats"), 1, filepath.Join(copied, "sub"), said{"user", "2026-02-02", topic})
	none := []string{"--ai", "none", "--account", "none", "--project", "none"}
	munin(t, exitOK, append([]string{"memory-import-source", "--allow", "claude-sessions", "--path", filepath.Join(home, "chats"), "--confirm"}, none...)...)
	munin(t, exitOK, append([]string{"settings", "--set", "history_import=full", "--confirm"}, none...)...)
	refused := func(when string) {
		t.Helper()
		for _, dir := range []string{copied, filepath.Join(copied, "sub")} {
			t.Chdir(dir)
			for _, args := range [][]string{{"memory-read", "--ai", "none", "--account", "none"}, {"project-show"}} {
				var out bytes.Buffer
				if code := run(args, &out, &out); code == exitOK {
					t.Errorf("%s，在 %s 執行 %v 應被拒絕：\n%s", when, dir[len(home):], args, out.String())
				}
			}
		}
		t.Chdir(home)
		wantLacks(t, munin(t, exitOK, append([]string{"memory-import"}, none...)...), topic)
	}
	refused("甲搬移前")
	if err := os.Rename(dirs["甲"], filepath.Join(home, "elsewhere")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(home, "elsewhere"), dirs["甲"]); err != nil {
		t.Skip("無法建立連結")
	}
	refused("甲搬移並留下連結後")
}
