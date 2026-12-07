package store

import (
	"context"
	"fmt"
)

// ListEventsBefore 是 ListEvents 的**游标版**：从 (beforeCreatedAt, beforeID) 这一行
// 之前（更旧）开始取，其余语义与 ListEvents 逐字一致。
//
// 两份 SQL 必须永远等价：同样的 `source <> 'route'` 剪枝（仅当 source=="" 且
// traceID=="" 时）、同样的 ORDER BY、同样的 limit 夹取、同样的列顺序与 scan。
// 唯一允许的差异就是游标谓词 `AND (created_at < ? OR (created_at = ? AND id < ?))`。
// 等价性由 v4test 的 TestEventPageEquivalence 兜住（改剪枝规则时它会红）。
func (d *DB) ListEventsBefore(ctx context.Context, namespaceID, traceID, source string,
	beforeCreatedAt int64, beforeID string, limit int) ([]*Event, error) {
	return d.ListEventsBeforeWithOrigin(ctx, namespaceID, traceID, source, "",
		beforeCreatedAt, beforeID, limit)
}

// ListEventsBeforeWithOrigin 是 ListEventsBefore 的**来源类别**版（口径见 ListEventsWithOrigin）。
func (d *DB) ListEventsBeforeWithOrigin(ctx context.Context, namespaceID, traceID, source, origin string,
	beforeCreatedAt int64, beforeID string, limit int) ([]*Event, error) {
	return d.ListEventsBeforeInNamespaces(ctx, []string{namespaceID}, traceID, source, origin,
		beforeCreatedAt, beforeID, limit)
}

func (d *DB) ListEventsBeforeInNamespaces(ctx context.Context, namespaceIDs []string, traceID, source, origin string,
	beforeCreatedAt int64, beforeID string, limit int) ([]*Event, error) {
	if err := requireNamespaces(namespaceIDs); err != nil {
		return nil, err
	}
	if origin != "" && !IsEventOrigin(origin) {
		return nil, fmt.Errorf("list events before: origin %q 不在封闭集合内（source/test）", origin)
	}
	// limit 夹取必须与 ListEvents 同一实现：两个函数的差别只允许是游标谓词，
	// 否则游标分页的第 1 页与后续页会取到不同窗口。
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	if len(namespaceIDs) == 0 {
		return []*Event{}, nil
	}
	out, err := d.mergeEventChunks(ctx, namespaceIDs, limit, func(chunk []string) (string, []any) {
		return eventPageQuery(chunk, traceID, source, origin, beforeCreatedAt, beforeID, limit)
	})
	if err != nil {
		return nil, fmt.Errorf("list events before: %w", err)
	}
	return out, nil
}

// eventPageQuery 拼出 ListEventsBefore 真正执行的 SQL 与参数。
//
// 单独抽出来是为了让 EXPLAIN QUERY PLAN 断言跑在**真实**语句上：把 SQL 复制一份到
// 测试里写着更省事，但那是在断言测试自己的副本——真实查询换了谓词测试照样绿。
func eventPageQuery(namespaceIDs []string, traceID, source, origin string,
	beforeCreatedAt int64, beforeID string, limit int) (string, []any) {
	return eventMergeQuery(namespaceIDs, traceID, source, origin,
		` AND (created_at < ? OR (created_at = ? AND id < ?))`,
		[]any{beforeCreatedAt, beforeCreatedAt, beforeID}, limit)
}
