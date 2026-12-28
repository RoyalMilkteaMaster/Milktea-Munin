package memory

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// 切段只有一處，就是 entry.go 的 splitSections：工作檔、Git 各位置與歷史中的版本得到的段落因此相同。
// 套件內其他程式不得出現含「##」的字串，不得使用切段的狀態 nextFence 與 commentAfter；
// isHeading 只能用在下列已知的位置，它們判斷的是已經切好的一段的第一行。
func TestSectionsAreSplitInOnePlace(t *testing.T) {
	known := map[string]int{"sync_merge.go": 2, "write.go": 1}
	if found := secondSplitters(t, ".", known); len(found) > 0 {
		t.Errorf("entry.go 以外另有切段的程式：\n%s", strings.Join(found, "\n"))
	}
	// 注入：加回各一種自行切段的寫法，守門必須逐一指出。
	dir := t.TempDir()
	for name, code := range map[string]string{
		"literal.go": "package memory\n\nimport \"strings\"\n\nfunc a(text string) []string { return strings.Split(text, \"\\n## \") }\n",
		"fence.go":   "package memory\n\nfunc b(line string) string { return nextFence(\"\", line) }\n",
		"heading.go": "package memory\n\nfunc c(line string) bool { return isHeading(line) }\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(code), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if found := secondSplitters(t, dir, known); len(found) != 3 {
		t.Errorf("注入三種自行切段的寫法，守門指出 %d 種：\n%s", len(found), strings.Join(found, "\n"))
	}
}

func secondSplitters(t *testing.T, dir string, known map[string]int) (found []string) {
	t.Helper()
	names, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil || len(names) == 0 {
		t.Fatalf("讀不到原始碼：%v", err)
	}
	headings := map[string]int{}
	for _, name := range names {
		base := filepath.Base(name)
		if base == "entry.go" || strings.HasSuffix(base, "_test.go") {
			continue
		}
		files := token.NewFileSet()
		file, err := parser.ParseFile(files, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(node ast.Node) bool {
			switch node := node.(type) {
			case *ast.BasicLit:
				if text, err := strconv.Unquote(node.Value); node.Kind == token.STRING && err == nil && strings.Contains(text, "##") {
					found = append(found, fmt.Sprintf("%s：字串 %s", files.Position(node.Pos()), node.Value))
				}
			case *ast.Ident:
				switch node.Name {
				case "nextFence", "commentAfter":
					found = append(found, fmt.Sprintf("%s：使用 %s", files.Position(node.Pos()), node.Name))
				case "isHeading":
					headings[base]++
				}
			}
			return true
		})
	}
	if !maps.Equal(headings, known) {
		found = append(found, fmt.Sprintf("isHeading 的使用位置 %v 與已知的 %v 不同", headings, known))
	}
	return found
}

// 限制的傳遞不需要 Git，也能用於本機的讀取與保存。
func TestOriginsNeedNoRepository(t *testing.T) {
	access := &Access{settings: AccessSettings{Limits: map[string]Level{"project:p-00000000000000aa": Isolated, "ai:codex": ReadOnly}}}
	entries := []Entry{
		{ID: "m-a", Scope: []string{"project:p-00000000000000aa"}, raw: "topics/a.md"},
		{ID: "m-b", Scope: []string{"global"}, Sources: []string{"memory:m-a", "memory:m-c"}, raw: "topics/b.md"},
		{ID: "m-c", Scope: []string{"global"}, Sources: []string{"file:topics/./b.md#一/../二"}, raw: "topics/c.md"}, // 與 m-b 互相引用
		{ID: "m-d", Scope: []string{"global"}, Sources: []string{"codex:s-1"}, raw: "topics/d.md"},
		{ID: "m-e", Scope: []string{"global"}, Sources: []string{"memory:m-d"}, raw: "topics/e.md"},
		{ID: "m-f", Scope: []string{"global"}, Sources: []string{"memory:m-aa", "file:old-topics/a.md"}, raw: "topics/f.md"}, // 只是名稱相近
	}
	for op, want := range map[Operation]map[string]limit{
		Read:  {"m-a": forbidden, "m-b": forbidden, "m-c": forbidden},
		Write: {"m-a": forbidden, "m-b": forbidden, "m-c": forbidden, "m-d": forbidden, "m-e": forbidden},
	} {
		var seen []origin
		for _, e := range entries {
			seen = append(seen, origin{path: e.raw, id: e.ID, sources: e.Sources, owners: access.owners(op, e)})
		}
		found := traceOrigins(seen)
		for i, e := range entries {
			if got := max(seen[i].own(), found.of(e.Sources)); got != want[e.ID] {
				t.Errorf("操作 %v 的 %s：%v，應為 %v", op, e.ID, got, want[e.ID])
			}
		}
	}
}
