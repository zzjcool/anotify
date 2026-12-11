package ws

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/store"
)

// 本文件是 #722 的派发侧真话：一台可用节点都没有时，任务状态与日志都必须说出来。

// noCandidateRewarnSec 是同一条任务的告警重申间隔：派发扫描每 250ms 一轮，不节流等于没告警。
const noCandidateRewarnSec int64 = 600

const noCandidatePruneAt = 4096

type noCandidateMark struct {
	reason   string
	warnedAt int64
}

type noCandidates struct {
	mu     sync.Mutex
	byTask map[string]noCandidateMark
}

func (n *noCandidates) warnDue(taskID, reason string, now int64) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.byTask == nil {
		n.byTask = map[string]noCandidateMark{}
	}
	if len(n.byTask) > noCandidatePruneAt {
		for id, mark := range n.byTask {
			if now-mark.warnedAt >= noCandidateRewarnSec {
				delete(n.byTask, id)
			}
		}
	}
	if mark, seen := n.byTask[taskID]; seen && mark.reason == reason &&
		now-mark.warnedAt < noCandidateRewarnSec {
		return false
	}
	n.byTask[taskID] = noCandidateMark{reason: reason, warnedAt: now}
	return true
}

func (n *noCandidates) forget(taskID string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	delete(n.byTask, taskID)
}

// noteNoCandidate 把「一台可用节点都没有」落成等待原因，并在原因变化时告警（#722）。
func (h *Hub) noteNoCandidate(ctx context.Context, task *store.Task, reasons map[string]string, now int64) {
	reason := string(protocol.WaitingReasonForNodes(reasons))
	h.countNoCandidate(reason)
	if task.WaitingReason != reason {
		if _, err := h.db.SetTaskWaitingReason(ctx, task.ID, reason); err != nil {
			h.log.Warn("record waiting reason failed", "task_id", task.ID, "reason", reason, "err", err)
			return
		}
		task.WaitingReason = reason
	}
	if !h.blocked.warnDue(task.ID, reason, now) {
		return
	}
	attrs := []any{
		"event", "hub.dispatch.no_candidate",
		"task_id", task.ID,
		"namespace_id", task.NamespaceID,
		"capability", task.Capability,
		"version", task.Version,
		"digest", task.Digest,
		"waiting_reason", reason,
		"node_reasons", reasonBreakdown(reasons),
	}
	if detail := h.deploymentFailureDetail(ctx, task); detail != "" {
		attrs = append(attrs, "node_deploy_error", detail)
	}
	h.log.Warn("task has no eligible node: it stays pending until the capability is deployed to a node",
		attrs...)
}

func reasonBreakdown(reasons map[string]string) string {
	counts := make(map[string]int, len(reasons))
	for _, reason := range reasons {
		counts[reason]++
	}
	codes := make([]string, 0, len(counts))
	for code := range counts {
		codes = append(codes, code)
	}
	sort.Strings(codes)
	parts := make([]string, 0, len(codes))
	for _, code := range codes {
		parts = append(parts, fmt.Sprintf("%s×%d", code, counts[code]))
	}
	return strings.Join(parts, ",")
}

func (h *Hub) deploymentFailureDetail(ctx context.Context, task *store.Task) string {
	rows, err := h.db.ListDeploymentsByCapabilityName(ctx, task.NamespaceID, task.Capability)
	if err != nil {
		return ""
	}
	detail := ""
	for _, dp := range rows {
		if dp == nil || dp.Digest != task.Digest || dp.State != store.DeploymentFailed {
			continue
		}
		if text := strings.TrimSpace(dp.Reason); text != "" {
			detail = text
		}
	}
	return detail
}
