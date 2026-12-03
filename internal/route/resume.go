package route

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/zzjcool/anotify/internal/artifact"
	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/store"
)

type resumeOutcome struct {
	Task *store.Task
	Fact store.Event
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
	used, err := r.db.CountRouteObservations(ctx, task.NamespaceID, task.TraceID, protocol.ReasonAutoResumed)
	if err != nil {
		return nil, fmt.Errorf("自动续跑: %w", err)
	}
	rounds := resume.EffectiveMaxRounds()
	if used >= rounds {
		return nil, nil
	}
	prune, err := r.checkBudgetWithin(ctx, task.NamespaceID, task.TraceID, task.ID, FallbackClosingQuota)
	if err != nil {
		return nil, fmt.Errorf("自动续跑: %w", err)
	}
	if prune != nil {
		return nil, nil
	}
	payload, err := json.Marshal(map[string]any{
		"taskId": task.ID, "capability": task.Capability,
		"failureReason": reason, "round": used + 1, "maxRounds": rounds,
	})
	if err != nil {
		return nil, fmt.Errorf("自动续跑: marshal: %w", err)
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
		Phase:        store.TaskPending,
		CreatedAt:    r.Now(),
		RerunOf:      task.ID,
	}
	return &resumeOutcome{
		Task: rerun,
		Fact: store.Event{
			NamespaceID: task.NamespaceID, TraceID: task.TraceID,
			Type: protocol.ReasonAutoResumed, Payload: payload, CreatedAt: r.Now(),
		},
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
