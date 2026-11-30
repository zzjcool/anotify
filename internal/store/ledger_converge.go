package store

import (
	"context"
	"fmt"
)

type LedgerConvergence struct {
	AttemptsReaped int64 `json:"attemptsReaped"`
	SlotsReleased  int64 `json:"slotsReleased"`
}

// 终态任务等物理回收事实（cancel.ack / 节点 idle）的统一宽限（秒）：宽限才是权威事实（#660），过宽限仍占槽 = 事实不会再来（#682 #798）。
const terminalSlotGrace int64 = 600

// ConvergeTerminalLedgers 收敛终态任务遗留的两本账，幂等。
//
// 宽限锚点取「中枢知道它终态了」的中枢时钟：cancel_requested_at → result_accepted_at → finished_at（#798）。
// 取消在飞要等 cancel.ack；结果路径把节点上报的 finished_at 原样写进 tasks.finished_at（execution_auth.go），
// 那是节点时钟、可很旧/很未来，只有中枢写的 result_accepted_at 可信（retention.go 的 taskRetainFromSQL 同口径）；
// 其余终态（max_attempts_exceeded / dispatch_unreachable）没有结果，由中枢写 finished_at。
// 无论哪种终态都要等物理回收证明——零宽限立刻补 reaped + 释槽，等于巡检替节点宣布它没做过的事。
// 判据与逐条边界见 docs/reports/issue-798-slot-ledger-liveness.md、issue-682-terminal-ledger-converge.md。
func (d *DB) ConvergeTerminalLedgers(ctx context.Context, now int64) (LedgerConvergence, error) {
	var out LedgerConvergence
	if now == 0 {
		now = Now()
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return out, fmt.Errorf("converge terminal ledgers: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	ex := txExec{tx: tx}

	phases, phaseArgs := terminalPhaseIn() // 终态只有一份事实（IsTerminalPhase）
	stale := `SELECT id FROM tasks
	            WHERE phase IN (` + phases + `)
	              AND COALESCE(cancel_requested_at, result_accepted_at, finished_at, 0) <= ?`

	reapArgs := append([]any{now, ReclaimReasonSweepConverge, now}, phaseArgs...)
	reapArgs = append(reapArgs, now-terminalSlotGrace)
	res, err := ex.execContext(ctx,
		`UPDATE task_attempts
		    SET reaped_at = ?, reclaim_reason = ?, finished_at = COALESCE(finished_at, ?)
		  WHERE reaped_at IS NULL AND task_id IN (`+stale+`)`, reapArgs...)
	if err != nil {
		return out, fmt.Errorf("converge terminal ledgers: reap attempts: %w", err)
	}
	if out.AttemptsReaped, err = res.RowsAffected(); err != nil {
		return out, fmt.Errorf("converge terminal ledgers: reap rows: %w", err)
	}

	slotArgs := append([]any{now}, phaseArgs...)
	slotArgs = append(slotArgs, now-terminalSlotGrace)
	res, err = ex.execContext(ctx,
		`UPDATE node_instances
		    SET busy_task = NULL, busy_attempt = 0, busy_lease_id = '',
		        busy_assignment_id = '', busy_expires_at = 0, updated_at = ?
		  WHERE busy_task IN (`+stale+`)`, slotArgs...)
	if err != nil {
		return out, fmt.Errorf("converge terminal ledgers: release slots: %w", err)
	}
	if out.SlotsReleased, err = res.RowsAffected(); err != nil {
		return out, fmt.Errorf("converge terminal ledgers: release rows: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return out, fmt.Errorf("converge terminal ledgers: commit: %w", err)
	}
	return out, nil
}
