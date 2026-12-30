package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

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
		if strings.Contains(slashed(out), slashed(part)) {
			t.Errorf("輸出不應含 %q：\n%s", part, out)
		}
	}
}

type readFixture struct{ home, library, a, b, idA, idB string }

// fixIdentities 把兩個專案與概覽條目的隨機識別換成固定的。識別的寫法會影響估算，隨機時剛好在額度邊界的結果每次不同。
func (f *readFixture) fixIdentities(t *testing.T) {
	t.Helper()
	fixed := []string{"p-aa00aa00aa00aa00", "p-bb11bb11bb11bb11"}
	swap := strings.NewReplacer(f.idA, fixed[0], f.idB, fixed[1])
	overviews := filepath.Join(f.library, "project-overviews")
	for i, id := range []string{f.idA, f.idB} {
		data, err := os.ReadFile(filepath.Join(overviews, id+".md"))
		if err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(overviews, fixed[i]+".md"), anyEntryID.ReplaceAllString(swap.Replace(string(data)), fmt.Sprintf("m-%016x", 0xaa00+i)))
		if err := os.Remove(filepath.Join(overviews, id+".md")); err != nil {
			t.Fatal(err)
		}
	}
	config := filepath.Join(f.home, ".munin", "config.json")
	data, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	write(t, config, swap.Replace(string(data)))
	daily, _ := filepath.Glob(filepath.Join(f.library, "daily", "*.md"))
	for i, path := range daily {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		n := 0xdd00 + i<<4
		write(t, path, anyEntryID.ReplaceAllStringFunc(swap.Replace(string(data)), func(string) string { n++; return fmt.Sprintf("m-%016x", n) }))
	}
	f.idA, f.idB = fixed[0], fixed[1]
}

// newReadFixture 建立甲乙專案、共同偏好與三級教訓，識別都固定，並把目前目錄切到甲。
func newReadFixture(t *testing.T) readFixture {
	t.Helper()
	f := readFixture{home: newUser(t)}
	memoryInit(t, exitOK)
	f.library = filepath.Join(f.home, "agents-memory")
	f.a = newProject(t, filepath.Join(f.home, "甲"), "甲")
	f.b = newProject(t, filepath.Join(f.home, "乙"), "乙")
	f.idA = idIn(t, munin(t, exitOK, "project-update", "--dir", f.a, "--summary", "甲簡介", "--progress", "甲進度"))
	f.idB = idIn(t, munin(t, exitOK, "project-update", "--dir", f.b, "--summary", "乙簡介", "--progress", "乙進度"))
	f.fixIdentities(t)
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
	long := strings.Repeat("禁止直接覆寫正式資料。", 180) + "結尾標記"
	f.add(t, "lessons/red/long.md", lesson(20, "red", "很長的紅燈", `"global"`, long))
	out := munin(t, exitOK, "memory-read")
	wantContains(t, out, long, "先在副本驗證。")
	wantContains(t, out, "含共同規則", "甲的限制", "先以 munin memory-search 補讀") // 紅燈用完額度時指出未載入的規則

	// 沒有紅燈擠壓時，一般內容守住額度並列出未載入的標題。
	os.Remove(filepath.Join(f.library, "lessons", "red", "long.md"))
	for i := range 30 {
		f.add(t, "PREFERENCES.md", item(100+i, fmt.Sprintf("偏好%d", i), "preference", `"global"`, "active", "", strings.Repeat("內容", 15)))
		if i != 19 && i != 29 { // 20 筆與 30 筆都要守住額度
			continue
		}
		out = munin(t, exitOK, "memory-read")
		wantContains(t, out, "甲只支援單機。", "未載入", "memory-search")
		if n := memory.EstimateTokens(out); n > memory.BackgroundBudget {
			t.Errorf("%d 筆偏好時初載估算 %d，超過 %d：\n%s", i+1, n, memory.BackgroundBudget, out)
		}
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
	// 歸屬不明須由使用者決定，宣告不能代替。確定不在任何專案時宣告才生效。
	for _, project := range []string{"none", f.idA} {
		if got := munin(t, exitOK, "memory-read", "--budget", "1000", "--project", project); got != out {
			t.Errorf("宣告 %s 改變了歸屬不明時的結果：\n%s", project, got)
		}
	}
	t.Chdir(t.TempDir())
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
	wantContains(t, out, "1 筆依 --known 略過")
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
	wantContains(t, munin(t, exitOK, "memory-search", "--known", version, "資料庫"), "依 --known 略過")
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
		f.add(t, "decisions/many.md", item(80+i, fmt.Sprintf("佈景%02d", i), "decision", `"global"`, "active", "", strings.Repeat("佈景說明", 36)))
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
	f.add(t, "decisions/order.md", item(96, "佈局乙", "decision", `"global"`, "active", "", strings.Repeat("說明", 750)))
	f.add(t, "decisions/order.md", item(97, "其他", "decision", `"global"`, "active", "", "佈局的瑣事。"))
	out := munin(t, exitOK, "memory-search", "佈局")
	wantContains(t, out, "短。", "2 筆未顯示，需要時以相同命令加上 --known <版本> 續讀：佈局乙")
	wantLacks(t, out, "瑣事")

	// 過長的原文只取關鍵詞附近，並指出全文位置。
	long := strings.Repeat("無關段落。\n", 400) + "關鍵結論：採用離線優先。\n" + strings.Repeat("其他段落。\n", 400)
	f.add(t, "decisions/long.md", item(99, "長文", "decision", `"global"`, "active", "", long))
	out = munin(t, exitOK, "memory-search", "離線優先")
	wantContains(t, out, "關鍵結論：採用離線優先。", "節錄", "--continue")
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
	inside := filepath.Join(f.library, "notes")
	write(t, filepath.Join(inside, "lessons", "deep.md"), "連結內的教訓\n")
	if os.Symlink(inside, filepath.Join(red, "linked")) != nil || os.Symlink(f.library, filepath.Join(red, "loop")) != nil {
		t.Skip("無法建立符號連結")
	}
	out := munin(t, exitOK, "memory-read", "--budget", "1000")
	wantContains(t, out, "[紅燈] 不可刪除名單", "[紅燈] 不可直接退款", "仍要遵守。", "連結內的教訓")
	wantLacks(t, out, "紅燈清單", "必要規則不完整")
	if strings.Count(out, "不可刪除名單") != 1 {
		t.Errorf("同一教訓重複載入：\n%s", out)
	}
}

func TestReadingNeedsMemoryToBeEnabled(t *testing.T) {
	f := newReadFixture(t)
	path := filepath.Join(f.home, ".munin", "config.json")
	for _, config := range []string{
		fmt.Sprintf(`{"data_root": %q}`, f.library), // 只啟用 Requirement
		fmt.Sprintf(`{"data_root": %q, "memory_enabled": false}`, f.library),
	} {
		write(t, path, config)
		for _, args := range [][]string{{"memory-read"}, {"memory-check"}, {"memory-search", "資料庫"}} {
			out := munin(t, exitFailed, args...)
			wantContains(t, out, "尚未啟用 Memory", "先向使用者說明")
			wantLacks(t, out, "繁體中文", "單檔")
		}
	}
}

// 平台與領域未提供時，共同規則標明範圍後提供，其他背景只列標題。
func TestRulesWithUnknownScopeAreNotSkippedSilently(t *testing.T) {
	f := newReadFixture(t)
	f.add(t, "RULES.md", item(200, "資料庫規則", "rule", `"domain:database"`, "active", "", "正式庫禁止刪表。"))
	f.add(t, "PREFERENCES.md", item(201, "影片偏好", "preference", `"domain:video"`, "active", "", "影片偏好正文。"))
	out := munin(t, exitOK, "memory-read")
	wantContains(t, out, "正式庫禁止刪表。", "範圍 domain:database", "影片偏好")
	wantLacks(t, out, "影片偏好正文。")
	wantContains(t, munin(t, exitOK, "memory-check", "刪表"), "正式庫禁止刪表。")
	wantLacks(t, munin(t, exitOK, "memory-check", "--domain", "web", "刪表"), "正式庫禁止刪表。")
	wantLacks(t, munin(t, exitOK, "memory-check", "部署"), "正式庫禁止刪表。")
	wantContains(t, templates.MemoryGuidance, "--domain")
}

var continuation = regexp.MustCompile(`--continue ([0-9a-f]{8}:\d+)`)

// readToEnd 依輸出的指示續讀，回傳全部內容。每次都守住補讀額度。
func readToEnd(t *testing.T, out string) string {
	t.Helper()
	all := out
	for range 50 {
		next := continuation.FindStringSubmatch(out)
		if next == nil {
			return all
		}
		out = munin(t, exitOK, "memory-search", "--continue", next[1])
		if n := memory.EstimateTokens(out); n > memory.LookupBudget {
			t.Fatalf("續讀估算 %d", n)
		}
		all += out
	}
	t.Fatal("續讀沒有結束")
	return ""
}

func numbered(prefix string, n int) (lines []string) {
	for i := range n {
		lines = append(lines, fmt.Sprintf("- %s第%03d條要遵守。", prefix, i))
	}
	return lines
}

func TestLongEntriesAreReadInFullWithoutOpeningTheFile(t *testing.T) {
	f := newReadFixture(t)
	ruleLines, decisionLines := numbered("規則", 240), numbered("快取決策", 240)
	inA, inB := `"project:`+f.idA+`"`, `"project:`+f.idB+`"`
	write(t, filepath.Join(f.library, "RULES.md"), item(210, "甲長規則", "rule", inA, "active", "", strings.Join(ruleLines, "\n"))+
		item(211, "乙規則", "rule", inB, "active", "", "乙機密正文"))
	f.add(t, "decisions/c.md", item(212, "長決策", "decision", inA, "active", "", strings.Join(decisionLines, "\n"))+
		item(213, "乙決策", "decision", inB, "active", "", "乙機密正文"))
	memoryAccess(t, exitOK, "--limit", "project:"+f.idB+"=isolated")
	for _, c := range []struct {
		args  []string
		lines []string
	}{{[]string{"memory-read"}, ruleLines}, {[]string{"memory-search", "快取決策"}, decisionLines}} {
		out := munin(t, exitOK, c.args...)
		wantContains(t, out, "節錄")
		wantLacks(t, out, f.library)
		if versionID.MatchString(out) {
			t.Errorf("節錄不應提供可用於寫入的完整版本：\n%s", out)
		}
		all := readToEnd(t, out)
		wantContains(t, all, c.lines...)
		if !versionID.MatchString(all) {
			t.Error("讀完後應提供完整版本，供寫入時比對")
		}
		wantLacks(t, all, "乙")
	}

	// 續讀每次重新核對內容與授權。
	next := continuation.FindStringSubmatch(munin(t, exitOK, "memory-search", "快取決策"))[1]
	f.add(t, "decisions/c.md", item(214, "別筆", "decision", inA, "active", "", "無關"))
	wantContains(t, munin(t, exitOK, "memory-search", "--continue", next), "快取決策")
	path := filepath.Join(f.library, "decisions", "c.md")
	data, _ := os.ReadFile(path)
	write(t, path, strings.Replace(string(data), "第000條", "第零條", 1))
	wantContains(t, munin(t, exitOK, "memory-search", "--continue", next), "重新查找")
	for _, bad := range []string{"", "abc", "1234567:0", "12345678:-1", "12345678"} {
		munin(t, exitUsage, "memory-search", "--continue", bad)
	}
	munin(t, exitUsage, "memory-search", "--continue", next, "快取")
	wantContains(t, munin(t, exitOK, "memory-search", "--continue", continuation.FindStringSubmatch(munin(t, exitOK, "memory-search", "快取決策"))[1]+"999"), "重新查找")

	// 沒有換行的長內容同樣能讀完。
	f.add(t, "decisions/one.md", item(215, "單行", "rule", inA, "active", "", "單行開頭"+strings.Repeat("文", 4500)+"單行結尾"))
	all := readToEnd(t, munin(t, exitOK, "memory-search", "單行"))
	wantContains(t, all, "單行開頭", "已到結尾")
	if n := strings.Count(all, "文"); n != 4500 { // 片段可能切在任何字之間，以字數確認沒有遺漏或重複
		t.Errorf("讀到 %d 字，應為 4500", n)
	}
}

func TestOversizedCautionLessonCanBeReadInFull(t *testing.T) {
	f := newReadFixture(t)
	lines := numbered("上線檢查", 360)
	write(t, filepath.Join(f.library, "lessons", "orange", "long.md"), "# 上線檢查\n"+strings.Join(lines, "\n")+"\n")
	out := munin(t, exitOK, "memory-check", "上線")
	wantContains(t, out, "[橘燈] 上線檢查", lines[0], "操作前")
	wantContains(t, readToEnd(t, out), lines...)
}

func TestLongHandwrittenPreferencesStartInTheBackground(t *testing.T) {
	f := newReadFixture(t)
	lines := numbered("偏好", 180)
	write(t, filepath.Join(f.library, "PREFERENCES.md"), "# 長期偏好\n"+strings.Join(lines, "\n")+"\n")
	out := munin(t, exitOK, "memory-read")
	wantContains(t, out, lines[0], "節錄")
	if n := memory.EstimateTokens(out); n > memory.BackgroundBudget {
		t.Errorf("初載估算 %d", n)
	}
	wantContains(t, readToEnd(t, out), lines...)
}

func TestUngradedHandwrittenLessonIsReported(t *testing.T) {
	f := newReadFixture(t)
	write(t, filepath.Join(f.library, "lessons", "red.md"), "禁止刪除名單\n")
	for _, name := range []string{"memory-read", "memory-check"} {
		wantContains(t, munin(t, exitOK, name), "lessons/red.md", "等級", "先向使用者說明")
	}
}

func TestLinksCannotWidenWhatIsRead(t *testing.T) {
	f := newReadFixture(t)
	outside := filepath.Join(f.home, "outside")
	write(t, filepath.Join(outside, "note.txt"), "樣本庫外檔案")
	write(t, filepath.Join(outside, "dir", "a.md"), "樣本庫外目錄")
	write(t, filepath.Join(f.library, ".trash", "a.md"), "樣本隔離復原")
	f.add(t, "archive/old.md", item(220, "樣本封存", "decision", `"global"`, "active", "", "樣本封存正文"))
	f.add(t, "history/old.md", item(221, "樣本歷史", "history", `"global"`, "active", "", "樣本歷史正文"))
	write(t, filepath.Join(f.library, "project-overviews", f.idB+".md"), "樣本乙手寫\n\n## 壞\n<!-- munin {\"id\": -->\n")
	write(t, filepath.Join(f.library, "notes", "red.md"), "## 樣本紅燈\n庫內連結正文\n")
	links := filepath.Join(f.library, "lessons", "red")
	for name, target := range map[string]string{
		"file.md": filepath.Join(outside, "note.txt"), "dir": filepath.Join(outside, "dir"),
		"trash.md": filepath.Join(f.library, ".trash", "a.md"), "archived.md": filepath.Join(f.library, "archive", "old.md"),
		"past": filepath.Join(f.library, "history"), "other.md": filepath.Join(f.library, "project-overviews", f.idB+".md"),
		"kept.md": filepath.Join(f.library, "notes", "red.md"),
	} {
		if os.Symlink(target, filepath.Join(links, name)) != nil {
			t.Skip("無法建立符號連結")
		}
	}
	for _, args := range [][]string{{"memory-read"}, {"memory-check"}, {"memory-search", "樣本"}} {
		out := munin(t, exitOK, args...)
		wantContains(t, out, "[紅燈] 樣本紅燈", "庫內連結正文", "連結", "先向使用者說明")
		wantLacks(t, out, "樣本庫外", "樣本隔離", "封存正文", "歷史正文", "樣本乙", "other.md")
	}
	out := munin(t, exitOK, "memory-search", "--deep", "--budget", "3000", "樣本")
	wantContains(t, out, "封存正文", "歷史正文", "狀態 已封存")
	wantLacks(t, out, "樣本庫外", "樣本隔離", "樣本乙")
}

func TestHistoryFolderNeedsAnExplicitLookupWhateverTheKind(t *testing.T) {
	f := newReadFixture(t)
	f.add(t, "history/old.md", item(230, "歷史決策", "decision", `"global"`, "active", "", "歷史樣本"))
	out := munin(t, exitOK, "memory-search", "歷史樣本")
	wantContains(t, out, "1 筆在封存、待確認或歷史索引中相符")
	wantLacks(t, out, "歷史決策")
	wantContains(t, munin(t, exitOK, "memory-search", "--deep", "歷史樣本"), "歷史決策")
}

// 候選數增加時，耗時不可平方成長。
func TestManyBackgroundCandidatesStayFast(t *testing.T) {
	f := newReadFixture(t)
	measure := func(n int) time.Duration {
		var text strings.Builder
		for i := range n {
			fmt.Fprintf(&text, "## 情境%d\n內容\n\n", i)
		}
		write(t, filepath.Join(f.library, "preferences", "large.md"), text.String())
		write(t, filepath.Join(f.library, "lessons", "red", "large.md"), text.String())
		start := time.Now()
		munin(t, exitOK, "memory-read")
		return time.Since(start)
	}
	small, large := measure(1000), measure(10000)
	if large > 40*small && large > time.Second {
		t.Errorf("1,000 筆 %v，10,000 筆 %v", small, large)
	}
}

// 續讀與一般查找套用同一套限制：同一筆內容在查找中看不到，照先前的續讀命令也看不到。
func TestContinuingFollowsTheSameLimitsAsSearching(t *testing.T) {
	const text = "試驗正文"
	start := filepath.Join("decisions", "item.md")
	for name, c := range map[string]struct {
		scope, status string
		to            string   // 取得續讀命令後移到這裡
		limit         bool     // 取得續讀命令後隔離甲專案，改在乙讀取
		context       []string // 之後讀取時的情境參數
		plain, deep   bool     // 一般與 --deep 是否應提供
	}{
		"未變更":     {scope: "global", plain: true, deep: true},
		"移入歷史":    {scope: "global", to: "history/item.md", deep: true},
		"移入封存":    {scope: "global", to: "archive/item.md", deep: true},
		"移入本機歷史":  {scope: "global", to: "private/history/item.md", deep: true},
		"移入本機封存":  {scope: "global", to: "private/archive/item.md", deep: true},
		"移入本機限定":  {scope: "global", to: "private/decisions/item.md", plain: true, deep: true},
		"移入不供讀取":  {scope: "global", to: ".trash/item.md"},
		"移入乙的概覽":  {scope: "global", to: "project-overviews/乙.md"},
		"待確認":     {scope: "global", status: "pending", deep: true},
		"已封存":     {scope: "global", status: "archived", deep: true},
		"隔離":      {scope: "甲", limit: true},
		"隔離的本機限定": {scope: "甲", limit: true, to: "private/decisions/item.md"},
		"其他平台":    {scope: "ai:codex", context: []string{"--ai", "claude"}},
		"其他領域":    {scope: "domain:web", context: []string{"--domain", "video"}},
		"不屬於任何專案": {scope: "global", context: []string{"--project", "none"}, plain: true, deep: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newReadFixture(t)
			scope, status := c.scope, c.status
			if scope == "甲" {
				scope = "project:" + f.idA
			}
			if status == "" {
				status = "active"
			}
			f.add(t, start, item(300, "試驗決策", "decision", `"`+scope+`"`, status, "", strings.Join(numbered(text, 360), "\n")))
			first := munin(t, exitOK, "memory-search", "--deep", "試驗決策")
			next := continuation.FindStringSubmatch(first)
			if next == nil {
				t.Fatalf("沒有續讀命令：\n%s", first)
			}
			if c.to != "" {
				to := filepath.Join(f.library, filepath.FromSlash(c.to))
				if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(filepath.Join(f.library, start), to); err != nil {
					t.Fatal(err)
				}
			}
			if c.limit {
				memoryAccess(t, exitOK, "--limit", scope+"=isolated")
				munin(t, exitFailed, "memory-search", "--continue", next[1])
				t.Chdir(f.b)
			}
			for _, mode := range []struct {
				flags []string
				want  bool
			}{{nil, c.plain}, {[]string{"--deep"}, c.deep}} {
				args := slices.Concat([]string{"memory-search"}, c.context, mode.flags)
				for _, out := range []string{
					munin(t, exitOK, append(slices.Clone(args), "試驗決策")...),
					munin(t, exitOK, append(slices.Clone(args), "--continue", next[1])...),
				} {
					if strings.Contains(out, text) != mode.want {
						t.Errorf("%v 是否提供正文應為 %v：\n%s", args, mode.want, out)
					}
					// 需要 --deep 的內容，續讀命令也要帶上，照抄才能讀完。
					if mode.want && strings.Contains(out, "memory-search --deep --continue") == c.plain {
						t.Errorf("續讀命令的 --deep 應為 %v：\n%s", !c.plain, out)
					}
				}
			}
			if c.deep && !c.plain {
				wantContains(t, munin(t, exitOK, "memory-search", "--continue", next[1]), "需要追溯時加上 --deep", "重新查找")
			}
		})
	}
}

// 歷史目錄連到有效教訓時，不可讓教訓本身從一般查找消失。
func TestHistoryCopyDoesNotHideTheActiveEntry(t *testing.T) {
	f := newReadFixture(t)
	f.add(t, "lessons/red/copy.md", lesson(310, "red", "共用紅燈", `"global"`, "共用紅燈正文"))
	data, _ := os.ReadFile(filepath.Join(f.library, "lessons", "red", "copy.md"))
	write(t, filepath.Join(f.library, "history", "copy.md"), string(data))
	wantContains(t, munin(t, exitOK, "memory-search", "共用紅燈"), "共用紅燈正文", "檔案 lessons/red/copy.md")
	if out := munin(t, exitOK, "memory-search", "--deep", "共用紅燈"); strings.Count(out, "共用紅燈正文") != 1 {
		t.Errorf("同一筆重複提供：\n%s", out)
	}
}

func TestContinuingExplainsWhyNothingIsShown(t *testing.T) {
	f := newReadFixture(t)
	f.add(t, "decisions/item.md", item(320, "試驗決策", "decision", `"project:`+f.idA+`"`, "active", "", strings.Join(numbered("試驗正文", 360), "\n")))
	t.Chdir(f.home)
	out := munin(t, exitOK, "memory-search", "--project", f.idA, "試驗決策")
	wantContains(t, out, "沿用相同參數")
	next := continuation.FindStringSubmatch(out)[1]
	wantContains(t, munin(t, exitOK, "memory-search", "--continue", next), "參數與先前不同")
	wantContains(t, munin(t, exitOK, "memory-search", "--project", f.idA, "--continue", next), "試驗正文")

	for i := range 40 {
		write(t, filepath.Join(f.library, "decisions", fmt.Sprintf("broken%d.md", i)), "## 壞\n<!-- munin {\"id\": -->\n")
	}
	out = munin(t, exitOK, "memory-search", "--project", f.idA, "--continue", next)
	wantContains(t, out, "額度不足", "先處理")
	wantLacks(t, out, "已讀完")
}

// 使用者確認並存後，本機限定的內容在這台電腦優先。可同步那筆日期較新，確認不是靠日期排序得到結果。
func TestPrivateContentWinsOnTheSameTopic(t *testing.T) {
	const winner, loser, mark = "本機值四格", "可同步值兩格", "同主題以本機限定的內容優先"
	red := `,"level":"red","time":"2026-02-02"`
	orange := `,"level":"orange","time":"2026-02-02"`
	for name, c := range map[string]struct {
		file, kind, scope, extra string
		command                  []string
	}{
		"全域偏好": {"PREFERENCES.md", "preference", "global", "", []string{"memory-read"}},
		"專案偏好": {"preferences/a.md", "preference", "甲", "", []string{"memory-read"}},
		"共同規則": {"RULES.md", "rule", "甲", "", []string{"memory-read"}},
		"專案橘燈": {"lessons/orange/a.md", "lesson", "甲", orange, []string{"memory-check"}},
		"操作規則": {"RULES.md", "rule", "global", "", []string{"memory-check", "縮排"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newReadFixture(t)
			scope := `"` + strings.Replace(c.scope, "甲", "project:"+f.idA, 1) + `"`
			shared := strings.Replace(item(400, "縮排", c.kind, scope, "active", c.extra, loser), "2026-01-05", "2026-03-03", 1)
			f.add(t, c.file, shared)
			f.add(t, "private/"+c.file, item(401, " 縮排", c.kind, scope, "active", strings.Replace(c.extra, "02-02", "01-01", 1), winner))
			before := snapshot(t, f.library)
			out := munin(t, exitOK, c.command...)
			wantContains(t, out, winner, "本機限定")
			wantLacks(t, out, loser)

			// 查找可追溯兩筆，本機限定在前。關鍵詞只出現在可同步那筆時也一樣。
			for _, term := range []string{"縮排", loser} {
				out = munin(t, exitOK, "memory-search", "--budget", "1000", term)
				wantContains(t, out, winner, loser, mark)
				if strings.Index(out, winner) > strings.Index(out, loser) {
					t.Errorf("本機限定應在前：\n%s", out)
				}
			}
			// 只看到可同步那筆時仍要標示。
			known := versionID.FindString(out)
			out = munin(t, exitOK, "memory-search", "--known", known, "縮排")
			wantContains(t, out, loser, mark)
			wantLacks(t, out, winner)
			wantSame(t, before, snapshot(t, f.library))

			// 授權不因此放寬。
			if c.scope == "甲" {
				memoryAccess(t, exitOK, "--limit", "project:"+f.idA+"=isolated")
				t.Chdir(f.b)
				for _, args := range [][]string{c.command, {"memory-search", "--deep", "縮排"}} {
					wantLacks(t, munin(t, exitOK, args...), winner, loser, mark)
				}
			}
			memoryAccess(t, exitOK, "--limit", "account:codex/x=isolated")
			for _, args := range [][]string{append(slices.Clone(c.command[:1]), "--account", "codex/x"), {"memory-search", "--account", "codex/x", "縮排"}} {
				wantLacks(t, munin(t, exitFailed, args...), winner, loser, mark)
			}
		})
	}

	t.Run("可同步的紅燈仍然必讀", func(t *testing.T) {
		f := newReadFixture(t)
		f.add(t, "lessons/red/a.md", item(410, "縮排", "lesson", `"global"`, "active", red, loser))
		f.add(t, "private/lessons/orange/a.md", item(411, "縮排", "lesson", `"global"`, "active", orange, winner))
		for _, name := range []string{"memory-read", "memory-check"} {
			wantContains(t, munin(t, exitOK, name, "--budget", "1000"), winner, loser, mark)
		}
	})

	t.Run("不是同一主題或無效時不取代", func(t *testing.T) {
		f := newReadFixture(t)
		add := func(id int, title, scope, status string) {
			f.add(t, "PREFERENCES.md", item(id, title, "preference", `"global"`, "active", "", "可同步"+title))
			f.add(t, "private/PREFERENCES.md", item(id+1, title, "preference", `"`+scope+`"`, status, "", "本機"+title))
		}
		add(420, "範圍不同", "project:"+f.idA, "active")
		add(422, "待確認", "global", "pending")
		add(424, "已封存", "global", "archived")
		add(426, "別的專案", "project:"+f.idB, "active")
		f.add(t, "PREFERENCES.md", item(428, "歷史副本", "preference", `"global"`, "active", "", "可同步歷史副本"))
		f.add(t, "private/history/a.md", item(429, "歷史副本", "preference", `"global"`, "active", "", "本機歷史副本"))
		out := munin(t, exitOK, "memory-read", "--budget", "2000")
		wantContains(t, out, "可同步範圍不同", "本機範圍不同", "可同步待確認", "可同步已封存", "可同步別的專案", "可同步歷史副本")
		wantLacks(t, out, "本機待確認", "本機已封存", "本機別的專案", "本機歷史副本", mark)

		// 手寫檔案的標題只是分類，不當成同一主題。
		write(t, filepath.Join(f.library, "PREFERENCES.md"), "# 長期偏好\n可同步手寫\n")
		write(t, filepath.Join(f.library, "private", "PREFERENCES.md"), "# 長期偏好\n本機手寫\n")
		wantContains(t, munin(t, exitOK, "memory-read"), "可同步手寫", "本機手寫", "本機限定")

		// 每日摘要只與同一天比較。
		f.add(t, "daily/2026-01-05.md", item(430, "進度", "daily", `"global"`, "active", "", "可同步進度"))
		f.add(t, "private/daily/2026-01-06.md", item(431, "進度", "daily", `"global"`, "active", "", "本機進度"))
		wantLacks(t, munin(t, exitOK, "memory-search", "進度"), mark)
	})
}

// FU-3：沒有載入的常駐內容都要列出標題，或說明取得標題的命令，否則 AI 不知道有這筆可以補讀。
func TestEveryStandingItemIsLoadedOrListed(t *testing.T) {
	f := newReadFixture(t)
	titles := []string{"回覆語言", "甲的限制", "稱呼方式"}
	f.add(t, "USER.md", item(20, "稱呼方式", "profile", `"global"`, "active", "", "以小名稱呼。"))
	for i := range 40 { // 日期較新，排在回覆語言之前
		titles = append(titles, fmt.Sprintf("常駐偏好%d號", i))
		f.add(t, "PREFERENCES.md", strings.Replace(item(100+i, titles[len(titles)-1], "preference", `"global"`, "active", "", strings.Repeat("內容", 15)), "2026-01-05", "2026-02-05", 1))
		f.add(t, "preferences/情境.md", fmt.Sprintf("## 情境%d號\n情境內容\n", i))
	}
	for _, budget := range []string{"1", "150", "300", "600"} {
		out := munin(t, exitOK, "memory-read", "--budget", budget)
		wantContains(t, out, "以 munin memory-search")
		wantContains(t, followTitles(t, out), titles...)
		if n := strings.Count(out, "情境"); n > 5 { // 無法確認是否相關的內容仍只列前幾筆
			t.Errorf("額度 %s 列出 %d 筆情境偏好", budget, n)
		}
	}
	out := munin(t, exitOK, "memory-read")
	wantContains(t, out, "甲只支援單機。") // 標題再多，也不擠掉規則的內容
	wantContains(t, munin(t, exitOK, "memory-search", "回覆語言"), "使用繁體中文回覆。")
}

// FU-6：註解不在條目位置時看不出範圍屬於哪一段內容，因此不能當成全域的手寫內容提供。
func TestMisplacedCommentsAreDamageNotGlobalNotes(t *testing.T) {
	base := newReadFixture(t)
	const secret = "乙案代號不外傳"
	entry := lesson(0x51, "red", "乙的機密標題", `"project:`+base.idB+`"`, secret)
	lines := strings.SplitN(entry, "\n", 3)
	title, comment, body := strings.TrimPrefix(lines[0], "## "), lines[1], strings.TrimSpace(lines[2])+"\n"
	own := lesson(0x50, "red", "全域的紅燈", `"global"`, "全域正文。")
	text := func(parts ...string) string { return strings.Join(parts, "\n") }
	for name, content := range map[string]string{
		"一級標題":       text("# "+title, comment, body),
		"三級標題":       text("### "+title, comment, body),
		"沒有標題":       text(comment, body),
		"沒有空格的標題":    text("##"+title, comment, body),
		"縮排的標題":      text(" ## "+title, comment, body),
		"底線式標題":      text(title, "---", comment, body),
		"註解在標題之前":    text(comment, "## "+title, body),
		"註解在一級標題之前":  text(comment, "# "+title, body),
		"註解與標題之間有文字": text("## "+title, "前言", comment, body),
		"註解在同一行文字之後": text("## "+title, "說明 "+comment, body),
		"註解在標題同一行":   text("## "+title+" "+comment, body),
		"一級標題下的小節":   text("# "+title, comment, "前言", "## 小節", body),
		"兩個註解共用標題":   text(own+comment, body),
		"接在條目後的小標題":  text(own+"### "+title, comment, body),
		"程式碼區塊":      text("## "+title, "```", comment, "```", body),
		"未關閉的程式碼區塊":  text("```", "# "+title, comment, body),
		"跨行的註解":      text("## "+title, strings.NewReplacer("munin {", "munin\n{", "} -->", "}\n-->").Replace(comment), body),
		"大小寫":        text("## "+title, strings.Replace(comment, "munin", "Munin", 1), body),
		"多餘的空白":      text("## "+title, strings.Replace(comment, "<!-- munin", "<!--  munin", 1), body),
		"缺少空白":       text("## "+title, strings.Replace(comment, "<!-- munin {", "<!--munin{", 1), body),
		"沒有結尾":       text("# "+title, strings.TrimSuffix(comment, " -->"), body),
		"換行為 CRLF":   strings.ReplaceAll("\ufeff"+text("# "+title, comment, body), "\n", "\r\n"),
	} {
		t.Run(name, func(t *testing.T) {
			f := newReadFixture(t)
			content := strings.ReplaceAll(content, base.idB, f.idB)
			write(t, filepath.Join(f.library, "lessons", "red", "誤放.md"), content)
			commands := [][]string{{"memory-read"}, {"memory-check", "代號"}, {"memory-search", "代號"}, {"memory-search", "--deep", "乙的機密標題"}}
			check := func(place string) {
				t.Helper()
				for _, args := range commands {
					out := munin(t, exitOK, args...)
					wantContains(t, out, place+"：條目", "必要規則不完整")
					wantLacks(t, out, secret, title, f.idB, "m-0000000000000051", "munin {")
				}
			}
			check("lessons/red/誤放.md")

			// 寫入使用同一判定：找不到這筆，指出檔案，不變更。
			now := snapshot(t, f.library)
			out := remember(t, exitUsage, "--basis", "requested", "--id", "m-0000000000000051", "--seen", strings.Repeat("0", 64), "--body", "新值")
			wantContains(t, out, "條目註解無法解析或位置不對", "誤放.md")
			wantSame(t, now, snapshot(t, f.library))

			memoryAccess(t, exitOK, "--limit", "project:"+f.idB+"=isolated")
			check("lessons/red")
			wantLacks(t, munin(t, exitOK, "memory-read"), "誤放")
		})
	}
}

// 誤放的註解只影響它所在與之後沒有自己註解的內容。之後的小節可能屬於同一筆，因此一併不提供。
func TestMisplacedCommentKeepsItsNeighbours(t *testing.T) {
	f := newReadFixture(t)
	stray := strings.Replace(lesson(0x51, "red", "誤放", `"global"`, "誤放正文。"), "## ", "## 說明\n### ", 1)
	write(t, filepath.Join(f.library, "lessons", "red", "多筆.md"), "## 手寫在前\n手寫在前的正文。\n\n"+lesson(0x52, "red", "條目在前", `"global"`, "條目在前的正文。")+
		stray+"## 手寫在後\n手寫在後的正文。\n\n"+lesson(0x53, "red", "條目在後", `"global"`, "條目在後的正文。")+"## 手寫在最後\n手寫在最後的正文。\n")
	out := munin(t, exitOK, "memory-read")
	wantContains(t, out, "手寫在前的正文。", "條目在前的正文。", "條目在後的正文。", "多筆.md：條目註解不在二級標題的下一行", "之後沒有註解的 2 段內容")
	wantLacks(t, out, "誤放正文。", "手寫在後的正文。", "手寫在最後的正文。")
}

// 平台指引的標記與一般註解不是條目註解。
func TestOtherCommentsStayHandwritten(t *testing.T) {
	f := newReadFixture(t)
	write(t, filepath.Join(f.library, "RULES.md"), "# 共同規則\n<!-- munin:begin -->\n<!-- 手寫說明 -->\n先說結論\n<!-- munin:end -->\n")
	out := munin(t, exitOK, "memory-read")
	wantContains(t, out, "先說結論")
	wantLacks(t, out, "無法解析")
}
