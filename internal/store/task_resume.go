package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// MaxRerunChain 是 rerun_of 链的遍历上限：它是自我引用的安全阀，不是业务规则。
const MaxRerunChain = 64

// RerunDepth 返回这条任务在 rerun_of 链上的深度（原任务 = 0，第一次重跑 = 1）。
//
// 自动续跑的次数预算按它算（#862）：`resume.maxRounds` 是「同一条逻辑任务最多被
// 自动续几轮」，也就是链深，而不是整条 trace 的重跑总数。这样人手动 rerun 出来的
// 新链不会偷走自动续跑的额度，自动续跑也不会因为别的分支失败而提前放弃。
//
// 链断在已删除的任务上时按「到此为止」计：删掉中间节点不该让计数变成 0 而无限续。
func (d *DB) RerunDepth(ctx context.Context, namespaceID, taskID string) (int, error) {
	if namespaceID == "" || namespaceID == AllNamespaces {
		return 0, ErrNamespaceRequired
	}
	if taskID == "" {
		return 0, fmt.Errorf("rerun depth: empty task id")
	}
	depth := 0
	cur := taskID
	for depth < MaxRerunChain {
		var parent sql.NullString
		err := d.QueryRowContext(ctx,
			`SELECT rerun_of FROM tasks WHERE namespace_id = ? AND id = ?`,
			namespaceID, cur).Scan(&parent)
		if errors.Is(err, sql.ErrNoRows) {
			return depth, nil
		}
		if err != nil {
			return 0, fmt.Errorf("rerun depth: %s: %w", cur, err)
		}
		if !parent.Valid || parent.String == "" {
			return depth, nil
		}
		cur = parent.String
		depth++
	}
	return depth, fmt.Errorf("rerun depth: %s 的 rerun_of 链超过 %d 节（疑似环）", taskID, MaxRerunChain)
}
