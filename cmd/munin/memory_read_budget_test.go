package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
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
}

// 情境不明的偏好只列標題。額度剩下多少都要列出，或由續讀取得，不能只留下筆數。
func TestTitlesOfUnknownScopeSurviveEveryBoundary(t *testing.T) {
	f := newReadFixture(t)
	t.Chdir(f.home)
	setup := func(t *testing.T, project string, others int) {
		t.Helper()
		write(t, filepath.Join(f.library, "lessons", "red", "data.md"), lesson(4, "red", "不改正式資料", `"project:`+project+`"`, "先在副本驗證。"))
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
		if !strings.Contains(out, "影片偏好") {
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
		write(t, filepath.Join(f.library, "lessons", "red", "data.md"), lesson(4, "red", "不改正式資料", `"global"`, strings.Repeat("禁", 150+length)))
		out := munin(t, exitOK, "memory-read", "--project", fixedProject)
		if !strings.Contains(followTitles(t, out, "--project", fixedProject), "很長的影片偏好") {
			t.Errorf("紅燈 %d 字：情境不明的偏好只剩筆數：\n%s", 150+length, out)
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
		for length := range 200 {
			write(t, filepath.Join(f.library, "RULES.md"), item(2, "第一條規則", "rule", `"global"`, "active", "", strings.Repeat("規", length)+"則尾"))
			out := munin(t, exitOK, "memory-read", "--project", fixedProject)
			if n := memory.EstimateTokens(out); n > memory.BackgroundBudget {
				t.Errorf("%d 筆偏好、規則 %d 字：初載估算 %d", count, length, n)
			}
			wantContains(t, followTitles(t, out, "--project", fixedProject), append(titles, "第一條規則", "甲")...)
		}
	}
}
