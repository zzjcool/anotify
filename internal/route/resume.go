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

type resumeOutcome struct {
	Task      *store.Task
	Fact      store.Event
	Root      string
	MaxRounds int
}

// 自动续跑被跳过的原因码，落进失败事实 payload.resumeSkipped（#862 review 2）。
const (
	resumeSkipRoundsExhausted    = "rounds_exhausted"
	resumeSkipCapabilityDisabled = "capability_disabled"
	resumeSkipVersionDeleted     = "version_deleted"
	resumeSkipBudget             = "budget"
	resumeSkipStopIntent         = "stop_intent"
	resumeSkipReasonNotAllowed   = "reason_not_allowed"
	resumeSkipMode               = "mode_unsupported"
	resumeSkipNoPinnedVersion    = "no_pinned_version"
)

// resumePlan 返回（要建的续跑任务，跳过原因，错误）；能力没声明 resume 时跳过原因为空串。
func (r *Router) resumePlan(ctx context.Context, task *store.Task, resume *artifact.Resume, reason string) (*resumeOutcome, string, error) {
	if resume == nil || task == nil {
		return nil, "", nil
	}
	if resume.Mode != artifact.ResumeModeRerun {
		return nil, resumeSkipMode, nil
	}
	// 人的 cancel / abandon 永不再续（#801）：判据是落库的停止意图，不是失败码（reason 允许是人话）。
	if task.StopIntent != "" || task.Phase == store.TaskCancelled {
		return nil, resumeSkipStopIntent, nil
	}
	if reason == protocol.ReasonResumePreCheckFailed || reason == protocol.ReasonCancelledByUser ||
		reason == protocol.ReasonAbandonedByUser {
		return nil, resumeSkipStopIntent, nil
	}
	if !resume.AllowsReason(reason) {
		return nil, resumeSkipReasonNotAllowed, nil
	}
	if task.CapabilityID == "" || task.Digest == "" || task.Version <= 0 {
		return nil, resumeSkipNoPinnedVersion, nil
	}
	// 软删比停用更硬（#862）：续跑也是新触发，不许把已删版本再派回节点执行一遍。
	if _, err := r.db.GetCapabilityByID(ctx, task.NamespaceID, task.CapabilityID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, resumeSkipVersionDeleted, nil
		}
		return nil, "", fmt.Errorf("自动续跑: %w", err)
	}
	// 停用 = 不再接受新触发（capability-lifecycle §6.1），自动续跑也是新触发。
	accepting, err := r.capabilityAccepting(ctx, task.NamespaceID, task.Capability)
	if err != nil {
		return nil, "", fmt.Errorf("自动续跑: %w", err)
	}
	if !accepting {
		return nil, resumeSkipCapabilityDisabled, nil
	}
	root, err := r.db.ResumeChainRoot(ctx, task.NamespaceID, task.TraceID, task.ID)
	if err != nil {
		return nil, "", fmt.Errorf("自动续跑: %w", err)
	}
	used, err := r.db.CountResumeRounds(ctx, task.NamespaceID, task.TraceID, root)
	if err != nil {
		return nil, "", fmt.Errorf("自动续跑: %w", err)
	}
	rounds := resume.EffectiveMaxRounds()
	if used >= rounds {
		return nil, resumeSkipRoundsExhausted, nil
	}
	prune, err := r.checkBudgetWithin(ctx, task.NamespaceID, task.TraceID, task.ID, 0)
	if err != nil {
		return nil, "", fmt.Errorf("自动续跑: %w", err)
	}
	if prune != nil {
		return nil, resumeSkipBudget, nil
	}
	rerun := &store.Task{
		ID:           store.NewTaskID(),
		NamespaceID:  task.NamespaceID,
		TraceID:      task.TraceID,
		CapabilityID: task.CapabilityID,
		Capability:   task.Capability,
		Version:      task.Version,
		Digest:       task.Digest,
		Params:       append(json.RawMessage(nil), task.Params...),
		// 建行快照（#522/#807）：漏掉 = 成功终态不铸决策凭据，DispatchTerminal 直接 return。
		Outcomes:       append(json.RawMessage(nil), task.Outcomes...),
		ConcurrencyKey: task.ConcurrencyKey,
		Phase:          store.TaskPending,
		CreatedAt:      r.Now(),
		RerunOf:        task.ID,
	}
	payload, err := json.Marshal(map[string]any{
		"taskId": task.ID, "rerunTaskId": rerun.ID, "resumeRoot": root,
		"capability": task.Capability, "failureReason": reason,
		"round": used + 1, "maxRounds": rounds,
	})
	if err != nil {
		return nil, "", fmt.Errorf("自动续跑: marshal: %w", err)
	}
	return &resumeOutcome{
		Task: rerun,
		Fact: store.Event{
			NamespaceID: task.NamespaceID, TraceID: task.TraceID,
			Type: protocol.ReasonAutoResumed, Payload: payload, CreatedAt: r.Now(),
		},
		Root:      root,
		MaxRounds: rounds,
	}, "", nil
}

const ResumeBlockedParam = "resume_blocked"

func platformParams(task *store.Task, reason string) map[string]any {
	out := map[string]any{}
	if reason != "" {
		out[FallbackReasonParam] = reason
	}
	if task != nil && TaskFailureReason(task) == protocol.ReasonResumePreCheckFailed {
		out[ResumeBlockedParam] = task.Error
	}
	return out
}
