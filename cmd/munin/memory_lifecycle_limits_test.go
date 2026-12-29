package main

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"milktea-munin/memory"
)

const hereOnlyTopic = "來源只授權乙的合成主題"

// hereOnly 是匯入把對話暫不處理之後的狀態：Markdown 的索引上只有乙，這台電腦的匯入紀錄另外記下甲。
// 命令都由不受限的旁觀專案執行。情境沿用 TestSourceLimitedToTheIdentifiedProjectStillKeepsItsLimit。
type hereOnly struct {
	*tierWorld
	idA, level     string
	index          memory.Entry
	id             []string // 索引的 --id 與 --seen
	decision       []string // 同一個對話得到的全域決定，沒有要求時為 nil
	config, record string
}

// newHereOnly 的 control 表示先完成重新匯入才限制甲，索引上已有甲。decision 另由同一個對話保存一筆全域決定。
func newHereOnly(t *testing.T, level string, control, decision bool) *hereOnly {
	t.Helper()
	w := newTierWorld(t)
	h := &hereOnly{tierWorld: w, level: level, config: w.path(".munin", "config.json"), record: w.path(".munin", "import-record.json")}
	a, b := newProject(t, w.path("A"), "甲"), newProject(t, w.path("Root", "B"), "乙")
	idA, idB := w.register(a, "甲"), w.register(b, "乙")
	h.idA = idA
	w.must(os.MkdirAll(filepath.Join(b, "B"), 0o700))
	w.must(os.Rename(a, a+"-former"))
	w.must(os.Symlink(w.path("Root"), a))
	claudeChat(t, w.chats, 1, filepath.Join(a, "B"), said{"user", "2026-02-02", hereOnlyTopic})
	w.Chdir(w.caller)
	allow(t, "claude-sessions", w.chats, "--only-project", idB)
	prefer(t, "history_import=full")
	if decision {
		_, items := wantWaiting(t, 1, "--ai", "none", "--account", "none")
		out := apply(t, exitOK, items[0], "--kind", "decision", "--scope", "global", "--title", "合成決定", "--body", "合成的全域決定。")
		h.decision = []string{"--id", idOf(t, out), "--seen", versionOf(t, out)}
	} else {
		w.imported()
	}
	w.must(os.Remove(a))
	w.must(os.Symlink(b, a))
	if control {
		w.imported() // 沒有限制時，重新匯入會把甲寫進索引
	}
	w.limit(idA, level)
	if !control {
		w.imported() // 甲受限時這次匯入不能改寫索引，只在這台電腦記下甲
	}
	h.index = only(t, slices.DeleteFunc(stored(t, w.path("agents-memory"), "active"), func(e memory.Entry) bool { return e.Kind != "history" }))
	h.id = []string{"--id", h.index.ID, "--seen", h.index.Version()}
	if got := w.scopes(); control != strings.Contains(strings.Join(got, ""), idA) || !strings.Contains(readFile(t, h.record), idA) {
		t.Fatalf("前提不成立：索引 %v，匯入紀錄：\n%s", got, readFile(t, h.record))
	}
	return h
}

func (h *hereOnly) run(args ...string) (int, string) { return h.call(h.caller, args...) }

func (h *hereOnly) ok(want int, args ...string) string {
	h.Helper()
	code, out := h.run(args...)
	if code != want {
		h.Fatalf("munin %q 結束碼 %d，預期 %d：\n%s", args, code, want, out)
	}
	return out
}

// relax 解除甲的限制，放寬須本人確認。
func (h *hereOnly) relax() {
	h.Helper()
	h.ok(exitOK, "memory-access", "--limit", "project:"+h.idA+"=read-write", "--confirm")
}

// forgotten 在甲不受限的期間遺忘索引，之後甲再度受限。
func (h *hereOnly) forgotten() {
	h.Helper()
	h.relax()
	h.ok(exitOK, append([]string{"memory-forget"}, h.id...)...)
	h.limit(h.idA, h.level)
}

// code 是甲不受限的期間取得的徹底刪除確認代碼，之後甲再度受限。
func (h *hereOnly) code() string {
	h.Helper()
	h.relax()
	code := field(h.T, h.ok(exitNeedsConfirm, "memory-purge", "--id", h.index.ID), "範圍代碼：")
	h.limit(h.idA, h.level)
	return code
}

// lost 讓唯一的一筆復原紀錄讀不懂（換過金鑰），回傳它的代號。
func (h *hereOnly) lost() string {
	h.Helper()
	h.must(os.WriteFile(h.path(".munin", "forgotten.key"), []byte(strings.Repeat("0", 64)+"\n"), 0o600))
	return h.recordCode()
}

func (h *hereOnly) recordCode() string {
	h.Helper()
	batches := batchesOf(h.T, snapshot(h.T, h.home))
	if len(batches) != 1 {
		h.Fatalf("應只有一筆復原紀錄：%v", batches)
	}
	return "1-" + shortSum(batches[0])
}

// kept 是不能改變的資料：記憶庫、復原紀錄與匯入紀錄。
func (h *hereOnly) kept() map[string]string {
	h.Helper()
	files := snapshot(h.T, h.home)
	maps.DeleteFunc(files, func(name, _ string) bool {
		return !strings.HasPrefix(name, "agents-memory/") && !strings.HasPrefix(name, ".munin/forgotten.") && !strings.HasPrefix(name, ".munin/import-record.json")
	})
	return files
}

// refused 核對命令以結束碼 1 拒絕並說明 why，沒有說出索引、對話、來源位置與甲，也沒有變更資料。
func (h *hereOnly) refused(why string, args ...string) {
	h.Helper()
	before := h.kept()
	code, out := h.run(args...)
	if code != exitFailed || !strings.Contains(out, why) {
		h.Errorf("munin %q 結束碼 %d，預期 %d 並說明「%s」：\n%s", args, code, exitFailed, why, out)
	}
	wantLacks(h.T, out, hereOnlyTopic, h.index.ID, h.chats, h.idA)
	wantSame(h.T, before, h.kept())
}

// setConfig 改寫本機設定的一個鍵，代表另一個程序或使用者的改動。
func setConfig(t *testing.T, config, key string, value any) {
	t.Helper()
	now := map[string]json.RawMessage{}
	data, err := json.Marshal(value)
	if err == nil {
		err = json.Unmarshal([]byte(readFile(t, config)), &now)
	}
	if err != nil {
		t.Fatal(err)
	}
	now[key] = data
	text, err := json.MarshalIndent(now, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	write(t, config, string(text)+"\n")
}

// 來源設定的格式錯誤時（Reviewer B 第 24 輪的 B31-1），匯入紀錄仍讀得到，其中的限制照樣套用。
// 限制允許時不因此拒絕：甲不受限的對照組照常完成。
func TestLifecycleKeepsLocalLimitsWhenSourcesAreUnusable(t *testing.T) {
	for _, level := range []string{"isolated", "read-only"} {
		for _, operation := range []string{"遺忘", "復原", "預覽徹底刪除", "對照：甲不受限時遺忘", "對照：甲不受限時復原"} {
			t.Run(level+"／"+operation, func(t *testing.T) {
				h := newHereOnly(t, level, false, false)
				control := strings.HasPrefix(operation, "對照")
				if strings.HasSuffix(operation, "復原") {
					h.forgotten()
				}
				if control {
					h.relax()
				}
				setConfig(t, h.config, "import_sources", map[string]string{})
				args := append([]string{"memory-forget"}, h.id...)
				switch {
				case strings.HasSuffix(operation, "復原"):
					args = []string{"memory-restore", "--id", h.index.ID}
				case operation == "預覽徹底刪除":
					args = []string{"memory-purge", "--id", h.index.ID}
				}
				if control {
					h.ok(exitOK, args...)
					return
				}
				h.refused("受限", args...)
			})
		}
	}
}

// 讀不懂的復原紀錄把對話識別寫成等價的 JSON 跳脫時（Reviewer B 第 24 輪的 B31-2），仍認得它提到的對話，套用這台電腦已知的限制。
func TestUnreadableRecordsKeepLocalLimitsWhenChatsAreEscaped(t *testing.T) {
	forms := map[string]string{"一層跳脫": `claude-chat\u003a`, "兩層跳脫": `claude-chat\\u003a`, "沒有跳脫而換過金鑰": ""}
	for _, level := range []string{"isolated", "read-only"} {
		for _, form := range slices.Sorted(maps.Keys(forms)) {
			for _, control := range []bool{false, true} {
				name := level + "／" + form
				if control {
					name += "／對照：甲不受限"
				}
				t.Run(name, func(t *testing.T) {
					h := newHereOnly(t, level, false, false)
					h.forgotten()
					code := ""
					if forms[form] == "" {
						code = h.lost()
					} else {
						path := h.path(".munin", "forgotten.json")
						text := readFile(t, path)
						if !strings.Contains(text, "claude-chat:") {
							t.Fatalf("前提不成立，紀錄沒有對話識別：\n%s", text)
						}
						write(t, path, strings.ReplaceAll(text, "claude-chat:", forms[form]))
						code = h.recordCode()
					}
					args := []string{"memory-purge", "--record", code}
					if control {
						h.relax()
						wantContains(t, h.ok(exitNeedsConfirm, args...), code) // 確實是讀不懂的紀錄，而且不受限時可以移除
						return
					}
					h.refused("受限", args...)
					h.refused("受限", append(args, "--confirm", "0000000000000000")...)
				})
			}
		}
	}
}

// limitsUnknown 是無法確認本機限制時固定說明的一部分。
const limitsUnknown = "import-record.json 無法讀取"

// 匯入紀錄讀不到時（Reviewer B 第 24 輪的 B31-3 與 Coordinator 的裁定），這台電腦已知的限制無法確認：
// 對匯入的索引與提到匯入對話的復原紀錄一律拒絕，不顯示細節、不變更、不移除，並說明要先修復哪一個檔案。
func TestLifecycleRefusesWhenLocalLimitsAreUnknown(t *testing.T) {
	damages := map[string]func(t *testing.T, h *hereOnly){
		"JSON 無法解析": func(t *testing.T, h *hereOnly) { write(t, h.record, "{") },
		"內容是 null":  func(t *testing.T, h *hereOnly) { write(t, h.record, "null\n") },
		"欄位型別不符": func(t *testing.T, h *hereOnly) {
			text := readFile(t, h.record)
			if !strings.Contains(text, `"scope":[`) {
				t.Fatalf("前提不成立，紀錄沒有範圍：\n%s", text)
			}
			write(t, h.record, strings.Replace(text, `"scope":[`, `"scope":"project:p-0000000000000000","was":[`, 1))
		},
		"部分項目損壞": func(t *testing.T, h *hereOnly) {
			write(t, h.record, strings.Replace(readFile(t, h.record), "{", `{"claude-chat:0000000000000000": "合成的損壞項目",`, 1))
		},
		"不是一般檔案": func(t *testing.T, h *hereOnly) {
			h.must(os.Remove(h.record))
			h.must(os.Mkdir(h.record, 0o700))
		},
		"讀不到": func(t *testing.T, h *hereOnly) {
			if runtime.GOOS == "windows" || os.Geteuid() == 0 {
				t.Skip("這個環境不能以權限阻擋讀取")
			}
			h.must(os.Chmod(h.record, 0))
			t.Cleanup(func() { _ = os.Chmod(h.record, 0o600) })
		},
	}
	operations := []string{"封存", "恢復封存", "遺忘", "預覽徹底刪除", "確認徹底刪除", "復原", "預覽徹底刪除已遺忘的索引", "移除讀不懂的復原紀錄"}
	for _, level := range []string{"isolated", "read-only", "read-write"} { // 甲不受限時也無從確認，一律拒絕
		for _, damage := range slices.Sorted(maps.Keys(damages)) {
			for _, operation := range operations {
				t.Run(level+"／"+damage+"／"+operation, func(t *testing.T) {
					first := level
					if level == "read-write" { // 先以隔離建立情境，損壞紀錄以前才解除
						first = "isolated"
					}
					h := newHereOnly(t, first, false, false)
					args, list := append([]string{"memory-forget"}, h.id...), false
					switch operation {
					case "封存":
						args[0] = "memory-archive"
					case "恢復封存":
						args = append([]string{"memory-archive", "--undo"}, h.id...)
					case "預覽徹底刪除":
						args = []string{"memory-purge", "--id", h.index.ID}
					case "確認徹底刪除":
						args = []string{"memory-purge", "--id", h.index.ID, "--confirm", h.code()}
					case "復原", "預覽徹底刪除已遺忘的索引", "移除讀不懂的復原紀錄":
						h.forgotten()
						args, list = []string{"memory-restore", "--id", h.index.ID}, true
						if operation == "預覽徹底刪除已遺忘的索引" {
							args = []string{"memory-purge", "--id", h.index.ID}
						} else if operation != "復原" {
							args = []string{"memory-purge", "--record", h.lost()}
						}
					}
					if level == "read-write" {
						h.relax()
					}
					damages[damage](t, h)
					if damage == "讀不到" { // 比對時要能讀取，內容沒有因此改變
						h.must(os.Chmod(h.record, 0o600))
					}
					before := h.kept()
					if damage == "讀不到" {
						h.must(os.Chmod(h.record, 0))
					}
					code, out := h.run(args...)
					if code != exitFailed || !strings.Contains(out, limitsUnknown) || !strings.Contains(out, "請先修復") {
						t.Errorf("munin %q 結束碼 %d，預期 %d 並說明要先修復匯入紀錄：\n%s", args, code, exitFailed, out)
					}
					wantLacks(t, out, hereOnlyTopic, h.index.ID, h.chats, h.idA)
					if list { // 清單也不列出
						wantLacks(t, h.ok(exitOK, "memory-restore"), hereOnlyTopic, h.index.ID, h.chats, h.idA, strings.TrimPrefix(args[len(args)-1], "1-"))
					}
					if damage == "讀不到" {
						h.must(os.Chmod(h.record, 0o600))
					}
					wantSame(t, before, h.kept())
				})
			}
		}
	}

	// 對照：一般條目不受影響，檔案不存在也不算無法確認。
	t.Run("對照：匯入紀錄無法解析時，一般條目照常遺忘與復原", func(t *testing.T) {
		h := newHereOnly(t, "isolated", false, false)
		h.Chdir(h.caller)
		target := saved(t, "合成標題", "合成正文")
		h.Chdir(h.home)
		write(t, h.record, "{")
		before := snapshot(t, h.path("agents-memory", "history"))
		h.ok(exitOK, append([]string{"memory-forget"}, target...)...)
		wantContains(t, h.ok(exitOK, "memory-restore"), target[1])
		h.ok(exitOK, "memory-restore", "--id", target[1])
		wantSame(t, before, snapshot(t, h.path("agents-memory", "history")))
	})
	t.Run("同一對話的全域決定仍可預覽，連帶的索引不顯示也不處理", func(t *testing.T) {
		h := newHereOnly(t, "isolated", false, true)
		h.relax()
		write(t, h.record, "{")
		before := h.kept()
		wantLacks(t, h.ok(exitNeedsConfirm, "memory-purge", "--id", h.decision[1]), h.index.ID)
		code, out := h.run(append([]string{"memory-forget"}, h.decision...)...) // 決定來自對話，遺忘要更新匯入紀錄，因此也不能完成
		if code != exitFailed {
			t.Errorf("結束碼 %d，預期 %d：\n%s", code, exitFailed, out)
		}
		wantLacks(t, out, h.index.ID)
		wantSame(t, before, h.kept())
	})
	t.Run("對照：沒有匯入紀錄檔時不拒絕", func(t *testing.T) {
		h := newHereOnly(t, "isolated", false, false)
		h.relax()
		h.must(os.Remove(h.record))
		h.ok(exitOK, append([]string{"memory-forget"}, h.id...)...)
		h.ok(exitOK, "memory-restore", "--id", h.index.ID)
	})
}

// Reviewer A 第 24 輪補測的情境：本機限制也作用在一併處理的相關內容，以及取得代碼或記憶庫的鎖之後才收緊的授權。
func TestLocalLimitsReachRelatedItemsAndLateChanges(t *testing.T) {
	for _, level := range []string{"isolated", "read-only"} {
		t.Run(level+"／遺忘同一對話的全域決定時不連帶停用受限的索引", func(t *testing.T) {
			h := newHereOnly(t, level, false, true)
			history := snapshot(t, h.path("agents-memory", "history"))
			out := h.ok(exitNeedsConfirm, "memory-purge", "--id", h.decision[1])
			if level == "isolated" {
				wantLacks(t, out, h.index.ID, h.idA)
			}
			out = h.ok(exitOK, append([]string{"memory-forget"}, h.decision...)...)
			wantContains(t, out, "授權")
			if level == "isolated" {
				wantLacks(t, out, h.index.ID, h.idA)
			}
			wantSame(t, history, snapshot(t, h.path("agents-memory", "history")))
			if entries := stored(t, h.path("agents-memory"), "active"); slices.ContainsFunc(entries, func(e memory.Entry) bool { return e.ID == h.decision[1] }) {
				t.Error("決定應已遺忘")
			}
		})
		t.Run(level+"／兩者一起遺忘後甲才受限，決定不能復原或徹底刪除", func(t *testing.T) {
			h := newHereOnly(t, level, false, true)
			h.relax()
			h.ok(exitOK, append([]string{"memory-forget"}, h.decision...)...)
			if _, err := os.Stat(h.path("agents-memory", "history", "2026-02.md")); err == nil && strings.Contains(readFile(t, h.path("agents-memory", "history", "2026-02.md")), h.index.ID) {
				t.Fatal("前提不成立：索引應隨決定一併停用")
			}
			h.limit(h.idA, level)
			h.refused("受限", "memory-restore", "--id", h.decision[1])
			h.refused("受限", "memory-purge", "--id", h.decision[1])
		})
		t.Run(level+"／取得有效代碼後才限制甲，再確認徹底刪除", func(t *testing.T) {
			h := newHereOnly(t, level, false, false)
			h.refused("受限", "memory-purge", "--id", h.index.ID, "--confirm", h.code())
		})
		for _, operation := range []string{"遺忘", "確認徹底刪除"} {
			t.Run(level+"／兩個鎖之間才限制甲／"+operation, func(t *testing.T) {
				h := newHereOnly(t, level, false, false)
				h.relax()
				args := append([]string{"memory-forget"}, h.id...)
				if operation != "遺忘" {
					args = []string{"memory-purge", "--id", h.index.ID, "--confirm", field(t, h.ok(exitNeedsConfirm, "memory-purge", "--id", h.index.ID), "範圍代碼：")}
				}
				old, done := memory.AfterListing, false
				defer func() { memory.AfterListing = old }()
				memory.AfterListing = func(string) { // 命令已持有記憶庫的鎖，還沒有取得本機設定的鎖
					if !done && libraryLocked(h.home) {
						done = true
						setConfig(t, h.config, "access_limits", map[string]string{"project:" + h.idA: level})
					}
				}
				h.refused("受限", args...)
				memory.AfterListing = old
				if !done {
					t.Fatal("沒有經過預期的時點")
				}
			})
		}
	}
}
