package server

import (
	"net/http"
	"testing"

	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/store"
)

func TestNoProgressIsATaskResultReason(t *testing.T) {
	if !taskResultReasonCode(protocol.ReasonNoProgress) {
		t.Fatalf("%q 必须被识别为任务结果原因码", protocol.ReasonNoProgress)
	}
}

func traceEventRow(t *testing.T, doc map[string]any, uid string) map[string]any {
	t.Helper()
	for _, item := range trArray(t, doc, "events") {
		row, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if trString(t, row, "metadata", "uid") == uid {
			return row
		}
	}
	t.Fatalf("trace.events 里找不到 %s", uid)
	return nil
}

func TestTaskResourceFailureFactIsNotPrune(t *testing.T) {
	env := newTaskResEnv(t)
	base := store.Now() - 60

	failedTrace := "trace_failure_fact"
	deliveryUID := env.seedEvent(env.ns, failedTrace, "github", "push", `{"issue":700}`, "", base)
	taskID := env.insertTask(seededTask{trace: failedTrace, phase: store.TaskFailed, errText: protocol.ReasonTimeout})
	factUID := env.seedEvent(env.ns, failedTrace, store.EventPruneSource, protocol.ReasonTaskFailed,
		`{"taskId":"`+taskID+`","capability":"review","phase":"failed","failureReason":"timeout","error":"超时"}`,
		store.EventReasonPruned, base+1)

	routerTrace := "trace_failure_fact_router"
	routerDeliveryUID := env.seedEvent(env.ns, routerTrace, "github", "push", `{"issue":701}`, "", base+2)
	routerTaskID := env.insertTask(seededTask{trace: routerTrace, phase: store.TaskFailed})
	routerFactUID := env.seedEvent(env.ns, routerTrace, store.EventPruneSource, protocol.ReasonRouterFailed,
		`{"taskId":"`+routerTaskID+`","capability":"review","phase":"failed","error":"boom"}`,
		store.EventReasonPruned, base+3)

	trace := trWant(t, env.do(http.MethodGet, "/v1/namespaces/"+env.ns+"/traces/"+failedTrace, nil), http.StatusOK)
	if got := len(trArray(t, trace, "pruned")); got != 0 {
		t.Fatalf("失败事实行不许进 pruned[]，实际 %d 条", got)
	}
	fact := traceEventRow(t, trace, factUID)
	if got := trString(t, fact, "spec", "eventType"); got != protocol.ReasonTaskFailed {
		t.Fatalf("失败事实行的 spec.eventType = %q, want %q", got, protocol.ReasonTaskFailed)
	}
	if reason, has := trObject(t, fact, "spec")["reason"]; has {
		t.Fatalf("失败事实行不许把 store 的 'Pruned' 当 reason 回给客户端，实际 %v", reason)
	}
	if got := trNumber(t, fact, "status", "prunedCount"); got != 0 {
		t.Fatalf("失败事实行的 status.prunedCount = %v, want 0", got)
	}
	if pruned := trObject(t, fact, "status")["pruned"]; pruned != nil {
		t.Fatalf("失败事实行的 status.pruned 必须是 null，得到 %v", pruned)
	}
	if got := trNumber(t, fact, "status", "dispatched"); got != 1 {
		t.Fatalf("失败事实行的 status.dispatched = %v, want 1（任务真的建过）", got)
	}
	if got := trString(t, fact, "spec", "payload", "failureReason"); got != protocol.ReasonTimeout {
		t.Fatalf("payload.failureReason = %q, want %q", got, protocol.ReasonTimeout)
	}

	events := trWant(t, env.do(http.MethodGet, "/v1/namespaces/"+env.ns+"/events?trace="+failedTrace, nil), http.StatusOK)
	if got := trNumber(t, findEventRow(t, events, deliveryUID), "status", "prunedCount"); got != 0 {
		t.Fatalf("投递行的 status.prunedCount = %v, want 0（失败事实不是剪枝）", got)
	}

	routerTraceDoc := trWant(t, env.do(http.MethodGet, "/v1/namespaces/"+env.ns+"/traces/"+routerTrace, nil), http.StatusOK)
	if got := len(trArray(t, routerTraceDoc, "pruned")); got != 1 {
		t.Fatalf("router_failed 沿用 #522 的剪枝投影，trace pruned[] 应为 1，实际 %d 条", got)
	}
	factStatus := trObject(t, traceEventRow(t, routerTraceDoc, routerFactUID), "status")
	if got := trString(t, factStatus["pruned"].(map[string]any), "reason"); got != protocol.ReasonRouterFailed {
		t.Fatalf("router 失败行的 status.pruned.reason = %q，want %q", got, protocol.ReasonRouterFailed)
	}
	if got := trNumber(t, findEventRow(t, trWant(t, env.do(http.MethodGet,
		"/v1/namespaces/"+env.ns+"/events?trace="+routerTrace, nil), http.StatusOK), routerDeliveryUID),
		"status", "prunedCount"); got != 1 {
		t.Fatalf("router 失败 trace 的投递行 prunedCount = %v，want 1", got)
	}
}

// TestTaskResourceAutoResumedIsNotPrune 是 #862 review 8：auto_resumed 是真派发，不是剪枝。
func TestTaskResourceAutoResumedIsNotPrune(t *testing.T) {
	env := newTaskResEnv(t)
	base := store.Now() - 60
	traceID := "trace_auto_resumed"
	deliveryUID := env.seedEvent(env.ns, traceID, "github", "push", `{"issue":702}`, "", base)
	failedID := env.insertTask(seededTask{trace: traceID, phase: store.TaskFailed, errText: protocol.ReasonScriptFailed})
	resumedID := env.insertTask(seededTask{trace: traceID})
	env.seedEvent(env.ns, traceID, store.EventPruneSource, protocol.ReasonTaskFailed,
		`{"taskId":"`+failedID+`","capability":"review","phase":"failed","failureReason":"script_failed",`+
			`"fallbackTasks":[],"resumeTasks":["`+resumedID+`"],"autoResumed":true}`,
		store.EventReasonPruned, base+1)
	resumedUID := env.seedEvent(env.ns, traceID, store.EventPruneSource, protocol.ReasonAutoResumed,
		`{"taskId":"`+failedID+`","rerunTaskId":"`+resumedID+`","resumeRoot":"`+failedID+`","round":1,"maxRounds":1}`,
		store.EventReasonPruned, base+2)

	trace := trWant(t, env.do(http.MethodGet, "/v1/namespaces/"+env.ns+"/traces/"+traceID, nil), http.StatusOK)
	if got := len(trArray(t, trace, "pruned")); got != 0 {
		t.Fatalf("auto_resumed 不是剪枝，trace pruned[] 应为 0，实际 %d 条", got)
	}
	row := traceEventRow(t, trace, resumedUID)
	if got := trNumber(t, row, "status", "prunedCount"); got != 0 {
		t.Fatalf("auto_resumed 行的 status.prunedCount = %v，want 0", got)
	}
	if pruned := trObject(t, row, "status")["pruned"]; pruned != nil {
		t.Fatalf("auto_resumed 行的 status.pruned 必须是 null，得到 %v", pruned)
	}
	if reason, has := trObject(t, row, "spec")["reason"]; has {
		t.Fatalf("auto_resumed 不许把 store 的 'Pruned' 当 reason 回给客户端，实际 %v", reason)
	}

	events := trWant(t, env.do(http.MethodGet, "/v1/namespaces/"+env.ns+"/events?trace="+traceID, nil), http.StatusOK)
	delivery := findEventRow(t, events, deliveryUID)
	if got := trNumber(t, delivery, "status", "prunedCount"); got != 0 {
		t.Fatalf("投递行的 status.prunedCount = %v，want 0（auto_resumed 不是剪枝）", got)
	}
	if pruned := trObject(t, delivery, "status")["pruned"]; pruned != nil {
		t.Fatalf("投递行的 status.pruned 必须是 null（auto_resumed 不当代表），得到 %v", pruned)
	}
	if got := trNumber(t, delivery, "status", "dispatched"); got != 2 {
		t.Fatalf("投递行的 status.dispatched = %v，want 2（失败任务 + 续跑任务都真的建过）", got)
	}
}
