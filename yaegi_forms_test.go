package traefikllmgateway

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// parallelNilAssigns lists the multi-value assignments with a bare nil on the
// right. Yaegi v0.16.1 panics on them or drops the values without an error.
func parallelNilAssigns(fset *token.FileSet, file *ast.File) []string {
	var found []string
	ast.Inspect(file, func(n ast.Node) bool {
		stmt, ok := n.(*ast.AssignStmt)
		if !ok || len(stmt.Lhs) < 2 {
			return true
		}
		for _, rhs := range stmt.Rhs {
			if id, ok := ast.Unparen(rhs).(*ast.Ident); ok && id.Name == "nil" {
				found = append(found, fset.Position(stmt.Pos()).String())
				break
			}
		}
		return true
	})
	return found
}

func TestParallelNilAssignsDetector(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       int
	}{
		{"struct fields", "s.a, s.b, s.err = x, y(), nil", 1},
		{"variables", "n, e = 1, nil", 1},
		{"define", "a, b := 1, nil", 1},
		{"parenthesised", "a, b = 1, (nil)", 1},
		{"single", "s.err = nil", 0},
		{"call results", "a, err = f(nil)", 0},
		{"no nil", "a, b = 1, 2", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, "x.go", "package x\nfunc f() {\n"+tc.body+"\n}", 0)
			require.NoError(t, err)
			assert.Len(t, parallelNilAssigns(fset, file), tc.want)
		})
	}
}

func TestNoParallelNilAssignInPlugin(t *testing.T) {
	names, err := filepath.Glob("*.go")
	require.NoError(t, err)
	require.NotEmpty(t, names)
	fset := token.NewFileSet()
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		require.NoError(t, err)
		assert.Empty(t, parallelNilAssigns(fset, file), "split the assignment, one statement per value")
	}
}

// contextKeyProblems lists the context keys that Yaegi v0.16.1 can confuse: it matches key types by
// their fields, not by their names, so each key needs fields that no other key has.
func contextKeyProblems(fset *token.FileSet, files []*ast.File) []string {
	forms := map[string]string{}
	for _, file := range files {
		ast.Inspect(file, func(n ast.Node) bool {
			if spec, ok := n.(*ast.TypeSpec); ok {
				if st, ok := spec.Type.(*ast.StructType); ok {
					var form []string
					for _, f := range st.Fields.List {
						form = append(form, types.ExprString(f.Type))
					}
					forms[spec.Name.Name] = strings.Join(form, ";")
				}
			}
			return true
		})
	}
	var found []string
	used := map[string]string{}
	for _, file := range files {
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			var key ast.Expr
			switch {
			case ok && sel.Sel.Name == "WithValue" && len(call.Args) == 3:
				key = call.Args[1]
			case ok && sel.Sel.Name == "Value" && len(call.Args) == 1:
				key = call.Args[0]
			default:
				return true
			}
			lit, ok := key.(*ast.CompositeLit)
			if !ok {
				return true
			}
			name := types.ExprString(lit.Type)
			form, known := forms[name]
			switch other, taken := used[form]; {
			case !known || form == "":
				found = append(found, fset.Position(call.Pos()).String()+": "+name+" is an empty or unknown struct")
			case taken && other != name:
				found = append(found, fset.Position(call.Pos()).String()+": "+name+" has the fields of "+other)
			default:
				used[form] = name
			}
			return true
		})
	}
	return found
}

func TestContextKeyDetector(t *testing.T) {
	for _, tc := range []struct {
		name, decls string
		want        int
	}{
		{"distinct", "type a struct{ _ [1]byte }\ntype b struct{ _ [2]byte }", 0},
		{"empty", "type a struct{}\ntype b struct{ _ [2]byte }", 1},
		{"same fields", "type a struct{ _ [2]byte }\ntype b struct{ _ [2]byte }", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, "x.go", "package x\n"+tc.decls+"\nfunc f() {\nc = context.WithValue(c, a{}, 1)\n_ = c.Value(b{})\n}", 0)
			require.NoError(t, err)
			assert.Len(t, contextKeyProblems(fset, []*ast.File{file}), tc.want)
		})
	}
}

func TestContextKeysAreDistinctUnderYaegi(t *testing.T) {
	names, err := filepath.Glob("*.go")
	require.NoError(t, err)
	fset := token.NewFileSet()
	var files []*ast.File
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		require.NoError(t, err)
		files = append(files, file)
	}
	assert.Empty(t, contextKeyProblems(fset, files), "give each context key a struct with its own [N]byte field")
}
