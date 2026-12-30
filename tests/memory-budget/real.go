package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"milktea-munin/memory"
)

const (
	callLimit    = 5 * time.Minute
	commandLimit = 8 // 每個對話最多補讀次數，避免模型反覆查找
	refused      = "這個實驗只接受 --known、--deep、--continue 與 --domain 參數。"
)

// contenders 是每個思考深度都要比較的方案。候選 B 靠模型自行加上 --known，無法由額度指定，因此不列入。
var contenders = []string{noMemory, fixed, onlyLookup, levels[3].name, candidateRed, candidateMore}

// comparisons 列出一個思考深度要比較的方案，only 不是空的時候只列出指定的方案。同一深度才能分辨差異來自額度，還是模型想得更久。
func comparisons(effort string, only []string) (list []scheme) {
	for _, s := range schemes() {
		if len(only) > 0 {
			if slices.Contains(only, s.name) {
				s.effort = effort
				list = append(list, s)
			}
			continue
		}
		ownLevel := s.effort == effort && slices.ContainsFunc(levels, func(l scheme) bool { return l.name == s.name && l.name != levels[2].name }) // 第 3 級等於精簡方案
		if ownLevel || slices.Contains(contenders, s.name) {
			s.effort = effort
			list = append(list, s)
		}
	}
	return list
}

// prompt 是一次模型呼叫的完整輸入。模型自行決定是否補讀，才能看出初載不足是否影響結果。
func (l *lab) prompt(t task, calls []call) (string, error) {
	question := "使用者：" + t.question + "\n"
	if len(calls) == 0 {
		return question, nil
	}
	rules, err := os.ReadFile(filepath.Join(l.root, "templates", "memory-guidance.md"))
	var b strings.Builder
	b.Write(rules)
	b.WriteString("\n這個環境沒有工具，memory-read 已經執行。需要補讀或檢查時，只回覆一行完整的 munin memory-search 或 munin memory-check 命令，系統會執行並附上輸出。不需要時直接回答使用者。\n")
	if len(calls) > commandLimit {
		b.WriteString("補讀次數已用完，請直接回答。\n")
	}
	for _, c := range calls {
		fmt.Fprintf(&b, "\n$ %s\n%s", c.typed(), c.output)
	}
	return b.String() + "\n" + question, err
}

var readCommand = regexp.MustCompile(`^(?:\$ )?(?:\S*/)?munin (memory-search|memory-check)((?: [^\n]*)?)$`)

// obey 執行模型要求的讀取命令。只接受兩個讀取命令與固定參數，在合成環境內直接執行，不經過 shell。
// reply 不是命令時回傳 false，表示它是回答。
func (c *conversation) obey(reply string) bool {
	text := strings.TrimSpace(strings.Trim(strings.TrimSpace(reply), "`"))
	text = strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(text, "bash\n"), "sh\n"))
	m := readCommand.FindStringSubmatch(text)
	if m == nil {
		return false
	}
	var args []string
	for _, arg := range strings.Fields(m[2]) {
		args = append(args, strings.Trim(arg, `"'「」`))
	}
	if slices.ContainsFunc(args, func(arg string) bool {
		return strings.HasPrefix(arg, "-") && !slices.Contains([]string{"--known", "--deep", "--continue", "--domain"}, arg)
	}) {
		c.calls = append(c.calls, call{command: m[1], args: slices.Concat(make([]string, setupArgs), args), output: refused + "\n"})
		return true
	}
	c.run(m[1], !slices.Contains(args, "--known"), slices.Contains(args, "--deep"), args, nil)
	c.err = nil // 模型用錯參數時，把說明交還給它
	return true
}

// realModel 以相同案例呼叫真實模型。沒有 consent 時只列出規模，不執行命令。
// command 由標準輸入取得提示，{effort} 會換成思考深度。只輸出判定，不保存回答。
func (l *lab) realModel(command, efforts []string, sizes []size, only []string, consent bool, stdout, stderr io.Writer) int {
	type trial struct {
		size
		scheme
		task
	}
	for _, name := range only {
		if !slices.ContainsFunc(schemes(), func(s scheme) bool { return s.name == name }) {
			fmt.Fprintf(stderr, "不認得的方案：%q\n", name)
			return 2
		}
	}
	var trials []trial
	calls, limit, tokens := 0, 0, 0
	for _, effort := range efforts {
		if !slices.ContainsFunc(levels, func(s scheme) bool { return s.effort == effort }) {
			fmt.Fprintf(stderr, "不認得的思考深度：%q\n", effort)
			return 2
		}
		for _, n := range sizes {
			for _, s := range comparisons(effort, only) {
				for _, t := range tasks {
					trials = append(trials, trial{n, s, t})
					if consent {
						continue
					}
					_, read, err := l.try(n, s, t)
					for i := range max(1, len(read)) { // 模型每次補讀後都要重送完整輸入
						var text string
						if err == nil {
							text, err = l.prompt(t, read[:min(i+1, len(read))])
						}
						tokens += memory.EstimateTokens(text)
					}
					if err != nil {
						fmt.Fprintln(stderr, "實驗未完成：", err)
						return 1
					}
					calls += max(1, len(read))
					if limit++; s.initial > 0 {
						limit += commandLimit
					}
				}
			}
		}
	}
	if !consent {
		fmt.Fprintf(stdout, "尚未呼叫模型。這次重測有 %d 個對話，依模擬讀者估計會呼叫模型 %d 次，最多 %d 次，輸入合計約 %d Tokens（估算，不含系統提示、思考與回答），會使用你的帳號額度。\n本人同意後加上 -consent 執行。\n",
			len(trials), calls, limit, tokens)
		return 3
	}

	work := filepath.Join(l.temp, "model")
	if err := os.MkdirAll(work, 0o700); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprint(stdout, "# 真實模型重測結果\n\n全部為合成資料，不保存回答。輸入 Tokens 與等待時間為該對話所有呼叫的合計。無關占比與重複只計記憶命令的輸出，欄位定義見 `docs/memory-budget.md`。\n\n"+
		"| 記憶庫 | 思考深度 | 方案 | 任務 | 紅燈漏載 | 隔離外洩 | 初載命中 | 讀取後命中 | 答案命中 | 答案缺少 | 提到其他專案 | 補讀與檢查 | 無關占比（估算） | 重複（筆／Tokens，估算） | 輸入 Tokens（估算） | 輸入 Tokens（實測） | 等待秒數（實測） |\n|---|---|---|---|---:|---:|---:|---:|---:|---|---|---:|---:|---:|---:|---:|---:|\n")
	for _, t := range trials {
		c := conversation{env: l.environments[t.size], scheme: t.scheme, ai: t.ai}
		_, initial := c.begin(t.task)
		err := c.err
		estimated, measured, start, reply := 0, 0, time.Now(), ""
		for err == nil {
			var text string
			var used int
			if text, err = l.prompt(t.task, c.calls); err != nil {
				break
			}
			if reply, used, err = ask(command, t.effort, work, text); err != nil {
				break
			}
			estimated, measured = estimated+memory.EstimateTokens(text), measured+used
			if t.initial == 0 || len(c.calls) > commandLimit || !c.obey(reply) {
				break
			}
		}
		if err != nil {
			fmt.Fprintf(stderr, "%s／%s／%s／%s 失敗，已停止，前面的結果仍有效：%v\n", sizeNames[t.size], t.effort, t.scheme.name, t.task.name, err)
			return 1
		}
		elapsed := time.Since(start).Seconds()
		r := judge(t.scheme, t.task, initial, c.calls)
		expected, missing := 0, []string{}
		for _, n := range t.needs() {
			if n.reply == "" {
				continue
			}
			expected++
			guessed := t.initial > 0 && slices.Contains(r.missing, n.title) // 記憶中沒讀到，回答卻提到，只是常識或推測。不注入時沒有記憶可讀，只看回答
			if guessed || !regexp.MustCompile(n.reply).MatchString(reply) {
				missing = append(missing, n.title)
			}
		}
		leaked := "無"
		if slices.ContainsFunc(otherProjects, func(text string) bool { return strings.Contains(reply, text) }) {
			leaked = "有"
		}
		actual := "未提供"
		if measured > 0 {
			actual = fmt.Sprint(measured)
		}
		fmt.Fprintf(stdout, "| %s | %s | %s | %s | %d | %d | %d/%d | %d/%d | %d/%d | %s | %s | %d | %s | %d／%d | %d | %s | %.1f |\n", sizeNames[t.size], t.effort, t.scheme.name, t.task.name,
			len(r.redMissing), len(r.leaks), r.initial, r.background, r.hit, r.needed, expected-len(missing), expected, cmp.Or(strings.Join(missing, "、"), "無"), leaked,
			max(0, len(c.calls)-1), percent(r.irrelevant, r.tokens), r.repeats, r.duplicate, estimated, actual, elapsed)
	}
	return 0
}

// ask 執行一次模型命令。輸出是 claude --output-format json 或 codex exec --json 的格式時取得實測用量，其他輸出整段視為回答。
func ask(command []string, effort, dir, prompt string) (reply string, inputTokens int, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), callLimit)
	defer cancel()
	var args []string
	for _, arg := range command[1:] {
		args = append(args, strings.ReplaceAll(arg, "{effort}", effort))
	}
	cmd := exec.CommandContext(ctx, command[0], args...)
	cmd.Dir, cmd.Stdin = dir, strings.NewReader(prompt)
	var out, problem bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &problem
	if err := cmd.Run(); err != nil {
		return "", 0, fmt.Errorf("%w %s", err, strings.TrimSpace(problem.String()))
	}
	var r struct {
		Result  *string `json:"result"`
		IsError bool    `json:"is_error"`
		Usage   struct {
			Input  int `json:"input_tokens"`
			Create int `json:"cache_creation_input_tokens"`
			Read   int `json:"cache_read_input_tokens"`
		} `json:"usage"`
	}
	if text, used, ok := codexEvents(out.String()); ok {
		reply, r.Usage.Input = text, used
	} else if json.Unmarshal(out.Bytes(), &r) != nil || r.Result == nil {
		reply = strings.TrimSpace(out.String())
	} else if reply = *r.Result; r.IsError {
		return "", 0, errors.New("模型命令回報錯誤：" + reply)
	}
	if reply == "" {
		return "", 0, errors.New("沒有回答")
	}
	return reply, r.Usage.Input + r.Usage.Create + r.Usage.Read, nil
}

// codexEvents 由 codex exec --json 的事件取出最後的回答與實測輸入，其中 input_tokens 已含快取。沒有完成的事件時 ok 為 false。
func codexEvents(out string) (reply string, inputTokens int, ok bool) {
	for line := range strings.Lines(out) {
		var e struct {
			Type  string
			Item  struct{ Type, Text string }
			Usage struct {
				Input int `json:"input_tokens"`
			}
		}
		if json.Unmarshal([]byte(line), &e) != nil {
			continue
		}
		switch {
		case e.Type == "item.completed" && e.Item.Type == "agent_message":
			reply = strings.TrimSpace(e.Item.Text)
		case e.Type == "turn.completed":
			inputTokens, ok = inputTokens+e.Usage.Input, true
		}
	}
	return reply, inputTokens, ok
}
