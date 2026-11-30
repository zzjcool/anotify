package server

import (
	"errors"
	"net/http"
	"strings"

	"github.com/zzjcool/anotify/internal/route"
	"github.com/zzjcool/anotify/internal/source"
)

const (
	reasonEventNotReplayable = "event_not_replayable"
	reasonSourceMissing      = "source_missing"
)

type eventReplayRequest struct {
	DryRun bool `json:"dryRun"`
}

type eventReplayDoc struct {
	DryRun              bool               `json:"dryRun"`
	ReplayedFromEventID string             `json:"replayedFromEventId"`
	EventID             string             `json:"eventId"`
	TraceID             string             `json:"traceId"`
	Tasks               []srcReceiptTask   `json:"tasks"`
	Pruned              []route.Prune      `json:"pruned"`
	Targets             []srcPreviewTarget `json:"targets"`
}

func (a *taskAPI) replayEvent(w http.ResponseWriter, r *http.Request) {
	ns, err := a.d.authorizePathNamespace(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	eventID := strings.TrimSpace(r.PathValue("eventId"))
	if eventID == "" {
		writeAPIError(w, errStatus(http.StatusBadRequest, reasonBadRequest, "eventId is required"))
		return
	}
	var body eventReplayRequest
	if err := decodeActionBody(r, &body); err != nil {
		writeAPIError(w, err)
		return
	}
	if a.d.Sources == nil {
		writeAPIError(w, errStatus(http.StatusServiceUnavailable, reasonInternal, "source service is not configured"))
		return
	}
	res, err := a.d.Sources.Replay(r.Context(), ns, eventID, body.DryRun)
	if err != nil {
		writeAPIError(w, replayEventError(err))
		return
	}
	writeJSON(w, http.StatusOK, eventReplayDocOf(res))
}

func replayEventError(err error) error {
	switch {
	case errors.Is(err, source.ErrEventNotReplayable):
		return errStatus(http.StatusConflict, reasonEventNotReplayable, err.Error())
	case errors.Is(err, source.ErrSourceMissing):
		return errStatus(http.StatusConflict, reasonSourceMissing, err.Error())
	case errors.Is(err, source.ErrSourceDisabled):
		return errStatus(http.StatusConflict, reasonSourceDisabled, err.Error())
	case errors.Is(err, source.ErrBadPayload):
		return errStatus(http.StatusBadRequest, reasonBadRequest, err.Error())
	}
	return err
}

func eventReplayDocOf(res *source.ReplayResult) eventReplayDoc {
	doc := eventReplayDoc{
		Tasks:   []srcReceiptTask{},
		Pruned:  []route.Prune{},
		Targets: []srcPreviewTarget{},
	}
	if res == nil {
		return doc
	}
	doc.DryRun = res.DryRun
	doc.ReplayedFromEventID = res.ReplayedFromEventID
	if res.DryRun {
		preview := srcPreviewDocOf(res.Preview)
		doc.Pruned = preview.Pruned
		doc.Targets = preview.Targets
		return doc
	}
	receipt := srcReceiptDocOf(res.Receipt)
	doc.EventID, doc.TraceID = receipt.EventID, receipt.TraceID
	doc.Tasks, doc.Pruned = receipt.Tasks, receipt.Pruned
	return doc
}
