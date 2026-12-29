package keeper

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"
)

// 沒有啟用對應功能的工作不檢查，並說明原因。
func TestBlockedJobIsNotChecked(t *testing.T) {
	c := newComputer(t)
	reason := "尚未使用環境備份"
	job := c.Jobs["tool-inventory"]
	job.Blocked = func() string { return reason }
	c.Jobs["tool-inventory"] = job
	c.apply(Settings{Enabled: true, Tasks: []string{"tool-inventory"}})
	_, checked := c.wake()
	wantTasks(t, "沒有啟用", checked, nil)
	status, err := c.Status()
	must(t, err)
	if i := slices.IndexFunc(status.Tasks, func(t TaskStatus) bool { return t.Name == "tool-inventory" }); status.Tasks[i].Blocked != reason {
		t.Errorf("沒有說明原因：%+v", status.Tasks[i])
	}
	reason = ""
	_, checked = c.wake()
	wantTasks(t, "啟用後", checked, []string{"tool-inventory"})
}

// 事項的識別隨結果保存。分批判斷時維持待判斷，全部判斷完才算處理完畢，決定不再詢問的事項不受之後的喚醒影響。
func TestItemsAreJudgedInBatches(t *testing.T) {
	const name = "memory-dedupe"
	c := newComputer(t)
	c.connect(t.TempDir(), false)
	must(t, c.SetManager())
	c.apply(Settings{Enabled: true, Tasks: []string{name}})
	c.changed[name], c.outcome = true, Outcome{NeedsAI: true, Decisions: 1, Items: []string{"a"}}
	c.wake()

	want := func(result string, items, ignored []string) {
		t.Helper()
		got, err := c.Task(name)
		must(t, err)
		if got.Result != result || got.Decisions != len(items) || !slices.Equal(got.Items, items) || !slices.Equal(got.Ignored, ignored) {
			t.Errorf("狀態 %+v，預期 %s %v %v", got, result, items, ignored)
		}
	}
	want(NeedsAI, []string{"a"}, nil)
	must(t, c.FinishItems(name, []string{"a", "b"}, []string{"x"}, true))
	want(NeedsAI, []string{"a", "b"}, []string{"x"})
	must(t, c.FinishItems(name, []string{"a", "b"}, []string{"x", "y"}, false))
	want(Pending, []string{"a", "b"}, []string{"x", "y"})

	job := c.Jobs[name] // 執行期間又決定一項
	job.Check = func(context.Context) (bool, error) {
		must(t, c.FinishItems(name, []string{"b"}, []string{"a"}, false))
		return false, &Unchanged{Decisions: 1, Items: []string{"b"}}
	}
	c.Jobs[name], c.now = job, c.now.AddDate(0, 2, 0)
	c.wake()
	want(Pending, []string{"b"}, []string{"x", "y", "a"})
	must(t, c.Settle(name, 0, 0))
	want(Done, nil, []string{"x", "y", "a"})
	if err := c.FinishItems(name, nil, []string{"z"}, false); err == nil {
		t.Error("沒有待判斷或待決的內容時不應變更")
	}
	log, _ := os.ReadFile(c.RuntimeRoot + "/logs/keeper.jsonl")
	if strings.Contains(string(log), `"a"`) || strings.Contains(string(log), "items") {
		t.Errorf("執行紀錄不應含事項：%s", log)
	}
}
