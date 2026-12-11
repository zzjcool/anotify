package store

import (
	"context"
	"database/sql"

	"github.com/zzjcool/anotify/internal/assert"
)

const (
	InvariantSlotLedger        = "store.slot_ledger"
	InvariantTerminalConverged = "store.terminal_converged"
	InvariantGrantEligible     = "store.grant_node_eligible"
)

func assertSlotLedgerBoundOn(ctx context.Context, ex queryExec, instanceID, taskID, leaseID string) {
	if !assert.Enabled {
		return
	}
	var busyTask, busyLease string
	err := ex.queryRowContext(ctx,
		`SELECT COALESCE(busy_task,''), busy_lease_id FROM node_instances WHERE id = ?`, instanceID).
		Scan(&busyTask, &busyLease)
	assert.Must(err, InvariantSlotLedger)
	assert.Assert(busyTask == taskID && busyLease == leaseID, InvariantSlotLedger,
		"槽位 %s 声称占用但账本对不上：busy_task=%q busy_lease_id=%q，本次授权 task=%q lease=%q",
		instanceID, busyTask, busyLease, taskID, leaseID)
}

func assertTerminalConvergedOn(ctx context.Context, ex queryExec, taskID string, reap *FinishReap) {
	if !assert.Enabled || reap == nil || reap.Attempt <= 0 {
		return
	}
	var reapedAt sql.NullInt64
	err := ex.queryRowContext(ctx,
		`SELECT reaped_at FROM task_attempts WHERE task_id = ? AND attempt = ?`, taskID, reap.Attempt).
		Scan(&reapedAt)
	assert.Must(err, InvariantTerminalConverged)
	assert.Assert(reapedAt.Valid, InvariantTerminalConverged,
		"任务 %s 进终态但 attempt %d 未 reaped（reaped_at 为空）", taskID, reap.Attempt)
	if reap.InstanceID == "" {
		return
	}
	var busyTask sql.NullString
	if qerr := ex.queryRowContext(ctx,
		`SELECT busy_task FROM node_instances WHERE id = ?`, reap.InstanceID).Scan(&busyTask); qerr != nil {
		if qerr == sql.ErrNoRows {
			return
		}
		assert.Must(qerr, InvariantTerminalConverged)
	}
	assert.Assert(!busyTask.Valid || busyTask.String == "", InvariantTerminalConverged,
		"任务 %s 进终态但槽位 %s 仍压着 %q", taskID, reap.InstanceID, busyTask.String)
}

func assertGrantNodeEligible(nodeID, status string, draining bool) {
	if !assert.Enabled {
		return
	}
	assert.Assert(status == NodeStatusOnline && !draining, InvariantGrantEligible,
		"节点 %s 不满足派发前提（status=%q draining=%t）", nodeID, status, draining)
}
