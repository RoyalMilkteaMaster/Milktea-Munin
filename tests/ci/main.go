// Command ci 執行全套檢查，並列出通過、略過、沒有執行測試的套件與失敗。只需要 Go 與 Git，用法見 docs/release-update.md。
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	module = "milktea-munin/"
	cli    = module + "cmd/munin"
)

// large 是大型的列舉、生成與變異測試，各自單獨一批。
var large = []string{"TestLifecycleKeepsItsPromises", "TestLifecycleKeepsItsPromisesForEveryPair", "TestMutatedRecoveryRecordsAreRefusedOrMeanTheSame"}

// slowOnWindows 是在 Windows 耗時過長的測試，依 Linux 的時間由長到短。整份會超過一次推送合理的時間與額度，因此平常不執行，
// 並列入沒有執行的清單，另以 -slow 分成 slowParts 份執行。
var slowOnWindows = []string{
	"TestExternalEditsAreNeverLost",
	"TestPossibleProjectsKeepTheirLimits",
	"TestMutatedRecoveryRecordsAreRefusedOrMeanTheSame",
	"TestLinksDoNotDependOnPlace",
	"TestLifecycleKeepsItsPromisesForEveryPair",
	"TestEveryCommandGuardsMaskedOverviews",
	"TestOnlyOutsideChangesKeepTheSyncResult",
	"TestGuardDigestsDoNotDependOnPlace",
	"TestOperationsLeaveOtherQuarantinedContentAlone",
	"TestImportNeverTellsWhatReadingWithholds",
	"TestNoFailureNamesIsolatedProjects",
	"TestDeclaredContextNeverWidensDetectedContext",
	"TestOriginLimitsDoNotDependOnPlace",
	"TestLimitsFollowEverySource",
	"TestMaskedTailNeverChangesAnything",
	"TestEveryWaitFollowsTheLatestState",
	"TestWrittenLinksReachTheSamePlace",
	"TestLinkHistoryFollowsEachCommit",
	"TestNothingEndsAGuard",
	"TestBrokenCommentsStopBeforeGuardsAreLost",
	"TestMaskingNeverWeakensProjectOperations",
	"TestCopiesOfGuardedVersionsElsewhereStayHere",
	"TestNamesFollowTheAuthorizationLoadedLast",
	"TestBrokenCommentsStopBeforeLimitsAreLost",
	"TestBackgroundIsBoundedAndComplete",
	"TestBrokenCommentsStopBeforeIdentifiersDouble",
	"TestBrokenCommentsStopBeforeMovesAreSplit",
	"TestOnlyAppendedProgressLeavesTheUsersDailySummary",
	"TestRestrictedLibraryNamesNothingAndSaysHowToFind",
	"TestForgottenContentCanAlwaysComeBack",
	"TestJudgementHoldsForEveryCombination",
	"TestCopiesOfGuardedVersionsInHistoryStayHere",
	"TestUnrecognizedScopeIsJudgedOnItsOwn",
	"TestLinksUnderPrivateStopTheSync",
}

const slowParts = 3

func main() {
	out := flag.String("out", "", "保存清單與完整紀錄的`目錄`，須在原始碼目錄以外，省略時使用新的暫存目錄")
	slow := flag.Int("slow", 0, fmt.Sprintf("只執行在 Windows 耗時過長的測試的第幾`份`，1 到 %d", slowParts))
	flag.Parse()
	if err := run(*out, *slow); err != nil {
		fmt.Fprintln(os.Stderr, "未通過：", err)
		os.Exit(1)
	}
}

func run(out string, slow int) (err error) {
	if slow < 0 || slow > slowParts {
		return fmt.Errorf("-slow 須為 1 到 %d", slowParts)
	}
	if out == "" {
		out, err = os.MkdirTemp("", "munin-ci-")
	} else {
		err = os.MkdirAll(out, 0o700)
	}
	if err != nil {
		return err
	}
	// 模組須先以 go mod download 取得，之後不下載任何東西。
	for name, value := range map[string]string{"GOPROXY": "off", "GOTOOLCHAIN": "local"} {
		if err := os.Setenv(name, value); err != nil {
			return err
		}
	}

	if runtime.GOOS == "windows" { // 每個命令較慢，生成測試使用較少的種子
		for _, name := range []string{"MUNIN_LIFE_SEEDS", "MUNIN_PROPERTY_SEEDS"} {
			if os.Getenv(name) == "" {
				os.Setenv(name, "3")
			}
		}
	}

	r := newResults()
	if slow > 0 {
		var names, want []string
		for i := slow - 1; i < len(slowOnWindows); i += slowParts {
			names = append(names, slowOnWindows[i])
			want = append(want, cli+" "+slowOnWindows[i])
		}
		return r.report(out, r.each(out, names, "-timeout=300m"), nil, want, nil)
	}

	if text, err := output("gofmt", "-l", "."); err != nil || text != "" {
		return fmt.Errorf("gofmt -l .：%v\n%s", err, text)
	}
	for _, args := range [][]string{{"vet", "./..."}, {"build", "./..."}, {"run", "./cmd/munin", "release-check-source", "."}} {
		fmt.Println("go", strings.Join(args, " "))
		cmd := exec.Command("go", args...)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("go %s：%w", strings.Join(args, " "), err)
		}
	}

	// go list 會漏掉在這個平台沒有任何檔案的套件，因此取三個平台的聯集。
	packages := map[string]bool{}
	for _, goos := range []string{"linux", "windows", "darwin"} {
		cmd := exec.Command("go", "list", "./...")
		cmd.Env, cmd.Stderr = append(os.Environ(), "GOOS="+goos), os.Stderr
		text, err := cmd.Output()
		if err != nil {
			return fmt.Errorf("go list（%s）：%w", goos, err)
		}
		for _, name := range strings.Fields(string(text)) {
			packages[name] = true
		}
	}
	here, err := output("go", "list", "./...")
	if err != nil {
		return err
	}
	others := slices.DeleteFunc(strings.Fields(here), func(name string) bool { return name == cli })
	listed, err := output("go", "test", "-list", "^(Test|Example|Fuzz)", cli)
	if err != nil {
		return fmt.Errorf("無法列出 %s 的測試：%w\n%s", cli, err, listed)
	}

	var want []string            // 必須有結果的測試
	batches := make([]string, 8) // 其餘測試平均分配
	var single, left []string
	for name := range strings.Lines(listed) {
		name = strings.TrimSpace(name)
		switch {
		case strings.HasPrefix(name, "ok "):
			continue
		case runtime.GOOS == "windows" && slices.Contains(slowOnWindows, name):
			left = append(left, cli+" "+name+"：在 Windows 耗時過長，另以 -slow 執行")
			continue
		case slices.Contains(large, name):
			single = append(single, name)
		default:
			batches[len(want)%8] += "|" + name
		}
		want = append(want, cli+" "+name)
	}

	broken := r.batch(out, "others", others...)
	broken = r.each(out, append(batches, single...)) || broken
	return r.report(out, broken, slices.Sorted(maps.Keys(packages)), want, left)
}

// each 把 names 的每一項各自作為一批執行，一項可以是以 | 分隔的多個測試。依序開始，因此最長的放在前面。
func (r *results) each(out string, names []string, flags ...string) (broken bool) {
	var wait sync.WaitGroup
	var lock sync.Mutex
	slots := make(chan struct{}, min(4, runtime.NumCPU())) // 同時執行更多批會因互相爭用而逾時
	for i, name := range names {
		slots <- struct{}{}
		wait.Go(func() {
			defer func() { <-slots }()
			failed := r.batch(out, fmt.Sprintf("munin-%d", i+1), slices.Concat(flags, []string{"-run", "^(" + strings.TrimPrefix(name, "|") + ")$", cli})...)
			lock.Lock()
			defer lock.Unlock()
			broken = broken || failed
		})
	}
	wait.Wait()
	return broken
}

// report 印出並保存各份清單，left 是另外列出的沒有執行的測試。有失敗時回傳錯誤。
func (r *results) report(out string, broken bool, packages, want, left []string) error {
	l := r.lists(packages, want)
	l.notRun = append(l.notRun, left...)
	for _, key := range slices.Sorted(maps.Keys(r.action)) {
		if action := r.action[key]; action == "fail" || action == "run" {
			fmt.Printf("\n===== 失敗的輸出：%s\n%s", key, r.output[key])
		}
	}
	for _, list := range []struct {
		file, title string
		names       []string
	}{{"passed.txt", "通過的測試", l.passed}, {"skipped.txt", "略過的測試", l.skipped}, {"not-run.txt", "沒有執行任何測試的套件，以及沒有執行的測試", l.notRun}, {"failed.txt", "失敗", l.failed}} {
		text := strings.Join(append(list.names, ""), "\n")
		fmt.Printf("\n===== %s：%d\n%s", list.title, len(list.names), text)
		if err := os.WriteFile(filepath.Join(out, list.file), []byte(text), 0o600); err != nil {
			return err
		}
	}
	fmt.Printf("\n%s/%s，清單與完整紀錄：%s\n", runtime.GOOS, runtime.GOARCH, out)
	if broken || len(l.failed) > 0 {
		return fmt.Errorf("%d 項失敗", len(l.failed))
	}
	return nil
}

func output(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	cmd.Stderr = os.Stderr
	text, err := cmd.Output()
	return string(text), err
}

// results 彙整各批 go test -json 的事件。鍵是「套件」或「套件 測試」。
type results struct {
	lock   sync.Mutex
	action map[string]string // run、pass、fail 或 skip
	output map[string]string
}

func newResults() *results { return &results{action: map[string]string{}, output: map[string]string{}} }

// batch 執行一批測試，紀錄同時寫入檔案，中途被停止時仍查得到進度。
func (r *results) batch(out, name string, args ...string) (failed bool) {
	start, path := time.Now(), filepath.Join(out, name+".json")
	file, err := os.Create(path)
	if err == nil {
		cmd := exec.Command("go", append([]string{"test", "-json", "-count=1", "-timeout=90m"}, args...)...)
		cmd.Stdout, cmd.Stderr = file, os.Stderr
		err = cmd.Run()
		file.Close()
	}
	data, readErr := os.ReadFile(path)
	r.read(data)
	err = errors.Join(err, readErr)
	fmt.Printf("%s：%s，錯誤 %v\n", name, time.Since(start).Round(time.Second), err)
	return err != nil
}

func (r *results) read(data []byte) {
	r.lock.Lock()
	defer r.lock.Unlock()
	for line := range bytes.Lines(data) {
		var e struct{ Action, Package, ImportPath, Test, Output string }
		if json.Unmarshal(line, &e) != nil {
			fmt.Printf("%s", line)
			continue
		}
		key := strings.TrimSpace(e.Package + " " + e.Test)
		switch e.Action {
		case "output":
			r.output[key] += e.Output
		case "build-output":
			fmt.Print(e.Output)
		case "run", "pass", "fail", "skip":
			if r.action[key] != "fail" { // 套件分批執行，任一批失敗即失敗
				r.action[key] = e.Action
			}
		}
	}
}

// skipParents 把子案例全部略過的測試改列為略過，go test 會回報它們通過。
func (r *results) skipParents() {
	skipped := map[string]bool{}                                              // 有子案例的測試，值表示子案例是否全部略過
	for _, key := range slices.Backward(slices.Sorted(maps.Keys(r.action))) { // 子案例排在上層之後，因此先處理
		if skipped[key] && r.action[key] == "pass" {
			r.action[key], r.output[key] = "skip", "子案例全部略過"
		}
		test := strings.Index(key, " ")
		if test < 0 { // 套件，不是測試
			continue
		}
		for i := strings.LastIndex(key, "/"); i > test; i = strings.LastIndex(key[:i], "/") { // 子案例的名稱本身可能含有斜線
			if parent := key[:i]; r.action[parent] != "" {
				all, seen := skipped[parent]
				skipped[parent] = (all || !seen) && r.action[key] == "skip"
				break
			}
		}
	}
}

type lists struct{ passed, skipped, notRun, failed []string }

// lists 依套件的完整清單與必須有結果的測試分類。略過附上原因。
func (r *results) lists(packages, want []string) (l lists) {
	r.skipParents()
	ran := map[string]bool{}
	for key, action := range r.action {
		name, test, _ := strings.Cut(key, " ")
		if test != "" && action != "skip" {
			ran[name] = true
		}
		switch {
		case action == "fail":
			l.failed = append(l.failed, key)
		case action == "run":
			l.failed = append(l.failed, key+"：沒有跑完")
		case test != "" && action == "pass":
			l.passed = append(l.passed, key)
		case test != "" && action == "skip":
			for line := range strings.Lines(r.output[key]) {
				if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "=== ") && !strings.HasPrefix(line, "--- ") {
					key += "：" + line
				}
			}
			l.skipped = append(l.skipped, key)
		}
	}
	for _, key := range want {
		if r.action[key] == "" {
			l.failed = append(l.failed, key+"：沒有執行")
		}
	}
	l.notRun = slices.DeleteFunc(slices.Clone(packages), func(name string) bool { return ran[name] })
	for _, names := range [][]string{l.passed, l.skipped, l.notRun, l.failed} {
		slices.Sort(names)
	}
	return l
}
