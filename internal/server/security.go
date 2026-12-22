package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/authn"
	"github.com/zzjcool/anotify/internal/store"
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
		writeAuthFailure(w, http.StatusForbidden, "跨站请求被拒绝")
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

func writeAuthFailure(w http.ResponseWriter, code int, message string) {
	writeErr(w, code, message)
}

func writeAuthzFailure(w http.ResponseWriter, err error) {
	code := http.StatusForbidden
	message := "权限不足"
	var ae *apiError
	if errors.As(err, &ae) {
		code = ae.Code
		message = ae.Message
	}
	writeAuthFailure(w, code, message)
}

type CredentialProvider interface {
	ResolvePrincipal(ctx context.Context, r *http.Request) (*Principal, error)
}

type credentialChain struct {
	db        *store.DB
	sessions  func(http.Handler) http.Handler
	keys      *auth.KeyManager
	providers []CredentialProvider
}

func newCredentialChain(db *store.DB, sessions func(http.Handler) http.Handler, keys *auth.KeyManager, providers ...CredentialProvider) *credentialChain {
	return &credentialChain{db: db, sessions: sessions, keys: keys, providers: providers}
}

func (c *credentialChain) Require(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if peer, present, err := auth.LocalPeerFromContext(r.Context()); present {
			if err != nil {
				writeAuthFailure(w, http.StatusUnauthorized, "未登录")
				return
			}
			p := localPrincipalFromPeer(peer)
			if err := authorizePrincipalAtEdge(r.Context(), c.db, p, r); err != nil {
				writeAuthzFailure(w, err)
				return
			}
			ctx := ensureAuthIdentity(r.Context(), p)
			next.ServeHTTP(w, r.WithContext(withPrincipal(ctx, p)))
			return
		}
		if p := principalFromContext(r.Context()); p != nil {
			if err := authorizePrincipalAtEdge(r.Context(), c.db, p, r); err != nil {
				writeAuthzFailure(w, err)
				return
			}
			ctx := ensureAuthIdentity(r.Context(), p)
			next.ServeHTTP(w, r.WithContext(withPrincipal(ctx, p)))
			return
		}
		if ap := authPrincipalFromContext(r.Context()); ap != nil {
			p := serverPrincipalFromAuth(ap)
			if err := authorizePrincipalAtEdge(r.Context(), c.db, p, r); err != nil {
				writeAuthzFailure(w, err)
				return
			}
			ctx := withPrincipal(r.Context(), p)
			if p.Kind == PrincipalSession && p.UserID != "" {
				ctx = auth.WithUserID(ctx, p.UserID)
			}
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}
		if _, err := r.Cookie(auth.SessionCookieName); err == nil {
			if c.sessions == nil {
				writeAuthFailure(w, http.StatusUnauthorized, "未登录")
				return
			}
			c.sessions(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if ap := authPrincipalFromContext(r.Context()); ap != nil && ap.Kind == auth.PrincipalSession && ap.UserID != "" {
					p := serverPrincipalFromAuth(ap)
					if err := authorizePrincipalAtEdge(r.Context(), c.db, p, r); err != nil {
						writeAuthzFailure(w, err)
						return
					}
					next.ServeHTTP(w, r.WithContext(withPrincipal(r.Context(), p)))
					return
				}
				uid := auth.UserIDFromContext(r.Context())
				if uid == "" {
					writeAuthFailure(w, http.StatusUnauthorized, "未登录")
					return
				}
				p := sessionPrincipalForUserID(uid)
				if err := authorizePrincipalAtEdge(r.Context(), c.db, p, r); err != nil {
					writeAuthzFailure(w, err)
					return
				}
				next.ServeHTTP(w, r.WithContext(withPrincipal(r.Context(), p)))
			})).ServeHTTP(w, r)
			return
		}
		if tok := authn.BearerToken(r.Header.Get("Authorization")); tok != "" {
			p, ok := c.bearerPrincipal(r, tok)
			if !ok {
				writeAuthFailure(w, http.StatusUnauthorized, auth.ErrUnauthorized.Error())
				return
			}
			if err := authorizePrincipalAtEdge(r.Context(), c.db, p, r); err != nil {
				writeAuthzFailure(w, err)
				return
			}
			ctx := ensureAuthIdentity(r.Context(), p)
			next.ServeHTTP(w, r.WithContext(withPrincipal(ctx, p)))
			return
		}
		writeAuthFailure(w, http.StatusUnauthorized, "未登录")
	})
}

func (c *credentialChain) bearerPrincipal(r *http.Request, tok string) (*Principal, bool) {
	if c.keys != nil {
		uid, scopes, err := c.keys.ValidateKey(tok)
		if err == nil {
			return &Principal{
				Kind:       PrincipalSession,
				UserID:     uid,
				Scopes:     append([]string(nil), scopes...),
				Credential: principalCredentialAPIKey,
			}, true
		}
	}
	for _, provider := range c.providers {
		if provider == nil {
			continue
		}
		p, err := provider.ResolvePrincipal(r.Context(), r)
		if err != nil || p == nil {
			continue
		}
		return normalizePrincipal(p), true
	}
	return nil, false
}

func (c *credentialChain) AdminMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if principalFromContext(r.Context()) == nil {
			writeAuthFailure(w, http.StatusUnauthorized, "未登录")
			return
		}
		if code, msg := authorizeAdmin(r.Context(), c.db); code != 0 {
			writeAuthFailure(w, code, msg)
			return
		}
		next.ServeHTTP(w, r)
	})
}
