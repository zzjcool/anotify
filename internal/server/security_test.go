package server

// #615 的验收用例：安全响应头、点击劫持、跨站写、readJSON 的 Content-Type 闸、
// 以及「机器调用方不因 CSRF 层受影响」。
//
// 这些用例的共同纪律：**断言真实装配**（wrapHandler / NewApp / 真实 handler），
// 不是手搓一个只回头的 stub。去掉中间件时它们必须红。

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/store"
)

// securityHeaderNames 是每条响应都必须带的 5 个头（HSTS 只在 https 部署多一个）。
var securityHeaderNames = []string{
	"X-Content-Type-Options",
	"Referrer-Policy",
	"X-Frame-Options",
	"Content-Security-Policy",
	"Permissions-Policy",
}

// assertSecurityHeaders 断言 5 个必带头 + 关键取值。label 只用于失败信息定位。
func assertSecurityHeaders(t *testing.T, label string, rr *httptest.ResponseRecorder) {
	t.Helper()
	for _, name := range securityHeaderNames {
		if got := rr.Header().Get(name); got == "" {
			t.Errorf("%s：响应缺少 %s（status=%d）", label, name, rr.Code)
		}
	}
	if got := rr.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("%s：X-Content-Type-Options = %q, want nosniff", label, got)
	}
	if got := rr.Header().Get("Referrer-Policy"); got != securityReferrerPolicy {
		t.Errorf("%s：Referrer-Policy = %q, want %q", label, got, securityReferrerPolicy)
	}
	if got := rr.Header().Get("X-Frame-Options"); got != "DENY" {
		t.Errorf("%s：X-Frame-Options = %q, want DENY", label, got)
	}
	if got := rr.Header().Get("Content-Security-Policy"); !strings.Contains(got, "frame-ancestors 'none'") {
		t.Errorf("%s：CSP 缺 frame-ancestors 'none'：%q", label, got)
	}
	if got := rr.Header().Get("Permissions-Policy"); !strings.Contains(got, "camera=()") {
		t.Errorf("%s：Permissions-Policy 缺 camera=()：%q", label, got)
	}
}

// TestSecurityHeaders_OnEveryResponse 是 #615 的主验收：静态页、/v1/auth/me、404、429
// 四条不同来源的响应都带上同一组头。
//
// 覆盖的「来源」刻意分散：静态走 staticHandler、API 走 NewApp 的 mux、404 走静态兜底、
// 429 走限流器 —— 任何一层自己 WriteHeader 而绕过外层中间件都会在这里红。
func TestSecurityHeaders_OnEveryResponse(t *testing.T) {
	// 429：把 hooks 的 IP 维额度压到 1。限流先于 token 查表（ratelimit.go 的顺序），
	// 所以第二次投递一个不存在的 token 也会进 429 分支，不需要造真源。
	t.Setenv("ANOTIFY_HOOK_RATE_PER_IP_PER_MIN", "1")
	app := newProductionAppForTest(t)

	// ① 静态页 + ③ 静态兜底 404：用与生产同一个 wrapHandler 包住真实的
	// staticFileServer（默认构建不内嵌 dist，NewApp 的静态兜底会回 503，所以 404
	// 只能在 staticFileServer 这一层取 —— 它就是 mux 的 catch-all）。
	_, staticH := unitStaticNew(t, map[string]string{
		"login.html": "<!doctype html><title>login</title><form></form>",
	})
	staticChain := wrapHandler(staticH, false, false, nil)
	for _, tc := range []struct {
		label string
		path  string
		want  int
	}{
		{"静态页 /login.html", "/login.html", http.StatusOK},
		{"不存在的页面（静态兜底）", "/definitely-not-a-page-615", http.StatusNotFound},
	} {
		rr := httptest.NewRecorder()
		staticChain.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if rr.Code != tc.want {
			t.Fatalf("%s：status = %d want %d", tc.label, rr.Code, tc.want)
		}
		assertSecurityHeaders(t, tc.label, rr)
	}

	// ② /v1/auth/me（未登录 → 401）：走真实 NewApp 装配。
	{
		rr := httptest.NewRecorder()
		app.Handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/v1/auth/me", nil))
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("未登录 /v1/auth/me：status = %d want 401（body=%s）", rr.Code, rr.Body.String())
		}
		assertSecurityHeaders(t, "未登录 /v1/auth/me", rr)
		if hsts := rr.Header().Get("Strict-Transport-Security"); hsts != "" {
			t.Errorf("明文部署（RP_ORIGIN=http://）不该带 HSTS，得到 %q", hsts)
		}
	}

	// ④ 429：第一次 404（token 不存在），第二次被 IP 维限流。
	hookReq := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/hooks/tok-615", strings.NewReader(`{"type":"ping"}`))
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		app.Handler.ServeHTTP(rr, req)
		return rr
	}
	if rr := hookReq(); rr.Code == http.StatusTooManyRequests {
		t.Fatalf("第一次投递就被限流（额度没生效？）：%d", rr.Code)
	}
	rr429 := hookReq()
	if rr429.Code != http.StatusTooManyRequests {
		t.Fatalf("第二次投递 status = %d want 429（body=%s）", rr429.Code, rr429.Body.String())
	}
	assertSecurityHeaders(t, "限流 429", rr429)
}

// TestFramingIsRefused 钉住点击劫持面：CSP 的 frame-ancestors 与 X-Frame-Options 必须
// 同时存在（老浏览器只认后者）。cli-auth.html 是「一键批准 CLI 拿 API key」的页面，
// 被透明 iframe 覆盖后一次点击就把凭据交出去。
func TestFramingIsRefused(t *testing.T) {
	_, staticH := unitStaticNew(t, map[string]string{
		"cli-auth.html": "<!doctype html><title>cli-auth</title><button>approve</button>",
	})
	chain := wrapHandler(staticH, false, false, nil)
	rr := httptest.NewRecorder()
	chain.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/cli-auth.html", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /cli-auth.html = %d want 200", rr.Code)
	}
	if got := rr.Header().Get("Content-Security-Policy"); !strings.Contains(got, "frame-ancestors 'none'") {
		t.Fatalf("CSP = %q, 必须含 frame-ancestors 'none'（否则 cli-auth 可被嵌入）", got)
	}
	if got := rr.Header().Get("X-Frame-Options"); got != "DENY" {
		t.Fatalf("X-Frame-Options = %q want DENY（老浏览器只认这个头）", got)
	}
}

// TestSecurityHeaders_HTTPSAddsHSTS 验 HSTS 只在 https 部署出现。
//
// 明文部署加 HSTS 会把站点打死（浏览器此后强制 https），所以两条都必须测：
// 只有「加了」的用例会漏掉这个方向。
func TestSecurityHeaders_HTTPSAddsHSTS(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })

	httpsRR := httptest.NewRecorder()
	securityHeaders(ok, true).ServeHTTP(httpsRR, httptest.NewRequest(http.MethodGet, "/", nil))
	if got := httpsRR.Header().Get("Strict-Transport-Security"); got != securityHSTS {
		t.Fatalf("https 部署 HSTS = %q want %q", got, securityHSTS)
	}

	plainRR := httptest.NewRecorder()
	securityHeaders(ok, false).ServeHTTP(plainRR, httptest.NewRequest(http.MethodGet, "/", nil))
	if got := plainRR.Header().Get("Strict-Transport-Security"); got != "" {
		t.Fatalf("明文部署不该带 HSTS，得到 %q", got)
	}

	// SecureCookie 与 HSTS 共用 secureOrigin：两处若各写一份前缀比较，迟早半截。
	for _, tc := range []struct {
		origin string
		want   bool
	}{
		{"https://anotify.example.com", true},
		{"HTTPS://anotify.example.com", true},
		{"http://localhost:8080", false},
		{"", false},
	} {
		if got := secureOrigin(tc.origin); got != tc.want {
			t.Errorf("secureOrigin(%q) = %v want %v", tc.origin, got, tc.want)
		}
	}
}

// TestSecurityHeaders_OnArtifactDownload 验 octet-stream 下载路径也带头。
//
// 下载走 http.ServeContent（自己写头），是本仓唯一「handler 深度参与响应头」的路径；
// 安全头必须由更外层的中间件补上，而不是指望 handler。
func TestSecurityHeaders_OnArtifactDownload(t *testing.T) {
	env := newArtifactEnv(t)
	content := []byte("# report\n\n\x00\x01 binary tail \xff\n")
	art := seedReported(t, env, "reports/report.md", content)

	chain := wrapHandler(downloadMux(env), false, false, nil)
	req := httptest.NewRequest(http.MethodGet, env.downloadURL(env.ns.Slug, env.task.ID, art.SHA256), nil)
	req.AddCookie(env.cookie)
	rr := httptest.NewRecorder()
	chain.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("产物下载 status = %d want 200（body=%s）", rr.Code, rr.Body.String())
	}
	if ct := rr.Header().Get("Content-Type"); ct != "application/octet-stream" {
		t.Fatalf("Content-Type = %q want application/octet-stream（下载端点本身的行为不能被子用例改动）", ct)
	}
	assertSecurityHeaders(t, "产物下载", rr)
}

// TestCrossSiteWrite_Rejected 是 CSRF 层的主验收：
//
//   - Sec-Fetch-Site 优先：cross-site / same-site（同站兄弟子域）都拒；
//   - 库里**不能**留下任何副作用（403 必须是「没进门」，不是「进门后报错」）；
//   - 没有浏览器头的请求（CLI / curl / CI）照常通过 —— 否则所有脚本客户端当场全灭。
func TestCrossSiteWrite_Rejected(t *testing.T) {
	app := newProductionAppForTest(t)
	user := &store.User{
		ID:          store.NewUserID(),
		Username:    "csrf-user",
		DisplayName: "CSRF User",
		Role:        store.RoleAdmin,
		CreatedAt:   store.Now(),
	}
	if _, err := app.DB.RegisterUser(t.Context(), user); err != nil {
		t.Fatalf("register user: %v", err)
	}
	sess, err := app.AuthSvc.Sessions().Create(user.ID, "csrf test")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	cookie := &http.Cookie{Name: auth.SessionCookieName, Value: sess.Token}

	post := func(headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/keys", strings.NewReader(`{"name":"csrf","scopes":["notify:send"]}`))
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		req.AddCookie(cookie)
		rr := httptest.NewRecorder()
		app.Handler.ServeHTTP(rr, req)
		return rr
	}
	keyCount := func() int {
		keys, err := app.DB.ListAPIKeysByUser(user.ID)
		if err != nil {
			t.Fatalf("list keys: %v", err)
		}
		return len(keys)
	}

	// ① 跨站：浏览器给的两条判据都在，Sec-Fetch-Site 优先命中。
	rr := post(map[string]string{
		"Sec-Fetch-Site": "cross-site",
		"Origin":         "https://other.example",
	})
	if rr.Code != http.StatusForbidden {
		t.Fatalf("跨站 POST /v1/keys = %d want 403（body=%s）", rr.Code, rr.Body.String())
	}
	// ② 同站兄弟子域：SameSite=Lax 在这里帮不上忙（站按注册域算），必须由这一层拒。
	rr = post(map[string]string{
		"Sec-Fetch-Site": "same-site",
		"Origin":         "https://evil.example",
	})
	if rr.Code != http.StatusForbidden {
		t.Fatalf("同站子域 POST /v1/keys = %d want 403（body=%s）", rr.Code, rr.Body.String())
	}
	if got := keyCount(); got != 0 {
		t.Fatalf("被拒的跨站请求不得留下 key：库里已有 %d 把", got)
	}

	// ③ 没有浏览器头 = 非浏览器调用方（curl / CI / 脚本）：放行。
	if rr := post(nil); rr.Code != http.StatusOK {
		t.Fatalf("无浏览器头的 POST /v1/keys = %d want 200（API 客户端不该被 CSRF 层拦，body=%s）",
			rr.Code, rr.Body.String())
	}
	if got := keyCount(); got != 1 {
		t.Fatalf("放行的请求应建出 1 把 key，实际 %d 把", got)
	}
}

// TestReadJSON_RejectsNonJSONContentType 是第 3 步的验收：readJSON 只看 Content-Type。
//
// 用匿名端点 /v1/auth/login/options 做四类内容类型的对照，再补一个受会话保护的写端点
// 证明「415 之后没有任何副作用」。
func TestReadJSON_RejectsNonJSONContentType(t *testing.T) {
	app := newProductionAppForTest(t)

	loginOptions := func(body string, contentType string) int {
		var r *http.Request
		if body == "" {
			r = httptest.NewRequest(http.MethodPost, "/v1/auth/login/options", nil)
		} else {
			r = httptest.NewRequest(http.MethodPost, "/v1/auth/login/options", strings.NewReader(body))
		}
		if contentType != "" {
			r.Header.Set("Content-Type", contentType)
		}
		rr := httptest.NewRecorder()
		app.Handler.ServeHTTP(rr, r)
		return rr.Code
	}

	for _, tc := range []struct {
		why         string
		contentType string
		want        int
	}{
		{"text/plain（跨站表单 text/plain 的等价形状）", "text/plain", http.StatusUnsupportedMediaType},
		{"表单编码（enctype 默认值）", "application/x-www-form-urlencoded", http.StatusUnsupportedMediaType},
		{"没有 Content-Type", "", http.StatusUnsupportedMediaType},
		{"application/json", "application/json", http.StatusOK},
		{"application/json; charset=utf-8（浏览器/SDK 默认写法）", "application/json; charset=utf-8", http.StatusOK},
		{"APPLICATION/JSON（大小写不敏感）", "APPLICATION/JSON", http.StatusOK},
	} {
		if got := loginOptions(`{"username":""}`, tc.contentType); got != tc.want {
			t.Errorf("%s：status = %d want %d", tc.why, got, tc.want)
		}
	}

	// 空 body 的可选 body 端点不受影响：不要因为「没有 Content-Type」把它判成 415
	// （api/auth.yaml 的 login/options 与 DELETE password 都声明 body 可缺）。
	if got := loginOptions("", ""); got != http.StatusOK {
		t.Fatalf("空 body 的可选 body 端点 = %d want 200（Content-Type 闸不能误伤空 body）", got)
	}

	// 受会话保护的写端点：415 且不落库。
	user := &store.User{
		ID:          store.NewUserID(),
		Username:    "ct-user",
		DisplayName: "CT User",
		Role:        store.RoleAdmin,
		CreatedAt:   store.Now(),
	}
	if _, err := app.DB.RegisterUser(t.Context(), user); err != nil {
		t.Fatalf("register user: %v", err)
	}
	sess, err := app.AuthSvc.Sessions().Create(user.ID, "content type test")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/keys",
		strings.NewReader(`{"name":"form","scopes":["notify:send"]}`))
	req.Header.Set("Content-Type", "text/plain")
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sess.Token})
	rr := httptest.NewRecorder()
	app.Handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("POST /v1/keys (text/plain) = %d want 415（body=%s）", rr.Code, rr.Body.String())
	}
	if keys, err := app.DB.ListAPIKeysByUser(user.ID); err != nil {
		t.Fatalf("list keys: %v", err)
	} else if len(keys) != 0 {
		t.Fatalf("415 的请求不得建出 key：库里已有 %d 把", len(keys))
	}
}

// TestHookAndEventsIngest_NotAffectedByCSRFLayer 钉住 CSRF 层的边界：
// 「没有浏览器头的机器调用方」必须原样通过。
//
// 两个入口都测：hooks（签名 + 匿名 token）与事件投递（Bearer key）。它们本来就不带
// Cookie，所以 CSRF 层对它们**不能**有任何影响 —— 反过来，一旦有人给这两个路径加
// SecureCookie 或改成会话鉴权，这个用例就是那道红灯。
func TestHookAndEventsIngest_NotAffectedByCSRFLayer(t *testing.T) {
	// ① hooks：真实 handler + 真实签名，包上 CSRF 层。
	hookEnv := newSourceResEnv(t)
	const (
		hookName   = "csrf-hook"
		hookToken  = "src_csrf_TOKEN"
		hookSecret = "csrf-hook-secret"
	)
	hookCreateSecretSource(t, hookEnv, hookName, hookToken, hookSecret)
	raw := []byte(`{"type":"deploy.succeeded","id":"evt-csrf","payload":{"environment":"prod"}}`)
	hookMux := crossOriginGuard(hookEnv.mux, false)
	hookPostWith := func(headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/hooks/"+hookToken, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(hookSigHeader, hookSign(hookSecret, raw))
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rr := httptest.NewRecorder()
		hookMux.ServeHTTP(rr, req)
		return rr
	}

	if rr := hookPostWith(nil); rr.Code != http.StatusOK {
		t.Fatalf("无浏览器头的 hooks 投递 = %d want 200（body=%s）", rr.Code, rr.Body.String())
	}
	before := hookSnapshot(t, hookEnv)
	rrCross := hookPostWith(map[string]string{
		"Sec-Fetch-Site": "cross-site",
		"Origin":         "https://other.example",
	})
	if rrCross.Code != http.StatusForbidden {
		t.Fatalf("跨站 hooks 投递 = %d want 403（body=%s）", rrCross.Code, rrCross.Body.String())
	}
	hookAssertNoRows(t, before, hookSnapshot(t, hookEnv), "跨站投递")

	// ② 事件投递（Bearer key，机器调用）：走真实 NewApp，判据是「不被 CSRF 层拦」。
	app := newProductionAppForTest(t)
	user := &store.User{
		ID:          store.NewUserID(),
		Username:    "ingest-user",
		DisplayName: "Ingest User",
		Role:        store.RoleAdmin,
		CreatedAt:   store.Now(),
	}
	ns, err := app.DB.RegisterUser(t.Context(), user)
	if err != nil {
		t.Fatalf("register user: %v", err)
	}
	key, _, err := app.AuthSvc.Keys().CreateKey(user.ID, "ci", []string{auth.ScopeNotifySend})
	if err != nil {
		t.Fatalf("create key: %v", err)
	}
	postEvent := func(headers map[string]string) int {
		body := `{"source":"no-such-source","type":"deploy.succeeded","payload":{}}`
		req := httptest.NewRequest(http.MethodPost, "/v1/namespaces/"+ns.Slug+"/events", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rr := httptest.NewRecorder()
		app.Handler.ServeHTTP(rr, req)
		return rr.Code
	}

	// 源不存在是**业务层**的 404；这里只要求「不是 CSRF 层的 403」。
	if code := postEvent(nil); code == http.StatusForbidden {
		t.Fatalf("无浏览器头的事件投递被 CSRF 层拦下了（403）：Bearer 客户端不该走 Cookie 判据")
	}
	if code := postEvent(map[string]string{
		"Sec-Fetch-Site": "cross-site",
		"Origin":         "https://other.example",
	}); code != http.StatusForbidden {
		t.Fatalf("跨站事件投递 = %d want 403（浏览器带 Cookie 发跨站写必须拒）", code)
	}
}
