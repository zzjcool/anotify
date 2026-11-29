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

func TaskFailureReason(task *store.Task) string {
	if task == nil {
		return ""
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
func (r *Router) DispatchFailure(ctx context.Context, task *store.Task) error {
	if task == nil || (task.Phase != store.TaskFailed && task.Phase != store.TaskAbandoned) {
		return nil
	}
	fact, planErr := r.failureFact(ctx, task)
	if _, err := r.db.RecordFailureFact(ctx, fact); err != nil {
		return err
	}
	return planErr
}

// failureFact 组落账输入；兜底读不出来时仍返回事实（观察行先落），读错误交回调用方。
func (r *Router) failureFact(ctx context.Context, task *store.Task) (store.FailureFact, error) {
	reason := TaskFailureReason(task)
	payload, err := json.Marshal(map[string]any{
		"taskId": task.ID, "capability": task.Capability, // failureReason 不叫 reason（后者是剪枝码）
		"phase": task.Phase, "failureReason": reason, "error": task.Error,
	})
	if err != nil {
		return store.FailureFact{}, fmt.Errorf("失败事实: marshal: %w", err)
	}
	fact := store.FailureFact{
		TaskID: task.ID,
		Observation: store.Event{
			NamespaceID: task.NamespaceID, TraceID: task.TraceID,
			Type: failureObservationReason(task), Payload: payload, CreatedAt: r.Now(),
		},
	}
	fallback, err := r.failureFallback(ctx, task)
	if err != nil {
		return fact, err
	}
	if fallback == nil || !fallbackApplies(fallback, reason) {
		return fact, nil
	}
	plan, err := r.fallbackPlan(ctx, task, fallback, reason)
	if err != nil {
		return fact, err
	}
	fact.Dispatch = store.OutcomeDispatchInputs{
		NamespaceID:  task.NamespaceID,
		TraceID:      task.TraceID,
		ParentTaskID: task.ID,
		Now:          r.Now(),
		Tasks:        plan.Tasks(task.ID),
		Failures:     plan.FailureInputs(),
		Prunes:       plan.PruneInputs(),
	}
	return fact, nil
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

func (r *Router) failureFallback(ctx context.Context, task *store.Task) (*artifact.Fallback, error) {
	if task.CapabilityID == "" {
		return nil, nil
	}
	capability, err := r.db.GetCapabilityByID(ctx, task.NamespaceID, task.CapabilityID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取失败任务的能力 %s: %w", task.Capability, err)
	}
	return capability.Spec.Lifecycle.OnFailure, nil
}

const FallbackReasonParam = "failure_reason"

// fallbackPlan 解析兜底派发。目标参数契约可能拒收平台注入的失败码（additionalProperties:false
// 且没声明这个键）：PrepareParams 对未声明键不是「丢掉」而是整条剪枝（params.go undeclaredKey
// → param_type），无条件注入会把兜底本身剪掉 —— 那正是 #771 的症状。判据不另写一套：第一次
// 计划若正好剪在 `params.failure_reason` 这一格，就撤掉平台码重算一次。
func (r *Router) fallbackPlan(ctx context.Context, task *store.Task, fallback *artifact.Fallback, reason string) (*Plan, error) {
	data, err := fallbackData(task.Params, fallback.Params, reason)
	if err != nil {
		return nil, err
	}
	plan, err := r.PlanFromEmit(ctx, task, fallback.To, data)
	if err != nil || reason == "" || !prunedOnReasonParam(plan) {
		return plan, err
	}
	if data, err = fallbackData(task.Params, fallback.Params, ""); err != nil {
		return nil, err
	}
	return r.PlanFromEmit(ctx, task, fallback.To, data)
}

// prunedOnReasonParam 判剪枝是否正好落在平台注入的那个键上（根级关键词剪枝的 Field 是 params）。
func prunedOnReasonParam(plan *Plan) bool {
	for _, prune := range plan.Pruned {
		if prune.Field == "params."+FallbackReasonParam {
			return true
		}
	}
	return false
}

func fallbackData(parent json.RawMessage, declared map[string]any, reason string) (json.RawMessage, error) {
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
	data, err := json.Marshal(merged)
	if err != nil {
		return nil, fmt.Errorf("合成兜底参数: %w", err)
	}
	return data, nil
}
