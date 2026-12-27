package jobs

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// unheard are the calls in a file whose answer nobody takes: of Phase and Here, which say that
// the step after them must not begin.
func unheard(file *ast.File) (calls []*ast.CallExpr) {
	take := func(e ast.Expr) {
		call, ok := e.(*ast.CallExpr)
		if !ok {
			return
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok && (sel.Sel.Name == "Phase" && len(call.Args) == 1 || sel.Sel.Name == "Here" && len(call.Args) == 0) {
			calls = append(calls, call)
		}
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.ExprStmt:
			take(n.X)
		case *ast.DeferStmt:
			take(n.Call)
		case *ast.GoStmt:
			take(n.Call)
		case *ast.AssignStmt:
			if id, ok := n.Lhs[0].(*ast.Ident); ok && id.Name == "_" && len(n.Lhs) == 1 {
				take(n.Rhs[0])
			}
		}
		return true
	})
	return calls
}

// Every job takes the answer of each check of its place. A check whose answer is dropped is
// none.
func TestNoAnswerOfACheckIsDropped(t *testing.T) {
	files := token.NewFileSet()
	sample, err := parser.ParseFile(files, "sample.go", `package sample
func f(run *Run) error {
	run.Phase("dropped")
	_ = run.Here()
	defer run.Here()
	other.Phase()
	if err := run.Phase("taken"); err != nil { return err }
	return run.Here()
}`, 0)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(unheard(sample)); n != 3 {
		t.Fatalf("the check finds %d dropped answers in the sample, want 3", n)
	}
	read := 0
	for _, root := range []string{"..", "../../cmd"} {
		err := filepath.WalkDir(root, func(path string, e fs.DirEntry, err error) error {
			if err != nil || e.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			file, err := parser.ParseFile(files, path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			read++
			for _, call := range unheard(file) {
				t.Errorf("%s: the answer is dropped", files.Position(call.Pos()))
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if read < 50 {
		t.Fatalf("read %d files", read)
	}
}
