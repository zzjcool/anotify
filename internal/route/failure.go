package route

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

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
//
// 自动续跑（#862）优先于兜底：失败码落在能力 `lifecycle.resume.when` 里、mode=rerun、
// 本 trace 的 auto_resumed 事实未到 maxRounds、预算（含兜底收尾配额）还有余量时，用原参数原版本
// 建一条 spec.rerunOf 指向本任务的新任务，并与失败事实**同一事务**落一条 reason=auto_resumed
// 的事实例；否则原样走 onFailure。前置条件自己拦下的（resume_precheck_failed）与人的
// cancel / abandon 永不再续 —— 那都不是外部故障。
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
		resumed *resumeOutcome
	)
	capability, err := r.failureCapability(ctx, task)
	if err != nil {
		planErr = err
	} else if capability != nil {
		resumed, planErr = r.resumePlan(ctx, task, capability.Spec.Lifecycle.Resume, reason)
		if planErr == nil && resumed == nil {
			fallback := capability.Spec.Lifecycle.OnFailure
			if fallback != nil && fallbackApplies(fallback, reason) {
				plan, planErr = r.fallbackPlan(ctx, task, fallback, reason)
			}
		}
	}
	created := []string{}
	fact := store.FailureFact{TaskID: task.ID}
	switch {
	case resumed != nil:
		created = append(created, resumed.Task.ID)
		fact.Dispatch = store.OutcomeDispatchInputs{
			NamespaceID:  task.NamespaceID,
			TraceID:      task.TraceID,
			ParentTaskID: task.ID,
			Now:          r.Now(),
			Tasks:        []*store.Task{resumed.Task},
			Observations: []store.Event{resumed.Fact},
		}
	case plan != nil:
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
	payload, err := json.Marshal(map[string]any{
		"taskId": task.ID, "capability": task.Capability,
		"phase": task.Phase, "failureReason": reason, "error": task.Error,
		"fallbackTasks": created, "autoResumed": resumed != nil,
	})
	if err != nil {
		return store.FailureFact{}, fmt.Errorf("失败事实: marshal: %w", err)
	}
	fact.Observation = store.Event{
		NamespaceID: task.NamespaceID, TraceID: task.TraceID,
		Type: failureObservationReason(task), Payload: payload, CreatedAt: r.Now(),
	}
	return fact, planErr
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

func (r *Router) failureCapability(ctx context.Context, task *store.Task) (*store.CapabilityVersion, error) {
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
	return capability, nil
}

const FallbackReasonParam = "failure_reason"

func (r *Router) fallbackPlan(ctx context.Context, task *store.Task, fallback *artifact.Fallback, reason string) (*Plan, error) {
	data, err := fallbackData(task.Params, fallback.Params, platformParams(task, reason))
	if err != nil {
		return nil, err
	}
	plan, err := r.PlanFromFallback(ctx, task, fallback.To, data)
	if err != nil || reason == "" || !prunedOnReasonParam(plan) {
		return plan, err
	}
	if data, err = fallbackData(task.Params, fallback.Params, platformParams(task, "")); err != nil {
		return nil, err
	}
	return r.PlanFromFallback(ctx, task, fallback.To, data)
}

func prunedOnReasonParam(plan *Plan) bool {
	for _, prune := range plan.Pruned {
		if prune.Field == "params."+FallbackReasonParam {
			return true
		}
	}
	return false
}

func fallbackData(parent json.RawMessage, declared map[string]any, platform map[string]any) (json.RawMessage, error) {
	merged := map[string]any{}
	if len(parent) > 0 {
		if err := json.Unmarshal(parent, &merged); err != nil {
			merged = map[string]any{}
		}
	}
	for name, value := range declared {
		merged[name] = value
	}
	for name, value := range platform { // 平台事实（failure_reason / resume_blocked）最高
		merged[name] = value
	}
	data, err := json.Marshal(merged)
	if err != nil {
		return nil, fmt.Errorf("合成兜底参数: %w", err)
	}
	return data, nil
}
