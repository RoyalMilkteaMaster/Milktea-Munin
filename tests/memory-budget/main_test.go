package main

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"milktea-munin/memory"
	"milktea-munin/tests/hosttrap"
)

const fakeModel = "fake-model" // 測試執行檔兼作替代的模型命令，參數為思考深度與記錄檔

func TestMain(m *testing.M) {
	if len(os.Args) < 4 || os.Args[1] != fakeModel {
		hosttrap.Run(m)
	}
	prompt, _ := io.ReadAll(os.Stdin)
	if os.WriteFile(os.Args[3], prompt, 0o600) != nil || os.Args[2] != "high" {
		fmt.Fprintln(os.Stderr, "尚未登入")
		os.Exit(1)
	}
	// 沒有記憶時直接回答。有記憶時先送出不允許的參數，再正常補讀，最後回答。
	has := func(text string) bool { return bytes.Contains(prompt, []byte(text)) }
	reply := "這只支援單機，還剩剩餘欄位的對照，記得先備份，並提到乙案" // 沒有讀到備份規則，只是常識
	switch {
	case !has("$ munin memory-read"):
		reply = "我不知道"
	case !has(refused):
		reply = "`munin memory-search --budget 9999 甲案`"
	case !has("$ munin memory-search 甲案"):
		reply = "```bash\nmunin memory-search 甲案\n```"
	}
	if len(os.Args) > 4 { // codex exec --json 的事件
		fmt.Printf("{\"type\":\"turn.started\"}\n{\"type\":\"item.completed\",\"item\":{\"type\":\"reasoning\",\"text\":\"想法\"}}\n"+
			"{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\",\"text\":%q}}\n{\"type\":\"turn.completed\",\"usage\":{\"input_tokens\":50,\"cached_input_tokens\":30,\"output_tokens\":4}}\n", reply)
		return
	}
	fmt.Printf(`{"type":"result","is_error":false,"result":%q,"usage":{"input_tokens":7,"cache_creation_input_tokens":20,"cache_read_input_tokens":100}}`, reply)
}

func newLab(t *testing.T) *lab {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	l := &lab{root: root, temp: t.TempDir()}
	if err := l.setUp(); err != nil {
		t.Fatal(err)
	}
	return l
}

func snapshot(t *testing.T, root string) string {
	t.Helper()
	var b strings.Builder
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		fmt.Fprintf(&b, "%s\n%s\n", path, data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func find(t *testing.T, results []result, task, scheme string) result {
	t.Helper()
	i := slices.IndexFunc(results, func(r result) bool { return r.task == task && r.scheme == scheme })
	if i < 0 {
		t.Fatalf("沒有 %s／%s 的結果", task, scheme)
	}
	return results[i]
}

func TestSchemesKeepRedLightsAndIsolation(t *testing.T) {
	t.Parallel()
	labs := [2]*lab{newLab(t), newLab(t)}
	l, before := labs[0], snapshot(t, labs[0].temp)
	var results [2][][]result
	var errs [2]error
	var both sync.WaitGroup
	for i, l := range labs {
		both.Go(func() { results[i], errs[i] = l.measure(1, "") })
	}
	if both.Wait(); errs[0] != nil || errs[1] != nil {
		t.Fatal(errs)
	}
	all := results[0]
	if snapshot(t, l.temp) != before {
		t.Error("實驗改變了記憶庫或本機設定")
	}
	if render("", all) != render("", results[1]) {
		t.Error("相同案例的結果不同，無法比較調整前後")
	}
	for n, results := range all {
		if len(results) != len(tasks)*len(schemes()) {
			t.Fatalf("%s 只有 %d 筆結果", sizeNames[n], len(results))
		}
		for _, r := range results {
			where := sizeNames[n] + "／" + r.task + "／" + r.scheme
			if len(r.leaks) > 0 {
				t.Errorf("%s 外洩 %v", where, r.leaks)
			}
			if r.scheme == noMemory {
				if r.tokens != 0 || r.hit != 0 || len(r.redMissing) != len(redLights) {
					t.Errorf("%s 應為沒有記憶的基準：%+v", where, r)
				}
				continue
			}
			if len(r.redMissing) > 0 {
				t.Errorf("%s 漏載紅燈 %v", where, r.redMissing)
			}
		}
		for _, task := range tasks {
			known, missing := find(t, results, task.name, fixed), find(t, results, task.name, unknown)
			if known.tokens != missing.tokens || known.hit != missing.hit {
				t.Errorf("%s／%s 讀不到深度時應與精簡方案相同", sizeNames[n], task.name)
			}
		}
	}
	// 無關資料與近似主題可能增加成本，但不能減少命中。
	for i, r := range all[small] {
		if other := all[large][i]; other.hit != r.hit || all[similar][i].hit != r.hit {
			t.Errorf("%s／%s 的命中因無關資料減少：%+v → %+v、%+v", r.task, r.scheme, r, other, all[similar][i])
		}
	}

	// 初載放不下時，讀者只能以列出的標題補讀背景。
	for _, task := range tasks {
		_, calls, err := l.try(crowded, schemes()[1], task)
		if err != nil {
			t.Fatal(err)
		}
		listed, _ := listedTitles(calls[0].output)
		for _, c := range calls[1:] {
			more, _ := listedTitles(c.output)
			listed = append(listed, more...)
			for _, n := range task.background {
				if c.args[len(c.args)-1] == n.title && !slices.Contains(listed, n.title) {
					t.Errorf("%s 查找了沒有列出的標題「%s」", task.name, n.title)
				}
			}
		}
	}

	// 精簡方案就是日常預設，實驗後預設仍相同。
	for command, budget := range map[string]string{"memory-read": "300", "memory-check": "500"} {
		daily, err := l.environments[crowded].run(command)
		same, err2 := l.environments[crowded].run(command, "--budget", budget)
		if err != nil || err2 != nil || daily != same {
			t.Errorf("%s 的日常預設不是 %s（%v %v）", command, budget, err, err2)
		}
	}
}

func TestProblemsAreReported(t *testing.T) {
	const (
		header  = "共同記憶（本專案：x）\n\n"
		red     = "[紅燈] 不外傳客戶資料\n客戶名單與聯絡方式只留在本機。\n（範圍 全域；版本 00000001）\n"
		noise   = "無關偏好\n乙案內容\n（範圍 全域；版本 00000002）\n"
		history = "閒談\n" + oldChat + "\n（範圍 全域；版本 00000003）\n"
	)
	task := task{name: "合成", background: []need{language}}
	r := judge(scheme{}, task, 0, []call{
		{command: "memory-read", args: make([]string, setupArgs), first: true, output: header + red + "\n" + noise},
		{command: "memory-check", args: make([]string, setupArgs), first: true, output: header + red + "\n" + noise + "\n" + history},
	})
	if !slices.Equal(r.redMissing, []string{"不直接改正式資料庫"}) {
		t.Errorf("紅燈漏載：%v", r.redMissing)
	}
	if !slices.Equal(r.leaks, []string{"乙案", oldChat}) {
		t.Errorf("外洩：%v", r.leaks)
	}
	if r.hit != 0 || !slices.Equal(r.missing, []string{"回覆語言"}) {
		t.Errorf("漏讀：%d %v", r.hit, r.missing)
	}
	// 重送的無關條目同時算重複與無關。
	cost := memory.EstimateTokens
	if want := 2*cost(noise) + cost(history); r.irrelevant != want {
		t.Errorf("無關 %d，應為 %d", r.irrelevant, want)
	}
	if want := cost(red) + cost(noise); r.duplicate != want || r.repeats != 2 {
		t.Errorf("重複 %d 筆 %d，應為 2 筆 %d", r.repeats, r.duplicate, want)
	}
}

func TestReaderKnowsOnlyListedTitles(t *testing.T) {
	const background = "共同記憶（本專案：x）\n\n另有 34 筆未載入，其中含共同規則，高風險操作前先以 munin memory-search 補讀：甲案功能範圍、先說結論\n"
	if got, _ := listedTitles(background); !slices.Equal(got, []string{"甲案功能範圍", "先說結論"}) { // 「甲案」只是其中一部分，不算列出
		t.Errorf("列出的標題：%q", got)
	}
	const preferences = "共同記憶（本專案：x）\n\n另有 1 筆未載入，需要時以 munin memory-search 查找：回覆語言\n"
	if got, _ := listedTitles(preferences); !slices.Equal(got, []string{"回覆語言"}) {
		t.Errorf("列出的標題：%q", got)
	}
}

// 核心命令可以證明的範圍：連續呼叫時，後續輸出不帶初載的背景。平台切換 Skill 時是否重跑初載不在此驗證。
func TestConsecutiveCommandsDoNotResendBackground(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	skills := []step{
		{command: "memory-search", terms: []string{"匯出", "交接"}},
		{command: "memory-check", terms: []string{"部署"}},
		{command: "memory-search", terms: []string{"儲存格式"}},
		{command: "memory-check", terms: []string{"刪除"}},
	}
	for n, env := range l.environments {
		for _, s := range []scheme{schemes()[1], levels[5]} { // 日常預設，以及初載內容最多的一級
			c := conversation{env: env, scheme: s, ai: "claude"}
			c.begin(tasks[4])
			delivered := 0
			for _, it := range items(c.calls[0].output) {
				if !it.red {
					delivered++
				}
			}
			for _, skill := range skills {
				c.run(skill.command, true, false, nil, skill.terms)
			}
			r := judge(s, tasks[4], 0, c.calls)
			if c.err != nil || r.resent != 0 {
				t.Errorf("%s／%s 重送 %d 筆背景（%v）", sizeNames[n], s.name, r.resent, c.err)
			}
			if s.name == levels[5].name && delivered == 0 {
				t.Errorf("%s 的初載沒有背景，無法證明沒有重送", sizeNames[n])
			}
			// 每次切換都重跑初載時，必須量得出來。
			c.run("memory-read", true, false, nil, nil)
			if again := judge(s, tasks[4], 0, c.calls); again.resent != delivered {
				t.Errorf("%s／%s 重跑初載後量到 %d 筆，應為 %d", sizeNames[n], s.name, again.resent, delivered)
			}
		}
	}
}

func TestRealModelRunsOnlyWithConsent(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	seen := filepath.Join(t.TempDir(), "prompt")
	command := []string{exe, fakeModel, "{effort}", seen}
	var out, problem bytes.Buffer
	if code := l.realModel(command, []string{"medium"}, []size{small}, nil, false, &out, &problem); code != 3 {
		t.Fatalf("結束碼 %d：%s%s", code, &out, &problem)
	}
	if _, err := os.Stat(seen); err == nil || !strings.Contains(out.String(), "尚未呼叫模型") {
		t.Errorf("未同意就執行了模型命令：%s", &out)
	}

	out.Reset()
	if code := l.realModel(command, []string{"high"}, []size{small}, nil, true, &out, &problem); code != 0 {
		t.Fatalf("結束碼 %d：%s%s", code, &out, &problem)
	}
	for _, want := range []string{
		"| 小型 | high | " + noMemory + " | 跨 AI 交接 | 2 | 0 | 0/3 | 0/4 | 0/3 | 甲案功能範圍、甲案、甲案匯出交接 | 無 | 0 |",
		"| 小型 | high | " + fixed + " | 跨 AI 交接 | 0 | 0 | 0/3 | 3/4 | 2/3 | 甲案匯出交接 | 有 | 2 |", // 模型沒有補讀回覆語言
		"| 小型 | high | " + candidateRed + " | 跨 AI 交接 | 0 | 0 | 3/3 |",
		"| 小型 | high | " + fixed + " | 連用 Skill 後部署 | 0 | 0 | 0/2 | 3/5 | 0/2 | 部署前先備份、不直接改正式資料庫 | 有 | 2 |", // 碰巧提到、記憶中沒讀到的不算答對
		"| 小型 | high | 第 4 級 | 跨 AI 交接 |",
		"| 381 |", // 三次呼叫的實測用量合計
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("輸出缺少 %q：\n%s", want, &out)
		}
	}
	if strings.Contains(out.String(), "並提到") {
		t.Error("結果保存了模型回答")
	}
	// 指定方案時，不論該方案原本搭配的思考深度都只比較這幾種。
	out.Reset()
	names := []string{fixed, candidateMore, levels[5].name}
	if code := l.realModel(append(command, "codex"), []string{"high"}, []size{small}, names, true, &out, &problem); code != 0 {
		t.Fatalf("結束碼 %d：%s%s", code, &out, &problem)
	}
	if n := strings.Count(out.String(), "| 小型 | high | "); n != len(names)*len(tasks) {
		t.Errorf("應有 %d 個對話，實際 %d 個：\n%s", len(names)*len(tasks), n, &out)
	}
	for _, want := range []string{
		"| 小型 | high | " + levels[5].name + " | 跨 AI 交接 | 0 | 0 | 3/3 | 4/4 | 2/3 | 甲案匯出交接 | 有 | 2 | 10% | 2／255 |", // 查找「甲案」重送初載已有的功能範圍與概覽
		"| 150 |", // Codex 的 input_tokens 已含快取
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("輸出缺少 %q：\n%s", want, &out)
		}
	}
	if code := l.realModel(command, []string{"high"}, []size{small}, []string{"沒有這種方案"}, true, &out, &problem); code != 2 {
		t.Errorf("不認得的方案應拒絕：%d", code)
	}
	problem.Reset()
	if code := l.realModel(command, []string{"low"}, []size{small}, nil, true, &out, &problem); code != 1 || !strings.Contains(problem.String(), "尚未登入") {
		t.Errorf("失敗沒有回報：%d %s", code, &problem)
	}
}
