package traefikllmgateway

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Compiled tests cannot see these Yaegi faults, so this audit refuses the forms in the source:
//   - A comma-ok miss writes only ok. In a loop, := reuses the variable, so the value of an
//     earlier iteration stays. Plain = keeps whatever the target already holds.
//   - A package function or a literal with named results sees the values of its previous call.
//   - A closure shares one loop variable between all iterations.
func TestYaegiUnsafeForms(t *testing.T) {
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)

	fset := token.NewFileSet()
	var found []string
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		require.NoError(t, err)
		found = append(found, yaegiFaults(fset, file)...)
	}
	assert.Empty(t, found, "%d sites:\n%s", len(found), strings.Join(found, "\n"))
}

func TestYaegiFaults(t *testing.T) {
	tests := []struct {
		name string
		body string
		want int
	}{
		{"assert in range", `for _, x := range xs { v, ok := x.(string); use(v, ok) }`, 1},
		{"map in for", `for { v, _ := m["k"]; use(v) }`, 1},
		{"receive in loop", `for { v, ok := <-ch; use(v, ok) }`, 1},
		{"if init", `for { if v, ok := m["k"]; ok { use(v) } }`, 1},
		{"switch init", `for { switch v, ok := m["k"]; { case ok: use(v) } }`, 1},
		{"closure in loop", `for { func() { v, _ := m["k"]; use(v) }() }`, 1},
		{"var with value", `for { var v, ok = m["k"]; use(v, ok) }`, 1},
		{"outer target", `var v string; for _, x := range xs { v, _ = x.(string) }; use(v)`, 1},
		{"preset target", `var v string; v = "a"; v, _ = m["k"]; use(v)`, 1},
		{"field target", `var s struct{ a string }; s.a, _ = m["k"]; use(s)`, 1},
		{"redeclared", `v := "a"; v, ok := m["k"]; use(v, ok)`, 1},
		{"range var capture", `for _, x := range xs { fs = append(fs, func() { use(x) }) }`, 1},
		{"for var capture", `for i := 0; i < 2; i++ { fs = append(fs, func() { use(i) }) }`, 1},
		{"named results literal", `f := func() (v string) { return }; use(f)`, 1},

		{"outside loops", `v, ok := m["k"]; use(v, ok)`, 0},
		{"blank value", `for { _, ok := m["k"]; use(ok) }`, 0},
		{"declared in loop", `for { var v string; var ok bool; v, ok = m["k"]; use(v, ok) }`, 0},
		{"single value", `for { v := m["k"]; use(v) }`, 0},
		{"body copy capture", `for _, x := range xs { y := x; fs = append(fs, func() { use(y) }) }`, 0},
		{"explicit named results", `f := func() (v string) { return "a" }; use(f)`, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, "p.go", "package p\nfunc f() {\n"+tc.body+"\n}", 0)
			require.NoError(t, err)
			assert.Len(t, yaegiFaults(fset, file), tc.want)
		})
	}
}

func yaegiFaults(fset *token.FileSet, file *ast.File) []string {
	var found []string
	report := func(at ast.Node, what string) {
		p := fset.Position(at.Pos())
		found = append(found, p.String()+": "+what)
	}
	var stack []ast.Node
	ast.Inspect(file, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		switch s := n.(type) {
		case *ast.AssignStmt:
			if len(s.Lhs) == 2 && len(s.Rhs) == 1 && isCommaOk(s.Rhs[0]) && !isBlank(s.Lhs[0]) {
				if what := commaOkFault(s, stack); what != "" {
					report(s, what)
				}
			}
		case *ast.ValueSpec:
			if len(s.Names) == 2 && len(s.Values) == 1 && isCommaOk(s.Values[0]) && s.Names[0].Name != "_" && inLoop(stack) {
				report(s, "comma-ok var declaration in a loop")
			}
		case *ast.RangeStmt:
			if s.Tok == token.DEFINE {
				for _, id := range captured(s.Body, s.Key, s.Value) {
					report(id, "closure captures loop variable "+id.Name)
				}
			}
		case *ast.ForStmt:
			if init, ok := s.Init.(*ast.AssignStmt); ok && init.Tok == token.DEFINE {
				for _, id := range captured(s.Body, init.Lhs...) {
					report(id, "closure captures loop variable "+id.Name)
				}
			}
		case *ast.FuncDecl:
			if s.Recv == nil && s.Body != nil && usesNamedResults(s.Type, s.Body) {
				report(s, "function relies on named results: "+s.Name.Name)
			}
		case *ast.FuncLit:
			if usesNamedResults(s.Type, s.Body) {
				report(s, "function literal relies on named results")
			}
		}
		stack = append(stack, n)
		return true
	})
	return found
}

func isCommaOk(e ast.Expr) bool {
	switch x := ast.Unparen(e).(type) {
	case *ast.TypeAssertExpr, *ast.IndexExpr:
		return true
	case *ast.UnaryExpr:
		return x.Op == token.ARROW
	}
	return false
}

func isBlank(e ast.Expr) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == "_"
}

func inLoop(stack []ast.Node) bool {
	for _, n := range stack {
		switch n.(type) {
		case *ast.ForStmt, *ast.RangeStmt:
			return true
		}
	}
	return false
}

// scopeOf returns the innermost loop or function body around a node.
func scopeOf(stack []ast.Node) ast.Node {
	for i := len(stack) - 1; i >= 0; i-- {
		switch stack[i].(type) {
		case *ast.ForStmt, *ast.RangeStmt, *ast.FuncLit, *ast.FuncDecl:
			return stack[i]
		}
	}
	return nil
}

func commaOkFault(s *ast.AssignStmt, stack []ast.Node) string {
	id, isIdent := s.Lhs[0].(*ast.Ident)
	if s.Tok == token.DEFINE {
		if inLoop(stack) {
			return "comma-ok := in a loop"
		}
		if isIdent && id.Obj != nil && id.Obj.Decl != s {
			return "comma-ok := reuses a variable"
		}
		return ""
	}
	if !isIdent || id.Obj == nil {
		return "comma-ok = to a target that is not a local variable"
	}
	spec, ok := id.Obj.Decl.(*ast.ValueSpec)
	if !ok || len(spec.Values) != 0 {
		return "comma-ok = to a variable without a fresh var declaration"
	}
	scope := scopeOf(stack)
	if scope == nil || spec.Pos() < scope.Pos() || spec.End() > scope.End() {
		return "comma-ok = to a variable declared outside the loop"
	}
	written := false
	ast.Inspect(scope, func(n ast.Node) bool {
		if a, ok := n.(*ast.AssignStmt); ok && a.Pos() > spec.Pos() && a.Pos() < s.Pos() {
			for _, l := range a.Lhs {
				if other, ok := l.(*ast.Ident); ok && other.Obj == id.Obj {
					written = true
				}
			}
		}
		return !written
	})
	if written {
		return "comma-ok = to a variable that already holds a value"
	}
	return ""
}

// captured returns the uses of the loop variables inside closures of the loop body.
func captured(body *ast.BlockStmt, vars ...ast.Expr) []*ast.Ident {
	loopVars := map[*ast.Object]bool{} //nolint:staticcheck // parser resolution is enough for local variables
	for _, v := range vars {
		if id, ok := v.(*ast.Ident); ok && id.Name != "_" && id.Obj != nil {
			loopVars[id.Obj] = true
		}
	}
	var uses []*ast.Ident
	ast.Inspect(body, func(n ast.Node) bool {
		lit, ok := n.(*ast.FuncLit)
		if !ok {
			return true
		}
		ast.Inspect(lit.Body, func(m ast.Node) bool {
			if id, ok := m.(*ast.Ident); ok && id.Obj != nil && loopVars[id.Obj] {
				uses = append(uses, id)
			}
			return true
		})
		return false
	})
	return uses
}

// usesNamedResults reports a bare return, or any read or write of a named result.
func usesNamedResults(typ *ast.FuncType, body *ast.BlockStmt) bool {
	if typ.Results == nil {
		return false
	}
	named := map[*ast.Object]bool{} //nolint:staticcheck // parser resolution is enough for local variables
	for _, field := range typ.Results.List {
		for _, id := range field.Names {
			if id.Name != "_" && id.Obj != nil {
				named[id.Obj] = true
			}
		}
	}
	if len(named) == 0 {
		return false
	}
	used := false
	ast.Inspect(body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.ReturnStmt:
			used = used || len(x.Results) == 0
		case *ast.Ident:
			used = used || named[x.Obj]
		}
		return !used
	})
	return used
}
