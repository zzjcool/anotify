package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

var ErrTaskNotRerunnable = errors.New("task_not_rerunnable")

type RerunInputs struct {
	NamespaceID    string
	TaskID         string
	Version        int
	PreparedParams json.RawMessage
	Now            int64
}

// CreateRerunTask 以原任务钉住的输入建一条新任务（原行一个字段都不动）。
//
// 新任务的 trace 继承原任务（#880）：trace 的回答是「这件事一共跑了几轮」，重跑是同一件
// 事的下一次人工尝试，不是一件新事。事件行仍然不可改写——往原 trace 里**插入**新任务行
// 没有改动任何既有行；rerun_of 区分「重跑」与「链路的一跳」。
func (d *DB) CreateRerunTask(ctx context.Context, in RerunInputs) (*Task, error) {
	if in.NamespaceID == "" || in.NamespaceID == AllNamespaces {
		return nil, ErrNamespaceRequired
	}
	if strings.TrimSpace(in.TaskID) == "" {
		return nil, fmt.Errorf("create rerun task: empty task id")
	}
	if in.Version < 0 {
		return nil, fmt.Errorf("create rerun task: version must be >= 0（0 = live）")
	}
	if len(in.PreparedParams) == 0 {
		return nil, fmt.Errorf("create rerun task: params 必须由调用方按目标版本归一后传入")
	}
	if in.Now == 0 {
		in.Now = Now()
	}

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("create rerun task: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	ex := txExec{tx: tx}

	if err := requireNamespaceOn(ctx, ex, in.NamespaceID); err != nil {
		return nil, err
	}
	orig, err := getTaskOn(ctx, ex, in.NamespaceID, in.TaskID)
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(orig.Capability)
	if name == "" {
		return nil, fmt.Errorf("%w: 任务 %s 没有能力名，无法确定要重跑什么", ErrTaskNotRerunnable, orig.ID)
	}

	var (
		capID   string
		version int
		digest  string
	)
	if in.Version > 0 {
		err = ex.queryRowContext(ctx,
			`SELECT id, version, digest FROM capability_versions
			  WHERE namespace_id = ? AND name = ? AND version = ? AND deleted_at IS NULL`,
			in.NamespaceID, name, in.Version).Scan(&capID, &version, &digest)
	} else {
		err = ex.queryRowContext(ctx,
			`SELECT id, version, digest FROM capability_versions
			  WHERE namespace_id = ? AND name = ? AND deleted_at IS NULL
			  ORDER BY version DESC LIMIT 1`,
			in.NamespaceID, name).Scan(&capID, &version, &digest)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("create rerun task: resolve capability %s: %w", name, err)
	}
	if capID == "" || digest == "" || version <= 0 {
		return nil, fmt.Errorf("create rerun task: capability %s@%d 没有真实 version/digest", name, version)
	}

	params := make([]byte, len(in.PreparedParams))
	copy(params, in.PreparedParams)
	task := &Task{
		NamespaceID:  in.NamespaceID,
		TraceID:      orig.TraceID,
		CapabilityID: capID,
		Capability:   name,
		Version:      version,
		Digest:       digest,
		Params:       params,
		Phase:        TaskPending,
		CreatedAt:    in.Now,
		RerunOf:      orig.ID,
	}
	if err := d.createTasksTx(ctx, tx, []*Task{task}); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("create rerun task: commit: %w", err)
	}
	return task, nil
}

func getTaskOn(ctx context.Context, ex queryExec, namespaceID, id string) (*Task, error) {
	if namespaceID == "" || namespaceID == AllNamespaces {
		return nil, ErrNamespaceRequired
	}
	rows, err := ex.queryContext(ctx,
		`SELECT `+taskColumns+` FROM tasks WHERE namespace_id = ? AND id = ?`, namespaceID, id)
	if err != nil {
		return nil, fmt.Errorf("get task: %w", err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("get task: %w", err)
		}
		return nil, ErrNotFound
	}
	return scanTask(rows)
}
