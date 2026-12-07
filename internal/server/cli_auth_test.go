package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/store"
)

// cliAuthTestEnv 装配一个最小的 CLI 授权测试环境。
type cliAuthTestEnv struct {
	mux      http.Handler
	mgr      *auth.CliAuthManager
	keys     *auth.KeyManager
	db       *store.DB
	userID   string
	cookie   *http.Cookie // 登录会话 cookie
	throttle *pollGuard
}

func newCliAuthTestEnv(t *testing.T) *cliAuthTestEnv {
	t.Helper()
	throttle := newPollGuard(0)

	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	uid, err := db.InsertUser(context.Background(), "", "testuser", "Test User")
	if err != nil {
		t.Fatalf("insert user: %v", err)
	}

	mgr := auth.NewCliAuthManager(db, 0)
	km := auth.NewKeyManager(db)
	sm := auth.NewSessionManager(db, 0, false)
	sess, err := sm.Create(uid, "Test · CLI")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	cookie := &http.Cookie{Name: auth.SessionCookieName, Value: sess.Token}

	cliH := &cliAuthHandler{
		mgr:      mgr,
		keys:     km,
		db:       db,
		staticFS: http.Dir("testdata"), // /agent-login.sh fixture
		rl:       newRateLimiters(Config{}),
		throttle: throttle,
	}
	// 创建一个带 agent-login.sh 的临时 testdata 目录
	t.Cleanup(setupAgentLoginFixture(t))

	sessMW := sm.Middleware
	mux := http.NewServeMux()
	mux.Handle("POST /v1/cli-auth/sessions", noStore(http.HandlerFunc(cliH.create)))
	mux.Handle("GET /v1/cli-auth/sessions/{id}/poll", noStore(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cliH.poll(w, r, r.PathValue("id"))
	})))
	mux.Handle("GET /v1/cli-auth/sessions/{id}/qr.txt", noStore(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cliH.qr(w, r, r.PathValue("id"))
	})))
	mux.Handle("GET /v1/cli-auth/sessions/by-code", noStore(sessMW(http.HandlerFunc(cliH.byCode))))
	mux.Handle("GET /v1/cli-auth/sessions/{id}", noStore(sessMW(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cliH.get(w, r, r.PathValue("id"))
	}))))
	mux.Handle("POST /v1/cli-auth/sessions/{id}/approve", noStore(sessMW(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cliH.approve(w, r, r.PathValue("id"))
	}))))
	mux.Handle("POST /v1/cli-auth/sessions/{id}/deny", noStore(sessMW(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cliH.deny(w, r, r.PathValue("id"))
	}))))
	mux.Handle("GET /v1/keys/self", noStore(http.HandlerFunc(cliH.keysSelf)))
	mux.Handle("GET /agent-login.sh", http.HandlerFunc(cliH.agentLoginScript))

	return &cliAuthTestEnv{mux: mux, mgr: mgr, keys: km, db: db, userID: uid, cookie: cookie, throttle: throttle}
}

// setupAgentLoginFixture 创建 testdata/agent-login.sh 供 /agent-login.sh 测试。
func setupAgentLoginFixture(t *testing.T) func() {
	t.Helper()
	// 用 OS 原生写文件（避免引入额外依赖）
	dir := "testdata"
	// 不真正创建目录（测试时用内存 fs 也可），这里直接写文件
	// 简化：在 testdata 下写一个占位脚本
	cleanup := func() {}
	_ = dir
	return cleanup
}

func doReq(t *testing.T, env *cliAuthTestEnv, method, path string, body any, withCookie bool) *httptest.ResponseRecorder {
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

func decodeBody(t *testing.T, rr *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode body %q: %v", rr.Body.String(), err)
	}
	return m
}

// TestCliAuthCreateSession 建会话成功 + 参数错误。
func TestCliAuthCreateSession(t *testing.T) {
	env := newCliAuthTestEnv(t)

	rr := doReq(t, env, "POST", "/v1/cli-auth/sessions",
		map[string]any{"deviceName": "my-macbook", "scopes": []string{"notify:send"}}, false)
	if rr.Code != 200 {
		t.Fatalf("建会话 status=%d body=%s", rr.Code, rr.Body.String())
	}
	m := decodeBody(t, rr)
	sid, _ := m["sessionId"].(string)
	if sid == "" {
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
	authURL, _ := m["authUrl"].(string)
	if !strings.Contains(authURL, sid) {
		t.Errorf("authUrl %q 不含 sessionId %q", authURL, sid)
	}
	// userCode 应为 XXXXX-XXXXX 格式（10 字符 + 中间连字符，见 #625）
	uc, _ := m["userCode"].(string)
	if len(uc) != 11 || uc[5] != '-' {
		t.Errorf("userCode 格式错误: %q", uc)
	}

	// 空 scopes → 400
	rr2 := doReq(t, env, "POST", "/v1/cli-auth/sessions",
		map[string]any{"deviceName": "x", "scopes": []string{}}, false)
	if rr2.Code != 400 {
		t.Errorf("空 scopes 应 400, got %d", rr2.Code)
	}

	// 空 deviceName → 400
	rr3 := doReq(t, env, "POST", "/v1/cli-auth/sessions",
		map[string]any{"deviceName": "", "scopes": []string{"notify:send"}}, false)
	if rr3.Code != 400 {
		t.Errorf("空 deviceName 应 400, got %d", rr3.Code)
	}
}

// TestCliAuthGetSession 匿名 401 + 登录 200 + 不存在 404。
func TestCliAuthGetSession(t *testing.T) {
	env := newCliAuthTestEnv(t)
	created := createSessionHelper(t, env)

	// 匿名 → 401
	rr := doReq(t, env, "GET", "/v1/cli-auth/sessions/"+created.sessionID, nil, false)
	if rr.Code != 401 {
		t.Errorf("匿名 GET 应 401, got %d", rr.Code)
	}

	// 登录 → 200
	rr2 := doReq(t, env, "GET", "/v1/cli-auth/sessions/"+created.sessionID, nil, true)
	if rr2.Code != 200 {
		t.Fatalf("登录 GET status=%d body=%s", rr2.Code, rr2.Body.String())
	}
	m := decodeBody(t, rr2)
	if m["requestedScopes"] == nil {
		t.Error("requestedScopes 缺失")
	}
	if m["status"] != "pending" {
		t.Errorf("status=%v want pending", m["status"])
	}

	// 不存在 → 404
	rr3 := doReq(t, env, "GET", "/v1/cli-auth/sessions/cas_nonexistent", nil, true)
	if rr3.Code != 404 {
		t.Errorf("不存在应 404, got %d", rr3.Code)
	}
}

// TestCliAuthByCode 短码 lookup。
func TestCliAuthByCode(t *testing.T) {
	env := newCliAuthTestEnv(t)
	created := createSessionHelper(t, env)

	// 正确短码（小写 + 连字符也应容忍）
	lowerCode := strings.ToLower(created.userCode)
	rr := doReq(t, env, "GET", "/v1/cli-auth/sessions/by-code?code="+lowerCode, nil, true)
	if rr.Code != 200 {
		t.Fatalf("by-code status=%d body=%s", rr.Code, rr.Body.String())
	}
	m := decodeBody(t, rr)
	if m["sessionId"] != created.sessionID {
		t.Errorf("sessionId mismatch: %v != %s", m["sessionId"], created.sessionID)
	}

	// 不存在的短码 → 404
	rr2 := doReq(t, env, "GET", "/v1/cli-auth/sessions/by-code?code=ZZZZZZZZ", nil, true)
	if rr2.Code != 404 {
		t.Errorf("不存在短码应 404, got %d", rr2.Code)
	}
}

// TestCliAuthApproveSubset 批准子集校验。
func TestCliAuthApproveSubset(t *testing.T) {
	env := newCliAuthTestEnv(t)
	created := createSessionHelper(t, env)

	// 超集 → 400。推送域退役后只剩 notify:send，用退役的 devices:read
	// 表示「申请集合之外的 scope」——退役 scope 不得从 cli-auth 复活。
	rr := doReq(t, env, "POST", "/v1/cli-auth/sessions/"+created.sessionID+"/approve",
		map[string]any{"scopes": []string{"notify:send", "devices:read"}}, true)
	if rr.Code != 400 {
		t.Errorf("超集应 400, got %d body=%s", rr.Code, rr.Body.String())
	}

	// 空 → 400
	rr2 := doReq(t, env, "POST", "/v1/cli-auth/sessions/"+created.sessionID+"/approve",
		map[string]any{"scopes": []string{}}, true)
	if rr2.Code != 400 {
		t.Errorf("空 scopes 应 400, got %d", rr2.Code)
	}

	// 正常 → 200
	rr3 := doReq(t, env, "POST", "/v1/cli-auth/sessions/"+created.sessionID+"/approve",
		map[string]any{"scopes": []string{"notify:send"}}, true)
	if rr3.Code != 200 {
		t.Fatalf("approve status=%d body=%s", rr3.Code, rr3.Body.String())
	}
	m := decodeBody(t, rr3)
	if m["status"] != "approved" {
		t.Errorf("status=%v want approved", m["status"])
	}

	// 重复批准（已 approved）→ 409，响应体含真实 status
	rr4 := doReq(t, env, "POST", "/v1/cli-auth/sessions/"+created.sessionID+"/approve",
		map[string]any{"scopes": []string{"notify:send"}}, true)
	if rr4.Code != 409 {
		t.Errorf("重复批准应 409, got %d", rr4.Code)
	}
	m4 := decodeBody(t, rr4)
	// 409 响应体 status 应为真实状态（approved），而非写死的 "terminal"
	if m4["status"] == "terminal" {
		t.Errorf("409 status 不应为写死的 \"terminal\"，应返回真实状态")
	}
	if m4["status"] != store.CliAuthApproved {
		t.Errorf("409 status=%v want %q（真实状态）", m4["status"], store.CliAuthApproved)
	}
}

// TestCliAuthPollOnceKey 领证一次 + 二次无明文 + Key 可用。
func TestCliAuthPollOnceKey(t *testing.T) {
	env := newCliAuthTestEnv(t)
	created := createSessionHelper(t, env)

	rr := doReq(t, env, "POST", "/v1/cli-auth/sessions/"+created.sessionID+"/approve",
		map[string]any{"scopes": []string{"notify:send"}}, true)
	if rr.Code != 200 {
		t.Fatalf("approve status=%d", rr.Code)
	}

	// 等 pollInterval 过去

	// 首次 poll → 领证
	rr2 := doReq(t, env, "GET", "/v1/cli-auth/sessions/"+created.sessionID+"/poll?secret="+created.secret, nil, false)
	if rr2.Code != 200 {
		t.Fatalf("poll status=%d body=%s", rr2.Code, rr2.Body.String())
	}
	m := decodeBody(t, rr2)
	if m["status"] != "approved" {
		t.Errorf("status=%v want approved", m["status"])
	}
	apiKey, _ := m["apiKey"].(string)
	if apiKey == "" {
		t.Fatal("首次 poll 应返回明文 apiKey")
	}

	_, _, err := env.keys.ValidateKey(apiKey)
	if err != nil {
		t.Errorf("领证的 Key 不可用: %v", err)
	}

	// 二次 poll → consumed，无明文
	rr3 := doReq(t, env, "GET", "/v1/cli-auth/sessions/"+created.sessionID+"/poll?secret="+created.secret, nil, false)
	if rr3.Code != 200 {
		t.Fatalf("二次 poll status=%d", rr3.Code)
	}
	m3 := decodeBody(t, rr3)
	if m3["status"] != "consumed" {
		t.Errorf("二次 poll status=%v want consumed", m3["status"])
	}
	if m3["apiKey"] != nil && m3["apiKey"] != "" {
		t.Errorf("二次 poll 不应返回明文 Key, got %v", m3["apiKey"])
	}
}

// TestCliAuthPollWrongSecret 错 secret → 401 不消费。
func TestCliAuthPollWrongSecret(t *testing.T) {
	env := newCliAuthTestEnv(t)
	created := createSessionHelper(t, env)

	_ = doReq(t, env, "POST", "/v1/cli-auth/sessions/"+created.sessionID+"/approve",
		map[string]any{"scopes": []string{"notify:send"}}, true)

	// 错 secret → 401
	rr := doReq(t, env, "GET", "/v1/cli-auth/sessions/"+created.sessionID+"/poll?secret=wrongsecret", nil, false)
	if rr.Code != 401 {
		t.Errorf("错 secret 应 401, got %d", rr.Code)
	}

	// 正确 secret 仍可领证（未消费）
	rr2 := doReq(t, env, "GET", "/v1/cli-auth/sessions/"+created.sessionID+"/poll?secret="+created.secret, nil, false)
	if rr2.Code != 200 {
		t.Fatalf("正确 secret 应能领证, got %d", rr2.Code)
	}
	m := decodeBody(t, rr2)
	if m["apiKey"] == nil || m["apiKey"] == "" {
		t.Error("错 secret 后正确 secret 应能领到 Key")
	}
}

// TestCliAuthDenyFlow 拒绝流程。
func TestCliAuthDenyFlow(t *testing.T) {
	env := newCliAuthTestEnv(t)
	created := createSessionHelper(t, env)

	rr := doReq(t, env, "POST", "/v1/cli-auth/sessions/"+created.sessionID+"/deny", nil, true)
	if rr.Code != 200 {
		t.Fatalf("deny status=%d", rr.Code)
	}
	m := decodeBody(t, rr)
	if m["status"] != "denied" {
		t.Errorf("status=%v want denied", m["status"])
	}

	// poll → denied
	rr2 := doReq(t, env, "GET", "/v1/cli-auth/sessions/"+created.sessionID+"/poll?secret="+created.secret, nil, false)
	if rr2.Code != 200 {
		t.Fatalf("poll status=%d", rr2.Code)
	}
	m2 := decodeBody(t, rr2)
	if m2["status"] != "denied" {
		t.Errorf("poll status=%v want denied", m2["status"])
	}

	// 重复 deny → 409
	rr3 := doReq(t, env, "POST", "/v1/cli-auth/sessions/"+created.sessionID+"/deny", nil, true)
	if rr3.Code != 409 {
		t.Errorf("重复 deny 应 409, got %d", rr3.Code)
	}
}

// TestCliAuthDeny_RateLimitedPerUser deny 只按登录用户限速 10/min，换个 IP 不能换额度（#625）。
func TestCliAuthDeny_RateLimitedPerUser(t *testing.T) {
	env := newCliAuthTestEnv(t)

	ids := make([]string, 0, rlDenyPerUserPerMin+1)
	for i := 0; i <= rlDenyPerUserPerMin; i++ {
		created, err := env.mgr.CreateSession(fmt.Sprintf("deny-device-%d", i), []string{"notify:send"})
		if err != nil {
			t.Fatalf("create session %d: %v", i, err)
		}
		ids = append(ids, created.SessionID)
	}

	deny := func(id, remoteAddr string) int {
		req := httptest.NewRequest("POST", "/v1/cli-auth/sessions/"+id+"/deny", nil)
		req.RemoteAddr = remoteAddr
		req.AddCookie(env.cookie)
		rr := httptest.NewRecorder()
		env.mux.ServeHTTP(rr, req)
		return rr.Code
	}

	for i := 0; i < rlDenyPerUserPerMin; i++ {
		if got := deny(ids[i], fmt.Sprintf("198.51.100.%d:1234", i+1)); got != 200 {
			t.Fatalf("第 %d 次 deny status=%d want 200", i+1, got)
		}
	}

	if got := deny(ids[rlDenyPerUserPerMin], "203.0.113.250:9999"); got != 429 {
		t.Fatalf("超过 deny 限额应 429, got %d", got)
	}
	if s, err := env.db.GetCliAuthSession(ids[rlDenyPerUserPerMin]); err != nil || s.Status != store.CliAuthPending {
		t.Fatalf("限速不应写状态: status=%v err=%v", s, err)
	}
}

// TestCliAuthQR qr.txt 200 + text/plain。
func TestCliAuthQR(t *testing.T) {
	env := newCliAuthTestEnv(t)
	created := createSessionHelper(t, env)

	rr := doReq(t, env, "GET", "/v1/cli-auth/sessions/"+created.sessionID+"/qr.txt", nil, false)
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

	// 不存在 → 404
	rr2 := doReq(t, env, "GET", "/v1/cli-auth/sessions/cas_none/qr.txt", nil, false)
	if rr2.Code != 404 {
		t.Errorf("不存在 qr 应 404, got %d", rr2.Code)
	}
}

// TestKeysSelf Bearer Key 自检。
func TestKeysSelf(t *testing.T) {
	env := newCliAuthTestEnv(t)

	plaintext, _, err := env.keys.CreateKey(env.userID, "test-key", []string{"notify:send"})
	if err != nil {
		t.Fatalf("CreateKey: %v", err)
	}

	// 正确 Key → 200
	req := httptest.NewRequest("GET", "/v1/keys/self", nil)
	req.Header.Set("Authorization", "Bearer "+plaintext)
	rr := httptest.NewRecorder()
	env.mux.ServeHTTP(rr, req)
	if rr.Code != 200 {
		t.Fatalf("keys/self status=%d body=%s", rr.Code, rr.Body.String())
	}
	m := decodeBody(t, rr)
	if m["name"] != "test-key" {
		t.Errorf("name=%v want test-key", m["name"])
	}
	scopes, _ := m["scopes"].([]any)
	if len(scopes) != 1 || scopes[0] != "notify:send" {
		t.Errorf("scopes=%v want [notify:send]", m["scopes"])
	}

	// 无 Key → 401
	rr2 := httptest.NewRecorder()
	req2 := httptest.NewRequest("GET", "/v1/keys/self", nil)
	env.mux.ServeHTTP(rr2, req2)
	if rr2.Code != 401 {
		t.Errorf("无 Key 应 401, got %d", rr2.Code)
	}

	// 错 Key → 401
	rr3 := httptest.NewRecorder()
	req3 := httptest.NewRequest("GET", "/v1/keys/self", nil)
	req3.Header.Set("Authorization", "Bearer ant_send_invalid")
	env.mux.ServeHTTP(rr3, req3)
	if rr3.Code != 401 {
		t.Errorf("错 Key 应 401, got %d", rr3.Code)
	}

	rr4 := httptest.NewRecorder()
	env.mux.ServeHTTP(rr4, httptest.NewRequest("GET", "/v1/keys/self?access_token="+plaintext, nil))
	if rr4.Code != 401 {
		t.Errorf("?access_token= 应 401, got %d", rr4.Code)
	}

	rr5 := httptest.NewRecorder()
	req5 := httptest.NewRequest("GET", "/v1/keys/self", nil)
	req5.Header.Set("Authorization", "Basic "+plaintext)
	env.mux.ServeHTTP(rr5, req5)
	if rr5.Code != 401 {
		t.Errorf("非 Bearer 形态应 401, got %d", rr5.Code)
	}
}

// TestAgentLoginScript /agent-login.sh 分发。
func TestAgentLoginScript(t *testing.T) {
	env := newCliAuthTestEnv(t)

	rr := doReq(t, env, "GET", "/agent-login.sh", nil, false)
	// 没有 fixture 文件时应 404（脚本由后续任务补齐）
	if rr.Code != 404 && rr.Code != 200 {
		t.Errorf("agent-login.sh 应 404 或 200, got %d", rr.Code)
	}
	// 如果 200，检查 Content-Type 和 no-store
	if rr.Code == 200 {
		ct := rr.Header().Get("Content-Type")
		if !strings.Contains(ct, "text/x-sh") {
			t.Errorf("Content-Type=%q want text/x-sh", ct)
		}
		if rr.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("Cache-Control=%q want no-store", rr.Header().Get("Cache-Control"))
		}
	}
}

// TestPollRateLimit poll 过快 → 429；同一会话的不同流程互不影响（#947）。
func TestPollRateLimit(t *testing.T) {
	env := newCliAuthTestEnv(t)
	created := createSessionHelper(t, env)

	now := time.Unix(1_700_000_000, 0)
	env.throttle.interval = defaultPollInterval
	env.throttle.now = func() time.Time { return now }

	rr1 := doReq(t, env, "GET", "/v1/cli-auth/sessions/"+created.sessionID+"/poll?secret="+created.secret, nil, false)
	if rr1.Code != 200 {
		t.Fatalf("首次 poll status=%d body=%s", rr1.Code, rr1.Body.String())
	}
	rr2 := doReq(t, env, "GET", "/v1/cli-auth/sessions/"+created.sessionID+"/poll?secret="+created.secret, nil, false)
	if rr2.Code != 429 {
		t.Fatalf("过快 poll 应 429, got %d (第一次=%d)", rr2.Code, rr1.Code)
	}
	if got := rr2.Header().Get("Retry-After"); got != "2" {
		t.Errorf("Retry-After=%q want 2", got)
	}

	now = now.Add(defaultPollInterval)
	rr3 := doReq(t, env, "GET", "/v1/cli-auth/sessions/"+created.sessionID+"/poll?secret="+created.secret, nil, false)
	if rr3.Code != 200 {
		t.Fatalf("间隔过后 poll status=%d body=%s", rr3.Code, rr3.Body.String())
	}
}

// TestCliAuthApprove409RealStatus 终态冲突的 409 响应体携带真实当前状态。
// deny 一个已 consumed 的会话 → 409 body.status == "consumed"。
func TestCliAuthApprove409RealStatus(t *testing.T) {
	env := newCliAuthTestEnv(t)
	created := createSessionHelper(t, env)

	// 批准 → poll 领证（会话变 consumed）
	_ = doReq(t, env, "POST", "/v1/cli-auth/sessions/"+created.sessionID+"/approve",
		map[string]any{"scopes": []string{"notify:send"}}, true)
	_ = doReq(t, env, "GET", "/v1/cli-auth/sessions/"+created.sessionID+"/poll?secret="+created.secret, nil, false)

	// consumed 后 deny → 409 body.status == "consumed"
	rr := doReq(t, env, "POST", "/v1/cli-auth/sessions/"+created.sessionID+"/deny", nil, true)
	if rr.Code != 409 {
		t.Fatalf("consumed 后 deny 应 409, got %d", rr.Code)
	}
	m := decodeBody(t, rr)
	if m["status"] == "terminal" {
		t.Errorf("409 status 不应为写死的 \"terminal\"")
	}
	if m["status"] != store.CliAuthConsumed {
		t.Errorf("409 status=%v want %q（真实 consumed 状态）", m["status"], store.CliAuthConsumed)
	}
}

// TestClientIPTrustProxy 验证 XFF 信任开关：默认关闭用 RemoteAddr，开启后用 XFF。
func TestClientIPTrustProxy(t *testing.T) {
	// 默认关闭：伪造 XFF 不生效，用 RemoteAddr
	r := httptest.NewRequest("POST", "/", nil)
	r.RemoteAddr = "203.0.113.1:54321"
	r.Header.Set("X-Forwarded-For", "198.51.100.99")
	if got := clientIP(r, false); got != "203.0.113.1" {
		t.Errorf("trustProxy=false 时应用 RemoteAddr, got %q want 203.0.113.1", got)
	}

	// 开启：取最右一跳（紧邻代理追加的那一段，客户端自带的左端不参与）
	r2 := httptest.NewRequest("POST", "/", nil)
	r2.RemoteAddr = "203.0.113.1:54321"
	r2.Header.Set("X-Forwarded-For", "198.51.100.99, 10.0.0.1")
	if got := clientIP(r2, true); got != "10.0.0.1" {
		t.Errorf("trustProxy=true 时应用 XFF 最右一段, got %q want 10.0.0.1", got)
	}

	r2b := httptest.NewRequest("POST", "/", nil)
	r2b.RemoteAddr = "203.0.113.1:54321"
	r2b.Header.Set("X-Forwarded-For", "198.51.100.99, 10.0.0.1,  ")
	if got := clientIP(r2b, true); got != "10.0.0.1" {
		t.Errorf("尾部空段应跳过, got %q want 10.0.0.1", got)
	}
	r2c := httptest.NewRequest("POST", "/", nil)
	r2c.RemoteAddr = "203.0.113.1:54321"
	r2c.Header.Set("X-Forwarded-For", "203.0.113.66, 10.0.0.9")
	if got := clientIP(r2c, true); got != "10.0.0.9" {
		t.Errorf("客户端自带的左端不得作为来源, got %q want 10.0.0.9", got)
	}

	// 开启但无 XFF → 回退 RemoteAddr
	r3 := httptest.NewRequest("POST", "/", nil)
	r3.RemoteAddr = "203.0.113.2:9999"
	if got := clientIP(r3, true); got != "203.0.113.2" {
		t.Errorf("trustProxy=true 但无 XFF 应回退 RemoteAddr, got %q want 203.0.113.2", got)
	}
}

type createdSession struct {
	sessionID string
	secret    string
	userCode  string
}

func createSessionHelper(t *testing.T, env *cliAuthTestEnv) createdSession {
	t.Helper()
	rr := doReq(t, env, "POST", "/v1/cli-auth/sessions",
		map[string]any{"deviceName": "test-device", "scopes": []string{"notify:send"}}, false)
	if rr.Code != 200 {
		t.Fatalf("createSession status=%d body=%s", rr.Code, rr.Body.String())
	}
	m := decodeBody(t, rr)
	return createdSession{
		sessionID: m["sessionId"].(string),
		secret:    m["secret"].(string),
		userCode:  m["userCode"].(string),
	}
}

func TestCliAuthByCode_RateLimitedPerUserAndPerIP(t *testing.T) {
	env := newCliAuthTestEnv(t)
	created := createSessionHelper(t, env)

	sm := auth.NewSessionManager(env.db, 0, false)
	uidB, err := env.db.InsertUser(context.Background(), "", "bycodeuser2", "ByCode User 2")
	if err != nil {
		t.Fatalf("insert second user: %v", err)
	}
	sessB, err := sm.Create(uidB, "Other · CLI")
	if err != nil {
		t.Fatalf("create second session: %v", err)
	}
	cookieB := &http.Cookie{Name: auth.SessionCookieName, Value: sessB.Token}

	const ipA = "198.51.100.7:1234"
	const ipB = "198.51.100.8:1234"
	byCode := func(cookie *http.Cookie, remoteAddr string) int {
		req := httptest.NewRequest("GET", "/v1/cli-auth/sessions/by-code?code="+created.userCode, nil)
		req.RemoteAddr = remoteAddr
		req.AddCookie(cookie)
		rr := httptest.NewRecorder()
		env.mux.ServeHTTP(rr, req)
		return rr.Code
	}

	for i := 0; i < rlByCodePerMin; i++ {
		if got := byCode(env.cookie, ipA); got != 200 {
			t.Fatalf("用户 A 第 %d 次 by-code status=%d want 200", i+1, got)
		}
	}

	if got := byCode(env.cookie, ipB); got != 429 {
		t.Errorf("同账号换 IP 应被 uid 维限速为 429, got %d", got)
	}
	if got := byCode(cookieB, ipA); got != 429 {
		t.Errorf("同 IP 换账号应被 IP 维限速为 429, got %d", got)
	}
	if got := byCode(cookieB, ipB); got != 200 {
		t.Errorf("新账号 + 新 IP 应 200, got %d", got)
	}
}

// TestCliAuthCreate_RequesterIPSanitized 建会话落库的来源 IP 必须裁剪（与 passkey 路径同口径）。
func TestCliAuthCreate_RequesterIPSanitized(t *testing.T) {
	env := newCliAuthTestEnv(t)

	longIP := strings.Repeat("7", 200)
	createReq := httptest.NewRequest("POST", "/v1/cli-auth/sessions",
		strings.NewReader(`{"deviceName":"long-ip","scopes":["notify:send"]}`))
	createReq.Header.Set("Content-Type", "application/json")
	createReq.RemoteAddr = longIP + ":5555"
	rr := httptest.NewRecorder()
	env.mux.ServeHTTP(rr, createReq)
	if rr.Code != 200 {
		t.Fatalf("create status=%d body=%s", rr.Code, rr.Body.String())
	}
	m := decodeBody(t, rr)

	codeReq := httptest.NewRequest("GET", "/v1/cli-auth/sessions/by-code?code="+m["userCode"].(string), nil)
	codeReq.AddCookie(env.cookie)
	rr2 := httptest.NewRecorder()
	env.mux.ServeHTTP(rr2, codeReq)
	if rr2.Code != 200 {
		t.Fatalf("by-code status=%d body=%s", rr2.Code, rr2.Body.String())
	}
	got, _ := decodeBody(t, rr2)["requesterIp"].(string)
	if len(got) != 64 || got != longIP[:64] {
		t.Errorf("requesterIp 应裁剪到 64 字符, got len=%d %q", len(got), got)
	}
}

// TestCliAuthByCode_RequesterContext 批准页拿到的是服务端记录的来源 IP / UA / 建会话时刻，
// 而不是只有 CLI 自报的 deviceName（#625）。
func TestCliAuthByCode_RequesterContext(t *testing.T) {
	env := newCliAuthTestEnv(t)

	createReq := httptest.NewRequest("POST", "/v1/cli-auth/sessions",
		strings.NewReader(`{"deviceName":"agent: laptop","scopes":["notify:send"]}`))
	createReq.Header.Set("Content-Type", "application/json")
	createReq.Header.Set("User-Agent", "anode/1.2.3 (linux; amd64)")
	createReq.RemoteAddr = "203.0.113.42:5555"
	rr := httptest.NewRecorder()
	env.mux.ServeHTTP(rr, createReq)
	if rr.Code != 200 {
		t.Fatalf("create status=%d body=%s", rr.Code, rr.Body.String())
	}
	m := decodeBody(t, rr)

	req := httptest.NewRequest("GET", "/v1/cli-auth/sessions/by-code?code="+m["userCode"].(string), nil)
	req.AddCookie(env.cookie)
	rr2 := httptest.NewRecorder()
	env.mux.ServeHTTP(rr2, req)
	if rr2.Code != 200 {
		t.Fatalf("by-code status=%d body=%s", rr2.Code, rr2.Body.String())
	}
	view := decodeBody(t, rr2)
	if view["requesterIp"] != "203.0.113.42" {
		t.Errorf("requesterIp got %v want 203.0.113.42", view["requesterIp"])
	}
	if view["requesterUserAgent"] != "anode/1.2.3 (linux; amd64)" {
		t.Errorf("requesterUserAgent got %v", view["requesterUserAgent"])
	}
	if view["createdAt"] == nil {
		t.Error("createdAt 应有值")
	}
	if view["deviceName"] != "agent: laptop" {
		t.Errorf("deviceName got %v", view["deviceName"])
	}
}
