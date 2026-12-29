package memory

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// writeCalls 是把條目寫進記憶檔的每一步，以及可以呼叫它的函式。改寫只能由 writer.prepare 準備，它核對每一筆最後的樣子。
// 同步搬移已核准的內容，由自己的授權判定。saveEntry 只供測試建立資料。
var writeCalls = map[string][]string{
	"prepareEdits": {"saveEntry", "syncRun.edit", "writer.prepare"},
	"saveEntry":    {"SaveEntry"},
	"SaveEntry":    {},
	"writeFiles":   {"Purge", "Restore", "SetChatScope", "UpdateProject", "saveEntry", "syncRun.write", "unwrite", "writer.apply", "writer.forget"},
}

// callers 找出 root 之下正式程式中，每個函式由誰呼叫。
func callers(t *testing.T, root string, names map[string][]string) map[string][]string {
	t.Helper()
	found := map[string][]string{}
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			return err
		}
		for _, decl := range file.Decls {
			in := filepath.Base(path)
			if f, ok := decl.(*ast.FuncDecl); ok {
				if in = f.Name.Name; f.Recv != nil {
					at := f.Recv.List[0].Type
					if star, ok := at.(*ast.StarExpr); ok {
						at = star.X
					}
					in = at.(*ast.Ident).Name + "." + in
				}
			}
			declared := map[*ast.Ident]bool{}
			if f, ok := decl.(*ast.FuncDecl); ok {
				declared[f.Name] = true
			}
			ast.Inspect(decl, func(n ast.Node) bool { // 不只呼叫，存成變數再用也算
				if id, ok := n.(*ast.Ident); ok && !declared[id] && names[id.Name] != nil && !slices.Contains(found[id.Name], in) {
					found[id.Name] = append(found[id.Name], in)
				}
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func TestEntriesAreWrittenThroughOneGate(t *testing.T) {
	found := callers(t, "..", writeCalls)
	for _, name := range slices.Sorted(maps.Keys(writeCalls)) {
		slices.Sort(found[name])
		if !slices.Equal(found[name], writeCalls[name]) {
			t.Errorf("%s 由 %q 使用，預期 %q。寫入條目須經過 writer.prepare", name, found[name], writeCalls[name])
		}
	}
	dir := t.TempDir() // 注入：繞過關卡的寫法必須被指出
	code := "package memory\n\nfunc (w *writer) quick(c fileChange) error {\n\tready := prepareEdits\n\tedits, err := ready(w.dataRoot, c)\n\tif err != nil {\n\t\treturn err\n\t}\n\treturn writeFiles(edits, nil)\n}\n"
	if err := os.WriteFile(filepath.Join(dir, "quick.go"), []byte(code), 0o600); err != nil {
		t.Fatal(err)
	}
	if found := callers(t, dir, writeCalls); !slices.Equal(found["prepareEdits"], []string{"writer.quick"}) || !slices.Equal(found["writeFiles"], []string{"writer.quick"}) {
		t.Errorf("沒有指出繞過關卡的寫法：%v", found)
	}
}

// 沒有讀取過的對話不能新加為來源：漏了讀取的操作會停止，而不是當成可以引用。原本就引用它的那一筆不受影響。
func TestUnreadChatIsNotAccepted(t *testing.T) {
	chat := "claude-chat:0000000000000001"
	kept := StoredEntry{Entry{ID: "m-1", Sources: []string{chat}}, "decisions/a.md"}
	w := &writer{access: &Access{settings: AccessSettings{Limits: map[string]Level{"project:p-0000000000000001": Isolated}}}, entries: []StoredEntry{kept}, chats: map[string]error{}}
	if err := w.checkChats(Entry{ID: "m-2", Sources: []string{chat}}); !errors.Is(err, errUnchecked) {
		t.Errorf("新加的對話：%v", err)
	}
	for _, e := range []Entry{kept.Entry, {ID: "m-3", Replaces: "m-1", Sources: []string{chat}}, {ID: "m-4", Sources: []string{"claude:2026-review"}}} {
		if err := w.checkChats(e); err != nil {
			t.Errorf("%s：%v", e.ID, err)
		}
	}
	w.chats[chat] = errPast // 確定受限的，原本就引用它也不行
	if err := w.checkChats(kept.Entry); !errors.Is(err, errPast) {
		t.Errorf("確定受限的對話：%v", err)
	}
}
