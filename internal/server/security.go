package server

import (
	"log/slog"
	"net/http"
	"strings"
)

const (
	securityCSP               = "frame-ancestors 'none'; base-uri 'none'; form-action 'self'; object-src 'none'"
	securityPermissionsPolicy = "camera=(), microphone=(), geolocation=(), payment=()"
	securityReferrerPolicy    = "strict-origin-when-cross-origin"
	securityHSTS              = "max-age=31536000"
)

// securityHeaders 包在最外层以覆盖 404/429/静态/下载响应（#615）。
func securityHeaders(next http.Handler, hsts bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", securityReferrerPolicy)
		h.Set("X-Frame-Options", "DENY")
		h.Set("Content-Security-Policy", securityCSP)
		h.Set("Permissions-Policy", securityPermissionsPolicy)
		if hsts {
			h.Set("Strict-Transport-Security", securityHSTS)
		}
		next.ServeHTTP(w, r)
	})
}

func crossOriginGuard(next http.Handler, trustProxy bool) http.Handler {
	cp := http.NewCrossOriginProtection()
	cp.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		slog.Warn("cross-origin write rejected",
			"event", "security.cross_origin.rejected",
			"method", r.Method,
			"path", redactLogPath(r.URL.Path),
			"sec_fetch_site", r.Header.Get("Sec-Fetch-Site"),
			"origin", r.Header.Get("Origin"),
			"ip", clientIP(r, trustProxy),
		)
		writeErr(w, http.StatusForbidden, "跨站请求被拒绝")
	}))
	return cp.Handler(next)
}

// wrapHandler 是唯一请求包装链；顺序见 internal/server/AGENTS.md §3.9（#245 / #615）。
func wrapHandler(mux http.Handler, hsts, trustProxy bool, inflight *inflightTracker) http.Handler {
	return securityHeaders(gzipJSON(accessLog(trackInflight(crossOriginGuard(mux, trustProxy), inflight), trustProxy)), hsts)
}

func secureOrigin(origin string) bool {
	return strings.HasPrefix(strings.ToLower(origin), "https://")
}
