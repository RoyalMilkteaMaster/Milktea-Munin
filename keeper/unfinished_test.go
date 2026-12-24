package keeper

import (
	"context"
	"errors"
	"testing"
)

// 未完成的安全核對與待決事項分開計算。沒有增量時也能更新數量，數量不變就不再通知。
func TestUnfinishedChecksAreCountedSeparately(t *testing.T) {
	c := newComputer(t)
	c.apply(Settings{Enabled: true, Tasks: []string{"tool-inventory"}})
	task := "tool-inventory"
	job, counts := c.Jobs[task], &Unchanged{}
	report := false
	c.Jobs[task] = Job{Run: job.Run, Check: func(ctx context.Context) (bool, error) {
		if changed, err := job.Check(ctx); err != nil || changed || !report {
			return changed, err
		}
		return false, counts
	}}
	want := func(step, result string, decisions, unfinished, notices int) {
		t.Helper()
		c.now, c.notices = c.now.AddDate(0, 1, 0), nil
		if _, checked := c.wake(); len(checked) != 1 {
			t.Fatalf("%s：工作沒有到期", step)
		}
		if got := c.task(task); got.Result != result || got.Decisions != decisions || got.Unfinished != unfinished || got.Error != "" || len(c.notices) != notices {
			t.Errorf("%s：%+v，通知 %d 次", step, got.TaskState, len(c.notices))
		}
	}
	c.changed[task], c.outcome = true, Outcome{Unfinished: 2}
	want("只有未完成的核對", Pending, 0, 2, 1)
	if len(c.notices) == 1 && (c.notices[0].Unfinished != 2 || c.notices[0].Decisions != 0) {
		t.Errorf("通知應分開列出：%+v", c.notices)
	}
	c.changed[task] = false
	want("沒有回報數量時沿用", Pending, 0, 2, 0)
	report, counts.Unfinished = true, 2
	want("數量相同", Pending, 0, 2, 0)
	counts.Decisions, counts.Unfinished = 1, 1
	want("數量改變", Pending, 1, 1, 1)
	c.fail = errors.New("合成的失敗")
	c.now = c.now.AddDate(0, 1, 0)
	c.Run(context.Background(), "orca")
	if got := c.task(task); got.Result != Failed || got.Decisions != 1 || got.Unfinished != 1 {
		t.Errorf("失敗時保留先前的數量：%+v", got.TaskState)
	}
	c.fail, *counts = nil, Unchanged{}
	want("全部結束", Idle, 0, 0, 0)

	// 使用者自行處理後更新。沒有任何事項時不變更，AI 只回報待決數量。
	must(t, c.Settle(task, 3, 3))
	if got := c.task(task); got.waiting() {
		t.Errorf("先前沒有事項時不應變更：%+v", got.TaskState)
	}
	c.changed[task], c.outcome = true, Outcome{Decisions: 2, Unfinished: 1}
	want("兩種都有", Pending, 2, 1, 1)
	must(t, c.Finish(task, 0))
	if got := c.task(task); got.Result != Pending || got.Decisions != 0 || got.Unfinished != 1 {
		t.Errorf("處理待決事項不應結束安全核對：%+v", got.TaskState)
	}
	must(t, c.Settle(task, 0, 0))
	if got := c.task(task); got.Result != Done || got.waiting() {
		t.Errorf("應全部結束：%+v", got.TaskState)
	}
	if c.Settle(task, 0, -1) == nil || c.Settle("unknown", 0, 0) == nil {
		t.Error("應拒絕無效的數量與名稱")
	}
}
