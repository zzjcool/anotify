package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/store"
)

type recoveryTestEnv struct {
	mux      http.Handler
	db       *store.DB
	svc      *auth.Service
	userID   string
	username string
	cookie   *http.Cookie
	rl       *rateLimiters
	password string
}

func newRecoveryTestEnv(t *testing.T) *recoveryTestEnv {
	t.Helper()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	svc, err := auth.NewService(db, auth.Config{
		RPDisplayName: "Anotify Test",
		RPID:          "localhost",
		RPOrigins:     []string{"http://localhost"},
		SessionTTL:    time.Hour,
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}

	uid, err := db.InsertUser(context.Background(), "", "recuser", "Rec User")
	if err != nil {
		t.Fatalf("insert user: %v", err)
	}
	sess, err := svc.Sessions().Create(uid, "Test · Linux")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	// #598⑤：重签要先验身份 —— 有密码的账户给当前密码。
	const reauthPassword = "test-only-not-secret"
	if _, err := svc.SetPassword(uid, "", reauthPassword); err != nil {
		t.Fatalf("set password: %v", err)
	}

	lims := newRateLimiters(Config{})
	authH := &authHandler{svc: svc, db: db, rl: lims}
	sessMW := svc.Sessions().Middleware
	mux := http.NewServeMux()
	mux.Handle("/v1/auth/me", noStore(sessMW(http.HandlerFunc(authH.me))))
	mux.Handle("/v1/auth/passkeys", noStore(sessMW(http.HandlerFunc(authH.passkeysRoot))))
	mux.Handle("/v1/auth/passkeys/", noStore(sessMW(http.HandlerFunc(authH.passkeysItem))))
	mux.Handle("/v1/auth/recovery/regenerate", noStore(sessMW(http.HandlerFunc(authH.recoveryRegenerate))))
	mux.Handle("/v1/auth/recovery/status", noStore(sessMW(http.HandlerFunc(authH.recoveryStatus))))
	mux.Handle("/v1/auth/stepup/passkey/options", noStore(sessMW(http.HandlerFunc(authH.stepUpOptions))))
	mux.Handle("/v1/auth/stepup/passkey", noStore(sessMW(http.HandlerFunc(authH.stepUpAssertion))))
	mux.Handle("/v1/auth/", noStore(http.HandlerFunc(authH.ServeHTTP)))

	return &recoveryTestEnv{
		mux: mux, db: db, svc: svc, userID: uid, username: "recuser", rl: lims,
		cookie:   &http.Cookie{Name: auth.SessionCookieName, Value: sess.Token},
		password: reauthPassword,
	}
}

func recReq(t *testing.T, env *recoveryTestEnv, method, path string, body any, withCookie bool) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if withCookie {
		req.AddCookie(env.cookie)
	}
	rr := httptest.NewRecorder()
	env.mux.ServeHTTP(rr, req)
	return rr
}

func TestRecovery_HTTP_RegenerateLoginStatus(t *testing.T) {
	env := newRecoveryTestEnv(t)

	// 未登录 regenerate → 401
	rr := recReq(t, env, "POST", "/v1/auth/recovery/regenerate", nil, false)
	if rr.Code != 401 {
		t.Fatalf("regenerate without cookie: %d %s", rr.Code, rr.Body.String())
	}

	// #598⑤：登录了但没有身份复核材料 → 403
	rr = recReq(t, env, "POST", "/v1/auth/recovery/regenerate", nil, true)
	if rr.Code != 403 {
		t.Fatalf("regenerate without step-up: %d %s", rr.Code, rr.Body.String())
	}
	rr = recReq(t, env, "POST", "/v1/auth/recovery/regenerate", map[string]string{"currentPassword": "wrong"}, true)
	if rr.Code != 403 {
		t.Fatalf("regenerate with wrong password: %d %s", rr.Code, rr.Body.String())
	}

	rr = recReq(t, env, "POST", "/v1/auth/recovery/regenerate", map[string]string{"currentPassword": env.password}, true)
	if rr.Code != 200 {
		t.Fatalf("regenerate: %d %s", rr.Code, rr.Body.String())
	}
	var regen map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &regen); err != nil {
		t.Fatalf("decode: %v", err)
	}
	codesAny, ok := regen["recoveryCodes"].([]any)
	if !ok || len(codesAny) == 0 {
		t.Fatalf("missing recoveryCodes: %v", regen)
	}
	code := codesAny[0].(string)

	// status
	rr = recReq(t, env, "GET", "/v1/auth/recovery/status", nil, true)
	if rr.Code != 200 {
		t.Fatalf("status: %d %s", rr.Code, rr.Body.String())
	}
	var st map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &st)
	if int(st["unusedCount"].(float64)) != len(codesAny) {
		t.Errorf("unusedCount=%v want %d", st["unusedCount"], len(codesAny))
	}

	// login with recovery code (no cookie)
	rr = recReq(t, env, "POST", "/v1/auth/recovery/login", map[string]string{
		"username": env.username, "code": code,
	}, false)
	if rr.Code != 200 {
		t.Fatalf("login: %d %s", rr.Code, rr.Body.String())
	}
	cookies := rr.Result().Cookies()
	var gotSess string
	for _, c := range cookies {
		if c.Name == auth.SessionCookieName {
			gotSess = c.Value
		}
	}
	if gotSess == "" {
		t.Fatal("login should Set-Cookie session")
	}

	// 一次性：再兑失败
	rr = recReq(t, env, "POST", "/v1/auth/recovery/login", map[string]string{
		"username": env.username, "code": code,
	}, false)
	if rr.Code != 401 {
		t.Fatalf("reuse should 401, got %d %s", rr.Code, rr.Body.String())
	}

	// 新会话应能访问需登录的 status（证明会话中间件一致，可再走 passkeys 补建）
	env.cookie = &http.Cookie{Name: auth.SessionCookieName, Value: gotSess}
	rr = recReq(t, env, "GET", "/v1/auth/recovery/status", nil, true)
	if rr.Code != 200 {
		t.Fatalf("status with recovery session: %d", rr.Code)
	}
	rr = recReq(t, env, "GET", "/v1/auth/passkeys", nil, true)
	if rr.Code != 200 {
		t.Fatalf("passkeys with recovery session should work (re-enroll path), got %d %s", rr.Code, rr.Body.String())
	}
}

func TestRecovery_HTTP_BadLogin(t *testing.T) {
	env := newRecoveryTestEnv(t)
	rr := recReq(t, env, "POST", "/v1/auth/recovery/login", map[string]string{
		"username": env.username, "code": "AAAA-BBBB-CCCC-DDDD",
	}, false)
	if rr.Code != 401 {
		t.Fatalf("bad code: %d", rr.Code)
	}
	rr = recReq(t, env, "POST", "/v1/auth/recovery/login", map[string]string{
		"username": "", "code": "x",
	}, false)
	if rr.Code != 400 {
		t.Fatalf("missing fields: %d", rr.Code)
	}
}

// TestRecovery_HTTP_LoginRateLimitIP 同一 IP 超限 → 429。
func TestRecovery_HTTP_LoginRateLimitIP(t *testing.T) {
	env := newRecoveryTestEnv(t)
	env.rl.recoveryLoginIP = newFixedWindow(3, time.Minute)
	env.rl.recoveryLoginUser = newFixedWindow(100, time.Minute) // 放宽 user 维，只测 IP

	body := map[string]string{"username": env.username, "code": "AAAA-BBBB-CCCC-DDDD"}
	for i := 0; i < 3; i++ {
		rr := recReq(t, env, "POST", "/v1/auth/recovery/login", body, false)
		if rr.Code == 429 {
			t.Fatalf("attempt %d should not be rate-limited yet, got 429", i+1)
		}
		if rr.Code != 401 {
			t.Fatalf("attempt %d: want 401 (bad code), got %d %s", i+1, rr.Code, rr.Body.String())
		}
	}
	rr := recReq(t, env, "POST", "/v1/auth/recovery/login", body, false)
	if rr.Code != 429 {
		t.Fatalf("4th attempt should 429, got %d %s", rr.Code, rr.Body.String())
	}
	if ra := rr.Header().Get("Retry-After"); ra != "60" {
		t.Errorf("Retry-After=%q want 60", ra)
	}
}

// TestRecovery_HTTP_LoginRateLimitUser 同一 username（大小写不敏感）超限 → 429。
func TestRecovery_HTTP_LoginRateLimitUser(t *testing.T) {
	env := newRecoveryTestEnv(t)
	env.rl.recoveryLoginIP = newFixedWindow(100, time.Minute) // 放宽 IP
	env.rl.recoveryLoginUser = newFixedWindow(3, time.Minute)

	for i, user := range []string{env.username, "RecUser", "RECUSER"} {
		rr := recReq(t, env, "POST", "/v1/auth/recovery/login", map[string]string{
			"username": user, "code": "AAAA-BBBB-CCCC-DDDD",
		}, false)
		if rr.Code == 429 {
			t.Fatalf("attempt %d (%q) should not be rate-limited yet, got 429", i+1, user)
		}
		if rr.Code != 401 {
			t.Fatalf("attempt %d: want 401, got %d %s", i+1, rr.Code, rr.Body.String())
		}
	}
	rr := recReq(t, env, "POST", "/v1/auth/recovery/login", map[string]string{
		"username": env.username, "code": "AAAA-BBBB-CCCC-DDDD",
	}, false)
	if rr.Code != 429 {
		t.Fatalf("4th attempt should 429, got %d %s", rr.Code, rr.Body.String())
	}
}

func TestRecovery_HTTP_LoginDisabledAccount(t *testing.T) {
	env := newRecoveryTestEnv(t)
	rr := recReq(t, env, "POST", "/v1/auth/recovery/regenerate", map[string]string{"currentPassword": env.password}, true)
	if rr.Code != 200 {
		t.Fatalf("regenerate: %d %s", rr.Code, rr.Body.String())
	}
	var regen map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &regen); err != nil {
		t.Fatalf("decode: %v", err)
	}
	code := regen["recoveryCodes"].([]any)[0].(string)
	if _, err := env.db.UpdateUserDisabled(context.Background(), env.userID, true); err != nil {
		t.Fatalf("disable: %v", err)
	}

	rr = recReq(t, env, "POST", "/v1/auth/recovery/login", map[string]string{
		"username": env.username, "code": code,
	}, false)
	if rr.Code != 401 {
		t.Fatalf("禁用账号用恢复码登录应 401, got %d body=%s", rr.Code, rr.Body.String())
	}
	msg, _ := decodeBody(t, rr)["error"].(string)
	if msg != "账户已被禁用，请联系管理员" {
		t.Fatalf("文案 = %q，期望固定的「账户已被禁用，请联系管理员」", msg)
	}
}

// TestRecoveryRegenerate_StepUpPasswordRateLimited 重签前的当前密码复核会跑 argon2：
// 盗来的会话不能靠它无限猜密码（#598⑤，口径与 passwordLogin 一致）。
func TestRecoveryRegenerate_StepUpPasswordRateLimited(t *testing.T) {
	env := newRecoveryTestEnv(t)
	for i := 0; i < rlStepUpPasswordUserPerMin; i++ {
		rr := recReq(t, env, "POST", "/v1/auth/recovery/regenerate", map[string]string{"currentPassword": "wrong-password"}, true)
		if rr.Code != 403 {
			t.Fatalf("第 %d 次猜测应 403, got %d %s", i+1, rr.Code, rr.Body.String())
		}
	}
	rr := recReq(t, env, "POST", "/v1/auth/recovery/regenerate", map[string]string{"currentPassword": env.password}, true)
	if rr.Code != 429 {
		t.Fatalf("额度用尽后即使密码正确也应 429, got %d %s", rr.Code, rr.Body.String())
	}
}

// TestStepUp_HTTP_Gates 守住 #598⑤ 的复核入口：匿名、无 Passkey、无效断言都不放行。
func TestStepUp_HTTP_Gates(t *testing.T) {
	env := newRecoveryTestEnv(t)

	if rr := recReq(t, env, "POST", "/v1/auth/stepup/passkey/options", nil, false); rr.Code != 401 {
		t.Fatalf("匿名 stepup options: %d %s", rr.Code, rr.Body.String())
	}
	if rr := recReq(t, env, "POST", "/v1/auth/stepup/passkey/options", nil, true); rr.Code != 400 {
		t.Fatalf("无 Passkey 的账户 stepup options 应 400, got %d %s", rr.Code, rr.Body.String())
	}
	if rr := recReq(t, env, "POST", "/v1/auth/stepup/passkey", map[string]any{"id": "bogus"}, true); rr.Code != 403 {
		t.Fatalf("伪造断言的 stepup: %d %s", rr.Code, rr.Body.String())
	}
}

// TestRecoveryRegenerate_NoPasswordRequiresStepUpToken：无密码账户缺/错 stepUpToken 都是 403。
func TestRecoveryRegenerate_NoPasswordRequiresStepUpToken(t *testing.T) {
	env := newRecoveryTestEnv(t)
	if err := env.db.SetUserPassword(env.userID, "", store.Now()); err != nil {
		t.Fatalf("clear password: %v", err)
	}
	for _, body := range []any{nil, map[string]string{"stepUpToken": "bogus"}} {
		rr := recReq(t, env, "POST", "/v1/auth/recovery/regenerate", body, true)
		if rr.Code != 403 {
			t.Fatalf("无密码账户缺 stepUpToken 应 403, body=%v got %d %s", body, rr.Code, rr.Body.String())
		}
	}
	if _, err := env.db.CountUnusedRecoveryCodes(env.userID); err != nil {
		t.Fatalf("count: %v", err)
	}
}
