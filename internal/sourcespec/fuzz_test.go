package sourcespec

import (
	"testing"
	"time"
)

func FuzzParseCron(f *testing.F) {
	for _, seed := range []string{
		"0 3 * * *", "*/15 * * * *", "0 0 1-7/2 1,6,12 1-5", "30 2 * * 7", "0 0 29 2 *",
		"5/15 9-17 * * 1-5", "@daily", "@every 1h", "", "0 0 * * * *", "60 * * * *", "* * 32 * *",
		"0 0 * * 0-7", "1,3,5 0 1 1 0", "*/0 * * * *",
	} {
		f.Add(seed)
	}
	base := time.Date(2024, 3, 9, 22, 0, 0, 0, time.UTC)
	f.Fuzz(func(t *testing.T, expr string) {
		s, err := ParseCron(expr)
		if err != nil {
			if s != nil {
				t.Fatalf("解析失败却返回了调度表: %q", expr)
			}
			return
		}
		if s == nil {
			t.Fatalf("解析成功但调度表为 nil: %q", expr)
		}
		bounds := []struct {
			name  string
			field map[int]bool
			lo    int
			hi    int
		}{
			{"minute", s.Minute, 0, 59},
			{"hour", s.Hour, 0, 23},
			{"dom", s.Dom, 1, 31},
			{"month", s.Month, 1, 12},
			{"dow", s.Dow, 0, 6},
		}
		for _, b := range bounds {
			if len(b.field) == 0 {
				t.Fatalf("cron %s 字段没有任何取值: %q", b.name, expr)
			}
			for v := range b.field {
				if v < b.lo || v > b.hi {
					t.Fatalf("cron %s 字段取值 %d 越界 [%d,%d]: %q", b.name, v, b.lo, b.hi, expr)
				}
			}
		}
		next := s.Next(base)
		if next.IsZero() {
			return
		}
		if !next.After(base) {
			t.Fatalf("Next 没有严格晚于起点: %q -> %v", expr, next)
		}
		if !s.Month[int(next.Month())] || !s.Hour[next.Hour()] || !s.Minute[next.Minute()] {
			t.Fatalf("Next 返回的时刻与字段不匹配: %q -> %v", expr, next)
		}
		if !s.matchDay(next) {
			t.Fatalf("Next 返回的时刻与 dom/dow 不匹配: %q -> %v", expr, next)
		}
		if again := s.Next(next); !again.IsZero() && !again.After(next) {
			t.Fatalf("Next 不单调: %q -> %v -> %v", expr, next, again)
		}
	})
}

func FuzzParsePointer(f *testing.F) {
	for _, seed := range []string{
		"$.a.b", "a.b", "$.items.0.name", "a-b", "$", "", "a..b", "a.0", "$.a.~1",
		"  $.meta.id  ", ".a", "$$.a", "a.b-c", "0", "_x.p_2",
	} {
		f.Add(seed)
	}
	root := map[string]any{
		"a":     map[string]any{"b": "x", "0": true},
		"items": []any{map[string]any{"name": "n"}, "s"},
	}
	f.Fuzz(func(t *testing.T, raw string) {
		p, err := ParsePointer(raw)
		if err != nil {
			if p != "" {
				t.Fatalf("解析失败却返回了路径 %q: %q: %v", p, raw, err)
			}
			return
		}
		if p == "" {
			t.Fatalf("解析成功但路径为空: %q", raw)
		}
		again, aerr := ParsePointer(p)
		if aerr != nil || again != p {
			t.Fatalf("归一不幂等: %q -> %q -> %q (%v)", raw, p, again, aerr)
		}
		for _, prefixed := range []string{"$." + p, "." + p} {
			got, perr := ParsePointer(prefixed)
			if perr != nil || got != p {
				t.Fatalf("前缀写法不等价: %q -> %q (%v)，期望 %q", prefixed, got, perr, p)
			}
		}
		_, _ = LookupPointer(root, p)
	})
}
