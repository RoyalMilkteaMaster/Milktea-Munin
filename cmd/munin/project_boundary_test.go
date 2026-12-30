package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"milktea-munin/tests/hosttrap"
)

// as 以某個專案的身分搜尋：在未登記、沒有候選的儲存庫宣告那個專案。
func (w *tierWorld) finds(ask, id, topic string) bool {
	w.Helper()
	_, out := w.call(ask, "memory-search", "--ai", "none", "--account", "none", "--project", id, "--deep", topic)
	return strings.Contains(out, topic)
}

func (w *tierWorld) limit(id, level string) {
	w.Helper()
	if code, out := w.call(w.caller, "memory-access", "--limit", "project:"+id+"="+level); code != exitOK {
		w.Fatal(out)
	}
}

// 經由外層專案登記的連結路徑記下的對話，工作目錄實際位在內層的獨立專案（自己的實際登記或 Git 工作樹）時，
// 歸屬、限制與匯入都依內層：邊界以上的登記屬於外層，不適用。家目錄或上層資料夾搬走並留下連結之後不需要做任何事。
// 內層（已登記的 Git 專案、已登記的一般專案、未登記的 Git 儲存庫）× 搬移後是否在內層更新過 × 外層的限制 × 搬移前是否已匯入。
func TestLinkedPathStopsAtAnInnerProject(t *testing.T) {
	const topic = "內層談的合成主題"
	for _, inner := range []string{"已登記的 Git 專案", "已登記的一般專案", "未登記的 Git 儲存庫"} {
		for _, updated := range []bool{false, true} {
			if updated == (inner == "未登記的 Git 儲存庫") || !updated && inner == "已登記的一般專案" {
				continue // 沒有 Git 的內層在更新以前只有連結的登記，沒有自己的邊界，不在這項核對之內
			}
			for _, limit := range []string{"", "isolated", "read-only"} {
				for _, existing := range []bool{false, true} {
					name := fmt.Sprintf("內層：%s，更新過：%v，外層的限制：%q，搬移前已匯入：%v", inner, updated, limit, existing)
					w := newTierWorld(t)
					outer, in := newProject(t, w.path("w", "o"), "外"), w.path("w", "o", "in")
					if strings.Contains(inner, "Git") {
						newRepo(t, in, "內", "https://example.invalid/group/in.git")
					} else {
						newProject(t, in, "內")
					}
					idO, idI := w.register(outer, "外"), ""
					if inner != "未登記的 Git 儲存庫" {
						idI = w.register(in, "內")
					}
					ask := newRepo(t, w.path("ask"), "詢問", "")
					w.chat(in, topic)
					if existing {
						w.imported()
					}
					w.must(os.Rename(w.path("w"), w.path("y")))
					w.must(os.Symlink(w.path("y"), w.path("w")))
					if updated {
						if code, out := w.call(w.path("y", "o", "in"), "project-update", "--project", idI); code != exitOK {
							t.Fatal(name, out)
						}
					}
					if limit != "" {
						w.limit(idO, limit)
					}
					out := w.imported()
					if !existing && !strings.Contains(out, topic) {
						t.Errorf("%s：內層的對話應照常匯入：\n%s", name, out)
					}
					want := `"global"`
					if idI != "" {
						want = `"project:` + idI + `"`
					}
					if got := w.scopes(); !slices.Equal(got, []string{want}) {
						t.Errorf("%s：索引的範圍 %v，預期只有 %s", name, got, want)
					}
					if idI != "" && !w.finds(ask, idI, topic) {
						t.Errorf("%s：內層搜不到自己的對話", name)
					}
					if idI != "" && w.finds(ask, idO, topic) {
						t.Errorf("%s：外層不應搜到內層的對話", name)
					}
				}
			}
		}
	}
}

// 甲登記的路徑連到一個上層資料夾，乙實際登記在它之下：工作目錄記成「甲的路徑/乙」的對話屬於乙。
// 只匯入甲的內容（匯入時指定，或來源只授權甲）時不含它；乙關閉歷史匯入時不匯入。
func TestLinkedPathIntoAnotherRegisteredProject(t *testing.T) {
	const topic = "乙的目錄裡談的合成主題"
	for _, git := range []bool{false, true} {
		for _, barred := range []string{"", "匯入時只含甲", "來源只授權甲", "乙關閉歷史匯入"} {
			name := fmt.Sprintf("乙使用 Git：%v，%s", git, barred)
			w := newTierWorld(t)
			a, b := newProject(t, w.path("A"), "甲"), w.path("Root", "B")
			if git {
				newRepo(t, b, "乙", "https://example.invalid/group/b.git")
			} else {
				newProject(t, b, "乙")
			}
			idA, idB := w.register(a, "甲"), w.register(b, "乙")
			ask := newRepo(t, w.path("ask"), "詢問", "")
			if barred == "乙關閉歷史匯入" {
				if code, out := w.call(b, "settings", "--layer", "project", "--set", "history_import=off"); code != exitOK {
					t.Fatal(name, out)
				}
			}
			w.must(os.Rename(a, a+"-former"))
			w.must(os.Symlink(w.path("Root"), a))
			claudeChat(t, w.chats, 1, filepath.Join(a, "B"), said{"user", "2026-02-02", topic})
			w.Chdir(w.caller)
			if barred == "來源只授權甲" {
				allow(t, "claude-sessions", w.chats, "--only-project", idA)
			} else {
				allow(t, "claude-sessions", w.chats)
			}
			prefer(t, "history_import=full")
			args := []string{"memory-import", "--ai", "none", "--account", "none"}
			if barred == "匯入時只含甲" {
				args = append(args, "--only-project", idA)
			}
			_, out := w.call(w.caller, args...)
			if barred != "" {
				if strings.Contains(out, topic) || len(w.scopes()) > 0 {
					t.Errorf("%s：不應匯入，索引 %v：\n%s", name, w.scopes(), out)
				}
				continue
			}
			if got := w.scopes(); !strings.Contains(out, topic) || !slices.Equal(got, []string{`"project:` + idB + `"`}) {
				t.Errorf("%s：對話應匯入而且索引屬於乙，索引 %v：\n%s", name, got, out)
			}
			if !w.finds(ask, idB, topic) || w.finds(ask, idA, topic) {
				t.Errorf("%s：應只有乙搜得到（乙：%v，甲：%v）", name, w.finds(ask, idB, topic), w.finds(ask, idA, topic))
			}
		}
	}
}

// 甲搬進乙之內並留下連結，而乙的位置因 Git 紀錄已不同而歸屬不明：經由甲的路徑記下的對話索引歸給甲，
// 但能不能匯入仍照歸屬不明的規則，採用所有專案中最嚴的限制。任何一個專案受隔離時不顯示原文，也不建立索引；
// 那個專案的概覽讀不出來（註解無法解析，或在 PEM 起始標記之後）時也一樣。
func TestUnclearLinkedPlaceKeepsTheStrictestLimit(t *testing.T) {
	const topic = "經由甲的路徑記下的合成主題"
	for _, c := range []string{"沒有限制", "P 隔離", "P 隔離，概覽的註解無法解析", "P 隔離，概覽在起始標記之後"} {
		w := newTierWorld(t)
		a, b := newProject(t, w.path("work", "a"), "甲"), newRepo(t, w.path("work", "b"), "乙", "https://example.invalid/group/b.git")
		idA := w.register(a, "甲")
		w.register(b, "乙")
		idP := w.register(newProject(t, w.path("work", "p"), "受限"), "P")
		w.must(os.Rename(b, b+"-former"))
		w.must(os.MkdirAll(b, 0o700))
		w.must(os.Rename(a, filepath.Join(b, "inner")))
		w.must(os.Symlink(filepath.Join(b, "inner"), a))
		w.chat(a, topic)
		if c != "沒有限制" {
			w.limit(idP, "isolated")
		}
		overview := w.path("agents-memory", "project-overviews", idP+".md")
		switch {
		case strings.Contains(c, "註解無法解析"):
			write(t, overview, "## 壞掉的概覽\n<!-- munin {\"id\": -->\n內容\n")
		case strings.Contains(c, "起始標記"):
			write(t, overview, pemBegin+" PRIVATE KEY-----\n"+readFile(t, overview))
		}
		out := w.imported()
		if c == "沒有限制" {
			if !strings.Contains(out, topic) || !slices.Equal(w.scopes(), []string{`"project:` + idA + `"`}) {
				t.Errorf("%s：對話應匯入而且索引屬於甲，索引 %v：\n%s", c, w.scopes(), out)
			}
			continue
		}
		if strings.Contains(out, topic) || len(w.scopes()) > 0 {
			t.Errorf("%s：歸屬不明的位置採用最嚴的限制，不應匯入，索引 %v：\n%s", c, w.scopes(), out)
		}
		if got := w.level(a); c != "P 隔離" && got != "isolated" { // 概覽讀不出來時 P 是這裡的候選，對話中的授權也受限
			t.Errorf("%s：授權等級是 %s", c, got)
		}
	}
}

// 索引歸給甲，不代表只看甲的匯入設定：那個位置認定的專案（乙）或甲任何一個關閉歷史匯入時，都不匯入。
func TestLinkedChatsFollowTheStrictestImportSetting(t *testing.T) {
	hosttrap.SkipOnWindows(t, "使用中的目錄不能搬走或換掉")
	const topic = "搬進乙之後才匯入的合成主題"
	for _, off := range []string{"", "甲", "乙"} {
		w := newTierWorld(t)
		a, b := newProject(t, w.path("work", "a"), "甲"), newProject(t, w.path("work", "b"), "乙")
		ids := map[string]string{"甲": w.register(a, "甲"), "乙": w.register(b, "乙")}
		w.chat(a, topic)
		if off != "" {
			if code, out := w.call(map[string]string{"甲": a, "乙": b}[off], "settings", "--layer", "project", "--set", "history_import=off"); code != exitOK {
				t.Fatal(out)
			}
		}
		w.must(os.Rename(a, filepath.Join(b, "inner")))
		w.must(os.Symlink(filepath.Join(b, "inner"), a))
		out := w.imported()
		if off == "" {
			if !strings.Contains(out, topic) || !slices.Equal(w.scopes(), []string{`"project:` + ids["甲"] + `"`}) {
				t.Errorf("沒有關閉：對話應匯入而且索引屬於甲，索引 %v：\n%s", w.scopes(), out)
			}
			continue
		}
		if strings.Contains(out, topic) || len(w.scopes()) > 0 {
			t.Errorf("%s關閉歷史匯入：不應匯入，索引 %v：\n%s", off, w.scopes(), out)
		}
	}
}

// 索引的歸屬只給「登記的路徑確實通到這個位置」的專案：由工作目錄的實際位置往上到邊界為止，有它適用的連結登記。
// 文字上落在甲登記的路徑之下，但途中又經過另一個連結離開了甲所指的目錄時，那個位置與甲無關，照自己的辨識。
// 甲的路徑連到 Root，Root/child 又連到乙實際登記的目錄：工作目錄記成「甲的路徑/child」的對話屬於乙。
func TestLinkedPathLeavingTheLinkTargetBelongsToThePlace(t *testing.T) {
	const topic = "經過第二個連結到乙的合成主題"
	for _, git := range []bool{false, true} {
		for _, only := range []bool{false, true} { // 來源只授權乙時照常匯入
			name := fmt.Sprintf("乙使用 Git：%v，來源只授權乙：%v", git, only)
			w := newTierWorld(t)
			a, b := newProject(t, w.path("A"), "甲"), w.path("B")
			if git {
				newRepo(t, b, "乙", "https://example.invalid/group/b.git")
			} else {
				newProject(t, b, "乙")
			}
			idA, idB := w.register(a, "甲"), w.register(b, "乙")
			ask := newRepo(t, w.path("ask"), "詢問", "")
			w.must(os.Rename(a, a+"-former"))
			w.must(os.MkdirAll(w.path("Root"), 0o700))
			w.must(os.Symlink(w.path("Root"), a))
			w.must(os.Symlink(b, w.path("Root", "child")))
			claudeChat(t, w.chats, 1, filepath.Join(a, "child"), said{"user", "2026-02-02", topic})
			w.Chdir(w.caller)
			if only {
				allow(t, "claude-sessions", w.chats, "--only-project", idB)
			} else {
				allow(t, "claude-sessions", w.chats)
			}
			prefer(t, "history_import=full")
			out := w.imported()
			if got := w.scopes(); !strings.Contains(out, topic) || !slices.Equal(got, []string{`"project:` + idB + `"`}) {
				t.Errorf("%s：對話應匯入而且索引屬於乙，索引 %v：\n%s", name, got, out)
			}
			if !w.finds(ask, idB, topic) || w.finds(ask, idA, topic) {
				t.Errorf("%s：應只有乙搜得到（乙：%v，甲：%v）", name, w.finds(ask, idB, topic), w.finds(ask, idA, topic))
			}
		}
	}
}

// 外層專案之內的專案（或一般資料夾）搬到外層之外並在原處留下連結，之後外層的上層資料夾又搬走並留下連結。
// 工作目錄記成外層之下那個路徑的對話，實際位在外層之外：屬於那個專案自己（未登記的資料夾則不屬於任何專案），
// 外層的限制也不套用到它。內層（已登記的一般專案、已登記的 Git 專案、未登記的資料夾）× 外層的限制 × 外層搬移前是否已匯入。
func TestProjectMovedOutOfAnOuterProjectStaysItself(t *testing.T) {
	const topic = "搬到外層之外的合成主題"
	for _, inner := range []string{"已登記的一般專案", "已登記的 Git 專案", "未登記的資料夾"} {
		for _, limit := range []string{"", "isolated"} {
			for _, existing := range []bool{false, true} {
				name := fmt.Sprintf("內層：%s，外層的限制：%q，外層搬移前已匯入：%v", inner, limit, existing)
				w := newTierWorld(t)
				outer, x := newProject(t, w.path("w", "o"), "外"), w.path("w", "o", "x")
				if inner == "已登記的 Git 專案" {
					newRepo(t, x, "內", "https://example.invalid/group/x.git")
				} else {
					newProject(t, x, "內")
				}
				idO, idX := w.register(outer, "外"), ""
				if inner != "未登記的資料夾" {
					idX = w.register(x, "內")
				}
				ask := newRepo(t, w.path("ask"), "詢問", "")
				w.chat(x, topic)
				w.must(os.MkdirAll(w.path("srv"), 0o700))
				w.must(os.Rename(x, w.path("srv", "x")))
				w.must(os.Symlink(w.path("srv", "x"), x))
				if idX != "" {
					if code, out := w.call(w.path("srv", "x"), "project-update", "--project", idX); code != exitOK {
						t.Fatal(name, out)
					}
				}
				if existing {
					w.imported()
				}
				w.must(os.Rename(w.path("w"), w.path("y")))
				w.must(os.Symlink(w.path("y"), w.path("w")))
				if limit != "" {
					w.limit(idO, limit)
				}
				out := w.imported()
				if !existing && !strings.Contains(out, topic) {
					t.Errorf("%s：對話應照常匯入：\n%s", name, out)
				}
				want := `"global"`
				if idX != "" {
					want = `"project:` + idX + `"`
				}
				if got := w.scopes(); !slices.Equal(got, []string{want}) {
					t.Errorf("%s：索引的範圍 %v，預期只有 %s", name, got, want)
				}
				if idX != "" && !w.finds(ask, idX, topic) {
					t.Errorf("%s：搬出去的專案搜不到自己的對話", name)
				}
				if idX != "" && w.finds(ask, idO, topic) {
					t.Errorf("%s：外層不應搜到它的對話", name)
				}
			}
		}
	}
}

// 索引歸給甲、而工作目錄實際認定為乙時，乙在既有索引上的限制仍然有效，不能移除：
// 核對既有限制能否移除時，實際認定的專案、另外適用的專案與索引所屬的專案都要保留。
func TestIdentifiedProjectKeepsItsLimitOnAnotherProjectsIndex(t *testing.T) {
	const topic = "既有索引上有乙的限制的合成主題"
	record := func(w *tierWorld) (chat string) {
		t.Helper()
		items := map[string]json.RawMessage{}
		w.must(json.Unmarshal([]byte(readFile(t, w.path(".munin", "import-record.json"))), &items))
		for chat = range items {
		}
		return chat
	}
	check := func(name string, w *tierWorld, ask, chat, idA, idB string) {
		t.Helper()
		if code, out := w.call(w.caller, "memory-import-apply", "--item", chat, "--scope", "project:"+idA, "--confirm"); code == exitOK {
			t.Errorf("%s：乙的限制不應被移除：\n%s", name, out)
		}
		if got := w.scopes(); len(got) != 1 || !strings.Contains(got[0], `"project:`+idB+`"`) {
			t.Errorf("%s：索引應保留乙的限制：%v", name, got)
		}
		if w.finds(ask, idA, topic) {
			t.Errorf("%s：甲不應搜到這則對話", name)
		}
	}
	t.Run("先屬於乙，之後甲的路徑改連到乙", func(t *testing.T) {
		w := newTierWorld(t)
		a, b := newProject(t, w.path("A"), "甲"), newProject(t, w.path("Root", "B"), "乙")
		idA, idB := w.register(a, "甲"), w.register(b, "乙")
		ask := newRepo(t, w.path("ask"), "詢問", "")
		w.must(os.MkdirAll(filepath.Join(b, "B"), 0o700))
		w.must(os.Rename(a, a+"-former"))
		w.must(os.Symlink(w.path("Root"), a))
		w.chat(filepath.Join(a, "B"), topic)
		if out := w.imported(); !slices.Equal(w.scopes(), []string{`"project:` + idB + `"`}) {
			t.Fatalf("對話一開始應屬於乙，索引 %v：\n%s", w.scopes(), out)
		}
		w.must(os.Remove(a))
		w.must(os.Symlink(b, a))
		w.imported()
		check("甲的路徑改連到乙", w, ask, record(w), idA, idB)
	})
	t.Run("甲搬進乙之內，索引先限定甲與乙", func(t *testing.T) {
		w := newTierWorld(t)
		a, b := newProject(t, w.path("work", "a"), "甲"), newProject(t, w.path("work", "b"), "乙")
		idA, idB := w.register(a, "甲"), w.register(b, "乙")
		ask := newRepo(t, w.path("ask"), "詢問", "")
		w.chat(a, topic)
		w.must(os.Rename(a, filepath.Join(b, "inner")))
		w.must(os.Symlink(filepath.Join(b, "inner"), a))
		w.imported()
		chat := record(w)
		if code, out := w.call(w.caller, "memory-import-apply", "--item", chat, "--scope", "project:"+idA, "--scope", "project:"+idB, "--confirm"); code != exitOK {
			t.Fatalf("限定甲與乙：%d\n%s", code, out)
		}
		check("甲搬進乙之內", w, ask, chat, idA, idB)
	})
}

// 索引的歸屬看的是「那一筆登記」，不是專案識別：甲有兩筆登記，A 連到 Root、A2 連到乙實際登記的目錄，
// Root/child 也連到乙。工作目錄記成 A/child 的對話，文字上經過的是 A 那一筆，而實際通到乙的是 A2 那一筆；
// A 那一筆並沒有通到這裡，對話屬於乙。沒有 A2 的對照組相同。
func TestAnotherRegistrationOfTheSameProjectDoesNotCarryTheIndex(t *testing.T) {
	hosttrap.SkipOnWindows(t, "使用中的目錄不能搬走或換掉")
	const topic = "甲的另一筆登記通到乙的合成主題"
	for _, git := range []bool{false, true} {
		for _, second := range []bool{true, false} {
			name := fmt.Sprintf("乙使用 Git：%v，甲另有連到乙的登記：%v", git, second)
			w := newTierWorld(t)
			a, a2, b := newProject(t, w.path("A"), "甲"), newProject(t, w.path("A2"), "甲的另一處"), w.path("B")
			if git {
				newRepo(t, b, "乙", "https://example.invalid/group/b.git")
			} else {
				newProject(t, b, "乙")
			}
			idA, idB := w.register(a, "甲"), w.register(b, "乙")
			if code, out := w.call(a2, "project-update", "--project", idA); code != exitOK {
				t.Fatal(name, out)
			}
			ask := newRepo(t, w.path("ask"), "詢問", "")
			w.must(os.Rename(a, a+"-former"))
			w.must(os.Rename(a2, a2+"-former"))
			w.must(os.MkdirAll(w.path("Root"), 0o700))
			w.must(os.Symlink(w.path("Root"), a))
			w.must(os.Symlink(b, w.path("Root", "child")))
			if second {
				w.must(os.Symlink(b, a2))
			}
			w.chat(filepath.Join(a, "child"), topic)
			out := w.imported()
			if got := w.scopes(); !strings.Contains(out, topic) || !slices.Equal(got, []string{`"project:` + idB + `"`}) {
				t.Errorf("%s：對話應匯入而且索引屬於乙，索引 %v：\n%s", name, got, out)
			}
			if !w.finds(ask, idB, topic) || w.finds(ask, idA, topic) {
				t.Errorf("%s：應只有乙搜得到（乙：%v，甲：%v）", name, w.finds(ask, idB, topic), w.finds(ask, idA, topic))
			}
		}
	}
}

// 來源只授權乙的內容。對話實際認定為乙、索引又歸給甲時，這份副本不在來源的範圍內，不能匯入或讀取，
// 但它仍然存在：乙在既有索引上的限制仍有依據，不能因為「授權的來源中沒有這個項目」而移除或改給甲。
func TestSourceLimitedToTheIdentifiedProjectStillKeepsItsLimit(t *testing.T) {
	const topic = "來源只授權乙的合成主題"
	w := newTierWorld(t)
	a, b := newProject(t, w.path("A"), "甲"), newProject(t, w.path("Root", "B"), "乙")
	idA, idB := w.register(a, "甲"), w.register(b, "乙")
	ask := newRepo(t, w.path("ask"), "詢問", "")
	w.must(os.MkdirAll(filepath.Join(b, "B"), 0o700))
	w.must(os.Rename(a, a+"-former"))
	w.must(os.Symlink(w.path("Root"), a))
	claudeChat(t, w.chats, 1, filepath.Join(a, "B"), said{"user", "2026-02-02", topic})
	w.Chdir(w.caller)
	allow(t, "claude-sessions", w.chats, "--only-project", idB)
	prefer(t, "history_import=full")
	if out := w.imported(); !slices.Equal(w.scopes(), []string{`"project:` + idB + `"`}) {
		t.Fatalf("對話一開始應屬於乙，索引 %v：\n%s", w.scopes(), out)
	}
	items := map[string]json.RawMessage{}
	w.must(json.Unmarshal([]byte(readFile(t, w.path(".munin", "import-record.json"))), &items))
	var chat string
	for chat = range items {
	}
	w.must(os.Remove(a))
	w.must(os.Symlink(b, a))
	w.imported()
	for _, wanted := range []string{"global", "project:" + idA} {
		if code, out := w.call(w.caller, "memory-import-apply", "--item", chat, "--scope", wanted, "--confirm"); code == exitOK {
			t.Errorf("改成 %s：乙的限制不應被移除：\n%s", wanted, out)
		}
		// 重新匯入時這一份的範圍依據照樣計入，索引只會變窄（加上甲），乙的限制一定還在。
		if got := w.scopes(); len(got) != 1 || !strings.Contains(got[0], `"project:`+idB+`"`) || strings.Contains(got[0], "global") {
			t.Errorf("改成 %s 之後，索引應保留乙的限制：%v", wanted, got)
		}
		if _, out := w.call(w.caller, "memory-search", "--deep", topic); strings.Contains(out, topic) || w.finds(ask, idA, topic) {
			t.Errorf("改成 %s 之後，無關的專案與甲都不應搜到（甲：%v）：\n%s", wanted, w.finds(ask, idA, topic), out)
		}
	}
}

// 同一個對話有兩份副本：一份在只授權乙的來源裡（實際認定為乙、索引歸給甲，因此不在來源的範圍內），
// 另一份在沒有限制的來源裡、工作目錄是未登記的目錄。前一份不能讀取，但它存在，不能只略過它而讓另一份
// 以全域建立索引：整個對話暫不處理，匯入結果說明原因。
func TestCopyOutsideTheSourceRangeHoldsTheWholeConversation(t *testing.T) {
	const topic = "兩個來源都有的合成主題"
	w := newTierWorld(t)
	a, b := newProject(t, w.path("work", "a"), "甲"), newProject(t, w.path("work", "b"), "乙")
	_, idB := w.register(a, "甲"), w.register(b, "乙")
	ask := newRepo(t, w.path("ask"), "詢問", "")
	w.must(os.MkdirAll(w.path("free"), 0o700))
	w.must(os.Rename(a, filepath.Join(b, "inner")))
	w.must(os.Symlink(filepath.Join(b, "inner"), a))
	limited, open := w.path("limited"), w.path("open")
	claudeChat(t, limited, 1, a, said{"user", "2026-02-02", topic})
	claudeChat(t, open, 1, w.path("free"), said{"user", "2026-02-02", topic})
	w.Chdir(w.caller)
	allow(t, "claude-sessions", limited, "--only-project", idB)
	allow(t, "claude-sessions", open)
	prefer(t, "history_import=full")
	out := w.imported()
	if strings.Contains(out, topic) || len(w.scopes()) > 0 {
		t.Errorf("整個對話應暫不處理，索引 %v：\n%s", w.scopes(), out)
	}
	if !strings.Contains(out, "來源授權的專案") {
		t.Errorf("匯入結果應說明原因：\n%s", out)
	}
	if _, found := w.call(w.caller, "memory-search", "--deep", topic); strings.Contains(found, topic) || w.finds(ask, idB, topic) {
		t.Errorf("無關的專案與乙都不應搜到：\n%s", found)
	}
}
