package backoff_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/backoff"
)

func TestPresetsShareOneImplementation(t *testing.T) {
	cases := []struct {
		name string
		opts backoff.Options
		want []time.Duration
	}{
		{"hub-reconnect", backoff.Reconnect(), []time.Duration{
			time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second,
			16 * time.Second, 30 * time.Second, 30 * time.Second,
		}},
		{"capability-fetch", backoff.Retry(), []time.Duration{
			200 * time.Millisecond, 400 * time.Millisecond, 800 * time.Millisecond,
			1600 * time.Millisecond, 2 * time.Second, 2 * time.Second,
		}},
		{"artifact-upload", backoff.Upload(), []time.Duration{
			time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second,
			16 * time.Second, 30 * time.Second, 30 * time.Second,
		}},
		{"spawn-etxtbsy", backoff.Spawn(), []time.Duration{
			200 * time.Microsecond, time.Millisecond, 5 * time.Millisecond,
			20 * time.Millisecond, 20 * time.Millisecond,
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deterministic := tc.opts
			deterministic.Jitter = 0
			cursor := &backoff.Backoff{Opts: deterministic}
			for attempt, want := range tc.want {
				if got := deterministic.Delay(attempt); got != want {
					t.Fatalf("Delay(%d) = %v，期望 %v", attempt, got, want)
				}
				if got := deterministic.Wait(attempt); got != want {
					t.Fatalf("无抖动 Wait(%d) = %v，期望 %v", attempt, got, want)
				}
				if got := cursor.Next(); got != want {
					t.Fatalf("Next() 第 %d 次 = %v，期望 %v", attempt+1, got, want)
				}
			}
			cursor.Reset()
			if got := cursor.Next(); got != tc.want[0] {
				t.Fatalf("Reset 后 Next() = %v，期望回到 %v", got, tc.want[0])
			}
		})
	}
}

func TestJitterStaysWithinDeclaredWidth(t *testing.T) {
	cases := []struct {
		name string
		opts backoff.Options
	}{
		{"capability-fetch", backoff.Retry()},
		{"artifact-upload", backoff.Upload()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, bound := range []struct {
				name  string
				intN  func(int64) int64
				shift time.Duration
			}{
				{"low", func(int64) int64 { return 0 }, -1},
				{"high", func(n int64) int64 { return n - 1 }, +1},
			} {
				opts := tc.opts
				opts.IntN = bound.intN
				for attempt := 0; attempt < 6; attempt++ {
					plain := tc.opts.Delay(attempt)
					width := time.Duration(float64(plain) * 2 * tc.opts.Jitter)
					want := plain + bound.shift*width/2
					if bound.shift > 0 {
						want -= time.Nanosecond
					}
					if got := opts.Wait(attempt); got != want {
						t.Fatalf("%s 边界 Wait(%d) = %v，期望 %v（±%v）", bound.name, attempt, got, want, width/2)
					}
				}
			}
		})
	}
}

func TestSleepCtxZeroOrNegativeDelayReportsCancellation(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	cases := []struct {
		name    string
		ctx     context.Context
		delay   time.Duration
		wantErr error
	}{
		{"零等待 + 已取消", cancelled, 0, context.Canceled},
		{"负等待 + 已取消", cancelled, -time.Second, context.Canceled},
		{"零等待 + 未取消", context.Background(), 0, nil},
		{"负等待 + 未取消", context.Background(), -time.Second, nil},
		{"正等待 + 已取消", cancelled, time.Hour, context.Canceled},
		{"正等待 + 未取消", context.Background(), time.Millisecond, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := backoff.SleepCtx(tc.ctx, tc.delay)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("SleepCtx(%v) = %v，期望 %v", tc.delay, err, tc.wantErr)
			}
		})
	}
}

func TestSleepCtxWakesOnDeadlineWithoutCancellation(t *testing.T) {
	start := time.Now()
	if err := backoff.SleepCtx(context.Background(), 5*time.Millisecond); err != nil {
		t.Fatalf("SleepCtx 正常到期不该报错：%v", err)
	}
	if elapsed := time.Since(start); elapsed < 5*time.Millisecond {
		t.Fatalf("SleepCtx 未等到 5ms 就返回：%v", elapsed)
	}
}

func TestSecondsRoundsUpToTheCapAndFloorsAtFirstStep(t *testing.T) {
	cases := []struct {
		name      string
		attempts  []int
		base, max float64
		want      []int64
	}{
		{"retry-5s-300s-x2", []int{-3, 0, 1, 2, 3, 4, 5, 6, 7, 50}, 5, 300, []int64{5, 5, 5, 10, 20, 40, 80, 160, 300, 300}},
		{"stale-5s-60s-x2", []int{0, 1, 2, 3, 4, 9}, 5, 60, []int64{5, 5, 10, 20, 40, 60}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for i, attempt := range tc.attempts {
				if got := backoff.Seconds(attempt, tc.base, tc.max, 2); got != tc.want[i] {
					t.Fatalf("Seconds(%d) = %d，期望 %d（base=%v max=%v）", attempt, got, tc.want[i], tc.base, tc.max)
				}
			}
		})
	}
}

func TestSecondsIsTheSecondsAdapterOfOneCurve(t *testing.T) {
	for _, cfg := range []struct {
		name      string
		base, max float64
		factor    int
	}{
		{"retry-5s-300s-x2", 5, 300, 2},
		{"stale-5s-60s-x2", 5, 60, 2},
		{"max-equals-base", 15, 15, 2},
		{"one-second-base-x3", 1, 30, 3},
	} {
		t.Run(cfg.name, func(t *testing.T) {
			opts := backoff.Options{
				Base:   time.Duration(cfg.base * float64(time.Second)),
				Max:    time.Duration(cfg.max * float64(time.Second)),
				Factor: cfg.factor,
			}
			for n := -2; n <= 12; n++ {
				want := int64(opts.Delay(max(n, 1)-1) / time.Second)
				if got := backoff.Seconds(n, cfg.base, cfg.max, cfg.factor); got != want {
					t.Fatalf("Seconds(%d, %v, %v, %d) = %d，Duration 曲线给出 %d", n, cfg.base, cfg.max, cfg.factor, got, want)
				}
			}
		})
	}
}
