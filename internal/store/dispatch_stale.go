package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/zzjcool/anotify/internal/protocol"
)

// StaleRejectLimit 是同一任务连续几次「派了但回来的是过期/不匹配的拒绝」就判死（#739）。
const StaleRejectLimit = 3

// RecordStaleAssignmentReject 给一次**过期/不匹配的拒绝**记账（#739）：计数 +1，到上限落 failed + dispatch_unreachable。
func (d *DB) RecordStaleAssignmentReject(ctx context.Context, taskID string, now int64) (int, bool, error) {
	if taskID == "" {
		return 0, false, fmt.Errorf("record stale reject: taskID required")
	}
	if now == 0 {
		now = Now()
	}
	var retv0 int
	var retv1 bool
	if err := d.writeTx(ctx, "record stale reject "+taskID, func(ex txExec) error {
		var (
			phase     string
			cancelReq sql.NullInt64
		)
		var err error
		err = ex.queryRowContext(ctx,
			`SELECT phase, cancel_requested_at FROM tasks WHERE id = ?`, taskID).Scan(&phase, &cancelReq)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("record stale reject %s: read: %w", taskID, err)
		}
		// 相位已被别的入口定下（终态/在跑/取消在飞）的任务不许被晚到的拒绝再动。
		if phase != TaskPending || cancelReq.Valid {
			return nil
		}
		res, err := ex.execContext(ctx,
			`UPDATE tasks SET dispatch_stale_rejects = dispatch_stale_rejects + 1
			  WHERE id = ? AND phase = ? AND cancel_requested_at IS NULL`, taskID, TaskPending)
		if err != nil {
			return fmt.Errorf("record stale reject %s: write: %w", taskID, err)
		}
		if n, rerr := res.RowsAffected(); rerr != nil {
			return fmt.Errorf("record stale reject %s: rows: %w", taskID, rerr)
		} else if n == 0 {
			return nil
		}
		var streak int
		if err := ex.queryRowContext(ctx,
			`SELECT dispatch_stale_rejects FROM tasks WHERE id = ?`, taskID).Scan(&streak); err != nil {
			return fmt.Errorf("record stale reject %s: reread: %w", taskID, err)
		}
		if streak < StaleRejectLimit {
			retv0, retv1 = streak, false
			return nil
		}
		// 上界：不再重排；终态原因落在 error 列（封闭码，可查询）。
		if _, err := ex.execContext(ctx,
			`UPDATE tasks SET assignment_id = '', proposed_attempt = 0, assignment_expires_at = NULL,
			        node_id = NULL, node_name = ''
			  WHERE id = ?`, taskID); err != nil {
			retv0 = streak
			return fmt.Errorf("record stale reject %s: clear candidate: %w", taskID, err)
		}
		ok, ferr := d.finishTxGuarded(ctx, ex.tx, taskID, TaskPending, TaskFailed, "", nil, now)
		if ferr != nil {
			retv0 = streak
			return ferr
		}
		if !ok {
			retv0 = streak
			return fmt.Errorf("%w: task %s changed phase concurrently", ErrInvalidTransition, taskID)
		}
		if _, err := ex.execContext(ctx,
			`UPDATE tasks SET error = ? WHERE id = ?`, protocol.ReasonDispatchUnreachable, taskID); err != nil {
			retv0 = streak
			return fmt.Errorf("record stale reject %s: write reason: %w", taskID, err)
		}
		retv0, retv1 = streak, true
		return nil
	}); err != nil {
		return retv0, retv1, err
	}
	return retv0, retv1, nil
}
