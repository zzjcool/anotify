package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/zzjcool/anotify/internal/api"
	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/lease"
	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/resultspool"
	"github.com/zzjcool/anotify/internal/route"
	"github.com/zzjcool/anotify/internal/source"
	"github.com/zzjcool/anotify/internal/store"
	"github.com/zzjcool/anotify/internal/trigger"
	"github.com/zzjcool/anotify/internal/ws"
)

// App 是装配好的应用（持有需要关闭的资源）。
type App struct {
	Handler http.Handler
	DB      *store.DB
	AuthSvc *auth.Service

	// Spool 是中枢自有的产物字节池（#332）：nil = 托管根不可用（产物端点回 503）。
	Spool *resultspool.Store
	// ArtifactGC 是产物字节回收驱动（nil = 未配置周期，或 spool 不可用）。它是后台写者（Expire / Ack 都打库），所以由 NewApp 用 runBackgroundLoop 起，
	// 与背压采样 / 派发 / cron / 租约同受 WaitBackground 的收尾约束；测试可直接
	// 调 RunOnce 做**真实**回收验证，不需要等 ticker。
	ArtifactGC *resultspool.GC

	sweeper *lease.Sweeper

	// background 追踪 NewApp 起的后台循环（背压采样 + 派发 / cron / 租约三条 + 产物 GC）。
	//
	// 它只为一件事存在：让「关停」有确定的 happens-before。取消 ctx 只是**信号**，
	// 循环可能正卡在一次库查询里；调用方若紧接着 db.Close()，那条查询就会拿到
	// `sql: database is closed`（#259 / #340 r3 的收尾竞态）。WaitBackground 返回
	// 才能保证「后台写者全部退出」——见测试夹具 newProductionAppForTest 的关停顺序。
	background sync.WaitGroup
}

// WaitBackground 阻塞到 NewApp 启动的所有后台循环返回（前提：先取消传给 NewApp 的 ctx）。
//
// 生产入口 cmd/server 的收尾顺序是 http.Server.Shutdown（先关入口）→ cancel → WaitBackground →
// db.Close；任何要「关库」的调用方都得走同一顺序，否则后台写者撞 sql: database is closed（#259 / #340）。
func (a *App) WaitBackground() {
	if a == nil {
		return
	}
	a.background.Wait()
}

// LeaseSweeper 是租约巡检器（终态后置动作的补偿也在这里，#802）：测试直接调 RunOnce，
// 就能在**真实装配**上验证 OnTerminalPending → router.DispatchTerminal 这根线没断。
func (a *App) LeaseSweeper() *lease.Sweeper {
	return a.sweeper
}

// trackBackground 登记一个后台 goroutine：调用方拿到 done 后必须 defer 调用它。
func (a *App) trackBackground() func() {
	a.background.Add(1)
	return a.background.Done
}

// NewMux 装配完整应用：/v1/* 动态 API（no-store），其余静态资源（CDN 缓存分级）。
func NewMux(cfg Config) http.Handler {
	return NewApp(context.Background(), cfg).Handler
}

// NewPprofMux 构造 pprof 的**独立**监听 handler（#624）。
//
// 为什么与业务 mux 分离：旧实现把 5 条 /debug/pprof/* 挂在业务 mux 上，而 ANOTIFY_ADDR
// 默认 `:8080`（全接口）—— 「打开开关」就等于「把 goroutine 栈与堆分布暴露到业务监听面」，
// 且 pprof 端点没有任何鉴权。现在改成独立 listener（默认 127.0.0.1:6060，见
// Config.PprofAddr），暴露面由 ANOTIFY_PPROF_ADDR 单独决定：默认只绑回环，
// 需要从别的机器采样就自己显式改地址或走 ssh 隧道。
//
// 手动挂载而不是 `import _ "net/http/pprof"`：后者注册到 DefaultServeMux，而本服务
// 与 pprof 监听都用自建 mux —— 那样打开开关也采不到任何东西。
//
// 这个 mux **不得**加到业务监听上（隔离的整个意义就在于此）；它的行为由
// pprof_test.go 的 TestPprof_NotOnPublicMux 钉住。
func NewPprofMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	return mux
}

// secureCookieFromOrigin 推导「会话 Cookie 要不要带 Secure」（#624）。
//
// 规则只有一条：RP_ORIGIN 是**显式的 https:// 且后面真有主机名**。
//
//   - 首尾空白 / 大小写不敏感（`HTTPS://Example.com`、`  https://x  ` 都算 https）；
//   - `https://` 本身（8 字符，后面什么都没有）**不算** —— 它不是合法 origin；
//   - 空串、`http://…`、任何非 https 协议都不算。
//
// 旧实现是 `len(origin) > 8 && origin[:5] == "https"`：它只看前 5 个字符，于是
// `httpsfoo.example` 也能通过；又不 trim / 不忽略大小写，于是 `HTTPS://…` 反而得到
// 不带 Secure 的 Cookie（两类误判方向相反，都很容易在反代部署里静默存在）。
func secureCookieFromOrigin(origin string) bool {
	o := strings.ToLower(strings.TrimSpace(origin))
	return strings.HasPrefix(o, "https://") && len(o) > len("https://")
}

// addrIsLoopback 判断监听地址是不是回环（`127.0.0.0/8`、`::1`、`localhost`）。
//
// 判据用于 #624 的「Cookie 无 Secure」启动 WARN：回环监听时 http 不可达于外部网卡，
// 缺 Secure 不是部署问题，不该吵；**空 host（`:8080`）与 `0.0.0.0` / `::` 都是全接口
// 监听**，按非回环处理。其它主机名无法判定回环 —— 也按非回环（宁可多一条 WARN）。
func addrIsLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		// 没带端口（如 "localhost"）时把整串当主机名；空串保持空 → 全接口。
		host = strings.Trim(addr, "[]")
	}
	switch host {
	case "":
		return false
	case "localhost":
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// NewApp 装配完整应用（含后台派发 / cron / 租约三条循环）。
//
// v4 的装配顺序（本文件是唯一的 mux 写入者，别在别处再挂路由）：
//
//	store → auth → cli-auth / passkey-enroll → 保留域 handler →
//	背压 → 会话中间件 → 限流 → route.Router / ws.Hub / source.Service / trigger / lease.Sweeper
//	→ 资源域 register(mux) → 节点协议 → 健康检查 → 静态兜底
//	（pprof **不在**这条链上：#624 起它走独立监听，见 NewPprofMux）
//
// 刻意**不**再装配的东西（v4 退役，见 331 卡 D0.2 / D0.3）：旧中枢执行器包（连带
// notify.phone 的接线）、`ws.NewNodeHandler`（hub 自己
// 就是 /v1/node/stream 的 handler）、`db.BackfillBuiltinCapabilities`（内置能力播种随
// 中央执行域一起退役）、`source.Trigger` / `source.Scheduler`（换成 source.Service +
// trigger.Scheduler）、`lease.New` + Redispatch/Nudge/SetNotBefore 那一套重派回调
// （租约回收由 ws.Hub 的派发循环接手），以及 v3 扁平**资源**路由
// （/v1/capabilities、/v1/sources、/v1/playbooks、/v1/nodes、/v1/events 等）。
//
// 注意「保留域读模型」不是退役项（api-conventions §8.4/§8.5）：/v1/stats、/v1/orphans、
// /v1/namespaces/{ns}/deployments 仍由 newRetainedReadAPI 注册，形状不动、只统一错误体。
func NewApp(ctx context.Context, cfg Config) *App {
	// 1. 存储
	db, err := store.Open(cfg.DBPath)
	if err != nil {
		slog.Error("database open failed",
			"event", "server.fatal",
			"component", "store",
			"error", err.Error(),
		)
		os.Exit(1)
	}
	slog.Info("database opened",
		"event", "server.db.opened",
		"path", cfg.DBPath,
	)

	// 租约时长（#661）：grant / renew 两个写入点都读它（store.leaseUntil），必须在第一条 grant 之前注入。
	db.SetLeaseTTL(cfg.LeaseGrantTTL())
	slog.Info("lease ttl configured",
		"event", "server.lease.ttl.configured",
		"lease_ttl_sec", int(db.LeaseTTL()/time.Second),
		"renew_interval_sec", int(protocol.LeaseRenewInterval/time.Second),
		"note", "节点按每帧 lease.ack 的 expiresAt 自算本地 deadline，两侧用同一个数",
	)

	{
		policy := cfg.RegistrationPolicy()
		db.SetRegistrationPolicy(policy)
		users := int64(-1) // -1 = 计数查询失败（不影响启动，闸门在事务里重新数）
		if n, uerr := db.UserCount(ctx); uerr == nil {
			users = n
		}
		slog.Info("registration policy configured",
			"event", "server.registration.configured",
			"policy", policy.String(),
			"users_existing", users,
			"accepting_registration", policy == store.RegistrationOpen || users == 0,
			"note", "first-user-only = 库非空后注册入口一律 403 registration_closed；改策略需重启（ANOTIFY_REGISTRATION）",
		)
		if policy == store.RegistrationOpen {
			slog.Warn("registration=open: anyone who can reach this hub can create an account",
				"event", "server.registration.open",
				"hint", "公网/隧道部署建议保持 first-user-only（不设 ANOTIFY_REGISTRATION 即为默认）",
			)
		}
	}

	// events 保留期（#229 / #005）：**生效值来自 system_config**，env 只在空库首次启动时播种。
	//
	// 必须打这一条：events 清理**不可逆**，运维要在重启后就能读到「这台机器会删 30 天前
	// 的事件」还是「永不删、磁盘会一直涨」——两种后果完全不同，不能只留在文档里。
	//
	// 数字口径（`scripts/perf/c/s6-capacity.sh` a 段实测）：空 payload 的 ingest 磁盘上
	// **679.9 B**（一条 ingest 落 2 行 events），1KB payload **1908.7 B**；按 38 ev/s 算，
	// 30 天窗口 ≈ 62.4 / 175.1 GiB。容量表与复现口径见 docs/reports/capacity-and-backpressure.md。
	// 调用点只负责装配期做一次（分支与字段在 reportEventRetention，含确定性单测）。
	reportEventRetention(ctx, db, cfg)

	// 3. 认证（WebAuthn + API Key）
	authSvc, err := auth.NewService(db, auth.Config{
		RPDisplayName: cfg.RPDisplay,
		RPID:          cfg.RPID,
		RPOrigins:     []string{cfg.RPOrigin},
		SessionTTL:    7 * 24 * time.Hour,
		// 会话 Cookie 的 Secure 属性**只看 RP_ORIGIN 是不是显式 https://**（#624）：
		// 反向代理终止 TLS 时浏览器看到的是 https、而这里看到的是 http，所以运维必须
		// 把 RP_ORIGIN 写成 https://… —— 推导规则与回环警告见 secureCookieFromOrigin /
		// addrIsLoopback，误配时启动日志会有一条 WARN。
		SecureCookie: secureCookieFromOrigin(cfg.RPOrigin),
		// 鉴权热路径缓存（#227 / #241）：额度由 env 决定，0=默认、负数=关闭。
		// 两条缓存必须分开传入（失效策略不同，见各自构造器注释）。
		SessionCacheTTL: cfg.SessionCacheTTL,
		KeyCacheTTL:     cfg.APIKeyCacheTTL,
	})
	if err != nil {
		slog.Error("auth service init failed",
			"event", "server.fatal",
			"component", "auth",
			"error", err.Error(),
		)
		os.Exit(1)
	}
	// 非回环监听 + 非 https 的 RP_ORIGIN = 会话 Cookie 没有 Secure（#624）。
	//
	// 这不是启动失败（开发机、内网 HTTP 部署都合法），但它在生产上确实是一个缺陷：
	// 任何一次 http 请求都可能把会话 Cookie 明文带出去。所以留一条可搜索的 WARN 而不是静默：
	// event=server.cookie.insecure，运维 grep 一下就知道自己有没有踩到。
	if !secureCookieFromOrigin(cfg.RPOrigin) && !addrIsLoopback(cfg.Addr) {
		slog.Warn("会话 Cookie 不带 Secure（RP_ORIGIN 非 https）",
			"event", "server.cookie.insecure",
			"rp_origin", cfg.RPOrigin,
			"addr", cfg.Addr,
			"hint", "反代终止 TLS 时请把 ANOTIFY_RP_ORIGIN 写成 https://…",
		)
	}
	keyValidator := asKeyValidator(authSvc.Keys())

	// App 从这一刻就存在（WaitGroup 挂在它上面）；Handler 在装配结束时才赋值。
	app := &App{DB: db, AuthSvc: authSvc}

	// 3.5 CLI 设备授权管理器
	cliAuthMgr := auth.NewCliAuthManager(db, 0)

	// 3.6 Passkey 设备授权管理器（复用 cli_auth_sessions 表，kind=passkey）
	enrollMgr := auth.NewPasskeyEnrollManager(db, authSvc, 0)

	// 5. 保留域 HTTP 处理器（auth / admin / keys / cli-auth / passkey-enroll）
	//
	// 这些域**不**走资源信封（api-conventions §8.3「保持现有路径与请求体」），所以它们
	// 的 handler 仍在各自的文件里，本函数只负责挂路由与中间件。
	authH := &authHandler{svc: authSvc, db: db}
	keysH := &keysHandler{keys: authSvc.Keys(), db: db}
	cliAuthStaticFS := resolveStaticFS(cfg)
	cliAuthH := &cliAuthHandler{
		mgr:      cliAuthMgr,
		keys:     authSvc.Keys(),
		keysV:    keyValidator,
		db:       db,
		staticFS: cliAuthStaticFS,
	}

	enrollH := &passkeyEnrollHandler{mgr: enrollMgr, db: db}

	// 自带 agent 二进制（CONTRACT-agent-upgrade §2）：中枢同时是节点的**升级源**。
	// 文件不存在 = 功能未启用（loadAgentBinary 只 WARN），此时 GET /v1/node/binary
	// 返回 501、控制台不显示升级按钮——「不升级」是合法部署形态，不是启动错误。
	agentBin := loadAgentBinary(cfg.AgentBin, serverVersion())

	// 派发背压（#228）：判定信号 = **最老 pending 任务的等待时长**，超阈时**新事件入口**返回 503。
	//
	// 设计约束（请求路径不查 DB / 阈值 0 = 不启用 / 只拒新事件不动已入库任务 / 持续超阈
	// 过久要 fail-open）全部写在 internal/server/backpressure.go 的文件头，改动前先读那里。
	//
	// 编译期断言：*store.DB 必须实现 pendingAgeSource（backpressure.go 里的窄接口）。
	// 少了这一行，store 侧 OldestPendingCreatedAt 签名一漂移，背压就会**静默失效**——
	// 症状是「配了阈值但永远不拒」，与「确实没有积压」在日志上无法区分。
	var _ pendingAgeSource = (*store.DB)(nil)
	bp := newBackpressureGuard(db, backpressureOptions{
		// PendingMaxAge 而不是 time.Duration(sec)*time.Second：后者在超大值上会回绕
		// 成很小的数（= 全站立刻 503），钳位在 Config.PendingMaxAge 里。
		MaxAge: cfg.PendingMaxAge(),
	})
	// MaxAge <= 0 时 Run 立即返回（不启用的部署一个 goroutine、一次采样都不该多付）。
	// 采样循环是**后台写者**之一：它读库，所以必须进 background（关库前等它退出）。
	doneBP := app.trackBackground()
	go func() {
		defer doneBP()
		bp.Run(ctx)
	}()
	slog.Info("dispatch backpressure configured",
		"event", "server.backpressure.configured",
		"pending_max_age_sec", int(cfg.PendingMaxAge()/time.Second),
		"enabled", cfg.PendingMaxAge() > 0,
		"note", "0 = 不启用；超阈时 POST /v1/namespaces/{ns}/events · POST /v1/hooks/{token} · POST …/sources/{name}/fire 返回 503+Retry-After，读端点不受影响",
	)

	sessMW := authSvc.Sessions().Middleware
	// 管理后台：登录会话 + 超管权限（两层中间件）
	adminMW := sessMW(authSvc.AdminMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		adminH := &adminHandler{db: db, svc: authSvc}
		adminH.ServeHTTP(w, r)
	})))

	// 限速器信任代理头开关（仅在反代后开启）
	trustProxyHeaders = cfg.TrustProxy

	// hooks 入口双维度限流（#245）：额度由 env 决定。
	//
	// 必须在挂路由**之前**完成：包级限速器默认是 60/min（旧值），若只在服务处理请求时
	// 惰性重建，第一波请求就会先吃旧额度（正好是 issue #245 描述的那个 bug）。
	// perToken/perIP 为负数表示**关闭该维度**（显式运维选择，configureHookRateLimit 会打 WARN）。
	{
		perToken, perIP := cfg.hookRateLimits()
		configureHookRateLimit(perToken, perIP)
		slog.Info("hook rate limit configured",
			"event", "server.hook_rate.configured",
			"per_min_token", perToken,
			"per_min_ip", perIP,
		)
	}

	// 6. v4 运行期依赖（冻结契约 D1：资源域只拿这一份 serverDeps）
	//
	// 四个组件互相引用但都不持有对方的后台循环：Router 只做投影、Hub 做会话与派发、
	// source.Service 做入口归一化、trigger.Scheduler 只把 cron 到期的源喂给 Service。
	// 依赖方向单向（scheduler → service → router → store），所以可以在一个地方一次装好。
	router := route.New(db).WithBudget(route.Budget{MaxHops: cfg.MaxHops, TraceTaskBudget: cfg.TraceTaskBudget})
	hub := ws.NewHub(db, router, ws.WithLogger(slog.Default()))
	sources := source.New(db, router)
	sched := trigger.New(db, sources, slog.Default())
	poller := source.NewPoller(db, sources, slog.Default())
	sweeper := lease.NewSweeper(db, slog.Default())
	app.sweeper = sweeper
	sweeper.OnAbandoned(func(ctx context.Context, taskID string) {
		task, err := db.GetTaskByID(ctx, taskID)
		if err != nil {
			slog.Warn("lease abandon: read task failed", "task_id", taskID, "err", err)
			return
		}
		if err := router.DispatchTerminal(ctx, task); err != nil {
			slog.Warn("lease abandon: terminal dispatch failed", "task_id", taskID, "err", err)
		}
	})
	sweeper.OnTerminalPending(func(ctx context.Context, task *store.Task) error {
		return router.DispatchTerminal(ctx, task)
	})

	// 产物托管池（#332 / A1）：中枢自有的 0700 目录 + 0600 对象文件。
	//
	// 建不出来时**不**让整个进程起不来：/v1 的其余域与该能力无关，产物端点会回
	// 503 `artifact_upload_unavailable`（诚实的「没配置好」，不是假成功）。
	// 但日志必须 ERROR 级别——否则产物上传会静默降级成「节点侧 artifact_upload_failed」。
	spool, spoolErr := resultspool.New(cfg.ArtifactSpoolPath())
	if spoolErr != nil {
		slog.Error("artifact spool unavailable: uploads/downloads will return 503",
			"event", "server.artifact.spool.unavailable",
			"component", "resultspool",
			"path", cfg.ArtifactSpoolPath(),
			"error", spoolErr.Error(),
		)
		spool = nil
	} else {
		if warn := spool.SweepWarning(); warn != nil {
			slog.Warn("artifact spool: leftover drafts not removed",
				"event", "server.artifact.spool.sweep_failed",
				"component", "resultspool",
				"path", spool.Root(),
				"error", warn.Error(),
			)
		}
		slog.Info("artifact spool configured",
			"event", "server.artifact.spool.configured",
			"path", spool.Root(),
			"gc_interval_sec", int(cfg.ArtifactGCInterval()/time.Second),
			"note", "副本 0700/0600；保留期 7 天由 store 的 retention_result_ttl_sec 决定（0 = 永久）",
		)
	}

	deps := &serverDeps{
		DB: db, Router: router, Sources: sources, Poller: poller, Hub: hub, Sweeper: sweeper,
		// Now 是**毫秒**时钟（api_deps.go 的契约）：store.Now 是秒，不能直接注入，
		// 否则 stats 的 371 天窗口与 cancel_requested_at 会按 1970 年算（#340 r2 M-1）。
		// #332 的产物端点同样按这个契约取值（下载用 taskNowSeconds 折算成 store 的秒）。
		Log: slog.Default(), Now: nowMilli, Session: sessMW, Backpressure: bp.Wrap,
		Spool: spool,
		// namespace id → slug 缓存（slug 不可变，见 serverDeps.display 的注释）。
		display: &nsDisplay{},
	}

	// 产物字节 GC（#332）：Expire→删私有文件→Ack 的单一有界驱动。
	//
	// 保留期事实全部在 store（expires_at / 0=永久 / 活跃 ticket 保护），这里只负责
	// 「到点了就把字节删掉并记账」。周期 0 = 不启动（显式运维选择）。
	var artifactGC *resultspool.GC
	if spool != nil && cfg.ArtifactGCInterval() > 0 {
		gc, err := resultspool.NewGC(newArtifactGCStore(db), spool, resultspool.GCOptions{
			Interval: cfg.ArtifactGCInterval(),
			Now:      store.Now,
			Log:      slog.Default(),
		})
		if err != nil {
			slog.Error("artifact gc disabled: invalid configuration",
				"event", "server.artifact.gc.disabled",
				"error", err.Error(),
			)
		} else {
			artifactGC = gc
			// 走 runBackgroundLoop 而不是裸 go：GC 的 Expire / Ack 都是库写者，
			// 不登记进 background 就等于绕过了 #340 r3 的关停屏障（cancel 之后
			// WaitBackground 会提前返回，db.Close() 仍可能与一轮回收并发）。
			app.runBackgroundLoop(ctx, "artifact-gc", gc.Run)
		}
	}

	// 已删能力（tombstone）的物理回收（issue 003），紧接产物 GC：两者都是「到点就把
	// 不可恢复的行/字节删掉」的驱动器，收尾约束也一样（必须登记进 background）。
	//
	// 为什么独立循环而不是塞进 RunRetention：RunRetention 挂在 30s 的租约巡检里，而
	// purge 的判据是全表扫 + 写锁（见 capability_gc.go 的注释）；周期 0 = 不启动。
	if cfg.CapabilityGCInterval() > 0 {
		gc := newCapabilityGC(db, slog.Default())
		// 走 runBackgroundLoop 而不是裸 go：purge 是库写者，不登记进 background 就等于
		// 绕过了 #340 r3 的关停屏障（cancel 之后 WaitBackground 会提前返回，db.Close()
		// 仍可能与一轮回收并发）。
		app.runBackgroundLoop(ctx, "capability-gc", func(loopCtx context.Context) error {
			return gc.Run(loopCtx, cfg.CapabilityGCInterval())
		})
	}

	// 一条事件入口（Bearer key，机器调用）——与控制台的会话 Cookie 是两套鉴权。
	//
	// 顺序与 v3 的 POST /v1/events 一致：`noStore(bp.Wrap(eventH))`，即**背压在外、
	// 鉴权在 handler 内**。这不违反「背压在会话中间件内侧」那条纪律（那条说的是带
	// sessMW 的控制台端点：先 401 再谈积压），投递入口本来就不走会话中间件。
	eventH := api.NewEventHandler(sources, keyValidator)
	// ingress 的路径段是 slug，store 引用 ns_ id：解析收口复用 server 包同一份判据
	// （否则「事件能投递、资源列表 404」这类分叉又要付一次账）。
	eventH.ResolveNamespace = func(ctx context.Context, userID, raw string) (string, error) {
		ns, err := resolveNamespaceForUser(ctx, db, userID, raw)
		if err != nil {
			return "", err
		}
		return ns.ID, nil
	}

	// 后台循环（各自 go，单轮失败只记日志不停摆）：
	//
	//   - 派发：扫可派发任务 → 记录候选 assignment → 推 task.dispatch（250ms，交互延迟
	//     目标；每轮上限 100 条由 Hub 自己给）；
	//   - cron：把到期的源交给 source.Service 触发（1min，cron 的最小粒度就是分钟）；
	//   - 租约巡检：回收过期租约 + 保留期清理 + SQLite 统计维护（lease.DefaultInterval
	//     = 30s；保留期秒数来自 system config，不再从 mux 注入）。
	//
	// 各条循环都在 ctx 结束时正常退出（返回 ctx.Err()），所以这里只把**非取消**的
	// 退出记成 WARN：正常关库时的 context canceled 不该在日志里长得像故障。
	app.runBackgroundLoop(ctx, "dispatch", func(loopCtx context.Context) error {
		hub.RunDispatchLoop(loopCtx, 250*time.Millisecond)
		return nil
	})
	app.runBackgroundLoop(ctx, "cron", func(loopCtx context.Context) error {
		return sched.Run(loopCtx, time.Minute)
	})
	app.runBackgroundLoop(ctx, "poll", func(loopCtx context.Context) error { // 拉取型源轮询（#532）
		return poller.Run(loopCtx, source.PollDefaultTick)
	})
	app.runBackgroundLoop(ctx, "lease", func(loopCtx context.Context) error {
		return sweeper.Run(loopCtx, lease.DefaultInterval)
	})
	app.runBackgroundLoop(ctx, "join", func(loopCtx context.Context) error {
		return runJoinSweeper(loopCtx, router, joinSweepInterval)
	})
	// 派发预算（CONTRACT.md A7）：route.Router 每次派发都判，这里把生效值写进启动日志。
	slog.Info("dispatch budgets configured",
		"event", "server.budget.configured",
		"max_hops", cfg.MaxHops,
		"trace_task_budget", cfg.TraceTaskBudget,
	)

	mux := http.NewServeMux()
	// --- 动态 API（no-store）---
	// 认证端点：register/login/logout 无需登录；me/sessions 需登录会话。
	// 注意 Go 1.22+ ServeMux 最长模式优先，/v1/auth/me 与 /v1/auth/sessions 会优先于 /v1/auth/。
	mux.Handle("/v1/auth/me", noStore(sessMW(http.HandlerFunc(authH.me))))
	mux.Handle("/v1/auth/sessions", noStore(sessMW(http.HandlerFunc(authH.sessions))))
	// 自助注册策略（#574）：匿名只读；裸挂载 + handler 内方法判定（带 `GET ` 的模式对非 GET 不匹配，会被
	// /v1/auth/ 兜底接走回 404，而 spec 声明的是 405）。
	mux.Handle("/v1/auth/registration", noStore(http.HandlerFunc(authH.registrationStatus)))
	// Passkey 管理端点（需登录会话）：列表 / 补建凭证 / 重命名 / 删除。
	// 独立于 /v1/auth/ 兜底注册，确保走 sessMW 鉴权（否则返回 401 而非 404）。
	mux.Handle("/v1/auth/passkeys", noStore(sessMW(http.HandlerFunc(authH.passkeysRoot))))
	mux.Handle("/v1/auth/passkeys/", noStore(sessMW(http.HandlerFunc(authH.passkeysItem))))
	// 密码登录（契约 §2）：两条**显式**路由，保证语义化状态码——login 匿名（限速在 handler
	// 里做，不包 sessMW，否则未登录的合法请求被 401）；管理端点包 sessMW，未登录 401 而不是 404/405。
	mux.Handle("/v1/auth/password/login", noStore(http.HandlerFunc(authH.passwordLogin)))
	// 用密码注册（契约「追加：用密码注册」§A2）：**匿名**端点，与 password/login 同族。
	// 与 login 不同，它只能显式注册：/v1/auth/ 的兜底 handler 不覆盖这个同族前缀，
	// 漏挂的话请求会落到静态资源（SPA 404），而那条路径没有任何测试会红。
	mux.Handle("/v1/auth/password/register", noStore(http.HandlerFunc(authH.passwordRegister)))
	mux.Handle("/v1/auth/password", noStore(sessMW(http.HandlerFunc(authH.password))))
	// 恢复码：regenerate/status 需登录；login 走 /v1/auth/ 兜底（匿名）。
	mux.Handle("/v1/auth/recovery/regenerate", noStore(sessMW(http.HandlerFunc(authH.recoveryRegenerate))))
	mux.Handle("/v1/auth/recovery/status", noStore(sessMW(http.HandlerFunc(authH.recoveryStatus))))
	mux.Handle("/v1/auth/", noStore(http.HandlerFunc(authH.ServeHTTP)))
	// 以下需登录会话（Cookie）
	mux.Handle("/v1/keys", noStore(sessMW(keysH)))
	mux.Handle("/v1/keys/", noStore(sessMW(keysH)))

	// --- v4 资源域（每个 domain 一个 register；路径为 /v1/namespaces/{ns}/… 或 cluster 级）---
	//
	// 顺序任意（ServeMux 按最具体模式匹配，不看注册顺序）。构造器名由契约冻结
	// （D1 / 331 卡），它们是这些路由的**唯一**注册点——本文件不再手写任何扁平资源路径，
	// 也不做「旧路径 → 新路径」的重定向（v4 明确不回兼容）。
	newCapabilityAPI(deps).register(mux)
	newSourceAPI(deps).register(mux)
	newPlaybookAPI(deps).register(mux)
	newNamespaceAPI(deps).register(mux)
	newTaskAPI(deps).register(mux)
	newSecretAPI(deps).register(mux)
	// 保留域读模型（§8.4）：stats / orphans / deployments。不是资源，也不套信封。
	newRetainedReadAPI(deps).register(mux)
	// Node 域多一步注入：它是升级源（agent 二进制）的消费方。
	//
	// 注入的是「目标版本 + 内容 sha256」两个事实（nodeUpgradeSource），不是整个
	// *agentBinary：资源域不需要字节，也不需要知道文件路径。未带二进制时
	// newAgentUpgradeSource 返回 nil 接口 → POST /v1/nodes/{name}/upgrade 回 501。
	nodeAPI := newNodeAPI(deps)
	nodeAPI.setUpgradeSource(newAgentUpgradeSource(agentBin))
	nodeAPI.register(mux)

	// --- 节点协议（#57）：WS，opaque token 鉴权在 hello 帧（Upgrade 之后）---
	//
	// v4 的 Hub **自己就是** /v1/node/stream 的 handler：会话建立、配置对齐、派发、
	// 执行子协议、日志与部署通知都在 hub 里。v3 的 nodeH（ws.NewNodeHandler）已退役，
	// 它身上的 Emit / Expects / OnCapacityFreed 三个注入点也随之消失——emit 与槽位释放
	// 现在都由 hub 直接处理（见 internal/ws 的包注释）。
	mux.Handle("GET /v1/node/stream", noStore(hub))
	// 二进制下载走 **node token**（不是会话）：调用方是节点上的 agent / CLI。
	mux.Handle("GET /v1/node/binary", noStore(&agentBinaryHandler{bin: agentBin, db: db}))
	// 能力包体下行（api-conventions §8.2 内容通道）：同样是 **node token**（不是会话），
	// 所以也挂在资源域之外——域内 register 一律包 session 中间件（节点请求会被 401）。
	// 授权在 handler 自己手里：生效命名空间（申报 ∩ 授权）+ 该内容的部署行必须存在；
	// 响应是 artifact JSON 原文（不套信封、不带 status），见 node_capability.go 的文件头。
	//
	// 两条 pattern（GET 本体 + 非 GET 的显式 405）由 registerNodeCapabilityContent 一起注册：
	// 405 兜底不能写在 mux.go 里（会让 parity 的裸挂载判据把 /v1/keys/self 这类手写路由也判红），
	// 理由写在那个函数上。
	registerNodeCapabilityContent(mux, db, slog.Default())
	// 运行产物上行（#332 / A1）：同样是 **node token**（不是会话），所以刻意挂在
	// 资源域之外——域内 register 一律包 session 中间件（节点请求会被 401）。
	// 授权不走中间件：handler 自己用 Bearer → token hash 定位节点，再由
	// store 的 Begin/Register 在事务内复核 attempt/lease/token/相位/撤销。
	mux.Handle("PUT "+protocol.NodeTaskArtifactsPathPrefix+"{taskId}"+protocol.NodeTaskArtifactsPathInfix+"{sha256}",
		noStore(newArtifactUploadHandler(db, spool, slog.Default())))

	// 任务决策端点（#522）：能力没有会话、只有 lease.grant 的一次性凭据，故挂在资源域之外。
	mux.Handle("POST "+protocol.DecisionPatternPath, noStore(newTaskDecisionHandler(db, slog.Default())))

	// --- 事件投递入口（Bearer key + 背压）---
	//
	// doc：api-conventions §8.1。事件**列表**（GET 同一路径）与 traces / console events
	// 由任务资源域注册（resource_task.go 的 newTaskAPI）：那是读模型，走会话，与本入口
	// 的两套鉴权互不干扰。
	mux.Handle("POST /v1/namespaces/{namespace}/events", noStore(bp.Wrap(eventH)))

	// --- 管理后台（/v1/admin/*，需登录会话 + 超管权限） ---
	mux.Handle("/v1/admin/", noStore(adminMW))
	mux.Handle("/v1/admin", noStore(adminMW))

	// --- CLI 设备授权 ---
	// 匿名端点（无鉴权）
	mux.Handle("POST /v1/cli-auth/sessions", noStore(http.HandlerFunc(cliAuthH.create)))
	mux.Handle("GET /v1/cli-auth/sessions/{id}/poll", noStore(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cliAuthH.poll(w, r, r.PathValue("id"))
	})))
	mux.Handle("GET /v1/cli-auth/sessions/{id}/qr.txt", noStore(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cliAuthH.qr(w, r, r.PathValue("id"))
	})))
	// 需登录会话（Cookie）
	mux.Handle("GET /v1/cli-auth/sessions/by-code", noStore(sessMW(http.HandlerFunc(cliAuthH.byCode))))
	mux.Handle("GET /v1/cli-auth/sessions/{id}", noStore(sessMW(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cliAuthH.get(w, r, r.PathValue("id"))
	}))))
	mux.Handle("POST /v1/cli-auth/sessions/{id}/approve", noStore(sessMW(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cliAuthH.approve(w, r, r.PathValue("id"))
	}))))
	mux.Handle("POST /v1/cli-auth/sessions/{id}/deny", noStore(sessMW(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cliAuthH.deny(w, r, r.PathValue("id"))
	}))))
	// Key 自检（Bearer）
	mux.Handle("GET /v1/keys/self", noStore(http.HandlerFunc(cliAuthH.keysSelf)))
	// 登录脚本分发（匿名）
	mux.Handle("GET /agent-login.sh", http.HandlerFunc(cliAuthH.agentLoginScript))

	// --- Passkey 设备授权（/v1/passkey-enroll/sessions/*） ---
	// 旧设备发起（需登录 Cookie）
	mux.Handle("POST /v1/passkey-enroll/sessions", noStore(sessMW(http.HandlerFunc(enrollH.create))))
	// 匿名端点（新设备用）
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
	// 需登录 Cookie（旧设备用）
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

	// 健康检查。除 ok 外还回 boot（本次进程启动标识），见 Config.BootID：
	// 只回 {"ok":true} 时调用方分不清"我起的进程"和"同端口上别人的进程"，
	// e2e 并行/残留进程会因此静默连错后端（issue #215）。
	bootID := cfg.BootID
	if bootID == "" {
		bootID = "unknown"
	}
	healthBody, _ := json.Marshal(map[string]any{"ok": true, "boot": bootID})
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(healthBody)
	})

	// 性能评估（ANOTIFY_PPROF=1）：/debug/pprof/* **不在这里**（#624）。
	//
	// 旧实现把 5 条 pprof 路由挂在这个 mux 上，于是「打开开关」= 「把 goroutine 栈与
	// 堆分布暴露到 ANOTIFY_ADDR 的监听面」—— 而 ANOTIFY_ADDR 默认 `:8080`（全接口），
	// pprof 本身又没有任何鉴权。现在 pprof 走**独立监听**（见 NewPprofMux，由
	// cmd/server 按 ANOTIFY_PPROF_ADDR 启动，默认 127.0.0.1:6060）。
	//
	// 这条注释是有用的：有人想「顺手把 pprof 加回来」时，先读到它。

	// --- /v1 下未注册的路由：不是静态资源，回 JSON Status（#576）---
	//
	// 没有这条时它们会落到下面那行静态兜底：以前是标准库的纯文本 `404 page not found`，
	// 站点 404 页上线后还会变成 **HTML** —— 按 spec 生成的客户端两种都解析不了，
	// 而同一个 mux 上已注册端点的 404 全是 Status 信封，同一类错误两种响应。
	// 方法口径（错方法 → 405 + Allow）留给 #600，这里只钉住「/v1 的 404 永远是 Status」。
	// 更具体的 pattern 优先于 `/v1/`（Go 1.22 的优先级规则），所以它只接住剩下的。
	mux.Handle("/v1/", noStore(http.HandlerFunc(apiNotFound)))

	// --- 静态资源（CDN 缓存分级）---
	mux.Handle("/", resolveStatic(cfg))

	// 顺序不能掉：gzip 在 accessLog **外侧**。
	//
	// 原因不在性能，而在一个静默的类型断言：ratelimit.go 的 writeRateLimited 把限流
	// 维度递给最外层日志时写的是 `if sw, ok := w.(*statusWriter)`。gzip 若套在
	// accessLog 内侧，handler 收到的 w 就变成 *gzipResponseWriter，这条断言静默失败
	// → #245 修好的「429 日志带 retry_after / rate_limit」当场回归，且没有测试会红
	// （回归用例：gzip_test.go 的 TestGzipJSONKeepsStatusWriter）。
	// 当前顺序下：handler → *statusWriter → gzipResponseWriter → 底层 conn，
	// Hijack 逐层透传，WS 升级（/v1/node/stream）与访问日志均不受影响。
	// 产物域的读写依赖装配期建好的 spool / GC，必须挂在**同一个** app 上：
	// 后台循环的 WaitGroup 已经落在 app 里（#340 r3 的关停契约），另造一个 App 会
	// 丢掉那条 happens-before，让 db.Close() 与派发 / GC 并发。
	app.Spool = spool
	app.ArtifactGC = artifactGC
	// 生产请求链的唯一装配点在 security.go 的 wrapHandler：安全头 → gzip → accessLog
	// → 跨站校验（CSRF）→ mux。上面那段「gzip 必须在 accessLog 外侧」的约束在那里
	// 仍然成立，安全头在最外层（否则 404/429/下载拿不到头）。#615
	app.Handler = wrapHandler(mux, secureOrigin(cfg.RPOrigin))
	return app
}

// runBackgroundLoop 启动一条后台循环，并把「非取消」的退出记成 WARN。
//
// 派发 / cron / 租约三条循环，以及同为库写者的产物字节 GC，都走这里：纪律一致——
// 单轮失败只记日志、继续下一轮；整个 Run 只在 ctx 结束时返回（成对地返回 ctx.Err()
// 或 nil，GC.Run 属后者）。所以这里把 ctx.Err() 当正常关闭处理——
// 否则每次优雅停机都会在日志里留下三条像故障的 WARN。
func (a *App) runBackgroundLoop(ctx context.Context, name string, run func(context.Context) error) {
	done := a.trackBackground()
	go func() {
		defer done()
		err := run(ctx)
		if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return
		}
		slog.Warn("background loop exited",
			"event", "server.loop.exited",
			"loop", name,
			"error", err.Error(),
		)
	}()
}

const joinSweepInterval = 2 * time.Second

func runJoinSweeper(ctx context.Context, router *route.Router, interval time.Duration) error {
	if interval <= 0 {
		interval = joinSweepInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if _, err := router.DispatchJoins(ctx); err != nil && ctx.Err() == nil {
				slog.Warn("join sweep failed",
					"event", "server.join.sweep_failed",
					"loop", "join",
					"error", err.Error(),
				)
			}
		}
	}
}

// eventRetentionSource* 是 server.retention.* 日志里 `source` 字段的封闭取值。
//
// 为什么它必须进日志（#005）：env 现在只是一个**播种器**，生效值在 system_config。
// 「这台机器为什么删 30 天而不是 90 天」的答案只有三个：库里被人 PUT 过、
// 这次启动用 env 播的种、根本没有行所以用 store 默认值。少一个取值就剩一条查不动的路径。
const (
	// eventRetentionSourceSystemConfig 生效值来自 system_config 的行
	// （运维 PUT 过，或者上一次启动用 env 播过种）。
	eventRetentionSourceSystemConfig = "system_config"
	// eventRetentionSourceEnvSeed 本次启动用 ANOTIFY_EVENT_RETENTION_DAYS 播下了 system_config。
	eventRetentionSourceEnvSeed = "env_seed"
	// eventRetentionSourceDefault 既没有 system_config 行、也没有 env：
	// 生效值是 store 的内置默认（DefaultRetention*TTLSec）。
	eventRetentionSourceDefault = "default"
)

// reportEventRetention 是启动期的保留期接线：空库用 env 播种一次，然后**报生效值**。
//
// 为什么必须拆成「播种」与「报值」两步（#005 的病灶就在这里）：v4 把保留期搬进了
// system_config（RunRetention 每轮 GetSystemConfig），而 env 那一套没删、只剩一句启动
// 日志。于是运维把 env 改成 90 天、日志也说 90 天，实际仍按库里的默认 30 天删（不可逆）。
// 现在 env 的作用域缩到「空库首次启动播种一次」，日志报的是从库里读回来的生效值，
// 并用 source 说明它是从哪来的。
//
// 三条纪律：
//   - 播种失败**不阻断启动**：保留期配错方向的后果是「按默认值删」，不是服务不可用；
//     真正读写库的路径（RunRetention / API）自己会暴露更严重的错误。
//   - 已有行时**绝不覆盖**（理由见 store.SeedSystemConfigIfEmpty 的注释：那会变成双源）。
//   - 不再把 cfg.EventRetentionDays 当生效值打印。env 的取值只出现在
//     env_ignored / seeded_from_env 这两条**属于自己的**日志里——那里它确实是
//     「你想设的值」，与「实际会删多老的事件」是两件事。
func reportEventRetention(ctx context.Context, db *store.DB, cfg Config) {
	source := eventRetentionSourceDefault

	if cfg.EventRetentionDaysSet {
		seeded, err := db.SeedSystemConfigIfEmpty(ctx, &store.SystemConfig{
			RetentionEventTTLSec:  int64(cfg.EventRetentionSec()),
			RetentionTaskTTLSec:   store.DefaultRetentionTaskTTLSec,
			RetentionResultTTLSec: store.DefaultRetentionResultTTLSec,
		})
		switch {
		case err != nil:
			slog.Warn("event retention seed from env failed; starting anyway",
				"event", "server.retention.seed_failed",
				"days", cfg.EventRetentionDays,
				"events_retention_sec", cfg.EventRetentionSec(),
				"error", err.Error(),
				"hint", "ANOTIFY_EVENT_RETENTION_DAYS 只在 system_config 无行时播种；本次播种失败 → 保留期仍以 system_config（或 store 默认值）为准，服务不因此拒绝启动",
			)
		case seeded:
			source = eventRetentionSourceEnvSeed
			slog.Info("event retention seeded from env",
				"event", "server.retention.seeded_from_env",
				"days", cfg.EventRetentionDays,
				"events_retention_sec", cfg.EventRetentionSec(),
				"hint", "env 只在 system_config 无行时播种一次；之后改保留期用 PUT /v1/system/config（env 不再生效）",
			)
		default:
			source = eventRetentionSourceSystemConfig
			slog.Warn("ANOTIFY_EVENT_RETENTION_DAYS ignored: system_config already has a row",
				"event", "server.retention.env_ignored",
				"days", cfg.EventRetentionDays,
				"events_retention_sec", cfg.EventRetentionSec(),
				"hint", "env 只在首次启动（system_config 无行）时播种；已有的行不会被覆盖，实际生效值见随后 server.retention.configured / .permanent 的 events_retention_sec；要改保留期请用 PUT /v1/system/config",
			)
		}
	}

	// 生效值一律以库为准。读失败时按 store 默认值报并留一条 WARN：
	// 本函数只负责日志，真正跑清理的 RunRetention 下一轮会自己重试并报错。
	eff, err := db.GetSystemConfig(ctx)
	if err != nil {
		slog.Warn("event retention config unreadable",
			"event", "server.retention.config_unreadable",
			"error", err.Error(),
			"hint", "读不到 system_config；下面这条日志里的保留期是 store 默认值，不是生效值",
		)
		eff = &store.SystemConfig{
			RetentionEventTTLSec:  store.DefaultRetentionEventTTLSec,
			RetentionTaskTTLSec:   store.DefaultRetentionTaskTTLSec,
			RetentionResultTTLSec: store.DefaultRetentionResultTTLSec,
			ResourceVersion:       1,
		}
		source = eventRetentionSourceDefault
	}

	if source != eventRetentionSourceEnvSeed {
		// 没有播种时反推「库里有行吗」：GetSystemConfig 刻意把「无行」与「有行」压成同一个
		// 结构体（无行 → 返回默认值），所以只能靠两个可观测事实判断：
		//   - resource_version > 1 ⇔ 至少 PUT 过一次（播种固定写 1；无行时的默认令牌也是 1）；
		//   - events TTL ≠ store 默认值 ⇔ 这个值只可能来自库里。
		// 一条都不成立就报 default —— 此时「无行」与「行里恰好是默认值」确实同形，
		// 而值一致时来源对运维不再有影响。反过来**不能**因为「反正值一样」就统一报
		// default：上一次播种的 90 天在重启后（env 已撤）必须报 system_config。
		if eff.ResourceVersion > 1 || eff.RetentionEventTTLSec != store.DefaultRetentionEventTTLSec {
			source = eventRetentionSourceSystemConfig
		} else {
			source = eventRetentionSourceDefault
		}
	}

	effSec := eff.RetentionEventTTLSec
	// days 由**生效秒数**反算（不是 env 的天数）：两者在 env 与库不一致时正好不同，
	// 而那正是这条日志存在的理由。用浮点是因为 PUT 可以写任意秒数（如 3600），
	// 整数除法会把它显示成「0 天」而落在 configured 分支里，自相矛盾。
	days := float64(effSec) / 86400
	if effSec > 0 {
		slog.Info("event retention configured",
			"event", "server.retention.configured",
			"days", days,
			"events_retention_sec", effSec,
			"source", source,
			"est_bytes_per_event", 679.9,
			"est_bytes_per_event_1kb_payload", 1908.7,
			"note", "events 超过保留期会被分批删除（不可逆）；idem_key 去重窗口缩成保留期同长；auto_vacuum=0 → 文件是平台化而不是变小",
		)
		return
	}
	slog.Warn("event retention disabled: events are kept forever",
		"event", "server.retention.permanent",
		"days", 0,
		"events_retention_sec", effSec,
		"source", source,
		"est_bytes_per_event", 679.9,
		"note", "events 永久保留：磁盘会随写入量线性增长，必须自行做容量监控与告警（auto_vacuum=0，删了也不会还盘）",
		"hint", "0 = 永久保留。这个 0 来自 system_config（`source` 说明是运维 PUT 的还是本次 env 播的）；ANOTIFY_EVENT_RETENTION_DAYS 只在空库首次启动时播种，解析层把负数也归一到 0，所以「显式 0」与「配错成负数」在库里长得一样——请确认部署配置",
		"est_30d_bytes_at_38ev_per_sec_gib", 62.4,
	)
}
