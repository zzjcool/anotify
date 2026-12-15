package route

import (
	"context"
	"encoding/json"
	"strings"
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
	return newJoinFixtureTo(t, policy, "collector", collectorParams)
}

func newJoinFixtureTo(t *testing.T, policy, to string, collectorParams string) *joinFixture {
	t.Helper()
	return newJoinFixtureFull(t, policy, to, "", collectorParams)
}

func newJoinFixtureFull(t *testing.T, policy, to, scope, collectorParams string) *joinFixture {
	t.Helper()
	db := testDB(t)
	ns := testNamespace(t, db)
	next := []string{"collector"}
	if to != "collector" {
		next = append(next, to)
	}
	producer := testCapability(t, db, ns.ID, "producer", 1, capOpts{
		Next: next,
		Join: &artifact.Join{Policy: policy, To: to, Scope: scope},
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
	if intent.Policy != "all_settled" || intent.ToRef != "collector" || intent.Scope != "direct" {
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

func TestEmitRecordsSubtreeScope(t *testing.T) {
	f := newJoinFixtureFull(t, "all_settled", "collector", "subtree", "")
	f.emitChild(t, `{}`)
	intent, err := f.db.JoinIntentFor(testCtx(), f.parent.ID)
	if err != nil {
		t.Fatalf("读意图: %v", err)
	}
	if intent.Scope != "subtree" {
		t.Fatalf("PlanFromEmit 未把 scope 带进扇入意图: %+v", intent)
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
			Group       string             `json:"group"`
			Policy      string             `json:"policy"`
			Count       int                `json:"count"`
			Complete    bool               `json:"complete"`
			Descendants *JoinDescendants   `json:"descendants"`
			Members     []store.JoinMember `json:"members"`
		} `json:"join"`
	}
	if err := json.Unmarshal(aggregate.Params, &params); err != nil {
		t.Fatalf("解析聚合参数 %s: %v", aggregate.Params, err)
	}
	if params.Join.Group != f.parent.ID || params.Join.Policy != "all_settled" ||
		params.Join.Count != 2 || !params.Join.Complete || len(params.Join.Members) != 2 {
		t.Fatalf("聚合载荷不一致: %+v", params.Join)
	}
	if params.Join.Descendants != nil {
		t.Fatalf("direct scope 不该带 descendants: %+v", params.Join.Descendants)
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

func TestOnTaskTerminalSettlesDeepSubtreeJoin(t *testing.T) {
	f := newJoinFixtureFull(t, "all_settled", "collector", "subtree", `{"type":"object","properties":{"join":{"type":"object"}}}`)
	childID := f.emitChild(t, `{}`)
	childTask, err := f.db.GetTaskByID(testCtx(), childID)
	if err != nil {
		t.Fatalf("读子任务: %v", err)
	}
	collector, err := f.db.GetCapability(testCtx(), f.namespace.ID, "collector", 1)
	if err != nil {
		t.Fatalf("读 collector: %v", err)
	}
	mkGrandchild := func() *store.Task {
		t.Helper()
		g := &store.Task{
			NamespaceID: f.namespace.ID, TraceID: f.parent.TraceID,
			CapabilityID: collector.ID, Capability: collector.Name,
			Version: collector.Version, Digest: collector.Digest,
			ParentTaskID: &childID, Params: json.RawMessage(`{}`),
		}
		if err := f.db.CreateTasks(testCtx(), []*store.Task{g}); err != nil {
			t.Fatalf("建孙任务: %v", err)
		}
		return g
	}
	failed := mkGrandchild()
	cancelled := mkGrandchild()
	f.phase(t, childID, store.TaskSucceeded)
	f.phase(t, f.parent.ID, store.TaskSucceeded)

	if err := f.router.OnTaskTerminal(testCtx(), childTask); err != nil {
		t.Fatalf("OnTaskTerminal(child): %v", err)
	}
	if agg := f.aggregate(t); agg != nil {
		t.Fatalf("孙未终态前不该结算: %s", agg.ID)
	}
	f.phase(t, failed.ID, store.TaskFailed)
	f.phase(t, cancelled.ID, store.TaskCancelled)
	failedTask, err := f.db.GetTaskByID(testCtx(), failed.ID)
	if err != nil {
		t.Fatalf("读孙任务: %v", err)
	}
	if err := f.router.OnTaskTerminal(testCtx(), failedTask); err != nil {
		t.Fatalf("OnTaskTerminal(grandchild): %v", err)
	}
	agg := f.aggregate(t)
	if agg == nil {
		t.Fatal("深层后代的终态应触发祖先屏障结算")
	}
	var params struct {
		Join JoinPayload `json:"join"`
	}
	if err := json.Unmarshal(agg.Params, &params); err != nil {
		t.Fatalf("解析聚合参数 %s: %v", agg.Params, err)
	}
	if len(params.Join.Members) != 1 || params.Join.Members[0].TaskID != childID || params.Join.Count != 1 {
		t.Fatalf("members 仍应是直接子任务: %+v", params.Join)
	}
	want := JoinDescendants{Total: 3, Succeeded: 1, Failed: 1, Cancelled: 1}
	if params.Join.Descendants == nil || *params.Join.Descendants != want {
		t.Fatalf("descendants = %+v, want %+v", params.Join.Descendants, want)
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

// TestDispatchJoinPayloadFitsParamsLimit 载荷必须永远装得进单条任务的 params 上限。
//
// 触发门槛很低（#812 review r1 阻断 1 的 64 成员实测）：每个成员 512 rune summary +
// 4000 字节 error + 一串产物，裁剪后仍要派得出去，并且标出 truncated。
func TestDispatchJoinPayloadFitsParamsLimit(t *testing.T) {
	f := newJoinFixture(t, "all_settled", `{"type":"object","properties":{"join":{"type":"object"}}}`)
	ids := make([]string, 0, store.MaxJoinMembers)
	for i := 0; i < store.MaxJoinMembers; i++ {
		ids = append(ids, f.emitChild(t, `{}`))
	}
	summary := strings.Repeat("积", 512)
	detail := strings.Repeat("e", 4000)
	artifactList := `[`
	for i := 0; i < 8; i++ {
		if i > 0 {
			artifactList += ","
		}
		artifactList += `{"path":"out/` + strings.Repeat("d", 200) + `.txt","sha256":"` + strings.Repeat("a", 64) + `"}`
	}
	artifactList += `]`
	for _, id := range ids {
		if _, err := f.db.ExecContext(testCtx(),
			`UPDATE tasks SET phase = ?, summary = ?, error = ?, artifacts = ? WHERE id = ?`,
			store.TaskFailed, summary, detail, artifactList, id); err != nil {
			t.Fatalf("造成员事实: %v", err)
		}
	}
	f.phase(t, f.parent.ID, store.TaskSucceeded)

	if err := f.router.DispatchJoin(testCtx(), f.parent.ID); err != nil {
		t.Fatalf("DispatchJoin 不该因载荷超限失败: %v", err)
	}
	aggregate := f.aggregate(t)
	if aggregate == nil {
		t.Fatal("裁剪后屏障应派发汇聚任务")
	}
	if len(aggregate.Params) > store.MaxTaskParamsBytes {
		t.Fatalf("聚合参数 %d 字节超过上限 %d", len(aggregate.Params), store.MaxTaskParamsBytes)
	}
	var params struct {
		Join JoinPayload `json:"join"`
	}
	if err := json.Unmarshal(aggregate.Params, &params); err != nil {
		t.Fatalf("解析聚合参数: %v", err)
	}
	if params.Join.Count != store.MaxJoinMembers || !params.Join.Complete {
		t.Fatalf("成员总数丢了: count=%d complete=%v", params.Join.Count, params.Join.Complete)
	}
	if len(params.Join.Members) != store.MaxJoinMembers {
		t.Fatalf("成员条数 = %d, want %d", len(params.Join.Members), store.MaxJoinMembers)
	}
	if !params.Join.Truncated {
		t.Fatal("载荷裁掉了细节却没有标 truncated")
	}
	if params.Join.Members[0].Summary != "" || params.Join.Members[0].Error != "" ||
		len(params.Join.Members[0].Artifacts) != 0 {
		t.Fatalf("降级后不该还带这些细节: %+v", params.Join.Members[0])
	}
}

// TestDispatchJoinPayloadTooLargeIsTerminal 目标自己的默认参数把参数撞过上限时，
// 屏障必须结算成终态事实（观察行），而不是每 2s 重试同一行。
// 成员发出去之后才让 collector 长出「默认参数就超上限」的 v2：屏障解析到 latest，
// 装不下的只可能是聚合派发（emit 在 v2 之前已完成）。
func TestDispatchJoinPayloadTooLargeIsTerminal(t *testing.T) {
	f := newJoinFixture(t, "all_settled", "")
	child := f.emitChild(t, `{}`)
	f.phase(t, child, store.TaskSucceeded)
	f.phase(t, f.parent.ID, store.TaskSucceeded)
	huge := `{"type":"object","properties":{"huge":{"type":"string","default":"` +
		strings.Repeat("x", store.MaxTaskParamsBytes) + `"}}}`
	testCapability(t, f.db, f.namespace.ID, "collector", 2, capOpts{Params: huge})

	if err := f.router.DispatchJoin(testCtx(), f.parent.ID); err != nil {
		t.Fatalf("装不下应是终态事实而不是返回错误: %v", err)
	}
	if aggregate := f.aggregate(t); aggregate != nil {
		t.Fatalf("装不下不该建汇聚任务: %s", aggregate.ID)
	}
	settled, err := f.router.DispatchJoins(testCtx())
	if err != nil {
		t.Fatalf("DispatchJoins: %v", err)
	}
	if settled != 0 {
		t.Fatalf("已结算的屏障不该再被巡检捡起: %d", settled)
	}
	var detail string
	if err := f.db.QueryRowContext(testCtx(),
		`SELECT COALESCE(json_extract(payload, '$.error'), '') FROM events WHERE trace_id = ? AND type = ?`,
		f.parent.TraceID, protocol.ReasonRouterFailed).Scan(&detail); err != nil {
		t.Fatalf("应留下 router_failed 观察行: %v", err)
	}
	if !strings.Contains(detail, "params too large") {
		t.Fatalf("观察行没说明原因: %q", detail)
	}
}

func TestDispatchJoinUnresolvedTargetRecordsFailure(t *testing.T) {
	f := newJoinFixtureTo(t, "all_settled", "ghost", "")
	child := f.emitChild(t, `{}`)
	f.phase(t, child, store.TaskSucceeded)
	f.phase(t, f.parent.ID, store.TaskSucceeded)

	if err := f.router.DispatchJoin(testCtx(), f.parent.ID); err != nil {
		t.Fatalf("DispatchJoin: %v", err)
	}
	if aggregate := f.aggregate(t); aggregate != nil {
		t.Fatalf("目标解析不到不该建汇聚任务: %s", aggregate.ID)
	}
	var failed []*store.Task
	for _, task := range traceTasks(t, f.db, f.namespace.ID, f.parent.TraceID) {
		if task.Phase == store.TaskFailed && task.Capability == "ghost" {
			failed = append(failed, task)
		}
	}
	if len(failed) != 1 {
		t.Fatalf("解析不到的扇入目标必须落 1 条失败事实，得到 %d 条", len(failed))
	}
	if failed[0].Error != protocol.ReasonDownstreamMissing {
		t.Fatalf("失败原因 = %q，want %q", failed[0].Error, protocol.ReasonDownstreamMissing)
	}
}
