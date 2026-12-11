package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/zzjcool/anotify/internal/protocol"
)

const taskTerminalClearSQL = `lease_until = NULL, lease_id = '', lease_instance_id = '',
	        assignment_id = '', proposed_attempt = 0, assignment_expires_at = NULL,
	        waiting_reason = '', next_attempt_at = NULL`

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

type FinishReap struct {
	Attempt      int
	NodeID       string
	InstanceID   string
	LeaseID      string
	AttemptPhase string
	Reason       string
	ErrMsg       string
}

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
			return false, fmt.Errorf("%w: task %s", ErrNotFound, in.TaskID)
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
		assertTerminalConvergedOn(ctx, ex, in.TaskID, in.Reap)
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

func reapAttemptForTaskTx(ctx context.Context, ex queryExec, taskID string, attempt int, phase, errMsg string,
	nodeID, instanceID string, now int64, reason string) error {
	b := slotBinding{NodeID: nodeID, InstanceID: instanceID, TaskID: taskID, Attempt: attempt}
	if _, err := finishAttemptOn(ctx, ex, taskID, attempt, phase, errMsg, now, reason, true); err != nil {
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		_, rerr := reapAndReleaseSlotOn(ctx, ex, b, now, reason)
		return rerr
	}
	return nil
}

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

type slotBinding struct {
	NodeID     string
	InstanceID string
	TaskID     string
	Attempt    int
	LeaseID    string
}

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

func (d *DB) ReleaseSlot(ctx context.Context, nodeID, instanceID, taskID string, attempt int) error {
	_, err := releaseSlotBindingOn(ctx, d, slotBinding{NodeID: nodeID, InstanceID: instanceID, TaskID: taskID, Attempt: attempt}, d.now())
	return err
}
