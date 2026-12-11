package timefmt

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

type sourceFile struct {
	path string
	body string
}

var (
	inlineLayout = regexp.MustCompile(`\.Format\(\s*time\.RFC3339(?:Nano)?|\.Format\(\s*"2006-01-02T15:04:05`)
	exemptToken  = "timefmt-exempt"
)

func stripComment(line string) string {
	if i := strings.Index(line, "//"); i >= 0 {
		return line[:i]
	}
	return line
}

func exemptNear(lines []string, i int) bool {
	return strings.Contains(lines[i], exemptToken) || (i > 0 && strings.Contains(lines[i-1], exemptToken))
}

func scanInlineFormats(files []sourceFile) []string {
	var bad []string
	for _, f := range files {
		lines := strings.Split(f.body, "\n")
		for i, line := range lines {
			if inlineLayout.MatchString(stripComment(line)) && !exemptNear(lines, i) {
				bad = append(bad, fmt.Sprintf("%s:%d %s", f.path, i+1, strings.TrimSpace(stripComment(line))))
			}
		}
	}
	return bad
}

func scanCodebase(t *testing.T) []sourceFile {
	t.Helper()
	root := filepath.Join("..", "..")
	self := filepath.Join(root, "internal", "timefmt")
	var files []sourceFile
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
			files = append(files, sourceFile{path: filepath.ToSlash(rel), body: string(raw)})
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

func TestNoInlineTimeFormat(t *testing.T) {
	if bad := scanInlineFormats(scanCodebase(t)); len(bad) > 0 {
		t.Fatalf(`内联的 wire 时间格式化（#1166）：同一端点给出「有/无小数秒」两种 creationTimestamp 就是从这种内联来的，一律走 internal/timefmt：
  %s
确需别的布局的位置用 `+"`// "+exemptToken+": <理由>`"+` 显式豁免。`, strings.Join(bad, "\n  "))
	}
}

func TestInlineTimeFormatGuardCriteria(t *testing.T) {
	cases := []struct {
		name string
		body string
		want int
	}{
		{
			name: "内联 RFC3339",
			body: "package x\n\nfunc at(sec int64) string { return time.Unix(sec, 0).UTC().Format(time.RFC3339) }\n",
			want: 1,
		},
		{
			name: "内联 RFC3339Nano",
			body: "package x\n\nfunc at(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }\n",
			want: 1,
		},
		{
			name: "内联字面布局",
			body: "package x\n\nfunc at(t time.Time) string { return t.Format(\"2006-01-02T15:04:05Z07:00\") }\n",
			want: 1,
		},
		{
			name: "解析不是格式化",
			body: "package x\n\nfunc at(raw string) (time.Time, error) { return time.Parse(time.RFC3339Nano, raw) }\n",
			want: 0,
		},
		{
			name: "共享实现自身",
			body: "package x\n\nfunc at(sec int64) string { return timefmt.Unix(sec) }\n",
			want: 0,
		},
		{
			name: "豁免标记",
			body: "package x\n\nfunc at(t time.Time) string { return t.Format(time.RFC3339) } // " + exemptToken + ": CLI 人类可读输出\n",
			want: 0,
		},
	}
	for _, tc := range cases {
		if got := scanInlineFormats([]sourceFile{{path: tc.name + ".go", body: tc.body}}); len(got) != tc.want {
			t.Fatalf("%s：命中 %d 条（want %d）：%v", tc.name, len(got), tc.want, got)
		}
	}
}

func TestUnixPinsTheWireShape(t *testing.T) {
	cases := []struct {
		name      string
		sec       int64
		want      string
		wantEmpty string
	}{
		{"秒级事实", 1700000000, "2023-11-14T22:13:20Z", "2023-11-14T22:13:20Z"},
		{"零值", 0, "1970-01-01T00:00:00Z", ""},
		{"负值", -5, "1969-12-31T23:59:55Z", ""},
		{"一", 1, "1970-01-01T00:00:01Z", "1970-01-01T00:00:01Z"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Unix(tc.sec); got != tc.want {
				t.Fatalf("Unix(%d) = %q，期望 %q", tc.sec, got, tc.want)
			}
			if got := UnixOrEmpty(tc.sec); got != tc.wantEmpty {
				t.Fatalf("UnixOrEmpty(%d) = %q，期望 %q", tc.sec, got, tc.wantEmpty)
			}
		})
	}
}

func TestTimeAndNanoKeepTheGivenZone(t *testing.T) {
	zone := time.FixedZone("UTC+8", 8*3600)
	at := time.Date(2024, 1, 2, 3, 4, 5, 123456789, zone)
	if got, want := Time(at), "2024-01-02T03:04:05+08:00"; got != want {
		t.Fatalf("Time(%v) = %q，期望 %q（不得隐式换时区）", at, got, want)
	}
	if got, want := Nano(at), "2024-01-02T03:04:05.123456789+08:00"; got != want {
		t.Fatalf("Nano(%v) = %q，期望 %q", at, got, want)
	}
	if got, want := Nano(at.UTC()), "2024-01-01T19:04:05.123456789Z"; got != want {
		t.Fatalf("Nano(UTC) = %q，期望 %q", got, want)
	}
	if got, want := Time(at.UTC()), "2024-01-01T19:04:05Z"; got != want {
		t.Fatalf("Time(UTC) = %q，期望 %q（RFC3339 不写小数秒）", got, want)
	}
}
