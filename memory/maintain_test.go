package memory_test

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"milktea-munin/memory"
)

var nobody = memory.Context{AI: memory.None, Account: memory.None, Project: memory.None, Environment: "wsl", Ephemeral: "0"}

func put(t *testing.T, root, name string, entries ...string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(entries, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
}

// saved 是一筆條目的原文，extra 是註解中的其他欄位。
func saved(id int, kind, scope, status, title, body, extra string) string {
	return fmt.Sprintf("## %s\n<!-- munin {\"id\":\"m-%016x\",\"kind\":%q,\"scope\":[%q],\"sources\":[\"user:2026-01-05\"],\"status\":%q%s} -->\n%s\n", title, id, kind, scope, status, extra, body)
}

func fact(id int, title, body string) string {
	return saved(id, "preference", "global", "active", title, body, "")
}

// tidied 將結果寫成「代表的條目編號:是否需要判斷」。
func tidied(t *testing.T, runtimeRoot, kind string) (list []string, items []memory.TidyItem) {
	t.Helper()
	items, err := memory.Tidy(runtimeRoot, kind, nobody)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		var ids []string
		for _, e := range item.Entries {
			ids = append(ids, strings.TrimLeft(strings.TrimPrefix(e.ID, "m-"), "0"))
		}
		list = append(list, fmt.Sprintf("%s:%v", strings.Join(ids, "+"), item.Judge))
	}
	return list, items
}

func TestTidyListsOnlyWhatNeedsADecision(t *testing.T) {
	const (
		one, two = "project:p-0000000000000001", "project:p-0000000000000002"
		long     = "所有合成專案的版本號一律使用三段數字，發行前先更新變更紀錄"
	)
	lessonWith := func(id int, title, body, reason string) string {
		return saved(id, "lesson", "global", "active", title, body, fmt.Sprintf(`,"level":"orange","reason":%q,"time":"2026-01-05"`, reason))
	}
	overview := func(state string) string {
		status := "active"
		if strings.HasPrefix(state, "已封存") { // 與 project-update 寫入的相同
			status = "archived"
		}
		return saved(9, "overview", one, status, "甲", "- 簡介：合成\n- 狀態："+state, "")
	}
	for name, c := range map[string]struct {
		files map[string][]string
		want  map[string][]string // 工作與結果，沒有列出的工作都沒有事項
	}{
		"沒有關聯": {files: map[string][]string{"PREFERENCES.md": {fact(1, "語言", "繁體中文"), fact(2, "瀏覽器", "Firefox")}}},
		"正文相同": {
			files: map[string][]string{"PREFERENCES.md": {fact(1, "語言", "使用繁體中文"), fact(2, "回覆語言", "使用繁體中文"), fact(3, "文字", "使用繁體中文")}},
			want:  map[string][]string{memory.TidyDuplicates: {"1+2:false", "1+3:false"}},
		},
		"範圍較小而正文相同": {
			files: map[string][]string{"RULES.md": {fact(1, "語言", "使用繁體中文"), saved(2, "rule", one, "active", "語言", "使用繁體中文", "")}},
			want:  map[string][]string{memory.TidyDuplicates: {"1+2:false"}},
		},
		"文字相近": {
			files: map[string][]string{"PREFERENCES.md": {fact(1, "版本號", long), fact(2, "版號格式", long+"與說明")}},
			want:  map[string][]string{memory.TidyDuplicates: {"1+2:true"}},
		},
		"標題相同而內容不同": {
			files: map[string][]string{"PREFERENCES.md": {fact(1, "瀏覽器", "Firefox"), fact(2, "瀏覽器", "Chromium")}},
			want:  map[string][]string{memory.TidyConflicts: {"1+2:true"}},
		},
		"各自適用的範圍": {files: map[string][]string{"PREFERENCES.md": {
			saved(1, "preference", one, "active", "瀏覽器", "Firefox", ""), saved(2, "preference", two, "active", "瀏覽器", "Chromium", ""),
			saved(3, "preference", two, "active", "編輯器", "Vim", ""), saved(4, "preference", one, "active", "編輯器", "Vim", ""), fact(5, "瀏覽器", "Safari")}}},
		"本機限定與可同步並存": {files: map[string][]string{"PREFERENCES.md": {fact(1, "瀏覽器", "Firefox")}, "private/PREFERENCES.md": {fact(2, "瀏覽器", "Chromium")}}},
		"已封存與待確認": {files: map[string][]string{"PREFERENCES.md": {fact(1, "瀏覽器", "Firefox"),
			saved(2, "preference", "global", "archived", "瀏覽器", "Chromium", ""), saved(3, "preference", "global", "pending", "瀏覽器", "Safari", "")}}},
		"教訓": {
			files: map[string][]string{"lessons/orange/a.md": {lessonWith(1, "發行", "先備份", "曾經遺失"), lessonWith(2, "發行", "不必備份", "太慢"), lessonWith(3, "部署", "先測試", "")}},
			want:  map[string][]string{memory.TidyLessons: {"1+2:true", "3:false"}},
		},
		"含憑證與範圍無法辨識": {files: map[string][]string{"PREFERENCES.md": {fact(1, "代號", "ghp_abcdefghijklmnop"), fact(2, "代號二", "ghp_abcdefghijklmnop"),
			saved(3, "preference", "projct:typo", "active", "甲", "相同", ""), saved(4, "preference", "projct:typo", "active", "乙", "相同", "")}}},
		"專案進行中": {files: map[string][]string{"project-overviews/p-0000000000000001.md": {overview("進行中")}, "RULES.md": {saved(1, "rule", one, "active", "限制", "單機", "")}}},
		"專案已完成": {
			files: map[string][]string{"project-overviews/p-0000000000000001.md": {overview("已完成（依據：使用者確認）")},
				"RULES.md": {saved(1, "rule", one, "active", "限制", "單機", ""), saved(2, "rule", one, "archived", "舊限制", "單機", ""), saved(3, "rule", two, "active", "其他", "雲端", "")}},
			want: map[string][]string{memory.TidyExpired: {"9+1:false"}},
		},
		"專案已封存": {
			files: map[string][]string{"project-overviews/p-0000000000000001.md": {overview("已封存（依據：使用者確認）")}, "RULES.md": {saved(1, "rule", one, "active", "限制", "單機", "")}},
			want:  map[string][]string{memory.TidyExpired: {"9+1:false"}},
		},
		"已完成而只有每日摘要": {files: map[string][]string{"project-overviews/p-0000000000000001.md": {overview("已完成（依據：使用者確認）")},
			"daily/2026-01-05.md": {saved(1, "daily", one, "active", "甲", "合成進度", "")}}},
		"已完成但沒有相關內容": {files: map[string][]string{"project-overviews/p-0000000000000001.md": {overview("已封存（依據：使用者確認）")}}},
	} {
		t.Run(name, func(t *testing.T) {
			runtimeRoot, library := newLibrary(t)
			for file, entries := range c.files {
				put(t, library, file, entries...)
			}
			for _, kind := range []string{memory.TidyDuplicates, memory.TidyConflicts, memory.TidyLessons, memory.TidyExpired, memory.TidyProgress} {
				if got, _ := tidied(t, runtimeRoot, kind); !slices.Equal(got, c.want[kind]) {
					t.Errorf("%s 得到 %v，預期 %v", kind, got, c.want[kind])
				}
			}
		})
	}
}

// 代號不受順序影響，內容改變後才視為新的一項。
func TestTidyCodesFollowTheContent(t *testing.T) {
	runtimeRoot, library := newLibrary(t)
	code := func(entries ...string) string {
		t.Helper()
		put(t, library, "PREFERENCES.md", entries...)
		_, items := tidied(t, runtimeRoot, memory.TidyConflicts)
		if len(items) != 1 {
			t.Fatalf("應有一項：%v", items)
		}
		return items[0].ID
	}
	a, b := fact(1, "瀏覽器", "Firefox"), fact(2, "瀏覽器", "Chromium")
	first := code(a, b)
	if again := code(b, a); again != first {
		t.Error("順序改變後代號不同")
	}
	if changed := code(a, fact(2, "瀏覽器", "Safari")); changed == first {
		t.Error("內容改變後代號相同")
	}
	if again := code(a, strings.Replace(b, `"sources":["user:2026-01-05"]`, `"sources":["user:2026-01-05","document:synthetic"]`, 1)); again != first {
		t.Error("只補上來源後代號不同")
	}
}

// 逐對比較不得每一對都讀取檔案系統。與只讀取、不逐對比較的整理相比，不受電腦快慢影響。
func TestTidyComparesWithoutTouchingFiles(t *testing.T) {
	runtimeRoot, library := newLibrary(t)
	var entries []string
	for i := range 600 {
		entries = append(entries, fact(i+1, fmt.Sprintf("主題%d", i), fmt.Sprintf("內容%d", i)))
	}
	put(t, library, "PREFERENCES.md", entries...)
	spent := func(kind string) time.Duration {
		best := time.Hour
		for range 3 {
			start := time.Now()
			tidied(t, runtimeRoot, kind)
			best = min(best, time.Since(start))
		}
		return best
	}
	base, compared := spent(memory.TidyExpired), spent(memory.TidyConflicts)
	t.Logf("只讀取 %v，逐對比較 %v", base, compared)
	if compared > 30*base { // 修正以前約 600 倍
		t.Errorf("逐對比較 %v，只讀取 %v", compared, base)
	}
}

// 隔離對象的內容不列入，也不影響其他內容。未接入或隔離的對話不能取得任何一項。
func TestTidyLeavesOutIsolatedContent(t *testing.T) {
	const hidden = "p-0000000000000001"
	runtimeRoot, library := newLibrary(t)
	put(t, library, "PREFERENCES.md",
		saved(1, "preference", "project:"+hidden, "active", "瀏覽器", "Firefox", ""), saved(2, "preference", "project:"+hidden, "active", "瀏覽器", "Chromium", ""),
		saved(3, "preference", "project:p-0000000000000002", "active", "瀏覽器", "Firefox", ""), saved(4, "preference", "project:p-0000000000000002", "active", "瀏覽器", "Chromium", ""),
		fact(5, "提到 "+hidden, "相同"), fact(6, "另一筆", "相同"),
		saved(7, "preference", "account:codex/hidden", "active", "編輯器", "Vim", ""), saved(8, "preference", "account:codex/hidden", "active", "編輯器", "Emacs", ""))
	configure(t, runtimeRoot, func(s *memory.AccessSettings) {
		s.SetLimit("project:"+hidden, memory.Isolated)
		s.SetLimit("account:codex/hidden", memory.Isolated)
	})
	if got, _ := tidied(t, runtimeRoot, memory.TidyConflicts); !slices.Equal(got, []string{"3+4:true"}) {
		t.Errorf("得到 %v", got)
	}
	if got, _ := tidied(t, runtimeRoot, memory.TidyDuplicates); got != nil {
		t.Errorf("提到隔離專案的內容不應列入：%v", got)
	}
	for _, c := range []memory.Context{{AI: "codex", Account: memory.Unconnected, Project: memory.None, Environment: "wsl", Ephemeral: "0"},
		{AI: memory.None, Account: memory.None, Project: hidden, Environment: "wsl", Ephemeral: "0"}} {
		if items, err := memory.Tidy(runtimeRoot, memory.TidyConflicts, c); err == nil || items != nil {
			t.Errorf("受限的對話取得 %v %v", items, err)
		}
	}
}
