package memory

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io/fs"
	"maps"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"milktea-munin/tests/syncforms"
)

// 輔助守門只查 memory 套件中 entry.go 與測試以外的檔案：含 ## 的字串常值、
// 以及每個檔案的 nextFence、commentAfter 與 isHeading 識別字數量。
// 看不出正規式等價寫法、字串串接、數字位元組、白名單內等量改寫，也不查 entry.go 或 cmd/munin。
// 是否真的得到相同結果，由各位置的解析與同步行為測試核對。
func TestSectionsAreSplitInOnePlace(t *testing.T) {
	known := map[string]int{
		"sync_merge.go：isHeading": 2, "write.go：isHeading": 1,
		// 匯入處理的是對話文字，related.go 只找出一段之內的註解，都不決定記憶檔案的切點。
		"import_readers.go：nextFence": 1, "import_redact.go：nextFence": 1, "related.go：commentAfter": 1,
	}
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
	// 樣本沒有任何獲准使用這些識別字的檔案。
	want := []string{
		`literal.go：字串 "\n## "`,
		"after.go：commentAfter 出現 1 次，預期 0 次",
		"fence.go：nextFence 出現 1 次，預期 0 次",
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
	uses := map[string]int{}
	for name := range known {
		uses[name] = 0 // 白名單中的檔案若消失也要檢查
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
				case "nextFence", "commentAfter", "isHeading":
					uses[base+"："+node.Name]++
				}
			}
			return true
		})
	}
	for _, name := range slices.Sorted(maps.Keys(uses)) {
		if uses[name] != known[name] {
			found = append(found, fmt.Sprintf("%s 出現 %d 次，預期 %d 次", name, uses[name], known[name]))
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
				if found := unsureIn(parseSections(form.Version)); (len(found) > 0) != form.Stray {
					t.Errorf("無法確定身分的段落 %v，預期有 %t", found, form.Stray)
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
				case form.Stray: // 註解沒有提到受限的對象，位置仍取保守的一邊
					limits[name] = localOnly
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

// linkLines 把連結解開的結果寫成一行一筆：到達的名稱與實際位置，或它視為本機限定。
func linkLines(list []origin) (lines []string) {
	for _, one := range list {
		if one.local {
			lines = append(lines, one.path+" 本機限定")
		}
		if !one.local || len(one.sources) > 0 {
			lines = append(lines, one.path+" ← "+strings.Join(one.sources, ","))
		}
	}
	slices.Sort(lines)
	return slices.Compact(lines)
}

// fileSystemLinks 只用 os 與 EvalSymlinks 走一次 root 之下的每個連結，結果的寫法與 linkLines 相同。
func fileSystemLinks(t *testing.T, root string) (want []string) {
	t.Helper()
	local := func(name string) { want = append(want, name+" 本機限定") }
	var reach func(name string, inside []string)
	reach = func(name string, inside []string) {
		full := filepath.Join(root, filepath.FromSlash(name))
		info, err := os.Lstat(full)
		if err != nil {
			t.Fatal(err)
		}
		real, err := filepath.EvalSymlinks(full)
		rel, relErr := filepath.Rel(root, real)
		if err != nil || relErr != nil || !filepath.IsLocal(rel) {
			local(name)
			return
		}
		rel = filepath.ToSlash(rel)
		target, _ := os.Stat(real)
		if info.Mode()&os.ModeSymlink != 0 || !target.IsDir() {
			if want = append(want, name+" ← "+rel); !target.IsDir() {
				return
			}
		}
		if slices.Contains(inside, rel) { // 繞回正在走的目錄：之後的路徑列不完，這個名稱視為本機限定
			local(name)
			return
		}
		entries, err := os.ReadDir(real)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			reach(name+"/"+entry.Name(), append(slices.Clone(inside), rel))
		}
	}
	filepath.WalkDir(root, func(full string, d os.DirEntry, err error) error {
		if rel, _ := filepath.Rel(root, full); err == nil && d.Type()&os.ModeSymlink != 0 {
			reach(filepath.ToSlash(rel), nil)
		}
		return err
	})
	slices.Sort(want)
	return slices.Compact(want)
}

// 連結只在記憶庫之內解開，不看記憶庫以外的檔案系統：內容是絕對路徑，或往上離開了記憶庫，就視為指向記憶庫以外。
// 對照的方式是把同一組檔案與連結（連結的內容一字不改）另外放到別的位置，在那裡只用檔案系統走一次：
// 換了位置之後，絕對路徑、經別名與離開再繞回的寫法都到不了那一份記憶庫之內，留在庫內的相對寫法則與原來相同。
// 原來的位置上，一份由 everyFile 當成工作檔讀出，一份做成 Git 的檔案清單由同一段程式解開（索引、分支與歷史都走這裡），
// 三者必須逐筆相同。在原來的位置，那些寫法實際上到得了庫內，所以解析若偷看了檔案系統，結果就會不同。
func TestLinksInGitResolveLikeWorkFiles(t *testing.T) {
	for _, form := range syncforms.Links() {
		t.Run(form.Name, func(t *testing.T) {
			root, moved, alias := realPath(t.TempDir()), realPath(t.TempDir()), filepath.Join(t.TempDir(), "alias")
			if err := os.Symlink(root, alias); err != nil {
				t.Skip("這個環境不能建立符號連結：", err)
			}
			form := form.At(root, alias)
			tree, contents := gitTree{}, map[string][]byte{}
			for file, text := range form.Files {
				for _, root := range []string{root, moved} {
					full := filepath.Join(root, filepath.FromSlash(file))
					if err := errors.Join(os.MkdirAll(filepath.Dir(full), 0o700), os.WriteFile(full, []byte(text), 0o600)); err != nil {
						t.Fatal(err)
					}
				}
				tree[file] = gitFile{"100644", file}
			}
			for file, target := range form.Links {
				for _, root := range []string{root, moved} {
					full := filepath.Join(root, filepath.FromSlash(file))
					if err := errors.Join(os.MkdirAll(filepath.Dir(full), 0o700), os.Symlink(filepath.FromSlash(target), full)); err != nil {
						t.Fatal(err)
					}
				}
				tree[file], contents["link:"+file] = gitFile{"120000", "link:" + file}, []byte(target)
			}
			s := syncRun{policy: newSyncPolicy(&Access{dataRoot: root}), repo: &repository{root: root, contents: contents}}
			if err := s.policy.readPrivate(root); err != nil { // 與實際同步相同：先列出經連結到達的 Markdown
				t.Fatal(err)
			}
			_, seen, err := s.everyFile()
			if err != nil {
				t.Fatal(err)
			}
			found, err := s.stateLinks([]gitState{{tree: tree}})
			if err != nil {
				t.Fatal(err)
			}
			for _, one := range slices.Concat(seen, found) {
				if !one.link { // 失效的也要標示，否則會限制別的版本中實際位置恰好同名的連結
					t.Errorf("%s 是經連結到達的位置，沒有標示", one.path)
				}
			}
			want := fileSystemLinks(t, moved)
			if work, git := linkLines(seen), linkLines(found); len(want) == 0 || !slices.Equal(work, want) || !slices.Equal(git, want) {
				t.Errorf("工作檔\n%s\nGit 的檔案清單\n%s\n換了位置之後的檔案系統是\n%s", strings.Join(work, "\n"), strings.Join(git, "\n"), strings.Join(want, "\n"))
			}
		})
	}
}

// 連結解開的結果以檔案系統為準，但只看記憶庫之內。隨機建立目錄、各種副檔名的檔案與連結（指向檔案、目錄、另一個連結、
// 不存在的位置、記憶庫以外、繞回上層；相對路徑、絕對路徑、經記憶庫的別名、離開記憶庫再繞回），由 everyFile 列出經連結到達的每個位置；
// 另外把同樣的內容放到別的位置，只用 os 與 EvalSymlinks 走一次（見 TestLinksInGitResolveLikeWorkFiles），
// 兩邊必須逐筆相同：到達的名稱、實際位置，以及哪些視為本機限定。
func TestLinkOriginsMatchTheFileSystem(t *testing.T) {
	dirs := []string{"a", "b", "c", "a/x", "b/y", "empty"}
	targets := []string{"../a", "../b", "..", ".", "x", "../a/x", "f.md", "../a/f.md", "../b/g.txt", "../c/none.md", "none", "l1", "../a/l1", "../b/l2",
		"../a/x/../../b", "../a/f.md/../g.txt", "../none/../a/f.md", ".././b//g.txt", "../../outside.md", "../empty"}
	outside := filepath.Join(t.TempDir(), "outside.md")
	if err := os.WriteFile(outside, []byte("SYNTHETIC\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for seed := range 40 {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			r, root, moved, alias := rand.New(rand.NewSource(int64(seed))), realPath(t.TempDir()), realPath(t.TempDir()), filepath.Join(t.TempDir(), "alias")
			if err := os.Symlink(root, alias); err != nil {
				t.Skip("這個環境不能建立符號連結：", err)
			}
			both := func(make func(root string) error) { // 兩個位置放一樣的內容
				for _, root := range []string{root, moved} {
					if err := make(root); err != nil && !errors.Is(err, os.ErrExist) {
						t.Skip("無法建立合成的目錄或連結：", err)
					}
				}
			}
			for _, dir := range dirs {
				both(func(root string) error { return os.MkdirAll(filepath.Join(root, filepath.FromSlash(dir)), 0o700) })
			}
			for _, dir := range dirs[:5] {
				for _, name := range []string{"f.md", "g.txt"} {
					if r.Intn(3) > 0 {
						both(func(root string) error {
							return os.WriteFile(filepath.Join(root, filepath.FromSlash(dir), name), []byte("SYNTHETIC\n"), 0o600)
						})
					}
				}
			}
			for range 2 + r.Intn(6) {
				name := filepath.Join(filepath.FromSlash(dirs[r.Intn(5)]), fmt.Sprint("l", 1+r.Intn(3), []string{"", ".md", ".txt"}[r.Intn(3)]))
				target := filepath.FromSlash(targets[r.Intn(len(targets))])
				switch r.Intn(12) {
				case 0, 1, 2, 3: // 絕對路徑、經記憶庫的別名、離開記憶庫再繞回，各有經過連結或目錄再往上一層的寫法
					base := filepath.Base(root)
					back, _ := filepath.Rel(filepath.Dir(outside), root)
					target = filepath.FromSlash([]string{root + "/a/f.md", root + "/a/x/../f.md", root + "/a/l1/../g.txt", root + "/b/l2/../f.md", root + "/none/../a/f.md",
						root + "/a/f.md/../g.txt", root + "/b", root, root + "/../" + base + "/b/g.txt", root + "/../outside.md",
						alias + "/a/f.md", alias + "/a/l1/../g.txt", alias + "/b/l3/../../a/x", alias, alias + "/../" + base + "/a/f.md",
						"../../" + base + "/a/f.md", "../../" + base + "/b/l1/../g.txt", "../../" + base + "/c/none.md", "../../" + base,
						outside + "/../" + back + "/a/f.md"}[r.Intn(20)]) // 最後一種經過記憶庫以外的一般檔案再往上一層，檔案系統不接受
				case 4:
					target = outside
				}
				both(func(root string) error { return os.Symlink(target, filepath.Join(root, name)) })
			}
			s := syncRun{policy: newSyncPolicy(&Access{dataRoot: root}), repo: &repository{root: root}}
			_, seen, err := s.everyFile()
			if err != nil {
				t.Fatal(err)
			}
			if got, want := linkLines(seen), fileSystemLinks(t, moved); len(want) == 0 || !slices.Equal(got, want) {
				t.Errorf("解開的結果\n%s\n換了位置之後的檔案系統是\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
		})
	}
}

// 同步自己的 Markdown 列舉與各命令共用的 markdownFiles 規則相同，只差在不看記憶庫以外：隨機的目錄、檔案與連結在兩個位置各建一份，
// 絕對路徑與經別名的連結都寫第一個位置，所以在第二個位置的檔案系統上它們確實指向庫外。只讀連結本身、在第一個位置列出的結果，
// 必須與第二個位置由檔案系統列出的相同：檔案、實際位置與其他名稱都一樣。
func TestSyncListsMarkdownLikeEveryCommand(t *testing.T) {
	dirs := []string{"a", "b", "private", ".h", "a/x", "private/y", "empty"}
	targets := []string{"../a", "../b", "..", ".", "x", "../a/x", "f.md", "../a/f.md", "../b/g.txt", "../a/none.md", "none", "l1", "../a/l1.md", "../b/l2",
		"../private", "../private/f.md", "../.h", "../.h/f.md", "../a/x/../../b", "../a/f.md/../g.txt", ".././b//f.md", "../../outside.md", "../empty"}
	lines := func(files []markdown) (list []string) {
		for _, f := range files {
			var names []string
			for _, a := range f.names() {
				names = append(names, a.name)
			}
			slices.Sort(names)
			list = append(list, fmt.Sprintf("%s → %s %v", f.name, f.real, names))
		}
		slices.Sort(list)
		return list
	}
	for seed := range 60 {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			r, root, moved, alias := rand.New(rand.NewSource(int64(seed))), realPath(t.TempDir()), realPath(t.TempDir()), filepath.Join(t.TempDir(), "alias")
			if err := os.Symlink(root, alias); err != nil {
				t.Skip("這個環境不能建立符號連結：", err)
			}
			both := func(make func(root string) error) {
				for _, root := range []string{root, moved} {
					if err := make(root); err != nil && !errors.Is(err, os.ErrExist) {
						t.Skip("無法建立合成的目錄或連結：", err)
					}
				}
			}
			for _, dir := range dirs {
				both(func(root string) error { return os.MkdirAll(filepath.Join(root, filepath.FromSlash(dir)), 0o700) })
			}
			for n, dir := range dirs[:6] {
				for _, name := range []string{"f.md", "g.txt"} {
					if r.Intn(3) > 0 {
						both(func(root string) error {
							return os.WriteFile(filepath.Join(root, filepath.FromSlash(dir), name), fmt.Appendf(nil, "SYNTHETIC %d %s\n", n, name), 0o600)
						})
					}
				}
			}
			if r.Intn(3) == 0 { // 硬連結也是同一個檔案的另一個名稱
				both(func(root string) error {
					os.WriteFile(filepath.Join(root, "private", "hard.md"), []byte("SYNTHETIC HARD\n"), 0o600)
					return os.Link(filepath.Join(root, "private", "hard.md"), filepath.Join(root, "b", "hard.md"))
				})
			}
			for range 2 + r.Intn(6) {
				name := filepath.Join(filepath.FromSlash(dirs[r.Intn(6)]), fmt.Sprint("l", 1+r.Intn(3), []string{"", ".md", ".txt"}[r.Intn(3)]))
				target := filepath.FromSlash(targets[r.Intn(len(targets))])
				if r.Intn(4) == 0 {
					target = filepath.FromSlash([]string{root + "/a/f.md", root + "/b", root, alias + "/a/f.md", alias + "/private/f.md", alias + "/a/x", alias,
						"../../" + filepath.Base(root) + "/a/f.md", "../../" + filepath.Base(root)}[r.Intn(9)])
				}
				both(func(root string) error { return os.Symlink(target, filepath.Join(root, name)) })
			}
			tree, links, err := workLinks(root)
			if err != nil {
				t.Fatal(err)
			}
			want, _, _ := markdownFiles(moved)
			if got, want := lines(insideMarkdown(root, tree, links)), lines(want); !slices.Equal(got, want) {
				t.Errorf("同步列出\n%s\n檔案系統是\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
			if _, _, err := workLinks(alias); err == nil { // 根目錄本身是連結時走不進去，不能回報成空的記憶庫
				t.Error("根目錄是連結時 workLinks 沒有回報錯誤")
			}
		})
	}
}

// 連結的內容是不是絕對路徑，不依執行的作業系統判斷：同一份內容會同步到其他系統，各處必須得到相同的答案。
// 絕對路徑、往上離開根目錄的相對路徑都視為指向記憶庫以外；留在庫內的相對路徑照常解開。
func TestLinksLeavingTheLibraryAreOutside(t *testing.T) {
	for to, outside := range map[string]bool{
		"/home/synthetic/library/topics/plain.md": true, "/": true, `\topics\plain.md`: true, "//host/share/plain.md": true, `\\host\share\plain.md`: true,
		"C:/library/topics/plain.md": true, `c:\library\topics\plain.md`: true, "Z:plain.md": true,
		"../../outside.md": true, "../..": true, "../topics/../../outside.md": true, "../../decisions/../topics/plain.md": true,
		"../topics/plain.md": false, "..": false, "../topics/./../topics//plain.md": false, "plain.md": false, "c/plain.md": false, "1:plain.md": false,
	} {
		tree := gitTree{"decisions/b.txt": {"120000", "b"}, "topics/plain.md": {"100644", "p"}, "decisions/plain.md": {"100644", "p"},
			"decisions/c/plain.md": {"100644", "p"}, "decisions/1:plain.md": {"100644", "p"}}
		target, ok, left := newLinkTree(tree).resolve("decisions/b.txt", map[string][]byte{"b": []byte(to)})
		if left != outside || ok == outside {
			t.Errorf("%q：到達 %q，找得到 %t，指向記憶庫以外 %t，預期指向記憶庫以外 %t", to, target, ok, left, outside)
		}
		list := linkOrigins("", "decisions/b.txt", newLinkTree(tree), map[string][]byte{"b": []byte(to)})
		at := slices.IndexFunc(list, func(one origin) bool { return one.path == "decisions/b.txt" })
		if at < 0 || list[at].outside != outside || list[at].local != outside || !list[at].link || outside && len(list) != 1 {
			t.Errorf("%q：來源 %+v，預期指向記憶庫以外 %t", to, list, outside)
		}
	}
}

// 解開連結的程式不碰檔案系統：resolve、leavesLibrary 與 linkOrigins 之內不得使用 os 與 filepath。
// 它們只看交給它們的檔案清單與連結內容，所以記憶庫以外有什麼、之後怎麼變，都不影響結果，也不會等待。
func TestLinkResolutionTouchesNoFileSystem(t *testing.T) {
	uses := func(source string) (found []string) {
		files := token.NewFileSet()
		file, err := parser.ParseFile(files, "sync_limits.go", source, 0)
		if err != nil {
			t.Fatal(err)
		}
		seen := 0
		for _, decl := range file.Decls {
			f, ok := decl.(*ast.FuncDecl)
			if !ok || !slices.Contains([]string{"resolve", "leavesLibrary", "linkOrigins"}, f.Name.Name) {
				continue
			}
			seen++
			ast.Inspect(f, func(node ast.Node) bool {
				if pick, ok := node.(*ast.SelectorExpr); ok {
					if pkg, ok := pick.X.(*ast.Ident); ok && (pkg.Name == "os" || pkg.Name == "filepath") {
						found = append(found, fmt.Sprintf("%s 使用 %s.%s", f.Name.Name, pkg.Name, pick.Sel.Name))
					}
				}
				return true
			})
		}
		if seen != 3 {
			t.Fatalf("應該找到三個函式，實際 %d 個", seen)
		}
		return found
	}
	source, err := os.ReadFile("sync_limits.go")
	if err != nil {
		t.Fatal(err)
	}
	if found := uses(string(source)); len(found) > 0 {
		t.Errorf("解開連結的程式碰了檔案系統：%v", found)
	}
	// 注入：在 resolve 加回一次查看庫外的呼叫，守門必須指出。
	injected := strings.Replace(string(source), "	var at []string\n	rest := strings.Split(name, \"/\")", "	var at []string\n	os.Lstat(filepath.Dir(name))\n	rest := strings.Split(name, \"/\")", 1)
	if found := uses(injected); injected == string(source) || len(found) != 2 {
		t.Errorf("注入兩處查看檔案系統的呼叫，守門指出 %v", found)
	}
}

// 記憶庫以外有什麼都不影響結果：絕對路徑的連結指向庫外的一般檔案、目錄、指回庫內的連結、不存在的位置，
// 工作檔得到的都是同一筆「指向記憶庫以外」。
func TestOutsideTargetsAllLookTheSame(t *testing.T) {
	root, outside := realPath(t.TempDir()), t.TempDir()
	for _, name := range []string{"topics/plain.md", "decisions/keep.md"} {
		full := filepath.Join(root, filepath.FromSlash(name))
		if err := errors.Join(os.MkdirAll(filepath.Dir(full), 0o700), os.WriteFile(full, []byte("SYNTHETIC\n"), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(os.WriteFile(filepath.Join(outside, "file.md"), []byte("SYNTHETIC\n"), 0o600), os.Mkdir(filepath.Join(outside, "dir"), 0o700),
		os.Symlink(filepath.Join(root, "topics", "plain.md"), filepath.Join(outside, "back.md")), os.Symlink(root, filepath.Join(outside, "alias"))); err != nil {
		t.Skip("這個環境不能建立符號連結：", err)
	}
	for i, target := range []string{"file.md", "dir", "back.md", "alias/topics/plain.md", "none.md", "none/deeper/x.md"} {
		if err := os.Symlink(filepath.Join(outside, filepath.FromSlash(target)), filepath.Join(root, "decisions", fmt.Sprint("l", i, ".txt"))); err != nil {
			t.Fatal(err)
		}
	}
	s := syncRun{policy: newSyncPolicy(&Access{dataRoot: root}), repo: &repository{root: root}}
	_, seen, err := s.everyFile()
	if err != nil {
		t.Fatal(err)
	}
	if len(seen) != 6 {
		t.Fatalf("六個連結應該各有一筆，實際 %+v", seen)
	}
	for _, one := range seen {
		if !one.outside || !one.local || !one.link || len(one.sources) > 0 {
			t.Errorf("%s 應該是指向記憶庫以外，沒有來源：%+v", one.path, one)
		}
	}
}

// 連結的實際位置只接到那個位置的內容，不接到同一個路徑在別的版本的連結；一般的引用仍然經過連結。
func TestLinkTargetsDoNotChainThroughOtherLinks(t *testing.T) {
	held := origin{path: "topics/real.md", owners: []string{"project:p-00000000000000aa"}}
	for name, c := range map[string]struct {
		seen []origin
		want map[string]limit
	}{
		"連結指向受限的內容": {[]origin{held, {path: "decisions/b.md", sources: []string{"topics/real.md"}, link: true}},
			map[string]limit{"topics/real.md": forbidden, "decisions/b.md": forbidden}},
		"實際位置在別的版本是指向受限內容的連結": {[]origin{held, {path: "decisions/b.md", sources: []string{"topics/once.md"}, link: true},
			{path: "topics/once.md", sources: []string{"topics/real.md"}, link: true}},
			map[string]limit{"topics/real.md": forbidden, "topics/once.md": forbidden}},
		"實際位置在別的版本是失效或指向記憶庫以外的連結": {[]origin{{path: "decisions/b.md", sources: []string{"topics/once.md"}, link: true},
			{path: "topics/once.md", local: true, link: true}, {path: "decisions/e.md", sources: []string{"file:topics/once.md"}}},
			map[string]limit{"topics/once.md": localOnly, "decisions/e.md": localOnly}},
		"實際位置在別的版本有受限的內容": {[]origin{{path: "decisions/b.md", sources: []string{"topics/once.md"}, link: true},
			{path: "topics/once.md", owners: []string{"project:p-00000000000000aa"}}},
			map[string]limit{"topics/once.md": forbidden, "decisions/b.md": forbidden}},
		"一般的內容引用連結": {[]origin{held, {path: "topics/once.md", sources: []string{"topics/real.md"}, link: true},
			{path: "decisions/e.md", id: "m-0c06", sources: []string{"file:topics/once.md"}}},
			map[string]limit{"topics/real.md": forbidden, "topics/once.md": forbidden, "decisions/e.md": forbidden, "m-0c06": forbidden}},
		"失效的連結": {[]origin{{path: "decisions/b.md", local: true, link: true}, {path: "decisions/e.md", sources: []string{"file:decisions/b.md"}}},
			map[string]limit{"decisions/b.md": localOnly, "decisions/e.md": localOnly}},
	} {
		if got := traceOrigins(c.seen).limits; !maps.Equal(got, c.want) {
			t.Errorf("%s：受限的來源 %v，預期 %v", name, got, c.want)
		}
	}
}

// 歷史的重放與逐一讀出每個提交的檔案清單再解開，得到完全相同的結果。隨機的歷史含連結的增刪與改指、
// 一般檔案的增刪與改寫、分支與合併；合併使連結與目標只在合併的提交同時存在的情形也在其中。
func TestPastLinksMatchEveryCommit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("需要 git")
	}
	t.Setenv("HOME", t.TempDir()) // 不讀這台電腦的 Git 設定
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	links := []string{"decisions/b.md", "decisions/mid.md", "decisions/dir", "topics/jump"}
	targets := []string{"mid.md", "../topics/plain.md", "../topics/real.md", "../topics", "../other/nested", "../topics/jump/../real.md",
		"dir/plain.md", "../topics/none.md", "../../outside.md", "b.md", ".."}
	files := []string{"topics/plain.md", "topics/real.md", "other/real.md", "other/nested/keep.md"}
	merges := 0
	for seed := range 16 {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			r, root := rand.New(rand.NewSource(int64(seed))), t.TempDir()
			repo := openRepository(context.Background(), root)
			git := func(args ...string) string {
				t.Helper()
				out, err := repo.run(nil, args...)
				if err != nil {
					t.Fatalf("git %v：%v", args, err)
				}
				return strings.TrimSpace(string(out))
			}
			git("init", "-q", "-b", "main")
			commit := func() { git("add", "-f", "-A", "."); git("commit", "-q", "--allow-empty", "-m", "synthetic") }
			commit()
			branches := []string{"main"}
			for step := range 40 {
				full := func(name string) string { return filepath.Join(root, filepath.FromSlash(name)) }
				switch r.Intn(13) {
				case 0, 1, 2: // 建立或改指連結
					name := links[r.Intn(len(links))]
					os.RemoveAll(full(name))
					if err := errors.Join(os.MkdirAll(filepath.Dir(full(name)), 0o700), os.Symlink(filepath.FromSlash(targets[r.Intn(len(targets))]), full(name))); err != nil {
						t.Skip("這個環境不能建立符號連結：", err)
					}
				case 3, 4, 5: // 寫入一般檔案
					name := files[r.Intn(len(files))]
					if info, err := os.Lstat(filepath.Dir(full(name))); err == nil && info.Mode()&os.ModeSymlink != 0 {
						continue // 所在的目錄現在是連結，不經過它寫入
					}
					if err := errors.Join(os.MkdirAll(filepath.Dir(full(name)), 0o700), os.WriteFile(full(name), fmt.Appendf(nil, "SYNTHETIC %d %d\n", seed, step), 0o600)); err != nil {
						continue // 上層是一般檔案或連結
					}
				case 6: // 刪除
					os.RemoveAll(full(append(links, files...)[r.Intn(len(links)+len(files))]))
				case 7: // 分出新的分支
					branches = append(branches, fmt.Sprint("side", step))
					git("checkout", "-q", "-b", branches[len(branches)-1])
				case 8, 9: // 換到另一條分支
					commit()
					git("checkout", "-q", branches[r.Intn(len(branches))])
				default: // 合併另一條分支，衝突時放棄
					commit()
					if _, err := repo.run(nil, "merge", "-q", "--no-ff", "-m", "synthetic", branches[r.Intn(len(branches))]); err != nil {
						git("reset", "-q", "--hard")
					}
				}
				commit()
			}
			about := func(list []origin) []string {
				var lines []string
				for _, one := range list {
					lines = append(lines, fmt.Sprintf("%s ← %v 本機限定 %t", one.path, one.sources, one.local))
				}
				slices.Sort(lines)
				return slices.Compact(lines)
			}
			var each []origin // 逐一讀出每個提交
			count := 0
			for _, id := range strings.Fields(git("rev-list", "--all")) {
				tree, err := repo.tree(id)
				if err != nil || repo.load(tree) != nil {
					t.Fatal(err)
				}
				at := newLinkTree(tree)
				for name := range at.links {
					each = append(each, linkOrigins(anywhere, name, at, repo.contents)...)
					count++
				}
			}
			s := syncRun{repo: repo}
			replayed, err := s.pastLinkOrigins([]string{"--all"})
			if err != nil {
				t.Fatal(err)
			}
			if want, got := about(each), about(replayed); !slices.Equal(got, want) {
				t.Errorf("重放得到 %d 筆，逐一讀出每個提交是 %d 筆：\n%s\n---\n%s", len(got), len(want), strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
			if count == 0 {
				t.Error("這份歷史沒有任何連結，沒有比到東西")
			}
			n, _ := strconv.Atoi(git("rev-list", "--all", "--merges", "--count"))
			merges += n
		})
	}
	if merges < 4 {
		t.Errorf("各份歷史合計只有 %d 個合併的提交，合併的情形比得不夠", merges)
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

// 自己的註解正確、正文卻另有註解或其他專案的識別時，讀取不提供內容，但它的識別與來源仍然是限制的依據。
func TestBrokenEntriesKeepTheirLimits(t *testing.T) {
	const head = "## 甲\n<!-- munin {\"id\":\"m-0a01\",\"kind\":\"decision\",\"scope\":[\"global\"],\"sources\":[\"memory:m-0a00\"],\"status\":\"active\"} -->\n正文\n"
	for name, more := range map[string]string{
		"另一個註解":   "<!-- munin {\"id\":\"m-0a02\"} -->\n",
		"其他專案的識別": "見 " + syncforms.Project + "\n",
	} {
		if !ParseDocument([]byte(head + more)).Broken() {
			t.Fatalf("%s：應屬於不提供內容的段落", name)
		}
		if p := piecesOf("decisions/a.md", []byte(head+more))[0]; p.ID != "m-0a01" || !slices.Equal(p.Sources, []string{"memory:m-0a00"}) {
			t.Errorf("%s：識別 %q，來源 %q", name, p.ID, p.Sources)
		}
	}
}

// 寫入看的是實際要寫進檔案的那一段。檔案結尾沒有換行、條目的正文最後幾個字是註解的開頭時，這一段停在檔案的結尾；
// 之後只要再接上任何內容它就成為 munin 註解，所以同樣拒絕，檔案結尾有換行時也一樣。
func TestPutJudgesTheSectionAsWritten(t *testing.T) {
	e := Entry{ID: "m-0000000000000001", Title: "甲", Kind: "decision", Scope: []string{"global"}, Sources: []string{"user:2026-01-05"}, Status: "active", Body: "正文"}
	text, err := e.markdown()
	if err != nil {
		t.Fatal(err)
	}
	for name, file := range map[string]string{"結尾沒有換行": text, "結尾有換行": text + "\n", "新增在另一筆之後": "## 乙\n手寫\n"} {
		for _, body := range []string{"正文 <!-- munin", "正文 <!--munin", "正文 <!-- Munin"} {
			doc := ParseDocument([]byte(file))
			e.Body = body
			var invalid InvalidInput
			if err := doc.Put(e); !errors.As(err, &invalid) || !strings.Contains(err.Error(), "以 munin 開頭的註解") {
				t.Errorf("%s，正文 %q：%v", name, body, err)
			}
		}
		doc := ParseDocument([]byte(file))
		e.Body = "正文 <!-- munin: 待辦 --> 與 <!-- munin:"
		if err := doc.Put(e); err != nil {
			t.Errorf("%s：不是以 munin 加空白開頭的註解被拒絕：%v", name, err)
		}
	}
}

// 找不到位置時請使用者搜尋的字串，與判斷綁在一起：照一般寫法（沒有全形、跳脫或夾字）會被判為無法確定的文字，至少含其中一個。
// 樣本涵蓋判斷的每一條路：以 munin 開頭的註解、被認成條目註解的各種寫壞的註解，以及沒有註解外框的識別與欄位。
func TestSearchTermsFindWhatIsUncertain(t *testing.T) {
	ok := "## 題目\n<!-- munin {\"id\":\"m-0123456789abcdef\",\"kind\":\"decision\",\"scope\":[\"global\"],\"sources\":[\"user:2026-01-05\"],\"status\":\"active\"} -->\n正文\n"
	bare := `{"id":"m-0123456789abcdef","kind":"decision","status":"active","scope":["global"]}`
	samples := []string{
		strings.Replace(ok, `"status":"active"`, `"status":1`, 1),
		strings.Replace(ok, "<!-- munin ", "<-- munin ", 1),
		strings.Replace(ok, "<!-- munin ", "<!-- ", 1),
		strings.Replace(ok, "<!-- munin ", "<!-- muninn ", 1),
		strings.Replace(ok, `{"id":`, `{"id":"m-0f98","id":`, 1),
		ok + ok[strings.Index(ok, "\n")+1:],
		"## 筆記\n<!-- munin 之後再整理 -->\n",
		"## 筆記\n結尾是 <!-- munin",
		"## 範例\n" + bare + "\n",
		bare + "\n",
		"## 範例\n[\"project:p-00000000000000aa\"] m-0123456789abcdef\n",
		"## 範例\n'kind': 'decision', 'scope': ['account:x'], 'status': 'active' munin {\n",
	}
	for _, form := range syncforms.All() {
		if form.Stray {
			samples = append(samples, form.Version)
		}
	}
	for _, text := range samples {
		if len(unsureIn(parseSections(text))) == 0 {
			t.Errorf("樣本沒有被判為無法確定，不能用來核對搜尋詞：\n%s", text)
		}
		if !slices.ContainsFunc(UnsureSearchTerms, func(term string) bool { return strings.Contains(strings.ToLower(text), term) }) {
			t.Errorf("沒有任何搜尋詞找得到：\n%s", text)
		}
	}
}

// restricts 的三個依據：有隔離的對象、來源追蹤判定任何內容不允許，或來源還沒有追蹤完而這台已有來源紀錄。只有唯讀的對象不算。
// 設定還沒有讀成時，syncRun 以授權設定與保存的來源紀錄判斷。
func TestRestrictsLooksAtSettingsOriginsAndRecords(t *testing.T) {
	open := func() *syncPolicy {
		p := newSyncPolicy(&Access{})
		p.traced = true
		return p
	}
	if open().restricts() {
		t.Error("沒有任何限制時不應算受限")
	}
	for why, change := range map[string]func(p *syncPolicy){
		"有隔離的對象": func(p *syncPolicy) { p.access.settings.Limits = map[string]Level{"account:codex/work": Isolated} },
		"還沒有追蹤，只有隨拋目錄隔離": func(p *syncPolicy) {
			p.traced, p.access.settings.EphemeralDirs, p.access.settings.Ephemeral = false, []string{"/synthetic"}, Isolated
		},
		"來源追蹤有不允許的內容":  func(p *syncPolicy) { p.origins.limits = map[string]limit{"m-0001": forbidden} },
		"還沒有追蹤，已有來源紀錄": func(p *syncPolicy) { p.traced, p.recorded = false, true },
	} {
		p := open()
		if change(p); !p.restricts() || !(&syncRun{policy: p}).restricts() {
			t.Errorf("%s：沒有算成受限", why)
		}
	}
	readOnly := open()
	readOnly.access.settings.Limits = map[string]Level{"project:p-00000000000000ab": ReadOnly}
	if readOnly.restricts() {
		t.Error("只有唯讀的對象時不應算受限")
	}
	root := t.TempDir()
	early := &syncRun{SyncRequest: SyncRequest{RuntimeRoot: root}}
	if early.restricts() {
		t.Error("沒有任何設定與紀錄時不應算受限")
	}
	for _, limited := range []string{`{"ephemeral_dirs":["/synthetic"],"ephemeral_access":"isolated"}`, `{"access_limits":{"ai:claude":"isolated"}}`} {
		unopened := &syncRun{SyncRequest: SyncRequest{RuntimeRoot: t.TempDir()}}
		if err := os.WriteFile(filepath.Join(unopened.RuntimeRoot, "config.json"), []byte(limited), 0o600); err != nil {
			t.Fatal(err)
		}
		if !unopened.restricts() {
			t.Errorf("還沒有讀成設定時應算受限：%s", limited)
		}
	}
	if err := os.WriteFile(filepath.Join(root, limitsFile), []byte(`[{"id":"m-0001","local":true}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if !early.restricts() {
		t.Error("已有來源紀錄、還沒有讀成設定時應算受限")
	}
	// 授權不明就是受限：最近一次核對沒有完成時，不論先前的那一份怎麼說。
	if unknown := (&syncRun{policy: open(), unknown: true}); !unknown.restricts() {
		t.Error("核對授權沒有完成時應算受限")
	}
	broken := &syncRun{SyncRequest: SyncRequest{RuntimeRoot: t.TempDir()}}
	if err := os.WriteFile(filepath.Join(broken.RuntimeRoot, "config.json"), []byte(`{"access_limits":`), 0o600); err != nil {
		t.Fatal(err)
	}
	if !broken.restricts() {
		t.Error("設定讀不成時應算受限")
	}
	// 不經過等鎖的那一次重新載入也一樣：讀設定就失敗時，先前核對過的那一份不能再用。
	stale := &syncRun{SyncRequest: SyncRequest{RuntimeRoot: broken.RuntimeRoot}, policy: open()}
	if err := stale.reload(); err == nil || !stale.restricts() {
		t.Errorf("重新載入在讀設定時失敗（%v），卻仍沿用先前的授權", err)
	}
	// 遠端的位址也一樣：設定讀不成就無法確認位址有沒有受限專案的名稱，不顯示。
	const address = "https://example.invalid/SYNTH_ADDRESS.git"
	if shown, confirm := broken.addressText(address); strings.Contains(shown+confirm, "SYNTH") {
		t.Errorf("設定讀不成時仍顯示遠端的位址：%s %s", shown, confirm)
	}
	if shown, confirm := early.addressText(address); !strings.Contains(shown, address) || !strings.Contains(confirm, address) {
		t.Errorf("沒有任何限制時應顯示遠端的位址：%s %s", shown, confirm)
	}
}

// 訊息裡來自檔案的文字都包在 either 裡，輸出時才決定說哪一個。受限時只剩固定文字：巢狀的、名稱自己含記號的都一樣；
// 記號不成對時整段不說。
func TestSpokenKeepsOnlyFixedTextWhenRestricted(t *testing.T) {
	name := "topics/SYNTH " + altMid + "偽造" + altClose + " NAME.md"
	text := "未納入：" + either(name, unnamed) + "，" + listed("位置 "+either("SYNTH_A.md", unnamed)+" 第 3 行", "共 1 處") + either("", "。做法")
	if got, want := spoken(text, true), "未納入："+unnamed+"，共 1 處。做法"; got != want {
		t.Errorf("受限時輸出 %q，預期 %q", got, want)
	}
	if got, want := spoken(text, false), "未納入：topics/SYNTH 偽造 NAME.md，位置 SYNTH_A.md 第 3 行"; got != want {
		t.Errorf("不受限時輸出 %q，預期 %q", got, want)
	}
	for _, broken := range []string{altOpen + "SYNTH_NAME", "前" + altOpen + "SYNTH_NAME" + altMid + "後", altOpen + altOpen + "SYNTH_NAME" + altMid + "x" + altClose} {
		if got := spoken(broken, true); strings.Contains(got, "SYNTH") {
			t.Errorf("記號不成對時仍輸出 %q", got)
		}
	}
}

// 受限時，錯誤只留下同步自己的說明（either 取固定文字）與原因的固定分類：Git 的訊息、作業系統的路徑、其他模組的錯誤文字都不輸出。
// 不受限時照原樣。錯誤的型別仍可判斷。
func TestFinalKeepsOnlyFixedTextWhenRestricted(t *testing.T) {
	denied := &fs.PathError{Op: "open", Path: "/synthetic/SYNTH_PATH/private/SYNTH_NAME.md", Err: syscall.EACCES}
	push := &gitError{"push", "remote: SYNTH_GIT topics/SYNTH_NAME.md\n! [remote rejected]", errors.New("exit status 1")}
	locked := &gitError{"update-index", "fatal: Unable to create '/synthetic/SYNTH_PATH/.git/index.lock': File exists.", errors.New("exit status 128")}
	for name, c := range map[string]struct {
		err  error
		want []string
	}{
		"同步的說明加上作業系統的錯誤": {told("無法讀取本機限定的內容。請使用者檢查 "+either("private/SYNTH_NAME.md", "private/ 之下的權限"), denied), []string{"無法讀取本機限定的內容。請使用者檢查 private/ 之下的權限", "原因：權限不足"}},
		"推送失敗":         {&SyncFailure{"storage", push}, []string{"git push 失敗（遠端拒絕、hook 拒絕或其他原因）", "無法確定遠端是否已收到這次的內容", "再執行 git push --dry-run <遠端名稱> HEAD：", "不會送出任何內容", "不要直接執行 git push"}},
		"推送逾時":         {&SyncFailure{"timeout", &gitError{"push", "SYNTH_GIT", context.DeadlineExceeded}}, []string{"git push 失敗（連線逾時）", "無法確定遠端是否已收到這次的內容，下一次同步會重新核對"}},
		"推送時驗證失敗":      {&SyncFailure{"auth", &gitError{"push", "fatal: Authentication failed for 'SYNTH_GIT'", errors.New("exit status 128")}}, []string{"git push 失敗（驗證失敗或沒有權限）", "遠端沒有因為這次操作而改變"}},
		"其他模組的輸入錯誤":    {InvalidInput(`寫入策略 "topics/SYNTH_NAME.md" 無效`), []string{"同步未能完成", "原因：設定或輸入的內容無效"}},
		"同步自己的輸入錯誤":    {invalid("sync_timing 的設定值" + either(` "topics/SYNTH_NAME.md" `, "") + "無效，請執行 munin settings 修正"), []string{"sync_timing 的設定值無效，請執行 munin settings 修正"}},
		"索引被鎖住":        {locked, []string{"本機的 git update-index 失敗（Git 的索引或參照被鎖住"}},
		"其他模組的錯誤":      {fmt.Errorf("SYNTH_WRAP topics/SYNTH_NAME.md：%w", errors.New("SYNTH_PLAIN")), []string{"同步未能完成", "讀寫記憶庫或本機狀態時發生錯誤"}},
		"需要確認":         {&NeedsConfirmation{"兩台設備都改了 " + either("topics/SYNTH_NAME.md", unnamed) + hintBothChanged}, []string{"兩台設備都改了 " + unnamed, "git diff --name-only HEAD...FETCH_HEAD"}},
		"磁碟空間不足":       {told("無法寫入記憶庫，遠端的變更尚未套用，重新同步即可續做", &fs.PathError{Op: "write", Path: "/synthetic/SYNTH_PATH/topics/SYNTH_NAME.md", Err: syscall.ENOSPC}), []string{"無法寫入記憶庫", "原因：磁碟空間不足"}},
		"Git 回報磁碟空間不足": {&gitError{"commit-tree", "fatal: unable to write SYNTH_GIT: No space left on device", errors.New("exit status 128")}, []string{"本機的 git commit-tree 失敗（磁碟空間不足）"}},
		"Git 回報權限不足":   {&gitError{"hash-object", "error: insufficient permission for adding an object to repository database SYNTH_GIT", errors.New("exit status 128")}, []string{"本機的 git hash-object 失敗（沒有寫入 .git 的權限）"}},
		"取得遠端內容時驗證失敗":  {&SyncFailure{"auth", &gitError{"fetch", "fatal: Authentication failed for 'SYNTH_GIT'", errors.New("exit status 128")}}, []string{"git fetch 失敗（驗證失敗或沒有權限）", "遠端沒有因為這次操作而改變", "再執行 git ls-remote <遠端名稱>：", "不會送出或取得任何內容"}},
		"好幾個原因":        {errors.Join(told("整理後仍有不能送出的內容，沒有推送"), push, denied), []string{"整理後仍有不能送出的內容", "git push 失敗", "權限不足"}},
	} {
		restricted, open := final(c.err, true).Error(), final(c.err, false).Error()
		if strings.Contains(restricted, "SYNTH") || strings.Contains(restricted, "synthetic") || strings.ContainsAny(restricted, altOpen+altMid+altClose) {
			t.Errorf("%s：受限時仍輸出來自檔案或其他程式的文字：%q", name, restricted)
		}
		for _, part := range c.want {
			if !strings.Contains(restricted, part) {
				t.Errorf("%s：受限時的輸出缺少 %q：%q", name, part, restricted)
			}
		}
		if !strings.Contains(open, "SYNTH") || strings.ContainsAny(open, altOpen+altMid+altClose) {
			t.Errorf("%s：不受限時應照原樣輸出：%q", name, open)
		}
	}
	// 同步的請求還沒有建立就失敗時問不到授權，一律只留固定分類。
	setup := SyncSetupError(&fs.PathError{Op: "open", Path: "/synthetic/SYNTH_PATH/.munin/device.json", Err: syscall.EACCES}).Error()
	if strings.Contains(setup, "SYNTH") || strings.Contains(setup, "denied") || !strings.Contains(setup, "無法準備同步") || !strings.Contains(setup, "munin keeper-status") || !strings.Contains(setup, "原因：權限不足") || SyncSetupError(nil) != nil {
		t.Errorf("同步的請求建不起來時輸出 %q", setup)
	}
	var question *NeedsConfirmation
	var git *gitError
	if !errors.As(final(&NeedsConfirmation{either("SYNTH", "x")}, true), &question) || question.Question != "x" || !errors.As(final(push, true), &git) {
		t.Error("換過文字之後，錯誤的型別不能再判斷")
	}
}

// 同步的文字只有一個出口，以原始碼固定沒有第二條路：
//  1. either 換成實際文字（spoken）只發生在 conceal 與它用的 final、fixedParts；
//  2. 建立 syncRun 的每一個函式都以 defer 呼叫 conceal；
//  3. Git 自己的訊息（gitError.detail）只在產生它、判斷失敗種類與固定分類的地方讀取；
//  4. 會成為輸出的文字（held、told、note、NeedsConfirmation 等）只能由字串常值、either／shown 這幾個函式，
//     與下面逐一列出的變數組成。新的變數要先確認它不是來自檔案的文字，再加進這張表。
func TestSyncTextLeavesOnlyThroughOneExit(t *testing.T) {
	ledger := map[string][]string{
		"SyncLibrary":     {"CALL s.prepare#0", "limitsFile", "outside", "question.Question", "skipped", "stopped.reason"}, // 其他函式組好的文字與數量
		"tell":            {"n", "remainingCopies", "state.Copies"},
		"prepare":         {"CALL s.askRemote", "elsewhere"},
		"execute":         {"CALL failureKind", "name", "state.Error"},                                                                    // name 是未完成的 Git 操作名稱
		"confirmedRemote": {"CALL git#0", "CALL s.addressText#0", "CALL s.addressText#1", "confirm", "remoteMeaning", "remotes", "shown"}, // 遠端的名稱與位址，不是記憶檔
		"askRemote":       {"CALL s.addressText#0", "CALL s.addressText#1", "confirm", "question.Question", "remoteMeaning", "shown", "text", "typed"},
		"addressText":     {"CALL confirmAddress", "CALL shownAddress"}, // 位址含受限專案的名稱時不經過這兩個
		"shownAddress":    {"CALL password.ReplaceAllString"},
		"confirmAddress":  {"CALL shownAddress"},
		"upstream":        {"CALL strings.TrimPrefix", "branch"}, // 分支名
		"unsafe":          {"found", "reason.text", "text"},      // 檔名經過 s.shown
		"singleAddress":   {"CALL s.addressText#0", "name", "shown"},
		"heldFile":        {"prefix", "reason.text"}, // prefix 在每一個呼叫的地方檢查，reason.text 在建立 heldReason 的地方
		"hold":            {"prefix"},
		"plan":            {"CALL readWork#1", "CALL tree.resolve#2", "deleted", "others", "outside"}, // 都是數量
		"note":            {"text"},
		"commitLocal":     {"p.notes", "text"}, // 加進 notes 的每一項已在加入的地方檢查
		"move":            {"hintCommitted", "n", "remainingCopies"},
		"fetch":           {"CALL s.upstream", "heads[0]", "target"}, // 分支名
		"merge":           {"hintBothChanged", "m.joined", "remainingCopies", "removed"},
		"arrive":          {"maskedAdvice", "reason.text"},
		"publishable":     {"CALL s.unsafe#0", "hintUnpushed", "stopped.reason", "unsafe"},
		"SyncNeeded":      {"CALL failureKind"},
		"runWith":         {"CALL urlUser.ReplaceAllString", "args[0]", "detail"}, // gitError：受限時由 gitCause 換成固定文字
		"syncSettings":    {"setting.key", "settingsFile"},                        // 設定鍵是程式裡固定的兩個
		"openSyncPolicy":  {"importRecordFile"},
		"told":            {"text"},
		"held":            {"text"},
		"restricted":      {"CALL err.Error"}, // 授權限制的原因，這種項目只計數量，原因不輸出
		"document":        {"leavesLibraryText", "text"},
		"portable":        {"keySyncConflicts", "reason.text"},
		"readLimits":      {"limitsFile"},
		"mergeLibrary":    {"hintBothChanged"},
		"render":          {"hintBothChanged", "shown"},
		"blockOf":         {"hintBothChanged"},
		"mergeFields":     {"hintBothChanged", "shown"},
		"invalid":         {"text"},
		"Unwrap":          {"e.text"},
		"final":           {"CALL slices.Compact", "causes", "parts", "text", "whyUnnamed"}, // 出口自己
		"conceal":         {"CALL settings.conceal"},                                        // 出口自己
	}
	if found := syncTextProblems(t, ".", []string{"git_sync.go", "git_repository.go", "sync_content.go", "sync_limits.go", "sync_merge.go", "sync_copies.go", "origins.go"}, ledger); len(found) > 0 {
		t.Errorf("同步的文字有出口以外的路：\n%s", strings.Join(found, "\n"))
	}
	// 出口照原樣留下 Restricted 的文字，所以整個套件建立它的每一處都只能用固定的文字。
	var everywhere []string
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if name := entry.Name(); strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") {
			everywhere = append(everywhere, name)
		}
	}
	reasons := map[string][]string{
		"Check": {"CALL a.nextStep"}, "nextStep": {"decideOwner", "maybeRestricted"}, "checkProject": {"decideOwner", "maybeRestricted"},
		"套件層級的宣告": {"importRecordFile"}, "openSyncPolicy": {"importRecordFile"},
	}
	if found := syncTextProblems(t, ".", everywhere, reasons, "Restricted"); len(found) > 0 || len(everywhere) < 40 {
		t.Errorf("在 %d 個檔案裡，Restricted 的原因有不固定的文字：\n%s", len(everywhere), strings.Join(found, "\n"))
	}
	// 注入：各加回一種繞過出口的寫法，守門必須逐一指出。
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "bypass.go"), []byte(`package memory

func a(name string) *heldReason { return held("無法讀取 " + name) }
func b(err error) error          { return told("失敗：" + err.Error()) }
func c(r SyncRequest) *syncRun   { return &syncRun{SyncRequest: r} }
func d(text string) string       { return spoken(text, false) }
func e(g *gitError) string       { return g.detail }
func f(value string) error       { return InvalidInput("設定值 " + value + " 無效") }
func g(value string) error       { return invalid("設定值 " + value + " 無效") }
func h(name string) Held         { return Held{Reason: "無法讀取 " + name} }
func i(h *Held, name string)     { h.Reason = "無法讀取 " + name }
func j(name, other string, r *heldReason) Held { return heldFile(name, other+" 的副本：", r) }
func k(p *syncPlan, name, other string, r *heldReason) { p.hold(name, "與 "+other+" 相同：", r) }
func l(names []string) *heldReason {
	var list []string
	for _, name := range names {
		list = append(list, name)
	}
	return held("無法讀取：" + strings.Join(list, "、"))
}
func m(name string) error {
	text := "無法讀取 "
	text += name
	return told(text)
}
func n(name string) (string, error) { return "無法讀取 " + name, nil }
func o(name string) error {
	text, err := n(name)
	return told(text, err)
}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	want := []string{"bypass.go 的 c 建立了 syncRun，卻沒有以 defer 呼叫 conceal"}
	for _, one := range strings.Fields("a:name b:CALL_err.Error f:value g:value h:name i:name j:other k:other l:list l:name l:names m:name m:text n:name") {
		function, operand, _ := strings.Cut(strings.ReplaceAll(one, "_", " "), ":")
		want = append(want, fmt.Sprintf("bypass.go 的 %s 把 %s 寫進會輸出的文字，沒有經過 either 或 shown，也不在核對過的清單裡", function, operand))
	}
	want = append(want, "使用 detail 的函式是 [e]，預期只有 [Error failureKind gitCause overtaken]", "使用 spoken 的函式是 [d]，預期只有 [conceal final fixedParts]")
	// o 的兩項當成已經核對過，這樣才看得到它呼叫的 n 回傳了什麼。
	if found := syncTextProblems(t, dir, []string{"bypass.go"}, map[string][]string{"o": {"CALL n#0", "text"}}); !slices.Equal(found, want) {
		t.Errorf("注入後指出：\n%s\n預期：\n%s", strings.Join(found, "\n"), strings.Join(want, "\n"))
	}
}

// syncTextProblems 找出會輸出的文字裡沒有經過 either、shown，也不在 ledger 裡的運算元。它看的是：
// held、told、invalid、InvalidInput、s.note 的文字，heldFile 與 hold 接在原因前面的那一段，加進 notes 的項目，
// 下列型別以常值建立時的文字欄位，事後指定的 .Skipped、.Question、.Reason（其他欄位的事後指定與整個換掉 Notes 看不到），這些文字用到的區域變數在同一個函式裡的每一次指定、append 與 range，
// 以及 ledger 裡以 CALL 記下的同步函式所回傳的每一個非 error 的值。
// error 的值不算文字：出口只保留這裡檢查過的幾種型別的文字，其餘換成固定分類（見 fixedParts）。
// only 有值時只檢查那幾種型別的常值（含套件層級的變數），供整個套件核對用。
func syncTextProblems(t *testing.T, dir string, files []string, ledger map[string][]string, only ...string) (problems []string) {
	t.Helper()
	wrappers := []string{"either", "listed", "s.shown", "p.shown", "m.show", "show", "s.shownAll", "len", "spoken"} // len 是數量；spoken 只有出口能用，見最後的檢查
	through := []string{"fmt.Sprintf", "strings.Join", "shorten", "cmp.Or", "append", "slices.Clone", "slices.Concat", "string"}
	// 各型別依宣告順序的欄位；空字串是不當成文字的欄位（error、旗標，以及出口一律拿掉的 Held.Path）。
	textFields := map[string][]string{
		"NeedsConfirmation": {"Question"}, "heldReason": {"text"}, "syncStopped": {"reason"}, "Restricted": {"Reason"},
		"syncError": {"text"}, "syncInvalid": {"text"}, "Held": {"", "Reason"}, "gitError": {"command", "detail"}, "SyncFailure": {"Kind"},
	}
	plain := regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	fset := token.NewFileSet()
	source := func(n ast.Node) string {
		var b strings.Builder
		printer.Fprint(&b, fset, n)
		return b.String()
	}
	type function struct {
		file, name string
		node       ast.Node
		results    []string // 各個回傳值的型別
		found      []string
	}
	var all []*function
	for _, file := range files {
		parsed, err := parser.ParseFile(fset, filepath.Join(dir, file), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range parsed.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				all = append(all, &function{file: file, name: "套件層級的宣告", node: decl})
				continue
			}
			f := &function{file: file, name: fn.Name.Name, node: fn}
			if fn.Type.Results != nil {
				for _, field := range fn.Type.Results.List {
					f.results = append(f.results, slices.Repeat([]string{source(field.Type)}, max(1, len(field.Names)))...)
				}
			}
			all = append(all, f)
		}
	}
	callers := map[string][]string{}
	operandsOf := func(f *function) func(e ast.Expr) {
		var operands func(e ast.Expr)
		operands = func(e ast.Expr) {
			switch x := e.(type) {
			case *ast.BasicLit:
			case *ast.ParenExpr:
				operands(x.X)
			case *ast.UnaryExpr: // &T{…}
				operands(x.X)
			case *ast.BinaryExpr:
				operands(x.X)
				operands(x.Y)
			case *ast.CompositeLit:
				if _, checked := textFields[source(x.Type)]; checked {
					return // 這種常值的文字欄位由下面逐一檢查
				}
				for _, el := range x.Elts { // 例如 []string{…}
					if kv, ok := el.(*ast.KeyValueExpr); ok {
						operands(kv.Value)
					} else {
						operands(el)
					}
				}
			case *ast.CallExpr:
				switch name := source(x.Fun); {
				case slices.Contains(wrappers, name):
				case slices.Contains(through, name):
					for _, a := range x.Args {
						operands(a)
					}
				default:
					f.found = append(f.found, "CALL "+name)
				}
			default:
				if text := source(e); text != "nil" && text != "true" && text != "false" {
					f.found = append(f.found, text)
				}
			}
		}
		return operands
	}
	// follow：文字用到的區域變數，它在同一個函式裡的每一次指定與 range 也要合乎規則，直到不再有新的變數。
	follow := func(f *function) {
		operands := operandsOf(f)
		seen := map[string]bool{}
		for again := true; again; {
			again = false
			for _, name := range slices.Clone(f.found) {
				if seen[name] || !plain.MatchString(name) {
					continue
				}
				seen[name], again = true, true
				ast.Inspect(f.node, func(n ast.Node) bool {
					switch x := n.(type) {
					case *ast.AssignStmt:
						for i, l := range x.Lhs {
							if source(l) != name {
								continue
							}
							call, isCall := x.Rhs[0].(*ast.CallExpr)
							if isCall && len(x.Lhs) > len(x.Rhs) && !slices.Contains(wrappers, source(call.Fun)) { // 只取其中一個回傳值
								f.found = append(f.found, fmt.Sprintf("CALL %s#%d", source(call.Fun), i))
							} else {
								operands(x.Rhs[min(i, len(x.Rhs)-1)])
							}
						}
					case *ast.ValueSpec:
						for i, l := range x.Names {
							if l.Name == name && len(x.Values) > 0 {
								operands(x.Values[min(i, len(x.Values)-1)])
							}
						}
					case *ast.RangeStmt:
						if x.Value != nil && source(x.Value) == name || x.Key != nil && source(x.Key) == name {
							operands(x.X)
						}
					}
					return true
				})
			}
		}
	}
	for _, f := range all {
		operands := operandsOf(f)
		makes, exits := false, false
		ast.Inspect(f.node, func(n ast.Node) bool {
			if literal, ok := n.(*ast.CompositeLit); ok {
				kind := source(literal.Type)
				makes = makes || kind == "syncRun"
				if fields, checked := textFields[kind]; checked && (len(only) == 0 || slices.Contains(only, kind)) {
					for i, el := range literal.Elts {
						if kv, ok := el.(*ast.KeyValueExpr); !ok && i < len(fields) && fields[i] != "" {
							operands(el)
						} else if ok && slices.Contains(fields, source(kv.Key)) {
							operands(kv.Value)
						}
					}
				}
			}
			if len(only) > 0 {
				return true
			}
			switch x := n.(type) {
			case *ast.SelectorExpr:
				if x.Sel.Name == "detail" {
					callers["detail"] = append(callers["detail"], f.name)
				}
			case *ast.DeferStmt:
				exits = exits || strings.Contains(source(x), "s.conceal(&err)")
			case *ast.CallExpr:
				switch name := source(x.Fun); {
				case name == "spoken":
					callers[name] = append(callers[name], f.name)
				case name == "held", name == "told", name == "invalid", name == "InvalidInput", name == "s.note":
					operands(x.Args[0])
				case name == "heldFile", strings.HasSuffix(name, ".hold") && len(x.Args) == 3: // 第二個參數接在原因前面
					operands(x.Args[1])
				case name == "append" && strings.HasSuffix(strings.ToLower(source(x.Args[0])), "notes"):
					for _, a := range x.Args[1:] {
						operands(a)
					}
				}
			case *ast.AssignStmt:
				for i, l := range x.Lhs {
					if to := source(l); (strings.HasSuffix(to, ".Skipped") || strings.HasSuffix(to, ".Question") || strings.HasSuffix(to, ".Reason")) && i < len(x.Rhs) {
						operands(x.Rhs[i])
					}
				}
			}
			return true
		})
		if makes && !exits && len(only) == 0 {
			problems = append(problems, fmt.Sprintf("%s 的 %s 建立了 syncRun，卻沒有以 defer 呼叫 conceal", f.file, f.name))
		}
		follow(f)
	}
	// 文字用到的若是這幾個檔案裡的函式，那個函式回傳的每一個非 error 的值也是會輸出的文字。
	// Error 方法不追：那是 error 的文字，用到它的地方要自己列在 ledger 並說明。
	// 「CALL 名稱#n」只用到第 n 個回傳值（從 0 起算）。
	returned := map[string]bool{}
	for again := true; again; {
		again = false
		for _, f := range all {
			for _, one := range f.found {
				name, called := strings.CutPrefix(one, "CALL ")
				name, which, single := strings.Cut(name, "#")
				only, _ := strconv.Atoi(which)
				if name = name[strings.LastIndex(name, ".")+1:]; !called || name == "Error" || !slices.Contains(ledger[f.name], one) {
					continue
				}
				for _, target := range all {
					if target.name != name || returned[target.file+one] || target.results == nil {
						continue
					}
					returned[target.file+one], again = true, true
					operands := operandsOf(target)
					ast.Inspect(target.node, func(n ast.Node) bool {
						if _, nested := n.(*ast.FuncLit); nested {
							return false
						}
						if ret, ok := n.(*ast.ReturnStmt); ok {
							for i, result := range ret.Results {
								kind := target.results[min(i, len(target.results)-1)]
								if len(ret.Results) != len(target.results) || kind != "error" && kind != "bool" && kind != "int" && (!single || i == only) {
									operands(result)
								}
							}
						}
						return true
					})
					follow(target)
				}
			}
		}
	}
	for _, f := range all {
		slices.Sort(f.found)
		for _, one := range slices.Compact(f.found) {
			if !slices.Contains(ledger[f.name], one) {
				problems = append(problems, fmt.Sprintf("%s 的 %s 把 %s 寫進會輸出的文字，沒有經過 either 或 shown，也不在核對過的清單裡", f.file, f.name, one))
			}
		}
	}
	for _, name := range []string{"detail", "spoken"} {
		want := map[string][]string{"spoken": {"conceal", "final", "fixedParts"}, "detail": {"Error", "failureKind", "gitCause", "overtaken"}}[name]
		got := callers[name]
		slices.Sort(got)
		if got = slices.Compact(got); !slices.Equal(got, want) && (len(got) > 0 || ledger != nil) && len(only) == 0 {
			problems = append(problems, fmt.Sprintf("使用 %s 的函式是 %v，預期只有 %v", name, got, want))
		}
	}
	return problems
}
