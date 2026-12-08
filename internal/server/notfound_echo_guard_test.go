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
	case *ast.BasicLit:
		return m.Kind != token.STRING
	case *ast.ParenExpr:
		return messageEchoesPath(m.X)
	case *ast.BinaryExpr:
		if m.Op != token.ADD {
			return true
		}
		return messageEchoesPath(m.X) || messageEchoesPath(m.Y)
	case *ast.CallExpr:
		name, ok := redactCallName(m)
		return !ok || !strings.HasPrefix(name, "redact")
	}
	return true
}

func notFoundMessageArg(call *ast.CallExpr) (msg ast.Expr, strict bool, ok bool) {
	if len(call.Args) < 3 {
		return nil, false, false
	}
	fun, ok := call.Fun.(*ast.Ident)
	if !ok {
		return nil, false, false
	}
	switch fun.Name {
	case "writeErr":
		if len(call.Args) != 3 {
			return nil, false, false
		}
		return call.Args[2], true, true
	case "writeStatus":
		if len(call.Args) != 5 {
			return nil, false, false
		}
		return call.Args[3], false, true
	}
	return nil, false, false
}

func TestNotFoundMessagesDoNotEchoPath(t *testing.T) {
	violations := []string{}
	for _, src := range coordSourceFiles(t) {
		fset := src.fset
		ast.Inspect(src.file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) < 3 || !notFoundStatusArg(call.Args[1]) {
				return true
			}
			msg, strict, ok := notFoundMessageArg(call)
			if !ok {
				return true
			}
			if !(strict && messageEchoesPath(msg)) && !coordMentionsRawURL(msg) {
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
