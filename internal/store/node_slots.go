package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

func (d *DB) UpsertInstances(ctx context.Context, nodeID string, specs []InstanceSpec) ([]*NodeInstance, error) {
	return d.UpsertInstancesAt(ctx, nodeID, specs, Now())
}

func (d *DB) UpsertInstancesAt(ctx context.Context, nodeID string, specs []InstanceSpec, now int64) ([]*NodeInstance, error) {
	if now == 0 {
		now = Now()
	}
	node, err := d.GetNode(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	if len(specs) > node.MaxInstances {
		return nil, fmt.Errorf("%w: declared %d instances, node max is %d",
			ErrTooManyInstances, len(specs), node.MaxInstances)
	}
	seen := make(map[int]bool, len(specs))
	for _, s := range specs {
		if s.Slot < 0 {
			return nil, fmt.Errorf("upsert instances: negative slot %d", s.Slot)
		}
		if seen[s.Slot] {
			return nil, fmt.Errorf("upsert instances: duplicate slot %d", s.Slot)
		}
		seen[s.Slot] = true
	}

	if err := d.writeTx(ctx, "upsert instances", func(ex txExec) error {
		if len(specs) > 0 {
			placeholders := make([]string, len(specs))
			args := make([]any, 0, len(specs)+1)
			args = append(args, nodeID)
			for i, s := range specs {
				placeholders[i] = "?"
				args = append(args, s.Slot)
			}
			if _, err := ex.execContext(ctx,
				`DELETE FROM node_instances WHERE node_id = ? AND (busy_task IS NULL OR busy_task = '') AND slot NOT IN (`+
					strings.Join(placeholders, ",")+`)`, args...); err != nil {
				return fmt.Errorf("remove stale instances: %w", err)
			}
		}

		for _, s := range specs {
			if _, err := ex.execContext(ctx,
				`INSERT INTO node_instances (id, node_id, slot, busy_task, busy_attempt, busy_lease_id, alive, updated_at)
			 VALUES (?,?,?,NULL,0,'',1,?)
			 ON CONFLICT(node_id, slot) DO UPDATE SET
			   alive = 1,
			   updated_at = excluded.updated_at`,
				NewInstanceID(), nodeID, s.Slot, now); err != nil {
				return fmt.Errorf("upsert instance slot %d: %w", s.Slot, err)
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return d.ListInstances(ctx, nodeID)
}

func (d *DB) ListInstances(ctx context.Context, nodeID string) ([]*NodeInstance, error) {
	rows, err := d.QueryContext(ctx,
		`SELECT id, node_id, slot, busy_task, busy_attempt, busy_lease_id, alive, updated_at
		 FROM node_instances WHERE node_id = ? ORDER BY slot`, nodeID)
	if err != nil {
		return nil, fmt.Errorf("list instances: %w", err)
	}
	defer rows.Close()
	out := []*NodeInstance{}
	for rows.Next() {
		in, serr := scanInstanceRow(rows)
		if serr != nil {
			return nil, serr
		}
		out = append(out, in)
	}
	return out, rows.Err()
}

func (d *DB) ListInstancesByNodes(ctx context.Context, nodeIDs []string) (map[string][]*NodeInstance, error) {
	out := make(map[string][]*NodeInstance, len(nodeIDs))
	args := make([]any, 0, len(nodeIDs))
	for _, id := range nodeIDs {
		if _, seen := out[id]; seen {
			continue
		}
		out[id] = []*NodeInstance{}
		args = append(args, id)
	}
	if len(args) == 0 {
		return out, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(args)), ",")
	rows, err := d.queryContext(ctx,
		`SELECT id, node_id, slot, busy_task, busy_attempt, busy_lease_id, alive, updated_at
		 FROM node_instances WHERE node_id IN (`+placeholders+`) ORDER BY node_id, slot`, args...)
	if err != nil {
		return nil, fmt.Errorf("list instances: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		in, serr := scanInstanceRow(rows)
		if serr != nil {
			return nil, serr
		}
		out[in.NodeID] = append(out[in.NodeID], in)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list instances: %w", err)
	}
	return out, nil
}

func scanInstanceRow(row scanner) (*NodeInstance, error) {
	var in NodeInstance
	var alive int
	if err := row.Scan(&in.ID, &in.NodeID, &in.Slot,
		&in.BusyTask, &in.BusyAttempt, &in.BusyLeaseID, &alive, &in.UpdatedAt); err != nil {
		return nil, fmt.Errorf("scan instance: %w", err)
	}
	in.Alive = alive != 0
	return &in, nil
}

func (d *DB) FreeSlotsByNode(ctx context.Context, nodeIDs []string) (map[string]int, error) {
	out := make(map[string]int, len(nodeIDs))
	if len(nodeIDs) == 0 {
		return out, nil
	}
	args := make([]any, 0, len(nodeIDs))
	for _, id := range nodeIDs {
		if _, seen := out[id]; seen {
			continue
		}
		out[id] = 0 // 先给 0：LEFT JOIN 没匹配到时不会出现在结果里
		args = append(args, id)
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(args)), ",")
	rows, err := d.QueryContext(ctx,
		`SELECT n.id, COUNT(i.id)
		   FROM nodes n
		   LEFT JOIN node_instances i
		     ON i.node_id = n.id AND i.alive = 1 AND i.busy_task IS NULL
		  WHERE n.id IN (`+placeholders+`)
		  GROUP BY n.id`, args...)
	if err != nil {
		return nil, fmt.Errorf("free slots by node: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var free int
		if err := rows.Scan(&id, &free); err != nil {
			return nil, fmt.Errorf("scan free slots: %w", err)
		}
		out[id] = free
	}
	return out, rows.Err()
}

func (d *DB) MarkInstancesDead(ctx context.Context, nodeID string) error {
	if _, err := d.ExecContext(ctx,
		`UPDATE node_instances SET alive = 0, updated_at = ? WHERE node_id = ?`,
		Now(), nodeID); err != nil {
		return fmt.Errorf("mark instances dead: %w", err)
	}
	return nil
}

func (d *DB) MarkNodeOffline(ctx context.Context, nodeID string, now int64) error {
	if nodeID == "" {
		return fmt.Errorf("mark node offline: empty node_id")
	}
	if now == 0 {
		now = Now()
	}
	return d.writeTx(ctx, "mark node offline", func(ex txExec) error {
		res, err := ex.execContext(ctx,
			`UPDATE nodes SET status = ?, last_seen_at = ?, resource_version = resource_version + 1
		  WHERE id = ?`, NodeStatusOffline, now, nodeID)
		if err != nil {
			return fmt.Errorf("mark node offline: %w", err)
		}
		if err := nodeRowsAffected(res, "mark node offline"); err != nil {
			return err
		}
		if _, err := ex.execContext(ctx,
			`UPDATE node_instances SET alive = 0, updated_at = ? WHERE node_id = ?`, now, nodeID); err != nil {
			return fmt.Errorf("mark node offline: instances: %w", err)
		}
		return nil
	})
}

func recordReservationOn(ctx context.Context, ex queryExec, nodeID string, obs SlotObservation, now int64) error {
	if obs.TaskID == "" || obs.AssignmentID == "" || obs.ProposedAttempt <= 0 {
		return nil
	}
	var expiresAt int64
	err := ex.queryRowContext(ctx,
		`SELECT assignment_expires_at FROM tasks
		  WHERE id = ? AND phase = ? AND node_id = ? AND assignment_id = ?
		    AND proposed_attempt = ? AND cancel_requested_at IS NULL
		    AND assignment_expires_at IS NOT NULL AND assignment_expires_at > ?`,
		obs.TaskID, TaskPending, nodeID, obs.AssignmentID, obs.ProposedAttempt, now).Scan(&expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("record reservation: read task: %w", err)
	}
	var instanceID string
	err = ex.queryRowContext(ctx,
		`SELECT id FROM node_instances WHERE node_id = ? AND slot = ?`, nodeID, obs.Slot).Scan(&instanceID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("record reservation: read instance: %w", err)
	}
	if _, err := ex.execContext(ctx,
		`UPDATE node_instances
		    SET busy_task = ?, busy_attempt = ?, busy_lease_id = '',
		        busy_assignment_id = ?, busy_expires_at = ?, updated_at = ?
		  WHERE id = ?
		    AND (busy_task IS NULL
		      OR (busy_task = ? AND busy_lease_id = '' AND busy_assignment_id = ?)
		      OR (busy_lease_id = '' AND busy_expires_at > 0 AND busy_expires_at <= ?))`,
		obs.TaskID, obs.ProposedAttempt, obs.AssignmentID, expiresAt, now, instanceID,
		obs.TaskID, obs.AssignmentID, now); err != nil {
		return fmt.Errorf("record reservation: %w", err)
	}
	return nil
}

func (d *DB) ReclaimStaleSlots(ctx context.Context, nodeID string, observations []SlotObservation, now int64) (int, error) {
	if nodeID == "" {
		return 0, fmt.Errorf("reclaim stale slots: empty node_id")
	}
	if now == 0 {
		now = Now()
	}
	if len(observations) == 0 {
		return 0, nil
	}
	var released int
	if err := d.writeTx(ctx, "reclaim stale slots", func(ex txExec) error {
		var one int
		if err := ex.queryRowContext(ctx, `SELECT 1 FROM nodes WHERE id = ?`, nodeID).Scan(&one); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("reclaim stale slots: read node: %w", err)
		}
		for _, obs := range observations {
			if obs.Busy == nil || obs.Slot < 0 {
				continue
			}
			if *obs.Busy {
				if rerr := recordReservationOn(ctx, ex, nodeID, obs, now); rerr != nil {
					return fmt.Errorf("reclaim stale slots: %w", rerr)
				}
				continue
			}
			if obs.TaskID == "" {
				continue
			}
			var (
				instanceID     string
				busyTask       string
				busyAttempt    int
				busyLease      string
				busyAssignment string
				updatedAt      int64
			)
			err := ex.queryRowContext(ctx,
				`SELECT id, COALESCE(busy_task,''), busy_attempt, busy_lease_id, busy_assignment_id, updated_at
			   FROM node_instances WHERE node_id = ? AND slot = ?`, nodeID, obs.Slot).
				Scan(&instanceID, &busyTask, &busyAttempt, &busyLease, &busyAssignment, &updatedAt)
			if errors.Is(err, sql.ErrNoRows) {
				continue // 节点报的是它已不申报的 slot：没有可回收的绑定
			}
			if err != nil {
				return fmt.Errorf("reclaim stale slots: read instance: %w", err)
			}
			if busyTask == "" {
				continue
			}
			if obs.Attempt > 0 && obs.LeaseID != "" {
				if busyTask != obs.TaskID || busyAttempt != obs.Attempt || busyLease != obs.LeaseID {
					continue
				}
				if obs.ObservedAt > 0 && updatedAt > obs.ObservedAt {
					continue
				}
				if _, rerr := reapAttemptOn(ctx, ex, busyTask, busyAttempt, nodeID, busyLease, instanceID,
					now, ReclaimReasonNodeIdle); rerr != nil && !errors.Is(rerr, ErrNotFound) {
					return fmt.Errorf("reclaim stale slots: %w", rerr)
				}
				if _, rerr := releaseSlotBindingOn(ctx, ex, nodeID, instanceID, busyTask, busyAttempt, now); rerr != nil {
					return rerr
				}
				released++
				continue
			}
			if obs.AssignmentID == "" || obs.ProposedAttempt <= 0 {
				continue
			}
			if busyTask != obs.TaskID || busyAttempt != obs.ProposedAttempt || busyLease != "" ||
				busyAssignment != obs.AssignmentID {
				continue
			}
			if obs.ObservedAt > 0 && updatedAt > obs.ObservedAt {
				continue
			}
			res, uerr := ex.execContext(ctx,
				`UPDATE node_instances
			    SET busy_task = NULL, busy_attempt = 0, busy_lease_id = '',
			        busy_assignment_id = '', busy_expires_at = 0, updated_at = ?
			  WHERE id = ? AND busy_task = ? AND busy_attempt = ? AND busy_lease_id = ''
			    AND busy_assignment_id = ?`,
				now, instanceID, obs.TaskID, obs.ProposedAttempt, obs.AssignmentID)
			if uerr != nil {
				return fmt.Errorf("reclaim stale slots: clear reservation: %w", uerr)
			}
			if n, rerr := res.RowsAffected(); rerr != nil {
				return fmt.Errorf("reclaim stale slots: reservation rows: %w", rerr)
			} else if n > 0 {
				released++
			}
		}
		return nil
	}); err != nil {
		return released, err
	}
	return released, nil
}

type LostExecutionReclaim struct {
	Executions   int      // 写了（或已有）reaped 事实并释放槽的执行数
	Released     int      // 无 attempt 事实可写、但仍释放的槽数（attempt 行缺失）
	Conflicts    []string // 绑定与 attempt/任务事实对不上：整条跳过，不释槽不动相位
	Reservations int      // 清掉的失效预约数（无 attempt 事实，不伪造 reaped）
	Requeued     []string // 已回 pending 等重派
	Abandoned    []string // 预算用尽已终局（调用方补失败兜底）
	Cancelled    []string // 取消意图已终局（调用方补终态事实与兜底，#801）
}

func (d *DB) ReclaimLostExecutions(ctx context.Context, nodeID string, reconnected bool,
	observations []SlotObservation, now int64) (LostExecutionReclaim, error) {
	var out LostExecutionReclaim
	if nodeID == "" {
		return out, fmt.Errorf("reclaim lost executions: empty node_id")
	}
	if !reconnected {
		return out, nil
	}
	if now == 0 {
		now = Now()
	}
	var retv0 LostExecutionReclaim
	if err := d.writeTx(ctx, "reclaim lost executions", func(ex txExec) error {
		var one int
		if err := ex.queryRowContext(ctx, `SELECT 1 FROM nodes WHERE id = ?`, nodeID).Scan(&one); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("reclaim lost executions: read node: %w", err)
		}

		type binding struct {
			instanceID string
			taskID     string
			attempt    int
			leaseID    string
		}
		var lost []binding
		for _, obs := range observations {
			if obs.Busy == nil || *obs.Busy || obs.Slot < 0 || obs.TaskID != "" ||
				obs.AssignmentID != "" || obs.Attempt > 0 || obs.LeaseID != "" {
				continue
			}
			var (
				instanceID string
				busyTask   string
				busyAtt    int
				busyLease  string
				busyAssign string
				updatedAt  int64
			)
			err := ex.queryRowContext(ctx,
				`SELECT id, COALESCE(busy_task,''), busy_attempt, busy_lease_id, busy_assignment_id, updated_at
			   FROM node_instances WHERE node_id = ? AND slot = ?`, nodeID, obs.Slot).
				Scan(&instanceID, &busyTask, &busyAtt, &busyLease, &busyAssign, &updatedAt)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return fmt.Errorf("reclaim lost executions: read instance: %w", err)
			}
			if busyTask == "" {
				continue
			}
			if obs.ObservedAt > 0 && updatedAt > obs.ObservedAt {
				continue
			}
			if busyLease == "" {
				res, uerr := ex.execContext(ctx,
					`UPDATE node_instances
				    SET busy_task = NULL, busy_attempt = 0, busy_lease_id = '',
				        busy_assignment_id = '', busy_expires_at = 0, updated_at = ?
				  WHERE id = ? AND busy_task = ? AND busy_attempt = ? AND busy_lease_id = ''
				    AND busy_assignment_id = ?`,
					now, instanceID, busyTask, busyAtt, busyAssign)
				if uerr != nil {
					return fmt.Errorf("reclaim lost executions: clear reservation: %w", uerr)
				}
				if n, rerr := res.RowsAffected(); rerr != nil {
					return fmt.Errorf("reclaim lost executions: reservation rows: %w", rerr)
				} else if n > 0 {
					out.Reservations++
				}
				continue
			}
			lost = append(lost, binding{instanceID: instanceID, taskID: busyTask, attempt: busyAtt, leaseID: busyLease})
		}

		for _, b := range lost {
			r, berr := d.reclaimLostBinding(ctx, ex.tx, nodeID, b.instanceID, b.taskID, b.attempt, b.leaseID, now)
			if berr != nil {
				return berr
			}
			out.Executions += r.executions
			out.Released += r.released
			if r.conflict {
				out.Conflicts = append(out.Conflicts, b.taskID)
			}
			if r.abandoned {
				out.Abandoned = append(out.Abandoned, b.taskID)
			} else if r.cancelled {
				out.Cancelled = append(out.Cancelled, b.taskID)
			} else if r.requeued {
				out.Requeued = append(out.Requeued, b.taskID)
			}
		}

		retv0 = out
		return nil
	}); err != nil {
		return LostExecutionReclaim{}, err
	}
	return retv0, nil
}

type lostBindingResult struct {
	requeued   bool
	abandoned  bool
	cancelled  bool
	executions int
	released   int
	conflict   bool
}

func (d *DB) reclaimLostBinding(ctx context.Context, tx *sql.Tx, nodeID, instanceID, taskID string,
	attempt int, leaseID string, now int64) (lostBindingResult, error) {
	var res lostBindingResult
	ex := txExec{tx: tx}
	att, aerr := getTaskAttemptOn(ctx, ex, taskID, attempt)
	switch {
	case errors.Is(aerr, ErrNotFound):
		if _, rerr := releaseSlotBindingOn(ctx, ex, nodeID, instanceID, taskID, attempt, now); rerr != nil {
			return res, rerr
		}
		res.released = 1
		return res, nil
	case aerr != nil:
		return res, aerr
	case att.NodeID != nodeID || att.LeaseID != leaseID ||
		(att.InstanceID != "" && att.InstanceID != instanceID):
		res.conflict = true
		return res, nil
	}

	if t, terr := getTaskByIDOn(ctx, ex, taskID); terr == nil {
		sameExecution := t.Attempt == attempt && t.NodeID != nil && *t.NodeID == nodeID &&
			t.LeaseID == leaseID && (t.LeaseInstanceID == "" || t.LeaseInstanceID == instanceID)
		if sameExecution {
			before := t.Phase
			var err error
			if res.requeued, err = d.recoverOneTx(ctx, tx, t, now); err != nil {
				return res, err
			}
			if !res.requeued && before == TaskRunning {
				after, serr := getTaskByIDOn(ctx, ex, taskID)
				if serr != nil {
					return res, serr
				}
				res.abandoned = after.Phase == TaskAbandoned
				res.cancelled = after.Phase == TaskCancelled
			}
		}
	} else if !errors.Is(terr, ErrNotFound) {
		return res, terr
	}
	if _, rerr := reapAttemptOn(ctx, ex, taskID, attempt, nodeID, leaseID, instanceID,
		now, ReclaimReasonLostExecution); rerr != nil {
		return res, rerr
	}
	if _, rerr := releaseSlotBindingOn(ctx, ex, nodeID, instanceID, taskID, attempt, now); rerr != nil {
		return res, rerr
	}
	res.executions = 1
	return res, nil
}

func (d *DB) LeaseSlot(ctx context.Context, nodeID, taskID string, attempt int, leaseID string, slot int) (string, error) {
	if taskID == "" || attempt <= 0 || leaseID == "" || slot < 0 {
		return "", fmt.Errorf("lease slot: taskID/attempt/leaseID/slot required")
	}
	instanceID, err := bindSlotOn(ctx, d, nodeID, slot, taskID, attempt, leaseID, "", 0, Now())
	return instanceID, err
}

func bindSlotOn(ctx context.Context, ex queryExec, nodeID string, slot int, taskID string,
	attempt int, leaseID, assignmentID string, proposedAttempt int, now int64) (string, error) {
	var instanceID string
	err := ex.queryRowContext(ctx,
		`SELECT id FROM node_instances WHERE node_id = ? AND slot = ? AND alive = 1`, nodeID, slot).
		Scan(&instanceID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("%w: node %s slot %d 未申报或不可用", ErrSlotUnavailable, nodeID, slot)
	}
	if err != nil {
		return "", fmt.Errorf("bind slot: read instance: %w", err)
	}
	q := `UPDATE node_instances
	        SET busy_task = ?, busy_attempt = ?, busy_lease_id = ?,
	            busy_assignment_id = '', busy_expires_at = 0, updated_at = ?
	      WHERE id = ? AND busy_task IS NULL`
	args := []any{taskID, attempt, leaseID, now, instanceID}
	if proposedAttempt > 0 {
		q = `UPDATE node_instances
		        SET busy_task = ?, busy_attempt = ?, busy_lease_id = ?,
		            busy_assignment_id = '', busy_expires_at = 0, updated_at = ?
		      WHERE id = ? AND (busy_task IS NULL
		        OR (busy_task = ? AND busy_attempt = ? AND busy_lease_id = ''
		            AND busy_assignment_id = ?))`
		args = append(args, taskID, proposedAttempt, assignmentID)
	}
	res, err := ex.execContext(ctx, q, args...)
	if err != nil {
		return "", fmt.Errorf("bind slot: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return "", fmt.Errorf("bind slot rows: %w", err)
	}
	if n != 1 {
		return "", fmt.Errorf("%w: node %s slot %d 已有未回收的占用", ErrSlotUnavailable, nodeID, slot)
	}
	return instanceID, nil
}

func replaceSupersededSlotOn(ctx context.Context, ex queryExec, nodeID string, slot int,
	taskID string, nextAttempt int, now int64) error {
	var instanceID, busyTask, busyLease string
	var busyAttempt int
	err := ex.queryRowContext(ctx,
		`SELECT id, COALESCE(busy_task,''), busy_attempt, busy_lease_id
		   FROM node_instances WHERE node_id = ? AND slot = ? AND alive = 1`, nodeID, slot).
		Scan(&instanceID, &busyTask, &busyAttempt, &busyLease)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("replace superseded slot: read instance: %w", err)
	}
	if busyTask != taskID || busyLease == "" || busyAttempt <= 0 || busyAttempt >= nextAttempt {
		return nil
	}
	att, aerr := getTaskAttemptOn(ctx, ex, taskID, busyAttempt)
	if errors.Is(aerr, ErrNotFound) {
		return nil
	}
	if aerr != nil {
		return fmt.Errorf("replace superseded slot: %w", aerr)
	}
	if att.NodeID != nodeID || att.LeaseID != busyLease || att.InstanceID != instanceID {
		return nil
	}
	if att.ReapedAt != nil {
		if _, rerr := releaseSlotBindingOn(ctx, ex, nodeID, instanceID, taskID, busyAttempt, now); rerr != nil {
			return fmt.Errorf("replace superseded slot: %w", rerr)
		}
		return nil
	}
	if att.Phase != AttemptPhaseRequeued {
		return nil
	}
	if _, rerr := reapAttemptOn(ctx, ex, taskID, busyAttempt, nodeID, busyLease, instanceID,
		now, ReclaimReasonSlotAccept); rerr != nil {
		return fmt.Errorf("replace superseded slot: %w", rerr)
	}
	return nil
}

func (d *DB) ReleaseSlot(ctx context.Context, nodeID, instanceID, taskID string, attempt int) error {
	_, err := releaseSlotBindingOn(ctx, d, nodeID, instanceID, taskID, attempt, Now())
	return err
}

func releaseSlotBindingOn(ctx context.Context, ex queryExec, nodeID, instanceID, taskID string, attempt int, now int64) (int64, error) {
	if instanceID == "" || taskID == "" {
		return 0, nil
	}
	q := `UPDATE node_instances
	        SET busy_task = NULL, busy_attempt = 0, busy_lease_id = '',
	            busy_assignment_id = '', busy_expires_at = 0, updated_at = ?
	       WHERE id = ? AND busy_task = ?`
	args := []any{now, instanceID, taskID}
	if nodeID != "" {
		q += ` AND node_id = ?`
		args = append(args, nodeID)
	}
	if attempt > 0 {
		q += ` AND busy_attempt = ?`
		args = append(args, attempt)
	}
	res, err := ex.execContext(ctx, q, args...)
	if err != nil {
		return 0, fmt.Errorf("release lease slot %s/%s: %w", nodeID, instanceID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("release lease slot rows: %w", err)
	}
	return n, nil
}

type InstanceStat struct {
	Total int // node_instances 行数（与 ListInstances 同口径：不看 alive）
	Busy  int // busy_task IS NOT NULL 的行数
}

const nodeIDBatchSize = 400

func uniqueNodeIDs(nodeIDs []string) []string {
	out := make([]string, 0, len(nodeIDs))
	seen := make(map[string]struct{}, len(nodeIDs))
	for _, id := range nodeIDs {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

func (d *DB) InstanceStatsByNode(ctx context.Context, nodeIDs []string) (map[string]InstanceStat, error) {
	ids := uniqueNodeIDs(nodeIDs)
	out := make(map[string]InstanceStat, len(ids))
	for start := 0; start < len(ids); start += nodeIDBatchSize {
		end := start + nodeIDBatchSize
		if end > len(ids) {
			end = len(ids)
		}
		args := make([]any, end-start)
		for i, id := range ids[start:end] {
			args[i] = id
		}
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(args)), ",")
		err := func() error {
			rows, err := d.QueryContext(ctx,
				`SELECT node_id, COUNT(id), COUNT(busy_task)
				 FROM node_instances
				 WHERE node_id IN (`+placeholders+`)
				 GROUP BY node_id`, args...)
			if err != nil {
				return fmt.Errorf("instance stats by node: %w", err)
			}
			defer rows.Close()
			for rows.Next() {
				var nodeID string
				var stat InstanceStat
				if err := rows.Scan(&nodeID, &stat.Total, &stat.Busy); err != nil {
					return fmt.Errorf("scan instance stats: %w", err)
				}
				out[nodeID] = stat
			}
			return rows.Err()
		}()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
