package route

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/artifact"
	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/store"
)

type failureFixture struct {
	db     *store.DB
	ns     *store.Namespace
	impl   *store.CapabilityVersion
	record *store.CapabilityVersion
}

func newFailureFixture(t *testing.T, fallback *artifact.Fallback) *failureFixture {
	t.Helper()
	return newFailureFixtureWithRecord(t, fallback, `{"type":"object","required":["repo","issue"],
			"properties":{"repo":{"type":"string"},"issue":{"type":"integer"},
			"outcome":{"type":"string"},"findings":{"type":"string"},
			"failure_reason":{"type":"string"}}}`)
}

func newFailureFixtureWithRecord(t *testing.T, fallback *artifact.Fallback, recordParams string) *failureFixture {
	t.Helper()
	db := testDB(t)
	ns := testNamespace(t, db)
	record := testCapability(t, db, ns.ID, "issue-record", 1, capOpts{Params: recordParams})
	impl := testCapability(t, db, ns.ID, "issue-implement", 1, capOpts{
		Params: `{"type":"object","required":["repo","issue"],
			"properties":{"repo":{"type":"string"},"issue":{"type":"integer"}}}`,
		Next:     []string{"issue-record"},
		Fallback: fallback,
	})
	return &failureFixture{db: db, ns: ns, impl: impl, record: record}
}

func (f *failureFixture) seedFailed(t *testing.T, reason string) *store.Task {
	return f.seedFailedTask(t, reason, nil)
}

func (f *failureFixture) seedFailedTask(t *testing.T, reason string, tweak func(*store.Task)) *store.Task {
	t.Helper()
	task := &store.Task{
		ID:           store.NewTaskID(),
		NamespaceID:  f.ns.ID,
		TraceID:      store.NewEventID(),
		CapabilityID: f.impl.ID,
		Capability:   f.impl.Name,
		Version:      f.impl.Version,
		Digest:       f.impl.Digest,
		Params:       json.RawMessage(`{"repo":"zzjcool/anotify","issue":700}`),
		Phase:        store.TaskPending,
	}
	if tweak != nil {
		tweak(task)
	}
	if err := f.db.CreateTasks(testCtx(), []*store.Task{task}); err != nil {
		t.Fatalf("建任务行: %v", err)
	}
	raw, err := json.Marshal(store.TaskResult{Phase: store.TaskFailed, Reason: reason, Error: "超时"})
	if err != nil {
		t.Fatalf("编码结果: %v", err)
	}
	if _, err := f.db.Exec(`UPDATE tasks SET phase = ?, error = ?, result_json = ? WHERE id = ?`,
		store.TaskFailed, "超时", string(raw), task.ID); err != nil {
		t.Fatalf("置终态: %v", err)
	}
	return mustTask(t, f.db, task.ID)
}

func TestDispatchFailureRecordsFactAndRunsDeclaredFallback(t *testing.T) {
	f := newFailureFixture(t, &artifact.Fallback{
		To:     "issue-record",
		Params: map[string]any{"outcome": "timeout", "findings": "因超时终止"},
	})
	task := f.seedFailed(t, protocol.ReasonTimeout)

	if err := New(f.db).DispatchFailure(testCtx(), task); err != nil {
		t.Fatalf("失败兜底: %v", err)
	}

	events := traceEventTypes(t, f.db, f.ns.ID, task.TraceID)
	if events[protocol.ReasonTaskFailed] != 1 {
		t.Fatalf("必须留一条 %s：%v", protocol.ReasonTaskFailed, events)
	}
	var payload struct {
		TaskID        string   `json:"taskId"`
		FailureReason string   `json:"failureReason"`
		Reason        string   `json:"reason"`
		FallbackTasks []string `json:"fallbackTasks"`
	}
	row := f.db.QueryRow(`SELECT payload FROM events WHERE namespace_id = ? AND trace_id = ? AND type = ?`,
		f.ns.ID, task.TraceID, protocol.ReasonTaskFailed)
	var raw string
	if err := row.Scan(&raw); err != nil {
		t.Fatalf("读观察行: %v", err)
	}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatalf("观察行不是 JSON 对象: %v", err)
	}
	if payload.TaskID != task.ID || payload.FailureReason != protocol.ReasonTimeout {
		t.Fatalf("观察行要带 taskId 与 failureReason（= 任务失败码），实际 %+v", payload)
	}
	if payload.Reason != "" {
		t.Fatalf("payload.reason 属于剪枝原因码，失败事实行不得占用：%q", payload.Reason)
	}

	tasks := traceTasks(t, f.db, f.ns.ID, task.TraceID)
	if len(tasks) != 2 {
		t.Fatalf("兜底必须建一条下游任务，trace 任务数 %d", len(tasks))
	}
	var child *store.Task
	for _, it := range tasks {
		if it.ID != task.ID {
			child = it
		}
	}
	if child == nil || child.Capability != "issue-record" || child.ParentTaskID == nil || *child.ParentTaskID != task.ID {
		t.Fatalf("兜底下游形状不对：%+v", child)
	}
	if len(payload.FallbackTasks) != 1 || payload.FallbackTasks[0] != child.ID {
		t.Fatalf("失败事实要记下这次派发建出的兜底任务（配额分层的判据），实际 %v，兜底任务 %s", payload.FallbackTasks, child.ID)
	}
	var params map[string]any
	if err := json.Unmarshal(child.Params, &params); err != nil {
		t.Fatalf("兜底参数不是对象: %v", err)
	}
	if params["repo"] != "zzjcool/anotify" || params["issue"] != float64(700) {
		t.Fatalf("兜底要继承父任务上下文参数，实际 %v", params)
	}
	if params["outcome"] != "timeout" || params["findings"] != "因超时终止" {
		t.Fatalf("兜底要带上声明的字面参数，实际 %v", params)
	}
	if params[FallbackReasonParam] != protocol.ReasonTimeout {
		t.Fatalf("兜底要带上平台判定的失败码，实际 %v", params)
	}
}

func TestFallbackParamsTakePlatformReasonOverDeclaration(t *testing.T) {
	f := newFailureFixture(t, &artifact.Fallback{
		To:     "issue-record",
		Params: map[string]any{"outcome": "interrupted", FallbackReasonParam: protocol.ReasonTimeout},
	})
	task := f.seedFailed(t, protocol.ReasonMaxAttemptsExceeded)
	if err := New(f.db).DispatchFailure(testCtx(), task); err != nil {
		t.Fatalf("失败兜底: %v", err)
	}
	var child *store.Task
	for _, it := range traceTasks(t, f.db, f.ns.ID, task.TraceID) {
		if it.ID != task.ID {
			child = it
		}
	}
	if child == nil {
		t.Fatal("兜底必须建一条下游任务")
	}
	var params map[string]any
	if err := json.Unmarshal(child.Params, &params); err != nil {
		t.Fatalf("兜底参数不是对象: %v", err)
	}
	if params[FallbackReasonParam] != protocol.ReasonMaxAttemptsExceeded {
		t.Fatalf("平台判定的失败码必须盖过声明里的静态值，实际 %v", params)
	}
	if params["outcome"] != "interrupted" {
		t.Fatalf("声明里的其它字面值照旧生效，实际 %v", params)
	}
}

// additionalProperties:false 的目标没声明平台键时，平台码不能把整条兜底剪掉（#771 review r1）。
func TestFallbackSurvivesStrictTargetWithoutReasonParam(t *testing.T) {
	const strict = `{"type":"object","additionalProperties":false,"required":["repo","issue"],
		"properties":{"repo":{"type":"string"},"issue":{"type":"integer"},
		"outcome":{"type":"string"},"findings":{"type":"string"}}}`
	f := newFailureFixtureWithRecord(t, &artifact.Fallback{
		To: "issue-record", Params: map[string]any{"outcome": "interrupted"},
	}, strict)
	if _, prune := PrepareParams(json.RawMessage(strict), map[string]any{
		"repo": "zzjcool/anotify", "issue": 700, "outcome": "interrupted",
		FallbackReasonParam: protocol.ReasonMaxAttemptsExceeded,
	}); prune == nil || prune.Reason != protocol.ReasonParamType {
		t.Fatalf("前提不成立：strict schema 应当把未声明的 failure_reason 判成 param_type，实际 %+v", prune)
	}
	task := f.seedFailed(t, protocol.ReasonMaxAttemptsExceeded)
	if err := New(f.db).DispatchFailure(testCtx(), task); err != nil {
		t.Fatalf("失败兜底: %v", err)
	}
	tasks := traceTasks(t, f.db, f.ns.ID, task.TraceID)
	if len(tasks) != 2 {
		t.Fatalf("目标不认平台键时兜底仍要跑（否则 record 不跑，issue 上什么都没有），trace 任务数 %d", len(tasks))
	}
	if events := traceEventTypes(t, f.db, f.ns.ID, task.TraceID); events[protocol.ReasonParamType] != 0 {
		t.Fatalf("不应留下 param_type 剪枝观测：%v", events)
	}
	for _, it := range tasks {
		if it.ID == task.ID {
			continue
		}
		var params map[string]any
		if err := json.Unmarshal(it.Params, &params); err != nil {
			t.Fatalf("兜底参数不是对象: %v", err)
		}
		if _, ok := params[FallbackReasonParam]; ok {
			t.Fatalf("目标没声明这个键，平台码不该出现在兜底参数里：%v", params)
		}
		if params["outcome"] != "interrupted" {
			t.Fatalf("声明里的字面值照旧生效，实际 %v", params)
		}
	}
}

func TestFallbackSurvivesTargetWithWrongReasonType(t *testing.T) {
	f := newFailureFixtureWithRecord(t, &artifact.Fallback{
		To: "issue-record", Params: map[string]any{"outcome": "interrupted"},
	}, `{"type":"object","required":["repo","issue"],"properties":{"repo":{"type":"string"},
		"issue":{"type":"integer"},"outcome":{"type":"string"},
		"failure_reason":{"type":"integer"}}}`)
	task := f.seedFailed(t, protocol.ReasonScriptFailed)
	if err := New(f.db).DispatchFailure(testCtx(), task); err != nil {
		t.Fatalf("失败兜底: %v", err)
	}
	if got := len(traceTasks(t, f.db, f.ns.ID, task.TraceID)); got != 2 {
		t.Fatalf("类型不相容的目标也要跑兜底，trace 任务数 %d", got)
	}
}

func TestDispatchFailureWithoutDeclarationOnlyRecordsFact(t *testing.T) {
	f := newFailureFixture(t, nil)
	task := f.seedFailed(t, protocol.ReasonTimeout)

	if err := New(f.db).DispatchFailure(testCtx(), task); err != nil {
		t.Fatalf("失败兜底: %v", err)
	}
	if got := len(traceTasks(t, f.db, f.ns.ID, task.TraceID)); got != 1 {
		t.Fatalf("没声明兜底就不该建任务，trace 任务数 %d", got)
	}
	if events := traceEventTypes(t, f.db, f.ns.ID, task.TraceID); events[protocol.ReasonTaskFailed] != 1 {
		t.Fatalf("没声明兜底也必须留终态事实：%v", events)
	}
}

func TestDispatchFailureFallbackHonorsReasonScope(t *testing.T) {
	f := newFailureFixture(t, &artifact.Fallback{
		To:      "issue-record",
		Reasons: []string{protocol.ReasonTimeout},
		Params:  map[string]any{"outcome": "timeout"},
	})
	task := f.seedFailed(t, protocol.ReasonScriptFailed)
	if err := New(f.db).DispatchFailure(testCtx(), task); err != nil {
		t.Fatalf("失败兜底: %v", err)
	}
	if got := len(traceTasks(t, f.db, f.ns.ID, task.TraceID)); got != 1 {
		t.Fatalf("script_failed 不在 reasons 作用域里，不该派兜底；trace 任务数 %d", got)
	}
	if events := traceEventTypes(t, f.db, f.ns.ID, task.TraceID); events[protocol.ReasonTaskFailed] != 1 {
		t.Fatalf("不在作用域也必须留终态事实：%v", events)
	}
}

func TestDispatchFailureRecordsAbandonedTask(t *testing.T) {
	f := newFailureFixture(t, &artifact.Fallback{
		To:      "issue-record",
		Reasons: []string{protocol.ReasonMaxAttemptsExceeded},
		Params:  map[string]any{"outcome": "timeout"},
	})
	task := f.seedFailed(t, protocol.ReasonTimeout)
	if _, err := f.db.Exec(`UPDATE tasks SET phase = ?, error = ?, result_json = '{}' WHERE id = ?`,
		store.TaskAbandoned, protocol.ReasonMaxAttemptsExceeded, task.ID); err != nil {
		t.Fatalf("置 abandoned: %v", err)
	}
	task = mustTask(t, f.db, task.ID)
	if err := New(f.db).DispatchFailure(testCtx(), task); err != nil {
		t.Fatalf("abandoned 兜底: %v", err)
	}
	var payload struct {
		FailureReason string `json:"failureReason"`
	}
	row := f.db.QueryRow(`SELECT payload FROM events WHERE namespace_id = ? AND trace_id = ? AND type = ?`,
		f.ns.ID, task.TraceID, protocol.ReasonTaskFailed)
	var raw string
	if err := row.Scan(&raw); err != nil {
		t.Fatalf("中枢推进的 abandoned 也必须有终态事实：%v", err)
	}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatalf("观察行不是 JSON: %v", err)
	}
	if payload.FailureReason != protocol.ReasonMaxAttemptsExceeded {
		t.Fatalf("失败码应来自 tasks.error，实际 %q", payload.FailureReason)
	}
	if got := len(traceTasks(t, f.db, f.ns.ID, task.TraceID)); got != 2 {
		t.Fatalf("声明了 max_attempts_exceeded 的兜底应当派发，trace 任务数 %d", got)
	}
}

func TestFailureFallbackOutsideNextIsRefusedAtWriteTime(t *testing.T) {
	f := newFailureFixture(t, nil)
	testCapability(t, f.db, f.ns.ID, "issue-record-2", 1, capOpts{})
	spec := artifact.Spec{
		Params: json.RawMessage(`{"type":"object"}`),
		Next:   []string{"issue-record-2"},
		Lifecycle: artifact.Lifecycle{OnFailure: &artifact.Fallback{
			To: "issue-unrelated", Params: map[string]any{"outcome": "timeout"},
		}},
		Run: artifact.Run{Entrypoint: "run.sh", Files: map[string]string{"run.sh": "#!/bin/sh\nexit 0\n"}},
	}
	bad := &store.CapabilityVersion{NamespaceID: f.ns.ID, Name: "issue-impl-bad", Version: 1, Spec: spec}
	if err := f.db.CreateCapability(testCtx(), bad); err == nil {
		t.Fatal("兜底指向 next 之外必须被写入期拒")
	}
	spec.Lifecycle.OnFailure = &artifact.Fallback{To: "issue-record-2"}
	ok := &store.CapabilityVersion{NamespaceID: f.ns.ID, Name: "issue-impl-ok", Version: 1, Spec: spec}
	if err := f.db.CreateCapability(testCtx(), ok); err != nil {
		t.Fatalf("next 里的兜底应当被接受: %v", err)
	}
}

func TestDispatchFailureRouterTaskKeepsRouterFailed(t *testing.T) {
	f := newRouterFixture(t)
	task, _ := f.seedRouterTask(t, map[string]any{"issue": map[string]any{"title": "x"}})
	finish(t, f.db, task.ID, store.TaskFailed)

	if err := New(f.db).DispatchFailure(testCtx(), mustTask(t, f.db, task.ID)); err != nil {
		t.Fatalf("失败兜底: %v", err)
	}
	events := traceEventTypes(t, f.db, f.ns.ID, task.TraceID)
	if events[protocol.ReasonRouterFailed] != 1 || events[protocol.ReasonTaskFailed] != 0 {
		t.Fatalf("router 任务失败仍记 router_failed：%v", events)
	}
}

// TestDispatchFailureRetryAfterPlanFailureCreatesFallback 钉住 #802 的兜底补跑：第一次兜底
// 计划没解析出来时只落事实、不置位；巡检重试必须真的建出子任务，而不是把标记盖上就完事。
func TestDispatchFailureRetryAfterPlanFailureCreatesFallback(t *testing.T) {
	f := newFailureFixture(t, &artifact.Fallback{
		To: "issue-record", Params: map[string]any{"outcome": "timeout"},
	})
	task := f.seedFailed(t, protocol.ReasonTimeout)
	router := New(f.db)
	fact, err := router.failureFact(testCtx(), mustTask(t, f.db, task.ID), true)
	if err != nil {
		t.Fatalf("组失败事实: %v", err)
	}
	fact.MarkDispatched = false
	fact.Dispatch = store.OutcomeDispatchInputs{}
	if _, err := f.db.RecordFailureFact(testCtx(), fact); err != nil {
		t.Fatalf("第一次落事实（计划没解析出来）: %v", err)
	}
	if got := len(traceTasks(t, f.db, f.ns.ID, task.TraceID)); got != 1 {
		t.Fatalf("第一次不该建子任务：trace 任务数 %d", got)
	}

	if err := router.DispatchFailure(testCtx(), mustTask(t, f.db, task.ID)); err != nil {
		t.Fatalf("巡检重试: %v", err)
	}
	if got := len(traceTasks(t, f.db, f.ns.ID, task.TraceID)); got != 2 {
		t.Fatalf("重试没建出兜底子任务：trace 任务数 %d，want 2", got)
	}
	if n := traceEventTypes(t, f.db, f.ns.ID, task.TraceID)[protocol.ReasonTaskFailed]; n != 1 {
		t.Fatalf("重试多写了失败事实：task_failed = %d，want 1", n)
	}
}

// TestDispatchTerminalSkipsRecordedFailureRow 钉住 #802 的重复失败事实：未解析派发建出来的
// 失败行本身就是失败事实，再对它跑一遍唯一入口不该多出一条 task_failed。
func TestDispatchTerminalSkipsRecordedFailureRow(t *testing.T) {
	f := newRouterFixture(t)
	parent := testPendingTask(t, f.db, f.ns.ID, "trace-missing-downstream", f.closeC)
	finish(t, f.db, parent.ID, store.TaskSucceeded)
	if err := f.db.CreateOutcomeDispatch(testCtx(), store.OutcomeDispatchInputs{
		NamespaceID: f.ns.ID, TraceID: parent.TraceID, ParentTaskID: parent.ID, Now: store.Now(),
		Failures: []store.DispatchFailureInputs{{Capability: "gone", Version: 1}},
	}); err != nil {
		t.Fatalf("派发失败行: %v", err)
	}
	var failed *store.Task
	for _, task := range traceTasks(t, f.db, f.ns.ID, parent.TraceID) {
		if task.Phase == store.TaskFailed {
			failed = task
		}
	}
	if failed == nil {
		t.Fatal("没找到派发失败行")
	}
	if err := New(f.db).DispatchTerminal(testCtx(), failed); err != nil {
		t.Fatalf("唯一入口对已落事实的失败行应是 no-op: %v", err)
	}
	events := traceEventTypes(t, f.db, f.ns.ID, parent.TraceID)
	if events[protocol.ReasonTaskFailed] != 0 {
		t.Fatalf("同一条失败行出现第二份失败事实：%v", events)
	}
	if events[protocol.ReasonDownstreamMissing] != 1 {
		t.Fatalf("原有失败事实被改动：%v", events)
	}
}

func TestDispatchFailureIgnoresNonFailedTask(t *testing.T) {
	f := newFailureFixture(t, &artifact.Fallback{To: "issue-record"})
	task := f.seedFailed(t, protocol.ReasonTimeout)
	finish(t, f.db, task.ID, store.TaskSucceeded)

	if err := New(f.db).DispatchFailure(testCtx(), mustTask(t, f.db, task.ID)); err != nil {
		t.Fatalf("非失败终态不该报错: %v", err)
	}
	if got := len(traceTasks(t, f.db, f.ns.ID, task.TraceID)); got != 1 {
		t.Fatalf("非失败终态不该派发兜底，trace 任务数 %d", got)
	}
}

func TestTaskFailureReasonReadsResultBytes(t *testing.T) {
	f := newFailureFixture(t, nil)
	task := f.seedFailed(t, protocol.ReasonNoProgress)
	if got := TaskFailureReason(task); got != protocol.ReasonNoProgress {
		t.Fatalf("原因码必须取自 result 原字节，实际 %q", got)
	}
	if got := TaskFailureReason(&store.Task{}); got != "" {
		t.Fatalf("没有结果时应当是空串，实际 %q", got)
	}
}

func TestDispatchFailureIsIdempotentPerTask(t *testing.T) {
	f := newFailureFixture(t, &artifact.Fallback{
		To: "issue-record", Params: map[string]any{"outcome": "timeout"},
	})
	task := f.seedFailed(t, protocol.ReasonTimeout)
	for i := 0; i < 3; i++ {
		if err := New(f.db).DispatchFailure(testCtx(), mustTask(t, f.db, task.ID)); err != nil {
			t.Fatalf("第 %d 次失败兜底: %v", i+1, err)
		}
	}
	if events := traceEventTypes(t, f.db, f.ns.ID, task.TraceID); events[protocol.ReasonTaskFailed] != 1 {
		t.Fatalf("重复兜底不得落第二条终态事实：%v", events)
	}
	if got := len(traceTasks(t, f.db, f.ns.ID, task.TraceID)); got != 2 {
		t.Fatalf("重复兜底不得派第二个兜底任务：trace 任务数 %d", got)
	}
}

func TestDispatchFailureIsIdempotentForRouterTask(t *testing.T) {
	f := newRouterFixture(t)
	task, _ := f.seedRouterTask(t, map[string]any{"issue": map[string]any{"title": "x"}})
	finish(t, f.db, task.ID, store.TaskFailed)
	for i := 0; i < 2; i++ {
		if err := New(f.db).DispatchFailure(testCtx(), mustTask(t, f.db, task.ID)); err != nil {
			t.Fatalf("第 %d 次失败兜底: %v", i+1, err)
		}
	}
	if events := traceEventTypes(t, f.db, f.ns.ID, task.TraceID); events[protocol.ReasonRouterFailed] != 1 {
		t.Fatalf("router 任务的失败事实也必须只落一条：%v", events)
	}
}

// TestDispatchFailureRecordsCancelledTaskAndRunsFallback：取消是链的终点，也要落终态事实；
// 人话取消原因按意图归成 cancelled_by_user，声明了该码的兜底必须被派出来。
func TestDispatchFailureRecordsCancelledTaskAndRunsFallback(t *testing.T) {
	f := newFailureFixture(t, &artifact.Fallback{
		To:      "issue-record",
		Reasons: []string{protocol.ReasonCancelledByUser},
		Params:  map[string]any{"outcome": "cancelled", "findings": "被取消"},
	})
	task := f.seedFailed(t, protocol.ReasonTimeout)
	if _, err := f.db.Exec(`UPDATE tasks SET phase = ?, error = ?,
		cancel_reason = ?, stop_intent = ? WHERE id = ?`,
		store.TaskCancelled, "e2e 运行中取消", "e2e 运行中取消", store.StopIntentCancel, task.ID); err != nil {
		t.Fatalf("置 cancelled: %v", err)
	}
	task = mustTask(t, f.db, task.ID)
	if err := New(f.db).DispatchFailure(testCtx(), task); err != nil {
		t.Fatalf("取消兜底: %v", err)
	}

	events := traceEventTypes(t, f.db, f.ns.ID, task.TraceID)
	if events[protocol.ReasonTaskFailed] != 1 {
		t.Fatalf("cancelled 也必须留一条终态事实：%v", events)
	}
	var payload struct {
		Phase         string `json:"phase"`
		FailureReason string `json:"failureReason"`
	}
	row := f.db.QueryRow(`SELECT payload FROM events WHERE namespace_id = ? AND trace_id = ? AND type = ?`,
		f.ns.ID, task.TraceID, protocol.ReasonTaskFailed)
	var raw string
	if err := row.Scan(&raw); err != nil {
		t.Fatalf("读观察行: %v", err)
	}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatalf("观察行不是 JSON: %v", err)
	}
	if payload.Phase != store.TaskCancelled || payload.FailureReason != protocol.ReasonCancelledByUser {
		t.Fatalf("观察行要带 phase=cancelled 与 failureReason=cancelled_by_user，实际 %+v", payload)
	}
	tasks := traceTasks(t, f.db, f.ns.ID, task.TraceID)
	if len(tasks) != 2 {
		t.Fatalf("声明了 cancelled_by_user 的兜底应当派发，trace 任务数 %d", len(tasks))
	}
}

// TestDispatchFailureCancelledHonorsReasonScope：取消原因不在 onFailure.reasons 作用域里时只留事实。
func TestDispatchFailureCancelledHonorsReasonScope(t *testing.T) {
	f := newFailureFixture(t, &artifact.Fallback{
		To:      "issue-record",
		Reasons: []string{protocol.ReasonTimeout},
		Params:  map[string]any{"outcome": "timeout"},
	})
	task := f.seedFailed(t, protocol.ReasonTimeout)
	if _, err := f.db.Exec(`UPDATE tasks SET phase = ?, error = ?, result_json = '',
		cancel_reason = ?, stop_intent = ? WHERE id = ?`,
		store.TaskCancelled, protocol.ReasonCancelledByUser, protocol.ReasonCancelledByUser,
		store.StopIntentCancel, task.ID); err != nil {
		t.Fatalf("置 cancelled: %v", err)
	}
	task = mustTask(t, f.db, task.ID)
	if err := New(f.db).DispatchFailure(testCtx(), task); err != nil {
		t.Fatalf("取消兜底: %v", err)
	}
	if got := len(traceTasks(t, f.db, f.ns.ID, task.TraceID)); got != 1 {
		t.Fatalf("cancelled 不在 reasons 作用域里，不该派兜底；trace 任务数 %d", got)
	}
	if events := traceEventTypes(t, f.db, f.ns.ID, task.TraceID); events[protocol.ReasonTaskFailed] != 1 {
		t.Fatalf("不在作用域也必须留终态事实：%v", events)
	}
}

// TestTaskFailureReasonPrefersAbandonedTerminalCode：abandoned 的结论码比上一次 attempt 的
// result_json.reason 新，不许拿过时原因去匹配兜底作用域。
func TestTaskFailureReasonPrefersAbandonedTerminalCode(t *testing.T) {
	f := newFailureFixture(t, nil)
	task := f.seedFailed(t, protocol.ReasonTimeout)
	if _, err := f.db.Exec(`UPDATE tasks SET phase = ?, error = ? WHERE id = ?`,
		store.TaskAbandoned, protocol.ReasonMaxAttemptsExceeded, task.ID); err != nil {
		t.Fatalf("置 abandoned: %v", err)
	}
	if got := TaskFailureReason(mustTask(t, f.db, task.ID)); got != protocol.ReasonMaxAttemptsExceeded {
		t.Fatalf("abandoned 的失败码应取自 tasks.error，实际 %q", got)
	}
}

// TestTaskFailureReasonCancelledFallsBackToIntentCode：取消的人话原因不是封闭码时按意图取码。
func TestTaskFailureReasonCancelledFallsBackToIntentCode(t *testing.T) {
	f := newFailureFixture(t, nil)
	task := f.seedFailed(t, protocol.ReasonTimeout)
	if _, err := f.db.Exec(`UPDATE tasks SET phase = ?, error = ?, result_json = '' WHERE id = ?`,
		store.TaskCancelled, "e2e 运行中取消", task.ID); err != nil {
		t.Fatalf("置 cancelled: %v", err)
	}
	if got := TaskFailureReason(mustTask(t, f.db, task.ID)); got != protocol.ReasonCancelledByUser {
		t.Fatalf("人话取消原因应归成 cancelled_by_user，实际 %q", got)
	}
}

// TestDispatchFailureKeepsTerminalFactWhenFallbackReadFails：读兜底能力报错（非 ErrNotFound）时，
// 终态事实照旧落地，交回的必须是读兜底的真因 —— 拿 Observation 全零的事实去落账会得到
// store 的 ErrNamespaceRequired，真因被顶掉、事实也丢（#801 review r2 阻断 1）。
func TestDispatchFailureKeepsTerminalFactWhenFallbackReadFails(t *testing.T) {
	f := newFailureFixture(t, &artifact.Fallback{To: "issue-record"})
	task := f.seedFailed(t, protocol.ReasonTimeout)
	if _, err := f.db.Exec(`ALTER TABLE capability_versions RENAME TO capability_versions_probe`); err != nil {
		t.Fatalf("制造读能力报错: %v", err)
	}
	err := New(f.db).DispatchFailure(testCtx(), task)
	if err == nil {
		t.Fatal("读兜底失败必须交回错误")
	}
	if !strings.Contains(err.Error(), "读取失败任务的能力") {
		t.Fatalf("交回的必须是读兜底的真因，实际 %v", err)
	}
	if strings.Contains(err.Error(), "namespace id required") {
		t.Fatalf("落账错误顶掉了真因：%v", err)
	}
	if events := traceEventTypes(t, f.db, f.ns.ID, task.TraceID); events[protocol.ReasonTaskFailed] != 1 {
		t.Fatalf("读兜底失败也必须留一条终态事实：%v", events)
	}
}

// TestFallbackClosingQuotaBuysOnlyOneHop：配额只买一跳 —— 兜底任务自己再失败时，它的兜底
// 回到正常上限。旧实现每次兜底都 +1，这一跳（depth == max_hops）会被放行，所以本用例是
// 「配额按层累加」的判据（#801 review 阻断 1）。
func TestFallbackClosingQuotaBuysOnlyOneHop(t *testing.T) {
	db := testDB(t)
	ns := testNamespace(t, db)
	loop := testCapability(t, db, ns.ID, "loop", 1, capOpts{
		Next: []string{"loop"}, Fallback: &artifact.Fallback{To: "loop"},
	})
	router := New(db).WithBudget(Budget{MaxHops: 4, TraceTaskBudget: 100})
	parent := chain(t, db, ns, "trace-fb-one-hop", loop, 2)
	finish(t, db, parent.ID, store.TaskFailed)

	if err := router.DispatchFailure(testCtx(), mustTask(t, db, parent.ID)); err != nil {
		t.Fatalf("第一跳兜底: %v", err)
	}
	var child *store.Task
	for _, task := range traceTasks(t, db, ns.ID, parent.TraceID) {
		if task.ParentTaskID != nil && *task.ParentTaskID == parent.ID {
			child = task
		}
	}
	if child == nil {
		t.Fatal("父链 depth 2 的第一跳兜底必须建出 depth 3 的任务")
	}
	finish(t, db, child.ID, store.TaskFailed)
	if err := router.DispatchFailure(testCtx(), mustTask(t, db, child.ID)); err != nil {
		t.Fatalf("第二跳兜底: %v", err)
	}

	if got := len(traceTasks(t, db, ns.ID, parent.TraceID)); got != 3 {
		t.Fatalf("兜底任务自己再兜底要回到正常上限（depth 4 >= max_hops 4 → 剪），trace 任务数 %d", got)
	}
	events := traceEventTypes(t, db, ns.ID, parent.TraceID)
	if events[protocol.ReasonTaskFailed] != 2 {
		t.Fatalf("两个终态失败任务各留一条事实：%v", events)
	}
	if events[protocol.ReasonMaxHops] != 1 {
		t.Fatalf("被剪的那一跳要留 max_hops 剪枝留痕：%v", events)
	}
}

// TestTaskFailureReasonCancelledIgnoresStaleResultReason：cancelled 的结论码不许被上一次
// attempt 残留在 result_json 里的 reason 遮住（#801 review 备注 3）。
func TestTaskFailureReasonCancelledIgnoresStaleResultReason(t *testing.T) {
	f := newFailureFixture(t, nil)
	task := f.seedFailed(t, protocol.ReasonTimeout)
	if _, err := f.db.Exec(`UPDATE tasks SET phase = ?, error = ?, cancel_reason = ?, stop_intent = ? WHERE id = ?`,
		store.TaskCancelled, "e2e 运行中取消", "e2e 运行中取消", store.StopIntentCancel, task.ID); err != nil {
		t.Fatalf("置 cancelled: %v", err)
	}
	if got := TaskFailureReason(mustTask(t, f.db, task.ID)); got != protocol.ReasonCancelledByUser {
		t.Fatalf("取消的失败码要取自终态意图，实际 %q（残留 result_json.reason 遮住了它）", got)
	}
}

// TestTaskFailureReasonAbandonedIgnoresStaleResultReason：abandoned 同理 —— tasks.error 是人话时
// 按放弃意图归码，不拿上一次 attempt 的原因充数。
func TestTaskFailureReasonAbandonedIgnoresStaleResultReason(t *testing.T) {
	f := newFailureFixture(t, nil)
	task := f.seedFailed(t, protocol.ReasonTimeout)
	if _, err := f.db.Exec(`UPDATE tasks SET phase = ?, error = ? WHERE id = ?`,
		store.TaskAbandoned, "节点失联，人工放弃", task.ID); err != nil {
		t.Fatalf("置 abandoned: %v", err)
	}
	if got := TaskFailureReason(mustTask(t, f.db, task.ID)); got != protocol.ReasonAbandonedByUser {
		t.Fatalf("放弃的失败码要取自终态意图，实际 %q（残留 result_json.reason 遮住了它）", got)
	}
}

// TestFallbackQuotaNotDeniedToEmitChildOfFailedParent：普通 emit 出来的子任务即使父任务
// 后来失败，也不算「兜底任务」——它的收尾配额照旧可用。判据必须是失败事实的派发名单，
// 不能只看父任务相位（A8b 的「失败之前 emit 过，下游照样建」）。
func TestFallbackQuotaNotDeniedToEmitChildOfFailedParent(t *testing.T) {
	db := testDB(t)
	ns := testNamespace(t, db)
	loop := testCapability(t, db, ns.ID, "loop", 1, capOpts{
		Next: []string{"loop"}, Fallback: &artifact.Fallback{To: "loop"},
	})
	router := New(db).WithBudget(Budget{MaxHops: 4, TraceTaskBudget: 100})
	parent := chain(t, db, ns, "trace-fb-emit-child", loop, 2)

	plan, err := router.PlanFromEmit(testCtx(), parent, "loop", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("普通 emit 计划: %v", err)
	}
	if err := db.CreateTasks(testCtx(), plan.Tasks(parent.ID)); err != nil {
		t.Fatalf("落普通 emit 子任务: %v", err)
	}
	var emitted *store.Task
	for _, task := range traceTasks(t, db, ns.ID, parent.TraceID) {
		if task.ParentTaskID != nil && *task.ParentTaskID == parent.ID {
			emitted = task
		}
	}
	if emitted == nil {
		t.Fatalf("普通 emit 子任务没建出来")
	}

	finish(t, db, parent.ID, store.TaskFailed)
	if err := router.DispatchFailure(testCtx(), mustTask(t, db, parent.ID)); err != nil {
		t.Fatalf("父任务兜底: %v", err)
	}
	before := len(traceTasks(t, db, ns.ID, parent.TraceID))
	finish(t, db, emitted.ID, store.TaskFailed)
	if err := router.DispatchFailure(testCtx(), mustTask(t, db, emitted.ID)); err != nil {
		t.Fatalf("普通 emit 子任务的兜底: %v", err)
	}
	if got := len(traceTasks(t, db, ns.ID, parent.TraceID)); got != before+1 {
		t.Fatalf("普通 emit 子任务的兜底仍应享受收尾配额（depth 4 < max_hops+配额 5），任务数 %d → %d", before, got)
	}
}
