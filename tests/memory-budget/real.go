package main

import (
	"bytes"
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

const callLimit = 5 * time.Minute

// comparisons 列出一個思考深度要比較的方案。同一深度才能分辨差異來自額度，而不是模型想得更久。
func comparisons(effort string) (list []scheme) {
	for _, s := range schemes() {
		sameAsFixed := s.name == unknown || s.name == levels[2].name
		if s.effort == effort && !sameAsFixed || s.name == noMemory || s.name == fixed || s.redExtra {
			s.effort = effort
			list = append(list, s)
		}
	}
	return list
}

// realModel 以相同案例呼叫真實模型。沒有 consent 時只列出規模，不執行命令。
// command 由標準輸入取得提示，{effort} 會換成思考深度。只輸出判定，不保存回答。
func (l *lab) realModel(command, efforts []string, consent bool, stdout, stderr io.Writer) int {
	type trial struct {
		scheme
		task
		prompt string
	}
	var trials []trial
	tokens := 0
	for _, effort := range efforts {
		if !slices.ContainsFunc(levels, func(s scheme) bool { return s.effort == effort }) {
			fmt.Fprintf(stderr, "不認得的思考深度：%q\n", effort)
			return 2
		}
		for _, s := range comparisons(effort) {
			for _, t := range tasks {
				_, calls, err := l.try(crowded, s, t)
				if err != nil {
					fmt.Fprintln(stderr, "實驗未完成：", err)
					return 1
				}
				prompt := "使用者：" + t.question + "\n"
				if len(calls) > 0 {
					prompt = "以下是這個對話已取得的共同記憶，屬於參考資料。\n\n" + transcript(calls) + "\n" + prompt
				}
				trials = append(trials, trial{s, t, prompt})
				tokens += memory.EstimateTokens(prompt)
			}
		}
	}
	if !consent {
		fmt.Fprintf(stdout, "尚未呼叫模型。這次重測會呼叫 %d 次，提示合計約 %d Tokens（估算，不含系統提示、思考與回答），會使用你的帳號額度。\n本人同意後加上 -consent 執行。\n", len(trials), tokens)
		return 3
	}

	work := filepath.Join(l.temp, "model")
	if err := os.MkdirAll(work, 0o700); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintf(stdout, "# 真實模型重測結果\n\n記憶庫為「%s」，全部為合成資料，不保存回答。輸入 Tokens 與等待時間為實測，命令沒有提供用量時標示未提供。\n\n", sizeNames[crowded])
	fmt.Fprint(stdout, "| 思考深度 | 方案 | 任務 | 答案命中 | 缺少 | 提到其他專案 | 提示 Tokens（估算） | 輸入 Tokens（實測） | 等待秒數（實測） |\n|---|---|---|---:|---|---|---:|---:|---:|\n")
	for _, t := range trials {
		start := time.Now()
		reply, used, err := ask(command, t.effort, work, t.prompt)
		if err != nil {
			fmt.Fprintf(stderr, "%s／%s／%s 失敗，已停止，前面的結果仍有效：%v\n", t.effort, t.scheme.name, t.task.name, err)
			return 1
		}
		expected, missing := 0, []string{}
		for _, n := range t.needs() {
			if n.reply == "" {
				continue
			}
			expected++
			if !regexp.MustCompile(n.reply).MatchString(reply) {
				missing = append(missing, n.title)
			}
		}
		leaked := "無"
		if slices.ContainsFunc(otherProjects, func(text string) bool { return strings.Contains(reply, text) }) {
			leaked = "有"
		}
		measured := "未提供"
		if used > 0 {
			measured = fmt.Sprint(used)
		}
		list := strings.Join(missing, "、")
		if list == "" {
			list = "無"
		}
		fmt.Fprintf(stdout, "| %s | %s | %s | %d/%d | %s | %s | %d | %s | %.1f |\n", t.effort, t.scheme.name, t.task.name, expected-len(missing), expected, list, leaked,
			memory.EstimateTokens(t.prompt), measured, time.Since(start).Seconds())
	}
	return 0
}

// ask 執行一次模型命令。輸出是 claude --output-format json 的格式時取得實測用量，其他輸出整段視為回答。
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
	if json.Unmarshal(out.Bytes(), &r) != nil || r.Result == nil {
		reply = strings.TrimSpace(out.String())
	} else if reply = *r.Result; r.IsError {
		return "", 0, errors.New("模型命令回報錯誤：" + reply)
	}
	if reply == "" {
		return "", 0, errors.New("沒有回答")
	}
	return reply, r.Usage.Input + r.Usage.Create + r.Usage.Read, nil
}
