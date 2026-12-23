package memory_test

import (
	"testing"

	"milktea-munin/memory"
)

// 預期值依 docs/memory-reading.md 的計算方式人工算出。
func TestEstimateTokens(t *testing.T) {
	for text, want := range map[string]int{
		"":              0,
		"繁體中文。":         5,
		"abcd":          1,
		"abcde fg":      3,
		"2026":          2,
		"- 用 Go 1.27\n": 7, // - 用 Go 1 . 27 換行
	} {
		if got := memory.EstimateTokens(text); got != want {
			t.Errorf("%q 估算 %d，預期 %d", text, got, want)
		}
	}
}
