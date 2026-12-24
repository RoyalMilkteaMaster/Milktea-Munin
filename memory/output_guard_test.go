package memory

import (
	"cmp"
	"go/ast"
	"go/build"
	"go/importer"
	"go/token"
	"go/types"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// 記憶庫與索引的內容（位置、識別、範圍、標題、主題、正文）放進 import*.go 與 reading*.go 的輸出以前，都要經過下列其中一個函式。
// 錯誤出口的 conceal 只作為最後一層，不能代替它們。
var outputRules = map[string]string{
	"AccessSettings.place": "位置，設有隔離對象時只列分類", "AccessSettings.known": "已能提供的條目所在的位置",
	"AccessSettings.id": "手寫的識別", "AccessSettings.tags": "手寫的範圍", "AccessSettings.shown": "整筆條目，須先以 offered 判定能否提供",
	"serve": "讀取的最終形式，不能提供時不留下文字", "Access.tell": "啟動訊息的文字",
	"genericTitle": "只由平台名稱與日期組成", "chatsOf": "只回傳符合固定格式的對話識別",
	"projectOf": "只用於辨識這次對話屬於哪一個專案", "Entry.Version": "雜湊", "NewID": "隨機識別", "writer.shown": "同 AccessSettings.shown",
	"writer.known": "逐一經 AccessSettings.known", "writer.otherPlace": "固定文字與經過 AccessSettings.known 的位置",
}

// contentSources 是記憶庫內容的來源，欄位與函式的回傳值都算。經過變數、欄位、參數與其他函式之後仍視為內容。
var contentSources = []string{"ParseDocument", "loadEntries", "markdownFiles", "importedItem.Topic", "importedItem.Scope", "importedItem.Titles"}

// plainContent 是確認過不需要處理的內容，鍵是「所在的函式:運算式」。只略過這一個運算式，同一處輸出的其他內容照常檢查。
// 新增以前須確認它不會說出讀取不提供的內容。
var plainContent = map[string]string{
	"importScan.writeIndexes:e.Sources": "這次新建立的索引，來源只有程式產生的對話識別",
	"writer.add:missingSources":         "只列出這次要保存、而現值沒有的來源，不是現值的內容",
}

// onlyThrough 列出判定只能由哪些函式使用。import*.go 與 reading*.go 另外寫一套時，讀取與匯入就會不一致。
var onlyThrough = map[string][]string{
	"commentStart": {}, "identity": {}, "markedComment": {}, // 有沒有條目註解、內容是否含其他專案的識別，由 ParseDocument 決定
	"loadEntries": {}, "parseText": {}, "parseSections": {}, // 條目只由 ReadMemory、openWriter 與 ParseDocument 取得
	"ParseDocument":        {"ReadResult.collect", "importScan.unreadIndexes", "SetChatScope"}, // 最後一個只用於還原寫入前的檔案
	"misread":              {"indexTopics.title"},                                              // 合併的主題沒有經過 ParseDocument
	"match":                {"ReadResult.collect", "importScan.fits", "ownerScope"},            // 範圍是否適用
	"indexTopics.title":    {"serve"},                                                          // 接上主題之後由 serve 再檢查憑證
	"AccessSettings.shown": {"importScan.related"},                                             // 列出整筆以前須先以 offered 判定
	"AccessSettings.names": {"SetChatScope"},
}

// contentFlow 追蹤一個套件內的記憶庫內容流向哪些輸出。不分先後與分支，因此可能多報，不會因為改變寫法而少報。
// 檔案功能傳回的錯誤不追蹤：它是帶有位置的型別，由 conceal 依型別處理。
type contentFlow struct {
	info    *types.Info
	clean   map[string]string
	plain   map[string]string // 例外，見 plainContent
	used    map[string]bool   // 用到的例外
	bodies  map[types.Object]*ast.FuncDecl
	owner   map[types.Object]string // 欄位所屬的型別
	from    map[types.Object]string // 變數、欄位或參數含有的內容來自哪裡
	returns map[types.Object]string // 函式本身就會傳回內容
	lits    map[types.Object]*ast.FuncLit
	bind    bool
	grown   bool
	in      string
}

// valued 的欄位跟著整個值判斷，因為清理過與原始的條目是相同的型別。其他結構逐欄位判斷。
var valued = []string{"Entry", "StoredEntry", "Found", "Document", "section", "markdown", "Builder", "Buffer"}

func typeName(t types.Type) string {
	for {
		switch at := types.Unalias(t).(type) {
		case *types.Pointer:
			t = at.Elem()
		case *types.Named:
			return at.Obj().Name()
		default:
			return ""
		}
	}
}

// holdsText 表示這個型別的值本身可以帶有內容。valued 以外的結構由各欄位分別判斷，因此不算。
func holdsText(t types.Type, depth int) bool {
	if t == nil || depth > 6 {
		return t != nil
	}
	name := typeName(t)
	if at, ok := t.Underlying().(*types.Struct); ok && !slices.Contains(valued, name) {
		return at.NumFields() == 0
	}
	if types.Identical(t, types.Universe.Lookup("error").Type()) || name == "Time" {
		return false
	}
	switch t := t.Underlying().(type) {
	case *types.Basic:
		return t.Info()&types.IsString != 0 || t.Kind() == types.Byte || t.Kind() == types.Rune
	case *types.Signature:
		return strings.HasPrefix(name, "Seq") // maps.Keys 等逐項傳回內容的函式
	case *types.Pointer:
		return holdsText(t.Elem(), depth+1)
	case *types.Slice:
		return holdsText(t.Elem(), depth+1)
	case *types.Map:
		return holdsText(t.Key(), depth+1) || holdsText(t.Elem(), depth+1)
	}
	return true
}

func (c *contentFlow) mark(o types.Object, from string) {
	if o != nil && from != "" && c.from[o] == "" && holdsText(o.Type(), 0) {
		c.from[o], c.grown = from, true
	}
}

func (c *contentFlow) called(e ast.Expr) types.Object {
	switch e := ast.Unparen(e).(type) {
	case *ast.Ident:
		return c.info.Uses[e]
	case *ast.SelectorExpr:
		return c.info.Uses[e.Sel]
	case *ast.IndexExpr:
		return c.called(e.X)
	}
	return nil
}

func (c *contentFlow) skip(content string) bool {
	key := c.in + ":" + content
	if c.plain[key] != "" {
		c.used[key] = true
	}
	return c.plain[key] != ""
}

// name 是函式或欄位的名稱，含所屬的型別。
func (c *contentFlow) name(o types.Object) string {
	if o == nil {
		return ""
	}
	if f, ok := o.(*types.Func); ok {
		o = f.Origin()
		if of := f.Type().(*types.Signature).Recv(); of != nil {
			return typeName(of.Type()) + "." + f.Name()
		}
	}
	return cmp.Or(c.owner[o], "") + o.Name()
}

// origin 是運算式含有的內容來自哪裡，沒有內容時為空字串。
func (c *contentFlow) origin(e ast.Expr) string {
	if e == nil {
		return ""
	}
	if at, ok := c.info.Types[e]; ok && (at.Value != nil || at.Type != nil && !holdsText(at.Type, 0)) {
		if _, several := at.Type.(*types.Tuple); !several {
			return ""
		}
	}
	any := func(list ...ast.Expr) (from string) {
		for _, e := range list {
			from = cmp.Or(from, c.origin(e))
		}
		return from
	}
	switch e := e.(type) {
	case *ast.ParenExpr:
		return c.origin(e.X)
	case *ast.StarExpr:
		return c.origin(e.X)
	case *ast.UnaryExpr:
		return c.origin(e.X)
	case *ast.TypeAssertExpr:
		return c.origin(e.X)
	case *ast.SliceExpr:
		return c.origin(e.X)
	case *ast.IndexExpr:
		return c.origin(e.X)
	case *ast.KeyValueExpr:
		return any(e.Key, e.Value)
	case *ast.BinaryExpr:
		return any(e.X, e.Y)
	case *ast.Ident:
		return c.from[c.info.Uses[e]]
	case *ast.CompositeLit:
		if _, isStruct := c.info.TypeOf(e).Underlying().(*types.Struct); isStruct && !slices.Contains(valued, typeName(c.info.TypeOf(e))) {
			return "" // 已記在各欄位
		}
		from := ""
		for _, item := range e.Elts {
			if pair, ok := item.(*ast.KeyValueExpr); ok && typeName(c.info.TypeOf(e)) != "" {
				item = pair.Value
			}
			from = cmp.Or(from, c.origin(item))
		}
		return from
	case *ast.SelectorExpr:
		at := c.info.Selections[e]
		if c.skip(types.ExprString(e)) {
			return ""
		}
		if at == nil {
			return c.from[c.info.Uses[e.Sel]]
		}
		if slices.Contains(contentSources, c.name(at.Obj())) {
			return c.in + ":" + types.ExprString(e)
		}
		from := c.from[at.Obj()]
		// 內嵌的條目，例如 match.Path 實際是 match.StoredEntry.Path。
		for t, path := at.Recv(), at.Index(); len(path) > 1; path = path[1:] {
			if p, ok := t.Underlying().(*types.Pointer); ok {
				t = p.Elem()
			}
			field := t.Underlying().(*types.Struct).Field(path[0])
			from = cmp.Or(from, c.from[field])
			t = field.Type()
		}
		if c.origin(e.X) != "" {
			from = cmp.Or(from, c.in+":"+types.ExprString(e))
		}
		return from
	case *ast.CallExpr:
		if c.info.Types[e.Fun].IsType() {
			return any(e.Args...)
		}
		f := c.called(e.Fun)
		name := c.name(f)
		if c.clean[name] != "" || c.skip(name) {
			return ""
		}
		if slices.Contains(contentSources, name) {
			return c.in + ":" + name
		}
		from := any(e.Args...)
		if f, ok := f.(*types.Func); ok {
			from = cmp.Or(from, c.returns[f.Origin()])
		}
		if lit := c.lits[f]; lit != nil {
			from = cmp.Or(from, c.result(lit.Body))
		}
		if method, ok := ast.Unparen(e.Fun).(*ast.SelectorExpr); ok && c.info.Selections[method] != nil && c.origin(method.X) != "" {
			from = cmp.Or(from, c.in+":"+types.ExprString(method))
		}
		return from
	}
	return ""
}

// result 是函式本身傳回的內容，不含其中的匿名函式。
func (c *contentFlow) result(body *ast.BlockStmt) (from string) {
	ast.Inspect(body, func(n ast.Node) bool {
		if back, ok := n.(*ast.ReturnStmt); ok {
			for _, e := range back.Results {
				from = cmp.Or(from, c.origin(e))
			}
		}
		_, inner := n.(*ast.FuncLit)
		return !inner
	})
	return from
}

// put 記下內容放進 to。
func (c *contentFlow) put(to ast.Expr, from string) {
	if from == "" {
		return
	}
	switch to := ast.Unparen(to).(type) {
	case *ast.Ident:
		c.mark(cmp.Or(c.info.Defs[to], c.info.Uses[to]), from)
	case *ast.IndexExpr:
		c.put(to.X, from)
	case *ast.StarExpr:
		c.put(to.X, from)
	case *ast.UnaryExpr:
		c.put(to.X, from)
	case *ast.SliceExpr:
		c.put(to.X, from)
	case *ast.SelectorExpr:
		if slices.Contains(valued, typeName(c.info.TypeOf(to.X))) {
			c.put(to.X, from)
		} else {
			c.mark(c.info.Uses[to.Sel], from)
		}
	}
}

// fields 逐一列出結構常值的欄位與值。
func (c *contentFlow) fields(e *ast.CompositeLit, each func(field *types.Var, value ast.Expr)) {
	t, ok := c.info.TypeOf(e).Underlying().(*types.Struct)
	if !ok {
		return
	}
	for i, item := range e.Elts {
		if pair, ok := item.(*ast.KeyValueExpr); ok {
			if field, ok := c.info.Uses[pair.Key.(*ast.Ident)].(*types.Var); ok {
				each(field, pair.Value)
			}
		} else {
			each(t.Field(i), item)
		}
	}
}

func (c *contentFlow) give(params *ast.FieldList, args []ast.Expr) {
	i := 0
	for _, field := range params.List {
		_, rest := field.Type.(*ast.Ellipsis)
		for _, name := range field.Names {
			for ; i < len(args); i++ {
				c.mark(c.info.Defs[name], c.origin(args[i]))
				if !rest {
					i++
					break
				}
			}
		}
	}
}

func (c *contentFlow) walk(body ast.Node) {
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			for i, to := range n.Lhs {
				value := n.Rhs[min(i, len(n.Rhs)-1)]
				if lit, ok := value.(*ast.FuncLit); ok {
					c.keep(to, lit)
				}
				c.put(to, c.origin(value))
				if at, ok := ast.Unparen(to).(*ast.IndexExpr); ok {
					c.put(at.X, c.origin(at.Index))
				}
			}
		case *ast.ValueSpec:
			for i, to := range n.Names {
				if len(n.Values) > 0 {
					value := n.Values[min(i, len(n.Values)-1)]
					if lit, ok := value.(*ast.FuncLit); ok {
						c.keep(to, lit)
					}
					c.put(to, c.origin(value))
				}
			}
		case *ast.RangeStmt:
			from := c.origin(n.X)
			if n.Key != nil {
				if _, isMap := c.info.TypeOf(n.X).Underlying().(*types.Map); isMap || n.Value == nil {
					c.put(n.Key, from)
				}
			}
			if n.Value != nil {
				c.put(n.Value, from)
			}
		case *ast.CompositeLit:
			if !slices.Contains(valued, typeName(c.info.TypeOf(n))) {
				c.fields(n, func(field *types.Var, value ast.Expr) { c.mark(field, c.origin(value)) })
			}
		case *ast.CallExpr:
			c.call(n)
		}
		return true
	})
}

func (c *contentFlow) keep(to ast.Expr, lit *ast.FuncLit) {
	if name, ok := to.(*ast.Ident); ok {
		if o := cmp.Or(c.info.Defs[name], c.info.Uses[name]); o != nil {
			c.lits[o] = lit
		}
	}
}

func (c *contentFlow) call(e *ast.CallExpr) {
	f := c.called(e.Fun)
	if c.clean[c.name(f)] != "" {
		return
	}
	if lit := c.lits[f]; lit != nil {
		c.give(lit.Type.Params, e.Args)
	}
	from := ""
	method, _ := ast.Unparen(e.Fun).(*ast.SelectorExpr)
	if method != nil && c.info.Selections[method] != nil {
		from = c.origin(method.X)
	}
	for _, arg := range e.Args {
		from = cmp.Or(from, c.origin(arg))
	}
	for _, arg := range e.Args { // 交給其他函式逐筆處理的匿名函式，例如 slices.ContainsFunc
		if lit, ok := arg.(*ast.FuncLit); ok && from != "" {
			for _, field := range lit.Type.Params.List {
				for _, name := range field.Names {
					c.mark(c.info.Defs[name], from)
				}
			}
		}
	}
	at, _ := f.(*types.Func)
	if at == nil {
		return
	}
	if decl := c.bodies[at.Origin()]; decl != nil {
		if c.bind {
			c.give(decl.Type.Params, e.Args)
			if decl.Recv != nil && len(decl.Recv.List[0].Names) > 0 && method != nil {
				c.mark(c.info.Defs[decl.Recv.List[0].Names[0]], c.origin(method.X))
			}
		}
		return
	}
	// 標準程式庫寫入呼叫端的緩衝，例如 b.WriteString(x) 與 fmt.Fprintf(&b, x)。
	if method != nil && c.info.Selections[method] != nil {
		c.put(method.X, from)
	} else if strings.HasPrefix(at.Name(), "Fprint") {
		c.put(e.Args[0], from)
	}
}

func checked(t *testing.T, std types.Importer, files *token.FileSet, trees []*ast.File) *types.Info {
	t.Helper()
	info := &types.Info{Uses: map[*ast.Ident]types.Object{}, Defs: map[*ast.Ident]types.Object{}, Types: map[ast.Expr]types.TypeAndValue{}, Selections: map[*ast.SelectorExpr]*types.Selection{}}
	config := types.Config{Importer: std}
	if _, err := config.Check("memory", files, trees, info); err != nil {
		t.Fatal(err)
	}
	return info
}

// output 是一處放進記憶庫內容的輸出。
type output struct{ at, from, line string }

// contentOutputs 列出 guarded 的檔案中，把記憶庫內容放進錯誤、通知、缺口或公開結果的位置。clean 是可以信任的函式。
func contentOutputs(info *types.Info, files *token.FileSet, trees []*ast.File, guarded func(name string) bool, clean, plain map[string]string) (found []output, used map[string]bool) {
	c := &contentFlow{info: info, clean: clean, plain: plain, used: map[string]bool{}, bodies: map[types.Object]*ast.FuncDecl{}, owner: map[types.Object]string{},
		from: map[types.Object]string{}, returns: map[types.Object]string{}, lits: map[types.Object]*ast.FuncLit{}}
	results := map[string]bool{"WriteResult": true} // 公開的結果
	for _, tree := range trees {
		inside := guarded(files.Position(tree.Pos()).Filename)
		ast.Inspect(tree, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.FuncDecl:
				c.bodies[info.Defs[n.Name]] = n
			case *ast.TypeSpec:
				if s, ok := n.Type.(*ast.StructType); ok {
					if inside && n.Name.IsExported() && !slices.Contains(valued, n.Name.Name) {
						results[n.Name.Name] = true
					}
					for _, field := range s.Fields.List {
						for _, name := range field.Names {
							c.owner[info.Defs[name]] = n.Name.Name + "."
						}
					}
				}
			}
			return true
		})
	}
	// 先找出本身就會傳回內容的函式，再把內容帶進參數。反過來時，共用的小函式會因為其中一個呼叫端而全部被當成內容。
	for _, c.bind = range []bool{false, true} {
		for c.grown = true; c.grown; {
			c.grown = false
			for o, decl := range c.bodies {
				if decl.Body == nil {
					continue
				}
				c.in = c.name(o)
				c.walk(decl.Body)
				if !c.bind && c.clean[c.in] == "" {
					if from := cmp.Or(c.returns[o], c.result(decl.Body)); from != c.returns[o] {
						c.returns[o], c.grown = from, true
					}
				}
			}
			for _, tree := range trees { // 套件層級的變數
				for _, decl := range tree.Decls {
					if group, ok := decl.(*ast.GenDecl); ok {
						c.in = "套件"
						c.walk(group)
					}
				}
			}
		}
	}
	failure := func(t types.Type) bool {
		failed := types.Universe.Lookup("error").Type().Underlying().(*types.Interface)
		return typeName(t) != "" && (types.Implements(t, failed) || types.Implements(types.NewPointer(t), failed))
	}
	for o, decl := range c.bodies {
		if decl.Body == nil || !guarded(files.Position(decl.Pos()).Filename) {
			continue
		}
		c.in = c.name(o)
		report := func(e ast.Expr) {
			from := c.origin(e)
			if s, ok := info.TypeOf(e).Underlying().(*types.Struct); ok && from == "" && !slices.Contains(valued, typeName(info.TypeOf(e))) {
				for field := range s.Fields() { // 整個結構一起放進輸出
					from = cmp.Or(from, c.from[field])
				}
			}
			at := output{c.in, from, files.Position(e.Pos()).String() + " " + types.ExprString(e)}
			if from != "" && !slices.ContainsFunc(found, func(o output) bool { return o.at == c.in && o.line == at.line }) {
				found = append(found, at)
			}
		}
		ast.Inspect(decl.Body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				at := info.Types[n.Fun]
				f := c.called(n.Fun)
				if at.IsType() && failure(at.Type) || f != nil && f.Pkg() != nil && slices.Contains([]string{"fmt.Errorf", "errors.New"}, f.Pkg().Path()+"."+f.Name()) {
					for _, arg := range n.Args {
						report(arg)
					}
				}
			case *ast.CompositeLit:
				if of := info.TypeOf(n); failure(of) || results[typeName(of)] {
					c.fields(n, func(_ *types.Var, value ast.Expr) { report(value) })
				}
			case *ast.AssignStmt:
				for i, to := range n.Lhs {
					for at, ok := ast.Unparen(to), true; ok; {
						var field *ast.SelectorExpr
						if index, isIndex := at.(*ast.IndexExpr); isIndex {
							at = index.X
						} else if field, ok = at.(*ast.SelectorExpr); ok {
							if results[typeName(info.TypeOf(field.X))] {
								report(n.Rhs[min(i, len(n.Rhs)-1)])
							}
							at = field.X
						}
					}
				}
			}
			return true
		})
	}
	slices.SortFunc(found, func(a, b output) int { return cmp.Or(cmp.Compare(a.at, b.at), cmp.Compare(a.line, b.line)) })
	return found, c.used
}

// usesOutside 列出 guarded 的檔案中，only 以外的函式使用的判定。使用不限於呼叫。
func usesOutside(info *types.Info, trees []*ast.File, only map[string][]string) (found []string) {
	c := &contentFlow{info: info}
	for _, tree := range trees {
		for _, decl := range tree.Decls {
			in := "套件"
			if f, ok := decl.(*ast.FuncDecl); ok {
				in = c.name(info.Defs[f.Name])
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				name, ok := n.(*ast.Ident)
				if !ok || info.Uses[name] == nil {
					return true
				}
				used := info.Uses[name]
				if at := used.Parent(); at != nil && (used.Pkg() == nil || at != used.Pkg().Scope()) {
					return true // 區域變數只是同名
				}
				if allowed, limited := only[c.name(used)]; limited && !slices.Contains(allowed, in) {
					found = append(found, in+" 使用 "+c.name(used))
				}
				return true
			})
		}
	}
	slices.Sort(found)
	return slices.Compact(found)
}

func isGuarded(name string) bool {
	name = filepath.Base(name)
	return strings.HasPrefix(name, "import") || strings.HasPrefix(name, "reading")
}

func TestMemoryContentIsJudgedBeforeItIsShown(t *testing.T) {
	folder, err := build.ImportDir(".", 0)
	if err != nil {
		t.Fatal(err)
	}
	files := token.NewFileSet()
	var trees, guarded []*ast.File
	for _, name := range folder.GoFiles {
		tree := parse(t, files, filepath.Join(".", name), nil)
		if trees = append(trees, tree); isGuarded(name) {
			guarded = append(guarded, tree)
		}
	}
	info := checked(t, importer.ForCompiler(files, "source", nil), files, trees)
	found, used := contentOutputs(info, files, trees, isGuarded, outputRules, plainContent)
	for _, o := range found {
		t.Errorf("%s ← %s（%s）：記憶庫的內容沒有經過 outputRules 的函式就放進輸出。確認不會說出讀取不提供的內容時，才加入 plainContent", o.at, o.from, o.line)
	}
	for _, key := range slices.Sorted(maps.Keys(plainContent)) {
		if !used[key] {
			t.Errorf("例外 %s 已經用不到，請移除", key)
		}
	}
	for _, use := range usesOutside(info, guarded, onlyThrough) {
		t.Errorf("%s：這項判定只能由 onlyThrough 列出的函式使用，其他地方須沿用它們的結果", use)
	}
	// 不信任任何函式時列出的就是所有輸出點。數量突然變少表示判斷失效。
	all, _ := contentOutputs(info, files, trees, isGuarded, nil, nil)
	for _, o := range all {
		t.Logf("輸出點 %s ← %s（%s）", o.at, o.from, o.line)
	}
	if len(all) < 20 {
		t.Errorf("只找到 %d 個輸出點", len(all))
	}
	t.Logf("%d 個輸出點，%d 個例外", len(all), len(plainContent))
}

func TestUnjudgedContentIsFoundHoweverItIsWritten(t *testing.T) {
	const top = `package memory
import ("errors"; "fmt"; "slices"; "strings")
type Entry struct{ ID, Title, Body string; Scope []string }
type StoredEntry struct{ Entry; Path string }
type Document struct{ all []Entry }
func ParseDocument(data []byte) *Document { return &Document{} }
func (d *Document) Entries() []Entry { return d.all }
func loadEntries(root string) ([]StoredEntry, error) { return nil, nil }
type importedItem struct{ Topic string; Scope []string; Done bool }
type AccessSettings struct{}
func (AccessSettings) id(id string) string { return id }
func (AccessSettings) place(name string) string { return name }
func (AccessSettings) shown(e StoredEntry) StoredEntry { return e }
type InvalidInput string
func (e InvalidInput) Error() string { return string(e) }
type Restricted struct{ Reason string }
func (e *Restricted) Error() string { return e.Reason }
type Report struct{ Gaps []string; Related []StoredEntry; Count int }
type scan struct{ entries []StoredEntry; report *Report; settings AccessSettings; record map[string]importedItem }
func (s *scan) load() { s.entries, _ = loadEntries("") }
func (s *scan) gap(text string) { s.report.Gaps = append(s.report.Gaps, text) }
func name(e StoredEntry) string { return e.ID }
func same(text string) string { return text }
var _, _, _, _ = errors.New, fmt.Sprint, slices.Sort[[]string], strings.Join
`
	files := token.NewFileSet()
	std := importer.ForCompiler(files, "source", nil)
	for at, c := range map[string]struct {
		body string
		want bool
	}{
		"錯誤中的識別":      {`return fmt.Errorf("條目 %s", s.entries[0].ID)`, true},
		"錯誤中的檔名":      {`for _, e := range s.entries { return errors.New("在 " + e.Path) }; return nil`, true},
		"轉成錯誤型別":      {`return InvalidInput("主題 " + s.record["x"].Topic)`, true},
		"錯誤的欄位":       {`return &Restricted{Reason: strings.Join(s.entries[0].Scope, "、")}`, true},
		"公開結果的欄位":     {`s.report.Related = append(s.report.Related, s.entries[0]); return nil`, true},
		"公開結果的常值":     {`s.report = &Report{Related: s.entries}; return nil`, true},
		"經過變數":        {`e := s.entries[0]; id := e.ID; text := "條目 " + id; return errors.New(text)`, true},
		"經過其他函式的參數":   {`s.gap(s.entries[0].Title); return nil`, true},
		"經過其他函式的回傳值":  {`return errors.New(name(s.entries[0]))`, true},
		"原樣傳回的函式":     {`return errors.New(same(s.entries[0].ID))`, true},
		"經過匿名函式":      {`lost := func(what string) error { return errors.New(what) }; return lost(s.entries[0].ID)`, true},
		"經過另一個結構":     {`type match struct{ StoredEntry; score int }; m := match{s.entries[0], 1}; return errors.New(m.Path)`, true},
		"經過對應表的鍵":     {`found := map[string]bool{}; found[s.entries[0].ID] = true; for id := range found { return errors.New(id) }; return nil`, true},
		"經過緩衝":        {`var b strings.Builder; b.WriteString(s.entries[0].Body); return errors.New(b.String())`, true},
		"寫入緩衝的格式":     {`var b strings.Builder; fmt.Fprintf(&b, "%s", s.entries[0].Body); return errors.New(b.String())`, true},
		"逐筆處理的匿名函式":   {`slices.ContainsFunc(s.entries, func(e StoredEntry) bool { s.gap(e.ID); return true }); return nil`, true},
		"自行解析的檔案":     {`for _, e := range ParseDocument(nil).Entries() { return errors.New(e.Title) }; return nil`, true},
		"只處理其中一個欄位":   {`e := s.entries[0]; e.Path = s.settings.place(e.Path); s.report.Related = append(s.report.Related, e); return nil`, true},
		"放在分支內":       {`text := "固定"; if s.report.Count > 0 { text = s.entries[0].Title }; return errors.New(text)`, true},
		"整個結構一起印出":    {`type match struct{ StoredEntry; score int }; m := match{s.entries[0], 1}; return fmt.Errorf("%v", m)`, true},
		"例外以外的內容":     {`e := s.entries[0]; return fmt.Errorf("%v %s", s.entries[1].Scope, e.ID)`, true},
		"只有例外的內容":     {`return fmt.Errorf("%v", s.entries[1].Scope)`, false},
		"經過處理的識別":     {`return fmt.Errorf("條目 %s", s.settings.id(s.entries[0].ID))`, false},
		"經過處理的整筆":     {`e := s.settings.shown(s.entries[0]); s.report.Related = append(s.report.Related, e); return errors.New(e.Title)`, false},
		"數量":          {`s.report.Count = len(s.entries); return fmt.Errorf("%d 筆", len(s.entries))`, false},
		"只用來判斷":       {`if s.entries[0].Title == "x" { return errors.New("固定文字") }; return nil`, false},
		"同一個結構的其他欄位":  {`return fmt.Errorf("%v", s.record["x"].Done)`, false},
		"檔案功能的錯誤另行處理": {`_, err := loadEntries(s.entries[0].Path); return err`, false},
	} {
		trees := []*ast.File{parse(t, files, "import_x.go", top+"func (s *scan) F() error { "+c.body+" }")}
		info := checked(t, std, files, trees)
		found, _ := contentOutputs(info, files, trees, isGuarded, map[string]string{"AccessSettings.id": "x", "AccessSettings.place": "x", "AccessSettings.shown": "x"}, map[string]string{"scan.F:s.entries[1].Scope": "x"})
		if len(found) > 0 != c.want {
			t.Errorf("%s：找到 %v，預期 %v", at, found, c.want)
		}
	}
	for at, c := range map[string]struct{ body, want string }{
		"直接呼叫":   {`ParseDocument(nil); return nil`, "scan.F 使用 ParseDocument"},
		"先放進變數":  {`read := ParseDocument; read(nil); return nil`, "scan.F 使用 ParseDocument"},
		"方法":     {`s.settings.shown(s.entries[0]); return nil`, "scan.F 使用 AccessSettings.shown"},
		"同名區域變數": {`ParseDocument := func() {}; ParseDocument(); return nil`, ""},
	} {
		trees := []*ast.File{parse(t, files, "import_x.go", top+"func (s *scan) F() error { "+c.body+" }")}
		found := usesOutside(checked(t, std, files, trees), trees, map[string][]string{"ParseDocument": {}, "AccessSettings.shown": {"scan.G"}})
		if got := strings.Join(found, "、"); got != c.want {
			t.Errorf("%s：找到 %q，預期 %q", at, got, c.want)
		}
	}
}
