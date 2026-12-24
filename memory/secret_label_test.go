package memory

import (
	"regexp/syntax"
	"strings"
	"testing"
)

// 標示詞的寫法是有限的，因此逐一展開，核對預檢不會漏掉任何一種。
func TestLabelStemsCoverEveryLabel(t *testing.T) {
	var expand func(re *syntax.Regexp) []string
	expand = func(re *syntax.Regexp) (all []string) {
		switch re.Op {
		case syntax.OpLiteral:
			return []string{string(re.Rune)}
		case syntax.OpCharClass:
			for i := 0; i < len(re.Rune); i += 2 {
				for c := re.Rune[i]; c <= re.Rune[i+1]; c++ {
					all = append(all, string(c))
				}
			}
			return all
		case syntax.OpEmptyMatch, syntax.OpWordBoundary:
			return []string{""}
		case syntax.OpQuest:
			return append(expand(re.Sub[0]), "")
		case syntax.OpCapture:
			return expand(re.Sub[0])
		case syntax.OpAlternate:
			for _, sub := range re.Sub {
				all = append(all, expand(sub)...)
			}
			return all
		case syntax.OpConcat:
			all = []string{""}
			for _, sub := range re.Sub {
				var next []string
				for _, tail := range expand(sub) {
					for _, head := range all {
						next = append(next, head+tail)
					}
				}
				all = next
			}
			return all
		}
		t.Fatalf("沒有處理的語法：%v", re.Op)
		return nil
	}
	re, err := syntax.Parse("(?i)"+secretLabel, syntax.Perl)
	if err != nil {
		t.Fatal(err)
	}
	labels := expand(re)
	if len(labels) < 400 {
		t.Fatalf("只展開 %d 種", len(labels))
	}
	special := 0
	for _, label := range labels {
		// 正規式不分大小寫時，ſ 與 s、K（U+212A）與 k 也相同。語法樹中的文字是大寫，先轉成小寫才替換得到。
		lower := strings.ToLower(label)
		folded := strings.NewReplacer("s", "ſ", "k", "\u212a").Replace(lower)
		if folded != lower {
			special++
		}
		for _, text := range []string{label, strings.ToUpper(label), folded} {
			if !mayHaveLabel(text) {
				t.Errorf("預檢漏掉 %q", text)
			}
		}
	}
	if special < 100 {
		t.Errorf("只有 %d 種寫法含 ſ 或 U+212A", special)
	}
	t.Logf("%d 種寫法，其中 %d 種換成 ſ 或 U+212A", len(labels), special)
}
