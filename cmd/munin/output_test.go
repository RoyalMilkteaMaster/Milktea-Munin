package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"testing/quick"

	"milktea-munin/memory"
)

// 記憶、專案與設定命令，以及啟動 Hook 的所有輸出種類都不含明確的憑證。家目錄、檔名、識別與各欄位都放入憑證，
// 因此任何直接印出的路徑、識別或內容都會被發現。新增命令沒有列入時測試失敗。
// 專案放在家目錄以外，因為路徑含憑證的專案會被擋下。
func TestEveryOutputOfMemoryAndProjectCommandsIsMasked(t *testing.T) {
	const (
		result  = "一般結果"
		next    = "後續操作"
		where   = "路徑"
		id      = "識別"
		failure = "錯誤訊息"
		flags   = "參數錯誤"
	)
	sources := t.TempDir() // 位置含憑證的來源會被擋下
	clean := t.TempDir()
	for i, secret := range []string{"ghp_abcdefghijklmnop", "password=synthetic-value"} {
		value := strings.TrimPrefix(secret, "password=")
		t.Run(secret, func(t *testing.T) {
			home := filepath.Join(t.TempDir(), secret)
			if err := os.Mkdir(home, 0o700); err != nil {
				t.Fatal(err)
			}
			useHome(t, home)
			t.Setenv("MUNIN_EPHEMERAL", "0")
			memoryInit(t, exitOK)
			onDay(t, "2026-01-05")
			f := readFixture{home: home, library: filepath.Join(home, "agents-memory")}
			projects := filepath.Join(clean, fmt.Sprint(i))
			munin(t, exitOK, "memory-policy", "--density", "balanced")

			// 概覽本身沒有憑證，只有它的位置有。另有一份概覽的檔名與內容都有。
			f.a = newProject(t, filepath.Join(projects, "甲"), "甲")
			f.idA = idIn(t, munin(t, exitOK, "project-update", "--dir", f.a, "--name", "登入密碼", "--summary", "甲簡介"))
			f.b = newProject(t, filepath.Join(projects, "乙"), "乙")
			f.idB = idIn(t, munin(t, exitOK, "project-update", "--dir", f.b, "--summary", "乙簡介"))
			overview := filepath.Join(f.library, "project-overviews", f.idB+".md")
			data, _ := os.ReadFile(overview)
			write(t, overview, strings.NewReplacer("乙簡介", "簡介 "+secret, `"sources":[`, `"sources":["project:`+f.idB+`/docs/`+secret+`.md",`).Replace(string(data)))
			write(t, filepath.Join(f.library, "project-overviews", secret+".md"), "## 壞\n<!-- munin {\"id\": -->\n")
			c := newProject(t, filepath.Join(projects, "丙", "登入密碼"), "丙") // 與甲同名，歸屬須詢問
			refused := newProject(t, filepath.Join(home, "丁"), "丁")

			// 每個欄位各有一筆含憑證，另有檔名、損壞的檔案與被拒的連結。
			const base = `{"id":"m-%016x","kind":"lesson","scope":["global"],"sources":["user:one"],"status":"active","level":"red","reason":"原因","time":"2026-01-05","exceptions":["例外"]}`
			for i, field := range []string{`"m-`, `"lesson`, `"global`, `"user:one`, `"active`, `"red`, `"原因`, `"2026-01-05`, `"例外`} {
				f.add(t, "lessons/red/fields.md", "## 樣本標題\n<!-- munin "+strings.Replace(fmt.Sprintf(base, i), field, field+"-"+secret, 1)+" -->\n樣本\n")
			}
			f.add(t, "RULES.md", item(20, "樣本 "+secret, "rule", `"global"`, "active", "", "樣本"))
			f.add(t, "RULES.md", item(21, "樣本規則", "rule", `"global"`, "active", "", "樣本 "+secret))
			f.add(t, "decisions/"+secret+".md", item(22, "樣本決策", "decision", `"global"`, "active", "", "樣本"))
			f.add(t, "decisions/"+secret+"-2.md", "樣本手寫 "+secret+"\n")
			f.add(t, "lessons/red/"+secret+".md", "## 壞\n<!-- munin {\"id\": -->\n")
			f.add(t, "decisions/long.md", item(24, "長文", "decision", `"global"`, "active", "", strings.Repeat("這是一段很長的說明。\n", 200)))
			f.add(t, "archive/old.md", item(23, "樣本封存 "+secret, "decision", `"global"`, "archived", "", "樣本"))
			if os.Symlink(t.TempDir(), filepath.Join(f.library, "lessons", "red", secret+"-link.md")) != nil {
				t.Skip("無法建立符號連結")
			}
			// 待確認：識別、內容與檔名含憑證，以及更新既有條目的一筆。
			f.add(t, "PREFERENCES.md", strings.Replace(item(30, "候選甲", "preference", `"global"`, "pending", "", "樣本"), "m-000000000000001e", secret, 1))
			f.add(t, "PREFERENCES.md", item(31, "候選乙", "preference", `"global"`, "pending", "", "樣本 "+secret))
			f.add(t, "PREFERENCES.md", item(32, "現值", "preference", `"global"`, "active", "", "樣本 "+secret))
			f.add(t, "PREFERENCES.md", item(33, "現值", "preference", `"global"`, "pending", `,"replaces":"m-0000000000000020"`, "新樣本"))
			f.add(t, "preferences/"+secret+".md", item(34, "候選丙", "preference", `"global"`, "pending", "", "樣本"))
			clean := remember(t, exitOK, preference("乾淨", "一般說明")...)
			cleanID, cleanVersion := entryID.FindString(clean), versionID.FindString(clean)
			t.Chdir(f.a)

			covered := map[string]map[string]bool{}
			check := func(kind string, code int, wants string, args ...string) {
				t.Helper()
				if covered[args[0]] == nil {
					covered[args[0]] = map[string]bool{}
				}
				covered[args[0]][kind] = true
				var stdout, stderr bytes.Buffer
				if got := run(args, &stdout, &stderr); got != code {
					t.Errorf("%v 結束碼 %d，預期 %d", args, got, code)
				}
				out := stdout.String() + stderr.String()
				wantLacks(t, out, value)
				for want := range strings.SplitSeq(wants, "|") {
					wantContains(t, out, want)
				}
			}
			const hidden = memory.Hidden
			bad, badWants := "--"+secret, "未顯示" // 不存在的參數。等號後面是參數值，錯誤訊息本來就不引用
			if strings.Contains(secret, "=") {
				badWants = "-password"
			}

			check(result, exitOK, "已連接既有記憶庫："+hidden, "memory-init")
			check(next, exitNeedsConfirm, "需要確認|使用者決定後執行", "memory-init", "--data-root", filepath.Join(projects, "另一處"))
			check(failure, exitUsage, hidden, "memory-init", "--data-root", "~/"+secret)
			check(flags, exitUsage, badWants, "memory-init", bad)

			check(result, exitOK, "目前授權", "memory-access")
			check(failure, exitUsage, "未變更授權|任何參數都不能放行", "memory-access", "--limit", "account:"+secret+"=read-only")
			check(where, exitUsage, "未變更授權|任何參數都不能放行", "memory-access", "--ephemeral-dir", filepath.Join(home, "隨拋"))
			// 命令不接受含憑證的對象，設定中仍可能有手動加入的。
			if err := memory.UpdateConfig(filepath.Join(home, ".munin"), func(config map[string]json.RawMessage) (err error) {
				if config["access_limits"], err = json.Marshal(map[string]string{"account:" + secret: "read-only"}); err == nil {
					config["ephemeral_dirs"], err = json.Marshal([]string{filepath.Join(home, "隨拋")})
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			check(where, exitOK, hidden+"|隨拋工作目錄："+hidden, "memory-access", "--list")
			check(result, exitOK, "已更新這台電腦的授權設定", "memory-access", "--limit", "account:"+secret+"=read-only") // 既有的項目不妨礙調整
			check(failure, exitFailed, "未變更授權", "memory-access", "--limit", secret+"=read-only")
			check(flags, exitUsage, "未顯示", "memory-access", "--limit", "account:x="+secret)
			munin(t, exitOK, "memory-access", "--limit", "account:"+secret+"=read-write", "--confirm")
			check(where, exitOK, "受限期間|"+hidden, "memory-access", "--list")
			if err := memory.UpdateConfig(filepath.Join(home, ".munin"), func(config map[string]json.RawMessage) error {
				delete(config, "access_periods") // 手動加入的限制不知道何時開始，之後的匯入會全部排除
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			munin(t, exitOK, "memory-access", "--remove-ephemeral-dir", filepath.Join(home, "隨拋"), "--confirm") // 既有的項目可以移除
			wantContains(t, munin(t, exitOK, "memory-access", "--list"), "隨拋工作目錄：無")

			for name, more := range map[string][]string{"memory-read": nil, "memory-check": {"樣本"}, "memory-search": {"--deep", "--budget", "9000", "樣本"}} {
				check(result, exitOK, "未提供", append([]string{name}, more...)...)
				check(where, exitOK, "檔名疑似含憑證，未顯示", append([]string{name}, more...)...)
				check(id, exitOK, "有內容含明確的憑證", append([]string{name}, more...)...)
				check(result, exitOK, "本專案："+f.idA, append([]string{name, "--project", secret}, more...)...)
				// 不在任何專案目錄時才採用宣告的識別，因此在沒有概覽的另一個家目錄檢查。
				useHome(t, t.TempDir())
				memoryInit(t, exitOK)
				t.Chdir(t.TempDir())
				check(result, exitOK, "本專案："+hidden, append([]string{name, "--project", secret}, more...)...)
				check(result, exitOK, "專案："+hidden, "settings", "--project", secret)
				check(id, exitFailed, "專案："+hidden+"|未完成：notify_mode", "settings", "--layer", "project", "--set", "notify_mode=quiet", "--project", secret)
				check(result, exitOK, "專案："+hidden, "memory-access", "--project", secret)
				check(result, exitOK, "專案："+hidden, "memory-policy", "--project", secret)
				useHome(t, home)
				t.Chdir(f.a)
				check(flags, exitUsage, badWants, name, bad)
				check(flags, exitUsage, "未顯示", name, "--budget", secret)
			}
			check(next, exitOK, "續讀：munin memory-search --continue", "memory-search", "長文")

			check(result, exitOK, "已保存", append([]string{"memory-write"}, preference("另一筆", "一般內容")...)...)
			check(next, exitNeedsConfirm, "同主題已有內容|未顯示原因|採用：munin", append([]string{"memory-write"}, preference("現值", "其他內容")...)...)
			check(failure, exitUsage, "任何參數都不能放行", append([]string{"memory-write"}, preference("含憑證", secret)...)...)
			check(failure, exitUsage, "輸入不符|未顯示", "memory-write", "--basis", "requested", "--id", "m-ffffffffffffffff", "--seen", "x", "--body", "內容")
			check(id, exitUsage, "任何參數都不能放行", "memory-write", "--basis", "requested", "--id", secret, "--seen", "x", "--body", "內容")
			check(id, exitUsage, "既有內容（識別 m-0000000000000020）", "memory-write", "--basis", "requested", "--id", "m-0000000000000020", "--seen", "x", "--title", "內容")
			check(where, exitNeedsConfirm, "乾淨", "memory-write", "--basis", "requested", "--id", cleanID, "--seen", "x", "--body", "改變")
			check(flags, exitUsage, "未顯示", "memory-write", bad)

			check(result, exitOK, "待確認：|"+hidden+"（PREFERENCES.md）", "memory-pending")
			check(where, exitOK, "待確認內容："+hidden+"（"+hidden+"）", "memory-pending")
			check(id, exitOK, "識別："+hidden, "memory-pending")
			check(next, exitOK, "將識別改為其他不重複的文字|捨棄：munin memory-pending --id m-", "memory-pending")
			check(failure, exitUsage, "任何參數都不能放行", "memory-pending", "--id", secret, "--seen", "x", "--discard")
			check(flags, exitUsage, "未顯示", "memory-pending", bad)

			check(result, exitOK, "目前生效的寫入策略", "memory-policy")
			check(failure, exitUsage, "未顯示", "memory-policy", "--strategy", secret)
			check(flags, exitUsage, "未顯示", "memory-policy", bad)

			check(result, exitOK, "專案：登入密碼（"+f.idA+"）|概覽："+hidden+"|甲簡介", "project-show", "--dir", f.a)
			check(where, exitUsage, "專案目錄的路徑|任何參數都不能放行", "project-show", "--dir", refused)
			check(result, exitOK, "未提供|版本：", "project-show", "--project", f.idB)
			check(next, exitNeedsConfirm, "登入密碼（"+f.idA+"）|概覽無法讀取或註解無法解析，不能排除是同一專案："+hidden+"|加上 --project", "project-show", "--dir", c)
			check(id, exitUsage, hidden, "project-show", "--project", secret)
			check(failure, exitFailed, "失敗", "project-show", "--dir", filepath.Join(projects, "不存在"))
			check(flags, exitUsage, badWants, "project-show", bad)

			check(result, exitOK, "無變化|概覽："+hidden, "project-update", "--dir", f.a)
			check(where, exitUsage, "專案目錄的路徑|任何參數都不能放行", "project-update", "--dir", refused)
			check(result, exitNeedsConfirm, "概覽尚未變更|未提供", "project-update", "--dir", f.b, "--progress", "新")
			check(next, exitNeedsConfirm, "登入密碼（"+f.idA+"）|概覽無法讀取或註解無法解析", "project-update", "--dir", c)
			check(id, exitUsage, "輸入不符", "project-update", "--dir", c, "--project", secret)
			check(failure, exitUsage, "任何參數都不能放行", "project-update", "--dir", f.a, "--seen", seen(t, f.a), "--summary", secret)
			check(failure, exitUsage, "輸入不符", "project-update", "--dir", f.a, "--doc", filepath.Join(home, "x.md"))
			check(flags, exitUsage, badWants, "project-update", bad)

			// 樣本中有兩個檔案的條目註解寫壞，同步因此停止，檔名含憑證時同樣不顯示。暫時移走它們之後，照原本的判準核對一般的結果。
			check(result, exitFailed, "同步因此停止|有問題的段落："+hidden, "memory-sync")
			broken := []string{filepath.Join(f.library, "project-overviews", secret+".md"), filepath.Join(f.library, "lessons", "red", secret+".md")}
			for _, name := range broken {
				if err := os.Rename(name, name+".aside"); err != nil {
					t.Fatal(err)
				}
			}
			check(result, exitOK, "未納入同步：PREFERENCES.md，疑似含憑證|未納入同步："+hidden, "memory-sync")
			for _, name := range broken {
				if err := os.Rename(name+".aside", name); err != nil {
					t.Fatal(err)
				}
			}
			check(failure, exitUsage, "帳號密碼", "memory-sync", "--remote", "https://user:"+value+"@example.invalid/x.git")
			check(flags, exitUsage, "未顯示", "memory-sync", bad)
			check(where, exitOK, "專案："+f.idA+"|位置："+hidden, "settings")
			check(failure, exitUsage, "未顯示", "settings", "--set", secret)
			check(flags, exitUsage, badWants, "settings", bad)

			// 整理的候選不含有憑證的內容。
			f.add(t, "decisions/tidy.md", item(40, "整理甲", "decision", `"global"`, "active", "", "整理的正文"))
			f.add(t, "decisions/tidy.md", item(41, "整理乙", "decision", `"global"`, "active", "", "整理的正文"))
			var device struct{ ID string }
			munin(t, exitOK, "keeper-status")
			if err := json.Unmarshal([]byte(readFile(t, filepath.Join(home, ".munin", "device.json"))), &device); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(f.library, "keeper.json"), `{"manager":"`+device.ID+`"}`)
			taskState(t, home, `"memory-dedupe":{"result":"pending","decisions":1}`)
			check(result, exitOK, "Keeper：未啟用|正文相同|內容：整理乙（", "keeper-status", "--pending")
			taskState(t, home, "壞")
			check(failure, exitFailed, "無法讀取 Keeper 狀態|"+hidden, "keeper-status")
			taskState(t, home, "")
			check(flags, exitUsage, badWants, "keeper-status", bad)
			taskState(t, home, `"memory-dedupe":{"result":"pending","decisions":1}`)
			check(result, exitOK, "已記錄：memory-dedupe", "keeper-done", "memory-dedupe")
			check(failure, exitFailed, "失敗|"+hidden, "keeper-done", secret)
			check(flags, exitUsage, badWants, "keeper-done", bad)
			os.Remove(filepath.Join(f.library, "keeper.json"))

			guidance := filepath.Join(home, ".claude", "CLAUDE.md")
			write(t, guidance, memory.GuidanceMarker+" -->\n")
			if err := memory.ConnectAccount(filepath.Join(home, ".munin"), guidance, "claude/default"); err != nil {
				t.Fatal(err)
			}
			check(result, exitOK, "Munin 啟動訊息|未提供", "claude-session-start")
			check(flags, exitUsage, badWants, "claude-session-start", bad)

			note, chats := filepath.Join(sources, fmt.Sprint(len(secret)), "匯入.md"), filepath.Join(sources, fmt.Sprint(len(secret)), "對話")
			write(t, note, "- 樣本筆記\n- 樣本 "+secret+"\n")
			claudeChat(t, chats, 1, f.a, said{"user", "2026-01-02", "樣本對話"}, said{"user", "2026-01-02", "樣本 " + secret})
			allowNote := []string{"memory-import-source", "--allow", "document", "--path", note}
			check(next, exitNeedsConfirm, "由你本人授權", allowNote...)
			check(result, exitOK, "已授權", append(allowNote, "--confirm")...)
			check(where, exitUsage, "任何參數都不能放行", "memory-import-source", "--allow", "document", "--path", filepath.Join(home, "匯入.md"), "--confirm")
			check(id, exitUsage, "任何參數都不能放行", append(allowNote, "--source-account", secret, "--confirm")...)
			// 命令不接受含憑證的位置，設定中仍可能有手動加入的。
			if err := memory.UpdateConfig(filepath.Join(home, ".munin"), func(config map[string]json.RawMessage) (err error) {
				var all []memory.ImportSource
				if err = json.Unmarshal(config["import_sources"], &all); err == nil {
					config["import_sources"], err = json.Marshal(append(all, memory.ImportSource{Format: "document", Path: filepath.Join(home, "匯入.md"), Account: secret}))
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			check(where, exitOK, hidden, "memory-import-source")
			check(failure, exitUsage, "輸入不符", "memory-import-source", "--remove", secret)
			check(flags, exitUsage, "未顯示", "memory-import-source", bad)
			allow(t, "claude-sessions", chats)
			check(result, exitOK, "樣本筆記|全部疑似含憑證 1 項|新增或更新 1 個對話|"+hidden, "memory-import")
			check(result, exitOK, "未提供：2 處|匯入.md\n  第 2 行，|.jsonl\n  第 2 行（2026-01-02，使用者），", "memory-import", "--hidden")
			check(failure, exitUsage, "輸入不符", "memory-import", "--from", secret)
			check(flags, exitUsage, "未顯示", "memory-import", bad)
			_, items := waiting(t)
			applyNote := []string{"memory-import-apply", "--item", items[0][0]}
			check(failure, exitUsage, "任何參數都不能放行", append(applyNote, asPreference("global", "樣本", secret)...)...)
			check(id, exitUsage, "輸入不符", "memory-import-apply", "--item", secret, "--skip")
			check(result, exitOK, "已保存", append(applyNote, asPreference("global", "匯入樣本", "匯入內容")...)...)
			check(flags, exitUsage, "未顯示", "memory-import-apply", bad)
			chat := regexp.MustCompile(`claude-chat:[0-9a-f]{16}`).FindString(readFile(t, filepath.Join(f.library, "history", "2026-01.md")))
			check(result, exitOK, "樣本對話|1 段疑似含憑證", "memory-history", chat)
			check(failure, exitUsage, "輸入不符", "memory-history", secret)
			check(flags, exitUsage, "未顯示", "memory-history", bad)

			// 一筆的檔名含憑證，另一筆的正文含憑證。
			at := func(id string) []string {
				for _, name := range names(snapshot(t, f.library)) {
					if strings.HasSuffix(name, ".md") {
						for _, e := range memory.ParseDocument([]byte(readFile(t, filepath.Join(f.library, name)))).Entries() {
							if e.ID == id {
								return []string{"--id", id, "--seen", e.Version()}
							}
						}
					}
				}
				t.Fatal("找不到 " + id)
				return nil
			}
			const named, unsafe = "m-0000000000000016", "m-0000000000000020"
			check(result, exitOK, "已封存（"+hidden, append([]string{"memory-archive"}, at(named)...)...)
			check(result, exitOK, "已恢復使用（"+hidden, append([]string{"memory-archive", "--undo"}, at(named)...)...)
			check(failure, exitUsage, "任何參數都不能放行", append([]string{"memory-archive"}, at(unsafe)...)...)
			check(result, exitOK, "已停止使用（"+hidden, append([]string{"memory-forget"}, at(named)...)...)
			check(next, exitNeedsConfirm, "遺忘後無法復原", append([]string{"memory-forget"}, at(unsafe)...)...)
			check(result, exitOK, "可復原：1 筆|"+hidden, "memory-restore")
			check(next, exitNeedsConfirm, "對象："+hidden+"|隔離中的復原內容："+hidden+"|範圍代碼：", "memory-purge", "--id", named)
			check(result, exitOK, "已清除", "memory-purge", "--id", named, "--confirm", field(t, munin(t, exitNeedsConfirm, "memory-purge", "--id", named), "範圍代碼："))
			for _, name := range []string{"memory-archive", "memory-forget", "memory-restore", "memory-purge"} {
				more := []string{"--id", secret}
				if name == "memory-archive" || name == "memory-forget" {
					more = append(more, "--seen", "x")
				}
				check(failure, exitUsage, "任何參數都不能放行", append([]string{name}, more...)...)
				check(flags, exitUsage, "未顯示", name, bad)
			}

			// 記憶庫不見時，錯誤訊息帶有完整路徑。
			if err := os.Rename(f.library, f.library+"-moved"); err != nil {
				t.Fatal(err)
			}
			for _, args := range [][]string{
				{"memory-read"}, {"memory-check"}, {"memory-search", "樣本"}, {"memory-pending"}, {"memory-policy"},
				append([]string{"memory-write"}, preference("甲", "乙")...),
				{"memory-write", "--basis", "requested", "--id", cleanID, "--seen", cleanVersion, "--body", "乙"},
				{"project-show"}, {"project-update"},
				{"memory-import"}, append(allowNote, "--confirm"), append(applyNote, "--skip"), {"memory-history", chat},
				{"memory-archive", "--id", cleanID, "--seen", cleanVersion}, {"memory-forget", "--id", cleanID, "--seen", cleanVersion},
				{"memory-restore"}, {"memory-restore", "--id", cleanID}, {"memory-purge", "--id", cleanID},
			} {
				check(failure, exitFailed, hidden, args...)
			}
			check(failure, exitOK, hidden, "claude-session-start")
			check(failure, exitFailed, hidden, "memory-init", "--data-root", os.TempDir(), "--confirm") // 包含本機狀態目錄，訊息引用它的路徑

			for name := range commands {
				if !maskSecrets(name) {
					continue
				}
				for _, kind := range []string{result, failure, flags} {
					if !covered[name][kind] {
						t.Errorf("%s 的%s沒有列入檢查", name, kind)
					}
				}
			}
			if out := munin(t, exitUsage, secret); strings.Contains(out, value) {
				t.Errorf("未知命令的提示含憑證：\n%s", out)
			}
		})
	}
}

// 遮蔽不依賴各命令的做法：任何經由 run 執行的記憶與專案命令，直接印出的憑證也不會出現。
func TestMaskingDoesNotDependOnTheCommand(t *testing.T) {
	for _, name := range []string{"memory-leak", "project-leak"} {
		commands[name] = command{"", func(args []string, stdout, stderr io.Writer) int {
			fmt.Fprint(stdout, "第一行\n密碼：")
			fmt.Fprint(stdout, "hunter\n第三行 token：\n\npassword:\nhunter\n第七行\n")
			fmt.Fprintln(stderr, "失敗： open", args[0])
			fmt.Fprint(stdout, "最後一行\r\n")
			fmt.Fprintf(stderr, "項目：%s 後文\n", args[1])
			return exitFailed
		}}
		defer delete(commands, name)
		const h = memory.Hidden
		for _, text := range fixedCredentials { // 逐一執行，私鑰的起始標記才不會連帶遮蔽其他項目
			var stdout, stderr bytes.Buffer
			if code := run([]string{name, "/x/ghp_abcdefghijklmnop.md", text}, &stdout, &stderr); code != exitFailed {
				t.Errorf("結束碼 %d", code)
			}
			if want := "第一行\n" + h + "\n" + h + "\n" + h + "\n" + h + "\n" + h + "\n第七行\n最後一行\r\n"; stdout.String() != want {
				t.Errorf("實際 %q\n預期 %q", stdout.String(), want)
			}
			if want := "失敗：" + h + "\n項目：" + h + "\n"; stderr.String() != want {
				t.Errorf("%s\n實際 %q\n預期 %q", text, stderr.String(), want)
			}
		}
		var both bytes.Buffer
		run([]string{name, "x", "y"}, &both, &both) // 共用同一個輸出時保留先後順序
		if out := both.String(); strings.Index(out, "失敗： open x") > strings.Index(out, "最後一行") {
			t.Errorf("順序改變：\n%s", out)
		}
	}
	// 沒有繞過出口的寫法。
	direct := regexp.MustCompile(`os\.Std(out|err)|fmt\.Print`)
	for _, pattern := range []string{"*.go", "../../memory/*.go"} {
		files, err := filepath.Glob(pattern)
		if err != nil || len(files) == 0 {
			t.Fatal(pattern, err)
		}
		for _, name := range files {
			if name == "main.go" || strings.HasSuffix(name, "_test.go") {
				continue
			}
			if data, _ := os.ReadFile(name); direct.Match(data) {
				t.Errorf("%s 直接寫到標準輸出", name)
			}
		}
	}
}

// 說明、一般訊息與只提到標示詞的內容不受影響。
func TestMaskingKeepsOrdinaryOutput(t *testing.T) {
	f := newReadFixture(t)
	for name := range commands {
		if maskSecrets(name) {
			wantLacks(t, munin(t, exitUsage, name, "-h"), memory.Hidden)
		}
	}
	secretly := newProject(t, filepath.Join(f.home, "重設密碼"), "丙")
	out := munin(t, exitOK, "project-update", "--dir", secretly, "--summary", "Token 用量")
	out += munin(t, exitNeedsConfirm, "project-show", "--dir", newProject(t, filepath.Join(f.home, "另處", "重設密碼"), "丁")) // 候選名稱含標示詞
	out += remember(t, exitOK, preference("重設密碼", "密碼存在管理員", "--not-secret")...)
	out += munin(t, exitOK, "memory-search", "重設密碼")
	out += munin(t, exitOK, "memory-read")
	wantContains(t, out, "重設密碼（p-", "密碼存在管理員", "Token 用量")
	wantLacks(t, out, memory.Hidden)
}

// B12：私鑰的起始標記之後，不論接著什麼內容、有沒有結尾，到這段文字結束都不顯示，也不保存。
// 遮蔽結果只由行數決定，與內容無關，因此沒有能洩漏的寫法。標記以前的內容照常顯示。
func TestNothingAfterThePEMMarkerIsShownOrSaved(t *testing.T) {
	pieces := []string{"\n", "\n", "\r\n", "\n# ", "\n> ", "\n\t", " ", "U1lOVEhF", "VA==", "/", "：", "\u200b", "後文", "\n- 進度：done",
		"-----END PRIVATE KEY-----", "-----BEGIN " + "PRIVATE KEY-----", "password=x", "ghp_abcdefghijklmnop"}
	property := func(any string, picks []uint8) bool {
		rest := any
		for _, i := range picks {
			rest += pieces[int(i)%len(pieces)]
		}
		text := "-----BEGIN " + "PRIVATE KEY-----" + rest + "尾" // 最後一行一定有看得見的內容
		want := "前文\n位置：" + memory.Hidden + strings.Repeat("\n"+memory.Hidden, strings.Count(rest, "\n"))
		var explicit *memory.SecretError
		return memory.MaskSecrets("前文\n位置：/x/# "+text) == want && errors.As(memory.CheckSecret(text, true), &explicit)
	}
	if err := quick.Check(property, &quick.Config{MaxCount: 2000, Rand: rand.New(rand.NewSource(1))}); err != nil {
		t.Error(err)
	}
}

// B12：各種寫法的私鑰區塊，經由共同出口只看得到標記以前的內容，出現在專案路徑時不登記也不顯示。
func TestMaskingCoversTheWholePEMBlock(t *testing.T) {
	const (
		begin = "-----BEGIN " + "PRIVATE KEY-----"
		end   = "-----END PRIVATE KEY-----"
		body  = "U1lOVEhFVElDVEVTVA=="
	)
	home := newUser(t)
	memoryInit(t, exitOK)
	for name, lines := range map[string][]string{
		"完整":       {begin, body, body, end},
		"CRLF":     {begin + "\r", body + "\r", end + "\r"},
		"縮排":       {"    " + begin, "    " + body, "    " + end},
		"Tab 縮排":   {"\t" + begin, "\t" + body, "\t" + end},
		"引用區塊":     {"> " + begin, "> " + body, "> " + end},
		"巢狀引用與清單":  {"> - " + begin, "> >   " + body, "> >   " + end},
		"註解與行號":    {"# 1: " + begin, "# 2: " + body, "# 3: " + end},
		"程式碼區塊":    {"```", begin, body, end, "```"},
		"含標頭欄位":    {begin, "Proc-Type: 4,ENCRYPTED", "", body, end},
		"正文很短":     {begin, "QUJD", end},
		"兩個區塊":     {begin, body, end, begin, body, end},
		"沒有結尾":     {begin, body, "QUJDREVG"},
		"沒有結尾的引用":  {"> " + begin + "\r", "> Proc-Type: 4,ENCRYPTED\r", ">\r", "> " + body + "\r", "> QUJDREVG"},
		"沒有結尾的註解":  {"# " + begin, "# " + body},
		"沒有結尾的短行":  {begin, "U1lOVEhF", "VElDVEVT", "VA=="},
		"全形與看不見的字": {strings.ReplaceAll(begin, "-", "－"), body, strings.Replace(end, "END", "E\u200bND", 1)},
	} {
		t.Run(name, func(t *testing.T) {
			block := strings.Join(lines, "\n")
			secret := []string{body, "QUJD", "BEGIN", "END", "ENCRYPTED", "U1lO", "VElD", "VA=="}
			out := memory.MaskSecrets("前文\n位置：/x/" + block + "\n- 進度：done\nmunin memory-read\n後文")
			wantLacks(t, out, append(secret, "done", "memory-read", "後文")...)
			wantContains(t, out, "前文\n位置："+map[bool]string{true: "/x/```\n"}[lines[0] == "```"]+memory.Hidden+"\n")

			dir := filepath.Join(home, name, block)
			if os.MkdirAll(dir, 0o700) != nil {
				t.Skip("檔案系統不接受這個名稱")
			}
			before := snapshot(t, home)
			for _, args := range [][]string{{"project-update", "--dir", dir, "--name", "樣本"}, {"project-show", "--dir", dir}} {
				out := munin(t, exitUsage, args...)
				wantLacks(t, out, append(secret, "概覽：", "狀態")...)
				wantContains(t, out, "專案目錄的路徑", "任何參數都不能放行")
			}
			wantSame(t, before, snapshot(t, home))
		})
	}
}
