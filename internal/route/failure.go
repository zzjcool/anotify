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
// 本谱系的 auto_resumed 事实未到 maxRounds、能力仍在接单、预算还有余量时，用原参数原版本
// 建一条 spec.rerunOf 指向本任务的新任务，并与失败事实**同一事务**落一条 reason=auto_resumed
// 的事实例；否则原样走 onFailure。前置条件自己拦下的（resume_precheck_failed）与人的
// cancel / abandon 永不再续 —— 那都不是外部故障。判据是落库的停止意图（tasks.stop_intent）
// 与相位：人的取消 reason 允许是人话、也可能正好写成失败码，只看失败码会把它续起来。
// 没续成的原因（轮数到顶 / 能力停用 / 版本软删 / 预算到顶 / 原因码不在 when 里）随失败事实
// 落进 payload.resumeSkipped，线上排查不必读代码。
// 续跑是常规派发：不吃 FallbackClosingQuota，进 payload.resumeTasks 而不是 fallbackTasks；
// 轮数在 RecordFailureFact 的事务里再判一次，没抢到额度的这次改按 onFailure 重规划。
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
	return r.dispatchFailure(ctx, task, func(fact store.FailureFact) (bool, error) {
		return r.db.RecordFailureFact(ctx, fact)
	})
}

func (r *Router) dispatchFailure(ctx context.Context, task *store.Task, record func(store.FailureFact) (bool, error)) error {
	allowResume := true
	for {
		fact, planErr := r.failureFact(ctx, task, allowResume)
		fact.MarkDispatched = planErr == nil
		fact.Now = r.Now()
		_, err := record(fact)
		if errors.Is(err, store.ErrResumeRoundsExhausted) && allowResume {
			allowResume = false
			continue
		}
		return errors.Join(planErr, err)
	}
}

func (r *Router) failureFact(ctx context.Context, task *store.Task, allowResume bool) (store.FailureFact, error) {
	reason := TaskFailureReason(task)
	var (
		plan          *Plan
		planErr       error
		resumed       *resumeOutcome
		resumeSkipped string
	)
	capability, err := r.failureCapability(ctx, task)
	if err != nil {
		planErr = err
	} else if capability != nil {
		if allowResume {
			resumed, resumeSkipped, planErr = r.resumePlan(ctx, task, capability.Spec.Lifecycle.Resume, reason)
		} else {
			// 写事务里发现额度已被抢走：这次改走 onFailure，但要留下「差在哪」。
			resumeSkipped = resumeSkipRoundsExhausted
		}
		if planErr == nil && resumed == nil {
			fallback := capability.Spec.Lifecycle.OnFailure
			if fallback != nil && fallbackApplies(fallback, reason) {
				plan, planErr = r.fallbackPlan(ctx, task, fallback, reason)
			}
		}
	}
	fallbackTasks := []string{}
	resumeTasks := []string{}
	fact := store.FailureFact{TaskID: task.ID}
	switch {
	case resumed != nil:
		resumeTasks = append(resumeTasks, resumed.Task.ID)
		fact.Resume = &store.ResumeLimit{RootTaskID: resumed.Root, MaxRounds: resumed.MaxRounds}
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
		fallbackTasks = make([]string, 0, len(tasks))
		for _, child := range tasks {
			fallbackTasks = append(fallbackTasks, child.ID)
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
		"fallbackTasks": fallbackTasks, "resumeTasks": resumeTasks, "autoResumed": resumed != nil,
	}
	if resumeSkipped != "" {
		payload["resumeSkipped"] = resumeSkipped
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return store.FailureFact{}, fmt.Errorf("失败事实: marshal: %w", err)
	}
	fact.Observation = store.Event{
		NamespaceID: task.NamespaceID, TraceID: task.TraceID,
		Type: failureObservationReason(task), Payload: raw, CreatedAt: r.Now(),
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
	platform := platformParams(task, reason)
	for {
		data, err := fallbackData(task.Params, fallback.Params, platform)
		if err != nil {
			return nil, err
		}
		plan, err := r.PlanFromFallback(ctx, task, fallback.To, data)
		if err != nil {
			return plan, err
		}
		// 平台注入的参数不是兜底的硬前提：目标是 additionalProperties:false 又没声明它时，
		// 逐个撤掉重试，免得整条兜底只剩一条 param_type 剪枝（#862 review 2）。
		name := prunedPlatformParam(plan, platform)
		if name == "" {
			return plan, nil
		}
		delete(platform, name)
	}
}

func prunedPlatformParam(plan *Plan, platform map[string]any) string {
	for _, prune := range plan.Pruned {
		for name := range platform {
			if prune.Field == "params."+name {
				return name
			}
		}
	}
	return ""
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
	for name, value := range platform { // 平台事实最高，但调用方会按目标 schema 撤掉它不认识的键
		merged[name] = value
	}
	data, err := json.Marshal(merged)
	if err != nil {
		return nil, fmt.Errorf("合成兜底参数: %w", err)
	}
	return data, nil
}
