package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// tierWorld 是一個合成的家目錄：一個旁觀的專案（匯入與查詢由它執行），以及各測試自己建立的專案。
type tierWorld struct {
	*testing.T
	home, caller, chats string
	n                   int
	limitLater          string // 見 TestAccessExplainsOnlyCausesThatExist
}

func newTierWorld(t *testing.T) *tierWorld {
	t.Helper()
	w := &tierWorld{T: t, home: filepath.Dir(newMemory(t))}
	w.caller, w.chats = newProject(t, w.path("caller"), "旁觀"), w.path("chats")
	t.Chdir(w.home)
	w.register(w.caller, "旁觀")
	return w
}

func (w *tierWorld) path(parts ...string) string {
	return filepath.Join(append([]string{w.home}, parts...)...)
}

func (w *tierWorld) must(err error) {
	w.Helper()
	if err != nil {
		w.Fatal(err)
	}
}

// register 登記一個專案。與既有專案的 Git 紀錄相近而需要確認時，登記為另一個專案。
func (w *tierWorld) register(dir, name string) string {
	w.Helper()
	var out bytes.Buffer
	args := []string{"project-update", "--dir", dir, "--name", name}
	for try := 0; run(args, &out, &out) != exitOK; try++ {
		if try == 2 {
			w.Fatal(out.String())
		}
		if !slices.Contains(args, "--new") {
			args = append(args, "--new")
		}
		if _, seen, ok := strings.Cut(out.String(), "--seen "); ok { // 位在另一個已登記專案之內：確認要拆成另一個專案
			args = append(args, "--seen", strings.Fields(seen)[0])
		}
		out.Reset()
	}
	return idIn(w.T, out.String())
}

// clone 複製一個儲存庫並加上自己的提交。remote 不是空字串時設為它的遠端，否則移除遠端。
func (w *tierWorld) clone(from, to, remote string) string {
	w.Helper()
	w.must(os.CopyFS(to, os.DirFS(from)))
	if strings.Contains(gitIn(w.T, to, "remote"), "origin") {
		gitIn(w.T, to, "remote", "remove", "origin")
	}
	if remote != "" {
		gitIn(w.T, to, "remote", "add", "origin", remote)
	}
	gitIn(w.T, to, "commit", "-q", "--allow-empty", "-m", filepath.Base(to))
	return to
}

// call 在 dir 執行命令，回傳結束碼與輸出。
func (w *tierWorld) call(dir string, args ...string) (int, string) {
	w.Helper()
	chdir(w.T, dir)
	defer chdir(w.T, w.home)
	var out bytes.Buffer
	code := run(args, &out, &out)
	return code, out.String()
}

// chat 寫入一個工作目錄在 dir 的合成對話，回傳它的主題。
func (w *tierWorld) chat(dir, topic string) string {
	w.Helper()
	w.n++
	claudeChat(w.T, w.chats, w.n, dir, said{"user", "2026-02-02", topic})
	if w.n == 1 {
		w.Chdir(w.caller)
		allow(w.T, "claude-sessions", w.chats)
		prefer(w.T, "history_import=full")
		w.Chdir(w.home)
	}
	return topic
}

func (w *tierWorld) imported() string {
	w.Helper()
	_, out := w.call(w.caller, "memory-import", "--ai", "none", "--account", "none")
	return out
}

// scopes 是索引中每一筆的適用範圍，已排序。
func (w *tierWorld) scopes() (all []string) {
	text, _ := os.ReadFile(w.path("agents-memory", "history", "2026-02.md"))
	for _, line := range strings.Split(string(text), "\n") {
		if _, rest, ok := strings.Cut(line, `"scope":[`); ok {
			scope, _, _ := strings.Cut(rest, "]")
			tags := strings.Split(scope, ",") // 同一筆之內的先後不固定，排序後才能逐位元組比較
			slices.Sort(tags)
			all = append(all, strings.Join(tags, ","))
		}
	}
	slices.Sort(all)
	return all
}

// canonScopes 把各筆索引的範圍換成穩定的名稱後排序（先排每一筆之內的標籤，再排各筆），讓結果可以逐位元組重現：
// 專案識別是隨機的，換成名稱以前的順序每次不同。
func canonScopes(scopes []string, names *strings.Replacer) string {
	var all []string
	for _, scope := range scopes {
		tags := strings.Split(names.Replace(scope), ",")
		slices.Sort(tags)
		all = append(all, strings.Join(tags, ","))
	}
	slices.Sort(all)
	return strings.Join(all, ";")
}

func (w *tierWorld) level(dir string) string {
	w.Helper()
	_, out := w.call(dir, "memory-access", "--ai", "none", "--account", "none", "--project", "none")
	m := grantedLevel.FindStringSubmatch(out)
	if m == nil {
		w.Fatalf("沒有授權等級：\n%s", out)
	}
	return m[1]
}

// 甲、乙由同一個起始專案建立（根提交相同）。甲有自己的遠端時，甲搬走或再複製一份，新位置的遠端只與甲相符：
// 認定為甲，乙不是這裡可能的專案，乙的限制不適用，對話照常匯入而且索引屬於甲。四種搬法 × 乙有沒有遠端 × 乙的限制。
// 兩邊都沒有遠端時無法分辨，維持暫不匯入。
func TestExactRemoteIsNotBlockedBySameRootProjects(t *testing.T) {
	moves := []string{"搬走", "搬走並留下連結", "上層一起搬走並留下連結", "另一份複本"}
	for _, remoteA := range []bool{true, false} {
		for _, remoteB := range []bool{true, false} {
			if !remoteA && remoteB {
				continue // 甲沒有遠端、乙有：新位置沒有遠端，兩者都只共用根提交，照原本的規則
			}
			for _, move := range moves {
				for _, limit := range []string{"", "isolated", "read-only"} {
					if !remoteA && limit != "" {
						continue
					}
					name := fmt.Sprintf("甲有遠端：%v，乙有遠端：%v，%s，乙的限制：%q", remoteA, remoteB, move, limit)
					w := newTierWorld(t)
					origin := newRepo(t, w.path("origin"), "起始", "")
					remote := func(has bool, name string) string {
						if has {
							return "https://example.invalid/group/" + name + ".git"
						}
						return ""
					}
					a := w.clone(origin, w.path("work", "a"), remote(remoteA, "a"))
					b := w.clone(origin, w.path("work", "b"), remote(remoteB, "b"))
					idA, idB := w.register(a, "甲"), w.register(b, "乙")
					if idA == idB {
						t.Fatal(name, "：甲、乙應是兩個專案")
					}
					place := w.path("moved", "a")
					switch move {
					case "搬走", "搬走並留下連結":
						w.must(os.Mkdir(w.path("moved"), 0o700))
						w.must(os.Rename(a, place))
						if move != "搬走" {
							w.must(os.Symlink(place, a))
						}
					case "上層一起搬走並留下連結":
						w.must(os.Rename(w.path("work"), w.path("moved")))
						w.must(os.Symlink(w.path("moved"), w.path("work")))
					default:
						w.must(os.CopyFS(place, os.DirFS(a)))
					}
					topic := w.chat(place, "新位置談的合成主題")
					if limit != "" {
						if code, out := w.call(w.caller, "memory-access", "--limit", "project:"+idB+"="+limit); code != exitOK {
							t.Fatal(name, out)
						}
					}
					if !remoteA { // 兩邊都沒有遠端：無法分辨，暫不匯入
						if out := w.imported(); strings.Contains(out, topic) || len(w.scopes()) > 0 {
							t.Errorf("%s：應暫不匯入，索引 %v：\n%s", name, w.scopes(), out)
						}
						continue
					}
					if got := w.level(place); got != "read-write" {
						t.Errorf("%s：授權等級是 %s", name, got)
					}
					if code, out := w.call(w.caller, "project-show", "--dir", place); code != exitOK || !strings.Contains(out, idA) {
						t.Errorf("%s：project-show 回 %d：\n%s", name, code, out)
					}
					if out := w.imported(); !strings.Contains(out, topic) || !slices.Equal(w.scopes(), []string{`"project:` + idA + `"`}) {
						t.Errorf("%s：對話應匯入而且索引屬於甲，索引 %v：\n%s", name, w.scopes(), out)
					}
					if code, out := w.call(place, "project-update", "--project", idA); code != exitOK {
						t.Errorf("%s：project-update 回 %d：\n%s", name, code, out)
					}
				}
			}
		}
	}
}

// memory-access 說明另外套用限制的原因時，說了的原因確實存在，存在的原因都有說：另一個專案登記的路徑連到這裡、
// 這個位置先前直接登記為另一個專案而 Git 紀錄已不同、Git 紀錄也與另一個專案相連、另一個專案與資料夾同名。
// 四種原因各自與兩兩的組合；後三種要說明確認歸屬的指令。另外適用的專案都沒有限制時，什麼都不說。
func TestAccessExplainsOnlyCausesThatExist(t *testing.T) {
	phrases := map[string]string{"連結": "是連到這個工作目錄的連結", "先前的登記": "先前登記為另一個專案", "Git 紀錄": "Git 紀錄也與另一個已登記的專案相連", "同名": "與這個資料夾同名"}
	// 各個情境回傳要查看的位置，以及另外適用的專案。
	remote := func(name string) string { return "https://example.invalid/group/" + name + ".git" }
	linkTo := func(w *tierWorld, place string) string { // 丁登記的路徑改成連到 place 的連結
		d := newProject(w.T, w.path("work", "d"), "丁")
		id := w.register(d, "丁")
		w.must(os.Rename(d, d+"-former"))
		w.must(os.Symlink(place, d))
		return id
	}
	registered := func(w *tierWorld) (string, []string) { // 甲實際登記的一般專案
		a := newProject(w.T, w.path("work", "a"), "甲")
		w.register(a, "甲")
		return a, nil
	}
	replaced := func(w *tierWorld) (string, []string) { // 甲登記的位置換成乙的完整複本，沒有任何連結
		a, b := newRepo(w.T, w.path("work", "a"), "甲", remote("a")), newRepo(w.T, w.path("work", "b"), "乙", remote("b"))
		idA := w.register(a, "甲")
		w.register(b, "乙")
		w.must(os.Rename(a, a+"-former"))
		w.must(os.CopyFS(a, os.DirFS(b)))
		return a, []string{idA}
	}
	siblings := func(folder string) func(w *tierWorld) (string, []string) { // 同一個範本的甲、乙，甲搬走，沒有任何連結
		return func(w *tierWorld) (string, []string) {
			origin := newRepo(w.T, w.path("origin"), "起始", "")
			a, b := w.clone(origin, w.path("work", "a"), ""), w.clone(origin, w.path("work", "b"), "")
			w.register(a, "甲")
			idB := w.register(b, "乙")
			w.must(os.MkdirAll(w.path("moved"), 0o700))
			w.must(os.Rename(a, w.path("moved", folder)))
			return w.path("moved", folder), []string{idB}
		}
	}
	copied := func(w *tierWorld) (string, []string) { // 遠端相符的複本，放在與丙同名的資料夾，沒有任何連結
		a := newRepo(w.T, w.path("work", "a"), "甲", remote("a"))
		w.register(a, "甲")
		w.must(os.CopyFS(w.path("copy", "same"), os.DirFS(a)))
		return w.path("copy", "same"), nil
	}
	named := func(w *tierWorld, name string) string { // 沒有使用 Git 的丙，名稱與資料夾相同
		return w.register(newProject(w.T, w.path("work", "c"), "丙"), name)
	}
	type causes = map[string]string // 原因 → 帶來它的專案
	for name, build := range map[string]func(w *tierWorld) (place string, ids causes){
		"連結": func(w *tierWorld) (string, causes) {
			place, _ := registered(w)
			return place, causes{"連結": linkTo(w, place)}
		},
		"先前的登記": func(w *tierWorld) (string, causes) {
			place, others := replaced(w)
			return place, causes{"先前的登記": others[0]}
		},
		"Git 紀錄": func(w *tierWorld) (string, causes) {
			place, others := siblings("x")(w)
			return place, causes{"Git 紀錄": others[0]}
		},
		"同名": func(w *tierWorld) (string, causes) {
			place, _ := copied(w)
			return place, causes{"同名": named(w, "same")}
		},
		"連結＋先前的登記": func(w *tierWorld) (string, causes) {
			place, others := replaced(w)
			return place, causes{"先前的登記": others[0], "連結": linkTo(w, place)}
		},
		"連結＋Git 紀錄": func(w *tierWorld) (string, causes) {
			place, others := siblings("x")(w)
			return place, causes{"Git 紀錄": others[0], "連結": linkTo(w, place)}
		},
		"連結＋同名": func(w *tierWorld) (string, causes) {
			place, _ := copied(w)
			return place, causes{"同名": named(w, "same"), "連結": linkTo(w, place)}
		},
		"先前的登記＋Git 紀錄": func(w *tierWorld) (string, causes) { // 甲登記的位置換成乙的複本，乙已搬走，丙與乙同範本
			a := newRepo(w.T, w.path("work", "a"), "甲", remote("a"))
			origin := newRepo(w.T, w.path("origin"), "起始", "")
			b, c := w.clone(origin, w.path("work", "b"), ""), w.clone(origin, w.path("work", "c"), "")
			idA := w.register(a, "甲")
			w.register(b, "乙")
			idC := w.register(c, "丙")
			w.must(os.Rename(a, a+"-former"))
			w.must(os.Rename(b, a))
			return a, causes{"先前的登記": idA, "Git 紀錄": idC}
		},
		"先前的登記＋同名": func(w *tierWorld) (string, causes) {
			place, others := replaced(w)
			return place, causes{"先前的登記": others[0], "同名": named(w, filepath.Base(place))}
		},
		"Git 紀錄＋同名": func(w *tierWorld) (string, causes) {
			place, others := siblings("same")(w)
			return place, causes{"Git 紀錄": others[0], "同名": named(w, "same")}
		},
		"遠端相符的複本，另一個專案只共用根提交": func(w *tierWorld) (string, causes) { // 不是可能的專案，沒有任何原因
			origin := newRepo(w.T, w.path("origin"), "起始", "")
			a, b := w.clone(origin, w.path("work", "a"), remote("a")), w.clone(origin, w.path("work", "b"), "")
			w.register(a, "甲")
			w.limitLater = w.register(b, "乙")
			w.must(os.CopyFS(w.path("copy"), os.DirFS(a)))
			return w.path("copy"), nil
		},
	} {
		// 受限的組合：全部、都沒有，以及只有其中一個原因的專案受限。只有部分受限時，說明只能提到真的帶來限制的那一個。
		kinds := []string{"連結", "先前的登記", "Git 紀錄", "同名"}
		for _, only := range append([]string{"全部", "沒有"}, kinds...) {
			w := newTierWorld(t)
			place, ids := build(w)
			if _, ok := ids[only]; !ok && only != "全部" && only != "沒有" {
				continue
			}
			var want []string
			for cause, id := range ids {
				if only == "全部" || only == cause {
					w.limit(id, "read-only")
					want = append(want, cause)
				}
			}
			if only == "全部" && w.limitLater != "" { // 不是可能的專案：它受限也不影響這裡
				w.limit(w.limitLater, "read-only")
			}
			_, out := w.call(place, "memory-access", "--ai", "none", "--account", "none", "--project", "none")
			for cause, phrase := range phrases {
				if got, expected := strings.Contains(out, phrase), slices.Contains(want, cause); got != expected {
					t.Errorf("%s（受限：%s）：說明「%s」出現：%v，預期：%v\n%s", name, only, cause, got, expected, out)
				}
			}
			if said := strings.Contains(out, "已一併套用它的限制"); said != (len(want) > 0) {
				t.Errorf("%s（受限：%s）：「已一併套用它的限制」出現：%v\n%s", name, only, said, out)
			}
			if needs := slices.ContainsFunc(want, func(cause string) bool { return cause != "連結" }); needs && !strings.Contains(out, "munin project-update --project") {
				t.Errorf("%s（受限：%s）：應說明確認歸屬的指令：\n%s", name, only, out)
			}
			if got := grantedLevel.FindStringSubmatch(out); got == nil || (got[1] == "read-only") != (len(want) > 0) {
				t.Errorf("%s（受限：%s）：授權等級 %v 與說明的原因 %v 不一致", name, only, got, want)
			}
			_, linked := ids["連結"]
			if links := countLinks(t, w.home); linked != (links > 0) {
				t.Fatalf("%s：情境中的連結數 %d 與預期的原因不符", name, links)
			}
		}
	}
}

// countLinks 數出合成家目錄中的符號連結，確認「沒有連結」的情境真的沒有。
func countLinks(t *testing.T, root string) (n int) {
	t.Helper()
	filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
		if err == nil && d.Type()&os.ModeSymlink != 0 {
			n++
		}
		return nil
	})
	return n
}

// Git 的證據唯一指向乙、而甲登記的路徑連到這裡：兩種強證據指向不同的專案，暫不匯入。
// 甲仍是這裡可能的專案時（甲登記的路徑仍連到這裡），甲原有的索引限制不能改成只屬於乙或移除，乙搜不到甲原有的對話。
// 這裡已經是乙實際的登記時相同，只是新的對話照常匯入。
func TestStillPossibleProjectKeepsItsLimitOnTheIndex(t *testing.T) {
	for _, registered := range []bool{false, true} { // 複本是否已先登記為乙
		w := newTierWorld(t)
		a := newProject(t, w.path("work", "a"), "甲")
		b := newRepo(t, w.path("work", "b"), "乙", "https://example.invalid/group/b.git")
		idA, idB := w.register(a, "甲"), w.register(b, "乙")
		early := w.chat(a, "甲原有的合成對話")
		if out := w.imported(); !strings.Contains(out, early) || !slices.Equal(w.scopes(), []string{`"project:` + idA + `"`}) {
			t.Fatalf("甲原有的對話應屬於甲，索引 %v：\n%s", w.scopes(), out)
		}
		record := map[string]json.RawMessage{}
		w.must(json.Unmarshal([]byte(readFile(t, w.path(".munin", "import-record.json"))), &record))
		var chat string
		for chat = range record {
		}
		place := w.path("copy")
		w.must(os.CopyFS(place, os.DirFS(b)))
		if registered {
			if code, out := w.call(place, "project-update", "--project", idB); code != exitOK {
				t.Fatalf("登記複本為乙：%d\n%s", code, out)
			}
		}
		w.must(os.Rename(a, a+"-former"))
		w.must(os.Symlink(place, a))
		later := w.chat(place, "複本裡才談的另一件事")
		when := fmt.Sprintf("複本已登記為乙：%v", registered)
		out := w.imported()
		if got := strings.Contains(out, later); got != registered {
			t.Errorf("%s：新對話顯示 %v：\n%s", when, got, out)
		}
		if !registered && !strings.Contains(out, "project-update --project") {
			t.Errorf("%s：應說明暫不處理與確認的指令：\n%s", when, out)
		}
		for _, wanted := range [][]string{{"project:" + idB}, {"global"}, {"project:" + idA, "project:" + idB}, {"project:" + idB}} { // 甲 → 乙、甲 → 全域、甲 → 甲＋乙 → 乙
			args := []string{"memory-import-apply", "--item", chat, "--confirm"}
			for _, tag := range wanted {
				args = append(args, "--scope", tag)
			}
			code, out := w.call(w.caller, args...)
			if narrowed := len(wanted) == 2; code == exitOK && !narrowed {
				t.Errorf("%s：甲原有的限制不應改成 %v：\n%s", when, wanted, out)
			}
			if !slices.ContainsFunc(w.scopes(), func(scope string) bool { return strings.Contains(scope, `"project:`+idA+`"`) }) || slices.Contains(w.scopes(), `"global"`) {
				t.Errorf("%s：改成 %v 之後，索引應保留甲的限制：%v", when, wanted, w.scopes())
			}
			for _, from := range []string{b, place, w.caller} { // 由乙（原位置與複本）與無關的專案實際搜尋
				if _, out := w.call(from, "memory-search", "--deep", early); strings.Contains(out, early) {
					t.Errorf("%s：改成 %v 之後，%s 不應搜到甲原有的對話：\n%s", when, wanted, filepath.Base(from), out)
				}
			}
		}
	}
}

// 暫不匯入以對話為單位。同一個對話的另一份副本在未登記的目錄或另一個專案時，整個對話仍然不提供原文、不建立索引，
// 其他專案也搜不到；副本含 PEM 起始標記或憑證、列舉的先後不同時都一樣。
// 暫不匯入的位置各取一種證據：同範本的兩個專案、搬到與另一個專案同名的資料夾、Git 的證據與連結的登記指向不同的專案。
// 結果另外與主線 fbe80ee 比較（testdata/copies_main.txt，以 MUNIN_COPIES_RECORD 在主線執行產生）：不比主線寬。
func TestHeldConversationIsHeldAsAWhole(t *testing.T) {
	const topic = "同一個對話的合成主題"
	contents := map[string]string{"一般": topic, "含起始標記": pemBegin + " PRIVATE KEY-----\n" + topic, "含憑證": topic + "\npassword: " + "synthetic-value"}
	baseline := map[string]string{}
	if text, err := os.ReadFile(filepath.Join(sourceDir(t), "testdata", "copies_main.txt")); err == nil {
		for _, line := range strings.Split(strings.TrimSpace(string(text)), "\n") {
			cell, result, _ := strings.Cut(line, "\t")
			baseline[cell] = result
		}
	} else if os.Getenv("MUNIN_COPIES_RECORD") == "" {
		t.Fatal(err)
	}
	var lines []string
	cells, failed := 0, 0
	for _, evidence := range []string{"同範本", "同名的資料夾", "兩種強證據"} {
		for _, other := range []string{"沒有", "未登記的目錄", "另一個專案"} {
			for _, content := range []string{"一般", "含起始標記", "含憑證"} {
				for _, first := range []bool{true, false} { // 暫不匯入的那一份先列舉或後列舉
					if other == "沒有" && !first {
						continue
					}
					cell := fmt.Sprintf("%s｜另一份：%s｜%s｜先列舉：%v", evidence, other, content, first)
					w := newTierWorld(t)
					var a, b string
					place := w.path("moved", "a")
					w.must(os.Mkdir(w.path("moved"), 0o700))
					switch evidence {
					case "同範本":
						origin := newRepo(t, w.path("origin"), "起始", "")
						a, b = w.clone(origin, w.path("work", "a"), ""), w.clone(origin, w.path("work", "b"), "")
					case "同名的資料夾":
						a, b = newProject(t, w.path("work", "a"), "甲"), newProject(t, w.path("work", "b"), "乙")
						place = w.path("moved", "b")
					default:
						a, b = newProject(t, w.path("work", "a"), "甲"), newRepo(t, w.path("work", "b"), "乙", "https://example.invalid/group/b.git")
					}
					idA, idB := w.register(a, "甲"), w.register(b, "b")
					third := newProject(t, w.path("work", "third"), "丙")
					idC := w.register(third, "丙")
					if evidence == "兩種強證據" {
						w.must(os.CopyFS(place, os.DirFS(b)))
						w.must(os.Rename(a, a+"-former"))
					} else {
						w.must(os.Rename(a, place))
					}
					w.must(os.Symlink(place, a))
					names := map[bool]string{true: "aa", false: "zz"}
					write(t, filepath.Join(w.chats, names[first], conversation(1)+".jsonl"), claudeLines(place, said{"user", "2026-02-02", contents[content]}))
					if dir := map[string]string{"未登記的目錄": w.path("free"), "另一個專案": third}[other]; dir != "" {
						w.must(os.MkdirAll(dir, 0o700))
						write(t, filepath.Join(w.chats, names[!first], conversation(1)+".jsonl"), claudeLines(dir, said{"user", "2026-02-02", topic}))
					}
					w.Chdir(w.caller)
					allow(t, "claude-sessions", w.chats)
					prefer(t, "history_import=full")
					out := w.imported()
					shown := strings.Contains(out, topic)
					scopes := canonScopes(w.scopes(), strings.NewReplacer(idA, "甲", idB, "乙", idC, "丙"))
					var finders []string
					for who, dir := range map[string]string{"乙": b, "丙": third, "旁觀": w.caller} {
						if _, found := w.call(dir, "memory-search", "--deep", topic); strings.Contains(found, topic) {
							finders = append(finders, who)
						}
					}
					slices.Sort(finders)
					result := fmt.Sprintf("%v|%s|%s", shown, scopes, strings.Join(finders, ","))
					lines = append(lines, cell+"\t"+result)
					cells++
					bad := func(format string, args ...any) {
						failed++
						t.Errorf("%s：%s（%s）", cell, fmt.Sprintf(format, args...), result)
					}
					if os.Getenv("MUNIN_COPIES_HELD") != "0" && (shown || scopes != "" || len(finders) > 0) { // 主線沒有暫不匯入，只記錄
						bad("有一份副本在暫不匯入的位置，整個對話應暫不匯入")
					}
					if want, ok := baseline[cell]; ok {
						parts := strings.Split(want, "|")
						if shown && parts[0] != "true" {
							bad("主線不提供原文")
						}
						for _, who := range finders {
							if !slices.Contains(strings.Split(parts[2], ","), who) {
								bad("%s 在主線搜不到", who)
							}
						}
						for _, tag := range strings.FieldsFunc(parts[1], func(r rune) bool { return r == ';' || r == ',' }) {
							if scopes != "" && tag != `"global"` && !strings.Contains(scopes, tag) {
								bad("索引少了主線的限制 %s", tag)
							}
						}
					}
				}
			}
		}
	}
	if path := os.Getenv("MUNIN_COPIES_RECORD"); path != "" {
		slices.Sort(lines)
		write(t, path, strings.Join(lines, "\n")+"\n")
	}
	t.Logf("共 %d 格，%d 項不成立", cells, failed)
}
