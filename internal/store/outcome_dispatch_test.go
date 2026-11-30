package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"

	"github.com/zzjcool/anotify/internal/protocol"
)

// TestCreateOutcomeDispatchIsAtMostOncePerTask 钉住 #802 的原子闸：同一父任务的重放撞上
// tasks.outcome_dispatched_at 就一行不建（否则每次重试都多出一组下游子任务）。
func TestCreateOutcomeDispatchIsAtMostOncePerTask(t *testing.T) {
	env := newDecisionEnv(t, decisionOutcomes)
	ctx := context.Background()
	newChild := func() *Task {
		return &Task{
			NamespaceID: env.nsID, TraceID: env.task.TraceID,
			CapabilityID: env.closeC.ID, Capability: env.closeC.Name,
			Version: env.closeC.Version, Digest: env.closeC.Digest,
			Params: json.RawMessage(`{"reason":"x"}`),
		}
	}
	dispatch := func(child *Task) error {
		return env.db.CreateOutcomeDispatch(ctx, OutcomeDispatchInputs{
			NamespaceID: env.nsID, TraceID: env.task.TraceID, ParentTaskID: env.task.ID, Now: Now(),
			Tasks: []*Task{child},
		})
	}
	first := newChild()
	if err := dispatch(first); err != nil {
		t.Fatalf("第一次派发应成功: %v", err)
	}
	if n := countTraceTasks(t, env.db, env.nsID, env.task.TraceID); n != 2 {
		t.Fatalf("第一次派发后 trace 任务数 = %d，want 2（router + 1 个子任务）", n)
	}
	second := newChild()
	if err := dispatch(second); !errors.Is(err, ErrOutcomeAlreadyDispatched) {
		t.Fatalf("重放必须撞抢占闸（ErrOutcomeAlreadyDispatched），得到 %v", err)
	}
	if n := countTraceTasks(t, env.db, env.nsID, env.task.TraceID); n != 2 {
		t.Fatalf("重放多建了任务：trace 任务数 = %d，want 2", n)
	}
	if _, err := env.db.GetTaskByID(ctx, second.ID); err == nil {
		t.Fatal("被拒的重放不该留可见行（抢占与建行同一事务，必须一起回滚）")
	}
	var marked sql.NullInt64
	if err := env.db.QueryRow(
		`SELECT outcome_dispatched_at FROM tasks WHERE id = ?`, env.task.ID).Scan(&marked); err != nil {
		t.Fatalf("读标记: %v", err)
	}
	if !marked.Valid {
		t.Fatal("派发成功后 outcome_dispatched_at 必须落账（否则补偿巡检会再派一次）")
	}
}

// TestOutcomeDispatchedAtRoundTripsAcrossReopen 是新增列的往返一致性：写进去的秒数重开库后
// 读出来还是同一个值（标记是持久事实，不是进程内状态）。
func TestOutcomeDispatchedAtRoundTripsAcrossReopen(t *testing.T) {
	db, path := newTestDBFile(t)
	ctx := context.Background()
	ns, err := db.CreateNamespace(ctx, "default", "Default")
	if err != nil {
		t.Fatalf("建命名空间: %v", err)
	}
	nsID := ns.ID
	task := v4Task(t, db, nsID, v4Cap(t, db, nsID, "roundtrip-outcome", 1), "trace-roundtrip", "{}")
	stamp := Now() - 42
	if err := db.MarkOutcomeDispatched(ctx, task.ID, stamp); err != nil {
		t.Fatalf("写标记: %v", err)
	}
	if err := db.MarkOutcomeDispatched(ctx, task.ID, stamp+1000); err != nil {
		t.Fatalf("重复标记应是 no-op，且不覆盖第一次的时刻: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("重开: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	var got sql.NullInt64
	if err := reopened.QueryRow(
		`SELECT outcome_dispatched_at FROM tasks WHERE id = ?`, task.ID).Scan(&got); err != nil {
		t.Fatalf("重开后读标记: %v", err)
	}
	if !got.Valid || got.Int64 != stamp {
		t.Fatalf("重开后标记 = %+v，want %d", got, stamp)
	}
}

// TestInsertRouteObservationIsIdempotent 钉住留痕的查重：补偿重跑会把同一条观察写很多遍，
// 同 (trace, 码, payload) 只该留一行，否则 trace 会被刷成一片重复。
func TestInsertRouteObservationIsIdempotent(t *testing.T) {
	env := newDecisionEnv(t, decisionOutcomes)
	ctx := context.Background()
	payload := map[string]any{"taskId": env.task.ID, "error": "boom"}
	for i := 0; i < 3; i++ {
		if err := env.db.InsertRouteObservation(ctx, env.nsID, env.task.TraceID,
			protocol.ReasonOutcomeError, payload); err != nil {
			t.Fatalf("第 %d 次写观察行: %v", i+1, err)
		}
	}
	if err := env.db.InsertRouteObservation(ctx, env.nsID, env.task.TraceID,
		protocol.ReasonOutcomeError, map[string]any{"taskId": env.task.ID, "error": "other"}); err != nil {
		t.Fatalf("不同 payload 应能写: %v", err)
	}
	var n int
	if err := env.db.QueryRow(`SELECT count(*) FROM events WHERE trace_id = ? AND type = ?`,
		env.task.TraceID, protocol.ReasonOutcomeError).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 2 {
		t.Fatalf("同 payload 重复写只留一行、不同 payload 各一行：得到 %d 行", n)
	}
}
