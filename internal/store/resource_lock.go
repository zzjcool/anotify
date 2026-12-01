package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/zzjcool/anotify/internal/artifact"
)

func pinnedSpecOn(ctx context.Context, ex queryExec, capabilityID string) (*artifact.Spec, error) {
	var specJSON string
	err := ex.queryRowContext(ctx,
		`SELECT spec FROM capability_versions WHERE id = ?`, capabilityID).Scan(&specJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return &artifact.Spec{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("执行预算: 读能力正文: %w", err)
	}
	var spec artifact.Spec
	if trimmed := strings.TrimSpace(specJSON); trimmed != "" {
		if err := json.Unmarshal([]byte(trimmed), &spec); err != nil {
			return nil, fmt.Errorf("执行预算: 解码能力 spec: %w", err)
		}
	}
	return &spec, nil
}

func declaredLocks(pinned *artifact.Spec, machineVars, namespaceVars map[string]string, params json.RawMessage) []artifact.Lock {
	return artifact.ResolveLocksForTask(pinned.Concurrency.EffectiveLocks(), machineVars, namespaceVars, params)
}

type heldLock struct {
	taskID string
	locks  []artifact.Lock
}

type heldLockRow struct {
	taskID        string
	capabilityID  string
	machineJSON   string
	namespaceJSON string
	paramsJSON    string
}

func heldLocksWhereOn(ctx context.Context, ex queryExec, where string, arg any,
	wantScope artifact.LockScope) ([]heldLock, error) {
	termIn, termArgs := terminalPhaseIn()
	q := `SELECT a.task_id, a.capability_id, a.machine_vars, t.namespace_vars, t.params
	        FROM task_attempts a JOIN tasks t ON t.id = a.task_id
	       WHERE ` + where + ` AND a.reaped_at IS NULL
	         AND t.phase NOT IN (` + termIn + `)`
	args := []any{arg}
	args = append(args, termArgs...)
	rows, err := ex.queryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("资源锁: 统计占用: %w", err)
	}
	var buffered []heldLockRow
	for rows.Next() {
		var row heldLockRow
		if err := rows.Scan(&row.taskID, &row.capabilityID, &row.machineJSON, &row.namespaceJSON, &row.paramsJSON); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("资源锁: 读占用: %w", err)
		}
		buffered = append(buffered, row)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, fmt.Errorf("资源锁: 读占用: %w", err)
	}
	specs := map[string]*artifact.Spec{}
	var out []heldLock
	for _, row := range buffered {
		spec, ok := specs[row.capabilityID]
		if !ok {
			spec, err = pinnedSpecOn(ctx, ex, row.capabilityID)
			if err != nil {
				return nil, err
			}
			specs[row.capabilityID] = spec
		}
		machineVars, merr := decodeStringMap(row.machineJSON)
		if merr != nil {
			return nil, fmt.Errorf("资源锁: 解码 attempt 机器快照: %w", merr)
		}
		namespaceVars, nerr := decodeStringMap(row.namespaceJSON)
		if nerr != nil {
			return nil, fmt.Errorf("资源锁: 解码任务 ns 快照: %w", nerr)
		}
		resolved := artifact.ResolveLocksForTask(
			spec.Concurrency.EffectiveLocks(), machineVars, namespaceVars, json.RawMessage(row.paramsJSON))
		filtered := filterLocksByScope(resolved, wantScope)
		if len(filtered) == 0 {
			continue
		}
		out = append(out, heldLock{taskID: row.taskID, locks: filtered})
	}
	return out, nil
}

func filterLocksByScope(locks []artifact.Lock, scope artifact.LockScope) []artifact.Lock {
	if len(locks) == 0 {
		return nil
	}
	var out []artifact.Lock
	for _, l := range locks {
		if l.EffectiveScope() == scope {
			out = append(out, l)
		}
	}
	return out
}

func nodeHeldLocksOn(ctx context.Context, ex queryExec, nodeID string) ([]heldLock, error) {
	return heldLocksWhereOn(ctx, ex, `a.node_id = ?`, nodeID, artifact.LockScopeNode)
}

func namespaceHeldLocksOn(ctx context.Context, ex queryExec, namespaceID string) ([]heldLock, error) {
	return heldLocksWhereOn(ctx, ex, `t.namespace_id = ?`, namespaceID, artifact.LockScopeNamespace)
}

func locksBlockedByHolders(holders []heldLock, exceptTaskID string, want []artifact.Lock) string {
	for _, holder := range holders {
		if holder.taskID == exceptTaskID {
			continue
		}
		if name := artifact.LocksConflict(holder.locks, want); name != "" {
			return name
		}
	}
	return ""
}

func locksBlockedOn(ctx context.Context, ex queryExec, nodeID, namespaceID, exceptTaskID string,
	want []artifact.Lock) (string, error) {
	if len(want) == 0 {
		return "", nil
	}
	if nodeWant := filterLocksByScope(want, artifact.LockScopeNode); len(nodeWant) > 0 {
		holders, err := nodeHeldLocksOn(ctx, ex, nodeID)
		if err != nil {
			return "", err
		}
		if name := locksBlockedByHolders(holders, exceptTaskID, nodeWant); name != "" {
			return name, nil
		}
	}
	if nsWant := filterLocksByScope(want, artifact.LockScopeNamespace); len(nsWant) > 0 && namespaceID != "" {
		holders, err := namespaceHeldLocksOn(ctx, ex, namespaceID)
		if err != nil {
			return "", err
		}
		if name := locksBlockedByHolders(holders, exceptTaskID, nsWant); name != "" {
			return name, nil
		}
	}
	return "", nil
}
