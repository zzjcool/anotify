package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"

	"github.com/zzjcool/anotify/internal/protocol"
)

func outcomeDispatchedAt(t *testing.T, db *DB, taskID string) sql.NullInt64 {
	t.Helper()
	var at sql.NullInt64
	if err := db.QueryRow(`SELECT outcome_dispatched_at FROM tasks WHERE id = ?`, taskID).Scan(&at); err != nil {
		t.Fatalf("读 outcome_dispatched_at(%s): %v", taskID, err)
	}
	return at
}

func countEventsOfType(t *testing.T, db *DB, traceID, reason string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM events WHERE trace_id = ? AND type = ?`,
		traceID, reason).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", reason, err)
	}
	return n
}

// TestPendingTerminalDispatchesUsesServerClockAnchor 钉住 #802 的锚点：服务端终态时刻，不是节点时钟的 finished_at。
func TestPendingTerminalDispatchesUsesServerClockAnchor(t *testing.T) {
	env := newDecisionEnv(t, decisionOutcomes)
	ctx := context.Background()
	now := Now()
	if _, err := env.db.Exec(`UPDATE tasks SET phase = ?, finished_at = ?, result_accepted_at = ? WHERE id = ?`,
		TaskSucceeded, now-7200, now, env.task.ID); err != nil {
		t.Fatalf("置终态（节点时钟慢 2h）: %v", err)
	}
	nilFinished := v4Task(t, env.db, env.nsID, env.closeC, "trace-nil-finished", "{}")
	if _, err := env.db.Exec(`UPDATE tasks SET phase = ?, outcomes = ?, finished_at = NULL, result_accepted_at = ? WHERE id = ?`,
		TaskSucceeded, `{"close":[]}`, now, nilFinished.ID); err != nil {
		t.Fatalf("置终态（finished_at 被零值覆盖成 NULL）: %v", err)
	}
	untrusted := v4Task(t, env.db, env.nsID, env.closeC, "trace-no-anchor", "{}")
	if _, err := env.db.Exec(`UPDATE tasks SET phase = ?, outcomes = ?, finished_at = NULL, result_accepted_at = NULL WHERE id = ?`,
		TaskSucceeded, `{"close":[]}`, untrusted.ID); err != nil {
		t.Fatalf("置终态（没有服务端时刻）: %v", err)
	}

	pending, err := env.db.PendingTerminalDispatches(ctx, 10)
	if err != nil {
		t.Fatalf("补偿扫描: %v", err)
	}
	seen := map[string]bool{}
	for _, task := range pending {
		seen[task.ID] = true
	}
	if !seen[env.task.ID] {
		t.Fatal("节点时钟偏移的任务漏补了：锚必须是服务端 result_accepted_at")
	}
	if !seen[nilFinished.ID] {
		t.Fatal("finished_at 为 NULL 的任务漏补了：崩溃恢复不能依赖节点给的时间")
	}
	if seen[untrusted.ID] {
		t.Fatal("连服务端终态时刻都没有的行不该进工作集（没有可信锚点）")
	}

	if err := env.db.MarkOutcomeDispatched(ctx, env.task.ID, now); err != nil {
		t.Fatalf("标记: %v", err)
	}
	pending, err = env.db.PendingTerminalDispatches(ctx, 10)
	if err != nil {
		t.Fatalf("补偿扫描（标记后）: %v", err)
	}
	for _, task := range pending {
		if task.ID == env.task.ID {
			t.Fatal("已落账的任务不该再被补偿")
		}
	}
}

// TestPendingTerminalDispatchesSkipsDispatchFailureRows 钉住 #802 的重复失败事实：派发失败行本身就是事实。
func TestPendingTerminalDispatchesSkipsDispatchFailureRows(t *testing.T) {
	env := newDecisionEnv(t, decisionOutcomes)
	ctx := context.Background()
	now := Now()
	if _, err := env.db.Exec(`UPDATE tasks SET phase = ?, result_accepted_at = ? WHERE id = ?`,
		TaskSucceeded, now, env.task.ID); err != nil {
		t.Fatalf("置终态: %v", err)
	}
	if err := env.db.CreateOutcomeDispatch(ctx, OutcomeDispatchInputs{
		NamespaceID: env.nsID, TraceID: env.task.TraceID, ParentTaskID: env.task.ID, Now: now,
		Failures: []DispatchFailureInputs{{Capability: "gone", Version: 1}},
	}); err != nil {
		t.Fatalf("派发失败行: %v", err)
	}
	failed := traceTasksOfPhase(t, env.db, env.task.TraceID, TaskFailed)
	if len(failed) != 1 {
		t.Fatalf("派发失败后应有一条 failed 行，得到 %d", len(failed))
	}
	if !outcomeDispatchedAt(t, env.db, failed[0].ID).Valid {
		t.Fatal("派发失败行必须自带「事实已落账」标记（它是事实本身）")
	}
	pending, err := env.db.PendingTerminalDispatches(ctx, 10)
	if err != nil {
		t.Fatalf("补偿扫描: %v", err)
	}
	for _, task := range pending {
		if task.ID == failed[0].ID {
			t.Fatal("派发失败行进了补偿工作集：会给同一条行补出第二份失败事实")
		}
	}
}

func traceTasksOfPhase(t *testing.T, db *DB, traceID, phase string) []*Task {
	t.Helper()
	rows, err := db.Query(`SELECT `+taskColumns+` FROM tasks WHERE trace_id = ? AND phase = ?`, traceID, phase)
	if err != nil {
		t.Fatalf("读 trace 任务: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []*Task
	for rows.Next() {
		task, serr := scanTask(rows)
		if serr != nil {
			t.Fatalf("scan task: %v", serr)
		}
		out = append(out, task)
	}
	return out
}

func failureFactFor(task *Task, mark bool, dispatch OutcomeDispatchInputs, now int64) FailureFact {
	payload, _ := json.Marshal(map[string]any{"taskId": task.ID, "phase": task.Phase})
	return FailureFact{
		TaskID: task.ID,
		Observation: Event{
			NamespaceID: task.NamespaceID, TraceID: task.TraceID,
			Type: protocol.ReasonTaskFailed, Payload: payload, CreatedAt: now,
		},
		Dispatch: dispatch, MarkDispatched: mark, Now: now,
	}
}

// TestRecordFailureFactRetryDispatchesAfterPlanFailure 钉住 #802 的兜底补跑：重试必须真的建出子任务。
func TestRecordFailureFactRetryDispatchesAfterPlanFailure(t *testing.T) {
	env := newDecisionEnv(t, decisionOutcomes)
	ctx := context.Background()
	now := Now()
	if _, err := env.db.Exec(`UPDATE tasks SET phase = ?, finished_at = ? WHERE id = ?`,
		TaskFailed, now, env.task.ID); err != nil {
		t.Fatalf("置失败终态: %v", err)
	}
	wrote, err := env.db.RecordFailureFact(ctx, failureFactFor(env.task, false, OutcomeDispatchInputs{}, now))
	if err != nil || !wrote {
		t.Fatalf("第一次落失败事实: wrote=%v err=%v", wrote, err)
	}
	if outcomeDispatchedAt(t, env.db, env.task.ID).Valid {
		t.Fatal("兜底计划没解析出来时不该置位（否则巡检不再重试）")
	}

	child := &Task{
		NamespaceID: env.nsID, TraceID: env.task.TraceID,
		CapabilityID: env.closeC.ID, Capability: env.closeC.Name,
		Version: env.closeC.Version, Digest: env.closeC.Digest,
		Params: json.RawMessage(`{"reason":"fallback"}`),
	}
	wrote, err = env.db.RecordFailureFact(ctx, failureFactFor(env.task, true, OutcomeDispatchInputs{
		NamespaceID: env.nsID, TraceID: env.task.TraceID, ParentTaskID: env.task.ID, Now: now,
		Tasks: []*Task{child},
	}, now))
	if err != nil || wrote {
		t.Fatalf("重试应命中已落事实（wrote=false）且建出兜底：wrote=%v err=%v", wrote, err)
	}
	if _, err := env.db.GetTaskByID(ctx, child.ID); err != nil {
		t.Fatalf("重试没建出兜底子任务（静默丢账）: %v", err)
	}
	if !outcomeDispatchedAt(t, env.db, env.task.ID).Valid {
		t.Fatal("兜底派发成功后必须置位")
	}
	if n := countEventsOfType(t, env.db, env.task.TraceID, protocol.ReasonTaskFailed); n != 1 {
		t.Fatalf("重试多写了失败事实：task_failed = %d，want 1", n)
	}

	replay := &Task{
		NamespaceID: env.nsID, TraceID: env.task.TraceID,
		CapabilityID: env.closeC.ID, Capability: env.closeC.Name,
		Version: env.closeC.Version, Digest: env.closeC.Digest,
		Params: json.RawMessage(`{"reason":"replay"}`),
	}
	if _, err := env.db.RecordFailureFact(ctx, failureFactFor(env.task, true, OutcomeDispatchInputs{
		NamespaceID: env.nsID, TraceID: env.task.TraceID, ParentTaskID: env.task.ID, Now: now,
		Tasks: []*Task{replay},
	}, now)); err != nil {
		t.Fatalf("已落账后的重放必须是 no-op: %v", err)
	}
	if _, err := env.db.GetTaskByID(ctx, replay.ID); err == nil {
		t.Fatal("已落账后重放又建了一个兜底子任务")
	}
}

// TestOutcomeDispatchAttemptsPersistAcrossReopen 是新增列的往返：次数是持久事实，重开库不归零。
func TestOutcomeDispatchAttemptsPersistAcrossReopen(t *testing.T) {
	db, path := newTestDBFile(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c := mkCap(nsID, "attempts-roundtrip", 1, nil)
	if err := db.CreateCapability(ctx, withSpec(c)); err != nil {
		t.Fatalf("create capability: %v", err)
	}
	now := Now()
	task := v4Task(t, db, nsID, c, "trace-attempts", "{}")
	if _, err := db.Exec(`UPDATE tasks SET phase = ?, finished_at = ?, result_accepted_at = ? WHERE id = ?`,
		TaskSucceeded, now, now, task.ID); err != nil {
		t.Fatalf("置终态: %v", err)
	}
	if rev, err := db.RecordOutcomeCompensation(ctx, task.ID, "boom", 5); err != nil || rev.Attempts != 1 {
		t.Fatalf("第一次尝试: rev=%+v err=%v", rev, err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	rev, err := reopened.RecordOutcomeCompensation(ctx, task.ID, "boom", 5)
	if err != nil {
		t.Fatalf("重开后记账: %v", err)
	}
	if rev.Attempts != 2 || rev.Dispatched || rev.GivenUp {
		t.Fatalf("次数必须跨重开累计：%+v", rev)
	}
}

// TestRecordOutcomeCompensationGivesUpAtCap 钉住 #802 的次数闸：补不成的行到上限留痕后置位。
func TestRecordOutcomeCompensationGivesUpAtCap(t *testing.T) {
	env := newDecisionEnv(t, decisionOutcomes)
	ctx := context.Background()
	now := Now()
	if _, err := env.db.Exec(`UPDATE tasks SET phase = ?, result_accepted_at = ? WHERE id = ?`,
		TaskSucceeded, now, env.task.ID); err != nil {
		t.Fatalf("置终态: %v", err)
	}
	limit := OutcomeDispatchMaxAttempts
	for i := 1; i <= limit; i++ {
		rev, err := env.db.RecordOutcomeCompensation(ctx, env.task.ID, "boom", limit)
		if err != nil {
			t.Fatalf("第 %d 次补偿记账: %v", i, err)
		}
		if rev.Dispatched {
			t.Fatalf("第 %d 次不该判成已落账", i)
		}
		if rev.Attempts != i {
			t.Fatalf("第 %d 次尝试计数 = %d", i, rev.Attempts)
		}
		if rev.GivenUp != (i == limit) {
			t.Fatalf("第 %d 次 GivenUp = %v", i, rev.GivenUp)
		}
	}
	if !outcomeDispatchedAt(t, env.db, env.task.ID).Valid {
		t.Fatal("到上限必须置位（否则永久失败的行一直占住工作集）")
	}
	if n := countEventsOfType(t, env.db, env.task.TraceID, protocol.ReasonOutcomeError); n != 1 {
		t.Fatalf("放弃重试必须留恰好一条 outcome_error，得到 %d", n)
	}
	pending, err := env.db.PendingTerminalDispatches(ctx, 10)
	if err != nil {
		t.Fatalf("补偿扫描: %v", err)
	}
	for _, task := range pending {
		if task.ID == env.task.ID {
			t.Fatal("放弃后的行还在工作集里")
		}
	}

	if err := env.db.MarkOutcomeDispatched(ctx, env.task.ID, now); err != nil {
		t.Fatalf("标记: %v", err)
	}
	rev, err := env.db.RecordOutcomeCompensation(ctx, env.task.ID, "boom", limit)
	if err != nil {
		t.Fatalf("已落账后记账: %v", err)
	}
	if !rev.Dispatched {
		t.Fatal("标记已置时补偿记账必须判成已落账（这是「补成了」的唯一判据）")
	}
}
