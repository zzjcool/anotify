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

// pinnedSpecOn 读任务钉住的能力版本正文（能力行已删时给空正文，不是「无限」）。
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

func declaredLocksOn(ctx context.Context, ex queryExec, capabilityID string,
	machineVars, namespaceVars map[string]string) ([]artifact.Lock, error) {
	spec, err := pinnedSpecOn(ctx, ex, capabilityID)
	if err != nil {
		return nil, err
	}
	return artifact.ResolveLocks(spec.Concurrency.EffectiveLocks(), machineVars, namespaceVars), nil
}

type heldLock struct {
	locks []artifact.Lock
}

type heldLockRow struct {
	capabilityID  string
	machineJSON   string
	namespaceJSON string
}

func nodeHeldLocksOn(ctx context.Context, ex queryExec, nodeID, exceptTaskID string) ([]heldLock, error) {
	termIn, termArgs := terminalPhaseIn()
	q := `SELECT a.capability_id, a.machine_vars, t.namespace_vars
	        FROM task_attempts a JOIN tasks t ON t.id = a.task_id
	       WHERE a.node_id = ? AND a.reaped_at IS NULL AND a.task_id <> ?
	         AND t.phase NOT IN (` + termIn + `)`
	args := []any{nodeID, exceptTaskID}
	args = append(args, termArgs...)
	rows, err := ex.queryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("资源锁: 统计节点占用: %w", err)
	}
	var buffered []heldLockRow
	for rows.Next() {
		var row heldLockRow
		if err := rows.Scan(&row.capabilityID, &row.machineJSON, &row.namespaceJSON); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("资源锁: 读节点占用: %w", err)
		}
		buffered = append(buffered, row)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, fmt.Errorf("资源锁: 读节点占用: %w", err)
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
		locks := artifact.ResolveLocks(spec.Concurrency.EffectiveLocks(), machineVars, namespaceVars)
		if len(locks) == 0 {
			continue
		}
		out = append(out, heldLock{locks: locks})
	}
	return out, nil
}

func locksBlockedOn(ctx context.Context, ex queryExec, nodeID, taskID string,
	want []artifact.Lock) (string, error) {
	if len(want) == 0 {
		return "", nil
	}
	holders, err := nodeHeldLocksOn(ctx, ex, nodeID, taskID)
	if err != nil {
		return "", err
	}
	for _, holder := range holders {
		if name := artifact.LocksConflict(holder.locks, want); name != "" {
			return name, nil
		}
	}
	return "", nil
}
