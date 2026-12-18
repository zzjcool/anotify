package server

// 生产 mux 整机冒烟（m10）。
//
// 为什么需要这一条：资源域的每个测试文件都只注册自己那几个路由；真实部署里
// NewApp 会一次装好 6 个资源域 + 保留域 + 节点协议 + admin/devices/keys + 静态兜底。
// 「某个 register 漏挂 / 被另一个 pattern 遮住 / 启动期依赖缺失」这类事故，单域测试
// 永远发现不了——它们全部只在**真实装配**上才会红。
//
// 本用例不测业务语义（那在各域自己的文件里），只钉两件事：
//  1. 真实装配能起来（store/auth/hub/source/route/trigger/lease 一路接线成功）；
//  2. 关键保留域端点在真实 handler 链上返回 200（不是 404/500），且未登录仍是 401。
//
// 这是 m10 的「生产 mux 无整机测试」缺口：独立探针曾这样验过，但没有仓库内守护。

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/store"
)

// newProductionAppForTest 用真实 NewApp 起一套装配（临时 DB / 无 agent 二进制 / 无 VAPID）。
//
// 三个「可选能力」都刻意不提供：
//   - AgentBin 指向不存在的文件 → loadAgentBinary 只 WARN（合法部署形态）；
//   - VAPID env 未设置 → push.LoadVAPID 只 WARN；
//   - Pprof 关闭。
//
// 这三条正是「不带可选配置也要能起来」的验收；把它们配齐再测反而掩盖启动期分支。
//
// 与生产默认的一处有意的差异：注册策略放开（#574）—— 整机用例常在起服务后建第二个
// 夹具用户，first-user-only 会把它们拒掉；策略本身由 registration_policy_test.go 覆盖。
func newProductionAppForTest(t *testing.T) *App {
	t.Helper()
	return newProductionAppWithConfig(t, func(cfg *Config) { cfg.Registration = registrationOpen })
}

func newProductionAppWithConfig(t *testing.T, mutate func(*Config)) *App {
	t.Helper()
	dir := t.TempDir()
	cfg := FromEnv()
	cfg.DBPath = filepath.Join(dir, "app.db")
	cfg.AgentBin = filepath.Join(dir, "no-agent-binary")
	cfg.RPDisplay = "Anotify Test"
	cfg.RPID = "localhost"
	cfg.RPOrigin = "http://localhost"
	cfg.Pprof = false
	if mutate != nil {
		mutate(&cfg)
	}

	ctx, cancel := context.WithCancel(context.Background())
	app := NewApp(ctx, cfg)
	if app == nil || app.Handler == nil || app.DB == nil || app.AuthSvc == nil {
		cancel()
		t.Fatal("NewApp 返回的装配不完整")
	}
	// 关停顺序是**硬要求**（#259 / #340 r3）：
	//
	//  ① cancel()：NewApp 起的四个后台写者（背压采样 + 派发 / cron / 租约）收到退出信号；
	//  ② app.WaitBackground()：等它们真的返回。cancel 只是信号 —— 采样可能正好在
	//     `OldestPendingCreatedAt` 的查询里，此时立刻 db.Close() 就会拿到
	//     `oldest pending: sql: database is closed`（postclose 护栏捕获的就是这一条）；
	//  ③ postCloseGuard.CloseForTempDir：关库 + 三条确定性判据（InUse==0 / OpenConnections==0 /
	//     无 -wal|-shm 残留），命中即把「收尾竞态」上报成确定性失败。
	t.Cleanup(func() {
		cancel()
		app.WaitBackground()
		waitUntil(t, "后台写者归还 DB 连接", func() bool { return app.DB.Stats().InUse == 0 }, 5*time.Second)
		postCloseGuard.CloseForTempDir(t, app.DB, dir)
	})
	return app
}

// TestAppWaitBackgroundWaitsForTrackedGoroutines 钉住关停契约的那一半：
// WaitBackground 必须等所有 trackBackground 的 goroutine 返回，不能提前放行。
//
// 为什么是确定性单测而不是整机用例：整机里「后台写者是否还在跑」只能在竞态窗口里
// 观测（偶发红）；而 App 的 seam 本身可以被确定性地钉住 —— 夹具 newProductionAppForTest
// 的关停顺序（cancel → WaitBackground → postCloseGuard.CloseForTempDir）就是靠它把 db.Close()
// 排在背压采样之后（#259 / #340 r3）。
func TestAppWaitBackgroundWaitsForTrackedGoroutines(t *testing.T) {
	app := &App{}
	started := make(chan struct{})
	release := make(chan struct{})
	done := app.trackBackground()
	go func() {
		defer done()
		close(started)
		<-release // 模拟「采样正卡在一次库查询里」
	}()
	<-started

	waited := make(chan struct{})
	go func() {
		app.WaitBackground()
		close(waited)
	}()

	select {
	case <-waited:
		t.Fatal("WaitBackground 在后台 goroutine 返回前就返回了：db.Close() 会与后台写者并发（#259）")
	case <-time.After(50 * time.Millisecond):
	}

	close(release)
	select {
	case <-waited:
	case <-time.After(2 * time.Second):
		t.Fatal("后台 goroutine 返回后 WaitBackground 没有返回")
	}

	// nil 接收者必须是安全的：NewApp 之前的失败路径不该被一个空 App 再炸一次。
	var nilApp *App
	nilApp.WaitBackground()
}

// appDo 发一次请求（可选会话 cookie）。
func appDo(t *testing.T, app *App, method, path string, cookie *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rr := httptest.NewRecorder()
	app.Handler.ServeHTTP(rr, req)
	return rr
}

// TestProductionMuxBootsAndServesRetainedDomains 是整机门禁。
func TestProductionMuxBootsAndServesRetainedDomains(t *testing.T) {
	app := newProductionAppForTest(t)

	// ① 健康检查：真实装配的第一条机器判据（含 boot 标识，#215）。
	rr := appDo(t, app, http.MethodGet, "/health", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /health = %d, want 200（body=%s）", rr.Code, rr.Body.String())
	}
	var health map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &health); err != nil || health["ok"] != true {
		t.Fatalf("/health body = %s, want {\"ok\":true,...}", rr.Body.String())
	}

	// ② 推送域已退役：VAPID 公钥与设备订阅端点必须不再由 API 提供
	// （测试装配没有静态资源，未注册路径会落到 static 兜底，所以判据是
	// 「不是 200、正文也不是那两个端点的 JSON」，而不是硬编码某个状态码）。
	for path, marker := range map[string]string{
		"/v1/vapid-public-key": "publicKey",
		"/v1/devices":          `"devices"`,
	} {
		rr := appDo(t, app, http.MethodGet, path, nil)
		if rr.Code == http.StatusOK || strings.Contains(rr.Body.String(), marker) {
			t.Fatalf("退役端点 GET %s = %d body=%s，应已不存在", path, rr.Code, rr.Body.String())
		}
	}
	// 没有任何「默认放开」的会话域。
	for _, path := range []string{"/v1/auth/me", "/v1/namespaces", "/v1/nodes", "/v1/stats?namespace=default"} {
		if rr := appDo(t, app, http.MethodGet, path, nil); rr.Code != http.StatusUnauthorized {
			t.Fatalf("匿名 GET %s = %d, want 401", path, rr.Code)
		}
	}

	// ③ 建一个真实用户（注册即建默认命名空间）+ 会话：后面的 200 断言都走生产中间件。
	ctx := context.Background()
	user := &store.User{
		ID: store.NewUserID(), Username: "mux-boot", DisplayName: "整机冒烟",
		Role: store.RoleAdmin, CreatedAt: store.Now(),
	}
	if _, err := app.DB.RegisterUser(ctx, user); err != nil {
		t.Fatalf("register user: %v", err)
	}
	sess, err := app.AuthSvc.Sessions().Create(user.ID, "production mux smoke")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	cookie := &http.Cookie{Name: auth.SessionCookieName, Value: sess.Token}

	// ④ 关键保留域（§8.3/§8.4/§8.5）在真实 mux 上都必须是 200——
	// 这一串是 review 抓过的「被顺手删/改名」清单，整机层再钉一次。
	for _, tc := range []struct {
		path string
		kind string // 非空时断言响应 kind（资源列表/信封）
	}{
		{"/v1/auth/me", ""},
		{"/v1/namespaces", "NamespaceList"},
		{"/v1/namespaces/default/capabilities", "CapabilityList"},
		{"/v1/namespaces/default/sources", "SourceList"},
		{"/v1/namespaces/default/playbooks", "PlaybookList"},
		{"/v1/namespaces/default/tasks", "TaskList"},
		{"/v1/namespaces/default/events", "EventList"},
		{"/v1/namespaces/default/edges", ""},
		{"/v1/namespaces/default/deployments", ""},
		{"/v1/console/events?namespace=default", "EventList"},
		{"/v1/nodes", "NodeList"},
		{"/v1/system/config", ""},
		{"/v1/stats?namespace=default", ""},
		{"/v1/orphans?namespace=default", ""},
		{"/v1/keys", ""},
		{"/v1/admin/users", ""},
		{"/v1/capability-templates", ""},
	} {
		rr := appDo(t, app, http.MethodGet, tc.path, cookie)
		if rr.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200（body=%s）", tc.path, rr.Code, rr.Body.String())
		}
		if tc.kind != "" {
			var doc map[string]any
			if err := json.Unmarshal(rr.Body.Bytes(), &doc); err != nil {
				t.Fatalf("GET %s 响应不是 JSON: %v（%s）", tc.path, err, rr.Body.String())
			}
			if got := doc["kind"]; got != tc.kind {
				t.Fatalf("GET %s kind = %v, want %s", tc.path, got, tc.kind)
			}
		}
	}

	// ⑤ 后台循环是真实启动的：给它们一个极短的窗口，确认没有 panic / 立即退出。
	// （循环只在 ctx 结束时退出；这里不做时序断言，只让"启动即崩"有机会暴露。）
	time.Sleep(50 * time.Millisecond)
}

// TestProductionMuxRetiredWritesAre405 钉住「退役的写/删在**真实装配**上返回 405」。
//
// 为什么必须整机测：deployments / edges 只注册了 `GET …`。生产 mux 末尾还有
// `mux.Handle("/", resolveStatic(cfg))` 兜底，未注册方法会落到静态处理器——测试构建 503
// （static.go 的「未构建」分支）、真实构建 404（静态文件找不到）。两种都不是 405，客户端
// 无法区分「这个资源没有这个方法」与「这个端点/文件不存在」，错误提示也因此误导。
// domain 层的裸 mux（只有该域的 register）根本看不到这个差异：那里 ServeMux 会自动回 405。
// 只有真实装配能把「显式方法兜底」钉住。
//
// 同一用例还钉三件事：
//  1. 405 之后**一条写也没落库**（deployments 行数前后一致）；
//  2. 读模型没被兜底遮住（GET 仍 200 且形状对，HEAD 命中 GET pattern 也是 200）；
//  3. 显式兜底仍在**会话内侧**（匿名写请求先吃 401，不是 405；全局 `/v1/` 兜底是有意的例外，#600）。
func TestProductionMuxRetiredWritesAre405(t *testing.T) {
	app := newProductionAppForTest(t)
	ctx := context.Background()

	// 真会话：注册即建默认命名空间（路径用 default，与上面的整机冒烟用例同口径）。
	user := &store.User{
		ID: store.NewUserID(), Username: "mux-retired-writes", DisplayName: "退役写兜底",
		Role: store.RoleAdmin, CreatedAt: store.Now(),
	}
	if _, err := app.DB.RegisterUser(ctx, user); err != nil {
		t.Fatalf("register user: %v", err)
	}
	sess, err := app.AuthSvc.Sessions().Create(user.ID, "production mux retired writes")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	cookie := &http.Cookie{Name: auth.SessionCookieName, Value: sess.Token}

	countDeployments := func() int {
		t.Helper()
		var n int
		if err := app.DB.QueryRow(`SELECT COUNT(*) FROM deployments`).Scan(&n); err != nil {
			t.Fatalf("count deployments: %v", err)
		}
		return n
	}

	// edges 没有表（它是现算的派生投影，A5），deployments 有表——两者是同一条「只保留
	// GET」的判据，但「0 写」只能落在 deployments 上。
	paths := []string{
		"/v1/namespaces/default/deployments",
		"/v1/namespaces/default/edges",
	}
	retiredMethods := []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}

	before := countDeployments()
	for _, path := range paths {
		for _, method := range retiredMethods {
			rr := appDo(t, app, method, path, cookie)
			// 405 必须是 Status 错误体（§4.1），reason 取封闭集合里的 MethodNotAllowed。
			// 503/404 在这里会立刻红——那正是本轮要修的整机行为。
			trReason(t, rr, http.StatusMethodNotAllowed, reasonMethodNotAllowed)
			if got := rr.Header().Get("Allow"); !strings.Contains(got, http.MethodGet) {
				t.Fatalf("%s %s 的 Allow = %q, want 含 GET（客户端据此知道剩下的合法方法）", method, path, got)
			}
		}
	}
	if after := countDeployments(); after != before {
		t.Fatalf("退役的写/删落了库：deployments %d → %d（必须 0 写）", before, after)
	} else {
		// 显式打出来：这条断言的价值就在于「跑了 8 个写/删请求，表里一行没多」。
		t.Logf("deployments 行数：%d → %d（POST/PUT/PATCH/DELETE × 2 路径后仍 0 写）", before, after)
	}

	// 读模型没被方法兜底遮住：`GET …` 比不带方法的 pattern 更具体，GET/HEAD 仍命中读端点。
	for _, tc := range []struct{ path, key string }{
		{"/v1/namespaces/default/deployments", "deployments"},
		{"/v1/namespaces/default/edges", "items"},
	} {
		rr := appDo(t, app, http.MethodGet, tc.path, cookie)
		doc := trWant(t, rr, http.StatusOK)
		if _, ok := doc[tc.key]; !ok {
			t.Fatalf("GET %s 缺 %q 键（body=%s）", tc.path, tc.key, rr.Body.String())
		}
		if rr := appDo(t, app, http.MethodHead, tc.path, cookie); rr.Code != http.StatusOK {
			t.Fatalf("HEAD %s = %d, want 200（ServeMux 的 GET pattern 也匹配 HEAD）", tc.path, rr.Code)
		}
	}

	// 显式兜底在会话内侧：405 不能抢在鉴权之前——否则匿名客户端能从「405 vs 401」探出这些
	// 路径存在。全局 `/v1/` 兜底是有意的例外（只答 spec 已公开的路径与方法，#600 review）。
	for _, path := range paths {
		for _, method := range retiredMethods {
			if rr := appDo(t, app, method, path, nil); rr.Code != http.StatusUnauthorized {
				t.Fatalf("匿名 %s %s = %d, want 401（方法兜底必须仍在 session 内侧）", method, path, rr.Code)
			}
		}
	}
}

func TestProductionMuxPollThrottleWired(t *testing.T) {
	app := newProductionAppForTest(t)
	for _, flow := range []string{"/v1/passkey-enroll/sessions/nope/poll", "/v1/cli-auth/sessions/nope/poll"} {
		if rr := appDo(t, app, http.MethodGet, flow, nil); rr.Code != http.StatusNotFound {
			t.Fatalf("首次 GET %s = %d, want 404（body=%s）", flow, rr.Code, rr.Body.String())
		}
		rr := appDo(t, app, http.MethodGet, flow, nil)
		if rr.Code != http.StatusTooManyRequests {
			t.Fatalf("窗口内第二次 GET %s = %d, want 429（节流未接线或不是实例级）", flow, rr.Code)
		}
		if got := rr.Header().Get("Retry-After"); got == "" {
			t.Fatalf("GET %s 的 429 缺 Retry-After", flow)
		}
	}
}

func TestProductionMuxTrustProxyWired(t *testing.T) {
	old := slog.Default()
	rec := &recordingHandler{}
	slog.SetDefault(slog.New(rec))
	t.Cleanup(func() { slog.SetDefault(old) })

	const forwarded = "198.51.100.9, 10.0.0.7"
	for _, tc := range []struct {
		name  string
		trust bool
		want  string
	}{
		{"trustProxy=true", true, "10.0.0.7"},
		{"trustProxy=false", false, "192.0.2.1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := newProductionAppWithConfig(t, func(cfg *Config) {
				cfg.Registration = registrationOpen
				cfg.TrustProxy = tc.trust
			})

			req := httptest.NewRequest(http.MethodPost, "/v1/namespaces/default/events", nil)
			req.RemoteAddr = "192.0.2.1:4321"
			req.Header.Set("X-Forwarded-For", forwarded)
			req.Header.Set("Sec-Fetch-Site", "cross-site")
			req.Header.Set("Origin", "https://evil.example")
			rr := httptest.NewRecorder()
			app.Handler.ServeHTTP(rr, req)
			if rr.Code != http.StatusForbidden {
				t.Fatalf("POST 跨站写 = %d, want 403（body=%s）", rr.Code, rr.Body.String())
			}

			var accessIP, rejectedIP string
			for _, l := range rec.snapshot() {
				switch l.msg {
				case "request":
					if p, _ := l.attrs["path"].(string); p == "/v1/namespaces/default/events" {
						accessIP, _ = l.attrs["ip"].(string)
					}
				case "cross-origin write rejected":
					rejectedIP, _ = l.attrs["ip"].(string)
				}
			}
			if accessIP != tc.want {
				t.Fatalf("access log 的 ip = %q, want %q（TrustProxy=%v 未传到 accessLog）", accessIP, tc.want, tc.trust)
			}
			if rejectedIP != tc.want {
				t.Fatalf("跨站拒绝日志的 ip = %q, want %q（TrustProxy=%v 未传到 crossOriginGuard）", rejectedIP, tc.want, tc.trust)
			}
		})
	}
}

func TestPollHandlersReportUnwiredThrottle(t *testing.T) {
	for _, tc := range []struct {
		name string
		h    interface {
			poll(http.ResponseWriter, *http.Request, string)
		}
	}{
		{"cli-auth", &cliAuthHandler{}},
		{"passkey-enroll", &passkeyEnrollHandler{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rr := httptest.NewRecorder()
			tc.h.poll(rr, httptest.NewRequest(http.MethodGet, "/poll?secret=s", nil), "sess-1")
			if rr.Code != http.StatusInternalServerError {
				t.Fatalf("throttle 未接线时 poll = %d, want 500（body=%s）", rr.Code, rr.Body.String())
			}
			if !strings.Contains(rr.Body.String(), internalErrMsg) {
				t.Fatalf("500 信封缺统一错误文案：%s", rr.Body.String())
			}
		})
	}
}
