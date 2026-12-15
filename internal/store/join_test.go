package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/protocol"
)

func joinFixture(t *testing.T, policy, toRef string) (db *DB, nsID string, parent *Task, children []*Task) {
	t.Helper()
	return joinFixtureScope(t, policy, toRef, "")
}

func joinFixtureScope(t *testing.T, policy, toRef, scope string) (db *DB, nsID string, parent *Task, children []*Task) {
	t.Helper()
	db = newTestDB(t)
	ctx := context.Background()
	nsID, _ = newTestNS(t, db)
	c, _, task, auth, _ := emitFixture(t, db, nsID, "fanout", "join-node", "tr_join")
	child := mkTask(nsID, task.TraceID, c)
	rec := &EmitRecord{
		TaskID: task.ID, ToRef: "collect", Data: json.RawMessage(`{}`),
		PlannedJoin: &EmitJoinFact{Policy: policy, ToRef: toRef, Scope: scope},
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
		intent.Policy != "all_settled" || intent.ToRef != "collect" || intent.Scope != "direct" {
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

func TestJoinIntentSubtreeRoundTrip(t *testing.T) {
	db, nsID, parent, _ := joinFixtureScope(t, "all_settled", "collect", "subtree")
	ctx := context.Background()

	intent, err := db.JoinIntentFor(ctx, parent.ID)
	if err != nil {
		t.Fatalf("读扇入意图: %v", err)
	}
	if intent.NamespaceID != nsID || intent.TraceID != parent.TraceID ||
		intent.Policy != "all_settled" || intent.ToRef != "collect" || intent.Scope != "subtree" {
		t.Fatalf("subtree 意图往返不一致: %+v", intent)
	}
}

func TestJoinIntentRewriteUpdatesPolicyToAndScope(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c, _, task, auth, _ := emitFixture(t, db, nsID, "fanout", "join-node", "tr_join_rewrite")
	child1 := mkTask(nsID, task.TraceID, c)
	rec1 := &EmitRecord{
		TaskID: task.ID, ToRef: "collect", Data: json.RawMessage(`{}`),
		PlannedJoin: &EmitJoinFact{Policy: "all_settled", ToRef: "collect", Scope: "direct"},
	}
	if _, _, err := db.EmitAuthorized(ctx, auth, rec1, []*Task{child1}); err != nil {
		t.Fatalf("emit 1: %v", err)
	}
	child2 := mkTask(nsID, task.TraceID, c)
	rec2 := &EmitRecord{
		TaskID: task.ID, ToRef: "collect2", Data: json.RawMessage(`{}`),
		PlannedJoin: &EmitJoinFact{Policy: "all_succeeded", ToRef: "collect2", Scope: "subtree"},
	}
	if _, _, err := db.EmitAuthorized(ctx, auth, rec2, []*Task{child2}); err != nil {
		t.Fatalf("emit 2: %v", err)
	}
	intent, err := db.JoinIntentFor(ctx, task.ID)
	if err != nil {
		t.Fatalf("读扇入意图: %v", err)
	}
	if intent.Policy != "all_succeeded" || intent.ToRef != "collect2" || intent.Scope != "subtree" {
		t.Fatalf("重写已有扇入意图未更新 policy/to/scope: %+v", intent)
	}
}

func TestJoinIntentRewriteDoesNotChangeSettledJoin(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c, _, task, auth, _ := emitFixture(t, db, nsID, "fanout", "join-node", "tr_join_settled")
	child1 := mkTask(nsID, task.TraceID, c)
	rec1 := &EmitRecord{
		TaskID: task.ID, ToRef: "collect", Data: json.RawMessage(`{}`),
		PlannedJoin: &EmitJoinFact{Policy: "all_settled", ToRef: "collect", Scope: "direct"},
	}
	if _, _, err := db.EmitAuthorized(ctx, auth, rec1, []*Task{child1}); err != nil {
		t.Fatalf("emit 1: %v", err)
	}
	collector := v4Cap(t, db, nsID, "collect", 1)
	aggregate := mkTask(nsID, task.TraceID, collector)
	aggregate.ID = NewTaskID()
	aggregate.ParentTaskID = &task.ID
	settled, err := db.SettleJoin(ctx, JoinSettlement{
		ParentTaskID: task.ID, Now: Now(),
		Dispatch: OutcomeDispatchInputs{
			NamespaceID: nsID, TraceID: task.TraceID, ParentTaskID: task.ID,
			Tasks: []*Task{aggregate},
		},
	})
	if err != nil || !settled {
		t.Fatalf("settle join: settled=%v err=%v", settled, err)
	}
	child2 := mkTask(nsID, task.TraceID, c)
	rec2 := &EmitRecord{
		TaskID: task.ID, ToRef: "collect2", Data: json.RawMessage(`{}`),
		PlannedJoin: &EmitJoinFact{Policy: "all_succeeded", ToRef: "collect2", Scope: "subtree"},
	}
	if _, _, err := db.EmitAuthorized(ctx, auth, rec2, []*Task{child2}); err != nil {
		t.Fatalf("emit 2: %v", err)
	}
	intent, err := db.JoinIntentFor(ctx, task.ID)
	if err != nil {
		t.Fatalf("读扇入意图: %v", err)
	}
	if intent.Policy != "all_settled" || intent.ToRef != "collect" || intent.Scope != "direct" {
		t.Fatalf("已结算的扇入意图被二次 emit 改写: %+v", intent)
	}
	var joinTaskID string
	if err := db.QueryRowContext(ctx,
		`SELECT join_task_id FROM task_joins WHERE parent_task_id = ?`, task.ID).Scan(&joinTaskID); err != nil {
		t.Fatalf("读 join_task_id: %v", err)
	}
	if joinTaskID != aggregate.ID {
		t.Fatalf("join_task_id = %q, want %q", joinTaskID, aggregate.ID)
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

func subtreeJoinFixture(t *testing.T, policy, scope string) (*DB, context.Context, *Task, *Task, *Task) {
	t.Helper()
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c := v4Cap(t, db, nsID, "fanout", 1)
	parent := v4Task(t, db, nsID, c, "tr_subtree_"+policy+"_"+scope, "")
	child := v4Task(t, db, nsID, c, parent.TraceID, "")
	grandchild := v4Task(t, db, nsID, c, parent.TraceID, "")
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET parent_task_id = ? WHERE id = ?`, parent.ID, child.ID); err != nil {
		t.Fatalf("连 child→parent: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET parent_task_id = ? WHERE id = ?`, child.ID, grandchild.ID); err != nil {
		t.Fatalf("连 grandchild→child: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO task_joins (parent_task_id, namespace_id, trace_id, policy, to_ref, scope, created_at)
		 VALUES (?, ?, ?, ?, 'collect', ?, ?)`,
		parent.ID, nsID, parent.TraceID, policy, scope, Now()); err != nil {
		t.Fatalf("写意图: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO task_join_members (parent_task_id, task_id) VALUES (?, ?)`,
		parent.ID, child.ID); err != nil {
		t.Fatalf("写成员: %v", err)
	}
	return db, ctx, parent, child, grandchild
}

func TestJoinSubtreeGateWaitsForGrandchild(t *testing.T) {
	db, ctx, parent, child, grandchild := subtreeJoinFixture(t, "all_settled", "subtree")
	pushToPhase(t, db, parent.ID, TaskSucceeded)
	pushToPhase(t, db, child.ID, TaskSucceeded)

	if _, err := db.JoinOpen(ctx, parent.ID); !errors.Is(err, ErrJoinNotOpen) {
		t.Fatalf("孙未终态时屏障不该闭合, got %v", err)
	}
	if intents, err := db.OpenJoinIntents(ctx, 10); err != nil || len(intents) != 0 {
		t.Fatalf("孙未终态时巡检不该看到意图, got %d (err %v)", len(intents), err)
	}
	counts, err := db.JoinDescendantCounts(ctx, parent.ID)
	if err != nil {
		t.Fatalf("descendant counts: %v", err)
	}
	if counts.Total != 2 || counts.Succeeded != 1 {
		t.Fatalf("未终态孙的汇总不对: %+v", counts)
	}

	pushToPhase(t, db, grandchild.ID, TaskSucceeded)
	if open, err := db.JoinOpen(ctx, parent.ID); err != nil || !open {
		t.Fatalf("孙终态后屏障应闭合, got=%v err=%v", open, err)
	}
	intents, err := db.OpenJoinIntents(ctx, 10)
	if err != nil || len(intents) != 1 {
		t.Fatalf("孙终态后巡检应看到 1 条意图, got %d (err %v)", len(intents), err)
	}
	if intents[0].Scope != "subtree" {
		t.Fatalf("巡检意图 scope = %q, want subtree", intents[0].Scope)
	}
	counts, err = db.JoinDescendantCounts(ctx, parent.ID)
	if err != nil {
		t.Fatalf("descendant counts: %v", err)
	}
	if counts.Total != 2 || counts.Succeeded != 2 || counts.Failed != 0 {
		t.Fatalf("孙终态后的汇总不对: %+v", counts)
	}
}

func TestJoinSubtreeAllSucceededBlocksOnGrandchildFailure(t *testing.T) {
	db, ctx, parent, child, grandchild := subtreeJoinFixture(t, "all_succeeded", "subtree")
	pushToPhase(t, db, parent.ID, TaskSucceeded)
	pushToPhase(t, db, child.ID, TaskSucceeded)
	pushToPhase(t, db, grandchild.ID, TaskFailed)

	if _, err := db.JoinOpen(ctx, parent.ID); !errors.Is(err, ErrJoinNotOpen) {
		t.Fatalf("孙 failed 时 all_succeeded 不该闭合, got %v", err)
	}
	counts, err := db.JoinDescendantCounts(ctx, parent.ID)
	if err != nil {
		t.Fatalf("descendant counts: %v", err)
	}
	if counts.Total != 2 || counts.Succeeded != 1 || counts.Failed != 1 {
		t.Fatalf("all_succeeded 失败汇总不对: %+v", counts)
	}

	pushToPhase(t, db, grandchild.ID, TaskSucceeded)
	if open, err := db.JoinOpen(ctx, parent.ID); err != nil || !open {
		t.Fatalf("全部成功应闭合, got=%v err=%v", open, err)
	}
}

func TestJoinDirectScopeIgnoresGrandchild(t *testing.T) {
	db, ctx, parent, child, grandchild := subtreeJoinFixture(t, "all_settled", "direct")
	pushToPhase(t, db, parent.ID, TaskSucceeded)
	pushToPhase(t, db, child.ID, TaskSucceeded)

	if open, err := db.JoinOpen(ctx, parent.ID); err != nil || !open {
		t.Fatalf("direct scope 只该看直接成员, got=%v err=%v grandchild=%s", open, err, grandchild.ID)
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

func TestJoinMembersTruncatesTextAndArtifacts(t *testing.T) {
	db, _, parent, children := joinFixture(t, "all_settled", "collect")
	ctx := context.Background()
	longSummary := strings.Repeat("积", MaxJoinMemberSummaryRunes+10)
	longError := strings.Repeat("e", MaxJoinMemberErrorRunes+1000)
	longPath := strings.Repeat("p", MaxJoinMemberPathRunes+10)
	artifacts := `[`
	for i := 0; i < MaxJoinMemberArtifacts+3; i++ {
		if i > 0 {
			artifacts += ","
		}
		artifacts += `{"path":"` + longPath + `","sha256":"abc"}`
	}
	artifacts += `]`
	if _, err := db.ExecContext(ctx,
		`UPDATE tasks SET phase = ?, summary = ?, error = ?, artifacts = ? WHERE id = ?`,
		TaskFailed, longSummary, longError, artifacts, children[0].ID); err != nil {
		t.Fatalf("造成员终态: %v", err)
	}
	members, err := db.JoinMembers(ctx, parent.ID, 0)
	if err != nil {
		t.Fatalf("读成员: %v", err)
	}
	if len(members) != 1 {
		t.Fatalf("成员数 = %d", len(members))
	}
	if got := len([]rune(members[0].Summary)); got != MaxJoinMemberSummaryRunes {
		t.Fatalf("summary 截断后长度 = %d, want %d", got, MaxJoinMemberSummaryRunes)
	}
	if got := len([]rune(members[0].Error)); got != MaxJoinMemberErrorRunes {
		t.Fatalf("error 截断后长度 = %d, want %d", got, MaxJoinMemberErrorRunes)
	}
	if len(members[0].Artifacts) != MaxJoinMemberArtifacts {
		t.Fatalf("artifacts 条数 = %d, want %d", len(members[0].Artifacts), MaxJoinMemberArtifacts)
	}
	if got := len([]rune(members[0].Artifacts[0].Path)); got != MaxJoinMemberPathRunes {
		t.Fatalf("artifact path 截断后长度 = %d, want %d", got, MaxJoinMemberPathRunes)
	}
}

// TestCoarsenJoinMember Ladder 是载荷预算的降级阶梯：先丢产物，再丢错误，最后丢摘要。
func TestCoarsenJoinMember(t *testing.T) {
	member := JoinMember{
		TaskID: "tsk_a", Capability: "collect", Version: 1, Phase: TaskFailed,
		Summary: "摘要", Error: "错误",
		Artifacts: []protocol.TaskArtifact{{Path: "out/a.txt", SHA256: "abc"}},
	}
	cases := []struct {
		level                     int
		artifacts, error, summary bool
	}{
		{0, true, true, true},
		{1, false, true, true},
		{2, false, false, true},
		{3, false, false, false},
	}
	for _, tc := range cases {
		got := CoarsenJoinMember(member, tc.level)
		if (len(got.Artifacts) > 0) != tc.artifacts || (got.Error != "") != tc.error || (got.Summary != "") != tc.summary {
			t.Fatalf("level %d 降级不对: %+v", tc.level, got)
		}
		if got.TaskID != member.TaskID || got.Phase != member.Phase {
			t.Fatalf("level %d 丢了身份/相位: %+v", tc.level, got)
		}
	}
}
