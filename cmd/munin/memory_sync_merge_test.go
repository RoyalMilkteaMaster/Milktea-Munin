package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"milktea-munin/environment"
)

// entryText 是一筆合成條目，extra 是其他註解欄位。
func entryText(id, kind, title, body, extra string) string {
	return fmt.Sprintf("## %s\n<!-- munin {\"id\":%q,\"kind\":%q,\"scope\":[\"global\"],\"sources\":[\"user:2026-01-05\"]%s} -->\n%s\n", title, id, kind, extra, body)
}

const active = `,"status":"active"`

// meet 讓兩台設備離線改動同一個檔案後依序同步，回傳兩台一致的結果與後到一方的輸出。空字串表示檔案不存在。
func meet(t *testing.T, name, before, first, second string) (text, out string) {
	t.Helper()
	put := func(d device, content string) {
		if d.use(t); content == "" {
			if err := os.RemoveAll(filepath.Join(d.library, name)); err != nil {
				t.Fatal(err)
			}
			return
		}
		write(t, filepath.Join(d.library, name), content)
	}
	a, b, _ := twoDevices(t, func(a device) { put(a, before) })
	put(b, second)
	put(a, first)
	wantContains(t, syncNow(t, exitOK), "遠端：已同步")
	b.use(t)
	out = syncNow(t, exitOK)
	wantContains(t, out, "遠端：已同步")
	a.use(t)
	wantContains(t, syncNow(t, exitOK), "遠端：已同步")
	left, right := snapshot(t, filepath.Join(a.library)), snapshot(t, b.library)
	if left[name] != right[name] {
		t.Fatalf("兩台不一致：\n%s\n---\n%s", left[name], right[name])
	}
	for _, d := range []device{a, b} {
		if d.use(t); !strings.Contains(syncNow(t, exitOK), "無變化") {
			t.Error("合併後再次同步不應產生提交")
		}
		if status := d.git(t, "status", "--porcelain"); status != "" {
			t.Errorf("工作檔與提交不一致：%s", status)
		}
	}
	return left[name], out
}

func TestMergeKeepsBothSidesByEntry(t *testing.T) {
	rule := func(body, extra string) string { return entryText("m-0001", "rule", "合成規則", body, extra) }
	red := func(level, body string) string {
		return entryText("m-0002", "lesson", "合成禁止", body, active+`,"level":"`+level+`","reason":"合成原因","time":"2026-01-05"`)
	}
	daily := func(lines string) string { return entryText("m-0003", "daily", "2026-01-05", lines, active) }
	for _, c := range []struct {
		name, file, before, first, second string
		has, not                          []string
		pending                           int
	}{
		{"各自新增不同主題", "RULES.md", "# 規則\n", "# 規則\n\n" + entryText("m-000a", "rule", "甲", "甲的規則。", active), "# 規則\n\n" + entryText("m-000b", "rule", "乙", "乙的規則。", active),
			[]string{"甲的規則。", "乙的規則。"}, []string{`"pending"`}, 0},
		{"各自新增同主題的矛盾內容", "RULES.md", "# 規則\n", "# 規則\n\n" + entryText("m-000a", "rule", "同題", "甲的版本。", active), "# 規則\n\n" + entryText("m-000b", "rule", "同題", "乙的版本。", active),
			[]string{"甲的版本。", "乙的版本。", `"replaces":"m-000a"`}, nil, 1},
		{"各自新增相同內容只留一筆", "RULES.md", "# 規則\n", "# 規則\n\n" + entryText("m-000a", "rule", "同題", "相同。", active), "# 規則\n\n" + entryText("m-000b", "rule", "同題", "相同。", active),
			[]string{"m-000a"}, []string{"m-000b", `"pending"`}, 0},
		{"一方刪除另一方修改", "RULES.md", rule("原文。", active), "# 規則\n", rule("修改後。", active),
			[]string{"修改後。", `"status":"pending"`}, []string{active}, 1},
		{"一方刪除另一方未動", "RULES.md", rule("原文。", active) + "\n" + entryText("m-0009", "rule", "其他", "留著。", active), entryText("m-0009", "rule", "其他", "留著。", active), rule("原文。", active) + "\n" + entryText("m-0009", "rule", "其他", "留著，已改。", active),
			[]string{"留著，已改。"}, []string{"原文。", `"pending"`}, 0},
		{"已封存不因另一方修改而恢復", "RULES.md", rule("原文。", active), rule("修改後。", active), rule("原文。", `,"status":"archived"`),
			[]string{`"status":"archived"`, "修改後。", `"pending"`}, []string{active}, 1},
		{"紅燈不因另一方降級而失效", "lessons/red/global.md", red("red", "不可執行。"), red("yellow", "可以執行。"), red("red", "絕對不可執行。"),
			[]string{"絕對不可執行。", "可以執行。"}, nil, 1},
		{"每日摘要並列雙方進度", "daily/2026-01-05.md", daily("- 起點"), daily("- 起點\n- 甲的進度"), daily("- 起點\n- 乙的進度"),
			[]string{"- 起點", "- 甲的進度", "- 乙的進度"}, []string{`"pending"`}, 0},
		{"手寫內容各自新增", "topics/note.md", "# 筆記\n第一行\n", "# 筆記\n第一行\n甲補充\n", "# 筆記\n第一行\n乙補充\n",
			[]string{"第一行", "甲補充", "乙補充"}, []string{`"pending"`}, 0},
		{"手寫內容改同一行", "topics/note.md", "# 筆記\n第一行\n", "# 筆記\n甲改寫\n", "# 筆記\n乙改寫\n",
			[]string{"甲改寫", "乙改寫", `"status":"pending"`}, nil, 1},
		{"整個檔案刪除", "topics/note.md", "# 筆記\n第一行\n", "", "# 筆記\n第一行\n", nil, []string{"第一行"}, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			text, out := meet(t, c.file, c.before, c.first, c.second)
			wantContains(t, text, c.has...)
			wantMissing(t, text, append(c.not, "<<<<<<<")...)
			if c.pending > 0 {
				wantContains(t, out, fmt.Sprintf("待確認：%d 項", c.pending))
			} else {
				wantMissing(t, out, "待確認：")
			}
		})
	}
}

// 不同欄位各自生效，同一欄位保留雙方，同步範圍的設定採較嚴的一方。
func TestMergeSettingsAndRequirementsByField(t *testing.T) {
	text, out := meet(t, "settings.json", `{"preferences":{"notify_mode":"important"}}`,
		`{"preferences":{"notify_mode":"quiet","write_density":"full","sync_content":"with-history"}}`,
		`{"preferences":{"notify_mode":"instant","write_strategy":"manual","sync_content":"standard"}}`)
	var file struct {
		Preferences map[string]string `json:"preferences"`
		Conflicts   map[string]string `json:"sync_conflicts"`
	}
	if err := json.Unmarshal([]byte(text), &file); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprint(map[string]string{"notify_mode": "quiet", "write_density": "full", "write_strategy": "manual", "sync_content": "standard"})
	if fmt.Sprint(file.Preferences) != want {
		t.Errorf("設定不符：%s", text)
	}
	if fmt.Sprint(file.Conflicts) != fmt.Sprint(map[string]string{"preferences.notify_mode": "instant", "preferences.sync_content": "with-history"}) {
		t.Errorf("未保留另一方：%s", text)
	}
	wantContains(t, out, "待確認：2 項", "sync_conflicts")

	need := func(name, purpose string) string {
		return "  - id: user:" + name + "\n    name: " + name + "\n    kind: cli\n    purpose: " + purpose + "\n    source: " + name + "\n    category: required\n    environments: [linux]\n"
	}
	head := "# 本人說明\nversion: 1\nitems:\n"
	text, out = meet(t, "environment/common/requirements.yaml", head+need("git", "原本"),
		head+need("git", "原本")+need("jq", "查詢"), head+need("git", "版本管理")+need("rg", "搜尋"))
	wantContains(t, text, "# 本人說明", "id: user:jq", "id: user:rg", "purpose: 版本管理")
	if strings.Count(text, "id: user:git") != 1 {
		t.Errorf("項目重複：%s", text)
	}
	wantMissing(t, out, "待確認：")

	// 同一欄位的矛盾保留雙方，檔案仍可供環境備份與新機設定使用。
	text, out = meet(t, "environment/common/requirements.yaml", head+need("git", "原本"), head+need("git", "甲的用途"), head+need("git", "乙的用途"))
	wantContains(t, text, "purpose: 甲的用途", "sync_conflicts:", "乙的用途")
	wantContains(t, out, "待確認：1 項")
	library := t.TempDir()
	write(t, filepath.Join(library, "environment", "common", "requirements.yaml"), text)
	if items, err := environment.Load(library, environment.Settings{Mode: environment.Single}); err != nil || len(items) != 1 || items[0].Purpose != "甲的用途" {
		t.Errorf("需求無法使用：%+v %v", items, err)
	}
}
