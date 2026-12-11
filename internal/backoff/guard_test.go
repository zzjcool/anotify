package backoff

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

type scannedFile struct {
	path string
	body string
}

var (
	curveMultiply = regexp.MustCompile(`\*= *time\.Duration\(|\*= *float64\(`)
	funcHeader    = regexp.MustCompile(`^func\s`)
	sleepTimer    = regexp.MustCompile(`time\.NewTimer\(d\)`)
	sleepFloor    = regexp.MustCompile(`\bd <= 0\b`)
	sleepSelect   = regexp.MustCompile(`<-ctx\.Done\(\)`)
	blockingSleep = regexp.MustCompile(`\btime\.Sleep\(`)
	exemptTag     = "backoff-exempt"
)

func stripComment(line string) string {
	if i := strings.Index(line, "//"); i >= 0 {
		return line[:i]
	}
	return line
}

func exemptNear(lines []string, i int) bool {
	return strings.Contains(lines[i], exemptTag) || (i > 0 && strings.Contains(lines[i-1], exemptTag))
}

func scanCurves(files []scannedFile) []string {
	var bad []string
	for _, f := range files {
		for i, line := range strings.Split(f.body, "\n") {
			if curveMultiply.MatchString(stripComment(line)) && !exemptNear(strings.Split(f.body, "\n"), i) {
				bad = append(bad, fmt.Sprintf("%s:%d %s", f.path, i+1, strings.TrimSpace(line)))
			}
		}
	}
	return bad
}

func funcChunks(lines []string) [][2]int {
	var chunks [][2]int
	start := -1
	for i, line := range lines {
		if funcHeader.MatchString(line) {
			if start >= 0 {
				chunks = append(chunks, [2]int{start, i})
			}
			start = i
			continue
		}
		if start >= 0 && line == "}" {
			chunks = append(chunks, [2]int{start, i + 1})
			start = -1
		}
	}
	if start >= 0 {
		chunks = append(chunks, [2]int{start, len(lines)})
	}
	return chunks
}

func scanSleeps(files []scannedFile) []string {
	var bad []string
	for _, f := range files {
		lines := strings.Split(f.body, "\n")
		for i, line := range lines {
			if blockingSleep.MatchString(stripComment(line)) && !exemptNear(lines, i) {
				bad = append(bad, fmt.Sprintf("%s:%d %s", f.path, i+1, strings.TrimSpace(stripComment(line))))
			}
		}
		for _, chunk := range funcChunks(lines) {
			start, end := chunk[0], chunk[1]
			timer, floor, selectCtx := false, false, false
			for j := start; j < end; j++ {
				code := stripComment(lines[j])
				timer = timer || sleepTimer.MatchString(code)
				floor = floor || sleepFloor.MatchString(code)
				selectCtx = selectCtx || sleepSelect.MatchString(code)
			}
			if !timer || (!floor && !selectCtx) {
				continue
			}
			exempt := false
			for j := start; j < end; j++ {
				exempt = exempt || exemptNear(lines, j)
			}
			if !exempt {
				bad = append(bad, fmt.Sprintf("%s:%d %s", f.path, start+1, strings.TrimSpace(lines[start])))
			}
		}
	}
	return bad
}

func scanCodebase(t *testing.T) []scannedFile {
	t.Helper()
	root := filepath.Join("..", "..")
	self := filepath.Join(root, "internal", "backoff")
	var files []scannedFile
	for _, area := range []string{"internal", "cmd"} {
		walkErr := filepath.WalkDir(filepath.Join(root, area), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if path == self {
					return fs.SkipDir
				}
				return nil
			}
			if filepath.Ext(path) != ".go" || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			raw, readErr := os.ReadFile(path)
			if readErr != nil {
				return readErr
			}
			rel, relErr := filepath.Rel(root, path)
			if relErr != nil {
				return relErr
			}
			files = append(files, scannedFile{path: filepath.ToSlash(rel), body: string(raw)})
			return nil
		})
		if walkErr != nil {
			t.Fatalf("扫描 %s/ 失败: %v", area, walkErr)
		}
	}
	if len(files) < 100 {
		t.Fatalf("只扫到 %d 个非测试 Go 文件：扫描面坏了", len(files))
	}
	return files
}

func TestNoHandRolledBackoff(t *testing.T) {
	if bad := scanCurves(scanCodebase(t)); len(bad) > 0 {
		t.Fatalf(`手写退避曲线（#1166）：同一概念只能有 internal/backoff.Options/Seconds 一份实现：
  %s
确属非退避的累乘用 `+"`// "+exemptTag+": <理由>`"+` 显式豁免。`, strings.Join(bad, "\n  "))
	}
}

func TestNoLocalSleep(t *testing.T) {
	if bad := scanSleeps(scanCodebase(t)); len(bad) > 0 {
		t.Fatalf(`手写可取消等待（#1166）：一律走 backoff.SleepCtx（d <= 0 返回 ctx.Err()），不可取消的阻塞等待不写：
  %s
确有正当理由的位置用 `+"`// "+exemptTag+": <理由>`"+` 显式豁免。`, strings.Join(bad, "\n  "))
	}
}

func TestHandRolledBackoffGuardCriteria(t *testing.T) {
	cases := []struct {
		name string
		body string
		want int
	}{
		{
			name: "duration 累乘曲线",
			body: "package x\n\nfunc grow(attempt int) time.Duration {\n\tout := time.Second\n\tfor i := 0; i < attempt; i++ {\n\t\tout *= time.Duration(2)\n\t}\n\treturn out\n}\n",
			want: 1,
		},
		{
			name: "秒级累乘曲线",
			body: "package x\n\nfunc secs(n int) float64 {\n\tsec := 5.0\n\tfor i := 1; i < n; i++ {\n\t\tsec *= float64(2)\n\t}\n\treturn sec\n}\n",
			want: 1,
		},
		{
			name: "显式豁免标记",
			body: "package x\n\nfunc grow(n int) float64 {\n\tsize := 1 << n // " + exemptTag + ": 位宽不是时间\n\tsize *= float64(2)\n\treturn size\n}\n",
			want: 0,
		},
		{
			name: "共享实现自身",
			body: "package x\n\nfunc delay(o Options) time.Duration { return o.Delay(3).Wait(2) }\n",
			want: 0,
		},
	}
	for _, tc := range cases {
		if got := scanCurves([]scannedFile{{path: tc.name + ".go", body: tc.body}}); len(got) != tc.want {
			t.Fatalf("%s：命中 %d 条（want %d）：%v", tc.name, len(got), tc.want, got)
		}
	}
}

func TestLocalSleepGuardCriteria(t *testing.T) {
	cases := []struct {
		name string
		body string
		want int
	}{
		{
			name: "标准 sleep 形状",
			body: "package x\n\nfunc pause(ctx context.Context, d time.Duration) error {\n\tif d <= 0 {\n\t\treturn nil\n\t}\n\ttimer := time.NewTimer(d)\n\tdefer timer.Stop()\n\tselect {\n\tcase <-timer.C:\n\t\treturn nil\n\tcase <-ctx.Done():\n\t\treturn ctx.Err()\n\t}\n}\n",
			want: 1,
		},
		{
			name: "无 d<=0 兜底的 sleep 形状",
			body: "package x\n\nfunc pause(ctx context.Context, d time.Duration) error {\n\ttimer := time.NewTimer(d)\n\tdefer timer.Stop()\n\tselect {\n\tcase <-ctx.Done():\n\t\treturn ctx.Err()\n\tcase <-timer.C:\n\t\treturn nil\n\t}\n}\n",
			want: 1,
		},
		{
			name: "不可取消的阻塞等待",
			body: "package x\n\nfunc retry() { time.Sleep(10 * time.Millisecond) }\n",
			want: 1,
		},
		{
			name: "带 ctx 的超时不是等待",
			body: "package x\n\nfunc wait(ctx context.Context, timeout time.Duration) error {\n\ttimer := time.NewTimer(timeout)\n\tdefer timer.Stop()\n\tselect {\n\tcase <-timer.C:\n\t\treturn nil\n\tcase <-ctx.Done():\n\t\treturn ctx.Err()\n\t}\n}\n",
			want: 0,
		},
		{
			name: "注入缝上的薄委托不是第二份实现",
			body: "package x\n\nfunc (c *Client) sleep(ctx context.Context, d time.Duration) error {\n\tif c.Sleep != nil {\n\t\treturn c.Sleep(ctx, d)\n\t}\n\treturn SleepCtx(ctx, d)\n}\n",
			want: 0,
		},
		{
			name: "共享实现自身",
			body: "package x\n\nfunc pause(ctx context.Context, d time.Duration) error { return SleepCtx(ctx, d) }\n",
			want: 0,
		},
		{
			name: "豁免标记",
			body: "package x\n\nfunc demo() { time.Sleep(20 * time.Millisecond) } // " + exemptTag + ": 演示节奏\n",
			want: 0,
		},
	}
	for _, tc := range cases {
		if got := scanSleeps([]scannedFile{{path: tc.name + ".go", body: tc.body}}); len(got) != tc.want {
			t.Fatalf("%s：命中 %d 条（want %d）：%v", tc.name, len(got), tc.want, got)
		}
	}
}
