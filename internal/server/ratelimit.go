package server

import (
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 限速阈值常量（passkey-enroll 匿名端点）。
const (
	rlEnrollLookupPerMin   = 10 // 匿名 lookup/by-code：10/min/IP
	rlEnrollKnockPerMin    = 10 // 匿名敲门：10/min/IP
	rlEnrollCompletePerMin = 10 // 匿名 complete：10/min/IP

	// recovery-code 登录：高价值密钥，双维度限速（对齐 CLI create / enroll 量级）。
	rlRecoveryLoginIPPerMin   = 10 // 10/min/IP
	rlRecoveryLoginUserPerMin = 10 // 10/min/username（小写）

	// 密码登录（第二套登录模型）：与恢复码登录同一口径——它就是一条新的
	// "拿一串秘密换会话" 的匿名入口，撞库成本必须和恢复码持平。
	rlPasswordLoginIPPerMin   = 10 // 10/min/IP
	rlPasswordLoginUserPerMin = 10 // 10/min/username（小写）

	// 密码注册（第二套注册方式）：只做 IP 维，10/min/IP。
	//
	// 为什么没有 username 维：注册不是秘密猜测接口（密码是调用方自己选的，
	// 它不需要猜），username 维留给登录那两条路径。这里要拦的是“一台机器批量
	// 灌号”与“argon2 计算洪泛”——两条都是 IP 维能盖住、username 维盖不住的。
	rlPasswordRegisterPerMin = 10 // 10/min/IP

	rlStepUpPasswordIPPerMin   = 10
	rlStepUpPasswordUserPerMin = 10

	rlRegistrationStatusPerMin     = 120 // 120/min/IP
	rlWebAuthnRegisterPerMin       = 10  // 10/min/IP
	rlWebAuthnRegisterPerIPPerHour = 60  // 60/hour/IP
	rlWebAuthnLoginPerMin          = 10  // 10/min/IP
	rlWebAuthnLoginUserPerMin      = 10  // 10/min/username（小写）
)

// rateLimiters 是一套内存限速器：**每个 app 实例一份**（serverDeps.rl）。
//
// 曾经是包级变量，于是测试只能靠「记得重置」活命（resetXxxRateLimits 一堆补丁），
// 换来的失败形态是「先跑哪个用例决定后跑的结果」——同一包 -shuffle 必现。
// 收进实例后：生产一个进程一份（语义不变），测试每个 app 一份（天然隔离）。
type rateLimiters struct {
	enrollLookup   *fixedWindow
	enrollKnock    *fixedWindow
	enrollComplete *fixedWindow

	recoveryLoginIP   *fixedWindow
	recoveryLoginUser *fixedWindow

	passwordLoginIP   *fixedWindow
	passwordLoginUser *fixedWindow
	passwordRegister  *fixedWindow

	stepUpPasswordIP   *fixedWindow
	stepUpPasswordUser *fixedWindow

	registrationStatusIP *fixedWindow

	webAuthnRegisterIP     *fixedWindow
	webAuthnRegisterIPHour *fixedWindow
	webAuthnLoginIP        *fixedWindow
	webAuthnLoginUser      *fixedWindow

	// nil 表示该维度被显式关闭（配置为负数，见 configureHook）。
	hookIP    *fixedWindow
	hookToken *fixedWindow

	// trustProxy 决定 clientIP 是否读 X-Forwarded-For；随实例走（#947）。
	trustProxy bool

	create     *fixedWindow
	byCode     *fixedWindow
	byCodeIP   *fixedWindow
	denyByUser *fixedWindow
	qr         *fixedWindow

	readyz      *fixedWindow
	metrics     *fixedWindow
	runtimeDocs *fixedWindow
}

func newRateLimiters(cfg Config) *rateLimiters {
	perToken, perIP := cfg.hookRateLimits()
	rl := &rateLimiters{
		enrollLookup:   newFixedWindow(rlEnrollLookupPerMin, time.Minute),
		enrollKnock:    newFixedWindow(rlEnrollKnockPerMin, time.Minute),
		enrollComplete: newFixedWindow(rlEnrollCompletePerMin, time.Minute),

		recoveryLoginIP:   newFixedWindow(rlRecoveryLoginIPPerMin, time.Minute),
		recoveryLoginUser: newFixedWindow(rlRecoveryLoginUserPerMin, time.Minute),

		passwordLoginIP:   newFixedWindow(rlPasswordLoginIPPerMin, time.Minute),
		passwordLoginUser: newFixedWindow(rlPasswordLoginUserPerMin, time.Minute),
		passwordRegister:  newFixedWindow(rlPasswordRegisterPerMin, time.Minute),

		stepUpPasswordIP:   newFixedWindow(rlStepUpPasswordIPPerMin, time.Minute),
		stepUpPasswordUser: newFixedWindow(rlStepUpPasswordUserPerMin, time.Minute),

		registrationStatusIP: newFixedWindow(rlRegistrationStatusPerMin, time.Minute),

		webAuthnRegisterIP:     newFixedWindow(rlWebAuthnRegisterPerMin, time.Minute),
		webAuthnRegisterIPHour: newFixedWindow(rlWebAuthnRegisterPerIPPerHour, time.Hour),
		webAuthnLoginIP:        newFixedWindow(rlWebAuthnLoginPerMin, time.Minute),
		webAuthnLoginUser:      newFixedWindow(rlWebAuthnLoginUserPerMin, time.Minute),

		create:     newFixedWindow(rlCreatePerMin, time.Minute),
		byCode:     newFixedWindow(rlByCodePerMin, time.Minute),
		byCodeIP:   newFixedWindow(rlByCodeIPPerMin, time.Minute),
		denyByUser: newFixedWindow(rlDenyPerUserPerMin, time.Minute),
		qr:         newFixedWindow(rlQRPerMin, time.Minute),

		readyz:      newFixedWindow(rlReadyzPerMin, time.Minute),
		metrics:     newFixedWindow(rlMetricsPerMin, time.Minute),
		runtimeDocs: newFixedWindow(rlRuntimeDocsPerMin, time.Minute),

		trustProxy: cfg.TrustProxy,
	}
	rl.configureHook(perToken, perIP)
	return rl
}

// /v1/hooks/{token} 的默认限流额度（每分钟），可被 env 覆盖（见 Config.hookRateLimits）。
//
// 它是**唯一不需要登录的公开写端点**（token 即凭据），所以必须限流。两维（#245）：
// 只看 IP 会把「一个出口 IP + 批量告警」在第 61 条后全 429；只看 token 换个 token 就绕过。
// 两维都放行才算放行：600/min 够单通道批量回放，1200/min 给同 IP 多源留一倍余量。
const (
	defaultHookRatePerMin      = 600  // 每 token 每分钟（10 RPS）
	defaultHookRatePerIPPerMin = 1200 // 每 IP 每分钟（20 RPS）
)

// configureHook 按配置重建 hooks 入口的两个限速器。
//
// 由 NewApp（mux 接线）在启动时调用一次，测试直接调用来摆布局部额度。
// 传 <=0 表示**关闭该维度**（把对应包级变量置 nil，rateLimitedHook 会跳过它）——
// 这是显式运维选择，所以打一条 WARN 让它在日志里留痕。
//
// ⚠️ 接线约定：参数必须来自 Config.hookRateLimits()（它负责把 0/未填归宿成默认值），
// 不要直接传 Config.HookRatePerMin 原值 —— 未经 FromEnv 构造的 Config 字段是零值，
// 直接传会把两个维度一起关掉（把唯一的匿名写入口敞开）。
func (rl *rateLimiters) configureHook(perToken, perIP int) {
	rl.hookToken = hookWindowOrNil(perToken, "token", "ANOTIFY_HOOK_RATE_PER_MIN")
	rl.hookIP = hookWindowOrNil(perIP, "ip", "ANOTIFY_HOOK_RATE_PER_IP_PER_MIN")
}

// hookWindowOrNil 把额度换算成限速器；<=0 → nil（该维度关闭）。
func hookWindowOrNil(limit int, dimension, envKey string) *fixedWindow {
	if limit <= 0 {
		slog.Warn("hook rate limit disabled",
			"event", "ratelimit.disabled",
			"dimension", dimension,
			"env", envKey,
			"hint", "显式配置为非正数：该维度不再限流，只剩另一维兜底",
		)
		return nil
	}
	return newFixedWindow(limit, time.Minute)
}

// 限速阈值常量（见 cli-auth-plan §0）.
const (
	rlCreatePerMin      = 10 // 建会话：10/min/IP
	rlByCodePerMin      = 20 // by-code lookup：20/min/user
	rlByCodeIPPerMin    = 20 // by-code lookup：20/min/IP
	rlDenyPerUserPerMin = 10
	rlQRPerMin          = 30 // qr.txt：30/min/IP

	rlReadyzPerMin  = 600
	rlMetricsPerMin = 600

	rlRuntimeDocsPerMin = 600
)

// poll 的流程维度：CLI 授权与 Passkey 注册各一张节流表（#947）。
const (
	pollFlowCLI     = "cli"
	pollFlowPasskey = "passkey"

	defaultPollInterval = 2 * time.Second
)

// fixedWindow 是一个内存固定窗口限速器。
// key→count，窗口=1 分钟，惰性清理过期窗口。
type fixedWindow struct {
	mu      sync.Mutex
	window  time.Duration
	limit   int
	buckets map[string]*rlBucket
	// now 可替换：时间类用例注入假时钟就不用 sleep 赌（生产 = time.Now）。
	now func() time.Time
}

type rlBucket struct {
	count    int
	windowAt time.Time
}

func newFixedWindow(limit int, window time.Duration) *fixedWindow {
	return &fixedWindow{
		window:  window,
		limit:   limit,
		buckets: make(map[string]*rlBucket),
		now:     time.Now,
	}
}

// allowWithRetry 返回是否放行；放行时 ok=true（retryAfter=0），
// 拒绝时 ok=false 并给出**本窗口剩余时间**。
//
// 为什么要真实剩余时间：老实现硬编码 Retry-After: 60，窗口刚开就被拒的调用方
// 白等一整分钟（还会在窗口边界整齐地一起重试，形成脉冲）。
func (rl *fixedWindow) allowWithRetry(key string) (ok bool, retryAfter time.Duration) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	now := rl.now()
	b, exists := rl.buckets[key]
	if !exists || now.Sub(b.windowAt) >= rl.window {
		// 新窗口
		rl.buckets[key] = &rlBucket{count: 1, windowAt: now}
		// 惰性清理：窗口数超过 1024 时清理过期项
		if len(rl.buckets) > 1024 {
			rl.pruneLocked(now)
		}
		return true, 0
	}
	if b.count >= rl.limit {
		return false, rl.window - now.Sub(b.windowAt)
	}
	b.count++
	return true, 0
}

func (rl *fixedWindow) pruneLocked(now time.Time) {
	for k, b := range rl.buckets {
		if now.Sub(b.windowAt) >= rl.window {
			delete(rl.buckets, k)
		}
	}
}

// pollGuard 按「流程 + sessionId」记录上次 poll 时间，保证最小间隔；随 app 实例走（#947）。
type pollGuard struct {
	mu       sync.Mutex
	interval time.Duration
	last     map[string]time.Time
	// now 可替换：节流用例注入假时钟，不用 sleep 赌（生产 = time.Now）。
	now func() time.Time
}

func newPollGuard(interval time.Duration) *pollGuard {
	return &pollGuard{interval: interval, last: make(map[string]time.Time), now: time.Now}
}

// allow 返回是否允许本次 poll；被拒时同时给出还要等多久。
func (g *pollGuard) allow(flow, sessionID string) (bool, time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	key := flow + ":" + sessionID
	now := g.now()
	if t, ok := g.last[key]; ok {
		minInterval := time.Duration(float64(g.interval) * 0.8)
		if gap := now.Sub(t); gap < minInterval {
			return false, minInterval - gap
		}
	}
	g.last[key] = now
	if len(g.last) > 4096 {
		for k, t := range g.last {
			if now.Sub(t) > time.Minute {
				delete(g.last, k)
			}
		}
	}
	return true, 0
}

// clientIP 从请求提取客户端 IP：默认 RemoteAddr（去端口），仅当 trustProxy=true 时取
// X-Forwarded-For 的最右一段：nginx 的 `$proxy_add_x_forwarded_for` 把客户端自带的 XFF 留在
// 左端、在右端追加它实际看到的对端；左端可伪造，右端才是最近一层代理能背书的那一跳（#625）。
// 多级可信代理仍只认最后一跳；做不到让代理覆写该头就别开，接受「反代后共用额度」的限制。
//
// 这个开关直接决定「按 IP 限流」的强度，所以随实例走（rateLimiters.trustProxy）而不是包级。
func clientIP(r *http.Request, trustProxy bool) string {
	if trustProxy {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			for i := len(parts) - 1; i >= 0; i-- {
				if ip := strings.TrimSpace(parts[i]); ip != "" {
					return ip
				}
			}
		}
	}
	host := r.RemoteAddr
	if i := strings.LastIndex(host, ":"); i >= 0 {
		host = host[:i]
	}
	return host
}

func (rl *rateLimiters) clientIP(r *http.Request) string {
	return clientIP(r, rl.trustProxy)
}

// rateLimited 检查限速，超限则写 429 并返回 true（签名对 6 个调用点保持不变）。
func rateLimited(w http.ResponseWriter, rl *fixedWindow, key string) bool {
	if rl == nil { // 该维度被显式关闭
		return false
	}
	ok, retryAfter := rl.allowWithRetry(key)
	if ok {
		return false
	}
	writeRateLimited(w, "key", retryAfter, rl.window)
	return true
}

// anonAuthRouteLimit 是「匿名 /v1/auth/* 子路由 → 限流口径」的声明。
//
// 新增匿名子路由先在 anonAuthRouteLimits 登记，再在 handler 里调对应的闸门：
// TestWebAuthnAnonEndpoints_AreRateLimited 遍历表逐条打到 429，
// PerDimension 再逐维隔离（放宽其它维 + 大小写变体）——每一档都是断言过的额度，
// 不是文档。Go 1.22 的 ServeMux 不暴露已注册 pattern，枚举只能靠这张表。
type anonAuthRouteLimit struct {
	Route      string // authHandler.ServeHTTP 的 sub（路径去掉 /v1/auth/ 与尾斜杠）
	Method     string
	PerMinIP   int // IP 维：每分钟次数；0 = 没有该维度
	PerHourIP  int // IP 维：每小时次数；0 = 没有该维度
	PerMinUser int // username 维：每分钟次数；0 = 没有该维度
}

// anonAuthRouteLimits 是匿名 /v1/auth/* 子路由的限流声明表（见上面的类型注释）。
var anonAuthRouteLimits = []anonAuthRouteLimit{
	{Route: "register/options", Method: http.MethodPost, PerMinIP: rlWebAuthnRegisterPerMin, PerHourIP: rlWebAuthnRegisterPerIPPerHour},
	{Route: "register", Method: http.MethodPost, PerMinIP: rlWebAuthnRegisterPerMin, PerHourIP: rlWebAuthnRegisterPerIPPerHour},
	{Route: "login/options", Method: http.MethodPost, PerMinIP: rlWebAuthnLoginPerMin, PerMinUser: rlWebAuthnLoginUserPerMin},
	{Route: "login", Method: http.MethodPost, PerMinIP: rlWebAuthnLoginPerMin, PerMinUser: rlWebAuthnLoginUserPerMin},
}

// rateLimitedWebAuthnRegister 是匿名 Passkey 注册两跳共用的闸门：IP 维（分钟 + 小时）。
// 两跳都得闸：只闸 options 能反复打 finish 撞 argon2/恢复码，只闸 finish 则 challenge 表照样能被灌。
func (h *authHandler) rateLimitedWebAuthnRegister(w http.ResponseWriter, r *http.Request) bool {
	if rateLimited(w, h.rl.webAuthnRegisterIP, h.rl.clientIP(r)) {
		return true
	}
	return rateLimited(w, h.rl.webAuthnRegisterIPHour, h.rl.clientIP(r))
}

// rateLimitedWebAuthnLogin 是匿名 Passkey 登录两跳共用的闸门：IP 维 + username 维。
// username 为空（discoverable）时只走 IP 维；key 统一小写，大小写变体不能换额度。
func (h *authHandler) rateLimitedWebAuthnLogin(w http.ResponseWriter, r *http.Request, username string) bool {
	if rateLimited(w, h.rl.webAuthnLoginIP, h.rl.clientIP(r)) {
		return true
	}
	if username == "" {
		return false
	}
	return rateLimited(w, h.rl.webAuthnLoginUser, strings.ToLower(username))
}

// rateLimitedHook 是 POST /v1/hooks/{token} 的双维度限流入口：先 IP 维，再 token 维。
// 先判 IP 是因为 token 可轮换（「换 token 即绕过」是老实现的洞），且 IP 额度比 token 宽
// 一倍，正常多源同 IP 不会被误伤；反过来先判 token 没有额外收益。
func rateLimitedHook(w http.ResponseWriter, r *http.Request, rl *rateLimiters) bool {
	// IP 维：强度取决于 rateLimiters.trustProxy（见 clientIP）；开了 ANOTIFY_TRUST_PROXY 而没有
	// 会覆写该头的反代时假 IP 能绕过，此时真正的防线是下面的 token 维 —— 两维并存正是为此。
	if rl.hookIP != nil {
		if ok, retryAfter := rl.hookIP.allowWithRetry(rl.clientIP(r)); !ok {
			writeRateLimited(w, "hook:ip", retryAfter, rl.hookIP.window)
			return true
		}
	}
	if rl.hookToken != nil {
		// token 为空时不占用 token 维额度（否则所有空 token 请求共用一个桶，
		// 会被一个乱扫把后面正常的 404 也变成 429）。
		if token := r.PathValue("token"); token != "" {
			if ok, retryAfter := rl.hookToken.allowWithRetry(token); !ok {
				writeRateLimited(w, "hook:token", retryAfter, rl.hookToken.window)
				return true
			}
		}
	}
	return false
}

// writeRateLimited 写 429，并把「等多久 / 哪个维度」塞给最外层 accessLog。
// 日志只由 accessLog 写一行（#245：两端都写时 c=16 能刷出 75MB）；维度名只进日志，不进响应头。
// window 是该维度的窗口长度（`fixedWindow.window`）：Retry-After 的上界就是它。
func writeRateLimited(w http.ResponseWriter, scope string, retryAfter, window time.Duration) {
	secs := retryAfterSeconds(retryAfter, window)
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	if sw, ok := w.(*statusWriter); ok {
		sw.retryAfter = secs
		sw.rlScope = scope
	}
	writeErr(w, 429, "请求过于频繁，请稍后再试")
}

// retryAfterSeconds 把窗口剩余时长换算成 Retry-After 秒，并夹到 [1, 窗口长度]。
// 向上取整：剩余 0.2s 也要让调用方至少等 1s，否则立刻重试只会再吃一次 429。
// 上界是窗口长度而不是写死的 60（#618）：h.rl.webAuthnRegisterIPHour 是第一个 time.Hour
// 窗口，写死 60 会把「还要等 3599s」说成「等 60s」，客户端就 60s 一轮地吃 429。
func retryAfterSeconds(d, window time.Duration) int {
	secs := int(math.Ceil(d.Seconds()))
	if secs < 1 {
		return 1
	}
	maxSecs := int(math.Ceil(window.Seconds()))
	if maxSecs < 1 {
		maxSecs = 1
	}
	if secs > maxSecs {
		return maxSecs
	}
	return secs
}
