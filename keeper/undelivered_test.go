package keeper

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"milktea-munin/memory"
)

// 啟動 AI 以前的最後一次授權核對等不到設定的鎖時，這一批沒有交付，下一次喚醒就重試，不等正常間隔，也不說成已請求。
func TestBatchStaysUndeliveredWhenTheLastCheckTimesOut(t *testing.T) {
	const name = "tool-inventory"
	c := newComputer(t)
	c.useAI("")
	c.apply(Settings{Enabled: true, Agent: "claude", Scheduler: "crontab", Tasks: []string{name}})
	unlock := func() {}
	c.Jobs[name] = Job{
		Check: func(context.Context) (bool, error) { return true, nil },
		Run: func(context.Context) (_ Outcome, err error) {
			if len(c.ran) == 0 { // 第一次喚醒：另一個程序在工作執行期間取得設定的鎖
				unlock, err = memory.TryLock(filepath.Join(c.RuntimeRoot, "config.json.lock"))
			}
			c.ran = append(c.ran, name)
			return Outcome{NeedsAI: true, Judging: []string{"a"}}, err
		},
	}
	report, err := c.Run(context.Background(), "crontab")
	unlock()
	if err == nil || len(report.NeedsAI) != 0 || c.aiCallCount() != 0 {
		t.Fatalf("前提不成立，最後的核對應逾時：%+v %v", report, err)
	}
	if task := c.task(name); task.Result != NeedsAI || !task.Undelivered || len(task.Judging) != 1 {
		t.Errorf("這一批應為尚未交付：%+v", task)
	}
	const requested, undelivered = "已請求 AI 但尚未回報完成。持續出現時，請確認 claude 有執行 munin 及寫入本機狀態目錄的權限",
		"最近一次喚醒沒有完成啟動 claude 以前的核對，需要判斷的工作尚未交付，由下次喚醒重新核對"
	shown := func() (due time.Time, gaps []string) {
		status, err := c.Status()
		must(t, err)
		return c.task(name).Due, status.Gaps
	}
	if due, gaps := shown(); !due.IsZero() || !slices.Contains(gaps, undelivered) || slices.Contains(gaps, requested) { // 零值顯示為下次喚醒時
		t.Errorf("尚未交付時應顯示下次喚醒重新核對：%v %q", due, gaps)
	}
	if report, _ := c.wake(); len(report.NeedsAI) != 1 || c.aiCallCount() != 1 { // 時間沒有前進
		t.Errorf("下一次喚醒應交付：%+v", report)
	}
	if report, _ := c.wake(); len(report.NeedsAI) != 0 || c.aiCallCount() != 1 || c.task(name).Undelivered {
		t.Errorf("交付以後應等重試間隔：%+v", report)
	}
	if due, gaps := shown(); !due.Equal(c.now.Truncate(time.Minute).Add(aiRetry)) || slices.Contains(gaps, undelivered) || !slices.Contains(gaps, requested) {
		t.Errorf("交付以後維持正常間隔：%v %q", due, gaps)
	}
}
