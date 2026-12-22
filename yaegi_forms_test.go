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
