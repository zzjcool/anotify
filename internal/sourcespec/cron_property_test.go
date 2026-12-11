package sourcespec

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"pgregory.net/rapid"
)

var cronProbeZones = []string{"UTC", "America/New_York", "Europe/London", "Asia/Tokyo", "Australia/Lord_Howe"}

func cronProbeConfig(t *testing.T, expr, tz string) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(map[string]string{"expr": expr, "tz": tz})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	return raw
}

func cronProbeNextN(t *testing.T, cfg json.RawMessage, after time.Time, n int) []time.Time {
	t.Helper()
	out := make([]time.Time, 0, n)
	prev := after
	for i := 0; i < n; i++ {
		next, err := NextCronTime(cfg, prev)
		if err != nil {
			t.Fatalf("第 %d 次 NextCronTime 报错: %v", i, err)
		}
		if next.IsZero() {
			t.Fatalf("第 %d 次 NextCronTime 返回零值", i)
		}
		out = append(out, next)
		prev = next
	}
	return out
}

func TestNextCronTimeMonotonicProperty(t *testing.T) {
	exprs := []string{"* * * * *", "*/15 * * * *", "0 3 * * *", "30 1 * * *", "30 2 * * *", "0 0 * * 1"}
	rapid.Check(t, func(rt *rapid.T) {
		tz := cronProbeZones[rapid.IntRange(0, len(cronProbeZones)-1).Draw(rt, "tz")]
		expr := exprs[rapid.IntRange(0, len(exprs)-1).Draw(rt, "expr")]
		start := rapid.Int64Range(1767225600, 1798761600).Draw(rt, "start")
		cfg := cronProbeConfig(t, expr, tz)
		prev := time.Unix(start, 0).UTC()
		for i, next := range cronProbeNextN(t, cfg, prev, 8) {
			if !next.After(prev) {
				rt.Fatalf("%s/%s 第 %d 步非单调：%s -> %s", tz, expr, i, prev, next)
			}
			if gap := next.Sub(prev); gap > 8*24*time.Hour {
				rt.Fatalf("%s/%s 第 %d 步间隔 %s 超过 8 天（丢触发）", tz, expr, i, gap)
			}
			prev = next
		}
	})
}

func TestNextCronTimeDailyFiresOncePerLocalDay(t *testing.T) {
	exprs := []string{"0 3 * * *", "30 1 * * *", "30 2 * * *", "0 0 * * *"}
	rapid.Check(t, func(rt *rapid.T) {
		tz := cronProbeZones[rapid.IntRange(0, len(cronProbeZones)-1).Draw(rt, "tz")]
		expr := exprs[rapid.IntRange(0, len(exprs)-1).Draw(rt, "expr")]
		start := rapid.Int64Range(1767225600, 1798761600).Draw(rt, "start")
		loc, err := time.LoadLocation(tz)
		if err != nil {
			rt.Fatalf("load %s: %v", tz, err)
		}
		cfg := cronProbeConfig(t, expr, tz)
		fires := cronProbeNextN(t, cfg, time.Unix(start, 0).UTC(), 10)
		counts := map[string]int{}
		for _, fire := range fires {
			day := fire.In(loc).Format("2006-01-02")
			counts[day]++
			if counts[day] > 1 {
				rt.Fatalf("%s/%s 在本地日 %s 触发了 %d 次（重复触发）: %v", tz, expr, day, counts[day], fires)
			}
		}
		if len(counts) != len(fires) {
			rt.Fatalf("%s/%s 的 %d 次触发只覆盖 %d 个本地日（丢日或重复日）: %v", tz, expr, len(fires), len(counts), fires)
		}
		first := fires[0].In(loc)
		for i, fire := range fires {
			want := time.Date(first.Year(), first.Month(), first.Day()+i, 12, 0, 0, 0, loc)
			if got := fire.In(loc); got.Year() != want.Year() || got.Month() != want.Month() || got.Day() != want.Day() {
				rt.Fatalf("%s/%s 第 %d 次触发的本地日 = %s, want %s（日期不连续）", tz, expr, i, got, want)
			}
		}
	})
}

func TestNextCronTimeRejectsBadConfig(t *testing.T) {
	cases := []struct {
		name string
		cfg  string
	}{
		{"空 expr", `{"tz":"UTC"}`},
		{"五段以外", `{"expr":"0 3 * *","tz":"UTC"}`},
		{"未知时区", `{"expr":"0 3 * * *","tz":"Mars/Olympus"}`},
		{"字段越界", `{"expr":"70 3 * * *","tz":"UTC"}`},
		{"坏字符", `{"expr":"0 3 * * ?","tz":"UTC"}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			next, err := NextCronTime(json.RawMessage(c.cfg), time.Unix(1767225600, 0).UTC())
			if err == nil {
				t.Fatalf("坏配置 %s 被接受了，返回 %s", c.cfg, next)
			}
			if !next.IsZero() {
				t.Fatalf("报错时必须返回零值，得到 %s", next)
			}
		})
	}
}

func TestNextCronTimeZeroResultIsExplicit(t *testing.T) {
	cfg := cronProbeConfig(t, "0 0 30 2 *", "UTC")
	next, err := NextCronTime(cfg, time.Unix(1767225600, 0).UTC())
	if err != nil {
		t.Fatalf("永不成立的表达式应返回零值而不是错误，得到 %v", err)
	}
	if !next.IsZero() {
		t.Fatalf("2 月 30 日的 cron 算出了 %s，want 零值", next)
	}
}

func TestNextCronTimeStrictlyWithinSchedule(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		start := rapid.Int64Range(1767225600, 1798761600).Draw(rt, "start")
		cfg := cronProbeConfig(t, "*/15 * * * *", "UTC")
		for i, fire := range cronProbeNextN(t, cfg, time.Unix(start, 0).UTC(), 6) {
			if fire.Minute()%15 != 0 || fire.Second() != 0 {
				rt.Fatalf("第 %d 次触发 %s 不在 */15 的网格上", i, fire)
			}
			if fire.Before(time.Unix(start, 0)) {
				rt.Fatalf("第 %d 次触发 %s 早于起点", i, fire)
			}
		}
	})
}

func TestCronProbeHelpersAreDeterministic(t *testing.T) {
	cfg := cronProbeConfig(t, "0 3 * * *", "Europe/London")
	from := time.Unix(1767225600, 0).UTC()
	first := cronProbeNextN(t, cfg, from, 3)
	second := cronProbeNextN(t, cfg, from, 3)
	for i := range first {
		if !first[i].Equal(second[i]) {
			t.Fatalf("同一输入两次算出不同结果：%s vs %s", first[i], second[i])
		}
	}
	if fmt.Sprint(first) == "" {
		t.Fatal("空结果")
	}
}
