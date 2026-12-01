package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/store"
)

// 匿名认证面的限流与反枚举用例（#618）：装配对齐 recovery_test.go（真 store(:memory:) + 真
// auth.Service + 与 mux.go 同形的手搭路由表）。所有用例共用一个 RemoteAddr，所以每个 env
// 都要重置四个限速器，否则前一个用例会把后一个顶成 429。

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
	// /v1/auth/register 走的是这档（不是 rlWebAuthnRegisterIP）：不重置的话前一条路由会把它打满。
}

func newWebAuthnTestEnv(t *testing.T) *webauthnTestEnv {
	t.Helper()
	resetWebAuthnRateLimits()
	// 用例会改某一维额度（PerDimension 逐维隔离）：收尾重置，否则 -shuffle 下漏给后面的用例。
	t.Cleanup(resetWebAuthnRateLimits)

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
	if body != nil {
		// readJSON 按 Content-Type 判 415（#615）；缺这个头时限流用例会拿到 415 而不是 429。
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("User-Agent", "Anotify-Test/1.0")
	rr := httptest.NewRecorder()
	env.mux.ServeHTTP(rr, req)
	return rr
}

// webauthnProbeReq 打一次匿名 Passkey 请求：options 的 username 在 body 里，finish 在 query 里。
func webauthnProbeReq(t *testing.T, env *webauthnTestEnv, route, username string) *httptest.ResponseRecorder {
	t.Helper()
	path := "/v1/auth/" + route
	var body any
	if strings.HasSuffix(route, "/options") {
		body = map[string]any{"username": username}
	} else {
		path += "?username=" + username
		body = map[string]any{}
	}
	return webauthnReq(t, env, http.MethodPost, path, body)
}

// TestWebAuthnAnonEndpoints_AreRateLimited 遍历限流声明表：每个匿名端点第 (额度+1) 次回 429。
// 每次换一个互不相同的 username，username 维桶永远是新的 —— 否则两维互相掩护，
// 删掉任一维这条用例还是绿的（#618 review 第 1 条的变异测试）。
func TestWebAuthnAnonEndpoints_AreRateLimited(t *testing.T) {
	for _, rt := range anonAuthRouteLimits {
		t.Run(rt.Route, func(t *testing.T) {
			env := newWebAuthnTestEnv(t)
			if rt.PerMinIP <= 0 {
				t.Fatalf("声明里 PerMinIP = %d，匿名路由必须至少有一档 IP 限流", rt.PerMinIP)
			}
			// 每条路由前重建限速器：四个匿名端点共享同一个「本机 IP」桶，
			// 前一条路由打满后，后一条第 1 次就 429（不是限流缺失，是桶没隔离）。
			resetWebAuthnRateLimits()
			for i := 1; i <= rt.PerMinIP; i++ {
				rr := webauthnProbeReq(t, env, rt.Route, fmt.Sprintf("rlprobe%d", i))
				if rr.Code == http.StatusTooManyRequests {
					t.Fatalf("第 %d 次就 429 了（额度 %d/min）", i, rt.PerMinIP)
				}
			}
			rr := webauthnProbeReq(t, env, rt.Route, fmt.Sprintf("rlprobe%d", rt.PerMinIP+1))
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

// TestLoginOptions_SameResponseForUnknownAndNoCredential 匿名 login/options 不能区分「查无用户」与「没有 Passkey」（#618）。
func TestLoginOptions_SameResponseForUnknownAndNoCredential(t *testing.T) {
	env := newWebAuthnTestEnv(t)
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
	if strings.Contains(noCred.Body.String(), "Found no credentials") {
		t.Errorf("响应体泄露了库的原始错误: %s", noCred.Body.String())
	}
}

// TestPasswordLogin_SameMessageForNoPasswordAccount 密码登录不区分「存在但未设密码」与「用户不存在 / 密码错」（#618）。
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

// anonAuthExempt 是 authHandler.ServeHTTP 里不登记在限流表的匿名 case 及其理由；理由必须是
// 可核对的装配事实（#618 review 第 5 条：一句假理由等于开一个看不见的口子）。
type anonAuthExempt struct {
	reason string
	// needsSession: true = mux.go 里显式包了 sessMW（匿名在中间件就 401），且由
	// TestAnonAuthRoutes_SessionGatedRefuseAnonymous 机检「摘掉 sessMW 打 handler 也必须 401」。
	needsSession bool
}

var anonAuthExemptRoutes = map[string]anonAuthExempt{
	"me":       {reason: "mux.go 显式路由 + sessMW（匿名 401）", needsSession: true},
	"sessions": {reason: "mux.go 显式路由 + sessMW（匿名 401）", needsSession: true},
	"password": {reason: "mux.go 显式路由 + sessMW（匿名 401）", needsSession: true},
	// logout 走匿名兜底（mux.go 里没有 sessMW）：幂等清 Cookie，不查用户、不算 argon2、不签发凭据。
	"logout": {reason: "匿名兜底（无 sessMW）：幂等清 Cookie，无枚举/算力放大面"},
	// 已有限流（不是 Passkey 的四个端点，限速器在 handler 里）：
	"recovery/login": {reason: "rlRecoveryLoginIP + rlRecoveryLoginUser"},
	"password/login": {reason: "rlPasswordLoginIP + rlPasswordLoginUser"},
}

// TestAnonAuthRoutes_AllDeclared 扫 auth_handlers.go 的 case 标签：每个匿名子路由要么登记在
// anonAuthRouteLimits，要么在豁免表写明理由（ServeMux 不暴露已注册 pattern，只能扫源码）。
func TestAnonAuthRoutes_AllDeclared(t *testing.T) {
	src, err := os.ReadFile("auth_handlers.go")
	if err != nil {
		t.Fatalf("read auth_handlers.go: %v", err)
	}
	declared := make(map[string]bool, len(anonAuthRouteLimits))
	for _, rt := range anonAuthRouteLimits {
		declared[rt.Route] = true
	}

	re := regexp.MustCompile(`(?m)^\tcase "([^"]+)":`)
	seen := 0
	for _, m := range re.FindAllStringSubmatch(string(src), -1) {
		sub := m[1]
		seen++
		if declared[sub] {
			continue
		}
		if ex, ok := anonAuthExemptRoutes[sub]; ok {
			if strings.TrimSpace(ex.reason) == "" {
				t.Errorf("匿名子路由 %q 的豁免理由是空串：豁免必须写明可核对的事实", sub)
			}
			continue
		}
		t.Errorf("匿名子路由 %q 没有登记限流：要么加进 anonAuthRouteLimits，要么在豁免表写明理由", sub)
	}
	if seen == 0 {
		t.Fatalf("没扫到任何 case 标签：正则与 auth_handlers.go 的写法漂移了，这条守卫等于失效")
	}
}

// TestAnonAuthRoutes_SessionGatedRefuseAnonymous needsSession 的证据是 handler 自己也会拒匿名（#618 review 第 5 条）。
func TestAnonAuthRoutes_SessionGatedRefuseAnonymous(t *testing.T) {
	env := newWebAuthnTestEnv(t)
	checked := 0
	for sub, ex := range anonAuthExemptRoutes {
		if !ex.needsSession {
			continue
		}
		checked++
		rr := webauthnReq(t, env, http.MethodGet, "/v1/auth/"+sub, nil)
		if rr.Code != http.StatusUnauthorized {
			t.Errorf("%s 声称需要会话，但摘掉 sessMW 后匿名请求 status = %d, want 401", sub, rr.Code)
		}
	}
	if checked == 0 {
		t.Fatalf("没有任何 needsSession 条目：这条守卫等于失效")
	}
}

// webAuthnDimWindowPtr 返回 (route, dim) 对应的生产限速器变量地址，没有这一维时返回 nil：
// PerDimension 用它核对「声明」与「handler 到底拿哪个窗口计数」是同一个对象。
func webAuthnDimWindowPtr(route, dim string) **fixedWindow {
	login := strings.HasPrefix(route, "login")
	switch dim {
	case "PerMinIP":
		if login {
			return &rlWebAuthnLoginIP
		}
		return &rlWebAuthnRegisterIP
	case "PerHourIP":
		if login {
			return nil
		}
		return &rlWebAuthnRegisterIPHour
	case "PerMinUser":
		if login {
			return &rlWebAuthnLoginUser
		}
		return nil
	}
	return nil
}

// probeUserFor 造第 i 次的探针用户名：username 维取同一名字的三种大小写变体（不归一化时各有
// 一个桶），IP 维每次换一个名字，避免 username 维替它挡枪。
func probeUserFor(dim string, i int) string {
	if dim != "PerMinUser" {
		return fmt.Sprintf("rldim%d", i)
	}
	return []string{"rldimuser", "RLDIMUSER", "RlDimUser"}[i%3]
}

// TestWebAuthnAnonEndpoints_PerDimension 把声明表里的每一档单独验红（#618 review 第 1 条：
// 固定 username 连打时两维同时满，删掉任一维测试还是绿的）。逐维隔离：被测维度之外全部放宽，
// IP 维每次换 username，username 维打三种大小写变体；额度与窗口都取声明表 + 生产限速器。
// register 两跳各跑一遍小时维，并断言 Retry-After 落在 [1, 窗口长度]。
func TestWebAuthnAnonEndpoints_PerDimension(t *testing.T) {
	const relaxedLimit = 1 << 20 // “放宽到等于没有”
	for _, rt := range anonAuthRouteLimits {
		for _, dim := range []string{"PerMinIP", "PerHourIP", "PerMinUser"} {
			var declared int
			switch dim {
			case "PerMinIP":
				declared = rt.PerMinIP
			case "PerHourIP":
				declared = rt.PerHourIP
			case "PerMinUser":
				declared = rt.PerMinUser
			}
			if declared <= 0 {
				continue
			}
			t.Run(rt.Route+"/"+dim, func(t *testing.T) {
				env := newWebAuthnTestEnv(t)
				self := webAuthnDimWindowPtr(rt.Route, dim)
				if self == nil {
					t.Fatalf("声明了 %s=%d，但 %s 这一族路由没有该维度：声明表与实现漂移了", dim, declared, rt.Route)
				}
				w := *self
				if w.limit != declared {
					t.Fatalf("声明 %s=%d，生产限速器额度 = %d：声明表与实现漂移了", dim, declared, w.limit)
				}
				// newWebAuthnTestEnv 会重置所有限速器，放宽必须放在它之后。
				for _, other := range []string{"PerMinIP", "PerHourIP", "PerMinUser"} {
					if other == dim {
						continue
					}
					if p := webAuthnDimWindowPtr(rt.Route, other); p != nil {
						*p = newFixedWindow(relaxedLimit, time.Minute)
					}
				}
				for i := 1; i <= declared; i++ {
					if rr := webauthnProbeReq(t, env, rt.Route, probeUserFor(dim, i)); rr.Code == http.StatusTooManyRequests {
						t.Fatalf("第 %d 次就 429 了（声明额度 %d）：%s 维比声明更紧？", i, declared, dim)
					}
				}
				rr := webauthnProbeReq(t, env, rt.Route, probeUserFor(dim, declared+1))
				if rr.Code != http.StatusTooManyRequests {
					t.Fatalf("第 %d 次 status = %d, want 429：%s 维没有生效（其它维已放宽，拦不住）",
						declared+1, rr.Code, dim)
				}
				secs, err := strconv.Atoi(rr.Header().Get("Retry-After"))
				if err != nil {
					t.Fatalf("Retry-After = %q 不是整数秒：%v", rr.Header().Get("Retry-After"), err)
				}
				windowSecs := int(math.Ceil(w.window.Seconds()))
				if secs < 1 || secs > windowSecs {
					t.Fatalf("Retry-After = %d, want 落在 [1,%d]（上界只能是窗口长度）", secs, windowSecs)
				}
				if w.window > time.Minute && secs <= 60 {
					t.Errorf("Retry-After = %d：%v 窗口的真实剩余远大于 60，写死 60 会让客户端 60s 一轮地吃 429",
						secs, w.window)
				}
			})
		}
	}
}

// TestWebAuthnLoginUserDim_SameBucketAcrossHops options 与 login 的 username 维必须共用一个桶（任一跳归一化不一致就会把额度拆成两份）。
func TestWebAuthnLoginUserDim_SameBucketAcrossHops(t *testing.T) {
	env := newWebAuthnTestEnv(t)
	rlWebAuthnLoginIP = newFixedWindow(1<<20, time.Minute) // 放宽 IP 维
	rlWebAuthnLoginUser = newFixedWindow(3, time.Minute)

	seq := []struct{ route, user string }{
		{"login/options", "rlbucket"},
		{"login", "RLBUCKET"},
		{"login/options", "RlBucket"},
	}
	for i, s := range seq {
		if rr := webauthnProbeReq(t, env, s.route, s.user); rr.Code == http.StatusTooManyRequests {
			t.Fatalf("第 %d 次（%s/%s）就 429 了：两跳用了不同的桶", i+1, s.route, s.user)
		}
	}
	if rr := webauthnProbeReq(t, env, "login", "rLbUcKeT"); rr.Code != http.StatusTooManyRequests {
		t.Fatalf("第 4 次 status = %d, want 429：options 与 login 必须共用 username 桶", rr.Code)
	}
}

// TestRetryAfterSeconds_ClampedToWindow 秒数上界是窗口长度，不是写死的 60（#618 review 第 2 条）：
// rlWebAuthnRegisterIPHour 是第一个 time.Hour 窗口，写死 60 会把「还要等 3599s」说成「等 60s」。
func TestRetryAfterSeconds_ClampedToWindow(t *testing.T) {
	cases := []struct {
		name   string
		d      time.Duration
		window time.Duration
		want   int
	}{
		{"分钟窗口·剩余 59.5s", 59*time.Second + 500*time.Millisecond, time.Minute, 60},
		{"小时窗口·剩余 3599s", 3599 * time.Second, time.Hour, 3599},
		{"小时窗口·越界兜底到窗口长度", 2 * time.Hour, time.Hour, 3600},
		{"不足 1s 取整到 1", 200 * time.Millisecond, time.Minute, 1},
		{"零值兜底到 1", 0, time.Minute, 1},
	}
	for _, c := range cases {
		if got := retryAfterSeconds(c.d, c.window); got != c.want {
			t.Errorf("%s: retryAfterSeconds(%v, %v) = %d, want %d", c.name, c.d, c.window, got, c.want)
		}
	}
}
