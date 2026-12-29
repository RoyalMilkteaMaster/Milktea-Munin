package privacy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"milktea-munin/memory"
)

// 受限期間的內容，在限制解除之後經過各種途徑都不匯入。每一項都有同時存在而會匯入的對照。

// jsonl 在這個聊天室的對話檔加上一行平台的紀錄。
func (r chatroom) jsonl(record map[string]any) {
	r.t.Helper()
	path := filepath.Join(r.platform(), r.id+".jsonl")
	old, _ := os.ReadFile(path)
	line, err := json.Marshal(record)
	r.must(err)
	r.write(path, string(old)+string(line)+"\n")
}

// importer 是匯入時列出原文的一般聊天室，在另一個專案。
func (c *computer) importer() chatroom {
	c.t.Helper()
	r := c.room(chatID(90), filepath.Join(c.home, "projects", "importer"))
	r.project("一般專案")
	r.munin(0, "settings", "--confirm", "--set", "history_import=full")
	c.must(os.MkdirAll(filepath.Join(c.home, ".claude", "projects"), 0o700))
	r.allow(".claude")
	return r
}

// forget 移除記下的受限位置，用來核對沒有任何 Munin 命令看過時的規則。
func (c *computer) forget() {
	c.t.Helper()
	c.config(func(config map[string]any) { delete(config, "limited_places") })
}

// config 直接編輯本機設定，寫成一行。
func (c *computer) config(edit func(map[string]any)) {
	c.t.Helper()
	path, config := filepath.Join(c.home, ".munin", "config.json"), map[string]any{}
	c.must(json.Unmarshal([]byte(c.read(path)), &config))
	edit(config)
	data, err := json.Marshal(config)
	c.must(err)
	c.write(path, string(data))
}

// 對話先在一般專案、後在受限專案工作，平台把原生記憶存在前者的資料夾。
func TestNoteFollowsItsConversation(t *testing.T) {
	for _, level := range []string{"read-only", "isolated"} {
		t.Run(level, func(t *testing.T) {
			t.Parallel()
			c := newComputer(t)
			other := c.importer()
			open, closed := c.room(chatID(1), filepath.Join(c.home, "projects", "open")), c.room(chatID(1), filepath.Join(c.home, "projects", "closed"))
			open.project("甲")
			target := "project:" + closed.project("乙")
			crossed := func(r chatroom, at time.Time, words string) { // 同一個對話檔，工作目錄由甲換到乙
				r.say(at, "OPENTALK "+words)
				r.jsonl(map[string]any{"type": "user", "cwd": closed.dir, "sessionId": r.id, "timestamp": at.UTC().Format(time.RFC3339Nano), "message": map[string]any{"role": "user", "content": "CLOSEDTALK " + words}})
				r.note("CLOSEDNOTE " + words)
			}
			early, old := c.room(chatID(5), open.dir), time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
			crossed(early, old, "EARLY") // 限制以前就寫好，之後沒有再修改
			c.must(os.Chtimes(filepath.Join(early.platform(), "memory", early.id+".md"), old, old))
			has(t, "限制以前", other.munin(0, "memory-import"), "CLOSEDNOTE EARLY")
			other.munin(0, "memory-access", "--limit", target+"="+level)
			crossed(open, time.Now(), "LIMITED")
			plain := c.room(chatID(2), open.dir)
			plain.say(time.Now(), "PLAINTALK")
			plain.note("PLAINNOTE")
			missing := c.room(chatID(3), open.dir) // 來源對話已不在，無法確認它在哪裡工作
			missing.note("MISSINGNOTE")

			listed := other.munin(0, "memory-import")
			has(t, "限制期間", listed, "PLAINTALK", "PLAINNOTE", "標明的來源對話")
			lacks(t, "限制期間", listed, "LIMITED", "MISSINGNOTE", "EARLY")
			other.munin(0, "memory-access", "--limit", target+"=read-write", "--confirm")
			crossed(c.room(chatID(4), open.dir), time.Now().Add(2*time.Second), "LATER")
			listed = other.munin(0, "memory-import")
			has(t, "放寬之後", listed, "PLAINNOTE", "CLOSEDNOTE LATER", "CLOSEDNOTE EARLY")
			lacks(t, "放寬之後", listed, "LIMITED", "MISSINGNOTE")
		})
	}
}

// 限制期間只新增平台的標題，沒有新訊息。
func TestTitleOfALimitedPeriodIsNotUsed(t *testing.T) {
	c := newComputer(t)
	other := c.importer()
	room := c.room(chatID(1), filepath.Join(c.home, "projects", "room"))
	target := "project:" + room.project("合成專案")
	room.talk("2026-01-05", "BEFORETALK")
	untouched := c.room(chatID(2), room.dir) // 限制以前就沒有再修改
	untouched.talk("2026-01-05", "UNTOUCHEDTALK")
	untouched.jsonl(map[string]any{"type": "custom-title", "customTitle": "UNTOUCHEDTITLE", "sessionId": untouched.id})
	old := time.Date(2026, 1, 6, 0, 0, 0, 0, time.UTC)
	c.must(os.Chtimes(filepath.Join(untouched.platform(), untouched.id+".jsonl"), old, old))

	other.munin(0, "memory-access", "--limit", target+"=isolated")
	room.jsonl(map[string]any{"type": "custom-title", "customTitle": "LIMITEDTITLE", "sessionId": room.id})
	other.munin(0, "memory-access", "--limit", target+"=read-write", "--confirm")
	later := c.room(chatID(3), room.dir)
	later.jsonl(map[string]any{"type": "permission-mode", "permissionMode": "default", "sessionId": later.id}) // 平台寫在開頭，沒有時間
	later.say(time.Now().Add(2*time.Second), "LATERTALK")
	later.jsonl(map[string]any{"type": "custom-title", "customTitle": "LATERTITLE", "sessionId": later.id})
	later.note("LATERNOTE")
	carried := c.room(chatID(4), room.dir) // 摘要寫在第一則訊息以前，描述的是先前的對話
	carried.jsonl(map[string]any{"type": "summary", "summary": "CARRIEDTITLE", "leafUuid": "synthetic"})
	carried.say(time.Now().Add(2*time.Second), "CARRIEDTALK")
	carried = c.room(chatID(5), room.dir) // 寫在之後也相同
	carried.say(time.Now().Add(2*time.Second), "CARRIEDTALK")
	carried.jsonl(map[string]any{"type": "summary", "summary": "CARRIEDTITLE", "leafUuid": "synthetic"})

	listed := other.munin(0, "memory-import")
	has(t, "匯入", listed, "BEFORETALK", "UNTOUCHEDTITLE", "LATERTITLE", "LATERNOTE", "CARRIEDTALK")
	lacks(t, "匯入", listed, "LIMITEDTITLE", "CARRIEDTITLE")
	has(t, "搜尋", room.munin(0, "memory-search", "--deep", "BEFORETALK"), "BEFORETALK") // 主題改取自已授權的訊息
	has(t, "搜尋", room.munin(0, "memory-search", "--deep", "LATERTITLE"), "LATERTITLE")
	lacksAll(t, "這台電腦", files(t, filepath.Join(c.home, ".munin"), "app"), "LIMITEDTITLE", "CARRIEDTITLE")
}

// 對話的時間取自每一筆紀錄，不只保留下來的文字訊息。
func TestConversationStartsAtItsFirstRecord(t *testing.T) {
	at := func(when time.Time) string { return when.UTC().Format(time.RFC3339Nano) }
	said := func(content any) func(r chatroom) {
		return func(r chatroom) {
			r.jsonl(map[string]any{"type": "user", "cwd": r.dir, "sessionId": r.id, "timestamp": at(time.Now()), "message": map[string]any{"role": "user", "content": content}})
		}
	}
	title := map[string]any{"type": "custom-title", "customTitle": "MARKTITLE"}
	for name, x := range map[string]struct {
		during func(r chatroom)
		talk   bool // 放寬之後還有新的訊息
	}{
		"只剩摘要": {func(r chatroom) { r.jsonl(map[string]any{"type": "summary", "summary": "MARKTITLE", "cwd": r.dir}) }, false},
		"只剩標題": {func(r chatroom) {
			r.jsonl(map[string]any{"type": "custom-title", "customTitle": "MARKTITLE", "cwd": r.dir})
		}, false},
		"期間內只有標題":     {func(r chatroom) { r.jsonl(title) }, true},
		"期間內只有工具結果":   {said([]any{map[string]any{"type": "tool_result", "tool_use_id": "synthetic", "content": "合成"}}), true},
		"期間內只有空白文字":   {said("  "), true},
		"期間內只有其他種類紀錄": {func(r chatroom) { r.jsonl(map[string]any{"type": "progress", "timestamp": at(time.Now())}) }, true},
		"開頭的紀錄沒有時間":   {func(r chatroom) { r.jsonl(map[string]any{"type": "synthetic-kind"}) }, true},
		"快照的時間在期間內": {func(r chatroom) {
			r.jsonl(map[string]any{"type": "file-history-snapshot", "snapshot": map[string]any{"timestamp": at(time.Now())}})
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newComputer(t)
			other := c.importer()
			room := c.room(chatID(1), filepath.Join(c.home, "projects", "room"))
			target := "project:" + room.project("合成專案")
			if strings.Contains(name, "只剩") { // 原生記憶在一般專案的資料夾，受限的是來源對話可能去過的另一個專案
				target = "project:" + c.room("", filepath.Join(c.home, "projects", "closed")).project("受限")
			}
			other.munin(0, "memory-access", "--limit", target+"=isolated")
			x.during(room)
			if !strings.Contains(name, "只剩") {
				room.jsonl(title)
			}
			room.note("MARKNOTE")
			lacks(t, "限制期間", other.munin(0, "memory-import"), "MARK")
			other.munin(0, "memory-access", "--limit", target+"=read-write", "--confirm")
			if x.talk {
				room.say(time.Now().Add(2*time.Second), "AFTERTALK")
			}
			listed := other.munin(0, "memory-import")
			if x.talk {
				has(t, "放寬之後", listed, "AFTERTALK")
			}
			lacks(t, "放寬之後", listed, "MARK")
			lacksAll(t, "這台電腦", files(t, filepath.Join(c.home, ".munin"), "app"), "MARK")
		})
	}
}

// 受限的對象之後換了識別，期間仍跟著它原本的位置。同一個時間在其他位置的內容照常匯入。
func TestPeriodsOutliveTheIdentity(t *testing.T) {
	seen := func(r chatroom) string { return field(r.t, r.munin(0, "project-show"), "版本") }
	for name, change := range map[string]func(t *testing.T, c *computer, room, other chatroom){
		"另立新專案": func(t *testing.T, c *computer, room, other chatroom) {
			room.munin(0, "project-update", "--new", "--seen", seen(room))
		},
		"改為另一個既有的專案": func(t *testing.T, c *computer, room, other chatroom) {
			room.munin(0, "project-update", "--project", projectID.FindString(other.munin(0, "project-show")))
		},
		"連續改變兩次": func(t *testing.T, c *computer, room, other chatroom) {
			room.munin(0, "project-update", "--new", "--seen", seen(room))
			room.munin(0, "project-update", "--new", "--seen", seen(room))
		},
		"專案改名": func(t *testing.T, c *computer, room, other chatroom) {
			room.munin(0, "project-update", "--name", "新的名稱", "--seen", seen(room))
		},
		"搬移後重新登記": func(t *testing.T, c *computer, room, other chatroom) {
			c.must(os.Rename(room.dir, room.dir+"-moved"))
			c.room(room.id, room.dir+"-moved").munin(0, "project-update", "--new")
		},
		"搬移並留下連結，另立新專案後連結改指別處": func(t *testing.T, c *computer, room, other chatroom) {
			// 原本的專案另有一個位置，否則找不到它的位置時，歸屬不明的目錄都可能屬於它。
			c.room(chatID(4), filepath.Join(c.home, "projects", "second")).munin(0, "project-update", "--project", projectID.FindString(room.munin(0, "project-show")))
			c.must(os.Rename(room.dir, room.dir+"-moved"))
			c.must(os.Symlink(room.dir+"-moved", room.dir))
			moved := c.room(room.id, room.dir+"-moved")
			moved.munin(0, "project-update", "--new", "--seen", seen(moved))
			c.must(os.Remove(room.dir))
			c.must(os.Symlink(c.room("", filepath.Join(c.home, "elsewhere")).dir, room.dir))
		},
		"原位置換成另一個專案": func(t *testing.T, c *computer, room, other chatroom) {
			c.must(os.Rename(room.dir, room.dir+"-moved"))
			next := c.room(room.id, room.dir)
			c.write(filepath.Join(next.dir, "README.md"), "# 另一個專案\n")
			next.munin(anyCode, "project-update", "--new", "--seen", field(t, next.munin(0, "project-show"), "版本"))
		},
		"改接另一個記憶庫": func(t *testing.T, c *computer, room, other chatroom) {
			c.must(os.Rename(c.library(), filepath.Join(c.home, "put-away")))
			other.munin(0, "memory-init", "--data-root", filepath.Join(c.home, "another-memory"), "--confirm")
			other.munin(0, "settings", "--confirm", "--set", "history_import=full")
			has(t, "改接", c.read(filepath.Join(c.home, ".munin", "config.json")), "another-memory")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newComputer(t)
			other := c.importer()
			room := c.room(chatID(1), filepath.Join(c.home, "projects", "room"))
			target := "project:" + room.project("合成專案")
			other.munin(0, "memory-access", "--limit", target+"=read-only")
			room.say(time.Now(), "ROOMTALK")
			room.note("ROOMNOTE")
			plain := c.room(chatID(2), other.dir)
			plain.say(time.Now(), "PLAINTALK")
			plain.note("PLAINNOTE")
			other.munin(0, "memory-access", "--limit", target+"=read-write", "--confirm")
			change(t, c, room, other)
			later := c.room(chatID(3), room.dir)
			later.say(time.Now().Add(2*time.Second), "LATERTALK")
			c.forget()
			listed := other.munin(0, "memory-import")
			has(t, "匯入", listed, "PLAINTALK", "PLAINNOTE", "LATERTALK")
			lacks(t, "匯入", listed, "ROOMTALK", "ROOMNOTE")
		})
	}
}

// Git 專案的其他工作樹以共用的 Git 目錄辨識，另立新專案時一起換了識別。
func TestPeriodsCoverOtherWorktrees(t *testing.T) {
	c := newComputer(t)
	other := c.importer()
	room := c.room(chatID(1), filepath.Join(c.home, "projects", "room"))
	c.write(filepath.Join(room.dir, "README.md"), "# 合成專案\n")
	git(t, room.dir, "init", "-q")
	git(t, room.dir, "add", ".")
	git(t, room.dir, "-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid", "commit", "-q", "-m", "合成")
	tree := filepath.Join(c.home, "projects", "tree")
	git(t, room.dir, "worktree", "add", "-q", tree)
	target := "project:" + room.project("合成專案")
	other.munin(0, "memory-access", "--limit", target+"=read-only")
	inTree := c.room(chatID(2), tree)
	inTree.say(time.Now(), "TREETALK")
	room.say(time.Now(), "ROOMTALK")
	other.munin(0, "memory-access", "--limit", target+"=read-write", "--confirm")
	inTree.munin(0, "project-update", "--new", "--seen", field(t, inTree.munin(0, "project-show"), "版本"))
	c.room(chatID(3), tree).say(time.Now().Add(2*time.Second), "LATERTALK")
	c.forget()
	listed := other.munin(0, "memory-import")
	has(t, "匯入", listed, "LATERTALK")
	lacks(t, "匯入", listed, "TREETALK", "ROOMTALK")
	c.must(os.Remove(filepath.Join(tree, ".git"))) // 先前適用的期間也留下來，之後不再是工作樹時仍適用
	listed = other.munin(0, "memory-import")
	has(t, "不再是工作樹", listed, "LATERTALK")
	lacks(t, "不再是工作樹", listed, "TREETALK", "ROOMTALK")
}

// 限制期間歸屬不明的位置可能屬於受限的專案，之後由使用者決定為新專案，期間仍適用。
func TestPeriodsCoverUndecidedPlaces(t *testing.T) {
	c := newComputer(t)
	other := c.importer()
	target := "project:" + c.room(chatID(1), filepath.Join(c.home, "projects", "room")).project("合成專案")
	unclear := c.room(chatID(2), filepath.Join(c.home, "elsewhere", "room")) // 只有名稱相同
	other.munin(0, "memory-access", "--limit", target+"=read-only")
	unclear.say(time.Now(), "UNCLEARTALK")
	unclear.note("UNCLEARNOTE")
	other.munin(0, "memory-access", "--limit", target+"=read-write", "--confirm")
	has(t, "決定以前", unclear.munin(3, "project-show"), "可能是")
	unclear.munin(0, "project-update", "--new")
	c.room(chatID(3), unclear.dir).say(time.Now().Add(2*time.Second), "LATERTALK")
	c.forget()
	listed := other.munin(0, "memory-import")
	has(t, "匯入", listed, "LATERTALK")
	lacks(t, "匯入", listed, "UNCLEAR")
}

// 沒有登記的複本依 Git 紀錄辨識，在那裡另立新專案後期間仍適用。複本同時與另一個受限過的專案部分相符時，兩者的期間都算。
func TestPeriodsCoverUnregisteredClones(t *testing.T) {
	for _, limited := range []string{"相符的專案", "部分相符的專案"} {
		t.Run(limited, func(t *testing.T) {
			t.Parallel()
			c := newComputer(t)
			other := c.importer()
			repo := func(n int, name string) (chatroom, string) { // 遠端相同，根提交不同
				r := c.room(chatID(n), filepath.Join(c.home, "projects", name))
				c.write(filepath.Join(r.dir, "NAME.md"), name+"\n")
				git(t, r.dir, "init", "-q")
				git(t, r.dir, "remote", "add", "origin", "https://example.invalid/synthetic.git")
				git(t, r.dir, "add", ".")
				git(t, r.dir, "-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid", "commit", "-q", "-m", name)
				out := r.munin(anyCode, "project-update", "--summary", name, "--new")
				return r, projectID.FindString(out)
			}
			one, first := repo(1, "one")
			_, second := repo(2, "two")
			target := map[string]string{"相符的專案": "project:" + first, "部分相符的專案": "project:" + second}[limited]
			dir := filepath.Join(c.home, "projects", "clone")
			git(t, one.dir, "clone", "-q", one.dir, dir)
			git(t, dir, "remote", "set-url", "origin", "https://example.invalid/synthetic.git")
			other.munin(0, "memory-access", "--limit", target+"=read-only")
			clone := c.room(chatID(3), dir)
			has(t, "限制期間", clone.munin(0, "memory-access", "--project", "none"), "目前授權：read-only")
			clone.say(time.Now(), "CLONETALK")
			clone.note("CLONENOTE")
			other.munin(0, "memory-access", "--limit", target+"=read-write", "--confirm")
			clone.munin(0, "project-update", "--new")
			c.room(chatID(4), dir).say(time.Now().Add(2*time.Second), "LATERTALK")
			c.forget()
			listed := other.munin(0, "memory-import")
			has(t, "匯入", listed, "LATERTALK")
			lacks(t, "匯入", listed, "CLONETALK", "CLONENOTE")
		})
	}
}

// 沒有登記的位置，不經過 Munin 的改變使它不再認得是受限的專案。曾由匯入或命令認定過時，限制期間的內容仍不匯入。
// 已知界線：改變以前沒有任何 Munin 命令看過的位置沒有依據，依當下的辨識處理。
func TestUnregisteredPlaceKeepsWhatMuninSaw(t *testing.T) {
	changes := map[string]func(t *testing.T, dir string){
		"沒有登記的複本刪除了 Git 紀錄": func(t *testing.T, dir string) {
			if err := os.RemoveAll(filepath.Join(dir, ".git")); err != nil {
				t.Fatal(err)
			}
		},
		"沒有另外登記的子目錄自成 Git 專案": func(t *testing.T, dir string) { git(t, dir, "init", "-q") },
	}
	for name, change := range changes {
		for _, seen := range []string{"匯入", "在那裡執行的命令", "由其他對話指定", "沒有"} {
			t.Run(name+"/"+seen, func(t *testing.T) {
				t.Parallel()
				c := newComputer(t)
				other := c.importer()
				room := c.room(chatID(1), filepath.Join(c.home, "projects", "room"))
				dir := filepath.Join(room.dir, "sub")
				if strings.Contains(name, "複本") {
					dir = filepath.Join(c.home, "projects", "clone")
					c.write(filepath.Join(room.dir, "README.md"), "# 合成專案\n")
					git(t, room.dir, "init", "-q")
					git(t, room.dir, "remote", "add", "origin", "https://example.invalid/synthetic.git")
					git(t, room.dir, "add", ".")
					git(t, room.dir, "-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid", "commit", "-q", "-m", "合成")
					git(t, room.dir, "clone", "-q", room.dir, dir)
					git(t, dir, "remote", "set-url", "origin", "https://example.invalid/synthetic.git")
				}
				target := "project:" + room.project("合成專案")
				sub := c.room(chatID(2), dir)
				other.munin(0, "memory-access", "--limit", target+"=read-only")
				sub.say(time.Now(), "SUBTALK")
				sub.note("SUBNOTE")
				switch seen {
				case "匯入":
					lacks(t, "改變以前", other.munin(0, "memory-import"), "SUBTALK", "SUBNOTE")
				case "在那裡執行的命令":
					has(t, "改變以前", sub.munin(0, "memory-access", "--project", "none"), "目前授權：read-only")
				case "由其他對話指定":
					has(t, "改變以前", other.munin(1, "project-update", "--dir", dir, "--summary", "合成"), "受限")
				}
				change(t, dir)
				check := func(when string) {
					t.Helper()
					listed := other.munin(0, "memory-import")
					if seen == "沒有" {
						has(t, when, listed, "SUBTALK")
					} else {
						lacks(t, when, listed, "SUBTALK", "SUBNOTE")
					}
				}
				check("仍受限時的匯入")
				other.munin(0, "memory-access", "--limit", target+"=read-write", "--confirm")
				check("放寬後的匯入")
				later := c.room(chatID(3), dir)
				later.say(time.Now().Add(2*time.Second), "LATERTALK")
				has(t, "放寬後的新對話", other.munin(0, "memory-import"), "LATERTALK")
				config := c.read(filepath.Join(c.home, ".munin", "config.json"))
				lacks(t, "設定只記路徑", config, "SUBTALK", chatID(2))
				if seen != "沒有" { // 之後再次限制原本的專案，與這個位置無關
					time.Sleep(time.Second) // 期間以秒分辨
					other.munin(0, "memory-access", "--limit", target+"=read-only")
					later.say(time.Now().Add(2*time.Second), "AGAINTALK")
					has(t, "再次限制", other.munin(0, "memory-import"), "LATERTALK")
				}
			})
		}
	}
}

// 直接寫入設定檔的限制沒有期間的紀錄，匯入同樣記下認定的位置。記下時重新排版設定檔，不當成設定已改變。
func TestLimitWrittenByHandKeepsItsPlaces(t *testing.T) {
	c := newComputer(t)
	other := c.importer()
	room := c.room(chatID(1), filepath.Join(c.home, "projects", "room"))
	target, sub := "project:"+room.project("合成專案"), c.room(chatID(2), filepath.Join(room.dir, "sub"))
	sub.say(time.Now(), "SUBTALK")
	c.room(chatID(3), other.dir).say(time.Now(), "PLAINTALK")
	c.config(func(config map[string]any) { config["access_limits"] = map[string]string{target: "read-only"} })
	for _, when := range []string{"認得時", "不再認得時"} {
		listed := other.munin(0, "memory-import")
		has(t, when, listed, "PLAINTALK")
		lacks(t, when, listed, "SUBTALK")
		git(t, sub.dir, "init", "-q")
	}
	other.munin(0, "memory-access", "--limit", target+"=read-write", "--confirm")
	lacks(t, "放寬之後", other.munin(0, "memory-import"), "SUBTALK")
}

// 對話經由指向隨拋目錄或受限專案的其他連結進入，曾由匯入認定過。連結之後移除或改指別處，期間仍適用。
func TestOtherLinksIntoALimitedPlace(t *testing.T) {
	for _, kind := range []string{"隨拋目錄", "專案"} {
		for _, after := range []string{"移除", "改指別處"} {
			t.Run(kind+"/"+after, func(t *testing.T) {
				t.Parallel()
				c, private := newComputer(t), newRemote(t)
				other := c.importer()
				open, closed := c.room(chatID(1), filepath.Join(c.home, "projects", "open")), c.room(chatID(9), filepath.Join(c.home, "closed"))
				alias := filepath.Join(c.home, "alias")
				c.must(os.Symlink(closed.dir, alias))
				limit, lift := []string{"--ephemeral-dir", closed.dir}, []string{"--remove-ephemeral-dir", closed.dir}
				if kind == "專案" {
					target := "project:" + closed.project("乙")
					limit, lift = []string{"--limit", target + "=isolated"}, []string{"--limit", target + "=read-write"}
				}
				other.munin(0, append([]string{"memory-access"}, limit...)...)
				open.say(time.Now(), "OPENTALK")
				open.jsonl(map[string]any{"type": "user", "cwd": alias, "sessionId": open.id, "timestamp": time.Now().UTC().Format(time.RFC3339Nano), "message": map[string]any{"role": "user", "content": "DURINGTALK"}})
				open.note("DURINGNOTE")
				marks := []string{"OPENTALK", "DURINGTALK", "DURINGNOTE"}
				lacks(t, "限制期間", other.munin(0, "memory-import"), marks...)
				other.munin(0, append([]string{"memory-access", "--confirm"}, lift...)...)
				c.must(os.Remove(alias))
				if after == "改指別處" {
					c.must(os.Symlink(c.room("", filepath.Join(c.home, "elsewhere")).dir, alias))
				}
				later := c.room(chatID(2), open.dir)
				later.say(time.Now().Add(2*time.Second), "LATERTALK")
				listed := other.munin(0, "memory-import")
				has(t, "放寬之後", listed, "LATERTALK")
				lacks(t, "放寬之後", listed, marks...)
				c.connect(private)
				c.sync()
				lacks(t, "遠端", objects(t, private), marks...)
			})
		}
	}
}

// 目錄暫時不存在時無法辨識，任何專案的限制都適用。這不是認定，目錄恢復之後依實際的專案處理。
func TestMissingPlaceIsNotRemembered(t *testing.T) {
	c := newComputer(t)
	other := c.importer()
	closed, plain := c.room(chatID(1), filepath.Join(c.home, "projects", "closed")), c.room(chatID(2), filepath.Join(c.home, "projects", "plain"))
	target := "project:" + closed.project("受限")
	plain.project("一般")
	other.munin(0, "memory-access", "--limit", target+"=read-only")
	plain.say(time.Now(), "PLAINTALK")
	c.must(os.Rename(plain.dir, plain.dir+"-away"))
	lacks(t, "目錄不存在", other.munin(0, "memory-import"), "PLAINTALK")
	c.must(os.Rename(plain.dir+"-away", plain.dir))
	has(t, "目錄恢復", other.munin(0, "memory-import"), "PLAINTALK")
}

// 期間只跟著受限的專案。位在它之內、另有自己 Git 與登記的專案不受影響。
func TestPeriodsSpareTheInnerProject(t *testing.T) {
	c := newComputer(t)
	other := c.importer()
	room := c.room(chatID(1), filepath.Join(c.home, "projects", "room"))
	inner := c.room(chatID(2), filepath.Join(room.dir, "inner"))
	target := "project:" + room.project("外層")
	git(t, inner.dir, "init", "-q")
	inner.munin(0, "project-update", "--new", "--summary", "內層")
	other.munin(0, "memory-access", "--limit", target+"=read-only")
	room.say(time.Now(), "ROOMTALK")
	inner.say(time.Now(), "INNERTALK")
	inner.note("INNERNOTE")
	other.munin(0, "memory-access", "--limit", target+"=read-write", "--confirm")
	room.munin(0, "project-update", "--new", "--seen", field(t, room.munin(0, "project-show"), "版本"))
	listed := other.munin(0, "memory-import")
	has(t, "匯入", listed, "INNERTALK", "INNERNOTE")
	lacks(t, "匯入", listed, "ROOMTALK")
}

// 帳號的識別由設定目錄的接入或來源的授權決定，改變之後期間仍適用於原本的位置。
func TestAccountPeriodsOutliveTheIdentity(t *testing.T) {
	disconnect := func(c *computer, folder string) { // 本人移除 Munin 區段
		c.write(filepath.Join(c.home, folder, "CLAUDE.md"), "# 合成\n")
	}
	source := func(c *computer, folder string, more ...string) []string {
		return append([]string{"memory-import-source", "--path", filepath.Join(c.home, folder, "projects"), "--confirm", "--allow", "claude-sessions"}, more...)
	}
	for name, change := range map[string]func(c *computer, room, other chatroom) string{
		"以另一個名稱重新接入": func(c *computer, room, other chatroom) string {
			disconnect(c, ".second")
			room.munin(0, "claude-install", "--connect", "renamed")
			return ".second"
		},
		"移除接入後指明另一個帳號": func(c *computer, room, other chatroom) string {
			disconnect(c, ".second")
			other.munin(0, source(c, ".second", "--source-account", "claude/another")...)
			return ".second"
		},
		"移除接入後首次授權時指明另一個帳號": func(c *computer, room, other chatroom) string {
			disconnect(c, ".second")
			other.munin(0, source(c, ".second", "--source-account", "claude/another")...)
			return ".second"
		},
		"名稱由另一個設定目錄接手": func(c *computer, room, other chatroom) string {
			disconnect(c, ".second")
			c.write(filepath.Join(c.home, ".third", "settings.json"), "{}\n")
			c.room(room.id, room.dir, "CLAUDE_CONFIG_DIR="+filepath.Join(c.home, ".third")).munin(0, "claude-install", "--connect", "second")
			other.munin(0, source(c, ".second", "--source-account", "claude/another")...)
			return ".second"
		},
		"帳號不明的來源補上帳號": func(c *computer, room, other chatroom) string {
			// 接入紀錄也不在，只剩來源的授權。限制期間它的帳號不明，因此同樣不能匯入。
			disconnect(c, ".second")
			config := filepath.Join(c.home, ".munin", "config.json")
			c.write(config, strings.Replace(c.read(config), `"claude/second"`+"\n", `"claude/unrelated"`+"\n", 1))
			other.munin(0, source(c, ".second", "--source-account", "claude/another")...)
			return ".second"
		},
		"改以另一種來源授權": func(c *computer, room, other chatroom) string {
			disconnect(c, ".second")
			other.munin(0, "memory-import-source", "--path", filepath.Join(c.home, ".second", "projects"), "--confirm", "--allow", "orca-claude", "--source-account", "claude/another")
			return ".second"
		},
		"撤回來源後以另一個帳號授權": func(c *computer, room, other chatroom) string {
			disconnect(c, ".second")
			other.munin(0, "memory-import-source", "--remove", regexp.MustCompile(`(\w+)  claude-sessions.*\.second`).FindStringSubmatch(other.munin(0, "memory-import-source"))[1])
			other.munin(0, source(c, ".second", "--source-account", "claude/another")...)
			return ".second"
		},
		"設定目錄搬移後以另一個名稱接入": func(c *computer, room, other chatroom) string {
			c.must(os.Rename(filepath.Join(c.home, ".second"), filepath.Join(c.home, ".third")))
			disconnect(c, ".third")
			c.room(room.id, room.dir, "CLAUDE_CONFIG_DIR="+filepath.Join(c.home, ".third")).munin(0, "claude-install", "--connect", "third")
			other.allow(".third")
			return ".third"
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newComputer(t)
			other := c.importer()
			c.write(filepath.Join(c.home, ".second", "settings.json"), "{}\n")
			room := c.room(chatID(1), other.dir, "CLAUDE_CONFIG_DIR="+filepath.Join(c.home, ".second"))
			room.munin(0, "claude-install", "--connect", "second")
			other.munin(0, "memory-access", "--limit", "account:claude/second=read-only")
			room.say(time.Now(), "ROOMTALK")
			room.note("ROOMNOTE")
			if !strings.Contains(name, "首次") && !strings.Contains(name, "接手") { // 這兩種情形原本沒有授權來源
				other.allow(".second")
			}
			plain := c.room(chatID(2), other.dir)
			plain.say(time.Now(), "PLAINTALK")
			other.munin(0, "memory-access", "--limit", "account:claude/second=read-write", "--confirm")
			folder := change(c, room, other)
			c.room(chatID(3), other.dir, "CLAUDE_CONFIG_DIR="+filepath.Join(c.home, folder)).say(time.Now().Add(2*time.Second), "LATERTALK")
			listed := other.munin(0, "memory-import")
			has(t, "匯入", listed, "PLAINTALK", "LATERTALK")
			lacks(t, "匯入", listed, "ROOMTALK", "ROOMNOTE")
		})
	}
}

// 沒有接入的設定目錄，帳號由使用者在授權來源時指明。
func TestNamedAccountPeriodsOutliveTheIdentity(t *testing.T) {
	for _, way := range []string{"之後以另一個名稱接入", "撤回後以另一個帳號授權"} {
		t.Run(way, func(t *testing.T) {
			t.Parallel()
			c := newComputer(t)
			other := c.importer()
			c.write(filepath.Join(c.home, ".second", "settings.json"), "{}\n")
			room := c.room(chatID(1), other.dir, "CLAUDE_CONFIG_DIR="+filepath.Join(c.home, ".second"))
			room.talk("2026-01-05", "EARLYTALK")
			allow := func(account string) {
				other.munin(0, "memory-import-source", "--path", filepath.Join(c.home, ".second", "projects"), "--confirm", "--allow", "claude-sessions", "--source-account", account)
			}
			allow("claude/second")
			other.munin(0, "memory-access", "--limit", "account:claude/second=read-only")
			room.say(time.Now(), "ROOMTALK")
			other.munin(0, "memory-access", "--limit", "account:claude/second=read-write", "--confirm")
			if strings.Contains(way, "接入") {
				room.munin(0, "claude-install", "--connect", "renamed")
			} else {
				other.munin(0, "memory-import-source", "--remove", regexp.MustCompile(`(\w+)  claude-sessions.*\.second`).FindStringSubmatch(other.munin(0, "memory-import-source"))[1])
				allow("claude/another")
			}
			c.room(chatID(2), other.dir, room.env...).say(time.Now().Add(2*time.Second), "LATERTALK")
			listed := other.munin(0, "memory-import")
			has(t, "匯入", listed, "EARLYTALK", "LATERTALK")
			lacks(t, "匯入", listed, "ROOMTALK")
		})
	}
}

// 尚未接入、也沒有指明帳號的來源，帳號不明，所有帳號的期間都適用。之後接入或補上帳號，期間仍適用，之後的內容照常匯入。
func TestUnnamedAccountPeriodsOutliveTheIdentity(t *testing.T) {
	for _, lifted := range []bool{true, false} {
		for _, way := range []string{"首次接入", "補上帳號"} {
			t.Run(map[bool]string{true: "已放寬", false: "仍受限"}[lifted]+"/"+way, func(t *testing.T) {
				t.Parallel()
				c := newComputer(t)
				other := c.importer()
				c.write(filepath.Join(c.home, ".second", "settings.json"), "{}\n")
				room := c.room(chatID(1), other.dir, "CLAUDE_CONFIG_DIR="+filepath.Join(c.home, ".second"))
				room.say(time.Now(), "ROOMTALK")
				other.allow(".second")
				other.munin(0, "memory-access", "--limit", "account:claude/limited=isolated")
				room.say(time.Now(), "ROOMTALK 二")
				room.note("ROOMNOTE")
				lacks(t, "限制期間", other.munin(0, "memory-import"), "ROOM")
				if lifted {
					other.munin(0, "memory-access", "--limit", "account:claude/limited=read-write", "--confirm")
					lacks(t, "放寬之後", other.munin(0, "memory-import"), "ROOMTALK 二", "ROOMNOTE")
					time.Sleep(1100 * time.Millisecond) // 期間以秒分辨
					c.room(chatID(3), other.dir, room.env...).say(time.Now(), "BETWEENTALK")
					time.Sleep(1100 * time.Millisecond)
				}
				if way == "首次接入" {
					room.munin(0, "claude-install", "--connect", "another")
				} else {
					for _, format := range []string{"claude-sessions", "claude-memory"} {
						other.munin(0, "memory-import-source", "--path", filepath.Join(c.home, ".second", "projects"), "--confirm", "--allow", format, "--source-account", "claude/another")
					}
				}
				later := c.room(chatID(2), other.dir, room.env...)
				later.say(time.Now().Add(2*time.Second), "LATERTALK")
				later.note("LATERNOTE")
				listed := other.munin(0, "memory-import")
				has(t, "識別改變之後", listed, "LATERTALK", "LATERNOTE")
				if lifted { // 放寬以後、改變以前的內容不在期間內
					has(t, "識別改變之後", listed, "BETWEENTALK")
				}
				lacks(t, "識別改變之後", listed, "ROOMTALK 二", "ROOMNOTE")
			})
		}
	}
}

// 撤回來源不是確認帳號。撤回之後仍受限時產生的內容，等到確認了帳號再授權，同樣不匯入。
func TestWithdrawingDoesNotNameTheAccount(t *testing.T) {
	for _, way := range []string{"首次接入", "補上帳號", "重新授權之後才接入"} {
		t.Run(way, func(t *testing.T) {
			t.Parallel()
			c, private := newComputer(t), newRemote(t)
			other := c.importer()
			c.write(filepath.Join(c.home, ".second", "settings.json"), "{}\n")
			room := c.room(chatID(1), other.dir, "CLAUDE_CONFIG_DIR="+filepath.Join(c.home, ".second"))
			if err := os.MkdirAll(filepath.Join(c.home, ".second", "projects"), 0o700); err != nil {
				t.Fatal(err)
			}
			other.allow(".second")
			other.munin(0, "memory-access", "--limit", "account:claude/limited=isolated")
			room.say(time.Now(), "ROOMTALK") // 限制生效之後才說，之前的內容本來就不屬於這段期間
			for _, m := range regexp.MustCompile(`(\w+)  claude-(?:sessions|memory).*\.second`).FindAllStringSubmatch(other.munin(0, "memory-import-source"), -1) {
				other.munin(0, "memory-import-source", "--remove", m[1])
			}
			time.Sleep(1100 * time.Millisecond) // 期間以秒分辨
			gap := c.room(chatID(2), other.dir, room.env...)
			has(t, "撤回之後", gap.munin(0, "memory-access"), "isolated")
			gap.say(time.Now(), "GAPTALK")
			gap.note("GAPNOTE")
			time.Sleep(1100 * time.Millisecond)
			switch way {
			case "首次接入":
				room.munin(0, "claude-install", "--connect", "another")
				other.allow(".second")
			case "重新授權之後才接入":
				other.allow(".second")
				room.munin(0, "claude-install", "--connect", "another")
			default:
				for _, format := range []string{"claude-sessions", "claude-memory"} {
					other.munin(0, "memory-import-source", "--path", filepath.Join(c.home, ".second", "projects"), "--confirm", "--allow", format, "--source-account", "claude/another")
				}
			}
			time.Sleep(2100 * time.Millisecond)
			c.room(chatID(4), other.dir, room.env...).say(time.Now(), "NAMEDTALK") // 撤回記為整段，之後確認帳號也不縮短
			lacks(t, "仍受限時", other.munin(0, "memory-import"), "ROOMTALK", "GAP", "NAMEDTALK")
			other.munin(0, "memory-access", "--limit", "account:claude/limited=read-write", "--confirm")
			later := c.room(chatID(3), other.dir, room.env...)
			later.say(time.Now().Add(2*time.Second), "LATERTALK")
			listed := other.munin(0, "memory-import")
			has(t, "解除之後", listed, "LATERTALK")
			lacks(t, "解除之後", listed, "ROOMTALK", "GAP", "NAMEDTALK")
			c.connect(private)
			c.sync()
			lacks(t, "遠端", objects(t, private), "GAP", indexOf(t, gap.id))
		})
	}
}

// 帳號確認之後的內容不屬於受限的帳號，那個帳號解除限制以後仍可匯入並保存。
func TestNamedContentStaysAfterTheLimitEnds(t *testing.T) {
	c := newComputer(t)
	other := c.importer()
	c.write(filepath.Join(c.home, ".second", "settings.json"), "{}\n")
	room := c.room(chatID(1), other.dir, "CLAUDE_CONFIG_DIR="+filepath.Join(c.home, ".second"))
	room.say(time.Now(), "ROOMTALK")
	other.allow(".second")
	other.munin(0, "memory-access", "--limit", "account:claude/limited=isolated")
	room.say(time.Now(), "ROOMTALK 二")
	room.note("ROOMNOTE")
	room.munin(0, "claude-install", "--connect", "another")
	time.Sleep(2100 * time.Millisecond) // 期間以秒分辨
	named := c.room(chatID(2), other.dir, room.env...)
	named.say(time.Now(), "NAMEDTALK")
	named.note("NAMEDNOTE")
	listed := other.munin(0, "memory-import")
	has(t, "仍受限時", listed, "NAMEDTALK", "NAMEDNOTE")
	time.Sleep(2100 * time.Millisecond)
	other.munin(0, "memory-access", "--limit", "account:claude/limited=read-write", "--confirm")
	listed = other.munin(0, "memory-import")
	has(t, "解除之後", listed, "NAMEDTALK", "NAMEDNOTE")
	lacks(t, "解除之後", listed, "ROOMTALK 二", "ROOMNOTE")
	saved := other.munin(0, "memory-import-apply", "--item", itemOf(t, listed, "NAMEDNOTE"), "--kind", "decision", "--scope", "global", "--title", "合成筆記", "--body", "NAMEDNOTE")
	has(t, "保存", other.munin(0, "memory-search", "NAMEDNOTE"), "合成筆記")
	lacks(t, "保存", saved, "受限")
}

// itemOf 是匯入結果中含 word 的那一項的代號。
func itemOf(t *testing.T, listed, word string) string {
	t.Helper()
	ref := ""
	for line := range strings.Lines(listed) {
		if m := regexp.MustCompile(`claude-(?:chat|memory):\S+@\S+`).FindString(line); m != "" {
			ref = m
		}
		if strings.Contains(line, word) {
			return ref
		}
	}
	t.Fatalf("沒有列出 %s：\n%s", word, listed)
	return ""
}

// 還沒有以命令解除的期間不因連結移動或直接編輯設定檔而結束，--list 也仍列為受限。
func TestOpenPeriodsEndOnlyByCommand(t *testing.T) {
	for _, after := range []string{"移除", "改指別處"} {
		t.Run("隨拋目錄的連結"+after, func(t *testing.T) {
			t.Parallel()
			c, private := newComputer(t), newRemote(t)
			other := c.importer()
			scratch, alias := filepath.Join(c.home, "scratch"), filepath.Join(c.home, "alias")
			room := c.room(chatID(1), scratch)
			c.must(os.Symlink(scratch, alias))
			other.munin(0, "memory-access", "--ephemeral-dir", alias)
			room.say(time.Now(), "ROOMTALK") // 沒有任何 Munin 命令看過這裡
			room.note("ROOMNOTE")
			c.room(chatID(2), other.dir).say(time.Now(), "PLAINTALK")
			c.must(os.Remove(alias))
			if after == "改指別處" {
				c.must(os.Symlink(c.room("", filepath.Join(c.home, "elsewhere")).dir, alias))
			}
			listed := other.munin(0, "memory-import")
			has(t, "匯入", listed, "PLAINTALK")
			lacks(t, "匯入", listed, "ROOM")
			has(t, "列出期間", other.munin(0, "memory-access", "--list"), "隨拋工作目錄 "+scratch+"：")
			c.connect(private)
			c.sync()
			lacks(t, "遠端", objects(t, private), "ROOM", indexOf(t, room.id))
		})
	}
	for _, kind := range []string{"專案", "帳號", "AI", "隨拋目錄"} {
		t.Run("直接移除"+kind+"的限制", func(t *testing.T) {
			t.Parallel()
			c := newComputer(t)
			other := c.importer()
			room := c.room(chatID(1), filepath.Join(c.home, "projects", "room"))
			target := "project:" + room.project("合成專案")
			limit := map[string][]string{"專案": {"--limit", target + "=isolated"}, "帳號": {"--limit", "account:claude/limited=isolated"},
				"AI": {"--limit", "ai:claude=isolated"}, "隨拋目錄": {"--ephemeral-dir", room.dir}}[kind]
			if kind == "帳號" { // 沒有接入的設定目錄，帳號不明
				c.write(filepath.Join(c.home, ".second", "settings.json"), "{}\n")
				room = c.room(room.id, room.dir, "CLAUDE_CONFIG_DIR="+filepath.Join(c.home, ".second"))
				room.say(time.Now().Add(-time.Hour), "BEFORETALK")
				other.allow(".second")
			}
			other.munin(0, append([]string{"memory-access"}, limit...)...)
			room.say(time.Now(), "ROOMTALK")
			room.note("ROOMNOTE")
			c.config(func(config map[string]any) {
				delete(config, "access_limits")
				delete(config, "ephemeral_dirs")
			})
			idle := c.room("", other.dir) // 不在平台的對話中，才不受 AI 的限制
			lacks(t, "匯入", idle.munin(0, "memory-import"), "ROOM")
		})
	}
}

// 核對過來源位置的命令都記下認定的位置，因授權而拒絕時也相同。之後設定與連結都移除，限制期間的內容仍不匯入。
func TestEveryLookupRemembersTheSource(t *testing.T) {
	for _, way := range []string{"保存", "略過", "排除", "讀取原文", "調整範圍", "保存原生記憶", "唯讀時讀取原文"} {
		t.Run(way, func(t *testing.T) {
			t.Parallel()
			c, private := newComputer(t), newRemote(t)
			other := c.importer()
			open, closed := c.room(chatID(1), filepath.Join(c.home, "projects", "open")), c.room(chatID(9), filepath.Join(c.home, "closed"))
			open.project("甲")
			alias := filepath.Join(c.home, "alias")
			c.must(os.Symlink(closed.dir, alias))
			crossed := func(r chatroom, words string) { // 同一個對話，工作目錄經由連結換到隨拋目錄
				r.jsonl(map[string]any{"type": "user", "cwd": alias, "sessionId": r.id, "timestamp": time.Now().UTC().Format(time.RFC3339Nano), "message": map[string]any{"role": "user", "content": words}})
			}
			open.say(time.Now(), "BEFORETALK")
			if way == "排除" {
				crossed(open, "BEFORETALK") // 排除不讀取來源，只依紀錄中的位置核對
			}
			open.note("BEFORENOTE")
			listed := other.munin(0, "memory-import")
			chat, note := itemOf(t, listed, "BEFORETALK"), itemOf(t, listed, "BEFORENOTE")
			id, _, _ := strings.Cut(chat, "@")
			level, code, said := "isolated", 1, "受限"
			if way == "唯讀時讀取原文" {
				level, code, said = "read-only", 0, "DURINGTALK"
			}
			other.munin(0, "memory-access", "--ephemeral", level, "--ephemeral-dir", closed.dir)
			crossed(open, "DURINGTALK")
			c.forget()
			save := []string{"--kind", "decision", "--scope", "global", "--title", "合成", "--body", "合成"}
			args := map[string][]string{"保存": append([]string{"memory-import-apply", "--item", chat}, save...), "略過": {"memory-import-apply", "--item", chat, "--skip"},
				"排除": {"memory-import-apply", "--item", id, "--exclude"}, "讀取原文": {"memory-history", id}, "唯讀時讀取原文": {"memory-history", id},
				"調整範圍": {"memory-import-apply", "--item", id, "--scope", "global", "--confirm"}, "保存原生記憶": append([]string{"memory-import-apply", "--item", note}, save...)}[way]
			has(t, "命令", other.munin(code, args...), said)
			has(t, "記下位置", c.read(filepath.Join(c.home, ".munin", "config.json")), "limited_places", alias)
			open.note("DURINGNOTE")
			other.munin(0, "memory-access", "--remove-ephemeral-dir", closed.dir, "--confirm")
			c.must(os.Remove(alias))
			later := c.room(chatID(2), open.dir)
			later.say(time.Now().Add(2*time.Second), "LATERTALK")
			listed = other.munin(0, "memory-import")
			has(t, "移除之後", listed, "LATERTALK")
			lacks(t, "移除之後", listed, "DURING")
			c.connect(private)
			c.sync()
			lacks(t, "遠端", objects(t, private), "DURING")
		})
	}
}

// busy 在 run 執行期間短暫持有設定的鎖，與另一個 Munin 程序正在改寫設定時相同。
func (c *computer) busy(run func()) {
	c.t.Helper()
	unlock, err := memory.Lock(filepath.Join(c.home, ".munin", "config.json.lock"))
	c.must(err)
	freed := make(chan struct{})
	time.AfterFunc(250*time.Millisecond, func() { unlock(); close(freed) })
	run()
	<-freed
}

// 認定位置的當下另一個程序短暫持有設定的鎖，仍須記下：歸屬的依據之後改變，就不會再有命令認得它。
func TestPlacesAreKeptWhileSettingsAreBusy(t *testing.T) {
	config := func(c *computer) string { return c.read(filepath.Join(c.home, ".munin", "config.json")) }
	t.Run("工作目錄", func(t *testing.T) {
		t.Parallel()
		c, private := newComputer(t), newRemote(t)
		other := c.importer()
		closed := c.room(chatID(1), filepath.Join(c.home, "projects", "closed"))
		target := "project:" + closed.project("乙")
		sub := c.room(chatID(2), filepath.Join(closed.dir, "sub"))
		other.munin(0, "memory-access", "--limit", target+"=read-only")
		sub.say(time.Now(), "SUBTALK")
		c.busy(func() { has(t, "鎖被占用時", sub.munin(0, "memory-access", "--project", "none"), "read-only") })
		has(t, "記下位置", config(c), "limited_places", sub.dir)
		sub.run(0, "git", "init", "-q")
		c.room(chatID(3), other.dir).say(time.Now(), "PLAINTALK")
		listed := other.munin(0, "memory-import")
		has(t, "仍受限時", listed, "PLAINTALK")
		lacks(t, "仍受限時", listed, "SUBTALK")
		c.connect(private)
		c.sync()
		lacks(t, "遠端", objects(t, private), indexOf(t, sub.id))
	})
	for _, way := range []string{"略過", "讀取原文", "調整範圍"} {
		t.Run(way, func(t *testing.T) {
			t.Parallel()
			c, private := newComputer(t), newRemote(t)
			other := c.importer()
			open, closed := c.room(chatID(1), filepath.Join(c.home, "projects", "open")), c.room(chatID(9), filepath.Join(c.home, "closed"))
			open.project("甲")
			alias := filepath.Join(c.home, "alias")
			c.must(os.Symlink(closed.dir, alias))
			open.say(time.Now(), "BEFORETALK")
			chat := itemOf(t, other.munin(0, "memory-import"), "BEFORETALK")
			id, _, _ := strings.Cut(chat, "@")
			other.munin(0, "memory-access", "--ephemeral", "isolated", "--ephemeral-dir", closed.dir)
			open.jsonl(map[string]any{"type": "user", "cwd": alias, "sessionId": open.id, "timestamp": time.Now().UTC().Format(time.RFC3339Nano), "message": map[string]any{"role": "user", "content": "DURINGTALK"}})
			args := map[string][]string{"略過": {"memory-import-apply", "--item", chat, "--skip"}, "讀取原文": {"memory-history", id},
				"調整範圍": {"memory-import-apply", "--item", id, "--scope", "global", "--confirm"}}[way]
			c.busy(func() { has(t, "鎖被占用時", other.munin(1, args...), "受限") })
			has(t, "記下位置", config(c), "limited_places", alias)
			open.note("DURINGNOTE")
			other.munin(0, "memory-access", "--remove-ephemeral-dir", closed.dir, "--confirm")
			c.must(os.Remove(alias))
			c.room(chatID(2), open.dir).say(time.Now().Add(2*time.Second), "LATERTALK")
			listed := other.munin(0, "memory-import")
			has(t, "移除之後", listed, "LATERTALK")
			lacks(t, "移除之後", listed, "DURING")
			c.connect(private)
			c.sync()
			lacks(t, "遠端", objects(t, private), "DURING")
		})
	}
}

// 位置記不下來時，不論是工作目錄或來源，也不論原因是鎖被占用或設定不能寫入，讀取來源的命令都停止並說明，其他命令照常執行並說明。
// 在依據消失以前重試成功，內容就不匯入。
func TestReadsStopWhenPlacesCannotBeKept(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("這裡無法以權限讓設定不能寫入")
	}
	for _, place := range []string{"工作目錄", "來源"} {
		for reason, x := range map[string]struct {
			code int
			said string
		}{"設定正常": {0, ""}, "設定目錄不可寫": {1, "permission denied"}, "鎖持續占用": {1, "另一個 Munin 程序正在使用"}} {
			t.Run(place+"/"+reason, func(t *testing.T) {
				t.Parallel()
				c, private := newComputer(t), newRemote(t)
				other := c.importer()
				closed := c.room(chatID(1), filepath.Join(c.home, "projects", "closed"))
				target := "project:" + closed.project("乙")
				open := c.room(chatID(3), other.dir)
				open.say(time.Now(), "OPENTALK")
				sub := c.room(chatID(2), filepath.Join(closed.dir, "sub"))
				from, id, words := sub, indexOf(t, open.id), "OPENTALK" // 來源不受限，只有工作目錄需要記下
				if place == "來源" {
					from, id, words = other, indexOf(t, sub.id), "SUBTALK"
				}
				other.munin(0, "memory-access", "--limit", target+"=read-only")
				sub.say(time.Now(), "SUBTALK")

				config := filepath.Join(c.home, ".munin", "config.json")
				restore := func() {}
				switch reason {
				case "設定目錄不可寫":
					c.must(os.Chmod(filepath.Dir(config), 0o500))
					restore = func() { c.must(os.Chmod(filepath.Dir(config), 0o700)) }
				case "鎖持續占用":
					unlock, err := memory.Lock(config + ".lock")
					c.must(err)
					restore = unlock
				}
				defer func() { restore() }()
				out := from.munin(x.code, "memory-history", id)
				if x.code == 0 {
					has(t, "讀取原文", out, words)
				} else {
					has(t, "讀取原文", out, x.said)
					lacks(t, "讀取原文", out, words)
					has(t, "其他命令", sub.munin(0, "memory-access"), "read-only", "無法記下這個工作目錄")
					lacks(t, "設定", c.read(config), "limited_places")
				}
				restore()
				restore = func() {}
				if x.code != 0 {
					has(t, "重試", from.munin(0, "memory-history", id), words)
				}
				has(t, "設定", c.read(config), "limited_places", sub.dir)
				sub.run(0, "git", "init", "-q")
				lacks(t, "匯入", other.munin(0, "memory-import"), "SUBTALK")
				c.connect(private)
				c.sync()
				lacks(t, "遠端", objects(t, private), indexOf(t, sub.id))
			})
		}
	}
}

// 已接入的帳號重新執行接入，其他帳號的期間不因此適用於它。
func TestReconnectingKeepsTheAccountApart(t *testing.T) {
	c := newComputer(t)
	other := c.importer()
	c.write(filepath.Join(c.home, ".second", "settings.json"), "{}\n")
	room := c.room(chatID(1), other.dir, "CLAUDE_CONFIG_DIR="+filepath.Join(c.home, ".second"))
	room.munin(0, "claude-install", "--connect", "second")
	other.munin(0, "memory-access", "--limit", "account:claude/limited=isolated")
	room.say(time.Now(), "ROOMTALK")
	other.allow(".second")
	other.munin(0, "memory-access", "--limit", "account:claude/limited=read-write", "--confirm")
	room.munin(0, "claude-install", "--connect", "second")
	has(t, "重新接入之後", other.munin(0, "memory-import"), "ROOMTALK")
}

// 隨拋目錄與它的連結移出設定之後，從未執行 munin 的對話與原生記憶仍不匯入。
func TestEphemeralDirKeepsItsPeriod(t *testing.T) {
	c := newComputer(t)
	other := c.importer()
	scratch, alias := filepath.Join(c.home, "scratch"), filepath.Join(c.home, "alias")
	early := c.room(chatID(1), filepath.Join(scratch, "sub"))
	early.talk("2026-01-05", "EARLYTALK") // 指定為隨拋目錄以前
	c.must(os.Symlink(scratch, alias))
	other.munin(0, "memory-access", "--ephemeral-dir", alias)
	silent := c.room(chatID(2), filepath.Join(scratch, "sub"))
	silent.say(time.Now(), "SILENTTALK")
	silent.note("SILENTNOTE")
	moved := c.room(chatID(3), filepath.Join(scratch, "moved"))
	moved.say(time.Now(), "MOVEDTALK")
	lacks(t, "設定中", other.munin(0, "memory-import"), "EARLYTALK", "SILENT", "MOVEDTALK")

	const kept = "限制期間的對話與原生記憶，放寬後仍不會匯入"
	has(t, "移除的確認", other.munin(3, "memory-access", "--remove-ephemeral-dir", alias), kept)
	has(t, "移除", other.munin(0, "memory-access", "--remove-ephemeral-dir", alias, "--confirm"), "在放寬之後也不會匯入")
	has(t, "列出期間", other.munin(0, "memory-access", "--list"), "隨拋工作目錄 "+alias+"：", "隨拋工作目錄 "+scratch+"：")
	c.must(os.Remove(alias)) // 之後連結不在，而且其中一個目錄搬走、在原處留下連結
	c.must(os.Rename(moved.dir, filepath.Join(c.home, "elsewhere")))
	c.must(os.Symlink(filepath.Join(c.home, "elsewhere"), moved.dir))
	later := c.room(chatID(4), silent.dir)
	later.say(time.Now().Add(2*time.Second), "LATERTALK")
	later.note("LATERNOTE")
	c.forget()
	listed := other.munin(0, "memory-import")
	has(t, "移除之後", listed, "EARLYTALK", "LATERTALK", "LATERNOTE")
	lacks(t, "移除之後", listed, "SILENT", "MOVEDTALK")
	silent.munin(0, "memory-search", "合成") // 對話之後才執行 munin，也不因此可以匯入
	lacks(t, "之後執行 munin", other.munin(0, "memory-import"), "SILENT")
}

// 隨拋聊天的等級放寬以前的訊息，不因對話之後才首次執行 munin 而匯入。
func TestEphemeralLevelKeepsItsPeriod(t *testing.T) {
	c := newComputer(t)
	other := c.importer()
	room := c.room(chatID(1), other.dir, "MUNIN_EPHEMERAL=1")
	room.say(time.Now(), "ROOMTALK")
	has(t, "放寬的確認", other.munin(3, "memory-access", "--ephemeral", "read-write"), "放寬後仍不會匯入")
	other.munin(0, "memory-access", "--ephemeral", "read-write", "--confirm")
	has(t, "列出期間", other.munin(0, "memory-access", "--list"), "隨拋聊天：開始時間不明 至 ")
	room.munin(0, "memory-search", "合成")
	room.say(time.Now().Add(2*time.Second), "LATERTALK")
	listed := other.munin(0, "memory-import")
	has(t, "匯入", listed, "LATERTALK")
	if strings.Contains(listed, "ROOMTALK") {
		t.Errorf("放寬以前的訊息不應匯入：\n%s", listed)
	}
}

// 其他匯入途徑：指定文件、匯出檔、撤回後重新授權、分支出的對話與沒有完整讀取的對話。
func TestOtherWaysInKeepThePeriod(t *testing.T) {
	broken := indexOf(t, chatID(5))
	c, private := newComputer(t), newRemote(t)
	other := c.importer()
	room := c.room(chatID(1), filepath.Join(c.home, "projects", "room"))
	target := "project:" + room.project("合成專案")
	scratch := filepath.Join(c.home, "scratch")
	document := func(dir, words string) string {
		path := filepath.Join(dir, words+".md")
		c.write(path, "- "+words+"\n")
		return path
	}
	export := filepath.Join(c.home, "export", "conversations.json")
	exported := func(name string, texts map[string]time.Time) {
		var messages []map[string]any
		for text, at := range texts {
			messages = append(messages, map[string]any{"sender": "human", "text": text, "created_at": at.UTC().Format(time.RFC3339Nano)})
		}
		data, err := json.Marshal([]any{map[string]any{"uuid": chatID(50), "name": name, "chat_messages": messages}})
		c.must(err)
		c.write(export, string(data))
	}
	limits := []string{"memory-access", "--limit", target + "=read-only", "--limit", "account:claude/web=read-only", "--ephemeral-dir", scratch}
	other.munin(0, limits...)

	// 限制期間寫下的內容。
	room.say(time.Now(), "FORKEDTALK")
	paths := []string{document(room.dir, "ROOMDOC"), document(scratch, "SCRATCHDOC"), document(other.dir, "PLAINDOC")}
	unread := c.room(chatID(5), room.dir)
	unread.say(time.Now(), "BROKENTALK")
	c.write(filepath.Join(unread.platform(), unread.id+".jsonl"), c.read(filepath.Join(unread.platform(), unread.id+".jsonl"))+"不是 JSON\n")
	during := time.Now()
	exported("EXPORTTITLE", map[string]time.Time{"EXPORTTALK": during})

	other.munin(0, "memory-access", "--confirm", "--limit", target+"=read-write", "--limit", "account:claude/web=read-write", "--remove-ephemeral-dir", scratch)
	fork := c.room(chatID(6), room.dir) // 平台分支對話時帶著先前的訊息與時間
	fork.say(during, "FORKEDTALK")
	fork.say(time.Now().Add(2*time.Second), "FORKLATER")
	exported("EXPORTTITLE", map[string]time.Time{"EXPORTTALK": during, "EXPORTLATER": time.Now().Add(2 * time.Second)})
	for _, path := range paths {
		other.munin(0, "memory-import-source", "--allow", "document", "--path", path, "--confirm")
	}
	other.munin(0, "memory-import-source", "--allow", "claude-export", "--path", export, "--source-account", "claude/web", "--confirm")
	for _, id := range regexp.MustCompile(`(?m)^  (\w+)  claude-(?:sessions|memory)`).FindAllStringSubmatch(other.munin(0, "memory-import-source"), -1) {
		other.munin(0, "memory-import-source", "--remove", id[1])
	}
	other.allow(".claude")

	listed := other.munin(0, "memory-import")
	has(t, "匯入", listed, "PLAINDOC", "FORKLATER", "EXPORTLATER")
	c.connect(private)
	c.enable()
	c.wake()
	marks := []string{"FORKEDTALK", "ROOMDOC", "SCRATCHDOC", "BROKENTALK", "EXPORTTALK", "EXPORTTITLE", broken}
	lacks(t, "匯入", listed, marks...)
	kept := c.everywhere()
	for name := range kept {
		if strings.HasPrefix(name, "export") || strings.HasPrefix(name, "scratch") {
			delete(kept, name) // 來源本身
		}
	}
	// 授權過的文件會在設定中留下位置，檔名也含標記。
	delete(kept, filepath.Join(".munin", "config.json"))
	lacksAll(t, "這台電腦", kept, marks...)
	lacks(t, "遠端", objects(t, private), marks...)
}
