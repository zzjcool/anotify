package route

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/zzjcool/anotify/internal/artifact"
	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/store"
)

type joinFixture struct {
	db        *store.DB
	namespace *store.Namespace
	parent    *store.Task
	node      *store.Node
	router    *Router
	auth      store.EmitAuth
}

func newJoinFixture(t *testing.T, policy string, collectorParams string) *joinFixture {
	t.Helper()
	db := testDB(t)
	ns := testNamespace(t, db)
	producer := testCapability(t, db, ns.ID, "producer", 1, capOpts{
		Next: []string{"collector"},
		Join: &artifact.Join{Policy: policy, To: "collector"},
	})
	if collectorParams == "" {
		collectorParams = `{"type":"object"}`
	}
	testCapability(t, db, ns.ID, "collector", 1, capOpts{Params: collectorParams})
	node, token := testNode(t, db)
	tokenHash := store.HashNodeToken(token)
	parent, leaseID, attemptToken := testRunningTask(t, db, ns.ID, "trace-join", producer, node, tokenHash)
	return &joinFixture{
		db: db, namespace: ns, parent: parent, node: node, router: New(db),
		auth: store.EmitAuth{
			TaskID: parent.ID, NodeID: node.ID, NodeTokenHash: tokenHash,
			Attempt: 1, LeaseID: leaseID, AttemptToken: attemptToken, Now: store.Now(),
		},
	}
}

func (f *joinFixture) emitChild(t *testing.T, data string) string {
	t.Helper()
	result, err := f.router.Emit(testCtx(), EmitInput{Auth: f.auth, To: "collector", Data: json.RawMessage(data)})
	if err != nil {
		t.Fatalf("emit: %v", err)
	}
	if result.Response.TaskID == nil {
		t.Fatalf("emit 未建任务: %+v", result.Response)
	}
	return *result.Response.TaskID
}

func (f *joinFixture) phase(t *testing.T, taskID, phase string) {
	t.Helper()
	if _, err := f.db.ExecContext(testCtx(), `UPDATE tasks SET phase = ? WHERE id = ?`, phase, taskID); err != nil {
		t.Fatalf("改相位 %s → %s: %v", taskID, phase, err)
	}
}

func (f *joinFixture) aggregate(t *testing.T) *store.Task {
	t.Helper()
	var joinTaskID string
	if err := f.db.QueryRowContext(testCtx(),
		`SELECT COALESCE(join_task_id, '') FROM task_joins WHERE parent_task_id = ?`, f.parent.ID).
		Scan(&joinTaskID); err != nil {
		t.Fatalf("读屏障行: %v", err)
	}
	if joinTaskID == "" {
		return nil
	}
	var params string
	if err := f.db.QueryRowContext(testCtx(),
		`SELECT params FROM tasks WHERE id = ?`, joinTaskID).Scan(&params); err != nil {
		t.Fatalf("读汇聚任务 %s: %v", joinTaskID, err)
	}
	return &store.Task{ID: joinTaskID, Params: json.RawMessage(params)}
}

func TestEmitRecordsJoinMembers(t *testing.T) {
	f := newJoinFixture(t, "all_settled", "")
	first := f.emitChild(t, `{}`)
	second := f.emitChild(t, `{}`)

	intent, err := f.db.JoinIntentFor(testCtx(), f.parent.ID)
	if err != nil {
		t.Fatalf("读意图: %v", err)
	}
	if intent.Policy != "all_settled" || intent.ToRef != "collector" {
		t.Fatalf("意图不一致: %+v", intent)
	}
	members, err := f.db.JoinMembers(testCtx(), f.parent.ID, 0)
	if err != nil {
		t.Fatalf("读成员: %v", err)
	}
	if len(members) != 2 || members[0].TaskID != first || members[1].TaskID != second {
		t.Fatalf("成员不一致: %+v", members)
	}
}

func TestDispatchJoinWaitsForParentTerminal(t *testing.T) {
	f := newJoinFixture(t, "all_settled", "")
	child := f.emitChild(t, `{}`)
	f.phase(t, child, store.TaskSucceeded)
	if err := f.router.DispatchJoin(testCtx(), f.parent.ID); err != nil {
		t.Fatalf("DispatchJoin: %v", err)
	}
	if agg := f.aggregate(t); agg != nil {
		t.Fatalf("父任务未终态就派发了汇聚任务 %s", agg.ID)
	}
}

func TestDispatchJoinAllSettled(t *testing.T) {
	f := newJoinFixture(t, "all_settled", `{"type":"object","properties":{"join":{"type":"object"}}}`)
	first := f.emitChild(t, `{}`)
	second := f.emitChild(t, `{}`)
	f.phase(t, first, store.TaskSucceeded)
	f.phase(t, second, store.TaskFailed)
	f.phase(t, f.parent.ID, store.TaskSucceeded)

	if err := f.router.DispatchJoin(testCtx(), f.parent.ID); err != nil {
		t.Fatalf("DispatchJoin: %v", err)
	}
	aggregate := f.aggregate(t)
	if aggregate == nil {
		t.Fatal("屏障闭合后应派发汇聚任务")
	}
	var params struct {
		Join struct {
			Group    string             `json:"group"`
			Policy   string             `json:"policy"`
			Count    int                `json:"count"`
			Complete bool               `json:"complete"`
			Members  []store.JoinMember `json:"members"`
		} `json:"join"`
	}
	if err := json.Unmarshal(aggregate.Params, &params); err != nil {
		t.Fatalf("解析聚合参数 %s: %v", aggregate.Params, err)
	}
	if params.Join.Group != f.parent.ID || params.Join.Policy != "all_settled" ||
		params.Join.Count != 2 || !params.Join.Complete || len(params.Join.Members) != 2 {
		t.Fatalf("聚合载荷不一致: %+v", params.Join)
	}
	if params.Join.Members[1].Phase != store.TaskFailed {
		t.Fatalf("成员相位不一致: %+v", params.Join.Members[1])
	}

	if err := f.router.DispatchJoin(testCtx(), f.parent.ID); err != nil {
		t.Fatalf("重复 DispatchJoin: %v", err)
	}
	if again := f.aggregate(t); again == nil || again.ID != aggregate.ID {
		t.Fatalf("重复结算换了汇聚任务: %+v", again)
	}
}

func TestDispatchJoinAllSucceededBlocksOnFailure(t *testing.T) {
	f := newJoinFixture(t, "all_succeeded", "")
	first := f.emitChild(t, `{}`)
	second := f.emitChild(t, `{}`)
	f.phase(t, first, store.TaskSucceeded)
	f.phase(t, second, store.TaskFailed)
	f.phase(t, f.parent.ID, store.TaskSucceeded)

	if err := f.router.DispatchJoin(testCtx(), f.parent.ID); err != nil {
		t.Fatalf("DispatchJoin: %v", err)
	}
	if agg := f.aggregate(t); agg != nil {
		t.Fatalf("有成员失败时不该派发, got %s", agg.ID)
	}
}

func TestDispatchJoinFirstSucceeded(t *testing.T) {
	f := newJoinFixture(t, "first_succeeded", "")
	first := f.emitChild(t, `{}`)
	f.emitChild(t, `{}`)
	f.phase(t, first, store.TaskSucceeded)

	if err := f.router.DispatchJoin(testCtx(), f.parent.ID); err != nil {
		t.Fatalf("DispatchJoin: %v", err)
	}
	if agg := f.aggregate(t); agg == nil {
		t.Fatal("first_succeeded 应在父任务仍在跑时派发")
	}
}

func TestDispatchJoinToleratesUndelaredJoinParam(t *testing.T) {
	f := newJoinFixture(t, "all_settled", `{"type":"object","additionalProperties":false}`)
	child := f.emitChild(t, `{}`)
	f.phase(t, child, store.TaskSucceeded)
	f.phase(t, f.parent.ID, store.TaskSucceeded)

	if err := f.router.DispatchJoin(testCtx(), f.parent.ID); err != nil {
		t.Fatalf("DispatchJoin: %v", err)
	}
	aggregate := f.aggregate(t)
	if aggregate == nil {
		t.Fatal("目标没声明 join 参数时仍应派发（不该被引擎自带的键剪掉）")
	}
	if string(aggregate.Params) != "{}" {
		t.Fatalf("目标没声明 join 时应只带默认参数, got %s", aggregate.Params)
	}
}

func TestDispatchJoinNoop(t *testing.T) {
	db := testDB(t)
	ns := testNamespace(t, db)
	c := testCapability(t, db, ns.ID, "plain", 1, capOpts{})
	node, token := testNode(t, db)
	parent, _, _ := testRunningTask(t, db, ns.ID, "trace-plain", c, node, store.HashNodeToken(token))
	if err := New(db).DispatchJoin(testCtx(), parent.ID); err != nil {
		t.Fatalf("没有声明时应 no-op: %v", err)
	}
	if err := New(db).DispatchJoin(context.Background(), ""); err != nil {
		t.Fatalf("空 id 应 no-op: %v", err)
	}
}

func TestOnTaskTerminalSettlesMemberJoins(t *testing.T) {
	f := newJoinFixture(t, "all_settled", "")
	child := f.emitChild(t, `{}`)
	f.phase(t, child, store.TaskSucceeded)
	f.phase(t, f.parent.ID, store.TaskSucceeded)

	member, err := f.db.GetTaskByID(testCtx(), child)
	if err != nil {
		t.Fatalf("读成员: %v", err)
	}
	if err := f.router.OnTaskTerminal(testCtx(), member); err != nil {
		t.Fatalf("OnTaskTerminal: %v", err)
	}
	if agg := f.aggregate(t); agg == nil {
		t.Fatal("成员终态应推进屏障")
	}
}

func TestJoinPoliciesClosedSet(t *testing.T) {
	for _, policy := range []string{"all_settled", "all_succeeded", "first_succeeded"} {
		if !protocol.IsJoinPolicy(policy) {
			t.Fatalf("%q 应是合法策略", policy)
		}
	}
	if protocol.IsJoinPolicy("first_any") || protocol.IsJoinPolicy("") {
		t.Fatal("未知策略不该被判成合法")
	}
}
