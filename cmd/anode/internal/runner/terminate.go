package runner

import (
	"errors"
	"log/slog"
	"syscall"
	"time"

	"github.com/zzjcool/anotify/cmd/anode/internal/clock"
	"github.com/zzjcool/anotify/internal/protocol"
)

// 本文件是「杀掉一个进程组并确认它真的消失」的唯一入口（#927）。

const defaultTermGrace = protocol.LeaseTermGrace

const termPollEvery = 5 * time.Millisecond

type terminatePlan struct {
	Grace time.Duration
	// Clk 非 nil 时宽限由注入时钟计时（Attempt 用它，测试推进假时钟即可）；nil = 真实时间，
	// 历史组与 SIGKILL 之后的确认只能用真实时间。
	Clk        clock.Clock
	Stop       <-chan struct{}
	OnUnreaped func()
}

// 返回 false = 窗口内没确认到，调用方不得声称已回收（槽位要继续占着）。
func terminateGroup(pgid int, plan terminatePlan) bool {
	if pgid <= 0 || !groupAlive(pgid) {
		return true
	}
	grace := plan.Grace
	if grace <= 0 {
		grace = defaultTermGrace
	}
	if err := signalGroup(pgid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		slog.Warn("runner: 向进程组发 SIGTERM 失败", "event", "runner.terminate_sigterm_failed", "error", err.Error(), "pgid", pgid)
	}
	if waitGroupGone(pgid, grace, termPollEvery, plan.Stop, plan.Clk) {
		return true
	}
	if err := signalGroup(pgid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		slog.Warn("runner: 向进程组发 SIGKILL 失败", "event", "runner.terminate_sigkill_failed", "error", err.Error(), "pgid", pgid)
	}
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

// clk 非 nil 时**宽限**由它计时，轮询仍是真实 ticker：组里还有没有进程只能真实观察
// （V4-10 的假时钟推 5s 不代表内核事实）。stop 关闭时提前放弃（返回 false）；nil = 不提前退出。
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

func (r *Runner) termGrace() time.Duration {
	if r.opts.TermGrace > 0 {
		return r.opts.TermGrace
	}
	return defaultTermGrace
}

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
