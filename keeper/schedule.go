// Package keeper 判斷維護工作是否到期，並交給對應模組執行。
// 設定、狀態檔與排程行為見 docs/keeper.md。
package keeper

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"time"
)

type task struct {
	name, group string
	memory      bool // 需要已啟用的 Memory
	shared      bool // 只由指定的管理電腦執行
	remote      bool // 需要已設定的 Git 遠端
}

// tasks 依核准需求 K1 的維護工作表。
var tasks = []task{
	{name: "git-sync", group: "sync", remote: true},
	{name: "native-memory-import", group: "import", memory: true},
	{name: "history-index", group: "import", memory: true},
	{name: "progress-summary", group: "import", memory: true},
	{name: "memory-dedupe", group: "tidy", memory: true, shared: true},
	{name: "memory-conflicts", group: "tidy", memory: true, shared: true},
	{name: "tool-inventory", group: "tidy"},
	{name: "orca-config-check", group: "tidy"},
	{name: "lesson-review", group: "tidy", memory: true, shared: true},
	{name: "memory-expiry", group: "tidy", memory: true, shared: true},
	{name: "skills-update-check", group: "tidy"},
}

var frequencies = map[string]map[string]string{
	"low":      {"sync": "1d", "import": "1mo", "tidy": "3mo"},
	"balanced": {"sync": "12h", "import": "1w", "tidy": "1mo"},
	"active":   {"sync": "6h", "import": "1d", "tidy": "1w"},
}

// Tasks 回傳所有維護工作的名稱。
func Tasks() []string {
	names := make([]string, len(tasks))
	for i, t := range tasks {
		names[i] = t.name
	}
	return names
}

func knownTask(name string) bool { return slices.Contains(Tasks(), name) }

var intervalPattern = regexp.MustCompile(`^([1-9][0-9]{0,3})(h|d|w|mo)$`)

// after 回傳 t 之後一個間隔的時間。間隔為正整數加 h、d、w 或 mo。
func after(t time.Time, interval string) (time.Time, error) {
	m := intervalPattern.FindStringSubmatch(interval)
	if m == nil {
		return t, fmt.Errorf("間隔 %q 無效，請用正整數加 h、d、w 或 mo，例如 12h、10d、2w、1mo", interval)
	}
	n, _ := strconv.Atoi(m[1])
	switch m[2] {
	case "h":
		return t.Add(time.Duration(n) * time.Hour), nil
	case "d":
		return t.AddDate(0, 0, n), nil
	case "w":
		return t.AddDate(0, 0, 7*n), nil
	}
	next := t.AddDate(0, n, 0)
	if next.Day() != t.Day() { // 目標月份沒有這一天，取該月最後一天
		next = next.AddDate(0, 0, -next.Day())
	}
	return next, nil
}
