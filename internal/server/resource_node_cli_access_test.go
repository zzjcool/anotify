package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/protocol"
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

func cloneMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		if m, ok := v.(map[string]any); ok {
			out[k] = cloneMap(m)
			continue
		}
		out[k] = v
	}
	return out
}

func TestNodeCLIAccessCredentialFormat(t *testing.T) {
	token, hash, err := store.NewNodeCLIServiceAccountCredential()
	if err != nil {
		t.Fatalf("generate credential: %v", err)
	}
	if !strings.HasPrefix(token, auth.NodeServiceAccountCredentialPrefix) {
		t.Fatalf("credential prefix = %q, want %q", token, auth.NodeServiceAccountCredentialPrefix)
	}
	if len(token) != len(auth.NodeServiceAccountCredentialPrefix)+43 {
		t.Fatalf("credential length = %d, want %d", len(token), len(auth.NodeServiceAccountCredentialPrefix)+43)
	}
	for _, prefix := range []string{"ant_node_", "ant_send_", "ant_key_", "tok_"} {
		if strings.HasPrefix(token, prefix) {
			t.Fatalf("credential collides with %q: %q", prefix, token)
		}
	}
	if hash != store.HashNodeCLIServiceAccountCredential(token) || len(hash) != 64 {
		t.Fatalf("credential hash mismatch: %q", hash)
	}
	other, otherHash, err := store.NewNodeCLIServiceAccountCredential()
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
	node, err := env.db.GetNodeByName(context.Background(), "cli-default")
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	acct, err := env.db.GetNodeCLIServiceAccount(context.Background(), node.ID, store.NodeCLIServiceAccountDefaultName)
	if err != nil {
		t.Fatalf("get cli account: %v", err)
	}
	meta := nodeObject(t, doc, "metadata")
	if meta["uid"] != acct.ID || !strings.HasPrefix(acct.ID, "nsa_") {
		t.Fatalf("metadata.uid = %v, want %q", meta["uid"], acct.ID)
	}
	if meta["resourceVersion"] != store.ResourceVersion(acct.ID, acct.ResourceVersion) {
		t.Fatalf("metadata.resourceVersion = %v, want %q", meta["resourceVersion"], store.ResourceVersion(acct.ID, acct.ResourceVersion))
	}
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
	status := nodeObject(t, doc, "status")
	if _, ok := status["rotatedAt"]; ok {
		t.Fatalf("default status must not include rotatedAt: %s", rr.Body.String())
	}
	if _, ok := status["lastUsedAt"]; ok {
		t.Fatalf("default status must not include lastUsedAt: %s", rr.Body.String())
	}
	raw := rr.Body.String()
	for _, forbidden := range []string{"credentialHash", auth.NodeServiceAccountCredentialPrefix, "token"} {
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

	rr := env.do(http.MethodGet, path, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET default = %d (body=%s)", rr.Code, rr.Body.String())
	}
	doc := decodeNodeDoc(t, rr)
	rv := cliAccessRV(t, doc)
	accountUID, _ := nodeObject(t, doc, "metadata")["uid"].(string)
	if !strings.HasPrefix(accountUID, "nsa_") {
		t.Fatalf("metadata.uid = %q, want nsa_ account id", accountUID)
	}

	rr = env.do(http.MethodPut, path, cliAccessWriteBody("", true, []string{"console:read"}, []string{env.ns.Slug}))
	wantStatus(t, rr, http.StatusBadRequest, reasonResourceVersionRequired)

	rr = env.do(http.MethodPut, path, cliAccessWriteBody("bad", true, []string{"console:read"}, []string{env.ns.Slug}))
	wantStatus(t, rr, http.StatusBadRequest, reasonResourceVersionInvalid)

	rr = env.do(http.MethodPut, path, cliAccessWriteBody("rv1:nsa_other:99", true, []string{"console:read"}, []string{env.ns.Slug}))
	conflict := wantStatus(t, rr, http.StatusConflict, reasonResourceVersionConflict)
	cur := nodeObject(t, conflict, "details", "current")
	if cur["resourceVersion"] != rv {
		t.Fatalf("conflict details.current.resourceVersion = %v, want %q", cur["resourceVersion"], rv)
	}

	nodeDoc := env.createNode("cli-node-token", nil)
	meta := nodeObject(t, nodeDoc, "metadata")
	nodeRV, _ := meta["resourceVersion"].(string)
	nodeUID, _ := meta["uid"].(string)
	if nodeRV == "" || nodeUID == "" || nodeUID == accountUID {
		t.Fatalf("node identity invalid: uid=%q rv=%q", nodeUID, nodeRV)
	}
	nodePath := "/v1/nodes/cli-node-token/cli-access"
	rr = env.do(http.MethodGet, nodePath, nil)
	nodeCLIRV := cliAccessRV(t, decodeNodeDoc(t, rr))
	nodeCLIUID := nodeObject(t, decodeNodeDoc(t, rr), "metadata")["uid"].(string)
	if nodeCLIUID == nodeUID {
		t.Fatalf("cli access uid collides with node uid: %q", nodeUID)
	}
	rr = env.do(http.MethodPut, nodePath, cliAccessWriteBody(nodeRV, true, []string{"console:read"}, []string{env.ns.Slug}))
	conflict = wantStatus(t, rr, http.StatusConflict, reasonResourceVersionConflict)
	if got := nodeObject(t, conflict, "details", "current")["resourceVersion"]; got != nodeCLIRV {
		t.Fatalf("node token reuse conflict current = %v, want %q", got, nodeCLIRV)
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

	for _, key := range []string{"apiVersion", "kind", "metadata", "spec"} {
		body = cliAccessWriteBody(rv, true, []string{"console:read"}, []string{env.ns.Slug})
		delete(body, key)
		rr = env.do(http.MethodPut, path, body)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("missing %s = %d, want 400 (body=%s)", key, rr.Code, rr.Body.String())
		}
		body = cliAccessWriteBody(rv, true, []string{"console:read"}, []string{env.ns.Slug})
		body[key] = nil
		rr = env.do(http.MethodPut, path, body)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("null %s = %d, want 400 (body=%s)", key, rr.Code, rr.Body.String())
		}
	}
	body = cliAccessWriteBody(rv, true, []string{"console:read"}, []string{env.ns.Slug})
	body["spec"] = map[string]any{}
	rr = env.do(http.MethodPut, path, body)
	wantStatus(t, rr, http.StatusBadRequest, reasonValueInvalid)
	for _, key := range []string{"enabled", "scopes", "namespaces"} {
		body = cliAccessWriteBody(rv, true, []string{"console:read"}, []string{env.ns.Slug})
		delete(body["spec"].(map[string]any), key)
		rr = env.do(http.MethodPut, path, body)
		wantStatus(t, rr, http.StatusBadRequest, reasonValueInvalid)
		body = cliAccessWriteBody(rv, true, []string{"console:read"}, []string{env.ns.Slug})
		body["spec"].(map[string]any)[key] = nil
		rr = env.do(http.MethodPut, path, body)
		wantStatus(t, rr, http.StatusBadRequest, reasonValueInvalid)
	}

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
	doc = decodeNodeDoc(t, rr)
	if got := nodeValue(t, doc, "spec", "namespaces").([]any); len(got) != 1 || got[0] != beta.Slug {
		t.Fatalf("namespaces canonicalization = %v, want [%s]", got, beta.Slug)
	}
	if got := nodeObject(t, doc, "metadata")["uid"]; got != accountUID {
		t.Fatalf("metadata.uid changed: %v -> %v", accountUID, got)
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
	var issued []string
	env.db.SetNodeCLIServiceAccountCredentialIssuer(func() (string, string, error) {
		token, hash, gerr := store.NewNodeCLIServiceAccountCredential()
		if gerr == nil {
			issued = append(issued, token)
		}
		return token, hash, gerr
	})

	rr := env.do(http.MethodGet, path, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET default = %d (body=%s)", rr.Code, rr.Body.String())
	}
	doc := decodeNodeDoc(t, rr)
	rv := cliAccessRV(t, doc)
	accountUID, _ := nodeObject(t, doc, "metadata")["uid"].(string)

	rr = env.do(http.MethodPut, path, cliAccessWriteBody(rv, true,
		[]string{"console:write", "console:read", "console:read"}, []string{env.ns.Slug}))
	if rr.Code != http.StatusOK {
		t.Fatalf("enable cli access = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}
	doc = decodeNodeDoc(t, rr)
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
	acct1, err := env.db.GetNodeCLIServiceAccount(ctx, node.ID, store.NodeCLIServiceAccountDefaultName)
	if err != nil {
		t.Fatalf("get account after enable: %v", err)
	}
	hash1 := acct1.CredentialHash
	if len(hash1) != 64 || len(issued) != 1 || hash1 != store.HashNodeCLIServiceAccountCredential(issued[0]) {
		t.Fatalf("issued credential state mismatch: hash=%q issued=%d", hash1, len(issued))
	}
	if nodeObject(t, doc, "metadata")["uid"] != acct1.ID || acct1.ID != accountUID {
		t.Fatalf("account uid mismatch: %q vs %q", accountUID, acct1.ID)
	}
	if strings.Contains(rr.Body.String(), hash1) || strings.Contains(rr.Body.String(), issued[0]) {
		t.Fatalf("enable response leaks credential material: %s", rr.Body.String())
	}
	if st, ok := env.deps.Hub.CLICredentialStatus(node.ID); !ok || st.State != protocol.CLICredentialStateActive || st.Version != 1 || st.PreviousValid {
		t.Fatalf("hub state after enable = %+v ok=%v", st, ok)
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
	acctUpdated, err := env.db.GetNodeCLIServiceAccount(ctx, node.ID, store.NodeCLIServiceAccountDefaultName)
	if err != nil || acctUpdated.CredentialHash != hash1 || len(issued) != 1 {
		t.Fatalf("enabled update changed credential hash unexpectedly: %+v err=%v issued=%d", acctUpdated, err, len(issued))
	}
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
	if rotatedAt2 == "" || (rotatedAt1 != "" && rotatedAt2 < rotatedAt1) {
		t.Fatalf("rotatedAt invalid: %q -> %q", rotatedAt1, rotatedAt2)
	}
	acct2, err := env.db.GetNodeCLIServiceAccount(ctx, node.ID, store.NodeCLIServiceAccountDefaultName)
	if err != nil {
		t.Fatalf("get account after rotate: %v", err)
	}
	hash2 := acct2.CredentialHash
	if hash2 == "" || hash2 == hash1 || len(issued) != 2 || acct2.PreviousCredentialHash != hash1 || acct2.PreviousCredentialExpiresAt != 0 {
		t.Fatalf("rotate overlap state mismatch: %+v issued=%d", acct2, len(issued))
	}
	if strings.Contains(rr.Body.String(), hash2) || strings.Contains(rr.Body.String(), issued[1]) {
		t.Fatalf("rotate response leaks credential material: %s", rr.Body.String())
	}
	if !strings.Contains(logs.String(), "event=api.nodes.cli_access_rotated") {
		t.Fatalf("rotate audit log missing: %s", logs.String())
	}
	if st, ok := env.deps.Hub.CLICredentialStatus(node.ID); !ok || st.State != protocol.CLICredentialStateActive ||
		st.Version != 2 || st.PreviousVersion != 1 || !st.PreviousValid {
		t.Fatalf("hub state after rotate = %+v ok=%v", st, ok)
	}
	if found, err := env.db.GetNodeCLIServiceAccountByCredentialHash(ctx, hash1, store.Now()); err != nil || found.ID != acct2.ID {
		t.Fatalf("previous credential should remain valid before ack: %+v err=%v", found, err)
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
	acctDisabled, err := env.db.GetNodeCLIServiceAccount(ctx, node.ID, store.NodeCLIServiceAccountDefaultName)
	if err != nil || acctDisabled.CredentialHash != "" || acctDisabled.PreviousCredentialHash != "" {
		t.Fatalf("disable must clear credential hashes: %+v err=%v", acctDisabled, err)
	}
	if strings.Contains(rr.Body.String(), hash2) {
		t.Fatalf("disable response leaks credential hash: %s", rr.Body.String())
	}
	if st, ok := env.deps.Hub.CLICredentialStatus(node.ID); !ok || st.State != protocol.CLICredentialStateRevoked ||
		st.Reason != protocol.CLICredentialRevokeDisabled {
		t.Fatalf("hub state after disable = %+v ok=%v", st, ok)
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
	acct3, err := env.db.GetNodeCLIServiceAccount(ctx, node.ID, store.NodeCLIServiceAccountDefaultName)
	if err != nil {
		t.Fatalf("get account after re-enable: %v", err)
	}
	hash3 := acct3.CredentialHash
	if hash3 == "" || hash3 == hash2 || len(issued) != 3 {
		t.Fatalf("re-enable must issue a fresh credential: hash=%q issued=%d", hash3, len(issued))
	}
	if st, ok := env.deps.Hub.CLICredentialStatus(node.ID); !ok || st.State != protocol.CLICredentialStateActive || st.Version != 3 {
		t.Fatalf("hub state after re-enable = %+v ok=%v", st, ok)
	}
	secrets := []string{hash1, hash2, hash3}
	secrets = append(secrets, issued...)
	for _, secret := range secrets {
		if secret != "" && strings.Contains(logs.String(), secret) {
			t.Fatalf("audit logs must not contain credential material: %s", logs.String())
		}
	}

	_, nodeRV := env.nodeRV("cli-life")
	rr = env.do(http.MethodDelete, "/v1/nodes/cli-life?resourceVersion="+nodeRV, nil)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("delete node = %d, want 204 (body=%s)", rr.Code, rr.Body.String())
	}
	if _, err := env.db.GetNodeCLIServiceAccount(ctx, node.ID, store.NodeCLIServiceAccountDefaultName); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("deleting node must cascade cli access row, got %v", err)
	}
	if _, err := env.db.GetNodeCLIServiceAccountByCredentialHash(ctx, hash3, store.Now()); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("deleting node must revoke credential hash, got %v", err)
	}
	if st, ok := env.deps.Hub.CLICredentialStatus(node.ID); !ok || st.State != protocol.CLICredentialStateRevoked ||
		st.Reason != protocol.CLICredentialRevokeDeleted {
		t.Fatalf("hub state after delete = %+v ok=%v", st, ok)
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

func TestNodeCLIAccessLocalPrincipal(t *testing.T) {
	env := newResourceEnv(t, resourceEnvOpts{})
	var logs bytes.Buffer
	env.Deps.Log = slog.New(slog.NewTextHandler(&logs, nil))
	provider := staticCredentialProvider{
		token: "local-token",
		principal: &Principal{
			Kind:     PrincipalLocal,
			LocalUID: "1000",
			Scopes:   []string{principalScopeConsoleRead, principalScopeConsoleWrite, principalScopeAdmin},
		},
	}
	chain := newCredentialChain(env.DB, env.Sessions.Middleware, nil, provider)
	env.Deps.Session = chain.Require
	api := newNodeAPI(env.Deps)
	api.register(env.Mux)
	node := &store.Node{Name: "cli-local"}
	if _, err := env.DB.CreateNode(context.Background(), node); err != nil {
		t.Fatalf("create node: %v", err)
	}
	path := "/v1/nodes/cli-local/cli-access"

	rr := env.do(http.MethodGet, path, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("session GET = %d (body=%s)", rr.Code, rr.Body.String())
	}
	rv := cliAccessRV(t, decodeNodeDoc(t, rr))
	raw, _ := json.Marshal(cliAccessWriteBody(rv, true, []string{principalScopeConsoleRead}, []string{env.NS.Slug}))
	req := httptest.NewRequest(http.MethodPut, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+provider.token)
	rr = httptest.NewRecorder()
	env.Mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("local PUT = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}
	if !strings.Contains(logs.String(), "actor=local:1000") {
		t.Fatalf("local actor audit log missing: %s", logs.String())
	}
	req = httptest.NewRequest(http.MethodPost, path+"/rotate", nil)
	req.Header.Set("Authorization", "Bearer "+provider.token)
	rr = httptest.NewRecorder()
	env.Mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("local rotate = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}
}

func TestNodeCLIAccessPersistsAcrossRestartAndAuthVerifier(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "restart.db")
	db1, err := store.Open(path)
	if err != nil {
		t.Fatalf("open db1: %v", err)
	}
	authSvc1, err := auth.NewService(db1, auth.Config{
		RPDisplayName:              "Anotify Test",
		RPID:                       "localhost",
		RPOrigins:                  []string{"http://localhost"},
		SessionTTL:                 time.Hour,
		NodeServiceAccountStore:    nodeServiceAccountStore{db: db1},
		NodeServiceAccountCacheTTL: time.Minute,
	})
	if err != nil {
		t.Fatalf("auth service 1: %v", err)
	}
	db1.SetNodeCLIServiceAccountInvalidator(authSvc1.InvalidateNodeServiceAccounts)
	var issued []string
	db1.SetNodeCLIServiceAccountCredentialIssuer(func() (string, string, error) {
		token, hash, ierr := authSvc1.IssueNodeServiceAccountCredential()
		if ierr == nil {
			issued = append(issued, token)
		}
		return token, hash, ierr
	})
	env := newNodeTestEnvOnDB(t, db1)
	env.deps.APIBaseURL = "http://hub.test"
	env.createNode("cli-restart", nil)
	node, err := db1.GetNodeByName(ctx, "cli-restart")
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	nodePath := "/v1/nodes/cli-restart/cli-access"
	rr := env.do(http.MethodGet, nodePath, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET before enable = %d (body=%s)", rr.Code, rr.Body.String())
	}
	rv := cliAccessRV(t, decodeNodeDoc(t, rr))
	rr = env.do(http.MethodPut, nodePath, cliAccessWriteBody(rv, true, []string{"console:read"}, []string{env.ns.Slug}))
	if rr.Code != http.StatusOK {
		t.Fatalf("enable = %d (body=%s)", rr.Code, rr.Body.String())
	}
	doc := decodeNodeDoc(t, rr)
	if len(issued) != 1 {
		t.Fatalf("issued credentials = %d, want 1", len(issued))
	}
	credential := issued[0]
	if !strings.HasPrefix(credential, auth.NodeServiceAccountCredentialPrefix) {
		t.Fatalf("issued credential prefix = %q", credential)
	}
	meta := nodeObject(t, doc, "metadata")
	accountUID, _ := meta["uid"].(string)
	savedRV := cliAccessRV(t, doc)
	acct1, err := db1.GetNodeCLIServiceAccount(ctx, node.ID, store.NodeCLIServiceAccountDefaultName)
	if err != nil {
		t.Fatalf("get saved account: %v", err)
	}
	hash1 := acct1.CredentialHash
	if hash1 != store.HashNodeCLIServiceAccountCredential(credential) {
		t.Fatalf("auth-issued credential hash mismatch")
	}
	p, err := authSvc1.AuthenticateNodeServiceAccount(ctx, credential)
	if err != nil {
		t.Fatalf("authenticate node sa: %v", err)
	}
	if p.Kind != auth.PrincipalNodeServiceAccount || p.NodeID != node.ID || p.ServiceAccountID != accountUID ||
		p.ServiceAccountName != store.NodeCLIServiceAccountDefaultName ||
		len(p.Scopes) != 1 || p.Scopes[0] != auth.ScopeConsoleRead ||
		len(p.AllowedNamespaces) != 1 || p.AllowedNamespaces[0] != env.ns.Slug {
		t.Fatalf("authenticated principal mismatch: %+v", p)
	}
	acctAfterUse, err := db1.GetNodeCLIServiceAccount(ctx, node.ID, store.NodeCLIServiceAccountDefaultName)
	if err != nil || acctAfterUse.LastUsedAt == nil {
		t.Fatalf("last used not persisted: %+v err=%v", acctAfterUse, err)
	}
	rr = env.do(http.MethodGet, nodePath, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET after use = %d (body=%s)", rr.Code, rr.Body.String())
	}
	if got, _ := nodeObject(t, decodeNodeDoc(t, rr), "status")["lastUsedAt"].(string); got == "" {
		t.Fatalf("status.lastUsedAt missing after credential use: %s", rr.Body.String())
	}
	if err := db1.Close(); err != nil {
		t.Fatalf("close db1: %v", err)
	}

	db2, err := store.Open(path)
	if err != nil {
		t.Fatalf("reopen db2: %v", err)
	}
	defer func() { _ = db2.Close() }()
	authSvc2, err := auth.NewService(db2, auth.Config{
		RPDisplayName:              "Anotify Test",
		RPID:                       "localhost",
		RPOrigins:                  []string{"http://localhost"},
		SessionTTL:                 time.Hour,
		NodeServiceAccountStore:    nodeServiceAccountStore{db: db2},
		NodeServiceAccountCacheTTL: time.Minute,
	})
	if err != nil {
		t.Fatalf("auth service 2: %v", err)
	}
	mux2 := http.NewServeMux()
	deps2 := &serverDeps{
		DB:         db2,
		Log:        slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
		Now:        nowMilli,
		Session:    stubUserSession(nodeTestUserID),
		APIBaseURL: "http://hub.test",
	}
	newNodeAPI(deps2).register(mux2)
	env2 := &nodeTestEnv{t: t, db: db2, mux: mux2, deps: deps2, ns: env.ns}
	rr = env2.do(http.MethodGet, nodePath, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET after restart = %d (body=%s)", rr.Code, rr.Body.String())
	}
	doc = decodeNodeDoc(t, rr)
	meta = nodeObject(t, doc, "metadata")
	if meta["uid"] != accountUID || meta["resourceVersion"] != savedRV {
		t.Fatalf("restart lost identity/version: uid=%v rv=%v want %q %q", meta["uid"], meta["resourceVersion"], accountUID, savedRV)
	}
	if got := nodeValue(t, doc, "spec", "enabled"); got != true {
		t.Fatalf("restart lost enabled: %v", got)
	}
	if got := nodeSlice(t, doc, "spec", "scopes"); len(got) != 1 || got[0] != "console:read" {
		t.Fatalf("restart lost scopes: %v", got)
	}
	if got := nodeSlice(t, doc, "spec", "namespaces"); len(got) != 1 || got[0] != env.ns.Slug {
		t.Fatalf("restart lost namespaces: %v", got)
	}
	status := nodeObject(t, doc, "status")
	if status["credentialIssued"] != true || status["credentialVersion"].(float64) != 1 {
		t.Fatalf("restart lost credential status: %v", status)
	}
	if rotated, _ := status["rotatedAt"].(string); rotated == "" {
		t.Fatalf("restart lost rotatedAt: %v", status)
	}
	if lastUsed, _ := status["lastUsedAt"].(string); lastUsed == "" {
		t.Fatalf("restart lost lastUsedAt: %v", status)
	}
	p2, err := authSvc2.AuthenticateNodeServiceAccount(ctx, credential)
	if err != nil || p2.NodeID != node.ID || p2.ServiceAccountID != accountUID {
		t.Fatalf("credential rejected after restart: %+v err=%v", p2, err)
	}
	rr = env2.do(http.MethodPut, nodePath, cliAccessWriteBody(savedRV, true, []string{"console:write"}, []string{env.ns.Slug}))
	if rr.Code != http.StatusOK {
		t.Fatalf("PUT after restart = %d (body=%s)", rr.Code, rr.Body.String())
	}
	doc = decodeNodeDoc(t, rr)
	if cliAccessRV(t, doc) == savedRV {
		t.Fatalf("PUT after restart did not bump resourceVersion")
	}
	if got := nodeValue(t, doc, "status", "credentialVersion").(float64); got != 1 {
		t.Fatalf("PUT after restart rotated credential: %v", got)
	}
	acct2, err := db2.GetNodeCLIServiceAccount(ctx, node.ID, store.NodeCLIServiceAccountDefaultName)
	if err != nil || acct2.CredentialHash != hash1 {
		t.Fatalf("PUT after restart changed hash: %+v err=%v", acct2, err)
	}
}

func TestNodeCLIAccessConcurrentDeleteAndPut(t *testing.T) {
	env := newNodeTestEnv(t)
	ctx := context.Background()
	for i := 0; i < 8; i++ {
		name := "cli-race-" + string(rune('a'+i))
		env.createNode(name, nil)
		node, err := env.db.GetNodeByName(ctx, name)
		if err != nil {
			t.Fatalf("get node: %v", err)
		}
		nodePath := "/v1/nodes/" + name + "/cli-access"
		rr := env.do(http.MethodGet, nodePath, nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("GET cli access = %d", rr.Code)
		}
		rv := cliAccessRV(t, decodeNodeDoc(t, rr))
		_, nodeRV := env.nodeRV(name)
		var wg sync.WaitGroup
		codes := make(chan int, 2)
		wg.Add(2)
		go func() {
			defer wg.Done()
			rr := env.do(http.MethodPut, nodePath, cliAccessWriteBody(rv, true, []string{"console:read"}, []string{env.ns.Slug}))
			codes <- rr.Code
		}()
		go func() {
			defer wg.Done()
			rr := env.do(http.MethodDelete, "/v1/nodes/"+name+"?resourceVersion="+nodeRV, nil)
			codes <- rr.Code
		}()
		wg.Wait()
		close(codes)
		got := map[int]bool{}
		for c := range codes {
			got[c] = true
		}
		if !got[http.StatusNoContent] {
			t.Fatalf("delete node race response codes = %v, want 204", got)
		}
		for c := range got {
			if c != http.StatusNoContent && c != http.StatusOK && c != http.StatusNotFound && c != http.StatusConflict {
				t.Fatalf("concurrent PUT returned unexpected code %d", c)
			}
		}
		if _, err := env.db.GetNodeCLIServiceAccount(ctx, node.ID, store.NodeCLIServiceAccountDefaultName); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("orphan cli access row after delete race: %v", err)
		}
		rr = env.do(http.MethodGet, nodePath, nil)
		wantStatus(t, rr, http.StatusNotFound, reasonNotFound)
	}
}

func TestNodeCLIAccessAckHookPersistsOverlap(t *testing.T) {
	ctx := context.Background()
	env := newNodeTestEnv(t)
	env.createNode("cli-ack", nil)
	node, err := env.db.GetNodeByName(ctx, "cli-ack")
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	path := "/v1/nodes/cli-ack/cli-access"
	rr := env.do(http.MethodGet, path, nil)
	rv := cliAccessRV(t, decodeNodeDoc(t, rr))
	rr = env.do(http.MethodPut, path, cliAccessWriteBody(rv, true, []string{"console:read"}, []string{env.ns.Slug}))
	if rr.Code != http.StatusOK {
		t.Fatalf("enable = %d (body=%s)", rr.Code, rr.Body.String())
	}
	acct1, err := env.db.GetNodeCLIServiceAccount(ctx, node.ID, store.NodeCLIServiceAccountDefaultName)
	if err != nil {
		t.Fatalf("get account: %v", err)
	}
	rr = env.do(http.MethodPost, path+"/rotate", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("rotate = %d (body=%s)", rr.Code, rr.Body.String())
	}
	hook := nodeCLICredentialAckHook(env.db)
	hook(ctx, node.ID, &protocol.CLICredentialAckFrame{
		Type: protocol.FrameCLICredentialAck, Version: 1, State: protocol.CLICredentialStateActive,
		Accepted: false, Error: protocol.CLICredentialErrPersistFailed,
	})
	acct, err := env.db.GetNodeCLIServiceAccount(ctx, node.ID, store.NodeCLIServiceAccountDefaultName)
	if err != nil || acct.CredentialAckedVersion != 0 || acct.PreviousCredentialExpiresAt != 0 {
		t.Fatalf("rejected ack mutated account: %+v err=%v", acct, err)
	}
	hook(ctx, node.ID, &protocol.CLICredentialAckFrame{
		Type: protocol.FrameCLICredentialAck, Version: 2, State: protocol.CLICredentialStateRevoked, Accepted: true,
	})
	acct, err = env.db.GetNodeCLIServiceAccount(ctx, node.ID, store.NodeCLIServiceAccountDefaultName)
	if err != nil || acct.CredentialAckedVersion != 0 || acct.PreviousCredentialExpiresAt != 0 {
		t.Fatalf("non-active ack mutated account: %+v err=%v", acct, err)
	}
	hook(ctx, node.ID, &protocol.CLICredentialAckFrame{
		Type: protocol.FrameCLICredentialAck, Version: 2, State: protocol.CLICredentialStateActive, Accepted: true,
	})
	acct, err = env.db.GetNodeCLIServiceAccount(ctx, node.ID, store.NodeCLIServiceAccountDefaultName)
	if err != nil {
		t.Fatalf("get acked account: %v", err)
	}
	if acct.CredentialAckedVersion != 2 || acct.PreviousCredentialExpiresAt <= store.Now() {
		t.Fatalf("accepted ack did not persist overlap: %+v", acct)
	}
	if found, err := env.db.GetNodeCLIServiceAccountByCredentialHash(ctx, acct1.CredentialHash, store.Now()); err != nil || found.ID != acct.ID {
		t.Fatalf("previous credential should remain valid during overlap: %+v err=%v", found, err)
	}
}
