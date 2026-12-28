package memory

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"milktea-munin/tests/syncforms"
)

// 輔助守門只查 memory 套件中 entry.go 與測試以外的檔案：含 ## 的字串常值、
// nextFence、commentAfter，以及每個檔案的 isHeading 識別字數量。
// 看不出正規式等價寫法、字串串接、數字位元組、白名單內等量改寫，也不查 entry.go 或 cmd/munin。
// 是否真的得到相同結果，由各位置的解析與同步行為測試核對。
func TestSectionsAreSplitInOnePlace(t *testing.T) {
	known := map[string]int{"sync_merge.go": 2, "write.go": 1}
	if found := secondSplitters(t, ".", known); len(found) > 0 {
		t.Errorf("entry.go 以外另有切段的程式：\n%s", strings.Join(found, "\n"))
	}
	// 注入：加回各一種自行切段的寫法，守門必須逐一指出。
	dir := t.TempDir()
	for name, code := range map[string]string{
		"literal.go": "package memory\n\nimport \"strings\"\n\nfunc a(text string) []string { return strings.Split(text, \"\\n## \") }\n",
		"after.go":   "package memory\n\nfunc d(lines []string) string { return commentAfter(lines, 0) }\n",
		"fence.go":   "package memory\n\nfunc b(line string) string { return nextFence(\"\", line) }\n",
		"heading.go": "package memory\n\nfunc c(line string) bool { return isHeading(line) }\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(code), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// 樣本沒有任何獲准使用 isHeading 的檔案。
	want := []string{
		"after.go：使用 commentAfter",
		"fence.go：使用 nextFence",
		`literal.go：字串 "\n## "`,
		"heading.go：isHeading 出現 1 次，預期 0 次",
	}
	if found := secondSplitters(t, dir, nil); !slices.Equal(found, want) {
		t.Errorf("注入後指出 %q，預期 %q", found, want)
	}
}

func secondSplitters(t *testing.T, dir string, known map[string]int) (found []string) {
	t.Helper()
	names, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil || len(names) == 0 {
		t.Fatalf("讀不到原始碼：%v", err)
	}
	headings := map[string]int{}
	for name := range known {
		headings[name] = 0 // 白名單中的檔案若消失也要檢查
	}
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
					found = append(found, fmt.Sprintf("%s：字串 %s", base, node.Value))
				}
			case *ast.Ident:
				switch node.Name {
				case "nextFence", "commentAfter":
					found = append(found, fmt.Sprintf("%s：使用 %s", base, node.Name))
				case "isHeading":
					headings[base]++
				}
			}
			return true
		})
	}
	for _, name := range slices.Sorted(maps.Keys(headings)) {
		if headings[name] != known[name] {
			found = append(found, fmt.Sprintf("%s：isHeading 出現 %d 次，預期 %d 次", name, headings[name], known[name]))
		}
	}
	return found
}

// 同一份原文在各位置的完整結果。只略去紀錄用的位置名稱，保留各段順序、原文、識別、來源、
// 範圍、解碼後的全文，以及無法對應的註解所產生的額外範圍。實際 Git 與兩台設備的行為另由 cmd/munin 核對。
func TestVersionResultsDoNotDependOnPlace(t *testing.T) {
	const name = "decisions/b.md"
	for _, form := range syncforms.All() {
		data := []byte(form.Version)
		want := piecesOf(name, data)
		for _, place := range []string{"工作檔", "索引", "分支", "歷史"} {
			t.Run(form.Name+"/"+place, func(t *testing.T) {
				p := newSyncPolicy(&Access{settings: AccessSettings{Limits: map[string]Level{syncforms.Project: Isolated}}})
				if form.PrivateCopy {
					p.privateText[plainText(form.Version)] = true
				}
				file := gitFile{mode: "100644", id: "blob"}
				s := syncRun{policy: p, repo: &repository{contents: map[string][]byte{file.id: data}}}
				var got []piece
				var seen []origin
				var err error
				switch place {
				case "工作檔":
					got = s.current([]*diskFile{{name: name, data: data}}, &seen)
				case "索引", "分支":
					at := gitState{place: place, tree: gitTree{name: file}}
					got, err = s.stored([]gitState{at}, func(string, origin) {})
				case "歷史":
					got, err = s.pastPieces([]introducedFile{{path: name, gitFile: file}})
				}
				if err != nil {
					t.Fatal(err)
				}
				for i, c := range got {
					seen = append(seen, p.origin(c))
					got[i].place = ""
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("各段或註解範圍不同：%+v，整份原文應為 %+v", got, want)
				}
				if stray := strayComments(parseSections(form.Version), form.Version); (stray != nil) != form.Stray {
					t.Errorf("無法對應的註解 %q，預期有註解 %t", stray, form.Stray)
				}
				limits := map[string]limit{}
				switch {
				case form.FileOnly:
					limits[name] = forbidden
				case form.Isolated:
					limits[name], limits["m-0c01"] = forbidden, forbidden
				case form.PrivateCopy:
					limits[name], limits["m-0c01"] = localOnly, localOnly
				}
				if actual := traceOrigins(seen).limits; !maps.Equal(actual, limits) {
					t.Errorf("受限來源 %v，預期 %v", actual, limits)
				}
			})
		}
	}
}

// 兩版共用相同的前半段，第二版只在註解後半加入隔離範圍。相同 blob 在不同路徑也各有自己的來源名稱。
func TestHistoryKeepsDistinctVersionsAndPaths(t *testing.T) {
	const a, b = "decisions/a.md", "decisions/b.md"
	text := syncforms.CrossComment("##")
	contents := map[string][]byte{
		"first":  []byte(strings.Replace(text, syncforms.Project, "global", 1)),
		"second": []byte(text),
	}
	s := syncRun{repo: &repository{contents: contents}}
	version := func(name, id string) introducedFile {
		return introducedFile{path: name, gitFile: gitFile{mode: "100644", id: id}}
	}
	got, err := s.pastPieces([]introducedFile{version(a, "first"), version(a, "second"), version(a, "first"), version(b, "second")})
	if err != nil {
		t.Fatal(err)
	}
	for i := range got {
		got[i].place = ""
	}
	want := slices.Concat(piecesOf(a, contents["first"]), piecesOf(a, contents["second"]), piecesOf(b, contents["second"]))
	if !reflect.DeepEqual(got, want) {
		t.Errorf("歷史的完整結果為 %+v，預期 %+v", got, want)
	}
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
