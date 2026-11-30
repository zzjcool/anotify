package route

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/sourcespec"
	"github.com/zzjcool/anotify/internal/store"
)

// 判决执行（#522 / A3）：能力只留结局名，平台按 outcomes 表派发（只在成功终态之后）。

// ErrOutcomeNotDeclaredExec：任务行的判决选了表里没有的结局（fail closed，不猜）。
var ErrOutcomeNotDeclaredExec = errors.New("route: 判决的结局不在任务行的 outcomes 表里")

// PlanFromOutcome 把已选结局的动作解析成下游计划。
func (r *Router) PlanFromOutcome(ctx context.Context, parent *store.Task, decision *store.Decision) (*Plan, error) {
	if parent == nil {
		return nil, fmt.Errorf("route: nil parent task")
	}
	if decision == nil {
		return nil, fmt.Errorf("route: nil decision")
	}
	outcomes := store.ParseOutcomes(parent.Outcomes)
	actions, declared := outcomes[decision.Outcome]
	if !declared {
		return nil, fmt.Errorf("%w: %q（task %s，已声明：%v）",
			ErrOutcomeNotDeclaredExec, decision.Outcome, parent.ID, sortedNames(outcomes))
	}
	plan := &Plan{NamespaceID: parent.NamespaceID, TraceID: parent.TraceID}
	if prune, err := r.checkBudget(ctx, parent.NamespaceID, parent.TraceID, parent.ID); err != nil {
		return nil, err
	} else if prune != nil {
		plan.Pruned = append(plan.Pruned, *prune)
		return plan, nil
	}
	for _, action := range actions {
		ref := action.Capability
		rendered, missing := sourcespec.RenderDecisionParams(action.Params, decision.Params)
		if len(missing) > 0 {
			detail := "需要 " + strings.Join(missing, ", ")
			name := sourcespec.RefName(ref)
			plan.Targets = append(plan.Targets, Target{
				Ref: ref, Capability: name, State: StatePruned,
				Reason: protocol.ReasonParamMissing, Detail: detail,
			})
			plan.Pruned = append(plan.Pruned, Prune{
				Capability: name, Reason: protocol.ReasonParamMissing, Detail: detail,
			})
			continue
		}
		capability, err := r.resolveCapability(ctx, parent.NamespaceID, ref)
		if err != nil {
			return nil, err
		}
		if capability == nil {
			detail := fmt.Sprintf("下游 %q 解析不到", ref)
			plan.Targets = append(plan.Targets, Target{
				Ref: ref, Capability: sourcespec.RefName(ref), Version: sourcespec.DeclaredVersion(ref),
				State: StateMissing, Reason: protocol.ReasonDownstreamMissing, Detail: detail,
			})
			continue
		}
		params, prune := PrepareParams(capability.Spec.Params, rendered)
		if prune != nil {
			prune.Capability = capability.Name
			plan.Targets = append(plan.Targets, prunedTarget(capability, ref, prune.Reason, prune.Detail))
			plan.Pruned = append(plan.Pruned, *prune)
			continue
		}
		// 与源事件同一闸门：停用是剪枝不是失败。
		accepting, aerr := r.capabilityAccepting(ctx, parent.NamespaceID, capability.Name)
		if aerr != nil {
			return nil, aerr
		}
		if !accepting {
			plan.pruneDisabled(capability, ref, capability.Name)
			continue
		}
		plan.Targets = append(plan.Targets, Target{
			Ref: ref, Capability: capability.Name, Version: capability.Version,
			Digest: capability.Digest, CapabilityID: capability.ID,
			Params: params, State: StateReady,
		})
	}
	return plan, nil
}

// DispatchOutcome 在终态之后执行结局（#522）：三种「没有下游」的情形都留观察行、0 任务。
//
// 幂等与补偿（#802）：后置动作落账成功才置 tasks.outcome_dispatched_at，重放撞上它按 no-op
// 处理；中途失败不置标记，交给租约巡检按窗口补跑。真正的业务失败（结局不在声明表里、
// 下游解析不到）另留一条 outcome_error 观察行 —— 只写日志会让 UI 把断链读成「全部成功」。
func (r *Router) DispatchOutcome(ctx context.Context, task *store.Task) error {
	if task == nil || len(task.Outcomes) == 0 {
		return nil // 不是 router 任务：没有结局表就没有后置动作
	}
	if task.Phase != store.TaskSucceeded {
		return r.db.InsertRouteObservation(ctx, task.NamespaceID, task.TraceID, protocol.ReasonRouterFailed,
			map[string]any{
				"taskId": task.ID, "capability": task.Capability,
				"phase": task.Phase, "error": task.Error,
			})
	}
	decision := store.ParseDecision(task.Decision)
	if decision == nil {
		return r.settleOutcome(ctx, task, protocol.ReasonNoDecision,
			map[string]any{"taskId": task.ID, "capability": task.Capability})
	}
	outcomes := store.ParseOutcomes(task.Outcomes)
	actions, declared := outcomes[decision.Outcome]
	if !declared {
		return r.outcomeError(ctx, task, fmt.Errorf("%w: %q（task %s）", ErrOutcomeNotDeclaredExec, decision.Outcome, task.ID))
	}
	if len(actions) == 0 {
		return r.settleOutcome(ctx, task, protocol.ReasonOutcomeDropped, map[string]any{
			"taskId": task.ID, "capability": task.Capability,
			"outcome": decision.Outcome, "params": decision.Params,
		})
	}
	plan, err := r.PlanFromOutcome(ctx, task, decision)
	if err != nil {
		return r.outcomeError(ctx, task, err)
	}
	err = r.db.CreateOutcomeDispatch(ctx, store.OutcomeDispatchInputs{
		NamespaceID:  task.NamespaceID,
		TraceID:      task.TraceID,
		ParentTaskID: task.ID,
		Now:          r.Now(),
		Tasks:        plan.Tasks(task.ID),
		Failures:     plan.FailureInputs(),
		Prunes:       plan.PruneInputs(),
	})
	if errors.Is(err, store.ErrOutcomeAlreadyDispatched) {
		return nil
	}
	if err != nil {
		return r.outcomeError(ctx, task, err)
	}
	return nil
}

// DispatchTerminal 是终态后置动作的唯一入口：成功走结局表（#522），失败/放弃走兜底事实（#700）。
//
// 结果回报、停止任务、租约巡检的补偿都走这里，所以「哪条链断了」只有一个判据。
func (r *Router) DispatchTerminal(ctx context.Context, task *store.Task) error {
	if task == nil {
		return nil
	}
	if task.Phase == store.TaskFailed || task.Phase == store.TaskAbandoned {
		return r.DispatchFailure(ctx, task)
	}
	if len(task.Outcomes) == 0 {
		return nil
	}
	return r.DispatchOutcome(ctx, task)
}

func (r *Router) settleOutcome(ctx context.Context, task *store.Task, reason string, payload map[string]any) error {
	if err := r.db.InsertRouteObservation(ctx, task.NamespaceID, task.TraceID, reason, payload); err != nil {
		return err
	}
	return r.db.MarkOutcomeDispatched(ctx, task.ID, r.Now())
}

func (r *Router) outcomeError(ctx context.Context, task *store.Task, cause error) error {
	payload := map[string]any{
		"taskId": task.ID, "capability": task.Capability, "error": cause.Error(),
	}
	if decision := store.ParseDecision(task.Decision); decision != nil {
		payload["outcome"] = decision.Outcome
	}
	if oerr := r.db.InsertRouteObservation(ctx, task.NamespaceID, task.TraceID, protocol.ReasonOutcomeError, payload); oerr != nil {
		return errors.Join(cause, oerr)
	}
	if errors.Is(cause, ErrOutcomeNotDeclaredExec) {
		if merr := r.db.MarkOutcomeDispatched(ctx, task.ID, r.Now()); merr != nil {
			return errors.Join(cause, merr)
		}
	}
	return cause
}

func sortedNames(outcomes map[string][]sourcespec.OutcomeAction) []string {
	names := make([]string, 0, len(outcomes))
	for name := range outcomes {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
