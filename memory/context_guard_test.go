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
	info := &types.Info{Uses: map[*ast.Ident]types.Object{}, Selections: map[*ast.SelectorExpr]*types.Selection{}}
	config := types.Config{Importer: importer.ForCompiler(files, "source", nil)}
	if _, err := config.Check("memory", files, trees, info); err != nil {
		t.Fatal(err)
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
		return name != nil && slices.Contains(approvers, name.Name)
	}
	passes := func(n ast.Node, value ast.Node) bool { // 原樣交給另一個請求，或指派給它的 Context
		switch at := n.(type) {
		case *ast.KeyValueExpr:
			key, _ := at.Key.(*ast.Ident)
			return key != nil && key.Name == "Context" && at.Value == value
		case *ast.AssignStmt:
			i := slices.Index(at.Rhs, ast.Expr(value.(ast.Expr)))
			return slices.Contains(at.Lhs, ast.Expr(value.(ast.Expr))) || i >= 0 && len(at.Lhs) == len(at.Rhs) && declared(at.Lhs[i])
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
			ok := approves(up(1), n) || passes(up(1), n)
			if method, is := up(1).(*ast.SelectorExpr); !ok && is && method.Sel.Name == "outside" && method.X == n {
				if call, is := up(2).(*ast.CallExpr); is && call.Fun == method {
					ok = approves(up(3), call) || passes(up(3), call)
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
	} {
		source := "package memory\nfunc guardProbe(r ImportRequest) { " + body + " }\n"
		more := append(slices.Clone(trees), parse(t, files, "injected_"+name+".go", source))
		if found, _ := declaredUses(t, files, more); len(found) != len(bad)+1 {
			t.Errorf("沒有認出「%s」：%s", name, body)
		}
	}
}
