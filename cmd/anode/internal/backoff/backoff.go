// Package backoff 是 anode 出站路径唯一的退避实现（#929）：Reconnect/Retry/Upload/Spawn 只是同一条曲线的参数（Delay 确定性、Wait 带抖动）。
package backoff

import (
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
