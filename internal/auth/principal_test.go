package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/store"
)

func TestScopeClosedSetAndIssuanceMatrix(t *testing.T) {
	wantScopeValues := map[string]string{
		ScopeNotifySend:   "notify:send",
		ScopeConsoleRead:  "console:read",
		ScopeConsoleWrite: "console:write",
		ScopeAdmin:        "admin",
	}
	for scope, want := range wantScopeValues {
		if !IsKnownScope(scope) {
			t.Errorf("IsKnownScope(%q) = false, want true", scope)
		}
		if scope != want {
			t.Errorf("scope constant = %q, want %q", scope, want)
		}
	}
	if IsKnownScope("bogus:scope") {
		t.Error("IsKnownScope 对未知 scope 应返回 false")
	}

	issuance := []struct {
		cred CredentialType
		want string
	}{
		{CredentialAPIKey, "notify:send"},
		{CredentialCLIAuthSession, "notify:send"},
		{CredentialNodeServiceAccount, "console:read,console:write"},
		{CredentialLocal, "console:read,console:write,admin"},
	}
	for _, tc := range issuance {
		if got := strings.Join(IssuableScopes(tc.cred), ","); got != tc.want {
			t.Errorf("IssuableScopes(%q) = %q, want %q", tc.cred, got, tc.want)
		}
	}
	if got := IssuableScopes(CredentialType("unknown")); len(got) != 0 {
		t.Errorf("未知凭证类型应无签发 scope，got %v", got)
	}

	cases := []struct {
		name    string
		cred    CredentialType
		scopes  []string
		wantErr bool
	}{
		{"api key notify", CredentialAPIKey, []string{ScopeNotifySend}, false},
		{"api key console read", CredentialAPIKey, []string{ScopeConsoleRead}, true},
		{"api key admin", CredentialAPIKey, []string{ScopeAdmin}, true},
		{"api key empty", CredentialAPIKey, nil, true},
		{"cli auth notify", CredentialCLIAuthSession, []string{ScopeNotifySend}, false},
		{"cli auth console write", CredentialCLIAuthSession, []string{ScopeConsoleWrite}, true},
		{"node sa read", CredentialNodeServiceAccount, []string{ScopeConsoleRead}, false},
		{"node sa write", CredentialNodeServiceAccount, []string{ScopeConsoleWrite}, false},
		{"node sa read write", CredentialNodeServiceAccount, []string{ScopeConsoleRead, ScopeConsoleWrite}, false},
		{"node sa admin", CredentialNodeServiceAccount, []string{ScopeAdmin}, true},
		{"node sa notify", CredentialNodeServiceAccount, []string{ScopeNotifySend}, true},
		{"node sa empty", CredentialNodeServiceAccount, nil, true},
		{"local builtin", CredentialLocal, []string{ScopeConsoleRead, ScopeConsoleWrite, ScopeAdmin}, false},
		{"local notify", CredentialLocal, []string{ScopeNotifySend}, true},
		{"unknown scope", CredentialAPIKey, []string{"bogus:scope"}, true},
		{"unknown credential", CredentialType("mystery"), []string{ScopeNotifySend}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateIssuanceScopes(tc.cred, tc.scopes)
			if (err != nil) != tc.wantErr {
				t.Errorf("ValidateIssuanceScopes(%q, %v) err = %v, wantErr %v", tc.cred, tc.scopes, err, tc.wantErr)
			}
		})
	}
}

func TestAPIKeyAndCLIAuthIssuanceRejectConsoleScopes(t *testing.T) {
	svc := newTestService(t)
	user := &store.User{ID: store.NewUserID(), Username: "issuer", Role: store.RoleMember, CreatedAt: store.Now()}
	if err := svc.db.CreateUser(user); err != nil {
		t.Fatalf("create user: %v", err)
	}

	for _, scopes := range [][]string{{ScopeConsoleRead}, {ScopeConsoleWrite}, {ScopeAdmin}} {
		_, _, err := svc.Keys().CreateKey(user.ID, "k", scopes)
		if err == nil || !strings.Contains(err.Error(), "不允许") {
			t.Errorf("CreateKey(%v) err = %v, want issuance rejection", scopes, err)
		}
	}
	plaintext, rec, err := svc.Keys().CreateKey(user.ID, "notify", []string{ScopeNotifySend})
	if err != nil {
		t.Fatalf("CreateKey notify: %v", err)
	}
	if got := strings.Join(rec.Scopes, ","); got != ScopeNotifySend {
		t.Errorf("API Key scopes = %q, want %q", got, ScopeNotifySend)
	}
	if !strings.HasPrefix(plaintext, "ant_send_") {
		t.Errorf("API Key prefix = %q, want ant_send_", plaintext)
	}

	mgr := NewCliAuthManager(svc.db, time.Hour)
	for _, scopes := range [][]string{{ScopeConsoleRead}, {ScopeConsoleWrite}, {ScopeAdmin}} {
		_, err := mgr.CreateSession("dev", scopes)
		if !errors.Is(err, ErrInvalidParam) || !strings.Contains(err.Error(), "不允许") {
			t.Errorf("CreateSession(%v) err = %v, want ErrInvalidParam issuance rejection", scopes, err)
		}
	}
	if _, err := mgr.CreateSession("dev", []string{ScopeNotifySend}); err != nil {
		t.Fatalf("CreateSession notify: %v", err)
	}

	legacy := &store.CliAuthSession{
		ID:              store.NewCliAuthID(),
		SecretHash:      "hash",
		UserCode:        "ABCDE12345",
		DeviceName:      "legacy",
		Kind:            store.CliAuthKindAPIKey,
		ScopesRequested: []string{ScopeConsoleRead},
		Status:          store.CliAuthPending,
		CreatedAt:       store.Now(),
		ExpiresAt:       store.Now() + 3600,
	}
	if err := svc.db.CreateCliAuthSession(legacy); err != nil {
		t.Fatalf("create legacy cli auth session: %v", err)
	}
	err = mgr.Approve(legacy.ID, user.ID, []string{ScopeConsoleRead})
	if !errors.Is(err, ErrInvalidParam) || !strings.Contains(err.Error(), "不允许") {
		t.Errorf("Approve console scope err = %v, want ErrInvalidParam issuance rejection", err)
	}
}

func TestPrincipalAuthorizationMatrix(t *testing.T) {
	local := &Principal{Kind: PrincipalLocal, LocalUID: 1000, Scopes: IssuableScopes(CredentialLocal)}
	if err := local.Validate(); err != nil {
		t.Errorf("local Validate() = %v, want nil", err)
	}
	if !local.CanAdmin() {
		t.Error("local principal 应具备 admin")
	}
	if err := Authorize(local, ScopeConsoleRead, ""); err != nil {
		t.Errorf("local read err = %v, want nil", err)
	}
	if err := Authorize(local, ScopeConsoleWrite, "ns_a"); err != nil {
		t.Errorf("local write err = %v, want nil", err)
	}
	if err := Authorize(local, ScopeAdmin, ""); err != nil {
		t.Errorf("local admin err = %v, want nil", err)
	}
	if !local.AllowsNamespace("ns_a") || local.AllowsNamespace("*") || local.AllowsNamespace("") {
		t.Error("local namespace 判定不符合预期：ns_a 允许，* 与空串拒绝")
	}

	node := &Principal{
		Kind:               PrincipalNodeServiceAccount,
		NodeID:             "node_1",
		NodeName:           "edge-1",
		ServiceAccountID:   "sa_1",
		ServiceAccountName: "deploy-bot",
		Scopes:             []string{ScopeConsoleRead, ScopeConsoleWrite},
		AllowedNamespaces:  []string{"ns_a", "ns_b"},
	}
	if err := node.Validate(); err != nil {
		t.Errorf("node sa Validate() = %v, want nil", err)
	}
	if err := Authorize(node, ScopeConsoleRead, "ns_a"); err != nil {
		t.Errorf("node sa read ns_a err = %v, want nil", err)
	}
	if err := Authorize(node, ScopeConsoleWrite, "ns_b"); err != nil {
		t.Errorf("node sa write ns_b err = %v, want nil", err)
	}
	if err := Authorize(node, ScopeConsoleRead, "ns_c"); !errors.Is(err, ErrForbidden) {
		t.Errorf("node sa out-of-whitelist err = %v, want ErrForbidden", err)
	}
	if err := Authorize(node, ScopeConsoleRead, "*"); !errors.Is(err, ErrForbidden) {
		t.Errorf("node sa wildcard namespace err = %v, want ErrForbidden", err)
	}
	if err := Authorize(node, ScopeAdmin, "ns_a"); !errors.Is(err, ErrForbidden) {
		t.Errorf("node sa admin err = %v, want ErrForbidden", err)
	}

	noNamespaces := &Principal{
		Kind:             PrincipalNodeServiceAccount,
		NodeID:           "node_2",
		ServiceAccountID: "sa_2",
		Scopes:           []string{ScopeConsoleRead},
	}
	if err := noNamespaces.Validate(); err != nil {
		t.Errorf("empty namespaces Validate() = %v, want nil", err)
	}
	if err := Authorize(noNamespaces, ScopeConsoleRead, "ns_a"); !errors.Is(err, ErrForbidden) {
		t.Errorf("empty namespaces err = %v, want ErrForbidden", err)
	}

	wildcardNamespaces := &Principal{
		Kind:              PrincipalNodeServiceAccount,
		NodeID:            "node_3",
		ServiceAccountID:  "sa_3",
		Scopes:            []string{ScopeConsoleRead},
		AllowedNamespaces: []string{"*"},
	}
	if err := wildcardNamespaces.Validate(); !errors.Is(err, ErrForbidden) {
		t.Errorf("wildcard namespace Validate() = %v, want ErrForbidden", err)
	}

	forgedAdmin := &Principal{
		Kind:              PrincipalNodeServiceAccount,
		NodeID:            "node_4",
		ServiceAccountID:  "sa_4",
		Scopes:            []string{ScopeAdmin},
		AllowedNamespaces: []string{"ns_a"},
	}
	if err := forgedAdmin.Validate(); !errors.Is(err, ErrForbidden) {
		t.Errorf("node sa admin scope Validate() = %v, want ErrForbidden", err)
	}
	if forgedAdmin.CanAdmin() {
		t.Error("node sa 持有 admin scope 也不能通过 CanAdmin")
	}

	memberScopes := strings.Join(ScopesForUserRole(store.RoleMember), ",")
	if memberScopes != "console:read,console:write" {
		t.Errorf("member scopes = %q, want console:read,console:write", memberScopes)
	}
	adminScopes := strings.Join(ScopesForUserRole(store.RoleAdmin), ",")
	if adminScopes != "console:read,console:write,admin" {
		t.Errorf("admin scopes = %q, want console:read,console:write,admin", adminScopes)
	}
	member := &Principal{Kind: PrincipalSession, UserID: "usr_member", Scopes: ScopesForUserRole(store.RoleMember)}
	if err := member.Validate(); err != nil {
		t.Errorf("session member Validate() = %v, want nil", err)
	}
	if member.CanAdmin() {
		t.Error("member session 不应具备 admin")
	}
	admin := &Principal{Kind: PrincipalSession, UserID: "usr_admin", Scopes: ScopesForUserRole(store.RoleAdmin)}
	if !admin.CanAdmin() {
		t.Error("admin session 应具备 admin")
	}
	missingUID := &Principal{Kind: PrincipalSession}
	if err := missingUID.Validate(); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("session without userID Validate() = %v, want ErrUnauthorized", err)
	}

	external := &Principal{Kind: PrincipalExternal}
	if err := external.Validate(); !errors.Is(err, ErrForbidden) {
		t.Errorf("external Validate() = %v, want ErrForbidden", err)
	}
	if err := Authorize(external, ScopeConsoleRead, ""); !errors.Is(err, ErrForbidden) {
		t.Errorf("external Authorize() = %v, want ErrForbidden", err)
	}
	if external.AllowsNamespace("ns_a") {
		t.Error("external 不应允许任何 namespace")
	}
	if err := Authorize(nil, ScopeConsoleRead, ""); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("nil principal Authorize() = %v, want ErrUnauthorized", err)
	}
}

func TestAuditActorFormats(t *testing.T) {
	cases := []struct {
		name string
		ctx  context.Context
		want string
	}{
		{"empty", context.Background(), ""},
		{"session", WithPrincipal(context.Background(), &Principal{Kind: PrincipalSession, UserID: "usr_abc"}), "usr_abc"},
		{"legacy user id", WithUserID(context.Background(), "usr_legacy"), "usr_legacy"},
		{"local", WithPrincipal(context.Background(), &Principal{Kind: PrincipalLocal, LocalUID: 1000}), "local:1000"},
		{"local root", WithPrincipal(context.Background(), &Principal{Kind: PrincipalLocal, LocalUID: 0}), "local:0"},
		{"node sa names", WithPrincipal(context.Background(), &Principal{Kind: PrincipalNodeServiceAccount, NodeID: "node_1", NodeName: "edge-1", ServiceAccountID: "sa_1", ServiceAccountName: "deploy-bot"}), "node:edge-1/deploy-bot"},
		{"node sa ids fallback", WithPrincipal(context.Background(), &Principal{Kind: PrincipalNodeServiceAccount, NodeID: "node_1", ServiceAccountID: "sa_1"}), "node:node_1/sa_1"},
		{"external", WithPrincipal(context.Background(), &Principal{Kind: PrincipalExternal}), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := AuditActor(tc.ctx); got != tc.want {
				t.Errorf("AuditActor() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSessionMiddlewareInjectsPrincipalAndScopes(t *testing.T) {
	db := newSessionTestDB(t)
	admin := &store.User{ID: store.NewUserID(), Username: "root", Role: store.RoleAdmin, CreatedAt: store.Now()}
	member := &store.User{ID: store.NewUserID(), Username: "mike", Role: store.RoleMember, CreatedAt: store.Now()}
	for _, u := range []*store.User{admin, member} {
		if err := db.CreateUser(u); err != nil {
			t.Fatalf("create user: %v", err)
		}
	}
	m := NewSessionManager(db, time.Hour, false)
	cases := []struct {
		user       *store.User
		wantScopes string
		wantAdmin  bool
	}{
		{admin, "console:read,console:write,admin", true},
		{member, "console:read,console:write", false},
	}
	for _, tc := range cases {
		sess, err := m.Create(tc.user.ID, "Test · macOS")
		if err != nil {
			t.Fatalf("create session: %v", err)
		}
		var got *Principal
		var actor string
		h := m.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got = PrincipalFromContext(r.Context())
			actor = AuditActor(r.Context())
			w.WriteHeader(http.StatusOK)
		}))
		for i := 0; i < 2; i++ {
			req := httptest.NewRequest(http.MethodGet, "/v1/tasks", nil)
			req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: sess.Token})
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("middleware status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
			}
			if got == nil {
				t.Fatalf("request %d missing principal", i)
			}
			if got.Kind != PrincipalSession {
				t.Errorf("principal kind = %q, want %q", got.Kind, PrincipalSession)
			}
			if got.UserID != tc.user.ID {
				t.Errorf("principal userID = %q, want %q", got.UserID, tc.user.ID)
			}
			if got.Username != tc.user.Username {
				t.Errorf("principal username = %q, want %q", got.Username, tc.user.Username)
			}
			if scopes := strings.Join(got.Scopes, ","); scopes != tc.wantScopes {
				t.Errorf("principal scopes = %q, want %q", scopes, tc.wantScopes)
			}
			if got.HasScope(ScopeAdmin) != tc.wantAdmin {
				t.Errorf("principal HasScope(admin) = %v, want %v", got.HasScope(ScopeAdmin), tc.wantAdmin)
			}
			if actor != tc.user.ID {
				t.Errorf("audit actor = %q, want %q", actor, tc.user.ID)
			}
		}
	}
}

func TestRequireAdminMultiPrincipal(t *testing.T) {
	svc := newTestService(t)
	admin := &store.User{ID: store.NewUserID(), Username: "admin", Role: store.RoleAdmin, CreatedAt: store.Now()}
	member := &store.User{ID: store.NewUserID(), Username: "member", Role: store.RoleMember, CreatedAt: store.Now()}
	disabled := &store.User{ID: store.NewUserID(), Username: "ghost", Role: store.RoleAdmin, Disabled: true, CreatedAt: store.Now()}
	for _, u := range []*store.User{admin, member, disabled} {
		if err := svc.db.CreateUser(u); err != nil {
			t.Fatalf("create user: %v", err)
		}
	}

	local := &Principal{Kind: PrincipalLocal, LocalUID: 501, Scopes: IssuableScopes(CredentialLocal)}
	localNoAdmin := &Principal{Kind: PrincipalLocal, LocalUID: 502, Scopes: []string{ScopeConsoleRead}}
	node := &Principal{
		Kind:               PrincipalNodeServiceAccount,
		NodeID:             "node_1",
		NodeName:           "edge-1",
		ServiceAccountID:   "sa_1",
		ServiceAccountName: "deploy-bot",
		Scopes:             []string{ScopeConsoleRead},
		AllowedNamespaces:  []string{"ns_a"},
	}
	forge := &Principal{
		Kind:              PrincipalNodeServiceAccount,
		NodeID:            "node_1",
		ServiceAccountID:  "sa_1",
		Scopes:            []string{ScopeAdmin},
		AllowedNamespaces: []string{"ns_a"},
	}
	external := &Principal{Kind: PrincipalExternal}

	cases := []struct {
		name     string
		ctx      context.Context
		wantCode int
		wantMsg  string
	}{
		{"local admin", WithPrincipal(context.Background(), local), 0, ""},
		{"local without admin", WithPrincipal(context.Background(), localNoAdmin), http.StatusForbidden, "需要管理员权限"},
		{"node sa", WithPrincipal(context.Background(), node), http.StatusForbidden, "需要管理员权限"},
		{"node sa forged admin", WithPrincipal(context.Background(), forge), http.StatusForbidden, "需要管理员权限"},
		{"external", WithPrincipal(context.Background(), external), http.StatusForbidden, "需要管理员权限"},
		{"session admin", WithPrincipal(context.Background(), &Principal{Kind: PrincipalSession, UserID: admin.ID, Scopes: ScopesForUserRole(admin.Role)}), 0, ""},
		{"session member legacy", WithUserID(context.Background(), member.ID), http.StatusForbidden, "需要管理员权限"},
		{"session disabled", WithPrincipal(context.Background(), &Principal{Kind: PrincipalSession, UserID: disabled.ID}), http.StatusUnauthorized, "账户已被禁用"},
		{"anonymous", context.Background(), http.StatusUnauthorized, "未登录"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, msg := RequireAdmin(tc.ctx, svc.db)
			if code != tc.wantCode {
				t.Errorf("RequireAdmin code = %d, want %d", code, tc.wantCode)
			}
			if msg != tc.wantMsg {
				t.Errorf("RequireAdmin msg = %q, want %q", msg, tc.wantMsg)
			}
		})
	}

	called := false
	mw := svc.AdminMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodGet, "/v1/admin/stats", nil)
	req = req.WithContext(WithPrincipal(req.Context(), local))
	rec := httptest.NewRecorder()
	mw.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !called {
		t.Errorf("AdminMiddleware local admin: status=%d called=%v, want 200 true", rec.Code, called)
	}
}
