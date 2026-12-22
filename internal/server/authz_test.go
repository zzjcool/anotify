package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/authn"
	"github.com/zzjcool/anotify/internal/store"
)

func authzStatusOf(t *testing.T, err error) int {
	t.Helper()
	if err == nil {
		return 0
	}
	var ae *apiError
	if !errors.As(err, &ae) {
		t.Fatalf("unexpected authz error type %T: %v", err, err)
	}
	return ae.Code
}

func TestPrincipalAuthorizationMatrix(t *testing.T) {
	member := &Principal{Kind: PrincipalSession, UserID: "u1", Scopes: scopesForRole(store.RoleMember), Credential: principalCredentialSession}
	admin := &Principal{Kind: PrincipalSession, UserID: "u2", Scopes: scopesForRole(store.RoleAdmin), Credential: principalCredentialSession}
	apiKey := &Principal{Kind: PrincipalSession, UserID: "u1", Scopes: []string{auth.ScopeNotifySend}, Credential: principalCredentialAPIKey}
	local := &Principal{Kind: PrincipalLocal, LocalUID: "1000", Scopes: []string{principalScopeConsoleRead, principalScopeConsoleWrite, principalScopeAdmin}, Credential: principalCredentialLocal}
	nodeRead := &Principal{Kind: PrincipalNodeServiceAccount, NodeID: "n1", ServiceAccountID: "sa1", Scopes: []string{principalScopeConsoleRead}, AllowedNamespaces: []string{"alpha"}}
	nodeWrite := &Principal{Kind: PrincipalNodeServiceAccount, NodeID: "n1", ServiceAccountID: "sa1", Scopes: []string{principalScopeConsoleRead, principalScopeConsoleWrite}, AllowedNamespaces: []string{"alpha"}}
	nodeAdmin := &Principal{Kind: PrincipalNodeServiceAccount, NodeID: "n1", ServiceAccountID: "sa1", Scopes: []string{principalScopeConsoleRead, principalScopeConsoleWrite, principalScopeAdmin}, AllowedNamespaces: []string{"alpha"}}
	nodeNoNS := &Principal{Kind: PrincipalNodeServiceAccount, NodeID: "n1", ServiceAccountID: "sa1", Scopes: []string{principalScopeConsoleRead, principalScopeConsoleWrite}}
	nodeWildcard := &Principal{Kind: PrincipalNodeServiceAccount, NodeID: "n1", ServiceAccountID: "sa1", Scopes: []string{principalScopeConsoleRead, principalScopeConsoleWrite}, AllowedNamespaces: []string{"*"}}
	external := &Principal{Kind: PrincipalExternal, Scopes: []string{principalScopeConsoleRead, principalScopeConsoleWrite, principalScopeAdmin}, Credential: principalCredentialExternal}

	cases := []struct {
		name    string
		p       *Principal
		method  string
		path    string
		allowed bool
	}{
		{"member read", member, http.MethodGet, "/v1/namespaces/alpha/capabilities", true},
		{"member write", member, http.MethodPost, "/v1/namespaces/alpha/capabilities", true},
		{"member admin route denied", member, http.MethodGet, "/v1/admin/stats", false},
		{"member system config denied", member, http.MethodGet, "/v1/system/config", false},
		{"member namespace secret write denied", member, http.MethodPut, "/v1/namespaces/alpha/secrets/token", false},
		{"admin system config allowed", admin, http.MethodPut, "/v1/system/config", true},
		{"admin secret write allowed", admin, http.MethodPut, "/v1/namespaces/alpha/secrets/token", true},
		{"admin route allowed", admin, http.MethodGet, "/v1/admin/stats", true},
		{"api key notify send denied read", apiKey, http.MethodGet, "/v1/namespaces/alpha/tasks", false},
		{"local read allowed", local, http.MethodGet, "/v1/namespaces/alpha/capabilities", true},
		{"local node drain allowed", local, http.MethodPost, "/v1/nodes/n1/drain", true},
		{"local system config allowed", local, http.MethodGet, "/v1/system/config", true},
		{"local admin route allowed", local, http.MethodGet, "/v1/admin/stats", true},
		{"node sa read allowed", nodeRead, http.MethodGet, "/v1/namespaces/alpha/capabilities", true},
		{"node sa read other namespace denied", nodeRead, http.MethodGet, "/v1/namespaces/beta/capabilities", false},
		{"node sa write without scope denied", nodeRead, http.MethodPost, "/v1/namespaces/alpha/capabilities", false},
		{"node sa write allowed", nodeWrite, http.MethodPost, "/v1/namespaces/alpha/capabilities", true},
		{"node sa write other namespace denied", nodeWrite, http.MethodPost, "/v1/namespaces/beta/capabilities", false},
		{"node sa empty namespaces denied", nodeNoNS, http.MethodGet, "/v1/namespaces/alpha/capabilities", false},
		{"node sa wildcard namespaces denied", nodeWildcard, http.MethodGet, "/v1/namespaces/alpha/capabilities", false},
		{"node sa admin scope never admin", nodeAdmin, http.MethodGet, "/v1/admin/stats", false},
		{"node sa admin scope never system", nodeAdmin, http.MethodGet, "/v1/system/config", false},
		{"node sa auth route denied", nodeWrite, http.MethodGet, "/v1/auth/me", false},
		{"node sa keys route denied", nodeWrite, http.MethodGet, "/v1/keys", false},
		{"node sa node write denied", nodeWrite, http.MethodPost, "/v1/nodes/n1/drain", false},
		{"node sa node read allowed", nodeRead, http.MethodGet, "/v1/nodes", true},
		{"node sa stats read allowed", nodeRead, http.MethodGet, "/v1/stats", true},
		{"node sa namespace list denied", nodeRead, http.MethodGet, "/v1/namespaces", false},
		{"node sa namespace create denied", nodeWrite, http.MethodPost, "/v1/namespaces", false},
		{"node sa namespace delete denied", nodeWrite, http.MethodDelete, "/v1/namespaces/alpha", false},
		{"node sa namespace config write denied", nodeWrite, http.MethodPut, "/v1/namespaces/alpha/config", false},
		{"node sa namespace yaml write denied", nodeWrite, http.MethodPut, "/v1/namespaces/alpha/yaml", false},
		{"node sa secret write denied", nodeWrite, http.MethodPut, "/v1/namespaces/alpha/secrets/token", false},
		{"node sa deployments read allowed", nodeRead, http.MethodGet, "/v1/namespaces/alpha/deployments", true},
		{"external denied read", external, http.MethodGet, "/v1/namespaces/alpha/capabilities", false},
		{"external denied admin", external, http.MethodGet, "/v1/admin/stats", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			err := authorizePrincipalRequest(context.Background(), nil, tc.p, req)
			if tc.allowed {
				if err != nil {
					t.Fatalf("want allowed, got %v", err)
				}
				return
			}
			if got := authzStatusOf(t, err); got != http.StatusForbidden {
				t.Fatalf("want forbidden (403), got %d (err=%v)", got, err)
			}
		})
	}
}

type staticCredentialProvider struct {
	token     string
	principal *Principal
}

func (p staticCredentialProvider) ResolvePrincipal(_ context.Context, r *http.Request) (*Principal, error) {
	if authn.BearerToken(r.Header.Get("Authorization")) != p.token {
		return nil, auth.ErrUnauthorized
	}
	cp := *p.principal
	cp.AllowedNamespaces = append([]string(nil), p.principal.AllowedNamespaces...)
	cp.Scopes = append([]string(nil), p.principal.Scopes...)
	return &cp, nil
}

func TestCredentialChain_ProviderPrincipalAndRestrictions(t *testing.T) {
	app := newProductionAppForTest(t)
	provider := staticCredentialProvider{
		token: "sa-token",
		principal: &Principal{
			Kind:              PrincipalNodeServiceAccount,
			NodeID:            "n1",
			ServiceAccountID:  "sa1",
			Scopes:            []string{principalScopeConsoleRead, principalScopeConsoleWrite, principalScopeAdmin},
			AllowedNamespaces: []string{"alpha"},
		},
	}
	chain := newCredentialChain(app.DB, app.AuthSvc.Sessions().Middleware, app.AuthSvc.Keys(), provider)
	var seen *Principal
	h := chain.Require(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = principalFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	}))

	do := func(method, path, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr
	}

	if rr := do(http.MethodGet, "/v1/namespaces/alpha/capabilities", "sa-token"); rr.Code != http.StatusOK {
		t.Fatalf("provider node sa read = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}
	if seen == nil || seen.Kind != PrincipalNodeServiceAccount || seen.NodeID != "n1" || seen.ServiceAccountID != "sa1" || seen.Credential != principalCredentialNodeSA {
		t.Fatalf("context principal = %+v", seen)
	}
	if rr := do(http.MethodGet, "/v1/namespaces/beta/capabilities", "sa-token"); rr.Code != http.StatusForbidden {
		t.Fatalf("provider node sa other ns = %d, want 403", rr.Code)
	}
	if rr := do(http.MethodPost, "/v1/nodes/n1/drain", "sa-token"); rr.Code != http.StatusForbidden {
		t.Fatalf("provider node sa node write = %d, want 403", rr.Code)
	}
	if rr := do(http.MethodGet, "/v1/admin/stats", "sa-token"); rr.Code != http.StatusForbidden {
		t.Fatalf("provider node sa admin with admin scope = %d, want 403", rr.Code)
	}
	if rr := do(http.MethodGet, "/v1/namespaces/alpha/capabilities", "wrong-token"); rr.Code != http.StatusUnauthorized {
		t.Fatalf("wrong bearer = %d, want 401", rr.Code)
	}
	if rr := do(http.MethodGet, "/v1/namespaces/alpha/capabilities", ""); rr.Code != http.StatusUnauthorized {
		t.Fatalf("missing credentials = %d, want 401", rr.Code)
	}

	extProvider := staticCredentialProvider{
		token: "ext-token",
		principal: &Principal{
			Kind:       PrincipalExternal,
			Scopes:     []string{principalScopeConsoleRead, principalScopeConsoleWrite, principalScopeAdmin},
			Credential: principalCredentialExternal,
		},
	}
	extChain := newCredentialChain(app.DB, app.AuthSvc.Sessions().Middleware, app.AuthSvc.Keys(), extProvider)
	extH := extChain.Require(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodGet, "/v1/namespaces/alpha/capabilities", nil)
	req.Header.Set("Authorization", "Bearer ext-token")
	rr := httptest.NewRecorder()
	extH.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("external principal = %d, want 403 (body=%s)", rr.Code, rr.Body.String())
	}
}

func TestUnifiedAuthChain_MultiPrincipalOnProductionApp(t *testing.T) {
	app := newProductionAppForTest(t)
	ctx := context.Background()

	member := &store.User{ID: store.NewUserID(), Username: "authz-member", DisplayName: "Member", Role: store.RoleMember, CreatedAt: store.Now()}
	admin := &store.User{ID: store.NewUserID(), Username: "authz-admin", DisplayName: "Admin", Role: store.RoleAdmin, CreatedAt: store.Now()}
	for _, u := range []*store.User{member, admin} {
		if err := app.DB.CreateUser(u); err != nil {
			t.Fatalf("create user %s: %v", u.Username, err)
		}
	}
	alpha, err := app.DB.CreateNamespace(ctx, "alpha", "Alpha")
	if err != nil {
		t.Fatalf("create namespace alpha: %v", err)
	}
	if _, err := app.DB.CreateNamespace(ctx, "beta", "Beta"); err != nil {
		t.Fatalf("create namespace beta: %v", err)
	}
	memberSess, err := app.AuthSvc.Sessions().Create(member.ID, "member test")
	if err != nil {
		t.Fatalf("create member session: %v", err)
	}
	adminSess, err := app.AuthSvc.Sessions().Create(admin.ID, "admin test")
	if err != nil {
		t.Fatalf("create admin session: %v", err)
	}
	apiKey, _, err := app.AuthSvc.Keys().CreateKey(member.ID, "notify key", []string{auth.ScopeNotifySend})
	if err != nil {
		t.Fatalf("create api key: %v", err)
	}

	do := func(method, path, body string, reqCtx context.Context, cookie *http.Cookie, bearer string) *httptest.ResponseRecorder {
		var reader *strings.Reader
		if body != "" {
			reader = strings.NewReader(body)
		} else {
			reader = strings.NewReader("")
		}
		req := httptest.NewRequest(method, path, reader)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if reqCtx != nil {
			req = req.WithContext(reqCtx)
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		rr := httptest.NewRecorder()
		app.Handler.ServeHTTP(rr, req)
		return rr
	}
	memberCookie := &http.Cookie{Name: auth.SessionCookieName, Value: memberSess.Token}
	adminCookie := &http.Cookie{Name: auth.SessionCookieName, Value: adminSess.Token}

	if rr := do(http.MethodGet, "/v1/namespaces", "", nil, memberCookie, ""); rr.Code != http.StatusOK {
		t.Fatalf("member session GET /v1/namespaces = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}
	if rr := do(http.MethodGet, "/v1/admin/stats", "", nil, memberCookie, ""); rr.Code != http.StatusForbidden {
		t.Fatalf("member session GET /v1/admin/stats = %d, want 403 (body=%s)", rr.Code, rr.Body.String())
	}
	if rr := do(http.MethodGet, "/v1/admin/stats", "", nil, adminCookie, ""); rr.Code != http.StatusOK {
		t.Fatalf("admin session GET /v1/admin/stats = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}
	if rr := do(http.MethodGet, "/v1/namespaces", "", nil, nil, apiKey); rr.Code != http.StatusForbidden {
		t.Fatalf("notify-send api key GET /v1/namespaces = %d, want 403 (body=%s)", rr.Code, rr.Body.String())
	}
	if rr := do(http.MethodGet, "/v1/keys/self", "", nil, nil, apiKey); rr.Code != http.StatusOK {
		t.Fatalf("notify-send api key GET /v1/keys/self = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}
	if rr := do(http.MethodGet, "/v1/namespaces", "", nil, nil, "not-a-valid-key"); rr.Code != http.StatusUnauthorized {
		t.Fatalf("invalid bearer GET /v1/namespaces = %d, want 401", rr.Code)
	}

	localCtx := withPrincipal(context.Background(), &Principal{Kind: PrincipalLocal, LocalUID: "root", Scopes: []string{principalScopeConsoleRead, principalScopeConsoleWrite, principalScopeAdmin}, Credential: principalCredentialLocal})
	if rr := do(http.MethodGet, "/v1/namespaces", "", localCtx, nil, ""); rr.Code != http.StatusOK {
		t.Fatalf("local principal GET /v1/namespaces = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}
	if rr := do(http.MethodGet, "/v1/namespaces/alpha/capabilities", "", localCtx, nil, ""); rr.Code != http.StatusOK {
		t.Fatalf("local principal GET namespaced capabilities = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}
	if rr := do(http.MethodGet, "/v1/admin/stats", "", localCtx, nil, ""); rr.Code != http.StatusOK {
		t.Fatalf("local principal GET /v1/admin/stats = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}
	if rr := do(http.MethodGet, "/v1/system/config", "", localCtx, nil, ""); rr.Code != http.StatusOK {
		t.Fatalf("local principal GET /v1/system/config = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}

	nodeCtx := func(scopes, namespaces []string) context.Context {
		return withPrincipal(context.Background(), &Principal{
			Kind:              PrincipalNodeServiceAccount,
			NodeID:            "n1",
			ServiceAccountID:  "sa1",
			Scopes:            scopes,
			AllowedNamespaces: namespaces,
			Credential:        principalCredentialNodeSA,
		})
	}
	readWrite := []string{principalScopeConsoleRead, principalScopeConsoleWrite}
	nsCtx := nodeCtx(readWrite, []string{"alpha"})
	if rr := do(http.MethodGet, "/v1/namespaces/alpha/capabilities", "", nsCtx, nil, ""); rr.Code != http.StatusOK {
		t.Fatalf("node sa GET alpha capabilities = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}
	if rr := do(http.MethodGet, "/v1/namespaces/beta/capabilities", "", nsCtx, nil, ""); rr.Code != http.StatusForbidden {
		t.Fatalf("node sa GET beta capabilities = %d, want 403 (body=%s)", rr.Code, rr.Body.String())
	}
	if rr := do(http.MethodGet, "/v1/namespaces/alpha/capabilities", "", nodeCtx(readWrite, nil), nil, ""); rr.Code != http.StatusForbidden {
		t.Fatalf("node sa empty namespaces = %d, want 403", rr.Code)
	}
	if rr := do(http.MethodGet, "/v1/namespaces/alpha/capabilities", "", nodeCtx(readWrite, []string{"*"}), nil, ""); rr.Code != http.StatusForbidden {
		t.Fatalf("node sa wildcard namespaces = %d, want 403", rr.Code)
	}
	if rr := do(http.MethodGet, "/v1/nodes", "", nsCtx, nil, ""); rr.Code != http.StatusOK {
		t.Fatalf("node sa GET /v1/nodes = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}
	if rr := do(http.MethodGet, "/v1/namespaces", "", nsCtx, nil, ""); rr.Code != http.StatusForbidden {
		t.Fatalf("node sa GET /v1/namespaces = %d, want 403", rr.Code)
	}
	if rr := do(http.MethodPost, "/v1/nodes", `{}`, nsCtx, nil, ""); rr.Code != http.StatusForbidden {
		t.Fatalf("node sa POST /v1/nodes = %d, want 403", rr.Code)
	}
	if rr := do(http.MethodPut, "/v1/namespaces/alpha/config", `{}`, nsCtx, nil, ""); rr.Code != http.StatusForbidden {
		t.Fatalf("node sa PUT namespace config = %d, want 403", rr.Code)
	}
	if rr := do(http.MethodPut, "/v1/namespaces/alpha/secrets/token", `{}`, nsCtx, nil, ""); rr.Code != http.StatusForbidden {
		t.Fatalf("node sa PUT secret = %d, want 403", rr.Code)
	}
	if rr := do(http.MethodGet, "/v1/admin/stats", "", nodeCtx([]string{principalScopeConsoleRead, principalScopeConsoleWrite, principalScopeAdmin}, []string{"alpha"}), nil, ""); rr.Code != http.StatusForbidden {
		t.Fatalf("node sa admin scope GET admin = %d, want 403", rr.Code)
	}
	if rr := do(http.MethodPost, "/v1/namespaces/alpha/capabilities/missing/deploy", `{}`, nsCtx, nil, ""); rr.Code == http.StatusForbidden {
		t.Fatalf("node sa whitelisted namespace write rejected by authz: %d (body=%s)", rr.Code, rr.Body.String())
	}
	if got, want := alpha.Slug, "alpha"; got != want {
		t.Fatalf("namespace slug = %q, want %q", got, want)
	}
}

func TestAuthzMatrix_CoversProtectedRegistrations(t *testing.T) {
	patterns, problems := collectMuxPatterns(serverPkgDir)
	if len(problems) > 0 {
		t.Fatalf("collect mux patterns: %v", problems)
	}
	checked := 0
	for _, p := range patterns {
		protected := strings.Contains(p.Reg, "sessMW") || strings.Contains(p.Reg, "adminMW") || strings.Contains(p.Reg, ".session(")
		if !protected {
			continue
		}
		if p.Method == "" {
			continue
		}
		checked++
		req := authzRequirementFor(p.Method, p.Path)
		if req != authzRead && req != authzWrite && req != authzAdmin {
			t.Fatalf("%s %s: missing authz requirement", p.Method, p.Path)
		}
		if strings.Contains(p.Reg, "adminMW") && req != authzAdmin {
			t.Fatalf("%s %s: adminMW route classified as %v", p.Method, p.Path, req)
		}
	}
	if checked < 50 {
		t.Fatalf("protected registrations checked = %d, expected the full control-plane matrix", checked)
	}
}
