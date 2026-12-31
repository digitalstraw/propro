package analyzer

import (
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"strings"
	"sync"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/inspector"
)

const (
	metaName          = "propro"
	metaDoc           = "Detects writes to exported fields of protected structs outside methods"
	metaURL           = "github.com/digitalstraw/propro"
	entityListVarName = "EntityList"

	// These must be identical to golangci-lint repo config keys.
	entityListFilesArg = "entityListFiles"
	structsArg         = "structs"
)

var (
	StructsArgValue     string
	EntityFilesArgValue string
	EntityFiles         []string
	Structs             []string

	ProtectedStructsMap map[string]bool
	protectAllStructs   bool
	cfg                 map[string]any

	ErrNotInspectAnalyzer = errors.New("inspect analyzer result is not *inspector.Inspector")

	flagSet flag.FlagSet

	initOnce sync.Once
)

func init() {
	flagSet.StringVar(&EntityFilesArgValue, entityListFilesArg, "", "Comma-separated list of paths to files listing protected structs")
	flagSet.StringVar(&StructsArgValue, structsArg, "", "Comma-separated list of protected structs")
}

func NewAnalyzer(inputCfg map[string]any) *analysis.Analyzer {
	cfg = inputCfg

	return &analysis.Analyzer{
		Name:     metaName,
		Doc:      metaDoc,
		URL:      metaURL,
		Requires: []*analysis.Analyzer{inspect.Analyzer},
		Flags:    flagSet,
		Run:      run,
	}
}

func run(pass *analysis.Pass) (any, error) {
	setUpFromInput()

	// Per-pass state: golangci-lint calls run for many packages in parallel, so nothing
	// written during a pass may live at package level (forge#846).
	reported := map[string]bool{}
	aliasMap := map[types.Object]*ast.SelectorExpr{}

	insp, ok := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector)
	if !ok {
		return nil, ErrNotInspectAnalyzer
	}

	inNodes := []ast.Node{
		(*ast.AssignStmt)(nil),
		(*ast.IncDecStmt)(nil),
		(*ast.CallExpr)(nil),
	}

	insp.Preorder(inNodes, func(n ast.Node) {
		switch node := n.(type) {
		case *ast.AssignStmt:
			handleAssignStmt(pass, node, aliasMap, reported)
		case *ast.IncDecStmt:
			handleIncDecStmt(pass, node, aliasMap, reported)
		case *ast.CallExpr:
			handleCallExpr(pass, node, aliasMap)
		}
	})

	return nil, nil
}

// setUpFromInput initializes EntityFiles and Structs from cfg or CLI, then builds ProtectedStructsMap.
// run() may be invoked concurrently per package (e.g. under golangci-lint); sync.Once keeps
// initialization race-free and single-shot so the global slices don't grow across packages.
func setUpFromInput() {
	initOnce.Do(func() {
		tryInitFromCfg()
		if len(EntityFiles) == 0 && len(Structs) == 0 {
			tryInitFromCLI()
		}
		buildProtectedStructMap()
	})
}

func tryInitFromCfg() {
	switch v := cfg[entityListFilesArg].(type) {
	case []string:
		EntityFiles = append(EntityFiles, v...)
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && s != "" {
				EntityFiles = append(EntityFiles, s)
			}
		}
	}
	if v, ok := cfg[structsArg].([]string); ok && len(v) > 0 {
		Structs = append(Structs, v...)
	}
}

// tryInitFromCLI initializes EntityFiles and Structs from CLI flags.
func tryInitFromCLI() {
	entityListFilesFlag := flagSet.Lookup(entityListFilesArg)
	if entityListFilesFlag != nil && entityListFilesFlag.Value.String() != "" {
		for _, part := range strings.Split(entityListFilesFlag.Value.String(), ",") {
			part = strings.TrimSpace(part)
			if part != "" {
				EntityFiles = append(EntityFiles, part)
			}
		}
	}

	structsFlag := flagSet.Lookup(structsArg)
	if structsFlag != nil && structsFlag.Value.String() != "" {
		parts := strings.Split(structsFlag.Value.String(), ",")
		for _, part := range parts {
			part = strings.TrimSpace(part)
			if part != "" {
				Structs = append(Structs, part)
			}
		}
	}
}

// buildProtectedStructMap populates ProtectedStructsMap and sets protectAllStructs when empty.
func buildProtectedStructMap() {
	ProtectedStructsMap = make(map[string]bool)

	for _, file := range EntityFiles {
		file = strings.TrimSpace(file)
		if file == "" {
			continue
		}
		for k := range loadEntityList(file) {
			ProtectedStructsMap[k] = true
		}
	}

	for _, s := range Structs {
		s = strings.TrimSpace(s)
		if s != "" {
			ProtectedStructsMap[s] = true
		}
	}

	if len(ProtectedStructsMap) == 0 {
		protectAllStructs = true
	}
}

// loadEntityList reads a file containing a var EntityList = []Type{...}.
func loadEntityList(filePath string) map[string]bool {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filePath, nil, parser.AllErrors)
	if err != nil {
		return map[string]bool{}
	}

	out := map[string]bool{}

	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.VAR {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok || len(vs.Names) == 0 || vs.Names[0].Name != entityListVarName {
				continue
			}
			for _, v := range vs.Values {
				cl, ok := v.(*ast.CompositeLit)
				if !ok {
					continue
				}
				for _, elt := range cl.Elts {
					if name := extractTypeName(elt); name != "" {
						out[name] = true
					}
				}
			}
		}
	}
	return out
}

// handleAssignStmt processes assignments and checks mutations.
func handleAssignStmt(
	pass *analysis.Pass, node *ast.AssignStmt, aliasMap map[types.Object]*ast.SelectorExpr, reported map[string]bool,
) {
	trackAlias(pass, node, aliasMap)
	for _, lhs := range node.Lhs {
		if sel := resolveMutationTarget(pass, lhs, aliasMap); sel != nil {
			handleSelectorMutation(pass, sel, reported)
		}
	}
}

// handleIncDecStmt handles ++/-- operations.
func handleIncDecStmt(
	pass *analysis.Pass, node *ast.IncDecStmt, aliasMap map[types.Object]*ast.SelectorExpr, reported map[string]bool,
) {
	if sel := resolveMutationTarget(pass, node.X, aliasMap); sel != nil {
		handleSelectorMutation(pass, sel, reported)
	}
}

// handleCallExpr tracks argument aliases in function calls.
func handleCallExpr(pass *analysis.Pass, node *ast.CallExpr, aliasMap map[types.Object]*ast.SelectorExpr) {
	fnType := pass.TypesInfo.TypeOf(node.Fun)
	sig, ok := fnType.(*types.Signature)
	if !ok {
		return
	}
	for idx, arg := range node.Args {
		if sel := unwrapSelectorExpr(arg); sel != nil && idx < sig.Params().Len() {
			param := sig.Params().At(idx)
			aliasMap[param] = sel
		}
	}
}

// trackAlias captures simple aliasing like: x := &e.Field.
func trackAlias(pass *analysis.Pass, node *ast.AssignStmt, aliasMap map[types.Object]*ast.SelectorExpr) {
	if len(node.Lhs) != 1 || len(node.Rhs) != 1 {
		return
	}
	lhsIdent, ok := node.Lhs[0].(*ast.Ident)
	if !ok {
		return
	}
	unary, ok := node.Rhs[0].(*ast.UnaryExpr)
	if !ok || unary.Op != token.AND {
		return
	}
	sel := unwrapSelectorExpr(unary.X)
	if sel == nil {
		return
	}
	if obj := pass.TypesInfo.ObjectOf(lhsIdent); obj != nil {
		aliasMap[obj] = sel
	}
}

// resolveMutationTarget centralizes all ways an expression can represent a mutation target.
func resolveMutationTarget(pass *analysis.Pass, expr ast.Expr, aliasMap map[types.Object]*ast.SelectorExpr) *ast.SelectorExpr {
	// Direct selector: e.Field or parentheses/star/unary wrapping
	if sel := unwrapSelectorExpr(expr); sel != nil {
		return sel
	}

	// star of ident: *x or ident itself (for IncDec with x)
	switch e := expr.(type) {
	case *ast.StarExpr:
		if id, ok := e.X.(*ast.Ident); ok {
			if obj := pass.TypesInfo.ObjectOf(id); obj != nil {
				return aliasMap[obj]
			}
		}
	case *ast.Ident:
		if obj := pass.TypesInfo.ObjectOf(e); obj != nil {
			return aliasMap[obj]
		}
	}
	return nil
}

// handleSelectorMutation validates selector and reports if it's a forbidden mutation.
func handleSelectorMutation(pass *analysis.Pass, sel *ast.SelectorExpr, reported map[string]bool) {
	structName, fieldName, protectionViolated := guardProtectedFieldMutation(pass, sel)
	if !protectionViolated {
		return
	}
	reportIssue(pass, reported, sel.Pos(), structName, fieldName)
}

// guardProtectedFieldMutation does the heavy checks: exported, protected struct, embedded, method.
func guardProtectedFieldMutation(pass *analysis.Pass, sel *ast.SelectorExpr) (structName, fieldName string, protectionViolated bool) {
	if pass.TypesInfo == nil || sel == nil {
		return "", "", false
	}

	fieldName = sel.Sel.Name
	if !ast.IsExported(fieldName) {
		return "", "", false
	}

	typ := pass.TypesInfo.TypeOf(sel.X)
	if typ == nil {
		return "", "", false
	}

	base := deref(typ)
	named, ok := base.(*types.Named)
	if !ok {
		return "", "", false
	}
	structName = named.Obj().Name()

	if !protectAllStructs && !ProtectedStructsMap[structName] {
		return "", "", false
	}

	if isUnprotectedEmbeddedField(pass, sel) {
		return "", "", false
	}

	if insideStructMethod(pass, sel.Pos(), structName) {
		return "", "", false
	}

	return structName, fieldName, true
}

// deref peels pointer types to get the base type.
func deref(t types.Type) types.Type {
	for {
		if p, ok := t.(*types.Pointer); ok {
			t = p.Elem()
			continue
		}
		return t
	}
}

// insideStructMethod checks if the position is inside a method of the given struct.
func insideStructMethod(pass *analysis.Pass, pos token.Pos, structName string) bool {
	fn := findEnclosingFunc(pass, pos)
	if fn == nil || fn.Recv == nil {
		return false
	}
	for _, recv := range fn.Recv.List {
		if isSameStructType(pass.TypesInfo.TypeOf(recv.Type), structName) {
			return true
		}
	}
	return false
}

// findEnclosingFunc finds the function declaration enclosing the given position.
func findEnclosingFunc(pass *analysis.Pass, pos token.Pos) *ast.FuncDecl {
	for _, file := range pass.Files {
		var found *ast.FuncDecl
		ast.Inspect(file, func(n ast.Node) bool {
			if f, ok := n.(*ast.FuncDecl); ok {
				if f.Pos() <= pos && pos <= f.End() {
					found = f
				}
			}
			return true
		})
		if found != nil {
			return found
		}
	}
	return nil
}

// isSameStructType checks if the type matches the named struct.
func isSameStructType(t types.Type, structName string) bool {
	return namedTypeName(deref(t)) == structName
}

// namedTypeName returns the name of the named type, or empty string.
func namedTypeName(t types.Type) string {
	if n, ok := t.(*types.Named); ok {
		return n.Obj().Name()
	}
	return ""
}

// isUnprotectedEmbeddedField exempts embeddings unless they hold a protected struct.
func isUnprotectedEmbeddedField(pass *analysis.Pass, sel *ast.SelectorExpr) bool {
	selection := pass.TypesInfo.Selections[sel]
	if selection == nil {
		return false
	}

	field, ok := selection.Obj().(*types.Var)
	if !ok || !field.Embedded() {
		return false
	}

	base := types.Unalias(deref(types.Unalias(field.Type())))
	if _, ok := base.Underlying().(*types.Struct); !ok {
		return true
	}

	return !protectAllStructs && !ProtectedStructsMap[namedTypeName(base)]
}

// reportIssue reports the forbidden mutation if not already reported in this pass.
func reportIssue(pass *analysis.Pass, reported map[string]bool, pos token.Pos, structName, fieldName string) {
	key := fmt.Sprintf("%s.%s.%d", structName, fieldName, pos)
	if reported[key] {
		return
	}
	reported[key] = true

	pass.Reportf(pos, "assignment to exported field %s.%s is forbidden outside its methods", structName, fieldName)
}

// extractTypeName extracts the type name from an expression.
func extractTypeName(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.CompositeLit:
		return extractTypeName(e.Type)
	case *ast.UnaryExpr:
		// &Type{}
		return extractTypeName(e.X)
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return e.Sel.Name
	}
	return ""
}

// unwrapSelectorExpr peels parentheses, pointer and address-of to find selector expressions.
func unwrapSelectorExpr(expr ast.Expr) *ast.SelectorExpr {
	switch e := expr.(type) {
	case *ast.SelectorExpr:
		return e
	case *ast.ParenExpr:
		return unwrapSelectorExpr(e.X)
	case *ast.StarExpr:
		return unwrapSelectorExpr(e.X)
	case *ast.UnaryExpr:
		if e.Op == token.AND {
			return unwrapSelectorExpr(e.X)
		}
	}
	return nil
}
