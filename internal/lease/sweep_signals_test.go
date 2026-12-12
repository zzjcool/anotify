package lease

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/store"
)

func TestRunOnceZeroNowUsesCurrentClock(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	now := store.Now()
	capability := f.capability(t, "zero-now", false, 3)
	task := f.runningTask(t, capability, now)
	if _, err := f.db.Exec(`UPDATE tasks SET lease_until = ? WHERE id = ?`, now-1, task.ID); err != nil {
		t.Fatalf("过期租约: %v", err)
	}
	report, err := NewSweeper(f.db, nil).RunOnce(ctx, 0)
	if err != nil {
		t.Fatalf("RunOnce(0): %v", err)
	}
	if report.LeasesRequeued != 1 || report.LeasesAbandoned != 0 {
		t.Fatalf("now=0 必须退化成当前时钟（否则过期租约一条都收不回来）：%+v", report)
	}
	sweeper := NewSweeper(f.db, nil)
	if _, err := sweeper.RunOnce(ctx, 0); err != nil {
		t.Fatalf("RunOnce(0) 第二轮: %v", err)
	}
	if sweeper.lastStatsAt <= 0 {
		t.Fatalf("now=0 解析出来的时钟必须交给每个阶段（统计维护的时间戳停在了 %d）", sweeper.lastStatsAt)
	}
}

func TestRunOnceAggregatesStageFailures(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	sweeper := NewSweeper(db, nil)
	sweeper.OnTerminalPending(func(context.Context, *store.Task) error { return nil })
	if err := db.Close(); err != nil {
		t.Fatalf("关库: %v", err)
	}
	if _, err := sweeper.RunOnce(ctx, store.Now()); err == nil {
		t.Fatal("库关掉之后仍报成功：各阶段失败被吞了")
	} else {
		for _, stage := range []string{"回收过期租约", "终态后置动作补偿扫描", "存量账本收敛", "保留期清理", "统计维护"} {
			if !strings.Contains(err.Error(), stage) {
				t.Fatalf("聚合错误里缺「%s」阶段（阶段互不连坐，失败必须逐个汇总）：%v", stage, err)
			}
		}
	}
}

func TestRunOnceLogsConvergedLedgersWhenOnlyAttemptReaped(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	now := store.Now()
	capability := f.capability(t, "converge-log", false, 1)
	task := f.runningTask(t, capability, now)
	if _, err := f.db.Exec(`UPDATE tasks SET phase = ?, finished_at = ? WHERE id = ?`,
		store.TaskSucceeded, now-3600, task.ID); err != nil {
		t.Fatalf("置终态: %v", err)
	}
	if _, err := f.db.Exec(`UPDATE node_instances SET busy_task = NULL, busy_attempt = 0,
		busy_lease_id = '', busy_assignment_id = '', busy_expires_at = 0 WHERE busy_task = ?`, task.ID); err != nil {
		t.Fatalf("先释放物理槽: %v", err)
	}
	var logs bytes.Buffer
	report, err := NewSweeper(f.db, slog.New(slog.NewTextHandler(&logs, nil))).RunOnce(ctx, now)
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if report.LedgersConverged.AttemptsReaped != 1 || report.LedgersConverged.SlotsReleased != 0 {
		t.Fatalf("造的场景应是「只补 reaped」：%+v", report.LedgersConverged)
	}
	if !strings.Contains(logs.String(), "lease sweep converged terminal ledgers") {
		t.Fatalf("只补 reaped 也必须留一条汇总日志（>0 || >0 不能写成 &&/<=）：%s", logs.String())
	}
}

func TestRunOnceLogsConvergedLedgersWhenOnlySlotReleased(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	now := store.Now()
	capability := f.capability(t, "converge-slot-log", false, 1)
	task := f.runningTask(t, capability, now)
	if _, err := f.db.Exec(`UPDATE tasks SET phase = ?, finished_at = ? WHERE id = ?`,
		store.TaskSucceeded, now-3600, task.ID); err != nil {
		t.Fatalf("置终态: %v", err)
	}
	if _, err := f.db.Exec(`UPDATE task_attempts SET reaped_at = ? WHERE task_id = ?`, now-3600, task.ID); err != nil {
		t.Fatalf("先补 reaped: %v", err)
	}
	var logs bytes.Buffer
	report, err := NewSweeper(f.db, slog.New(slog.NewTextHandler(&logs, nil))).RunOnce(ctx, now)
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if report.LedgersConverged.AttemptsReaped != 0 || report.LedgersConverged.SlotsReleased != 1 {
		t.Fatalf("造的场景应是「只放了槽」：%+v", report.LedgersConverged)
	}
	if !strings.Contains(logs.String(), "lease sweep converged terminal ledgers") {
		t.Fatalf("只放槽也必须留一条汇总日志（>0 || >0 的第二个分支不能写成 <=）：%s", logs.String())
	}
}

func retainOnlyEvents(t *testing.T) (*fixture, int64) {
	t.Helper()
	f := newFixture(t)
	now := store.Now()
	if err := f.db.PutSystemConfig(context.Background(), &store.SystemConfig{RetentionEventTTLSec: 10}, 1); err != nil {
		t.Fatalf("写系统配置: %v", err)
	}
	if _, err := f.db.InsertEvent(context.Background(), &store.Event{
		ID: "evt_retention_log", NamespaceID: f.ns.ID, TraceID: "trace-retention-log",
		Source: "manual-1", Type: "manual-1", CreatedAt: now - 100,
	}, now, 0); err != nil {
		t.Fatalf("插旧事件: %v", err)
	}
	return f, now
}

func retainOnlyTasks(t *testing.T) (*fixture, int64) {
	t.Helper()
	f := newFixture(t)
	ctx := context.Background()
	now := store.Now()
	capability := f.capability(t, "retention-tasks", false, 1)
	task := f.newTask(t, capability)
	if _, err := f.db.Exec(`UPDATE tasks SET phase = ?, finished_at = ? WHERE id = ?`,
		store.TaskFailed, now-1000, task.ID); err != nil {
		t.Fatalf("置终态: %v", err)
	}
	if err := f.db.PutSystemConfig(ctx, &store.SystemConfig{RetentionTaskTTLSec: 10}, 1); err != nil {
		t.Fatalf("写系统配置: %v", err)
	}
	return f, now
}

func retainOnlyDeliveries(t *testing.T) (*fixture, int64) {
	t.Helper()
	f := newFixture(t)
	now := store.Now()
	if _, err := f.db.Exec(`INSERT INTO event_deliveries (namespace_id, source, delivery_id, event_id, accepted_at, expires_at)
		VALUES (?, 'manual-1', 'dlv-retention-log', 'evt-retention-log', ?, ?)`, f.ns.ID, now-100, now-1); err != nil {
		t.Fatalf("插过期去重窗: %v", err)
	}
	return f, now
}

func TestRunOnceLogsRetentionDeletionOfTasksAlone(t *testing.T) {
	f, now := retainOnlyTasks(t)
	var logs bytes.Buffer
	report, err := NewSweeper(f.db, slog.New(slog.NewTextHandler(&logs, nil))).RunOnce(context.Background(), now)
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if report.Retention.TasksDeleted != 1 || report.Retention.EventsDeleted != 0 || report.Retention.DeliveriesDeleted != 0 {
		t.Fatalf("造的场景应是「只删了任务」：%+v", report.Retention)
	}
	if !strings.Contains(logs.String(), "retention sweep deleted rows") {
		t.Fatalf("只删任务也必须留一条清理日志（三计数是或关系）：%s", logs.String())
	}
}

func TestRunOnceLogsRetentionDeletionOfDeliveriesAlone(t *testing.T) {
	f, now := retainOnlyDeliveries(t)
	var logs bytes.Buffer
	report, err := NewSweeper(f.db, slog.New(slog.NewTextHandler(&logs, nil))).RunOnce(context.Background(), now)
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if report.Retention.DeliveriesDeleted != 1 || report.Retention.EventsDeleted != 0 || report.Retention.TasksDeleted != 0 {
		t.Fatalf("造的场景应是「只删了去重窗」：%+v", report.Retention)
	}
	if !strings.Contains(logs.String(), "retention sweep deleted rows") {
		t.Fatalf("只删去重窗也必须留一条清理日志（三计数是或关系）：%s", logs.String())
	}
}

func TestRunOnceLogsRetentionDeletionOfEventsAlone(t *testing.T) {
	f, now := retainOnlyEvents(t)
	var logs bytes.Buffer
	report, err := NewSweeper(f.db, slog.New(slog.NewTextHandler(&logs, nil))).RunOnce(context.Background(), now)
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if report.Retention.EventsDeleted < 1 || report.Retention.TasksDeleted != 0 || report.Retention.DeliveriesDeleted != 0 {
		t.Fatalf("造的场景应是「只删了事件」：%+v", report.Retention)
	}
	if !strings.Contains(logs.String(), "retention sweep deleted rows") {
		t.Fatalf("只删事件也必须留一条清理日志（三个计数是或关系）：%s", logs.String())
	}
}

func TestStatsDueTreatsAnyNonZeroStampAsScheduled(t *testing.T) {
	s := NewSweeper(nil, nil)
	s.StatsInterval = time.Hour
	s.lastStatsAt = 1
	if s.statsDue(11) {
		t.Fatal("周期内（lastStatsAt=1，now-1s < 1h）不该做统计维护：哨兵必须只有 0 一个")
	}
	if s.lastStatsAt != 1 {
		t.Fatalf("周期内不该推进 lastStatsAt，实际 %d", s.lastStatsAt)
	}
}

func TestRunOnceRefreshesDriftedTaskStats(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	now := store.Now()
	capability := f.capability(t, "stats-drift", false, 1)
	seed := func(prefix string, from, to int) {
		t.Helper()
		if _, err := f.db.Exec(`INSERT INTO tasks (id, namespace_id, trace_id, capability_id, capability, version, digest, created_at)
			WITH RECURSIVE c(value) AS (SELECT ? UNION ALL SELECT value+1 FROM c WHERE value < ?)
			SELECT ?||value, ?, 'trace-drift', ?, 'stats-drift', ?, ?, ? FROM c`,
			from, to, prefix, f.ns.ID, capability.ID, capability.Version, capability.Digest, now); err != nil {
			t.Fatalf("批量建任务: %v", err)
		}
	}
	stat1 := func() int64 {
		t.Helper()
		var stat string
		if err := f.db.QueryRow(`SELECT stat FROM sqlite_stat1 WHERE tbl = 'tasks' AND idx = 'idx_tasks_trace'`).Scan(&stat); err != nil {
			t.Fatalf("读 sqlite_stat1: %v", err)
		}
		var est int64
		if _, err := fmt.Sscanf(stat, "%d", &est); err != nil {
			t.Fatalf("解析 stat=%q: %v", stat, err)
		}
		return est
	}
	seed("drift-base-", 1, 20)
	if _, err := f.db.Exec(`ANALYZE "tasks"`); err != nil {
		t.Fatalf("基线统计: %v", err)
	}
	seed("drift-grow-", 1, 400)
	if est := stat1(); est > 100 {
		t.Fatalf("基线统计没钉住（stat1=%d），漂移造不出来", est)
	}
	sweeper := NewSweeper(f.db, nil)
	sweeper.StatsInterval = time.Hour
	if _, err := sweeper.RunOnce(ctx, now); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if est := stat1(); est < 400 {
		t.Fatalf("周期到了的那一轮必须真的刷新统计（真实 420 行，stat1 仍停在 %d）：statsDue 的返回值没被用上", est)
	}
}

func TestRunFallsBackToDefaultInterval(t *testing.T) {
	db := testDB(t)
	sweeper := NewSweeper(db, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := sweeper.Run(ctx, 0); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Run 必须在 ctx 结束时返回 ctx 的错误，得到 %v", err)
	}
	if sweeper.lastStatsAt != 0 {
		t.Fatalf("interval<=0 必须回落到 %v，实际 200ms 内就巡检过了（把 0 当周期 = 忙循环）", DefaultInterval)
	}
}

func TestRunLogsSweepFailure(t *testing.T) {
	db := testDB(t)
	var logs bytes.Buffer
	sweeper := NewSweeper(db, slog.New(slog.NewTextHandler(&logs, nil)))
	sweeper.StatsInterval = -1
	if err := db.Close(); err != nil {
		t.Fatalf("关库: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := sweeper.Run(ctx, 20*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Run 必须在 ctx 结束时返回 ctx 的错误，得到 %v", err)
	}
	if !strings.Contains(logs.String(), "lease sweep failed") {
		t.Fatalf("巡检失败必须留一条 warning（吞掉就没有任何信号）：%s", logs.String())
	}
}
