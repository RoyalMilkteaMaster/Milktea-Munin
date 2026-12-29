package memory

import (
	"cmp"
	"go/ast"
	"go/build"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// notEntries 使用檔案功能，但碰不到條目所在的檔案，錯誤也就說不出隔離專案的檔名。新增的函式確認是這樣才加入。
var notEntries = map[string]string{
	"readConfig": "本機設定", "UpdateAccessSettings": "本機設定", "Access.SetPreference": "本機設定與記憶庫根目錄的設定值",
	"readSettings": "記憶庫根目錄的設定值，檔名固定", "WriteFileAtomic": "只寫呼叫端指定的位置，由呼叫它的函式負責",
	"ReadRegular": "只讀呼叫端指定的位置，由呼叫它的函式負責",
	"openLibrary": "只看記憶庫本身是否存在", "HasRemote": "只看記憶庫的 .git", "TryLock": "Runtime Root 的鎖",
	"Access.recordedLevel": "Runtime Root 的對話紀錄", "Access.recordChat": "Runtime Root 的對話紀錄",
	"Access.brokenLink": "只檢查呼叫端給的路徑", "realPath": "只檢查呼叫端給的路徑", "EnteredPath": "使用者輸入的路徑，不列舉檔案",
	"Init": "memory-init 只處理記憶庫本身與固定名稱的檔案", "Inspect": "同上", "LocateDataRoot": "同上",
	"InspectAt": "同上", "ImportSources": "只核對平台的標準資料夾與指引，位置由平台決定",
	"ConnectAccount": "平台指引",
	// Ticket 03 的一份設定快照與設定的鎖：只讀寫 Runtime Root 的 config.json 與鎖檔。
	"loadConfig": "本機設定", "editConfig": "本機設定，在設定的鎖內改寫", "libraryIn": "只看記憶庫本身是否存在",
}

// uncovered 列出會碰到檔案、第一行卻不是 defer conceal(…, &err) 的公開函式，err 是它回傳的錯誤。
// 直接使用檔案功能，或透過套件內其他函式使用都算，使用不限於呼叫，因此先放進變數或當成參數也算，包含套件層級的變數。
func uncovered(t *testing.T, std types.Importer, files *token.FileSet, trees []*ast.File, except map[string]string) (missing []string, covered int) {
	t.Helper()
	info := &types.Info{Uses: map[*ast.Ident]types.Object{}, Defs: map[*ast.Ident]types.Object{}}
	config := types.Config{Importer: std}
	if _, err := config.Check("memory", files, trees, info); err != nil {
		t.Fatal(err)
	}
	type function struct {
		name string
		decl *ast.FuncDecl
		uses []types.Object
	}
	functions, touches := map[types.Object]*function{}, map[types.Object]bool{}
	inspect := func(in types.Object, n ast.Node) {
		ast.Inspect(n, func(n ast.Node) bool {
			name, ok := n.(*ast.Ident)
			if !ok {
				return true
			}
			if v, ok := info.Uses[name].(*types.Var); ok && v.Pkg() != nil && v.Parent() == v.Pkg().Scope() {
				functions[in].uses = append(functions[in].uses, v)
			}
			used, ok := info.Uses[name].(*types.Func)
			if !ok || used.Pkg() == nil {
				return true
			}
			functions[in].uses = append(functions[in].uses, used.Origin())
			switch used.Pkg().Path() {
			case "os", "io/ioutil":
				if used.Type().(*types.Signature).Recv() == nil && !slices.Contains([]string{"Getenv", "LookupEnv", "Environ", "Getpid", "Getwd", "UserHomeDir", "TempDir", "IsPathSeparator", "IsNotExist"}, used.Name()) {
					touches[in] = true
				}
			case "path/filepath":
				if slices.Contains([]string{"EvalSymlinks", "Glob", "Walk", "WalkDir"}, used.Name()) {
					touches[in] = true
				}
			}
			return true
		})
	}
	for _, tree := range trees {
		for _, decl := range tree.Decls {
			if group, ok := decl.(*ast.GenDecl); ok { // 套件層級的變數，例如 var read = os.ReadFile
				for _, spec := range group.Specs {
					if spec, ok := spec.(*ast.ValueSpec); ok {
						for _, name := range spec.Names {
							self := info.Defs[name]
							functions[self] = &function{name: name.Name}
							for _, value := range spec.Values {
								inspect(self, value)
							}
						}
					}
				}
				continue
			}
			decl, ok := decl.(*ast.FuncDecl)
			if !ok || decl.Body == nil {
				continue
			}
			self := info.Defs[decl.Name]
			name := decl.Name.Name
			if of := self.Type().(*types.Signature).Recv(); of != nil {
				at := of.Type()
				if pointer, ok := at.(*types.Pointer); ok {
					at = pointer.Elem()
				}
				name = at.(*types.Named).Obj().Name() + "." + name
			}
			functions[self] = &function{name: name, decl: decl}
			inspect(self, decl.Body)
		}
	}
	for self, f := range functions {
		if except[f.name] != "" {
			delete(touches, self)
		}
	}
	for grown := true; grown; {
		grown = false
		for self, f := range functions {
			if !touches[self] && except[f.name] == "" && slices.ContainsFunc(f.uses, func(used types.Object) bool { return touches[used] }) {
				touches[self], grown = true, true
			}
		}
	}
	for self := range touches {
		f := functions[self]
		if f.decl == nil {
			continue
		}
		results := self.Type().(*types.Signature).Results()
		if !f.decl.Name.IsExported() || results.Len() == 0 || results.At(results.Len()-1).Type() != types.Universe.Lookup("error").Type() {
			continue
		}
		if concealsFirst(info, f.decl.Body, results.At(results.Len()-1)) {
			covered++
		} else {
			missing = append(missing, f.name)
		}
	}
	slices.Sort(missing)
	return missing, covered
}

// concealsFirst 表示第一行就是 defer conceal(…, &err)，而且 err 是回傳的那一個。放在後面時，先回傳的錯誤不會經過它。
func concealsFirst(info *types.Info, body *ast.BlockStmt, result types.Object) bool {
	if len(body.List) == 0 {
		return false
	}
	first, ok := body.List[0].(*ast.DeferStmt)
	if !ok || len(first.Call.Args) != 2 {
		return false
	}
	called, _ := first.Call.Fun.(*ast.Ident)
	address, _ := first.Call.Args[1].(*ast.UnaryExpr)
	if called == nil || called.Name != "conceal" || address == nil || address.Op != token.AND {
		return false
	}
	to, _ := address.X.(*ast.Ident)
	return to != nil && info.Uses[to] == result
}

func parse(t *testing.T, files *token.FileSet, name string, source any) *ast.File {
	t.Helper()
	tree, err := parser.ParseFile(files, name, source, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

// 會讀寫記憶檔案的公開函式都要以 conceal 作為錯誤的出口，否則隔離專案的檔名會出現在錯誤訊息。
func TestEveryPublicFunctionThatTouchesMemoryConceals(t *testing.T) {
	folder, err := build.ImportDir(".", 0) // 只含這個平台會編譯的檔案，不含測試
	if err != nil {
		t.Fatal(err)
	}
	files := token.NewFileSet()
	var trees []*ast.File
	for _, name := range folder.GoFiles {
		trees = append(trees, parse(t, files, filepath.Join(".", name), nil))
	}
	missing, covered := uncovered(t, importer.ForCompiler(files, "source", nil), files, trees, notEntries)
	for _, name := range missing {
		t.Errorf("%s 會碰到記憶檔案，第一行須為 defer conceal(runtimeRoot, &err)。確認錯誤不會說出條目的檔名時，才加入 notEntries", name)
	}
	if covered < 8 { // 判斷失效時，會變成什麼都沒檢查
		t.Errorf("只找到 %d 個已掛上 conceal 的函式", covered)
	}
}

func TestMissingConcealIsFoundHoweverItIsWritten(t *testing.T) {
	const top = `package memory
import ("os"; other "os"; "errors")
func conceal(root string, err *error) {}
func helper(p string) error { _, err := os.ReadFile(p); return err }
type store struct{}
func (store) load(p string) error { return helper(p) }
var _, _, _ = os.Args, other.Args, errors.New
`
	files := token.NewFileSet()
	std := importer.ForCompiler(files, "source", nil)
	for name, c := range map[string]struct {
		source string
		want   string
	}{
		"已掛上":       {`func F(p string) (err error) { defer conceal(p, &err); return helper(p) }`, ""},
		"沒有掛":       {`func F(p string) error { return helper(p) }`, "F"},
		"直接讀檔":      {`func F(p string) error { return os.Remove(p) }`, "F"},
		"匯入別名":      {`func F(p string) error { return other.Remove(p) }`, "F"},
		"經過方法":      {`func F(p string) error { return store{}.load(p) }`, "F"},
		"先放進變數":     {`func F(p string) error { read := helper; return read(p) }`, "F"},
		"套件層級的變數":   {`var read = os.ReadFile; func F(p string) error { _, err := read(p); return err }`, "F"},
		"變數中的匿名函式":  {`var read = func(p string) error { return helper(p) }; func F(p string) error { return read(p) }`, "F"},
		"變數放在結構內":   {`var table = map[string]func(string) error{"x": helper}; func F(p string) error { return table["x"](p) }`, "F"},
		"在匿名函式內":    {`func F(p string) error { return func() error { return helper(p) }() }`, "F"},
		"公開的方法":     {`func (store) F(p string) error { return helper(p) }`, "store.F"},
		"不是第一行":     {`func F(p string) (err error) { if err = helper(p); err != nil { return }; defer conceal(p, &err); return }`, "F"},
		"不是回傳的錯誤":   {`func F(p string) (err error) { defer func() { var err error; conceal(p, &err) }(); return helper(p) }`, "F"},
		"沒有 defer":  {`func F(p string) (err error) { conceal(p, &err); return helper(p) }`, "F"},
		"不碰檔案":      {`func F(p string) error { return errors.New(p + os.Getenv("X")) }`, ""},
		"不公開":       {`func f(p string) error { return helper(p) }`, ""},
		"不回傳錯誤":     {`func F(p string) bool { return helper(p) == nil }`, ""},
		"只是同名的其他方法": {`type box struct{}; func (box) load(p string) error { return nil }; func F(p string) error { return box{}.load(p) }`, ""},
		"列為例外":      {`func Listed(p string) error { return helper(p) }; func F(p string) error { return Listed(p) }`, ""},
	} {
		missing, _ := uncovered(t, std, files, []*ast.File{parse(t, files, "x.go", top+c.source)}, map[string]string{"Listed": "x"})
		if got := strings.Join(missing, " "); got != c.want {
			t.Errorf("%s：找到 %q，預期 %q", name, got, cmp.Or(c.want, "沒有"))
		}
	}
}
