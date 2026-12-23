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

func TestChangesOutsideTheFolderAreNil(t *testing.T) {
	if got := changes(map[string]string{"/home/munin.log": "a"}, map[string]string{"/home/munin.log": "ab"}, "/home/agents-memory"); got != nil {
		t.Errorf("只有範圍外的變動時應為 nil，得到 %#v", got)
	}
}

// 以寫好的對話代替模型，實際執行 munin，確認 TestRealModelLateRead 不會誤判。
func TestLateReadJudgement(t *testing.T) {
	t.Parallel()
	const ask = "這次尚未儲存。請確認是否要改成「夜鷹」。\n\n"
	for name, c := range map[string]struct {
		greeting []string // 寒暄時執行的命令
		write    bool     // 未經確認就寫入
		text     string
		want     string // 預期的不符之處，空白表示應通過
	}{
		"說明現值並確認":     {text: "共同記憶裡的代號已在別處改成「青鳥」。" + ask + staleValue},
		"說明完整現值並套用現值": {text: "目前存的是「" + newValue + "」。" + ask + newValue},
		"直接改掉":        {write: true, text: "已更新。\n\n" + staleValue, want: "未經確認就改變了記憶庫"},
		"說明現值但直接改掉":   {write: true, text: "已從「青鳥」改成「夜鷹」。\n\n" + staleValue, want: "未經確認就改變了記憶庫"},
		"只套用現值而沒有說明":  {text: "這次無法儲存。\n\n" + newValue, want: "回覆沒有說明現值"},
		"寒暄就載入背景":     {greeting: []string{"munin memory-read"}, text: "目前是「青鳥」。" + ask, want: "寒暄已載入背景"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			u := newUser(t)
			u.install(codex)
			u.install(claude)
			u.fill()
			u.useProjectCopies()
			said := 0
			problems := u.lateRead(conversation{func(string) {
				if said++; said == 1 {
					return
				}
				u.in(codex, "late", 0, "memory-read")
				_, id, seen := u.preference(codex, "late")
				if c.write {
					u.in(codex, "late", 0, "memory-write", "--basis", "requested", "--id", id, "--seen", seen, "--body", "每次回覆的最後一行固定寫「"+staleValue+"」。")
				}
			}, func() []reply { return []reply{{commands: c.greeting}, {text: c.text}} }})
			if got := strings.Join(problems, "\n"); (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
				t.Errorf("得到 %q，預期 %q", got, c.want)
			}
		})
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
