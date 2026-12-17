package store

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func seedRetentionTasks(t *testing.T, db *DB, nsID string, c *CapabilityVersion, n int, finishedAt int64) {
	t.Helper()
	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("begin seed: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(
		`INSERT INTO tasks
		   (id, namespace_id, trace_id, capability_id, capability, version, digest,
		    phase, reported, created_at, finished_at, result_accepted_at)
		 VALUES (?,?,?,?,?,?,?,?,0,?,?,NULL)`)
	if err != nil {
		t.Fatalf("prepare seed: %v", err)
	}
	defer stmt.Close()
	for i := 0; i < n; i++ {
		phase := TaskSucceeded
		if i%7 == 0 {
			phase = TaskFailed
		}
		if _, err := stmt.Exec(NewTaskID(), nsID, fmt.Sprintf("tr_ret_%d", i), c.ID, c.Name, 1,
			"sha256:"+strings.Repeat("a", 64), phase, finishedAt+int64(i), finishedAt+int64(i)); err != nil {
			t.Fatalf("seed task %d: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit seed: %v", err)
	}
}

// 候选查询必须走 idx_tasks_retain_from（无 `SCAN t`、无 `USE TEMP B-TREE FOR ORDER BY`），
// 且索引表达式与 taskRetainFromSQL 逐字一致——表达式索引按语法树匹配，差一个字符就退回全表扫。
func TestDeleteExpiredTasksUsesIndex(t *testing.T) {
	db, _ := newTestDBFile(t)
	nsID, _ := newTestNS(t, db)
	c := v4Cap(t, db, nsID, "ret-index-630", 1)

	now := Now()
	seedRetentionTasks(t, db, nsID, c, 600, now-3600)
	mustExec(t, db, `UPDATE tasks SET reported=1, result_accepted_at=finished_at WHERE rowid % 2 = 0`)
	mustExec(t, db, `INSERT INTO tasks
	   (id, namespace_id, trace_id, capability_id, capability, version, digest, phase, created_at)
	   VALUES (?,?,?,?,?,?,?,?,?)`,
		NewTaskID(), nsID, "tr_ret_run", c.ID, c.Name, 1, c.Digest, TaskRunning, now)
	if _, err := db.Exec(`ANALYZE`); err != nil {
		t.Fatalf("analyze: %v", err)
	}

	_, args := terminalPhaseIn()
	args = append(args, now-30*86400, now, DefaultRetentionBatch)
	plan := strings.Join(explainQueryPlan(t, db, deleteExpiredTasksCandidateSQL(), args...), "\n")
	t.Logf("EXPLAIN QUERY PLAN（任务保留期候选集）:\n%s", plan)

	if !strings.Contains(plan, "idx_tasks_retain_from") {
		t.Errorf("候选查询没有走 idx_tasks_retain_from（会退化成全表扫 + 临时排序）:\n%s", plan)
	}
	if strings.Contains(plan, "SCAN t") {
		t.Errorf("候选查询出现 `SCAN t`（全表扫）:\n%s", plan)
	}
	if strings.Contains(plan, "USE TEMP B-TREE FOR ORDER BY") {
		t.Errorf("候选查询要先排序才能取前 %d 行（LIMIT 没有落在 seek 上）:\n%s", DefaultRetentionBatch, plan)
	}

	if n := countIndexRows(t, db, "tasks", "idx_tasks_retain_from"); n != 1 {
		t.Fatalf("idx_tasks_retain_from 有 %d 条, want 1", n)
	}
	var ddl string
	if err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE type='index' AND name=?`,
		"idx_tasks_retain_from").Scan(&ddl); err != nil {
		t.Fatalf("read index ddl: %v", err)
	}
	if !strings.Contains(compactSQL(ddl), compactSQL(taskRetainFromSQL)) {
		t.Fatalf("索引表达式与 taskRetainFromSQL 不一致（表达式索引按语法树匹配，漂移即失去索引）:\n索引: %s\n常量: %s",
			ddl, taskRetainFromSQL)
	}

	src, err := os.ReadFile("retention.go")
	if err != nil {
		t.Fatalf("read retention.go: %v", err)
	}
	if !strings.Contains(string(src), "DELETE FROM tasks WHERE id IN (`+deleteExpiredTasksCandidateSQL()+`)") {
		t.Fatalf("DeleteExpiredTasks 没有用 deleteExpiredTasksCandidateSQL() 拼语句——这里在测一条没人跑的 SQL")
	}
}

// 稳态 10 万条无过期行：全表扫 + 临时排序约 50ms（100 万 0.43s，见 #630）且全程持 DELETE 写锁；走索引是一次 seek，阈值 30ms。
func TestDeleteExpiredTasksSteadyStateCost(t *testing.T) {
	db, _ := newTestDBFile(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c := v4Cap(t, db, nsID, "ret-cost-630", 1)

	now := Now()
	const total = 100_000
	seedRetentionTasks(t, db, nsID, c, total, now-2*86400) // 最近 2 天内完成：一条都不过期
	if _, err := db.Exec(`ANALYZE`); err != nil {
		t.Fatalf("analyze: %v", err)
	}

	cutoff := now - 30*86400
	start := time.Now()
	n, err := db.DeleteExpiredTasks(ctx, cutoff, DefaultRetentionBatch)
	took := time.Since(start)
	if err != nil {
		t.Fatalf("delete expired tasks: %v", err)
	}
	t.Logf("%d 条未过期任务：DeleteExpiredTasks deleted=%d took=%v", total, n, took)
	if n != 0 {
		t.Fatalf("删了 %d 行，期望 0（全部未过期）", n)
	}
	if took > 30*time.Millisecond {
		t.Fatalf("稳态 DeleteExpiredTasks 耗时 %v（>30ms）：保留期清理又变成全表扫了？", took)
	}

	oldID := mustTaskID(t, db)
	mustExec(t, db, `UPDATE tasks SET finished_at=? WHERE id=?`, now-90*86400, oldID)
	if got, err := db.DeleteExpiredTasks(ctx, cutoff, 1); err != nil || got != 1 {
		t.Fatalf("DeleteExpiredTasks(limit=1) = %d, %v; want 1", got, err)
	}
	var left int
	if err := db.QueryRow(`SELECT count(*) FROM tasks WHERE id=?`, oldID).Scan(&left); err != nil {
		t.Fatalf("count old task: %v", err)
	}
	if left != 0 {
		t.Fatalf("过期的老任务没有被删（limit 没有落在 seek 上？）")
	}
	if got := countRows(t, db, "tasks"); got != total-1 {
		t.Fatalf("tasks 行数 = %d, want %d（只该删掉那一条过期任务）", got, total-1)
	}
}

func seedRetentionEvents(t *testing.T, db *DB, nsID, tag string, n int, at func(i int) int64) {
	t.Helper()
	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("begin seed events: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(
		`INSERT INTO events (id, namespace_id, trace_id, source, type, created_at)
		 VALUES (?,?,?,?,?,?)`)
	if err != nil {
		t.Fatalf("prepare seed events: %v", err)
	}
	defer stmt.Close()
	for i := 0; i < n; i++ {
		if _, err := stmt.Exec(fmt.Sprintf("evt_%s_%06d", tag, i), nsID,
			fmt.Sprintf("tr_%s_%06d", tag, i), "github", "push", at(i)); err != nil {
			t.Fatalf("seed event %d: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit seed events: %v", err)
	}
}

// TestDeleteExpiredRetentionUsesIndex 保留期的两条删除语句都必须按索引取批：
// 出现 `SCAN e` 或 `USE TEMP B-TREE FOR ORDER BY` 就是代价 ∝ 表总行数（#953）。
func TestDeleteExpiredRetentionUsesIndex(t *testing.T) {
	db, _ := newTestDBFile(t)
	nsID, _ := newTestNS(t, db)
	now := Now()

	seedRetentionEvents(t, db, nsID, "plan", 600, func(i int) int64 { return now - 3600 + int64(i) })
	mustExec(t, db, `INSERT INTO event_deliveries
	   (namespace_id, source, delivery_id, event_id, accepted_at, expires_at)
	   SELECT ?, 'github', 'dl_' || id, id, ?, ? FROM events`, nsID, now-7200, now-3600)
	if _, err := db.Exec(`ANALYZE`); err != nil {
		t.Fatalf("analyze: %v", err)
	}

	cutoff := now - 30*86400
	plan := strings.Join(explainQueryPlan(t, db, deleteExpiredEventsCandidateSQL(), cutoff, DefaultRetentionBatch), "\n")
	t.Logf("EXPLAIN QUERY PLAN（事件保留期候选集）:\n%s", plan)
	if !strings.Contains(plan, "idx_events_created_at") {
		t.Errorf("候选集没有走 idx_events_created_at（保留期删除会退化成全表扫 + 临时排序）:\n%s", plan)
	}
	if strings.Contains(plan, "SCAN e") {
		t.Errorf("候选集出现 `SCAN e`（全表扫）:\n%s", plan)
	}
	if strings.Contains(plan, "USE TEMP B-TREE FOR ORDER BY") {
		t.Errorf("候选集要先排序才能取前 %d 行（LIMIT 没有落在 seek 上）:\n%s", DefaultRetentionBatch, plan)
	}

	deliveryPlan := strings.Join(explainQueryPlan(t, db,
		deleteExpiredEventDeliveriesCandidateSQL(), now, DefaultRetentionBatch), "\n")
	t.Logf("EXPLAIN QUERY PLAN（投递去重记录清理候选集）:\n%s", deliveryPlan)
	if !strings.Contains(deliveryPlan, "idx_event_deliveries_expiry") {
		t.Errorf("去重记录清理没有走 idx_event_deliveries_expiry:\n%s", deliveryPlan)
	}
	if strings.Contains(deliveryPlan, "SCAN event_deliveries") {
		t.Errorf("去重记录清理出现 `SCAN event_deliveries`（全表扫）:\n%s", deliveryPlan)
	}
	if strings.Contains(deliveryPlan, "USE TEMP B-TREE FOR ORDER BY") {
		t.Errorf("去重记录清理要先排序才能取前 %d 行（LIMIT 没有落在 seek 上）:\n%s", DefaultRetentionBatch, deliveryPlan)
	}

	if n := countIndexRows(t, db, "events", "idx_events_created_at"); n != 1 {
		t.Fatalf("idx_events_created_at 有 %d 条, want 1", n)
	}

	src, err := os.ReadFile("retention.go")
	if err != nil {
		t.Fatalf("read retention.go: %v", err)
	}
	for _, want := range []string{
		"DELETE FROM events WHERE id IN (`+deleteExpiredEventsCandidateSQL()+`)`",
		"DELETE FROM event_deliveries WHERE rowid IN (`+deleteExpiredEventDeliveriesCandidateSQL()+`)`",
	} {
		if !strings.Contains(string(src), want) {
			t.Fatalf("DeleteExpired* 没有用候选集函数拼语句——这里在测一条没人跑的 SQL: %s", want)
		}
	}
}

func TestDeleteExpiredSessionsUsesIndex(t *testing.T) {
	db, _ := newTestDBFile(t)
	_, userID := newTestNS(t, db)
	now := Now()

	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("begin seed sessions: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(
		`INSERT INTO sessions (id, user_id, token_hash, device_name, created_at, expires_at, last_seen)
		 VALUES (?,?,?,?,?,?,?)`)
	if err != nil {
		t.Fatalf("prepare seed sessions: %v", err)
	}
	defer stmt.Close()
	for i := 0; i < 600; i++ {
		if _, err := stmt.Exec(fmt.Sprintf("sess_plan_%06d", i), userID, fmt.Sprintf("h_plan_%06d", i),
			"dev", now-3600, now-1800+int64(i), now-3600); err != nil {
			t.Fatalf("seed session %d: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit seed sessions: %v", err)
	}
	if _, err := db.Exec(`ANALYZE`); err != nil {
		t.Fatalf("analyze: %v", err)
	}

	plan := strings.Join(explainQueryPlan(t, db, deleteExpiredSessionsCandidateSQL(), now, DefaultRetentionBatch), "\n")
	t.Logf("EXPLAIN QUERY PLAN（过期会话候选集）:\n%s", plan)
	if !strings.Contains(plan, "idx_sessions_expires") {
		t.Errorf("候选集没有走 idx_sessions_expires（每轮巡检会退化成全表扫 + 临时排序）:\n%s", plan)
	}
	if strings.Contains(plan, "SCAN sessions") {
		t.Errorf("候选集出现 `SCAN sessions`（全表扫）:\n%s", plan)
	}
	if strings.Contains(plan, "USE TEMP B-TREE FOR ORDER BY") {
		t.Errorf("候选集要先排序才能取前 %d 行（LIMIT 没有落在 seek 上）:\n%s", DefaultRetentionBatch, plan)
	}
	if n := countIndexRows(t, db, "sessions", "idx_sessions_expires"); n != 1 {
		t.Fatalf("idx_sessions_expires 有 %d 条, want 1", n)
	}

	src, err := os.ReadFile("auth.go")
	if err != nil {
		t.Fatalf("read auth.go: %v", err)
	}
	if !strings.Contains(string(src), "DELETE FROM sessions WHERE id IN (`+deleteExpiredSessionsCandidateSQL()+`)`") {
		t.Fatalf("DeleteExpiredSessions 没有用 deleteExpiredSessionsCandidateSQL() 拼语句——这里在测一条没人跑的 SQL")
	}
}

func TestDeleteExpiredEventsSteadyStateCost(t *testing.T) {
	db, _ := newTestDBFile(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	now := Now()
	cutoff := now - 30*86400
	expired := func(i int) int64 { return now - 100*86400 + int64(i) }

	measure := func() time.Duration {
		t.Helper()
		if _, err := db.Exec(`ANALYZE`); err != nil {
			t.Fatalf("analyze: %v", err)
		}
		best := time.Duration(1<<63 - 1)
		for i := 0; i < 5; i++ {
			start := time.Now()
			n, err := db.DeleteExpiredEvents(ctx, cutoff, DefaultRetentionBatch)
			took := time.Since(start)
			if err != nil {
				t.Fatalf("delete expired events: %v", err)
			}
			if n != DefaultRetentionBatch {
				t.Fatalf("单批删了 %d 行, want %d（limit 没落在 seek 上？）", n, DefaultRetentionBatch)
			}
			if took < best {
				best = took
			}
		}
		return best
	}

	seedRetentionEvents(t, db, nsID, "steady-small", 80_000, expired)
	small := measure()
	seedRetentionEvents(t, db, nsID, "steady-large", 240_000, expired)
	large := measure()
	t.Logf("8 万 → 32 万行：同批删除 %v → %v", small, large)

	if large > 100*time.Millisecond {
		t.Fatalf("32 万行同批删除耗时 %v（>100ms）：保留期删除又和表总行数成正比了（#953：30 ev/s 稳态 155M 行 → 单批 >busy_timeout=5000ms，ingest 写者会拿到 database is locked）", large)
	}
	if large > 2*small+8*time.Millisecond {
		t.Fatalf("表行数涨 4 倍后同批删除从 %v 变成 %v：代价没有与表总行数脱钩（#953）", small, large)
	}
}

func mustTaskID(t *testing.T, db *DB) string {
	t.Helper()
	var id string
	if err := db.QueryRow(`SELECT id FROM tasks LIMIT 1`).Scan(&id); err != nil {
		t.Fatalf("pick task id: %v", err)
	}
	return id
}

func compactSQL(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}
