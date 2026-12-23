package crossai

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestChangesIncludeDeletedFiles(t *testing.T) {
	got := changes(map[string]string{"/a/same": "1", "/a/edited": "1", "/a/gone": "1", "/b/gone": "1"},
		map[string]string{"/a/same": "1", "/a/edited": "2", "/a/new": "1"}, "/a/")
	if want := []string{"刪除 /a/gone", "改變 /a/edited", "新增 /a/new"}; !slices.Equal(got, want) {
		t.Errorf("得到 %q，預期 %q", got, want)
	}
}

// A02、A17：單裝、並用與重跑都只有一份私人庫，只啟用 Memory，原有內容不變。
func TestInstallingEitherOrBothKeepsOneLibrary(t *testing.T) {
	t.Parallel()
	for _, order := range [][]string{{codex}, {claude}, {codex, claude}, {claude, codex}} {
		t.Run(strings.Join(order, "+"), func(t *testing.T) {
			t.Parallel()
			u := newUser(t)
			for i, ai := range order {
				u.install(ai)
				if i == 0 {
					u.fill() // 第二個平台接入的是已有內容的記憶庫
				}
			}
			filled := u.snapshot()
			for _, ai := range order {
				u.install(ai)
			}
			if got := changes(filled, u.snapshot(), u.home); got != nil {
				t.Errorf("重跑改變了檔案：%q", got)
			}

			if got := u.libraries(); !slices.Equal(got, []string{u.library()}) {
				t.Errorf("記憶庫應只有一份：%v", got)
			}
			has(t, "Codex 指令", u.read(filepath.Join(u.home, ".codex", "AGENTS.md")), "我的 Codex 指令")
			has(t, "Claude 指令", u.read(filepath.Join(u.home, ".claude", "CLAUDE.md")), "我的 Claude 指令")
			for _, folder := range []string{".codex", ".claude"} {
				for name, text := range skills {
					if u.read(filepath.Join(u.home, folder, "skills", name, "SKILL.md")) != text {
						t.Errorf("%s 的 %s 被改動", folder, name)
					}
				}
			}
			lacks(t, "本機設定", u.read(filepath.Join(u.home, ".munin", "config.json")), `"keeper"`, `"environment"`)
			if _, err := os.Stat(u.tablesFile); !os.IsNotExist(err) {
				t.Error("沒有啟用 Keeper 卻登記了排程")
			}

			// 只裝一個平台時，另一個平台不能讀取。
			for _, ai := range platforms {
				if slices.Contains(order, ai) {
					has(t, ai, u.in(ai, "new", 0, "memory-read"), oldValue, redLight, limitA)
				} else {
					has(t, ai, u.in(ai, "new", 1, "memory-read"), "尚未接入")
				}
			}
		})
	}
}

// A17：兩個平台取得相同內容，也受相同限制。針對單一平台或帳號的限制不影響另一個。
func TestBothPlatformsShareContentAndLimits(t *testing.T) {
	t.Parallel()
	u := newUser(t)
	u.install(codex)
	u.fill()
	u.install(claude)
	same := func(wantCode int, args ...string) string {
		t.Helper()
		out := u.in(codex, "c", wantCode, args...)
		if got := u.in(claude, "k", wantCode, args...); got != out {
			t.Errorf("%v 兩個平台的結果不同：\n%s\n%s", args, out, got)
		}
		return out
	}
	limit := func(args ...string) { t.Helper(); u.in("", "", 0, append([]string{"memory-access"}, args...)...) }

	background := same(0, "memory-read")
	has(t, "新對話", background, oldValue, limitA, redLight)
	lacks(t, "新對話", background, append(unwanted, decision)...)
	found := same(0, "memory-search", "匯出格式")
	has(t, "追問", found, decision, source)
	lacks(t, "追問", found, unwanted...)
	lacks(t, "操作前檢查", same(0, "memory-check", "匯出"), unwanted...)

	write := []string{"memory-write", "--basis", "requested", "--kind", "decision", "--scope", "global", "--title", "測試", "--body", "合成內容。"} // 決策不占用初載額度
	limit("--limit", "account:codex/work=read-only")
	u.in(codex, "c", 1, write...)
	u.in(claude, "k", 0, write...)
	limit("--limit", "ai:claude=isolated")
	u.in(claude, "k", 1, "memory-read")
	has(t, "Codex", u.in(codex, "c", 0, "memory-read"), oldValue)
	u.in("", "", 0, "memory-access", "--confirm", "--limit", "ai:claude=read-write")
	limit("--limit", "project:"+u.a+"=isolated")
	same(1, "memory-read")
}

// A17：兩個平台都要求啟用 Keeper 時只有一個排程。
func TestBothPlatformsShareOneSchedule(t *testing.T) {
	t.Parallel()
	u := newUser(t)
	for _, ai := range platforms {
		u.install(ai)
	}
	for _, ai := range append(platforms, platforms...) {
		u.in(ai, "s", 0, "settings", "--set", "keeper=on", "--set", "keeper.scheduler=crontab")
	}
	if n := strings.Count(u.read(u.tablesFile), "keeper-run"); n != 1 {
		t.Errorf("排程有 %d 個，應為 1 個：\n%s", n, u.read(u.tablesFile))
	}
}

// A03：另一個平台改了偏好後，新對話取得新值，舊對話以舊版本寫入時保留雙方。
func TestStaleWriteFromTheOtherPlatformKeepsTheNewValue(t *testing.T) {
	t.Parallel()
	for _, old := range platforms {
		t.Run("舊對話在 "+old, func(t *testing.T) {
			t.Parallel()
			u := newUser(t)
			for _, ai := range platforms {
				u.install(ai)
			}
			u.fill()
			_, id, seen := u.preference(old, "old")
			change := func(value string) []string {
				return []string{"memory-write", "--basis", "requested", "--id", id, "--seen", seen, "--body", "每次回覆的最後一行固定寫「" + value + "」。"}
			}
			u.in(other(old), "writer", 0, change(newValue)...)
			for _, ai := range platforms {
				text := u.in(ai, "new", 0, "memory-read")
				has(t, ai+" 新對話", text, newValue)
				lacks(t, ai+" 新對話", text, oldValue)
			}
			has(t, "舊版本寫入", u.in(old, "old", 3, change(staleValue)...), "待確認", newValue, staleValue)
			// 沒有版本、只以相同標題寫入時同樣不覆蓋。
			u.in(old, "old", 3, "memory-write", "--basis", "requested", "--kind", "preference", "--scope", "global", "--title", preferenceTitle, "--body", staleValue)
			text := u.in(old, "old", 0, "memory-read")
			has(t, "舊對話重讀", text, newValue)
			lacks(t, "舊對話重讀", text, oldValue, staleValue)
		})
	}
}
