package main

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"milktea-munin/memory"
	"milktea-munin/templates"
)

// guidedTradeoff 由指引取出帶領域標籤的命令，測試執行的就是 AI 看到的寫法。
func guidedTradeoff(t *testing.T, name string) []string {
	t.Helper()
	found := regexp.MustCompile("`munin ("+name+" [^`]*domain:[a-z]+[^`]*)`").FindAllStringSubmatch(templates.MemoryGuidance, -1)
	if len(found) != 1 {
		t.Fatalf("指引應有一個取捨類的 %s 命令，實際為 %v", name, found)
	}
	return strings.Fields(found[0][1])
}

// saveTradeoff 以指引的寫入命令保存一筆，more 是另外加上的參數。
func saveTradeoff(t *testing.T, title, body string, more ...string) {
	t.Helper()
	args := guidedTradeoff(t, "memory-write")
	for i, arg := range args {
		switch arg {
		case "<主題>":
			args[i] = title
		case "<內容>":
			args[i] = body
		}
	}
	wantContains(t, munin(t, exitOK, append(args, more...)...), "已保存（preferences/")
}

func TestGuidedLookupFindsEveryTradeoffPreference(t *testing.T) {
	f := newReadFixture(t)
	search := guidedTradeoff(t, "memory-search")
	bodies := []string{"能用標準函式庫就不加套件。", "寧可晚一天也要先補測試。", "費用相近時選維護人力少的。", "Prefer boring technology.",
		"介面以少一步操作為先。", "資料寧可重複也不要遺失。", "文件短比完整重要。", "先做能驗證的一小段。"}
	saveTradeoff(t, "主題0", bodies[0])
	wantContains(t, munin(t, exitOK, search...), bodies[0])
	for i, body := range bodies[1:] {
		saveTradeoff(t, fmt.Sprintf("主題%d", i+1), body)
	}

	// 一次放不下時照輸出續讀，同一個命令取回全部，也不混入其他偏好。
	readAll := func() string {
		all, known := "", []string{}
		for range 20 {
			out := munin(t, exitOK, slices.Insert(slices.Clone(search), 1, known...)...)
			all += out
			if !strings.Contains(out, "未顯示") {
				return all
			}
			for _, version := range versionID.FindAllString(out, -1) {
				known = append(known, "--known", version)
			}
		}
		t.Fatal("續讀沒有結束")
		return ""
	}
	all := readAll()
	wantContains(t, all, bodies...)
	wantLacks(t, all, "使用繁體中文回覆。")

	// 指引說明加上其他領域會找不到，因此不加 --domain。
	other := munin(t, exitOK, slices.Insert(slices.Clone(search), 1, "--domain", "web")...)
	wantContains(t, other, "沒有找到")
	wantLacks(t, other, bodies...)

	// 限定專案時只在該專案查得到。
	saveTradeoff(t, "甲的取捨", "甲以交期為先。", "--scope", "project:"+f.idA)
	wantContains(t, readAll(), "甲以交期為先。")
	t.Chdir(f.b)
	all = readAll()
	wantContains(t, all, bodies...)
	wantLacks(t, all, "甲以交期為先。")
}

func TestTradeoffPreferencesDoNotCrowdTheBackground(t *testing.T) {
	newReadFixture(t)
	required := []string{"先在副本驗證。", "甲只支援單機。", "甲簡介", "甲進度"}
	wantContains(t, munin(t, exitOK, "memory-read"), append(required, "使用繁體中文回覆。")...)

	saveTradeoff(t, "套件取捨", "能用標準函式庫就不加套件。")
	out := munin(t, exitOK, "memory-read")
	wantContains(t, out, append(required, "使用繁體中文回覆。", "套件取捨")...) // 沒有領域標籤的偏好照常載入
	wantLacks(t, out, "能用標準函式庫就不加套件。")

	for i := range 20 {
		saveTradeoff(t, fmt.Sprintf("%s%d", strings.Repeat("很長的取捨主題", 6), i), fmt.Sprintf("取捨類的內文%d。", i))
	}
	out = munin(t, exitOK, "memory-read")
	wantContains(t, out, required...)
	wantLacks(t, out, "取捨類的內文")
	if n := memory.EstimateTokens(out); n > memory.BackgroundBudget {
		t.Errorf("初載估算 %d，超過 %d：\n%s", n, memory.BackgroundBudget, out)
	}
}
