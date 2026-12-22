package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/store"
)

func outcomeTaskBase(id, phase string) *store.Task {
	return &store.Task{
		ID:            id,
		NamespaceID:   "ns_test",
		TraceID:       "trace_test",
		CapabilityID:  "capv_test",
		Capability:    "review",
		Version:       1,
		Digest:        "sha256:test",
		Params:        json.RawMessage(`{}`),
		Phase:         phase,
		Attempt:       1,
		MaxAttempts:   3,
		CreatedAt:     900,
		Summary:       "",
		Artifacts:     nil,
		ResultJSON:    nil,
		StartedAt:     nil,
		FinishedAt:    nil,
		WaitingReason: "",
	}
}

func outcomeTaskJSON(t *testing.T, doc taskOutcomeDoc) map[string]any {
	t.Helper()
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal outcome: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal outcome: %v", err)
	}
	return out
}

func outcomeWithError(t *store.Task, reason, message string) *store.Task {
	raw, _ := json.Marshal(map[string]string{
		"phase":  t.Phase,
		"reason": reason,
		"error":  message,
	})
	t.ResultJSON = raw
	return t
}

func outcomeInt64Ptr(v int64) *int64 { return &v }

func TestOutcomeTaskVectors(t *testing.T) {
	traceUID := "trace_test"
	t.Run("success with artifacts and links", func(t *testing.T) {
		task := outcomeTaskBase("tsk_art", store.TaskSucceeded)
		task.Params = json.RawMessage(`{"pr":"https://github.com/acme/api/pull/77"}`)
		task.Artifacts = []protocol.TaskArtifact{{Path: "artifacts/report.md", SHA256: strings.Repeat("a", 64)}}
		task.Summary = "已生成报告 https://github.com/acme/api/issues/1392"
		doc := outcomeForTask(task, "default", 1, 2000)
		if doc.Kind != "success" || doc.Tone != "success" || doc.NeedsHuman || doc.Unknown {
			t.Fatalf("unexpected kind/tone: %+v", doc.taskOutcomeCore)
		}
		if doc.Summary.Kind != "success_artifacts" || doc.Summary.Artifacts != 1 {
			t.Fatalf("summary = %+v, want success_artifacts/1", doc.Summary)
		}
		if doc.ArtifactsCount != 1 || len(doc.Artifacts) != 1 {
			t.Fatalf("artifactsCount=%d len=%d, want 1", doc.ArtifactsCount, len(doc.Artifacts))
		}
		if doc.Artifacts[0].Href != "/v1/namespaces/default/tasks/tsk_art/artifacts/"+strings.Repeat("a", 64) {
			t.Fatalf("artifact href = %q", doc.Artifacts[0].Href)
		}
		if len(doc.Links) != 2 {
			t.Fatalf("links = %+v, want 2", doc.Links)
		}
		if doc.Links[0].Kind != "pr" || doc.Links[0].Number != "77" || doc.Links[0].URL != "https://github.com/acme/api/pull/77" {
			t.Fatalf("link[0] = %+v", doc.Links[0])
		}
		if doc.Links[1].Kind != "issue" || doc.Links[1].Number != "1392" {
			t.Fatalf("link[1] = %+v", doc.Links[1])
		}
		if doc.Detail != task.Summary || doc.ResultSummary != task.Summary {
			t.Fatalf("detail/resultSummary = %q/%q", doc.Detail, doc.ResultSummary)
		}
		if !doc.IsTaskOutcome || doc.RootCount != 1 || doc.PrimaryTaskID != "tsk_art" {
			t.Fatalf("unexpected task outcome markers: %+v", doc.taskOutcomeCore)
		}
		if doc.TraceUID != traceUID || doc.Namespace != "default" || doc.Phase != "succeeded" {
			t.Fatalf("unexpected trace/ns/phase: %q %q %q", doc.TraceUID, doc.Namespace, doc.Phase)
		}
		if doc.Counts.Total != 1 || doc.Counts.Succeeded != 1 {
			t.Fatalf("counts = %+v", doc.Counts)
		}
	})
	t.Run("success without artifacts", func(t *testing.T) {
		task := outcomeTaskBase("tsk_ok", store.TaskSucceeded)
		task.StartedAt = outcomeInt64Ptr(1000)
		task.FinishedAt = outcomeInt64Ptr(1004)
		doc := outcomeForTask(task, "default", 1, 2000)
		if doc.Kind != "success" || doc.Summary.Kind != "success" || doc.NeedsHuman || doc.Unknown {
			t.Fatalf("unexpected: %+v", doc.taskOutcomeCore)
		}
		if doc.DurationMs == nil || *doc.DurationMs != 4000 {
			t.Fatalf("durationMs = %v, want 4000", doc.DurationMs)
		}
		if doc.Attempt == nil || *doc.Attempt != 1 || doc.MaxAttempts == nil || *doc.MaxAttempts != 3 {
			t.Fatalf("attempt = %v/%v", doc.Attempt, doc.MaxAttempts)
		}
	})
	t.Run("human outcomes become needs_human", func(t *testing.T) {
		findings := "review 已通过，合并门禁红，需要人接手；PR https://github.com/acme/api/pull/77"
		for _, value := range []string{"merge_escalate", "escalate", "stuck", "interrupted", "not_green", "conflict"} {
			task := outcomeTaskBase("tsk_"+value, store.TaskFailed)
			task.Params = json.RawMessage(`{"outcome":"` + value + `","findings":"` + findings + `","repo":"acme/api"}`)
			task.Summary = "脚本执行失败"
			outcomeWithError(task, "script_failed", "脚本退出码 1")
			doc := outcomeForTask(task, "default", 1, 2000)
			if doc.Kind != "needs_human" || doc.Tone != "warn" || !doc.NeedsHuman || doc.Unknown {
				t.Fatalf("%s: kind=%s tone=%s needsHuman=%v", value, doc.Kind, doc.Tone, doc.NeedsHuman)
			}
			if doc.Summary.Kind != "value" || doc.Summary.Value != value {
				t.Fatalf("%s: summary = %+v", value, doc.Summary)
			}
			if doc.Findings != findings || doc.Error != "脚本退出码 1" || doc.ReasonCode != "script_failed" {
				t.Fatalf("%s: findings/error/reason = %q %q %q", value, doc.Findings, doc.Error, doc.ReasonCode)
			}
			if len(doc.Links) != 1 || doc.Links[0].Kind != "pr" || doc.Links[0].URL != "https://github.com/acme/api/pull/77" {
				t.Fatalf("%s: links = %+v", value, doc.Links)
			}
		}
	})
	t.Run("failed outcome values stay failed", func(t *testing.T) {
		for _, value := range []string{"failure", "invalid"} {
			task := outcomeTaskBase("tsk_"+value, store.TaskFailed)
			task.Params = json.RawMessage(`{"outcome":"` + value + `","findings":"agent 没写裁决文件"}`)
			outcomeWithError(task, "script_failed", "exit 1")
			doc := outcomeForTask(task, "default", 1, 2000)
			if doc.Kind != "failed" || doc.Tone != "error" || doc.Summary.Kind != "failed" || doc.Summary.Value != value || doc.Summary.Reason != "script_failed" {
				t.Fatalf("%s: %+v", value, doc.taskOutcomeCore)
			}
			if doc.RawOutcome != value {
				t.Fatalf("%s: rawOutcome = %q", value, doc.RawOutcome)
			}
		}
	})
	t.Run("success outcome values", func(t *testing.T) {
		for _, value := range []string{"approved", "clean", "valid", "covered", "closed", "noop", "released"} {
			okTask := outcomeTaskBase("tsk_"+value, store.TaskSucceeded)
			okTask.Params = json.RawMessage(`{"outcome":"` + value + `"}`)
			ok := outcomeForTask(okTask, "default", 1, 2000)
			if ok.Kind != "success" || ok.Summary.Kind != "value" || ok.Summary.Value != value {
				t.Fatalf("%s ok: %+v", value, ok.taskOutcomeCore)
			}
			failTask := outcomeTaskBase("tsk_"+value+"_f", store.TaskFailed)
			failTask.Params = json.RawMessage(`{"outcome":"` + value + `","findings":"review 通过但派发 merge 失败"}`)
			outcomeWithError(failTask, "script_failed", "脚本退出码 1")
			failed := outcomeForTask(failTask, "default", 1, 2000)
			if failed.Kind != "failed" || failed.Tone != "error" || failed.Summary.Kind != "failed" || failed.Summary.Value != value || failed.Summary.Reason != "script_failed" {
				t.Fatalf("%s failed: %+v", value, failed.taskOutcomeCore)
			}
			if failed.RawOutcome != value {
				t.Fatalf("%s failed: rawOutcome = %q", value, failed.RawOutcome)
			}
		}
	})
	t.Run("unknown outcome value", func(t *testing.T) {
		task := outcomeTaskBase("tsk_mystery", store.TaskSucceeded)
		task.Params = json.RawMessage(`{"outcome":"mystery_value"}`)
		doc := outcomeForTask(task, "default", 1, 2000)
		if doc.Kind != "unknown" || !doc.Unknown || doc.NeedsHuman || doc.Summary.Kind != "unknown" || doc.RawOutcome != "mystery_value" {
			t.Fatalf("unexpected: %+v", doc.taskOutcomeCore)
		}
	})
	t.Run("failure reasons", func(t *testing.T) {
		for _, reason := range []string{"script_failed", "timeout", "no_progress", "artifact_export_invalid", "max_attempts_exceeded"} {
			task := outcomeTaskBase("tsk_"+reason, store.TaskFailed)
			task.Summary = "失败"
			outcomeWithError(task, reason, "boom")
			doc := outcomeForTask(task, "default", 1, 2000)
			if doc.Kind != "failed" || doc.Tone != "error" || doc.ReasonCode != reason || doc.Summary.Kind != "failed" || doc.Summary.Reason != reason {
				t.Fatalf("%s: %+v", reason, doc.taskOutcomeCore)
			}
		}
	})
	t.Run("failed without reason", func(t *testing.T) {
		task := outcomeTaskBase("tsk_noreason", store.TaskFailed)
		doc := outcomeForTask(task, "default", 1, 2000)
		if doc.Kind != "failed" || doc.Summary.Kind != "failed_no_reason" || doc.Summary.Reason != "" {
			t.Fatalf("unexpected: %+v", doc.taskOutcomeCore)
		}
	})
	t.Run("pending", func(t *testing.T) {
		waitTask := outcomeTaskBase("tsk_wait", store.TaskPending)
		waitTask.WaitingReason = "retry_backoff"
		waitTask.Attempt = 2
		wait := outcomeForTask(waitTask, "default", 1, 2000)
		if wait.Kind != "pending" || wait.Tone != "warn" || wait.Summary.Kind != "pending" || wait.Summary.Reason != "retry_backoff" {
			t.Fatalf("unexpected: %+v", wait.taskOutcomeCore)
		}
		plainTask := outcomeTaskBase("tsk_wait_plain", store.TaskPending)
		plain := outcomeForTask(plainTask, "default", 1, 2000)
		if plain.Kind != "pending" || plain.Summary.Kind != "pending_plain" {
			t.Fatalf("unexpected: %+v", plain.taskOutcomeCore)
		}
	})
	t.Run("running", func(t *testing.T) {
		task := outcomeTaskBase("tsk_run", store.TaskRunning)
		task.Attempt = 2
		task.MaxAttempts = 3
		task.StartedAt = outcomeInt64Ptr(1000)
		doc := outcomeForTask(task, "default", 1, 1005)
		if doc.Kind != "running" || doc.Tone != "info" || doc.Summary.Kind != "running" {
			t.Fatalf("unexpected: %+v", doc.taskOutcomeCore)
		}
		if doc.Summary.Attempt == nil || *doc.Summary.Attempt != 2 || doc.Summary.MaxAttempts == nil || *doc.Summary.MaxAttempts != 3 {
			t.Fatalf("summary attempts = %v/%v", doc.Summary.Attempt, doc.Summary.MaxAttempts)
		}
		if doc.DurationMs == nil || *doc.DurationMs != 5000 {
			t.Fatalf("durationMs = %v, want 5000", doc.DurationMs)
		}
		plainTask := outcomeTaskBase("tsk_run_plain", store.TaskRunning)
		plainTask.Attempt = 0
		plainTask.MaxAttempts = 0
		plain := outcomeForTask(plainTask, "default", 2, 2000)
		if plain.Kind != "running" || plain.Summary.Kind != "running_plain" || plain.Attempt == nil || *plain.Attempt != 2 {
			t.Fatalf("unexpected: %+v", plain.taskOutcomeCore)
		}
		if plain.MaxAttempts != nil {
			t.Fatalf("maxAttempts = %v, want nil", plain.MaxAttempts)
		}
	})
	t.Run("active task with outcome value stays running", func(t *testing.T) {
		task := outcomeTaskBase("tsk_active", store.TaskRunning)
		task.Params = json.RawMessage(`{"outcome":"merge_escalate"}`)
		task.Attempt = 1
		task.MaxAttempts = 2
		doc := outcomeForTask(task, "default", 1, 2000)
		if doc.Kind != "running" {
			t.Fatalf("kind = %s, want running", doc.Kind)
		}
	})
	t.Run("stopped phases", func(t *testing.T) {
		for _, phase := range []string{store.TaskCancelled, store.TaskAbandoned} {
			task := outcomeTaskBase("tsk_"+phase, phase)
			task.Params = json.RawMessage(`{"outcome":"approved"}`)
			doc := outcomeForTask(task, "default", 1, 2000)
			if doc.Kind != "stopped" || doc.Tone != "neutral" || doc.Summary.Kind != "stopped" || doc.Summary.Phase != phase {
				t.Fatalf("%s: %+v", phase, doc.taskOutcomeCore)
			}
			if doc.Counts.Stopped != 1 {
				t.Fatalf("%s: counts = %+v", phase, doc.Counts)
			}
		}
	})
	t.Run("full-width punctuation and repo links", func(t *testing.T) {
		task := outcomeTaskBase("tsk_cn", store.TaskFailed)
		task.Params = json.RawMessage(`{"outcome":"merge_escalate","findings":"详见 https://github.com/acme/api/pull/77，或 https://github.com/acme/api/issues/1392。需要人接手；报告 https://example.com/reports/42。"}`)
		outcomeWithError(task, "script_failed", "exit 1")
		doc := outcomeForTask(task, "default", 1, 2000)
		if len(doc.Links) != 3 {
			t.Fatalf("links = %+v, want 3", doc.Links)
		}
		wantURLs := []string{
			"https://github.com/acme/api/pull/77",
			"https://github.com/acme/api/issues/1392",
			"https://example.com/reports/42",
		}
		wantKinds := []string{"pr", "issue", "link"}
		wantNumbers := []string{"77", "1392", ""}
		for i := range wantURLs {
			if doc.Links[i].URL != wantURLs[i] || doc.Links[i].Kind != wantKinds[i] || doc.Links[i].Number != wantNumbers[i] {
				t.Fatalf("link[%d] = %+v, want url=%s kind=%s number=%s", i, doc.Links[i], wantURLs[i], wantKinds[i], wantNumbers[i])
			}
		}
		adjacent := outcomeTaskBase("tsk_adj", store.TaskFailed)
		adjacent.Params = json.RawMessage(`{"outcome":"merge_escalate","findings":"见 https://github.com/acme/api/pull/77，需人接手"}`)
		adj := outcomeForTask(adjacent, "default", 1, 2000)
		if len(adj.Links) != 1 || adj.Links[0].URL != "https://github.com/acme/api/pull/77" {
			t.Fatalf("adjacent links = %+v", adj.Links)
		}
		built := outcomeTaskBase("tsk_built", store.TaskSucceeded)
		built.Params = json.RawMessage(`{"repo":"acme/api","issue":1392,"pr":77}`)
		builtDoc := outcomeForTask(built, "default", 1, 2000)
		if len(builtDoc.Links) != 2 || builtDoc.Links[0].URL != "https://github.com/acme/api/pull/77" || builtDoc.Links[1].URL != "https://github.com/acme/api/issues/1392" {
			t.Fatalf("built links = %+v", builtDoc.Links)
		}
		if builtDoc.Links[0].Kind != "pr" || builtDoc.Links[1].Kind != "issue" {
			t.Fatalf("built link kinds = %+v", builtDoc.Links)
		}
		dedup := outcomeTaskBase("tsk_dedup", store.TaskSucceeded)
		dedup.Params = json.RawMessage(`{"repo":"acme/api","issue":"#1392","pr":"https://github.com/acme/api/pull/77","findings":"https://github.com/acme/api/issues/1392"}`)
		dedupDoc := outcomeForTask(dedup, "default", 1, 2000)
		if len(dedupDoc.Links) != 2 {
			t.Fatalf("dedup links = %+v", dedupDoc.Links)
		}
	})
	t.Run("nil task and malformed params do not panic", func(t *testing.T) {
		doc := outcomeForTask(nil, "default", 1, 2000)
		if doc.Kind != "unknown" || !doc.Unknown {
			t.Fatalf("nil task outcome = %+v", doc.taskOutcomeCore)
		}
		for _, params := range []string{`{bad`, `[]`, `"x"`, `null`} {
			task := outcomeTaskBase("tsk_bad", store.TaskSucceeded)
			task.Params = json.RawMessage(params)
			got := outcomeForTask(task, "default", 1, 2000)
			if got.Kind != "success" {
				t.Fatalf("params=%s outcome=%+v", params, got.taskOutcomeCore)
			}
		}
	})
	t.Run("json fields and empty arrays are stable", func(t *testing.T) {
		doc := outcomeForTask(outcomeTaskBase("tsk_json", store.TaskSucceeded), "default", 1, 2000)
		raw, err := json.Marshal(doc)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		text := string(raw)
		for _, want := range []string{`"links":[]`, `"artifacts":[]`, `"prunedReasons":[]`, `"prunedItems":[]`, `"attention":[]`, `"roots":[]`, `"parts":[]`, `"attempt":`, `"durationMs":`} {
			if !strings.Contains(text, want) {
				t.Fatalf("json missing %s: %s", want, text)
			}
		}
		fields := outcomeTaskJSON(t, doc)
		for _, key := range []string{"kind", "tone", "summary", "detail", "findings", "error", "resultSummary", "rawOutcome", "reasonCode", "links", "artifacts", "artifactsCount", "prunedCount", "prunedReasons", "prunedItems", "taskId", "namespace", "capability", "phase", "traceUID", "attempt", "maxAttempts", "durationMs", "counts", "eventsCount", "source", "eventType", "origin", "attention", "rootCount", "needsHuman", "unknown", "primaryTaskId", "isTaskOutcome", "rootTaskId", "rootTaskCapability", "rootTaskPhase", "roots"} {
			if _, ok := fields[key]; !ok {
				t.Fatalf("json missing key %q: %s", key, text)
			}
		}
	})
}

func TestOutcomeTraceVectors(t *testing.T) {
	t.Run("aggregate trace with failure, pruning and trigger", func(t *testing.T) {
		root := outcomeTaskBase("tsk_root", store.TaskSucceeded)
		root.StartedAt = outcomeInt64Ptr(1000)
		root.FinishedAt = outcomeInt64Ptr(1005)
		fail := outcomeTaskBase("tsk_fail", store.TaskFailed)
		parent := "tsk_root"
		fail.ParentTaskID = &parent
		fail.Attempt = 3
		fail.MaxAttempts = 3
		fail.Summary = "3 次尝试都失败"
		fail.Artifacts = []protocol.TaskArtifact{{Path: "artifacts/tests.txt", SHA256: strings.Repeat("b", 64)}}
		outcomeWithError(fail, "max_attempts_exceeded", "script_failed ×3")
		fail.StartedAt = outcomeInt64Ptr(1001)
		fail.FinishedAt = outcomeInt64Ptr(1020)
		wait := outcomeTaskBase("tsk_wait", store.TaskPending)
		wait.ParentTaskID = &parent
		wait.WaitingReason = "retry_backoff"
		wait.Attempt = 0
		run := outcomeTaskBase("tsk_run", store.TaskRunning)
		run.ParentTaskID = &parent
		run.StartedAt = outcomeInt64Ptr(1002)
		events := []*store.Event{
			{ID: "evt_source", NamespaceID: "ns_test", TraceID: "trace_agg", Source: "deploy-hook", Origin: store.EventOriginSource, Type: "deploy.succeeded", Reason: store.EventReasonIngested, Payload: json.RawMessage(`{}`)},
			{ID: "evt_prune", NamespaceID: "ns_test", TraceID: "trace_agg", Source: store.EventPruneSource, Origin: store.EventOriginSource, Type: "param_schema", Reason: store.EventReasonPruned, Payload: json.RawMessage(`{"reason":"param_schema","detail":"params 不合法","capability":"fixer"}`)},
		}
		doc := outcomeForTrace([]*store.Task{root, fail, wait, run}, events, "default", "trace_agg", nil, 1030)
		if doc.Kind != "failed" || doc.Tone != "error" {
			t.Fatalf("kind/tone = %s/%s", doc.Kind, doc.Tone)
		}
		if doc.Summary.Kind != "failed" || doc.Summary.Reason != "max_attempts_exceeded" {
			t.Fatalf("summary = %+v", doc.Summary)
		}
		if doc.Source != "deploy-hook" || doc.EventType != "deploy.succeeded" || doc.Origin != store.EventOriginSource {
			t.Fatalf("trigger = %q/%q/%q", doc.Source, doc.EventType, doc.Origin)
		}
		if doc.TraceUID != "trace_agg" || doc.Namespace != "default" || doc.EventsCount != 2 {
			t.Fatalf("trace/ns/events = %q/%q/%d", doc.TraceUID, doc.Namespace, doc.EventsCount)
		}
		if doc.Counts.Total != 4 || doc.Counts.Succeeded != 1 || doc.Counts.Failed != 1 || doc.Counts.Running != 1 || doc.Counts.Pending != 1 || doc.Counts.Stopped != 0 {
			t.Fatalf("counts = %+v", doc.Counts)
		}
		if doc.Attempt == nil || *doc.Attempt != 3 || doc.MaxAttempts == nil || *doc.MaxAttempts != 3 {
			t.Fatalf("attempt = %v/%v", doc.Attempt, doc.MaxAttempts)
		}
		if doc.DurationMs == nil || *doc.DurationMs != 30000 {
			t.Fatalf("durationMs = %v, want 30000", doc.DurationMs)
		}
		if doc.PrunedCount != 1 || len(doc.PrunedReasons) != 1 || doc.PrunedReasons[0] != "param_schema" {
			t.Fatalf("pruned = %d/%v", doc.PrunedCount, doc.PrunedReasons)
		}
		if len(doc.PrunedItems) != 1 || doc.PrunedItems[0].Code != "param_schema" || doc.PrunedItems[0].Detail != "params 不合法" || doc.PrunedItems[0].Target != "fixer" {
			t.Fatalf("prunedItems = %+v", doc.PrunedItems)
		}
		if len(doc.Artifacts) != 1 || doc.Artifacts[0].TaskID != "tsk_fail" || doc.Artifacts[0].Href == "" {
			t.Fatalf("artifacts = %+v", doc.Artifacts)
		}
		if len(doc.Attention) != 1 || doc.Attention[0].TaskID != "tsk_fail" || doc.Attention[0].Kind != "failed" {
			t.Fatalf("attention = %+v", doc.Attention)
		}
		if doc.PrimaryTaskID != "tsk_fail" || len(doc.Roots) != 0 || doc.RootCount != 1 || doc.NeedsHuman || doc.Unknown || doc.IsTaskOutcome {
			t.Fatalf("markers: primary=%q roots=%d rootCount=%d needsHuman=%v unknown=%v isTask=%v", doc.PrimaryTaskID, len(doc.Roots), doc.RootCount, doc.NeedsHuman, doc.Unknown, doc.IsTaskOutcome)
		}
		if doc.Detail != "script_failed ×3" || doc.ResultSummary != "3 次尝试都失败" {
			t.Fatalf("detail/resultSummary = %q/%q", doc.Detail, doc.ResultSummary)
		}
	})
	t.Run("hand-back trace with failing root and child escalation", func(t *testing.T) {
		rootTask := outcomeTaskBase("tsk_a", store.TaskFailed)
		rootTask.Summary = "crash"
		outcomeWithError(rootTask, "script_failed", "exit 1")
		child := outcomeTaskBase("tsk_b", store.TaskFailed)
		parent := "tsk_a"
		child.ParentTaskID = &parent
		child.Params = json.RawMessage(`{"outcome":"stuck","findings":"执行体卡住"}`)
		child.Summary = "crash"
		outcomeWithError(child, "script_failed", "exit 1")
		doc := outcomeForTrace([]*store.Task{rootTask, child}, nil, "default", "trace_hb", nil, 2000)
		if doc.Kind != "needs_human" || doc.Summary.Kind != "value" || doc.Summary.Value != "stuck" || !doc.NeedsHuman {
			t.Fatalf("unexpected: %+v", doc.taskOutcomeCore)
		}
		if len(doc.Attention) != 2 || doc.Attention[0].TaskID != "tsk_b" || doc.Attention[1].TaskID != "tsk_a" {
			t.Fatalf("attention = %+v", doc.Attention)
		}
		if doc.Attention[0].Kind != "needs_human" || doc.Attention[0].Summary.Value != "stuck" {
			t.Fatalf("attention[0] = %+v", doc.Attention[0])
		}
	})
	t.Run("unknown trace", func(t *testing.T) {
		okTask := outcomeTaskBase("tsk_ok", store.TaskSucceeded)
		mystery := outcomeTaskBase("tsk_mystery", store.TaskSucceeded)
		parent := "tsk_ok"
		mystery.ParentTaskID = &parent
		mystery.Params = json.RawMessage(`{"outcome":"mystery_value"}`)
		doc := outcomeForTrace([]*store.Task{okTask, mystery}, nil, "default", "trace_unknown", nil, 2000)
		if doc.Kind != "unknown" || !doc.Unknown || doc.Summary.Kind != "unknown" {
			t.Fatalf("unexpected: %+v", doc.taskOutcomeCore)
		}
		if len(doc.Attention) != 1 || doc.Attention[0].TaskID != "tsk_mystery" || doc.Attention[0].Kind != "unknown" {
			t.Fatalf("attention = %+v", doc.Attention)
		}
	})
	t.Run("success trace with artifacts and pruning", func(t *testing.T) {
		s1 := outcomeTaskBase("tsk_s1", store.TaskSucceeded)
		s1.Artifacts = []protocol.TaskArtifact{{Path: "a.txt", SHA256: strings.Repeat("c", 64)}}
		s2 := outcomeTaskBase("tsk_s2", store.TaskSucceeded)
		parent := "tsk_s1"
		s2.ParentTaskID = &parent
		events := []*store.Event{{ID: "evt_p", NamespaceID: "ns_test", TraceID: "trace_ok", Source: store.EventPruneSource, Type: "no_match", Reason: store.EventReasonPruned, Payload: json.RawMessage(`{"reason":"no_match","detail":"事件类型不在 match.types"}`)}}
		doc := outcomeForTrace([]*store.Task{s1, s2}, events, "default", "trace_ok", nil, 2000)
		if doc.Kind != "success" || doc.Summary.Kind != "success_artifacts" || doc.Summary.Artifacts != 1 {
			t.Fatalf("unexpected: %+v", doc.taskOutcomeCore)
		}
		if doc.ArtifactsCount != 1 || doc.PrunedCount != 1 || len(doc.Attention) != 0 {
			t.Fatalf("artifactsCount=%d pruned=%d attention=%d", doc.ArtifactsCount, doc.PrunedCount, len(doc.Attention))
		}
	})
	t.Run("multi-root aggregation", func(t *testing.T) {
		rootFail := outcomeTaskBase("tsk_root_fail", store.TaskFailed)
		rootFail.Summary = "失败"
		outcomeWithError(rootFail, "script_failed", "exit 1")
		rootOK := outcomeTaskBase("tsk_root_ok", store.TaskSucceeded)
		child := outcomeTaskBase("tsk_root_ok_child", store.TaskSucceeded)
		parent := "tsk_root_ok"
		child.ParentTaskID = &parent
		outside := "outside_task"
		orphan := outcomeTaskBase("tsk_orphan", store.TaskSucceeded)
		orphan.ParentTaskID = &outside
		doc := outcomeForTrace([]*store.Task{rootFail, rootOK, child, orphan}, nil, "default", "trace_multi", nil, 2000)
		if doc.Kind != "multi" || doc.Tone != "error" || doc.Summary.Kind != "multi" || doc.Summary.RootCount != 3 {
			t.Fatalf("unexpected: %+v", doc.taskOutcomeCore)
		}
		if len(doc.Summary.Parts) != 2 || doc.Summary.Parts[0].Kind != "failed" || doc.Summary.Parts[0].Count != 1 || doc.Summary.Parts[1].Kind != "success" || doc.Summary.Parts[1].Count != 2 {
			t.Fatalf("parts = %+v", doc.Summary.Parts)
		}
		if len(doc.Roots) != 3 || doc.RootCount != 3 {
			t.Fatalf("roots = %d rootCount = %d", len(doc.Roots), doc.RootCount)
		}
		byRoot := map[string]taskOutcomeRoot{}
		for _, r := range doc.Roots {
			byRoot[r.RootTaskID] = r
		}
		if byRoot["tsk_root_fail"].Kind != "failed" || byRoot["tsk_root_ok"].Kind != "success" || byRoot["tsk_orphan"].Kind != "success" {
			t.Fatalf("root kinds = %+v", byRoot)
		}
		if _, ok := byRoot["tsk_root_ok_child"]; ok {
			t.Fatalf("child task must not be a root")
		}
		if doc.PrimaryTaskID != "tsk_root_fail" || doc.NeedsHuman || doc.Unknown {
			t.Fatalf("markers: primary=%q needsHuman=%v unknown=%v", doc.PrimaryTaskID, doc.NeedsHuman, doc.Unknown)
		}
		if len(doc.Attention) != 1 || doc.Attention[0].TaskID != "tsk_root_fail" {
			t.Fatalf("attention = %+v", doc.Attention)
		}
		if doc.Counts.Total != 4 || doc.Counts.Failed != 1 || doc.Counts.Succeeded != 3 {
			t.Fatalf("counts = %+v", doc.Counts)
		}
	})
	t.Run("multi-root with same kind", func(t *testing.T) {
		f1 := outcomeTaskBase("tsk_f1", store.TaskFailed)
		f1.Summary = "boom"
		outcomeWithError(f1, "timeout", "t")
		f2 := outcomeTaskBase("tsk_f2", store.TaskFailed)
		f2.Summary = "boom"
		outcomeWithError(f2, "timeout", "t")
		doc := outcomeForTrace([]*store.Task{f1, f2}, nil, "default", "trace_same", nil, 2000)
		if doc.Kind != "multi" || doc.Summary.Kind != "multi" {
			t.Fatalf("unexpected: %+v", doc.taskOutcomeCore)
		}
		if len(doc.Summary.Parts) != 1 || doc.Summary.Parts[0].Kind != "failed" || doc.Summary.Parts[0].Count != 2 {
			t.Fatalf("parts = %+v", doc.Summary.Parts)
		}
		if len(doc.Roots) != 2 || doc.Roots[0].Kind != "failed" || doc.Roots[1].Kind != "failed" {
			t.Fatalf("roots = %+v", doc.Roots)
		}
	})
	t.Run("running and pending outrank unknown children in kind", func(t *testing.T) {
		rootRun := outcomeTaskBase("tsk_root_run", store.TaskRunning)
		childUnknown := outcomeTaskBase("tsk_child_unknown", store.TaskSucceeded)
		parent := "tsk_root_run"
		childUnknown.ParentTaskID = &parent
		childUnknown.Params = json.RawMessage(`{"outcome":"mystery_value"}`)
		active := outcomeForTrace([]*store.Task{rootRun, childUnknown}, nil, "default", "trace_active", nil, 2000)
		if active.Kind != "running" || active.Tone != "info" {
			t.Fatalf("active kind = %s tone = %s", active.Kind, active.Tone)
		}
		if len(active.Attention) != 1 || active.Attention[0].TaskID != "tsk_child_unknown" {
			t.Fatalf("active attention = %+v", active.Attention)
		}
		rootWait := outcomeTaskBase("tsk_root_wait", store.TaskPending)
		rootWait.WaitingReason = "retry_backoff"
		childUnknown2 := outcomeTaskBase("tsk_child_unknown2", store.TaskSucceeded)
		parent2 := "tsk_root_wait"
		childUnknown2.ParentTaskID = &parent2
		childUnknown2.Params = json.RawMessage(`{"outcome":"mystery_value"}`)
		waiting := outcomeForTrace([]*store.Task{rootWait, childUnknown2}, nil, "default", "trace_waiting", nil, 2000)
		if waiting.Kind != "pending" || waiting.Tone != "warn" {
			t.Fatalf("waiting kind = %s tone = %s", waiting.Kind, waiting.Tone)
		}
	})
	t.Run("attention keeps every attention task", func(t *testing.T) {
		rootOK := outcomeTaskBase("tsk_many_root", store.TaskSucceeded)
		tasks := []*store.Task{rootOK}
		parent := "tsk_many_root"
		for i := 0; i < 6; i++ {
			child := outcomeTaskBase("tsk_many_"+string(rune('a'+i)), store.TaskFailed)
			child.ParentTaskID = &parent
			child.Summary = "boom"
			outcomeWithError(child, "script_failed", "exit 1")
			tasks = append(tasks, child)
		}
		doc := outcomeForTrace(tasks, nil, "default", "trace_many", nil, 2000)
		if doc.Kind != "failed" || len(doc.Attention) != 6 {
			t.Fatalf("kind = %s attention = %d", doc.Kind, len(doc.Attention))
		}
	})
	t.Run("pruned-only trace", func(t *testing.T) {
		events := []*store.Event{{ID: "evt_pruned", NamespaceID: "ns_test", TraceID: "trace_pruned", Source: store.EventPruneSource, Type: "no_target", Reason: store.EventReasonPruned, Payload: json.RawMessage(`{"reason":"no_target","detail":"源没有目标"}`)}}
		doc := outcomeForTrace(nil, events, "default", "trace_pruned", nil, 2000)
		if doc.Kind != "pruned" || doc.Tone != "warn" || doc.Summary.Kind != "pruned" || doc.Summary.Reason != "no_target" {
			t.Fatalf("unexpected: %+v", doc.taskOutcomeCore)
		}
		if doc.Detail != "源没有目标" || doc.PrunedCount != 1 || len(doc.PrunedItems) != 1 || doc.PrunedReasons[0] != "no_target" {
			t.Fatalf("detail=%q pruned=%+v", doc.Detail, doc.PrunedItems)
		}
		if doc.Counts.Total != 0 || doc.RootCount != 0 || len(doc.Roots) != 0 || doc.NeedsHuman || doc.Unknown {
			t.Fatalf("markers: %+v", doc.taskOutcomeCore)
		}
		if len(doc.Attention) != 0 || len(doc.Links) != 0 || len(doc.Artifacts) != 0 {
			t.Fatalf("arrays not empty: %+v", doc.taskOutcomeCore)
		}
	})
	t.Run("pruned item without code", func(t *testing.T) {
		events := []*store.Event{{ID: "evt_p2", NamespaceID: "ns_test", TraceID: "trace_p2", Source: store.EventPruneSource, Type: "", Payload: json.RawMessage(`{"detail":"只有细节"}`)}}
		doc := outcomeForTrace(nil, events, "default", "trace_p2", nil, 2000)
		if doc.Kind != "pruned" || doc.Summary.Kind != "pruned_no_reason" || doc.Detail != "只有细节" {
			t.Fatalf("unexpected: %+v", doc.taskOutcomeCore)
		}
	})
	t.Run("empty trace is unknown", func(t *testing.T) {
		doc := outcomeForTrace(nil, nil, "default", "trace_empty", nil, 2000)
		if doc.Kind != "unknown" || !doc.Unknown || doc.Summary.Kind != "unknown" || doc.Counts.Total != 0 {
			t.Fatalf("unexpected: %+v", doc.taskOutcomeCore)
		}
		if len(doc.Attention) != 0 || len(doc.Roots) != 0 || len(doc.PrunedItems) != 0 {
			t.Fatalf("arrays not empty: %+v", doc.taskOutcomeCore)
		}
		if doc.NeedsHuman {
			t.Fatalf("unknown trace must not be needsHuman")
		}
	})
	t.Run("deleted capability still classifies from task facts", func(t *testing.T) {
		task := outcomeTaskBase("tsk_gone", store.TaskFailed)
		task.CapabilityID = ""
		task.Capability = "deleted-cap"
		task.Summary = "boom"
		outcomeWithError(task, "script_failed", "exit 1")
		doc := outcomeForTask(task, "default", 1, 2000)
		if doc.Kind != "failed" || doc.Capability != "deleted-cap" {
			t.Fatalf("unexpected: %+v", doc.taskOutcomeCore)
		}
		traceDoc := outcomeForTrace([]*store.Task{task}, nil, "default", "trace_gone", nil, 2000)
		if traceDoc.Kind != "failed" || traceDoc.Capability != "deleted-cap" {
			t.Fatalf("trace: %+v", traceDoc.taskOutcomeCore)
		}
	})
	t.Run("rerun rounds drive attempt index", func(t *testing.T) {
		first := outcomeTaskBase("tsk_round1", store.TaskSucceeded)
		first.Attempt = 0
		first.RerunOf = ""
		second := outcomeTaskBase("tsk_round2", store.TaskSucceeded)
		second.Attempt = 0
		second.RerunOf = "tsk_round1"
		indexes := map[string]int{"tsk_round1": 1, "tsk_round2": 2}
		doc := outcomeForTrace([]*store.Task{first, second}, nil, "default", "trace_rerun", indexes, 2000)
		if doc.Kind != "multi" || len(doc.Roots) != 2 {
			t.Fatalf("unexpected: %+v", doc.taskOutcomeCore)
		}
		if doc.Roots[0].Attempt == nil || *doc.Roots[0].Attempt != 1 || doc.Roots[1].Attempt == nil || *doc.Roots[1].Attempt != 2 {
			t.Fatalf("root attempts = %v / %v", doc.Roots[0].Attempt, doc.Roots[1].Attempt)
		}
		direct := outcomeForTask(second, "default", 2, 2000)
		if direct.Attempt == nil || *direct.Attempt != 2 {
			t.Fatalf("task attempt = %v, want 2", direct.Attempt)
		}
	})
	t.Run("nil tasks and malformed events do not panic", func(t *testing.T) {
		events := []*store.Event{
			nil,
			{ID: "evt_bad", NamespaceID: "ns_test", TraceID: "trace_bad", Source: store.EventPruneSource, Payload: json.RawMessage(`{bad`)},
			{ID: "evt_bad2", NamespaceID: "ns_test", TraceID: "trace_bad", Source: "github", Type: "push", Payload: json.RawMessage(`[]`)},
		}
		doc := outcomeForTrace([]*store.Task{nil}, events, "default", "trace_bad", nil, 2000)
		if doc.Kind != "unknown" && doc.Kind != "pruned" {
			t.Fatalf("unexpected kind = %s", doc.Kind)
		}
	})
	t.Run("json trace outcome keeps empty arrays", func(t *testing.T) {
		doc := outcomeForTrace(nil, nil, "default", "trace_json", nil, 2000)
		raw, err := json.Marshal(doc)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		text := string(raw)
		for _, want := range []string{`"links":[]`, `"artifacts":[]`, `"prunedReasons":[]`, `"prunedItems":[]`, `"attention":[]`, `"roots":[]`} {
			if !strings.Contains(text, want) {
				t.Fatalf("json missing %s: %s", want, text)
			}
		}
	})
}

type outcomeSeedRow struct {
	id          string
	ns          string
	traceID     string
	parent      string
	params      string
	result      string
	phase       string
	attempt     int
	maxAttempts int
	summary     string
	artifacts   string
	waiting     string
	startedAt   *int64
	finishedAt  *int64
	rerunOf     string
}

func seedOutcomeRow(t *testing.T, env *taskResEnv, row outcomeSeedRow) {
	t.Helper()
	if row.ns == "" {
		row.ns = env.ns
	}
	if row.traceID == "" {
		row.traceID = "trace_outcome"
	}
	if row.params == "" {
		row.params = "{}"
	}
	if row.phase == "" {
		row.phase = store.TaskPending
	}
	if row.maxAttempts == 0 {
		row.maxAttempts = 3
	}
	if row.artifacts == "" {
		row.artifacts = "[]"
	}
	var parent any
	if row.parent != "" {
		parent = row.parent
	}
	var started, finished any
	if row.startedAt != nil {
		started = *row.startedAt
	}
	if row.finishedAt != nil {
		finished = *row.finishedAt
	}
	if _, err := env.db.Exec(
		`INSERT INTO tasks (id, namespace_id, trace_id, parent_task_id, capability_id, capability, version, digest, params,
		    phase, attempt, node_id, node_name, config_revision, max_attempts, waiting_reason, summary, artifacts,
		    error, created_at, started_at, finished_at, namespace_vars_revision, result_json, rerun_of)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,NULL,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		row.id, row.ns, row.traceID, parent, env.cap, "review", 1, "sha256:taskres", row.params,
		row.phase, row.attempt, "", 0, row.maxAttempts, row.waiting, row.summary, row.artifacts,
		"", store.Now(), started, finished, 0, row.result, row.rerunOf); err != nil {
		t.Fatalf("seed outcome task: %v", err)
	}
}

func TestTaskResourceOutcomeEndpoints(t *testing.T) {
	env := newTaskResEnv(t)
	base := store.Now() - 40
	env.seedEvent(env.ns, "trace_oc", "deploy-hook", "deploy.succeeded", `{"n":1}`, "", base)
	env.seedEvent(env.ns, "trace_oc", store.EventPruneSource, "param_schema",
		`{"reason":"param_schema","detail":"params 不合法","capability":"fixer"}`, store.EventReasonPruned, base+1)
	startedRoot := base - 10
	finishedRoot := base - 5
	startedChild := base - 4
	finishedChild := base - 2
	seedOutcomeRow(t, env, outcomeSeedRow{
		id: "tsk_oc_root", traceID: "trace_oc", phase: store.TaskFailed, attempt: 1,
		params:  `{"outcome":"failure","findings":"根任务脚本崩了","repo":"acme/api","pr":77}`,
		result:  `{"phase":"failed","reason":"script_failed","summary":"脚本执行失败","error":"脚本退出码 1"}`,
		summary: "脚本执行失败",
	})
	seedOutcomeRow(t, env, outcomeSeedRow{
		id: "tsk_oc_child", traceID: "trace_oc", parent: "tsk_oc_root", phase: store.TaskFailed, attempt: 2,
		params:     `{"outcome":"merge_escalate","findings":"详见 https://github.com/acme/api/issues/1392，需要人接手"}`,
		result:     `{"phase":"failed","reason":"script_failed","summary":"脚本执行失败","error":"脚本退出码 1"}`,
		summary:    "脚本执行失败",
		artifacts:  `[{"path":"artifacts/report.md","sha256":"` + strings.Repeat("d", 64) + `"}]`,
		startedAt:  &startedChild,
		finishedAt: &finishedChild,
	})
	seedOutcomeRow(t, env, outcomeSeedRow{
		id: "tsk_oc_rerun", traceID: "trace_oc", phase: store.TaskSucceeded, attempt: 0,
		summary:    "完成",
		startedAt:  &startedRoot,
		finishedAt: &finishedRoot,
		rerunOf:    "tsk_oc_root",
	})

	taskDoc := trWant(t, env.do(http.MethodGet, env.taskPath(env.ns, "tsk_oc_child", "/outcome"), nil), http.StatusOK)
	if got := trString(t, taskDoc, "kind"); got != "needs_human" {
		t.Fatalf("task outcome kind = %q, want needs_human", got)
	}
	if got := trString(t, taskDoc, "tone"); got != "warn" {
		t.Fatalf("task outcome tone = %q, want warn", got)
	}
	if got := trString(t, taskDoc, "summary", "kind"); got != "value" {
		t.Fatalf("task outcome summary.kind = %q", got)
	}
	if got := trString(t, taskDoc, "summary", "value"); got != "merge_escalate" {
		t.Fatalf("task outcome summary.value = %q", got)
	}
	if got := trString(t, taskDoc, "taskId"); got != "tsk_oc_child" {
		t.Fatalf("taskId = %q", got)
	}
	if got := trString(t, taskDoc, "namespace"); got != env.nsSlug {
		t.Fatalf("namespace = %q, want %q", got, env.nsSlug)
	}
	if got := trString(t, taskDoc, "capability"); got != "review" {
		t.Fatalf("capability = %q", got)
	}
	if got := trString(t, taskDoc, "traceUID"); got != "trace_oc" {
		t.Fatalf("traceUID = %q", got)
	}
	if got := trString(t, taskDoc, "reasonCode"); got != "script_failed" {
		t.Fatalf("reasonCode = %q", got)
	}
	if got := trString(t, taskDoc, "error"); got != "脚本退出码 1" {
		t.Fatalf("error = %q", got)
	}
	if got := trNumber(t, taskDoc, "attempt"); got != 2 {
		t.Fatalf("attempt = %v, want 2", got)
	}
	if got := trNumber(t, taskDoc, "maxAttempts"); got != 3 {
		t.Fatalf("maxAttempts = %v, want 3", got)
	}
	if got := trNumber(t, taskDoc, "durationMs"); got != 2000 {
		t.Fatalf("durationMs = %v, want 2000", got)
	}
	links := trArray(t, taskDoc, "links")
	if len(links) != 1 {
		t.Fatalf("links = %v, want 1", links)
	}
	if got := trString(t, links[0].(map[string]any), "url"); got != "https://github.com/acme/api/issues/1392" {
		t.Fatalf("link url = %q", got)
	}
	if got := trString(t, links[0].(map[string]any), "kind"); got != "issue" {
		t.Fatalf("link kind = %q", got)
	}
	artifacts := trArray(t, taskDoc, "artifacts")
	if len(artifacts) != 1 {
		t.Fatalf("artifacts = %v, want 1", artifacts)
	}
	art := artifacts[0].(map[string]any)
	if got := trString(t, art, "href"); got != "/v1/namespaces/"+env.nsSlug+"/tasks/tsk_oc_child/artifacts/"+strings.Repeat("d", 64) {
		t.Fatalf("artifact href = %q", got)
	}
	if _, ok := taskDoc["roots"]; !ok {
		t.Fatalf("task outcome missing roots key")
	}
	if roots := trArray(t, taskDoc, "roots"); len(roots) != 0 {
		t.Fatalf("task outcome roots = %v, want []", roots)
	}

	traceDoc := trWant(t, env.do(http.MethodGet, "/v1/namespaces/"+env.ns+"/traces/trace_oc/outcome", nil), http.StatusOK)
	if got := trString(t, traceDoc, "kind"); got != "multi" {
		t.Fatalf("trace outcome kind = %q, want multi", got)
	}
	if got := trString(t, traceDoc, "summary", "kind"); got != "multi" {
		t.Fatalf("trace summary.kind = %q", got)
	}
	if got := trNumber(t, traceDoc, "summary", "rootCount"); got != 2 {
		t.Fatalf("summary.rootCount = %v, want 2", got)
	}
	parts := trArray(t, traceDoc, "summary", "parts")
	if len(parts) != 2 {
		t.Fatalf("summary.parts = %v, want 2", parts)
	}
	if got := trString(t, parts[0].(map[string]any), "kind"); got != "needs_human" {
		t.Fatalf("parts[0].kind = %q, want needs_human", got)
	}
	if got := trNumber(t, parts[0].(map[string]any), "count"); got != 1 {
		t.Fatalf("parts[0].count = %v, want 1", got)
	}
	if got := trString(t, traceDoc, "source"); got != "deploy-hook" {
		t.Fatalf("source = %q", got)
	}
	if got := trString(t, traceDoc, "eventType"); got != "deploy.succeeded" {
		t.Fatalf("eventType = %q", got)
	}
	if got := trString(t, traceDoc, "origin"); got != store.EventOriginSource {
		t.Fatalf("origin = %q", got)
	}
	if got := trNumber(t, traceDoc, "eventsCount"); got != 2 {
		t.Fatalf("eventsCount = %v, want 2", got)
	}
	if got := trNumber(t, traceDoc, "prunedCount"); got != 1 {
		t.Fatalf("prunedCount = %v, want 1", got)
	}
	prunedItems := trArray(t, traceDoc, "prunedItems")
	if len(prunedItems) != 1 || trString(t, prunedItems[0].(map[string]any), "code") != "param_schema" || trString(t, prunedItems[0].(map[string]any), "target") != "fixer" {
		t.Fatalf("prunedItems = %v", prunedItems)
	}
	if got := trNumber(t, traceDoc, "rootCount"); got != 2 {
		t.Fatalf("rootCount = %v, want 2", got)
	}
	roots := trArray(t, traceDoc, "roots")
	if len(roots) != 2 {
		t.Fatalf("roots = %v, want 2", roots)
	}
	rootKinds := map[string]string{}
	for _, raw := range roots {
		root := raw.(map[string]any)
		rootKinds[trString(t, root, "rootTaskId")] = trString(t, root, "kind")
	}
	if rootKinds["tsk_oc_root"] != "needs_human" || rootKinds["tsk_oc_rerun"] != "success" {
		t.Fatalf("roots = %v", rootKinds)
	}
	if got := trString(t, traceDoc, "primaryTaskId"); got != "tsk_oc_child" {
		t.Fatalf("primaryTaskId = %q", got)
	}
	attention := trArray(t, traceDoc, "attention")
	if len(attention) != 2 || trString(t, attention[0].(map[string]any), "taskId") != "tsk_oc_child" || trString(t, attention[1].(map[string]any), "taskId") != "tsk_oc_root" {
		t.Fatalf("attention = %v", attention)
	}
	if got := trString(t, traceDoc, "namespace"); got != env.nsSlug {
		t.Fatalf("trace namespace = %q", got)
	}
	if got := trString(t, traceDoc, "traceUID"); got != "trace_oc" {
		t.Fatalf("traceUID = %q", got)
	}

	rerunDoc := trWant(t, env.do(http.MethodGet, env.taskPath(env.ns, "tsk_oc_rerun", "/outcome"), nil), http.StatusOK)
	if got := trNumber(t, rerunDoc, "attempt"); got != 2 {
		t.Fatalf("rerun task attempt = %v, want 2", got)
	}
	if got := trString(t, rerunDoc, "kind"); got != "success" {
		t.Fatalf("rerun task kind = %q, want success", got)
	}

	trReason(t, env.do(http.MethodGet, env.taskPath(env.ns, "tsk_missing", "/outcome"), nil), http.StatusNotFound, reasonNotFound)
	trReason(t, env.do(http.MethodGet, "/v1/namespaces/"+env.ns+"/traces/trace_missing/outcome", nil), http.StatusNotFound, reasonNotFound)
	trReason(t, env.do(http.MethodGet, env.taskPath(env.ns2, "tsk_oc_child", "/outcome"), nil), http.StatusNotFound, reasonNotFound)
	trReason(t, env.do(http.MethodGet, "/v1/namespaces/"+env.ns2+"/traces/trace_oc/outcome", nil), http.StatusNotFound, reasonNotFound)
}

func TestTaskResourceOutcomePrunedAndEventOnlyTraces(t *testing.T) {
	env := newTaskResEnv(t)
	base := store.Now() - 20
	env.seedEvent(env.ns, "trace_pruned_only", store.EventPruneSource, "no_target",
		`{"reason":"no_target","detail":"没有可派发的下游"}`, store.EventReasonPruned, base)
	env.seedEvent(env.ns, "trace_event_only", "github", "push", `{"n":1}`, "", base+1)

	prunedDoc := trWant(t, env.do(http.MethodGet, "/v1/namespaces/"+env.ns+"/traces/trace_pruned_only/outcome", nil), http.StatusOK)
	if got := trString(t, prunedDoc, "kind"); got != "pruned" {
		t.Fatalf("pruned-only kind = %q", got)
	}
	if got := trString(t, prunedDoc, "summary", "kind"); got != "pruned" || trString(t, prunedDoc, "summary", "reason") != "no_target" {
		t.Fatalf("pruned-only summary = %v", prunedDoc["summary"])
	}
	if got := trString(t, prunedDoc, "detail"); got != "没有可派发的下游" {
		t.Fatalf("pruned-only detail = %q", got)
	}
	if roots := trArray(t, prunedDoc, "roots"); len(roots) != 0 {
		t.Fatalf("pruned-only roots = %v", roots)
	}

	eventDoc := trWant(t, env.do(http.MethodGet, "/v1/namespaces/"+env.ns+"/traces/trace_event_only/outcome", nil), http.StatusOK)
	if got := trString(t, eventDoc, "kind"); got != "unknown" {
		t.Fatalf("event-only kind = %q, want unknown", got)
	}
	if got := trNumber(t, eventDoc, "eventsCount"); got != 1 {
		t.Fatalf("event-only eventsCount = %v, want 1", got)
	}
	if got := trString(t, eventDoc, "source"); got != "github" {
		t.Fatalf("event-only source = %q", got)
	}
	if got := trString(t, eventDoc, "eventType"); got != "push" {
		t.Fatalf("event-only eventType = %q", got)
	}
}

func TestTaskResourceOutcomeDeletedCapability(t *testing.T) {
	env := newTaskResEnv(t)
	seedOutcomeRow(t, env, outcomeSeedRow{
		id: "tsk_del_cap", traceID: "trace_del_cap", phase: store.TaskFailed, attempt: 1,
		result:  `{"phase":"failed","reason":"script_failed","summary":"失败","error":"exit 1"}`,
		summary: "失败",
	})
	if _, err := env.db.Exec(`UPDATE capability_versions SET deleted_at = ? WHERE id = ?`, store.Now(), env.cap); err != nil {
		t.Fatalf("soft delete capability: %v", err)
	}
	taskDoc := trWant(t, env.do(http.MethodGet, env.taskPath(env.ns, "tsk_del_cap", "/outcome"), nil), http.StatusOK)
	if got := trString(t, taskDoc, "kind"); got != "failed" {
		t.Fatalf("kind = %q, want failed", got)
	}
	if got := trString(t, taskDoc, "capability"); got != "review" {
		t.Fatalf("capability = %q, want review", got)
	}
	traceDoc := trWant(t, env.do(http.MethodGet, "/v1/namespaces/"+env.ns+"/traces/trace_del_cap/outcome", nil), http.StatusOK)
	if got := trString(t, traceDoc, "kind"); got != "failed" {
		t.Fatalf("trace kind = %q, want failed", got)
	}
	if got := trString(t, traceDoc, "rootTaskId"); got != "tsk_del_cap" {
		t.Fatalf("single root rootTaskId = %q", got)
	}
}

func TestOutcomeStatusProjection(t *testing.T) {
	task := outcomeTaskBase("tsk_proj", store.TaskFailed)
	task.Params = json.RawMessage(`{"outcome":"merge_escalate","findings":"need human"}`)
	task.Summary = "failed"
	env := taskEnvelope(task, "default", nil, 1, 2000)
	status := env.Status.(taskStatusDoc)
	if status.Outcome == nil || status.Outcome.Kind != "needs_human" || status.Outcome.Findings != "need human" {
		t.Fatalf("task status.outcome = %+v", status.Outcome)
	}
	doc := outcomeForTask(task, "default", 1, 2000)
	ev := eventEnvelope(&store.Event{
		ID: "evt_proj", NamespaceID: "ns_test", TraceID: "trace_test",
		Source: "github", Type: "push", Reason: "Ingested", CreatedAt: 1900,
	}, "default", store.TraceSummary{Tasks: 1, Failed: 1}, false, &doc)
	evStatus := ev.Status.(eventStatusDoc)
	if evStatus.Outcome == nil || evStatus.Outcome.Kind != "needs_human" {
		t.Fatalf("event status.outcome = %+v", evStatus.Outcome)
	}
	plain := eventEnvelope(&store.Event{
		ID: "evt_plain", NamespaceID: "ns_test", Source: "github", Type: "push",
		Reason: "Ingested", CreatedAt: 1900,
	}, "default", store.TraceSummary{}, false, nil)
	if plain.Status.(eventStatusDoc).Outcome != nil {
		t.Fatalf("trace-less event should omit status.outcome")
	}
}
