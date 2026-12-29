package main

import (
	"path/filepath"
	"testing"

	"milktea-munin/memory"
)

// 匯入紀錄在第一次核對之後才壞掉。命令取得本機設定的鎖後重新載入條目，這時的第二次核對要停止本機寫入，不能沿用先前的結果。
func TestLocalWritesStopWhenTheRecordBreaksMidway(t *testing.T) {
	for _, operation := range []string{"封存", "遺忘", "復原", "確認徹底刪除"} {
		t.Run(operation, func(t *testing.T) {
			h := newHereOnly(t, "read-only", false, true)
			h.relax()
			args := append([]string{"memory-forget"}, h.decision...)
			switch operation {
			case "封存":
				args[0] = "memory-archive"
			case "復原":
				h.ok(exitOK, args...)
				args = []string{"memory-restore", "--id", h.decision[1]}
			case "確認徹底刪除":
				code := field(t, h.ok(exitNeedsConfirm, "memory-purge", "--id", h.decision[1]), "範圍代碼：")
				args = []string{"memory-purge", "--id", h.decision[1], "--confirm", code}
			}
			h.changing = filepath.Join(".munin", "import-record.json")
			old, done := memory.AfterListing, false
			defer func() { memory.AfterListing = old }()
			memory.AfterListing = func(string) {
				if done || !libraryLocked(h.home) {
					return
				}
				if unlock, err := memory.TryLock(h.config + ".lock"); err == nil { // 第一次載入，還沒有取得本機設定的鎖
					unlock()
					return
				}
				done = true
				write(t, h.record, "{")
			}
			h.stopped([]string{h.decision[1], "合成決定"}, args...)
			if !done {
				t.Fatal("沒有經過預期的時點")
			}
		})
	}
}
