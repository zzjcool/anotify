package auth

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/zzjcool/anotify/internal/store"
)

// RequireAdmin 是「是不是超管」的唯一判据：放行返回 (0, "")，否则返回 (HTTP 状态码, 面向用户的文案)。
func RequireAdmin(ctx context.Context, db *store.DB) (int, string) {
	p := PrincipalFromContext(ctx)
	if p == nil {
		return http.StatusUnauthorized, "未登录"
	}
	switch p.Kind {
	case PrincipalLocal:
		if p.CanAdmin() {
			return 0, ""
		}
		slog.Warn("admin check: forbidden",
			"event", "auth.admin.forbidden",
			"actor", AuditActor(ctx),
			"kind", string(p.Kind),
		)
		return http.StatusForbidden, "需要管理员权限"
	case PrincipalSession:
		uid := p.UserID
		if uid == "" {
			return http.StatusUnauthorized, "未登录"
		}
		u, err := db.GetUserByID(uid)
		if err != nil || u == nil {
			slog.Warn("admin check: user not found",
				"event", "auth.admin.user_missing",
				"user_id", uid,
				"actor", AuditActor(ctx),
			)
			return http.StatusUnauthorized, "用户不存在"
		}
		if u.Disabled {
			slog.Warn("admin check: user disabled",
				"event", "auth.admin.disabled",
				"user_id", uid,
				"actor", AuditActor(ctx),
			)
			return http.StatusUnauthorized, "账户已被禁用"
		}
		if u.Role != store.RoleAdmin {
			slog.Warn("admin check: forbidden",
				"event", "auth.admin.forbidden",
				"user_id", uid,
				"role", u.Role,
				"actor", AuditActor(ctx),
			)
			return http.StatusForbidden, "需要管理员权限"
		}
		return 0, ""
	case PrincipalNodeServiceAccount:
		slog.Warn("admin check: forbidden",
			"event", "auth.admin.forbidden",
			"actor", AuditActor(ctx),
			"kind", string(p.Kind),
		)
		return http.StatusForbidden, "需要管理员权限"
	default:
		slog.Warn("admin check: forbidden",
			"event", "auth.admin.forbidden",
			"actor", AuditActor(ctx),
			"kind", string(p.Kind),
		)
		return http.StatusForbidden, "需要管理员权限"
	}
}

// AdminMiddleware 把 RequireAdmin 套成中间件：必须排在 SessionMiddleware 之后。
func (s *Service) AdminMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if code, message := RequireAdmin(r.Context(), s.db); code != 0 {
			writeAuthError(w, code, message)
			return
		}
		next.ServeHTTP(w, r)
	})
}
