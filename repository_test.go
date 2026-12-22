package traefikllmgateway

import (
	"bytes"
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testDataConfig decodes a hand-maintained JSON mirror of the .traefik.yml
// testData block — we cannot import a YAML library (stdlib only). The
// mirror is drift-checked against the raw manifest by the assertions below:
// every top-level key and scalar value the mirror encodes must also appear
// in .traefik.yml's raw bytes, so an edit to either side that removes or
// renames a testData field fails this test instead of silently going
// stale.
func testDataConfig(t *testing.T) *Config {
	t.Helper()
	raw, err := os.ReadFile(".traefik.yml")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^testData:`).Match(raw) {
		t.Fatal(".traefik.yml missing testData")
	}

	// Drift check: every top-level key and scalar value referenced by the
	// mirror blob below must appear in the raw manifest bytes.
	mirrorTokens := []string{
		"providers", "groups", "users", "smartRouters", // top-level testData keys
		"openai", "type: openai", "promptCache:", "key: true", "test-key", "gpt-test", "gpt-test-large", // providers.openai
		"auto", "classifier: v2", "name: small", "name: large", "minScore: 400", // smartRouters.auto
		"[openai/gpt-test]", "[openai/gpt-test-large]", // smartRouters.auto tier models
		"decider", "decider-test", "pathBaseUrls", "/v1/decide: http://decider.example.invalid", // providers.decider
		"decision:", "provider: decider", "mode: shadow", // smartRouters.auto.decision
		"default",       // groups.default and users.inline[0].group
		"providers: []", // groups.default.providers — zero-semantic hedge, not bare {}
		"tester",        // users.inline[0].name
		"test-user-key", // users.inline[0].apiKey
	}
	var missing []string
	for _, tok := range mirrorTokens {
		if !bytes.Contains(raw, []byte(tok)) {
			missing = append(missing, tok)
		}
	}
	if len(missing) > 0 {
		t.Fatalf("manifest drift: mirror blob references %v not found in .traefik.yml — update the mirror or the manifest so they match", missing)
	}

	cfg := CreateConfig()
	// mirror of testData, kept in sync by this test living next to the manifest
	blob := `{"providers":{"openai":{"type":"openai","apiKey":"test-key","promptCache":{"key":true},"models":["gpt-test","gpt-test-large"]},
	    "decider":{"type":"openai","apiKey":"test-key","models":["decider-test"],"pathBaseUrls":{"/v1/decide":"http://decider.example.invalid"}}},
	  "smartRouters":{"auto":{"classifier":"v2","decision":{"provider":"decider","mode":"shadow"},"tiers":[
	    {"name":"small","minScore":0,"models":["openai/gpt-test"]},
	    {"name":"large","minScore":400,"models":["openai/gpt-test-large"]}]}},
	  "groups":{"default":{"providers":[]}},
	  "users":{"inline":[{"name":"tester","group":"default","apiKey":"test-user-key"}]}}`
	if err := json.Unmarshal([]byte(blob), cfg); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestNewFromTestData(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	cfg := testDataConfig(t)
	if router := cfg.SmartRouters["auto"]; router == nil || len(router.Tiers) != 2 {
		t.Fatalf("testData must declare the two-tier smart router %q, got %+v", "auto", router)
	}
	if d := cfg.SmartRouters["auto"].Decision; d == nil || d.Provider != "decider" {
		t.Fatalf("testData must declare the decision block, got %+v", d)
	}
	h, err := New(context.Background(), next, cfg, "llmgw")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if h == nil {
		t.Fatal("nil handler")
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/definitely-unknown", nil)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("want 404, got %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("want JSON error envelope, got %q", ct)
	}
}

// copyWorkflowPrepareFixture copies the repository's workflow-prepare.sh and
// version.go into a fresh temp directory and returns that directory. The
// script hardcodes "version.go" relative to its own working directory (see
// workflow-prepare.sh's FILE var), so the test runs it against a throwaway
// copy — never against the tracked version.go, which must keep carrying the
// "0.0.0-dev" sentinel in this package's own source.
func copyWorkflowPrepareFixture(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()

	for _, name := range []string{"workflow-prepare.sh", "version.go"} {
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), src, 0o600); err != nil { //nolint:gosec // G703: name ranges over a fixed literal slice above, not external input; dir is t.TempDir()
			t.Fatalf("write %s: %v", name, err)
		}
	}

	return dir
}

// runWorkflowPrepare runs `bash workflow-prepare.sh` with dir as the working
// directory (the fixture from copyWorkflowPrepareFixture) and env appended
// as extra VAR=value entries. Go's exec.Cmd documents that a later duplicate
// key in Env wins, so entries here override any same-named var inherited
// from the test process.
func runWorkflowPrepare(t *testing.T, dir string, env ...string) (stdout, stderr string, exitCode int) {
	t.Helper()

	cmd := exec.Command("bash", "workflow-prepare.sh")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)

	var out, errOut strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &errOut

	err := cmd.Run()
	if err != nil {
		exitErr, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("run workflow-prepare.sh: %v", err)
		}
		return out.String(), errOut.String(), exitErr.ExitCode()
	}

	return out.String(), errOut.String(), 0
}

func readFixtureVersion(t *testing.T, dir string) string {
	t.Helper()

	got, err := os.ReadFile(filepath.Join(dir, "version.go"))
	if err != nil {
		t.Fatalf("read stamped version.go: %v", err)
	}
	return string(got)
}

func TestWorkflowPrepare(t *testing.T) {
	t.Parallel()

	t.Run("good: stamps VERSION into the const", func(t *testing.T) {
		t.Parallel()
		dir := copyWorkflowPrepareFixture(t)

		stdout, stderr, code := runWorkflowPrepare(t, dir, "VERSION=9.9.9")
		if code != 0 {
			t.Fatalf("exit = %d, want 0; stdout=%s stderr=%s", code, stdout, stderr)
		}

		got := readFixtureVersion(t, dir)
		if !strings.Contains(got, `const pluginVersion = "9.9.9"`) {
			t.Errorf("version.go does not contain the stamped const, got:\n%s", got)
		}
		if strings.Contains(got, `const pluginVersion = "0.0.0-dev"`) {
			t.Errorf("version.go const still carries the dev sentinel after stamping:\n%s", got)
		}
	})

	t.Run("good: strips a leading v from VERSION", func(t *testing.T) {
		t.Parallel()
		dir := copyWorkflowPrepareFixture(t)

		_, stderr, code := runWorkflowPrepare(t, dir, "VERSION=v1.2.3")
		if code != 0 {
			t.Fatalf("exit = %d, want 0; stderr=%s", code, stderr)
		}

		got := readFixtureVersion(t, dir)
		if !strings.Contains(got, `pluginVersion = "1.2.3"`) {
			t.Errorf("leading 'v' not stripped, got:\n%s", got)
		}
	})

	t.Run("edge: no version env leaves the sentinel untouched", func(t *testing.T) {
		t.Parallel()
		dir := copyWorkflowPrepareFixture(t)

		_, _, code := runWorkflowPrepare(t, dir,
			"VERSION=", "VERSION_TAG=", "SEMVER=", "NEW_VERSION=", "RELEASE_VERSION=", "GITHUB_ACTIONS=")
		if code != 0 {
			t.Fatalf("exit = %d, want 0 (no-op) when no version env is set", code)
		}

		got := readFixtureVersion(t, dir)
		if !strings.Contains(got, `pluginVersion = "0.0.0-dev"`) {
			t.Errorf("version.go mutated on a no-op run, got:\n%s", got)
		}
	})

	t.Run("bad: malformed VERSION exits non-zero and leaves the file untouched", func(t *testing.T) {
		t.Parallel()
		dir := copyWorkflowPrepareFixture(t)

		_, stderr, code := runWorkflowPrepare(t, dir, "VERSION=not-a-version")
		if code == 0 {
			t.Fatalf("exit = 0, want non-zero for malformed VERSION")
		}
		if !strings.Contains(stderr, "not semver-shaped") {
			t.Errorf("stderr missing the semver error, got: %s", stderr)
		}

		got := readFixtureVersion(t, dir)
		if !strings.Contains(got, `pluginVersion = "0.0.0-dev"`) {
			t.Errorf("version.go was mutated despite the malformed VERSION, got:\n%s", got)
		}
	})
}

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
