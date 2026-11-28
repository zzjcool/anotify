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
	// 用例可能把某一维改成临时额度（PerDimension 逐维隔离就是这么做的）：
	// 收尾必须重置，否则 `-shuffle=on` 下漏到后面的用例里（全局单例，见 ratelimit.go）。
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
	req.Header.Set("User-Agent", "Anotify-Test/1.0")
	rr := httptest.NewRecorder()
	env.mux.ServeHTTP(rr, req)
	return rr
}

// webauthnProbeReq 打一次匿名 Passkey 请求：options 两跳的 username 在 body 里，
// finish 两跳在 query 里（契约如此）。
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

// TestWebAuthnAnonEndpoints_AreRateLimited 四个匿名 Passkey 端点各自第 (额度+1) 次回 429。
//
// 遍历 anonAuthRouteLimits（限流声明表）：新增匿名子路由时先在表里登记，
// 这条用例才会覆盖到它。
//
// 每次请求换一个**互不相同**的 username：这样 username 维桶永远是新的，第 11 次的 429
// 只可能来自 IP 维。否则两维互相掩护，删掉任一维这条用例都还是绿的
// （#618 review 第 1 条的变异测试就是这样把两个洞都藏住的）。
func TestWebAuthnAnonEndpoints_AreRateLimited(t *testing.T) {
	for _, rt := range anonAuthRouteLimits {
		t.Run(rt.Route, func(t *testing.T) {
			env := newWebAuthnTestEnv(t)
			if rt.PerMinIP <= 0 {
				t.Fatalf("声明里 PerMinIP = %d，匿名路由必须至少有一档 IP 限流", rt.PerMinIP)
			}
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

// anonAuthExempt 是 authHandler.ServeHTTP 里**不登记在限流表**的匿名 case 及其理由。
//
// 每个条目的理由都必须是**可核对的装配事实**：#618 review 第 5 条就是这个栏位失效的样本
// —— 它曾把 logout 写成「路由级 sessMW（mux.go 兜底 + 显式会话校验）」，而 mux.go 的
// /v1/auth/ 兜底**没有** sessMW，logout 也不校验会话（没 Cookie 也回 200）。一句假理由
// 等于给自己开了一个看不见的口子。
type anonAuthExempt struct {
	reason string
	// needsSession: true = 该路由在 mux.go 里显式包了 sessMW，匿名请求在中间件就被拒。
	// 这类条目不只是「理由里声称」，还由 TestAnonAuthRoutes_SessionGatedRefuseAnonymous
	// 机检：摘掉 sessMW 直接打 handler，匿名也必须 401（纵深防御）。
	needsSession bool
}

// anonAuthExemptRoutes 见 anonAuthExempt 的注释。
var anonAuthExemptRoutes = map[string]anonAuthExempt{
	// 需要登录会话：mux.go 显式路由 + sessMW（不走 /v1/auth/ 兜底）。
	"me":       {reason: "mux.go 显式路由 + sessMW（匿名 401）", needsSession: true},
	"sessions": {reason: "mux.go 显式路由 + sessMW（匿名 401）", needsSession: true},
	"password": {reason: "mux.go 显式路由 + sessMW（匿名 401）", needsSession: true},
	// 匿名、但没有任何可被放大的面：走 /v1/auth/ 兜底（mux.go 里**没有** sessMW）。
	// logout 的实现是「有 Cookie 就吊销、没 Cookie 也回 200」：不查库找用户、不算 argon2、
	// 不签发凭据，唯一的写是一次按主键的 DELETE —— 既不能枚举、也烧不动 CPU，
	// 所以不设限流；把真理由写在这里比抄一句“需要会话”诚实。
	"logout": {reason: "匿名兜底（无 sessMW）：幂等清 Cookie，无枚举/算力放大面"},
	// 已有限流（不是 Passkey 的四个端点，限速器在 handler 里）：
	"recovery/login": {reason: "rlRecoveryLoginIP + rlRecoveryLoginUser"},
	"password/login": {reason: "rlPasswordLoginIP + rlPasswordLoginUser"},
}

// TestAnonAuthRoutes_AllDeclared authHandler.ServeHTTP 的每个匿名 case 都必须登记在
// 限流声明表（anonAuthRouteLimits）里，否则这条用例红（#618 的「路由级机检」）。
//
// 为什么扫源码而不是遍历 mux：Go 1.22 的 ServeMux 不暴露已注册 pattern，
// 匿名面只能按 handler 里的 case 标签枚举。豁免项必须写明理由（会话中间件 / 已有限流 /
// 无可放大面），新增匿名 case 时要么登记限流，要么补一条豁免理由 —— 两种都会被 review 看到。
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

// TestAnonAuthRoutes_SessionGatedRefuseAnonymous needsSession 豁免的证据不是「理由里写了
// sessMW」，而是 handler 自己也会拒匿名：本 env 的 mux 就是 /v1/auth/ 兜底（没有会话
// 中间件），直接打过去必须 401（#618 review 第 5 条：豁免理由要与装配一致，且能被机检）。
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

// webAuthnDimWindowPtr 返回 (route, dim) 对应的**生产**限速器变量地址；该路由族没有
// 这一维时返回 nil（声明了就是漂移，用例会报错）。
//
// 这是「声明表 ↔ 实现」的接缝：PerDimension 用它核对「声明写了几次」与「handler 到底
// 拿哪个窗口计数」是同一个对象。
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

// probeUserFor 造第 i 次的探针用户名。
//   - username 维：同一用户名的三种大小写变体（不归一化时各有一个桶，第 limit+1 次就拦不住）；
//   - IP 维：每次换一个用户名，避免 username 维替它挡枪。
func probeUserFor(dim string, i int) string {
	if dim != "PerMinUser" {
		return fmt.Sprintf("rldim%d", i)
	}
	return []string{"rldimuser", "RLDIMUSER", "RlDimUser"}[i%3]
}

// TestWebAuthnAnonEndpoints_PerDimension 把声明表里的**每一档**单独验红（#618 review 第 1 条）。
//
// 背景（review 的变异测试）：固定 username 连打 11 次时，login/login/options 的 IP 维与
// username 维会同时满 —— 删掉任一维、甚至把 username 维的 key 写成不归一化，测试都还是绿的。
// 这里逐维隔离：
//   - IP 维（PerMinIP / PerHourIP）：其它维度放宽到等于没有，且**每次请求换 username**，
//     username 维不会帮忙；
//   - username 维（PerMinUser）：IP 维放宽，同一 username 的三种大小写变体必须共用一个桶。
//
// 额度和窗口都取**声明表 + 生产限速器**（不另写小数字）：断言的是「声明 = 实现」，
// 而不是「某个临时数字能拦住」。原 TestWebAuthnRegister_HourlyBudget 只打 register/options
// 且不断言 Retry-After，已被这条用例取代：register 两跳都会各自跑一遍小时维。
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
				// 其它维度放宽：第 declared+1 次的 429 只可能来自被测维度。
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

// TestRetryAfterSeconds_ClampedToWindow 秒数上界是该维度的窗口长度，不是写死的 60
// （#618 review 第 2 条）。
//
// 背景：rlWebAuthnRegisterIPHour 是仓库里第一个 time.Hour 窗口，写死 60 会把「还要等
// 3599s」说成「等 60s」，客户端就按 60s 一轮地循环吃 429。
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
