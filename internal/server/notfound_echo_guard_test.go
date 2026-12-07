package server

import (
	"go/ast"
	"go/token"
	"strings"
	"testing"
)

func notFoundStatusArg(expr ast.Expr) bool {
	if lit, ok := expr.(*ast.BasicLit); ok {
		return lit.Kind == token.INT && lit.Value == "404"
	}
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == "http" && sel.Sel.Name == "StatusNotFound"
}

func redactCallName(expr ast.Expr) (string, bool) {
	call, ok := expr.(*ast.CallExpr)
	if !ok {
		return "", false
	}
	switch fun := call.Fun.(type) {
	case *ast.Ident:
		return fun.Name, true
	case *ast.SelectorExpr:
		return fun.Sel.Name, true
	}
	return "", false
}

func messageEchoesPath(expr ast.Expr) bool {
	switch m := expr.(type) {
	case *ast.BinaryExpr:
		if m.Op != token.ADD {
			return false
		}
		if _, ok := m.X.(*ast.BasicLit); !ok {
			name, isCall := redactCallName(m.X)
			if !isCall || !strings.HasPrefix(name, "redact") {
				return true
			}
		}
		if _, ok := m.Y.(*ast.BasicLit); !ok {
			name, isCall := redactCallName(m.Y)
			if !isCall || !strings.HasPrefix(name, "redact") {
				return true
			}
		}
		return false
	case *ast.CallExpr:
		sel, ok := m.Fun.(*ast.SelectorExpr)
		if !ok {
			return false
		}
		pkg, ok := sel.X.(*ast.Ident)
		return ok && pkg.Name == "fmt" && (sel.Sel.Name == "Sprintf" || sel.Sel.Name == "Sprint")
	}
	return false
}

func TestNotFoundMessagesDoNotEchoPath(t *testing.T) {
	violations := []string{}
	for _, src := range coordSourceFiles(t) {
		fset := src.fset
		ast.Inspect(src.file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) != 3 {
				return true
			}
			fun, ok := call.Fun.(*ast.Ident)
			if !ok || fun.Name != "writeErr" || !notFoundStatusArg(call.Args[1]) {
				return true
			}
			if !messageEchoesPath(call.Args[2]) {
				return true
			}
			pos := fset.Position(call.Pos())
			violations = append(violations, pos.String())
			return true
		})
	}
	if len(violations) > 0 {
		t.Fatalf("404 文案不许拼接请求路径段（#958/#589：路径里可能带客户端凭据，回显等于再泄一次）: %v", violations)
	}
}
