package archtest

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/guardtest"
)

const (
	goroutineMarker   = "goroutine-owner:"
	minGoroutineSites = 30
)

func isRunGuarded(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "RunGuarded" {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == "logging"
}

func hasOwnerMarker(line string) bool {
	i := strings.Index(line, goroutineMarker)
	if i < 0 {
		return false
	}
	return strings.TrimSpace(line[i+len(goroutineMarker):]) != ""
}

func scanGoroutineOwners(files []guardtest.Source) (sites int, bad []string) {
	for _, f := range files {
		fset := token.NewFileSet()
		parsed, err := parser.ParseFile(fset, f.Path, f.Body, parser.SkipObjectResolution)
		if err != nil {
			bad = append(bad, fmt.Sprintf("%s: 解析失败 %v", f.Path, err))
			continue
		}
		lines := strings.Split(f.Body, "\n")
		ast.Inspect(parsed, func(n ast.Node) bool {
			stmt, ok := n.(*ast.GoStmt)
			if !ok {
				return true
			}
			sites++
			if isRunGuarded(stmt.Call) {
				return true
			}
			line := fset.Position(stmt.Pos()).Line
			if line >= 1 && line <= len(lines) && hasOwnerMarker(lines[line-1]) {
				return true
			}
			bad = append(bad, fmt.Sprintf("%s:%d 自起 goroutine 没有归属者：要么 go logging.RunGuarded(...)，要么同一行写 // %s <收尾等待点>（#1174）",
				f.Path, line, goroutineMarker))
			return true
		})
	}
	return sites, bad
}

func TestGoroutinesHaveOwner(t *testing.T) {
	sites, bad := scanGoroutineOwners(guardtest.Scan(t))
	if sites < minGoroutineSites {
		t.Fatalf("只扫到 %d 个自起 goroutine（下限 %d）：扫描面坏了", sites, minGoroutineSites)
	}
	if len(bad) > 0 {
		for _, msg := range bad {
			t.Error(msg)
		}
		return
	}
	t.Logf("自起 goroutine %d 个，全部有归属者", sites)
}

func TestGoroutineOwnerGuardCriteria(t *testing.T) {
	cases := []struct {
		name string
		body string
		bad  int
	}{
		{"裸 go func", "package p\n\nfunc f() {\n\tgo func() {}()\n}\n", 1},
		{"生产调用无标记", "package p\n\nfunc f() {\n\tgo worker()\n}\n", 1},
		{"RunGuarded", "package p\n\nimport \"example/logging\"\n\nfunc f() {\n\tgo logging.RunGuarded(nil, \"x\", func() {})\n}\n", 0},
		{"带归属者标记", "package p\n\nfunc f() {\n\tgo worker() // goroutine-owner: Run (wg.Wait)\n}\n", 0},
		{"标记但没有理由", "package p\n\nfunc f() {\n\tgo worker() // goroutine-owner:\n}\n", 1},
		{"多行闭包的首行带标记", "package p\n\nfunc f() {\n\tgo func() { // goroutine-owner: Run (wg.Wait)\n\t\tworker()\n\t}()\n}\n", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, bad := scanGoroutineOwners([]guardtest.Source{{Path: "fixture.go", Body: c.body}})
			if len(bad) != c.bad {
				t.Fatalf("%s: 命中 %d 条（期望 %d）：%v", c.name, len(bad), c.bad, bad)
			}
		})
	}
}
