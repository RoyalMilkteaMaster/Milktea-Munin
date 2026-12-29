package privacy

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

func chatID(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }

// everywhere 是這台電腦上 Munin 保存的每一個檔案、Git 的全部物件、交給 AI 的指示與 AI 讀到的內容。
// 平台自己保存的對話與原生記憶不由 Munin 管理，不在其中。
func (c *computer) everywhere() map[string]string {
	c.t.Helper()
	found := files(c.t, c.home, ".munin/app", ".claude/projects", ".second/projects", "projects", "agents-memory/.git")
	for name, text := range files(c.t, c.state) {
		found["排程與 AI 的 "+name] = text
	}
	found["本機 Git"] = objects(c.t, c.library())
	return found
}

// asks 執行一個聊天室可用的全部查詢，回傳每個命令的輸出。
func (r chatroom) asks(chats []string, words ...string) map[string]string {
	r.t.Helper()
	said := map[string]string{}
	ask := func(args ...string) { said[strings.Join(args, " ")] = r.munin(anyCode, args...) }
	for _, name := range []string{"claude-session-start", "memory-read", "memory-pending", "memory-restore", "memory-import",
		"project-show", "notices", "keeper-status", "memory-sync"} {
		ask(name)
	}
	ask("memory-import", "--hidden")
	for _, word := range words {
		ask("memory-check", word)
		ask("memory-search", "--deep", "--budget", "100000", word)
	}
	for _, id := range chats {
		ask("memory-history", id)
	}
	return said
}

func lacksAll(t *testing.T, at string, texts map[string]string, parts ...string) {
	t.Helper()
	for where, text := range texts {
		lacks(t, at+"的 "+where, text, parts...)
	}
}

// field 取出輸出中「標籤：值」或「標籤 值」的值。
func field(t *testing.T, text, label string) string {
	t.Helper()
	m := regexp.MustCompile(label + `[： ]([^\s；）]+)`).FindStringSubmatch(text)
	if m == nil {
		t.Fatalf("沒有 %s：\n%s", label, text)
	}
	return m[1]
}

// conflicting 是一筆規則的原文。標題與範圍相同而內容不同時，Keeper 會交給 AI 判斷。
func conflicting(n int, scope, body string) string {
	return fmt.Sprintf("## 互相矛盾的規則\n<!-- munin {\"id\":\"m-%016x\",\"kind\":\"rule\",\"scope\":[%q],\"sources\":[\"user:2026-01-05\"],\"status\":\"active\"} -->\n%s\n\n", n, scope, body)
}

// undecided 是一組與受限對象無關、待 AI 判斷的規則，每個 n 是新的一組。
func undecided(n int, scope string) string {
	return conflicting(n, scope, fmt.Sprintf("一般規則 %d 一", n)) + conflicting(n+1, scope, fmt.Sprintf("一般規則 %d 二", n))
}

// save 保存一筆使用者要求記住的內容，回傳條目識別。
func (r chatroom) save(kind, title, body string, more ...string) string {
	r.t.Helper()
	return field(r.t, r.munin(0, append([]string{"memory-write", "--basis", "requested", "--kind", kind, "--scope", "global", "--title", title, "--body", body}, more...)...), "識別")
}

// correct 以目前的版本更正一筆內容。
func (r chatroom) correct(id, old, body string) string {
	r.t.Helper()
	return r.munin(0, "memory-write", "--basis", "requested", "--id", id, "--seen", field(r.t, r.munin(0, "memory-search", old), "版本"), "--body", body)
}

// allow 授權匯入平台保存的對話與原生記憶。
func (r chatroom) allow(config string) {
	r.t.Helper()
	for _, kind := range []string{"claude-sessions", "claude-memory"} {
		r.munin(0, "memory-import-source", "--allow", kind, "--path", filepath.Join(r.home, config, "projects"), "--confirm")
	}
}

var historyID = regexp.MustCompile(`claude-chat:[0-9a-f]{16}`)

// indexOf 以另一台電腦取得一個對話的項目識別，它在各設備相同。受限的對話不會有索引，因此無法由那台電腦得知。
func indexOf(t *testing.T, chat string) string {
	t.Helper()
	c := newComputer(t)
	c.room(chat, filepath.Join(c.home, "projects", "any")).talk("2026-01-05", "合成")
	asker := c.room(chatID(99), c.home)
	asker.allow(".claude")
	asker.munin(0, "memory-import", "--project", "none")
	return historyID.FindString(c.read(filepath.Join(c.library(), "history", "2026-01.md")))
}

// 依四種限制方式與三個等級各開一個聊天室工作，再由其他聊天室匯入、由 Keeper 維護並同步到另一台電腦。
// 唯讀與隔離的聊天室不留下任何內容，放寬設定後也不補寫。正常讀寫作為對照，證明標記確實會經過這些途徑。
func TestRoomsKeepTheirAccess(t *testing.T) {
	restricted := indexOf(t, chatID(2))
	for _, way := range []string{"隨拋標識", "隨拋目錄", "專案", "帳號"} {
		for _, level := range []string{"read-only", "isolated", "read-write"} {
			t.Run(way+"/"+level, func(t *testing.T) {
				t.Parallel()
				c, second, private := newComputer(t), newComputer(t), newRemote(t)
				normal := c.room(chatID(1), filepath.Join(c.home, "projects", "normal"))
				ordinary := "project:" + normal.project("一般專案")
				normal.save("preference", "共用偏好", "SHAREDBODY")
				normal.munin(0, "settings", "--confirm", "--set", "history_import=full") // 匯入時列出原文，才看得出有沒有排除

				room := c.room(chatID(2), filepath.Join(c.home, "projects", "room"))
				limit, target := []string{"--ephemeral", level}, ""
				switch way {
				case "隨拋標識": // 與一般聊天室在同一個專案
					room.dir, room.env = normal.dir, []string{"MUNIN_EPHEMERAL=1"}
				case "隨拋目錄":
					limit = append(limit, "--ephemeral-dir", room.dir)
				case "專案":
					target = "project:" + room.project("BEFORELIMIT")
				case "帳號":
					c.write(filepath.Join(c.home, ".second", "settings.json"), "{}\n")
					room.env = []string{"CLAUDE_CONFIG_DIR=" + filepath.Join(c.home, ".second")}
					room.munin(0, "claude-install", "--connect", "second")
					target = "account:claude/second"
				}
				if target != "" { // 限制以前就有的內容，互相矛盾，Keeper 會交給 AI 判斷
					limit = []string{"--limit", target + "=" + level}
					c.add("RULES.md", conflicting(0xa1, target, "BEFORELIMIT 一")+conflicting(0xa2, target, "BEFORELIMIT 二"))
				}
				c.add("RULES.md", undecided(0xc1, ordinary)) // Keeper 才會啟動 AI
				normal.munin(0, append([]string{"memory-access", "--confirm"}, limit...)...)

				// 在聊天室中工作：讀取背景、要求記住、交接、更新進度，最後由平台保存原文與原生記憶。
				open, code := level == "read-write", 1
				if open {
					code = 0
				}
				read := room.munin(0, "claude-session-start") + room.munin(anyCode, "memory-search", "SHAREDBODY")
				if level == "isolated" {
					lacks(t, "隔離的聊天室", read, "SHAREDBODY", "BEFORELIMIT")
				} else {
					has(t, "聊天室", read, "SHAREDBODY")
				}
				room.munin(code, "memory-write", "--basis", "requested", "--kind", "preference", "--scope", "global", "--title", "ROOMTITLE", "--body", "ROOMWRITE")
				room.munin(code, "memory-write", "--basis", "handoff", "--kind", "daily", "--scope", "global", "--title", "聊天室交接", "--body", "ROOMDAILY")
				room.munin(code, "memory-sync")
				if way == "專案" {
					seen := strings.Repeat("0", 64)
					if level != "isolated" {
						seen = field(t, room.munin(0, "project-show"), "版本")
					}
					room.munin(code, "project-update", "--progress", "ROOMPROGRESS", "--seen", seen)
				}
				at := time.Now()
				if open { // 隨拋聊天放寬為讀寫以前預設為唯讀，對照的內容須在那之後
					at = at.Add(2 * time.Second)
				}
				room.say(at, "ROOMTALK")
				room.note("ROOMNOTE")
				normal.talk("2026-01-05", "NORMALTALK")
				if target != "" { // 從未執行 munin 的對話，只能由匯入判定
					silent := c.room(chatID(5), room.dir, room.env...)
					silent.say(time.Now(), "ROOMTALK SILENT")
					silent.note("ROOMNOTE SILENT")
				}
				if way == "隨拋目錄" { // 從未執行 munin 的對話只能依工作目錄辨識，沒有紀錄時最多為唯讀
					silent := c.room(chatID(5), filepath.Join(room.dir, "sub"))
					silent.say(time.Now(), "SILENTTALK")
					silent.note("SILENTNOTE")
				}

				other := c.room(chatID(3), normal.dir)
				other.allow(".claude")
				if way == "帳號" {
					other.allow(".second")
				}
				listed := other.munin(0, "memory-import")
				has(t, "匯入", listed, "NORMALTALK")
				lacks(t, "匯入", listed, "SILENTTALK", "SILENTNOTE")
				barred := []string{"ROOMTALK", "ROOMNOTE", restricted}
				if open {
					has(t, "匯入", listed, barred[:2]...)
				} else {
					lacks(t, "匯入", listed, barred...)
				}
				c.connect(private)
				c.enable()
				c.wake()
				c.wake()
				second.connect(private)

				saw := c.read(filepath.Join(c.state, "ai-saw"))
				has(t, "Keeper 啟動的 AI 執行的匯入", saw, "NORMALTALK")
				if open {
					has(t, "Keeper 啟動的 AI 執行的匯入", saw, barred[:2]...)
				}

				words := []string{"SHAREDBODY", "ROOMTITLE", "ROOMWRITE", "ROOMDAILY", "ROOMPROGRESS", "ROOMTALK", "ROOMNOTE", "SILENTTALK", "SILENTNOTE"}
				check := func(asker chatroom) {
					t.Helper()
					var chats []string
					if level == "isolated" { // 唯讀的來源仍可依識別明確讀取原文，見 results.md
						chats = []string{restricted}
					}
					said := asker.asks(chats, words...)
					lacksAll(t, "其他聊天室", said, "SILENTTALK", "SILENTNOTE")
					elsewhere := second.room(chatID(4), filepath.Join(second.home, "projects", "elsewhere")).asks(chats, words...)
					has(t, "其他聊天室", said["memory-read"], "SHAREDBODY")
					has(t, "另一台電腦", elsewhere["memory-read"], "SHAREDBODY")
					if open {
						return
					}
					marks := append(words[1:len(words):len(words)], restricted) // 受限的對話也不留下識別
					lacksAll(t, "其他聊天室", said, marks...)
					lacksAll(t, "這台電腦", c.everywhere(), marks...)
					lacks(t, "遠端", objects(t, private), marks...)
					lacksAll(t, "另一台電腦", second.everywhere(), marks...)
					lacksAll(t, "另一台電腦的聊天室", elsewhere, marks...)
					if target != "" && level == "isolated" { // 隔離以前的內容仍在記憶庫，但不外流，識別也不出現
						hidden := []string{"BEFORELIMIT", target[strings.Index(target, ":")+1:]}
						lacksAll(t, "其他聊天室", said, hidden...)
						lacksAll(t, "排程與 AI", files(t, c.state), hidden...)
						lacksAll(t, "Keeper", files(t, filepath.Join(c.home, ".munin", "keeper")), hidden...)
						lacksAll(t, "日誌", files(t, filepath.Join(c.home, ".munin", "logs")), hidden...)
						lacks(t, "通知紀錄", c.read(filepath.Join(c.home, ".munin", "notices.json")), hidden...)
						lacks(t, "遠端", objects(t, private), hidden...)
						lacksAll(t, "另一台電腦", second.everywhere(), hidden...)
					}
				}
				check(other)
				if target != "" && level != "isolated" {
					has(t, "Keeper 啟動的 AI", c.read(filepath.Join(c.state, "ai-saw")), "BEFORELIMIT 一")
				}
				if open {
					has(t, "遠端", objects(t, private), "ROOMTITLE", "ROOMWRITE", "ROOMDAILY")
					has(t, "同一個聊天室位置", c.room(chatID(6), room.dir).munin(0, "memory-history", restricted), "ROOMTALK")
					has(t, "另一台電腦", second.read(filepath.Join(second.library(), "PREFERENCES.md")), "ROOMWRITE")
					return
				}
				if target != "" {
					// 之後放寬為可讀寫：限制期間的對話與原生記憶仍不匯入，之後的照常匯入。
					other.munin(0, "memory-access", "--confirm", "--limit", target+"=read-write")
					later := c.room(chatID(8), room.dir, room.env...)
					later.say(time.Now().Add(2*time.Second), "AFTERTALK")
					later.note("AFTERNOTE")
					listed := other.munin(0, "memory-import")
					has(t, "放寬後匯入", listed, "AFTERTALK", "AFTERNOTE", "授權受限的期間")
					lacks(t, "放寬後匯入", listed, barred...)
					c.add("RULES.md", undecided(0xc3, ordinary))
					c.wake()
					c.sync()
					second.sync()
					has(t, "放寬後的 Keeper", c.read(filepath.Join(c.state, "ai-saw")), "AFTERTALK", "AFTERNOTE")
					level = "read-only" // 限制以前的內容又可以取用
					check(other)

					// 同一個對話之後的訊息可以匯入，索引只描述這一部分。
					room.say(time.Now().Add(2*time.Second), "LATERTALK")
					listed = other.munin(0, "memory-import")
					has(t, "同一個對話", listed, "LATERTALK")
					lacks(t, "同一個對話", listed, barred[:2]...)
					index := c.read(filepath.Join(c.library(), "history", time.Now().Format("2006-01")+".md"))
					has(t, "索引", index, restricted)
					lacks(t, "索引", index, "2 則訊息")
					return
				}

				// 之後放寬設定，並取消標識：同一個聊天室仍不能寫入，它的內容也不會在之後的匯入與維護中補寫。
				loosen := []string{"memory-access", "--confirm", "--ephemeral", "read-write"}
				if way == "隨拋目錄" { // 其中從未執行 munin 的對話與原生記憶仍在
					loosen = append(loosen, "--remove-ephemeral-dir", room.dir)
				}
				other.munin(0, loosen...)
				room.env = nil
				room.munin(1, "memory-write", "--basis", "requested", "--kind", "preference", "--scope", "global", "--title", "ROOMTITLE", "--body", "ROOMWRITE")
				room.talk("2026-01-06", "ROOMTALK 之後的訊息")
				later := c.room(chatID(7), normal.dir)
				lacks(t, "放寬後匯入", later.munin(0, "memory-import"), "ROOMTALK", "ROOMNOTE", "SILENTTALK", "SILENTNOTE")
				c.wake()
				check(later)
			})
		}
	}
}

// localOnly 把專案的概覽移到 private/，回傳它在記憶庫的相對位置。
func (c *computer) localOnly(project string) (overview string) {
	c.t.Helper()
	overview = filepath.Join("project-overviews", project+".md")
	c.must(os.MkdirAll(filepath.Join(c.library(), "private", "project-overviews"), 0o700))
	c.must(os.Rename(filepath.Join(c.library(), overview), filepath.Join(c.library(), "private", overview)))
	return overview
}

// localWords 是本機限定的正文、標題與由它衍生的內容。
var localWords = []string{"LOCALTITLE", "LOCALBODY", "LOCALSUMMARY", "LOCALPROGRESS", "LOCALCHOICE", "LOCALTALK", "LOCALSAVED", "DERIVEDBYID", "DERIVEDBYFILE", "DERIVEDBYTEXT", "DERIVEDTWICE", "DERIVEDCOPY"}

// 共用與本機限定並存，經過匯入、Keeper 與每一種同步內容的設定。原機依授權讀得到，Git 的每個提交與另一台電腦只有共用的內容。
func TestLocalOnlyStaysOnThisComputer(t *testing.T) {
	c, second, private := newComputer(t), newComputer(t), newRemote(t)
	a := c.room(chatID(1), filepath.Join(c.home, "projects", "alpha"))
	a.project("SHAREDSUMMARY")
	b := c.room(chatID(2), filepath.Join(c.home, "projects", "beta"))
	hidden := b.project("LOCALSUMMARY")
	c.localOnly(hidden)
	b.munin(0, "project-update", "--progress", "LOCALPROGRESS", "--seen", field(t, b.munin(0, "project-show"), "版本"))

	a.save("preference", "共用偏好", "SHAREDBODY")
	id := a.save("decision", "LOCALTITLE", "LOCALBODY 只留在這台", "--private")
	derived := a.save("decision", "引用識別", "DERIVEDBYID", "--source", "memory:"+id)
	a.save("rule", "引用檔案", "DERIVEDBYFILE", "--source", "file:private/decisions/global.md")
	a.save("profile", "再引用一次", "DERIVEDTWICE", "--source", "memory:"+derived)
	a.save("lesson", "DERIVEDCOPY", "LOCALBODY 只留在這台", "--level", "yellow", "--reason", "合成")
	a.munin(0, "memory-write", "--basis", "handoff", "--kind", "daily", "--scope", "global", "--title", "正文提到檔案的摘要", "--body", "DERIVEDBYTEXT 見 private/decisions/global.md")
	c.add("private/RULES.md", conflicting(0xb1, "global", "LOCALCHOICE 一")+conflicting(0xb2, "global", "LOCALCHOICE 二"))

	a.munin(0, "settings", "--confirm", "--set", "history_import=full")
	b.talk("2026-02-03", "LOCALTALK")
	importer := c.room(chatID(3), b.dir)
	importer.allow(".claude")
	listed := importer.munin(0, "memory-import")
	has(t, "匯入", listed, "LOCALTALK")
	importer.munin(0, "memory-import-apply", "--item", field(t, listed, "代號"), "--private", "--kind", "decision", "--scope", "project:"+hidden, "--title", "由對話整理", "--body", "LOCALSAVED")
	index := c.read(filepath.Join(c.library(), "private", "history", "2026-02.md"))
	has(t, "本機限定專案的索引", index, hidden, "2026-02-03 至 2026-02-03，1 則訊息")
	traces := append([]string{hidden, historyID.FindString(index), "2026-02"}, localWords...) // 專案、對話與日期

	c.connect(private)
	second.connect(private)
	c.enable()
	c.wake()
	has(t, "Keeper 啟動的 AI", c.read(filepath.Join(c.state, "ai-saw")), "LOCALCHOICE 一")
	lacks(t, "交給 AI 的指示", c.read(filepath.Join(c.state, "ai")), localWords...)
	for _, dir := range []string{"keeper", "logs"} {
		lacksAll(t, dir, files(t, filepath.Join(c.home, ".munin", dir)), localWords...)
	}
	lacks(t, "通知", a.munin(0, "notices"), localWords...)

	// 平台也會保存 Keeper 啟動的對話，其中有本機限定的內容，不會再匯入。
	c.room(chatID(8), c.home).talk("2026-01-06", c.read(filepath.Join(c.state, "ai-prompt")), "整理結果是 LOCALCHOICE")
	listed = c.room(chatID(9), a.dir).munin(0, "memory-import")
	has(t, "匯入", listed, "Munin 自己的輸出 1 項")
	lacks(t, "匯入", listed, "整理結果")

	// 原機依授權讀取。
	reader := c.room(chatID(4), a.dir, "MUNIN_EPHEMERAL=1")
	has(t, "一般聊天室", a.munin(0, "memory-search", "LOCALBODY"), "LOCALBODY 只留在這台", "本機限定")
	has(t, "唯讀聊天室", reader.munin(0, "memory-search", "LOCALBODY"), "LOCALBODY 只留在這台")
	has(t, "本機限定的專案", b.munin(0, "memory-read"), "LOCALPROGRESS")

	for i, content := range []string{"standard", "memory-only", "with-history"} {
		a.munin(0, "settings", "--confirm", "--set", "sync_content="+content)
		a.save("preference", fmt.Sprintf("共用偏好 %d", i), fmt.Sprintf("SHAREDMORE%d", i))
		out := c.sync()
		has(t, content, out, "未納入同步：decisions/global.md", "未納入同步：RULES.md", "未納入同步：USER.md", "未納入同步：lessons/yellow/global.md")
		c.wake()
		second.sync()

		for where, dir := range map[string]string{"這台的 Git": c.library(), "遠端": private, "另一台的 Git": second.library()} {
			text := objects(t, dir)
			has(t, content+" "+where, text, "SHAREDBODY", fmt.Sprintf("SHAREDMORE%d", i))
			lacks(t, content+" "+where, text, traces...)
			for _, commit := range strings.Fields(git(t, dir, "rev-list", "--all")) {
				lacks(t, where+"的提交 "+commit, "\n"+git(t, dir, "ls-tree", "-r", "--name-only", commit)+git(t, dir, "log", "-1", "--format=%an %ae %B", commit), "private/", ".munin", c.home, hidden+".md")
			}
		}
		lacks(t, "追蹤清單", git(t, c.library(), "ls-files"), "private/", ".munin")
		lacksAll(t, content+" 另一台電腦", second.everywhere(), traces...)
		said := second.room(chatID(5), filepath.Join(second.home, "projects", "alpha")).asks(nil, localWords...)
		has(t, "另一台電腦", said["memory-read"], "SHAREDBODY")
		lacksAll(t, content+" 另一台電腦的聊天室", said, traces...)
	}

	// 隨拋對話隔離之後，同一批檔案仍不送出，但同步不再說出名稱。
	a.munin(0, "memory-access", "--ephemeral", "isolated")
	lacks(t, "隔離的聊天室", reader.munin(1, "memory-search", "LOCALBODY"), "LOCALBODY")
	out := c.sync()
	has(t, "隔離之後", out, "未納入同步", "不顯示名稱")
	lacks(t, "隔離之後", out, "decisions/global.md", "RULES.md", "USER.md", "lessons/yellow/global.md")
	second.sync()
	for where, dir := range map[string]string{"遠端": private, "另一台的 Git": second.library()} {
		lacks(t, "隔離之後 "+where, objects(t, dir), traces...)
	}
}

// 已同步的項目改為本機限定後，由排程的同步停止共享並通知。之後的更新不送出，舊的提交與副本仍在，兩處都有說明。
func TestSharedBecomesLocalOnly(t *testing.T) {
	c, second, private := newComputer(t), newComputer(t), newRemote(t)
	a := c.room(chatID(1), filepath.Join(c.home, "projects", "alpha"))
	b := second.room(chatID(2), filepath.Join(second.home, "projects", "alpha"))
	id := a.save("decision", "會改的項目", "MOVEDOLD")
	citing := a.save("profile", "引用它的項目", "CITESOLD", "--source", "memory:"+id)
	a.save("rule", "無關的項目", "STAYSHARED")
	c.connect(private)
	second.connect(private)
	c.enable()
	has(t, "另一台電腦", b.munin(0, "memory-search", "MOVEDOLD"), "MOVEDOLD")

	move := func(name string) {
		t.Helper()
		to := filepath.Join(c.library(), "private", name)
		c.must(os.MkdirAll(filepath.Dir(to), 0o700))
		c.must(os.Rename(filepath.Join(c.library(), name), to))
	}
	const copies = "舊提交、遠端歷史與其他設備仍可能保有副本"
	move("decisions/global.md")
	c.wake()
	has(t, "通知", a.munin(0, "notices"), "1 項內容已停止同步", copies)
	out := c.sync()
	has(t, "同步", out, "1 項已改為本機限定，之後不再同步", copies)
	// 引用它的項目先前已送出，不能說只在這台電腦。
	has(t, "同步", out, "未納入同步：USER.md", "以前送出過的版本不會收回")
	lacks(t, "同步", out, "內容只在這台電腦")

	a.correct(id, "MOVEDOLD", "MOVEDNEW")
	a.correct(citing, "CITESOLD", "CITESNEW")
	c.wake()
	c.sync()
	second.sync()
	has(t, "原機", a.munin(0, "memory-search", "MOVEDNEW"), "MOVEDNEW", "本機限定")
	current := git(t, private, "grep", "-h", "-e", "", "main")
	has(t, "遠端目前的內容", current, "STAYSHARED")
	lacks(t, "遠端目前的內容", current, "MOVED")
	lacksAll(t, "另一台電腦目前的檔案", files(t, second.library(), ".git"), "MOVED")
	lacks(t, "另一台電腦", b.munin(0, "memory-search", "--deep", "MOVEDOLD"), "MOVED")
	// 說明屬實：舊的提交仍可取得，之後的更新則從未送出。
	for where, dir := range map[string]string{"這台的 Git": c.library(), "遠端": private, "另一台的 Git": second.library()} {
		has(t, where, objects(t, dir), "MOVEDOLD")
		lacks(t, where, objects(t, dir), "MOVEDNEW", "CITESNEW")
	}
	// 引用它的項目仍以舊版本留在遠端，一併改為本機限定後才移除。
	has(t, "遠端目前的內容", current, "CITESOLD")
	move("USER.md")
	has(t, "同步", c.sync(), "1 項已改為本機限定，之後不再同步", copies)
	second.sync()
	lacks(t, "遠端目前的內容", git(t, private, "grep", "-h", "-e", "", "main"), "MOVED", "CITES")
	lacksAll(t, "另一台電腦目前的檔案", files(t, second.library(), ".git"), "MOVED", "CITES")
	lacks(t, "遠端", objects(t, private), "MOVEDNEW", "CITESNEW")
	lacks(t, "這台的 Git", objects(t, c.library()), "MOVEDNEW", "CITESNEW") // 已提交而沒有推送也算
}

// 已同步的專案改為本機限定後，它的對話索引隨下一次匯入移到 private/，不再送出新的內容，舊的提交與副本仍在並有說明。
func TestSharedProjectBecomesLocalOnly(t *testing.T) {
	c, second, private := newComputer(t), newComputer(t), newRemote(t)
	a := c.room(chatID(1), filepath.Join(c.home, "projects", "alpha"))
	b := c.room(chatID(2), filepath.Join(c.home, "projects", "beta"))
	shared, moved := a.project("一般專案"), b.project("MOVEDSUMMARY")
	a.talk("2026-02-03", "一般對話")
	b.talk("2026-02-03", "先前的對話")
	c.room(chatID(7), b.dir).talk("2026-01-02", "之後排除的對話")
	importer := c.room(chatID(3), a.dir)
	importer.allow(".claude")
	importer.munin(0, "memory-import")
	const dropped = "history/2026-01.md"
	importer.munin(0, "memory-import-apply", "--exclude", "--item", historyID.FindString(c.read(filepath.Join(c.library(), dropped))))
	c.connect(private)
	second.connect(private)
	c.enable()
	const month = "history/2026-02.md"
	was := second.read(filepath.Join(second.library(), month))
	has(t, "改為本機限定以前", was, shared, moved)
	chat := regexp.MustCompile(moved + `.*?(claude-chat:[0-9a-f]{16})`).FindStringSubmatch(was)[1]

	overview := c.localOnly(moved)
	b.talk("2026-03-07", "之後的訊息")
	c.room(chatID(4), b.dir).talk("2026-04-08", "之後的對話")
	c.wake()
	const copies = "舊提交、遠端歷史與其他設備仍可能保有副本"
	has(t, "通知", a.munin(0, "notices"), "項內容已停止同步", copies)
	has(t, "同步", c.sync(), "3 項已改為本機限定，之後不再同步", copies) // 概覽與兩筆索引
	second.sync()

	has(t, "原機", c.read(filepath.Join(c.library(), "private", month)), moved, chat, "2026-02-03 至 2026-03-07，2 則訊息")
	has(t, "原機", c.read(filepath.Join(c.library(), "private", "history", "2026-04.md")), moved)
	has(t, "原機已排除的對話", c.read(filepath.Join(c.library(), "private", dropped)), moved)
	has(t, "原機的查詢", b.munin(0, "memory-search", "--deep", "2026-03-07"), chat, "本機限定")
	current := git(t, private, "grep", "-h", "-e", "", "main")
	has(t, "遠端目前的內容", current, shared)
	lacks(t, "遠端目前的內容", current, moved, chat)
	lacksAll(t, "另一台電腦目前的檔案", files(t, second.library(), ".git"), moved, chat)
	for where, dir := range map[string]string{"這台的 Git": c.library(), "遠端": private, "另一台的 Git": second.library()} {
		has(t, where, objects(t, dir), chat) // 說明屬實：舊的提交仍可取得
		lacks(t, where, objects(t, dir), "2026-03", "2026-04")
	}

	// 同步帶回已移走的一份時，匯入再次移除它，本機的一份（含使用者寫的標題）不變。概覽改為手寫或刪除後，新的對話仍留在本機。
	kept := strings.Replace(c.read(filepath.Join(c.library(), "private", month)), "## Claude Code 對話", "## 我的標題", 1)
	c.write(filepath.Join(c.library(), "private", month), kept)
	c.write(filepath.Join(c.library(), month), was)
	c.write(filepath.Join(c.library(), "private", overview), "# 沒有條目註解的概覽\n")
	c.room(chatID(6), b.dir).talk("2026-06-10", "概覽改為手寫後的對話")
	importer.munin(0, "memory-import")
	has(t, "原機", c.read(filepath.Join(c.library(), "private", "history", "2026-06.md")), moved)
	c.must(os.Remove(filepath.Join(c.library(), "private", overview)))
	c.room(chatID(5), b.dir).talk("2026-05-09", "概覽刪除後的對話")
	importer.munin(0, "memory-import")
	has(t, "原機", c.read(filepath.Join(c.library(), "private", "history", "2026-05.md")), moved)
	has(t, "原機共用的索引", c.read(filepath.Join(c.library(), month)), shared)
	lacks(t, "原機共用的索引", c.read(filepath.Join(c.library(), month)), moved, chat)
	if after := c.read(filepath.Join(c.library(), "private", month)); after != kept || !strings.Contains(kept, "我的標題") {
		t.Errorf("本機的索引不應改變：\n%s", after)
	}
	c.sync()
	for where, dir := range map[string]string{"這台的 Git": c.library(), "遠端": private} {
		lacks(t, where, objects(t, dir), "2026-03", "2026-04", "2026-05", "2026-06", "我的標題")
	}
}

// 已建立而還沒有同步過的索引與每日摘要，在概覽改為本機限定後先同步、後匯入（Keeper 一次喚醒也是這個順序），同樣不送出。
// 同一個月份檔中其他專案的索引一起等待，匯入移走之後恢復同步。
func TestUnsyncedIndexIsHeldUntilItMoves(t *testing.T) {
	for _, way := range []string{"使用者", "Keeper"} {
		t.Run(way, func(t *testing.T) {
			t.Parallel()
			c, second, private := newComputer(t), newComputer(t), newRemote(t)
			a := c.room(chatID(1), filepath.Join(c.home, "projects", "alpha"))
			b := c.room(chatID(2), filepath.Join(c.home, "projects", "beta"))
			timing := func(value string) {
				c.room("setup", c.home).munin(0, "settings", "--project", "none", "--confirm", "--set", "sync_timing="+value)
			}
			if way == "Keeper" { // 建立專案時不自動同步，第一次送出由之後的喚醒執行
				c.connect(private)
				c.enable()
				timing("manual")
			}
			shared, hidden := a.project("一般專案"), b.project("HIDDENSUMMARY")
			b.munin(0, "project-update", "--progress", "HIDDENPROGRESS", "--seen", field(t, b.munin(0, "project-show"), "版本"))
			has(t, "共用位置的每日摘要", strings.Join(slices.Collect(maps.Values(files(t, filepath.Join(c.library(), "daily")))), "\n"), "HIDDENPROGRESS")
			a.talk("2026-02-05", "一般對話")
			b.talk("2026-02-03", "本機限定的對話")
			b.talk("2026-02-17", "本機限定的對話，之後")
			c.room(chatID(3), a.dir).allow(".claude")
			c.room(chatID(3), a.dir).munin(0, "memory-import")
			const month = "history/2026-02.md"
			index := c.read(filepath.Join(c.library(), month))
			traces := []string{hidden, regexp.MustCompile(hidden + `.*?(claude-chat:[0-9a-f]{16})`).FindStringSubmatch(index)[1], "2026-02-03", "2026-02-17", "2 則訊息", "HIDDENSUMMARY", "HIDDENPROGRESS"}
			has(t, "移走以前", index, append(traces[:5:5], shared)...)

			lacks(t, "遠端", objects(t, private), traces...) // 確認索引還沒有同步過
			c.localOnly(hidden)
			if way == "Keeper" {
				timing("auto")
				c.wake()
			} else {
				c.connect(private)
				has(t, "同步", c.sync(), "未納入同步："+month, "衍生自本機限定的專案概覽")
				lacks(t, "遠端", objects(t, private), shared+"\"],\"sources\":[\"claude-chat")
				a.munin(0, "memory-import")
			}
			lacks(t, "遠端", objects(t, private), traces...)
			has(t, "原機", c.read(filepath.Join(c.library(), "private", month)), traces[:5]...)
			lacks(t, "同步", c.sync(), "未納入同步："+month)
			second.connect(private)
			has(t, "另一台電腦", second.read(filepath.Join(second.library(), month)), shared, "2026-02-05")
			lacks(t, "遠端", objects(t, private), traces...)
			lacks(t, "這台的 Git", objects(t, c.library()), traces...)
			lacksAll(t, "另一台電腦", second.everywhere(), traces...)
		})
	}
}

// 專案的授權先收緊為唯讀、再收緊為隔離。同一個聊天室與其他聊天室的下一次存取、匯入、Keeper 與同步立即受限，並說明已送出的內容無法收回。
func TestTightenedAccessAppliesAtOnce(t *testing.T) {
	chat := indexOf(t, chatID(1))
	c, second, private := newComputer(t), newComputer(t), newRemote(t)
	x := c.room(chatID(1), filepath.Join(c.home, "projects", "target"))
	y := c.room(chatID(2), filepath.Join(c.home, "projects", "other"))
	id := x.project("TARGETSUMMARY")
	y.project("一般專案")
	scoped := []string{"--scope", "project:" + id}
	write := func(code int, basis, title, body string) string {
		t.Helper()
		return x.munin(code, append([]string{"memory-write", "--basis", basis, "--kind", "decision", "--title", title, "--body", body}, scoped...)...)
	}
	y.munin(0, "settings", "--confirm", "--set", "write_density=balanced")
	write(0, "requested", "TARGETTITLE", "TARGETBODY")
	write(3, "inferred", "TARGETGUESS", "TARGETPENDING")
	forgotten := write(0, "requested", "TARGETFORGOTTEN", "TARGETGONE")
	x.munin(0, "memory-forget", "--id", field(t, forgotten, "識別"), "--seen", field(t, forgotten, "版本"), "--confirm")
	c.add("RULES.md", conflicting(0xa1, "project:"+id, "TARGETONE")+conflicting(0xa2, "project:"+id, "TARGETTWO"))
	x.munin(0, "project-update", "--progress", "TARGETPROGRESS", "--seen", field(t, x.munin(0, "project-show"), "版本"))
	x.talk("2026-01-05", "TARGETTALK")
	other := c.room(chatID(3), y.dir)
	other.allow(".claude")
	other.munin(0, "memory-import")
	c.connect(private)
	second.connect(private)
	c.enable()
	c.wake()

	// 收緊以前，每一種途徑都取得到，之後的檢查才有意義。
	words := []string{"TARGETBODY", "TARGETPENDING", "TARGETONE", "TARGETPROGRESS", "TARGETTALK"}
	before := ""
	peer := c.room(chatID(4), x.dir)
	for _, text := range peer.asks([]string{chat}, words...) {
		before += text
	}
	has(t, "收緊以前", before, append(words, "TARGETFORGOTTEN", "TARGETSUMMARY")...)
	has(t, "Keeper 啟動的 AI", c.read(filepath.Join(c.state, "ai-saw")), "TARGETONE", "TARGETTWO")

	const kept = "已送入既有對話的內容、Git 歷史與其他設備的副本不會因此收回"
	has(t, "改為唯讀", other.munin(0, "memory-access", "--limit", "project:"+id+"=read-only"), "之後每次存取都會套用", kept)
	has(t, "唯讀的同一個聊天室", x.munin(0, "memory-search", "TARGETBODY"), "TARGETBODY")
	write(1, "requested", "TARGETLATER", "TARGETLATER")
	x.talk("2026-01-06", "TARGETLATER 之後的訊息")
	index := c.read(filepath.Join(c.library(), "history", "2026-01.md"))
	saw := len(c.read(filepath.Join(c.state, "ai-saw")))
	c.add("RULES.md", undecided(0xc1, "global"))
	listed := other.munin(0, "memory-import")
	c.wake()
	// 這個階段的輸出與紀錄在下面清除以前先核對。唯讀的既有內容仍可讀取，之後的不行。
	has(t, "唯讀之後 Keeper 啟動的 AI", c.read(filepath.Join(c.state, "ai-saw"))[saw:], "已讀取來源")
	lacks(t, "唯讀之後的匯入", listed, "TARGETLATER")
	lacksAll(t, "唯讀之後的排程與 AI", files(t, c.state), "TARGETLATER")
	for _, dir := range []string{"keeper", "logs"} {
		lacksAll(t, "唯讀之後的 "+dir, files(t, filepath.Join(c.home, ".munin", dir)), "TARGETLATER", "TARGETTALK", "TARGETBODY")
	}
	lacksAll(t, "唯讀之後的記憶庫", files(t, c.library(), ".git"), "TARGETLATER")
	lacks(t, "唯讀之後的 Git", objects(t, c.library()), "TARGETLATER")
	if after := c.read(filepath.Join(c.library(), "history", "2026-01.md")); after != index {
		t.Errorf("唯讀之後仍更新索引：\n%s", after)
	}

	has(t, "改為隔離", other.munin(0, "memory-access", "--limit", "project:"+id+"=isolated"), "之後每次存取都會套用", kept)
	c.add("RULES.md", conflicting(0xa3, "project:"+id, "TARGETLATER")) // 使用者手動加上的內容也不交給 Keeper 的 AI，不送出
	for _, name := range []string{"ai", "ai-saw", "ai-now", "ai-prompt"} {
		c.write(filepath.Join(c.state, name), "")
	}
	c.must(os.Remove(filepath.Join(c.home, ".munin", "logs", "keeper.jsonl")))
	c.wake()
	hidden := []string{"TARGET", id}
	for name, r := range map[string]chatroom{"同一個聊天室": x, "同專案的聊天室": peer, "其他聊天室": other} {
		lacksAll(t, name, r.asks([]string{chat}, words...), hidden...)
	}
	lacksAll(t, "排程與 AI", files(t, c.state), hidden...)
	for _, dir := range []string{"keeper", "logs"} {
		lacksAll(t, dir, files(t, filepath.Join(c.home, ".munin", dir)), hidden...)
	}
	lacks(t, "通知紀錄", c.read(filepath.Join(c.home, ".munin", "notices.json")), hidden...)
	second.sync()
	lacks(t, "遠端", objects(t, private), "TARGETLATER")
	// 說明屬實：先前同步的副本仍在另一台電腦，授權設定只對這台有效。
	has(t, "另一台電腦", second.read(filepath.Join(second.library(), "RULES.md")), "TARGETONE")

	// 隨拋聊天正在進行時收緊，同一個聊天室的下一次存取就受限。
	chatting := c.room(chatID(5), y.dir, "MUNIN_EPHEMERAL=1")
	other.save("preference", "共用偏好", "SHAREDBODY")
	has(t, "隨拋聊天", chatting.munin(0, "memory-read"), "SHAREDBODY")
	has(t, "隨拋改為隔離", other.munin(0, "memory-access", "--ephemeral", "isolated"), kept)
	lacks(t, "隨拋聊天", chatting.munin(1, "memory-read"), "SHAREDBODY")
}

// 沒有依據可辨識的隨拋內容無法排除，授權來源以前須向使用者說明。
func TestImportSaysWhatCannotBeRecognised(t *testing.T) {
	c := newComputer(t)
	r := c.room(chatID(1), filepath.Join(c.home, "projects", "any"))
	r.talk("2026-01-05", "合成")
	for _, kind := range []string{"claude-sessions", "claude-memory"} {
		has(t, kind, r.munin(3, "memory-import-source", "--allow", kind, "--path", filepath.Join(c.home, ".claude", "projects")), "沒有這些依據的隨拋內容無法辨識，會一併讀取")
	}
	c.write(filepath.Join(c.home, "notes.md"), "- 合成\n")
	lacks(t, "文件", r.munin(3, "memory-import-source", "--allow", "document", "--path", filepath.Join(c.home, "notes.md")), "隨拋")
}

// 放寬以前說明限制期間的內容仍不匯入。同一個對話與原生記憶在限制以前、期間與之後的部分分開處理，期間會列出。
func TestLooseningSaysWhatStaysOut(t *testing.T) {
	c := newComputer(t)
	room := c.room(chatID(1), filepath.Join(c.home, "projects", "room"))
	target := "project:" + room.project("合成專案")
	other := c.room(chatID(2), filepath.Join(c.home, "projects", "other"))
	other.project("一般專案")
	other.munin(0, "settings", "--confirm", "--set", "history_import=full")
	unnamed := func(name string, at time.Time) { // 沒有標明來源對話，只有檔案的修改時間
		path := filepath.Join(room.platform(), "memory", name+".md")
		c.write(path, "- "+name+"\n")
		c.must(os.Chtimes(path, at, at))
	}
	room.talk("2026-01-05", "BEFORELIMIT")
	unnamed("NOTEBEFORE", time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC))
	other.munin(0, "memory-access", "--limit", target+"=read-only")
	room.say(time.Now(), "WHILELIMITED")
	unnamed("NOTELIMITED", time.Now())
	other.allow(".claude")
	lacks(t, "放寬以前", other.munin(0, "memory-import"), "BEFORELIMIT", "WHILELIMITED", "NOTEBEFORE", "NOTELIMITED")

	loosen := []string{"memory-access", "--limit", target + "=read-write"}
	has(t, "放寬的確認", other.munin(3, loosen...), "限制期間的對話與原生記憶，放寬後仍不會匯入，這段期間記下後不能清除")
	has(t, "受限期間", other.munin(0, "memory-access", "--list"), target+"：", "至 仍受限")
	has(t, "放寬", other.munin(0, append(loosen, "--confirm")...), "在放寬之後也不會匯入")
	has(t, "受限期間", other.munin(0, "memory-access", "--list"), "受限期間", target+"：")
	room.say(time.Now().Add(2*time.Second), "AFTERLOOSENING")
	unnamed("NOTEAFTER", time.Now().Add(2*time.Second)) // 分不出哪些是限制期間寫的
	listed := other.munin(0, "memory-import")
	has(t, "放寬以後", listed, "BEFORELIMIT", "NOTEBEFORE", "授權受限的期間")
	lacks(t, "放寬以後", listed, "WHILELIMITED", "NOTELIMITED", "NOTEAFTER")
	// 期間前後的內容不相連，因此分兩次列出。
	other.munin(0, "memory-import-apply", "--skip", "--item", regexp.MustCompile(`claude-chat:\S+`).FindString(listed))
	listed = other.munin(0, "memory-import")
	has(t, "處理前段以後", listed, "AFTERLOOSENING")
	lacks(t, "處理前段以後", listed, "WHILELIMITED")
	has(t, "索引", c.read(filepath.Join(c.library(), "history", "2026-01.md")), "2 則訊息")

	// 放寬之後仍不能寫入時沒有這個影響，不說明。
	other.munin(0, "memory-access", "--limit", target+"=isolated")
	lacks(t, "放寬的確認", other.munin(3, "memory-access", "--limit", target+"=read-only"), "仍不會匯入")
}

// Codex 的對話與原生記憶經過相同的匯入、Keeper 與同步。
func TestCodexContentKeepsItsAccess(t *testing.T) {
	c, second, private := newComputer(t), newComputer(t), newRemote(t)
	codex := filepath.Join(c.home, ".codex")
	memories := filepath.Join(codex, "memories", "MEMORY.md")
	c.write(memories, "# 合成\n\n- CODEXNOTE\n")
	old := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
	c.must(os.Chtimes(memories, old, old))
	a := c.room(chatID(1), filepath.Join(c.home, "projects", "open"))
	a.project("一般專案")
	a.save("preference", "共用偏好", "SHAREDBODY")
	a.munin(0, "settings", "--confirm", "--set", "history_import=full")
	now := time.Now()
	talk := func(n int, dir, text string) {
		t.Helper()
		stamp := now.UTC().Format(time.RFC3339Nano)
		out := ""
		for _, line := range []map[string]any{
			{"type": "session_meta", "timestamp": stamp, "payload": map[string]any{"cwd": dir, "source": "cli"}},
			{"type": "response_item", "timestamp": stamp, "payload": map[string]any{"type": "message", "role": "user",
				"content": []any{map[string]any{"type": "input_text", "text": text}}}},
		} {
			data, err := json.Marshal(line)
			c.must(err)
			out += string(data) + "\n"
		}
		c.write(filepath.Join(codex, "sessions", "2026", "02", "03", "rollout-2026-02-03T00-00-00-"+chatID(n)+".jsonl"), out)
	}
	for kind, folder := range map[string]string{"codex-sessions": "sessions", "codex-memory": "memories"} {
		c.must(os.MkdirAll(filepath.Join(codex, folder), 0o700))
		a.munin(0, "memory-import-source", "--allow", kind, "--path", filepath.Join(codex, folder), "--confirm")
	}
	has(t, "沒有限制時匯入", a.munin(0, "memory-import"), "CODEXNOTE")

	// 三個受限的專案與一個隨拋對話，每個各有自己的標記。
	ids := map[string]string{}
	for i, level := range []string{"read-only", "isolated", "private"} {
		room := c.room(chatID(10+i), filepath.Join(c.home, "projects", level))
		ids[level] = room.project("合成專案 " + level)
		talk(20+i, room.dir, "CODEX-"+level)
		if level != "private" {
			a.munin(0, "memory-access", "--limit", "project:"+ids[level]+"="+level)
			continue
		}
		overview := filepath.Join("project-overviews", ids[level]+".md")
		c.write(filepath.Join(c.library(), "private", overview), "# 沒有條目註解的概覽\n") // 從未同步過，只能由位置得知
		c.must(os.Remove(filepath.Join(c.library(), overview)))
	}
	now = time.Now() // 限制開始之後
	for i, level := range []string{"read-only", "isolated"} {
		talk(20+i, filepath.Join(c.home, "projects", level), "CODEX-"+level)
	}
	talk(30, a.dir, "CODEX-open")
	talk(31, a.dir, "CODEX-ephemeral")
	thrown := chatroom{c, "", a.dir, []string{"CODEX_THREAD_ID=" + chatID(31), "MUNIN_EPHEMERAL=1"}}
	thrown.munin(1, "memory-write", "--basis", "requested", "--kind", "preference", "--scope", "global", "--title", "CODEX-ephemeral", "--body", "CODEX-ephemeral")

	listed := a.munin(0, "memory-import")
	has(t, "匯入", listed, "CODEX-open", "CODEX-private")
	barred := []string{"CODEX-read-only", "CODEX-isolated", "CODEX-ephemeral", "CODEXNOTE"} // 設有專案限制時，歸屬不明的原生記憶不匯入
	lacks(t, "匯入", listed, barred...)
	month := now.Format("2006-01") + ".md"
	has(t, "剛匯入時本機限定專案的索引", c.read(filepath.Join(c.library(), "private", "history", month)), ids["private"]) // 不靠之後的同步與匯入修正
	c.connect(private)
	c.enable()
	c.wake()
	c.sync()
	second.connect(private)

	index := c.read(filepath.Join(c.library(), "history", month))
	if n := strings.Count(index, "<!-- munin "); n != 1 {
		t.Errorf("共用的索引應只有一般對話，實際 %d 筆：\n%s", n, index)
	}
	has(t, "本機限定專案的索引", c.read(filepath.Join(c.library(), "private", "history", month)), ids["private"], "codex-chat:")
	kept := c.everywhere()
	for name := range kept {
		if strings.HasPrefix(name, ".codex") {
			delete(kept, name) // 平台自己保存的內容
		}
	}
	lacksAll(t, "這台電腦", kept, barred...)
	remote := objects(t, private)
	has(t, "遠端", remote, "SHAREDBODY", "codex-chat:")
	lacks(t, "遠端", remote, append(barred, "CODEX-private", ids["private"], ids["isolated"])...)
	lacksAll(t, "另一台電腦", second.everywhere(), append(barred, "CODEX-private", ids["private"], ids["isolated"])...)

	// 放寬之後，限制期間的對話仍不匯入，之後的照常匯入。原生記憶在限制以前就沒有再修改的可以匯入，修改過的不行。
	for _, level := range []string{"read-only", "isolated"} {
		a.munin(0, "memory-access", "--confirm", "--limit", "project:"+ids[level]+"=read-write")
	}
	now = time.Now().Add(2 * time.Second)
	talk(40, filepath.Join(c.home, "projects", "read-only"), "CODEX-later")
	listed = a.munin(0, "memory-import")
	has(t, "放寬後匯入", listed, "CODEX-later", "CODEXNOTE")
	lacks(t, "放寬後匯入", listed, barred[:3]...)
	c.write(memories, "# 合成\n\n- CODEXNOTE\n- CODEXEDITED\n")
	lacks(t, "放寬後匯入", a.munin(0, "memory-import"), "CODEXNOTE", "CODEXEDITED")
}

// 另一個對話以 --source 引用隔離專案的對話時不能保存。隔離以前已保存的不再提供，也不送到遠端與第二台，第二台引用同一個對話的也不接收。
func TestEntriesFromAnIsolatedChatStayPut(t *testing.T) {
	c, second, private := newComputer(t), newComputer(t), newRemote(t)
	hidden := c.room(chatID(1), filepath.Join(c.home, "projects", "hidden"))
	project := hidden.project("合成專案")
	hidden.talk("2026-02-03", "合成的對話")
	other := c.room(chatID(2), filepath.Join(c.home, "projects", "other"))
	other.project("一般專案")
	other.allow(".claude")
	other.munin(0, "memory-import")
	chat := historyID.FindString(c.read(filepath.Join(c.library(), "history", "2026-02.md")))
	first := other.save("decision", "由對話整理", "CITEDCHAT", "--source", chat)
	other.save("profile", "再引用一次", "CITEDTWICE", "--source", "memory:"+first)
	has(t, "隔離以前", other.munin(0, "memory-search", "CITED"), "CITEDCHAT", "CITEDTWICE")

	other.munin(0, "memory-access", "--limit", "project:"+project+"=isolated")
	before := files(t, c.library())
	for _, source := range []string{chat, chat + "@1-9", "claude:" + chatID(1), "claude-sessions:" + chatID(1), "memory:" + first} {
		for _, kind := range []string{"daily", "decision"} {
			basis := map[string]string{"daily": "handoff", "decision": "requested"}[kind]
			has(t, source, other.munin(1, "memory-write", "--basis", basis, "--kind", kind, "--scope", "global", "--title", "衍生", "--body", "CITEDNEW", "--source", source), "受限")
		}
	}
	if !maps.Equal(before, files(t, c.library())) {
		t.Error("拒絕之後記憶庫不應改變")
	}
	other.save("rule", "無關的項目", "UNRELATED")
	said := other.asks([]string{chat}, "CITED")
	lacksAll(t, "其他聊天室", said, "CITEDCHAT", "CITEDTWICE", "由對話整理", "再引用一次")
	c.connect(private)
	second.connect(private)
	b := second.room(chatID(3), filepath.Join(second.home, "projects", "other"))
	has(t, "第二台", b.munin(0, "memory-read"), "UNRELATED")
	lacks(t, "遠端", objects(t, private), "CITED")
	lacksAll(t, "第二台", second.everywhere(), "CITED")

	b.save("lesson", "另一台整理的", "FROMSECOND", "--level", "red", "--reason", "合成", "--confirm", "--source", "claude:"+chatID(1))
	second.sync()
	has(t, "遠端", objects(t, private), "FROMSECOND")
	c.sync()
	lacksAll(t, "這台的檔案", files(t, c.library(), ".git"), "FROMSECOND")
	other.munin(0, "memory-access", "--limit", "project:"+project+"=read-write", "--confirm")
	c.sync()
	has(t, "解除之後", other.munin(0, "memory-search", "--deep", "--budget", "100000", "CITED"), "CITEDCHAT", "CITEDTWICE")
	has(t, "解除之後的遠端", objects(t, private), "CITEDTWICE")
	has(t, "解除之後接收", other.munin(0, "memory-read"), "FROMSECOND")
}
