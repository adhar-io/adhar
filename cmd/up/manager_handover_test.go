package up

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
)

// A bootstrap manager that exits with an error must still hand the platform to
// the adhar-controlplane manager: returning first leaves a cluster that nothing
// reconciles or autoscales (Civo, 2026-12-13: no adhar-controller-manager, pods
// Pending on memory). So no `return` may sit between the wait for the
// bootstrap manager and the install.
func TestAFailedBootstrapStillHandsOverToTheInClusterManager(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "bootstrap.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var wait, install token.Pos
	var returns []token.Pos
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.UnaryExpr:
			if id, ok := x.X.(*ast.Ident); ok && x.Op == token.ARROW && id.Name == "exitCh" && wait == token.NoPos {
				wait = x.Pos()
			}
		case *ast.CallExpr:
			if sel, ok := x.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "EnsureControllerManager" {
				install = x.Pos()
			}
		case *ast.ReturnStmt:
			returns = append(returns, x.Pos())
		}
		return true
	})
	if wait == token.NoPos || install == token.NoPos || install < wait {
		t.Fatalf("expected the wait on exitCh (%v) before EnsureControllerManager (%v)", wait, install)
	}
	for _, r := range returns {
		if r > wait && r < install {
			p := fset.Position(r)
			t.Errorf("bootstrap.go:%d returns between the bootstrap manager's exit and the in-cluster manager install; a failed bootstrap then leaves the platform with no controller", p.Line)
		}
	}
	b, err := os.ReadFile("bootstrap.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "mgrErr != nil && !isShutdownError(mgrErr)") {
		t.Error("the bootstrap manager's error must still fail the run after the hand-over")
	}
}
