package archtest

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"sort"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/guardtest"
)

const minRealtimeFiles = 80

var realtimeAllow = map[string]int{
	"internal/auth/apikey.go":          1,
	"internal/auth/session.go":         4,
	"internal/auth/session_cache.go":   2,
	"internal/resultspool/gc.go":       2,
	"internal/resultspool/spool.go":    1,
	"internal/server/api_deps.go":      1,
	"internal/server/middleware.go":    1,
	"internal/server/readiness.go":     2,
	"internal/server/resource_task.go": 5,
	"internal/source/poll_fetch.go":    1,
	"internal/store/admin.go":          1,
	"internal/store/ids.go":            2,
	"internal/store/stats.go":          2,
	"internal/store/store.go":          1,
	"internal/ws/config_notify.go":     1,
	"internal/ws/hub.go":               2,
}

func scanWallClock(files []guardtest.Source) (found map[string]int, scanned int, bad []string) {
	found = map[string]int{}
	for _, f := range files {
		if !strings.HasPrefix(f.Path, "internal/") {
			continue
		}
		scanned++
		fset := token.NewFileSet()
		parsed, err := parser.ParseFile(fset, f.Path, f.Body, parser.SkipObjectResolution)
		if err != nil {
			bad = append(bad, fmt.Sprintf("%s: 解析失败 %v", f.Path, err))
			continue
		}
		ast.Inspect(parsed, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Now" {
				return true
			}
			pkg, ok := sel.X.(*ast.Ident)
			if ok && pkg.Name == "time" {
				found[f.Path]++
			}
			return true
		})
	}
	return found, scanned, bad
}

func wallClockGrowth(found, allow map[string]int) (grown, shrunk []string) {
	for file, n := range found {
		limit, ok := allow[file]
		if !ok {
			grown = append(grown, fmt.Sprintf("%s 新增了 %d 处 time.Now()：改用注入的 Clock（store 走 d.now()，节点走 clk），别用墙钟（#1174）", file, n))
			continue
		}
		if n > limit {
			grown = append(grown, fmt.Sprintf("%s 的 time.Now() 从 %d 涨到 %d：白名单只许降（#1174）", file, limit, n))
		}
	}
	for file, n := range allow {
		if found[file] < n {
			shrunk = append(shrunk, fmt.Sprintf("%s: %d → %d，同一 PR 里把基线改小", file, n, found[file]))
		}
	}
	sort.Strings(grown)
	sort.Strings(shrunk)
	return grown, shrunk
}

func TestNoNewWallClockInInternal(t *testing.T) {
	found, scanned, bad := scanWallClock(guardtest.Scan(t))
	if scanned < minRealtimeFiles {
		t.Fatalf("只扫到 %d 个 internal 非测试文件（下限 %d）：扫描面坏了", scanned, minRealtimeFiles)
	}
	for _, msg := range bad {
		t.Error(msg)
	}
	grown, shrunk := wallClockGrowth(found, realtimeAllow)
	for _, msg := range grown {
		t.Error(msg)
	}
	for _, msg := range shrunk {
		t.Log(msg)
	}
	if total := len(found); total == 0 {
		t.Fatal("扫描到 0 处 time.Now()：判定器坏了")
	}
}

func TestWallClockWhitelistCriteria(t *testing.T) {
	allow := map[string]int{"internal/a.go": 2}
	cases := []struct {
		name   string
		found  map[string]int
		grown  int
		shrunk int
	}{
		{"同量放行", map[string]int{"internal/a.go": 2}, 0, 0},
		{"减少只提示", map[string]int{"internal/a.go": 1}, 0, 1},
		{"同文件新增判红", map[string]int{"internal/a.go": 3}, 1, 0},
		{"新文件一律判红", map[string]int{"internal/a.go": 2, "internal/b.go": 1}, 1, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			grown, shrunk := wallClockGrowth(c.found, allow)
			if len(grown) != c.grown || len(shrunk) != c.shrunk {
				t.Fatalf("%s: grown=%v shrunk=%v（期望 %d/%d）", c.name, grown, shrunk, c.grown, c.shrunk)
			}
		})
	}
}
