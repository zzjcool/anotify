package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/store"
)

// 匿名认证面的限流 + 反枚举守卫（#618）。
//
// 装配方式对齐 passkeys_test.go / recovery_test.go：真 store(:memory:) + 真 auth.Service，
// 手搭一个与生产 mux.go 同形的路由表（/v1/auth/ 兜底 + 显式密码路由），不启动真服务。
//
// 所有用例共用一个 httptest 的 RemoteAddr → 同一个 IP 桶，所以每个 env 都要重置
// Passkey 的四个限速器，否则前一个用例的请求会把后一个顶成 429。

type webauthnTestEnv struct {
	mux http.Handler
	db  *store.DB
	svc *auth.Service
}

// resetWebAuthnRateLimits 按常量重建 Passkey 四个匿名端点的限速器。
func resetWebAuthnRateLimits() {
	rlWebAuthnRegisterIP = newFixedWindow(rlWebAuthnRegisterPerMin, time.Minute)
	rlWebAuthnRegisterIPHour = newFixedWindow(rlWebAuthnRegisterPerIPPerHour, time.Hour)
	rlWebAuthnLoginIP = newFixedWindow(rlWebAuthnLoginPerMin, time.Minute)
	rlWebAuthnLoginUser = newFixedWindow(rlWebAuthnLoginUserPerMin, time.Minute)
}

func newWebAuthnTestEnv(t *testing.T) *webauthnTestEnv {
	t.Helper()
	resetWebAuthnRateLimits()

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

	authH := &authHandler{svc: svc, db: db}
	mux := http.NewServeMux()
	// 与生产 mux.go 一致：/v1/auth/ 兜底承载四个 Passkey 端点 + 恢复码登录。
	mux.Handle("/v1/auth/", noStore(http.HandlerFunc(authH.ServeHTTP)))

	return &webauthnTestEnv{mux: mux, db: db, svc: svc}
}

func webauthnReq(t *testing.T, env *webauthnTestEnv, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("User-Agent", "Anotify-Test/1.0")
	rr := httptest.NewRecorder()
	env.mux.ServeHTTP(rr, req)
	return rr
}

// TestWebAuthnAnonEndpoints_AreRateLimited 四个匿名 Passkey 端点各自第 (额度+1) 次回 429。
//
// 遍历 anonAuthRouteLimits（限流声明表）：新增匿名子路由时先在表里登记，
// 这条用例才会覆盖到它。
func TestWebAuthnAnonEndpoints_AreRateLimited(t *testing.T) {
	const probeUser = "rl_probe_user"
	for _, rt := range anonAuthRouteLimits {
		t.Run(rt.Route, func(t *testing.T) {
			env := newWebAuthnTestEnv(t)
			if rt.PerMinIP <= 0 {
				t.Fatalf("声明里 PerMinIP = %d，匿名路由必须至少有一档 IP 限流", rt.PerMinIP)
			}
			// options 两跳的 username 在 body 里；finish 两跳在 query 里（契约如此）。
			path := "/v1/auth/" + rt.Route
			var body any
			if strings.HasSuffix(rt.Route, "/options") {
				body = map[string]any{"username": probeUser}
			} else {
				path += "?username=" + probeUser
				body = map[string]any{}
			}
			for i := 1; i <= rt.PerMinIP; i++ {
				rr := webauthnReq(t, env, rt.Method, path, body)
				if rr.Code == http.StatusTooManyRequests {
					t.Fatalf("第 %d 次就 429 了（额度 %d/min）", i, rt.PerMinIP)
				}
			}
			rr := webauthnReq(t, env, rt.Method, path, body)
			if rr.Code != http.StatusTooManyRequests {
				t.Fatalf("第 %d 次 status = %d，want 429（匿名端点必须有限流）",
					rt.PerMinIP+1, rr.Code)
			}
			if rr.Header().Get("Retry-After") == "" {
				t.Errorf("429 必须带 Retry-After（调用方能知道等多久）")
			}
		})
	}
}

// TestLoginOptions_SameResponseForUnknownAndNoCredential 匿名 login/options 不能区分
// 「查无用户」与「有用户但没有 Passkey」——状态码与 body 必须完全相同（#618）。
func TestLoginOptions_SameResponseForUnknownAndNoCredential(t *testing.T) {
	env := newWebAuthnTestEnv(t)
	// 只有密码、没有 Passkey 的用户。
	u := &store.User{ID: store.NewUserID(), Username: "pwonly", CreatedAt: store.Now()}
	if err := env.db.CreateUser(u); err != nil {
		t.Fatalf("create user: %v", err)
	}

	unknown := webauthnReq(t, env, "POST", "/v1/auth/login/options",
		map[string]any{"username": "ghost_user"})
	noCred := webauthnReq(t, env, "POST", "/v1/auth/login/options",
		map[string]any{"username": "pwonly"})

	if unknown.Code != noCred.Code {
		t.Fatalf("状态码不同会枚举用户名: 查无用户 = %d, 无凭证 = %d", unknown.Code, noCred.Code)
	}
	if unknown.Body.String() != noCred.Body.String() {
		t.Fatalf("响应体不同会枚举用户名:\n 查无用户 = %s\n 无凭证   = %s",
			unknown.Body.String(), noCred.Body.String())
	}
	// 也不能回库的原始错误（老实现：begin login: Found no credentials for user）。
	if strings.Contains(noCred.Body.String(), "Found no credentials") {
		t.Errorf("响应体泄露了库的原始错误: %s", noCred.Body.String())
	}
}

// TestPasswordLogin_SameMessageForNoPasswordAccount 密码登录不能把「存在但未设密码」
// 与「用户不存在 / 密码错」区分开（#618）——那句提示只有用户名正确才看得到，等于枚举信号。
func TestPasswordLogin_SameMessageForNoPasswordAccount(t *testing.T) {
	env := newPasswordTestEnv(t) // 该 env 里的 pwuser 没有设置密码

	unknown := pwReq(t, env, "POST", passwordLoginPath, map[string]any{
		"username": "ghost_user", "password": "whatever123",
	}, false)
	noPassword := pwReq(t, env, "POST", passwordLoginPath, map[string]any{
		"username": "pwuser", "password": "whatever123",
	}, false)

	if unknown.Code != http.StatusUnauthorized || noPassword.Code != http.StatusUnauthorized {
		t.Fatalf("两个用例都该 401: 查无用户 = %d, 未设密码 = %d", unknown.Code, noPassword.Code)
	}
	if unknown.Body.String() != noPassword.Body.String() {
		t.Fatalf("文案不同会枚举用户名:\n 查无用户 = %s\n 未设密码 = %s",
			unknown.Body.String(), noPassword.Body.String())
	}
}

// TestAnonAuthRoutes_AllDeclared authHandler.ServeHTTP 的每个匿名 case 都必须登记在
// 限流声明表（anonAuthRouteLimits）里，否则这条用例红（#618 的「路由级机检」）。
//
// 为什么扫源码而不是遍历 mux：Go 1.22 的 ServeMux 不暴露已注册 pattern，
// 匿名面只能按 handler 里的 case 标签枚举。豁免项必须写明理由（会话中间件 / 已有限流），
// 新增匿名 case 时要么登记限流，要么补一条豁免理由 —— 两种都会被 review 看到。
func TestAnonAuthRoutes_AllDeclared(t *testing.T) {
	src, err := os.ReadFile("auth_handlers.go")
	if err != nil {
		t.Fatalf("read auth_handlers.go: %v", err)
	}
	declared := make(map[string]bool, len(anonAuthRouteLimits))
	for _, rt := range anonAuthRouteLimits {
		declared[rt.Route] = true
	}
	// 非限流豁免：值写理由，空串表示「不需要」。
	exempt := map[string]string{
		// 需要登录会话（路由在 mux.go 里包了 sessMW）：
		"logout":   "路由级 sessMW（mux.go 兜底 + 显式会话校验）",
		"sessions": "路由级 sessMW",
		"me":       "路由级 sessMW",
		"password": "路由级 sessMW（mux.go 显式路由）",
		// 已有限流（不是 Passkey 的四个端点）：
		"recovery/login": "rlRecoveryLoginIP + rlRecoveryLoginUser",
		"password/login": "rlPasswordLoginIP + rlPasswordLoginUser",
	}

	re := regexp.MustCompile(`(?m)^\tcase "([^"]+)":`)
	seen := 0
	for _, m := range re.FindAllStringSubmatch(string(src), -1) {
		sub := m[1]
		seen++
		if declared[sub] {
			continue
		}
		if _, ok := exempt[sub]; ok {
			continue
		}
		t.Errorf("匿名子路由 %q 没有登记限流：要么加进 anonAuthRouteLimits，要么在豁免表写明理由", sub)
	}
	if seen == 0 {
		t.Fatalf("没扫到任何 case 标签：正则与 auth_handlers.go 的写法漂移了，这条守卫等于失效")
	}
}

// TestWebAuthnRegister_HourlyBudget 注册多一档 IP 小时额度（#618：10/min 允许单机
// 一分钟连开 5 个号，小时额度才拦得住持续灌号）。
func TestWebAuthnRegister_HourlyBudget(t *testing.T) {
	env := newWebAuthnTestEnv(t)
	// 把分钟额度放宽，只测小时维。
	rlWebAuthnRegisterIP = newFixedWindow(1000, time.Minute)
	rlWebAuthnRegisterIPHour = newFixedWindow(3, time.Hour)

	for i := 1; i <= 3; i++ {
		if rr := webauthnReq(t, env, "POST", "/v1/auth/register/options",
			map[string]any{"username": "hourly_" + string(rune('a'+i))}); rr.Code == http.StatusTooManyRequests {
			t.Fatalf("第 %d 次就 429 了（小时额度 3）", i)
		}
	}
	rr := webauthnReq(t, env, "POST", "/v1/auth/register/options",
		map[string]any{"username": "hourly_z"})
	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("第 4 次 status = %d，want 429（小时额度 3）", rr.Code)
	}
}
