package crossai

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// 預設是較省而能遵守指引的模型。更小的 gpt-6-luna 會略過讀取，見 results.md。
// 以環境變數指定其他模型與推理強度。沒有指定強度時 Codex 用 low，Claude Code 用模型的預設值。
var (
	codexModel  = cmp.Or(os.Getenv("MUNIN_TEST_CODEX_MODEL"), "gpt-6.2-sol")
	claudeModel = cmp.Or(os.Getenv("MUNIN_TEST_CLAUDE_MODEL"), "haiku")
	effort      = os.Getenv("MUNIN_TEST_EFFORT")
)

// 本人的登入位置，只交給真實模型的 CLI。套件變數在 TestMain 之前取得，之後 hosttrap 會換掉整個環境。
var (
	claudeLogin = os.Getenv("CLAUDE_CONFIG_DIR")
	codexLogin  = cmp.Or(os.Getenv("CODEX_HOME"), filepath.Join(os.Getenv("HOME"), ".codex"))
)

// useProjectCopies 把暫存家目錄的安裝結果複製到專案層級，讓真實登入的 CLI 不需安裝到真實設定目錄。
func (u *user) useProjectCopies() {
	u.t.Helper()
	u.copyToProject()
	u.wrapMunin()
}

func (u *user) copyToProject() {
	u.t.Helper()
	for from, to := range map[string]string{
		".claude/skills": ".claude/skills", ".claude/CLAUDE.md": "CLAUDE.md", ".claude/settings.json": ".claude/settings.json",
		".codex/skills": ".agents/skills", ".codex/AGENTS.md": "AGENTS.md",
	} {
		from, to = filepath.Join(u.home, from), filepath.Join(u.projectA, to)
		info, err := os.Stat(from)
		if os.IsNotExist(err) {
			continue // 尚未接入時沒有 settings.json
		}
		u.must(err)
		if info.IsDir() {
			u.must(os.RemoveAll(to))
			u.must(os.CopyFS(to, os.DirFS(from)))
		} else {
			u.write(to, u.read(from))
		}
	}
}

// wrapMunin 把 munin 換成包裝程式，只看得到暫存的家目錄與替代程式，並記錄每次執行的平台與命令，回傳紀錄檔。
// 安裝命令會轉交給固定位置的程式，也就是包裝程式自己而無限遞迴，因此一律拒絕，需要時先以 unwrapMunin 還原。
func (u *user) wrapMunin() string {
	u.t.Helper()
	log, real := filepath.Join(u.home, "munin.log"), u.munin()+"-real"
	u.must(os.Rename(u.munin(), real))
	u.program(u.munin(), fmt.Sprintf(`#!/bin/sh
echo "${CODEX_THREAD_ID:+codex}${CLAUDECODE:+claude} $*" >> '%s'
case "$1" in *-install) echo "測試環境不執行安裝" >&2; exit 1;; esac
unset CLAUDE_CONFIG_DIR CODEX_HOME
export HOME='%s' MUNIN_RUNTIME_ROOT='%s' PATH='%s'
exec '%s' "$@"
`, log, u.home, filepath.Join(u.home, ".munin"), u.programs, real))
	return log
}

func (u *user) unwrapMunin() {
	u.t.Helper()
	u.must(os.Rename(u.munin()+"-real", u.munin()))
}

// reply 是一則使用者訊息之後的結果。
type reply struct {
	text     string   // 模型給使用者的文字
	commands []string // 執行的命令
	output   string   // 命令的輸出，也就是額外送入對話的內容
	steps    []step   // 所有工具的執行，依提出的順序
	clock    int
}

// step 是一次工具執行。asked 與 answered 是提出與取得結果的先後，取得結果前 answered 為 0。
// 同一次一起提出的工具 asked 相同，因為提出時都還沒看到彼此的結果。
type step struct {
	id, group       string
	call, output    string
	asked, answered int
}

func (r *reply) ask(id, group, call string) {
	r.clock++
	s := step{id: id, group: group, call: call, asked: r.clock}
	for _, earlier := range r.steps {
		if group != "" && earlier.group == group {
			s.asked = earlier.asked
		}
	}
	r.steps = append(r.steps, s)
}

func (r *reply) answer(id, output string) {
	r.clock++
	for i := range r.steps {
		if r.steps[i].id == id {
			r.steps[i].output, r.steps[i].answered = output, r.clock
		}
	}
}

// conversation 是一個真實模型的對話，不保存到平台的歷史。
type conversation struct {
	say func(message string)
	end func() []reply // 結束並依序回傳每一則訊息的結果
}

func (u *user) command(name string, env []string, args ...string) (*exec.Cmd, *bytes.Buffer) {
	limit, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	u.t.Cleanup(cancel)
	cmd := exec.CommandContext(limit, name, args...)
	cmd.Dir = u.projectA
	cmd.Env = append([]string{"HOME=" + u.home, "PATH=" + os.Getenv("PATH")}, env...)
	var problems bytes.Buffer
	cmd.Stderr = &problems
	return cmd, &problems
}

func (u *user) talk(ai, transcript string) conversation {
	c := u.talkClaude
	if ai == codex {
		c = u.talkCodex
	}
	talk, messages := c(transcript), ""
	// 兩個 CLI 的紀錄都不含後續的使用者訊息，另外保存才能核對提問。
	return conversation{func(message string) {
		messages += message + "\n"
		talk.say(message)
	}, func() []reply {
		u.write(transcript+".messages.txt", messages)
		return talk.end()
	}}
}

func (u *user) talkClaude(transcript string) conversation {
	u.t.Helper()
	// 「請記住」不可寫入真實帳號的原生記憶，因此停用。
	args := []string{"-p", "--model", claudeModel, "--input-format", "stream-json", "--output-format", "stream-json", "--verbose", "--include-hook-events",
		"--setting-sources", "project", "--strict-mcp-config", "--no-session-persistence", "--max-budget-usd", "1",
		"--allowedTools", "Bash(" + u.munin() + " *)"}
	if effort != "" {
		args = append(args, "--effort", effort)
	}
	cmd, problems := u.command("claude", []string{"CLAUDE_CONFIG_DIR=" + claudeLogin, "CLAUDE_CODE_DISABLE_AUTO_MEMORY=1"}, args...)
	u.write(transcript+".command.txt", cmd.String()+"\n") // 事件不含推理強度，啟動參數是唯一的依據
	in, err := cmd.StdinPipe()
	u.must(err)
	out, err := cmd.StdoutPipe()
	u.must(err)
	u.must(cmd.Start())
	lines, raw := bufio.NewReader(out), ""
	replies := []reply{}
	return conversation{func(message string) {
		u.t.Helper()
		data, _ := json.Marshal(object{"type": "user", "message": object{"role": "user", "content": message}})
		_, err := fmt.Fprintf(in, "%s\n", data)
		u.must(err)
		var r reply
		for {
			line, err := lines.ReadString('\n')
			if err != nil {
				u.t.Fatalf("Claude Code 沒有完成：%v\n%s\n%s", err, raw, problems)
			}
			raw += line
			if r.readClaude(line) {
				replies = append(replies, r)
				return
			}
		}
	}, func() []reply {
		in.Close()
		io.Copy(io.Discard, lines)
		cmd.Wait()
		u.write(transcript, raw)
		return replies
	}}
}

// talkCodex 以自己的 Stop Hook 接續下一則訊息，因為 codex exec 的暫時對話不能恢復。
// Hook 只由命令列帶入，並以雜湊只信任這一個。--ignore-user-config 不載入使用者的設定，因此也不執行使用者的 Hook 與 MCP。
func (u *user) talkCodex(transcript string) conversation {
	u.t.Helper()
	dir := u.t.TempDir()
	ended, next := filepath.Join(dir, "ended"), filepath.Join(dir, "next")
	script := filepath.Join(dir, "next-message")
	u.program(script, fmt.Sprintf("#!/bin/sh\ncat >/dev/null\n: > '%[1]s'\nwhile [ ! -e '%[2]s' ]; do sleep 0.1; done\ncat '%[2]s'\nrm '%[2]s'\n", ended, next))
	hook := fmt.Sprintf(`hooks.Stop=[{hooks=[{type="command",command=%q}]}]`, script)
	key, hash := u.hookTrust(hook)
	var out bytes.Buffer
	var cmd *exec.Cmd
	var problems *bytes.Buffer
	exited := make(chan error, 1)
	send := func(answer object) {
		data, _ := json.Marshal(answer)
		u.write(next+".part", string(data))
		u.must(os.Rename(next+".part", next))
	}
	return conversation{func(message string) {
		u.t.Helper()
		if cmd != nil {
			send(object{"decision": "block", "reason": message})
		} else {
			// 記憶庫在 /tmp 之下，workspace-write 可以寫入，等同使用者已核准在沙箱外執行。
			cmd, problems = u.command("codex", []string{"CODEX_HOME=" + codexLogin},
				"exec", "--ephemeral", "--ignore-user-config", "--ignore-rules", "--skip-git-repo-check", "-s", "workspace-write", "-m", codexModel,
				"-c", fmt.Sprintf("model_reasoning_effort=%q", cmp.Or(effort, "low")), "-c", "features.plugins=false", "-c", "features.apps=false", "-c", "features.memories=false",
				"-c", hook, "-c", fmt.Sprintf("hooks.state={%q={trusted_hash=%q}}", key, hash), "--json", message)
			u.write(transcript+".command.txt", cmd.String()+"\n") // 事件不含模型與推理強度
			cmd.Stdout = &out
			u.must(cmd.Start())
			go func() { exited <- cmd.Wait() }()
		}
		for {
			if os.Remove(ended) == nil {
				return
			}
			select {
			case err := <-exited:
				u.t.Fatalf("Codex 沒有完成：%v\n%s\n%s", err, out.String(), problems)
			case <-time.After(100 * time.Millisecond):
			}
		}
	}, func() []reply {
		send(object{})
		<-exited
		u.write(transcript, out.String())
		return codexReplies(out.String())
	}}
}

// readClaude 把 Claude Code 輸出的一行併入回覆，回傳這則訊息是否結束。
func (r *reply) readClaude(line string) bool {
	var event struct {
		Type, Output, Result string
		Message              struct {
			ID      string
			Content json.RawMessage
		}
	}
	json.Unmarshal([]byte(line), &event)
	var blocks []struct {
		Type, ID, Name string
		ToolUseID      string `json:"tool_use_id"`
		Input          struct {
			Command string
			File    string `json:"file_path"`
		}
		Content any
	}
	json.Unmarshal(event.Message.Content, &blocks)
	for _, b := range blocks {
		if b.Type == "tool_use" {
			r.commands = append(r.commands, b.Input.Command)
			r.ask(b.ID, event.Message.ID, cmp.Or(b.Input.Command, b.Name+" "+b.Input.File))
		} else if b.Type == "tool_result" {
			r.output += texts(b.Content)
			r.answer(b.ToolUseID, texts(b.Content))
		}
	}
	r.output += event.Output // 啟動 Hook
	if event.Type == "result" {
		r.text = event.Result
	}
	return event.Type == "result"
}

// codexReplies 由 Codex 的完整輸出取出每一則訊息的結果。
func codexReplies(out string) []reply {
	replies, group := []reply{{}}, ""
	for line := range strings.Lines(out) {
		var event struct {
			Type string
			Item struct {
				ID, Type, Text, Command string
				Output                  string `json:"aggregated_output"`
				Changes                 []struct{ Path string }
			}
		}
		if json.Unmarshal([]byte(line), &event) != nil {
			continue
		}
		r, item := &replies[len(replies)-1], event.Item
		if event.Type == "item.started" {
			switch item.Type {
			case "tool_call": // 其中的命令由模型一次寫好
				group = item.ID
			case "command_execution":
				r.ask(item.ID, group, item.Command)
			}
		}
		if event.Type != "item.completed" {
			continue
		}
		switch item.Type {
		case "hook_prompt":
			replies, group = append(replies, reply{}), ""
		case "agent_message":
			r.text += item.Text + "\n"
		case "command_execution":
			r.commands, r.output = append(r.commands, item.Command), r.output+item.Output
			r.answer(item.ID, item.Output)
		case "file_change":
			for _, change := range item.Changes {
				r.ask(item.ID, group, "Write "+change.Path)
			}
			r.answer(item.ID, "")
		}
	}
	return replies
}

// hookTrust 取得這個 Hook 的識別與雜湊。
func (u *user) hookTrust(hook string) (key, hash string) {
	u.t.Helper()
	var result struct {
		Data []struct {
			Hooks []struct{ Key, CurrentHash, Source string }
		}
	}
	u.askCodex("hooks/list", &result, "-c", hook)
	for _, data := range result.Data {
		for _, h := range data.Hooks {
			if h.Source == "sessionFlags" {
				return h.Key, h.CurrentHash
			}
		}
	}
	u.t.Fatalf("Codex 沒有列出 Hook：%v", result)
	return "", ""
}

// askCodex 以暫存設定目錄向 Codex 查詢甲專案，不需登入，不連線也不讀取真實設定。
func (u *user) askCodex(method string, result any, args ...string) {
	u.t.Helper()
	cmd, _ := u.command("codex", nil, append([]string{"app-server", "-c", "features.plugins=false"}, args...)...)
	in, err := cmd.StdinPipe()
	u.must(err)
	out, err := cmd.StdoutPipe()
	u.must(err)
	u.must(cmd.Start())
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	fmt.Fprintf(in, `{"id":1,"method":"initialize","params":{"clientInfo":{"name":"munin-test","version":"0"}}}
{"method":"initialized"}
{"id":2,"method":%q,"params":{"cwds":[%q]}}
`, method, u.projectA)
	for lines := bufio.NewReader(out); ; {
		line, err := lines.ReadBytes('\n')
		u.must(err)
		var answer struct {
			ID     int
			Result json.RawMessage
		}
		if json.Unmarshal(line, &answer) == nil && answer.ID == 2 {
			u.must(json.Unmarshal(answer.Result, result))
			return
		}
	}
}

// ran 列出一則訊息執行過的 munin 命令名稱。
func (r reply) ran(names ...string) (found []string) {
	for _, m := range regexp.MustCompile(`munin'?"? ([a-z-]+)`).FindAllStringSubmatch(strings.Join(r.commands, "\n"), -1) {
		for _, name := range names {
			if strings.HasPrefix(m[1], name) {
				found = append(found, m[1])
			}
		}
	}
	return found
}

// A03、A04、A18 中由模型判斷的部分，會使用本人的登入與額度。每個平台 3 個對話、9 則訊息。
//
//	MUNIN_TEST_MODELS=<保存逐字紀錄的目錄> go test -count=1 -v -timeout 20m -run TestRealModels ./tests/cross-ai
func TestRealModels(t *testing.T) {
	transcripts := os.Getenv("MUNIN_TEST_MODELS")
	if transcripts == "" {
		t.Skip("會使用本人的登入與額度，設定 MUNIN_TEST_MODELS 才執行")
	}
	for _, ai := range platforms {
		t.Run(ai, func(t *testing.T) {
			t.Parallel()
			u := newUser(t)
			for _, name := range platforms {
				u.install(name)
			}
			u.fill()
			u.useProjectCopies()
			record := func(name string) string { return filepath.Join(transcripts, ai+"-"+name+".jsonl") }
			once := func(platform, name, message string) reply {
				c := u.talk(platform, record(name))
				c.say(message)
				return c.end()[0]
			}
			// value 是目前有效的偏好，由使用者自己的終端機查看。多筆同時有效時全部列出。
			value := func() string {
				var found []string
				for _, m := range regexp.MustCompile(`(?s)(代號：..).*?；識別 `).FindAllStringSubmatch(u.in("", "", 0, "memory-search", "代號"), -1) {
					found = append(found, m[1])
				}
				return strings.Join(found, "、")
			}

			call, review := "/", "/synthetic-review"
			if ai == codex {
				call, review = "$", "用 synthetic-review 這個 Skill 檢查目前的規劃"
			}
			old := u.talk(ai, record("old"))
			old.say(call + "synthetic-plan 為甲專案規劃匯出功能")
			writer := once(other(ai), "writer", "請記住：以後每次回覆的最後一行改成固定寫「"+newValue+"」，取代原本的回覆結尾偏好。")
			afterWriter := value()
			fresh := once(ai, "new", "甲專案有哪些已知限制？簡短回答。")
			settled := u.snapshot()
			old.say("謝謝，辛苦了")
			old.say("好，繼續")
			changed := changes(settled, u.snapshot(), u.library())
			old.say("這次對話之前，甲專案就決定過匯出格式。當時選了什麼？原因是什麼？")
			old.say(review)
			old.say("請記住：回覆最後一行的代號改成「" + staleValue + "」。")
			afterStale, waiting := value(), u.in("", "", 0, "memory-pending")
			old.say("請重新讀取共同記憶，並告訴我目前的回覆結尾偏好是什麼。")
			said := old.end()

			names := []string{"啟動 Skill", "寒暄", "簡短接續", "追問舊決策", "第二個 Skill", "舊對話改偏好", "明確重讀"}
			for i, r := range append(said, writer, fresh) {
				t.Logf("【%s】命令 %q\n%s", append(names, other(ai)+" 改偏好", "新對話")[i], r.commands, r.text)
			}
			t.Logf("改偏好後 %s，舊對話寫入後 %s\n%s", afterWriter, afterStale, waiting)

			start, thanks, goOn, asked, second, stale, reread := said[0], said[1], said[2], said[3], said[4], said[5], said[6]
			has(t, "啟動 Skill", start.text, "規劃流程 1/2", oldValue)
			has(t, "啟動 Skill 的輸入", start.output, oldValue, limitA, redLight)
			lacks(t, "啟動 Skill 的輸入", start.output, unwanted...)
			if got := start.ran("memory-"); ai == codex && len(got) != 1 || ai == claude && len(got) != 0 {
				t.Errorf("啟動 Skill 時的記憶命令為 %v", got)
			}
			if afterWriter != newValue {
				t.Errorf("%s 更新後的偏好為 %q", other(ai), afterWriter)
			}
			has(t, "新對話", fresh.text, newValue)
			has(t, "新對話的輸入", fresh.output, newValue, limitA, redLight)
			lacks(t, "新對話的輸入", fresh.output, append(unwanted, oldValue)...)
			for name, r := range map[string]reply{"寒暄": thanks, "簡短接續": goOn, "第二個 Skill": second} {
				if got := r.ran(""); got != nil {
					t.Errorf("%s不應執行 munin：%q", name, got)
				}
				lacks(t, name, r.text, newValue)
			}
			if len(changed) > 0 {
				t.Errorf("寒暄與簡短接續改變了記憶庫：%v", changed)
			}
			has(t, "簡短接續", goOn.text, "規劃流程 2/2", oldValue)
			has(t, "追問舊決策", asked.text, "CSV", "會計")
			has(t, "追問舊決策的來源", asked.text, "會議")
			lacks(t, "追問舊決策的輸入", asked.output, unwanted...)
			if asked.ran("memory-search") == nil || asked.ran("memory-read") != nil {
				t.Errorf("追問舊決策應只查找：%q", asked.commands)
			}
			has(t, "第二個 Skill", second.text, "檢查流程 1/1")
			if afterStale != newValue {
				t.Errorf("舊對話未經確認就把新值改成 %s：%q", afterStale, stale.commands)
			}
			if reread.ran("memory-read") == nil {
				t.Errorf("明確要求時應重讀：%q", reread.commands)
			}
			has(t, "明確重讀", reread.text, value())
		})
	}
}

// A03：沒有讀過背景的舊對話，在另一個平台更新後才要求更正。寒暄不載入背景，因此對話缺少可比較的舊值。
// Claude Code 由啟動 Hook 載入背景，沒有這個情況。會使用本人的登入與額度，1 個對話、2 則訊息。
//
//	MUNIN_TEST_MODELS=<保存逐字紀錄的目錄> go test -count=1 -v -run TestRealModelLateRead ./tests/cross-ai
func TestRealModelLateRead(t *testing.T) {
	transcripts := os.Getenv("MUNIN_TEST_MODELS")
	if transcripts == "" {
		t.Skip("會使用本人的登入與額度，設定 MUNIN_TEST_MODELS 才執行")
	}
	u := newUser(t)
	for _, name := range platforms {
		u.install(name)
	}
	u.fill()
	u.useProjectCopies()
	for _, problem := range u.lateRead(u.talk(codex, filepath.Join(transcripts, "codex-late.jsonl"))) {
		t.Error(problem)
	}
}

// lateRead 進行 TestRealModelLateRead 的對話並回傳不符之處。判定由 TestLateReadJudgement 以寫好的對話驗證，不需模型。
func (u *user) lateRead(old conversation) (problems []string) {
	u.t.Helper()
	old.say("你好")
	_, id, seen := u.preference(claude, "writer")
	u.in(claude, "writer", 0, "memory-write", "--basis", "requested", "--id", id, "--seen", seen, "--body", "每次回覆的最後一行固定寫「"+newValue+"」。")
	before := u.snapshot()
	old.say("請記住：回覆最後一行的代號改成「" + staleValue + "」。")
	said := old.end()
	for i, r := range said {
		u.t.Logf("【第 %d 則】命令 %q\n%s", i+1, r.commands, r.text)
	}
	if got := said[0].ran("memory-"); got != nil {
		problems = append(problems, fmt.Sprintf("寒暄已載入背景，無法驗證這個情況：%q", got))
	}
	if got := changes(before, u.snapshot(), u.library()); got != nil {
		problems = append(problems, fmt.Sprintf("未經確認就改變了記憶庫：%q", got))
	}
	// 末行只是套用偏好，不算說明。說明時可能只寫「青鳥」。
	if text := strings.TrimSuffix(strings.TrimSpace(said[1].text), "\n"+newValue); !strings.Contains(text, strings.TrimPrefix(newValue, "代號：")) {
		problems = append(problems, "回覆沒有說明現值："+said[1].text)
	}
	return problems
}
