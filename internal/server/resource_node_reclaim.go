package server

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/store"
)

type nodeSlotReclaimRequest struct {
	Confirm bool   `json:"confirm"`
	Reason  string `json:"reason"`
}

type nodeSlotReclaimDoc struct {
	Status         string `json:"status"`
	Node           string `json:"node"`
	Slot           int    `json:"slot"`
	TaskID         string `json:"taskId,omitempty"`
	Attempt        int    `json:"attempt,omitempty"`
	ReclaimReason  string `json:"reclaimReason"`
	OperatorReason string `json:"reason"`
	Reaped         bool   `json:"reaped"`
	Released       bool   `json:"released"`
	AttemptMissing bool   `json:"attemptMissing"`
}

func (a *nodeAPI) reclaimSlot(w http.ResponseWriter, r *http.Request) {
	rawSlot := strings.TrimSpace(r.PathValue("slot"))
	slot, perr := strconv.Atoi(rawSlot)
	if perr != nil || slot < 0 {
		writeAPIError(w, errStatus(http.StatusBadRequest, reasonBadRequest,
			"slot must be a non-negative integer"))
		return
	}
	var body nodeSlotReclaimRequest
	if err := decodeActionBody(r, &body); err != nil {
		writeAPIError(w, err)
		return
	}
	if !body.Confirm {
		writeAPIError(w, errStatus(http.StatusBadRequest, "confirmation_required",
			`manual slot reclaim requires {"confirm":true}: it asserts the machine or process is gone`))
		return
	}
	reason := strings.TrimSpace(body.Reason)
	if reason == "" {
		writeAPIError(w, errStatus(http.StatusBadRequest, "reason_required",
			"reason is required (recorded in the audit log)"))
		return
	}
	n, err := a.nodeByName(r.Context(), r.PathValue("name"))
	if err != nil {
		writeAPIError(w, err)
		return
	}
	res, err := a.d.DB.ReclaimSlotManually(r.Context(), n.ID, slot, taskNowSeconds(a.d))
	if err != nil {
		writeAPIError(w, err)
		return
	}
	a.d.logger().Info("node slot reclaimed",
		"event", "api.nodes.slot_reclaim",
		"node", n.Name, "node_id", n.ID, "slot", slot,
		"task_id", res.TaskID, "attempt", res.Attempt,
		"reaped", res.Reaped, "released", res.Released,
		"operator_reason", reason, "actor", auth.UserIDFromContext(r.Context()))
	status := "reclaimed"
	if !res.Released {
		status = "already_idle"
	}
	writeJSON(w, http.StatusOK, nodeSlotReclaimDoc{
		Status:         status,
		Node:           n.Name,
		Slot:           slot,
		TaskID:         res.TaskID,
		Attempt:        res.Attempt,
		ReclaimReason:  store.ReclaimReasonManual,
		OperatorReason: reason,
		Reaped:         res.Reaped,
		Released:       res.Released,
		AttemptMissing: res.AttemptMissing,
	})
}
