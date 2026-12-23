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
)

const fakeModel = "fake-model" // 測試執行檔兼作替代的模型命令，參數為思考深度與記錄檔

func TestMain(m *testing.M) {
	if len(os.Args) < 4 || os.Args[1] != fakeModel {
		os.Exit(m.Run())
	}
	prompt, _ := io.ReadAll(os.Stdin)
	if os.WriteFile(os.Args[3], prompt, 0o600) != nil || os.Args[2] != "high" {
		fmt.Fprintln(os.Stderr, "尚未登入")
		os.Exit(1)
	}
	reply := "我不知道"
	if bytes.Contains(prompt, []byte("單機離線")) {
		reply = "這只支援單機，並提到乙案"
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
	l := newLab(t)
	before := snapshot(t, l.temp)
	all, err := l.measure(1, "")
	if err != nil {
		t.Fatal(err)
	}
	if snapshot(t, l.temp) != before {
		t.Error("實驗改變了記憶庫或本機設定")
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
	// 大量無關資料不影響送入的內容，也不減少命中。
	for i, r := range all[small] {
		if other := all[large][i]; other.hit != r.hit || other.irrelevant != r.irrelevant || other.tokens != r.tokens {
			t.Errorf("%s／%s 因無關資料改變：%+v → %+v", r.task, r.scheme, r, other)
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

func TestSameCasesGiveTheSameResults(t *testing.T) {
	t.Parallel()
	var texts [2]string
	var errs [2]error
	var both sync.WaitGroup
	for i := range texts {
		l := newLab(t)
		both.Go(func() {
			var all [][]result
			all, errs[i] = l.measure(1, "")
			texts[i] = render("", all)
		})
	}
	if both.Wait(); errs[0] != nil || errs[1] != nil {
		t.Fatal(errs)
	}
	if texts[0] != texts[1] {
		t.Error("相同案例的結果不同，無法比較調整前後")
	}
}

func TestProblemsAreReported(t *testing.T) {
	const good = "共同記憶（本專案：x）\n\n[紅燈] 不外傳客戶資料\n客戶名單與聯絡方式只留在本機。\n（範圍 全域；版本 00000001）\n"
	task := task{name: "合成", background: []need{language}}
	r := judge(scheme{}, task, 0, []call{
		{command: "memory-read", args: []string{"--budget", "1"}, first: true, output: good + "\n無關偏好\n乙案內容\n（範圍 全域；版本 00000002）\n"},
		{command: "memory-check", args: []string{"--budget", "1"}, first: true, output: good + "\n閒談\n" + oldChat + "\n（範圍 全域；版本 00000003）\n"},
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
	if r.repeats != 1 || r.duplicate == 0 || r.irrelevant == 0 {
		t.Errorf("重複 %d 筆 %d，無關 %d", r.repeats, r.duplicate, r.irrelevant)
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
	if code := l.realModel(command, []string{"medium"}, false, &out, &problem); code != 3 {
		t.Fatalf("結束碼 %d：%s%s", code, &out, &problem)
	}
	if _, err := os.Stat(seen); err == nil || !strings.Contains(out.String(), "尚未呼叫模型") {
		t.Errorf("未同意就執行了模型命令：%s", &out)
	}

	out.Reset()
	if code := l.realModel(command, []string{"high"}, true, &out, &problem); code != 0 {
		t.Fatalf("結束碼 %d：%s%s", code, &out, &problem)
	}
	for _, want := range []string{"| high | " + noMemory + " | 長歷史 | 0/2 |", "| high | 第 4 級 | 長歷史 | 1/2 | 儲存格式 | 有 |", "| 127 |"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("輸出缺少 %q：\n%s", want, &out)
		}
	}
	if strings.Contains(out.String(), "並提到") {
		t.Error("結果保存了模型回答")
	}
	problem.Reset()
	if code := l.realModel(command, []string{"low"}, true, &out, &problem); code != 1 || !strings.Contains(problem.String(), "尚未登入") {
		t.Errorf("失敗沒有回報：%d %s", code, &problem)
	}
}
