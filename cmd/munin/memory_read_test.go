package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"milktea-munin/memory"
	"milktea-munin/templates"
)

// item 產生一筆合成條目。extra 是接在共同欄位後的 JSON，例如教訓欄位。
func item(id int, title, kind, scope, status, extra, body string) string {
	return fmt.Sprintf("## %s\n<!-- munin {\"id\":\"m-%016x\",\"kind\":%q,\"scope\":[%s],\"sources\":[\"user:2026-01-05\"],\"status\":%q%s} -->\n%s\n\n",
		title, id, kind, scope, status, extra, body)
}

func lesson(id int, level, title, scope, body string) string {
	return item(id, title, "lesson", scope, "active",
		fmt.Sprintf(`,"level":%q,"reason":"%s的原因","time":"2026-01-06","exceptions":["%s的例外"]`, level, title, title), body)
}

func wantLacks(t *testing.T, out string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if strings.Contains(out, part) {
			t.Errorf("輸出不應含 %q：\n%s", part, out)
		}
	}
}

type readFixture struct{ home, library, a, b, idA, idB string }

// newReadFixture 建立甲乙專案、共同偏好與三級教訓，並把目前目錄切到甲。
func newReadFixture(t *testing.T) readFixture {
	t.Helper()
	f := readFixture{home: newUser(t)}
	memoryInit(t, exitOK)
	f.library = filepath.Join(f.home, "agents-memory")
	f.a = newProject(t, filepath.Join(f.home, "甲"), "甲")
	f.b = newProject(t, filepath.Join(f.home, "乙"), "乙")
	f.idA = idIn(t, munin(t, exitOK, "project-update", "--dir", f.a, "--summary", "甲簡介", "--progress", "甲進度"))
	f.idB = idIn(t, munin(t, exitOK, "project-update", "--dir", f.b, "--summary", "乙簡介", "--progress", "乙進度"))
	inA, inB := `"project:`+f.idA+`"`, `"project:`+f.idB+`"`
	f.add(t, "PREFERENCES.md", item(1, "回覆語言", "preference", `"global"`, "active", "", "使用繁體中文回覆。"))
	f.add(t, "RULES.md", item(2, "甲的限制", "rule", inA, "active", "", "甲只支援單機。"))
	f.add(t, "RULES.md", item(3, "乙的限制", "rule", inB, "active", "", "乙只支援雲端。"))
	f.add(t, "lessons/red/data.md", lesson(4, "red", "不改正式資料", inA, "先在副本驗證。"))
	f.add(t, "lessons/red/data.md", lesson(5, "red", "乙的紅燈", inB, "乙禁止事項。"))
	f.add(t, "lessons/orange/deploy.md", lesson(6, "orange", "部署前先備份", `"global"`, "確認備份可以還原。"))
	f.add(t, "lessons/yellow/ui.md", lesson(7, "yellow", "表格欄位", `"global"`, "欄位過多時分頁。"))
	f.add(t, "decisions/db.md", item(8, "選用資料庫", "decision", inA, "active", "", "選用單檔資料庫，因為部署簡單。"))
	f.add(t, "decisions/db.md", item(9, "乙的資料庫", "decision", inB, "active", "", "乙選用叢集資料庫。"))
	f.add(t, "history/2025.md", item(10, "舊聊天", "history", `"global"`, "active", "", "舊聊天提到資料庫的閒談。"))
	t.Chdir(f.a)
	return f
}

func (f readFixture) add(t *testing.T, name, text string) {
	t.Helper()
	path := filepath.Join(f.library, filepath.FromSlash(name))
	old, _ := os.ReadFile(path)
	content := string(old)
	if content != "" {
		content = strings.TrimRight(content, "\n") + "\n\n"
	}
	write(t, path, content+text)
}

func TestNewConversationGetsOnlyTheBackgroundItNeeds(t *testing.T) {
	f := newReadFixture(t)
	before := snapshot(t, f.home)
	out := munin(t, exitOK, "memory-read")
	wantContains(t, out, "回覆語言", "使用繁體中文回覆。", "甲只支援單機。", "甲簡介", "甲進度",
		"[紅燈] 不改正式資料", "先在副本驗證。", "範圍 本專案", "原因 不改正式資料的原因", "來源 user:2026-01-05",
		"時間 2026-01-06", "例外 不改正式資料的例外", "狀態 有效")
	wantLacks(t, out, "乙", "備份可以還原", "欄位過多", "單檔資料庫", "舊聊天", "必要規則不完整")
	if n := memory.EstimateTokens(out); n > memory.BackgroundBudget {
		t.Errorf("初載估算 %d，超過 %d：\n%s", n, memory.BackgroundBudget, out)
	}
	wantSame(t, before, snapshot(t, f.home)) // 讀取不寫入任何資料
}

func TestRedLessonsAreNeverCutAndOthersStayWithinBudget(t *testing.T) {
	f := newReadFixture(t)
	long := strings.Repeat("禁止直接覆寫正式資料。", 60) + "結尾標記"
	f.add(t, "lessons/red/long.md", lesson(20, "red", "很長的紅燈", `"global"`, long))
	out := munin(t, exitOK, "memory-read")
	wantContains(t, out, long, "先在副本驗證。")
	wantContains(t, out, "含共同規則", "甲的限制", "先以 munin memory-search 補讀") // 紅燈用完額度時指出未載入的規則

	// 沒有紅燈擠壓時，一般內容守住額度並列出未載入的標題。
	os.Remove(filepath.Join(f.library, "lessons", "red", "long.md"))
	for i := range 30 {
		f.add(t, "PREFERENCES.md", item(100+i, fmt.Sprintf("偏好%d", i), "preference", `"global"`, "active", "", strings.Repeat("內容", 15)))
	}
	out = munin(t, exitOK, "memory-read")
	wantContains(t, out, "甲只支援單機。", "未載入", "memory-search")
	if n := memory.EstimateTokens(out); n > memory.BackgroundBudget {
		t.Errorf("初載估算 %d，超過 %d：\n%s", n, memory.BackgroundBudget, out)
	}

	// 實驗額度只影響這一次。
	if big := munin(t, exitOK, "memory-read", "--budget", "2000"); memory.EstimateTokens(big) <= memory.BackgroundBudget {
		t.Error("--budget 沒有作用")
	}
	if again := munin(t, exitOK, "memory-read"); again != out {
		t.Error("實驗額度影響了日常預設")
	}
	munin(t, exitUsage, "memory-read", "--budget", "0")
}

func TestHandwrittenRulesAreUsedByLocation(t *testing.T) {
	f := newReadFixture(t)
	write(t, filepath.Join(f.library, "lessons", "red", "手寫.md"), "\ufeff# 不外寄名單\r\n\r\n名單只留本機。\r\n")
	write(t, filepath.Join(f.library, "private", "lessons", "red", "本機.md"), "## 本機紅燈\n只在這台適用。\n")
	write(t, filepath.Join(f.library, "RULES.md"), "# 共同規則\n- 先說結論\n")
	write(t, filepath.Join(f.library, "project-overviews", f.idB+".md"), "手寫的別案內容\n")
	out := munin(t, exitOK, "memory-read")
	wantContains(t, out, "[紅燈] 不外寄名單", "名單只留本機。", "[紅燈] 本機紅燈", "先說結論")
	wantLacks(t, out, "手寫的別案內容", "\r")
}

func TestMissingRulesAskForConfirmationBeforeRiskyWork(t *testing.T) {
	const ask = "先向使用者說明"
	f := newReadFixture(t)
	wantLacks(t, munin(t, exitOK, "memory-read"), ask)

	broken := filepath.Join(f.library, "lessons", "red", "broken.md")
	for name, damage := range map[string]func(){
		"註解損壞": func() { write(t, broken, "## 壞掉的紅燈\n<!-- munin {\"id\": -->\n不可外流的正文\n") },
		"狀態無法辨識": func() {
			write(t, broken, strings.Replace(lesson(30, "red", "壞掉的紅燈", `"global"`, "正文"), `"active"`, `"actve"`, 1))
		},
		"等級無法辨識": func() { write(t, broken, lesson(30, "rde", "壞掉的紅燈", `"global"`, "正文")) },
		"範圍無法辨識": func() { write(t, broken, lesson(30, "red", "壞掉的紅燈", `"projct:p-x"`, "正文")) },
		"編碼錯誤":   func() { write(t, broken, "## \xff\xfe\n") },
		"連結失效": func() {
			if os.Symlink(filepath.Join(f.home, "不存在"), broken) != nil {
				t.Skip("無法建立符號連結")
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			damage()
			defer os.Remove(broken)
			out := munin(t, exitOK, "memory-read")
			wantContains(t, out, ask, "不改正式資料") // 其他紅燈照常提供
			wantLacks(t, out, "不可外流的正文")
		})
	}

	rules := filepath.Join(f.library, "RULES.md")
	os.Remove(rules)
	wantContains(t, munin(t, exitOK, "memory-read"), ask, "RULES.md")
	os.Rename(f.library, f.library+"-moved")
	wantContains(t, munin(t, exitFailed, "memory-read"), ask, "目前無法讀取")
}

func TestUnknownContextIsStatedNotGuessed(t *testing.T) {
	f := newReadFixture(t)
	f.add(t, "lessons/red/data.md", lesson(40, "red", "資料庫領域紅燈", `"domain:database"`, "領域正文。"))
	f.add(t, "lessons/red/data.md", lesson(41, "red", "平台紅燈", `"ai:codex"`, "平台正文。"))
	f.add(t, "PREFERENCES.md", item(42, "平台偏好", "preference", `"ai:codex"`, "active", "", "平台偏好正文。"))

	// 領域與平台未提供時，紅燈照樣提供並標明範圍，一般偏好不猜。
	out := munin(t, exitOK, "memory-read")
	wantContains(t, out, "領域正文。", "範圍 domain:database", "平台正文。")
	wantLacks(t, out, "平台偏好正文。")
	wantContains(t, munin(t, exitOK, "memory-read", "--ai", "codex", "--budget", "1000"), "平台正文。", "平台偏好正文。")
	out = munin(t, exitOK, "memory-read", "--ai", "claude", "--domain", "web")
	wantLacks(t, out, "平台正文。", "領域正文。")
	wantContains(t, out, "1 筆紅燈限定其他領域")
	wantContains(t, munin(t, exitOK, "memory-read", "--domain", "Database"), "領域正文。")

	// 無法辨識專案時不載入任何專案內容，並說明缺口。
	t.Chdir(newProject(t, filepath.Join(f.home, "別處", "甲"), "同名"))
	out = munin(t, exitOK, "memory-read", "--budget", "1000")
	wantContains(t, out, "無法辨識目前專案", "先向使用者說明", "使用繁體中文回覆。")
	wantLacks(t, out, "先在副本驗證。", "乙禁止事項。", "單機", "雲端")
	wantLacks(t, munin(t, exitOK, "memory-read", "--project", "none"), "先在副本驗證。", "先向使用者說明")
	wantContains(t, munin(t, exitOK, "memory-read", "--project", f.idA), "先在副本驗證。")
}

func TestOldConversationSeesChangesOnlyWhenItReads(t *testing.T) {
	f := newReadFixture(t)
	first := munin(t, exitOK, "memory-read")
	path := filepath.Join(f.library, "PREFERENCES.md")
	data, _ := os.ReadFile(path)
	write(t, path, strings.Replace(string(data), "使用繁體中文回覆。", "改用英文回覆。", 1))
	wantContains(t, first, "使用繁體中文回覆。")
	wantContains(t, munin(t, exitOK, "memory-read"), "改用英文回覆。")

	// 授權收緊後的下一次讀取立即生效，專案由工作目錄辨識。
	memoryAccess(t, exitOK, "--limit", "project:"+f.idA+"=isolated")
	for _, args := range [][]string{{"memory-read"}, {"memory-check"}, {"memory-search", "資料庫"}} {
		out := munin(t, exitFailed, args...)
		wantContains(t, out, "受限")
		wantLacks(t, out, "單檔", "單機", f.idA)
	}
	t.Chdir(f.b)
	wantLacks(t, munin(t, exitOK, "memory-search", "--deep", "資料庫"), "單檔")
}

func TestIsolatedProjectNamesAreNotRevealedByDamage(t *testing.T) {
	f := newReadFixture(t)
	write(t, filepath.Join(f.library, "decisions", "乙案代號.md"), "## 壞\n<!-- munin {\"id\": -->\n")
	wantContains(t, munin(t, exitOK, "memory-read"), "decisions/乙案代號.md")
	memoryAccess(t, exitOK, "--limit", "project:"+f.idB+"=isolated")
	out := munin(t, exitOK, "memory-read")
	wantContains(t, out, "decisions")
	wantLacks(t, out, "乙案代號", f.idB)
}

func TestCautionLessonsAreCheckedBeforeActing(t *testing.T) {
	f := newReadFixture(t)
	out := munin(t, exitOK, "memory-check")
	wantContains(t, out, "[橘燈] 部署前先備份", "確認備份可以還原。", "原因 部署前先備份的原因", "例外 部署前先備份的例外", "[紅燈] 不改正式資料")
	wantLacks(t, out, "乙", "欄位過多", "使用繁體中文回覆。")

	// 已在對話中的內容不重送，內容改變後會再提供。
	version := regexp.MustCompile(`版本 ([0-9a-f]{8})`).FindStringSubmatch(out[strings.Index(out, "[橘燈]"):])[1]
	out = munin(t, exitOK, "memory-check", "--known", version)
	wantLacks(t, out, "確認備份可以還原。")
	wantContains(t, out, "1 筆已在對話中")
	f.add(t, "lessons/orange/deploy.md", "補充：先通知使用者。\n")
	wantContains(t, munin(t, exitOK, "memory-check", "--known", version), "先通知使用者")

	// 與操作相關的先提供，超出額度的列出標題。
	for i := range 20 {
		f.add(t, "lessons/orange/a.md", lesson(50+i, "orange", fmt.Sprintf("橘燈%d", i), `"global"`, strings.Repeat("檢查", 20)))
	}
	out = munin(t, exitOK, "memory-check", "部署")
	wantContains(t, out, "確認備份可以還原。", "未顯示", "--known")
	if n := memory.EstimateTokens(out); n > memory.LookupBudget {
		t.Errorf("操作前檢查估算 %d", n)
	}
}

func TestOldDecisionsAreFoundByShortChineseTerms(t *testing.T) {
	f := newReadFixture(t)
	before := snapshot(t, f.home)
	out := munin(t, exitOK, "memory-search", "資料庫")
	path := filepath.Join(f.library, "decisions", "db.md")
	data, _ := os.ReadFile(path)
	version := memory.ParseDocument(data).Entries()[0].Version()
	wantContains(t, out, "選用單檔資料庫", "decisions/db.md", "m-0000000000000008", "版本 "+version, "來源 user:2026-01-05", "狀態 有效",
		"1 筆", "--deep")
	wantLacks(t, out, "乙", "閒談", "使用繁體中文回覆。", "單機")
	wantSame(t, before, snapshot(t, f.home))

	wantContains(t, munin(t, exitOK, "memory-search", "分頁"), "[黃燈] 表格欄位", "原因 表格欄位的原因")
	wantContains(t, munin(t, exitOK, "memory-search", "m-0000000000000008"), "選用單檔資料庫")
	wantContains(t, munin(t, exitOK, "memory-search", "--deep", "資料庫"), "單檔", "閒談")
	wantContains(t, munin(t, exitOK, "memory-search", "--known", version, "資料庫"), "已在對話中")
	wantContains(t, munin(t, exitOK, "memory-search", "不存在的詞"), "沒有找到", "不要推測過去的決定")

	// 符合全部關鍵詞的優先，只符合部分的不送入正文。
	f.add(t, "decisions/db.md", item(60, "備援", "decision", `"global"`, "active", "", "部署到兩個地點。"))
	out = munin(t, exitOK, "memory-search", "部署", "資料庫")
	wantContains(t, out, "單檔", "只符合部分關鍵詞")
	wantLacks(t, out, "兩個地點")

	// 極短的英文詞須為完整詞。
	f.add(t, "decisions/db.md", item(61, "English", "decision", `"global"`, "active", "", "email the main list"))
	wantContains(t, munin(t, exitOK, "memory-search", "AI"), "沒有找到")

	munin(t, exitUsage, "memory-search")
	munin(t, exitUsage, "memory-search", "  ")
	wantContains(t, munin(t, exitUsage, "memory-search", "資料庫", "--deep"), "關鍵詞之前")
}

func TestArchivedAndPendingEntriesNeedAnExplicitLookup(t *testing.T) {
	f := newReadFixture(t)
	f.add(t, "archive/old.md", item(70, "舊快取", "decision", `"global"`, "archived", "", "舊的快取做法。"))
	f.add(t, "lessons/red/data.md", item(71, "待定紅燈", "lesson", `"global"`, "pending", `,"level":"red"`, "快取待確認做法。"))
	wantLacks(t, munin(t, exitOK, "memory-read"), "快取", "必要規則不完整")
	out := munin(t, exitOK, "memory-search", "快取")
	wantContains(t, out, "2 筆", "--deep")
	wantLacks(t, out, "做法。")
	wantContains(t, munin(t, exitOK, "memory-search", "--deep", "快取"), "狀態 已封存", "狀態 待確認", "archive/old.md")
}

func TestLookupStopsAtTheBudgetAndCanContinue(t *testing.T) {
	f := newReadFixture(t)
	for i := range 12 {
		f.add(t, "decisions/many.md", item(80+i, fmt.Sprintf("佈景%02d", i), "decision", `"global"`, "active", "", strings.Repeat("佈景說明", 12)))
	}
	shown := map[string]bool{}
	args := []string{"memory-search"}
	for range 12 {
		out := munin(t, exitOK, append(args, "佈景")...)
		if n := memory.EstimateTokens(out); n > memory.LookupBudget {
			t.Fatalf("補讀估算 %d，超過 %d", n, memory.LookupBudget)
		}
		for _, id := range regexp.MustCompile(`m-[0-9a-f]{16}`).FindAllString(out, -1) {
			if shown[id] {
				t.Fatalf("重送 %s", id)
			}
			shown[id] = true
		}
		for _, v := range versionID.FindAllString(out, -1) {
			args = append(args, "--known", v[:8])
		}
		if !strings.Contains(out, "未顯示") {
			break
		}
	}
	if len(shown) != 12 {
		t.Errorf("只能讀到 %d 筆，應為 12", len(shown))
	}

	// 相關程度較高的放不下時就停止，不跳過它改放後面較短的內容。
	f.add(t, "decisions/order.md", item(95, "佈局甲", "decision", `"global"`, "active", "", "短。"))
	f.add(t, "decisions/order.md", item(96, "佈局乙", "decision", `"global"`, "active", "", strings.Repeat("說明", 250)))
	f.add(t, "decisions/order.md", item(97, "其他", "decision", `"global"`, "active", "", "佈局的瑣事。"))
	out := munin(t, exitOK, "memory-search", "佈局")
	wantContains(t, out, "短。", "2 筆未顯示，需要時以相同命令加上 --known <版本> 續讀：佈局乙")
	wantLacks(t, out, "瑣事")

	// 過長的原文只取關鍵詞附近，並指出全文位置。
	long := strings.Repeat("無關段落。\n", 400) + "關鍵結論：採用離線優先。\n" + strings.Repeat("其他段落。\n", 400)
	f.add(t, "decisions/long.md", item(99, "長文", "decision", `"global"`, "active", "", long))
	out = munin(t, exitOK, "memory-search", "離線優先")
	wantContains(t, out, "關鍵結論：採用離線優先。", "節錄", filepath.Join(f.library, "decisions", "long.md"))
	if n := memory.EstimateTokens(out); n > memory.LookupBudget {
		t.Errorf("節錄估算 %d", n)
	}
	f.add(t, "lessons/red/data.md", lesson(98, "red", "離線優先紅燈", `"global"`, long))
	wantContains(t, munin(t, exitOK, "memory-search", "離線優先"), strings.TrimSpace(long)) // 紅燈不節錄
}

// 指引是交給平台接入使用的文字，提到的命令都要存在。
func TestGuidanceMentionsOnlyExistingCommands(t *testing.T) {
	found := regexp.MustCompile("munin ([a-z]+-[a-z]+)").FindAllStringSubmatch(templates.MemoryGuidance, -1)
	if len(found) == 0 {
		t.Fatal("指引沒有任何命令")
	}
	for _, match := range found {
		if _, ok := commands[match[1]]; !ok {
			t.Errorf("指引提到不存在的命令 %s", match[1])
		}
	}
}

func TestRedLessonsSurviveUnusualFiles(t *testing.T) {
	f := newReadFixture(t)
	red := filepath.Join(f.library, "lessons", "red")
	write(t, filepath.Join(red, "一行.md"), "# 不可刪除名單\n")
	write(t, filepath.Join(red, "多筆.md"), "# 紅燈清單\n\n## 不可直接退款\n")
	f.add(t, "RULES.md", item(90, "種類寫錯", "ruel", `"global"`, "active", "", "仍要遵守。"))
	outside := filepath.Join(f.home, "outside")
	write(t, filepath.Join(outside, "lessons", "deep.md"), "連結內的教訓\n")
	if os.Symlink(outside, filepath.Join(red, "linked")) != nil || os.Symlink(f.library, filepath.Join(red, "loop")) != nil {
		t.Skip("無法建立符號連結")
	}
	out := munin(t, exitOK, "memory-read", "--budget", "1000")
	wantContains(t, out, "[紅燈] 不可刪除名單", "[紅燈] 不可直接退款", "仍要遵守。", "連結內的教訓")
	wantLacks(t, out, "紅燈清單", "必要規則不完整")
	if strings.Count(out, "不可刪除名單") != 1 {
		t.Errorf("同一教訓重複載入：\n%s", out)
	}
}

func TestReadingStopsWhenMemoryIsDisabled(t *testing.T) {
	f := newReadFixture(t)
	path := filepath.Join(f.home, ".munin", "config.json")
	data, _ := os.ReadFile(path)
	write(t, path, strings.Replace(string(data), `"memory_enabled": true`, `"memory_enabled": false`, 1))
	wantLacks(t, munin(t, exitFailed, "memory-read"), "繁體中文")
}
