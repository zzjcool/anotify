package server

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/store"
)

func cliAccessWriteBody(rv string, enabled bool, scopes, namespaces []string) map[string]any {
	meta := map[string]any{}
	if rv != "" {
		meta["resourceVersion"] = rv
	}
	return map[string]any{
		"apiVersion": "anotify/v1",
		"kind":       kindNodeCLIAccess,
		"metadata":   meta,
		"spec": map[string]any{
			"enabled":    enabled,
			"scopes":     scopes,
			"namespaces": namespaces,
		},
	}
}

func cliAccessRV(t *testing.T, doc map[string]any) string {
	t.Helper()
	meta := nodeObject(t, doc, "metadata")
	rv, _ := meta["resourceVersion"].(string)
	if rv == "" {
		t.Fatalf("metadata.resourceVersion is empty: %v", meta)
	}
	return rv
}

func TestNodeCLIAccessCredentialFormat(t *testing.T) {
	token, hash, err := newNodeCLIAccessCredential()
	if err != nil {
		t.Fatalf("generate credential: %v", err)
	}
	if !strings.HasPrefix(token, nodeCLIAccessCredentialPrefix) {
		t.Fatalf("credential prefix = %q, want %q", token, nodeCLIAccessCredentialPrefix)
	}
	if strings.HasPrefix(token, "ant_") {
		t.Fatalf("credential must not share node token/api key prefix: %q", token)
	}
	if hash != hashNodeCLIAccessCredential(token) {
		t.Fatalf("hash mismatch: %q vs %q", hash, hashNodeCLIAccessCredential(token))
	}
	if len(hash) != 64 {
		t.Fatalf("hash length = %d, want 64", len(hash))
	}
	other, otherHash, err := newNodeCLIAccessCredential()
	if err != nil {
		t.Fatalf("generate second credential: %v", err)
	}
	if other == token || otherHash == hash {
		t.Fatalf("two credentials must differ: %q %q", token, other)
	}
}

func TestNodeCLIAccessDefaultRead(t *testing.T) {
	env := newNodeTestEnv(t)
	env.createNode("cli-default", nil)
	rr := env.do(http.MethodGet, "/v1/nodes/cli-default/cli-access", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET cli-access = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}
	doc := decodeNodeDoc(t, rr)
	if doc["apiVersion"] != "anotify/v1" || doc["kind"] != kindNodeCLIAccess {
		t.Fatalf("envelope identity = %v/%v", doc["apiVersion"], doc["kind"])
	}
	if got := nodeString(t, doc, "metadata", "name"); got != "cli-default" {
		t.Fatalf("metadata.name = %q, want cli-default", got)
	}
	cliAccessRV(t, doc)
	if got := nodeValue(t, doc, "spec", "enabled"); got != false {
		t.Fatalf("spec.enabled = %v, want false", got)
	}
	if scopes := nodeSlice(t, doc, "spec", "scopes"); len(scopes) != 0 {
		t.Fatalf("spec.scopes = %v, want []", scopes)
	}
	if namespaces := nodeSlice(t, doc, "spec", "namespaces"); len(namespaces) != 0 {
		t.Fatalf("spec.namespaces = %v, want []", namespaces)
	}
	if got := nodeValue(t, doc, "status", "credentialIssued"); got != false {
		t.Fatalf("status.credentialIssued = %v, want false", got)
	}
	if got := nodeValue(t, doc, "status", "credentialVersion").(float64); got != 0 {
		t.Fatalf("status.credentialVersion = %v, want 0", got)
	}
	if _, ok := nodeObject(t, doc, "status")["rotatedAt"]; ok {
		t.Fatalf("default status must not include rotatedAt: %s", rr.Body.String())
	}
	raw := rr.Body.String()
	for _, forbidden := range []string{"credentialHash", "ancli_", "token"} {
		if strings.Contains(raw, forbidden) {
			t.Fatalf("response leaks %q: %s", forbidden, raw)
		}
	}
	rr = env.do(http.MethodGet, "/v1/nodes/cli-missing/cli-access", nil)
	wantStatus(t, rr, http.StatusNotFound, reasonNotFound)
}

func TestNodeCLIAccessPutValidationAndCAS(t *testing.T) {
	env := newNodeTestEnv(t)
	env.createNode("cli-cas", nil)
	path := "/v1/nodes/cli-cas/cli-access"
	ctx := context.Background()
	uid, _ := env.nodeRV("cli-cas")

	rr := env.do(http.MethodGet, path, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET default = %d (body=%s)", rr.Code, rr.Body.String())
	}
	rv := cliAccessRV(t, decodeNodeDoc(t, rr))

	rr = env.do(http.MethodPut, path, cliAccessWriteBody("", true, []string{"console:read"}, []string{env.ns.Slug}))
	wantStatus(t, rr, http.StatusBadRequest, reasonResourceVersionRequired)

	rr = env.do(http.MethodPut, path, cliAccessWriteBody("bad", true, []string{"console:read"}, []string{env.ns.Slug}))
	wantStatus(t, rr, http.StatusBadRequest, reasonResourceVersionInvalid)

	rr = env.do(http.MethodPut, path, cliAccessWriteBody("rv1:"+uid+":99", true, []string{"console:read"}, []string{env.ns.Slug}))
	conflict := wantStatus(t, rr, http.StatusConflict, reasonResourceVersionConflict)
	cur := nodeObject(t, conflict, "details", "current")
	if cur["resourceVersion"] != rv {
		t.Fatalf("conflict details.current.resourceVersion = %v, want %q", cur["resourceVersion"], rv)
	}

	body := cliAccessWriteBody(rv, true, []string{"console:read"}, []string{env.ns.Slug})
	body["unknown"] = true
	rr = env.do(http.MethodPut, path, body)
	wantStatus(t, rr, http.StatusBadRequest, reasonUnknownField)

	body = cliAccessWriteBody(rv, true, []string{"console:read"}, []string{env.ns.Slug})
	body["status"] = map[string]any{"credentialIssued": true}
	rr = env.do(http.MethodPut, path, body)
	wantStatus(t, rr, http.StatusBadRequest, reasonStatusNotWritable)

	body = cliAccessWriteBody(rv, true, []string{"console:read"}, []string{env.ns.Slug})
	body["kind"] = kindNode
	rr = env.do(http.MethodPut, path, body)
	wantStatus(t, rr, http.StatusBadRequest, reasonKindMismatch)

	body = cliAccessWriteBody(rv, true, []string{"console:read"}, []string{env.ns.Slug})
	body["metadata"] = map[string]any{"name": "other-node", "resourceVersion": rv}
	rr = env.do(http.MethodPut, path, body)
	wantStatus(t, rr, http.StatusBadRequest, reasonNameImmutable)

	rr = env.do(http.MethodPut, path, cliAccessWriteBody(rv, true, []string{"admin"}, []string{env.ns.Slug}))
	wantStatus(t, rr, http.StatusBadRequest, reasonValueInvalid)
	expectCauseField(t, rr, "spec.scopes[0]")

	rr = env.do(http.MethodPut, path, cliAccessWriteBody(rv, true, nil, []string{env.ns.Slug}))
	wantStatus(t, rr, http.StatusBadRequest, reasonValueInvalid)
	expectCauseField(t, rr, "spec.scopes")

	rr = env.do(http.MethodPut, path, cliAccessWriteBody(rv, true, []string{"console:read"}, []string{"*"}))
	wantStatus(t, rr, http.StatusBadRequest, reasonValueInvalid)
	expectCauseField(t, rr, "spec.namespaces[0]")

	rr = env.do(http.MethodPut, path, cliAccessWriteBody(rv, true, []string{"console:read"}, []string{"no-such-ns"}))
	wantStatus(t, rr, http.StatusBadRequest, reasonValueInvalid)
	expectCauseField(t, rr, "spec.namespaces[0]")

	rr = env.do(http.MethodGet, path, nil)
	before := decodeNodeDoc(t, rr)
	if got := nodeValue(t, before, "metadata", "resourceVersion"); got != rv {
		t.Fatalf("failed writes must not bump resourceVersion: %q -> %v", rv, got)
	}
	if got := nodeValue(t, before, "spec", "enabled"); got != false {
		t.Fatalf("failed writes must not enable access: %v", got)
	}

	beta, err := env.db.CreateNamespace(ctx, "beta", "Beta")
	if err != nil {
		t.Fatalf("create beta namespace: %v", err)
	}
	rr = env.do(http.MethodPut, path, cliAccessWriteBody(rv, false, []string{"console:read"}, []string{beta.ID}))
	if rr.Code != http.StatusOK {
		t.Fatalf("PUT disabled with id namespace = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}
	doc := decodeNodeDoc(t, rr)
	if got := nodeValue(t, doc, "spec", "namespaces").([]any); len(got) != 1 || got[0] != beta.Slug {
		t.Fatalf("namespaces canonicalization = %v, want [%s]", got, beta.Slug)
	}

	rr = env.do(http.MethodGet, path, nil)
	fresh := decodeNodeDoc(t, rr)
	if got := nodeValue(t, fresh, "spec", "enabled"); got != false {
		t.Fatalf("failed writes must not enable access: %v", got)
	}
	if got := nodeValue(t, fresh, "metadata", "resourceVersion"); got == rv {
		t.Fatalf("successful PUT must bump resourceVersion, stayed %q", rv)
	}
}

func TestNodeCLIAccessLifecycleAuditAndNoSecretLeak(t *testing.T) {
	env := newNodeTestEnv(t)
	env.createNode("cli-life", nil)
	var logs bytes.Buffer
	env.deps.Log = slog.New(slog.NewTextHandler(&logs, nil))
	ctx := context.Background()
	path := "/v1/nodes/cli-life/cli-access"
	node, err := env.db.GetNodeByName(ctx, "cli-life")
	if err != nil {
		t.Fatalf("get node: %v", err)
	}

	rr := env.do(http.MethodGet, path, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET default = %d (body=%s)", rr.Code, rr.Body.String())
	}
	rv := cliAccessRV(t, decodeNodeDoc(t, rr))

	rr = env.do(http.MethodPut, path, cliAccessWriteBody(rv, true,
		[]string{"console:write", "console:read", "console:read"}, []string{env.ns.Slug}))
	if rr.Code != http.StatusOK {
		t.Fatalf("enable cli access = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}
	doc := decodeNodeDoc(t, rr)
	spec := nodeObject(t, doc, "spec")
	if spec["enabled"] != true {
		t.Fatalf("spec.enabled = %v, want true", spec["enabled"])
	}
	if scopes := spec["scopes"].([]any); len(scopes) != 2 || scopes[0] != "console:write" || scopes[1] != "console:read" {
		t.Fatalf("scopes = %v, want deduped console:write,console:read", scopes)
	}
	status := nodeObject(t, doc, "status")
	if status["credentialIssued"] != true || status["credentialVersion"].(float64) != 1 {
		t.Fatalf("status after enable = %v", status)
	}
	if rotated, _ := status["rotatedAt"].(string); rotated == "" {
		t.Fatalf("status.rotatedAt missing after enable: %v", status)
	}
	rv2 := cliAccessRV(t, doc)
	if rv2 == rv {
		t.Fatalf("enable must bump resourceVersion: %q", rv2)
	}
	env.api.cliMu.Lock()
	hash1 := ""
	if acct := env.api.cliAccounts[node.ID]; acct != nil {
		hash1 = acct.CredentialHash
	}
	env.api.cliMu.Unlock()
	if len(hash1) != 64 {
		t.Fatalf("stored credential hash length = %d, want 64", len(hash1))
	}
	if strings.Contains(rr.Body.String(), hash1) || strings.Contains(rr.Body.String(), nodeCLIAccessCredentialPrefix) {
		t.Fatalf("enable response leaks credential material: %s", rr.Body.String())
	}
	if !strings.Contains(logs.String(), "event=api.nodes.cli_access_updated") || !strings.Contains(logs.String(), "actor="+nodeTestUserID) {
		t.Fatalf("update audit log missing: %s", logs.String())
	}
	rotatedAt1, _ := status["rotatedAt"].(string)

	rr = env.do(http.MethodPut, path, cliAccessWriteBody(rv2, true, []string{"console:read"}, []string{env.ns.Slug}))
	if rr.Code != http.StatusOK {
		t.Fatalf("update scopes = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}
	doc = decodeNodeDoc(t, rr)
	status = nodeObject(t, doc, "status")
	if status["credentialVersion"].(float64) != 1 {
		t.Fatalf("updating enabled account must not rotate credential: %v", status)
	}
	env.api.cliMu.Lock()
	if acct := env.api.cliAccounts[node.ID]; acct == nil || acct.CredentialHash != hash1 {
		env.api.cliMu.Unlock()
		t.Fatalf("enabled update changed credential hash unexpectedly")
	}
	env.api.cliMu.Unlock()
	rv3 := cliAccessRV(t, doc)

	rr = env.do(http.MethodPost, path+"/rotate", map[string]any{"force": true})
	wantStatus(t, rr, http.StatusBadRequest, reasonUnknownField)

	rr = env.do(http.MethodPost, path+"/rotate", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("rotate = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}
	doc = decodeNodeDoc(t, rr)
	status = nodeObject(t, doc, "status")
	if status["credentialIssued"] != true || status["credentialVersion"].(float64) != 2 {
		t.Fatalf("status after rotate = %v", status)
	}
	rotatedAt2, _ := status["rotatedAt"].(string)
	if rotatedAt2 == "" {
		t.Fatalf("rotatedAt missing after rotate: %v", status)
	}
	if rotatedAt1 != "" && rotatedAt2 < rotatedAt1 {
		t.Fatalf("rotatedAt went backwards: %q -> %q", rotatedAt1, rotatedAt2)
	}
	env.api.cliMu.Lock()
	hash2 := ""
	if acct := env.api.cliAccounts[node.ID]; acct != nil {
		hash2 = acct.CredentialHash
	}
	env.api.cliMu.Unlock()
	if hash2 == "" || hash2 == hash1 {
		t.Fatalf("rotate must change credential hash")
	}
	if strings.Contains(rr.Body.String(), hash2) || strings.Contains(rr.Body.String(), nodeCLIAccessCredentialPrefix) {
		t.Fatalf("rotate response leaks credential material: %s", rr.Body.String())
	}
	if !strings.Contains(logs.String(), "event=api.nodes.cli_access_rotated") {
		t.Fatalf("rotate audit log missing: %s", logs.String())
	}
	rv4 := cliAccessRV(t, doc)
	rr = env.do(http.MethodPut, path, cliAccessWriteBody(rv3, true, []string{"console:read"}, []string{env.ns.Slug}))
	wantStatus(t, rr, http.StatusConflict, reasonResourceVersionConflict)

	rr = env.do(http.MethodPut, path, cliAccessWriteBody(rv4, false, []string{"console:read"}, []string{env.ns.Slug}))
	if rr.Code != http.StatusOK {
		t.Fatalf("disable = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}
	doc = decodeNodeDoc(t, rr)
	status = nodeObject(t, doc, "status")
	if status["credentialIssued"] != false || status["credentialVersion"].(float64) != 2 {
		t.Fatalf("status after disable = %v", status)
	}
	if strings.Contains(rr.Body.String(), hash2) {
		t.Fatalf("disable response leaks credential hash: %s", rr.Body.String())
	}
	rv5 := cliAccessRV(t, doc)

	rr = env.do(http.MethodPost, path+"/rotate", nil)
	wantStatus(t, rr, http.StatusConflict, "cli_access_disabled")

	rr = env.do(http.MethodPut, path, cliAccessWriteBody(rv5, true, []string{"console:read"}, []string{env.ns.Slug}))
	if rr.Code != http.StatusOK {
		t.Fatalf("re-enable = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}
	doc = decodeNodeDoc(t, rr)
	status = nodeObject(t, doc, "status")
	if status["credentialIssued"] != true || status["credentialVersion"].(float64) != 3 {
		t.Fatalf("status after re-enable = %v", status)
	}
	env.api.cliMu.Lock()
	hash3 := ""
	if acct := env.api.cliAccounts[node.ID]; acct != nil {
		hash3 = acct.CredentialHash
	}
	env.api.cliMu.Unlock()
	if hash3 == "" || hash3 == hash2 {
		t.Fatalf("re-enable must issue a fresh credential")
	}
	if strings.Contains(logs.String(), hash1) || strings.Contains(logs.String(), hash2) || strings.Contains(logs.String(), hash3) {
		t.Fatalf("audit logs must not contain credential hashes: %s", logs.String())
	}

	_, nodeRV := env.nodeRV("cli-life")
	rr = env.do(http.MethodDelete, "/v1/nodes/cli-life?resourceVersion="+nodeRV, nil)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("delete node = %d, want 204 (body=%s)", rr.Code, rr.Body.String())
	}
	env.api.cliMu.Lock()
	_, exists := env.api.cliAccounts[node.ID]
	env.api.cliMu.Unlock()
	if exists {
		t.Fatalf("deleting node must revoke and clear cli access state")
	}
	rr = env.do(http.MethodGet, path, nil)
	wantStatus(t, rr, http.StatusNotFound, reasonNotFound)
}

func TestNodeCLIAccessAuthorization(t *testing.T) {
	env := newResourceEnv(t, resourceEnvOpts{})
	provider := staticCredentialProvider{
		token: "cli-sa-token",
		principal: &Principal{
			Kind:              PrincipalNodeServiceAccount,
			NodeID:            "node-sa",
			ServiceAccountID:  "default",
			Scopes:            []string{principalScopeConsoleRead, principalScopeConsoleWrite},
			AllowedNamespaces: []string{"default"},
			Credential:        principalCredentialNodeSA,
		},
	}
	chain := newCredentialChain(env.DB, env.Sessions.Middleware, nil, provider)
	env.Deps.Session = chain.Require
	api := newNodeAPI(env.Deps)
	api.register(env.Mux)
	node := &store.Node{Name: "cli-auth"}
	if _, err := env.DB.CreateNode(context.Background(), node); err != nil {
		t.Fatalf("create node: %v", err)
	}
	path := "/v1/nodes/cli-auth/cli-access"
	do := func(method, target, token string, body any) *httptest.ResponseRecorder {
		var reader *bytes.Reader
		if body != nil {
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatalf("marshal body: %v", err)
			}
			reader = bytes.NewReader(raw)
		} else {
			reader = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, target, reader)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rr := httptest.NewRecorder()
		env.Mux.ServeHTTP(rr, req)
		return rr
	}

	rr := env.do(http.MethodGet, path, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("session GET cli-access = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}
	rv := cliAccessRV(t, decodeNodeDoc(t, rr))
	validBody := cliAccessWriteBody(rv, true, []string{principalScopeConsoleRead}, []string{env.NS.Slug})

	rr = env.anon(http.MethodGet, path, nil)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous GET = %d, want 401 (body=%s)", rr.Code, rr.Body.String())
	}
	rr = env.anon(http.MethodPut, path, validBody)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous PUT = %d, want 401 (body=%s)", rr.Code, rr.Body.String())
	}
	rr = env.anon(http.MethodPost, path+"/rotate", nil)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous rotate = %d, want 401 (body=%s)", rr.Code, rr.Body.String())
	}

	rr = do(http.MethodGet, path, provider.token, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("node sa GET cli-access = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}
	rr = do(http.MethodPut, path, provider.token, validBody)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("node sa PUT cli-access = %d, want 403 (body=%s)", rr.Code, rr.Body.String())
	}
	rr = do(http.MethodPost, path+"/rotate", provider.token, nil)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("node sa rotate cli-access = %d, want 403 (body=%s)", rr.Code, rr.Body.String())
	}
	rr = do(http.MethodGet, path, provider.token, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("node sa GET after forbidden writes = %d (body=%s)", rr.Code, rr.Body.String())
	}
	if got := nodeValue(t, decodeNodeDoc(t, rr), "spec", "enabled"); got != false {
		t.Fatalf("node sa forbidden writes must not mutate config: %v", got)
	}
}
