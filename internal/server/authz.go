package server

import (
	"context"
	"net/http"
	"strings"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/store"
)

type PrincipalKind string

const (
	PrincipalLocal              PrincipalKind = "local"
	PrincipalSession            PrincipalKind = "session"
	PrincipalNodeServiceAccount PrincipalKind = "node_service_account"
	PrincipalExternal           PrincipalKind = "external"
)

const (
	principalScopeConsoleRead  = "console:read"
	principalScopeConsoleWrite = "console:write"
	principalScopeAdmin        = "admin"

	principalCredentialSession  = "session"
	principalCredentialAPIKey   = "api_key"
	principalCredentialLocal    = "local"
	principalCredentialNodeSA   = "node_service_account"
	principalCredentialExternal = "external"
)

type Principal struct {
	Kind              PrincipalKind
	UserID            string
	NodeID            string
	ServiceAccountID  string
	LocalUID          string
	Scopes            []string
	AllowedNamespaces []string
	Credential        string
}

type principalContextKey struct{}

func withPrincipal(ctx context.Context, p *Principal) context.Context {
	return context.WithValue(ctx, principalContextKey{}, p)
}

func principalFromContext(ctx context.Context) *Principal {
	if ctx == nil {
		return nil
	}
	p, _ := ctx.Value(principalContextKey{}).(*Principal)
	return p
}

func (p *Principal) hasScope(scope string) bool {
	if p == nil {
		return false
	}
	for _, s := range p.Scopes {
		if s == scope {
			return true
		}
	}
	return false
}

func (p *Principal) isSessionCookie() bool {
	return p != nil && p.Kind == PrincipalSession && p.Credential == principalCredentialSession
}

func scopesForRole(role string) []string {
	scopes := []string{principalScopeConsoleRead, principalScopeConsoleWrite}
	if role == store.RoleAdmin {
		scopes = append(scopes, principalScopeAdmin)
	}
	return scopes
}

func sessionPrincipalForUser(u *store.User) *Principal {
	return &Principal{
		Kind:       PrincipalSession,
		UserID:     u.ID,
		Scopes:     scopesForRole(u.Role),
		Credential: principalCredentialSession,
	}
}

type authzRequirement int

const (
	authzRead authzRequirement = iota + 1
	authzWrite
	authzAdmin
)

func authzRequirementFor(method, path string) authzRequirement {
	if path == "/v1/admin" || strings.HasPrefix(path, "/v1/admin/") {
		return authzAdmin
	}
	if path == "/v1/system/config" || path == "/v1/system/yaml" {
		return authzAdmin
	}
	if method == http.MethodPut || method == http.MethodDelete {
		if isNamespaceSecretItemPath(path) {
			return authzAdmin
		}
	}
	switch method {
	case http.MethodGet, http.MethodHead:
		return authzRead
	default:
		return authzWrite
	}
}

func (p *Principal) satisfies(req authzRequirement) bool {
	switch req {
	case authzRead:
		return p.hasScope(principalScopeConsoleRead)
	case authzWrite:
		return p.hasScope(principalScopeConsoleWrite)
	case authzAdmin:
		return p.hasScope(principalScopeAdmin) && (p.Kind == PrincipalLocal || p.isSessionCookie())
	default:
		return false
	}
}

func splitAPIPath(path string) []string {
	trimmed := strings.Trim(path, "/")
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "/")
}

func isNamespaceSecretItemPath(path string) bool {
	segs := splitAPIPath(path)
	return len(segs) == 5 &&
		segs[0] == "v1" && segs[1] == "namespaces" &&
		segs[3] == "secrets" && segs[4] != ""
}

func nodeServiceAccountRouteAllowed(method, path string) bool {
	segs := splitAPIPath(path)
	if len(segs) < 2 || segs[0] != "v1" {
		return false
	}
	switch segs[1] {
	case "admin", "auth", "keys", "cli-auth", "passkey-enroll", "system":
		return false
	}
	isRead := method == http.MethodGet || method == http.MethodHead
	if isRead {
		if segs[1] == "nodes" {
			return true
		}
		if len(segs) == 2 {
			switch segs[1] {
			case "stats", "orphans", "capability-templates":
				return true
			}
			return false
		}
		if segs[1] == "namespaces" {
			return len(segs) >= 3 && segs[2] != "" && segs[2] != "*"
		}
		return false
	}
	if len(segs) >= 4 && segs[1] == "namespaces" {
		ns := segs[2]
		if ns == "" || ns == "*" {
			return false
		}
		if segs[3] == "secrets" {
			return false
		}
		if len(segs) == 4 && (segs[3] == "config" || segs[3] == "yaml") {
			return false
		}
		return true
	}
	return false
}

func principalAllowsResolvedNamespace(p *Principal, ns *store.Namespace) bool {
	if p == nil || p.Kind != PrincipalNodeServiceAccount {
		return true
	}
	if ns == nil || len(p.AllowedNamespaces) == 0 {
		return false
	}
	for _, allowed := range p.AllowedNamespaces {
		if allowed == "" || allowed == "*" {
			continue
		}
		if allowed == ns.ID || allowed == ns.Slug {
			return true
		}
	}
	return false
}

func principalNamespaceAllowed(ctx context.Context, db *store.DB, p *Principal, raw string) bool {
	if p == nil || p.Kind != PrincipalNodeServiceAccount {
		return true
	}
	if raw == "" || raw == "*" || len(p.AllowedNamespaces) == 0 {
		return false
	}
	for _, allowed := range p.AllowedNamespaces {
		if allowed == "" || allowed == "*" {
			continue
		}
		if allowed == raw {
			return true
		}
	}
	if db == nil {
		return false
	}
	ns, err := namespaceBySlugOrIDOn(ctx, db, raw)
	if err != nil {
		return false
	}
	return principalAllowsResolvedNamespace(p, ns)
}

func authorizePrincipalRequest(ctx context.Context, db *store.DB, p *Principal, r *http.Request) error {
	if p == nil {
		return errStatus(http.StatusUnauthorized, reasonUnauthorized, "未登录")
	}
	switch p.Kind {
	case PrincipalLocal, PrincipalSession, PrincipalNodeServiceAccount:
		if p.Kind == PrincipalLocal && p.Credential == "" {
			p.Credential = principalCredentialLocal
		}
	case PrincipalExternal:
		return errStatus(http.StatusForbidden, reasonForbidden, auth.ErrForbidden.Error())
	default:
		return errStatus(http.StatusForbidden, reasonForbidden, auth.ErrForbidden.Error())
	}
	if !p.satisfies(authzRequirementFor(r.Method, r.URL.Path)) {
		return errStatus(http.StatusForbidden, reasonForbidden, auth.ErrForbidden.Error())
	}
	if p.Kind != PrincipalNodeServiceAccount {
		return nil
	}
	if !nodeServiceAccountRouteAllowed(r.Method, r.URL.Path) {
		return errStatus(http.StatusForbidden, reasonForbidden, auth.ErrForbidden.Error())
	}
	segs := splitAPIPath(r.URL.Path)
	if len(segs) >= 3 && segs[0] == "v1" && segs[1] == "namespaces" {
		if !principalNamespaceAllowed(ctx, db, p, segs[2]) {
			return errStatus(http.StatusForbidden, reasonForbidden, auth.ErrForbidden.Error())
		}
	}
	return nil
}

func authorizeAdmin(ctx context.Context, db *store.DB) (int, string) {
	p := principalFromContext(ctx)
	if p == nil || p.isSessionCookie() {
		return auth.RequireAdmin(ctx, db)
	}
	if p.Kind == PrincipalLocal && p.hasScope(principalScopeAdmin) {
		return 0, ""
	}
	return http.StatusForbidden, "需要管理员权限"
}
