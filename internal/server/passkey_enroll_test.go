package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/auth/authtest"
	"github.com/zzjcool/anotify/internal/store"
)

// enrollTestEnv 装配一个 Passkey 设备授权测试环境。
type enrollTestEnv struct {
	mux          http.Handler
	mgr          *auth.PasskeyEnrollManager
	db           *store.DB
	svc          *auth.Service
	userID       string
	cookie       *http.Cookie
	sessionStart int64
}

func newEnrollTestEnv(t *testing.T) *enrollTestEnv {
	t.Helper()
	// 限速器随 handler 走（每个 env 一套），只需清 poll 的节流表。
	pollG = &pollGuard{last: make(map[string]time.Time)}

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

	enrollH := &passkeyEnrollHandler{mgr: mgr, db: db, rl: newRateLimiters(Config{}), svc: svc}
	sessMW := svc.Sessions().Middleware

	mux := http.NewServeMux()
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

	return &enrollTestEnv{mux: mux, mgr: mgr, db: db, svc: svc, userID: uid, cookie: cookie, sessionStart: sess.CreatedAt}
}

func enrollDoReq(t *testing.T, env *enrollTestEnv, method, path string, body any, withCookie bool) *httptest.ResponseRecorder {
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

func (env *enrollTestEnv) addUser(t *testing.T, username string) *http.Cookie {
	t.Helper()
	uid, err := env.db.InsertUser(context.Background(), "", username, username)
	if err != nil {
		t.Fatalf("insert user %s: %v", username, err)
	}
	sess, err := env.svc.Sessions().Create(uid, "Other · macOS")
	if err != nil {
		t.Fatalf("create session for %s: %v", username, err)
	}
	return &http.Cookie{Name: auth.SessionCookieName, Value: sess.Token}
}

func enrollDoReqAs(t *testing.T, env *enrollTestEnv, method, path string, body any, cookie *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.AddCookie(cookie)
	rr := httptest.NewRecorder()
	env.mux.ServeHTTP(rr, req)
	return rr
}

func enrollQR(t *testing.T, env *enrollTestEnv, sid, nonce string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("GET", "/v1/passkey-enroll/sessions/"+sid+"/qr.txt", nil)
	req.Header.Set(enrollNonceHeader, nonce)
	rr := httptest.NewRecorder()
	env.mux.ServeHTTP(rr, req)
	return rr
}

func enrollDecodeBody(t *testing.T, rr *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode body %q: %v", rr.Body.String(), err)
	}
	return m
}

type createdEnrollSession struct {
	sessionID  string
	secret     string
	knockNonce string
	userCode   string
	authUrl    string
}

func enrollCreateHelper(t *testing.T, env *enrollTestEnv) createdEnrollSession {
	t.Helper()
	rr := enrollDoReq(t, env, "POST", "/v1/passkey-enroll/sessions",
		map[string]any{"deviceName": "old-macbook"}, true)
	if rr.Code != 200 {
		t.Fatalf("create enroll session status=%d body=%s", rr.Code, rr.Body.String())
	}
	m := enrollDecodeBody(t, rr)
	return createdEnrollSession{
		sessionID:  m["sessionId"].(string),
		secret:     m["secret"].(string),
		knockNonce: m["knockNonce"].(string),
		userCode:   m["userCode"].(string),
		authUrl:    m["authUrl"].(string),
	}
}

// TestEnroll_CreateSession_AuthURLFragment 授权链接把一次性敲门 nonce 放在 fragment（#625）。
func TestEnroll_CreateSession_AuthURLFragment(t *testing.T) {
	env := newEnrollTestEnv(t)
	created := enrollCreateHelper(t, env)

	u, err := url.Parse(created.authUrl)
	if err != nil {
		t.Fatalf("authUrl 解析失败: %v (%q)", err, created.authUrl)
	}
	if got := u.Query().Get("s"); got != created.sessionID {
		t.Errorf("authUrl 的 s 参数 got %q want sessionId %q", got, created.sessionID)
	}
	if want := "n=" + created.knockNonce; u.Fragment != want {
		t.Errorf("authUrl fragment got %q want %q", u.Fragment, want)
	}
	if strings.Contains(created.authUrl, created.secret) {
		t.Error("authUrl 不应含建会话 secret")
	}
}

// TestEnroll_CreateSession 建会话成功 + 参数校验。
func TestEnroll_CreateSession(t *testing.T) {
	env := newEnrollTestEnv(t)

	// 正常建会话
	rr := enrollDoReq(t, env, "POST", "/v1/passkey-enroll/sessions",
		map[string]any{"deviceName": "old-macbook"}, true)
	if rr.Code != 200 {
		t.Fatalf("建会话 status=%d body=%s", rr.Code, rr.Body.String())
	}
	m := enrollDecodeBody(t, rr)
	if m["sessionId"] == nil || m["sessionId"] == "" {
		t.Fatal("sessionId 为空")
	}
	if m["secret"] == nil || m["secret"] == "" {
		t.Fatal("secret 为空")
	}
	if m["userCode"] == nil {
		t.Fatal("userCode 为空")
	}
	if m["authUrl"] == nil {
		t.Fatal("authUrl 为空")
	}
	if m["kind"] != "passkey" {
		t.Errorf("kind got %v want passkey", m["kind"])
	}
	// authUrl 应含 sessionId
	authURL, _ := m["authUrl"].(string)
	sid, _ := m["sessionId"].(string)
	if !strings.Contains(authURL, sid) {
		t.Errorf("authUrl %q 不含 sessionId %q", authURL, sid)
	}
	// authUrl 应指向 passkey-enroll.html
	if !strings.Contains(authURL, "passkey-enroll.html") {
		t.Errorf("authUrl %q 应含 passkey-enroll.html", authURL)
	}

	// 空 deviceName → 400
	rr2 := enrollDoReq(t, env, "POST", "/v1/passkey-enroll/sessions",
		map[string]any{"deviceName": ""}, true)
	if rr2.Code != 400 {
		t.Errorf("空 deviceName 应 400, got %d", rr2.Code)
	}

	// 未登录 → 401
	rr3 := enrollDoReq(t, env, "POST", "/v1/passkey-enroll/sessions",
		map[string]any{"deviceName": "test"}, false)
	if rr3.Code != 401 {
		t.Errorf("未登录建会话应 401, got %d", rr3.Code)
	}
}

// TestEnroll_AnonLookup 匿名 lookup + by-code。
func TestEnroll_AnonLookup(t *testing.T) {
	env := newEnrollTestEnv(t)
	created := enrollCreateHelper(t, env)

	// 匿名 lookup by ID → 200
	rr := enrollDoReq(t, env, "GET", "/v1/passkey-enroll/sessions/"+created.sessionID, nil, false)
	if rr.Code != 200 {
		t.Fatalf("匿名 lookup status=%d body=%s", rr.Code, rr.Body.String())
	}
	m := enrollDecodeBody(t, rr)
	if m["status"] != "pending" {
		t.Errorf("status=%v want pending", m["status"])
	}
	// 不应含密钥
	if m["secret"] != nil {
		t.Error("匿名 lookup 不应返回 secret")
	}
	if m["userId"] != nil {
		t.Error("匿名 lookup 不应返回 userId")
	}

	// 匿名 by-code → 200
	rr2 := enrollDoReq(t, env, "GET", "/v1/passkey-enroll/sessions/by-code?code="+strings.ToLower(created.userCode), nil, false)
	if rr2.Code != 200 {
		t.Fatalf("by-code status=%d body=%s", rr2.Code, rr2.Body.String())
	}
	m2 := enrollDecodeBody(t, rr2)
	if m2["sessionId"] != created.sessionID {
		t.Errorf("sessionId mismatch: %v != %s", m2["sessionId"], created.sessionID)
	}

	// 不存在短码 → 404
	rr3 := enrollDoReq(t, env, "GET", "/v1/passkey-enroll/sessions/by-code?code=ZZZZZZZZ", nil, false)
	if rr3.Code != 404 {
		t.Errorf("不存在短码应 404, got %d", rr3.Code)
	}
}

// TestEnroll_Knock 敲门 pending→requested。
func TestEnroll_Knock(t *testing.T) {
	env := newEnrollTestEnv(t)
	created := enrollCreateHelper(t, env)

	// 敲门 → 200 + secret
	rr := enrollDoReq(t, env, "POST", "/v1/passkey-enroll/sessions/"+created.sessionID+"/request",
		map[string]any{"deviceHint": "Chrome · macOS", "knockNonce": created.knockNonce}, false)
	if rr.Code != 200 {
		t.Fatalf("knock status=%d body=%s", rr.Code, rr.Body.String())
	}
	m := enrollDecodeBody(t, rr)
	knockSecret, _ := m["secret"].(string)
	if knockSecret == "" {
		t.Fatal("敲门应返回 secret")
	}
	// 敲门 secret 不应等于建会话 secret
	if knockSecret == created.secret {
		t.Error("敲门 secret 不应等于建会话 secret")
	}

	// 重复敲门 → 409（已 requested）
	rr2 := enrollDoReq(t, env, "POST", "/v1/passkey-enroll/sessions/"+created.sessionID+"/request",
		map[string]any{"deviceHint": "Chrome", "knockNonce": created.knockNonce}, false)
	if rr2.Code != 409 {
		t.Errorf("重复敲门应 409, got %d", rr2.Code)
	}
}

// TestEnroll_Watch 旧设备轮询。
func TestEnroll_Watch(t *testing.T) {
	env := newEnrollTestEnv(t)
	created := enrollCreateHelper(t, env)

	// 敲门
	rr := enrollDoReq(t, env, "POST", "/v1/passkey-enroll/sessions/"+created.sessionID+"/request",
		map[string]any{"deviceHint": "Chrome · macOS", "knockNonce": created.knockNonce}, false)
	if rr.Code != 200 {
		t.Fatalf("knock status=%d", rr.Code)
	}

	// 旧设备 watch → requested + deviceHint
	rr2 := enrollDoReq(t, env, "GET", "/v1/passkey-enroll/sessions/"+created.sessionID+"/watch", nil, true)
	if rr2.Code != 200 {
		t.Fatalf("watch status=%d body=%s", rr2.Code, rr2.Body.String())
	}
	m := enrollDecodeBody(t, rr2)
	if m["status"] != "requested" {
		t.Errorf("status=%v want requested", m["status"])
	}
	if m["deviceHint"] != "Chrome · macOS" {
		t.Errorf("deviceHint=%v want %q", m["deviceHint"], "Chrome · macOS")
	}

	// 未登录 watch → 401
	rr3 := enrollDoReq(t, env, "GET", "/v1/passkey-enroll/sessions/"+created.sessionID+"/watch", nil, false)
	if rr3.Code != 401 {
		t.Errorf("未登录 watch 应 401, got %d", rr3.Code)
	}
}

// TestEnroll_ApproveDeny 批准/拒绝。
func TestEnroll_ApproveDeny(t *testing.T) {
	env := newEnrollTestEnv(t)
	created := enrollCreateHelper(t, env)

	// 先敲门
	_ = enrollDoReq(t, env, "POST", "/v1/passkey-enroll/sessions/"+created.sessionID+"/request",
		map[string]any{"deviceHint": "Chrome", "knockNonce": created.knockNonce}, false)

	// 批准 → 200
	rr := enrollDoReq(t, env, "POST", "/v1/passkey-enroll/sessions/"+created.sessionID+"/approve", nil, true)
	if rr.Code != 200 {
		t.Fatalf("approve status=%d body=%s", rr.Code, rr.Body.String())
	}
	m := enrollDecodeBody(t, rr)
	if m["status"] != "approved" {
		t.Errorf("status=%v want approved", m["status"])
	}

	// 重复批准 → 409
	rr2 := enrollDoReq(t, env, "POST", "/v1/passkey-enroll/sessions/"+created.sessionID+"/approve", nil, true)
	if rr2.Code != 409 {
		t.Errorf("重复批准应 409, got %d", rr2.Code)
	}
}

// TestEnroll_ApprovePending 未敲门直接批准失败。
func TestEnroll_ApprovePending(t *testing.T) {
	env := newEnrollTestEnv(t)
	created := enrollCreateHelper(t, env)

	// 未敲门直接批准 → 409
	rr := enrollDoReq(t, env, "POST", "/v1/passkey-enroll/sessions/"+created.sessionID+"/approve", nil, true)
	if rr.Code != 409 {
		t.Errorf("pending 态批准应 409, got %d", rr.Code)
	}
}

// TestEnroll_Poll_StatusPoll 轮询状态。
func TestEnroll_Poll_StatusPoll(t *testing.T) {
	env := newEnrollTestEnv(t)
	created := enrollCreateHelper(t, env)

	// 敲门前 poll（用建会话 secret）
	time.Sleep(100 * time.Millisecond) // 避免 pollGuard
	rr := enrollDoReq(t, env, "GET", "/v1/passkey-enroll/sessions/"+created.sessionID+"/poll?secret="+created.secret, nil, false)
	if rr.Code != 200 {
		t.Fatalf("poll pending status=%d body=%s", rr.Code, rr.Body.String())
	}
	m := enrollDecodeBody(t, rr)
	if m["status"] != "pending" {
		t.Errorf("status=%v want pending", m["status"])
	}

	// 敲门
	time.Sleep(100 * time.Millisecond)
	rr2 := enrollDoReq(t, env, "POST", "/v1/passkey-enroll/sessions/"+created.sessionID+"/request",
		map[string]any{"deviceHint": "Chrome", "knockNonce": created.knockNonce}, false)
	knockSecret := enrollDecodeBody(t, rr2)["secret"].(string)

	// 敲门后 poll → requested
	time.Sleep(2200 * time.Millisecond)
	rr3 := enrollDoReq(t, env, "GET", "/v1/passkey-enroll/sessions/"+created.sessionID+"/poll?secret="+knockSecret, nil, false)
	if rr3.Code != 200 {
		t.Fatalf("poll requested status=%d body=%s", rr3.Code, rr3.Body.String())
	}
	m3 := enrollDecodeBody(t, rr3)
	if m3["status"] != "requested" {
		t.Errorf("status=%v want requested", m3["status"])
	}
}

// TestEnroll_Poll_WrongSecret 错 secret → 401。
func TestEnroll_Poll_WrongSecret(t *testing.T) {
	env := newEnrollTestEnv(t)
	created := enrollCreateHelper(t, env)

	rr := enrollDoReq(t, env, "GET", "/v1/passkey-enroll/sessions/"+created.sessionID+"/poll?secret=wrong", nil, false)
	if rr.Code != 401 {
		t.Errorf("错 secret 应 401, got %d", rr.Code)
	}
}

// TestEnroll_QR qr.txt。
func TestEnroll_QR(t *testing.T) {
	env := newEnrollTestEnv(t)
	created := enrollCreateHelper(t, env)

	rr := enrollQR(t, env, created.sessionID, created.knockNonce)
	if rr.Code != 200 {
		t.Fatalf("qr.txt status=%d", rr.Code)
	}
	ct := rr.Header().Get("Content-Type")
	if !strings.Contains(ct, "text/plain") {
		t.Errorf("Content-Type=%q want text/plain", ct)
	}
	body := rr.Body.String()
	if !strings.Contains(body, "▀") && !strings.Contains(body, "█") && !strings.Contains(body, "▄") {
		t.Error("qr.txt 不含二维码字符")
	}
}

// TestEnroll_Cancel 旧设备取消会话。
func TestEnroll_Cancel(t *testing.T) {
	env := newEnrollTestEnv(t)
	created := enrollCreateHelper(t, env)

	req := httptest.NewRequest("DELETE", "/v1/passkey-enroll/sessions/"+created.sessionID, nil)
	req.AddCookie(env.cookie)
	rr := httptest.NewRecorder()
	env.mux.ServeHTTP(rr, req)
	if rr.Code != 200 {
		t.Fatalf("cancel status=%d body=%s", rr.Code, rr.Body.String())
	}
	m := enrollDecodeBody(t, rr)
	if m["status"] != "deleted" {
		t.Errorf("status=%v want deleted", m["status"])
	}

	// 取消后 lookup → 404
	rr2 := enrollDoReq(t, env, "GET", "/v1/passkey-enroll/sessions/"+created.sessionID, nil, false)
	if rr2.Code != 404 {
		t.Errorf("取消后应 404, got %d", rr2.Code)
	}
}

// TestEnroll_ApiKeyKindGuard apikey-kind 会话调 enroll 端点 → 404。
func TestEnroll_ApiKeyKindGuard(t *testing.T) {
	env := newEnrollTestEnv(t)

	// 创建一个 apikey-kind 的 cli-auth 会话
	cliMgr := auth.NewCliAuthManager(env.db, 0)
	created, err := cliMgr.CreateSession("test-device", []string{"notify:send"})
	if err != nil {
		t.Fatalf("create cli-auth session: %v", err)
	}

	// 用 enroll 端点 lookup → 404（kind 不匹配）
	rr := enrollDoReq(t, env, "GET", "/v1/passkey-enroll/sessions/"+created.SessionID, nil, false)
	if rr.Code != 404 {
		t.Errorf("apikey-kind 会话调 enroll lookup 应 404, got %d", rr.Code)
	}

	// 敲门 → 应失败（404 或 409）
	rr2 := enrollDoReq(t, env, "POST", "/v1/passkey-enroll/sessions/"+created.SessionID+"/request",
		map[string]any{"deviceHint": "Chrome"}, false)
	if rr2.Code != 404 && rr2.Code != 400 {
		t.Errorf("apikey-kind 会话敲门应 404/400, got %d", rr2.Code)
	}
}

// TestEnroll_CliAuthZeroRegression CLI 授权零回归（apikey 路径不受影响）。
func TestEnroll_CliAuthZeroRegression(t *testing.T) {
	env := newEnrollTestEnv(t)
	// 复用 enrollTestEnv 的 db + svc，但不经过 enroll handler
	cliMgr := auth.NewCliAuthManager(env.db, 0)

	// 建 apikey 会话
	created, err := cliMgr.CreateSession("test", []string{"notify:send"})
	if err != nil {
		t.Fatalf("create cli-auth session: %v", err)
	}

	// GetByID → kind=apikey
	s, err := cliMgr.GetByID(created.SessionID)
	if err != nil {
		t.Fatalf("get by id: %v", err)
	}
	if s.Kind != store.CliAuthKindAPIKey {
		t.Errorf("kind got %q want apikey", s.Kind)
	}
	if s.Status != store.CliAuthPending {
		t.Errorf("status got %q want pending", s.Status)
	}

	// approve → approved
	if err := cliMgr.Approve(created.SessionID, env.userID, []string{"notify:send"}); err != nil {
		t.Fatalf("approve: %v", err)
	}
	s2, _ := cliMgr.GetByID(created.SessionID)
	if s2.Status != store.CliAuthApproved {
		t.Errorf("status got %q want approved", s2.Status)
	}

	// poll → 领证（apiKey 非空）
	res, err := cliMgr.Poll(created.SessionID, created.Secret)
	if err != nil {
		t.Fatalf("poll: %v", err)
	}
	if res.APIKey == "" {
		t.Error("apikey-kind poll 应返回明文 apiKey")
	}
}

func TestPasskeyEnrollApprove_NonInitiator_Returns404AndKeepsOwner(t *testing.T) {
	env := newEnrollTestEnv(t)
	created := enrollCreateHelper(t, env)
	base := "/v1/passkey-enroll/sessions/" + created.sessionID

	_ = enrollDoReq(t, env, "POST", base+"/request", map[string]any{"deviceHint": "Chrome", "knockNonce": created.knockNonce}, false)

	other := env.addUser(t, "bob")
	rr := enrollDoReqAs(t, env, "POST", base+"/approve", nil, other)
	if rr.Code != 404 {
		t.Fatalf("非发起者批准应 404, got %d body=%s", rr.Code, rr.Body.String())
	}

	got, err := env.mgr.GetByID(created.sessionID)
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	if got.Status != store.CliAuthRequested {
		t.Errorf("status got %q want %q（越权批准不得推进状态机）", got.Status, store.CliAuthRequested)
	}
	if got.UserID != env.userID {
		t.Errorf("userID got %q want %q（发起者不得被批准者覆盖）", got.UserID, env.userID)
	}

	rr2 := enrollDoReq(t, env, "GET", base+"/watch", nil, true)
	if rr2.Code != 200 {
		t.Fatalf("发起者 watch 应 200, got %d body=%s", rr2.Code, rr2.Body.String())
	}
	if m := enrollDecodeBody(t, rr2); m["status"] != "requested" {
		t.Errorf("watch status=%v want requested", m["status"])
	}
}

func TestPasskeyEnrollDeny_NonInitiator_Returns404(t *testing.T) {
	env := newEnrollTestEnv(t)
	created := enrollCreateHelper(t, env)
	base := "/v1/passkey-enroll/sessions/" + created.sessionID

	_ = enrollDoReq(t, env, "POST", base+"/request", map[string]any{"deviceHint": "Chrome", "knockNonce": created.knockNonce}, false)

	other := env.addUser(t, "bob")
	rr := enrollDoReqAs(t, env, "POST", base+"/deny", nil, other)
	if rr.Code != 404 {
		t.Fatalf("非发起者拒绝应 404, got %d body=%s", rr.Code, rr.Body.String())
	}

	got, _ := env.mgr.GetByID(created.sessionID)
	if got.Status != store.CliAuthRequested {
		t.Errorf("status got %q want %q（越权拒绝不得推进状态机）", got.Status, store.CliAuthRequested)
	}
}

func TestPasskeyEnrollNonInitiator_ExpiredSessionStill404(t *testing.T) {
	env := newEnrollTestEnv(t)
	other := env.addUser(t, "bob")

	for _, action := range []string{"approve", "deny"} {
		t.Run(action, func(t *testing.T) {
			created := enrollCreateHelper(t, env)
			base := "/v1/passkey-enroll/sessions/" + created.sessionID
			if rr := enrollDoReq(t, env, "POST", base+"/request", map[string]any{"deviceHint": "Chrome", "knockNonce": created.knockNonce}, false); rr.Code != 200 {
				t.Fatalf("knock: %d %s", rr.Code, rr.Body.String())
			}

			env.mgr.SetClock(func() time.Time { return time.Now().Add(11 * time.Minute) })
			t.Cleanup(func() { env.mgr.SetClock(time.Now) })

			rr := enrollDoReqAs(t, env, "POST", base+"/"+action, nil, other)
			if rr.Code != 404 {
				t.Fatalf("非发起者操作未迁移的过期会话应 404, got %d body=%s", rr.Code, rr.Body.String())
			}
			got, err := env.db.GetCliAuthSession(created.sessionID)
			if err != nil {
				t.Fatalf("get session: %v", err)
			}
			if got.Status != store.CliAuthRequested || got.UserID != env.userID {
				t.Fatalf("越权请求改动了会话: status=%q userID=%q", got.Status, got.UserID)
			}

			if rrw := enrollDoReq(t, env, "GET", base+"/watch", nil, true); rrw.Code != 200 {
				t.Fatalf("属主 watch 过期会话应 200, got %d body=%s", rrw.Code, rrw.Body.String())
			}
			rr2 := enrollDoReqAs(t, env, "POST", base+"/"+action, nil, other)
			if rr2.Code != 404 {
				t.Fatalf("会话已惰性过期后非发起者仍应 404, got %d body=%s", rr2.Code, rr2.Body.String())
			}

			rro := enrollDoReq(t, env, "POST", base+"/"+action, nil, true)
			if rro.Code != 409 {
				t.Fatalf("属主操作过期会话应 409, got %d body=%s", rro.Code, rro.Body.String())
			}
			if m := enrollDecodeBody(t, rro); m["status"] != store.CliAuthExpired {
				t.Errorf("409 body status=%v want expired", m["status"])
			}
		})
	}
}

func TestPasskeyEnrollNonInitiator_NoStateChange(t *testing.T) {
	env := newEnrollTestEnv(t)
	other := env.addUser(t, "bob")

	for _, tc := range []struct {
		name    string
		method  string
		suffix  string
		expired bool
		want    string
	}{
		{"watch", "GET", "/watch", false, store.CliAuthRequested},
		{"cancel", "DELETE", "", false, ""},
		{"watch_expired", "GET", "/watch", true, store.CliAuthExpired},
		{"cancel_expired", "DELETE", "", true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			created := enrollCreateHelper(t, env)
			base := "/v1/passkey-enroll/sessions/" + created.sessionID
			if rr := enrollDoReq(t, env, "POST", base+"/request", map[string]any{"deviceHint": "Chrome", "knockNonce": created.knockNonce}, false); rr.Code != 200 {
				t.Fatalf("knock: %d %s", rr.Code, rr.Body.String())
			}
			if tc.expired {
				env.mgr.SetClock(func() time.Time { return time.Now().Add(11 * time.Minute) })
				t.Cleanup(func() { env.mgr.SetClock(time.Now) })
			}

			rr := enrollDoReqAs(t, env, tc.method, base+tc.suffix, nil, other)
			if rr.Code != 404 {
				t.Fatalf("非发起者 %s 应 404, got %d body=%s", tc.name, rr.Code, rr.Body.String())
			}
			got, err := env.db.GetCliAuthSession(created.sessionID)
			if err != nil {
				t.Fatalf("get session: %v", err)
			}
			if got.Status != store.CliAuthRequested || got.UserID != env.userID {
				t.Fatalf("越权 %s 不得推进状态机: status=%q userID=%q", tc.name, got.Status, got.UserID)
			}

			if tc.method == "DELETE" {
				if rro := enrollDoReq(t, env, "DELETE", base, nil, true); rro.Code != 200 {
					t.Fatalf("属主 cancel 应 200, got %d body=%s", rro.Code, rro.Body.String())
				}
				return
			}
			rro := enrollDoReq(t, env, "GET", base+"/watch", nil, true)
			if rro.Code != 200 || enrollDecodeBody(t, rro)["status"] != tc.want {
				t.Fatalf("属主 watch 应 200/%s, got %d body=%s", tc.want, rro.Code, rro.Body.String())
			}
		})
	}
}

func TestPasskeyEnrollApprove_NonInitiatorOnAPIKeyKind_Returns404(t *testing.T) {
	env := newEnrollTestEnv(t)
	other := env.addUser(t, "bob")
	cliMgr := auth.NewCliAuthManager(env.db, 0)
	created, err := cliMgr.CreateSession("test", []string{"notify:send"})
	if err != nil {
		t.Fatalf("create cli-auth session: %v", err)
	}
	if _, err := env.db.KnockCliAuthSession(created.SessionID, "", "Chrome", "hash", "203.0.113.9", "UA"); err != nil {
		t.Fatalf("mark requested: %v", err)
	}

	for _, action := range []string{"approve", "deny"} {
		rr := enrollDoReqAs(t, env, "POST", "/v1/passkey-enroll/sessions/"+created.SessionID+"/"+action, nil, other)
		if rr.Code != 404 {
			t.Fatalf("非发起者操作 apikey-kind 会话 %s 应 404（属主先于 kind guard）, got %d body=%s", action, rr.Code, rr.Body.String())
		}
	}
}

func TestPasskeyEnrollWatch_InitiatorStillSeesAfterApprove(t *testing.T) {
	env := newEnrollTestEnv(t)
	created := enrollCreateHelper(t, env)
	base := "/v1/passkey-enroll/sessions/" + created.sessionID

	_ = enrollDoReq(t, env, "POST", base+"/request", map[string]any{"deviceHint": "Chrome", "knockNonce": created.knockNonce}, false)
	if rr := enrollDoReq(t, env, "POST", base+"/approve", nil, true); rr.Code != 200 {
		t.Fatalf("发起者批准应 200, got %d body=%s", rr.Code, rr.Body.String())
	}

	rr := enrollDoReq(t, env, "GET", base+"/watch", nil, true)
	if rr.Code != 200 {
		t.Fatalf("批准后发起者 watch 应 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	if m := enrollDecodeBody(t, rr); m["status"] != "approved" {
		t.Errorf("watch status=%v want approved", m["status"])
	}
}

func TestPasskeyEnrollKnock_OnlyOnce(t *testing.T) {
	env := newEnrollTestEnv(t)
	created := enrollCreateHelper(t, env)
	base := "/v1/passkey-enroll/sessions/" + created.sessionID

	rr := enrollDoReq(t, env, "POST", base+"/request", map[string]any{"deviceHint": "Chrome · macOS", "knockNonce": created.knockNonce}, false)
	if rr.Code != 200 {
		t.Fatalf("首次敲门 status=%d body=%s", rr.Code, rr.Body.String())
	}
	before, err := env.mgr.GetByID(created.sessionID)
	if err != nil {
		t.Fatalf("get session: %v", err)
	}

	rr2 := enrollDoReq(t, env, "POST", base+"/request", map[string]any{"deviceHint": "Firefox", "knockNonce": created.knockNonce}, false)
	if rr2.Code != 409 {
		t.Fatalf("重复敲门应 409, got %d body=%s", rr2.Code, rr.Body.String())
	}

	after, _ := env.mgr.GetByID(created.sessionID)
	if after.SecretHash != before.SecretHash {
		t.Error("重复敲门不得重写 secret_hash")
	}
	if after.DeviceHint != before.DeviceHint {
		t.Errorf("重复敲门不得重写 deviceHint: got %q want %q", after.DeviceHint, before.DeviceHint)
	}
}

// TestPasskeyEnrollKnock_NonceRequired 只知道 sessionId 的第三方敲不动门：
// 没有建会话时登记的一次性 nonce 一律 403，且会话仍停在 pending、secret 不变（#625）。
func TestPasskeyEnrollKnock_NonceRequired(t *testing.T) {
	env := newEnrollTestEnv(t)
	created := enrollCreateHelper(t, env)
	base := "/v1/passkey-enroll/sessions/" + created.sessionID
	before, err := env.mgr.GetByID(created.sessionID)
	if err != nil {
		t.Fatalf("get session: %v", err)
	}

	for name, body := range map[string]map[string]any{
		"缺 knockNonce": {"deviceHint": "attacker"},
		"错 knockNonce": {"deviceHint": "attacker", "knockNonce": strings.Repeat("A", len(created.knockNonce))},
	} {
		rr := enrollDoReq(t, env, "POST", base+"/request", body, false)
		if rr.Code != 403 {
			t.Fatalf("%s: 应 403, got %d body=%s", name, rr.Code, rr.Body.String())
		}
		if strings.Contains(rr.Body.String(), "secret") {
			t.Fatalf("%s: 响应不应带 secret: %s", name, rr.Body.String())
		}
	}

	after, _ := env.db.GetCliAuthSession(created.sessionID)
	if after.Status != store.CliAuthPending {
		t.Errorf("失败敲门不应推进状态机: %q", after.Status)
	}
	if after.SecretHash != before.SecretHash || after.DeviceHint != "" {
		t.Errorf("失败敲门不应写库: secretHash=%q deviceHint=%q", after.SecretHash, after.DeviceHint)
	}

	rr := enrollDoReq(t, env, "POST", base+"/request",
		map[string]any{"deviceHint": "Chrome", "knockNonce": created.knockNonce}, false)
	if rr.Code != 200 {
		t.Fatalf("带对 nonce 的敲门应 200, got %d body=%s", rr.Code, rr.Body.String())
	}
}

// TestPasskeyEnrollQR_NonceGated 二维码正文含敲门 nonce，所以渲染端点必须被 nonce 门控。
func TestPasskeyEnrollQR_NonceGated(t *testing.T) {
	env := newEnrollTestEnv(t)
	created := enrollCreateHelper(t, env)

	if rr := enrollQR(t, env, created.sessionID, ""); rr.Code != 403 {
		t.Errorf("缺 nonce 的 qr.txt 应 403, got %d", rr.Code)
	}
	if rr := enrollQR(t, env, created.sessionID, "wrong-nonce"); rr.Code != 403 {
		t.Errorf("错 nonce 的 qr.txt 应 403, got %d", rr.Code)
	}
	rr := enrollQR(t, env, created.sessionID, created.knockNonce)
	if rr.Code != 200 {
		t.Fatalf("带对 nonce 的 qr.txt 应 200, got %d", rr.Code)
	}
	if rr.Body.String() == "" {
		t.Fatal("qr.txt 正文为空")
	}
}

// TestPasskeyEnrollWatch_RequesterContext 批准页能看到服务端确认的敲门来源（不是新设备自报的）。
func TestPasskeyEnrollWatch_RequesterContext(t *testing.T) {
	env := newEnrollTestEnv(t)
	created := enrollCreateHelper(t, env)
	base := "/v1/passkey-enroll/sessions/" + created.sessionID

	req := httptest.NewRequest("POST", base+"/request",
		strings.NewReader(`{"deviceHint":"Chrome · macOS","knockNonce":"`+created.knockNonce+`"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Mozilla/5.0 (iPhone) TestUA/1.0")
	req.RemoteAddr = "198.51.100.77:4444"
	rrKnock := httptest.NewRecorder()
	env.mux.ServeHTTP(rrKnock, req)
	if rrKnock.Code != 200 {
		t.Fatalf("knock status=%d body=%s", rrKnock.Code, rrKnock.Body.String())
	}

	rr := enrollDoReq(t, env, "GET", base+"/watch", nil, true)
	if rr.Code != 200 {
		t.Fatalf("watch status=%d body=%s", rr.Code, rr.Body.String())
	}
	m := enrollDecodeBody(t, rr)
	if m["createdAt"] == nil {
		t.Error("watch 应回 createdAt")
	}
	if m["requesterUserAgent"] != "Mozilla/5.0 (iPhone) TestUA/1.0" {
		t.Errorf("requesterUserAgent got %v", m["requesterUserAgent"])
	}
	if m["requesterIp"] != "198.51.100.77" {
		t.Errorf("requesterIp got %v want 198.51.100.77（服务端记录的来源）", m["requesterIp"])
	}
}

// TestPasskeyEnrollWatch_RequesterIPIgnoresSpoofedXFF 批准页只认紧邻代理追加的 XFF 最右一跳（#625）。
func TestPasskeyEnrollWatch_RequesterIPIgnoresSpoofedXFF(t *testing.T) {
	old := trustProxyHeaders
	trustProxyHeaders = true
	t.Cleanup(func() { trustProxyHeaders = old })

	env := newEnrollTestEnv(t)
	created := enrollCreateHelper(t, env)
	base := "/v1/passkey-enroll/sessions/" + created.sessionID

	req := httptest.NewRequest("POST", base+"/request",
		strings.NewReader(`{"deviceHint":"Chrome","knockNonce":"`+created.knockNonce+`"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-For", "203.0.113.200, 198.51.100.42")
	req.RemoteAddr = "10.0.0.1:9999"
	rrKnock := httptest.NewRecorder()
	env.mux.ServeHTTP(rrKnock, req)
	if rrKnock.Code != 200 {
		t.Fatalf("knock status=%d body=%s", rrKnock.Code, rrKnock.Body.String())
	}

	rr := enrollDoReq(t, env, "GET", base+"/watch", nil, true)
	if rr.Code != 200 {
		t.Fatalf("watch status=%d body=%s", rr.Code, rr.Body.String())
	}
	if got := enrollDecodeBody(t, rr)["requesterIp"]; got != "198.51.100.42" {
		t.Errorf("requesterIp got %v want 198.51.100.42（左端 203.0.113.200 是客户端自报的）", got)
	}
}

// TestPasskeyEnrollKnock_ShortCodePath 短码路径没有 fragment 可传 nonce：
// 用旧设备上显示的短码当敲门凭证同样能敲门（#625）。
func TestPasskeyEnrollKnock_ShortCodePath(t *testing.T) {
	env := newEnrollTestEnv(t)
	created := enrollCreateHelper(t, env)
	base := "/v1/passkey-enroll/sessions/" + created.sessionID

	rr := enrollDoReq(t, env, "POST", base+"/request",
		map[string]any{"deviceHint": "Chrome", "knockNonce": strings.ReplaceAll(created.userCode, "-", "")}, false)
	if rr.Code != 200 {
		t.Fatalf("短码敲门应 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	if m := enrollDecodeBody(t, rr); m["secret"] == "" {
		t.Error("短码敲门应返回 secret")
	}
}

func TestEnrollApprove_RequiresStepUpTokenForPasskeyAccount(t *testing.T) {
	env := newEnrollTestEnv(t)
	authn, err := authtest.New()
	if err != nil {
		t.Fatalf("authtest.New: %v", err)
	}
	pk, err := authn.Passkey(env.userID, "existing-passkey", env.sessionStart-60)
	if err != nil {
		t.Fatalf("passkey row: %v", err)
	}
	if err := env.db.CreatePasskey(pk); err != nil {
		t.Fatalf("create passkey: %v", err)
	}

	created := enrollCreateHelper(t, env)
	base := "/v1/passkey-enroll/sessions/" + created.sessionID
	if rr := enrollDoReq(t, env, "POST", base+"/request",
		map[string]any{"deviceHint": "Chrome · macOS", "knockNonce": created.knockNonce}, false); rr.Code != 200 {
		t.Fatalf("knock status=%d body=%s", rr.Code, rr.Body.String())
	}

	if rr := enrollDoReq(t, env, "POST", base+"/approve", nil, true); rr.Code != 403 {
		t.Fatalf("有 Passkey 但无复核材料批准应 403, got %d body=%s", rr.Code, rr.Body.String())
	}

	opts, err := env.svc.BeginStepUpAssertion(env.userID)
	if err != nil {
		t.Fatalf("BeginStepUpAssertion: %v", err)
	}
	body, err := authn.Assertion(opts)
	if err != nil {
		t.Fatalf("sign assertion: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/auth/stepup/passkey", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	token, err := env.svc.FinishStepUpAssertion(env.userID, req, env.sessionStart)
	if err != nil {
		t.Fatalf("FinishStepUpAssertion: %v", err)
	}
	if rr := enrollDoReq(t, env, "POST", base+"/approve",
		map[string]any{"stepUpToken": token}, true); rr.Code != 200 {
		t.Fatalf("带 stepUpToken 批准应 200, got %d body=%s", rr.Code, rr.Body.String())
	}
}

// TestEnroll_ApproveMarksBootstrapOnly 锁死 #890 的批准新设备分支：零因子账号（无密码、无 Passkey）
// 的批准只能自举，必须把标记落到账号上 —— 否则「批准 → 新设备登录成新会话」就能绕开复核。
func TestEnroll_ApproveMarksBootstrapOnly(t *testing.T) {
	env := newEnrollTestEnv(t)
	created := enrollCreateHelper(t, env)
	base := "/v1/passkey-enroll/sessions/" + created.sessionID
	if rr := enrollDoReq(t, env, "POST", base+"/request",
		map[string]any{"deviceHint": "Chrome · macOS", "knockNonce": created.knockNonce}, false); rr.Code != 200 {
		t.Fatalf("knock status=%d body=%s", rr.Code, rr.Body.String())
	}
	if only, err := env.db.UserBootstrapOnly(env.userID); err != nil || only {
		t.Fatalf("批准前不该带标记: only=%v err=%v", only, err)
	}
	if rr := enrollDoReq(t, env, "POST", base+"/approve", nil, true); rr.Code != 200 {
		t.Fatalf("零因子自举应 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	if only, err := env.db.UserBootstrapOnly(env.userID); err != nil || !only {
		t.Fatalf("零因子批准必须落成账号标记: only=%v err=%v", only, err)
	}
}

// TestEnroll_ApproveRejectedDoesNotMarkBootstrap 守住 #890 review 第 4 条的另一半：
// 批准前置校验（Approvable：属主/kind/过期/状态）在落标记之前，注定 409 的请求不留标记。
func TestEnroll_ApproveRejectedDoesNotMarkBootstrap(t *testing.T) {
	env := newEnrollTestEnv(t)
	created := enrollCreateHelper(t, env)
	base := "/v1/passkey-enroll/sessions/" + created.sessionID
	if rr := enrollDoReq(t, env, "POST", base+"/approve", nil, true); rr.Code != 409 {
		t.Fatalf("pending 态批准应 409, got %d body=%s", rr.Code, rr.Body.String())
	}
	if only, err := env.db.UserBootstrapOnly(env.userID); err != nil || only {
		t.Fatalf("被拒的批准不得留下自举标记: only=%v err=%v", only, err)
	}
}
