package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

// TestTaskAttemptReadsLegacyTextTimes 历史 TEXT 时间戳（ISO-8601）不能让整批读取失败：
// 旧实现按整型扫描时间列，一行坏值就让 ReclaimStaleSlots 中止整批槽位回收（#799）。
func TestTaskAttemptReadsLegacyTextTimes(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c := v4Cap(t, db, nsID, "legacy-times", 1)
	node := v4Node(t, db, "legacy-times-node", 1)
	task := v4Task(t, db, nsID, c, "tr_legacy_times", "")
	_, _, attempt := v4Grant(t, db, task.ID, node.ID, "asg-"+task.ID)

	for _, name := range []string{"trg_task_attempts_time_insert", "trg_task_attempts_time_update"} {
		if _, err := db.Exec(`DROP TRIGGER ` + name); err != nil {
			t.Fatalf("drop %s: %v", name, err)
		}
	}
	if _, err := db.Exec(`UPDATE task_attempts
		    SET started_at = '2026-11-26T19:37:22Z', finished_at = '2026-11-26 19:37:23',
		        reaped_at = '2026-11-26T19:37:22Z'
		  WHERE task_id = ? AND attempt = ?`, task.ID, attempt); err != nil {
		t.Fatalf("write legacy text times: %v", err)
	}

	got, err := db.GetTaskAttempt(ctx, task.ID, attempt)
	if err != nil {
		t.Fatalf("历史 TEXT 时间戳不能拖垮读取: %v", err)
	}
	if got.StartedAt == nil || *got.StartedAt != 1795721842 {
		t.Fatalf("startedAt = %v, want 1795721842", got.StartedAt)
	}
	if got.FinishedAt == nil || *got.FinishedAt != 1795721843 {
		t.Fatalf("finishedAt = %v, want 1795721843", got.FinishedAt)
	}
	if got.ReapedAt == nil || *got.ReapedAt != 1795721842 {
		t.Fatalf("reapedAt = %v, want 1795721842", got.ReapedAt)
	}
	if got, err := db.GetTaskAttempt(ctx, task.ID, attempt); err != nil || got.ReapedAt == nil {
		t.Fatalf("二次读取同样要成功（幂等）: %v", err)
	}
}

// TestTaskAttemptUnparseableTimeIsNotFatal 连解析不了的 TEXT 也不能变成硬错误：
// 读成「没有这个时间事实」（保守：仍算未回收），而不是抛出 invalid syntax 拖垮调用方（#799）。
func TestTaskAttemptUnparseableTimeIsNotFatal(t *testing.T) {
	db := newTestDB(t)
	nsID, _ := newTestNS(t, db)
	c := v4Cap(t, db, nsID, "garbage-time", 1)
	node := v4Node(t, db, "garbage-time-node", 1)
	task := v4Task(t, db, nsID, c, "tr_garbage_time", "")
	_, _, attempt := v4Grant(t, db, task.ID, node.ID, "asg-"+task.ID)

	if _, err := db.Exec(`DROP TRIGGER trg_task_attempts_time_update`); err != nil {
		t.Fatalf("drop update trigger: %v", err)
	}
	if _, err := db.Exec(`UPDATE task_attempts SET reaped_at = 'not-a-time' WHERE task_id = ? AND attempt = ?`,
		task.ID, attempt); err != nil {
		t.Fatalf("write garbage time: %v", err)
	}
	got, err := db.GetTaskAttempt(context.Background(), task.ID, attempt)
	if err != nil {
		t.Fatalf("读不出来的时间戳不能变成硬错误: %v", err)
	}
	if got.ReapedAt != nil {
		t.Fatalf("解析不了的时间戳必须读成未知（不编造值），得到 %d", *got.ReapedAt)
	}
}

// TestTaskAttemptTimeTriggerRejectsText 新建库上的类型约束：时间列只收 unix 秒整数或 NULL。
// 用触发器而不是 CHECK，是因为给既有表加 CHECK 要重建表，而重建过程中关 foreign_keys
// 在迁移事务里做不到（#799）。
func TestTaskAttemptTimeTriggerRejectsText(t *testing.T) {
	db := newTestDB(t)
	nsID, _ := newTestNS(t, db)
	c := v4Cap(t, db, nsID, "time-type", 1)
	node := v4Node(t, db, "time-type-node", 1)
	task := v4Task(t, db, nsID, c, "tr_time_type", "")
	_, _, attempt := v4Grant(t, db, task.ID, node.ID, "asg-"+task.ID)

	_, err := db.Exec(`UPDATE task_attempts SET reaped_at = '2026-11-26T19:37:22Z' WHERE task_id = ? AND attempt = ?`,
		task.ID, attempt)
	if err == nil || !strings.Contains(err.Error(), "unix") {
		t.Fatalf("TEXT 时间戳必须被数据库拒绝，得到 %v", err)
	}
	if _, err := db.Exec(`UPDATE task_attempts SET reaped_at = 1795721842 WHERE task_id = ? AND attempt = ?`,
		task.ID, attempt); err != nil {
		t.Fatalf("整数时间戳必须被接受: %v", err)
	}
	if _, err := db.Exec(`UPDATE task_attempts SET reaped_at = NULL WHERE task_id = ? AND attempt = ?`,
		task.ID, attempt); err != nil {
		t.Fatalf("NULL 必须被接受: %v", err)
	}
}

// TestMigrationReapedAtTextNormalized 存量库的 TEXT reaped_at 在 Open 时就地归一成整数
// （不删行、不改 reclaim_reason），并在新建路径上加上类型约束（#799）。
func TestMigrationReapedAtTextNormalized(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v18-attempt.db")
	set, err := parseMigrations(schemaSQL)
	if err != nil {
		t.Fatalf("parse schema.sql: %v", err)
	}
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	raw.SetMaxOpenConns(1)
	if err := applyBaselineMigration(raw, set[0], nil); err != nil {
		t.Fatalf("apply baseline only: %v", err)
	}
	for _, m := range set {
		if m.version == baselineVersion || m.version >= headVersion {
			continue
		}
		if err := applyMigration(raw, m, nil); err != nil {
			t.Fatalf("apply migration %d: %v", m.version, err)
		}
	}
	mustExec(t, raw, `INSERT INTO task_attempts
		   (task_id, attempt, node_id, started_at, finished_at, reaped_at, reclaim_reason)
		 VALUES ('tsk_legacy_time', 1, 'node_legacy',
		         '2026-11-26T19:37:22Z', '2026-11-26 19:37:23', '2026-11-26T19:37:22Z', '')`)
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw: %v", err)
	}

	db, err := Open(path)
	if err != nil {
		t.Fatalf("open v18 db（块 19 应被应用）: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if v, err := db.SchemaVersion(); err != nil || v != headVersion {
		t.Fatalf("SchemaVersion = %d, %v; want %d", v, err, headVersion)
	}
	var reapedType string
	var reaped int64
	if err := db.QueryRow(`SELECT typeof(reaped_at), reaped_at FROM task_attempts WHERE task_id = 'tsk_legacy_time'`).
		Scan(&reapedType, &reaped); err != nil {
		t.Fatalf("read reaped_at: %v", err)
	}
	if reapedType != "integer" || reaped != 1795721842 {
		t.Fatalf("reaped_at = %s/%d, want integer/1795721842", reapedType, reaped)
	}
	var triggers int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'trigger' AND name LIKE 'trg_task_attempts_time_%'`).
		Scan(&triggers); err != nil {
		t.Fatalf("probe triggers: %v", err)
	}
	if triggers != 2 {
		t.Fatalf("块 19 应建出 2 个时间列类型触发器，找到 %d 个", triggers)
	}
	if _, err := db.Exec(`UPDATE task_attempts SET finished_at = '2026-11-26 19:37:23' WHERE task_id = 'tsk_legacy_time'`); err == nil {
		t.Fatal("迁移后的库仍必须拒绝 TEXT 时间戳")
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	db2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = db2.Close() })
	if v, err := db2.SchemaVersion(); err != nil || v != headVersion {
		t.Fatalf("重开后 SchemaVersion = %d, %v; want %d", v, err, headVersion)
	}
	if err := db2.QueryRow(`SELECT typeof(reaped_at) FROM task_attempts WHERE task_id = 'tsk_legacy_time'`).
		Scan(&reapedType); err != nil {
		t.Fatalf("重开后读 reaped_at: %v", err)
	}
	if reapedType != "integer" {
		t.Fatalf("重开改动了归一结果: %s", reapedType)
	}
}
