package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/authn"
	"github.com/zzjcool/anotify/internal/source"
	"github.com/zzjcool/anotify/internal/sourcespec"
)

type eventIngestAPI struct {
	d    *serverDeps
	keys *auth.KeyManager
}

func newEventIngestAPI(d *serverDeps, keys *auth.KeyManager) *eventIngestAPI {
	return &eventIngestAPI{d: d, keys: keys}
}

func (a *eventIngestAPI) register(mux *http.ServeMux) {
	mux.Handle("POST /v1/namespaces/{namespace}/events", noStore(a.d.backpressure(http.HandlerFunc(a.ingest))))
}

type eventIngestRequest struct {
	Source  string          `json:"source"`
	Type    string          `json:"type"`
	ID      string          `json:"id"`
	IDemKey string          `json:"idemKey"`
	Payload json.RawMessage `json:"payload"`
}

func (a *eventIngestAPI) ingest(w http.ResponseWriter, r *http.Request) {
	token := authn.BearerToken(r.Header.Get("Authorization"))
	if token == "" {
		writeStatus(w, http.StatusUnauthorized, reasonUnauthorized, auth.ErrUnauthorized.Error(), nil)
		return
	}
	userID, scopes, err := a.keys.ValidateKey(token)
	if err != nil {
		writeStatus(w, http.StatusUnauthorized, reasonUnauthorized, auth.ErrUnauthorized.Error(), nil)
		return
	}
	if !auth.HasScope(scopes, auth.ScopeNotifySend) {
		writeStatus(w, http.StatusForbidden, reasonForbidden, auth.ErrForbidden.Error(), nil)
		return
	}

	namespace := strings.TrimSpace(r.PathValue("namespace"))
	if namespace == "" {
		namespace = strings.TrimSpace(r.PathValue("ns"))
	}
	if namespace == "" {
		writeStatus(w, http.StatusBadRequest, reasonBadRequest, "namespace is required", nil)
		return
	}
	if a.d == nil || a.d.DB == nil || a.d.Sources == nil {
		writeStatus(w, http.StatusInternalServerError, reasonInternal, "event ingress is not configured", nil)
		return
	}
	ns, err := resolveNamespaceForUser(r.Context(), a.d.DB, userID, namespace)
	if err != nil {
		writeAPIError(w, err)
		return
	}

	raw, err := readJSONBody(r, sourcespec.DefaultWebhookMaxBodyBytes)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	var req eventIngestRequest
	if err := srcDecodeJSON(raw, &req, false); err != nil {
		writeAPIError(w, err)
		return
	}
	if req.ID == "" { // 早期文档教的 idemKey（#593）：id 优先，别名只在 id 为空时补位
		req.ID = req.IDemKey
	}
	sourceName := strings.TrimSpace(req.Source)
	if sourceName == "" {
		writeStatus(w, http.StatusBadRequest, reasonBadRequest, "source is required", nil)
		return
	}

	src, err := a.d.DB.GetSourceByName(r.Context(), ns.ID, sourceName)
	if err != nil {
		writeSourceError(w, err)
		return
	}
	if !src.Enabled {
		writeStatus(w, http.StatusNotFound, reasonNotFound, "source is disabled", nil)
		return
	}

	receipt, err := a.d.Sources.Ingest(r.Context(), source.Input{
		Source:     src,
		Type:       req.Type,
		DeliveryID: req.ID,
		Payload:    req.Payload,
	})
	if err != nil {
		writeSourceError(w, err)
		return
	}
	if receipt == nil {
		writeInternal(w, errors.New("event ingest returned no receipt"))
		return
	}
	writeJSON(w, http.StatusOK, srcReceiptDocOf(receipt))
}
