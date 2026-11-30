package ws

import (
	"sync"

	"github.com/zzjcool/anotify/internal/store"
)

const dispatchResendIntervalSec int64 = 5

const dispatchSentPruneAt = 1024

type dispatchSendMark struct {
	nodeID string
	sess   *Session
	at     int64
}

type dispatchSends struct {
	mu           sync.Mutex
	byAssignment map[string]dispatchSendMark
}

func (h *Hub) noteDispatchSent(taskID, nodeID, assignmentID string, sess *Session, now int64) {
	if taskID == "" || nodeID == "" || assignmentID == "" || sess == nil {
		return
	}
	h.sent.mu.Lock()
	defer h.sent.mu.Unlock()
	if h.sent.byAssignment == nil {
		h.sent.byAssignment = map[string]dispatchSendMark{}
	}
	if len(h.sent.byAssignment) > dispatchSentPruneAt {
		for key, mark := range h.sent.byAssignment {
			if now-mark.at >= dispatchResendIntervalSec {
				delete(h.sent.byAssignment, key)
			}
		}
	}
	h.sent.byAssignment[dispatchKey(taskID, assignmentID)] = dispatchSendMark{
		nodeID: nodeID, sess: sess, at: now,
	}
}

func (h *Hub) dispatchFrameFresh(task *store.Task, now int64) bool {
	if task.AssignmentID == "" || task.NodeID == nil || task.AssignmentExpiresAt == nil ||
		*task.AssignmentExpiresAt <= now {
		return false
	}
	sess := h.session(*task.NodeID)
	if sess == nil {
		return false
	}
	h.sent.mu.Lock()
	defer h.sent.mu.Unlock()
	mark, ok := h.sent.byAssignment[dispatchKey(task.ID, task.AssignmentID)]
	return ok && mark.nodeID == *task.NodeID && mark.sess == sess &&
		now-mark.at < dispatchResendIntervalSec
}
