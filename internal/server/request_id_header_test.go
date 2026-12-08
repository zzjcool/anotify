package server

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/store"
)

func TestAccessLogSetsRequestIDResponseHeader(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })

	h := accessLog(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}), false)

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
	ok := accessLog(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}), false)
	ok.ServeHTTP(okRec, httptest.NewRequest(http.MethodGet, "/v1/namespaces/alpha/capabilities", nil))
	if okRec.Header().Get("X-Request-Id") == "" {
		t.Fatal("200 响应也必须带 X-Request-Id")
	}
}

// TestMissingCookie401LogsDebugNotWarn 钉住 #806 的第 2 条诉求：缺 Cookie 的探测请求
// 只留一条 Debug（中间件），401 的 Warn **只由 accessLog 写一条**，且带同一个 request_id。
// 双写会把扫描器流量放大成两条日志（issue #245 的同款问题）。
func TestMissingCookie401LogsDebugNotWarn(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })

	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	h := accessLog(auth.NewSessionManager(db, time.Hour, false).Middleware(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})), false,
	)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/namespaces/alpha/capabilities", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("缺 Cookie 应 401, got %d", rec.Code)
	}
	rid := rec.Header().Get("X-Request-Id")

	var sawMissing bool
	var warns int
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			continue
		}
		if m["msg"] == "session cookie missing" {
			sawMissing = true
			if m["level"] != "DEBUG" {
				t.Fatalf("缺 cookie 的中间件日志级别 = %v, want DEBUG（Warn 会与 accessLog 双写）", m["level"])
			}
		}
		if m["level"] == "WARN" {
			warns++
			if m["status"] != float64(http.StatusUnauthorized) {
				t.Fatalf("WARN 记录的 status = %v, want 401", m["status"])
			}
			if m["request_id"] != rid || rid == "" {
				t.Fatalf("WARN 的 request_id = %v, 响应头 = %q，两者必须同一个", m["request_id"], rid)
			}
		}
	}
	if !sawMissing {
		t.Fatal("缺 cookie 的中间件日志没有落 Debug 记录：排查时看不到原因")
	}
	if warns != 1 {
		t.Fatalf("401 的 WARN 记录 = %d 条, want 1（中间件不得再写一条 Warn）", warns)
	}
}
