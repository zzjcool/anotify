// Package backoff 是 anode 出站路径唯一的退避实现（#929）：WS 重连、幂等读重试、
// 产物上传、ETXTBSY 重开共用一条曲线，差别只在调 Options。
package backoff

import (
	"math"
	"math/rand/v2"
	"time"
)

// 曲线参数默认值：零值 Options 等价于 1s 起、每次 ×2、封顶 30s、无抖动。
const (
	DefaultBase   = time.Second
	DefaultMax    = 30 * time.Second
	DefaultFactor = 2
)

// Options 是一条退避曲线。Base/Max/Factor 的零值取 DefaultBase/DefaultMax/DefaultFactor，
// Table 非空时按次取固定表（越界取最后一档），IntN 可注入随机源（测试用）。
type Options struct {
	Base   time.Duration
	Max    time.Duration
	Factor int
	Jitter float64
	Table  []time.Duration
	IntN   func(n int64) int64
}

// Delay 返回第 attempt 次（0 起）的等待，不含抖动。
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

// Wait 返回第 attempt 次的等待：Delay 加上 ±Jitter 的抖动。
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

// Backoff 是 Options 的有状态游标：握手成功时 Reset，断线后逐次 Next。
type Backoff struct {
	Opts    Options
	attempt int
}

// Next 返回这次应该等待的时长，并推进到下一次。
func (b *Backoff) Next() time.Duration {
	out := b.Opts.Wait(b.attempt)
	if b.attempt < math.MaxInt {
		b.attempt++
	}
	return out
}

// Reset 在一次成功握手（收到 welcome）后把游标归零。
func (b *Backoff) Reset() {
	b.attempt = 0
}

// Reconnect 是 WS 重连曲线：**无抖动**——连接风暴的约束是「多节点同步重连」而不是单节点（#590）。
func Reconnect() Options {
	return Options{Base: DefaultBase, Max: DefaultMax, Factor: DefaultFactor}
}

// Retry 是幂等读的重试曲线：200ms 起、封顶 2s、±10%，覆盖一次 TLS/502 抖动。
func Retry() Options {
	return Options{Base: 200 * time.Millisecond, Max: 2 * time.Second, Factor: DefaultFactor, Jitter: 0.1}
}

// Upload 是产物上传曲线：1s 起、封顶 30s、±10%，窗口约 61s（#796）。
func Upload() Options {
	return Options{Base: time.Second, Max: DefaultMax, Factor: DefaultFactor, Jitter: 0.1}
}

// Spawn 是 ETXTBSY 重开的固定微秒表：窗口是 fork→execve 继承写句柄那几微秒
// （anotify#490 实测带负载 -count=100 约 1% 偶发）。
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
