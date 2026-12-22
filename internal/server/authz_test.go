package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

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
	localDefault := &Principal{Kind: PrincipalLocal, LocalUID: "2000"}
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
		{"local default admin route allowed", localDefault, http.MethodGet, "/v1/admin/stats", true},
		{"local default secret write allowed", localDefault, http.MethodPut, "/v1/namespaces/alpha/secrets/token", true},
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
	if len(localDefault.Scopes) != 0 || localDefault.Credential != "" {
		t.Fatalf("authorize mutated principal: %+v", localDefault)
	}
}

func TestNodeServiceAccount_NamespaceWhitelistResolution(t *testing.T) {
	app := newProductionAppForTest(t)
	ctx := context.Background()
	alpha, err := app.DB.CreateNamespace(ctx, "alpha", "Alpha")
	if err != nil {
		t.Fatalf("create namespace alpha: %v", err)
	}
	if _, err := app.DB.CreateNamespace(ctx, "beta", "Beta"); err != nil {
		t.Fatalf("create namespace beta: %v", err)
	}
	readWrite := []string{principalScopeConsoleRead, principalScopeConsoleWrite}
	for _, tc := range []struct {
		name      string
		allowed   []string
		path      string
		allowedOK bool
	}{
		{"allowed id path slug", []string{alpha.ID}, "/v1/namespaces/alpha/capabilities", true},
		{"allowed slug path id", []string{"alpha"}, "/v1/namespaces/" + alpha.ID + "/capabilities", true},
		{"allowed id path other", []string{alpha.ID}, "/v1/namespaces/beta/capabilities", false},
		{"allowed slug path other id", []string{"beta"}, "/v1/namespaces/" + alpha.ID + "/capabilities", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &Principal{
				Kind:              PrincipalNodeServiceAccount,
				NodeID:            "n1",
				ServiceAccountID:  "sa1",
				Scopes:            readWrite,
				AllowedNamespaces: tc.allowed,
			}
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			err := authorizePrincipalRequest(ctx, app.DB, p, req)
			if tc.allowedOK {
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
	if rr := do(http.MethodGet, "/v1/admin/stats", "", nil, memberCookie, ""); rr.Code != http.StatusForbidden || !strings.Contains(rr.Body.String(), `"error":"需要管理员权限"`) {
		t.Fatalf("member session GET /v1/admin/stats = %d, want 403 需要管理员权限 (body=%s)", rr.Code, rr.Body.String())
	}
	for _, tc := range []struct {
		method string
		path   string
		reason string
	}{
		{http.MethodGet, "/v1/system/config", reasonForbidden},
		{http.MethodPut, "/v1/system/config", reasonForbidden},
		{http.MethodGet, "/v1/system/yaml", reasonForbidden},
		{http.MethodPut, "/v1/namespaces/alpha/secrets/token", reasonCredentialWriteRequiresAdmin},
		{http.MethodDelete, "/v1/namespaces/alpha/secrets/token", reasonCredentialDeleteRequiresAdmin},
	} {
		rr := do(tc.method, tc.path, "", nil, memberCookie, "")
		if rr.Code != http.StatusForbidden {
			t.Fatalf("member session %s %s = %d, want 403 (body=%s)", tc.method, tc.path, rr.Code, rr.Body.String())
		}
		var doc map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &doc); err != nil {
			t.Fatalf("member session %s %s body not JSON: %v (%s)", tc.method, tc.path, err, rr.Body.String())
		}
		if doc["kind"] != kindStatus || doc["reason"] != tc.reason {
			t.Fatalf("member session %s %s kind=%v reason=%v, want Status/%s (body=%s)", tc.method, tc.path, doc["kind"], doc["reason"], tc.reason, rr.Body.String())
		}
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
	authLocalCtx := auth.WithPrincipal(context.Background(), &auth.Principal{Kind: auth.PrincipalLocal, LocalUID: 1000, Scopes: []string{auth.ScopeConsoleRead, auth.ScopeConsoleWrite, auth.ScopeAdmin}})
	if rr := do(http.MethodGet, "/v1/namespaces", "", authLocalCtx, nil, ""); rr.Code != http.StatusOK {
		t.Fatalf("auth local principal GET /v1/namespaces = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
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
	if rr := do(http.MethodGet, "/v1/keys", "", localCtx, nil, ""); rr.Code != http.StatusOK {
		t.Fatalf("local principal GET /v1/keys = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}
	if rr := do(http.MethodPost, "/v1/keys", `{"name":"local key","scopes":["notify:send"]}`, localCtx, nil, ""); rr.Code != http.StatusOK {
		t.Fatalf("local principal POST /v1/keys = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}
	if rr := do(http.MethodGet, "/v1/keys", "", localCtx, nil, ""); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"name":"local key"`) {
		t.Fatalf("local principal GET /v1/keys after create = %d (body=%s)", rr.Code, rr.Body.String())
	}
	if rr := do(http.MethodGet, "/v1/auth/me", "", localCtx, nil, ""); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"id":"local:root"`) || !strings.Contains(rr.Body.String(), `"role":"admin"`) {
		t.Fatalf("local principal GET /v1/auth/me = %d (body=%s)", rr.Code, rr.Body.String())
	}
	if rr := do(http.MethodPatch, "/v1/admin/users/"+member.ID+"/role", `{"role":"admin"}`, localCtx, nil, ""); rr.Code != http.StatusOK {
		t.Fatalf("local principal PATCH admin role = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}
	if u, err := app.DB.GetUserByID(member.ID); err != nil || u == nil || u.Role != store.RoleAdmin {
		t.Fatalf("member role after local admin op = %+v err=%v", u, err)
	}
	if rr := do(http.MethodPut, "/v1/namespaces/alpha/secrets/token", `{"value":"local-secret"}`, localCtx, nil, ""); rr.Code != http.StatusOK {
		t.Fatalf("local principal PUT secret = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}
	rows, err := app.DB.ListNamespaceSecretAudit(ctx, alpha.ID, "token", 0, 10)
	if err != nil || len(rows) == 0 || rows[0].ActorID != "local:root" {
		t.Fatalf("local secret audit rows = %+v err=%v", rows, err)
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
	if rr := do(http.MethodGet, "/v1/namespaces/alpha/capabilities", "", nodeCtx(readWrite, []string{alpha.ID}), nil, ""); rr.Code != http.StatusOK {
		t.Fatalf("node sa allowed id path slug = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}
	if rr := do(http.MethodGet, "/v1/namespaces/"+alpha.ID+"/capabilities", "", nodeCtx(readWrite, []string{"alpha"}), nil, ""); rr.Code != http.StatusOK {
		t.Fatalf("node sa allowed slug path id = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}
	if rr := do(http.MethodGet, "/v1/stats?namespace=*", "", nsCtx, nil, ""); rr.Code != http.StatusForbidden {
		t.Fatalf("node sa stats namespace wildcard = %d, want 403 (body=%s)", rr.Code, rr.Body.String())
	}
	for _, tc := range []struct {
		method string
		path   string
		reason string
	}{
		{http.MethodGet, "/v1/system/config", reasonForbidden},
		{http.MethodPut, "/v1/namespaces/alpha/secrets/token", reasonCredentialWriteRequiresAdmin},
	} {
		rr := do(tc.method, tc.path, "", nsCtx, nil, "")
		if rr.Code != http.StatusForbidden {
			t.Fatalf("node sa %s %s = %d, want 403 (body=%s)", tc.method, tc.path, rr.Code, rr.Body.String())
		}
		var doc map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &doc); err != nil {
			t.Fatalf("node sa %s %s body not JSON: %v", tc.method, tc.path, err)
		}
		if doc["kind"] != kindStatus || doc["reason"] != tc.reason {
			t.Fatalf("node sa %s %s kind=%v reason=%v, want Status/%s (body=%s)", tc.method, tc.path, doc["kind"], doc["reason"], tc.reason, rr.Body.String())
		}
	}
	if rr := do(http.MethodGet, "/v1/namespaces/alpha/capabilities", "", nil, nil, "node-sa-unwired-token"); rr.Code != http.StatusUnauthorized {
		t.Fatalf("unwired node sa bearer = %d, want 401", rr.Code)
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
	docs, loadProblems := loadSpecDocs()
	if len(loadProblems) > 0 {
		t.Fatalf("load specs: %v", loadProblems)
	}
	ops, specProblems := collectSpecOps(docs)
	if len(specProblems) > 0 {
		t.Fatalf("collect spec ops: %v", specProblems)
	}
	mux, muxProblems := newProbeMux(patterns)
	if len(muxProblems) > 0 {
		t.Fatalf("probe mux: %v", muxProblems)
	}
	byRaw := map[string]routePattern{}
	for _, p := range patterns {
		byRaw[p.Raw] = p
	}
	protected := func(reg string) bool {
		return strings.Contains(reg, "sessMW") || strings.Contains(reg, "adminMW") || strings.Contains(reg, ".session(")
	}
	checkOp := func(reg routePattern, op specOp) {
		t.Helper()
		want := authzRequirementFor(op.Method, op.Path)
		var expected authzRequirement
		if slices.Contains(op.Security, "adminSession") || strings.Contains(reg.Reg, "adminMW") {
			expected = authzAdmin
		} else if op.Method == http.MethodGet || op.Method == http.MethodHead {
			expected = authzRead
		} else {
			expected = authzWrite
		}
		if want != expected {
			t.Fatalf("%s %s (%s): classified as %v, want %v", op.Method, op.Path, reg.Raw, want, expected)
		}
		switch op.Method {
		case http.MethodGet, http.MethodHead:
			if want != authzRead && want != authzAdmin {
				t.Fatalf("%s %s: read method classified as %v", op.Method, op.Path, want)
			}
		default:
			if want != authzWrite && want != authzAdmin {
				t.Fatalf("%s %s: write method classified as %v", op.Method, op.Path, want)
			}
		}
	}
	covered := map[string]bool{}
	checked := 0
	for _, op := range ops {
		if len(op.Security) == 0 {
			continue
		}
		pat := probeMatch(mux, op.Method, samplePath(op.Path))
		reg, ok := byRaw[pat]
		if !ok || !protected(reg.Reg) {
			continue
		}
		checked++
		covered[pat] = true
		checkOp(reg, op)
	}
	for _, p := range patterns {
		if !protected(p.Reg) || covered[p.Raw] {
			continue
		}
		matched := 0
		for _, op := range ops {
			if len(op.Security) == 0 || op.Canonical != p.Canonical() {
				continue
			}
			checkOp(p, op)
			matched++
		}
		if matched == 0 {
			t.Fatalf("protected pattern %q (%s %s) has no spec operation by probe or canonical path", p.Raw, p.Method, p.Path)
		}
		covered[p.Raw] = true
		checked++
	}
	for _, p := range patterns {
		if protected(p.Reg) && !covered[p.Raw] {
			t.Fatalf("protected pattern %q (%s %s) not covered", p.Raw, p.Method, p.Path)
		}
	}
	if checked < 50 {
		t.Fatalf("protected registrations checked = %d, expected the full control-plane matrix", checked)
	}
}

func TestCredentialChain_SessionCacheHitDoesNotQueryUser(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "cache.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = db.Close()
		}
	})
	ctx := context.Background()
	user := &store.User{ID: store.NewUserID(), Username: "cache-user", DisplayName: "Cache", Role: store.RoleMember, CreatedAt: store.Now()}
	if _, err := db.RegisterUser(ctx, user); err != nil {
		t.Fatalf("register user: %v", err)
	}
	svc, err := auth.NewService(db, auth.Config{
		RPDisplayName: "Anotify Cache Test",
		RPID:          "localhost",
		RPOrigins:     []string{"http://localhost"},
		SessionTTL:    time.Hour,
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	sess, err := svc.Sessions().Create(user.ID, "cache test")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	chain := newCredentialChain(db, svc.Sessions().Middleware, svc.Keys())
	h := chain.Require(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	cookie := &http.Cookie{Name: auth.SessionCookieName, Value: sess.Token}
	do := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/v1/namespaces", nil)
		req.AddCookie(cookie)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr
	}
	if rr := do(); rr.Code != http.StatusOK {
		t.Fatalf("warm request = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}
	closed = true
	if rr := do(); rr.Code != http.StatusOK {
		t.Fatalf("cached session request = %d, want 200 without DB (body=%s)", rr.Code, rr.Body.String())
	}
}
