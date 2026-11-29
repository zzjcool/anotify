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

	for _, col := range []string{"started_at", "finished_at", "reaped_at", "result_accepted_at"} {
		_, err := db.Exec(`UPDATE task_attempts SET `+col+` = '2026-11-26T19:37:22Z' WHERE task_id = ? AND attempt = ?`,
			task.ID, attempt)
		if err == nil || !strings.Contains(err.Error(), "unix") {
			t.Fatalf("%s 的 TEXT 时间戳必须被数据库拒绝，得到 %v", col, err)
		}
		if _, err := db.Exec(`UPDATE task_attempts SET `+col+` = 1795721842 WHERE task_id = ? AND attempt = ?`,
			task.ID, attempt); err != nil {
			t.Fatalf("%s 的整数时间戳必须被接受: %v", col, err)
		}
		if _, err := db.Exec(`UPDATE task_attempts SET `+col+` = NULL WHERE task_id = ? AND attempt = ?`,
			task.ID, attempt); err != nil {
			t.Fatalf("%s 的 NULL 必须被接受: %v", col, err)
		}
	}
}

// TestMigrationNormalizesAllAttemptTimeColumns 存量库的四列 TEXT 在 Open 时一起归一成 unix 秒整数
// （块 19 只修 reaped_at，留一列 TEXT 就会让这行再也改不动：整行四列都会被触发器判类型，#799）。
//
// fixture 造的是「记账到 19 的库」这个现场：先停在 18 写进四列 TEXT（那时还没有触发器），再补跑块 19
// ——于是只剩 reaped_at 是整数，其余三列仍是 TEXT，正是 review 指出的残留态；再 Open 只该补跑块 20。
// 版本连续是 parseMigrations 的硬约束，所以块 N 就在 set[N-1]。
func TestMigrationNormalizesAllAttemptTimeColumns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v19-attempt.db")
	set, err := parseMigrations(schemaSQL)
	if err != nil {
		t.Fatalf("parse schema.sql: %v", err)
	}
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	raw.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = raw.Close() })
	if err := applyBaselineMigration(raw, set[0], nil); err != nil {
		t.Fatalf("apply baseline only: %v", err)
	}
	for _, m := range set {
		if m.version == baselineVersion || m.version >= 19 {
			continue
		}
		if err := applyMigration(raw, m, nil); err != nil {
			t.Fatalf("apply migration %d: %v", m.version, err)
		}
	}
	mustExec(t, raw, `INSERT INTO task_attempts
		   (task_id, attempt, node_id, started_at, finished_at, reaped_at, result_accepted_at, reclaim_reason)
		 VALUES ('tsk_legacy_time', 1, 'node_legacy',
		         '2026-11-26T19:37:22Z', '2026-11-26 19:37:23', '2026-11-26T19:37:22Z',
		         '2026-11-26T19:37:24Z', 'node_report')`)
	if err := applyMigration(raw, set[18], nil); err != nil {
		t.Fatalf("apply migration 19: %v", err)
	}
	legacyCols := []string{"started_at", "finished_at", "result_accepted_at"}
	for _, col := range legacyCols {
		var typ string
		if err := raw.QueryRow(`SELECT typeof(` + col + `) FROM task_attempts WHERE task_id = 'tsk_legacy_time'`).
			Scan(&typ); err != nil {
			t.Fatalf("probe %s: %v", col, err)
		}
		if typ != "text" {
			t.Fatalf("前置：块 19 之后 %s 仍是 text 才对（块 19 只归一 reaped_at），得到 %s", col, typ)
		}
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw: %v", err)
	}

	db, err := Open(path)
	if err != nil {
		t.Fatalf("open v19 db（只该补跑块 20）: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if v, err := db.SchemaVersion(); err != nil || v != headVersion {
		t.Fatalf("SchemaVersion = %d, %v; want %d", v, err, headVersion)
	}
	var blocks int
	if err := db.QueryRow(`SELECT count(*) FROM schema_version`).Scan(&blocks); err != nil {
		t.Fatalf("count schema_version: %v", err)
	}
	if blocks != headVersion {
		t.Fatalf("schema_version 行数 = %d，want %d（块 19 已在账上，不能再记一次）", blocks, headVersion)
	}
	want := []struct {
		col string
		sec int64
	}{
		{"started_at", 1795721842},
		{"finished_at", 1795721843},
		{"reaped_at", 1795721842},
		{"result_accepted_at", 1795721844},
	}
	for _, w := range want {
		var (
			typ string
			v   any
		)
		if err := db.QueryRow(`SELECT typeof(`+w.col+`), `+w.col+
			` FROM task_attempts WHERE task_id = 'tsk_legacy_time'`).Scan(&typ, &v); err != nil {
			t.Fatalf("read %s: %v", w.col, err)
		}
		if typ != "integer" {
			t.Fatalf("%s 仍是 %s（%v）：四列必须一起归一", w.col, typ, v)
		}
		if sec, ok := v.(int64); !ok || sec != w.sec {
			t.Fatalf("%s = %v, want %d", w.col, v, w.sec)
		}
	}
	var rows int
	var reason string
	if err := db.QueryRow(`SELECT count(*), max(reclaim_reason) FROM task_attempts`).Scan(&rows, &reason); err != nil {
		t.Fatalf("probe row: %v", err)
	}
	if rows != 1 || reason != "node_report" {
		t.Fatalf("归一不得删行/改回收原因：rows=%d reason=%q", rows, reason)
	}
	var triggers int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'trigger' AND name LIKE 'trg_task_attempts_time_%'`).
		Scan(&triggers); err != nil {
		t.Fatalf("probe triggers: %v", err)
	}
	if triggers != 2 {
		t.Fatalf("head 块应建出 2 个时间列类型触发器，找到 %d 个", triggers)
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
	for _, w := range want {
		var typ string
		if err := db2.QueryRow(`SELECT typeof(` + w.col + `) FROM task_attempts WHERE task_id = 'tsk_legacy_time'`).
			Scan(&typ); err != nil {
			t.Fatalf("重开后读 %s: %v", w.col, err)
		}
		if typ != "integer" {
			t.Fatalf("重开改动了 %s 的归一结果: %s", w.col, typ)
		}
	}
}

// TestReapTaskAttemptToleratesLegacyTextTime 一行带外写入的 TEXT 时间戳不能让合法更新失败：
// 「只 SET reaped_at/finished_at 的回收」曾被整行另一列的 TEXT 拦下（ReclaimStaleSlots 因此整批
// 中止，#799 的现场）。归一不了的 TEXT（unixepoch 返回 NULL）迁移后会留在行上，所以 UPDATE 触发器
// 只能按「本次真的改了这一列」判类型；下面先按真实重开的样子把块 20 的语句再执行一遍
// （DROP + 归一 + 重建触发器），再走 ReapTaskAttempt；也顺带钉住 sweep / AckResult 两条写形状
// （COALESCE 对 TEXT 仍返回 TEXT，只有「值没变」才放过）。版本连续是 parseMigrations 的硬约束，
// 所以块 N 就在 set[N-1]。
func TestReapTaskAttemptToleratesLegacyTextTime(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c := v4Cap(t, db, nsID, "dirty-time", 1)
	node := v4Node(t, db, "dirty-time-node", 1)
	task := v4Task(t, db, nsID, c, "tr_dirty_time", "")
	_, _, attempt := v4Grant(t, db, task.ID, node.ID, "asg-"+task.ID)

	for _, name := range []string{"trg_task_attempts_time_insert", "trg_task_attempts_time_update"} {
		if _, err := db.Exec(`DROP TRIGGER ` + name); err != nil {
			t.Fatalf("drop %s: %v", name, err)
		}
	}
	const dirtyFinished = "2026-11-26 19:37:23 (cut by cut -c1-19)"
	if _, err := db.Exec(`UPDATE task_attempts SET finished_at = ? WHERE task_id = ? AND attempt = ?`,
		dirtyFinished, task.ID, attempt); err != nil {
		t.Fatalf("write legacy text finished_at: %v", err)
	}
	set, err := parseMigrations(schemaSQL)
	if err != nil {
		t.Fatalf("parse schema.sql: %v", err)
	}
	mustExec(t, db, set[19].body)

	now := Now()
	if _, err := db.Exec(`UPDATE task_attempts SET finished_at = COALESCE(finished_at, ?) WHERE task_id = ? AND attempt = ?`,
		now, task.ID, attempt); err != nil {
		t.Fatalf("ledger_converge 的 sweep 形状被脏 finished_at 拦下: %v", err)
	}
	if _, err := db.Exec(`UPDATE task_attempts SET result_accepted_at = COALESCE(result_accepted_at, ?) WHERE task_id = ? AND attempt = ?`,
		now, task.ID, attempt); err != nil {
		t.Fatalf("AckResult 的 result_accepted_at 形状被脏 finished_at 拦下: %v", err)
	}
	reaped, err := db.ReapTaskAttempt(ctx, v4ReapInput(t, db, node.ID, task.ID, attempt))
	if err != nil {
		t.Fatalf("只写 reaped_at 的回收被另一列的 TEXT 拦下: %v", err)
	}
	if !reaped {
		t.Fatal("回收应写入 reaped 事实")
	}
	got, err := db.GetTaskAttempt(ctx, task.ID, attempt)
	if err != nil {
		t.Fatalf("read attempt: %v", err)
	}
	if got.ReapedAt == nil {
		t.Fatalf("reaped_at 未落库: %+v", got)
	}
	var typ, finished string
	if err := db.QueryRow(`SELECT typeof(finished_at), finished_at FROM task_attempts WHERE task_id = ? AND attempt = ?`,
		task.ID, attempt).Scan(&typ, &finished); err != nil {
		t.Fatalf("read finished_at: %v", err)
	}
	if typ != "text" || finished != dirtyFinished {
		t.Fatalf("回收不得改写/伪造无法解析的历史值: %s/%q", typ, finished)
	}
	if _, err := db.Exec(`UPDATE task_attempts SET started_at = 'not-a-time' WHERE task_id = ? AND attempt = ?`,
		task.ID, attempt); err == nil {
		t.Fatal("改了列且写 TEXT 仍必须被拒绝")
	}
}
