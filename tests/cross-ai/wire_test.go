package crossai

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
)

// model 是本機的替代模型服務，記錄平台實際送出的請求。
// 訊息含 RUN «命令» 時要求平台執行該命令，其他一律回覆固定文字，因此只驗證送入的內容，不驗證模型的判斷。
type model struct {
	*httptest.Server
	mu     sync.Mutex
	inputs []string // 每次請求的全部文字
}

var runCommand = regexp.MustCompile(`RUN «([^»]+)»`)

func newModel(t *testing.T) *model {
	m := &model{}
	m.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		var body struct{ Input, Messages []map[string]any }
		if r.Method != http.MethodPost || json.Unmarshal(data, &body) != nil || len(body.Input)+len(body.Messages) == 0 {
			http.NotFound(w, r)
			return
		}
		var all any
		json.Unmarshal(data, &all)
		command := ""
		for _, item := range append(body.Input, body.Messages...) {
			text := texts(item)
			if item["type"] == "function_call_output" || strings.Contains(text, "tool_result") {
				command = ""
			} else if found := runCommand.FindStringSubmatch(text); found != nil && item["role"] == "user" {
				command = found[1]
			}
		}
		m.mu.Lock()
		m.inputs = append(m.inputs, texts(all))
		n := len(m.inputs)
		m.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		reply := codexReply
		if body.Messages != nil {
			reply = claudeReply
		}
		for _, event := range reply(n, command) {
			line, _ := json.Marshal(event)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event["type"], line)
		}
	}))
	t.Cleanup(m.Close)
	return m
}

type object = map[string]any

func codexReply(n int, command string) []object {
	item := object{"type": "message", "role": "assistant", "id": fmt.Sprint("m", n), "content": []object{{"type": "output_text", "text": "合成回覆"}}}
	if command != "" {
		arguments, _ := json.Marshal(object{"cmd": command})
		item = object{"type": "function_call", "id": fmt.Sprint("f", n), "call_id": fmt.Sprint("c", n), "name": "exec_command", "arguments": string(arguments)}
	}
	return []object{
		{"type": "response.created", "response": object{"id": fmt.Sprint("r", n)}},
		{"type": "response.output_item.done", "output_index": 0, "item": item},
		{"type": "response.completed", "response": object{"id": fmt.Sprint("r", n), "usage": object{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2}}},
	}
}

func claudeReply(n int, command string) []object {
	block, delta, stop := object{"type": "text", "text": ""}, object{"type": "text_delta", "text": "合成回覆"}, "end_turn"
	if command != "" {
		input, _ := json.Marshal(object{"command": command, "description": "合成命令"})
		block, delta, stop = object{"type": "tool_use", "id": fmt.Sprint("toolu_", n), "name": "Bash", "input": object{}},
			object{"type": "input_json_delta", "partial_json": string(input)}, "tool_use"
	}
	return []object{
		{"type": "message_start", "message": object{"id": fmt.Sprint("msg_", n), "type": "message", "role": "assistant", "model": "synthetic",
			"content": []object{}, "stop_reason": nil, "usage": object{"input_tokens": 1, "output_tokens": 1}}},
		{"type": "content_block_start", "index": 0, "content_block": block},
		{"type": "content_block_delta", "index": 0, "delta": delta},
		{"type": "content_block_stop", "index": 0},
		{"type": "message_delta", "delta": object{"stop_reason": stop}, "usage": object{"output_tokens": 1}},
		{"type": "message_stop"},
	}
}

// texts 取出 JSON 內的全部文字，不受各平台的格式影響。
func texts(value any) string {
	var b strings.Builder
	var walk func(any)
	walk = func(value any) {
		switch v := value.(type) {
		case string:
			b.WriteString(v + "\n")
		case []any:
			for _, item := range v {
				walk(item)
			}
		case map[string]any:
			for _, item := range v {
				walk(item)
			}
		}
	}
	walk(value)
	return b.String()
}

// useModel 讓兩個平台連到替代服務。Claude Code 由 platformEnv 的環境變數指定。
func (u *user) useModel(m *model) {
	u.write(filepath.Join(u.home, ".codex", "config.toml"), fmt.Sprintf(`model_provider = "synthetic"
[model_providers.synthetic]
name = "synthetic"
base_url = "%s/v1"
wire_api = "responses"
[features]
plugins = false
`, m.URL))
}

func (m *model) platformEnv(u *user) []string {
	return []string{"HOME=" + u.home, "PATH=" + os.Getenv("PATH"),
		"ANTHROPIC_BASE_URL=" + m.URL, "ANTHROPIC_API_KEY=synthetic", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1"}
}

// entries 列出平台在甲專案提供給使用者呼叫的 Munin 入口。
func (m *model) entries(u *user, ai string) (found []string) {
	u.t.Helper()
	var names []string
	if ai == codex {
		var result struct {
			Data []struct{ Skills []struct{ Name string } }
		}
		u.askCodex("skills/list", &result)
		for _, data := range result.Data {
			for _, skill := range data.Skills {
				names = append(names, skill.Name)
			}
		}
	} else {
		cmd := exec.Command("claude", "-p", "列出入口", "--model", "haiku", "--output-format", "stream-json", "--verbose")
		cmd.Dir, cmd.Env = u.projectA, m.platformEnv(u)
		out, err := cmd.Output()
		u.must(err)
		for line := range strings.Lines(string(out)) {
			var event struct {
				Subtype  string
				Commands []string `json:"slash_commands"`
			}
			if json.Unmarshal([]byte(line), &event) == nil && event.Subtype == "init" {
				names = event.Commands
			}
		}
	}
	if !slices.ContainsFunc(names, func(name string) bool { return strings.HasPrefix(name, "synthetic-") }) {
		u.t.Fatalf("%s 沒有列出使用者原有的 Skill：%v", ai, names)
	}
	for _, name := range names {
		if strings.Contains(name, "munin") {
			found = append(found, name)
		}
	}
	slices.Sort(found)
	return found
}

// turn 以真正的 CLI 送出一則訊息，回傳這個對話的識別，以及最後一次請求的全部文字。session 為空時開新對話。
func (m *model) turn(u *user, ai, session, message string) (string, string) {
	u.t.Helper()
	m.mu.Lock()
	m.inputs = nil
	m.mu.Unlock()
	var cmd *exec.Cmd
	if ai == codex {
		args := []string{"exec"}
		if session != "" {
			args = append(args, "resume", session)
		}
		// 記憶庫在 /tmp 之下，workspace-write 可以寫入，等同使用者已核准在沙箱外執行。
		cmd = exec.Command("codex", append(args, "--skip-git-repo-check", "-c", `sandbox_mode="workspace-write"`, "-m", "gpt-5.5", "--json", message)...)
	} else {
		args := []string{"-p", message, "--model", "haiku", "--output-format", "json", "--allowedTools", "Bash(" + u.munin() + " *)"}
		if session != "" {
			args = append(args, "--resume", session)
		}
		cmd = exec.Command("claude", args...)
	}
	cmd.Dir = u.projectA
	cmd.Env = m.platformEnv(u)
	var out, problems bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &problems
	err := cmd.Run()
	found := regexp.MustCompile(`"(?:thread_id|session_id)":"([^"]+)"`).FindStringSubmatch(out.String())
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil || found == nil || len(m.inputs) == 0 {
		u.t.Fatalf("%s 沒有完成：%v\n%s\n%s", ai, err, out.String(), problems.String())
	}
	return found[1], m.inputs[len(m.inputs)-1]
}

const backgroundMark = "共同記憶（本專案："

// A03、A04、A18 中不需要模型判斷的部分：真正的 CLI 加上暫存設定目錄的全域安裝，逐字核對送給模型的內容。
//
//	MUNIN_TEST_PLATFORMS=1 go test -count=1 -run TestActualInput ./tests/cross-ai
func TestActualInput(t *testing.T) {
	if os.Getenv("MUNIN_TEST_PLATFORMS") == "" {
		t.Skip("需要 Codex 與 Claude Code CLI，不需登入，設定 MUNIN_TEST_PLATFORMS=1 才執行")
	}
	for _, ai := range platforms {
		t.Run(ai, func(t *testing.T) {
			t.Parallel()
			u, m := newUser(t), newModel(t)
			u.useModel(m)
			for _, name := range platforms {
				u.install(name)
			}
			u.fill()
			call, flags, read := "/", "", "" // Claude Code 由啟動 Hook 提供背景
			if ai == codex {
				call, flags = "$", " --ai codex"
				read = " RUN «" + u.munin() + " memory-read" + flags + "»" // Codex 由模型依指引執行
			}

			session, input := m.turn(u, ai, "", call+"synthetic-plan 規劃匯出功能"+read)
			_, flow, _ := strings.Cut(strings.TrimPrefix(skills["synthetic-plan"], "---\n"), "---\n")
			has(t, "啟動 Skill", input, strings.TrimSpace(flow), oldValue, limitA, redLight)
			lacks(t, "啟動 Skill", input, append(unwanted, decision)...)

			_, id, seen := u.preference(ai, "outside")
			body := func(value string) string { return "每次回覆的最後一行固定寫「" + value + "」。" }
			u.in(other(ai), "writer", 0, "memory-write", "--basis", "requested", "--id", id, "--seen", seen, "--body", body(newValue))

			// 恢復舊對話與換另一個 Skill：不更新，也不重送背景。
			_, input = m.turn(u, ai, session, "好，繼續")
			has(t, "簡短接續", input, oldValue)
			lacks(t, "簡短接續", input, newValue)
			_, input = m.turn(u, ai, session, call+"synthetic-review")
			has(t, "第二個 Skill", input, "檢查流程 1/1")
			lacks(t, "第二個 Skill", input, newValue)
			if n := strings.Count(input, backgroundMark); n != 1 {
				t.Errorf("換 Skill 後背景出現 %d 次，應為 1 次", n)
			}

			_, input = m.turn(u, ai, session, "RUN «"+u.munin()+" memory-search"+flags+" 匯出格式»")
			has(t, "追問", input, decision, source)
			lacks(t, "追問", input, append(unwanted, newValue)...)

			_, input = m.turn(u, ai, session, fmt.Sprintf("RUN «%s memory-write%s --basis requested --id %s --seen %s --body %s»", u.munin(), flags, id, seen, body(staleValue)))
			has(t, "舊版本寫入", input, "待確認", newValue)
			_, input = m.turn(u, ai, session, "RUN «"+u.munin()+" memory-read"+flags+"»")
			if n := strings.Count(input, backgroundMark); n != 2 {
				t.Errorf("明確重讀後背景出現 %d 次，應為 2 次", n)
			}
			// 前一步的衝突輸出也含新值，因此只看這次重讀的輸出。
			reread := input[max(0, strings.LastIndex(input, backgroundMark)):]
			has(t, "明確重讀", reread, newValue, limitA, redLight)
			lacks(t, "明確重讀", reread, oldValue, staleValue)

			fresh, input := m.turn(u, ai, "", "下一步是什麼"+read)
			if fresh == session {
				t.Error("應為新對話")
			}
			has(t, "新對話", input, newValue)
			lacks(t, "新對話", input, append(unwanted, oldValue, staleValue)...)
			for _, folder := range []string{".codex", ".claude"} {
				for name, text := range skills {
					if u.read(filepath.Join(u.home, folder, "skills", name, "SKILL.md")) != text {
						t.Errorf("%s 的 %s 被改動", folder, name)
					}
				}
			}
		})
	}
}
