package runner

import (
	"errors"
	"syscall"
	"time"

	"github.com/zzjcool/anotify/cmd/anode/internal/clock"
	"github.com/zzjcool/anotify/internal/protocol"
)

// 本文件是「杀掉一个进程组并确认它真的消失」的唯一入口（#927）。
//
// 此前同一段升级序列抄了五份、轮询器两套、参数来源各不相同（grace 从 opts、从 a.grace、
// 从字面量 5s 三处取），漏一步「确认组消失」就会在组还活着时置 reaped=true 并释放槽位
// （#750 的现场）。新增终止路径一律走 terminateGroup，不许自己拼 TERM/KILL。

// defaultTermGrace 是 opts.TermGrace 缺失时的唯一缺省（此前 runner.go 与 attempt.go 各写一份）。
const defaultTermGrace = protocol.LeaseTermGrace

// termPollEvery 是「组里还有没有进程」的轮询间隔。
const termPollEvery = 5 * time.Millisecond

// terminatePlan 描述一次终止：宽限多久、宽限由谁计时、何时放弃、没确认回收时告诉谁。
type terminatePlan struct {
	// Grace 是有界等待 TERM 生效的宽限（<=0 取 defaultTermGrace）。
	Grace time.Duration
	// Clk 非 nil 时宽限由注入时钟计时（Attempt 用它，测试推进假时钟即可）；nil = 真实时间，
	// 历史组与 SIGKILL 之后的确认只能用真实时间。
	Clk clock.Clock
	// Stop 关闭时立刻放弃等待（runner 关闭 / drain 超时）。
	Stop <-chan struct{}
	// OnUnreaped 在 SIGKILL 后仍未确认组消失时调用。
	OnUnreaped func()
}

// terminateGroup 是单入口：TERM → 有界等待 → KILL → 用真实时间确认组真的消失（kill(2)==ESRCH）。
//
// 返回 false = 窗口内没确认到，调用方不得声称已回收（槽位要继续占着）。
func terminateGroup(pgid int, plan terminatePlan) bool {
	if pgid <= 0 || !groupAlive(pgid) {
		return true
	}
	grace := plan.Grace
	if grace <= 0 {
		grace = defaultTermGrace
	}
	_ = signalGroup(pgid, syscall.SIGTERM)
	if waitGroupGone(pgid, grace, termPollEvery, plan.Stop, plan.Clk) {
		return true
	}
	_ = signalGroup(pgid, syscall.SIGKILL)
	if waitGroupGone(pgid, reapConfirmWindow, reapConfirmInterval, plan.Stop, nil) {
		return true
	}
	if plan.OnUnreaped != nil {
		plan.OnUnreaped()
	}
	return false
}

// signalGroup 是唯一发出组级信号的地方；顺序（TERM→等→KILL）只在 terminateGroup 里。
func signalGroup(pgid int, sig syscall.Signal) error {
	if pgid <= 0 {
		return nil
	}
	return syscall.Kill(-pgid, sig)
}

// groupAlive 报告进程组里是否还有进程（kill(-pgid, 0)）。
func groupAlive(pgid int) bool {
	if pgid <= 0 {
		return false
	}
	err := syscall.Kill(-pgid, 0)
	if err == nil {
		return true
	}
	return !errors.Is(err, syscall.ESRCH)
}

// waitGroupGone 有界轮询进程组是否真的消失（kill(2) == ESRCH）。clk 非 nil 时**宽限**由它
// 计时，轮询仍是真实 ticker：组里还有没有进程只能真实观察（V4-10 的假时钟推 5s 不代表内核
// 事实）。stop 关闭时提前放弃（返回 false）；nil = 不提前退出。
func waitGroupGone(pgid int, window, interval time.Duration, stop <-chan struct{}, clk clock.Clock) bool {
	if !groupAlive(pgid) {
		return true
	}
	if window <= 0 || interval <= 0 {
		return false
	}
	var deadline <-chan time.Time
	if clk == nil {
		t := time.NewTimer(window)
		defer t.Stop()
		deadline = t.C
	} else {
		t := clk.NewTimer(window)
		defer t.Stop()
		deadline = t.C()
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return false
		case <-deadline:
			return !groupAlive(pgid)
		case <-ticker.C:
			if !groupAlive(pgid) {
				return true
			}
		}
	}
}

// termGrace 是 Runner 侧宽限的唯一缺省点。
func (r *Runner) termGrace() time.Duration {
	if r.opts.TermGrace > 0 {
		return r.opts.TermGrace
	}
	return defaultTermGrace
}

// terminate 是 Attempt 侧的唯一终止入口：宽限吃注入时钟，没确认回收时把事实写进日志。
func (a *Attempt) terminate(pgid int, grace time.Duration) bool {
	return terminateGroup(pgid, terminatePlan{
		Grace: grace,
		Clk:   a.r.clk,
		OnUnreaped: func() {
			a.r.logf("runner: task=%s attempt=%d 进程组 %d 在 %s 内仍未确认回收，保留物理槽位",
				a.taskID, a.attempt, pgid, reapConfirmWindow)
		},
	})
}
