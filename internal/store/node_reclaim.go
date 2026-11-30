package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// ReclaimReasonManual 是运维手工强释槽写进 task_attempts.reclaim_reason 的来源码（#811）。
const ReclaimReasonManual = "manual_reclaim"

// ManualSlotReclaim 是一次手工强释槽的结果事实。
//
// Released=false 且 Reaped=false 表示这一格本来就是空的（重复调用是幂等 no-op）。
// AttemptMissing=true 表示中枢账本还绑着一次执行、但 attempt 行已不存在：槽被释放，
// 但没有「进程已回收」的事实可写（不伪造 reaped_at）。
type ManualSlotReclaim struct {
	NodeID         string `json:"nodeId"`
	NodeName       string `json:"nodeName"`
	Slot           int    `json:"slot"`
	TaskID         string `json:"taskId,omitempty"`
	Attempt        int    `json:"attempt,omitempty"`
	LeaseID        string `json:"leaseId,omitempty"`
	Reaped         bool   `json:"reaped"`
	Released       bool   `json:"released"`
	AttemptMissing bool   `json:"attemptMissing"`
}

// ReclaimSlotManually 在运维明确断言「这台机器/这个进程已经没了」时强制回收一格槽位（#811）。
//
// 与节点自报的两条回收路径（ReclaimStaleSlots / ReclaimLostExecutions）的区别只在**事实来源**：
// 那两条要求节点当下的观测与中枢账本精确相符，这里由管理员显式确认承担判断责任，因此只按
// 账本自身的绑定（slot 行上的 task/attempt/lease/instance）收敛，不做「新旧快照」比较。
// 任务相位不动：lease 仍是这台节点的，换节点重派由巡检按 lease_until 决定，
// 提前改相位会把「可能还在跑」变成「已重派」。
func (d *DB) ReclaimSlotManually(ctx context.Context, nodeID string, slot int, now int64) (ManualSlotReclaim, error) {
	var out ManualSlotReclaim
	if nodeID == "" {
		return out, fmt.Errorf("manual reclaim: empty node_id")
	}
	if slot < 0 {
		return out, fmt.Errorf("manual reclaim: slot 必须 >= 0，得到 %d", slot)
	}
	if now == 0 {
		now = Now()
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return out, fmt.Errorf("manual reclaim: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	ex := txExec{tx: tx}

	err = ex.queryRowContext(ctx, `SELECT name FROM nodes WHERE id = ?`, nodeID).Scan(&out.NodeName)
	if errors.Is(err, sql.ErrNoRows) {
		return out, ErrNotFound
	}
	if err != nil {
		return out, fmt.Errorf("manual reclaim: read node: %w", err)
	}
	out.NodeID = nodeID
	out.Slot = slot

	var (
		instanceID string
		busyTask   string
		busyAtt    int
		busyLease  string
	)
	err = ex.queryRowContext(ctx,
		`SELECT id, COALESCE(busy_task,''), busy_attempt, busy_lease_id
		   FROM node_instances WHERE node_id = ? AND slot = ?`, nodeID, slot).
		Scan(&instanceID, &busyTask, &busyAtt, &busyLease)
	if errors.Is(err, sql.ErrNoRows) {
		return out, ErrNotFound
	}
	if err != nil {
		return out, fmt.Errorf("manual reclaim: read instance: %w", err)
	}
	if busyTask == "" {
		if err := tx.Commit(); err != nil {
			return out, fmt.Errorf("manual reclaim: commit: %w", err)
		}
		return out, nil
	}
	out.TaskID = busyTask
	out.Attempt = busyAtt
	out.LeaseID = busyLease

	if busyLease == "" {
		res, uerr := ex.execContext(ctx,
			`UPDATE node_instances
			    SET busy_task = NULL, busy_attempt = 0, busy_lease_id = '',
			        busy_assignment_id = '', busy_expires_at = 0, updated_at = ?
			  WHERE id = ? AND busy_task = ? AND busy_attempt = ? AND busy_lease_id = ''`,
			now, instanceID, busyTask, busyAtt)
		if uerr != nil {
			return out, fmt.Errorf("manual reclaim: clear reservation: %w", uerr)
		}
		if n, rerr := res.RowsAffected(); rerr != nil {
			return out, fmt.Errorf("manual reclaim: reservation rows: %w", rerr)
		} else if n > 0 {
			out.Released = true
		}
		if err := tx.Commit(); err != nil {
			return out, fmt.Errorf("manual reclaim: commit: %w", err)
		}
		return out, nil
	}

	att, aerr := getTaskAttemptOn(ctx, ex, busyTask, busyAtt)
	switch {
	case errors.Is(aerr, ErrNotFound):
		out.AttemptMissing = true
		if _, lerr := releaseSlotBindingOn(ctx, ex, nodeID, instanceID, busyTask, busyAtt, now); lerr != nil {
			return out, lerr
		}
	case aerr != nil:
		return out, aerr
	default:
		reaped, rerr := reapAttemptOn(ctx, ex, busyTask, busyAtt, att.NodeID, att.LeaseID, att.InstanceID, now, ReclaimReasonManual)
		if rerr != nil && !errors.Is(rerr, ErrNotFound) {
			return out, rerr
		}
		out.Reaped = reaped
		if _, lerr := releaseSlotBindingOn(ctx, ex, nodeID, instanceID, busyTask, busyAtt, now); lerr != nil {
			return out, lerr
		}
	}
	out.Released = true
	if err := tx.Commit(); err != nil {
		return out, fmt.Errorf("manual reclaim: commit: %w", err)
	}
	return out, nil
}
