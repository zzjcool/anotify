package backoff_test

import (
	"testing"
	"time"

	"github.com/zzjcool/anotify/cmd/anode/internal/backoff"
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
