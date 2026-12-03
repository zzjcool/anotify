package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/zzjcool/anotify/internal/protocol"
)

// TaskLogTail 是一次执行的尾段日志快照（#810）。
//
// 快照**不采集**日志：只有中枢已经从节点真读到一次日志、且任务已进入终态时才按
// (task, attempt) 覆盖写，所以它永远不比节点档案新 —— 只有后者消失（节点离线 /
// 本地档案过期）时才有意义，页面因此必须能区分"实时读到的"和"快照"。
// Attempt 是**真实读到**的那次执行（0 不落库：没有执行事实就没有日志）。
type TaskLogTail struct {
	TaskID    string
	Attempt   int
	NodeID    string
	Lines     []protocol.LogLine
	Truncated bool
	ByteSize  int
	StoredAt  int64
}

// SaveTaskLogTail 写一个 (task, attempt) 的尾段快照；同键重写幂等，
// 且**内容不变时保留原来的 StoredAt**（snapshotAt 说的是这些行有多旧，不是谁刚读过）。
//
// 只接受**不更窄**的覆盖（#810 review）：读侧的 tailLines / sinceSeconds 只回一段窗口，
// 用它盖掉一份完整尾段，会让「节点掉线后还能看到最后 32 KiB」退化成几行且声称完整。
func (d *DB) SaveTaskLogTail(ctx context.Context, tail TaskLogTail) error {
	if tail.TaskID == "" || tail.Attempt <= 0 {
		return fmt.Errorf("save task log tail: taskID/attempt required")
	}
	lines := tail.Lines
	if lines == nil {
		lines = []protocol.LogLine{}
	}
	raw, err := json.Marshal(lines)
	if err != nil {
		return fmt.Errorf("save task log tail %s: encode lines: %w", tail.TaskID, err)
	}
	storedAt := tail.StoredAt
	if storedAt <= 0 {
		storedAt = Now()
	}
	tx, err := d.BeginTx(ctx, nil) // DSN `_txlock=immediate`：读旧快照与写新快照在同一个写锁下
	if err != nil {
		return fmt.Errorf("save task log tail %s: begin: %w", tail.TaskID, err)
	}
	defer func() { _ = tx.Rollback() }()
	var oldLines, oldBytes int
	switch err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(json_array_length(lines), 0), byte_size FROM task_log_tails WHERE task_id = ? AND attempt = ?`,
		tail.TaskID, tail.Attempt).Scan(&oldLines, &oldBytes); {
	case err == nil:
		if len(lines) < oldLines || tail.ByteSize < oldBytes {
			return nil // 更窄的读不是「更新的快照」：留着更完整的那份
		}
	case !errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("save task log tail %s/%d: read existing: %w", tail.TaskID, tail.Attempt, err)
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO task_log_tails (task_id, attempt, node_id, lines, truncated, byte_size, stored_at)
		      VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(task_id, attempt) DO UPDATE SET
		      node_id = excluded.node_id,
		      lines = excluded.lines,
		      truncated = excluded.truncated,
		      byte_size = excluded.byte_size,
		      -- 内容没变就不推进 stored_at（#810 review）：终态任务每被读一次都会重写同一份
		      -- 快照，每次都取 Now() 会让 snapshotAt 从「快照有多旧」漂成「最后一次打开页面」。
		      stored_at = CASE
		            WHEN task_log_tails.lines = excluded.lines
		             AND task_log_tails.truncated = excluded.truncated
		            THEN task_log_tails.stored_at
		            ELSE excluded.stored_at
		      END`,
		tail.TaskID, tail.Attempt, tail.NodeID, string(raw), boolToInt(tail.Truncated), tail.ByteSize, storedAt)
	if err != nil {
		return fmt.Errorf("save task log tail %s/%d: %w", tail.TaskID, tail.Attempt, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("save task log tail %s/%d: commit: %w", tail.TaskID, tail.Attempt, err)
	}
	return nil
}

// GetTaskLogTail 读一个 (task, attempt) 的尾段快照；没有快照 → ErrNotFound。
//
// attempt <= 0 不猜当前 attempt：调用方必须给出**它已经知道**的那个 attempt
// （"当前 attempt" 只能在 server 侧从 task 事实取，store 不替它决定）。
func (d *DB) GetTaskLogTail(ctx context.Context, taskID string, attempt int) (*TaskLogTail, error) {
	if taskID == "" || attempt <= 0 {
		return nil, fmt.Errorf("get task log tail: taskID/attempt required")
	}
	var (
		nodeID    string
		rawLines  string
		truncated int
		byteSize  int
		storedAt  int64
	)
	err := d.QueryRowContext(ctx,
		`SELECT node_id, lines, truncated, byte_size, stored_at
		   FROM task_log_tails WHERE task_id = ? AND attempt = ?`, taskID, attempt).
		Scan(&nodeID, &rawLines, &truncated, &byteSize, &storedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get task log tail %s/%d: %w", taskID, attempt, err)
	}
	tail := &TaskLogTail{
		TaskID: taskID, Attempt: attempt, NodeID: nodeID,
		Truncated: truncated != 0, ByteSize: byteSize, StoredAt: storedAt,
	}
	if uerr := json.Unmarshal([]byte(rawLines), &tail.Lines); uerr != nil {
		return nil, fmt.Errorf("get task log tail %s/%d: decode lines: %w", taskID, attempt, uerr)
	}
	if tail.Lines == nil {
		tail.Lines = []protocol.LogLine{}
	}
	return tail, nil
}
