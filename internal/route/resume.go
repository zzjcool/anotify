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

func (r *Router) resumePlan(ctx context.Context, task *store.Task, resume *artifact.Resume, reason string) (*resumeOutcome, error) {
	if resume == nil || task == nil {
		return nil, nil
	}
	if resume.Mode != artifact.ResumeModeRerun {
		return nil, nil
	}
	if reason == protocol.ReasonResumePreCheckFailed || reason == protocol.ReasonCancelledByUser ||
		reason == protocol.ReasonAbandonedByUser {
		return nil, nil
	}
	if !resume.AllowsReason(reason) {
		return nil, nil
	}
	if task.CapabilityID == "" || task.Digest == "" || task.Version <= 0 {
		return nil, nil
	}
	// 软删比停用更硬（#862）：续跑也是新触发，不许把已删版本再派回节点执行一遍。
	if _, err := r.db.GetCapabilityByID(ctx, task.NamespaceID, task.CapabilityID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("自动续跑: %w", err)
	}
	// 停用 = 不再接受新触发（capability-lifecycle §6.1），自动续跑也是新触发。
	accepting, err := r.capabilityAccepting(ctx, task.NamespaceID, task.Capability)
	if err != nil {
		return nil, fmt.Errorf("自动续跑: %w", err)
	}
	if !accepting {
		return nil, nil
	}
	root, err := r.db.ResumeChainRoot(ctx, task.NamespaceID, task.TraceID, task.ID)
	if err != nil {
		return nil, fmt.Errorf("自动续跑: %w", err)
	}
	used, err := r.db.CountResumeRounds(ctx, task.NamespaceID, task.TraceID, root)
	if err != nil {
		return nil, fmt.Errorf("自动续跑: %w", err)
	}
	rounds := resume.EffectiveMaxRounds()
	if used >= rounds {
		return nil, nil
	}
	prune, err := r.checkBudgetWithin(ctx, task.NamespaceID, task.TraceID, task.ID, 0)
	if err != nil {
		return nil, fmt.Errorf("自动续跑: %w", err)
	}
	if prune != nil {
		return nil, nil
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
		return nil, fmt.Errorf("自动续跑: marshal: %w", err)
	}
	return &resumeOutcome{
		Task: rerun,
		Fact: store.Event{
			NamespaceID: task.NamespaceID, TraceID: task.TraceID,
			Type: protocol.ReasonAutoResumed, Payload: payload, CreatedAt: r.Now(),
		},
		Root:      root,
		MaxRounds: rounds,
	}, nil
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
