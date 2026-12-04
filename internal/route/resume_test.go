package route

import (
	"encoding/json"
	"testing"

	"github.com/zzjcool/anotify/internal/artifact"
	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/store"
)

// newResumeFixture 是同一跳既声明 resume 又声明 onFailure 的现场（#862）。
func newResumeFixture(t *testing.T, resume *artifact.Resume) *failureFixture {
	t.Helper()
	f := newFailureFixtureWithRecord(t, &artifact.Fallback{
		To:     "issue-record",
		Params: map[string]any{"outcome": "interrupted"},
	}, `{"type":"object","required":["repo","issue"],
		"properties":{"repo":{"type":"string"},"issue":{"type":"integer"},
		"outcome":{"type":"string"},"findings":{"type":"string"},
		"failure_reason":{"type":"string"},"resume_blocked":{"type":"string"}}}`)
	f.impl = testCapability(t, f.db, f.ns.ID, "issue-implement", 2, capOpts{
		Params: `{"type":"object","required":["repo","issue"],
			"properties":{"repo":{"type":"string"},"issue":{"type":"integer"}}}`,
		Next:     []string{"issue-record"},
		Fallback: &artifact.Fallback{To: "issue-record", Params: map[string]any{"outcome": "interrupted"}},
		Resume:   resume,
	})
	return f
}

func (f *failureFixture) childTasks(t *testing.T, task *store.Task) []*store.Task {
	t.Helper()
	out := []*store.Task{}
	for _, it := range traceTasks(t, f.db, f.ns.ID, task.TraceID) {
		if it.ID != task.ID {
			out = append(out, it)
		}
	}
	return out
}

// TestDispatchFailureAutoResumesOnDeclaredReason 是验收 1：声明的码失败 → 自动续跑，不派兜底。
func TestDispatchFailureAutoResumesOnDeclaredReason(t *testing.T) {
	f := newResumeFixture(t, &artifact.Resume{
		When: []string{protocol.ReasonScriptFailed},
		Mode: artifact.ResumeModeRerun,
	})
	task := f.seedFailed(t, protocol.ReasonScriptFailed)

	if err := New(f.db).DispatchFailure(testCtx(), task); err != nil {
		t.Fatalf("失败后置动作: %v", err)
	}

	children := f.childTasks(t, task)
	if len(children) != 1 {
		t.Fatalf("自动续跑只建一条新任务（兜底不许同时跑），实际 %d 条", len(children))
	}
	child := children[0]
	if child.RerunOf != task.ID {
		t.Fatalf("新任务的 rerunOf 必须指向原任务 %s，实际 %q", task.ID, child.RerunOf)
	}
	if child.Capability != task.Capability || child.Version != task.Version ||
		child.CapabilityID != task.CapabilityID || child.Digest != task.Digest {
		t.Fatalf("自动续跑必须同能力同版本同 digest，实际 %s@%d/%s",
			child.Capability, child.Version, child.Digest)
	}
	if child.TraceID != task.TraceID {
		t.Fatalf("续跑要留在原 trace 上（轮数判据与可追溯性都靠它），实际 %s != %s",
			child.TraceID, task.TraceID)
	}
	if string(child.Params) != string(task.Params) {
		t.Fatalf("续跑用原参数，实际 %s != %s", child.Params, task.Params)
	}
	if child.Phase != store.TaskPending || child.Attempt != 0 {
		t.Fatalf("新任务是待执行的 fresh 行（pending/attempt=0），实际 phase=%s attempt=%d",
			child.Phase, child.Attempt)
	}
	if child.Capability == "issue-record" {
		t.Fatal("自动续跑成功时不许再派 onFailure 兜底")
	}

	events := traceEventTypes(t, f.db, f.ns.ID, task.TraceID)
	if events[protocol.ReasonAutoResumed] != 1 {
		t.Fatalf("必须留一条 reason=%s 的事实例：%v", protocol.ReasonAutoResumed, events)
	}
	if events[protocol.ReasonTaskFailed] != 1 {
		t.Fatalf("终态失败事实仍要留（和续跑是两条事实）：%v", events)
	}

	var payload struct {
		Round        int    `json:"round"`
		MaxRounds    int    `json:"maxRounds"`
		Reason       string `json:"failureReason"`
		TaskID       string `json:"taskId"`
		RerunTaskID  string `json:"rerunTaskId"`
		ResumeRootID string `json:"resumeRoot"`
	}
	row := f.db.QueryRow(`SELECT payload FROM events WHERE namespace_id = ? AND trace_id = ? AND type = ?`,
		f.ns.ID, task.TraceID, protocol.ReasonAutoResumed)
	var raw string
	if err := row.Scan(&raw); err != nil {
		t.Fatalf("读续跑事实: %v", err)
	}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatalf("续跑事实不是 JSON: %v", err)
	}
	if payload.Round != 1 || payload.MaxRounds != 1 || payload.Reason != protocol.ReasonScriptFailed ||
		payload.TaskID != task.ID {
		t.Fatalf("续跑事实要带轮次/上限/失败码/原任务，实际 %+v", payload)
	}
	if payload.RerunTaskID != child.ID {
		t.Fatalf("续跑事实必须带新任务 id，实际 %q != %q", payload.RerunTaskID, child.ID)
	}
	if payload.ResumeRootID != task.ID {
		t.Fatalf("续跑事实必须带谱系根（轮数口径），实际 %q != %q", payload.ResumeRootID, task.ID)
	}

	if err := New(f.db).DispatchFailure(testCtx(), mustTask(t, f.db, task.ID)); err != nil {
		t.Fatalf("重放: %v", err)
	}
	if got := len(f.childTasks(t, task)); got != 1 {
		t.Fatalf("重放不许再续一轮，实际 %d 条子任务", got)
	}
}

// TestDispatchFailureResumeHonorsReasonScope 是验收 2：码不在 when 里 → 走 onFailure。
func TestDispatchFailureResumeHonorsReasonScope(t *testing.T) {
	f := newResumeFixture(t, &artifact.Resume{
		When: []string{protocol.ReasonScriptFailed},
		Mode: artifact.ResumeModeRerun,
	})
	task := f.seedFailed(t, protocol.ReasonTimeout)

	if err := New(f.db).DispatchFailure(testCtx(), task); err != nil {
		t.Fatalf("失败后置动作: %v", err)
	}
	children := f.childTasks(t, task)
	if len(children) != 1 || children[0].Capability != "issue-record" {
		t.Fatalf("timeout 不在 when 里时必须走 onFailure，实际 %+v", children)
	}
	if children[0].RerunOf != "" {
		t.Fatalf("兜底任务不是重跑（rerunOf 必须为空），实际 %q", children[0].RerunOf)
	}
	if events := traceEventTypes(t, f.db, f.ns.ID, task.TraceID); events[protocol.ReasonAutoResumed] != 0 {
		t.Fatalf("没续跑就不该有 auto_resumed 事实：%v", events)
	}
	if got := failureFactPayload(t, f.db, f.ns.ID, task.TraceID, task.ID)["resumeSkipped"]; got != resumeSkipReasonNotAllowed {
		t.Fatalf("失败事实要说明为什么没续，resumeSkipped = %v，want %q", got, resumeSkipReasonNotAllowed)
	}
}

// TestDispatchFailureResumeStopsAtMaxRounds 是验收 4：轮数到顶才走 onFailure。
func TestDispatchFailureResumeStopsAtMaxRounds(t *testing.T) {
	f := newResumeFixture(t, &artifact.Resume{
		When: []string{protocol.ReasonScriptFailed},
		Mode: artifact.ResumeModeRerun,
	})
	router := New(f.db)
	first := f.seedFailed(t, protocol.ReasonScriptFailed)
	if err := router.DispatchFailure(testCtx(), first); err != nil {
		t.Fatalf("第一轮续跑: %v", err)
	}
	rerun := f.childTasks(t, first)[0]

	if _, err := f.db.Exec(`UPDATE tasks SET phase = ?, error = ?, result_json = ? WHERE id = ?`,
		store.TaskFailed, "脚本退出", `{"phase":"failed","reason":"script_failed"}`, rerun.ID); err != nil {
		t.Fatalf("置续跑任务终态: %v", err)
	}
	if err := router.DispatchFailure(testCtx(), mustTask(t, f.db, rerun.ID)); err != nil {
		t.Fatalf("第二轮: %v", err)
	}
	children := f.childTasks(t, rerun)
	records := 0
	for _, child := range children {
		if child.RerunOf == rerun.ID {
			t.Fatalf("轮数到顶不许再续，实际又建了 %s", child.ID)
		}
		if child.Capability == "issue-record" {
			records++
		}
	}
	if records != 1 {
		t.Fatalf("轮数到顶必须走一次 onFailure，实际 record 任务 %d 条", records)
	}
	if events := traceEventTypes(t, f.db, f.ns.ID, first.TraceID); events[protocol.ReasonAutoResumed] != 1 {
		t.Fatalf("同一 trace 的自动续跑不该超过 maxRounds=1：%v", events)
	}
	if got := failureFactPayload(t, f.db, f.ns.ID, first.TraceID, rerun.ID)["resumeSkipped"]; got != resumeSkipRoundsExhausted {
		t.Fatalf("轮数到顶的跳过原因要可查，resumeSkipped = %v，want %q", got, resumeSkipRoundsExhausted)
	}
}

// TestDispatchFailureResumeZeroRoundsDeclaresButDisables：maxRounds: 0 = 声明了但当前关掉。
func TestDispatchFailureResumeZeroRoundsDeclaresButDisables(t *testing.T) {
	zero := 0
	f := newResumeFixture(t, &artifact.Resume{
		When:      []string{protocol.ReasonScriptFailed},
		Mode:      artifact.ResumeModeRerun,
		MaxRounds: &zero,
	})
	task := f.seedFailed(t, protocol.ReasonScriptFailed)
	if err := New(f.db).DispatchFailure(testCtx(), task); err != nil {
		t.Fatalf("失败后置动作: %v", err)
	}
	children := f.childTasks(t, task)
	if len(children) != 1 || children[0].Capability != "issue-record" {
		t.Fatalf("maxRounds=0 时一次都不续，实际 %+v", children)
	}
}

// TestDispatchFailurePreCheckBlockedCarriesFinding 是验收 3 的落账一半：前置条件拦下后续跑
// 不再发生，且「哪条拦下了」要进 onFailure 参数（record 的 findings 靠它说人话）。
func TestDispatchFailurePreCheckBlockedCarriesFinding(t *testing.T) {
	f := newResumeFixture(t, &artifact.Resume{
		When: []string{protocol.ReasonScriptFailed},
		Mode: artifact.ResumeModeRerun,
		PreCheck: []artifact.ResumeCheck{{
			Name: "pr-still-open",
			Run:  `gh pr view --json state`,
		}},
	})
	task := f.seedFailed(t, protocol.ReasonScriptFailed)
	blocked := "续跑前置条件不满足：pr-still-open（exit status 1）"
	if _, err := f.db.Exec(`UPDATE tasks SET error = ?, result_json = ? WHERE id = ?`,
		blocked, `{"phase":"failed","reason":"resume_precheck_failed","error":"`+blocked+`"}`, task.ID); err != nil {
		t.Fatalf("置终态: %v", err)
	}

	if err := New(f.db).DispatchFailure(testCtx(), mustTask(t, f.db, task.ID)); err != nil {
		t.Fatalf("失败后置动作: %v", err)
	}
	children := f.childTasks(t, task)
	if len(children) != 1 {
		t.Fatalf("前置条件拦下后只走一条兜底，实际 %d 条", len(children))
	}
	if children[0].RerunOf != "" || children[0].Capability != "issue-record" {
		t.Fatalf("前置条件拦下必须走 onFailure，实际 %+v", children[0])
	}
	var params map[string]any
	if err := json.Unmarshal(children[0].Params, &params); err != nil {
		t.Fatalf("兜底参数不是对象: %v", err)
	}
	if params[ResumeBlockedParam] != blocked {
		t.Fatalf("findings 的输入必须带前置条件名，%s = %v", ResumeBlockedParam, params[ResumeBlockedParam])
	}
	if params[FallbackReasonParam] != protocol.ReasonResumePreCheckFailed {
		t.Fatalf("失败码要如实传给 record，实际 %v", params[FallbackReasonParam])
	}
}

// TestDispatchFailureStrictFallbackSchemaKeepsFallback：平台注入参数不能剪掉严格 schema 的兜底（#862 review 2）。
func TestDispatchFailureStrictFallbackSchemaKeepsFallback(t *testing.T) {
	cases := []struct {
		name       string
		record     string
		wantReason bool
	}{
		{
			name: "只声明 failure_reason",
			record: `{"type":"object","required":["repo","issue"],
				"additionalProperties":false,
				"properties":{"repo":{"type":"string"},"issue":{"type":"integer"},
				              "outcome":{"type":"string"},"failure_reason":{"type":"string"}}}`,
			wantReason: true,
		},
		{
			name: "两个都没声明",
			record: `{"type":"object","required":["repo","issue"],
				"additionalProperties":false,
				"properties":{"repo":{"type":"string"},"issue":{"type":"integer"},
				              "outcome":{"type":"string"}}}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFailureFixtureWithRecord(t, &artifact.Fallback{
				To:     "issue-record",
				Params: map[string]any{"outcome": "interrupted"},
			}, tc.record)
			task := f.seedFailed(t, protocol.ReasonResumePreCheckFailed)

			if err := New(f.db).DispatchFailure(testCtx(), task); err != nil {
				t.Fatalf("失败兜底: %v", err)
			}
			children := f.childTasks(t, task)
			if len(children) != 1 || children[0].RerunOf != "" || children[0].Capability != "issue-record" {
				t.Fatalf("严格 schema 下仍必须建出兜底任务，实际 %+v", children)
			}
			var params map[string]any
			if err := json.Unmarshal(children[0].Params, &params); err != nil {
				t.Fatalf("兜底参数不是对象: %v", err)
			}
			if _, ok := params[ResumeBlockedParam]; ok {
				t.Fatalf("目标没声明 %s 时必须撤掉它，实际 %v", ResumeBlockedParam, params)
			}
			_, hasReason := params[FallbackReasonParam]
			if hasReason != tc.wantReason {
				t.Fatalf("%s 是否传 failure_reason = %v，want %v（%v）", tc.name, hasReason, tc.wantReason, params)
			}
		})
	}
}

// TestDispatchFailureReplansWhenResumeQuotaLost：事务内发现轮数用尽时改按 onFailure 落账（#862 review 2）。
func TestDispatchFailureReplansWhenResumeQuotaLost(t *testing.T) {
	f := newResumeFixture(t, &artifact.Resume{
		When: []string{protocol.ReasonScriptFailed},
		Mode: artifact.ResumeModeRerun,
	})
	task := f.seedFailed(t, protocol.ReasonScriptFailed)
	calls := 0
	record := func(fact store.FailureFact) (bool, error) {
		calls++
		if calls == 1 {
			if fact.Resume == nil {
				t.Fatal("第一次落账应带续跑额度")
			}
			return false, store.ErrResumeRoundsExhausted
		}
		if fact.Resume != nil {
			t.Fatal("额度用尽后必须丢掉续跑、改按 onFailure 重规划")
		}
		return f.db.RecordFailureFact(testCtx(), fact)
	}
	if err := New(f.db).dispatchFailure(testCtx(), task, record); err != nil {
		t.Fatalf("失败后置动作: %v", err)
	}
	if calls != 2 {
		t.Fatalf("应只重规划一次，实际落账 %d 次", calls)
	}
	children := f.childTasks(t, task)
	if len(children) != 1 || children[0].Capability != "issue-record" || children[0].RerunOf != "" {
		t.Fatalf("改道后只应建兜底任务，实际 %+v", children)
	}
	events := traceEventTypes(t, f.db, f.ns.ID, task.TraceID)
	if events[protocol.ReasonTaskFailed] != 1 || events[protocol.ReasonAutoResumed] != 0 {
		t.Fatalf("只落一条失败事实、不得留续跑事实，实际 %v", events)
	}
}

// TestDispatchFailureResumeRespectsBudget：续跑是 trace 上的又一跳，预算到顶就不再续。
func TestDispatchFailureResumeRespectsBudget(t *testing.T) {
	f := newResumeFixture(t, &artifact.Resume{
		When: []string{protocol.ReasonScriptFailed},
		Mode: artifact.ResumeModeRerun,
	})
	task := f.seedFailed(t, protocol.ReasonScriptFailed)
	router := New(f.db).WithBudget(Budget{MaxHops: 1, TraceTaskBudget: 512})

	if err := router.DispatchFailure(testCtx(), task); err != nil {
		t.Fatalf("失败后置动作: %v", err)
	}
	children := f.childTasks(t, task)
	for _, child := range children {
		if child.RerunOf != "" {
			t.Fatalf("预算到顶时不许再续跑，实际建了 %s", child.ID)
		}
	}
	if got := failureFactPayload(t, f.db, f.ns.ID, task.TraceID, task.ID)["resumeSkipped"]; got != resumeSkipBudget {
		t.Fatalf("预算到顶的跳过原因要可查，resumeSkipped = %v，want %q", got, resumeSkipBudget)
	}
}

// TestDispatchFailureResumeCopiesBuildRowSnapshot 是 #862 review 1：续跑要带建行快照（结局表 / 并发键）。
func TestDispatchFailureResumeCopiesBuildRowSnapshot(t *testing.T) {
	f := newResumeFixture(t, &artifact.Resume{
		When: []string{protocol.ReasonScriptFailed},
		Mode: artifact.ResumeModeRerun,
	})
	outcomes := json.RawMessage(`{"close":[{"capability":"issue-record","params":{"outcome":"done"}}]}`)
	task := f.seedFailedTask(t, protocol.ReasonScriptFailed, func(task *store.Task) {
		task.Outcomes = outcomes
		task.ConcurrencyKey = "repo:zzjcool/anotify"
	})

	if err := New(f.db).DispatchFailure(testCtx(), task); err != nil {
		t.Fatalf("失败后置动作: %v", err)
	}
	children := f.childTasks(t, task)
	if len(children) != 1 || children[0].RerunOf != task.ID {
		t.Fatalf("应只建一条续跑任务，实际 %+v", children)
	}
	child := children[0]
	if string(child.Outcomes) != string(outcomes) {
		t.Fatalf("续跑任务必须带上失败任务的结局表快照，实际 %q", child.Outcomes)
	}
	if child.ConcurrencyKey != task.ConcurrencyKey {
		t.Fatalf("续跑任务必须同业务并发键（key=%q），实际 key=%q",
			task.ConcurrencyKey, child.ConcurrencyKey)
	}
}

// TestDispatchFailureResumeDoesNotSpendFallbackQuota 是 #862 review 3a：续跑不吃 onFailure 的收尾配额。
func TestDispatchFailureResumeDoesNotSpendFallbackQuota(t *testing.T) {
	f := newResumeFixture(t, &artifact.Resume{
		When: []string{protocol.ReasonScriptFailed},
		Mode: artifact.ResumeModeRerun,
	})
	traceID := store.NewEventID()
	parent := testPendingTask(t, f.db, f.ns.ID, traceID, f.impl)
	task := f.seedFailedTask(t, protocol.ReasonScriptFailed, func(task *store.Task) {
		task.TraceID = traceID
		task.ParentTaskID = &parent.ID
	})
	router := New(f.db).WithBudget(Budget{MaxHops: 3, TraceTaskBudget: 512})

	if err := router.DispatchFailure(testCtx(), task); err != nil {
		t.Fatalf("失败后置动作: %v", err)
	}
	records := 0
	for _, child := range f.childTasks(t, task) {
		if child.RerunOf != "" {
			t.Fatalf("预算到顶时续跑不许借兜底收尾配额越界，实际建了 %s", child.ID)
		}
		if child.Capability == "issue-record" {
			records++
		}
	}
	if records != 1 {
		t.Fatalf("配额只给兜底一跳：应建 1 条 record，实际 %d 条", records)
	}
}

func TestDispatchFailureResumeIsNotAFallbackDispatch(t *testing.T) {
	f := newResumeFixture(t, &artifact.Resume{
		When: []string{protocol.ReasonScriptFailed},
		Mode: artifact.ResumeModeRerun,
	})
	router := New(f.db).WithBudget(Budget{MaxHops: 3, TraceTaskBudget: 512})
	task := f.seedFailed(t, protocol.ReasonScriptFailed)
	if err := router.DispatchFailure(testCtx(), task); err != nil {
		t.Fatalf("第一轮续跑: %v", err)
	}
	rerun := f.childTasks(t, task)[0]

	var payload struct {
		FallbackTasks []string `json:"fallbackTasks"`
		ResumeTasks   []string `json:"resumeTasks"`
	}
	row := f.db.QueryRow(`SELECT payload FROM events WHERE namespace_id = ? AND trace_id = ? AND type = ?`,
		f.ns.ID, task.TraceID, protocol.ReasonTaskFailed)
	var raw string
	if err := row.Scan(&raw); err != nil {
		t.Fatalf("读失败事实: %v", err)
	}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatalf("失败事实不是 JSON: %v", err)
	}
	if len(payload.FallbackTasks) != 0 {
		t.Fatalf("续跑任务不许混进 fallbackTasks，实际 %v", payload.FallbackTasks)
	}
	if len(payload.ResumeTasks) != 1 || payload.ResumeTasks[0] != rerun.ID {
		t.Fatalf("续跑任务要进单独的 resumeTasks，实际 %v", payload.ResumeTasks)
	}
	born, err := f.db.FallbackDispatched(testCtx(), f.ns.ID, task.TraceID, rerun.ID)
	if err != nil {
		t.Fatalf("兜底判据: %v", err)
	}
	if born {
		t.Fatal("续跑任务不是兜底派发建的：FallbackDispatched 必须为 false")
	}

	if _, err := f.db.Exec(`UPDATE tasks SET phase = ?, error = ?, result_json = ? WHERE id = ?`,
		store.TaskFailed, "脚本退出", `{"phase":"failed","reason":"script_failed"}`, rerun.ID); err != nil {
		t.Fatalf("置续跑任务终态: %v", err)
	}
	if err := router.DispatchFailure(testCtx(), mustTask(t, f.db, rerun.ID)); err != nil {
		t.Fatalf("第二轮: %v", err)
	}
	records := 0
	for _, child := range f.childTasks(t, rerun) {
		if child.Capability == "issue-record" {
			records++
		}
	}
	if records != 1 {
		t.Fatalf("轮数到顶且预算到顶时必须仍能建出 1 条 record，实际 %d 条", records)
	}
}

// TestDispatchFailureResumeHonorsCapabilitySwitch 是 #862 review 4：停用时不接受任何新触发。
func TestDispatchFailureResumeHonorsCapabilitySwitch(t *testing.T) {
	f := newResumeFixture(t, &artifact.Resume{
		When: []string{protocol.ReasonScriptFailed},
		Mode: artifact.ResumeModeRerun,
	})
	if _, err := f.db.SetCapabilitySwitch(testCtx(), store.CapabilitySwitchInput{
		NamespaceID: f.ns.ID, Name: f.impl.Name, Enabled: false, Reason: "#862 review",
	}); err != nil {
		t.Fatalf("停用能力: %v", err)
	}
	task := f.seedFailed(t, protocol.ReasonScriptFailed)
	if err := New(f.db).DispatchFailure(testCtx(), task); err != nil {
		t.Fatalf("失败后置动作: %v", err)
	}
	records := 0
	for _, child := range f.childTasks(t, task) {
		if child.RerunOf == task.ID {
			t.Fatalf("能力停用时不许自动续跑，实际建了 %s", child.ID)
		}
		if child.Capability == "issue-record" {
			records++
		}
	}
	if records != 1 {
		t.Fatalf("停用只关续跑，不阻断 onFailure：应建 1 条 record，实际 %d 条", records)
	}
	events := traceEventTypes(t, f.db, f.ns.ID, task.TraceID)
	if events[protocol.ReasonAutoResumed] != 0 {
		t.Fatalf("没续跑就不许有 auto_resumed 事实：%v", events)
	}
	if got := failureFactPayload(t, f.db, f.ns.ID, task.TraceID, task.ID)["resumeSkipped"]; got != resumeSkipCapabilityDisabled {
		t.Fatalf("停用的跳过原因要可查，resumeSkipped = %v，want %q", got, resumeSkipCapabilityDisabled)
	}
}

// TestDispatchFailureResumeRoundsArePerLineage 是 #862 review 5：maxRounds 按任务谱系算，不是按 trace。
func TestDispatchFailureResumeRoundsArePerLineage(t *testing.T) {
	f := newResumeFixture(t, &artifact.Resume{
		When: []string{protocol.ReasonScriptFailed},
		Mode: artifact.ResumeModeRerun,
	})
	router := New(f.db)
	first := f.seedFailed(t, protocol.ReasonScriptFailed)
	if err := router.DispatchFailure(testCtx(), first); err != nil {
		t.Fatalf("第一圈续跑: %v", err)
	}
	if children := f.childTasks(t, first); len(children) != 1 || children[0].RerunOf != first.ID {
		t.Fatalf("第一圈应续跑，实际 %+v", children)
	}

	second := f.seedFailedTask(t, protocol.ReasonScriptFailed, func(task *store.Task) {
		task.TraceID = first.TraceID // 同一 trace 上的第二圈（真环）
	})
	if err := router.DispatchFailure(testCtx(), second); err != nil {
		t.Fatalf("第二圈: %v", err)
	}
	resumedSecond := false
	for _, child := range f.childTasks(t, second) {
		if child.RerunOf == second.ID {
			resumedSecond = true
		}
	}
	if !resumedSecond {
		t.Fatal("同 trace 的第二圈是另一次触发，必须拿到自己的 maxRounds 额度")
	}

	rounds := map[string]int{}
	rows, err := f.db.Query(`SELECT payload FROM events WHERE namespace_id = ? AND trace_id = ? AND type = ?`,
		f.ns.ID, first.TraceID, protocol.ReasonAutoResumed)
	if err != nil {
		t.Fatalf("读续跑事实: %v", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			t.Fatalf("scan: %v", err)
		}
		var payload struct {
			TaskID string `json:"taskId"`
			Round  int    `json:"round"`
		}
		if err := json.Unmarshal([]byte(raw), &payload); err != nil {
			t.Fatalf("续跑事实不是 JSON: %v", err)
		}
		rounds[payload.TaskID] = payload.Round
	}
	if rounds[first.ID] != 1 || rounds[second.ID] != 1 {
		t.Fatalf("每条谱系都从第 1 轮起算，实际 %v", rounds)
	}
}

func failTask(t *testing.T, db *store.DB, taskID, reason string) *store.Task {
	t.Helper()
	raw, err := json.Marshal(store.TaskResult{Phase: store.TaskFailed, Reason: reason, Error: "超时"})
	if err != nil {
		t.Fatalf("编码结果: %v", err)
	}
	if _, err := db.Exec(`UPDATE tasks SET phase = ?, error = ?, result_json = ? WHERE id = ?`,
		store.TaskFailed, "超时", string(raw), taskID); err != nil {
		t.Fatalf("置终态: %v", err)
	}
	return mustTask(t, db, taskID)
}

func TestDispatchFailureManualRerunGetsOwnResumeBudget(t *testing.T) {
	one := 1
	f := newResumeFixture(t, &artifact.Resume{
		When:      []string{protocol.ReasonScriptFailed},
		Mode:      artifact.ResumeModeRerun,
		MaxRounds: &one,
	})
	router := New(f.db)

	first := f.seedFailed(t, protocol.ReasonScriptFailed)
	if err := router.DispatchFailure(testCtx(), first); err != nil {
		t.Fatalf("第一圈续跑: %v", err)
	}
	children := f.childTasks(t, first)
	if len(children) != 1 || children[0].RerunOf != first.ID {
		t.Fatalf("第一圈应续跑，实际 %+v", children)
	}
	automatic := children[0]

	exhausted := failTask(t, f.db, automatic.ID, protocol.ReasonScriptFailed)
	if err := router.DispatchFailure(testCtx(), exhausted); err != nil {
		t.Fatalf("额度用尽后的失败: %v", err)
	}
	for _, child := range f.childTasks(t, exhausted) {
		if child.RerunOf == exhausted.ID {
			t.Fatalf("maxRounds: 1 已用尽，不许再自动续跑，实际建了 %s", child.ID)
		}
	}

	manual, err := f.db.CreateRerunTask(testCtx(), store.RerunInputs{
		NamespaceID: f.ns.ID, TaskID: exhausted.ID, PreparedParams: exhausted.Params, Now: 1,
	})
	if err != nil {
		t.Fatalf("人工重跑: %v", err)
	}
	if manual.TraceID != exhausted.TraceID {
		t.Fatalf("人工重跑继承原 trace（#880），实际 %s != %s", manual.TraceID, exhausted.TraceID)
	}
	rerun := failTask(t, f.db, manual.ID, protocol.ReasonScriptFailed)
	if err := router.DispatchFailure(testCtx(), rerun); err != nil {
		t.Fatalf("人工重跑失败: %v", err)
	}
	resumed := false
	for _, child := range f.childTasks(t, rerun) {
		if child.RerunOf == rerun.ID {
			resumed = true
		}
	}
	if !resumed {
		t.Fatal("人工重跑不继承上一圈的自动续跑额度（#880 同 trace、#862 review 1）：它失败后必须还能按 maxRounds 续一轮")
	}
}

func TestDispatchFailureResumeStopsAtSoftDeletedCapability(t *testing.T) {
	f := newResumeFixture(t, &artifact.Resume{
		When: []string{protocol.ReasonScriptFailed},
		Mode: artifact.ResumeModeRerun,
	})
	task := f.seedFailed(t, protocol.ReasonScriptFailed)
	if err := f.db.DeleteCapability(testCtx(), f.ns.ID, f.impl.Name, store.ResourceVersion(f.impl.ID, f.impl.ResourceVersion)); err != nil {
		t.Fatalf("软删能力: %v", err)
	}
	if err := New(f.db).DispatchFailure(testCtx(), task); err != nil {
		t.Fatalf("失败后置动作: %v", err)
	}
	records := 0
	for _, child := range f.childTasks(t, task) {
		if child.RerunOf == task.ID {
			t.Fatalf("能力已软删时不许自动续跑（软删比停用更硬，#862 review 2），实际建了 %s", child.ID)
		}
		if child.Capability == "issue-record" {
			records++
		}
	}
	if records != 1 {
		t.Fatalf("软删只关续跑，不阻断 onFailure：应建 1 条 record，实际 %d 条", records)
	}
	if events := traceEventTypes(t, f.db, f.ns.ID, task.TraceID); events[protocol.ReasonAutoResumed] != 0 {
		t.Fatalf("没续跑就不许有 auto_resumed 事实：%v", events)
	}
	if got := failureFactPayload(t, f.db, f.ns.ID, task.TraceID, task.ID)["resumeSkipped"]; got != resumeSkipVersionDeleted {
		t.Fatalf("软删的跳过原因要可查，resumeSkipped = %v，want %q", got, resumeSkipVersionDeleted)
	}
}

// failureFactPayload 读某条任务的失败事实 payload（同一 trace 里可能有多条失败事实）。
func failureFactPayload(t *testing.T, db *store.DB, namespaceID, traceID, taskID string) map[string]any {
	t.Helper()
	rows, err := db.Query(`SELECT payload FROM events WHERE namespace_id = ? AND trace_id = ? ORDER BY id`,
		namespaceID, traceID)
	if err != nil {
		t.Fatalf("读失败事实: %v", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			t.Fatalf("scan: %v", err)
		}
		payload := map[string]any{}
		if err := json.Unmarshal([]byte(raw), &payload); err != nil {
			continue
		}
		if payload["taskId"] == taskID {
			return payload
		}
	}
	t.Fatalf("trace %s 里找不到任务 %s 的失败事实", traceID, taskID)
	return nil
}

// TestDispatchFailureResumeSkipsHumansStoppedTask 是 #862 review 2 的阻塞项：人的 cancel / abandon
// 永不再续，判据是落库的停止意图 —— 取消 reason 允许是人话，也可能正好是失败码（timeout 等）。
func TestDispatchFailureResumeSkipsHumansStoppedTask(t *testing.T) {
	stopCancel := func(t *testing.T, db *store.DB, id, reason string) {
		t.Helper()
		if err := db.RequestCancel(testCtx(), id, reason, store.Now()); err != nil {
			t.Fatalf("取消: %v", err)
		}
	}
	stopAbandon := func(t *testing.T, db *store.DB, id, reason string) {
		t.Helper()
		if err := db.RequestAbandon(testCtx(), id, reason, store.Now()); err != nil {
			t.Fatalf("放弃: %v", err)
		}
	}
	cases := []struct {
		name   string
		stop   func(*testing.T, *store.DB, string, string)
		reason string
	}{
		{"cancel reason 写成失败码", stopCancel, protocol.ReasonTimeout},
		{"cancel 默认 reason", stopCancel, ""},
		{"abandon reason 写成失败码", stopAbandon, protocol.ReasonNoProgress},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newResumeFixture(t, &artifact.Resume{
				When: []string{protocol.ReasonTimeout, protocol.ReasonNoProgress},
				Mode: artifact.ResumeModeRerun,
			})
			task := &store.Task{
				ID: store.NewTaskID(), NamespaceID: f.ns.ID, TraceID: store.NewEventID(),
				CapabilityID: f.impl.ID, Capability: f.impl.Name,
				Version: f.impl.Version, Digest: f.impl.Digest,
				Params: json.RawMessage(`{"repo":"zzjcool/anotify","issue":702}`),
				Phase:  store.TaskPending,
			}
			if err := f.db.CreateTasks(testCtx(), []*store.Task{task}); err != nil {
				t.Fatalf("建任务行: %v", err)
			}
			tc.stop(t, f.db, task.ID, tc.reason)
			stopped := mustTask(t, f.db, task.ID)
			if stopped.StopIntent == "" {
				t.Fatalf("取消/放弃必须落停止意图（本例 reason=%q）", tc.reason)
			}

			if err := New(f.db).DispatchFailure(testCtx(), stopped); err != nil {
				t.Fatalf("失败后置动作: %v", err)
			}
			records := 0
			for _, child := range f.childTasks(t, stopped) {
				if child.RerunOf == stopped.ID {
					t.Fatalf("人主动结束的任务不许自动续跑，实际建了 %s", child.ID)
				}
				if child.Capability == "issue-record" {
					records++
				}
			}
			if records != 1 {
				t.Fatalf("停止意图只关续跑，不阻断 onFailure：应建 1 条 record，实际 %d 条", records)
			}
			if events := traceEventTypes(t, f.db, f.ns.ID, stopped.TraceID); events[protocol.ReasonAutoResumed] != 0 {
				t.Fatalf("没续跑就不许有 auto_resumed 事实：%v", events)
			}
			if got := failureFactPayload(t, f.db, f.ns.ID, stopped.TraceID, stopped.ID)["resumeSkipped"]; got != resumeSkipStopIntent {
				t.Fatalf("失败事实要说明为什么没续，resumeSkipped = %v，want %q", got, resumeSkipStopIntent)
			}
		})
	}
}

// TestDispatchFailureResumeKeepsInfraAbandon：没有停止意图的 abandoned（租约回收把 attempt
// 预算跑尽）是外部故障，仍要能自动续跑（#862 review 2：别把相位判据写成「abandoned 一律不续」）。
func TestDispatchFailureResumeKeepsInfraAbandon(t *testing.T) {
	f := newResumeFixture(t, &artifact.Resume{
		When: []string{protocol.ReasonMaxAttemptsExceeded},
		Mode: artifact.ResumeModeRerun,
	})
	task := f.seedFailedTask(t, protocol.ReasonMaxAttemptsExceeded, func(task *store.Task) {
		task.Params = json.RawMessage(`{"repo":"zzjcool/anotify","issue":703}`)
	})
	if _, err := f.db.Exec(`UPDATE tasks SET phase = ?, result_json = '{}', error = ? WHERE id = ?`,
		store.TaskAbandoned, protocol.ReasonMaxAttemptsExceeded, task.ID); err != nil {
		t.Fatalf("置 abandoned: %v", err)
	}
	task = mustTask(t, f.db, task.ID)
	if task.StopIntent != "" {
		t.Fatalf("基础设施放弃不该有停止意图，实际 %q", task.StopIntent)
	}
	if err := New(f.db).DispatchFailure(testCtx(), task); err != nil {
		t.Fatalf("失败后置动作: %v", err)
	}
	children := f.childTasks(t, task)
	if len(children) != 1 || children[0].RerunOf != task.ID {
		t.Fatalf("非人工 abandoned 仍要按声明续跑，实际 %+v", children)
	}
}
