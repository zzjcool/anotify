package auth

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/store"
)

type fakeNodeSATouch struct {
	id string
	at int64
}

type fakeNodeSAStore struct {
	mu                 sync.Mutex
	records            map[string]*NodeServiceAccountRecord
	nodes              map[string]bool
	lookupCalls        int
	nodeCalls          int
	touches            []fakeNodeSATouch
	lookupErr          error
	nodeExistsErr      error
	touchErr           error
	returnHashMismatch bool
	getHook            func()
}

func newFakeNodeSAStore() *fakeNodeSAStore {
	return &fakeNodeSAStore{
		records: make(map[string]*NodeServiceAccountRecord),
		nodes:   make(map[string]bool),
	}
}

func cloneNodeSARecord(rec *NodeServiceAccountRecord) *NodeServiceAccountRecord {
	c := *rec
	c.Scopes = append([]string(nil), rec.Scopes...)
	c.Namespaces = append([]string(nil), rec.Namespaces...)
	return &c
}

func (s *fakeNodeSAStore) add(rec *NodeServiceAccountRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records[rec.ID] = cloneNodeSARecord(rec)
	if rec.NodeID != "" {
		s.nodes[rec.NodeID] = true
	}
}

func (s *fakeNodeSAStore) rotate(id, credentialHash string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rec := s.records[id]; rec != nil {
		rec.CredentialHash = credentialHash
	}
}

func (s *fakeNodeSAStore) setEnabled(id string, enabled bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rec := s.records[id]; rec != nil {
		rec.Enabled = enabled
	}
}

func (s *fakeNodeSAStore) delete(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.records, id)
}

func (s *fakeNodeSAStore) removeNode(nodeID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.nodes, nodeID)
}

func (s *fakeNodeSAStore) setLookupErr(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lookupErr = err
}

func (s *fakeNodeSAStore) setNodeExistsErr(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nodeExistsErr = err
}

func (s *fakeNodeSAStore) setTouchErr(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.touchErr = err
}

func (s *fakeNodeSAStore) setReturnHashMismatch(v bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.returnHashMismatch = v
}

func (s *fakeNodeSAStore) setGetHook(fn func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.getHook = fn
}

func (s *fakeNodeSAStore) lookupCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lookupCalls
}

func (s *fakeNodeSAStore) touchCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.touches)
}

func (s *fakeNodeSAStore) touchSnapshot() []fakeNodeSATouch {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]fakeNodeSATouch(nil), s.touches...)
}

func (s *fakeNodeSAStore) GetNodeServiceAccountByCredentialHash(_ context.Context, credentialHash string) (*NodeServiceAccountRecord, error) {
	s.mu.Lock()
	s.lookupCalls++
	var found *NodeServiceAccountRecord
	for _, rec := range s.records {
		if rec.CredentialHash == credentialHash {
			found = cloneNodeSARecord(rec)
			break
		}
	}
	err := s.lookupErr
	hook := s.getHook
	if found != nil && s.returnHashMismatch {
		if found.CredentialHash[0] == '0' {
			found.CredentialHash = "f" + found.CredentialHash[1:]
		} else {
			found.CredentialHash = "0" + found.CredentialHash[1:]
		}
	}
	s.mu.Unlock()
	if hook != nil {
		hook()
	}
	if err != nil {
		return nil, err
	}
	if found == nil {
		return nil, errors.New("not found")
	}
	return found, nil
}

func (s *fakeNodeSAStore) NodeExists(_ context.Context, nodeID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nodeCalls++
	if s.nodeExistsErr != nil {
		return false, s.nodeExistsErr
	}
	return s.nodes[nodeID], nil
}

func (s *fakeNodeSAStore) TouchNodeServiceAccountLastUsed(_ context.Context, id string, at int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.touches = append(s.touches, fakeNodeSATouch{id: id, at: at})
	if s.touchErr != nil {
		return s.touchErr
	}
	for _, rec := range s.records {
		if rec.ID == id {
			rec.LastUsedAt = at
		}
	}
	return nil
}

func newNodeSATestService(t *testing.T, source NodeServiceAccountStore, cacheTTL time.Duration) *Service {
	db := newTestDB(t)
	svc, err := NewService(db, Config{
		RPDisplayName:              "Anotify Test",
		RPID:                       "localhost",
		RPOrigins:                  []string{"http://localhost"},
		SessionTTL:                 time.Hour,
		NodeServiceAccountStore:    source,
		NodeServiceAccountCacheTTL: cacheTTL,
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	return svc
}

func seedNodeSA(t *testing.T, svc *Service, fake *fakeNodeSAStore, rec NodeServiceAccountRecord) string {
	credential, hash, err := svc.IssueNodeServiceAccountCredential()
	if err != nil {
		t.Fatalf("issue node service account credential: %v", err)
	}
	rec.CredentialHash = hash
	if rec.ID == "" {
		rec.ID = "sa_default"
	}
	fake.add(&rec)
	return credential
}

func TestNodeServiceAccountCredentialFormatAndHash(t *testing.T) {
	seen := make(map[string]bool)
	for i := 0; i < 32; i++ {
		credential, hash, err := generateNodeServiceAccountCredential()
		if err != nil {
			t.Fatalf("generate credential: %v", err)
		}
		if !strings.HasPrefix(credential, NodeServiceAccountCredentialPrefix) {
			t.Errorf("credential = %q, want prefix %q", credential, NodeServiceAccountCredentialPrefix)
		}
		if got, want := len(credential), len(NodeServiceAccountCredentialPrefix)+nodeServiceAccountCredentialDigestLen; got != want {
			t.Errorf("credential length = %d, want %d", got, want)
		}
		raw, derr := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(credential, NodeServiceAccountCredentialPrefix))
		if derr != nil {
			t.Errorf("credential suffix not base64url: %v", derr)
		}
		if len(raw) != nodeServiceAccountCredentialRandomLen {
			t.Errorf("credential random bytes = %d, want %d", len(raw), nodeServiceAccountCredentialRandomLen)
		}
		if !isNodeServiceAccountToken(credential) {
			t.Errorf("isNodeServiceAccountToken(%q) = false, want true", credential)
		}
		if len(hash) != nodeServiceAccountCredentialHashLen {
			t.Errorf("hash length = %d, want %d", len(hash), nodeServiceAccountCredentialHashLen)
		}
		if _, herr := hex.DecodeString(hash); herr != nil {
			t.Errorf("hash is not hex: %v", herr)
		}
		if hash != hashNodeServiceAccountToken(credential) {
			t.Errorf("hash is not deterministic for %q", credential)
		}
		if hash == credential || strings.Contains(hash, credential) {
			t.Errorf("hash leaked credential: credential=%q hash=%q", credential, hash)
		}
		if seen[credential] {
			t.Errorf("duplicate credential generated: %q", credential)
		}
		seen[credential] = true
		if strings.HasPrefix(credential, "ant_send_") || strings.HasPrefix(credential, "ant_node_") || strings.HasPrefix(credential, "tok_") {
			t.Errorf("credential prefix collides with other credential types: %q", credential)
		}
	}

	valid, _, err := generateNodeServiceAccountCredential()
	if err != nil {
		t.Fatalf("generate valid credential: %v", err)
	}
	suffix := strings.TrimPrefix(valid, NodeServiceAccountCredentialPrefix)
	cases := []struct {
		name  string
		token string
		want  bool
	}{
		{"valid", valid, true},
		{"empty", "", false},
		{"truncated", valid[:len(valid)-1], false},
		{"extra character", valid + "A", false},
		{"invalid alphabet", valid[:len(valid)-1] + "!", false},
		{"wrong sa prefix", "ant_sx_" + suffix, false},
		{"api key prefix", "ant_send_" + suffix, false},
		{"node token prefix", "ant_node_" + suffix, false},
		{"task token prefix", "tok_" + suffix, false},
	}
	for _, tc := range cases {
		if got := isNodeServiceAccountToken(tc.token); got != tc.want {
			t.Errorf("case %s: isNodeServiceAccountToken(%q) = %v, want %v", tc.name, tc.token, got, tc.want)
		}
	}
}

func TestNodeServiceAccountCredentialNotAcceptedByAPIKeyValidator(t *testing.T) {
	svc := newTestService(t)
	user := &store.User{ID: store.NewUserID(), Username: "cross-cred", CreatedAt: store.Now()}
	if err := svc.db.CreateUser(user); err != nil {
		t.Fatalf("create user: %v", err)
	}
	saCredential, _, err := generateNodeServiceAccountCredential()
	if err != nil {
		t.Fatalf("generate sa credential: %v", err)
	}
	if _, _, err := svc.Keys().ValidateKey(saCredential); err == nil {
		t.Errorf("API key validator accepted node service account credential")
	}
	nodeToken := "ant_node_" + strings.TrimPrefix(saCredential, NodeServiceAccountCredentialPrefix)
	if _, _, err := svc.Keys().ValidateKey(nodeToken); err == nil {
		t.Errorf("API key validator accepted node token")
	}
	if _, _, err := svc.Keys().ValidateKey("tok_1234567890"); err == nil {
		t.Errorf("API key validator accepted task token")
	}
	plaintext, _, err := svc.Keys().CreateKey(user.ID, "real-key", []string{ScopeNotifySend})
	if err != nil {
		t.Fatalf("create api key: %v", err)
	}
	if got, _, err := svc.Keys().ValidateKey(plaintext); err != nil || got != user.ID {
		t.Errorf("real API key rejected: got user=%q err=%v", got, err)
	}

	fake := newFakeNodeSAStore()
	saSvc := newNodeSATestService(t, fake, time.Minute)
	if _, err := saSvc.AuthenticateNodeServiceAccount(context.Background(), plaintext); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("node SA verifier accepted API key: err = %v", err)
	}
	if _, err := saSvc.AuthenticateNodeServiceAccount(context.Background(), nodeToken); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("node SA verifier accepted node token: err = %v", err)
	}
	if fake.lookupCount() != 0 {
		t.Errorf("invalid credential prefixes must not reach store lookup, lookups = %d", fake.lookupCount())
	}
}

func TestNodeServiceAccountVerifierValidationAndPrincipal(t *testing.T) {
	fake := newFakeNodeSAStore()
	svc := newNodeSATestService(t, fake, time.Minute)
	credential := seedNodeSA(t, svc, fake, NodeServiceAccountRecord{
		ID:         "sa_1",
		NodeID:     "node_1",
		NodeName:   "edge-1",
		Name:       "deploy-bot",
		Enabled:    true,
		Scopes:     []string{ScopeConsoleRead, ScopeConsoleWrite},
		Namespaces: []string{"ns_a", "ns_b"},
	})
	ctx := context.Background()
	p, err := svc.AuthenticateNodeServiceAccount(ctx, credential)
	if err != nil {
		t.Fatalf("authenticate node sa: %v", err)
	}
	if p == nil {
		t.Fatal("authenticate returned nil principal")
	}
	if p.Kind != PrincipalNodeServiceAccount {
		t.Errorf("principal kind = %q, want %q", p.Kind, PrincipalNodeServiceAccount)
	}
	if p.NodeID != "node_1" || p.NodeName != "edge-1" || p.ServiceAccountID != "sa_1" || p.ServiceAccountName != "deploy-bot" {
		t.Errorf("principal identity = %+v", p)
	}
	if got, want := strings.Join(p.Scopes, ","), "console:read,console:write"; got != want {
		t.Errorf("principal scopes = %q, want %q", got, want)
	}
	if got, want := strings.Join(p.AllowedNamespaces, ","), "ns_a,ns_b"; got != want {
		t.Errorf("principal namespaces = %q, want %q", got, want)
	}
	if err := Authorize(p, ScopeConsoleRead, "ns_a"); err != nil {
		t.Errorf("allowed namespace read rejected: %v", err)
	}
	if err := Authorize(p, ScopeConsoleWrite, "ns_b"); err != nil {
		t.Errorf("allowed namespace write rejected: %v", err)
	}
	if err := Authorize(p, ScopeConsoleRead, "ns_c"); !errors.Is(err, ErrForbidden) {
		t.Errorf("cross-namespace read err = %v, want ErrForbidden", err)
	}
	if err := Authorize(p, ScopeAdmin, "ns_a"); !errors.Is(err, ErrForbidden) {
		t.Errorf("admin scope err = %v, want ErrForbidden", err)
	}
	if p.CanAdmin() {
		t.Error("node service account must never pass CanAdmin")
	}
	if got, want := AuditActor(WithPrincipal(ctx, p)), "node:edge-1/deploy-bot"; got != want {
		t.Errorf("audit actor = %q, want %q", got, want)
	}

	p.Scopes[0] = ScopeAdmin
	p.AllowedNamespaces[0] = "polluted"
	p2, err := svc.AuthenticateNodeServiceAccount(ctx, credential)
	if err != nil {
		t.Fatalf("second authenticate: %v", err)
	}
	if !HasScope(p2.Scopes, ScopeConsoleRead) || HasScope(p2.Scopes, ScopeAdmin) || p2.AllowedNamespaces[0] != "ns_a" {
		t.Errorf("cached principal polluted by caller mutation: %+v", p2)
	}
	if fake.lookupCount() != 1 {
		t.Errorf("cache hit should skip store lookup, lookups = %d", fake.lookupCount())
	}

	fake.setLookupErr(errors.New("closed"))
	fake.setNodeExistsErr(errors.New("closed"))
	if _, err := svc.AuthenticateNodeServiceAccount(ctx, credential); err != nil {
		t.Errorf("cache hit should not touch source: %v", err)
	}
	fake.setLookupErr(nil)
	fake.setNodeExistsErr(nil)

	before := fake.lookupCount()
	if _, err := svc.AuthenticateNodeServiceAccount(ctx, "malformed"); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("malformed credential err = %v, want ErrUnauthorized", err)
	}
	if fake.lookupCount() != before {
		t.Errorf("malformed credential reached store lookup")
	}
	replacement := byte('A')
	if credential[len(credential)-1] == 'A' {
		replacement = 'B'
	}
	tampered := credential[:len(credential)-1] + string(replacement)
	if _, err := svc.AuthenticateNodeServiceAccount(ctx, tampered); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("tampered credential err = %v, want ErrUnauthorized", err)
	}
	if fake.lookupCount() != before+1 {
		t.Errorf("tampered credential should be looked up and rejected, lookups = %d want %d", fake.lookupCount(), before+1)
	}
}

func TestNodeServiceAccountVerifierRejectsInvalidStates(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*fakeNodeSAStore)
		wantErr error
	}{
		{"disabled", func(f *fakeNodeSAStore) { f.setEnabled("sa_1", false) }, ErrUnauthorized},
		{"node missing", func(f *fakeNodeSAStore) { f.removeNode("node_1") }, ErrUnauthorized},
		{"node lookup error", func(f *fakeNodeSAStore) { f.setNodeExistsErr(errors.New("db down")) }, ErrUnauthorized},
		{"lookup error", func(f *fakeNodeSAStore) { f.setLookupErr(errors.New("db down")) }, ErrUnauthorized},
		{"record deleted", func(f *fakeNodeSAStore) { f.delete("sa_1") }, ErrUnauthorized},
		{"hash mismatch", func(f *fakeNodeSAStore) { f.setReturnHashMismatch(true) }, ErrUnauthorized},
		{"admin scope", func(f *fakeNodeSAStore) {
			f.mutateRecord("sa_1", func(r *NodeServiceAccountRecord) { r.Scopes = []string{ScopeAdmin} })
		}, ErrForbidden},
		{"unknown scope", func(f *fakeNodeSAStore) {
			f.mutateRecord("sa_1", func(r *NodeServiceAccountRecord) { r.Scopes = []string{"bogus:scope"} })
		}, ErrForbidden},
		{"empty scopes", func(f *fakeNodeSAStore) { f.mutateRecord("sa_1", func(r *NodeServiceAccountRecord) { r.Scopes = nil }) }, ErrForbidden},
		{"wildcard namespace", func(f *fakeNodeSAStore) {
			f.mutateRecord("sa_1", func(r *NodeServiceAccountRecord) { r.Namespaces = []string{"*"} })
		}, ErrForbidden},
		{"empty namespace entry", func(f *fakeNodeSAStore) {
			f.mutateRecord("sa_1", func(r *NodeServiceAccountRecord) { r.Namespaces = []string{""} })
		}, ErrForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeNodeSAStore()
			svc := newNodeSATestService(t, fake, time.Minute)
			credential := seedNodeSA(t, svc, fake, NodeServiceAccountRecord{
				ID:         "sa_1",
				NodeID:     "node_1",
				NodeName:   "edge-1",
				Name:       "deploy-bot",
				Enabled:    true,
				Scopes:     []string{ScopeConsoleRead},
				Namespaces: []string{"ns_a"},
			})
			tc.mutate(fake)
			p, err := svc.AuthenticateNodeServiceAccount(context.Background(), credential)
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("case %s: err = %v, want %v", tc.name, err, tc.wantErr)
			}
			if p != nil {
				t.Errorf("case %s: rejected credential returned principal %+v", tc.name, p)
			}
			if fake.touchCount() != 0 {
				t.Errorf("case %s: rejected credential touched last_used_at %d times", tc.name, fake.touchCount())
			}
		})
	}

	fake := newFakeNodeSAStore()
	svc := newNodeSATestService(t, fake, time.Minute)
	credential := seedNodeSA(t, svc, fake, NodeServiceAccountRecord{
		ID:       "sa_empty_ns",
		NodeID:   "node_2",
		NodeName: "edge-2",
		Name:     "default",
		Enabled:  true,
		Scopes:   []string{ScopeConsoleRead},
	})
	p, err := svc.AuthenticateNodeServiceAccount(context.Background(), credential)
	if err != nil {
		t.Fatalf("empty namespace whitelist should authenticate: %v", err)
	}
	if err := Authorize(p, ScopeConsoleRead, "ns_a"); !errors.Is(err, ErrForbidden) {
		t.Errorf("empty whitelist namespace authorization err = %v, want ErrForbidden", err)
	}
	if p.AllowsNamespace("ns_a") || p.AllowsNamespace("*") || p.AllowsNamespace("") {
		t.Errorf("empty whitelist must deny all namespaces: %+v", p.AllowedNamespaces)
	}
}

func (s *fakeNodeSAStore) mutateRecord(id string, fn func(*NodeServiceAccountRecord)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rec := s.records[id]; rec != nil {
		fn(rec)
	}
}

func TestNodeServiceAccountLastUsedThrottle(t *testing.T) {
	fake := newFakeNodeSAStore()
	svc := newNodeSATestService(t, fake, time.Minute)
	now := time.Unix(1_700_000_000, 0)
	svc.nodeSAs.now = func() time.Time { return now }
	credential := seedNodeSA(t, svc, fake, NodeServiceAccountRecord{
		ID:         "sa_1",
		NodeID:     "node_1",
		NodeName:   "edge-1",
		Name:       "deploy-bot",
		Enabled:    true,
		Scopes:     []string{ScopeConsoleRead},
		Namespaces: []string{"ns_a"},
	})
	ctx := context.Background()
	if _, err := svc.AuthenticateNodeServiceAccount(ctx, credential); err != nil {
		t.Fatalf("first authenticate: %v", err)
	}
	if fake.touchCount() != 1 {
		t.Errorf("first authenticate touch count = %d, want 1", fake.touchCount())
	}
	for i := 0; i < 5; i++ {
		if _, err := svc.AuthenticateNodeServiceAccount(ctx, credential); err != nil {
			t.Fatalf("repeat authenticate: %v", err)
		}
	}
	if fake.touchCount() != 1 {
		t.Errorf("throttled authenticate touch count = %d, want 1", fake.touchCount())
	}
	now = now.Add(30 * time.Second)
	if _, err := svc.AuthenticateNodeServiceAccount(ctx, credential); err != nil {
		t.Fatalf("authenticate within throttle window: %v", err)
	}
	if fake.touchCount() != 1 {
		t.Errorf("touch count within throttle window = %d, want 1", fake.touchCount())
	}
	now = now.Add(31 * time.Second)
	if _, err := svc.AuthenticateNodeServiceAccount(ctx, credential); err != nil {
		t.Fatalf("authenticate after throttle window: %v", err)
	}
	if fake.touchCount() != 2 {
		t.Errorf("touch count after throttle window = %d, want 2", fake.touchCount())
	}
	touches := fake.touchSnapshot()
	if len(touches) != 2 || touches[1].id != "sa_1" || touches[1].at != now.Unix() {
		t.Errorf("touch log = %+v, want second touch at %d", touches, now.Unix())
	}
	fake.setTouchErr(errors.New("write failed"))
	now = now.Add(61 * time.Second)
	if p, err := svc.AuthenticateNodeServiceAccount(ctx, credential); err != nil || p == nil {
		t.Errorf("last_used_at write failure must not reject auth: principal=%v err=%v", p, err)
	}
	if fake.touchCount() != 3 {
		t.Errorf("failed touch should still be attempted once, touch count = %d", fake.touchCount())
	}

	fakeNoCache := newFakeNodeSAStore()
	svcNoCache := newNodeSATestService(t, fakeNoCache, -1)
	nowNoCache := time.Unix(1_700_100_000, 0)
	svcNoCache.nodeSAs.now = func() time.Time { return nowNoCache }
	credentialNoCache := seedNodeSA(t, svcNoCache, fakeNoCache, NodeServiceAccountRecord{
		ID:         "sa_nc",
		NodeID:     "node_nc",
		NodeName:   "edge-nc",
		Name:       "default",
		Enabled:    true,
		Scopes:     []string{ScopeConsoleRead},
		Namespaces: []string{"ns_a"},
	})
	for i := 0; i < 3; i++ {
		if _, err := svcNoCache.AuthenticateNodeServiceAccount(ctx, credentialNoCache); err != nil {
			t.Fatalf("no-cache authenticate: %v", err)
		}
	}
	if fakeNoCache.lookupCount() != 3 {
		t.Errorf("cache disabled lookup count = %d, want 3", fakeNoCache.lookupCount())
	}
	if fakeNoCache.touchCount() != 1 {
		t.Errorf("cache disabled touch count = %d, want 1", fakeNoCache.touchCount())
	}
	nowNoCache = nowNoCache.Add(61 * time.Second)
	if _, err := svcNoCache.AuthenticateNodeServiceAccount(ctx, credentialNoCache); err != nil {
		t.Fatalf("no-cache authenticate after interval: %v", err)
	}
	if fakeNoCache.touchCount() != 2 {
		t.Errorf("cache disabled touch count after interval = %d, want 2", fakeNoCache.touchCount())
	}
}

func TestNodeServiceAccountCacheExpiryNegativeAndVerifier(t *testing.T) {
	fake := newFakeNodeSAStore()
	svc := newNodeSATestService(t, fake, 10*time.Second)
	now := time.Unix(1_700_200_000, 0)
	svc.nodeSAs.now = func() time.Time { return now }
	ctx := context.Background()
	credential := seedNodeSA(t, svc, fake, NodeServiceAccountRecord{
		ID:         "sa_1",
		NodeID:     "node_1",
		NodeName:   "edge-1",
		Name:       "default",
		Enabled:    true,
		Scopes:     []string{ScopeConsoleRead},
		Namespaces: []string{"ns_a"},
	})
	unknown := NodeServiceAccountCredentialPrefix + strings.Repeat("A", nodeServiceAccountCredentialDigestLen)
	for i := 0; i < 2; i++ {
		if _, err := svc.AuthenticateNodeServiceAccount(ctx, unknown); !errors.Is(err, ErrUnauthorized) {
			t.Errorf("unknown credential attempt %d err = %v, want ErrUnauthorized", i, err)
		}
	}
	if fake.lookupCount() != 2 {
		t.Errorf("negative results must not be cached, lookups = %d want 2", fake.lookupCount())
	}
	if _, err := svc.AuthenticateNodeServiceAccount(ctx, credential); err != nil {
		t.Fatalf("valid authenticate: %v", err)
	}
	if fake.lookupCount() != 3 {
		t.Errorf("valid first lookup count = %d, want 3", fake.lookupCount())
	}
	svc.nodeSAs.cache.mu.RLock()
	entries := len(svc.nodeSAs.cache.entries)
	svc.nodeSAs.cache.mu.RUnlock()
	if entries != 1 {
		t.Errorf("cache entries = %d, want 1", entries)
	}
	now = now.Add(5 * time.Second)
	if _, err := svc.AuthenticateNodeServiceAccount(ctx, credential); err != nil {
		t.Fatalf("cached authenticate: %v", err)
	}
	if fake.lookupCount() != 3 {
		t.Errorf("within ttl expected cache hit, lookups = %d want 3", fake.lookupCount())
	}
	now = now.Add(6 * time.Second)
	if _, err := svc.AuthenticateNodeServiceAccount(ctx, credential); err != nil {
		t.Fatalf("expired authenticate: %v", err)
	}
	if fake.lookupCount() != 4 {
		t.Errorf("expired cache entry should re-read source, lookups = %d want 4", fake.lookupCount())
	}
	svc.nodeSAs.cache.mu.Lock()
	for _, entry := range svc.nodeSAs.cache.entries {
		entry.verifier = [32]byte{}
	}
	svc.nodeSAs.cache.mu.Unlock()
	if _, err := svc.AuthenticateNodeServiceAccount(ctx, credential); err != nil {
		t.Fatalf("revalidate after corrupted entry: %v", err)
	}
	if fake.lookupCount() != 5 {
		t.Errorf("corrupted cache entry should be forgotten and re-read, lookups = %d want 5", fake.lookupCount())
	}
	if svc.nodeSAs.cache.misses.Load() == 0 || svc.nodeSAs.cache.hits.Load() == 0 {
		t.Errorf("cache counters not exercised: hits=%d misses=%d", svc.nodeSAs.cache.hits.Load(), svc.nodeSAs.cache.misses.Load())
	}
}

func TestNodeServiceAccountCacheInvalidation(t *testing.T) {
	fake := newFakeNodeSAStore()
	svc := newNodeSATestService(t, fake, time.Minute)
	ctx := context.Background()
	credential := seedNodeSA(t, svc, fake, NodeServiceAccountRecord{
		ID:         "sa_1",
		NodeID:     "node_1",
		NodeName:   "edge-1",
		Name:       "default",
		Enabled:    true,
		Scopes:     []string{ScopeConsoleRead},
		Namespaces: []string{"ns_a"},
	})
	if _, err := svc.AuthenticateNodeServiceAccount(ctx, credential); err != nil {
		t.Fatalf("warm cache: %v", err)
	}
	rotated, rotatedHash, err := svc.IssueNodeServiceAccountCredential()
	if err != nil {
		t.Fatalf("issue rotated credential: %v", err)
	}
	fake.rotate("sa_1", rotatedHash)
	svc.InvalidateNodeServiceAccounts("node_1")
	if _, err := svc.AuthenticateNodeServiceAccount(ctx, credential); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("old credential after rotation err = %v, want ErrUnauthorized", err)
	}
	if _, err := svc.AuthenticateNodeServiceAccount(ctx, rotated); err != nil {
		t.Errorf("new credential after rotation rejected: %v", err)
	}

	fake.setEnabled("sa_1", false)
	svc.InvalidateNodeServiceAccounts("node_1")
	if _, err := svc.AuthenticateNodeServiceAccount(ctx, rotated); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("credential after disable err = %v, want ErrUnauthorized", err)
	}
	fake.setEnabled("sa_1", true)
	svc.InvalidateNodeServiceAccounts("node_1")
	if _, err := svc.AuthenticateNodeServiceAccount(ctx, rotated); err != nil {
		t.Fatalf("re-enabled credential rejected: %v", err)
	}
	fake.delete("sa_1")
	svc.InvalidateNodeServiceAccounts("node_1")
	if _, err := svc.AuthenticateNodeServiceAccount(ctx, rotated); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("credential after delete err = %v, want ErrUnauthorized", err)
	}

	fake2 := newFakeNodeSAStore()
	svc2 := newNodeSATestService(t, fake2, time.Minute)
	credential2 := seedNodeSA(t, svc2, fake2, NodeServiceAccountRecord{
		ID:         "sa_2",
		NodeID:     "node_2",
		NodeName:   "edge-2",
		Name:       "default",
		Enabled:    true,
		Scopes:     []string{ScopeConsoleRead},
		Namespaces: []string{"ns_a"},
	})
	if _, err := svc2.AuthenticateNodeServiceAccount(ctx, credential2); err != nil {
		t.Fatalf("warm cache 2: %v", err)
	}
	svc2.BumpNodeServiceAccountGeneration()
	if _, err := svc2.AuthenticateNodeServiceAccount(ctx, credential2); err != nil {
		t.Errorf("valid credential after generation bump rejected: %v", err)
	}
	if fake2.lookupCount() != 2 {
		t.Errorf("generation bump should force source re-read, lookups = %d want 2", fake2.lookupCount())
	}
}

func TestNodeServiceAccountConcurrentInvalidation(t *testing.T) {
	fake := newFakeNodeSAStore()
	svc := newNodeSATestService(t, fake, time.Minute)
	ctx := context.Background()
	credential := seedNodeSA(t, svc, fake, NodeServiceAccountRecord{
		ID:         "sa_1",
		NodeID:     "node_1",
		NodeName:   "edge-1",
		Name:       "default",
		Enabled:    true,
		Scopes:     []string{ScopeConsoleRead},
		Namespaces: []string{"ns_a"},
	})
	if _, err := svc.AuthenticateNodeServiceAccount(ctx, credential); err != nil {
		t.Fatalf("warm cache: %v", err)
	}
	start := make(chan struct{})
	stop := make(chan struct{})
	errs := make(chan error, 4)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for {
				select {
				case <-stop:
					return
				default:
				}
				_, err := svc.AuthenticateNodeServiceAccount(ctx, credential)
				if err != nil && !errors.Is(err, ErrUnauthorized) {
					select {
					case errs <- err:
					default:
					}
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		for i := 0; i < 50; i++ {
			fake.setEnabled("sa_1", i%2 == 0)
			svc.InvalidateNodeServiceAccounts("node_1")
		}
		fake.setEnabled("sa_1", false)
		svc.InvalidateNodeServiceAccounts("node_1")
		close(stop)
	}()
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent invalidation produced unexpected error: %v", err)
	}
	if p, err := svc.AuthenticateNodeServiceAccount(ctx, credential); !errors.Is(err, ErrUnauthorized) || p != nil {
		t.Errorf("final disabled credential: principal=%v err=%v want ErrUnauthorized", p, err)
	}
}

func TestNodeServiceAccountInvalidationDuringLookup(t *testing.T) {
	fake := newFakeNodeSAStore()
	svc := newNodeSATestService(t, fake, time.Minute)
	ctx := context.Background()
	credential := seedNodeSA(t, svc, fake, NodeServiceAccountRecord{
		ID:         "sa_1",
		NodeID:     "node_1",
		NodeName:   "edge-1",
		Name:       "default",
		Enabled:    true,
		Scopes:     []string{ScopeConsoleRead},
		Namespaces: []string{"ns_a"},
	})
	started := make(chan struct{})
	release := make(chan struct{})
	fake.setGetHook(func() {
		select {
		case <-started:
		default:
			close(started)
		}
		<-release
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = svc.AuthenticateNodeServiceAccount(ctx, credential)
	}()
	<-started
	rotated, rotatedHash, err := svc.IssueNodeServiceAccountCredential()
	if err != nil {
		t.Fatalf("issue rotated credential: %v", err)
	}
	fake.rotate("sa_1", rotatedHash)
	svc.InvalidateNodeServiceAccounts("node_1")
	close(release)
	<-done
	fake.setGetHook(nil)
	if p, err := svc.AuthenticateNodeServiceAccount(ctx, credential); !errors.Is(err, ErrUnauthorized) || p != nil {
		t.Errorf("stale credential cached during rotation: principal=%v err=%v want ErrUnauthorized", p, err)
	}
	p, err := svc.AuthenticateNodeServiceAccount(ctx, rotated)
	if err != nil {
		t.Fatalf("rotated credential rejected: %v", err)
	}
	if p == nil || p.Kind != PrincipalNodeServiceAccount {
		t.Errorf("rotated principal = %+v, want kind %q", p, PrincipalNodeServiceAccount)
	}
}

func TestServiceNodeServiceAccountWiring(t *testing.T) {
	ctx := context.Background()
	nilSvc := newNodeSATestService(t, nil, time.Minute)
	if _, err := nilSvc.AuthenticateNodeServiceAccount(ctx, NodeServiceAccountCredentialPrefix+strings.Repeat("A", nodeServiceAccountCredentialDigestLen)); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("nil store auth err = %v, want ErrUnauthorized", err)
	}
	credential, hash, err := nilSvc.IssueNodeServiceAccountCredential()
	if err != nil {
		t.Fatalf("issue credential: %v", err)
	}
	if !isNodeServiceAccountToken(credential) || hash != hashNodeServiceAccountToken(credential) {
		t.Errorf("issued credential = %q hash = %q not consistent", credential, hash)
	}
	nilSvc.InvalidateNodeServiceAccounts("node_x")
	nilSvc.BumpNodeServiceAccountGeneration()

	fake := newFakeNodeSAStore()
	svc := newNodeSATestService(t, fake, time.Minute)
	credential = seedNodeSA(t, svc, fake, NodeServiceAccountRecord{
		ID:         "sa_wired",
		NodeID:     "node_wired",
		NodeName:   "edge-wired",
		Name:       "default",
		Enabled:    true,
		Scopes:     []string{ScopeConsoleRead, ScopeConsoleWrite},
		Namespaces: []string{"ns_a"},
	})
	for i := 0; i < 2; i++ {
		if _, err := svc.AuthenticateNodeServiceAccount(ctx, credential); err != nil {
			t.Fatalf("wired authenticate %d: %v", i, err)
		}
	}
	if fake.lookupCount() != 1 {
		t.Errorf("service wiring should cache by default, lookups = %d want 1", fake.lookupCount())
	}

	fakeNoCache := newFakeNodeSAStore()
	svcNoCache := newNodeSATestService(t, fakeNoCache, -1)
	credentialNoCache := seedNodeSA(t, svcNoCache, fakeNoCache, NodeServiceAccountRecord{
		ID:         "sa_nc",
		NodeID:     "node_nc",
		NodeName:   "edge-nc",
		Name:       "default",
		Enabled:    true,
		Scopes:     []string{ScopeConsoleRead},
		Namespaces: []string{"ns_a"},
	})
	for i := 0; i < 2; i++ {
		if _, err := svcNoCache.AuthenticateNodeServiceAccount(ctx, credentialNoCache); err != nil {
			t.Fatalf("no-cache authenticate %d: %v", i, err)
		}
	}
	if fakeNoCache.lookupCount() != 2 {
		t.Errorf("cache disabled service lookup count = %d, want 2", fakeNoCache.lookupCount())
	}
}
