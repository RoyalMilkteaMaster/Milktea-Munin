package main

import (
	"slices"
	"strings"
	"testing"

	"milktea-munin/tests/hosttrap"
)

func TestMain(m *testing.M) { hosttrap.Run(m) }

// 略過不算失敗，子案例全部略過的測試不算通過，沒有執行測試的套件不算通過，沒有跑完或漏掉的測試算失敗。
func TestListsKeepOutcomesApart(t *testing.T) {
	r := newResults()
	for _, batch := range []string{
		`{"Action":"start","Package":"a"}
{"Action":"run","Package":"a","Test":"TestGood"}
{"Action":"run","Package":"a","Test":"TestGood/sub"}
{"Action":"output","Package":"a","Test":"TestGood/sub","Output":"    a_test.go:9: 沒有具名管道\n"}
{"Action":"output","Package":"a","Test":"TestGood/sub","Output":"--- SKIP: TestGood/sub (0.00s)\n"}
{"Action":"skip","Package":"a","Test":"TestGood/sub"}
{"Action":"pass","Package":"a","Test":"TestGood/other"}
{"Action":"pass","Package":"a","Test":"TestGood"}
{"Action":"run","Package":"a","Test":"TestBad"}
{"Action":"output","Package":"a","Test":"TestBad","Output":"結果不同\n"}
{"Action":"fail","Package":"a","Test":"TestBad"}
{"Action":"run","Package":"a","Test":"TestCut"}
{"Action":"fail","Package":"a"}`,
		`{"Action":"skip","Package":"none"}
{"Action":"skip","Package":"a/none"}
{"Action":"output","Package":"main-only","Output":"略過：以 Linux 模擬\n"}
{"Action":"pass","Package":"main-only"}
{"Action":"run","Package":"all-skipped","Test":"TestS"}
{"Action":"skip","Package":"all-skipped","Test":"TestS"}
{"Action":"run","Package":"all-skipped","Test":"TestP"}
{"Action":"run","Package":"all-skipped","Test":"TestP/a/b.pipe"}
{"Action":"skip","Package":"all-skipped","Test":"TestP/a/b.pipe"}
{"Action":"run","Package":"all-skipped","Test":"TestP/c"}
{"Action":"run","Package":"all-skipped","Test":"TestP/c/d"}
{"Action":"skip","Package":"all-skipped","Test":"TestP/c/d"}
{"Action":"pass","Package":"all-skipped","Test":"TestP/c"}
{"Action":"pass","Package":"all-skipped","Test":"TestP"}
{"Action":"pass","Package":"all-skipped"}
{"Action":"fail","Package":"trap"}`,
		"go: 不是 JSON 的訊息\n" + `{"Action":"pass","Package":"a"}`, // 同一套件的另一批通過，不蓋過失敗
	} {
		r.read([]byte(batch))
	}
	l := r.lists([]string{"a", "all-skipped", "excluded", "main-only", "none", "trap"}, []string{"a TestGood", "a TestMissing"})
	for name, c := range map[string]struct{ got, want []string }{
		"通過":   {l.passed, []string{"a TestGood", "a TestGood/other"}},
		"略過":   {l.skipped, []string{"a TestGood/sub：a_test.go:9: 沒有具名管道", "all-skipped TestP/a/b.pipe", "all-skipped TestP/c/d", "all-skipped TestP/c：子案例全部略過", "all-skipped TestP：子案例全部略過", "all-skipped TestS"}},
		"沒有執行": {l.notRun, []string{"all-skipped", "excluded", "main-only", "none", "trap"}},
		"失敗":   {l.failed, []string{"a", "a TestBad", "a TestCut：沒有跑完", "a TestMissing：沒有執行", "trap"}},
	} {
		if !slices.Equal(c.got, c.want) {
			t.Errorf("%s：得到 %q，預期 %q", name, c.got, c.want)
		}
	}
	if out := r.output["a TestBad"]; !strings.Contains(out, "結果不同") {
		t.Errorf("失敗的輸出為 %q", out)
	}
}
