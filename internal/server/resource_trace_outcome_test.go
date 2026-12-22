package server

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/store"
)

func trOutTask(id, traceID string, mutate func(*store.Task)) *store.Task {
	task := &store.Task{
		ID:          id,
		TraceID:     traceID,
		Capability:  "fixer",
		Phase:       store.TaskSucceeded,
		Attempt:     1,
		MaxAttempts: 3,
		Params:      json.RawMessage(`{}`),
		Artifacts:   []protocol.TaskArtifact{},
	}
	if mutate != nil {
		mutate(task)
	}
	return task
}

func trOutParent(id string) *string {
	p := id
	return &p
}

func trOutSeconds(v int64) *int64 {
	n := v
	return &n
}

func trOutEvent(traceID, source, eventType, payload, reason string) *store.Event {
	return &store.Event{
		ID:      "evt_" + traceID + "_" + eventType,
		TraceID: traceID,
		Source:  source,
		Type:    eventType,
		Payload: json.RawMessage(payload),
		Reason:  reason,
		Origin:  store.EventOriginSource,
	}
}

func TestTraceOutcomeClassifiesTaskFacts(t *testing.T) {
	cases := []struct {
		name        string
		mutate      func(*store.Task)
		kind        string
		summaryCode string
		summaryVars map[string]string
		rawOutcome  string
		reasonCode  string
	}{
		{
			name:        "succeeded without outcome",
			mutate:      func(tk *store.Task) { tk.Phase = store.TaskSucceeded },
			kind:        "success",
			summaryCode: "success",
		},
		{
			name: "approved success",
			mutate: func(tk *store.Task) {
				tk.Phase = store.TaskSucceeded
				tk.Params = json.RawMessage(`{"outcome":"approved"}`)
			},
			kind:        "success",
			summaryCode: "success",
			rawOutcome:  "approved",
		},
		{
			name: "covered success",
			mutate: func(tk *store.Task) {
				tk.Phase = store.TaskSucceeded
				tk.Params = json.RawMessage(`{"outcome":"covered"}`)
			},
			kind:        "success",
			summaryCode: "success",
			rawOutcome:  "covered",
		},
		{
			name: "released success",
			mutate: func(tk *store.Task) {
				tk.Phase = store.TaskSucceeded
				tk.Params = json.RawMessage(`{"outcome":"released"}`)
			},
			kind:        "success",
			summaryCode: "success",
			rawOutcome:  "released",
		},
		{
			name: "approved failed task is failed",
			mutate: func(tk *store.Task) {
				tk.Phase = store.TaskFailed
				tk.Params = json.RawMessage(`{"outcome":"approved"}`)
				tk.ResultJSON = json.RawMessage(`{"phase":"failed","reason":"script_failed","summary":"失败","error":"exit 1"}`)
			},
			kind:        "failed",
			summaryCode: "failed",
			summaryVars: map[string]string{"reasonCode": "script_failed"},
			rawOutcome:  "approved",
			reasonCode:  "script_failed",
		},
		{
			name: "failure outcome",
			mutate: func(tk *store.Task) {
				tk.Phase = store.TaskFailed
				tk.Params = json.RawMessage(`{"outcome":"failure"}`)
				tk.ResultJSON = json.RawMessage(`{"phase":"failed","reason":"script_failed","summary":"失败","error":"exit 1"}`)
			},
			kind:        "failed",
			summaryCode: "failed",
			summaryVars: map[string]string{"reasonCode": "script_failed"},
			rawOutcome:  "failure",
			reasonCode:  "script_failed",
		},
		{
			name: "invalid outcome",
			mutate: func(tk *store.Task) {
				tk.Phase = store.TaskFailed
				tk.Params = json.RawMessage(`{"outcome":"invalid"}`)
				tk.ResultJSON = json.RawMessage(`{"phase":"failed","reason":"script_failed","summary":"失败","error":"exit 1"}`)
			},
			kind:        "failed",
			summaryCode: "failed",
			summaryVars: map[string]string{"reasonCode": "script_failed"},
			rawOutcome:  "invalid",
			reasonCode:  "script_failed",
		},
		{
			name: "merge_escalate needs human",
			mutate: func(tk *store.Task) {
				tk.Phase = store.TaskFailed
				tk.Params = json.RawMessage(`{"outcome":"merge_escalate"}`)
				tk.ResultJSON = json.RawMessage(`{"phase":"failed","reason":"script_failed","summary":"失败","error":"exit 1"}`)
			},
			kind:        "needs_human",
			summaryCode: "needs_human",
			rawOutcome:  "merge_escalate",
			reasonCode:  "script_failed",
		},
		{
			name: "escalate needs human",
			mutate: func(tk *store.Task) {
				tk.Phase = store.TaskFailed
				tk.Params = json.RawMessage(`{"outcome":"escalate"}`)
			},
			kind:        "needs_human",
			summaryCode: "needs_human",
			rawOutcome:  "escalate",
		},
		{
			name: "stuck needs human",
			mutate: func(tk *store.Task) {
				tk.Phase = store.TaskFailed
				tk.Params = json.RawMessage(`{"outcome":"stuck"}`)
			},
			kind:        "needs_human",
			summaryCode: "needs_human",
			rawOutcome:  "stuck",
		},
		{
			name: "interrupted needs human",
			mutate: func(tk *store.Task) {
				tk.Phase = store.TaskFailed
				tk.Params = json.RawMessage(`{"outcome":"interrupted"}`)
			},
			kind:        "needs_human",
			summaryCode: "needs_human",
			rawOutcome:  "interrupted",
		},
		{
			name: "not_green needs human",
			mutate: func(tk *store.Task) {
				tk.Phase = store.TaskFailed
				tk.Params = json.RawMessage(`{"outcome":"not_green"}`)
			},
			kind:        "needs_human",
			summaryCode: "needs_human",
			rawOutcome:  "not_green",
		},
		{
			name: "conflict needs human",
			mutate: func(tk *store.Task) {
				tk.Phase = store.TaskFailed
				tk.Params = json.RawMessage(`{"outcome":"conflict"}`)
			},
			kind:        "needs_human",
			summaryCode: "needs_human",
			rawOutcome:  "conflict",
		},
		{
			name: "failed without outcome keeps reason",
			mutate: func(tk *store.Task) {
				tk.Phase = store.TaskFailed
				tk.ResultJSON = json.RawMessage(`{"phase":"failed","reason":"script_failed","summary":"失败","error":"boom"}`)
			},
			kind:        "failed",
			summaryCode: "failed",
			summaryVars: map[string]string{"reasonCode": "script_failed"},
			reasonCode:  "script_failed",
		},
		{
			name: "mystery outcome is unknown",
			mutate: func(tk *store.Task) {
				tk.Phase = store.TaskSucceeded
				tk.Params = json.RawMessage(`{"outcome":"mystery_value"}`)
			},
			kind:        "unknown",
			summaryCode: "unknown",
			rawOutcome:  "mystery_value",
		},
		{
			name: "pending with waiting reason",
			mutate: func(tk *store.Task) {
				tk.Phase = store.TaskPending
				tk.WaitingReason = "retry_backoff"
				tk.Attempt = 2
				tk.MaxAttempts = 3
			},
			kind:        "pending",
			summaryCode: "pending",
			summaryVars: map[string]string{"reason": "retry_backoff"},
		},
		{
			name: "pending without waiting reason",
			mutate: func(tk *store.Task) {
				tk.Phase = store.TaskPending
				tk.WaitingReason = ""
			},
			kind:        "pending",
			summaryCode: "pending_plain",
		},
		{
			name: "running with attempts",
			mutate: func(tk *store.Task) {
				tk.Phase = store.TaskRunning
				tk.Attempt = 2
				tk.MaxAttempts = 3
			},
			kind:        "running",
			summaryCode: "running",
			summaryVars: map[string]string{"a": "2", "m": "3"},
		},
		{
			name: "cancelled is stopped",
			mutate: func(tk *store.Task) {
				tk.Phase = store.TaskCancelled
			},
			kind:        "stopped",
			summaryCode: "stopped",
			summaryVars: map[string]string{"phase": "cancelled"},
		},
		{
			name: "abandoned is stopped",
			mutate: func(tk *store.Task) {
				tk.Phase = store.TaskAbandoned
			},
			kind:        "stopped",
			summaryCode: "stopped",
			summaryVars: map[string]string{"phase": "abandoned"},
		},
		{
			name: "failed reason timeout",
			mutate: func(tk *store.Task) {
				tk.Phase = store.TaskFailed
				tk.ResultJSON = json.RawMessage(`{"phase":"failed","reason":"timeout","summary":"失败","error":"boom"}`)
			},
			kind:        "failed",
			summaryCode: "failed",
			summaryVars: map[string]string{"reasonCode": "timeout"},
			reasonCode:  "timeout",
		},
		{
			name: "failed reason no_progress",
			mutate: func(tk *store.Task) {
				tk.Phase = store.TaskFailed
				tk.ResultJSON = json.RawMessage(`{"phase":"failed","reason":"no_progress","summary":"失败","error":"boom"}`)
			},
			kind:        "failed",
			summaryCode: "failed",
			summaryVars: map[string]string{"reasonCode": "no_progress"},
			reasonCode:  "no_progress",
		},
		{
			name: "failed reason artifact_export_invalid",
			mutate: func(tk *store.Task) {
				tk.Phase = store.TaskFailed
				tk.ResultJSON = json.RawMessage(`{"phase":"failed","reason":"artifact_export_invalid","summary":"失败","error":"boom"}`)
			},
			kind:        "failed",
			summaryCode: "failed",
			summaryVars: map[string]string{"reasonCode": "artifact_export_invalid"},
			reasonCode:  "artifact_export_invalid",
		},
		{
			name: "failed reason max_attempts_exceeded",
			mutate: func(tk *store.Task) {
				tk.Phase = store.TaskFailed
				tk.ResultJSON = json.RawMessage(`{"phase":"failed","reason":"max_attempts_exceeded","summary":"失败","error":"boom"}`)
			},
			kind:        "failed",
			summaryCode: "failed",
			summaryVars: map[string]string{"reasonCode": "max_attempts_exceeded"},
			reasonCode:  "max_attempts_exceeded",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc := buildTraceOutcome(traceOutcomeInput{
				Namespace: "default",
				TraceID:   "trace_outcome",
				Tasks:     []*store.Task{trOutTask("tsk_base", "trace_outcome", tc.mutate)},
			})
			if doc.Kind != tc.kind {
				t.Fatalf("kind = %q, want %q", doc.Kind, tc.kind)
			}
			if doc.Summary.Code != tc.summaryCode {
				t.Fatalf("summary.code = %q, want %q", doc.Summary.Code, tc.summaryCode)
			}
			for k, want := range tc.summaryVars {
				if got := doc.Summary.Vars[k]; got != want {
					t.Fatalf("summary.vars[%s] = %q, want %q", k, got, want)
				}
			}
			if len(tc.summaryVars) == 0 && len(doc.Summary.Vars) != 0 {
				t.Fatalf("summary.vars = %v, want empty", doc.Summary.Vars)
			}
			if doc.RawOutcome != tc.rawOutcome {
				t.Fatalf("rawOutcome = %q, want %q", doc.RawOutcome, tc.rawOutcome)
			}
			if doc.ReasonCode != tc.reasonCode {
				t.Fatalf("reasonCode = %q, want %q", doc.ReasonCode, tc.reasonCode)
			}
			if doc.NeedsHuman != (tc.kind == "needs_human") {
				t.Fatalf("needsHuman = %v", doc.NeedsHuman)
			}
			if doc.Unknown != (tc.kind == "unknown") {
				t.Fatalf("unknown = %v", doc.Unknown)
			}
		})
	}
}

func TestTraceOutcomeLinksArtifactsAndEvidence(t *testing.T) {
	chinese := buildTraceOutcome(traceOutcomeInput{
		Namespace: "default",
		TraceID:   "trace_links",
		Tasks: []*store.Task{trOutTask("tsk_links", "trace_links", func(tk *store.Task) {
			tk.Phase = store.TaskFailed
			tk.Capability = "fixer"
			tk.Summary = "结果摘要"
			tk.Params = json.RawMessage(`{"outcome":"merge_escalate","findings":"详见 https://github.com/acme/api/pull/77，或 https://github.com/acme/api/issues/1392。需要人接手；报告 https://example.com/reports/42。"}`)
			tk.ResultJSON = json.RawMessage(`{"phase":"failed","reason":"script_failed","summary":"结果摘要","error":"exit 1"}`)
			tk.Artifacts = []protocol.TaskArtifact{{Path: "artifacts/report.md", SHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}
		})},
		Events: []*store.Event{trOutEvent("trace_links", "deploy-hook", "deploy.succeeded", `{}`, store.EventReasonIngested)},
	})
	if chinese.Kind != "needs_human" {
		t.Fatalf("kind = %q", chinese.Kind)
	}
	if len(chinese.Links) != 3 {
		t.Fatalf("links = %+v", chinese.Links)
	}
	if chinese.Links[0].URL != "https://github.com/acme/api/pull/77" || chinese.Links[0].Kind != "pr" {
		t.Fatalf("links[0] = %+v", chinese.Links[0])
	}
	if chinese.Links[1].URL != "https://github.com/acme/api/issues/1392" || chinese.Links[1].Kind != "issue" {
		t.Fatalf("links[1] = %+v", chinese.Links[1])
	}
	if chinese.Links[2].URL != "https://example.com/reports/42" || chinese.Links[2].Kind != "link" {
		t.Fatalf("links[2] = %+v", chinese.Links[2])
	}
	if chinese.Findings != "详见 https://github.com/acme/api/pull/77，或 https://github.com/acme/api/issues/1392。需要人接手；报告 https://example.com/reports/42。" {
		t.Fatalf("findings = %q", chinese.Findings)
	}
	if chinese.Error != "exit 1" || chinese.ResultSummary != "结果摘要" {
		t.Fatalf("error=%q summary=%q", chinese.Error, chinese.ResultSummary)
	}
	if chinese.Source != "deploy-hook" || chinese.EventType != "deploy.succeeded" || chinese.Origin != "source" {
		t.Fatalf("trigger = %q/%q/%q", chinese.Source, chinese.EventType, chinese.Origin)
	}
	if chinese.TraceUID != "trace_links" || chinese.Namespace != "default" || chinese.EventsCount != 1 {
		t.Fatalf("trace metadata = %q/%q/%d", chinese.TraceUID, chinese.Namespace, chinese.EventsCount)
	}
	if len(chinese.Artifacts) != 1 || chinese.Artifacts[0].TaskID != "tsk_links" || chinese.Artifacts[0].Namespace != "default" {
		t.Fatalf("artifacts = %+v", chinese.Artifacts)
	}

	built := buildTraceOutcome(traceOutcomeInput{
		Namespace: "default",
		TraceID:   "trace_built",
		Tasks: []*store.Task{trOutTask("tsk_built", "trace_built", func(tk *store.Task) {
			tk.Params = json.RawMessage(`{"repo":"acme/api","issue":1392,"pr":77}`)
		})},
	})
	if len(built.Links) != 2 {
		t.Fatalf("built links = %+v", built.Links)
	}
	if built.Links[0].URL != "https://github.com/acme/api/pull/77" || built.Links[0].Kind != "pr" {
		t.Fatalf("built links[0] = %+v", built.Links[0])
	}
	if built.Links[1].URL != "https://github.com/acme/api/issues/1392" || built.Links[1].Kind != "issue" {
		t.Fatalf("built links[1] = %+v", built.Links[1])
	}

	dedup := buildTraceOutcome(traceOutcomeInput{
		Namespace: "default",
		TraceID:   "trace_dedup",
		Tasks: []*store.Task{trOutTask("tsk_dedup", "trace_dedup", func(tk *store.Task) {
			tk.Params = json.RawMessage(`{"repo":"acme/api","issue":"#1392","pr":"https://github.com/acme/api/pull/77","findings":"https://github.com/acme/api/issues/1392"}`)
		})},
	})
	if len(dedup.Links) != 2 {
		t.Fatalf("dedup links = %+v", dedup.Links)
	}

	adjacent := buildTraceOutcome(traceOutcomeInput{
		Namespace: "default",
		TraceID:   "trace_adjacent",
		Tasks: []*store.Task{trOutTask("tsk_adjacent", "trace_adjacent", func(tk *store.Task) {
			tk.Phase = store.TaskFailed
			tk.Params = json.RawMessage(`{"outcome":"merge_escalate","findings":"见 https://github.com/acme/api/pull/77，需人接手"}`)
		})},
	})
	if len(adjacent.Links) != 1 || adjacent.Links[0].URL != "https://github.com/acme/api/pull/77" {
		t.Fatalf("adjacent links = %+v", adjacent.Links)
	}
}

func TestTraceOutcomePrunedAndEmpty(t *testing.T) {
	pruned := buildTraceOutcome(traceOutcomeInput{
		Namespace: "default",
		TraceID:   "trace_pruned",
		Events: []*store.Event{
			trOutEvent("trace_pruned", store.EventPruneSource, "capability_disabled", `{"reason":"capability_disabled","detail":"目标能力已停用","capability":"run-tests"}`, store.EventReasonPruned),
		},
	})
	if pruned.Kind != "pruned" {
		t.Fatalf("kind = %q", pruned.Kind)
	}
	if pruned.Summary.Code != "pruned" || pruned.Summary.Vars["reason"] != "capability_disabled" {
		t.Fatalf("summary = %+v", pruned.Summary)
	}
	if pruned.ReasonCode != "capability_disabled" || pruned.PrunedCount != 1 || len(pruned.PrunedItems) != 1 {
		t.Fatalf("pruned = %+v / %d / %+v", pruned.ReasonCode, pruned.PrunedCount, pruned.PrunedItems)
	}
	if pruned.PrunedItems[0].Detail != "目标能力已停用" || pruned.PrunedItems[0].Target != "run-tests" {
		t.Fatalf("pruned item = %+v", pruned.PrunedItems[0])
	}
	if len(pruned.PrunedReasons) != 1 || pruned.PrunedReasons[0] != "capability_disabled" {
		t.Fatalf("pruned reasons = %v", pruned.PrunedReasons)
	}
	if pruned.RootCount != 0 || pruned.Counts.Total != 0 || pruned.EventsCount != 1 {
		t.Fatalf("counts = %+v rootCount=%d events=%d", pruned.Counts, pruned.RootCount, pruned.EventsCount)
	}
	if pruned.Links == nil || pruned.Artifacts == nil || pruned.Attention == nil || pruned.Roots == nil {
		t.Fatalf("arrays must be non-nil: %#v", pruned)
	}

	failureFact := buildTraceOutcome(traceOutcomeInput{
		Namespace: "default",
		TraceID:   "trace_failure_fact",
		Events: []*store.Event{
			trOutEvent("trace_failure_fact", store.EventPruneSource, protocol.ReasonTaskFailed, `{"reason":"task_failed","detail":"任务失败"}`, store.EventReasonPruned),
		},
	})
	if failureFact.Kind != "unknown" || failureFact.PrunedCount != 0 {
		t.Fatalf("failure fact must not be prune: kind=%q pruned=%d", failureFact.Kind, failureFact.PrunedCount)
	}

	autoResumed := buildTraceOutcome(traceOutcomeInput{
		Namespace: "default",
		TraceID:   "trace_auto",
		Events: []*store.Event{
			trOutEvent("trace_auto", store.EventPruneSource, protocol.ReasonAutoResumed, `{"reason":"auto_resumed"}`, store.EventReasonPruned),
		},
	})
	if autoResumed.Kind != "unknown" || autoResumed.PrunedCount != 0 {
		t.Fatalf("auto_resumed must not be prune: kind=%q pruned=%d", autoResumed.Kind, autoResumed.PrunedCount)
	}

	empty := buildTraceOutcome(traceOutcomeInput{Namespace: "default", TraceID: "trace_empty"})
	if empty.Kind != "unknown" || empty.Summary.Code != "unknown" || empty.Counts.Total != 0 {
		t.Fatalf("empty = %+v", empty)
	}
	if empty.Links == nil || empty.Artifacts == nil || empty.Attention == nil || empty.Roots == nil || empty.PrunedItems == nil || empty.PrunedReasons == nil {
		t.Fatalf("empty arrays must be non-nil: %#v", empty)
	}
}

func TestTraceOutcomeAggregatesTraceFacts(t *testing.T) {
	trace := buildTraceOutcome(traceOutcomeInput{
		Namespace: "default",
		TraceID:   "trace_agg",
		NowMs:     25000,
		Tasks: []*store.Task{
			trOutTask("tsk_root", "trace_agg", func(tk *store.Task) {
				tk.Phase = store.TaskSucceeded
				tk.Attempt = 1
				tk.MaxAttempts = 3
				tk.StartedAt = trOutSeconds(0)
				tk.FinishedAt = trOutSeconds(5)
			}),
			trOutTask("tsk_fail", "trace_agg", func(tk *store.Task) {
				tk.ParentTaskID = trOutParent("tsk_root")
				tk.Phase = store.TaskFailed
				tk.Attempt = 3
				tk.MaxAttempts = 3
				tk.StartedAt = trOutSeconds(1)
				tk.FinishedAt = trOutSeconds(20)
				tk.Params = json.RawMessage(`{}`)
				tk.Summary = "3 次尝试都失败"
				tk.ResultJSON = json.RawMessage(`{"phase":"failed","reason":"max_attempts_exceeded","summary":"3 次尝试都失败","error":"script_failed ×3","artifacts":[]}`)
				tk.Artifacts = []protocol.TaskArtifact{{Path: "artifacts/tests.txt", SHA256: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}}
			}),
			trOutTask("tsk_wait", "trace_agg", func(tk *store.Task) {
				tk.ParentTaskID = trOutParent("tsk_root")
				tk.Phase = store.TaskPending
				tk.WaitingReason = "retry_backoff"
				tk.Attempt = 1
				tk.MaxAttempts = 3
				tk.StartedAt = nil
				tk.FinishedAt = nil
			}),
			trOutTask("tsk_run", "trace_agg", func(tk *store.Task) {
				tk.ParentTaskID = trOutParent("tsk_root")
				tk.Phase = store.TaskRunning
				tk.Attempt = 1
				tk.MaxAttempts = 3
				tk.StartedAt = trOutSeconds(2)
				tk.FinishedAt = nil
			}),
		},
		Events: []*store.Event{
			trOutEvent("trace_agg", "deploy-hook", "deploy.succeeded", `{}`, store.EventReasonIngested),
			trOutEvent("trace_agg", store.EventPruneSource, "param_schema", `{"reason":"param_schema","detail":"params 不合法","capability":"run-tests"}`, store.EventReasonPruned),
		},
	})
	if trace.Kind != "failed" {
		t.Fatalf("kind = %q", trace.Kind)
	}
	if trace.Summary.Code != "failed" || trace.Summary.Vars["reasonCode"] != "max_attempts_exceeded" {
		t.Fatalf("summary = %+v", trace.Summary)
	}
	if trace.ReasonCode != "max_attempts_exceeded" || trace.TaskID != "tsk_fail" || trace.PrimaryTaskID != "tsk_fail" {
		t.Fatalf("reason=%q task=%q primary=%q", trace.ReasonCode, trace.TaskID, trace.PrimaryTaskID)
	}
	if trace.Source != "deploy-hook" || trace.EventType != "deploy.succeeded" || trace.TraceUID != "trace_agg" {
		t.Fatalf("trigger/trace = %q/%q/%q", trace.Source, trace.EventType, trace.TraceUID)
	}
	if trace.Counts != (outcomeCountsDoc{Total: 4, Succeeded: 1, Failed: 1, Running: 1, Pending: 1, Stopped: 0}) {
		t.Fatalf("counts = %+v", trace.Counts)
	}
	if trace.Attempt == nil || *trace.Attempt != 3 || trace.MaxAttempts == nil || *trace.MaxAttempts != 3 {
		t.Fatalf("attempts = %v/%v", trace.Attempt, trace.MaxAttempts)
	}
	if trace.DurationMs == nil || *trace.DurationMs < 20000 {
		t.Fatalf("durationMs = %v", trace.DurationMs)
	}
	if trace.PrunedCount != 1 || len(trace.PrunedReasons) != 1 || trace.PrunedReasons[0] != "param_schema" {
		t.Fatalf("pruned = %d %v", trace.PrunedCount, trace.PrunedReasons)
	}
	if len(trace.PrunedItems) != 1 || trace.PrunedItems[0].Target != "run-tests" {
		t.Fatalf("prunedItems = %+v", trace.PrunedItems)
	}
	if len(trace.Artifacts) != 1 || trace.Artifacts[0].TaskID != "tsk_fail" {
		t.Fatalf("artifacts = %+v", trace.Artifacts)
	}
	if len(trace.Attention) != 1 || trace.Attention[0].TaskID != "tsk_fail" || trace.Attention[0].Kind != "failed" {
		t.Fatalf("attention = %+v", trace.Attention)
	}
	if len(trace.Roots) != 0 || trace.RootCount != 1 {
		t.Fatalf("roots = %d rootCount=%d", len(trace.Roots), trace.RootCount)
	}
	if trace.Error != "script_failed ×3" || trace.ResultSummary != "3 次尝试都失败" {
		t.Fatalf("error=%q result=%q", trace.Error, trace.ResultSummary)
	}
	if trace.EventsCount != 2 {
		t.Fatalf("eventsCount = %d", trace.EventsCount)
	}
}

func TestTraceOutcomeHandBackUnknownSuccessAndMultiRoot(t *testing.T) {
	handBack := buildTraceOutcome(traceOutcomeInput{
		Namespace: "default",
		TraceID:   "trace_handback",
		Tasks: []*store.Task{
			trOutTask("tsk_a", "trace_handback", func(tk *store.Task) {
				tk.Phase = store.TaskFailed
				tk.Summary = "crash"
				tk.ResultJSON = json.RawMessage(`{"phase":"failed","reason":"script_failed","summary":"crash","error":"exit 1"}`)
			}),
			trOutTask("tsk_b", "trace_handback", func(tk *store.Task) {
				tk.ParentTaskID = trOutParent("tsk_a")
				tk.Phase = store.TaskFailed
				tk.Params = json.RawMessage(`{"outcome":"stuck","findings":"执行体卡住"}`)
				tk.Summary = "crash"
				tk.ResultJSON = json.RawMessage(`{"phase":"failed","reason":"script_failed","summary":"crash","error":"exit 1"}`)
			}),
		},
	})
	if handBack.Kind != "needs_human" || handBack.Summary.Code != "needs_human" || handBack.RawOutcome != "stuck" {
		t.Fatalf("handBack = %q %+v %q", handBack.Kind, handBack.Summary, handBack.RawOutcome)
	}
	if !handBack.NeedsHuman || handBack.Findings != "执行体卡住" {
		t.Fatalf("needsHuman=%v findings=%q", handBack.NeedsHuman, handBack.Findings)
	}
	if len(handBack.Attention) != 2 || handBack.Attention[0].TaskID != "tsk_b" || handBack.Attention[0].Kind != "needs_human" || handBack.Attention[1].TaskID != "tsk_a" {
		t.Fatalf("attention = %+v", handBack.Attention)
	}

	unknown := buildTraceOutcome(traceOutcomeInput{
		Namespace: "default",
		TraceID:   "trace_unknown",
		Tasks: []*store.Task{
			trOutTask("tsk_ok", "trace_unknown", func(tk *store.Task) { tk.Phase = store.TaskSucceeded }),
			trOutTask("tsk_mystery", "trace_unknown", func(tk *store.Task) {
				tk.ParentTaskID = trOutParent("tsk_ok")
				tk.Phase = store.TaskSucceeded
				tk.Params = json.RawMessage(`{"outcome":"mystery_value"}`)
			}),
		},
	})
	if unknown.Kind != "unknown" || !unknown.Unknown || unknown.Summary.Code != "unknown" {
		t.Fatalf("unknown = %q %v %+v", unknown.Kind, unknown.Unknown, unknown.Summary)
	}
	if len(unknown.Attention) != 1 || unknown.Attention[0].TaskID != "tsk_mystery" {
		t.Fatalf("unknown attention = %+v", unknown.Attention)
	}

	success := buildTraceOutcome(traceOutcomeInput{
		Namespace: "default",
		TraceID:   "trace_success",
		Tasks: []*store.Task{
			trOutTask("tsk_s1", "trace_success", func(tk *store.Task) {
				tk.Phase = store.TaskSucceeded
				tk.Artifacts = []protocol.TaskArtifact{{Path: "a.txt", SHA256: "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"}}
			}),
			trOutTask("tsk_s2", "trace_success", func(tk *store.Task) {
				tk.ParentTaskID = trOutParent("tsk_s1")
				tk.Phase = store.TaskSucceeded
			}),
		},
		Events: []*store.Event{
			trOutEvent("trace_success", store.EventPruneSource, "no_match", `{"reason":"no_match","detail":"事件类型不在 match.types"}`, store.EventReasonPruned),
		},
	})
	if success.Kind != "success" || success.Summary.Code != "success_artifacts" || success.Summary.Vars["n"] != "1" {
		t.Fatalf("success = %q %+v", success.Kind, success.Summary)
	}
	if len(success.Artifacts) != 1 || success.PrunedCount != 1 || len(success.Attention) != 0 {
		t.Fatalf("success artifacts=%d pruned=%d attention=%d", len(success.Artifacts), success.PrunedCount, len(success.Attention))
	}

	multi := buildTraceOutcome(traceOutcomeInput{
		Namespace: "default",
		TraceID:   "trace_multi",
		Tasks: []*store.Task{
			trOutTask("tsk_root_fail", "trace_multi", func(tk *store.Task) {
				tk.Phase = store.TaskFailed
				tk.Summary = "失败"
				tk.ResultJSON = json.RawMessage(`{"phase":"failed","reason":"script_failed","summary":"失败","error":"exit 1"}`)
			}),
			trOutTask("tsk_root_ok", "trace_multi", func(tk *store.Task) { tk.Phase = store.TaskSucceeded }),
			trOutTask("tsk_root_ok_child", "trace_multi", func(tk *store.Task) {
				tk.ParentTaskID = trOutParent("tsk_root_ok")
				tk.Phase = store.TaskSucceeded
			}),
			trOutTask("tsk_orphan", "trace_multi", func(tk *store.Task) {
				tk.ParentTaskID = trOutParent("outside_task")
				tk.Phase = store.TaskSucceeded
			}),
		},
	})
	if multi.Kind != "multi" || multi.Summary.Code != "multi" || multi.Summary.Vars["n"] != "3" {
		t.Fatalf("multi = %q %+v", multi.Kind, multi.Summary)
	}
	if len(multi.Roots) != 3 || multi.RootCount != 3 {
		t.Fatalf("roots = %d rootCount=%d", len(multi.Roots), multi.RootCount)
	}
	rootMap := map[string]traceOutcomeRootDoc{}
	for _, root := range multi.Roots {
		rootMap[root.RootTaskID] = root
	}
	if rootMap["tsk_root_fail"].Kind != "failed" || rootMap["tsk_root_ok"].Kind != "success" || rootMap["tsk_orphan"].Kind != "success" {
		t.Fatalf("root kinds = %q %q %q", rootMap["tsk_root_fail"].Kind, rootMap["tsk_root_ok"].Kind, rootMap["tsk_orphan"].Kind)
	}
	if _, exists := rootMap["tsk_root_ok_child"]; exists {
		t.Fatal("child task must stay in its root group")
	}
	if multi.PrimaryTaskID != "tsk_root_fail" || multi.NeedsHuman || len(multi.Attention) != 1 {
		t.Fatalf("multi primary=%q needsHuman=%v attention=%d", multi.PrimaryTaskID, multi.NeedsHuman, len(multi.Attention))
	}
	if rootMap["tsk_root_fail"].RootTaskCapability != "fixer" || rootMap["tsk_root_fail"].RootTaskPhase != "failed" {
		t.Fatalf("root task fields = %+v", rootMap["tsk_root_fail"])
	}

	sameKind := buildTraceOutcome(traceOutcomeInput{
		Namespace: "default",
		TraceID:   "trace_same_kind",
		Tasks: []*store.Task{
			trOutTask("tsk_f1", "trace_same_kind", func(tk *store.Task) {
				tk.Phase = store.TaskFailed
				tk.ResultJSON = json.RawMessage(`{"phase":"failed","reason":"timeout","summary":"t","error":"t"}`)
			}),
			trOutTask("tsk_f2", "trace_same_kind", func(tk *store.Task) {
				tk.Phase = store.TaskFailed
				tk.ResultJSON = json.RawMessage(`{"phase":"failed","reason":"timeout","summary":"t","error":"t"}`)
			}),
		},
	})
	if sameKind.Kind != "multi" || sameKind.Summary.Code != "multi" || sameKind.Summary.Vars["n"] != "2" || len(sameKind.Roots) != 2 {
		t.Fatalf("sameKind = %q %+v roots=%d", sameKind.Kind, sameKind.Summary, len(sameKind.Roots))
	}
	for _, root := range sameKind.Roots {
		if root.Kind != "failed" {
			t.Fatalf("sameKind root kind = %q", root.Kind)
		}
	}
}

func TestTraceOutcomeActivePriorityAndAttention(t *testing.T) {
	active := buildTraceOutcome(traceOutcomeInput{
		Namespace: "default",
		TraceID:   "trace_active",
		Tasks: []*store.Task{
			trOutTask("tsk_root_run", "trace_active", func(tk *store.Task) {
				tk.Phase = store.TaskRunning
				tk.Attempt = 1
				tk.MaxAttempts = 3
			}),
			trOutTask("tsk_child_unknown", "trace_active", func(tk *store.Task) {
				tk.ParentTaskID = trOutParent("tsk_root_run")
				tk.Phase = store.TaskSucceeded
				tk.Params = json.RawMessage(`{"outcome":"mystery_value"}`)
			}),
		},
	})
	if active.Kind != "running" || len(active.Attention) != 1 || active.Attention[0].TaskID != "tsk_child_unknown" {
		t.Fatalf("active = %q attention=%+v", active.Kind, active.Attention)
	}
	waiting := buildTraceOutcome(traceOutcomeInput{
		Namespace: "default",
		TraceID:   "trace_waiting",
		Tasks: []*store.Task{
			trOutTask("tsk_root_wait", "trace_waiting", func(tk *store.Task) {
				tk.Phase = store.TaskPending
				tk.WaitingReason = "retry_backoff"
			}),
			trOutTask("tsk_child_unknown", "trace_waiting", func(tk *store.Task) {
				tk.ParentTaskID = trOutParent("tsk_root_wait")
				tk.Phase = store.TaskSucceeded
				tk.Params = json.RawMessage(`{"outcome":"mystery_value"}`)
			}),
		},
	})
	if waiting.Kind != "pending" || waiting.Summary.Code != "pending" {
		t.Fatalf("waiting = %q %+v", waiting.Kind, waiting.Summary)
	}
	manyTasks := []*store.Task{trOutTask("tsk_many_root", "trace_many", func(tk *store.Task) { tk.Phase = store.TaskSucceeded })}
	for i := 0; i < 6; i++ {
		id := "tsk_many_" + string(rune('0'+i))
		manyTasks = append(manyTasks, trOutTask(id, "trace_many", func(tk *store.Task) {
			tk.ParentTaskID = trOutParent("tsk_many_root")
			tk.Phase = store.TaskFailed
			tk.ResultJSON = json.RawMessage(`{"phase":"failed","reason":"script_failed","summary":"boom","error":"exit 1"}`)
		}))
	}
	many := buildTraceOutcome(traceOutcomeInput{Namespace: "default", TraceID: "trace_many", Tasks: manyTasks})
	if many.Kind != "failed" || len(many.Attention) != 6 {
		t.Fatalf("many = %q attention=%d", many.Kind, len(many.Attention))
	}
}

func TestTraceOutcomeEndpointRealStore(t *testing.T) {
	env := newTaskResEnv(t)
	traceID := "trace_outcome_api"
	base := store.Now() - 50
	env.seedEvent(env.ns, traceID, "github", "push", `{}`, "", base)
	env.seedEvent(env.ns, traceID, store.EventPruneSource, "param_missing",
		`{"reason":"param_missing","detail":"缺少 file","capability":"review"}`, store.EventReasonPruned, base+1)
	started := base
	finished := base + 10
	taskID := env.insertTask(seededTask{
		trace:     traceID,
		phase:     store.TaskFailed,
		attempt:   3,
		capName:   "review",
		params:    `{"outcome":"failure","findings":"PR https://github.com/acme/api/pull/77","repo":"acme/api","issue":1392}`,
		summary:   "脚本失败",
		result:    `{"phase":"failed","reason":"script_failed","summary":"脚本失败","error":"exit 1","artifacts":[]}`,
		startedAt: &started,
		finished:  &finished,
	})
	doc := trWant(t, env.do(http.MethodGet, "/v1/namespaces/"+env.ns+"/traces/"+traceID+"/outcome", nil), http.StatusOK)
	if got := trString(t, doc, "kind"); got != "failed" {
		t.Fatalf("kind = %q", got)
	}
	if got := trString(t, doc, "summary", "code"); got != "failed" {
		t.Fatalf("summary.code = %q", got)
	}
	if got := trString(t, doc, "summary", "vars", "reasonCode"); got != "script_failed" {
		t.Fatalf("summary.vars.reasonCode = %q", got)
	}
	if got := trString(t, doc, "reasonCode"); got != "script_failed" {
		t.Fatalf("reasonCode = %q", got)
	}
	if got := trString(t, doc, "rawOutcome"); got != "failure" {
		t.Fatalf("rawOutcome = %q", got)
	}
	if got := trString(t, doc, "taskId"); got != taskID {
		t.Fatalf("taskId = %q, want %q", got, taskID)
	}
	if got := trString(t, doc, "namespace"); got != env.nsSlug {
		t.Fatalf("namespace = %q, want %q", got, env.nsSlug)
	}
	if got := trString(t, doc, "traceUID"); got != traceID {
		t.Fatalf("traceUID = %q", got)
	}
	if got := trNumber(t, doc, "attempt"); got != 3 {
		t.Fatalf("attempt = %v", got)
	}
	if got := trNumber(t, doc, "maxAttempts"); got != 3 {
		t.Fatalf("maxAttempts = %v", got)
	}
	if got := trNumber(t, doc, "durationMs"); got != 10000 {
		t.Fatalf("durationMs = %v", got)
	}
	if got := trString(t, doc, "error"); got != "exit 1" {
		t.Fatalf("error = %q", got)
	}
	if got := trString(t, doc, "resultSummary"); got != "脚本失败" {
		t.Fatalf("resultSummary = %q", got)
	}
	if got := trString(t, doc, "findings"); got != "PR https://github.com/acme/api/pull/77" {
		t.Fatalf("findings = %q", got)
	}
	if got := trString(t, doc, "source"); got != "github" {
		t.Fatalf("source = %q", got)
	}
	if got := trString(t, doc, "eventType"); got != "push" {
		t.Fatalf("eventType = %q", got)
	}
	if got := trNumber(t, doc, "eventsCount"); got != 2 {
		t.Fatalf("eventsCount = %v", got)
	}
	if got := trNumber(t, doc, "prunedCount"); got != 1 {
		t.Fatalf("prunedCount = %v", got)
	}
	prunedItems := trArray(t, doc, "prunedItems")
	if len(prunedItems) != 1 {
		t.Fatalf("prunedItems = %v", prunedItems)
	}
	item := prunedItems[0].(map[string]any)
	if trString(t, item, "code") != "param_missing" || trString(t, item, "detail") != "缺少 file" || trString(t, item, "target") != "review" {
		t.Fatalf("pruned item = %v", item)
	}
	links := trArray(t, doc, "links")
	if len(links) != 2 {
		t.Fatalf("links = %v", links)
	}
	linkMap := map[string]string{}
	for _, raw := range links {
		link := raw.(map[string]any)
		linkMap[trString(t, link, "url")] = trString(t, link, "kind")
	}
	if linkMap["https://github.com/acme/api/pull/77"] != "pr" || linkMap["https://github.com/acme/api/issues/1392"] != "issue" {
		t.Fatalf("link map = %v", linkMap)
	}
	attention := trArray(t, doc, "attention")
	if len(attention) != 1 || trString(t, attention[0].(map[string]any), "taskId") != taskID {
		t.Fatalf("attention = %v", attention)
	}
	if got := trArray(t, doc, "roots"); len(got) != 0 {
		t.Fatalf("roots = %v", got)
	}
	if got := trArray(t, doc, "artifacts"); len(got) != 0 {
		t.Fatalf("artifacts = %v", got)
	}
	if got := trNumber(t, doc, "rootCount"); got != 1 {
		t.Fatalf("rootCount = %v", got)
	}

	trReason(t, env.do(http.MethodGet, "/v1/namespaces/"+env.ns+"/traces/trace_missing/outcome", nil),
		http.StatusNotFound, reasonNotFound)
}
