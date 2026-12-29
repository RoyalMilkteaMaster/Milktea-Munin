package privacy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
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
	later.say(time.Now().Add(2*time.Second), "LATERTALK")
	later.jsonl(map[string]any{"type": "custom-title", "customTitle": "LATERTITLE", "sessionId": later.id})
	carried := c.room(chatID(4), room.dir) // 摘要寫在第一則訊息以前，描述的是先前的對話
	carried.jsonl(map[string]any{"type": "summary", "summary": "CARRIEDTITLE", "leafUuid": "synthetic"})
	carried.say(time.Now().Add(2*time.Second), "CARRIEDTALK")

	listed := other.munin(0, "memory-import")
	has(t, "匯入", listed, "BEFORETALK", "UNTOUCHEDTITLE", "LATERTITLE", "CARRIEDTALK")
	lacks(t, "匯入", listed, "LIMITEDTITLE", "CARRIEDTITLE")
	has(t, "搜尋", room.munin(0, "memory-search", "--deep", "BEFORETALK"), "BEFORETALK") // 主題改取自已授權的訊息
	has(t, "搜尋", room.munin(0, "memory-search", "--deep", "LATERTITLE"), "LATERTITLE")
	lacksAll(t, "這台電腦", files(t, filepath.Join(c.home, ".munin"), "app"), "LIMITEDTITLE", "CARRIEDTITLE")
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
	listed := other.munin(0, "memory-import")
	has(t, "匯入", listed, "LATERTALK")
	lacks(t, "匯入", listed, "TREETALK", "ROOMTALK")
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
			listed := other.munin(0, "memory-import")
			has(t, "匯入", listed, "LATERTALK")
			lacks(t, "匯入", listed, "CLONETALK", "CLONENOTE")
		})
	}
}

// 已知界線：不經過 Munin 的改變使一個沒有登記的位置不再認得是那個專案時，期間與目前的限制同時不再適用。
func TestUnregisteredPlaceFollowsTodaysRecognition(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, dir string){
		"沒有登記的複本刪除了 Git 紀錄": func(t *testing.T, dir string) {
			if err := os.RemoveAll(filepath.Join(dir, ".git")); err != nil {
				t.Fatal(err)
			}
		},
		"沒有另外登記的子目錄自成 Git 專案": func(t *testing.T, dir string) { git(t, dir, "init", "-q") },
	} {
		t.Run(name, func(t *testing.T) {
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
			has(t, "改變以前", sub.munin(0, "memory-access", "--project", "none"), "目前授權：read-only")
			lacks(t, "改變以前", other.munin(0, "memory-import"), "SUBTALK")
			change(t, dir)
			has(t, "改變以後", sub.munin(0, "memory-access", "--project", "none"), "目前授權：read-write")
			has(t, "仍受限時的匯入", other.munin(0, "memory-import"), "SUBTALK")
			other.munin(0, "memory-access", "--limit", target+"=read-write", "--confirm")
			has(t, "放寬後的匯入", other.munin(0, "memory-import"), "SUBTALK")
		})
	}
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
