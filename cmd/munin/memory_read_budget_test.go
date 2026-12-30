package main

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"milktea-munin/memory"
)

// 額度邊界的測試都使用固定的專案識別、條目識別與版本，並對連續的長度逐一檢查，不依賴剛好落在哪一點。

const fixedProject = "p-0123456789abcdef"

var anyEntryID = regexp.MustCompile(`m-[0-9a-f]{16}`)

// fixedOverview 由甲的概覽改寫，專案與條目都換成固定識別，讀取時以 --project 指明。
func (f readFixture) fixedOverview(t *testing.T, project, summary, progress string) {
	t.Helper()
	dir := filepath.Join(f.library, "project-overviews")
	data, err := os.ReadFile(filepath.Join(dir, f.idA+".md"))
	if err != nil {
		t.Fatal(err)
	}
	text := strings.NewReplacer(f.idA, project, "甲簡介", summary, "甲進度", progress).Replace(string(data))
	write(t, filepath.Join(dir, project+".md"), anyEntryID.ReplaceAllString(text, "m-000000000000002a"))
	f.locate(t, project)
}

// locate 把執行測試的家目錄登記為 project 的位置。沒有本機位置的概覽會讓未登記的目錄歸屬不明，這時不採用宣告的專案。
func (f readFixture) locate(t *testing.T, project string) {
	t.Helper()
	path := filepath.Join(f.home, ".munin", "config.json")
	config := map[string]json.RawMessage{}
	if err := json.Unmarshal([]byte(readFile(t, path)), &config); err != nil {
		t.Fatal(err)
	}
	var locations []map[string]string
	json.Unmarshal(config["project_locations"], &locations)
	locations = slices.DeleteFunc(locations, func(l map[string]string) bool { return l["root"] == f.home })
	config["project_locations"] = json.RawMessage(jsonLine(append(locations, map[string]string{"project": project, "root": f.home})))
	write(t, path, jsonLine(config))
}

// 情境不明的偏好只列標題。額度剩下多少都要列出，或由續讀取得，不能只留下筆數。它不擠掉規則與概覽的正文。
func TestTitlesOfUnknownScopeSurviveEveryBoundary(t *testing.T) {
	f := newReadFixture(t)
	t.Chdir(f.home)
	filler := strings.Repeat("禁", 600) // 先占去大部分額度，下面逐字加長時才會經過額度的邊界
	setup := func(t *testing.T, project string, others int) {
		t.Helper()
		write(t, filepath.Join(f.library, "lessons", "red", "data.md"), lesson(4, "red", "不改正式資料", `"project:`+project+`"`, "先在副本驗證。"+filler))
		write(t, filepath.Join(f.library, "RULES.md"), item(2, "甲的限制", "rule", `"project:`+project+`"`, "active", "", "甲只支援單機。")+
			item(200, "資料庫規則", "rule", `"domain:database"`, "active", "", "正式庫禁止刪表。"))
		text := item(1, "回覆語言", "preference", `"global"`, "active", "", "使用繁體中文回覆。") +
			item(201, "影片偏好", "preference", `"domain:video"`, "active", "", "影片偏好正文。")
		for i := range others {
			text += item(0x1000+i, fmt.Sprintf("其他偏好%d號", i), "preference", `"global"`, "active", "", "內容")
		}
		write(t, filepath.Join(f.library, "PREFERENCES.md"), text)
	}
	check := func(t *testing.T, name, project string) {
		t.Helper()
		out := munin(t, exitOK, "memory-read", "--project", project)
		if !strings.Contains(followTitles(t, out, "--project", project), "影片偏好") {
			t.Errorf("%s：情境不明的偏好只剩筆數：\n%s", name, out)
		}
		if n := memory.EstimateTokens(out); n > memory.BackgroundBudget {
			t.Errorf("%s：初載估算 %d", name, n)
		}
	}
	// 複驗提供的固定資料：同樣的內容只差在專案識別。
	for _, project := range []string{"p-a1a1a1a1a1a1a101", "p-a1a1a1a1a1a1a102", "p-a1a1a1a1a1a1a103", "p-a1a1a1a1a1a1a104", "p-a1a1a1a1a1a1a105", "p-a1a1a1a1a1a1a106",
		"p-1111111111111111", "p-aaaaaaaaaaaaaaaa", "p-1a1a1a1a1a1a1a1a"} { // 後三個是估算最小、居中與最大的識別
		setup(t, project, 0)
		f.fixedOverview(t, project, "甲簡介", "甲進度")
		check(t, project, project)
		wantContains(t, munin(t, exitOK, "memory-read", "--project", project), "影片偏好", "甲只支援單機。", "正式庫禁止刪表。") // 短標題仍直接列出
	}
	for others := range 3 { // 情境不明的內容排在常駐內容之後，再多就不在前五筆，只計入筆數
		setup(t, fixedProject, others)
		for length := range 160 {
			f.fixedOverview(t, fixedProject, "甲簡介", strings.Repeat("進", length))
			check(t, fmt.Sprintf("另有 %d 筆、進度 %d 字", others, length), fixedProject)
		}
	}
	// 紅燈用完額度時放不下標題，仍可照提示續讀取得。
	setup(t, fixedProject, 0) // 規則與概覽也放不下時，影片偏好是第五筆，標題長到留給標題的 60 也放不下
	write(t, filepath.Join(f.library, "PREFERENCES.md"), item(1, "回覆語言", "preference", `"global"`, "active", "", "使用繁體中文回覆。")+
		item(201, "很長的影片偏好"+strings.Repeat("長", 50), "preference", `"domain:video"`, "active", "", "內容"))
	for length := range 120 {
		write(t, filepath.Join(f.library, "lessons", "red", "data.md"), lesson(4, "red", "不改正式資料", `"global"`, strings.Repeat("禁", 750+length)))
		out := munin(t, exitOK, "memory-read", "--project", fixedProject)
		if !strings.Contains(followTitles(t, out, "--project", fixedProject), "很長的影片偏好") {
			t.Errorf("紅燈 %d 字：情境不明的偏好只剩筆數：\n%s", 750+length, out)
		}
	}
}

// 規則正文每加長一字都檢查：不超過額度，而且每一筆不是載入就是列出，或由續讀取得。
func TestBackgroundHoldsAtEveryRuleLength(t *testing.T) {
	f := newReadFixture(t)
	t.Chdir(f.home)
	write(t, filepath.Join(f.library, "lessons", "red", "data.md"), "")
	f.fixedOverview(t, fixedProject, "甲簡介", "甲進度")
	for _, count := range []int{2, 12} {
		var text strings.Builder
		titles := []string{}
		for i := range count {
			titles = append(titles, fmt.Sprintf("固定偏好%d號", i))
			text.WriteString(item(0x1000+i, titles[i], "preference", `"global"`, "active", "", strings.Repeat("內容", 8)))
		}
		write(t, filepath.Join(f.library, "PREFERENCES.md"), text.String())
		for length := 600; length < 800; length++ {
			write(t, filepath.Join(f.library, "RULES.md"), item(2, "第一條規則", "rule", `"global"`, "active", "", strings.Repeat("規", length)+"則尾"))
			out := munin(t, exitOK, "memory-read", "--project", fixedProject)
			if n := memory.EstimateTokens(out); n > memory.BackgroundBudget {
				t.Errorf("%d 筆偏好、規則 %d 字：初載估算 %d", count, length, n)
			}
			wantContains(t, followTitles(t, out, "--project", fixedProject), append(titles, "第一條規則", "甲")...)
		}
	}
}

// 複驗提供的固定資料：再長的情境標題也不擠掉規則與概覽的正文，續讀只列出初載說過的筆數。
func TestLongTitlesOfUnknownScopeYieldToBodies(t *testing.T) {
	f := newReadFixture(t)
	t.Chdir(f.home)
	f.fixedOverview(t, fixedProject, "甲簡介", "甲進度")
	inside := `"project:` + fixedProject + `"`
	write(t, filepath.Join(f.library, "lessons", "red", "data.md"), lesson(4, "red", "不改正式資料", inside, "先在副本驗證。"))
	write(t, filepath.Join(f.library, "RULES.md"), item(2, "甲的限制", "rule", inside, "active", "", "甲只支援單機。"))
	for _, count := range []int{0, 1, 2, 5, 8, 1000} {
		var text strings.Builder
		for i := range count {
			fmt.Fprintf(&text, "## 情境%03d號%s\n情境正文\n", i, strings.Repeat("長", 200))
		}
		write(t, filepath.Join(f.library, "preferences", "extras.md"), text.String())
		out := munin(t, exitOK, "memory-read", "--project", fixedProject)
		wantContains(t, out, "先在副本驗證。", "甲只支援單機。", "甲進度")
		if n := strings.Count(followTitles(t, out, "--project", fixedProject), "情境"); n > 5 || n < min(count, 4) { // 沒有載入的前五筆，可能含一筆回覆語言
			t.Errorf("%d 筆情境偏好：列出或續讀到 %d 筆", count, n)
		}
	}
	f.add(t, "lessons/red/long.md", lesson(20, "red", "很長", `"global"`, strings.Repeat("禁止", 500)))
	out := munin(t, exitOK, "memory-read", "--project", fixedProject)
	wantContains(t, out, "其餘 2 筆的標題")
	all := followTitles(t, out, "--project", fixedProject)
	wantContains(t, all, "（第 4–5 筆，共 5 筆）", "另有 998 筆背景不在清單內，需要時以 munin memory-search 查找")
	if n := strings.Count(all, "情境"); n != 2 {
		t.Errorf("說明續讀 2 筆，實際 %d 筆：\n%s", n, all)
	}
}

// 所有規則都放不下時節錄一筆：標題短時留下它們的位置，標題太長時改由續讀取得，不影響節錄。
func TestExcerptOfARuleLeavesRoomForShortTitles(t *testing.T) {
	f := newReadFixture(t)
	t.Chdir(f.home)
	write(t, filepath.Join(f.library, "lessons", "red", "data.md"), "")
	write(t, filepath.Join(f.library, "RULES.md"), item(2, "很長的規則", "rule", `"global"`, "active", "", strings.Repeat("規則內容不可省略。", 240)))
	for _, length := range []int{0, 300} {
		write(t, filepath.Join(f.library, "PREFERENCES.md"), "")
		for i := range 4 {
			f.add(t, "PREFERENCES.md", item(0x100+i, fmt.Sprintf("偏好%d號%s", i, strings.Repeat("長", length)), "preference", `"global"`, "active", "", "內容"))
		}
		out := munin(t, exitOK, "memory-read", "--project", "none")
		wantContains(t, out, "節錄", "規則內容不可省略。")
		if short := length == 0; strings.Contains(out, "偏好3號") != short || titleList.MatchString(out) == short {
			t.Errorf("標題加長 %d：\n%s", length, out)
		}
	}
}

// 初載的優先順序：紅燈、規則正文、概覽正文、常駐標題、情境標題、其他正文，見 docs/memory-reading.md。
// 每一對都以輸出核對：前者沒有供應時，讓後面的全部讓位也放不下。預期的成本由輸出文字計算，不使用選取的程式。
func TestBackgroundPriorityHoldsForEveryPair(t *testing.T) {
	const seed, cases = 4, 400
	f := newReadFixture(t)
	t.Chdir(f.home)
	r := rand.New(rand.NewPCG(seed, 2))
	pick := func(from ...int) int { return from[r.IntN(len(from))] }
	inside := `"project:` + fixedProject + `"`
	pending := regexp.MustCompile(`另有 (\d+) 筆未載入，(?:需要時|其中含共同規則，高風險操作前先)以 (?:munin memory-search (?:查找|補讀)：(.*)\n(?:其餘 (\d+) 筆的標題：)?|munin memory-search --continue)`)
	seen, pairs := map[string]int{}, map[string]int{}
	for c := range cases {
		// 標題的開頭就是類別。R 紅燈、G 規則、甲 概覽、S 常駐、C 情境
		var reds, rules, standing, unsure, profile []string
		entry := func(list *[]string, mark, kind, scope string, title, body int) string {
			n := len(*list)
			name := fmt.Sprintf("%s%02d號%s", mark, n, strings.Repeat("長", title))
			*list = append(*list, name)
			if mark == "紅燈" {
				return lesson(0x100+n, "red", name, scope, strings.Repeat("禁", body))
			}
			return item(int(mark[1])<<16+int(mark[2])<<8+n, name, kind, scope, "active", "", strings.Repeat("字", body)+"。")
		}
		var red, rule, preference, extra, user strings.Builder
		for range pick(0, 0, 1, 2) {
			red.WriteString(entry(&reds, "紅燈", "lesson", inside, 0, pick(10, 40, 200)))
		}
		for range pick(0, 1, 1, 2, 4) {
			rule.WriteString(entry(&rules, "規則", "rule", inside, pick(0, 0, 30), pick(5, 20, 60, 120, 700)))
		}
		for range pick(0, 1, 3, 6, 20) {
			preference.WriteString(entry(&standing, "常駐", "preference", `"global"`, pick(0, 5, 40), pick(5, 20, 80)))
		}
		for range pick(0, 1, 2, 5, 8) {
			extra.WriteString(entry(&unsure, "情境", "preference", `"global"`, pick(0, 5, 65, 120), 5))
		}
		for range pick(0, 0, 1) {
			user.WriteString(entry(&profile, "背景", "profile", `"global"`, pick(0, 30), pick(5, 60)))
		}
		standing = append(standing, profile...)
		write(t, filepath.Join(f.library, "lessons", "red", "data.md"), red.String())
		write(t, filepath.Join(f.library, "RULES.md"), rule.String())
		write(t, filepath.Join(f.library, "PREFERENCES.md"), preference.String())
		write(t, filepath.Join(f.library, "preferences", "extras.md"), extra.String())
		write(t, filepath.Join(f.library, "USER.md"), user.String())
		f.fixedOverview(t, fixedProject, strings.Repeat("簡", pick(5, 60)), strings.Repeat("進", pick(5, 60, 120)))

		read := func(args ...string) (string, map[string]string) {
			out := munin(t, exitOK, append([]string{"memory-read", "--project", fixedProject}, args...)...)
			items := map[string]string{}
			for _, part := range strings.Split(out, "\n\n")[1:] {
				title, _, _ := strings.Cut(strings.TrimPrefix(part, "[紅燈] "), "\n")
				if !strings.HasPrefix(part, "另有 ") {
					items[title] = "\n" + strings.TrimSuffix(part, "\n") + "\n"
				}
			}
			return out, items
		}
		_, full := read("--budget", "1000000")
		out, items := read()
		fail := func(format string, args ...any) {
			t.Helper()
			t.Errorf("第 %d 組："+format+"\n%s", append(append([]any{c}, args...), out)...)
		}
		served := func(title string) bool { return items[title] != "" && items[title] == full[title] }
		var listed []string
		left := 0
		note := pending.FindStringSubmatch(out)
		if note != nil {
			if note[2] != "" {
				listed = strings.Split(note[2], "、")
			}
			left, _ = strconv.Atoi(note[3])
		}
		continued := titleList.MatchString(out)

		// 沒有列出任何標題時的輸出估算，extra 是另外加入的一筆。rules 是加入之後是否仍有未載入的規則。
		heading, _, _ := strings.Cut(out, "\n")
		cost := func(rules bool, texts ...string) int {
			when := "需要時"
			if rules {
				when = "其中含共同規則，高風險操作前先"
			}
			return memory.EstimateTokens(heading + "\n" + strings.Join(texts, "") + "\n另有 99 筆未載入，" + when + "以 munin memory-search --continue ghijklmn:0 列出標題\n")
		}
		var above []string
		for _, title := range reds {
			if !served(title) {
				fail("紅燈 %s 沒有完整供應", title)
			}
			above = append(above, items[title])
		}
		onlyReds := above
		limit := func(rules bool) int { return max(memory.BackgroundBudget, cost(rules, onlyReds...)+60) }
		if got := memory.EstimateTokens(out); got > limit(true) {
			fail("估算 %d，超過 %d", got, limit(true))
		}

		// 規則與概覽只讓位給紅燈與前面的規則。節錄的規則也算沒有完整供應。
		missing := slices.DeleteFunc(slices.Clone(rules), served)
		for _, title := range rules {
			if served(title) {
				above = append(above, items[title])
			}
		}
		for _, title := range missing {
			seen["規則讓位"]++
			if n := cost(len(missing) > 1, append(slices.Clone(above), full[title])...); n <= memory.BackgroundBudget {
				fail("規則 %.30s 沒有供應，但讓其他內容讓位後只要 %d", title, n)
			}
		}
		for _, title := range missing {
			above = append(above, items[title]) // 節錄的片段，沒有時為空字串
		}
		if !served("甲") {
			seen["概覽讓位"]++
			if n := cost(len(missing) > 0, append(slices.Clone(above), full["甲"])...); n <= memory.BackgroundBudget {
				fail("概覽沒有供應，但讓標題與其他正文讓位後只要 %d", n)
			}
		}

		// 標題之間：情境標題在常駐標題之後，而且能放下的都要列出。
		unloaded := slices.DeleteFunc(slices.Concat(rules, []string{"甲"}, standing), func(title string) bool { return items[title] != "" })
		promised := unloaded // 還沒載入的內容中，前五筆之內的情境標題一定列出或可以續讀
		body := len(slices.DeleteFunc(slices.Clone(standing), func(title string) bool { return items[title] == "" }))
		before := len(slices.DeleteFunc(slices.Clone(unloaded), func(title string) bool { return strings.HasPrefix(title, "背景") }))
		for i, title := range unsure {
			if before+i < 5 {
				promised = append(promised, title)
			}
		}
		if len(listed) > len(promised) || !slices.Equal(listed, promised[:len(listed)]) {
			fail("列出的標題不是依順序的前幾筆：%q，應為 %q", listed, promised)
			continue
		}
		if len(listed) < len(promised) {
			seen["標題讓位"]++
			if !continued {
				fail("還有 %d 個標題，但沒有續讀命令", len(promised)-len(listed))
			}
			if body > 0 {
				fail("標題放不下，卻供應了 %d 筆其他正文", body)
			}
			// 再多列一個就會超過上限
			more := strings.Join(append(slices.Clone(listed), promised[len(listed)]), "、")
			next := strings.Replace(out, "以 munin memory-search --continue", "以 munin memory-search 查找："+more+"\n其餘 9 筆的標題：munin memory-search --continue", 1)
			if note[2] != "" {
				next = strings.Replace(out, note[2], more, 1)
			}
			if len(listed)+1 == len(promised) {
				next = next[:strings.LastIndex(next, "\n其餘 ")+1]
			}
			if n := memory.EstimateTokens(next); n+4 <= limit(len(missing) > 0) { // 4 是列出標題與續讀兩種說法的差距
				fail("%.30s 沒有列出，但只要 %d", promised[len(listed)], n)
			}
		} else if continued {
			fail("標題都已列出，仍要求續讀")
		}
		if body < len(standing) && !continued {
			seen["其他正文讓位"]++
		}

		// 逐對統計：前者完整、後者讓位的組數。每一對都要出現過，上面的核對才有意義。
		layers := []struct {
			name           string
			present, whole bool
		}{
			{"紅燈", len(reds) > 0, true}, {"規則", len(rules) > 0, len(missing) == 0}, {"概覽", true, served("甲")},
			{"常駐標題", len(unloaded) > 0, len(listed) >= len(unloaded)}, {"情境標題", len(promised) > len(unloaded), len(listed) == len(promised)},
			{"其他正文", len(standing) > 0, len(slices.DeleteFunc(slices.Clone(standing), served)) == 0},
		}
		for i, upper := range layers {
			for _, lower := range layers[i+1:] {
				if pairs[upper.name+"＞"+lower.name] += 0; upper.present && upper.whole && lower.present && !lower.whole {
					pairs[upper.name+"＞"+lower.name]++
				}
			}
		}

		// 續讀的筆數與集合就是初載說的。
		if continued {
			seen["續讀"]++
			pages := strings.TrimPrefix(followTitles(t, out, "--project", fixedProject), out)
			titles := regexp.MustCompile(`(?m)^(?:甲|(?:規則|常駐|背景|情境)\d\d號長*)$`).FindAllString(pages, -1)
			if left > 0 && len(titles) != left {
				fail("說明續讀 %d 筆，實際 %d 筆：%.200q", left, len(titles), titles)
			}
			for _, title := range promised[len(listed):] {
				if !slices.Contains(titles, title) {
					fail("續讀沒有 %.30s", title)
				}
			}
			for _, title := range titles {
				if strings.HasPrefix(title, "情境") && !slices.Contains(promised, title) {
					fail("續讀列出沒有說明的 %.30s", title)
				}
			}
		}
	}
	t.Log(seen, pairs)
	for name, n := range pairs {
		if n < 5 {
			t.Errorf("%s 只有 %d 組", name, n)
		}
	}
	if len(pairs) != 15 {
		t.Errorf("統計了 %d 對，應為 15 對", len(pairs))
	}
	for _, name := range []string{"規則讓位", "概覽讓位", "標題讓位", "其他正文讓位", "續讀"} {
		if seen[name] < cases/20 {
			t.Errorf("%s 只有 %d 組，生成的範圍不夠", name, seen[name])
		}
	}
}
