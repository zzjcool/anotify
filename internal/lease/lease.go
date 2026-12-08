// Package lease 是 v4 的巡检层：租约过期回收、保留期清理、统计与槽位占用投影。它只消费
// **store 的真实入口**（RecoverLostLeases / RunRetention / MaintainStats / FreeSlotsByNode），
// 没有旧 v3 的别名层：租约过期只吊销授权、**不释放物理槽**（reaped 由 cancel.ack 或实例观测
// 给出），例外是终态任务（abandoned/succeeded/failed/cancelled）收敛两本账（#660/#682），绝不自动重跑非幂等能力。
package lease

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/zzjcool/anotify/internal/store"
)

// DefaultInterval 是巡检循环的默认间隔。
const DefaultInterval = 30 * time.Second

// CatchUpInterval 是保留期积压时下一轮巡检等待的下限：上一轮被批数预算截断就减半，排空后回到 interval（#973）。
const CatchUpInterval = 5 * time.Second

const terminalDispatchBatch = 50

// Report 是一轮巡检的结果（部分成功也如实返回：删了就要有人知道）。
//
// TerminalCompensated / TerminalGaveUp 是终态后置动作补偿的结果（#802）：前者只计**真的
// 落账**的条数（回调返回 nil 不算），后者计试到上限后放弃的条数。
type Report struct {
	// LeasesRequeued 是按 maxAttempts 预算回到 pending 的条数（失联，不看 idempotent）。
	LeasesRequeued int `json:"leasesRequeued"`
	// LeasesAbandoned 是直接进入终态的条数（预算用尽，或取消在飞）。
	LeasesAbandoned  int                     `json:"leasesAbandoned"`
	LedgersConverged store.LedgerConvergence `json:"ledgersConverged"`
	// Retention 是本轮保留期清理的计数（含各 TTL 与是否被跳过/截断）。
	Retention store.RetentionStats `json:"retention"`
	// StatsRefreshed 是本轮重建了 SQLite 统计的表名（空 = 统计新鲜）。
	StatsRefreshed      []string `json:"statsRefreshed"`
	TerminalCompensated int      `json:"terminalCompensated"`
	TerminalGaveUp      int      `json:"terminalGaveUp"`
}

type Sweeper struct {
	db                *store.DB
	log               *slog.Logger
	onAbandoned       func(ctx context.Context, taskID string) // 终态回调；可空（#700）。
	onTerminalPending func(ctx context.Context, task *store.Task) error
}

// NewSweeper 构造巡检器。
func NewSweeper(db *store.DB, logger *slog.Logger) *Sweeper {
	if logger == nil {
		logger = slog.Default()
	}
	return &Sweeper{db: db, log: logger}
}

func (s *Sweeper) OnAbandoned(fn func(ctx context.Context, taskID string)) {
	s.onAbandoned = fn
}

// OnTerminalPending 注册终态后置动作的补偿回调（#802）。扫描到的任务交给它重跑一次：
// 「先落终态、再派发」之间崩掉的那一段就靠它接上；回调不必自己处理重复（store 侧
// 的 outcome_dispatched_at 抢占把落账钉成最多一次）。
//
// 返回 error 表示这一次没补成：Sweeper 会累计尝试次数，到
// store.OutcomeDispatchMaxAttempts 留一条 outcome_error 后置位、不再重试。
// 返回 nil 也不算落账：判据是 tasks.outcome_dispatched_at 真的置上了。
func (s *Sweeper) OnTerminalPending(fn func(ctx context.Context, task *store.Task) error) {
	s.onTerminalPending = fn
}

// RunOnce 跑一轮：过期租约回收 → 终态后置动作补偿 → 账本收敛 → 保留期清理 → 统计维护。
//
// 各阶段互不连坐：某一阶段失败仍会尝试后面的阶段（错误用 errors.Join 汇总返回），
// 保留期失败也不吞掉已完成的计数。
func (s *Sweeper) RunOnce(ctx context.Context, now int64) (Report, error) {
	if now == 0 {
		now = store.Now()
	}
	var report Report
	var runErr error

	requeued, abandoned, err := s.db.RecoverLostLeasesTracking(ctx, now)
	report.LeasesRequeued = requeued
	report.LeasesAbandoned = len(abandoned)
	if err != nil {
		runErr = errors.Join(runErr, fmt.Errorf("lease: 回收过期租约: %w", err))
	}
	for _, task := range abandoned {
		if s.onAbandoned != nil {
			s.onAbandoned(ctx, task.ID)
		}
	}
	if requeued > 0 || len(abandoned) > 0 {
		s.log.Info("lease sweep recovered lost leases",
			"requeued", requeued, "abandoned", len(abandoned))
	}
	if s.onTerminalPending != nil {
		pending, perr := s.db.PendingTerminalDispatches(ctx, terminalDispatchBatch)
		if perr != nil {
			runErr = errors.Join(runErr, fmt.Errorf("lease: 终态后置动作补偿扫描: %w", perr))
		}
		for _, task := range pending {
			cause := "回调返回成功但没有置 outcome_dispatched_at"
			if err := s.onTerminalPending(ctx, task); err != nil {
				cause = err.Error()
			}
			rev, rerr := s.db.RecordOutcomeCompensation(ctx, task.ID, cause, store.OutcomeDispatchMaxAttempts)
			switch {
			case rerr != nil:
				runErr = errors.Join(runErr, fmt.Errorf("lease: 终态后置动作补偿 %s: %w", task.ID, rerr))
			case rev.Dispatched:
				report.TerminalCompensated++
			case rev.GivenUp:
				report.TerminalGaveUp++
				s.log.Error("lease sweep gave up terminal dispatch",
					"event", "lease.terminal.dispatch_gave_up",
					"task_id", task.ID, "trace_id", task.TraceID,
					"attempts", rev.Attempts, "cause", cause)
			default:
				s.log.Warn("lease sweep terminal dispatch retry left pending",
					"task_id", task.ID, "trace_id", task.TraceID,
					"attempts", rev.Attempts, "cause", cause)
			}
		}
		if report.TerminalCompensated > 0 || report.TerminalGaveUp > 0 {
			s.log.Info("lease sweep compensated terminal dispatch",
				"compensated", report.TerminalCompensated, "gaveUp", report.TerminalGaveUp)
		}
	}
	converged, cerr := s.db.ConvergeTerminalLedgers(ctx, now)
	report.LedgersConverged = converged
	if cerr != nil {
		runErr = errors.Join(runErr, fmt.Errorf("lease: 存量账本收敛: %w", cerr))
	}
	if converged.AttemptsReaped > 0 || converged.SlotsReleased > 0 {
		s.log.Info("lease sweep converged terminal ledgers",
			"attemptsReaped", converged.AttemptsReaped, "slotsReleased", converged.SlotsReleased)
	}

	retention, err := s.db.RunRetention(ctx, now)
	report.Retention = retention
	if err != nil {
		runErr = errors.Join(runErr, fmt.Errorf("lease: 保留期清理: %w", err))
	}
	if retention.EventsDeleted > 0 || retention.TasksDeleted > 0 || retention.DeliveriesDeleted > 0 {
		s.log.Info("retention sweep deleted rows",
			"events", retention.EventsDeleted, "tasks", retention.TasksDeleted,
			"deliveries", retention.DeliveriesDeleted)
	}

	refreshed, err := s.db.MaintainStats(ctx)
	report.StatsRefreshed = refreshed
	if err != nil {
		runErr = errors.Join(runErr, fmt.Errorf("lease: 统计维护: %w", err))
	}
	return report, runErr
}

// sweepDelay 按上一轮是否被批数预算截断决定下次等待：截断则减半至 CatchUpInterval，不慢于配置的 interval。
func sweepDelay(current, interval time.Duration, truncated bool) time.Duration {
	if !truncated {
		return interval
	}
	next := current / 2
	if next < CatchUpInterval {
		next = CatchUpInterval
	}
	if next > interval {
		return interval
	}
	return next
}

func (s *Sweeper) Run(ctx context.Context, interval time.Duration) error {
	if interval <= 0 {
		interval = DefaultInterval
	}
	delay := interval
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			report, err := s.RunOnce(ctx, store.Now())
			if err != nil {
				s.log.Warn("lease sweep failed", "err", err)
			}
			delay = sweepDelay(delay, interval, report.Retention.Truncated)
			if report.Retention.Truncated {
				s.log.Info("retention backlog: shortening next sweep",
					"event", "lease.retention.truncated", "delay", delay.String())
			}
			timer.Reset(delay)
		}
	}
}

// MarkDisconnected 是「会话死亡」的入口：节点转 offline 并把槽位标成不可派发。
//
// 它**不释放 busy 账本**（断连 != 进程组已回收）：容量在节点回来给出明确实例事实
// 之前保持占用，避免同一槽被派第二条任务。
func (s *Sweeper) MarkDisconnected(ctx context.Context, nodeID string, now int64) error {
	if now == 0 {
		now = store.Now()
	}
	return s.db.MarkNodeOffline(ctx, nodeID, now)
}

// Occupancy 是单节点的真实占用投影。
type Occupancy struct {
	// Total 是申报的槽位数（不看 alive：账本行存在就算一格）；Busy 是仍压着未回收绑定的槽位数。
	Total int `json:"total"`
	Busy  int `json:"busy"`
	// Free 是「alive 且没有 busy」的槽位数（派发容量提示）。
	Free int `json:"free"`
}

// OccupancyByNode 读真实槽位账本得到逐节点占用（nodeIDs 为空 → 空 map）。
func (s *Sweeper) OccupancyByNode(ctx context.Context, nodeIDs []string) (map[string]Occupancy, error) {
	out := map[string]Occupancy{}
	if len(nodeIDs) == 0 {
		return out, nil
	}
	stats, err := s.db.InstanceStatsByNode(ctx, nodeIDs)
	if err != nil {
		return nil, err
	}
	free, err := s.db.FreeSlotsByNode(ctx, nodeIDs)
	if err != nil {
		return nil, err
	}
	for _, nodeID := range nodeIDs {
		stat := stats[nodeID]
		out[nodeID] = Occupancy{Total: stat.Total, Busy: stat.Busy, Free: free[nodeID]}
	}
	return out, nil
}

// TaskPhaseStats 是一个命名空间的相位/能力/节点计数（读时派生，不落库）。
func (s *Sweeper) TaskPhaseStats(ctx context.Context, namespaceID string) (*store.TaskStats, error) {
	return s.db.TaskStats(ctx, namespaceID)
}

// RetentionConfig 返回当前生效的保留期配置（TTL=0 = 永久）。
func (s *Sweeper) RetentionConfig(ctx context.Context) (*store.SystemConfig, error) {
	return s.db.GetSystemConfig(ctx)
}
