package store

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
)

// rerunAttemptIndexesSQL 是 RerunAttemptIndexes 的链上溯 CTE。
//
// 递归步刻意**不写** `t.rerun_of <> ”`：`p.id = t.rerun_of` 已经蕴含它，但写上它
// 规划器就会挑部分索引 idx_tasks_rerun_of 并把每一跳变成整个命名空间的边扫
// （实测：去掉前 `SCAN t USING INDEX idx_tasks_rerun_of`，去掉后两跳都是
// `SEARCH ... sqlite_autoindex_tasks_1 (id=?)`，见 TestRelatedRerunTracesEdgeQueryPlan）。
//
// 单独抽成常量是为了让那条计划用例能对**产品真跑的那条 SQL** 做断言（另写一条同形的
// 串就是假绿）。
const rerunAttemptIndexesSQL = `
		WITH RECURSIVE chain(root, id, depth) AS (
		    SELECT id, id, 1 FROM tasks
		     WHERE namespace_id = ? AND id IN (SELECT value FROM json_each(?))
		    UNION
		    SELECT c.root, t.rerun_of, c.depth + 1
		      FROM tasks t JOIN chain c ON t.id = c.id
		      JOIN tasks p ON p.id = t.rerun_of AND p.namespace_id = t.namespace_id
		     WHERE t.namespace_id = ? AND c.depth < ?
		)
		SELECT root, MAX(depth) FROM chain GROUP BY root`

// RerunAttemptIndexes 返回每个任务在 rerun 链上的序号（1-based：链的原始任务 = 1）。
//
// 只沿 rerun_of 上溯，且只数**库里还在**的行：指向已回收行的边不计入（父行不存在就停），
// 所以祖先被保留期回收后链从剩下的**连续**一段重新计数（孤立的尾行 = 1，而不是「链长」）。
// 这是「当前事实」的读数，不编造被删掉的行。链上的行不存在（老库缺行 / 跨命名空间）时
// 该 id 不出现在结果里，调用方按 1 处理。CTE 按 root（发起上溯的那个任务）分组：同一批里
// 既给原任务又给它的重跑时，原任务也会作为别人的祖先出现（depth 更大），不分组就会把它的
// 序号算成链长。
//
// 序号**不保证唯一**：同一任务被重跑两次就是分叉，两条都是 2（见
// TestRerunAttemptIndexesFork）。它回答的是「第几轮」，不是「第几条」。
func (d *DB) RerunAttemptIndexes(ctx context.Context, namespaceID string, taskIDs []string) (map[string]int, error) {
	if namespaceID == "" || namespaceID == AllNamespaces {
		return nil, ErrNamespaceRequired
	}
	out := make(map[string]int, len(taskIDs))
	if len(taskIDs) == 0 {
		return out, nil
	}
	ids, err := json.Marshal(taskIDs)
	if err != nil {
		return nil, fmt.Errorf("rerun attempt indexes: encode ids: %w", err)
	}
	rows, err := d.queryContext(ctx, rerunAttemptIndexesSQL, namespaceID, string(ids), namespaceID, maxAncestorDepth)
	if err != nil {
		return nil, fmt.Errorf("rerun attempt indexes: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			id    string
			depth int
		)
		if err := rows.Scan(&id, &depth); err != nil {
			return nil, fmt.Errorf("rerun attempt indexes: scan: %w", err)
		}
		out[id] = depth
	}
	return out, rows.Err()
}

// relatedRerunEdgesSQL 是 RelatedRerunTraces 的边表查询。
//
// 单独抽成常量是为了让 TestRelatedRerunTracesEdgeQueryPlan 能对**产品真跑的那条 SQL**
// 做计划断言（另写一条同形的串就是假绿）。
const relatedRerunEdgesSQL = `SELECT id, rerun_of FROM tasks WHERE namespace_id = ? AND rerun_of <> ''`

// RelatedRerunTraces 返回与这条 trace 通过 rerun 链相连的**其它** trace id（升序去重）。
//
// 存在的理由是旧数据：#880 之前每次 rerun 都新开一条 trace，一条 issue 的历次尝试散在
// N 条 trace 里（#625 跨 5 条）。这里沿 rerun_of 双向走一格一格接上（旧 trace 的任务 →
// 它的重跑 → 那条 trace 的再重跑 …），让散了的老 trace 也能一次找全。新数据本来就落在
// 同一条 trace 上，结果是 []。不迁移任何历史行。
//
// 走法是两次查询：一次取本命名空间全部 rerun 边（人工重跑是低频事实，边数 = 点过多少次
// 重跑），在内存里做双向 BFS；再一次按走到的行取它们各自的 trace_id（祖先那一侧没有
// rerun_of，边表里查不到它的 trace；IN 的条数 = 这条链的长度，不是命名空间的规模）。
//
// 代价（#880 review 实测：store.Open 建库 → 100k 任务行 / 1 条 rerun 边 → ANALYZE）：
//   - 加索引前：38–67ms（边表查询是 `SCAN tasks`，代价跟任务行数走，跟「跟边数走」
//     的说法不符）；
//   - 加上迁移块 28 的部分索引 idx_tasks_rerun_of 后：0.3–0.7ms（`SEARCH tasks USING INDEX
//     idx_tasks_rerun_of (namespace_id=?)`）；
//   - 把 sqlite_stat1 清空（批量导入/恢复后、第一次 30s MaintainStats 之前）：又回到 ~37ms
//     —— 规划器看不到「部分索引很小」就照旧扫表。这个窗口自愈，不在这里兜。
//
// 计划断言在 TestRelatedRerunTracesEdgeQueryPlan：走 idx_tasks_rerun_of，且不出现
// `SCAN tasks`。扫到**任务表**就是回退，那条用例会红。
func (d *DB) RelatedRerunTraces(ctx context.Context, namespaceID, traceID string) ([]string, error) {
	if namespaceID == "" || namespaceID == AllNamespaces {
		return nil, ErrNamespaceRequired
	}
	if traceID == "" {
		return nil, fmt.Errorf("related rerun traces: empty trace id")
	}
	seeds := make([]string, 0, 4)
	seedRows, err := d.queryContext(ctx,
		`SELECT id FROM tasks WHERE namespace_id = ? AND trace_id = ?`, namespaceID, traceID)
	if err != nil {
		return nil, fmt.Errorf("related rerun traces: seed: %w", err)
	}
	for seedRows.Next() {
		var id string
		if err := seedRows.Scan(&id); err != nil {
			_ = seedRows.Close()
			return nil, fmt.Errorf("related rerun traces: seed scan: %w", err)
		}
		seeds = append(seeds, id)
	}
	if err := seedRows.Err(); err != nil {
		_ = seedRows.Close()
		return nil, fmt.Errorf("related rerun traces: seed: %w", err)
	}
	_ = seedRows.Close()

	parent := map[string]string{}
	children := map[string][]string{}
	edgeRows, err := d.queryContext(ctx, relatedRerunEdgesSQL, namespaceID)
	if err != nil {
		return nil, fmt.Errorf("related rerun traces: edges: %w", err)
	}
	defer edgeRows.Close()
	for edgeRows.Next() {
		var id, up string
		if err := edgeRows.Scan(&id, &up); err != nil {
			return nil, fmt.Errorf("related rerun traces: edge scan: %w", err)
		}
		parent[id] = up
		children[up] = append(children[up], id)
	}
	if err := edgeRows.Err(); err != nil {
		return nil, fmt.Errorf("related rerun traces: edges: %w", err)
	}

	visited := make(map[string]struct{}, len(seeds))
	queue := make([]string, 0, len(seeds))
	for _, id := range seeds {
		visited[id] = struct{}{}
		queue = append(queue, id)
	}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		next := append([]string(nil), children[id]...)
		if up := parent[id]; up != "" {
			next = append(next, up)
		}
		for _, n := range next {
			if _, seen := visited[n]; seen {
				continue
			}
			visited[n] = struct{}{}
			queue = append(queue, n)
		}
	}
	walked := make([]string, 0, len(visited))
	for id := range visited {
		walked = append(walked, id)
	}
	walkedJSON, err := json.Marshal(walked)
	if err != nil {
		return nil, fmt.Errorf("related rerun traces: encode ids: %w", err)
	}
	traceRows, err := d.queryContext(ctx,
		`SELECT DISTINCT trace_id FROM tasks
		  WHERE namespace_id = ? AND id IN (SELECT value FROM json_each(?)) AND trace_id <> ?`,
		namespaceID, string(walkedJSON), traceID)
	if err != nil {
		return nil, fmt.Errorf("related rerun traces: traces: %w", err)
	}
	defer traceRows.Close()
	out := make([]string, 0, 4)
	for traceRows.Next() {
		var trace string
		if err := traceRows.Scan(&trace); err != nil {
			return nil, fmt.Errorf("related rerun traces: trace scan: %w", err)
		}
		out = append(out, trace)
	}
	if err := traceRows.Err(); err != nil {
		return nil, fmt.Errorf("related rerun traces: traces: %w", err)
	}
	sort.Strings(out)
	return out, nil
}
