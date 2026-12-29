package memory

import (
	"go/ast"
	"go/build"
	"go/importer"
	"go/token"
	"go/types"
	"path/filepath"
	"slices"
	"testing"
)

// approvers 是核定存取情境的函式，只有它們可以取用請求中宣告的 Context。
var approvers = []string{"OpenAccess", "openAccess", "openWriter", "openProjects"}

// declaredUses 列出 memory 套件中讀取宣告情境的地方。宣告的平台、帳號與專案不一定被採納，
// 決定能看到什麼、能寫到哪裡時只能用核定後的 Access 與 Access.viewer。允許的寫法只有：
// 交給 approvers、原樣放進另一個請求的 Context 欄位、對它指派，以及先經 outside 再做前兩件事。
func declaredUses(t *testing.T, files *token.FileSet, trees []*ast.File) (bad []string, checked int) {
	t.Helper()
	info := &types.Info{Uses: map[*ast.Ident]types.Object{}, Selections: map[*ast.SelectorExpr]*types.Selection{}, Types: map[ast.Expr]types.TypeAndValue{}}
	config := types.Config{Importer: importer.ForCompiler(files, "source", nil)}
	pkg, err := config.Check("memory", files, trees, info)
	if err != nil {
		t.Fatal(err)
	}
	// request 表示 n 是具名請求型別中、沒有嵌入的 Context 欄位。嵌入的欄位可以不經 .Context 讀到其中的宣告，因此不能當成傳遞的目的地。
	request := func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		at := info.Selections[sel]
		if !ok || sel.Sel.Name != "Context" || at == nil || at.Kind() != types.FieldVal || at.Obj().(*types.Var).Embedded() {
			return false
		}
		_, named := types.Unalias(deref(at.Recv())).(*types.Named)
		return named && len(at.Index()) == 1
	}
	declared := func(n ast.Node) bool { // 請求的 Context 欄位。核定後的在 Access.context，名稱不同
		sel, ok := n.(*ast.SelectorExpr)
		at := info.Selections[sel]
		return ok && sel.Sel.Name == "Context" && at != nil && at.Kind() == types.FieldVal && typeName(at.Type()) == "Context"
	}
	approves := func(n ast.Node, arg ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || !slices.Contains(call.Args, ast.Expr(arg.(ast.Expr))) {
			return false
		}
		name, _ := call.Fun.(*ast.Ident)
		if name == nil || !slices.Contains(approvers, name.Name) {
			return false
		}
		used := info.Uses[name] // 同名的區域函式不是核定的函式
		return used != nil && used.Parent() == pkg.Scope()
	}
	passes := func(n ast.Node, value ast.Node, lit *ast.CompositeLit) bool { // 原樣交給另一個請求，或指派給它的 Context
		switch at := n.(type) {
		case *ast.KeyValueExpr:
			key, _ := at.Key.(*ast.Ident)
			if key == nil || key.Name != "Context" || at.Value != value || lit == nil {
				return false
			}
			named, _ := types.Unalias(deref(info.Types[lit].Type)).(*types.Named)
			if named == nil { // 匿名結構
				return false
			}
			fields, _ := named.Underlying().(*types.Struct)
			for i := 0; fields != nil && i < fields.NumFields(); i++ {
				if field := fields.Field(i); field.Name() == "Context" {
					return !field.Embedded()
				}
			}
			return false
		case *ast.AssignStmt:
			i := slices.Index(at.Rhs, ast.Expr(value.(ast.Expr)))
			return slices.Contains(at.Lhs, ast.Expr(value.(ast.Expr))) && request(value) || i >= 0 && len(at.Lhs) == len(at.Rhs) && request(at.Lhs[i])
		}
		return false
	}
	for _, tree := range trees {
		var stack []ast.Node
		ast.Inspect(tree, func(n ast.Node) bool {
			if n == nil {
				stack = stack[:len(stack)-1]
				return true
			}
			stack = append(stack, n)
			if !declared(n) {
				return true
			}
			checked++
			up := func(k int) ast.Node {
				if len(stack) > k {
					return stack[len(stack)-1-k]
				}
				return nil
			}
			lit := func(k int) *ast.CompositeLit {
				found, _ := up(k).(*ast.CompositeLit)
				return found
			}
			ok := approves(up(1), n) || passes(up(1), n, lit(2))
			if method, is := up(1).(*ast.SelectorExpr); !ok && is && method.Sel.Name == "outside" && method.X == n {
				if call, is := up(2).(*ast.CallExpr); is && call.Fun == method {
					ok = approves(up(3), call) || passes(up(3), call, lit(4))
				}
			}
			if !ok {
				at := files.Position(n.Pos())
				bad = append(bad, filepath.Base(at.Filename)+":"+itoa(at.Line))
			}
			return true
		})
	}
	return bad, checked
}

func deref(t types.Type) types.Type {
	if pointer, ok := types.Unalias(t).(*types.Pointer); ok {
		return pointer.Elem()
	}
	return t
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits []byte
	for ; n > 0; n /= 10 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
	}
	return string(digits)
}

// 宣告的情境只能交給核定的函式。其他地方讀取它，就可能讓沒有被採納的宣告擴大可以看到或寫入的範圍。
func TestOnlyApprovalReadsTheDeclaredContext(t *testing.T) {
	folder, err := build.ImportDir(".", 0)
	if err != nil {
		t.Fatal(err)
	}
	files := token.NewFileSet()
	var trees []*ast.File
	for _, name := range folder.GoFiles {
		trees = append(trees, parse(t, files, filepath.Join(".", name), nil))
	}
	bad, checked := declaredUses(t, files, trees)
	for _, at := range bad {
		t.Errorf("%s 讀取了請求中宣告的 Context。請改用核定後的 Access 或 Access.viewer，只有 %v 可以取用宣告", at, approvers)
	}
	if checked < 10 { // 判斷失效時，會變成什麼都沒檢查
		t.Errorf("只檢查了 %d 處", checked)
	}
	t.Logf("檢查了 %d 處，%d 處不符", checked, len(bad))

	// 守門本身：把宣告的情境拿來判斷、取出欄位或放進清單，都要被認出來。
	for name, body := range map[string]string{
		"判斷範圍": `match(nil, r.Context, nil)`, "取出欄位": `_ = r.Context.Project`, "放進清單": `_ = []Context{r.Context}`, "呼叫方法": `_ = r.Context.chain()`,
		"同名的區域函式":   `openAccess := func(string, any, Context) {}; openAccess("", nil, r.Context)`,
		"匿名結構的嵌入欄位": `x := struct{ Context }{Context: r.Context}; _ = x.Project`,
		"指派給嵌入欄位":   `var x struct{ Context }; x.Context = r.Context; _ = x.Project`,
	} {
		source := "package memory\nfunc guardProbe(r ImportRequest) { " + body + " }\n"
		more := append(slices.Clone(trees), parse(t, files, "injected_"+name+".go", source))
		if found, _ := declaredUses(t, files, more); len(found) <= len(bad) {
			t.Errorf("沒有認出「%s」：%s", name, body)
		}
	}
}
