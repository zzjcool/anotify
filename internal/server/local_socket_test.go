package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/store"
)

func TestConfigLocalSocketParsingAndValidate(t *testing.T) {
	t.Run("unset defaults beside db", func(t *testing.T) {
		old, had := os.LookupEnv("ANOTIFY_LOCAL_SOCKET")
		t.Cleanup(func() {
			if had {
				_ = os.Setenv("ANOTIFY_LOCAL_SOCKET", old)
			} else {
				_ = os.Unsetenv("ANOTIFY_LOCAL_SOCKET")
			}
		})
		if err := os.Unsetenv("ANOTIFY_LOCAL_SOCKET"); err != nil {
			t.Fatalf("unset env: %v", err)
		}
		dir := t.TempDir()
		t.Setenv("ANOTIFY_DB", filepath.Join(dir, "app.db"))
		cfg := FromEnv()
		want := filepath.Join(dir, "anotify.sock")
		if cfg.LocalSocketPath() != want || cfg.LocalSocket != want {
			t.Fatalf("default socket = %q / %q, want %q", cfg.LocalSocketPath(), cfg.LocalSocket, want)
		}
		other := t.TempDir()
		cfg.DBPath = filepath.Join(other, "other.db")
		if got := cfg.LocalSocketPath(); got != filepath.Join(other, "anotify.sock") {
			t.Fatalf("derived socket after DBPath change = %q", got)
		}
	})

	for _, tc := range []struct {
		name string
		raw  string
		want string
	}{
		{"explicit empty disables", "", ""},
		{"dash disables", "-", ""},
		{"explicit path", "/tmp/custom-anotify.sock", "/tmp/custom-anotify.sock"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ANOTIFY_DB", filepath.Join(t.TempDir(), "app.db"))
			t.Setenv("ANOTIFY_LOCAL_SOCKET", tc.raw)
			cfg := FromEnv()
			if got := cfg.LocalSocketPath(); got != tc.want {
				t.Fatalf("LocalSocketPath() = %q, want %q", got, tc.want)
			}
		})
	}

	t.Run("direct config derives from db", func(t *testing.T) {
		dir := t.TempDir()
		if got := (Config{DBPath: filepath.Join(dir, "app.db")}).LocalSocketPath(); got != filepath.Join(dir, "anotify.sock") {
			t.Fatalf("direct config socket = %q", got)
		}
		if got := (Config{LocalSocket: "-"}).LocalSocketPath(); got != "" {
			t.Fatalf("disabled socket = %q, want empty", got)
		}
	})

	for _, bad := range []string{"tcp://127.0.0.1:9000", "unix:///tmp/anotify.sock", "127.0.0.1:9000", ":9000", "localhost:9000", "127.0.0.1"} {
		t.Run("reject "+bad, func(t *testing.T) {
			cfg := Config{MaxHops: defaultMaxHops, TraceTaskBudget: defaultTraceTaskBudget, LocalSocket: bad}
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), "ANOTIFY_LOCAL_SOCKET") {
				t.Fatalf("Validate(%q) = %v, want ANOTIFY_LOCAL_SOCKET error", bad, err)
			}
		})
	}
	t.Run("accept filesystem path", func(t *testing.T) {
		cfg := Config{MaxHops: defaultMaxHops, TraceTaskBudget: defaultTraceTaskBudget, LocalSocket: filepath.Join(t.TempDir(), "anotify.sock")}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("Validate valid socket path: %v", err)
		}
	})
}

func TestListenLocalSocketLifecycle(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "run", "anotify.sock")
	ln, err := ListenLocalSocket(path)
	if err != nil {
		t.Fatalf("ListenLocalSocket: %v", err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("lstat socket: %v", err)
	}
	if info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("%s is not a socket: %v", path, info.Mode())
	}
	if perm := info.Mode().Perm(); perm != 0o660 {
		t.Fatalf("socket permissions = %o, want 660", perm)
	}
	if _, err := ListenLocalSocket(path); err == nil || !strings.Contains(err.Error(), "already in use") {
		t.Fatalf("active socket must be refused, got %v", err)
	}
	if err := ln.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("socket must be removed after close, lstat err=%v", err)
	}

	stale := filepath.Join(dir, "stale.sock")
	raw, err := net.Listen("unix", stale)
	if err != nil {
		t.Fatalf("make stale socket: %v", err)
	}
	unixLn, ok := raw.(*net.UnixListener)
	if !ok {
		t.Fatalf("listener type = %T", raw)
	}
	unixLn.SetUnlinkOnClose(false)
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw listener: %v", err)
	}
	if _, err := os.Lstat(stale); err != nil {
		t.Fatalf("stale socket should remain: %v", err)
	}
	staleLn, err := ListenLocalSocket(stale)
	if err != nil {
		t.Fatalf("stale socket should be reclaimed: %v", err)
	}
	if err := staleLn.Close(); err != nil {
		t.Fatalf("close stale listener: %v", err)
	}

	regular := filepath.Join(dir, "regular.sock")
	if err := os.WriteFile(regular, []byte("keep"), 0o600); err != nil {
		t.Fatalf("write regular file: %v", err)
	}
	if _, err := ListenLocalSocket(regular); err == nil || !strings.Contains(err.Error(), "not a socket") {
		t.Fatalf("regular file must be refused, got %v", err)
	}
	if data, err := os.ReadFile(regular); err != nil || string(data) != "keep" {
		t.Fatalf("regular file changed: %q err=%v", data, err)
	}
	if _, err := ListenLocalSocket(dir); err == nil {
		t.Fatal("directory path must be refused")
	}
	if _, err := ListenLocalSocket("127.0.0.1:9000"); err == nil {
		t.Fatal("network address must be refused")
	}
}

func localSocketClient(t *testing.T, socketPath string) *http.Client {
	t.Helper()
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socketPath)
		},
	}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport, Timeout: 5 * time.Second}
}

func TestLocalSocketPrincipalIntegration(t *testing.T) {
	app := newProductionAppWithConfig(t, func(cfg *Config) {
		cfg.Registration = registrationOpen
	})
	ctx := context.Background()
	ns, err := app.DB.CreateNamespace(ctx, "local-ns", "Local")
	if err != nil {
		t.Fatalf("create namespace: %v", err)
	}
	member := &store.User{ID: store.NewUserID(), Username: "local-member", DisplayName: "Member", Role: store.RoleMember, CreatedAt: store.Now()}
	if err := app.DB.CreateUser(member); err != nil {
		t.Fatalf("create member: %v", err)
	}
	memberSess, err := app.AuthSvc.Sessions().Create(member.ID, "local socket test")
	if err != nil {
		t.Fatalf("create member session: %v", err)
	}

	socketPath := filepath.Join(t.TempDir(), "anotify.sock")
	ln, err := ListenLocalSocket(socketPath)
	if err != nil {
		t.Fatalf("ListenLocalSocket: %v", err)
	}
	srv := NewLocalHTTPServer("local", app.Handler)
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()
	t.Cleanup(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
		_ = ln.Close()
		select {
		case <-serveErr:
		case <-time.After(5 * time.Second):
		}
	})

	client := localSocketClient(t, socketPath)
	do := func(method, path, body string, cookie *http.Cookie) (int, []byte) {
		t.Helper()
		var reader io.Reader
		if body != "" {
			reader = strings.NewReader(body)
		}
		req, err := http.NewRequest(method, "http://unix"+path, reader)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		return resp.StatusCode, raw
	}

	uid := uint32(os.Geteuid())
	wantID := fmt.Sprintf("local:%d", uid)
	if code, body := do(http.MethodGet, "/v1/auth/me", "", nil); code != http.StatusOK || !bytes.Contains(body, []byte(`"id":"`+wantID+`"`)) || !bytes.Contains(body, []byte(`"role":"admin"`)) {
		t.Fatalf("local /v1/auth/me = %d %s", code, body)
	}
	if code, body := do(http.MethodGet, "/v1/admin/stats", "", nil); code != http.StatusOK {
		t.Fatalf("local admin stats = %d %s", code, body)
	}
	if code, body := do(http.MethodGet, "/v1/namespaces", "", nil); code != http.StatusOK {
		t.Fatalf("local namespaces = %d %s", code, body)
	}
	if code, body := do(http.MethodGet, "/v1/namespaces/local-ns/capabilities", "", nil); code != http.StatusOK {
		t.Fatalf("local capabilities = %d %s", code, body)
	}

	code, raw := do(http.MethodGet, "/v1/system/config", "", nil)
	if code != http.StatusOK {
		t.Fatalf("local get system config = %d %s", code, raw)
	}
	var configDoc map[string]any
	if err := json.Unmarshal(raw, &configDoc); err != nil {
		t.Fatalf("decode system config: %v", err)
	}
	rv := configDoc["metadata"].(map[string]any)["resourceVersion"].(string)
	putBody := fmt.Sprintf(`{"metadata":{"resourceVersion":%q},"retention":{"eventTtlSec":10,"taskTtlSec":20,"resultTtlSec":30}}`, rv)
	if code, body := do(http.MethodPut, "/v1/system/config", putBody, nil); code != http.StatusOK {
		t.Fatalf("local put system config = %d %s", code, body)
	}
	code, raw = do(http.MethodGet, "/v1/system/config", "", nil)
	if code != http.StatusOK {
		t.Fatalf("local reread system config = %d %s", code, raw)
	}
	if err := json.Unmarshal(raw, &configDoc); err != nil {
		t.Fatalf("decode system config: %v", err)
	}
	ret := configDoc["retention"].(map[string]any)
	if ret["eventTtlSec"] != float64(10) || ret["taskTtlSec"] != float64(20) || ret["resultTtlSec"] != float64(30) {
		t.Fatalf("system config retention = %v", ret)
	}

	if code, body := do(http.MethodPut, "/v1/namespaces/local-ns/secrets/token", `{"value":"local-secret"}`, nil); code != http.StatusOK {
		t.Fatalf("local put secret = %d %s", code, body)
	}
	rows, err := app.DB.ListNamespaceSecretAudit(ctx, ns.ID, "token", 0, 10)
	if err != nil || len(rows) == 0 || rows[0].ActorID != wantID {
		t.Fatalf("local secret audit rows = %+v err=%v, want actor %q", rows, err, wantID)
	}

	cookie := &http.Cookie{Name: auth.SessionCookieName, Value: memberSess.Token}
	if code, body := do(http.MethodGet, "/v1/admin/stats", "", cookie); code != http.StatusOK {
		t.Fatalf("local principal with member cookie = %d %s, want admin access", code, body)
	}

	tcp := httptest.NewServer(app.Handler)
	t.Cleanup(tcp.Close)
	req, err := http.NewRequest(http.MethodGet, tcp.URL+"/v1/auth/me", nil)
	if err != nil {
		t.Fatalf("new tcp request: %v", err)
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("tcp request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("public tcp without credentials = %d, want 401", resp.StatusCode)
	}
}

func TestCredentialChainLocalPeerContextAndFailClosed(t *testing.T) {
	app := newProductionAppForTest(t)
	member := &store.User{ID: store.NewUserID(), Username: "peer-member", DisplayName: "Member", Role: store.RoleMember, CreatedAt: store.Now()}
	if err := app.DB.CreateUser(member); err != nil {
		t.Fatalf("create member: %v", err)
	}
	sess, err := app.AuthSvc.Sessions().Create(member.ID, "peer test")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	chain := newCredentialChain(app.DB, app.AuthSvc.Sessions().Middleware, app.AuthSvc.Keys())
	var seen *Principal
	var actor string
	h := chain.Require(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = principalFromContext(r.Context())
		actor = auth.AuditActor(r.Context())
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "/v1/admin/stats", nil)
	req = req.WithContext(auth.WithLocalPeer(req.Context(), auth.LocalPeer{UID: 4242, GID: 4343}))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("local peer request = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}
	if seen == nil || seen.Kind != PrincipalLocal || seen.LocalUID != "4242" || seen.LocalGID != "4343" {
		t.Fatalf("local principal = %+v", seen)
	}
	if actor != "local:4242" {
		t.Fatalf("local audit actor = %q, want local:4242", actor)
	}
	ap := auth.PrincipalFromContext(req.Context())
	if ap != nil {
		t.Fatalf("request context unexpectedly mutated: %+v", ap)
	}

	bad := httptest.NewRequest(http.MethodGet, "/v1/admin/stats", nil)
	bad = bad.WithContext(auth.WithLocalPeerError(bad.Context(), errors.New("peer cred unavailable")))
	bad.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sess.Token})
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, bad)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("invalid local peer with session cookie = %d, want 401", rr.Code)
	}
}
