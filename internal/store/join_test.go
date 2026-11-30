package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func joinFixture(t *testing.T, policy, toRef string) (db *DB, nsID string, parent *Task, children []*Task) {
	t.Helper()
	db = newTestDB(t)
	ctx := context.Background()
	nsID, _ = newTestNS(t, db)
	c, _, task, auth, _ := emitFixture(t, db, nsID, "fanout", "join-node", "tr_join")
	child := mkTask(nsID, task.TraceID, c)
	rec := &EmitRecord{
		TaskID: task.ID, ToRef: "collect", Data: json.RawMessage(`{}`),
		PlannedJoin: &EmitJoinFact{Policy: policy, ToRef: toRef},
	}
	if _, _, err := db.EmitAuthorized(ctx, auth, rec, []*Task{child}); err != nil {
		t.Fatalf("emit: %v", err)
	}
	return db, nsID, task, []*Task{child}
}

func TestJoinIntentRoundTrip(t *testing.T) {
	db, nsID, parent, children := joinFixture(t, "all_settled", "collect")
	ctx := context.Background()

	intent, err := db.JoinIntentFor(ctx, parent.ID)
	if err != nil {
		t.Fatalf("读扇入意图: %v", err)
	}
	if intent.NamespaceID != nsID || intent.TraceID != parent.TraceID ||
		intent.Policy != "all_settled" || intent.ToRef != "collect" {
		t.Fatalf("意图往返不一致: %+v", intent)
	}
	members, err := db.JoinMembers(ctx, parent.ID, 0)
	if err != nil {
		t.Fatalf("读成员: %v", err)
	}
	if len(members) != 1 || members[0].TaskID != children[0].ID || members[0].Phase != TaskPending {
		t.Fatalf("成员不一致: %+v", members)
	}
	if total, err := db.JoinMemberCount(ctx, parent.ID); err != nil || total != 1 {
		t.Fatalf("成员数 = %d (err %v)", total, err)
	}
}

func TestJoinIntentNeedsMembers(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	_, _, task, auth, _ := emitFixture(t, db, nsID, "fanout", "join-node", "tr_join_empty")
	rec := &EmitRecord{
		TaskID: task.ID, ToRef: "collect", Data: json.RawMessage(`{}`),
		PlannedJoin: &EmitJoinFact{Policy: "all_settled", ToRef: "collect"},
	}
	if _, _, err := db.EmitAuthorized(ctx, auth, rec, nil); err != nil {
		t.Fatalf("emit: %v", err)
	}
	if _, err := db.JoinIntentFor(ctx, task.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("没有成员时不该写意图, got %v", err)
	}
}

func TestJoinIntentRejectsUnknownPolicy(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c, _, task, auth, _ := emitFixture(t, db, nsID, "fanout", "join-node", "tr_join_bad")
	rec := &EmitRecord{
		TaskID: task.ID, ToRef: "collect", Data: json.RawMessage(`{}`),
		PlannedJoin: &EmitJoinFact{Policy: "whatever", ToRef: "collect"},
	}
	if _, _, err := db.EmitAuthorized(ctx, auth, rec, []*Task{mkTask(nsID, task.TraceID, c)}); err == nil {
		t.Fatal("未知策略应被拒")
	}
}

func TestJoinOpenGate(t *testing.T) {
	cases := []struct {
		name        string
		policy      string
		memberPhase []string
		parentPhase string
		want        bool
	}{
		{"all_settled 还有成员在跑", "all_settled", []string{TaskSucceeded, TaskRunning}, TaskSucceeded, false},
		{"all_settled 全部终态", "all_settled", []string{TaskSucceeded, TaskFailed}, TaskSucceeded, true},
		{"all_settled 父任务还在跑", "all_settled", []string{TaskSucceeded}, TaskRunning, false},
		{"all_succeeded 有失败", "all_succeeded", []string{TaskSucceeded, TaskFailed}, TaskSucceeded, false},
		{"all_succeeded 全成功", "all_succeeded", []string{TaskSucceeded, TaskSucceeded}, TaskSucceeded, true},
		{"first_succeeded 一个成功就开", "first_succeeded", []string{TaskSucceeded, TaskRunning}, TaskRunning, true},
		{"first_succeeded 都还没成功", "first_succeeded", []string{TaskRunning, TaskPending}, TaskRunning, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := newTestDB(t)
			ctx := context.Background()
			nsID, _ := newTestNS(t, db)
			c := v4Cap(t, db, nsID, "fanout", 1)
			parent := v4Task(t, db, nsID, c, "tr_gate", "")
			if _, err := db.ExecContext(ctx,
				`INSERT INTO task_joins (parent_task_id, namespace_id, trace_id, policy, to_ref, created_at)
				 VALUES (?, ?, ?, ?, 'collect', ?)`,
				parent.ID, nsID, parent.TraceID, tc.policy, Now()); err != nil {
				t.Fatalf("写意图: %v", err)
			}
			for _, phase := range tc.memberPhase {
				member := v4Task(t, db, nsID, c, parent.TraceID, "")
				if _, err := db.ExecContext(ctx,
					`INSERT INTO task_join_members (parent_task_id, task_id) VALUES (?, ?)`,
					parent.ID, member.ID); err != nil {
					t.Fatalf("写成员: %v", err)
				}
				if phase != TaskPending {
					pushToPhase(t, db, member.ID, phase)
				}
			}
			if tc.parentPhase != TaskPending {
				pushToPhase(t, db, parent.ID, tc.parentPhase)
			}
			got, err := db.JoinOpen(ctx, parent.ID)
			if tc.want {
				if err != nil || !got {
					t.Fatalf("屏障应闭合, got=%v err=%v", got, err)
				}
				if intents, err := db.OpenJoinIntents(ctx, 10); err != nil || len(intents) != 1 {
					t.Fatalf("巡检应看到 1 条意图, got %d (err %v)", len(intents), err)
				}
				return
			}
			if !errors.Is(err, ErrJoinNotOpen) {
				t.Fatalf("屏障不该闭合, got=%v err=%v", got, err)
			}
		})
	}
}

func TestSettleJoinExactlyOnce(t *testing.T) {
	db, nsID, parent, _ := joinFixture(t, "all_settled", "collect")
	ctx := context.Background()
	collector := v4Cap(t, db, nsID, "collect", 1)

	dispatch := func() JoinSettlement {
		aggregate := mkTask(nsID, parent.TraceID, collector)
		aggregate.ParentTaskID = &parent.ID
		return JoinSettlement{ParentTaskID: parent.ID, Now: Now(),
			Dispatch: OutcomeDispatchInputs{NamespaceID: nsID, TraceID: parent.TraceID,
				ParentTaskID: parent.ID, Tasks: []*Task{aggregate}}}
	}
	first, err := db.SettleJoin(ctx, dispatch())
	if err != nil || !first {
		t.Fatalf("首次结算应成功, got=%v err=%v", first, err)
	}
	again, err := db.SettleJoin(ctx, dispatch())
	if err != nil {
		t.Fatalf("重复结算: %v", err)
	}
	if again {
		t.Fatal("重复结算不该再派发")
	}
	var n int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM tasks WHERE parent_task_id = ? AND capability = 'collect'`, parent.ID).Scan(&n); err != nil {
		t.Fatalf("统计聚合任务: %v", err)
	}
	if n != 1 {
		t.Fatalf("聚合任务数 = %d, want 1", n)
	}
}

func TestJoinMembersTruncatesSummary(t *testing.T) {
	db, _, parent, children := joinFixture(t, "all_settled", "collect")
	ctx := context.Background()
	long := strings.Repeat("积", maxJoinMemberSummary+10)
	if _, err := db.ExecContext(ctx,
		`UPDATE tasks SET phase = ?, summary = ?, artifacts = '[{"path":"out/a.txt","sha256":"abc"}]' WHERE id = ?`,
		TaskSucceeded, long, children[0].ID); err != nil {
		t.Fatalf("造成员终态: %v", err)
	}
	members, err := db.JoinMembers(ctx, parent.ID, 0)
	if err != nil {
		t.Fatalf("读成员: %v", err)
	}
	if len(members) != 1 {
		t.Fatalf("成员数 = %d", len(members))
	}
	if got := len([]rune(members[0].Summary)); got != maxJoinMemberSummary {
		t.Fatalf("summary 截断后长度 = %d, want %d", got, maxJoinMemberSummary)
	}
	if len(members[0].Artifacts) != 1 || members[0].Artifacts[0].Path != "out/a.txt" {
		t.Fatalf("artifacts 未解析: %+v", members[0].Artifacts)
	}
}
