// Command memory-budget 以合成資料比較記憶讀取額度，用法與判讀見 docs/memory-budget.md。
// 它執行編譯後的 munin 並以 --budget 逐次指定額度，不改變任何日常預設。
package main

import (
	"cmp"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"milktea-munin/memory"
)

const (
	repeats     = 3 // 延遲取中位數
	latencyMark = "## 延遲（實測）"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("memory-budget", flag.ContinueOnError)
	flags.SetOutput(stderr)
	transcripts := flags.String("transcripts", "", "另將每個案例實際送入對話的文字存到這個`目錄`")
	consent := flags.Bool("consent", false, "使用者本人已同意呼叫真實模型，須在 -- 之後提供模型命令")
	efforts := flags.String("effort", "medium", "真實模型重測的思考深度，可用逗號分隔 low、medium、high、xhigh、max")
	libraries := flags.String("library", "small,crowded", "真實模型重測的記憶庫，可用逗號分隔 small、large、similar、crowded")
	only := flags.String("scheme", "", "真實模型重測只比較這些方案，以逗號分隔方案名稱，留空表示預設的組合")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	var sizes []size
	for _, name := range strings.Split(*libraries, ",") {
		n := slices.Index([]string{"small", "large", "similar", "crowded"}, name)
		if n < 0 {
			fmt.Fprintf(stderr, "不認得的記憶庫：%q\n", name)
			return 2
		}
		sizes = append(sizes, size(n))
	}
	var names []string
	if *only != "" {
		names = strings.Split(*only, ",")
	}
	root, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}").Output()
	if err != nil {
		fmt.Fprintln(stderr, "須在 Munin 原始碼目錄內執行：", err)
		return 1
	}
	temp, err := os.MkdirTemp("", "munin-memory-budget-")
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer os.RemoveAll(temp)
	l := lab{root: strings.TrimSpace(string(root)), temp: temp}
	if err = l.setUp(); err == nil {
		if flags.NArg() > 0 {
			return l.realModel(flags.Args(), strings.Split(*efforts, ","), sizes, names, *consent, stdout, stderr)
		}
		err = l.report(stdout, *transcripts)
	}
	if err != nil {
		fmt.Fprintln(stderr, "實驗未完成：", err)
		return 1
	}
	return 0
}

// lab 持有各種規模的隔離環境。
type lab struct {
	root, temp   string
	environments []*environment
}

func (l *lab) setUp() error {
	exe := filepath.Join(l.temp, "munin")
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	cmd := exec.Command("go", "build", "-buildvcs=false", "-o", exe, "./cmd/munin")
	cmd.Dir = l.root
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("建置失敗：%w\n%s", err, out)
	}
	for s, name := range sizeNames {
		e, err := newEnvironment(exe, filepath.Join(l.temp, fmt.Sprint("home", s)), size(s))
		if err != nil {
			return fmt.Errorf("%s：%w", name, err)
		}
		l.environments = append(l.environments, e)
	}
	return nil
}

func (l *lab) try(size size, s scheme, t task) (result, []call, error) {
	c := conversation{env: l.environments[size], scheme: s, ai: t.ai}
	initial := c.talk(t)
	return judge(s, t, initial, c.calls), c.calls, c.err
}

// measure 執行全部組合，依規模、任務、方案排列。
func (l *lab) measure(times int, transcripts string) ([][]result, error) {
	all := make([][]result, len(l.environments))
	for n := range l.environments {
		for _, t := range tasks {
			for _, s := range schemes() {
				var elapsed []time.Duration
				var r result
				for range times {
					var calls []call
					var err error
					if r, calls, err = l.try(size(n), s, t); err != nil {
						return nil, err
					}
					elapsed = append(elapsed, r.elapsed)
					if transcripts != "" {
						if err := saveTranscript(transcripts, fmt.Sprintf("%s-%s-%s.txt", sizeNames[n], t.name, s.name), calls); err != nil {
							return nil, err
						}
					}
				}
				slices.Sort(elapsed)
				r.elapsed = elapsed[len(elapsed)/2]
				all[n] = append(all[n], r)
			}
		}
	}
	return all, nil
}

func saveTranscript(dir, name string, calls []call) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, strings.ReplaceAll(name, " ", "")), []byte(transcript(calls)), 0o600)
}

func transcript(calls []call) string {
	var b strings.Builder
	for _, c := range calls {
		fmt.Fprintf(&b, "$ munin %s %s\n%s\n", c.command, strings.Join(c.args, " "), c.output)
	}
	return b.String()
}

func (l *lab) report(w io.Writer, transcripts string) error {
	fixedInput, err := l.guidance()
	if err != nil {
		return err
	}
	all, err := l.measure(repeats, transcripts)
	if err != nil {
		return err
	}
	fmt.Fprint(w, render(fixedInput, all))
	fmt.Fprintf(w, "%s\n\n%s/%s，單位為毫秒，每個案例執行 %d 次取中位數。這是本機執行 munin 命令的時間，不包含模型回應、思考與工具往返。每次執行都會不同。\n",
		latencyMark, runtime.GOOS, runtime.GOARCH, repeats)
	for n, results := range all {
		fmt.Fprintf(w, "\n### %s\n\n| 方案 |", sizeNames[n])
		for _, t := range tasks {
			fmt.Fprintf(w, " %s |", t.name)
		}
		fmt.Fprintf(w, " 合計 |\n|---|%s\n", strings.Repeat("---:|", len(tasks)+1))
		for i, s := range schemes() {
			fmt.Fprintf(w, "| %s |", s.name)
			for t := range tasks {
				fmt.Fprintf(w, " %.1f |", ms(results[t*len(schemes())+i].elapsed))
			}
			fmt.Fprintf(w, " %.1f |\n", ms(total(results, s.name).elapsed))
		}
	}
	return nil
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

// guidance 估算平台指引，它是已接入帳號每個對話的固定輸入。
func (l *lab) guidance() (string, error) {
	var b strings.Builder
	shared, err := os.ReadFile(filepath.Join(l.root, "templates", "memory-guidance.md"))
	if err != nil {
		return "", err
	}
	fmt.Fprintf(&b, "| 平台 | 共用指引 | 平台指引 | 合計 |\n|---|---:|---:|---:|\n")
	for _, name := range []string{"claude", "codex"} {
		own, err := os.ReadFile(filepath.Join(l.root, "ai-platforms", name, "guidance.md"))
		if err != nil {
			return "", err
		}
		text := strings.NewReplacer("{{munin}}", "~/.munin/app/munin", "{{settings}}", "~/.munin/app/skills/munin-settings/SKILL.md").Replace(string(own))
		a, p := memory.EstimateTokens(string(shared)), memory.EstimateTokens(text)
		fmt.Fprintf(&b, "| %s | %d | %d | %d |\n", name, a, p, a+p)
	}
	return b.String(), nil
}

// total 加總一種方案的所有任務。
func total(results []result, name string) (sum result) {
	for _, r := range results {
		if r.scheme != name {
			continue
		}
		sum.redMissing = append(sum.redMissing, r.redMissing...)
		sum.leaks = append(sum.leaks, r.leaks...)
		sum.missing = append(sum.missing, r.missing...)
		sum.needed, sum.background, sum.initial, sum.hit = sum.needed+r.needed, sum.background+r.background, sum.initial+r.initial, sum.hit+r.hit
		sum.tokens, sum.irrelevant, sum.duplicate = sum.tokens+r.tokens, sum.irrelevant+r.irrelevant, sum.duplicate+r.duplicate
		sum.resent += r.resent
		sum.labels, sum.typed, sum.repeats, sum.calls, sum.characters = sum.labels+r.labels, sum.typed+r.typed, sum.repeats+r.repeats, sum.calls+r.calls, sum.characters+r.characters
		sum.elapsed += r.elapsed
	}
	return sum
}

func percent(part, whole int) string {
	if whole == 0 {
		return "—"
	}
	return fmt.Sprintf("%d%%", (part*100+whole/2)/whole)
}

// render 產生可重現的部分，相同程式與案例的內容固定，可直接以 git diff 比較調整前後。
func render(fixedInput string, all [][]result) string {
	var b strings.Builder
	b.WriteString("# 記憶讀取額度實驗結果\n\n由 `go run ./tests/memory-budget` 產生，請勿手動修改。全部為合成資料，沒有呼叫模型。欄位定義與結論見 `docs/memory-budget.md`。\n\n")
	b.WriteString("- 估算：Tokens 以 `memory.EstimateTokens` 計算，無關與重複的占比也以它為準。\n- 實測：命令數、字數與延遲。\n- 不注入沒有讀取任何記憶，紅燈漏載是預期的基準。\n\n")
	b.WriteString("## 固定輸入（估算）\n\n已接入的帳號在每個對話都會載入指引，各方案相同，不計入下列各表。\n\n" + fixedInput + "\n")
	b.WriteString("## 彙總\n\n每列為 5 個任務的合計。\n")
	for size, results := range all {
		fmt.Fprintf(&b, "\n### %s\n\n| 方案 | 紅燈漏載 | 隔離外洩 | 初載命中 | 最終命中 | 無關占比 | 說明占比 | 重複 Tokens | 背景重送（筆） | 輸入 Tokens | 命令 Tokens | 兩者合計 | 命令數 | 字數 |\n|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|\n", sizeNames[size])
		for _, s := range schemes() {
			r := total(results, s.name)
			fmt.Fprintf(&b, "| %s | %d | %d | %d/%d | %d/%d | %s | %s | %d | %d | %d | %d | %d | %d | %d |\n", s.name, len(r.redMissing), len(r.leaks), r.initial, r.background, r.hit, r.needed,
				percent(r.irrelevant, r.tokens), percent(r.labels, r.tokens), r.duplicate, r.resent, r.tokens, r.typed, r.tokens+r.typed, r.calls, r.characters)
		}
	}
	b.WriteString("\n## 逐案\n")
	for size, results := range all {
		for i, t := range tasks {
			fmt.Fprintf(&b, "\n### %s：%s\n\n| 方案 | 紅燈漏載 | 隔離外洩 | 初載命中 | 最終命中 | 漏讀 | 無關占比 | 重複（筆／Tokens） | 輸入 Tokens | 命令 Tokens | 命令數 |\n|---|---:|---:|---:|---:|---|---:|---:|---:|---:|---:|\n", sizeNames[size], t.name)
			for _, r := range results[i*len(schemes()) : (i+1)*len(schemes())] {
				fmt.Fprintf(&b, "| %s | %d | %d | %d/%d | %d/%d | %s | %s | %d／%d | %d | %d | %d |\n", r.scheme, len(r.redMissing), len(r.leaks), r.initial, r.background, r.hit, r.needed,
					cmp.Or(strings.Join(r.missing, "、"), "無"), percent(r.irrelevant, r.tokens), r.repeats, r.duplicate, r.tokens, r.typed, r.calls)
			}
		}
	}
	b.WriteString("\n")
	return b.String()
}
