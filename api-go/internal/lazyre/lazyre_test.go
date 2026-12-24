package lazyre

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestCompilesOnceOnFirstUse(t *testing.T) {
	r := New(`^a(b+)$`)
	if r.re != nil {
		t.Fatal("compiled before use")
	}
	var wg sync.WaitGroup
	got := make([]*regexp.Regexp, 8)
	for i := range got {
		wg.Go(func() { got[i] = r.Get() })
	}
	wg.Wait()
	for _, g := range got {
		if g == nil || g != got[0] {
			t.Fatal("concurrent first uses compiled more than once")
		}
	}
	if m := r.FindStringSubmatch("abb"); len(m) != 2 || m[1] != "bb" {
		t.Fatalf("submatch %q", m)
	}
}

func TestMalformedPatternPanicsOnUse(t *testing.T) {
	r := New(`(`)
	defer func() {
		if recover() == nil {
			t.Fatal("a malformed pattern must panic when used")
		}
	}()
	r.MatchString("x")
}

// TestEveryPatternCompiles compiles the argument of every lazyre.New in the module's
// non-test code, so a malformed pattern fails here rather than at its first match. An
// argument it cannot evaluate must be listed in elsewhere, with the test that covers it.
func TestEveryPatternCompiles(t *testing.T) {
	elsewhere := map[string]int{"internal/injection/rules.go": 1} // injection.TestRulesCompile
	root := filepath.Join("..", "..")
	dirs := map[string][]*ast.File{}
	names := map[*ast.File]string{}
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		names[f] = filepath.ToSlash(rel)
		dirs[filepath.Dir(path)] = append(dirs[filepath.Dir(path)], f)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	compiled := 0
	for _, files := range dirs {
		consts := packageConsts(files)
		for _, f := range files {
			ast.Inspect(f, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || !isLazyNew(call) {
					return true
				}
				pattern, ok := stringValue(call.Args[0], consts, 0)
				if !ok {
					if elsewhere[names[f]]--; elsewhere[names[f]] < 0 {
						t.Errorf("%s: cannot evaluate the pattern; give it a constant one or cover it in its own test", fset.Position(call.Pos()))
					}
					return true
				}
				compiled++
				if _, err := regexp.Compile(pattern); err != nil {
					t.Errorf("%s: %v", fset.Position(call.Pos()), err)
				}
				return true
			})
		}
	}
	if compiled < 100 {
		t.Fatalf("found only %d patterns: the walk no longer sees the module", compiled)
	}
}

func isLazyNew(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "New" || len(call.Args) != 1 {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == "lazyre"
}

// packageConsts maps the package-level constants of files to their expressions.
func packageConsts(files []*ast.File) map[string]ast.Expr {
	out := map[string]ast.Expr{}
	for _, f := range files {
		for _, d := range f.Decls {
			g, ok := d.(*ast.GenDecl)
			if !ok || g.Tok != token.CONST {
				continue
			}
			for _, s := range g.Specs {
				v := s.(*ast.ValueSpec)
				for i, name := range v.Names {
					if i < len(v.Values) {
						out[name.Name] = v.Values[i]
					}
				}
			}
		}
	}
	return out
}

// stringValue evaluates literals, package constants and their concatenation.
func stringValue(e ast.Expr, consts map[string]ast.Expr, depth int) (string, bool) {
	if depth > 16 {
		return "", false
	}
	switch e := e.(type) {
	case *ast.BasicLit:
		s, err := strconv.Unquote(e.Value)
		return s, e.Kind == token.STRING && err == nil
	case *ast.ParenExpr:
		return stringValue(e.X, consts, depth+1)
	case *ast.Ident:
		c, ok := consts[e.Name]
		if !ok {
			return "", false
		}
		return stringValue(c, consts, depth+1)
	case *ast.BinaryExpr:
		x, okX := stringValue(e.X, consts, depth+1)
		y, okY := stringValue(e.Y, consts, depth+1)
		return x + y, okX && okY && e.Op == token.ADD
	}
	return "", false
}
