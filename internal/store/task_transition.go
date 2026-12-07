package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/zzjcool/anotify/internal/protocol"
)

// 本文件是 tasks.phase 的**唯一**写入口（#926）：列集合与 CAS 条件都在这里，调用方只挑
// 「哪一种迁移」并给出原因，不再各自拼 SET 片段（历史上四套列集合，漏一列就是
// #682 的同族 bug：终态行仍持有授权证据/候选事实）。
//
// 三种迁移各有固定列集合：终态、重排回 pending、停止意图。
const (
	// terminalSet 让终态行不再像一条可执行任务：授权、候选、决策全部清掉。
	// attempt_token_hash 例外：终态保留它才能区分「令牌错」与「任务已结束」，
	// 见 VerifyAttemptToken 上方的注释。
	terminalSet = `, finished_at = ?, error = ?, summary = ?, artifacts = ?,
	        lease_until = NULL, lease_id = '', lease_instance_id = '',
	        waiting_reason = '', next_attempt_at = NULL,
	        assignment_id = '', proposed_attempt = 0, assignment_expires_at = NULL,
	        decision = '', decision_at = NULL, decision_token_hash = '', decision_expires_at = NULL`
	clearNodeSet  = `, node_id = NULL, node_name = ''`
	stopIntentSet = `, cancel_reason = ?, cancel_requested_at = ?, stop_intent = ?`
	requeueSet    = `, waiting_reason = ?, next_attempt_at = ?,
	        node_id = NULL, node_name = '', lease_id = '', lease_until = NULL,
	        lease_instance_id = '', attempt_token_hash = '',
	        decision = '', decision_at = NULL, decision_token_hash = '', decision_expires_at = NULL,
	        assignment_id = '', proposed_attempt = 0, assignment_expires_at = NULL`
)

// phaseUpdate 是一次相位写入：set 只能取自本文件的常量表。
type phaseUpdate struct {
	TaskID          string
	NamespaceID     string
	Phase           string
	FromPhase       string
	FromAttempt     int
	RequireNoCancel bool
	Set             string
	SetArgs         []any
}

// updatePhaseOn 是所有「写 tasks.phase」的唯一 SQL 点。返回 0 行 = CAS 条件不成立
// （并发下已被别的入口推进过），调用方必须放弃本次写。
func updatePhaseOn(ctx context.Context, ex queryExec, in phaseUpdate) (int64, error) {
	if in.TaskID == "" {
		return 0, fmt.Errorf("update task phase: taskID required")
	}
	q := `UPDATE tasks SET phase = ?` + in.Set + ` WHERE id = ?`
	args := append([]any{in.Phase}, in.SetArgs...)
	args = append(args, in.TaskID)
	if in.NamespaceID != "" {
		q += ` AND namespace_id = ?`
		args = append(args, in.NamespaceID)
	}
	if in.FromPhase != "" {
		q += ` AND phase = ?`
		args = append(args, in.FromPhase)
	}
	if in.FromAttempt > 0 {
		q += ` AND attempt = ?`
		args = append(args, in.FromAttempt)
	}
	if in.RequireNoCancel {
		q += ` AND cancel_requested_at IS NULL`
	}
	res, err := ex.execContext(ctx, q, args...)
	if err != nil {
		return 0, fmt.Errorf("update task %s phase: %w", in.TaskID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("update task %s phase rows: %w", in.TaskID, err)
	}
	return n, nil
}

// FinishInput 描述一次「任务进入终态」。Reason 落 error 列（相位只表达终态类别）；
// Artifacts 为 nil 时按 uploaded manifest 取（上传未报结果的部分产物）。
type FinishInput struct {
	TaskID          string
	NamespaceID     string
	FromPhase       string
	FromAttempt     int
	Phase           string
	Reason          string
	Summary         string
	Artifacts       []protocol.TaskArtifact
	StopIntent      string
	ClearNode       bool
	RequireNoCancel bool
	// RetainSlot 关掉释槽：只有「physically 可能还在跑」的路径可以设它（已请求取消但
	// 尚未拿到 reaped 事实）。其余路径释槽是终态的同事务副作用（#682 #926）。
	RetainSlot bool
	Now        int64
}

// finishTxGuarded 是进入终态的唯一入口：写相位 + 清授权列 + 释放物理槽，同一事务。
//
// 传 queryExec 而不是直接用池：调用方都在事务里，走池既看不到本事务的写，又会多占
// 一条连接（SQLite 单写，直接把自己锁死）。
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
			// 任务行不存在：CAS 本来就不会命中，调用方要的是 404 不是读 manifest 的错。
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
	setArgs := []any{in.Now, in.Reason, in.Summary, string(artifactsJSON)}
	set := terminalSet
	if in.StopIntent != "" {
		set += stopIntentSet
		setArgs = append(setArgs, in.Reason, in.Now, in.StopIntent)
	}
	if in.ClearNode {
		set += clearNodeSet
	}
	n, err := updatePhaseOn(ctx, ex, phaseUpdate{
		TaskID:          in.TaskID,
		NamespaceID:     in.NamespaceID,
		Phase:           in.Phase,
		FromPhase:       in.FromPhase,
		FromAttempt:     in.FromAttempt,
		RequireNoCancel: in.RequireNoCancel,
		Set:             set,
		SetArgs:         setArgs,
	})
	if err != nil || n == 0 {
		return false, err
	}
	if werr := releaseQueuedSuccessorOn(ctx, ex, in.TaskID); werr != nil {
		return false, werr
	}
	if in.RetainSlot {
		return true, nil
	}
	if rerr := releaseTaskSlotOn(ctx, ex, in.TaskID, in.Now); rerr != nil {
		return false, rerr
	}
	return true, nil
}

// releaseTaskSlotOn 收回这条任务占的物理槽：当前执行绑定按实例精确释放，另外清掉
// 它自己的 pending 预约。重排过的任务（attempt>0、实例列已被清空）的旧绑定仍由
// 节点事实 / 巡检宽限回收——那代进程可能还在跑（#798）。
func releaseTaskSlotOn(ctx context.Context, ex queryExec, taskID string, now int64) error {
	var (
		attempt    int
		instanceID string
	)
	err := ex.queryRowContext(ctx,
		`SELECT attempt, COALESCE(lease_instance_id, '') FROM tasks WHERE id = ?`,
		taskID).Scan(&attempt, &instanceID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("release task %s slot: %w", taskID, err)
	}
	if attempt <= 0 || instanceID == "" {
		instanceID = ""
	}
	rows, rerr := ex.queryContext(ctx,
		`SELECT id, busy_attempt, COALESCE(busy_lease_id, '') FROM node_instances WHERE busy_task = ?`, taskID)
	if rerr != nil {
		return fmt.Errorf("release task %s slot: %w", taskID, rerr)
	}
	type binding struct {
		instanceID string
		attempt    int
		lease      string
	}
	var binds []binding
	for rows.Next() {
		var b binding
		if serr := rows.Scan(&b.instanceID, &b.attempt, &b.lease); serr != nil {
			rows.Close()
			return fmt.Errorf("release task %s slot: %w", taskID, serr)
		}
		binds = append(binds, b)
	}
	if serr := rows.Err(); serr != nil {
		rows.Close()
		return fmt.Errorf("release task %s slot: %w", taskID, serr)
	}
	rows.Close()
	for _, b := range binds {
		reservation := b.lease == ""
		currentExecution := instanceID != "" && b.instanceID == instanceID
		if !reservation && !currentExecution {
			continue
		}
		if _, rerr := releaseSlotBindingOn(ctx, ex, "", b.instanceID, taskID, b.attempt, now); rerr != nil {
			return rerr
		}
	}
	return nil
}

// requeueTaskOn 把 running 退回退避里的 pending（非终态迁移，列集合同表）。
func requeueTaskOn(ctx context.Context, ex queryExec, taskID string, attempt int, at int64) error {
	_, err := updatePhaseOn(ctx, ex, phaseUpdate{
		TaskID:          taskID,
		Phase:           TaskPending,
		FromPhase:       TaskRunning,
		FromAttempt:     attempt,
		RequireNoCancel: true,
		Set:             requeueSet,
		SetArgs:         []any{WaitingRetryBackoff, at},
	})
	return err
}
