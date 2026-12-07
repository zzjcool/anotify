package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-webauthn/webauthn/protocol"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/auth/authtest"
	"github.com/zzjcool/anotify/internal/store"
)

type recoveryTestEnv struct {
	mux          http.Handler
	db           *store.DB
	svc          *auth.Service
	userID       string
	username     string
	cookie       *http.Cookie
	rl           *rateLimiters
	password     string
	sessionStart int64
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
	tok := "test-session-" + uid
	now := store.Now()
	sess := &store.Session{
		ID:         store.NewSessionID(),
		UserID:     uid,
		TokenHash:  auth.HashSessionToken(tok),
		DeviceName: "Test · Linux",
		CreatedAt:  now - 3600,
		ExpiresAt:  now + 3600,
		LastSeen:   now - 3600,
	}
	if err := db.CreateSession(sess); err != nil {
		t.Fatalf("create session: %v", err)
	}
	const reauthPassword = "test-only-not-secret"
	if _, err := svc.SetPassword(uid, "", reauthPassword); err != nil {
		t.Fatalf("set password: %v", err)
	}
	pwRec, err := db.GetUserPassword(uid)
	if err != nil {
		t.Fatalf("get password: %v", err)
	}
	if err := db.SetUserPassword(uid, pwRec.Hash, now-7200); err != nil {
		t.Fatalf("backdate password: %v", err)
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
	mux.Handle("/v1/auth/password", noStore(sessMW(http.HandlerFunc(authH.password))))
	mux.Handle("/v1/auth/", noStore(http.HandlerFunc(authH.ServeHTTP)))

	return &recoveryTestEnv{
		mux: mux, db: db, svc: svc, userID: uid, username: "recuser", rl: lims,
		cookie:       &http.Cookie{Name: auth.SessionCookieName, Value: tok},
		password:     reauthPassword,
		sessionStart: sess.CreatedAt,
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

func passkeyStepUpToken(t *testing.T, env *recoveryTestEnv, authn *authtest.Authenticator) (string, int) {
	t.Helper()
	rr := recReq(t, env, "POST", "/v1/auth/stepup/passkey/options", nil, true)
	if rr.Code != 200 {
		return "", rr.Code
	}
	var assertion protocol.CredentialAssertion
	if err := json.Unmarshal(rr.Body.Bytes(), &assertion); err != nil {
		t.Fatalf("decode assertion options: %v", err)
	}
	body, err := authn.Assertion(&assertion)
	if err != nil {
		t.Fatalf("sign assertion: %v", err)
	}
	req := httptest.NewRequest("POST", "/v1/auth/stepup/passkey", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(env.cookie)
	rec := httptest.NewRecorder()
	env.mux.ServeHTTP(rec, req)
	if rec.Code != 200 {
		return "", rec.Code
	}
	var out struct {
		StepUpToken string `json:"stepUpToken"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode step-up result: %v", err)
	}
	return out.StepUpToken, rec.Code
}

// TestStepUpPasskey_HTTP_PipelineAllowsRegenerate 是 #598⑤ 的成功路径（review 第 3 条）：
// options → 签名 → stepUpToken → 重签 200，坏掉时只表现为「无密码账户永远无法重签」。
func TestStepUpPasskey_HTTP_PipelineAllowsRegenerate(t *testing.T) {
	env := newRecoveryTestEnv(t)
	if err := env.db.SetUserPassword(env.userID, "", store.Now()); err != nil {
		t.Fatalf("clear password: %v", err)
	}
	authn, err := authtest.New()
	if err != nil {
		t.Fatalf("authtest.New: %v", err)
	}
	pk, err := authn.Passkey(env.userID, "test-passkey", env.sessionStart-60)
	if err != nil {
		t.Fatalf("passkey row: %v", err)
	}
	if err := env.db.CreatePasskey(pk); err != nil {
		t.Fatalf("create passkey: %v", err)
	}

	token, code := passkeyStepUpToken(t, env, authn)
	if code != 200 || token == "" {
		t.Fatalf("Passkey 复核应换到一次性凭证: code=%d token=%q", code, token)
	}
	rr := recReq(t, env, "POST", "/v1/auth/recovery/regenerate", map[string]string{"stepUpToken": token}, true)
	if rr.Code != 200 {
		t.Fatalf("带合法 stepUpToken 的重签应 200, got %d %s", rr.Code, rr.Body.String())
	}
	var regen map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &regen); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if codes, ok := regen["recoveryCodes"].([]any); !ok || len(codes) == 0 {
		t.Fatalf("missing recoveryCodes: %v", regen)
	}
	if rr := recReq(t, env, "POST", "/v1/auth/recovery/regenerate", map[string]string{"stepUpToken": token}, true); rr.Code != 403 {
		t.Fatalf("stepUpToken 第二次使用应 403, got %d %s", rr.Code, rr.Body.String())
	}
}

// TestStepUpPasskey_HTTP_RejectsCredentialRegisteredInThisSession：本会话里加的 Passkey 不算复核材料。
func TestStepUpPasskey_HTTP_RejectsCredentialRegisteredInThisSession(t *testing.T) {
	env := newRecoveryTestEnv(t)
	if err := env.db.SetUserPassword(env.userID, "", store.Now()); err != nil {
		t.Fatalf("clear password: %v", err)
	}
	authn, err := authtest.New()
	if err != nil {
		t.Fatalf("authtest.New: %v", err)
	}
	pk, err := authn.Passkey(env.userID, "attacker-passkey", store.Now())
	if err != nil {
		t.Fatalf("passkey row: %v", err)
	}
	if err := env.db.CreatePasskey(pk); err != nil {
		t.Fatalf("create passkey: %v", err)
	}
	if _, code := passkeyStepUpToken(t, env, authn); code != 403 {
		t.Fatalf("本会话内登记的 Passkey 不能换复核凭证, got %d", code)
	}
	if rr := recReq(t, env, "POST", "/v1/auth/recovery/regenerate", nil, true); rr.Code != 403 {
		t.Fatalf("重签应 403, got %d %s", rr.Code, rr.Body.String())
	}
}

// TestRecoveryRegenerate_PasswordAccountAcceptsStepUpToken 钉住 #957 放宽的那一侧：已设置密码的
// 账户也可以只凭 Passkey 断言换来的 stepUpToken 重签；两种材料同时给出时以密码为准。
func TestRecoveryRegenerate_PasswordAccountAcceptsStepUpToken(t *testing.T) {
	env := newRecoveryTestEnv(t)
	authn, err := authtest.New()
	if err != nil {
		t.Fatalf("authtest.New: %v", err)
	}
	pk, err := authn.Passkey(env.userID, "owner-passkey", env.sessionStart-60)
	if err != nil {
		t.Fatalf("passkey row: %v", err)
	}
	if err := env.db.CreatePasskey(pk); err != nil {
		t.Fatalf("create passkey: %v", err)
	}

	token, code := passkeyStepUpToken(t, env, authn)
	if code != 200 || token == "" {
		t.Fatalf("Passkey 复核应换到一次性凭证: code=%d token=%q", code, token)
	}
	if rr := recReq(t, env, "POST", "/v1/auth/recovery/regenerate", map[string]string{"stepUpToken": token}, true); rr.Code != 200 {
		t.Fatalf("有密码的账户只带 stepUpToken 应 200, got %d %s", rr.Code, rr.Body.String())
	}

	token, code = passkeyStepUpToken(t, env, authn)
	if code != 200 || token == "" {
		t.Fatalf("Passkey 复核应换到一次性凭证: code=%d token=%q", code, token)
	}
	rr := recReq(t, env, "POST", "/v1/auth/recovery/regenerate", map[string]string{
		"currentPassword": "wrong-" + env.password, "stepUpToken": token,
	}, true)
	if rr.Code != 403 {
		t.Fatalf("密码错时不能退到 stepUpToken 放行, got %d %s", rr.Code, rr.Body.String())
	}
	if rr := recReq(t, env, "POST", "/v1/auth/recovery/regenerate", map[string]string{"stepUpToken": token}, true); rr.Code != 200 {
		t.Fatalf("密码优先的失败不得消耗 token, got %d %s", rr.Code, rr.Body.String())
	}
}

// TestRecoveryRegenerate_RejectsPasswordSetInThisSession 复现 review 第 1 条：
// Cookie → 设密码 → 拿它过复核 → 重签，必须 403 且不作废任何恢复码。
func TestRecoveryRegenerate_RejectsPasswordSetInThisSession(t *testing.T) {
	env := newRecoveryTestEnv(t)
	if err := env.db.SetUserPassword(env.userID, "", store.Now()); err != nil {
		t.Fatalf("clear password: %v", err)
	}
	const fresh = "test-only-not-secret"
	rr := recReq(t, env, "POST", "/v1/auth/password", map[string]string{"newPassword": fresh}, true)
	if rr.Code != 200 {
		t.Fatalf("首次设置密码应 200, got %d %s", rr.Code, rr.Body.String())
	}
	before, err := env.db.CountUnusedRecoveryCodes(env.userID)
	if err != nil {
		t.Fatalf("count codes: %v", err)
	}
	rr = recReq(t, env, "POST", "/v1/auth/recovery/regenerate", map[string]string{"currentPassword": fresh}, true)
	if rr.Code != 403 {
		t.Fatalf("本会话内设置的密码不能当复核材料, got %d %s", rr.Code, rr.Body.String())
	}
	if after, err := env.db.CountUnusedRecoveryCodes(env.userID); err != nil || after != before {
		t.Fatalf("被拒的重签不得作废旧码: before=%d after=%d err=%v", before, after, err)
	}
}

// TestRecoveryRegenerate_SameSecondBootstrapStillForbidden 是 review 第 1 条的复现链：
// 老账户的会话 Cookie → 设密码（零因子自举 200）→ 立刻拿它过复核 → 重签必须 403（同一秒也不行）。
func TestRecoveryRegenerate_SameSecondBootstrapStillForbidden(t *testing.T) {
	env := newRecoveryTestEnv(t)
	now := store.Now()
	if _, err := env.db.Exec(`UPDATE users SET created_at = ? WHERE id = ?`, now-86400, env.userID); err != nil {
		t.Fatalf("backdate user: %v", err)
	}
	if err := env.db.SetUserPassword(env.userID, "", now-86400); err != nil {
		t.Fatalf("clear password: %v", err)
	}
	tok := "same-second-" + env.userID
	if err := env.db.CreateSession(&store.Session{
		ID:         store.NewSessionID(),
		UserID:     env.userID,
		TokenHash:  auth.HashSessionToken(tok),
		DeviceName: "Test · Linux",
		CreatedAt:  now,
		ExpiresAt:  now + 3600,
		LastSeen:   now,
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}
	env.cookie = &http.Cookie{Name: auth.SessionCookieName, Value: tok}

	const fresh = "test-only-not-secret"
	if rr := recReq(t, env, "POST", "/v1/auth/password", map[string]string{"newPassword": fresh}, true); rr.Code != 200 {
		t.Fatalf("零因子账户的自举应 200, got %d %s", rr.Code, rr.Body.String())
	}
	before, err := env.db.CountUnusedRecoveryCodes(env.userID)
	if err != nil {
		t.Fatalf("count codes: %v", err)
	}
	rr := recReq(t, env, "POST", "/v1/auth/recovery/regenerate", map[string]string{"currentPassword": fresh}, true)
	if rr.Code != 403 {
		t.Fatalf("自举出来的密码不能过复核（同一秒也不行）, got %d %s", rr.Code, rr.Body.String())
	}
	if after, err := env.db.CountUnusedRecoveryCodes(env.userID); err != nil || after != before {
		t.Fatalf("被拒的重签不得作废旧码: before=%d after=%d err=%v", before, after, err)
	}
}

// TestRecoveryRegenerate_RejectsCookieMintedCredential：有 Passkey 无密码时 Cookie 设不了密码。
func TestRecoveryRegenerate_RejectsCookieMintedCredential(t *testing.T) {
	env := newRecoveryTestEnv(t)
	if err := env.db.SetUserPassword(env.userID, "", store.Now()); err != nil {
		t.Fatalf("clear password: %v", err)
	}
	authn, err := authtest.New()
	if err != nil {
		t.Fatalf("authtest.New: %v", err)
	}
	pk, err := authn.Passkey(env.userID, "owner-passkey", env.sessionStart-60)
	if err != nil {
		t.Fatalf("passkey row: %v", err)
	}
	if err := env.db.CreatePasskey(pk); err != nil {
		t.Fatalf("create passkey: %v", err)
	}

	before, err := env.db.CountUnusedRecoveryCodes(env.userID)
	if err != nil {
		t.Fatalf("count codes: %v", err)
	}
	const fresh = "test-only-not-secret"
	rr := recReq(t, env, "POST", "/v1/auth/password", map[string]string{"newPassword": fresh}, true)
	if rr.Code != 403 {
		t.Fatalf("有 Passkey 时仅凭会话 Cookie 设密码必须 403, got %d %s", rr.Code, rr.Body.String())
	}
	token, code := passkeyStepUpToken(t, env, authn)
	if code != 200 || token == "" {
		t.Fatalf("Passkey 复核应换到一次性凭证: code=%d token=%q", code, token)
	}
	rr = recReq(t, env, "POST", "/v1/auth/password", map[string]string{"newPassword": fresh, "stepUpToken": token}, true)
	if rr.Code != 200 {
		t.Fatalf("带 Passkey 复核凭证设密码应 200, got %d %s", rr.Code, rr.Body.String())
	}
	if after, err := env.db.CountUnusedRecoveryCodes(env.userID); err != nil || after != before {
		t.Fatalf("设密码不得作废恢复码: before=%d after=%d err=%v", before, after, err)
	}
}

// TestRecoveryRegenerate_BootstrapChainClosed 是 #890 的残余面：零因子账户只有会话 Cookie
// 也能自举一把密码，退出后用它登成新会话，「凭据早于会话」判据就把它当复核材料 —— 于是
// 拿到会话的人能作废机主全部恢复码。自举落成账号标记后，这条链必须断在复核上。
func TestRecoveryRegenerate_BootstrapChainClosed(t *testing.T) {
	env := newRecoveryTestEnv(t)
	if err := env.db.SetUserPassword(env.userID, "", store.Now()); err != nil {
		t.Fatalf("clear password: %v", err)
	}
	if only, err := env.db.UserBootstrapOnly(env.userID); err != nil || only {
		t.Fatalf("自举前不该带标记: only=%v err=%v", only, err)
	}
	const fresh = "test-only-not-secret"
	if rr := recReq(t, env, "POST", "/v1/auth/password", map[string]string{"newPassword": fresh}, true); rr.Code != 200 {
		t.Fatalf("零因子自举应 200, got %d %s", rr.Code, rr.Body.String())
	}
	if only, err := env.db.UserBootstrapOnly(env.userID); err != nil || !only {
		t.Fatalf("自举必须落成账号标记（写库失败就该拒绝）, only=%v err=%v", only, err)
	}
	pw, err := env.db.GetUserPassword(env.userID)
	if err != nil {
		t.Fatalf("get password: %v", err)
	}
	if err := env.db.SetUserPassword(env.userID, pw.Hash, store.Now()-60); err != nil {
		t.Fatalf("backdate password: %v", err)
	}
	tok := "bootstrapped-" + env.userID
	now := store.Now()
	if err := env.db.CreateSession(&store.Session{
		ID:         store.NewSessionID(),
		UserID:     env.userID,
		TokenHash:  auth.HashSessionToken(tok),
		DeviceName: "Test · Linux",
		CreatedAt:  now,
		ExpiresAt:  now + 3600,
		LastSeen:   now,
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}
	env.cookie = &http.Cookie{Name: auth.SessionCookieName, Value: tok}

	before, err := env.db.CountUnusedRecoveryCodes(env.userID)
	if err != nil {
		t.Fatalf("count codes: %v", err)
	}
	rr := recReq(t, env, "POST", "/v1/auth/recovery/regenerate", map[string]string{"currentPassword": fresh}, true)
	if rr.Code != 403 {
		t.Fatalf("自举出来的凭据换了会话也不能过复核, got %d %s", rr.Code, rr.Body.String())
	}
	if after, err := env.db.CountUnusedRecoveryCodes(env.userID); err != nil || after != before {
		t.Fatalf("被拒的重签不得作废旧码: before=%d after=%d err=%v", before, after, err)
	}
}

// TestRecoveryRegenerate_BootstrapMarkFollowsValidation 守住 #890 review 第 4 条：自举标记只在
// 凭据真的会落库时才写 —— 一个注定 400 的新密码（太短 / 全空白）不得给账号留下永久标记。
func TestRecoveryRegenerate_BootstrapMarkFollowsValidation(t *testing.T) {
	for _, tc := range []struct {
		name string
		pass string
	}{
		{"太短", "short7c"},
		{"全空白", "        "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newRecoveryTestEnv(t)
			if err := env.db.SetUserPassword(env.userID, "", store.Now()); err != nil {
				t.Fatalf("clear password: %v", err)
			}
			rr := recReq(t, env, "POST", "/v1/auth/password", map[string]string{"newPassword": tc.pass}, true)
			if rr.Code != 400 {
				t.Fatalf("不合规的新密码应 400, got %d %s", rr.Code, rr.Body.String())
			}
			if only, err := env.db.UserBootstrapOnly(env.userID); err != nil || only {
				t.Fatalf("被拒的设密码不得留下自举标记: only=%v err=%v", only, err)
			}
			if st, err := env.svc.PasswordStatus(env.userID); err != nil || st.HasPassword {
				t.Fatalf("被拒的设密码不得落库: st=%+v err=%v", st, err)
			}
		})
	}
}

// TestPasswordStatus_ExposesBootstrapOnly 是安全页第三态的数据来源（#890）：状态接口必须
// 明确告诉前端「账号已标记」，否则页面只能继续给「先设置密码」这条反向指引。
func TestPasswordStatus_ExposesBootstrapOnly(t *testing.T) {
	env := newRecoveryTestEnv(t)
	decode := func(rr *httptest.ResponseRecorder) map[string]any {
		t.Helper()
		var m map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &m); err != nil {
			t.Fatalf("decode: %v (%s)", err, rr.Body.String())
		}
		return m
	}
	rr := recReq(t, env, "GET", "/v1/auth/password", nil, true)
	if rr.Code != 200 {
		t.Fatalf("status 应 200, got %d %s", rr.Code, rr.Body.String())
	}
	if got := decode(rr)["bootstrapOnly"]; got != false {
		t.Fatalf("未标记时 bootstrapOnly 必须是 false, got %v", got)
	}
	if err := env.svc.MarkBootstrapOnly(env.userID); err != nil {
		t.Fatalf("MarkBootstrapOnly: %v", err)
	}
	if got := decode(recReq(t, env, "GET", "/v1/auth/password", nil, true))["bootstrapOnly"]; got != true {
		t.Fatalf("置位后 bootstrapOnly 必须是 true, got %v", got)
	}
}
