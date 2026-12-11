package store

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"sort"
	"strings"
	"testing"
)

var packageNowCallSites = map[string]int{
	"capability.go":           3,
	"clock.go":                2,
	"config.go":               2,
	"decision.go":             3,
	"emission.go":             1,
	"event.go":                1,
	"graph.go":                1,
	"migrate.go":              1,
	"namespace.go":            1,
	"namespace_credential.go": 3,
	"playbook_tx.go":          1,
	"terminal.go":             1,
}

func countPackageNowCalls(t *testing.T, file string) int {
	t.Helper()
	fset := token.NewFileSet()
	parsed, err := parser.ParseFile(fset, file, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("解析 %s: %v", file, err)
	}
	n := 0
	ast.Inspect(parsed, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		if ident, ok := call.Fun.(*ast.Ident); ok && ident.Name == "Now" && ident.Obj == nil {
			n++
		}
		return true
	})
	return n
}

func TestPackageNowCallSitesDoNotGrow(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("读 store 目录: %v", err)
	}
	actual := map[string]int{}
	var files []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		files = append(files, name)
		if n := countPackageNowCalls(t, name); n > 0 {
			actual[name] = n
		}
	}
	if len(files) < 50 {
		t.Fatalf("只扫到 %d 个 store 文件：扫描面坏了", len(files))
	}
	keys := make([]string, 0, len(actual))
	for k := range actual {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, file := range keys {
		allowed, ok := packageNowCallSites[file]
		if !ok {
			t.Errorf("%s 新增了 %d 处包级 Now()：*DB 方法里用 d.now()，无 receiver 的事务助手把 now 当参数传下去（#1174）", file, actual[file])
			continue
		}
		if actual[file] > allowed {
			t.Errorf("%s 的包级 Now() 从 %d 涨到 %d：改用 d.now()，基线只许降（#1174）", file, allowed, actual[file])
		}
		if actual[file] < allowed {
			t.Logf("%s 的包级 Now() 已收紧到 %d（基线 %d）：同一 PR 里把基线改小", file, actual[file], allowed)
		}
	}
	for file, allowed := range packageNowCallSites {
		if _, ok := actual[file]; !ok {
			t.Logf("%s 的包级 Now() 调用点已清零（基线 %d）：删掉这条基线", file, allowed)
		}
	}
}
