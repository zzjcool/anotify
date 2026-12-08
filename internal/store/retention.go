package store

import (
	"context"
	"fmt"
	"strings"
)

// 保留策略（config.md §3.6）。
//
// 三张表只进不出会把查询和写入一起拖垮，所以每轮巡检按**中枢系统配置**的 TTL 清理：
//
//	retention.eventTtlSec   events（含剪枝留痕）→ 删除
//	retention.taskTtlSec    终态任务（emits 级联）→ 删除
//	retention.resultTtlSec  只在节点侧清结果目录时用；store **不碰文件系统**
//
// 两条硬规则：
//   - **0 = 永久**（不删）。三种 TTL 各自独立，谁也不代谁兜底。
//   - 活动任务（pending/running）永不删：它们没有 finished_at，也没有「过期」可言。
//
// 范围是 events / tasks 与四张带 expires_at 的表（投递去重记录、会话、CLI 授权会话、上传票据）。
//
// 两条已裁决的边界（父 D3/D6）：引用组安全（一条事件只要其 (namespace, trace_id) 还有任务行就不删，
// 任务行清掉后下一轮自然不再保护）；回执不进自动 sweeper（`playbook_installs` 是安装审计与
// installed_from 的锚点，保留期是产品决策，本函数一行回执都不删，见 DeleteExpiredPlaybookInstalls）。

// taskRetainFromSQL 是任务的**可信保留时钟**（收到 Node 结果用 result_accepted_at；未上报终态用
// finished_at；Node 报告的进程 finish 不驱动保留期）。schema.sql 的 idx_tasks_retain_from 与它
// 逐字共用（表达式索引按语法树匹配），故不加 `t.` 别名——漂移即退回全表扫（#630）。
const taskRetainFromSQL = `COALESCE(result_accepted_at, CASE WHEN reported=0 THEN finished_at END)`

// 批式清理的默认预算：单条 DELETE 的行数上限（先度量后删除）与每轮最多跑几批（避免长时间持写锁）。
const (
	DefaultRetentionBatch   = 1000
	DefaultRetentionBatches = 20
)

// RetentionBudget 是一轮批式清理的预算：单批行数与每轮批数。
type RetentionBudget struct {
	Batch   int
	Batches int
}

// DefaultRetentionBudget 是默认预算，保留期清理与能力 tombstone 回收共用这一份口径（#973）。
func DefaultRetentionBudget() RetentionBudget {
	return RetentionBudget{Batch: DefaultRetentionBatch, Batches: DefaultRetentionBatches}
}

// RetentionStats 汇总一轮清理（日志与运维视图用）。
type RetentionStats struct {
	// EventTTLSec / TaskTTLSec / ResultTTLSec 是本轮生效的配置（0 = 永久）。
	EventTTLSec            int64 `json:"eventTtlSec"`
	TaskTTLSec             int64 `json:"taskTtlSec"`
	ResultTTLSec           int64 `json:"resultTtlSec"`
	EventsDeleted          int64 `json:"eventsDeleted"`
	TasksDeleted           int64 `json:"tasksDeleted"`
	SessionsDeleted        int64 `json:"sessionsDeleted"`
	CliAuthSessionsDeleted int64 `json:"cliAuthSessionsDeleted"`
	UploadTicketsDeleted   int64 `json:"uploadTicketsDeleted"`
	// DeliveriesDeleted 是本轮清掉的**过期投递去重记录**数（只清窗口，不删事件实体）。
	DeliveriesDeleted int64 `json:"deliveriesDeleted"`
	// EventsSkipped / TasksSkipped 表示对应阶段因 TTL=0 被跳过（「没扫」≠「扫了没删」）。
	EventsSkipped bool `json:"eventsSkipped"`
	TasksSkipped  bool `json:"tasksSkipped"`
	// Truncated 表示某阶段被批数预算截断（还有积压，下一轮继续）。
	Truncated bool `json:"truncated"`
}

// RunRetention 跑一轮保留期清理（events + tasks + 四张带 expires_at 的表）。
//
// now 由调用方给（测试可注入）；0 → Now()。配置从 system_config 读（GetSystemConfig），
// 所以「运维改了保留期」下一轮就生效，不需要重启。
//
// 去重窗（event_deliveries）与上传票据只跟 expires_at 走，不跟 eventTtlSec 走（#955）：
// TTL=0 停的是事件实体，这两张表照旧按自己的窗口清；上传票据的对象行/盘上字节仍归 artifact GC。
//
// 顺序固定为「先事件 → 再任务」：事件的引用组保护读的是任务行，必须在任务行还在时判定；
// 反过来（先删任务）会让同 trace 的过期事件在同一轮立刻失去保护、与任务行一起被抹掉（#800）。
//
// 返回的 stats 在出错时也是**部分有效**的：一轮可能删了一部分才被打断，把计数丢掉
// 等于「删了但没人知道」。调用方（lease 巡检）把 stats 打进日志即可，不要中断服务。
func (d *DB) RunRetention(ctx context.Context, now int64) (RetentionStats, error) {
	var stats RetentionStats
	budget := DefaultRetentionBudget()
	if now == 0 {
		now = Now()
	}
	cfg, err := d.GetSystemConfig(ctx)
	if err != nil {
		return stats, fmt.Errorf("run retention: %w", err)
	}
	stats.EventTTLSec = cfg.RetentionEventTTLSec
	stats.TaskTTLSec = cfg.RetentionTaskTTLSec
	stats.ResultTTLSec = cfg.RetentionResultTTLSec

	if stats.EventTTLSec <= 0 {
		stats.EventsSkipped = true
	} else {
		cutoff := now - stats.EventTTLSec
		n, truncated, derr := drainRetention(ctx, budget, func(limit int) (int64, error) {
			return d.DeleteExpiredEvents(ctx, cutoff, limit)
		})
		stats.EventsDeleted = n
		stats.Truncated = stats.Truncated || truncated
		if derr != nil {
			return stats, fmt.Errorf("run retention: events: %w", derr)
		}
	}

	dn, dtrunc, derr := drainRetention(ctx, budget, func(limit int) (int64, error) {
		return d.DeleteExpiredEventDeliveries(ctx, now, limit)
	})
	stats.DeliveriesDeleted = dn
	stats.Truncated = stats.Truncated || dtrunc
	if derr != nil {
		return stats, fmt.Errorf("run retention: event deliveries: %w", derr)
	}

	// 终态任务（执行数据）：emits 由外键 ON DELETE CASCADE 一起回收。
	if stats.TaskTTLSec <= 0 {
		stats.TasksSkipped = true
	} else {
		cutoff := now - stats.TaskTTLSec
		n, truncated, derr := drainRetention(ctx, budget, func(limit int) (int64, error) {
			return d.deleteExpiredTasksAt(ctx, cutoff, now, limit)
		})
		stats.TasksDeleted = n
		stats.Truncated = stats.Truncated || truncated
		if derr != nil {
			return stats, fmt.Errorf("run retention: tasks: %w", derr)
		}
	}

	sn, strunc, serr := drainRetention(ctx, budget, func(limit int) (int64, error) {
		return d.DeleteExpiredSessions(ctx, now, limit)
	})
	stats.SessionsDeleted = sn
	stats.Truncated = stats.Truncated || strunc
	if serr != nil {
		return stats, fmt.Errorf("run retention: sessions: %w", serr)
	}

	cn, ctrunc, cerr := drainRetention(ctx, budget, func(limit int) (int64, error) {
		return d.DeleteExpiredCliAuthSessions(ctx, now-CliAuthExpiryGraceSec, limit)
	})
	stats.CliAuthSessionsDeleted = cn
	stats.Truncated = stats.Truncated || ctrunc
	if cerr != nil {
		return stats, fmt.Errorf("run retention: cli auth sessions: %w", cerr)
	}

	un, utrunc, uerr := drainRetention(ctx, budget, func(limit int) (int64, error) {
		return d.DeleteExpiredArtifactUploads(ctx, now, limit)
	})
	stats.UploadTicketsDeleted = un
	stats.Truncated = stats.Truncated || utrunc
	if uerr != nil {
		return stats, fmt.Errorf("run retention: artifact upload tickets: %w", uerr)
	}

	// playbook 回执**不在这里删**：保留期是产品决策，删除动作见 DeleteExpiredPlaybookInstalls。
	return stats, nil
}

// DeleteExpiredTasks 删除可信终态观察早于 cutoff 的任务，单次最多 limit 行。
// 收到 Node result 用首 result_accepted_at；服务器裁定的未上报终态用 finished_at。
// Node 报告的进程 finish（可很旧/很未来）不驱动保留期。
//
// 限批形式必须是 `DELETE ... WHERE id IN (SELECT ... LIMIT ?)`：`DELETE ... LIMIT`
// 需要 SQLite 编译期开关，依赖它等于把可移植性交给构建产物的运气。
// 按可信观察时间排序：一批删不完时下一轮从更老的开始，积压再大也不会「新的先删」。
//
// **物理事实保留（G1-6S）**：任务行不能比它的执行事实先消失。只要还有一条
// `task_attempts.reaped_at IS NULL` 的 attempt（进程组是否回收没被可信事实证明），
// 这条终态任务就不删：删了之后槽位绑定/历史 attempt 会随外键级联消失，旧进程再也
// 无从对被回收，同一个物理槽可能被新任务复用。
// 代价（接受）：一个永远拿不到 reaped 事实的坏节点会把对应任务钉到人工处理。
//
// limit <= 0 直接返回 0 而不删：调用方传错时「少删」远好于「删全表」。
func (d *DB) DeleteExpiredTasks(ctx context.Context, cutoff int64, limit int) (int64, error) {
	return d.deleteExpiredTasksAt(ctx, cutoff, Now(), limit)
}

// deleteExpiredTasksAt 的 now 只喂「上传票据未过期」保护：用 SQLite unixepoch() 会在注入时钟/回放下分叉（#800）。
func (d *DB) deleteExpiredTasksAt(ctx context.Context, cutoff, now int64, limit int) (int64, error) {
	if limit <= 0 {
		return 0, nil
	}
	_, args := terminalPhaseIn()
	args = append(args, cutoff, now, limit)
	res, err := d.ExecContext(ctx,
		`DELETE FROM tasks WHERE id IN (`+deleteExpiredTasksCandidateSQL()+`)`, args...)
	if err != nil {
		return 0, fmt.Errorf("delete expired tasks: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("delete expired tasks rows affected: %w", err)
	}
	return n, nil
}

// 生产语句的唯一来源：DELETE 与 EXPLAIN 用例跑同一条候选集，过滤/排序键都是 taskRetainFromSQL。
func deleteExpiredTasksCandidateSQL() string {
	phaseIn, _ := terminalPhaseIn()
	return `SELECT t.id FROM tasks t
	    WHERE ` + taskRetainFromSQL + ` IS NOT NULL
	      AND t.phase IN (` + phaseIn + `)
	      AND ` + taskRetainFromSQL + ` < ?
	      AND NOT EXISTS (SELECT 1 FROM node_instances i WHERE i.busy_task=t.id)
	      AND NOT EXISTS (SELECT 1 FROM task_artifact_uploads u WHERE u.task_id=t.id AND u.expires_at > ?)
	      AND NOT EXISTS (
	            SELECT 1 FROM task_attempts a
	             WHERE a.task_id = t.id AND a.reaped_at IS NULL)
	    ORDER BY ` + taskRetainFromSQL + `
	    LIMIT ?`
}

// DeleteExpiredEvents 删除 created_at 早于 cutoff 的事件（含剪枝留痕），单次最多 limit 行。
//
// **引用组安全**（父裁决）：只要同一个 (namespace, trace_id) 还有**任务行**，这条 trace
// 的事件就不删——trace 视图里「根事件还在、链还在跑」是用户正在看的东西，
// 提前把根删掉会让一条活着的链路变成孤儿数据。任务行自己的保留期到了之后，
// 下一轮就会把这些事件一起清掉（引用消失 = 保护失效）。
//
// **不按 source 过滤**：剪枝行同样是「只进不出」的增长来源，给它开特例等于把泄漏留在库里。
//
// 注意本函数**不动去重记录**：去重窗的过期判定在接收路径按 expires_at 现算（见 InsertEvent），
// 与事件实体是否被删无关；清窗口记录是 DeleteExpiredEventDeliveries 的事。
func (d *DB) DeleteExpiredEvents(ctx context.Context, cutoff int64, limit int) (int64, error) {
	if limit <= 0 {
		return 0, nil
	}
	res, err := d.ExecContext(ctx,
		`DELETE FROM events WHERE id IN (`+deleteExpiredEventsCandidateSQL()+`)`, cutoff, limit)
	if err != nil {
		return 0, fmt.Errorf("delete expired events: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("delete expired events rows affected: %w", err)
	}
	return n, nil
}

// 生产语句的唯一来源：DELETE 与 EXPLAIN 用例（TestDeleteExpiredRetentionUsesIndex）跑同一条候选集。
func deleteExpiredEventsCandidateSQL() string {
	return `SELECT e.id FROM events e
	    WHERE e.created_at < ?
	      AND NOT EXISTS (
	            SELECT 1 FROM tasks t
	             WHERE t.namespace_id = e.namespace_id AND t.trace_id = e.trace_id)
	    ORDER BY e.created_at
	    LIMIT ?`
}

// DeleteExpiredEventDeliveries 清理**已过期**的投递去重记录（只清窗口，不删事件实体）。
//
// 它删的是一条「不再起作用的窗口」：删掉之后同 id 的投递会被当成新事件接收
// （与过期语义完全一致），而旧事件实体该留多久仍由 DeleteExpiredEvents 决定。
func (d *DB) DeleteExpiredEventDeliveries(ctx context.Context, now int64, limit int) (int64, error) {
	if limit <= 0 {
		return 0, nil
	}
	res, err := d.ExecContext(ctx,
		`DELETE FROM event_deliveries WHERE rowid IN (`+deleteExpiredEventDeliveriesCandidateSQL()+`)`, now, limit)
	if err != nil {
		return 0, fmt.Errorf("delete expired event deliveries: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("delete expired event deliveries rows affected: %w", err)
	}
	return n, nil
}

// 生产语句的唯一来源（同上）：过期窗口按 idx_event_deliveries_expiry 排序取值。
func deleteExpiredEventDeliveriesCandidateSQL() string {
	return `SELECT rowid FROM event_deliveries
	    WHERE expires_at > 0 AND expires_at <= ?
	    ORDER BY expires_at
	    LIMIT ?`
}

// DeleteExpiredPlaybookInstalls 删除**未被引用**且 created_at 早于 cutoff 的安装回执。
//
// 它是**独立 primitive**，不挂在任何自动 sweeper 里（父裁决：event/task/result 三类
// 自动清理都不删回执）：回执是安装审计（谁在哪一版装了什么，receipt 原文就在行内），
// 它的保留期是产品决策，不是「事件过期」的副作用。call 它的人必须显式给 cutoff。
//
// 引用保护（**检查与删除在同一个事务里**，否则「查完到删之前刚好有人引用」会删掉活引用）：
//   - capability_versions.installed_from / sources.installed_from 指向的 → 永不删；
//   - 被**保留的 trace** 引用的 → 永不删（安装动作以回执 id 作 trace 根时，
//     那条 trace 的事件/任务还在，回执就是它的锚点）。
//
// 引用列没有外键（回执可以被清、能力行不该跟着走），所以保护只能在这里显式判。
// limit <= 0 直接返回 0（同 DeleteExpiredTasks：少删好于删全表）。
func (d *DB) DeleteExpiredPlaybookInstalls(ctx context.Context, cutoff int64, limit int) (int64, error) {
	if limit <= 0 {
		return 0, nil
	}
	var retv0 int64
	if err := d.writeTx(ctx, "delete expired playbook installs", func(ex txExec) error {
		res, err := ex.execContext(ctx,
			`DELETE FROM playbook_installs WHERE id IN (
		   SELECT pi.id FROM playbook_installs pi
		    WHERE pi.created_at < ?
		      AND NOT EXISTS (SELECT 1 FROM capability_versions cv WHERE cv.installed_from = pi.id)
		      AND NOT EXISTS (SELECT 1 FROM sources s WHERE s.installed_from = pi.id)
		      AND NOT EXISTS (SELECT 1 FROM events e WHERE e.trace_id = pi.id)
		      AND NOT EXISTS (SELECT 1 FROM tasks t WHERE t.trace_id = pi.id)
		    ORDER BY pi.created_at
		    LIMIT ?)`, cutoff, limit)
		if err != nil {
			return fmt.Errorf("delete expired playbook installs: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("delete expired playbook installs rows affected: %w", err)
		}
		retv0 = n
		return nil
	}); err != nil {
		return 0, err
	}
	return retv0, nil
}

// drainRetention 按批调用 one，直到某批删不满或预算用尽。
func drainRetention(ctx context.Context, budget RetentionBudget, one func(limit int) (int64, error)) (deleted int64, saturated bool, err error) {
	for i := 0; i < budget.Batches; i++ {
		if err := ctx.Err(); err != nil {
			return deleted, saturated, err
		}
		n, err := one(budget.Batch)
		if err != nil {
			return deleted, saturated, err
		}
		deleted += n
		if n < int64(budget.Batch) {
			return deleted, false, nil
		}
		saturated = true
	}
	return deleted, saturated, nil
}

// terminalPhaseIn 生成终态列表对应的占位符与参数（与 IsTerminalPhase 同一份事实）。
func terminalPhaseIn() (string, []any) {
	phases := []string{TaskSucceeded, TaskFailed, TaskCancelled, TaskAbandoned}
	ph := make([]string, len(phases))
	args := make([]any, len(phases))
	for i, p := range phases {
		ph[i] = "?"
		args[i] = p
	}
	return strings.Join(ph, ","), args
}

// 生产语句的唯一来源：DELETE 与 EXPLAIN 断言（retention_purge_index_test.go）跑同一条候选集；
// 三个 capability_id 引用列走 migration 13 的索引（#628）。
// #954：部署行不是活引用 —— applied 行在回收前按 digest 转给同命名空间的 live 行，回收**之前**重装/复原
// 不必重新 deploy 就保住派发资格（回收轮次先跑过就要重新 deploy，见 `docs/reports/issue-954-tombstone-gc.md` §4）；回执只在**未卸载**时保护它装出的行。
func purgeDeletedCapabilitiesCandidateSQL() string {
	return `SELECT c.id FROM capability_versions c WHERE c.deleted_at IS NOT NULL
 AND NOT EXISTS(SELECT 1 FROM tasks t WHERE t.capability_id=c.id)
 AND NOT EXISTS(SELECT 1 FROM task_attempts a WHERE a.capability_id=c.id)
 AND NOT EXISTS(SELECT 1 FROM task_artifact_manifests m WHERE m.capability_id=c.id)
 AND NOT EXISTS(SELECT 1 FROM playbook_installs p WHERE p.id=c.installed_from AND p.uninstalled_at=0)
 ORDER BY c.deleted_at,c.id LIMIT ?`
}

const purgeHandOverDeploymentsSQL = `UPDATE OR IGNORE deployments
   SET capability_id = (
       SELECT live.id FROM capability_versions live
        WHERE live.namespace_id = deployments.namespace_id
          AND live.digest = deployments.digest
          AND live.deleted_at IS NULL)
 WHERE state = ? AND capability_id IN (`

// PurgeDeletedCapabilities deletes immutable tombstone IDs whose candidate set
// (purgeDeletedCapabilitiesCandidateSQL) has no live reference. It never touches files.
func (d *DB) PurgeDeletedCapabilities(ctx context.Context, limit int) (int64, error) {
	if limit <= 0 {
		return 0, nil
	}
	var retv0 int64
	if err := d.writeTx(ctx, "purge deleted capabilities", func(ex txExec) error {
		if _, err := ex.execContext(ctx,
			purgeHandOverDeploymentsSQL+purgeDeletedCapabilitiesCandidateSQL()+`)`,
			DeploymentApplied, limit); err != nil {
			return fmt.Errorf("purge capability references: hand over deployments: %w", err)
		}
		res, err := ex.execContext(ctx,
			`DELETE FROM capability_versions WHERE id IN (`+purgeDeletedCapabilitiesCandidateSQL()+`)`, limit)
		if err != nil {
			return fmt.Errorf("purge capability references: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		retv0 = n
		return nil
	}); err != nil {
		return 0, err
	}
	return retv0, nil
}
