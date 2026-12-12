// Package backoff 是全仓唯一的退避曲线与可取消等待实现（#1166）：Delay/Wait 是确定性曲线与带抖动曲线，Seconds 是秒级适配，SleepCtx 是唯一等待入口（d <= 0 时返回 ctx.Err()，让已取消的调用方即使零等待也不空转）。
package backoff

import (
	"context"
	"math"
	"math/rand/v2"
	"time"
)

const (
	DefaultBase   = time.Second
	DefaultMax    = 30 * time.Second
	DefaultFactor = 2
)

type Options struct {
	Base   time.Duration
	Max    time.Duration
	Factor int
	Jitter float64
	Table  []time.Duration
	IntN   func(n int64) int64
}

func (o Options) Delay(attempt int) time.Duration {
	if len(o.Table) > 0 {
		return o.Table[min(max(attempt, 0), len(o.Table)-1)]
	}
	base, max, factor := o.normalized()
	if attempt < 0 {
		attempt = 0
	}
	out := base
	for i := 0; i < attempt && out < max; i++ {
		out *= time.Duration(factor)
	}
	if out > max {
		out = max
	}
	if out < base {
		out = base
	}
	return out
}

func (o Options) Wait(attempt int) time.Duration {
	out := o.Delay(attempt)
	if o.Jitter <= 0 {
		return out
	}
	width := time.Duration(float64(out) * 2 * o.Jitter)
	if width <= 0 {
		return out
	}
	intN := o.IntN
	if intN == nil {
		intN = rand.Int64N
	}
	return out - width/2 + time.Duration(intN(int64(width)))
}

func (o Options) normalized() (base, max time.Duration, factor int) {
	base, max, factor = o.Base, o.Max, o.Factor
	if base <= 0 {
		base = DefaultBase
	}
	if max <= 0 {
		max = DefaultMax
	}
	if max < base {
		max = base
	}
	if factor < 2 {
		factor = DefaultFactor
	}
	return base, max, factor
}

func Seconds(n int, base, max float64, factor int) int64 {
	if n < 1 {
		n = 1
	}
	opts := Options{
		Base:   time.Duration(base * float64(time.Second)),
		Max:    time.Duration(max * float64(time.Second)),
		Factor: factor,
	}
	return int64(opts.Delay(n-1) / time.Second)
}

func SleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type Backoff struct {
	Opts    Options
	attempt int
}

func (b *Backoff) Next() time.Duration {
	out := b.Opts.Wait(b.attempt)
	if b.attempt < math.MaxInt {
		b.attempt++
	}
	return out
}

func (b *Backoff) Reset() {
	b.attempt = 0
}

func Reconnect() Options {
	return Options{Base: DefaultBase, Max: DefaultMax, Factor: DefaultFactor}
}

func Retry() Options {
	return Options{Base: 200 * time.Millisecond, Max: 2 * time.Second, Factor: DefaultFactor, Jitter: 0.1}
}

func Upload() Options {
	return Options{Base: time.Second, Max: DefaultMax, Factor: DefaultFactor, Jitter: 0.1}
}

func Spawn() Options {
	return Options{Table: []time.Duration{
		200 * time.Microsecond,
		time.Millisecond,
		5 * time.Millisecond,
		20 * time.Millisecond,
	}}
}
