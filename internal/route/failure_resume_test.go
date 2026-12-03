package route

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/artifact"
	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/store"
)

// resumeFixture 是 #862 的现场：一个声明了 resume 的能力 + 一个 record 兜底下游。
type resumeFixture struct {
	*failureFixture
}

func newResumeFixture(t *testing.T, resume *artifact.Resume) *resumeFixture {
	t.Helper()
	recordParams := `{"type":"object","required":["repo","issue"],
		"properties":{"repo":{"type":"string"},"issue":{"type":"integer"},
		"outcome":{"type":"string"},"findings":{"type":"string"},
		"failure_reason":{"type":"string"},"resume_blocked":{"type":"string"}}}`
	f := newFailureFixtureWithRecord(t, &artifact.Fallback{
		To:      "issue-record",
		Reasons: []string{protocol.ReasonScriptFailed, protocol.ReasonTimeout},
		Params:  map[string]any{"outcome": "interrupted", "findings": "现场见 trace"},
	}, recordParams)
	// 能力表里的 resume 换成本用例要测的那份（fixture 不改 spec，重建一版）。
	cap := testCapability(t, f.db, f.ns.ID, "issue-implement", 2, capOpts{
		Params: `{"type":"object","required":["repo","issue"],
			"properties":{"repo":{"type":"string"},"issue":{"type":"integer"}}}`,
		Next: []string{"issue-record"},
		Fallback: &artifact.Fallback{To: "issue-record", Reasons: []string{protocol.ReasonScriptFailed, protocol.ReasonTimeout},
			Params: map[string]any{"outcome": "interrupted", "findings": "现场见 trace"}},
		Resume: resume,
	})
	f.impl = cap
	return &resumeFixture{failureFixture: f}
}

func (f *resumeFixture) seedFailedResult(t *testing.T, reason string, result store.TaskResult) *store.Task {
	t.Helper()
	task := &store.Task{
		ID:           store.NewTaskID(),
		NamespaceID:  f.ns.ID,
		TraceID:      store.NewEventID(),
		CapabilityID: f.impl.ID,
		Capability:   f.impl.Name,
		Version:      f.impl.Version,
		Digest:       f.impl.Digest,
		Params:       json.RawMessage(`{"repo":"zzjcool/anotify","issue":862}`),
		Phase:        store.TaskPending,
	}
	if err := f.db.CreateTasks(testCtx(), []*store.Task{task}); err != nil {
		t.Fatalf("建任务行: %v", err)
	}
	result.Phase = store.TaskFailed
	result.Reason = reason
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("编码结果: %v", err)
	}
	if _, err := f.db.Exec(`UPDATE tasks SET phase = ?, error = ?, result_json = ? WHERE id = ?`,
		store.TaskFailed, reason, string(raw), task.ID); err != nil {
		t.Fatalf("置终态: %v", err)
	}
	return mustTask(t, f.db, task.ID)
}

func eventPayloadOf(t *testing.T, db *store.DB, namespaceID, traceID, eventType string) map[string]any {
	t.Helper()
	row := db.QueryRow(`SELECT payload FROM events WHERE namespace_id = ? AND trace_id = ? AND type = ?`,
		namespaceID, traceID, eventType)
	var raw string
	if err := row.Scan(&raw); err != nil {
		t.Fatalf("读 %s 事件: %v", eventType, err)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatalf("%s 的 payload 不是对象: %v", eventType, err)
	}
	return payload
}

func rerunTaskOf(t *testing.T, db *store.DB, namespaceID, traceID, fromID string) *store.Task {
	t.Helper()
	for _, task := range traceTasks(t, db, namespaceID, traceID) {
		if task.RerunOf == fromID {
			return task
		}
	}
	return nil
}

// TestResumeRerunReplacesFallback 钉住验收 1：声明 when:[script_failed] 的能力以
// script_failed 失败 → 平台自动建续跑任务，兜底（record）不被创建。
func TestResumeRerunReplacesFallback(t *testing.T) {
	f := newResumeFixture(t, &artifact.Resume{
		When: []string{protocol.ReasonScriptFailed},
		Mode: artifact.ResumeModeRerun,
	})
	task := f.seedFailedResult(t, protocol.ReasonScriptFailed, store.TaskResult{})

	if err := New(f.db).DispatchFailure(testCtx(), task); err != nil {
		t.Fatalf("失败处置: %v", err)
	}

	events := traceEventTypes(t, f.db, f.ns.ID, task.TraceID)
	if events[protocol.ReasonTaskFailed] != 1 {
		t.Fatalf("失败事实必须照旧留痕：%v", events)
	}
	if events[protocol.ReasonAutoResumed] != 1 {
		t.Fatalf("自动续跑必须留一条 %s 事实：%v", protocol.ReasonAutoResumed, events)
	}
	rerun := rerunTaskOf(t, f.db, f.ns.ID, task.TraceID, task.ID)
	if rerun == nil {
		t.Fatalf("必须建一条 rerun_of 指向原任务的续跑任务：%v", traceTasks(t, f.db, f.ns.ID, task.TraceID))
	}
	if rerun.Capability != task.Capability || rerun.Version != task.Version || rerun.Digest != task.Digest {
		t.Fatalf("续跑必须钉住同一版本：%+v vs 原任务 v%d/%s", rerun, task.Version, task.Digest)
	}
	if string(rerun.Params) != string(task.Params) {
		t.Fatalf("续跑用原参数：%s vs %s", rerun.Params, task.Params)
	}
	for _, other := range traceTasks(t, f.db, f.ns.ID, task.TraceID) {
		if other.Capability == "issue-record" {
			t.Fatalf("已经自动续跑就不该再派兜底：%+v", other)
		}
	}
	payload := eventPayloadOf(t, f.db, f.ns.ID, task.TraceID, protocol.ReasonAutoResumed)
	if payload["taskId"] != rerun.ID || payload["resumedFrom"] != task.ID ||
		payload["failureReason"] != protocol.ReasonScriptFailed || payload["mode"] != artifact.ResumeModeRerun {
		t.Fatalf("auto_resumed 事实要能追溯新任务与原任务，实际 %v", payload)
	}
	fact := eventPayloadOf(t, f.db, f.ns.ID, task.TraceID, protocol.ReasonTaskFailed)
	resume, ok := fact["resume"].(map[string]any)
	if !ok || resume["applied"] != true {
		t.Fatalf("失败事实要写明续跑判定（applied=true）：%v", fact)
	}

	// 重放同一终态不能建第二条续跑任务（cancel.ack 无回执，终态允许重放）。
	if err := New(f.db).DispatchFailure(testCtx(), task); err != nil {
		t.Fatalf("重放失败处置: %v", err)
	}
	if n := len(traceTasks(t, f.db, f.ns.ID, task.TraceID)); n != 2 {
		t.Fatalf("重放不得再建任务，trace 任务数 %d", n)
	}
}

// TestResumeIgnoresReasonOutsideWhen 钉住验收 2：失败码不在 when 里 → 与现在一致走 onFailure。
func TestResumeIgnoresReasonOutsideWhen(t *testing.T) {
	f := newResumeFixture(t, &artifact.Resume{When: []string{protocol.ReasonScriptFailed}})
	task := f.seedFailedResult(t, protocol.ReasonTimeout, store.TaskResult{})

	if err := New(f.db).DispatchFailure(testCtx(), task); err != nil {
		t.Fatalf("失败处置: %v", err)
	}
	events := traceEventTypes(t, f.db, f.ns.ID, task.TraceID)
	if events[protocol.ReasonAutoResumed] != 0 {
		t.Fatalf("timeout 不在 when 里，不得自动续跑：%v", events)
	}
	if rerunTaskOf(t, f.db, f.ns.ID, task.TraceID, task.ID) != nil {
		t.Fatal("不在 when 里的失败码不得建续跑任务")
	}
	var record *store.Task
	for _, other := range traceTasks(t, f.db, f.ns.ID, task.TraceID) {
		if other.Capability == "issue-record" {
			record = other
		}
	}
	if record == nil {
		t.Fatal("不在 when 里的失败码必须走 onFailure（建 record 任务）")
	}
}

// TestResumeBlockedByPreCheck 钉住验收 3：preCheck 非零 → 不续，走 onFailure，
// record 的 findings 侧能看到前置条件名。
func TestResumeBlockedByPreCheck(t *testing.T) {
	f := newResumeFixture(t, &artifact.Resume{
		When: []string{protocol.ReasonScriptFailed},
		PreCheck: []artifact.PreCheck{
			{Name: "pr-still-open", Run: `test "$(cat pr)" = OPEN`},
			{Name: "branch-clean", Run: "true"},
		},
	})
	exitCode := 1
	task := f.seedFailedResult(t, protocol.ReasonScriptFailed, store.TaskResult{
		PreChecks: []protocol.TaskPreCheck{
			{Name: "pr-still-open", OK: false, ExitCode: &exitCode, Detail: "退出码 1"},
			{Name: "branch-clean", OK: true},
		},
	})

	if err := New(f.db).DispatchFailure(testCtx(), task); err != nil {
		t.Fatalf("失败处置: %v", err)
	}
	if rerunTaskOf(t, f.db, f.ns.ID, task.TraceID, task.ID) != nil {
		t.Fatal("前置条件不满足时不得续跑")
	}
	var record *store.Task
	for _, other := range traceTasks(t, f.db, f.ns.ID, task.TraceID) {
		if other.Capability == "issue-record" {
			record = other
		}
	}
	if record == nil {
		t.Fatal("前置条件不满足时必须走 onFailure")
	}
	var params map[string]any
	if err := json.Unmarshal(record.Params, &params); err != nil {
		t.Fatalf("兜底参数不是对象: %v", err)
	}
	if got, _ := params[ResumeBlockedParam].(string); !strings.Contains(got, "pr-still-open") {
		t.Fatalf("兜底参数要写明没满足的前置条件名，实际 %v", params)
	}
	fact := eventPayloadOf(t, f.db, f.ns.ID, task.TraceID, protocol.ReasonTaskFailed)
	resume, ok := fact["resume"].(map[string]any)
	if !ok || resume["applied"] != false {
		t.Fatalf("失败事实要写明续跑判定（applied=false）：%v", fact)
	}
	blocked, _ := resume["blockedPreChecks"].([]any)
	if len(blocked) != 1 || blocked[0] != "pr-still-open" {
		t.Fatalf("失败事实要给出没满足的前置条件名，实际 %v", resume)
	}
}

// TestResumeBlockedWhenPreCheckNotEvaluated 钉住「没求值 ≠ 满足」：中枢侧失败
// （如 dispatch_unreachable）没有节点回报，声明了 preCheck 就不能自动续跑。
func TestResumeBlockedWhenPreCheckNotEvaluated(t *testing.T) {
	f := newResumeFixture(t, &artifact.Resume{
		When:     []string{protocol.ReasonScriptFailed},
		PreCheck: []artifact.PreCheck{{Name: "pr-still-open", Run: "true"}},
	})
	task := f.seedFailedResult(t, protocol.ReasonScriptFailed, store.TaskResult{})

	if err := New(f.db).DispatchFailure(testCtx(), task); err != nil {
		t.Fatalf("失败处置: %v", err)
	}
	if rerunTaskOf(t, f.db, f.ns.ID, task.TraceID, task.ID) != nil {
		t.Fatal("节点没求值 preCheck 时不得当作满足")
	}
}

// TestResumeRoundsExhausted 钉住验收 4：自动续跑次数超过 maxRounds → 走 onFailure。
func TestResumeRoundsExhausted(t *testing.T) {
	f := newResumeFixture(t, &artifact.Resume{
		When:      []string{protocol.ReasonScriptFailed},
		MaxRounds: intPtr(1),
	})
	task := f.seedFailedResult(t, protocol.ReasonScriptFailed, store.TaskResult{})
	// 这条任务本身已经是一次自动续跑（链深 1）→ 第二轮的额度用完了。
	if _, err := f.db.Exec(`UPDATE tasks SET rerun_of = ? WHERE id = ?`, "tsk_previousround", task.ID); err != nil {
		t.Fatalf("造续跑链: %v", err)
	}
	task = mustTask(t, f.db, task.ID)

	if err := New(f.db).DispatchFailure(testCtx(), task); err != nil {
		t.Fatalf("失败处置: %v", err)
	}
	events := traceEventTypes(t, f.db, f.ns.ID, task.TraceID)
	if events[protocol.ReasonAutoResumed] != 0 {
		t.Fatalf("轮数用尽后不得再续：%v", events)
	}
	var record *store.Task
	for _, other := range traceTasks(t, f.db, f.ns.ID, task.TraceID) {
		if other.Capability == "issue-record" {
			record = other
		}
	}
	if record == nil {
		t.Fatal("轮数用尽必须走 onFailure")
	}
	fact := eventPayloadOf(t, f.db, f.ns.ID, task.TraceID, protocol.ReasonTaskFailed)
	resume, ok := fact["resume"].(map[string]any)
	if !ok || resume["skipReason"] != "resume_rounds_exhausted" {
		t.Fatalf("失败事实要写明轮数用尽：%v", fact)
	}
}

// TestNoResumeKeepsFailureFactShape 钉住验收 5：未声明 resume 的能力失败事实形状不变。
func TestNoResumeKeepsFailureFactShape(t *testing.T) {
	f := newFailureFixture(t, &artifact.Fallback{
		To:     "issue-record",
		Params: map[string]any{"outcome": "interrupted"},
	})
	task := f.seedFailed(t, protocol.ReasonScriptFailed)

	if err := New(f.db).DispatchFailure(testCtx(), task); err != nil {
		t.Fatalf("失败处置: %v", err)
	}
	fact := eventPayloadOf(t, f.db, f.ns.ID, task.TraceID, protocol.ReasonTaskFailed)
	if _, present := fact["resume"]; present {
		t.Fatalf("未声明 resume 的失败事实不得多出 resume 字段：%v", fact)
	}
	if rerunTaskOf(t, f.db, f.ns.ID, task.TraceID, task.ID) != nil {
		t.Fatal("未声明 resume 的能力不得自动续跑")
	}
}

func intPtr(n int) *int { return &n }
