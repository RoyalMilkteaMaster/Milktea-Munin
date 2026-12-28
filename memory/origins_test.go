package memory

import (
	"errors"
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
				if stray := strayComments(len(parseSections(form.Version).Entries()), form.Version); (stray != nil) != form.Stray {
					t.Errorf("無法對應的註解 %q，預期有註解 %t", stray, form.Stray)
				}
				limits := map[string]limit{}
				switch {
				case form.FileOnly:
					limits[name] = forbidden
				case form.Second:
					limits[name], limits["m-0c12"] = forbidden, forbidden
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
	s := syncRun{policy: newSyncPolicy(&Access{}), repo: &repository{contents: contents}} // 去重要問本機限定的文字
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
	// 兩個版本中原文相同的那一段判定相同，只留第一份；不同的段落、無法對應的註解與另一個路徑都要留下。
	var want []piece
	for _, c := range slices.Concat(piecesOf(a, contents["first"]), piecesOf(a, contents["second"]), piecesOf(b, contents["second"])) {
		if !slices.ContainsFunc(want, func(kept piece) bool { kept.whole = c.whole; return reflect.DeepEqual(kept, c) }) {
			want = append(want, c)
		}
	}
	if len(want) != 8 {
		t.Fatalf("三個版本應該有 8 段不同的內容，實際 %d 段", len(want))
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("歷史的完整結果為 %+v，預期 %+v", got, want)
	}
}

// Git 中的符號連結作為來源時，與同樣的連結放在工作檔時相同：同一組檔案與連結，一份寫進目錄由 everyFile 讀取，
// 一份做成 Git 的檔案清單由 linkOrigins 解開，decisions/b.md 得到的來源或本機限定必須一致。
func TestLinksInGitResolveLikeWorkFiles(t *testing.T) {
	const name = "decisions/b.md"
	for _, form := range syncforms.Links() {
		t.Run(form.Name, func(t *testing.T) {
			root := t.TempDir()
			tree, contents := gitTree{}, map[string][]byte{}
			for file, text := range form.Files {
				full := filepath.Join(root, filepath.FromSlash(file))
				if err := errors.Join(os.MkdirAll(filepath.Dir(full), 0o700), os.WriteFile(full, []byte(text), 0o600)); err != nil {
					t.Fatal(err)
				}
				tree[file] = gitFile{"100644", file}
			}
			for file, target := range form.Links {
				full := filepath.Join(root, filepath.FromSlash(file))
				if err := errors.Join(os.MkdirAll(filepath.Dir(full), 0o700), os.Symlink(filepath.FromSlash(target), full)); err != nil {
					t.Skip("這個環境不能建立符號連結：", err)
				}
				tree[file], contents["link:"+file] = gitFile{"120000", "link:" + file}, []byte(target)
			}
			about := func(list []origin) (sources []string, local bool) {
				for _, one := range list {
					if one.path == name {
						sources, local = append(sources, one.sources...), local || one.local
					}
				}
				return sources, local
			}
			s := syncRun{policy: newSyncPolicy(&Access{dataRoot: root}), repo: &repository{root: root}}
			_, seen, err := s.everyFile()
			if err != nil {
				t.Fatal(err)
			}
			workSources, workLocal := about(seen)
			gitSources, gitLocal := about(linkOrigins("", name, tree, contents))
			if !slices.Equal(gitSources, workSources) || gitLocal != workLocal {
				t.Errorf("Git 中的連結得到來源 %v、本機限定 %t；工作檔是 %v、%t", gitSources, gitLocal, workSources, workLocal)
			}
			if want := slices.DeleteFunc([]string{form.Target}, func(target string) bool { return target == "" }); !slices.Equal(gitSources, want) || gitLocal != (form.Target == "") {
				t.Errorf("來源 %v、本機限定 %t，預期目標 %q", gitSources, gitLocal, form.Target)
			}
		})
	}
}

// 歷史中沒有改過的段落只留一份：300 個版本 × 10 段、每個版本只改一段時，保留的段落數與不同內容的段落數同階，
// 不是版本數 × 段數；而且每一段作為來源的樣子與保護的比對資料，與每個版本各自完整解析、不去重時逐項相同。
// 本機限定的文字在同一次執行中改變時，結果跟著重算。
func TestPastKeepsOnePieceForSameContent(t *testing.T) {
	const versions, sections = 300, 10
	entry := func(k, v int, scope string) string {
		return fmt.Sprintf("## 歷史 %d\n<!-- munin {\"id\":\"m-0e%02d\",\"kind\":\"decision\",\"scope\":[%q],\"sources\":[\"user:2026-01-05\"],\"status\":\"active\"} -->\nSYNTHETIC_%d_%d\n\n", k, k, scope, k, v)
	}
	p := newSyncPolicy(&Access{settings: AccessSettings{Limits: map[string]Level{syncforms.Project: Isolated}}})
	s := syncRun{policy: p, repo: &repository{contents: map[string][]byte{}}}
	var files []introducedFile
	var texts []string
	at := make([]int, sections)
	for i := 1; i <= versions; i++ {
		at[i%sections] = i
		text := ""
		for k, v := range at {
			switch {
			case k == 8:
				text += fmt.Sprintf("## 手寫\n沒有識別的內容 %d\n\n", v)
			case k == 3 && v > 150: // 之後這一段屬於隔離的專案
				text += entry(k, v, syncforms.Project)
			default:
				text += entry(k, v, "global")
			}
		}
		switch i { // 這兩個版本各多一個無法對應到條目的識別註解，只有範圍不同
		case 100:
			text += "<!-- munin {\"scope\":[\"" + syncforms.Project + "\"]} -->\n"
		case 120:
			text += "<!-- munin {\"scope\":[\"project:p-00000000000000cc\"]} -->\n"
		}
		names := []string{"decisions/h.md"}
		if i%100 == 0 { // 同一份原文也出現在另一個檔案
			names = append(names, "decisions/g.md")
		}
		for _, name := range names {
			id := fmt.Sprint(name, i)
			s.repo.contents[id] = []byte(text)
			files = append(files, introducedFile{path: name, gitFile: gitFile{mode: "100644", id: id}})
		}
		texts = append(texts, text)
	}
	p.privateText[plainText(texts[49])] = true // 第 50 個版本整份與本機限定的檔案相同
	check := func(step string) {
		t.Helper()
		verdict := func(c piece) string {
			c.place = anywhere
			return fmt.Sprintf("%#v %#v", p.origin(c), guardFor(c))
		}
		want, every := map[string]bool{}, 0
		for _, file := range files { // 每個版本各自完整解析，不去重
			for _, c := range piecesOf(file.path, s.repo.contents[file.id]) {
				want[verdict(c)] = true
				every++
			}
		}
		past, err := s.pastPieces(files)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]bool{}
		for _, c := range past {
			got[verdict(c)] = true
		}
		if !maps.Equal(got, want) {
			t.Errorf("%s：去重後的判定有 %d 種，不去重有 %d 種，兩者不同", step, len(got), len(want))
		}
		if every < versions*sections || len(past) > 2*(versions+sections) {
			t.Errorf("%s：全部 %d 段，保留 %d 段，應與不同內容的段落數（約 %d）同階", step, every, len(past), versions+sections)
		}
		if len(s.parsed) != 0 {
			t.Errorf("%s：只在歷史中的版本留下了 %d 份解析結果", step, len(s.parsed))
		}
	}
	check("第一次")
	p.privateText[plainText(texts[199])] = true // 同一次執行中，第 200 個版本變成與本機限定的檔案相同
	check("本機限定的文字改變後")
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
