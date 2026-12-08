package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/zzjcool/anotify/internal/protocol"
)

// 终态清的是**执行授权**列（租约 / 候选 / 退避），不是历史事实列：
// attempt_token_hash 留给 VerifyAttemptToken 区分 401 与 409，
// decision_* 是结局凭据（RecordDecision 在终态之后才校验它），
// node_id / node_name 是「跑在哪台」的事实（结果重放与展示都读它）。
const taskTerminalClearSQL = `lease_until = NULL, lease_id = '', lease_instance_id = '',
	        assignment_id = '', proposed_attempt = 0, assignment_expires_at = NULL,
	        waiting_reason = '', next_attempt_at = NULL`

// requeue 回 pending 要清掉这一代的全部派发身份（含 node / token / 决策），
// 否则旧节点的一条晚到回报会被认成新候选。
const taskRequeueClearSQL = `node_id = NULL, node_name = '',
	        lease_id = '', lease_until = NULL, lease_instance_id = '', attempt_token_hash = '',
	        decision = '', decision_at = NULL, decision_token_hash = '', decision_expires_at = NULL,
	        assignment_id = '', proposed_attempt = 0, assignment_expires_at = NULL`

type FinishInput struct {
	TaskID      string
	NamespaceID string
	FromPhase   string
	Phase       string
	Reason      string
	Summary     string
	Artifacts   []protocol.TaskArtifact
	Reap        *FinishReap
	Now         int64
}

// FinishReap 是「这次执行的进程组已有物理回收事实」：attempt 行落终局并在同一事务里还槽。
// nil = 还没有回收证明（取消在飞 / 租约未确认），物理槽必须保持占用（#798）。
type FinishReap struct {
	Attempt      int
	NodeID       string
	InstanceID   string
	LeaseID      string
	AttemptPhase string
	Reason       string
	ErrMsg       string
}

// finishTxGuarded 是进入终态的唯一入口：相位 + 结果事实 + 清授权列，以 fromPhase / namespace 为
// CAS 守卫（空 = 不守）；带 Reap 时同事务收敛执行账（reaped）与槽账（busy_task）。
//
// 返回 false 表示该行已不在 fromPhase（并发下被别人推进过），调用方必须放弃本次写。
// 原因码落在 error 列：相位只表达终态类别，「谁让它结束」必须可判别。
func finishTxGuarded(ctx context.Context, ex queryExec, in FinishInput) (bool, error) {
	if !IsTerminalPhase(in.Phase) {
		return false, fmt.Errorf("%w: finish requires terminal phase, got %q", ErrInvalidTransition, in.Phase)
	}
	if in.Now == 0 {
		in.Now = Now()
	}
	artifacts := in.Artifacts
	if artifacts == nil {
		var err error
		artifacts, err = uploadedManifestOn(ctx, ex, in.TaskID, 0)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
	artifactsJSON, err := json.Marshal(artifacts)
	if err != nil {
		return false, fmt.Errorf("finish task %s: marshal artifacts: %w", in.TaskID, err)
	}
	q := `UPDATE tasks SET phase = ?, finished_at = ?, summary = ?, artifacts = ?, error = ?,
	        ` + taskTerminalClearSQL + `
		  WHERE id = ?`
	args := []any{in.Phase, in.Now, in.Summary, string(artifactsJSON), in.Reason, in.TaskID}
	if in.NamespaceID != "" {
		q += ` AND namespace_id = ?`
		args = append(args, in.NamespaceID)
	}
	if in.FromPhase != "" {
		q += ` AND phase = ?`
		args = append(args, in.FromPhase)
	}
	res, err := ex.execContext(ctx, q, args...)
	if err != nil {
		return false, fmt.Errorf("finish task %s: %w", in.TaskID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("finish task %s: rows: %w", in.TaskID, err)
	}
	if n == 0 {
		return false, nil
	}
	if err := releaseQueuedSuccessorOn(ctx, ex, in.TaskID); err != nil {
		return false, err
	}
	if in.Reap != nil && in.Reap.Attempt > 0 {
		if err := reapAttemptForSlotOn(ctx, ex, in.TaskID, in.Reap, in.Now); err != nil {
			return false, err
		}
	}
	return true, nil
}

func reapAttemptForSlotOn(ctx context.Context, ex queryExec, taskID string, reap *FinishReap, now int64) error {
	phase := reap.AttemptPhase
	if phase == "" {
		phase = TaskAbandoned
	}
	return reapAttemptForTaskTx(ctx, ex, taskID, reap.Attempt, phase, reap.ErrMsg,
		reap.NodeID, reap.InstanceID, now, reap.Reason)
}

// reapAttemptForTaskTx 收束「当前 attempt」的物理事实：attempt 行落终局 + reaped 事实，
// 并只还它自己那一格（instance + task + attempt 三重核对）；attempt 行缺失时退回任务行钉住的实例，
// 不把物理槽永久钉死。
func reapAttemptForTaskTx(ctx context.Context, ex queryExec, taskID string, attempt int, phase, errMsg string,
	nodeID, instanceID string, now int64, reason string) error {
	row, rerr := getTaskAttemptOn(ctx, ex, taskID, attempt)
	if rerr != nil && !errors.Is(rerr, ErrNotFound) {
		return rerr
	}
	b := slotBinding{NodeID: nodeID, InstanceID: instanceID, TaskID: taskID, Attempt: attempt}
	if rerr == nil && row.ReapedAt != nil {
		_, rerr = reapAndReleaseSlotOn(ctx, ex, b, now, reason)
		return rerr
	}
	if _, err := finishAttemptOn(ctx, ex, taskID, attempt, phase, errMsg, now, reason, true); err != nil {
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		_, rerr = reapAndReleaseSlotOn(ctx, ex, b, now, reason)
		return rerr
	}
	return nil
}

// requeueTaskOn 是「running → pending 重排」的唯一 SQL 点：列集合来自 taskRequeueClearSQL。
func requeueTaskOn(ctx context.Context, ex queryExec, taskID, fromPhase string, fromAttempt int,
	waitingReason string, nextAttemptAt int64) (bool, error) {
	res, err := ex.execContext(ctx,
		`UPDATE tasks SET phase = ?, waiting_reason = ?, next_attempt_at = ?,
		        `+taskRequeueClearSQL+`
		  WHERE id = ? AND phase = ? AND attempt = ? AND cancel_requested_at IS NULL`,
		TaskPending, waitingReason, nextAttemptAt, taskID, fromPhase, fromAttempt)
	if err != nil {
		return false, fmt.Errorf("requeue task %s: %w", taskID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("requeue task %s: rows: %w", taskID, err)
	}
	return n > 0, nil
}

// slotBinding 是「哪个任务的哪一代执行占着哪一格」的精确三元组（缺 lease 时不核对历史绑定）。
type slotBinding struct {
	NodeID     string
	InstanceID string
	TaskID     string
	Attempt    int
	LeaseID    string
}

// releaseSlotBindingOn 是精确还槽的唯一 SQL 点；attempt 一律精确匹配（#798）。
func releaseSlotBindingOn(ctx context.Context, ex queryExec, b slotBinding, now int64) (int64, error) {
	if b.InstanceID == "" || b.TaskID == "" {
		return 0, nil
	}
	q := `UPDATE node_instances
	        SET busy_task = NULL, busy_attempt = 0, busy_lease_id = '',
	            busy_assignment_id = '', busy_expires_at = 0, updated_at = ?
	       WHERE id = ? AND busy_task = ?`
	args := []any{now, b.InstanceID, b.TaskID}
	if b.NodeID != "" {
		q += ` AND node_id = ?`
		args = append(args, b.NodeID)
	}
	if b.Attempt > 0 {
		q += ` AND busy_attempt = ?`
		args = append(args, b.Attempt)
	}
	res, err := ex.execContext(ctx, q, args...)
	if err != nil {
		return 0, fmt.Errorf("release lease slot %s/%s: %w", b.NodeID, b.InstanceID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("release lease slot rows: %w", err)
	}
	return n, nil
}

// reapAndReleaseSlotOn 是「这一格该空了」的唯一入口：有 attempt 事实就写 reaped 再还槽，
// 没有就只还槽（不谎报已回收，ReclaimStaleSlots 同口径）。
func reapAndReleaseSlotOn(ctx context.Context, ex queryExec, b slotBinding, now int64, reason string) (bool, error) {
	reaped, err := reapAttemptOn(ctx, ex, b, now, reason)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return false, err
	}
	if _, rerr := releaseSlotBindingOn(ctx, ex, b, now); rerr != nil {
		return false, rerr
	}
	return reaped, nil
}

// ReleaseSlot 精确释放一次占槽（运维/测试入口）：instance + task + attempt 三者都对上才清。
// 必须带 attempt：同一任务换 attempt 重试时可能同时占着旧 attempt 的槽。
func (d *DB) ReleaseSlot(ctx context.Context, nodeID, instanceID, taskID string, attempt int) error {
	_, err := releaseSlotBindingOn(ctx, d, slotBinding{NodeID: nodeID, InstanceID: instanceID, TaskID: taskID, Attempt: attempt}, Now())
	return err
}
