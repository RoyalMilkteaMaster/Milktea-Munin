package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"milktea-munin/environment"
)

// 匯入的正常流程不能被授權的核對擋下。每一種流程的結束碼、輸出與寫入的檔案，都與 testdata/import_normal.golden 相同。
// 這份結果由主線 fbe80ee 產生（前八種流程與 579261f 產生的相同），之後加嚴檢查時必須仍然通過。確實要改變行為時，以 MUNIN_UPDATE_GOLDEN=1 重新產生，並逐項說明差異。
func TestNormalImportFlowsAreNotBlocked(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("結果含路徑的寫法，只在類 Unix 系統比對")
	}
	const day = normalDay
	golden := filepath.Join(sourceDir(t), "testdata", "import_normal.golden") // 各流程會切換工作目錄
	flows := []struct {
		name string
		run  func(n *normalFlow)
	}{
		{"依來源篩選", func(n *normalFlow) {
			n.step("memory-import", "--from", "claude-sessions")
			n.step("memory-import", "--from", "codex-sessions")
			n.step("memory-import", "--from", "claude-memory")
			n.step("memory-import")
		}},
		{"依 AI 篩選", func(n *normalFlow) {
			n.step("memory-import", "--only-ai", "claude")
			n.step("memory-import", "--only-ai", "codex")
			n.step("memory-import")
		}},
		{"合併的索引", func(n *normalFlow) {
			n.step("memory-import")
			n.merge(n.claude, n.codex)
			for _, filter := range [][]string{{"--from", "claude-sessions"}, {"--only-ai", "claude"}, {"--only-ai", "codex"}, {"--from", "codex-sessions"}, nil} {
				n.widen()
				n.step(append([]string{"memory-import"}, filter...)...)
				n.step(append([]string{"memory-import"}, filter...)...)
			}
			n.step("memory-search", "--deep", n.claude)
		}},
		{"撤回來源後繼續", func(n *normalFlow) {
			n.step("memory-import")
			n.merge(n.claude, n.codex)
			n.widen()
			sources := n.step("memory-import-source")
			id := regexp.MustCompile(`(?m)^\s*([0-9a-f]{8})\s+codex-sessions`).FindStringSubmatch(sources)
			if id == nil {
				n.Fatalf("沒有列出 Codex 來源：\n%s", sources)
			}
			n.step("memory-import-source", "--remove", id[1])
			claudeChat(n.T, n.f.path("src", "claude"), 3, n.f.b, said{"user", day, "撤回之後的新對話"})
			n.step("memory-import")
			n.step("memory-import")
			n.step("memory-search", "--deep", "撤回之後的新對話")
			n.step("memory-history", n.codex)
		}},
		{"來源檔已不存在", func(n *normalFlow) {
			n.step("memory-import")
			if err := os.Remove(filepath.Join(n.f.path("src", "claude"), "synthetic", conversation(1)+".jsonl")); err != nil {
				n.Fatal(err)
			}
			n.widen()
			n.step("memory-import")
			n.step("memory-import")
			n.step("memory-history", n.claude)
			n.step("memory-import-apply", "--item", n.claude, "--scope", "project:"+n.f.idA, "--scope", "domain:synthetic", "--confirm")
			n.step("memory-import-apply", "--item", n.claude, "--exclude")
			n.step("memory-import")
		}},
		{"其他設備的對話", func(n *normalFlow) {
			n.step("memory-import")
			index := n.index()
			write(n.T, index, readFile(n.T, index)+"\n## 其他設備的對話\n"+
				`<!-- munin {"id":"m-00000000000000aa","kind":"history","scope":["global"],"sources":["claude-chat:00000000000000aa"],"status":"active","index":2} -->`+
				"\n- 來源：Claude Code 對話\n- 期間：2026-02-01 至 2026-02-01，1 則訊息\n- 原文：munin memory-history claude-chat:00000000000000aa\n")
			n.step("memory-import")
			n.merge(n.claude, "claude-chat:00000000000000bb")
			n.widen()
			n.step("memory-import")
			n.step("memory-import")
			n.step("memory-history", "claude-chat:00000000000000aa")
			n.step("memory-search", "--deep", "claude-chat")
		}},
		{"已排除的項目", func(n *normalFlow) {
			n.step("memory-import")
			n.step("memory-import-apply", "--item", n.codex, "--exclude")
			n.step("memory-import")
			n.step("memory-import", "--hidden")
			codexChat(n.T, n.f.path("src", "codex"), 2, n.f.path("plain"), said{"user", day, "合成的乙對話"}, said{"user", day, "排除之後的內容"})
			claudeChat(n.T, n.f.path("src", "claude"), 1, n.f.a, said{"user", day, "合成的甲對話"}, said{"assistant", day, "甲的後續"})
			n.step("memory-import")
			n.step("memory-history", n.codex)
		}},
		{"筆記與對話混合", func(n *normalFlow) {
			out := n.step("memory-import")
			refs := map[string]string{}
			for _, m := range itemRefs.FindAllStringSubmatch(out, -1) {
				kind, _, _ := strings.Cut(m[1], ":")
				refs[kind] = strings.Fields(m[1])[0]
			}
			if len(refs) != 3 {
				n.Fatalf("應列出兩個對話與一則筆記：\n%s", out)
			}
			n.step(append([]string{"memory-import-apply", "--item", refs["claude-chat"]}, asPreference("global", "對話中的偏好", "合成的內容")...)...)
			n.step("memory-import-apply", "--item", refs["claude-memory"], "--skip")
			n.step("memory-import-apply", "--item", refs["codex-chat"], "--skip")
			n.note("- 合成的筆記\n- 另一則合成的筆記\n- 密碼 x\n")
			claudeChat(n.T, n.f.path("src", "claude"), 1, n.f.a, said{"user", day, "合成的甲對話"}, said{"user", day, "甲的後續"})
			n.step("memory-import")
			n.step("memory-import", "--hidden")
			n.step("memory-history", n.claude)
			n.step("memory-import", "--from", "claude-memory")
		}},
		{"既有內容的寫法有問題", func(n *normalFlow) {
			// 相關的既有內容、讀不出來的索引與範圍的種類不認得的條目，判定與讀取相同。
			write(n.T, filepath.Join(n.f.library, "decisions", "合成.md"),
				item(0x700, "合成的筆記", "decision", `"global"`, "active", "", "合成的筆記")+
					item(0x701, "另一則合成的筆記", "decision", `"global","projct:x"`, "active", "", "合成的筆記"))
			n.step("memory-import")
			write(n.T, filepath.Join(n.f.library, "history", "手寫.md"), "## 手寫的索引\n沒有條目註解的內容\n\n"+
				item(0x702, "寫錯狀態的索引", "history", `"global"`, "actve", "", "- 來源：Claude Code 對話")+
				item(0x703, "範圍寫錯的索引", "history", `"global","projct:x"`, "active", "", "- 來源：Claude Code 對話"))
			n.step("memory-import")
			n.step("memory-search", "--deep", "合成")
			n.step("memory-read")
		}},
		// 以下四種是沒有設任何限制的一般使用：歸屬不明的證據只有名稱、位置遺失或讀不出來的概覽時，未登記目錄的對話照常匯入。
		{"一個專案的位置遺失", func(n *normalFlow) {
			n.lose(1)
			n.unblocked(true)
		}},
		{"兩個專案的位置遺失", func(n *normalFlow) {
			n.lose(2)
			n.unblocked(true)
		}},
		{"一份概覽讀不出來", func(n *normalFlow) {
			write(n.T, filepath.Join(n.f.library, "project-overviews", "壞.md"), "## 壞掉的概覽\n<!-- munin {\"id\": -->\n內容\n")
			// 不比對搜尋：目前專案無法辨識時，讀不出來的概覽只計入筆數而不列出檔名，這是讀取的規則，
			// 與主線不同，見 TestUnreadableOnlyOverviewIsCountedWithoutBeingNamed。匯入的結果與索引相同。
			n.unblocked(false)
		}},
		{"未登記的目錄與已登記的專案同名", func(n *normalFlow) {
			n.step("project-update", "--dir", newProject(n.T, n.f.path("other", "plain"), "同名"), "--name", "plain")
			n.unblocked(true)
		}},
	}
	var got strings.Builder
	for _, flow := range flows {
		t.Run(flow.name, func(t *testing.T) {
			n := &normalFlow{T: t, f: newImport(t), claude: chatItem("claude", conversation(1)), codex: chatItem("codex", conversation(2))}
			if err := os.MkdirAll(n.f.path("plain"), 0o700); err != nil {
				t.Fatal(err)
			}
			claudeChat(t, n.f.path("src", "claude"), 1, n.f.a, said{"user", day, "合成的甲對話"})
			codexChat(t, n.f.path("src", "codex"), 2, n.f.path("plain"), said{"user", day, "合成的乙對話"})
			n.note("- 合成的筆記\n")
			allow(t, "claude-sessions", n.f.path("src", "claude"))
			allow(t, "codex-sessions", n.f.path("src", "codex"))
			allow(t, "claude-memory", n.f.path("src", "notes"))
			prefer(t, "history_import=full")
			fmt.Fprintf(&n.log, "==== %s\n", flow.name)
			flow.run(n)
			ids := stableIDs{}
			head := ids.apply(n.log.String())
			var files []string // 檔名含隨機識別，因此依去掉識別後的內容排序
			for name, text := range snapshot(t, n.f.home) {
				switch {
				case strings.HasSuffix(name, "/"), strings.Contains(name, "/.git/"):
				case name == ".munin/import-record.json": // 項目的識別含隨機的摘要，逐項列出並依已知的代號排序
					record := map[string]json.RawMessage{}
					if err := json.Unmarshal([]byte(text), &record); err != nil {
						t.Fatal(err)
					}
					var lines []string
					for id, item := range record {
						lines = append(lines, n.normal(id+" "+string(item)))
					}
					slices.SortFunc(lines, func(a, b string) int { return strings.Compare(ids.peek(a), ids.peek(b)) })
					files = append(files, fmt.Sprintf("---- %s\n%s\n", name, strings.Join(lines, "\n")))
				case strings.HasPrefix(name, "agents-memory/"):
					files = append(files, fmt.Sprintf("---- %s\n%s\n", n.normal(name), n.normal(text)))
				}
			}
			slices.SortFunc(files, func(a, b string) int { return strings.Compare(ids.peek(a), ids.peek(b)) })
			got.WriteString(head + ids.apply(strings.Join(files, "")))
		})
	}
	result := strings.TrimRight(got.String(), "\n") + "\n" // 不以空行結尾
	if os.Getenv("MUNIN_UPDATE_GOLDEN") != "" {
		write(t, golden, result)
		return
	}
	want := readFile(t, golden)
	if result == want {
		return
	}
	a, b := strings.Split(want, "\n"), strings.Split(result, "\n")
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			t.Fatalf("第 %d 行與基準不同（之前：%s）\n基準：%s\n目前：%s", i+1, strings.Join(a[max(0, i-3):i], " ⏎ "), a[i], b[i])
		}
	}
	t.Fatalf("行數與基準不同：%d、%d", len(a), len(b))
}

// normalDay 是合成資料的日期。對話的日期寫在內容裡，原生記憶的日期取自檔案的修改時間（見 note），都固定在這一天，
// 結果才不隨執行測試的日期改變。
const normalDay = "2026-02-02"

// note 寫入合成的筆記，並把檔案的修改時間固定在 normalDay。
func (n *normalFlow) note(text string) {
	n.Helper()
	path := n.f.path("src", "notes", "m", "memory", "合成.md")
	write(n.T, path, text)
	at, err := time.ParseInLocation(time.DateOnly, normalDay, time.Local)
	if err == nil {
		err = os.Chtimes(path, at.Add(12*time.Hour), at.Add(12*time.Hour))
	}
	if err != nil {
		n.Fatal(err)
	}
}

// lose 登記 count 個沒有使用 Git 的專案，再刪掉它們的資料夾：它們的位置遺失，可能搬到任何未登記的目錄。
func (n *normalFlow) lose(count int) {
	n.Helper()
	for i := range count {
		dir := newProject(n.T, n.f.path("gone", fmt.Sprint("p", i)), "已刪除")
		n.step("project-update", "--dir", dir, "--name", fmt.Sprint("已刪除", i))
		defer os.RemoveAll(dir)
	}
}

// unblocked 匯入未登記目錄（plain）的對話，search 為真時再搜尋它。它不能停在缺口。
func (n *normalFlow) unblocked(search bool) {
	n.Helper()
	if out := n.step("memory-import"); !strings.Contains(out, "合成的乙對話") {
		n.Errorf("未登記目錄的對話應照常匯入：\n%s", out)
	}
	if search {
		n.step("memory-search", "--deep", "合成的乙對話")
	}
	n.step("memory-import")
}

// normalFlow 記下一種流程中每個命令的結束碼與輸出。
type normalFlow struct {
	*testing.T
	f             importFixture
	claude, codex string // 兩個對話的識別
	log           strings.Builder
}

var (
	normalTime = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}[0-9.:+Z-]*`)
	normalID   = regexp.MustCompile(`\b[0-9a-f]{8,64}\b`)
	normalSpan = regexp.MustCompile(`@\d+-\d+|"(?:indexed|seen)":"[0-9,-]*"`) // 來源檔中的位置，隨路徑的長度改變
	normalMark = regexp.MustCompile(`\x00[0-9a-f]+\x00`)
)

// normal 去掉每次執行都不同的部分：暫存路徑、來源檔中的位置與環境名稱，並標出隨機的識別與摘要，由 stableIDs 換成穩定的代號。
func (n *normalFlow) normal(text string) string {
	text = strings.ReplaceAll(text, n.f.home, "HOME")
	text = strings.ReplaceAll(text, `"environment":"`+environment.Current()+`"`, `"environment":"HERE"`)
	text = normalSpan.ReplaceAllStringFunc(normalTime.ReplaceAllString(text, "TIME"), func(span string) string {
		return regexp.MustCompile(`\d+`).ReplaceAllString(span, "N") // 保留欄名與段數，只去掉位置
	})
	return normalID.ReplaceAllStringFunc(text, func(id string) string { return "\x00" + id + "\x00" })
}

// stableIDs 把一種流程中的每個識別與摘要依第一次出現的順序換成 ID1、ID2……，同一個值始終是同一個代號，
// 才看得出兩處指的是不是同一筆。
type stableIDs map[string]string

func (ids stableIDs) apply(log string) string {
	return normalMark.ReplaceAllStringFunc(log, func(id string) string {
		if ids[id] == "" {
			ids[id] = fmt.Sprint("ID", len(ids)+1)
		}
		return ids[id]
	})
}

// peek 只換掉已經有代號的，其餘一律是 X，供排序使用。
func (ids stableIDs) peek(text string) string {
	return normalMark.ReplaceAllStringFunc(text, func(id string) string { return cmp.Or(ids[id], "X") })
}

func (n *normalFlow) step(args ...string) string {
	n.Helper()
	var out bytes.Buffer
	code := run(args, &out, &out)
	fmt.Fprintf(&n.log, "$ munin %s\n=> %d\n%s", n.normal(strings.Join(args, " ")), code, n.normal(out.String()))
	return out.String()
}

func (n *normalFlow) index() string {
	n.Helper()
	paths, _ := filepath.Glob(filepath.Join(n.f.library, "history", "2026-*.md"))
	if len(paths) != 1 {
		n.Fatalf("索引檔：%q", paths)
	}
	return paths[0]
}

// merge 是使用者把幾個對話的索引合併成一筆：留下第一個對話的那一筆，列出全部對話，其他對話原本的索引移除。
func (n *normalFlow) merge(ids ...string) {
	n.Helper()
	var kept []string
	sources := regexp.MustCompile(`"sources":\[[^\]]*\]`)
	for _, part := range strings.Split(readFile(n.T, n.index()), "## ")[1:] {
		switch {
		case strings.Contains(part, ids[0]):
			kept = append(kept, sources.ReplaceAllString(part, `"sources":["`+strings.Join(ids, `","`)+`"]`))
		case !slices.ContainsFunc(ids[1:], func(id string) bool { return strings.Contains(part, id) }):
			kept = append(kept, part)
		}
	}
	write(n.T, n.index(), "## "+strings.Join(kept, "## "))
}

// widen 把甲對話的索引改回沒有限制，例如同步回較早的版本。下一次匯入須補回。
func (n *normalFlow) widen() {
	n.Helper()
	index, limit := readFile(n.T, n.index()), `"scope":["project:`+n.f.idA+`"]`
	if !strings.Contains(index, limit) {
		n.log.WriteString("（索引沒有甲的限制，上一次匯入沒有補回）\n") // 記下來與基準比較，其餘流程照常執行
	}
	write(n.T, n.index(), strings.Replace(index, limit, `"scope":["global"]`, 1))
}

func sourceDir(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return dir
}
