package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"milktea-munin/keeper"
	"milktea-munin/memory"
)

const riskNotice = "本機：記憶庫目前無法寫入，新內容無法保存"

// cutWriter 寫入 left 個位元組後失敗，例如磁碟已滿。
type cutWriter struct {
	left int
	got  strings.Builder
}

func (w *cutWriter) Write(p []byte) (int, error) {
	n := min(len(p), w.left)
	w.left -= n
	w.got.Write(p[:n])
	if n < len(p) {
		return n, errors.New("synthetic: 空間不足")
	}
	return n, nil
}

// riskUser 建立已接入的 Claude 帳號，記憶庫位置不存在，因此有一則重大風險通知。
func riskUser(t *testing.T, library string) (home string) {
	t.Helper()
	home, _ = settingsUser(t)
	t.Setenv("CLAUDE_CODE_SESSION_ATTENDED", "")
	memoryInit(t, exitOK)
	guidance := filepath.Join(home, ".claude", "CLAUDE.md")
	write(t, guidance, memory.GuidanceMarker+" -->\n")
	if err := memory.ConnectAccount(filepath.Join(home, ".munin"), guidance, "claude/default"); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(home, ".munin", "config.json")
	write(t, config, strings.Replace(readFile(t, config), "agents-memory", library, 1))
	return home
}

// wantToldNextTime 確認下一個對話補報，之後不重複。
func wantToldNextTime(t *testing.T, home, command string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(home, ".munin", "notices.json")); err == nil {
		t.Errorf("沒有送出的通知已記為已告知：%s", readFile(t, filepath.Join(home, ".munin", "notices.json")))
	}
	wantContains(t, munin(t, exitOK, command), riskNotice)
	wantLacks(t, munin(t, exitOK, command), riskNotice)
}

// 通知寫不出去時不能記為已告知，否則使用者不會再得知資料可能遺失。
func TestUndeliveredNoticeIsToldAgain(t *testing.T) {
	for _, command := range []string{"claude-session-start", "notices"} {
		for name, open := range map[string]func(*testing.T) io.Writer{
			"讀端已關閉": func(t *testing.T) io.Writer {
				r, w, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				r.Close()
				t.Cleanup(func() { w.Close() })
				return w
			},
			"唯讀描述符": func(t *testing.T) io.Writer {
				path := filepath.Join(t.TempDir(), "out")
				write(t, path, "")
				f, err := os.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { f.Close() })
				return f
			},
		} {
			t.Run(command+"/"+name, func(t *testing.T) {
				home := riskUser(t, "不存在")
				var stderr bytes.Buffer
				if code := run([]string{command}, open(t), &stderr); code != exitFailed || stderr.Len() == 0 {
					t.Errorf("結束碼 %d，預期 %d。錯誤輸出：%s", code, exitFailed, stderr.String())
				}
				wantToldNextTime(t, home, command)
			})
		}
		// 中斷在背景、通知的開頭、中間與最後一個位元組。
		t.Run(command+"/寫到一半", func(t *testing.T) {
			riskUser(t, "不存在")
			full := munin(t, exitOK, command)
			at := strings.Index(full, riskNotice)
			if at < 0 {
				t.Fatalf("缺少通知：%s", full)
			}
			for _, left := range []int{0, 5, strings.Index(full, "需要告知使用者"), at, at + 9, len(full) - 1} {
				home := riskUser(t, "不存在")
				out := &cutWriter{left: left}
				if code := run([]string{command}, out, io.Discard); code != exitFailed {
					t.Errorf("寫出 %d 個位元組後失敗，結束碼 %d，預期 %d", left, code, exitFailed)
				}
				wantToldNextTime(t, home, command)
			}
		})
	}
}

// 待確認的記憶每項各有紀錄、合併為一行，送出失敗時全部不記錄。
func TestUndeliveredPendingIsToldAgain(t *testing.T) {
	for _, command := range []string{"claude-session-start", "notices"} {
		home := riskUser(t, "agents-memory")
		candidate(t, "合成主題甲", "global")
		candidate(t, "合成主題乙", "global")
		record := filepath.Join(home, ".munin", "notices.json")
		if code := run([]string{command}, &cutWriter{}, io.Discard); code != exitFailed {
			t.Errorf("%s 結束碼 %d，預期 %d", command, code, exitFailed)
		}
		if _, err := os.Stat(record); err == nil {
			t.Errorf("%s 沒有送出卻記為已告知：%s", command, readFile(t, record))
		}
		out := munin(t, exitOK, command)
		if strings.Count(out, pendingLine(2)) != 1 || strings.Count(readFile(t, record), pendingKey) != 2 {
			t.Errorf("%s 應以一行列出 2 項並各自記錄：%s\n%s", command, out, readFile(t, record))
		}
		wantLacks(t, munin(t, exitOK, command), "待決：")
	}
}

// 背景的起始標記會遮住之後的背景，但不能連通知一起遮住。
func TestNoticeSurvivesMaskedBackground(t *testing.T) {
	home := riskUser(t, "-----BEGIN "+"PRIVATE KEY-----")
	out := munin(t, exitOK, "claude-session-start")
	wantContains(t, out, "未取得記憶："+memory.Hidden, "需要告知使用者：\n  - "+riskNotice)
	wantLacks(t, out, "BEGIN", home)
	wantLacks(t, munin(t, exitOK, "claude-session-start"), riskNotice)
}

// 通知本身疑似含憑證時只顯示類別，也不記為已告知。其他通知照常。
func TestMaskedNoticeIsNotRecorded(t *testing.T) {
	for _, secret := range []string{"password=synthetic-value", "-----BEGIN " + "PRIVATE KEY-----"} {
		for _, command := range []string{"claude-session-start", "notices"} {
			home := riskUser(t, "不存在")
			taskState(t, home, `"tool-inventory":{"result":"pending","decisions":1}`)
			state := filepath.Join(home, ".munin", "update", "state.json")
			write(t, state, `{"checked_at":"2026-01-05T09:00:00Z","current":"`+version+`","latest":"`+secret+`","result":"available"}`)
			out := munin(t, exitOK, command)
			wantContains(t, out, riskNotice, memory.Hidden, "詳情可執行 munin settings 查看")
			again := munin(t, exitOK, command)
			wantContains(t, again, "需要告知使用者", memory.Hidden)
			wantLacks(t, again, riskNotice)
			wantLacks(t, out+again+readFile(t, filepath.Join(home, ".munin", "notices.json")), secret)

			write(t, state, `{"checked_at":"2026-01-05T09:00:00Z","current":"`+version+`","latest":"v9.0.0","result":"available"}`)
			wantContains(t, munin(t, exitOK, command), "有新版本 v9.0.0")
			wantLacks(t, munin(t, exitOK, command), "需要告知使用者")
		}
	}
}

// 是否已告知只依實際送出的文字判斷。單獨看不含憑證的通知，也可能因相鄰的文字而一起被遮蔽。
func TestOnlyVisibleNoticesAreRecorded(t *testing.T) {
	list := func(texts ...string) (notices []notice) {
		for i, text := range texts {
			notices = append(notices, notice{fmt.Sprint(i), urgent, 1, text})
		}
		return notices
	}
	for name, c := range map[string]struct {
		notices []notice
		want    map[string]int
	}{
		"都看得到":     {list("通知一", "通知二"), map[string]int{"0": 1, "1": 1}},
		"其中一則含憑證":  {list("通知一", "password=synthetic-value", "通知三"), map[string]int{"0": 1, "2": 1}},
		"連帶遮蔽下一則":  {list("通知一", "password:", "通知三"), map[string]int{"0": 1}},
		"連帶遮蔽後面的行": {list("通知一", "password:"), map[string]int{"0": 1}},
	} {
		var shown strings.Builder
		var out maskedOutput
		next := map[string]int{}
		if err := printNotices(out.stream(&shown), noticeImportant, c.notices, nil, next); err != nil {
			t.Fatal(err)
		}
		if !maps.Equal(next, c.want) {
			t.Errorf("%s：記為已告知 %v，預期 %v\n%s", name, next, c.want, shown.String())
		}
	}
}

// 一般通知在同一把鎖內比對、輸出與記錄，記下的是送出的那一份。較早讀到狀態的命令較晚輸出時，不能讓較新的事項視為已告知。
func TestOlderNoticesDoNotHideNewerOnes(t *testing.T) {
	home, _ := settingsUser(t)
	memoryInit(t, exitOK)
	root := filepath.Join(home, ".munin")
	access, err := memory.OpenAccess(root, memory.Context{AI: "none", Account: memory.None, Project: memory.None})
	if err != nil {
		t.Fatal(err)
	}
	state := func(decisions int) health {
		h := health{library: &memory.InitReport{}, keeper: &keeper.Status{Tasks: []keeper.TaskStatus{{Name: "history-index"}}}}
		h.keeper.Tasks[0].Decisions = decisions
		return h
	}
	tell := func(h health, w io.Writer) string {
		var out strings.Builder
		if w == nil {
			w = &out
		}
		if err := tellOnce(root, access, h, w); err != nil && w == &out {
			t.Fatal(err)
		}
		return out.String()
	}
	wantContains(t, tell(state(1), nil), "1 項")
	tell(state(3), &cutWriter{}) // 較新的一份沒有送出
	tell(state(1), nil)          // 較早的一份此時才輸出
	wantContains(t, tell(state(3), nil), "3 項")
	if again := tell(state(3), nil); again != "" {
		t.Errorf("不應重複告知：%s", again)
	}
}

// 經過遮蔽出口的命令都不能把寫不出去當成完成。等待確認的結束碼不變，因為尚未變更任何內容。
func TestLostOutputIsNotSuccess(t *testing.T) {
	settingsUser(t)
	memoryInit(t, exitOK)
	for _, c := range []struct {
		want int
		args []string
	}{
		{exitFailed, []string{"memory-read"}},
		{exitFailed, []string{"settings"}},
		{exitNeedsConfirm, []string{"settings", "--set", "history_import=full"}},
		{exitUsage, []string{"settings", "--set", "不存在=1"}},
	} {
		var stderr bytes.Buffer
		if code := run(c.args, &cutWriter{}, &stderr); code != c.want {
			t.Errorf("%v 結束碼 %d，預期 %d", c.args, code, c.want)
		}
		if c.want != exitUsage { // 參數錯誤只使用錯誤輸出，沒有遺失內容
			wantContains(t, stderr.String(), "輸出未能完整送出")
		}
	}
}
