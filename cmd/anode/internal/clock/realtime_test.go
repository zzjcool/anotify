package clock

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

type realtimeSite struct {
	file string
	code string
	why  string
}

var realtimeSites = []realtimeSite{
	{"internal/clock/clock.go", "func (Real) Now() time.Time { return time.Now() }",
		"Real 是生产时钟的唯一定义点"},
	{"internal/upload/upload.go", "lastProgress.Store(time.Now().UnixNano())",
		"无进展看门狗按 time.Ticker/time.Since 的真实经过时间判定，注入假时钟会让 stall 永不触发；上传总预算由租约 ctx 界定"},
	{"internal/upload/upload.go", "p.last.Store(time.Now().UnixNano())",
		"同上：progressReader 的进展时刻只被实时看门狗读取"},
	{"internal/install/install.go", "Source: source, Path: strings.Join(entries, \":\"), CapturedAt: time.Now().UTC(),",
		"PATH 抓取记录的是宿主安装事实的发生时刻，安装 CLI 没有任务/GC 时钟"},
	{"internal/resultstore/logs_index.go", "now = time.Now",
		"只兜 a.store 为零值的 Attempt（生产 Attempt 唯一构造点是 Store.Begin，store.go:284）；store 非 nil 时行的 At 走 Store 时钟，与查询的 Now 同源"},
}

var realtimeWaits = []realtimeSite{
	{"internal/runner/attempt.go", "case <-time.After(resumePreCheckTimeout):",
		"resume 预检的等待上限是在跟子进程的真实执行时间赛跑，推进假时钟不会让 cmd.Wait 返回"},
}

func realtimeKeys(fset *token.FileSet, name string, src []byte, method string) ([]string, error) {
	file, err := parser.ParseFile(fset, name, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(string(src), "\n")
	var out []string
	ast.Inspect(file, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != method {
			return true
		}
		pkg, ok := sel.X.(*ast.Ident)
		if !ok || pkg.Name != "time" {
			return true
		}
		line := fset.Position(sel.Pos()).Line
		if line < 1 || line > len(lines) {
			return true
		}
		out = append(out, name+"::"+strings.TrimSpace(lines[line-1]))
		return true
	})
	return out, nil
}

func realtimeDiff(actual []string, declared []realtimeSite) (unregistered, stale, unreasoned []string) {
	declaredCount := map[string]int{}
	for _, site := range declared {
		key := site.file + "::" + site.code
		declaredCount[key]++
		if strings.TrimSpace(site.why) == "" {
			unreasoned = append(unreasoned, key)
		}
	}
	actualCount := map[string]int{}
	for _, key := range actual {
		actualCount[key]++
	}
	for key, n := range actualCount {
		if extra := n - declaredCount[key]; extra > 0 {
			unregistered = append(unregistered, fmt.Sprintf("%s（%d 处未登记）", key, extra))
		}
	}
	for key, n := range declaredCount {
		if missing := n - actualCount[key]; missing > 0 {
			stale = append(stale, fmt.Sprintf("%s（登记 %d 条，实际只剩 %d 处）", key, n, actualCount[key]))
		}
	}
	sort.Strings(unregistered)
	sort.Strings(stale)
	sort.Strings(unreasoned)
	return unregistered, stale, unreasoned
}

type realtimeScan struct {
	now   []string
	after []string
	files int
}

func realtimeScanAnode(t *testing.T) realtimeScan {
	t.Helper()
	root := filepath.Join(repoRoot(t), "cmd", "anode")
	fset := token.NewFileSet()
	var out realtimeScan
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		src, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		nowKeys, err := realtimeKeys(fset, rel, src, "Now")
		if err != nil {
			return fmt.Errorf("解析 %s: %w", rel, err)
		}
		afterKeys, err := realtimeKeys(fset, rel, src, "After")
		if err != nil {
			return fmt.Errorf("解析 %s: %w", rel, err)
		}
		out.files++
		out.now = append(out.now, nowKeys...)
		out.after = append(out.after, afterKeys...)
		return nil
	})
	if err != nil {
		t.Fatalf("扫描 cmd/anode 失败: %v", err)
	}
	return out
}

func TestTimeNowIsConfinedToDeclaredSites(t *testing.T) {
	scan := realtimeScanAnode(t)
	if scan.files < 25 {
		t.Fatalf("只解析到 %d 个非测试 .go 文件 —— 扫描面坏了，绿是假的", scan.files)
	}
	if len(scan.now) == 0 {
		t.Fatalf("一个 time.Now() 都没扫到 —— parser 判据坏了（clock.Real 定义点必然有一处）")
	}
	unregistered, stale, unreasoned := realtimeDiff(scan.now, realtimeSites)
	for _, key := range unreasoned {
		t.Errorf("白名单缺理由：%s", key)
	}
	for _, key := range unregistered {
		t.Errorf("非测试代码里的 time.Now / time.Now() 没有登记理由：%s —— 改用注入的 clock.Clock", key)
	}
	for _, key := range stale {
		t.Errorf("白名单已过期：%s —— 删掉这条", key)
	}
}

func TestRealtimeWaitsAreDeclared(t *testing.T) {
	scan := realtimeScanAnode(t)
	unregistered, stale, unreasoned := realtimeDiff(scan.after, realtimeWaits)
	for _, key := range unreasoned {
		t.Errorf("实时等待白名单缺理由：%s", key)
	}
	for _, key := range unregistered {
		t.Errorf("一次性实时等待没有登记：%s —— 能注入时钟就别用 time.After", key)
	}
	for _, key := range stale {
		t.Errorf("实时等待白名单已过期：%s —— 删掉这条", key)
	}
}

func realtimeSelfCheckKeys(t *testing.T, name, src, method string) []string {
	t.Helper()
	keys, err := realtimeKeys(token.NewFileSet(), name, []byte(src), method)
	if err != nil {
		t.Fatalf("解析片段失败: %v", err)
	}
	return keys
}

func TestRealtimeGuardSelfCheck(t *testing.T) {
	const pkg = "package snippet\n\nimport \"time\"\n"
	cases := []struct {
		name       string
		src        string
		method     string
		declared   []realtimeSite
		unregister int
		stale      int
		reason     int
	}{
		{
			name:       "未登记的 time.Now 判红",
			src:        pkg + "\nfunc f() time.Time { return time.Now() }\n",
			method:     "Now",
			unregister: 1,
		},
		{
			name:       "带 // 的 URL 字面量同一行的 time.Now 判红",
			src:        pkg + "\nfunc f() string { u := \"http://x\"; _ = time.Now(); return u }\n",
			method:     "Now",
			unregister: 1,
		},
		{
			name:       "time.Now 当值用（不是调用）也判红",
			src:        pkg + "\nfunc f() func() time.Time { g := time.Now; return g }\n",
			method:     "Now",
			unregister: 1,
		},
		{
			name:   "字符串字面量里的 time.Now() 不算站点",
			src:    pkg + "\nfunc f() string { return \"time.Now()\" }\n",
			method: "Now",
		},
		{
			name:   "注释里的 time.Now() 不算站点",
			src:    pkg + "\n// time.Now() 只是说明\nfunc f() {}\n",
			method: "Now",
		},
		{
			name:       "白名单过期判红",
			src:        pkg + "\nfunc f() time.Time { return time.Now() }\n",
			method:     "Now",
			declared:   []realtimeSite{{"snippet.go", "func g() { _ = time.Now() }", "已不存在的旧站点"}},
			stale:      1,
			unregister: 1,
		},
		{
			name:     "干净样本判绿",
			src:      pkg + "\nfunc f() time.Time { return time.Now() }\n",
			method:   "Now",
			declared: []realtimeSite{{"snippet.go", "func f() time.Time { return time.Now() }", "片段里唯一的时钟点"}},
		},
		{
			name:       "未登记的 time.After 判红",
			src:        pkg + "\nfunc f() { <-time.After(time.Second) }\n",
			method:     "After",
			unregister: 1,
		},
		{
			name:     "登记过的 time.After 判绿",
			src:      pkg + "\nfunc f() { <-time.After(time.Second) }\n",
			method:   "After",
			declared: []realtimeSite{{"snippet.go", "func f() { <-time.After(time.Second) }", "与外部进程赛跑"}},
		},
		{
			name:     "白名单缺理由判红",
			src:      pkg + "\nfunc f() time.Time { return time.Now() }\n",
			method:   "Now",
			declared: []realtimeSite{{"snippet.go", "func f() time.Time { return time.Now() }", "  "}},
			reason:   1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			keys := realtimeSelfCheckKeys(t, "snippet.go", tc.src, tc.method)
			unregistered, stale, unreasoned := realtimeDiff(keys, tc.declared)
			if len(unregistered) != tc.unregister {
				t.Fatalf("未登记 %d 处，期望 %d：%v", len(unregistered), tc.unregister, unregistered)
			}
			if len(stale) != tc.stale {
				t.Fatalf("过期白名单 %d 条，期望 %d：%v", len(stale), tc.stale, stale)
			}
			if len(unreasoned) != tc.reason {
				t.Fatalf("缺理由 %d 条，期望 %d：%v", len(unreasoned), tc.reason, unreasoned)
			}
		})
	}
}

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("从当前目录向上找不到 go.mod")
		}
		dir = parent
	}
}
