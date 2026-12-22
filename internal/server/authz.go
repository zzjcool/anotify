package server

import (
	"context"
	"net/http"
	"strconv"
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
	Kind               PrincipalKind
	UserID             string
	NodeID             string
	NodeName           string
	ServiceAccountID   string
	ServiceAccountName string
	LocalUID           string
	LocalGID           string
	Scopes             []string
	AllowedNamespaces  []string
	Credential         string
}

type principalContextKey struct{}

func normalizePrincipal(p *Principal) *Principal {
	if p == nil {
		return nil
	}
	cp := *p
	cp.Scopes = append([]string(nil), p.Scopes...)
	cp.AllowedNamespaces = append([]string(nil), p.AllowedNamespaces...)
	if cp.Kind == PrincipalLocal && len(cp.Scopes) == 0 {
		cp.Scopes = scopesForRole(store.RoleAdmin)
	}
	if cp.Credential == "" {
		switch cp.Kind {
		case PrincipalLocal:
			cp.Credential = principalCredentialLocal
		case PrincipalNodeServiceAccount:
			cp.Credential = principalCredentialNodeSA
		case PrincipalExternal:
			cp.Credential = principalCredentialExternal
		}
	}
	return &cp
}

func withPrincipal(ctx context.Context, p *Principal) context.Context {
	return context.WithValue(ctx, principalContextKey{}, normalizePrincipal(p))
}

func principalFromContext(ctx context.Context) *Principal {
	if ctx == nil {
		return nil
	}
	p, _ := ctx.Value(principalContextKey{}).(*Principal)
	return p
}

func serverPrincipalFromAuth(p *auth.Principal) *Principal {
	if p == nil {
		return nil
	}
	cred := ""
	switch p.Kind {
	case auth.PrincipalLocal:
		cred = principalCredentialLocal
	case auth.PrincipalNodeServiceAccount:
		cred = principalCredentialNodeSA
	case auth.PrincipalExternal:
		cred = principalCredentialExternal
	case auth.PrincipalSession:
		cred = principalCredentialSession
	}
	localGID := ""
	if p.Kind == auth.PrincipalLocal {
		localGID = strconv.FormatUint(uint64(p.LocalGID), 10)
	}
	return &Principal{
		Kind:               PrincipalKind(p.Kind),
		UserID:             p.UserID,
		NodeID:             p.NodeID,
		NodeName:           p.NodeName,
		ServiceAccountID:   p.ServiceAccountID,
		ServiceAccountName: p.ServiceAccountName,
		LocalUID:           strconv.FormatUint(uint64(p.LocalUID), 10),
		LocalGID:           localGID,
		Scopes:             append([]string(nil), p.Scopes...),
		AllowedNamespaces:  append([]string(nil), p.AllowedNamespaces...),
		Credential:         cred,
	}
}

func authPrincipalFromContext(ctx context.Context) *auth.Principal {
	if ctx == nil {
		return nil
	}
	p := auth.PrincipalFromContext(ctx)
	if p == nil {
		return nil
	}
	if p.Kind == auth.PrincipalSession && len(p.Scopes) == 0 {
		return nil
	}
	return p
}

func ensureAuthIdentity(ctx context.Context, p *Principal) context.Context {
	np := normalizePrincipal(p)
	if np == nil {
		return ctx
	}
	switch np.Kind {
	case PrincipalLocal:
		if uid, err := strconv.ParseUint(np.LocalUID, 10, 32); err == nil {
			var gid uint64
			if np.LocalGID != "" {
				if parsed, gerr := strconv.ParseUint(np.LocalGID, 10, 32); gerr == nil {
					gid = parsed
				}
			}
			return auth.WithPrincipal(ctx, &auth.Principal{
				Kind:     auth.PrincipalLocal,
				LocalUID: uint32(uid),
				LocalGID: uint32(gid),
				Scopes:   append([]string(nil), np.Scopes...),
			})
		}
		return auth.WithUserID(ctx, principalActorFrom(np))
	case PrincipalNodeServiceAccount:
		return auth.WithPrincipal(ctx, &auth.Principal{
			Kind:               auth.PrincipalNodeServiceAccount,
			NodeID:             np.NodeID,
			NodeName:           np.NodeName,
			ServiceAccountID:   np.ServiceAccountID,
			ServiceAccountName: np.ServiceAccountName,
			Scopes:             append([]string(nil), np.Scopes...),
			AllowedNamespaces:  append([]string(nil), np.AllowedNamespaces...),
		})
	case PrincipalSession:
		if np.UserID != "" {
			ctx = auth.WithPrincipal(ctx, &auth.Principal{
				Kind:   auth.PrincipalSession,
				UserID: np.UserID,
				Scopes: append([]string(nil), np.Scopes...),
			})
			ctx = auth.WithUserID(ctx, np.UserID)
		}
	}
	return ctx
}

func localPrincipalFromPeer(peer auth.LocalPeer) *Principal {
	return &Principal{
		Kind:       PrincipalLocal,
		LocalUID:   strconv.FormatUint(uint64(peer.UID), 10),
		LocalGID:   strconv.FormatUint(uint64(peer.GID), 10),
		Scopes:     scopesForRole(store.RoleAdmin),
		Credential: principalCredentialLocal,
	}
}

func principalActorFrom(p *Principal) string {
	if p == nil {
		return ""
	}
	switch p.Kind {
	case PrincipalSession:
		return p.UserID
	case PrincipalLocal:
		if p.LocalUID != "" {
			return "local:" + p.LocalUID
		}
		return "local"
	case PrincipalNodeServiceAccount:
		node := p.NodeName
		if node == "" {
			node = p.NodeID
		}
		account := p.ServiceAccountName
		if account == "" {
			account = p.ServiceAccountID
		}
		if node != "" && account != "" {
			return "node:" + node + "/" + account
		}
		if account != "" {
			return "node:" + account
		}
		if node != "" {
			return "node:" + node
		}
	}
	return ""
}

func requestActor(ctx context.Context) string {
	if p := principalFromContext(ctx); p != nil {
		if actor := principalActorFrom(p); actor != "" {
			return actor
		}
	}
	return auth.UserIDFromContext(ctx)
}

func requestUserID(ctx context.Context) string {
	if p := principalFromContext(ctx); p != nil {
		switch p.Kind {
		case PrincipalSession:
			if p.UserID != "" {
				return p.UserID
			}
		case PrincipalLocal:
			if actor := principalActorFrom(p); actor != "" {
				return actor
			}
		case PrincipalNodeServiceAccount:
			if p.ServiceAccountID != "" {
				return p.ServiceAccountID
			}
			if p.NodeID != "" {
				return p.NodeID
			}
		}
	}
	return auth.UserIDFromContext(ctx)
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

func sessionPrincipalForUserID(userID string) *Principal {
	return &Principal{
		Kind:       PrincipalSession,
		UserID:     userID,
		Scopes:     []string{principalScopeConsoleRead, principalScopeConsoleWrite},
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

func validatePrincipal(p *Principal) error {
	if p == nil {
		return errStatus(http.StatusUnauthorized, reasonUnauthorized, "未登录")
	}
	switch p.Kind {
	case PrincipalLocal, PrincipalSession, PrincipalNodeServiceAccount:
		return nil
	default:
		return errStatus(http.StatusForbidden, reasonForbidden, auth.ErrForbidden.Error())
	}
}

func enforcePrincipalNamespace(ctx context.Context, db *store.DB, p *Principal, r *http.Request) error {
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

func authorizePrincipalRequest(ctx context.Context, db *store.DB, p *Principal, r *http.Request) error {
	p = normalizePrincipal(p)
	if err := validatePrincipal(p); err != nil {
		return err
	}
	if !p.satisfies(authzRequirementFor(r.Method, r.URL.Path)) {
		return errStatus(http.StatusForbidden, reasonForbidden, auth.ErrForbidden.Error())
	}
	return enforcePrincipalNamespace(ctx, db, p, r)
}

func authorizePrincipalAtEdge(ctx context.Context, db *store.DB, p *Principal, r *http.Request) error {
	p = normalizePrincipal(p)
	if err := validatePrincipal(p); err != nil {
		return err
	}
	req := authzRequirementFor(r.Method, r.URL.Path)
	if req == authzAdmin {
		if p.Kind == PrincipalNodeServiceAccount && (r.URL.Path == "/v1/admin" || strings.HasPrefix(r.URL.Path, "/v1/admin/")) {
			return errStatus(http.StatusForbidden, reasonForbidden, auth.ErrForbidden.Error())
		}
		return nil
	}
	if !p.satisfies(req) {
		return errStatus(http.StatusForbidden, reasonForbidden, auth.ErrForbidden.Error())
	}
	return enforcePrincipalNamespace(ctx, db, p, r)
}

func authorizeAdmin(ctx context.Context, db *store.DB) (int, string) {
	p := normalizePrincipal(principalFromContext(ctx))
	if p == nil || p.isSessionCookie() {
		return auth.RequireAdmin(ctx, db)
	}
	if p.Kind == PrincipalLocal && p.hasScope(principalScopeAdmin) {
		return 0, ""
	}
	return http.StatusForbidden, "需要管理员权限"
}

func ensureLocalPrincipalUser(ctx context.Context, db *store.DB, p *Principal) (string, error) {
	uid := principalActorFrom(p)
	if db == nil || uid == "" {
		return uid, nil
	}
	if u, err := db.GetUserByID(uid); err == nil && u != nil {
		return uid, nil
	}
	if _, err := db.InsertUser(ctx, uid, uid, uid); err != nil {
		if u, gerr := db.GetUserByID(uid); gerr == nil && u != nil {
			return uid, nil
		}
		return "", err
	}
	if _, err := db.UpdateUserRole(ctx, uid, store.RoleAdmin); err != nil {
		return "", err
	}
	return uid, nil
}
