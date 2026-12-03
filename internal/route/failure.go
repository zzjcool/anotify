package route

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/zzjcool/anotify/internal/artifact"
	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/store"
)

// TaskFailureReason 返回一次终态失败的原因码（兜底作用域按它匹配 onFailure.reasons）。
//
// abandoned / cancelled 的结论是中枢在终态同一事务里写下的（tasks.error），比上一次
// attempt 残留在 result_json 里的 reason 新，而且取消的 reason 允许是人话 —— 所以这两种
// 相位**从不**读 result_json（#801 review：残留 reason 会把 cancelled_by_user 遮成 timeout，
// 订阅了取消的兜底永远不触发）。tasks.error 不是封闭码时按相位归码：cancelled →
// cancelled_by_user、abandoned → abandoned_by_user。failed 相位不变，仍先读
// result_json.reason —— 节点回报的 error 列常是人话（"超时"），机器码只在 result 里。
func TaskFailureReason(task *store.Task) string {
	if task == nil {
		return ""
	}
	if task.Phase == store.TaskAbandoned || task.Phase == store.TaskCancelled {
		if protocol.IsTaskFailureReason(task.Error) {
			return task.Error
		}
		if task.Phase == store.TaskCancelled {
			return protocol.ReasonCancelledByUser
		}
		return protocol.ReasonAbandonedByUser
	}
	if len(task.ResultJSON) > 0 {
		var result store.TaskResult
		if err := json.Unmarshal(task.ResultJSON, &result); err == nil && result.Reason != "" {
			return result.Reason
		}
	}
	if protocol.IsTaskFailureReason(task.Error) {
		return task.Error
	}
	return ""
}

// DispatchFailure 落一条终态失败事实并（声明允许时）派发兜底；幂等判据在 store 同一事务里。
// 终态含 failed / abandoned / cancelled（#801）：取消也是链的终点，不落事实就等于
// 整条 trace 静默停摆；是否真的派兜底仍由 onFailure.reasons 的作用域决定。
//
// 事实先落、读兜底的错误随后交回（#801 review r2）：两个错误同时存在时用 Join，
// 落账错误不能顶掉「为什么读不到兜底」这个真因。
func (r *Router) DispatchFailure(ctx context.Context, task *store.Task) error {
	if task == nil {
		return nil
	}
	if task.Phase != store.TaskFailed && task.Phase != store.TaskAbandoned && task.Phase != store.TaskCancelled {
		return nil
	}
	fact, planErr := r.failureFact(ctx, task)
	fact.MarkDispatched = planErr == nil
	fact.Now = r.Now()
	if _, err := r.db.RecordFailureFact(ctx, fact); err != nil {
		return errors.Join(planErr, err)
	}
	return planErr
}

func (r *Router) failureFact(ctx context.Context, task *store.Task) (store.FailureFact, error) {
	reason := TaskFailureReason(task)
	var (
		plan    *Plan
		planErr error
		resume  resumeDecision
	)
	lifecycle, err := r.failureLifecycle(ctx, task)
	if err != nil {
		planErr = err
	} else if lifecycle != nil {
		resume, planErr = r.decideResume(ctx, task, lifecycle.Resume, reason)
		if planErr != nil {
		} else if resume.apply {
		} else if fallback := lifecycle.OnFailure; fallback != nil && fallbackApplies(fallback, reason) {
			plan, planErr = r.fallbackPlan(ctx, task, fallback, reason, resume.blocked)
		}
	}
	created := []string{}
	fact := store.FailureFact{TaskID: task.ID}
	if resume.apply {
		rerun := resumeTask(task, r.Now())
		created = append(created, rerun.ID)
		fact.Dispatch = store.OutcomeDispatchInputs{
			NamespaceID:  task.NamespaceID,
			TraceID:      task.TraceID,
			Now:          r.Now(),
			Tasks:        []*store.Task{rerun},
			Observations: []store.Event{autoResumedEvent(task, rerun, reason, resume)},
		}
	} else if plan != nil {
		tasks := plan.Tasks(task.ID)
		created = make([]string, 0, len(tasks))
		for _, child := range tasks {
			created = append(created, child.ID)
		}
		fact.Dispatch = store.OutcomeDispatchInputs{
			NamespaceID:  task.NamespaceID,
			TraceID:      task.TraceID,
			ParentTaskID: task.ID,
			Now:          r.Now(),
			Tasks:        tasks,
			Failures:     plan.FailureInputs(),
			Prunes:       plan.PruneInputs(),
		}
	}
	payload := map[string]any{
		"taskId": task.ID, "capability": task.Capability,
		"phase": task.Phase, "failureReason": reason, "error": task.Error,
		"fallbackTasks": created,
	}
	if resume.declared() {
		payload["resume"] = resume.payload()
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return store.FailureFact{}, fmt.Errorf("失败事实: marshal: %w", err)
	}
	fact.Observation = store.Event{
		NamespaceID: task.NamespaceID, TraceID: task.TraceID,
		Type: failureObservationReason(task), Payload: body, CreatedAt: r.Now(),
	}
	return fact, planErr
}

type resumeDecision struct {
	resume    *artifact.Resume
	reason    string
	matched   bool     // reason ∈ resume.when
	apply     bool     // 已判定续跑（前置条件全过且轮数未用尽）
	round     int      // 这一轮是第几次自动续跑（1 = 第一次）
	blocked   []string // 不满足 / 未求值的 preCheck 名字
	exhausted bool     // 轮数用尽
	executed  []protocol.TaskPreCheck
}

func (d resumeDecision) declared() bool { return d.resume != nil }

func (d resumeDecision) skipReason() string {
	switch {
	case !d.matched:
		return ""
	case d.exhausted:
		return "resume_rounds_exhausted"
	case len(d.blocked) > 0:
		return "precheck_failed"
	}
	return ""
}

func (d resumeDecision) payload() map[string]any {
	out := map[string]any{
		"mode": d.resume.EffectiveMode(), "when": d.resume.When,
		"matched": d.matched, "applied": d.apply, "round": d.round,
		"maxRounds": d.resume.EffectiveMaxRounds(),
	}
	if len(d.blocked) > 0 {
		out["blockedPreChecks"] = d.blocked
		out["skipReason"] = d.skipReason()
	}
	if d.exhausted {
		out["skipReason"] = d.skipReason()
	}
	if len(d.executed) > 0 {
		checks := make([]map[string]any, 0, len(d.executed))
		for _, check := range d.executed {
			checks = append(checks, map[string]any{"name": check.Name, "ok": check.OK, "detail": check.Detail})
		}
		out["preChecks"] = checks
	}
	return out
}

func (r *Router) decideResume(ctx context.Context, task *store.Task,
	resume *artifact.Resume, reason string) (resumeDecision, error) {
	decision := resumeDecision{resume: resume, reason: reason}
	if resume == nil || !resume.Allows(reason) {
		return decision, nil
	}
	decision.matched = true
	depth, err := r.db.RerunDepth(ctx, task.NamespaceID, task.ID)
	if err != nil {
		return decision, err
	}
	decision.round = depth + 1
	if depth >= resume.EffectiveMaxRounds() {
		decision.exhausted = true
		return decision, nil
	}
	done := map[string]bool{}
	if len(task.ResultJSON) > 0 {
		var result store.TaskResult
		if err := json.Unmarshal(task.ResultJSON, &result); err == nil {
			decision.executed = result.PreChecks
			for _, check := range result.PreChecks {
				done[check.Name] = check.OK
			}
		}
	}
	for _, check := range resume.PreCheck {
		if !done[check.Name] {
			decision.blocked = append(decision.blocked, check.Name)
		}
	}
	decision.apply = len(decision.blocked) == 0
	return decision, nil
}

// resumeTask 用原任务的钉版快照建续跑任务（同 trace/version/digest/params），不重解析当前版本。
func resumeTask(task *store.Task, now int64) *store.Task {
	params := make([]byte, len(task.Params))
	copy(params, task.Params)
	outcomes := make([]byte, len(task.Outcomes))
	copy(outcomes, task.Outcomes)
	return &store.Task{
		ID:                store.NewTaskID(),
		NamespaceID:       task.NamespaceID,
		TraceID:           task.TraceID,
		CapabilityID:      task.CapabilityID,
		Capability:        task.Capability,
		Version:           task.Version,
		Digest:            task.Digest,
		Params:            params,
		Outcomes:          outcomes,
		Phase:             store.TaskPending,
		CreatedAt:         now,
		RerunOf:           task.ID,
		ConcurrencyKey:    task.ConcurrencyKey,
		ConcurrencyPolicy: task.ConcurrencyPolicy,
	}
}

func autoResumedEvent(task, rerun *store.Task, reason string, decision resumeDecision) store.Event {
	payload, _ := json.Marshal(map[string]any{
		"taskId": rerun.ID, "resumedFrom": task.ID, "capability": task.Capability,
		"failureReason": reason, "mode": decision.resume.EffectiveMode(),
		"round": decision.round, "maxRounds": decision.resume.EffectiveMaxRounds(),
	})
	return store.Event{
		NamespaceID: task.NamespaceID, TraceID: task.TraceID,
		Type: protocol.ReasonAutoResumed, Payload: payload, CreatedAt: rerun.CreatedAt,
	}
}

func fallbackApplies(fallback *artifact.Fallback, reason string) bool {
	if fallback == nil || len(fallback.Reasons) == 0 {
		return true
	}
	for _, allowed := range fallback.Reasons {
		if allowed == reason {
			return true
		}
	}
	return false
}

func failureObservationReason(task *store.Task) string {
	if len(task.Outcomes) > 0 {
		return protocol.ReasonRouterFailed
	}
	return protocol.ReasonTaskFailed
}

func (r *Router) failureLifecycle(ctx context.Context, task *store.Task) (*artifact.Lifecycle, error) {
	if task.CapabilityID == "" {
		return nil, nil
	}
	capability, err := r.db.GetCapabilityByIDIncludingDeleted(ctx, task.NamespaceID, task.CapabilityID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取失败任务的能力 %s: %w", task.Capability, err)
	}
	return &capability.Spec.Lifecycle, nil
}

const FallbackReasonParam = "failure_reason"

const ResumeBlockedParam = "resume_blocked"

func (r *Router) fallbackPlan(ctx context.Context, task *store.Task, fallback *artifact.Fallback,
	reason string, blocked []string) (*Plan, error) {
	data, err := fallbackData(task.Params, fallback.Params, reason, blocked)
	if err != nil {
		return nil, err
	}
	plan, err := r.PlanFromFallback(ctx, task, fallback.To, data)
	if err != nil || !prunedOnInjectedParam(plan) {
		return plan, err
	}

	if len(blocked) > 0 {
		if data, err = fallbackData(task.Params, fallback.Params, reason, nil); err != nil {
			return nil, err
		}
		if plan, err = r.PlanFromFallback(ctx, task, fallback.To, data); err != nil || !prunedOnInjectedParam(plan) {
			return plan, err
		}
	}
	if reason == "" {
		return plan, err
	}
	if data, err = fallbackData(task.Params, fallback.Params, "", nil); err != nil {
		return nil, err
	}
	return r.PlanFromFallback(ctx, task, fallback.To, data)
}

func prunedOnInjectedParam(plan *Plan) bool {
	if plan == nil {
		return false
	}
	for _, prune := range plan.Pruned {
		if prune.Field == "params."+FallbackReasonParam || prune.Field == "params."+ResumeBlockedParam {
			return true
		}
	}
	return false
}

func fallbackData(parent json.RawMessage, declared map[string]any, reason string, blocked []string) (json.RawMessage, error) {
	merged := map[string]any{}
	if len(parent) > 0 {
		if err := json.Unmarshal(parent, &merged); err != nil {
			merged = map[string]any{}
		}
	}
	for name, value := range declared {
		merged[name] = value
	}
	if reason != "" {
		merged[FallbackReasonParam] = reason
	}
	if len(blocked) > 0 {
		merged[ResumeBlockedParam] = strings.Join(blocked, ", ")
	}
	data, err := json.Marshal(merged)
	if err != nil {
		return nil, fmt.Errorf("合成兜底参数: %w", err)
	}
	return data, nil
}
