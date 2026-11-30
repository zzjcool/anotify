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
	mu sync.Mutex
	// 按 (task, assignment) 记：迟到的拒绝常在下一次派发后才到，按 task 存单条会被覆盖 →
	// 永远归因失败、计数恒为 0（#750 ②：hub 丢了 6+ 次 reject，那一列仍是 0）。
	byAssignment map[string]dispatchMark
}

func (h *Hub) noteDispatched(taskID, nodeID, assignmentID string, proposedAttempt int, now int64) {
	if taskID == "" || nodeID == "" || assignmentID == "" {
		return
	}
	h.dispatched.mu.Lock()
	defer h.dispatched.mu.Unlock()
	if h.dispatched.byAssignment == nil {
		h.dispatched.byAssignment = map[string]dispatchMark{}
	}
	if len(h.dispatched.byAssignment) > staleDispatchPruneAt {
		for key, mark := range h.dispatched.byAssignment {
			if now >= mark.until {
				delete(h.dispatched.byAssignment, key) // 顺手回收：过了窗口的标记不再能归因
			}
		}
	}
	h.dispatched.byAssignment[dispatchKey(taskID, assignmentID)] = dispatchMark{
		nodeID: nodeID, assignmentID: assignmentID, proposedAttempt: proposedAttempt,
		until: now + staleDispatchWindowSec,
	}
}

// takeDispatched 认领一条匹配的派发标记：同一条派发最多记一次账。
func (h *Hub) takeDispatched(taskID, nodeID, assignmentID string, proposedAttempt int, now int64) bool {
	h.dispatched.mu.Lock()
	defer h.dispatched.mu.Unlock()
	key := dispatchKey(taskID, assignmentID)
	mark, ok := h.dispatched.byAssignment[key]
	if !ok {
		return false
	}
	if now >= mark.until || mark.nodeID != nodeID || mark.assignmentID != assignmentID ||
		mark.proposedAttempt != proposedAttempt {
		return false
	}
	delete(h.dispatched.byAssignment, key)
	return true
}

// dispatchKey 让同一任务的不同候选互不覆盖。
func dispatchKey(taskID, assignmentID string) string {
	return taskID + "\x00" + assignmentID
}
