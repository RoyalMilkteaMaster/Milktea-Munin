package memory

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// rulesOutput 是各個規則版本處理同一組合成對話的結果的摘要。只增加，不改寫既有的列：
// 改寫會讓依舊規則處理過的對話不再重新核對。
var rulesOutput = map[string]string{
	"2": "8cf1cb1e5308ef9d",
	"3": "dee81cd9bb98e54f",
	"4": "a8179837c9b6e40c",
	"5": "4681f361708d86e6",
}

// 解析、去敏、主題與選擇副本的規則改變結果時，ruleVersion 也要改變，先前的紀錄才會失效。
func TestRuleVersionMatchesTheRules(t *testing.T) {
	original := time.Local
	time.Local = time.UTC
	t.Cleanup(func() { time.Local = original })
	c := newCommitCase(t)
	pem := "-----BEGIN " + "PRIVATE KEY-----"
	var data struct {
		Cases []struct {
			Item  string
			Files map[string]string
		}
	}
	c.must(json.Unmarshal([]byte(c.read(filepath.Join("testdata", "import-records.json"))), &data))
	root := t.TempDir()
	var items []string
	for _, x := range data.Cases { // 六種格式，以及遮蔽範圍不同的副本
		items = append(items, x.Item)
		for name, text := range x.Files {
			c.write(filepath.Join(root, name), strings.ReplaceAll(text, "{PEM}", pem))
		}
	}
	home, _ := os.UserHomeDir()
	texts := []string{
		"開始", "密碼", "資料庫密碼在備忘錄", "密碼：" + "x1", "| 欄位 | 值 |\n|---|---|\n| token | 見下 |", "- 登入\n- 密碼\n- 其他", "## API key\n\n說明", "> 驗證碼\n\n後面",
		"`secret`", "ＰＡＳＳＷＯＲＤ 是什麼", "p**ass**word", "Token 用量\n2026-02-01 完成", "先看這行\n" + pem + "\n之後", "https://user:" + "pw@example.com/x",
		"<system-reminder>密碼</system-reminder>一般內容", "<command>略過</command>", "# AGENTS.md instructions", "<!-- munin {} -->", "這是 Munin Keeper 的排程喚醒",
		"看 " + home + "/notes", "整理 " + strings.Repeat("很長的主題", 20), strings.Repeat("一段很長的訊息。\n", 400), "  前後空白  \n第二行", "",
		// 固定格式與包裝字元的判斷，版本 3 起與版本 2 不同。
		"sk-learn-" + "tutorials", "ghp_" + " `" + strings.Repeat("a1", 10) + "`", "npm_" + "config_userconfig_path", "Bearer" + "：\n" + strings.Repeat("b2", 10),
	}
	// 憑證規則的每一種標示詞，各取一個寫法。
	texts = append(texts, strings.Split("password,passphrase,passcode,passkey,pwd,secret,credential,bearer,authorization,cookie,mnemonic,session id,recovery phrase,one-time code,api key,access key,"+
		"private key,encryption key,signing key,master key,license key,ssh key,client key,service key,auth key,account key,storage key,verification code,security code,backup code,login code,pin,otp,totp,pw,psk,cvv,cvc,"+
		"密碼,口令,帳密,金鑰,私鑰,權杖,令牌,憑證,助記詞,存取代碼,驗證碼,認證碼,授權碼,通行碼,安全碼,動態碼,解鎖碼,救援碼,備用碼,復原碼,恢復碼,存取碼,確認碼,啟用碼,一次性碼,配對碼,提款碼", ",")...)
	line := func(value map[string]any) string {
		text, err := json.Marshal(value)
		c.must(err)
		return string(text) + "\n"
	}
	for i, text := range texts {
		follow := []string{text, "回答一", "接著處理 2026", "回答二"}
		for n, title := range []string{"", text} { // 各出現在訊息與標題
			id := fmt.Sprintf("00000000-0000-4000-9000-%012d", 2*i+n)
			content := ""
			if n > 0 {
				follow[0], content = "一般的開頭", line(map[string]any{"type": "ai-title", "aiTitle": title})
			}
			for at, text := range follow {
				content += c.line([]string{"user", "assistant"}[at%2], fmt.Sprintf("2026-03-%02d", at+1), text)
			}
			c.write(filepath.Join(root, "claude-sessions", "rules", id+".jsonl"), content)
			items = append(items, "claude"+chatTag+":"+chatHash(id)[:16])
		}
	}
	// 兩份都有私鑰標記，位置不同，而且遮蔽較少的一份最後的位置較後。
	id := "00000000-0000-4000-9001-000000000000"
	mark := line(map[string]any{"type": "user", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "content": pem}}}})
	first, second := c.line("user", "2026-03-01", "開始"), c.line("user", "2026-03-02", "其他")
	c.write(filepath.Join(root, "claude-sessions", "a", id+".jsonl"), line(map[string]any{"type": "pad", "pad": strings.Repeat("x", 500)})+first+second+mark)
	c.write(filepath.Join(root, "claude-sessions", "b", id+".jsonl"), first+mark+second)
	items = append(items, "claude"+chatTag+":"+chatHash(id)[:16])
	// 沒有遮蔽，其中一份的最後一則還沒寫完。
	id = "00000000-0000-4000-9001-000000000001"
	c.write(filepath.Join(root, "claude-sessions", "a", id+".jsonl"), first+c.line("user", "2026-03-02", "其他\n\n補"))
	c.write(filepath.Join(root, "claude-sessions", "b", id+".jsonl"), first+c.line("user", "2026-03-02", "其他\n補充說明"))
	items = append(items, "claude"+chatTag+":"+chatHash(id)[:16])
	// 長訊息的位置相同，段數不同，段數較少的一份摘要較大。
	id = "00000000-0000-4000-9001-000000000002"
	export := func(text string) string {
		return line(map[string]any{"uuid": strings.Replace(id, "2", "3", 1), "chat_messages": []any{map[string]any{"sender": "human", "created_at": "2026-03-01T12:00:00Z", "text": text}}})
	}
	for _, x := range []struct {
		render func(text string) string
		path   func(folder, text string)
	}{
		{func(text string) string { return c.line("user", "2026-03-01", text) }, func(folder, text string) {
			c.write(filepath.Join(root, "claude-sessions", folder, id+".jsonl"), text)
		}},
		{func(text string) string { return strings.TrimSpace(export(text)) }, func(folder, text string) {
			c.write(filepath.Join(root, "claude-export", "conversations."+folder+".json"), "["+text+"]")
		}},
	} {
		many, few := x.render("ALong04 "+strings.Repeat("x", 2100)), ""
		for i := 0; few == "" || chatHash(few) < chatHash(many); i++ {
			few = x.render(fmt.Sprintf("BWide%02d ", i) + strings.Repeat("花", 700))
		}
		x.path("a", many)
		x.path("b", few)
	}
	items = append(items, "claude"+chatTag+":"+chatHash(id)[:16], "claude"+chatTag+":"+chatHash(strings.Replace(id, "2", "3", 1))[:16])
	// 版本 4 起讀取語音的逐字稿，檔案中間沒寫完的平台附件也不影響其他訊息。
	id = "00000000-0000-4000-9001-000000000004"
	c.write(filepath.Join(root, "claude-sessions", "a", id+".jsonl"), first+`{"isSidechain":false,"attachment":{"stdout":"沒寫完`+"\n"+second)
	items = append(items, "claude"+chatTag+":"+chatHash(id)[:16])
	// 版本 5 起，檔尾沒寫完的平台附件也相同，另外不再無提示地略過形式不符的逐字稿。
	id = "00000000-0000-4000-9001-000000000006"
	c.write(filepath.Join(root, "claude-sessions", "a", id+".jsonl"), first+second+`{"isSidechain":false,"attachment":{"stdout":"沒寫完`)
	items = append(items, "claude"+chatTag+":"+chatHash(id)[:16])
	id = "00000000-0000-4000-9001-000000000005"
	c.write(filepath.Join(root, "chatgpt-export", "conversations-005.json"), "["+strings.TrimSpace(line(map[string]any{"conversation_id": id, "current_node": "1", "mapping": map[string]any{
		"1": map[string]any{"message": map[string]any{"author": map[string]any{"role": "user"}, "create_time": 1772366400, "content": map[string]any{"content_type": "multimodal_text",
			"parts": []any{map[string]any{"content_type": "audio_transcription", "text": "口述的內容"}}}}},
	}}))+"]")
	items = append(items, "chatgpt"+chatTag+":"+chatHash(id)[:16])
	for _, format := range []string{"claude-sessions", "codex-sessions", "orca-claude", "orca-codex", "claude-export", "chatgpt-export"} {
		c.must(AllowImportSource(c.runtimeRoot, ImportSource{Format: format, Path: filepath.Join(root, format)}, true))
	}
	report, err := Import(c.request())
	c.must(err)
	record, err := loadImportRecord(c.runtimeRoot)
	c.must(err)
	entries, _, _, err := loadEntries(c.library, nil)
	c.must(err)
	indexes := indexesOf(entries)
	var out strings.Builder
	provided, topics := 0, 0
	for _, id := range items {
		known := record[id]
		fmt.Fprintln(&out, id, known.Topic, known.Open, known.Hidden)
		for _, e := range indexes[id] {
			fmt.Fprintln(&out, filepath.ToSlash(e.Path), e.Title, e.Body)
		}
		history, err := ReadHistory(HistoryRequest{RuntimeRoot: c.runtimeRoot, Context: c.request().Context, Here: "linux", Item: id})
		fmt.Fprintln(&out, history, err)
		if err == nil && len(history.Lines) > 0 {
			provided++
		}
		if known.Topic != "" {
			topics++
		}
	}
	if len(report.Unfinished) > 0 || provided < 60 || topics < 50 {
		t.Fatalf("樣本沒有完整處理：提供 %d、主題 %d、%+v", provided, topics, report.Unfinished)
	}
	text := strings.NewReplacer(home, "~", root, "").Replace(out.String())
	if got := shortHash(text); rulesOutput[ruleVersion] != got {
		t.Errorf("規則的結果是 %s，與版本 %q 登記的不同。須更新 ruleVersion，並在 rulesOutput 加上一列", got, ruleVersion)
		if path := os.Getenv("MUNIN_RULES_OUTPUT"); path != "" {
			c.must(os.WriteFile(path, []byte(text), 0o600))
		}
	}
	if hashes := slices.Sorted(maps.Values(rulesOutput)); len(slices.Compact(slices.Clone(hashes))) != len(hashes) {
		t.Error("不同版本的結果不應相同")
	}
}
