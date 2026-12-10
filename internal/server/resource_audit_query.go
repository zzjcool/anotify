package server

import (
	"net/http"
	"strings"
	"time"

	"github.com/zzjcool/anotify/internal/store"
)

const auditBeforePreEpoch = int64(-1)

func auditLimitQuery(r *http.Request) (int, error) {
	limit, msg := pageLimitValue(r.URL.Query().Get("limit"), store.AuditDefaultLimit, store.AuditMaxLimit, pageLimitStrict)
	if msg != "" {
		return 0, errStatus(http.StatusBadRequest, reasonBadRequest, msg)
	}
	return limit, nil
}

func auditBeforeQuery(r *http.Request) (int64, error) {
	raw := strings.TrimSpace(r.URL.Query().Get("before"))
	if raw == "" {
		return 0, nil
	}
	at, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return 0, errStatus(http.StatusBadRequest, reasonBadRequest, "before must be an RFC3339 timestamp")
	}
	if sec := at.Unix(); sec > 0 {
		return sec, nil
	}
	return auditBeforePreEpoch, nil
}
