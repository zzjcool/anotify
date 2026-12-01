package auth

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/store"
)

func runSessionMWHeaders(m *SessionManager, sessionID string) (int, http.Header, string) {
	h := m.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	req := httptest.NewRequest(http.MethodGet, "/v1/namespaces/alpha/capabilities", nil)
	if sessionID != "" {
		req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: sessionID})
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code, rec.Header(), rec.Body.String()
}

func authErrorBody(t *testing.T, body string) string {
	t.Helper()
	var doc struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatalf("401 响应体必须是 JSON: %v (body=%q)", err, body)
	}
	if doc.Error == "" {
		t.Fatalf("AuthError 形状要求非空 error 键: %q", body)
	}
	if strings.Contains(body, `"kind":"Status"`) {
		t.Fatalf("中间件 401 是 AuthError401，不是 Status 信封: %q", body)
	}
	return doc.Error
}

func TestSessionMiddlewareUnauthorizedIsJSONAuthError(t *testing.T) {
	db := newSessionTestDB(t)
	m := NewSessionManager(db, time.Hour, false)

	code, header, body := runSessionMWHeaders(m, "")
	if code != http.StatusUnauthorized {
		t.Fatalf("缺 Cookie 应 401, got %d", code)
	}
	if ct := header.Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Fatalf("Content-Type = %q, want application/json（#806：http.Error 发的是 text/plain）", ct)
	}
	if v := header.Get("X-Content-Type-Options"); v != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff（http.Error 自带的嗅探保护不能丢）", v)
	}
	if msg := authErrorBody(t, body); msg != "未登录" {
		t.Fatalf("error 文案 = %q, want 未登录", msg)
	}
	if body != `{"error":"未登录"}` {
		t.Fatalf("401 正文 = %q, want 精确 {\"error\":\"未登录\"}（AUTH-HANDOFF 第 11 行：无尾随换行）", body)
	}
}

func TestSessionMiddlewareDisabledUserIsJSONAuthError(t *testing.T) {
	db := newSessionTestDB(t)
	_, s := seedSession(t, db, "disabled", true, store.Now()+3600)
	m := NewSessionManager(db, time.Hour, false)

	code, header, body := runSessionMWHeaders(m, s.Token)
	if code != http.StatusUnauthorized {
		t.Fatalf("禁用用户应 401, got %d", code)
	}
	if ct := header.Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Fatalf("Content-Type = %q", ct)
	}
	if msg := authErrorBody(t, body); msg != "账户已被禁用，请联系管理员" {
		t.Fatalf("error 文案 = %q, want 账户已被禁用，请联系管理员", msg)
	}
	if header.Get("Set-Cookie") == "" {
		t.Fatal("禁用用户必须清 Cookie")
	}
}
