package server

import (
	"log/slog"
	"net/http"
	"strings"
)

// 浏览器侧纵深防御（#615）。
//
// 三层，各自独立，**不是同一件事的三种写法**：
//
//	securityHeaders  —— 所有响应（静态页 / API / 404 / 429 / 产物下载）都带安全头；
//	crossOriginGuard —— 非安全方法（POST/PUT/PATCH/DELETE）的跨站校验（CSRF）；
//	readJSON         —— handler 级 Content-Type 校验（handlers.go）。
//
// 为什么叠三层：任何一层都可能被绕过（浏览器差异、代理改写、新 handler 忘了走
// readJSON），另外两层仍在。单独看每一层都「不是马上可利用的漏洞」，合起来才是
// 出现一次 XSS / 同站被攻破的子域时决定损失大小的那一层。
//
// 本轮刻意**不**上强制 CSP（script-src / style-src）：23 个页面里还有 25 处内联
// <script>、21 处 on*= 属性，直接上会当场打坏页面。这里只上「不影响现有页面」的
// 那几条 CSP 指令（frame-ancestors / base-uri / form-action / object-src），把
// script-src 收紧留给「内联脚本迁出」那一步（issue #615 第 4 步）。

const (
	// securityCSP 只含**不依赖页面改造**的指令：
	//
	//   frame-ancestors 'none' —— cli-auth.html / passkey-enroll.html 是「一键授权」
	//     页，被透明 iframe 覆盖后一次点击就把 API key / 新设备交出去；
	//   base-uri 'none'        —— 禁止 <base> 改写到别的源（注入点的放大器）；
	//   form-action 'self'     —— 表单只能提交回本站（跨站表单提交直接失效）；
	//   object-src 'none'      —— 禁掉 <object>/<embed> 这类老式插件面。
	securityCSP = "frame-ancestors 'none'; base-uri 'none'; form-action 'self'; object-src 'none'"

	// securityPermissionsPolicy 关掉本仓完全没用的能力。注意**不要**写
	// publickey-credentials-get=()/camera=()：WebAuthn 是登录主路径，关掉它等于
	// 关掉登录（这也正是「权限策略必须是白名单式显式声明」的原因）。
	securityPermissionsPolicy = "camera=(), microphone=(), geolocation=(), payment=()"

	// strict-origin-when-cross-origin：跨源只送 origin（不送路径与 query），
	// 同源仍送完整 URL（站内跳转/前端路由不受影响）。
	//
	// 为什么要设：`?msg=`、`?s=<sessionId>`、`/v1/hooks/<token>` 这类带标识符的
	// URL 在没有策略时会把完整查询串随外链 Referer 外送。
	securityReferrerPolicy = "strict-origin-when-cross-origin"

	// HSTS 只在 HTTPS 部署加（HSTS 上的 http:// 会被浏览器强制升级，明文部署加了
	// 等于把站点打死）。不带 includeSubDomains：兄弟子域不归本服务管。
	securityHSTS = "max-age=31536000"
)

// securityHeaders 给**每一条**响应加安全头。
//
// 必须是最外层：handler 一旦 WriteHeader，头就定局了（statusWriter 只认第一次，
// gzipResponseWriter 也是延迟 commit 但同样不可回头）。包在 gzip/accessLog 外侧
// 才能保证 404（静态兜底）、429（限流）、octet-stream（产物下载）都带上。
//
// hsts 由调用方按「RP_ORIGIN 是不是 https」决定 —— 本进程不终结 TLS（反代做），
// 所以不能靠 r.TLS 判断。
func securityHeaders(next http.Handler, hsts bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		// 静态资源的 Content-Type 由扩展名表钉死（static.go），但下载/内容通道是
		// 用户可控字节；nosniff 让「声明的类型」对浏览器有约束力。
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", securityReferrerPolicy)
		// X-Frame-Options 与 frame-ancestors 并存是为兼容：老浏览器只认前者，
		// 现代浏览器按 CSP 判。两者都写不会冲突（都以「拒绝」为准）。
		h.Set("X-Frame-Options", "DENY")
		h.Set("Content-Security-Policy", securityCSP)
		h.Set("Permissions-Policy", securityPermissionsPolicy)
		if hsts {
			h.Set("Strict-Transport-Security", securityHSTS)
		}
		next.ServeHTTP(w, r)
	})
}

// crossOriginGuard 拒绝跨站的**非安全方法**（CSRF 纵深防御）。
//
// 用标准库 http.CrossOriginProtection（Go 1.25）而不是自己比 Origin：
//
//   - Sec-Fetch-Site 优先（浏览器自 2023 起都发），缺失时回退比较 Origin 与 Host；
//   - GET/HEAD/OPTIONS 恒放行；
//   - **没有浏览器头的请求放行** —— CLI / curl / CI / anode / webhook 调用方不受影响
//     （这是「不能只靠 Cookie 鉴权」的关键：hooks 与 Bearer 入口本来就不带 Cookie）；
//   - same-site（同站兄弟子域）也被拒：SameSite=Lax 只按注册域算站，同站子域被攻破
//     时它一点忙都帮不上。
//
// 为什么不做成「按路由白名单」：白名单是一条会过期的清单，漏一条就是漏一个入口；
// 标准库的判据是「跨站就拒」，新端点自动受保护（本仓唯一的例外面是不带浏览器头的
// 机器调用方，而它们本来就通过）。
func crossOriginGuard(next http.Handler) http.Handler {
	cp := http.NewCrossOriginProtection()
	// 默认拒答是 text/plain 的 "cross-origin request"。本仓错误体统一 {"error":...}
	// （writeErr），客户端按 JSON 解析错误；这里保持一份口径，并留一条 WARN 审计行
	// —— 403 在访问日志里只有状态码，没有「为什么被判跨站」（Origin/Sec-Fetch-Site）。
	cp.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		slog.Warn("cross-origin write rejected",
			"event", "security.cross_origin.rejected",
			"method", r.Method,
			"path", r.URL.Path,
			"sec_fetch_site", r.Header.Get("Sec-Fetch-Site"),
			"origin", r.Header.Get("Origin"),
			"ip", clientIP(r),
		)
		writeErr(w, http.StatusForbidden, "跨站请求被拒绝")
	}))
	return cp.Handler(next)
}

// wrapHandler 是生产请求链的**唯一**装配点（NewApp 与测试夹具共用）。
//
// 顺序有语义，别重排：
//
//	安全头（最外，任何响应都带）
//	  → gzipJSON（只在 gzip 在 accessLog **外侧**时才保住 #245 的 *statusWriter 断言，
//	    见 NewApp 末尾那段长注释；它只影响 GET/HEAD 的 /v1/）
//	    → accessLog（记状态码/延迟；被 crossOriginGuard 拒的 403 也要记）
//	      → crossOriginGuard（CSRF：在 mux 之前，超集覆盖所有路由）
//	        → mux
func wrapHandler(mux http.Handler, hsts bool) http.Handler {
	return securityHeaders(gzipJSON(accessLog(crossOriginGuard(mux))), hsts)
}

// secureOrigin 报告 RP_ORIGIN 是否 https。SecureCookie（auth.Config）与 HSTS 用同一判据：
// 两处若各写一份前缀比较，迟早出现「Cookie 上了 Secure、HSTS 没上」这类半截状态。
func secureOrigin(origin string) bool {
	return strings.HasPrefix(strings.ToLower(origin), "https://")
}
