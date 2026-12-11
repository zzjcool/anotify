package timefmt

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/guardtest"
)

var (
	inlineLayout = regexp.MustCompile(`\.Format\(\s*time\.RFC3339(?:Nano)?|\.Format\(\s*"2006-01-02T15:04:05`)
	exemptToken  = "timefmt-exempt"
)

func scanInlineFormats(files []guardtest.Source) []string {
	var bad []string
	for _, f := range files {
		lines := strings.Split(f.Body, "\n")
		for i, line := range lines {
			if inlineLayout.MatchString(guardtest.StripComment(line)) && !guardtest.ExemptNear(lines, i, exemptToken) {
				bad = append(bad, fmt.Sprintf("%s:%d %s", f.Path, i+1, strings.TrimSpace(guardtest.StripComment(line))))
			}
		}
	}
	return bad
}

func TestNoInlineTimeFormat(t *testing.T) {
	if bad := scanInlineFormats(guardtest.Scan(t, "internal/timefmt")); len(bad) > 0 {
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
		if got := scanInlineFormats([]guardtest.Source{{Path: tc.name + ".go", Body: tc.body}}); len(got) != tc.want {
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
