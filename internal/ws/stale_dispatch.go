package ws

import "sync"

// staleDispatchWindowSec 是派发标记的归因窗口（#739）：过期拒绝只在此窗口内认得到自己那条派发。
const staleDispatchWindowSec int64 = 300

const staleDispatchPruneAt = 4096

type dispatchMark struct {
	nodeID          string
	assignmentID    string
	proposedAttempt int
	until           int64
}

type staleDispatches struct {
	mu     sync.Mutex
	byTask map[string]dispatchMark
}

func (h *Hub) noteDispatched(taskID, nodeID, assignmentID string, proposedAttempt int, now int64) {
	if taskID == "" || nodeID == "" || assignmentID == "" {
		return
	}
	h.dispatched.mu.Lock()
	defer h.dispatched.mu.Unlock()
	if h.dispatched.byTask == nil {
		h.dispatched.byTask = map[string]dispatchMark{}
	}
	if len(h.dispatched.byTask) > staleDispatchPruneAt {
		for id, mark := range h.dispatched.byTask {
			if now >= mark.until {
				delete(h.dispatched.byTask, id) // 顺手回收：过了窗口的标记不再能归因
			}
		}
	}
	h.dispatched.byTask[taskID] = dispatchMark{
		nodeID: nodeID, assignmentID: assignmentID, proposedAttempt: proposedAttempt,
		until: now + staleDispatchWindowSec,
	}
}

// takeDispatched 认领一条匹配的派发标记：同一条派发最多记一次账。
func (h *Hub) takeDispatched(taskID, nodeID, assignmentID string, proposedAttempt int, now int64) bool {
	h.dispatched.mu.Lock()
	defer h.dispatched.mu.Unlock()
	mark, ok := h.dispatched.byTask[taskID]
	if !ok {
		return false
	}
	if now >= mark.until || mark.nodeID != nodeID || mark.assignmentID != assignmentID ||
		mark.proposedAttempt != proposedAttempt {
		return false
	}
	delete(h.dispatched.byTask, taskID)
	return true
}
