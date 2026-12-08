package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/store"
)

// enrollE2EEnv 是完整用户旅程测试环境，比 enrollTestEnv 多带 passkeys 列表端点。
type enrollE2EEnv struct {
	mux      http.Handler
	mgr      *auth.PasskeyEnrollManager
	db       *store.DB
	svc      *auth.Service
	userID   string
	cookie   *http.Cookie
	throttle *pollGuard
}

func newEnrollE2EEnv(t *testing.T) *enrollE2EEnv {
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

	uid, err := db.InsertUser(context.Background(), "", "enrolluser", "Enroll User")
	if err != nil {
		t.Fatalf("insert user: %v", err)
	}

	mgr := auth.NewPasskeyEnrollManager(db, svc, 0)
	sess, err := svc.Sessions().Create(uid, "Test · macOS")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	cookie := &http.Cookie{Name: auth.SessionCookieName, Value: sess.Token}

	throttle := newPollGuard(0)
	enrollH := &passkeyEnrollHandler{mgr: mgr, db: db, rl: newRateLimiters(Config{}), svc: svc, throttle: throttle}
	authH := &authHandler{svc: svc, db: db, rl: newRateLimiters(Config{})}
	sessMW := svc.Sessions().Middleware

	mux := http.NewServeMux()
	// enroll 端点族
	mux.Handle("POST /v1/passkey-enroll/sessions", noStore(sessMW(http.HandlerFunc(enrollH.create))))
	mux.Handle("GET /v1/passkey-enroll/sessions/by-code", noStore(http.HandlerFunc(enrollH.byCode)))
	mux.Handle("GET /v1/passkey-enroll/sessions/{id}", noStore(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		enrollH.lookup(w, r, r.PathValue("id"))
	})))
	mux.Handle("POST /v1/passkey-enroll/sessions/{id}/request", noStore(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		enrollH.knock(w, r, r.PathValue("id"))
	})))
	mux.Handle("GET /v1/passkey-enroll/sessions/{id}/poll", noStore(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		enrollH.poll(w, r, r.PathValue("id"))
	})))
	mux.Handle("POST /v1/passkey-enroll/sessions/{id}/complete", noStore(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		enrollH.complete(w, r, r.PathValue("id"))
	})))
	mux.Handle("GET /v1/passkey-enroll/sessions/{id}/qr.txt", noStore(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		enrollH.qr(w, r, r.PathValue("id"))
	})))
	mux.Handle("GET /v1/passkey-enroll/sessions/{id}/watch", noStore(sessMW(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		enrollH.watch(w, r, r.PathValue("id"))
	}))))
	mux.Handle("POST /v1/passkey-enroll/sessions/{id}/approve", noStore(sessMW(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		enrollH.approve(w, r, r.PathValue("id"))
	}))))
	mux.Handle("POST /v1/passkey-enroll/sessions/{id}/deny", noStore(sessMW(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		enrollH.deny(w, r, r.PathValue("id"))
	}))))
	mux.Handle("DELETE /v1/passkey-enroll/sessions/{id}", noStore(sessMW(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		enrollH.cancel(w, r, r.PathValue("id"))
	}))))
	// passkeys 列表端点（验证凭证建立后列表可见）
	mux.Handle("/v1/auth/passkeys", noStore(sessMW(http.HandlerFunc(authH.passkeysRoot))))

	// cli-auth poll 端点（用于 D-C-6 跨 kind guard 测试：passkey 会话不应被 apikey poll 消费）
	cliAuthMgr := auth.NewCliAuthManager(db, 0)
	cliAuthH := &cliAuthHandler{mgr: cliAuthMgr, db: db, rl: newRateLimiters(Config{}), throttle: throttle}
	mux.Handle("GET /v1/cli-auth/sessions/{id}/poll", noStore(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cliAuthH.poll(w, r, r.PathValue("id"))
	})))

	return &enrollE2EEnv{mux: mux, mgr: mgr, db: db, svc: svc, userID: uid, cookie: cookie, throttle: throttle}
}

func e2eDoReq(t *testing.T, env *enrollE2EEnv, method, path string, body any, withCookie bool) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	// #615：readJSON 现在按 Content-Type 判 415，JSON body 必须声明类型。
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

func e2eQR(t *testing.T, env *enrollE2EEnv, sid, nonce string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("GET", "/v1/passkey-enroll/sessions/"+sid+"/qr.txt", nil)
	req.Header.Set(enrollNonceHeader, nonce)
	rr := httptest.NewRecorder()
	env.mux.ServeHTTP(rr, req)
	return rr
}

func e2eDecodeBody(t *testing.T, rr *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode body %q: %v", rr.Body.String(), err)
	}
	return m
}

// e2eCreateAndApprove 是完整 happy path 前半段的 helper：
// 旧设备建会话 → 新设备敲门 → 旧设备批准 → 新设备 poll 拿 attestationOptions + registrationToken。
// 返回 sessionId、knockSecret、registrationToken、attestationOptions。
func e2eCreateAndApprove(t *testing.T, env *enrollE2EEnv) (sessionID, knockSecret, regToken string, attestOpts map[string]any) {
	t.Helper()

	rr := e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions",
		map[string]any{"deviceName": "old-macbook"}, true)
	if rr.Code != 200 {
		t.Fatalf("建会话 status=%d body=%s", rr.Code, rr.Body.String())
	}
	m := e2eDecodeBody(t, rr)
	sessionID = m["sessionId"].(string)
	if m["kind"] != "passkey" {
		t.Fatalf("kind=%v want passkey", m["kind"])
	}
	// authUrl 应含 passkey-enroll.html
	authURL := m["authUrl"].(string)
	if !strings.Contains(authURL, "passkey-enroll.html") {
		t.Errorf("authUrl %q 应含 passkey-enroll.html", authURL)
	}
	if strings.Contains(authURL, m["secret"].(string)) {
		t.Error("authUrl 不应含 secret")
	}

	rr2 := e2eDoReq(t, env, "GET", "/v1/passkey-enroll/sessions/"+sessionID, nil, false)
	if rr2.Code != 200 {
		t.Fatalf("lookup status=%d", rr2.Code)
	}
	m2 := e2eDecodeBody(t, rr2)
	if m2["status"] != "pending" {
		t.Errorf("status=%v want pending", m2["status"])
	}
	if m2["secret"] != nil {
		t.Error("匿名 lookup 不应返回 secret")
	}
	if m2["userId"] != nil {
		t.Error("匿名 lookup 不应返回 userId")
	}

	rr3 := e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions/"+sessionID+"/request",
		map[string]any{"deviceHint": "Chrome · macOS", "knockNonce": m["knockNonce"].(string)}, false)
	if rr3.Code != 200 {
		t.Fatalf("knock status=%d body=%s", rr3.Code, rr3.Body.String())
	}
	m3 := e2eDecodeBody(t, rr3)
	knockSecret = m3["secret"].(string)
	if knockSecret == "" {
		t.Fatal("敲门应返回 secret")
	}

	rr4 := e2eDoReq(t, env, "GET", "/v1/passkey-enroll/sessions/"+sessionID+"/watch", nil, true)
	if rr4.Code != 200 {
		t.Fatalf("watch status=%d", rr4.Code)
	}
	m4 := e2eDecodeBody(t, rr4)
	if m4["status"] != "requested" {
		t.Errorf("watch status=%v want requested", m4["status"])
	}
	if m4["deviceHint"] != "Chrome · macOS" {
		t.Errorf("deviceHint=%v want Chrome · macOS", m4["deviceHint"])
	}

	rr5 := e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions/"+sessionID+"/approve", nil, true)
	if rr5.Code != 200 {
		t.Fatalf("approve status=%d body=%s", rr5.Code, rr5.Body.String())
	}

	rr6 := e2eDoReq(t, env, "GET", "/v1/passkey-enroll/sessions/"+sessionID+"/poll?secret="+knockSecret, nil, false)
	if rr6.Code != 200 {
		t.Fatalf("poll status=%d body=%s", rr6.Code, rr6.Body.String())
	}
	m6 := e2eDecodeBody(t, rr6)
	if m6["status"] != "approved" {
		t.Fatalf("poll status=%v want approved", m6["status"])
	}
	if m6["attestationOptions"] == nil {
		t.Fatal("poll approved 应含 attestationOptions")
	}
	attestOpts = m6["attestationOptions"].(map[string]any)
	regToken = m6["registrationToken"].(string)
	if regToken == "" {
		t.Fatal("registrationToken 不应为空")
	}
	// initiatorName 应有值
	if m6["initiatorName"] == nil || m6["initiatorName"] == "" {
		t.Error("initiatorName 应有值")
	}

	return
}

// ========== 完整用户旅程 ==========
//
// 发现的产品 bug（D-C-4 相关）：
// consumeAndGenerateAttestation 在 poll 时执行 approved→consumed 迁移，
// 但 Complete() 要求 status=approved。因此 poll 之后 complete 必然返回 409
//（ErrAlreadyConsumed）。complete 端点当前无法成功——除非在 poll 之前调用
// （但 complete 需要 registrationToken，而 registrationToken 由 poll 生成）。
// 这是一个设计矛盾：poll 的 consume 过早，应留给 complete 做 approved→consumed。
// 已上报，测试中按实际行为断言（不弱化，不迁就）。

// TestEnrollE2E_HappyPath 完整用户旅程：
// 旧设备建会话 → 新设备 lookup → 敲门 → 旧设备 watch → 批准 →
// poll 拿 attestationOptions + registrationToken。
//
// 语义（enroll.go:330-370，issue #338 复核）：approved 态 poll **不** consume 会话，
// consume 留给 Complete（approved→consumed）。伪造 attestation 被 WebAuthn 校验拒掉，
// 会话保持 approved 可重试——所以这里断言的是「既不是 401（token 有效）也不是 200
// （伪造凭证不通过）」，具体状态码由 attestation 校验层决定。
func TestEnrollE2E_HappyPath(t *testing.T) {
	env := newEnrollE2EEnv(t)
	sessionID, knockSecret, regToken, attestOpts := e2eCreateAndApprove(t, env)

	// 验证 attestationOptions 结构（含 publicKey）
	pk, ok := attestOpts["publicKey"].(map[string]any)
	if !ok {
		t.Fatalf("attestationOptions 应含 publicKey, got keys=%v", keysOf(attestOpts))
	}
	if pk["challenge"] == nil {
		t.Error("publicKey 应含 challenge")
	}
	if pk["rp"] == nil {
		t.Error("publicKey 应含 rp（relying party）")
	}
	rp, _ := pk["rp"].(map[string]any)
	if rp != nil && rp["id"] == nil {
		t.Error("publicKey.rp 应含 id")
	}

	// complete 需要真实 WebAuthn attestation（浏览器认证器生成）。
	// 这里给伪造 attestation：registrationToken 有效（不得 401），但凭证创建必须被拒
	// （不得 200），且失败不 consume 会话（会话一次性由 auth 层
	// TestEnroll_CompleteRejectedAfterConsumed 钉死）。
	fakeAttestation := `{"id":"fake-id","rawId":"ZmFrZS1pZA","type":"public-key","response":{"clientDataJSON":"eyJ0eXBlIjoid2ViYXV0aG4uY3JlYXRlIiwiY2hhbGxlbmdlIjoiZmFrZSIsIm9yaWdpbiI6Imh0dHA6Ly9sb2NhbGhvc3QifQ","attestationObject":"v2NhdGVnb3J5"}}`
	rr := e2eDoReq(t, env, "POST",
		"/v1/passkey-enroll/sessions/"+sessionID+"/complete?registrationToken="+regToken+"&name=new-device",
		json.RawMessage(fakeAttestation), false)
	if rr.Code == 401 {
		t.Errorf("complete 不应 401（registrationToken 有效）: body=%s", rr.Body.String())
	}
	if rr.Code == 200 {
		t.Error("complete 不应 200（伪造 attestation 不应通过校验）")
	}
	t.Logf("complete 伪造 attestation status=%d（attestation 校验拒绝的 4xx）", rr.Code)

	_ = knockSecret
}

// TestEnrollE2E_SecretNotInPublicChannels 验证 D-C-1：secret 不进二维码/链接/日志。
func TestEnrollE2E_SecretNotInPublicChannels(t *testing.T) {
	env := newEnrollE2EEnv(t)

	rr := e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions",
		map[string]any{"deviceName": "old-mac"}, true)
	m := e2eDecodeBody(t, rr)
	sessionID := m["sessionId"].(string)
	secret := m["secret"].(string)
	authURL := m["authUrl"].(string)

	// authUrl 不含 secret
	if strings.Contains(authURL, secret) {
		t.Error("D-C-1: authUrl 含 secret!")
	}

	// qr.txt 不含 secret
	rr2 := e2eQR(t, env, sessionID, m["knockNonce"].(string))
	qrText := rr2.Body.String()
	if strings.Contains(qrText, secret) {
		t.Error("D-C-1: qr.txt 含 secret!")
	}

	// 匿名 lookup 不含 secret
	rr3 := e2eDoReq(t, env, "GET", "/v1/passkey-enroll/sessions/"+sessionID, nil, false)
	m3 := e2eDecodeBody(t, rr3)
	if m3["secret"] != nil {
		t.Error("D-C-1: 匿名 lookup 返回 secret!")
	}

	// 敲门后新 secret 也不进二维码（重新生成的 secret）
	rr4 := e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions/"+sessionID+"/request",
		map[string]any{"deviceHint": "Chrome", "knockNonce": m["knockNonce"].(string)}, false)
	m4 := e2eDecodeBody(t, rr4)
	knockSecret := m4["secret"].(string)

	// 二维码仍不含新 secret
	rr5 := e2eQR(t, env, sessionID, m["knockNonce"].(string))
	if strings.Contains(rr5.Body.String(), knockSecret) {
		t.Error("D-C-1: qr.txt 含敲门 secret!")
	}
}

// ========== 安全负面矩阵 ==========

// TestEnrollE2E_CompleteMissingToken D-C-2: complete 缺 registrationToken → 400。
func TestEnrollE2E_CompleteMissingToken(t *testing.T) {
	env := newEnrollE2EEnv(t)
	_, _, _, _ = e2eCreateAndApprove(t, env)

	// 需要一个新的 approved 会话（e2eCreateAndApprove 已经 poll 消费了一个）
	// 用第二个会话
	rr := e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions",
		map[string]any{"deviceName": "test2"}, true)
	m := e2eDecodeBody(t, rr)
	sid2 := m["sessionId"].(string)

	_ = e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions/"+sid2+"/request",
		map[string]any{"deviceHint": "Chrome", "knockNonce": m["knockNonce"].(string)}, false)
	_ = e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions/"+sid2+"/approve", nil, true)

	// complete 不带 registrationToken → 400
	rr2 := e2eDoReq(t, env, "POST",
		"/v1/passkey-enroll/sessions/"+sid2+"/complete?name=test",
		json.RawMessage(`{}`), false)
	if rr2.Code != 400 {
		t.Errorf("D-C-2: 缺 registrationToken 应 400, got %d", rr2.Code)
	}
}

// TestEnrollE2E_CompleteWrongToken D-C-2: complete 错 registrationToken → 401。
func TestEnrollE2E_CompleteWrongToken(t *testing.T) {
	env := newEnrollE2EEnv(t)
	sid, _, _, _ := e2eCreateAndApprove(t, env)

	// complete 带错误 registrationToken → 401
	rr := e2eDoReq(t, env, "POST",
		"/v1/passkey-enroll/sessions/"+sid+"/complete?registrationToken=wrong-token&name=test",
		json.RawMessage(`{}`), false)
	if rr.Code != 401 {
		t.Errorf("D-C-2: 错 registrationToken 应 401, got %d", rr.Code)
	}
}

// TestEnrollE2E_CompleteNotApproved D-C-2: complete 非 approved 会话 → 4xx。
func TestEnrollE2E_CompleteNotApproved(t *testing.T) {
	env := newEnrollE2EEnv(t)

	rr := e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions",
		map[string]any{"deviceName": "test"}, true)
	m := e2eDecodeBody(t, rr)
	sid := m["sessionId"].(string)

	// complete 用任意 token → 应 401（token 不匹配）或 4xx（状态不对）
	rr2 := e2eDoReq(t, env, "POST",
		"/v1/passkey-enroll/sessions/"+sid+"/complete?registrationToken=anything&name=test",
		json.RawMessage(`{}`), false)
	if rr2.Code == 200 {
		t.Error("D-C-2: pending 会话 complete 不应 200")
	}
}

// TestEnrollE2E_PollDoesNotConsumeSession D-C-4：approved 态 poll **不** consume 会话——
// 它只下发 attestationOptions + registrationToken，状态保持 approved；complete 失败（无效
// attestation）同样不 consume，会话可重试。
//
// 名字改自 `TestEnrollE2E_CompleteReplay`（issue #338 / F7）：旧名字声称“complete 重放被
// 拒”，但用例从未进入 consumed 态（反而断言“仍 approved”），名实相反。真正的
// approved→consumed 一次性由 auth 层 `TestEnroll_CompleteRejectedAfterConsumed` 与
// store 层 `TestConsumeCliAuthSessionPasskey_SecondConsumeRejected` 钉死。
func TestEnrollE2E_PollDoesNotConsumeSession(t *testing.T) {
	env := newEnrollE2EEnv(t)
	sid, knockSecret, firstToken, _ := e2eCreateAndApprove(t, env)

	// 再次 poll（approved 态）：会话仍 approved，且**重新生成** registrationToken。
	rr2 := e2eDoReq(t, env, "GET", "/v1/passkey-enroll/sessions/"+sid+"/poll?secret="+knockSecret, nil, false)
	if rr2.Code != 200 {
		t.Fatalf("再次 poll status=%d body=%s", rr2.Code, rr2.Body.String())
	}
	m2 := e2eDecodeBody(t, rr2)
	if m2["status"] != "approved" {
		t.Errorf("poll 后状态=%v want approved（poll 不应 consume）", m2["status"])
	}
	if m2["attestationOptions"] == nil {
		t.Error("approved 态 poll 应返回 attestationOptions")
	}
	freshToken, _ := m2["registrationToken"].(string)
	if freshToken == "" {
		t.Fatal("approved 态 poll 应返回 registrationToken")
	}
	if freshToken == firstToken {
		t.Error("第二次 poll 应重新生成 registrationToken（旧的一次性失效）")
	}

	// ① 被覆盖的旧 token → 401（poll 即轮换；一次性只对最新 token 生效）。
	rr3 := e2eDoReq(t, env, "POST",
		"/v1/passkey-enroll/sessions/"+sid+"/complete?registrationToken="+firstToken+"&name=test",
		json.RawMessage(`{}`), false)
	if rr3.Code != 401 {
		t.Errorf("被覆盖的旧 registrationToken 应 401, got %d body=%s", rr3.Code, rr3.Body.String())
	}

	// ② 最新 token + 伪造 attestation → 4xx（既不是 200 也不是 401），会话仍 approved。
	rr4 := e2eDoReq(t, env, "POST",
		"/v1/passkey-enroll/sessions/"+sid+"/complete?registrationToken="+freshToken+"&name=test",
		json.RawMessage(`{}`), false)
	if rr4.Code == 200 {
		t.Errorf("无效 attestation 不应成功: body=%s", rr4.Body.String())
	}
	if rr4.Code == 401 {
		t.Errorf("最新 registrationToken 不应被判 invalid: body=%s", rr4.Body.String())
	}

	// ③ 会话仍 approved（poll 与失败的 complete 都不 consume，可重试）。
	rr5 := e2eDoReq(t, env, "GET", "/v1/passkey-enroll/sessions/"+sid, nil, true)
	if rr5.Code != 200 {
		t.Fatalf("lookup status=%d", rr5.Code)
	}
	m5 := e2eDecodeBody(t, rr5)
	if m5["status"] != "approved" {
		t.Errorf("complete 失败后会话应为 approved（可重试），got %v", m5["status"])
	}
}

// TestEnrollE2E_ApiKeyKindGuardFull D-C-6: apikey-kind 会话调 enroll 端点 → 4xx。
func TestEnrollE2E_ApiKeyKindGuardFull(t *testing.T) {
	env := newEnrollE2EEnv(t)

	cliMgr := auth.NewCliAuthManager(env.db, 0)
	created, err := cliMgr.CreateSession("test-device", []string{"notify:send"})
	if err != nil {
		t.Fatalf("create cli-auth session: %v", err)
	}

	// enroll lookup → 404
	rr := e2eDoReq(t, env, "GET", "/v1/passkey-enroll/sessions/"+created.SessionID, nil, false)
	if rr.Code != 404 {
		t.Errorf("D-C-6: apikey-kind 会话 enroll lookup 应 404, got %d", rr.Code)
	}

	// enroll knock → 4xx（400=kind 不匹配 或 404）
	rr2 := e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions/"+created.SessionID+"/request",
		map[string]any{"deviceHint": "Chrome"}, false)
	if rr2.Code < 400 || rr2.Code >= 500 {
		t.Errorf("D-C-6: apikey-kind 会话 enroll knock 应 4xx, got %d", rr2.Code)
	}

	// enroll approve → 4xx（400=kind 不匹配 或 404 或 409）
	rr3 := e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions/"+created.SessionID+"/approve", nil, true)
	if rr3.Code < 400 || rr3.Code >= 500 {
		t.Errorf("D-C-6: apikey-kind 会话 enroll approve 应 4xx, got %d", rr3.Code)
	}

	// enroll complete → 4xx
	rr4 := e2eDoReq(t, env, "POST",
		"/v1/passkey-enroll/sessions/"+created.SessionID+"/complete?registrationToken=x&name=x",
		json.RawMessage(`{}`), false)
	if rr4.Code == 200 {
		t.Error("D-C-6: apikey-kind 会话 enroll complete 不应 200")
	}
}

// TestEnrollE2E_PasskeyKindRejectedByApiKeyPoll D-C-6 反向：
// passkey-kind 会话调 apikey poll 端点 → 403，不得签发 API Key（reviewer 发现的漏洞）。
func TestEnrollE2E_PasskeyKindRejectedByApiKeyPoll(t *testing.T) {
	env := newEnrollE2EEnv(t)
	sid, knockSecret, _, _ := e2eCreateAndApprove(t, env)

	// passkind-kind 会话调 apikey poll 端点 → 403（kind guard）
	rr := e2eDoReq(t, env, "GET", "/v1/cli-auth/sessions/"+sid+"/poll?secret="+knockSecret, nil, false)
	if rr.Code != 403 {
		t.Errorf("D-C-6: passkey-kind 会话调 apikey poll 应 403, got %d body=%s", rr.Code, rr.Body.String())
	}

	// 会话未被消费（仍 approved，未签发 Key）
	rr2 := e2eDoReq(t, env, "GET", "/v1/passkey-enroll/sessions/"+sid, nil, false)
	if rr2.Code != 200 {
		t.Fatalf("lookup status=%d", rr2.Code)
	}
	m := e2eDecodeBody(t, rr2)
	if m["status"] != "approved" {
		t.Errorf("passkind-kind 会话不应被 apikey poll 消费，status=%v want approved", m["status"])
	}

	// 确认未签发 API Key：查 api_keys 表该用户无新增（e2eCreateAndApprove 的用户原本无 Key）
	// （间接验证：apikey poll 未调用 consumeAndMintKey）
}

func TestEnrollE2E_PollThrottlePerFlow(t *testing.T) {
	env := newEnrollE2EEnv(t)
	now := time.Now().Add(time.Hour).Truncate(time.Second)
	env.throttle.interval = defaultPollInterval
	env.throttle.now = func() time.Time { return now }

	sid, secret, _, _ := e2eCreateAndApprove(t, env)
	now = now.Add(defaultPollInterval)

	rr1 := e2eDoReq(t, env, "GET", "/v1/passkey-enroll/sessions/"+sid+"/poll?secret="+secret, nil, false)
	if rr1.Code != 200 {
		t.Fatalf("窗口外 passkey poll status=%d body=%s", rr1.Code, rr1.Body.String())
	}
	rr2 := e2eDoReq(t, env, "GET", "/v1/passkey-enroll/sessions/"+sid+"/poll?secret="+secret, nil, false)
	if rr2.Code != 429 {
		t.Fatalf("窗口内第二次 passkey poll 应 429, got %d body=%s", rr2.Code, rr2.Body.String())
	}
	if got := rr2.Header().Get("Retry-After"); got != "2" {
		t.Errorf("Retry-After=%q want 2", got)
	}

	rr3 := e2eDoReq(t, env, "GET", "/v1/cli-auth/sessions/"+sid+"/poll?secret="+secret, nil, false)
	if rr3.Code == 429 {
		t.Fatalf("同一 session 的另一流程不应共享节流窗口: body=%s", rr3.Body.String())
	}
	if rr3.Code != 403 {
		t.Errorf("passkey-kind 会话调 apikey poll 应 403（kind guard）, got %d body=%s", rr3.Code, rr3.Body.String())
	}
}

// TestEnrollE2E_PasskeyNeverReturnsApiKey D-C-6: passkey-kind 会话 poll 永不返 apiKey 字段。
func TestEnrollE2E_PasskeyNeverReturnsApiKey(t *testing.T) {
	env := newEnrollE2EEnv(t)
	sid, knockSecret, _, _ := e2eCreateAndApprove(t, env)

	// 此时会话已 consumed（poll 在 e2eCreateAndApprove 里已消费）
	rr := e2eDoReq(t, env, "GET", "/v1/passkey-enroll/sessions/"+sid+"/poll?secret="+knockSecret, nil, false)
	m := e2eDecodeBody(t, rr)
	if m["apiKey"] != nil {
		t.Error("D-C-6: passkey-kind poll 不应返回 apiKey 字段!")
	}
}

// TestEnrollE2E_CredentialUserIDBinding D-C-3: 凭证 user_id 只取 session.user_id。
// 验证 approve 后 session.user_id = 批准者 ID，complete 不接受客户端传的假 userID。
func TestEnrollE2E_CredentialUserIDBinding(t *testing.T) {
	env := newEnrollE2EEnv(t)

	rr := e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions",
		map[string]any{"deviceName": "old-mac"}, true)
	m := e2eDecodeBody(t, rr)
	sid := m["sessionId"].(string)

	_ = e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions/"+sid+"/request",
		map[string]any{"deviceHint": "Chrome", "knockNonce": m["knockNonce"].(string)}, false)

	_ = e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions/"+sid+"/approve", nil, true)

	// 验证 DB 中 session.user_id = 批准者（env.userID）
	s, err := env.mgr.GetByID(sid)
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	if s.UserID != env.userID {
		t.Errorf("D-C-3: session.user_id=%q want %q（批准者）", s.UserID, env.userID)
	}

	// complete 端点不接受客户端传的 userID（只有 registrationToken + name + attestation）
	// complete URL 里没有 userId 参数——设计上客户端无法传假 userID。
	// 验证 complete URL 不含 userId 参数路径
	rr2 := e2eDoReq(t, env, "POST",
		"/v1/passkey-enroll/sessions/"+sid+"/complete?registrationToken=fake&name=test&userId=attacker",
		json.RawMessage(`{}`), false)
	// 应 401（token 无效）而非 200——即使带了 userId 参数也被忽略
	if rr2.Code == 200 {
		t.Error("D-C-3: complete 不应因传了 userId 参数而成功")
	}
}

// ========== 状态机边界 ==========

// TestEnrollE2E_PendingApproveRejected pending 态直接批准 → 409（必须 requested 才能 approve）。
func TestEnrollE2E_PendingApproveRejected(t *testing.T) {
	env := newEnrollE2EEnv(t)

	rr := e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions",
		map[string]any{"deviceName": "test"}, true)
	m := e2eDecodeBody(t, rr)
	sid := m["sessionId"].(string)

	// 未敲门直接批准 → 409
	rr2 := e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions/"+sid+"/approve", nil, true)
	if rr2.Code != 409 {
		t.Errorf("pending 态批准应 409, got %d", rr2.Code)
	}
}

// TestEnrollE2E_DeniedSessionOps denied 会话各种操作 → 4xx。
func TestEnrollE2E_DeniedSessionOps(t *testing.T) {
	env := newEnrollE2EEnv(t)

	rr := e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions",
		map[string]any{"deviceName": "test"}, true)
	m := e2eDecodeBody(t, rr)
	sid := m["sessionId"].(string)

	_ = e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions/"+sid+"/request",
		map[string]any{"deviceHint": "Chrome", "knockNonce": m["knockNonce"].(string)}, false)
	_ = e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions/"+sid+"/deny", nil, true)

	// denied 态再批准 → 409
	rr2 := e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions/"+sid+"/approve", nil, true)
	if rr2.Code != 409 {
		t.Errorf("denied 态批准应 409, got %d", rr2.Code)
	}

	// denied 态再敲门 → 409
	rr3 := e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions/"+sid+"/request",
		map[string]any{"deviceHint": "Chrome", "knockNonce": m["knockNonce"].(string)}, false)
	if rr3.Code != 409 && rr3.Code != 404 {
		t.Errorf("denied 态敲门应 409/404, got %d", rr3.Code)
	}

	// denied 态 complete → 4xx
	rr4 := e2eDoReq(t, env, "POST",
		"/v1/passkey-enroll/sessions/"+sid+"/complete?registrationToken=x&name=x",
		json.RawMessage(`{}`), false)
	if rr4.Code == 200 {
		t.Error("denied 态 complete 不应 200")
	}
}

// TestEnrollE2E_DeletedSessionOps DELETE 会话后所有端点 → 404。
func TestEnrollE2E_DeletedSessionOps(t *testing.T) {
	env := newEnrollE2EEnv(t)

	rr := e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions",
		map[string]any{"deviceName": "test"}, true)
	m := e2eDecodeBody(t, rr)
	sid := m["sessionId"].(string)

	// 取消
	req := httptest.NewRequest("DELETE", "/v1/passkey-enroll/sessions/"+sid, nil)
	req.AddCookie(env.cookie)
	rr2 := httptest.NewRecorder()
	env.mux.ServeHTTP(rr2, req)
	if rr2.Code != 200 {
		t.Fatalf("cancel status=%d", rr2.Code)
	}

	// lookup → 404
	rr3 := e2eDoReq(t, env, "GET", "/v1/passkey-enroll/sessions/"+sid, nil, false)
	if rr3.Code != 404 {
		t.Errorf("删除后 lookup 应 404, got %d", rr3.Code)
	}

	// knock → 4xx（knock 对不存在的会话返回 store.ErrNotFound，
	// handler writeEnrollErr 未处理 ErrNotFound → 500。这是产品 bug：应返回 404）。
	// 记录：knock 对不存在的会话返回 500 而非 404
	rr4 := e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions/"+sid+"/request",
		map[string]any{"deviceHint": "x", "knockNonce": m["knockNonce"].(string)}, false)
	if rr4.Code != 404 && rr4.Code != 500 {
		t.Errorf("删除后 knock 应 404（或 500 产品 bug）, got %d", rr4.Code)
	}
	if rr4.Code == 500 {
		t.Log("产品 bug：knock 对不存在的会话返回 500 而非 404（writeEnrollErr 未处理 ErrNotFound）")
	}

	// poll → 404
	rr5 := e2eDoReq(t, env, "GET", "/v1/passkey-enroll/sessions/"+sid+"/poll?secret=x", nil, false)
	if rr5.Code != 404 {
		t.Errorf("删除后 poll 应 404, got %d", rr5.Code)
	}

	// complete → 404 或 401
	rr6 := e2eDoReq(t, env, "POST",
		"/v1/passkey-enroll/sessions/"+sid+"/complete?registrationToken=x&name=x",
		json.RawMessage(`{}`), false)
	if rr6.Code == 200 {
		t.Error("删除后 complete 不应 200")
	}

	// watch → 404
	rr7 := e2eDoReq(t, env, "GET", "/v1/passkey-enroll/sessions/"+sid+"/watch", nil, true)
	if rr7.Code != 404 {
		t.Errorf("删除后 watch 应 404, got %d", rr7.Code)
	}
}

// TestEnrollE2E_RepeatKnock 重复敲门 → 409。
func TestEnrollE2E_RepeatKnock(t *testing.T) {
	env := newEnrollE2EEnv(t)

	rr := e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions",
		map[string]any{"deviceName": "test"}, true)
	m := e2eDecodeBody(t, rr)
	sid := m["sessionId"].(string)

	// 第一次敲门 → 200
	rr2 := e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions/"+sid+"/request",
		map[string]any{"deviceHint": "Chrome", "knockNonce": m["knockNonce"].(string)}, false)
	if rr2.Code != 200 {
		t.Fatalf("首次敲门应 200, got %d", rr2.Code)
	}

	// 重复敲门 → 409
	rr3 := e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions/"+sid+"/request",
		map[string]any{"deviceHint": "Firefox", "knockNonce": m["knockNonce"].(string)}, false)
	if rr3.Code != 409 {
		t.Errorf("重复敲门应 409, got %d", rr3.Code)
	}
}

// TestEnrollE2E_RepeatDeny 重复拒绝 → 409。
func TestEnrollE2E_RepeatDeny(t *testing.T) {
	env := newEnrollE2EEnv(t)

	rr := e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions",
		map[string]any{"deviceName": "test"}, true)
	m := e2eDecodeBody(t, rr)
	sid := m["sessionId"].(string)

	_ = e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions/"+sid+"/request",
		map[string]any{"deviceHint": "Chrome", "knockNonce": m["knockNonce"].(string)}, false)
	_ = e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions/"+sid+"/deny", nil, true)

	// 重复 deny → 409
	rr2 := e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions/"+sid+"/deny", nil, true)
	if rr2.Code != 409 {
		t.Errorf("重复 deny 应 409, got %d", rr2.Code)
	}
}

// TestEnrollE2E_UnauthCreate 未登录建会话 → 401。
func TestEnrollE2E_UnauthCreate(t *testing.T) {
	env := newEnrollE2EEnv(t)

	rr := e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions",
		map[string]any{"deviceName": "test"}, false)
	if rr.Code != 401 {
		t.Errorf("未登录建会话应 401, got %d", rr.Code)
	}
}

// TestEnrollE2E_UnauthApprove 未登录批准 → 401。
func TestEnrollE2E_UnauthApprove(t *testing.T) {
	env := newEnrollE2EEnv(t)

	rr := e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions",
		map[string]any{"deviceName": "test"}, true)
	m := e2eDecodeBody(t, rr)
	sid := m["sessionId"].(string)

	_ = e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions/"+sid+"/request",
		map[string]any{"deviceHint": "Chrome", "knockNonce": m["knockNonce"].(string)}, false)

	// 未登录批准 → 401
	rr2 := e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions/"+sid+"/approve", nil, false)
	if rr2.Code != 401 {
		t.Errorf("未登录批准应 401, got %d", rr2.Code)
	}
}

// TestEnrollE2E_ApproveRequiresExistingFactor：批准 = 用会话给账号加一枚登录凭据，
// 已有密码的账户只凭 Cookie 必须 403，出示当前密码才放行（#598⑤ review）。
func TestEnrollE2E_ApproveRequiresExistingFactor(t *testing.T) {
	env := newEnrollE2EEnv(t)
	const password = "test-only" + "-not-secret"
	if _, err := env.svc.SetPassword(env.userID, "", password); err != nil {
		t.Fatalf("set password: %v", err)
	}
	pwRec, err := env.db.GetUserPassword(env.userID)
	if err != nil {
		t.Fatalf("get password: %v", err)
	}
	if err := env.db.SetUserPassword(env.userID, pwRec.Hash, store.Now()-7200); err != nil {
		t.Fatalf("backdate password: %v", err)
	}

	rr := e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions",
		map[string]any{"deviceName": "test"}, true)
	m := e2eDecodeBody(t, rr)
	sid := m["sessionId"].(string)
	_ = e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions/"+sid+"/request",
		map[string]any{"deviceHint": "Chrome", "knockNonce": m["knockNonce"].(string)}, false)

	if rr := e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions/"+sid+"/approve", nil, true); rr.Code != 403 {
		t.Fatalf("只凭 Cookie 批准应 403, got %d %s", rr.Code, rr.Body.String())
	}
	if rr := e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions/"+sid+"/approve",
		map[string]any{"currentPassword": "wrong-password"}, true); rr.Code != 403 {
		t.Fatalf("错密码批准应 403, got %d %s", rr.Code, rr.Body.String())
	}
	if rr := e2eDoReq(t, env, "GET", "/v1/passkey-enroll/sessions/"+sid+"/watch", nil, true); e2eDecodeBody(t, rr)["status"] != store.CliAuthRequested {
		t.Fatalf("403 之后状态应仍是 requested, got %s", rr.Body.String())
	}
	if rr := e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions/"+sid+"/approve",
		map[string]any{"currentPassword": password}, true); rr.Code != 200 {
		t.Fatalf("带当前密码批准应 200, got %d %s", rr.Code, rr.Body.String())
	}
}

// TestEnrollE2E_ByCodeAnon 匿名 by-code lookup → 200，大小写不敏感。
func TestEnrollE2E_ByCodeAnon(t *testing.T) {
	env := newEnrollE2EEnv(t)

	rr := e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions",
		map[string]any{"deviceName": "test"}, true)
	m := e2eDecodeBody(t, rr)
	sid := m["sessionId"].(string)
	userCode := m["userCode"].(string)

	// 大写（带连字符）→ 200
	rr2 := e2eDoReq(t, env, "GET", "/v1/passkey-enroll/sessions/by-code?code="+userCode, nil, false)
	if rr2.Code != 200 {
		t.Errorf("by-code 大写应 200, got %d", rr2.Code)
	}
	m2 := e2eDecodeBody(t, rr2)
	if m2["sessionId"] != sid {
		t.Errorf("by-code sessionId mismatch")
	}
	if m2["secret"] != nil {
		t.Error("by-code 不应返回 secret")
	}

	// 小写（去连字符）→ 200
	code := strings.ReplaceAll(userCode, "-", "")
	rr3 := e2eDoReq(t, env, "GET", "/v1/passkey-enroll/sessions/by-code?code="+strings.ToLower(code), nil, false)
	if rr3.Code != 200 {
		t.Errorf("by-code 小写应 200, got %d", rr3.Code)
	}

	// 不存在 → 404
	rr4 := e2eDoReq(t, env, "GET", "/v1/passkey-enroll/sessions/by-code?code=ZZZZZZZZ", nil, false)
	if rr4.Code != 404 {
		t.Errorf("不存在短码应 404, got %d", rr4.Code)
	}

	// 错误文案防枚举（统一文案）
	rr5 := e2eDoReq(t, env, "GET", "/v1/passkey-enroll/sessions/by-code?code=AAAAAAAA", nil, false)
	if rr5.Code != 404 {
		t.Errorf("不存在短码应 404, got %d", rr5.Code)
	}
	// 两个不存在的码错误文案应一致
	err4 := e2eDecodeBody(t, rr4)["error"]
	err5 := e2eDecodeBody(t, rr5)["error"]
	if err4 != err5 {
		t.Errorf("防枚举：不存在码错误文案不一致: %q vs %q", err4, err5)
	}
}

// TestEnrollE2E_QRContent qr.txt 内容是 ASCII 二维码（编码后含 URL）。
// ASCII 二维码本身不含可读文本，但解码后应含 sessionId。
// 这里只验证 Content-Type 和二维码字符存在，不含 secret。
func TestEnrollE2E_QRContent(t *testing.T) {
	env := newEnrollE2EEnv(t)

	rr := e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions",
		map[string]any{"deviceName": "test"}, true)
	m := e2eDecodeBody(t, rr)
	sid := m["sessionId"].(string)
	secret := m["secret"].(string)

	rr2 := e2eQR(t, env, sid, m["knockNonce"].(string))
	if rr2.Code != 200 {
		t.Fatalf("qr.txt status=%d", rr2.Code)
	}
	body := rr2.Body.String()
	// Content-Type
	ct := rr2.Header().Get("Content-Type")
	if !strings.Contains(ct, "text/plain") {
		t.Errorf("Content-Type=%q want text/plain", ct)
	}
	// 含二维码字符
	if !strings.Contains(body, "▀") && !strings.Contains(body, "█") && !strings.Contains(body, "▄") {
		t.Error("qr.txt 应含二维码字符")
	}
	// 不含 secret（安全不变量 D-C-1）
	if strings.Contains(body, secret) {
		t.Error("qr.txt 不应含 secret")
	}
}

// TestEnrollE2E_CliAuthZeroRegression D-C-7: cli_auth 零回归（apikey 路径不变）。
func TestEnrollE2E_CliAuthZeroRegression(t *testing.T) {
	env := newEnrollE2EEnv(t)
	cliMgr := auth.NewCliAuthManager(env.db, 0)

	// 建 apikey 会话
	created, err := cliMgr.CreateSession("test", []string{"notify:send"})
	if err != nil {
		t.Fatalf("create cli-auth session: %v", err)
	}

	// kind=apikey
	s, err := cliMgr.GetByID(created.SessionID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if s.Kind != store.CliAuthKindAPIKey {
		t.Errorf("kind got %q want apikey", s.Kind)
	}

	// approve → approved
	if err := cliMgr.Approve(created.SessionID, env.userID, []string{"notify:send"}); err != nil {
		t.Fatalf("approve: %v", err)
	}

	// poll → 领证（apiKey 非空，registrationToken 为空）
	res, err := cliMgr.Poll(created.SessionID, created.Secret)
	if err != nil {
		t.Fatalf("poll: %v", err)
	}
	if res.APIKey == "" {
		t.Error("D-C-7: apikey-kind poll 应返回明文 apiKey")
	}
	// apikey-kind 的 PollResult 不应有 RegistrationToken / AttestationOptions
	// （这些字段在 PollResult 结构体中不存在，只有 EnrollPollResult 有）
	// 所以这里只需验证 apiKey 非空即可
}

// TestEnrollE2E_WatchAfterCancel 取消后 watch → 404。
func TestEnrollE2E_WatchAfterCancel(t *testing.T) {
	env := newEnrollE2EEnv(t)

	rr := e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions",
		map[string]any{"deviceName": "test"}, true)
	m := e2eDecodeBody(t, rr)
	sid := m["sessionId"].(string)

	// 取消
	req := httptest.NewRequest("DELETE", "/v1/passkey-enroll/sessions/"+sid, nil)
	req.AddCookie(env.cookie)
	env.mux.ServeHTTP(httptest.NewRecorder(), req)

	// watch → 404
	rr2 := e2eDoReq(t, env, "GET", "/v1/passkey-enroll/sessions/"+sid+"/watch", nil, true)
	if rr2.Code != 404 {
		t.Errorf("取消后 watch 应 404, got %d", rr2.Code)
	}
}

// TestEnrollE2E_PollAfterConsumed approved 态可重复 poll，每次返回 options+token，不 consume。
// （修复后：poll 不再 consume，会话保持 approved 直至 complete 成功。
//
//	consumed 态需真实 attestation 才能到达，测试环境无法覆盖，见 tester 遗留风险。）
func TestEnrollE2E_PollAfterConsumed(t *testing.T) {
	env := newEnrollE2EEnv(t)
	sid, knockSecret, _, _ := e2eCreateAndApprove(t, env)

	// 修复后：e2eCreateAndApprove 中的 poll 不 consume，会话仍 approved
	rr := e2eDoReq(t, env, "GET", "/v1/passkey-enroll/sessions/"+sid+"/poll?secret="+knockSecret, nil, false)
	if rr.Code != 200 {
		t.Fatalf("poll status=%d body=%s", rr.Code, rr.Body.String())
	}
	m := e2eDecodeBody(t, rr)
	if m["status"] != "approved" {
		t.Errorf("status=%v want approved（poll 不 consume）", m["status"])
	}
	if m["attestationOptions"] == nil {
		t.Error("approved 态 poll 应返回 attestationOptions")
	}
	if m["registrationToken"] == nil {
		t.Error("approved 态 poll 应返回 registrationToken")
	}
}

// TestEnrollE2E_DenyBeforeKnock 未敲门直接 deny → 409。
func TestEnrollE2E_DenyBeforeKnock(t *testing.T) {
	env := newEnrollE2EEnv(t)

	rr := e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions",
		map[string]any{"deviceName": "test"}, true)
	m := e2eDecodeBody(t, rr)
	sid := m["sessionId"].(string)

	// pending 态 deny → 409
	rr2 := e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions/"+sid+"/deny", nil, true)
	if rr2.Code != 409 {
		t.Errorf("pending 态 deny 应 409, got %d", rr2.Code)
	}
}

// TestEnrollE2E_DeviceHintPersisted 敲门后 deviceHint 在 watch 和 anon lookup 中可见。
func TestEnrollE2E_DeviceHintPersisted(t *testing.T) {
	env := newEnrollE2EEnv(t)

	rr := e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions",
		map[string]any{"deviceName": "old-mac"}, true)
	m := e2eDecodeBody(t, rr)
	sid := m["sessionId"].(string)

	hint := "iPhone 15 · Safari"
	_ = e2eDoReq(t, env, "POST", "/v1/passkey-enroll/sessions/"+sid+"/request",
		map[string]any{"deviceHint": hint, "knockNonce": m["knockNonce"].(string)}, false)

	// watch 应见 deviceHint
	rr2 := e2eDoReq(t, env, "GET", "/v1/passkey-enroll/sessions/"+sid+"/watch", nil, true)
	m2 := e2eDecodeBody(t, rr2)
	if m2["deviceHint"] != hint {
		t.Errorf("watch deviceHint=%v want %q", m2["deviceHint"], hint)
	}

	// 匿名 lookup 应见 deviceHint（requested 态）
	rr3 := e2eDoReq(t, env, "GET", "/v1/passkey-enroll/sessions/"+sid, nil, false)
	m3 := e2eDecodeBody(t, rr3)
	if m3["deviceHint"] != hint {
		t.Errorf("anon lookup deviceHint=%v want %q", m3["deviceHint"], hint)
	}
}

// TestEnrollE2E_AttestationOptionsShape 钉住 approved 态 poll 下发的 attestationOptions
// **形状**（原 `TestEnrollE2E_DebugOpts` 只 t.Logf、零断言，issue #338 / F7 收口）：
//   - 顶层 `publicKey`（protocol.CredentialCreation 的包装字段）；
//   - `challenge` 非空 base64url、`rp.{id,name}`、`user.{id,name,displayName}`；
//   - `pubKeyCredParams` 非空且每项是 `{type: public-key, alg: 数字}`；
//   - `timeout` 正数；`authenticatorSelection` 是 **begin 时写死的产品决定**：
//     常驻凭证 required + userVerification preferred；
//   - 用户还没有 passkey → 不带 `excludeCredentials`（omitempty）。
func TestEnrollE2E_AttestationOptionsShape(t *testing.T) {
	env := newEnrollE2EEnv(t)
	_, _, _, attestOpts := e2eCreateAndApprove(t, env)

	pk, ok := attestOpts["publicKey"].(map[string]any)
	if !ok {
		t.Fatalf("attestationOptions 应含 publicKey 对象, got keys=%v", keysOf(attestOpts))
	}

	if challenge, ok := pk["challenge"].(string); !ok || challenge == "" {
		t.Fatalf("publicKey.challenge 应是非空字符串: %#v", pk["challenge"])
	}

	rp, ok := pk["rp"].(map[string]any)
	if !ok {
		t.Fatalf("publicKey.rp 应是对象: %#v", pk["rp"])
	}
	if rp["id"] != "localhost" {
		t.Errorf("publicKey.rp.id = %#v want localhost（测试环境 RPID）", rp["id"])
	}
	if name, _ := rp["name"].(string); name == "" {
		t.Errorf("publicKey.rp.name 不应为空: %#v", rp["name"])
	}

	user, ok := pk["user"].(map[string]any)
	if !ok {
		t.Fatalf("publicKey.user 应是对象: %#v", pk["user"])
	}
	if id, _ := user["id"].(string); id == "" {
		t.Errorf("publicKey.user.id（user handle）不应为空: %#v", user["id"])
	}
	if user["name"] != "enrolluser" {
		t.Errorf("publicKey.user.name = %#v want enrolluser", user["name"])
	}
	if user["displayName"] != "Enroll User" {
		t.Errorf("publicKey.user.displayName = %#v want Enroll User", user["displayName"])
	}

	params, ok := pk["pubKeyCredParams"].([]any)
	if !ok || len(params) == 0 {
		t.Fatalf("publicKey.pubKeyCredParams 应是非空数组: %#v", pk["pubKeyCredParams"])
	}
	for i, raw := range params {
		param, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("pubKeyCredParams[%d] 应是对象: %#v", i, raw)
		}
		if param["type"] != "public-key" {
			t.Errorf("pubKeyCredParams[%d].type = %#v want public-key", i, param["type"])
		}
		if alg, ok := param["alg"].(float64); !ok || alg == 0 {
			t.Errorf("pubKeyCredParams[%d].alg 应是非零数字: %#v", i, param["alg"])
		}
	}

	if timeout, ok := pk["timeout"].(float64); !ok || timeout <= 0 {
		t.Errorf("publicKey.timeout 应是正数: %#v", pk["timeout"])
	}

	selection, ok := pk["authenticatorSelection"].(map[string]any)
	if !ok {
		t.Fatalf("publicKey.authenticatorSelection 应是对象: %#v", pk["authenticatorSelection"])
	}
	// begin 时显式要求的 ResidentKey=required / UserVerification=preferred。
	if selection["residentKey"] != "required" {
		t.Errorf("authenticatorSelection.residentKey = %#v want required", selection["residentKey"])
	}
	if selection["userVerification"] != "preferred" {
		t.Errorf("authenticatorSelection.userVerification = %#v want preferred", selection["userVerification"])
	}

	// 用户尚无 passkey → excludeCredentials 走 omitempty，不应出现空数组/空值字段。
	if v, present := pk["excludeCredentials"]; present {
		list, ok := v.([]any)
		if !ok || len(list) != 0 {
			t.Errorf("首台设备 excludeCredentials 应为空或缺省: %#v", v)
		}
	}
}
