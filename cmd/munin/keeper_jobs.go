package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"

	"milktea-munin/environment"
	"milktea-munin/keeper"
	"milktea-munin/memory"
	"milktea-munin/release"
)

const (
	toolJob   = "tool-inventory"
	orcaJob   = "orca-config-check"
	updateJob = "skills-update-check"
)

// tidyJobs 是依記憶庫內容整理的工作。progress-summary 由各設備處理自己的對話，其餘只由管理電腦執行。
var tidyJobs = []string{memory.TidyProgress, memory.TidyDuplicates, memory.TidyConflicts, memory.TidyLessons, memory.TidyExpired}

func init() {
	for _, name := range tidyJobs {
		keeperJobs[name] = tidyJob(name)
	}
	for _, name := range []string{toolJob, orcaJob} {
		keeperJobs[name] = inventoryJob(name)
	}
	keeperJobs[updateJob] = keeper.Job{Check: checkVersion, Blocked: versionBlocked, Run: func(context.Context) (keeper.Outcome, error) {
		decisions, items, err := updateAsSet()
		return keeper.Outcome{Decisions: decisions, Items: items}, err
	}}
}

// wakeContext 是排程喚醒時的情境：沒有對話、帳號或專案，內容逐筆以範圍核對，環境限制仍然適用。
func wakeContext() memory.Context {
	return memory.Context{AI: memory.None, Account: memory.None, Project: memory.None, Environment: environment.Current(), Ephemeral: "0"}
}

// lastTask 取得一項工作上次的結果。
func lastTask(name string) (keeper.TaskState, error) {
	k, err := newKeeper("")
	if err != nil {
		return keeper.TaskState{}, err
	}
	return k.Task(name)
}

func hasNew(items, known []string) bool {
	return slices.ContainsFunc(items, func(id string) bool { return !slices.Contains(known, id) })
}

// judgedAtOnce 是一次交給 AI 判斷的項目上限。其餘維持待判斷，隔天再請求，避免輸出過長而被 AI 平台截斷。
const judgedAtOnce = 20

// tidyPlan 依先前的決定分開目前的項目。
type tidyPlan struct {
	waiting []memory.TidyItem // 待使用者決定
	judge   []memory.TidyItem // 已交給 AI 的這一批
	later   []memory.TidyItem // 還沒有交給 AI，包含喚醒之後才出現的
}

func planTidy(items []memory.TidyItem, last keeper.TaskState) (p tidyPlan) {
	for _, item := range items {
		switch {
		case slices.Contains(last.Ignored, item.ID):
		case !item.Judge || slices.Contains(last.Items, item.ID):
			p.waiting = append(p.waiting, item)
		case slices.Contains(last.Judging, item.ID):
			p.judge = append(p.judge, item)
		default:
			p.later = append(p.later, item)
		}
	}
	return p
}

// handedOver 是查詢與結算共用的批次。只有「待 AI 判斷」時這一批才算交付，其他結果（例如喚醒失敗）留待之後的喚醒重試。
func handedOver(items []memory.TidyItem, last keeper.TaskState) tidyPlan {
	p := planTidy(items, last)
	if last.Result != keeper.NeedsAI {
		p.judge, p.later = nil, append(p.judge, p.later...)
	}
	return p
}

// tidyIDs 沒有項目時也不是 nil，表示數量由程式算出。
func tidyIDs(items []memory.TidyItem) []string {
	ids := []string{}
	for _, item := range items {
		ids = append(ids, item.ID)
	}
	return ids
}

// tidyJob 只以程式找出候選。文字相近的新候選才請 AI 判斷，處理方式一律由使用者決定，排程不變更記憶。
func tidyJob(name string) keeper.Job {
	read := func() (p tidyPlan, last keeper.TaskState, err error) {
		_, runtimeRoot, err := localRoots()
		if err != nil {
			return p, last, err
		}
		items, err := memory.Tidy(runtimeRoot, name, wakeContext())
		var restricted *memory.Restricted
		if errors.As(err, &restricted) {
			err = &keeper.Failure{Kind: "auth", Err: err}
		}
		if err == nil {
			last, err = lastTask(name)
		}
		// 上一批還沒有回報完成時沿用，之後回報的才是同一批。
		if p = planTidy(items, last); len(p.judge) == 0 {
			n := min(judgedAtOnce, len(p.later))
			p.judge, p.later = p.later[:n], p.later[n:]
		}
		return p, last, err
	}
	return keeper.Job{
		Blocked: func() string {
			_, runtimeRoot, err := localRoots()
			if err == nil {
				var access *memory.Access
				if access, err = memory.OpenAccess(runtimeRoot, wakeContext()); err == nil {
					err = access.Check(memory.Read, memory.Resource{})
				}
			}
			var restricted *memory.Restricted
			if errors.As(err, &restricted) {
				return "授權不允許這個環境讀取記憶"
			}
			return "" // 其他錯誤由執行時回報
		},
		Check: func(context.Context) (bool, error) {
			p, last, err := read()
			ids := tidyIDs(p.waiting)
			if err != nil || len(p.judge) > 0 || hasNew(ids, last.Items) {
				return err == nil, err
			}
			return false, &keeper.Unchanged{Decisions: len(ids), Items: ids}
		},
		Run: func(context.Context) (keeper.Outcome, error) {
			p, _, err := read()
			return keeper.Outcome{NeedsAI: len(p.judge) > 0, Decisions: len(p.waiting), Items: tidyIDs(p.waiting), Judging: tidyIDs(p.judge)}, err
		},
	}
}

// scanKey 讓一項盤點工作在同一次喚醒中只盤點一次。
type scanKey struct{}

func withScan(ctx context.Context) context.Context {
	part := func(orca bool) func() environment.Inventory {
		return sync.OnceValue(func() environment.Inventory { return scanPart(orca) })
	}
	return context.WithValue(ctx, scanKey{}, map[string]func() environment.Inventory{toolJob: part(false), orcaJob: part(true)})
}

// inventoryJob 比對這台電腦的盤點結果、已確認的需求與上次基準，不安裝、不移除，也不改寫需求。
// 只盤點屬於這項工作的來源。沒有待決而只是版本改變時更新本機基準。分類與取捨由使用者以環境備份決定，永久忽略的項目不再列出。
func inventoryJob(name string) keeper.Job {
	compare := func(ctx context.Context, save bool) (*environment.Report, error) {
		home, runtimeRoot, err := localRoots()
		if err != nil {
			return nil, err
		}
		scan := func() environment.Inventory { return scanPart(name == orcaJob) }
		if shared, ok := ctx.Value(scanKey{}).(map[string]func() environment.Inventory); ok {
			scan = shared[name]
		}
		var found environment.Inventory
		report, err := environment.Backup(environment.Options{
			Location: memory.InitOptions{Home: home, RuntimeRoot: runtimeRoot}, Now: now(), CompareOnly: !save,
			Scan: func() environment.Inventory { found = scan(); return found },
		})
		if errors.Is(err, environment.ErrNoSource) && !slices.ContainsFunc(found.Sources, func(s environment.SourceStatus) bool { return s.Status != environment.Absent }) {
			return &environment.Report{Sources: found.Sources}, nil // 這台電腦沒有任何來源
		}
		return report, err
	}
	return keeper.Job{
		Blocked: func() string {
			_, runtimeRoot, err := localRoots()
			if err != nil {
				return ""
			}
			used, err := environment.ReadSettings(runtimeRoot)
			if k, failed := newKeeper(runtimeRoot); err == nil && failed == nil && used.Mode == "" {
				if settings, err := k.Settings(); err == nil && len(settings.Tasks) == 0 {
					return "尚未使用環境備份，也沒有以 keeper.tasks 指定"
				}
			}
			return ""
		},
		Check: func(ctx context.Context) (bool, error) {
			report, err := compare(ctx, false)
			if err != nil {
				return false, err
			}
			last, err := lastTask(name)
			ids := inventoryItems(report, name, last.Items, false)
			if err != nil || hasNew(ids, last.Items) || report.Stale {
				return err == nil, err
			}
			return false, &keeper.Unchanged{Decisions: len(ids), Items: ids}
		},
		Run: func(ctx context.Context) (keeper.Outcome, error) {
			report, err := compare(ctx, false)
			if err == nil && report.Stale {
				report, err = compare(ctx, true)
			}
			if err != nil {
				return keeper.Outcome{}, err
			}
			last, err := lastTask(name)
			ids := inventoryItems(report, name, last.Items, false)
			return keeper.Outcome{Decisions: len(ids), Items: ids}, err
		},
	}
}

// inventoryItems 是屬於這項工作的待決事項，寫成「雜湊 環境/來源/雜湊…」，不含名稱與內容。
// 版本不計入，尚未決定的工具更新時不會再次提出。
// 這次沒有盤點到的來源無法確認先前的事項是否仍在，沿用 last 中屬於它的部分。settled 表示使用者剛完成備份，不存在的來源不再沿用。
func inventoryItems(report *environment.Report, name string, last []string, settled bool) []string {
	hash := func(parts ...string) string {
		data, _ := json.Marshal(parts) // 只有字串
		return fmt.Sprintf("%x", sha256.Sum256(data))[:16]
	}
	found := map[string][]string{}
	for _, p := range report.Pending {
		if strings.HasPrefix(p.Item.ID, "orca-") != (name == orcaJob) {
			continue
		}
		head := hash(p.Reason, p.Item.ID)
		found[head] = append(found[head], []string{}...)
		for _, item := range p.Items {
			source, _, _ := strings.Cut(item.ID, ":")
			found[head] = append(found[head], item.Environment+"/"+source+"/"+hash(item.Value, item.Source))
		}
	}
	confirmed := func(part string) bool {
		return slices.ContainsFunc(report.Sources, func(s environment.SourceStatus) bool {
			of := s.Environment + "/"
			if s.Source != s.Environment { // 兩者相同表示整個環境無法盤點，例如從 WSL 找不到 Windows
				of += s.Source + "/"
			}
			return strings.HasPrefix(part, of) && (s.Status == environment.Scanned || settled && s.Status == environment.Absent)
		})
	}
	for _, id := range last {
		head, rest, _ := strings.Cut(id, " ")
		for _, part := range strings.Fields(rest) {
			if !confirmed(part) && !slices.Contains(found[head], part) {
				found[head] = append(found[head], part)
			}
		}
	}
	ids := []string{}
	for head, parts := range found {
		slices.Sort(parts)
		ids = append(ids, strings.Join(append([]string{head}, slices.Compact(parts)...), " "))
	}
	slices.Sort(ids)
	return ids
}

// settleInventory 在使用者以環境備份處理後，更新兩項盤點工作的待決事項。
func settleInventory(k *keeper.Keeper, report *environment.Report) error {
	var failed error
	for _, name := range []string{toolJob, orcaJob} {
		last, err := k.Task(name)
		if err == nil {
			ids := inventoryItems(report, name, last.Items, true)
			err = k.Settle(name, len(ids), 0, ids...)
		}
		failed = errors.Join(failed, err)
	}
	return failed
}

func versionBlocked() string {
	_, runtimeRoot, err := localRoots()
	if err != nil {
		return ""
	}
	settings, err := release.ReadSettings(runtimeRoot, updateSource)
	switch {
	case version == "dev":
		return "自行建置的版本，不檢查更新"
	case err == nil && settings.Mode == "manual":
		return "更新方式設為手動"
	}
	return ""
}

// checkVersion 沿用 munin update --auto 的節流與紀錄。允許自動套用時交給 Run，其他模式只檢查，不變更程式。
func checkVersion(context.Context) (bool, error) {
	_, runtimeRoot, err := localRoots()
	if err != nil {
		return false, err
	}
	settings, err := release.ReadSettings(runtimeRoot, updateSource)
	if err != nil || settings.Mode == "auto" {
		return err == nil, err
	}
	decisions, items, err := updateAsSet()
	if err != nil {
		return false, err
	}
	return false, &keeper.Unchanged{Decisions: decisions, Items: items}
}

func updateAsSet() (decisions int, items []string, err error) {
	_, runtimeRoot, err := localRoots()
	if err != nil {
		return 0, nil, err
	}
	state, err := updateMunin(release.UpdateOptions{RuntimeRoot: runtimeRoot, Auto: true})
	if err == nil && state.Result == release.ResultNone { // 一天內已檢查過，沿用當時的結果
		if state, err = release.LoadState(runtimeRoot); err == nil && state.Result == release.ResultCheckFailed {
			err = errors.New("上次無法檢查新版本")
		}
	}
	switch {
	case state.Result == release.ResultCheckFailed || state.Result == release.ResultDownloadFailed:
		err = &keeper.Failure{Kind: "offline", Err: cmp.Or(err, errors.New("無法取得新版本"))}
	case err == nil && state.Result == release.ResultAvailable && state.Current == version:
		return 1, []string{state.Latest}, nil
	}
	return 0, nil, err
}

// printTidy 列出一項整理工作交給 AI 判斷的這一批。待使用者決定的只列數量，detail 為真時才列出內容，AI 因此不會重複收到。
func printTidy(w io.Writer, name string, p tidyPlan, detail bool) {
	list := func(items []memory.TidyItem) {
		for _, item := range items {
			fmt.Fprintf(w, "\n代號 %s：%s\n", item.ID, item.Reason)
			for _, e := range item.Entries {
				if name == memory.TidyExpired || name == memory.TidyProgress { // 只需知道是哪些，不需比較正文
					e.Body = ""
				}
				printEntry(w, "內容", &e, false)
			}
		}
	}
	if len(p.judge) > 0 {
		fmt.Fprintf(w, "\n%s：%s %d 項\n", keeper.ResultText(keeper.NeedsAI), name, len(p.judge))
		list(p.judge)
	}
	if len(p.later) > 0 {
		fmt.Fprintf(w, "\n%s 另有 %d 項由之後的喚醒處理，這次不需判斷\n", name, len(p.later))
	}
	if len(p.waiting) == 0 {
		return
	}
	fmt.Fprintf(w, "\n%s：%s %d 項", keeper.ResultText(keeper.Pending), name, len(p.waiting))
	if !detail {
		fmt.Fprintln(w, "，由使用者執行 munin keeper-status --pending 查看並決定")
		return
	}
	fmt.Fprintln(w)
	list(p.waiting)
	fmt.Fprintf(w, "由使用者決定：%s。處理後執行 munin keeper-done %s，不需處理的加上 --ignore <代號>，之後不再詢問\n", tidyAdvice[name], name)
}

var tidyAdvice = map[string]string{
	memory.TidyDuplicates: "以 munin memory-write 合併到其中一筆，其餘以 munin memory-archive 封存",
	memory.TidyConflicts:  "以 munin memory-write 更正，不再適用的以 munin memory-archive 封存",
	memory.TidyLessons:    "以 munin memory-write 補上或更正，不再適用的以 munin memory-archive 封存",
	memory.TidyExpired:    "以 munin memory-archive 封存不再需要日常讀取的內容，仍有跨專案價值的可保留",
	memory.TidyProgress:   "有需要交接的進度時，在該專案執行 munin project-update --progress",
}
