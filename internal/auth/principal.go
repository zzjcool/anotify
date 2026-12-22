package auth

import (
	"context"
	"strconv"

	"github.com/zzjcool/anotify/internal/store"
)

type PrincipalKind string

const (
	PrincipalLocal              PrincipalKind = "local"
	PrincipalSession            PrincipalKind = "session"
	PrincipalNodeServiceAccount PrincipalKind = "node_service_account"
	PrincipalExternal           PrincipalKind = "external"
)

type Principal struct {
	Kind               PrincipalKind
	UserID             string
	Username           string
	SessionStart       int64
	NodeID             string
	NodeName           string
	ServiceAccountID   string
	ServiceAccountName string
	LocalUID           uint32
	LocalGID           uint32
	Scopes             []string
	AllowedNamespaces  []string
}

const ctxPrincipal ctxKey = "anotify.principal"

func WithPrincipal(ctx context.Context, p *Principal) context.Context {
	return context.WithValue(ctx, ctxPrincipal, clonePrincipal(p))
}

func PrincipalFromContext(ctx context.Context) *Principal {
	if p, ok := ctx.Value(ctxPrincipal).(*Principal); ok && p != nil {
		return p
	}
	if v, ok := ctx.Value(ctxUserID).(string); ok && v != "" {
		return &Principal{Kind: PrincipalSession, UserID: v}
	}
	return nil
}

func clonePrincipal(p *Principal) *Principal {
	if p == nil {
		return nil
	}
	c := *p
	c.Scopes = append([]string(nil), p.Scopes...)
	c.AllowedNamespaces = append([]string(nil), p.AllowedNamespaces...)
	return &c
}

func ScopesForUserRole(role string) []string {
	scopes := []string{ScopeConsoleRead, ScopeConsoleWrite}
	if role == store.RoleAdmin {
		scopes = append(scopes, ScopeAdmin)
	}
	return scopes
}

func (p *Principal) HasScope(scope string) bool {
	return p != nil && HasScope(p.Scopes, scope)
}

func (p *Principal) Validate() error {
	if p == nil {
		return ErrUnauthorized
	}
	switch p.Kind {
	case PrincipalLocal:
		return nil
	case PrincipalSession:
		if p.UserID == "" {
			return ErrUnauthorized
		}
		return nil
	case PrincipalNodeServiceAccount:
		if p.NodeID == "" || p.ServiceAccountID == "" {
			return ErrUnauthorized
		}
		if len(p.Scopes) == 0 {
			return ErrForbidden
		}
		allowed := IssuableScopes(CredentialNodeServiceAccount)
		for _, s := range p.Scopes {
			if !IsKnownScope(s) || !HasScope(allowed, s) {
				return ErrForbidden
			}
		}
		for _, ns := range p.AllowedNamespaces {
			if ns == "" || ns == store.AllNamespaces {
				return ErrForbidden
			}
		}
		return nil
	case PrincipalExternal:
		return ErrForbidden
	default:
		return ErrForbidden
	}
}

func (p *Principal) AllowsNamespace(namespaceID string) bool {
	if p == nil || namespaceID == "" || namespaceID == store.AllNamespaces {
		return false
	}
	switch p.Kind {
	case PrincipalLocal, PrincipalSession:
		return true
	case PrincipalNodeServiceAccount:
		if p.Validate() != nil {
			return false
		}
		for _, ns := range p.AllowedNamespaces {
			if ns == namespaceID {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func Authorize(p *Principal, scope, namespaceID string) error {
	if p == nil {
		return ErrUnauthorized
	}
	if !IsKnownScope(scope) {
		return ErrForbidden
	}
	if err := p.Validate(); err != nil {
		return err
	}
	if p.Kind == PrincipalNodeServiceAccount && scope == ScopeAdmin {
		return ErrForbidden
	}
	if !p.HasScope(scope) {
		return ErrForbidden
	}
	if namespaceID != "" && !p.AllowsNamespace(namespaceID) {
		return ErrForbidden
	}
	return nil
}

func (p *Principal) CanAdmin() bool {
	return Authorize(p, ScopeAdmin, "") == nil
}

func AuditActor(ctx context.Context) string {
	p := PrincipalFromContext(ctx)
	if p == nil {
		return ""
	}
	switch p.Kind {
	case PrincipalSession:
		return p.UserID
	case PrincipalLocal:
		return "local:" + strconv.FormatUint(uint64(p.LocalUID), 10)
	case PrincipalNodeServiceAccount:
		node := p.NodeName
		if node == "" {
			node = p.NodeID
		}
		account := p.ServiceAccountName
		if account == "" {
			account = p.ServiceAccountID
		}
		if node == "" || account == "" {
			return ""
		}
		return "node:" + node + "/" + account
	default:
		return ""
	}
}
