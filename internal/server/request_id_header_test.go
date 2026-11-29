package server

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAccessLogSetsRequestIDResponseHeader(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })

	h := accessLog(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/namespaces/alpha/capabilities", nil))

	rid := rec.Header().Get("X-Request-Id")
	if rid == "" {
		t.Fatal("响应头缺 X-Request-Id：前端报错拿不到 id 就无法关联服务端日志（#806）")
	}

	var logged string
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			continue
		}
		if v, ok := m["request_id"].(string); ok && v != "" {
			logged = v
		}
	}
	if logged != rid {
		t.Fatalf("响应头 X-Request-Id = %q, 日志 request_id = %q，两者必须同一个", rid, logged)
	}

	okRec := httptest.NewRecorder()
	ok := accessLog(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	ok.ServeHTTP(okRec, httptest.NewRequest(http.MethodGet, "/v1/namespaces/alpha/capabilities", nil))
	if okRec.Header().Get("X-Request-Id") == "" {
		t.Fatal("200 响应也必须带 X-Request-Id")
	}
}
