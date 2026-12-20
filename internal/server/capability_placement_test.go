package server

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/store"
)

func placementBody(name, mode string, tags []string) map[string]any {
	if tags == nil {
		tags = []string{}
	}
	return map[string]any{
		"apiVersion": "anotify/v1",
		"kind":       "CapabilityPlacement",
		"metadata":   map[string]any{"name": name},
		"spec":       map[string]any{"mode": mode, "matchTags": tags},
	}
}

func TestCapabilityPlacementGetDefaultManual(t *testing.T) {
	env := newCapTestEnv(t)
	env.createCapability(t, env.nsA, "place-default", "#!/bin/sh\necho p\n")
	rec := env.do(t, http.MethodGet, env.capPath(env.nsA, "place-default", "placement"), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET default placement: status=%d body=%s", rec.Code, rec.Body.String())
	}
	doc := decodeCapJSON(t, rec)
	if got := capString(t, doc, "kind"); got != kindCapabilityPlacement {
		t.Fatalf("kind = %q, want CapabilityPlacement", got)
	}
	if got := capString(t, doc, "apiVersion"); got != apiVersionV1 {
		t.Fatalf("apiVersion = %q", got)
	}
	meta := capObject(t, doc["metadata"], "metadata")
	if got := capString(t, meta, "name"); got != "place-default" {
		t.Fatalf("metadata.name = %q", got)
	}
	if rv, _ := meta["resourceVersion"].(string); rv != "" {
		t.Fatalf("默认（无行）不应带 resourceVersion，实际 %q", rv)
	}
	spec := capObject(t, doc["spec"], "spec")
	if got := capString(t, spec, "mode"); got != store.PlacementModeManual {
		t.Fatalf("spec.mode = %q, want manual", got)
	}
	if tags := capArray(t, spec["matchTags"], "spec.matchTags"); len(tags) != 0 {
		t.Fatalf("spec.matchTags = %v, want []", tags)
	}
	status := capObject(t, doc["status"], "status")
	if got := capArray(t, status["matchedNodes"], "status.matchedNodes"); len(got) != 0 {
		t.Fatalf("manual matchedNodes = %v, want []", got)
	}
	if got := capArray(t, status["excludedNodes"], "status.excludedNodes"); len(got) != 0 {
		t.Fatalf("manual excludedNodes = %v, want []", got)
	}

	rec = env.do(t, http.MethodGet, env.capPath(env.nsA, "nope", "placement"), nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown capability GET placement: status=%d body=%s, want 404", rec.Code, rec.Body.String())
	}
	rec = env.do(t, http.MethodGet, env.capPath(env.nsA, "place-default", "placement")+"?x=1", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown query: status=%d body=%s, want 400", rec.Code, rec.Body.String())
	}
}

func TestCapabilityPlacementPutLifecycleAndCAS(t *testing.T) {
	env := newCapTestEnv(t)
	env.createCapability(t, env.nsA, "place-put", "#!/bin/sh\necho p\n")
	beforeDoc := decodeCapJSON(t, env.do(t, http.MethodGet, env.capPath(env.nsA, "place-put", ""), nil))
	beforeMeta := capObject(t, beforeDoc["metadata"], "metadata")
	beforeRV := capString(t, beforeMeta, "resourceVersion")
	beforeDigest := capString(t, capObject(t, beforeDoc["status"], "status"), "digest")

	path := env.capPath(env.nsA, "place-put", "placement")
	rec := env.do(t, http.MethodPut, path, placementBody("place-put", "auto", []string{"gpu", "zone-1"}))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT create: status=%d body=%s", rec.Code, rec.Body.String())
	}
	doc := decodeCapJSON(t, rec)
	rv := capString(t, capObject(t, doc["metadata"], "metadata"), "resourceVersion")
	if !strings.HasPrefix(rv, "rv1:") {
		t.Fatalf("created placement resourceVersion = %q, want rv1:...", rv)
	}
	spec := capObject(t, doc["spec"], "spec")
	if got := capString(t, spec, "mode"); got != "auto" {
		t.Fatalf("spec.mode = %q, want auto", got)
	}
	tags := capArray(t, spec["matchTags"], "spec.matchTags")
	if len(tags) != 2 || tags[0] != "gpu" || tags[1] != "zone-1" {
		t.Fatalf("spec.matchTags = %v, want [gpu zone-1]", tags)
	}

	rec = env.do(t, http.MethodPut, path, placementBody("place-put", "manual", nil))
	if rec.Code != http.StatusBadRequest || capString(t, decodeCapJSON(t, rec), "reason") != reasonResourceVersionRequired {
		t.Fatalf("update without rv: status=%d body=%s, want 400 %s", rec.Code, rec.Body.String(), reasonResourceVersionRequired)
	}

	stale := placementBody("place-put", "manual", nil)
	stale["metadata"].(map[string]any)["resourceVersion"] = "rv1:cpl_missing:99"
	rec = env.do(t, http.MethodPut, path, stale)
	if rec.Code != http.StatusConflict || capString(t, decodeCapJSON(t, rec), "reason") != reasonResourceVersionConflict {
		t.Fatalf("stale rv: status=%d body=%s, want 409 %s", rec.Code, rec.Body.String(), reasonResourceVersionConflict)
	}
	stale["metadata"].(map[string]any)["resourceVersion"] = strings.TrimSuffix(rv, rv[len(rv)-1:]) + "9"
	rec = env.do(t, http.MethodPut, path, stale)
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale same-id rv: status=%d body=%s, want 409", rec.Code, rec.Body.String())
	}
	conflict := decodeCapJSON(t, rec)
	current := capObject(t, capObject(t, conflict["details"], "details")["current"], "details.current")
	if got := capString(t, current, "resourceVersion"); got != rv {
		t.Fatalf("details.current.resourceVersion = %q, want %q", got, rv)
	}

	withStatus := placementBody("place-put", "manual", nil)
	withStatus["status"] = map[string]any{"matchedNodes": []any{}}
	rec = env.do(t, http.MethodPut, path, withStatus)
	if rec.Code != http.StatusBadRequest || capString(t, decodeCapJSON(t, rec), "reason") != reasonStatusNotWritable {
		t.Fatalf("status write: status=%d body=%s, want 400 status_not_writable", rec.Code, rec.Body.String())
	}

	unknown := placementBody("place-put", "manual", nil)
	unknown["spec"].(map[string]any)["extra"] = 1
	rec = env.do(t, http.MethodPut, path, unknown)
	if rec.Code != http.StatusBadRequest || capString(t, decodeCapJSON(t, rec), "reason") != reasonUnknownField {
		t.Fatalf("unknown spec field: status=%d body=%s, want 400 unknown_field", rec.Code, rec.Body.String())
	}

	badMode := placementBody("place-put", "bogus", nil)
	badMode["metadata"].(map[string]any)["resourceVersion"] = rv
	rec = env.do(t, http.MethodPut, path, badMode)
	if rec.Code != http.StatusBadRequest || capString(t, decodeCapJSON(t, rec), "reason") != reasonValueInvalid {
		t.Fatalf("bad mode: status=%d body=%s, want 400 value_invalid", rec.Code, rec.Body.String())
	}

	manualWithTags := placementBody("place-put", "manual", []string{"gpu"})
	manualWithTags["metadata"].(map[string]any)["resourceVersion"] = rv
	rec = env.do(t, http.MethodPut, path, manualWithTags)
	if rec.Code != http.StatusBadRequest || capString(t, decodeCapJSON(t, rec), "reason") != reasonValueInvalid {
		t.Fatalf("manual with matchTags: status=%d body=%s, want 400 value_invalid", rec.Code, rec.Body.String())
	}

	badTag := placementBody("place-put", "auto", []string{"GPU"})
	badTag["metadata"].(map[string]any)["resourceVersion"] = rv
	rec = env.do(t, http.MethodPut, path, badTag)
	if rec.Code != http.StatusBadRequest || capString(t, decodeCapJSON(t, rec), "reason") != reasonValueInvalid {
		t.Fatalf("bad matchTags: status=%d body=%s, want 400 value_invalid", rec.Code, rec.Body.String())
	}

	tooMany := make([]string, 17)
	for i := range tooMany {
		tooMany[i] = "tag" + strings.Repeat("a", i+1)
	}
	tooManyBody := placementBody("place-put", "auto", tooMany)
	tooManyBody["metadata"].(map[string]any)["resourceVersion"] = rv
	rec = env.do(t, http.MethodPut, path, tooManyBody)
	if rec.Code != http.StatusBadRequest || capString(t, decodeCapJSON(t, rec), "reason") != reasonValueInvalid {
		t.Fatalf("too many matchTags: status=%d body=%s, want 400 value_invalid", rec.Code, rec.Body.String())
	}

	wrongName := placementBody("other-name", "manual", nil)
	wrongName["metadata"].(map[string]any)["resourceVersion"] = rv
	rec = env.do(t, http.MethodPut, path, wrongName)
	if rec.Code != http.StatusBadRequest || capString(t, decodeCapJSON(t, rec), "reason") != reasonNameImmutable {
		t.Fatalf("metadata.name mismatch: status=%d body=%s, want 400 name_immutable", rec.Code, rec.Body.String())
	}

	rec = env.do(t, http.MethodPut, env.capPath(env.nsA, "nope", "placement"), placementBody("nope", "manual", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("PUT unknown capability: status=%d body=%s, want 404", rec.Code, rec.Body.String())
	}

	update := placementBody("place-put", "manual", nil)
	update["metadata"].(map[string]any)["resourceVersion"] = rv
	rec = env.do(t, http.MethodPut, path, update)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT update to manual: status=%d body=%s", rec.Code, rec.Body.String())
	}
	updated := decodeCapJSON(t, rec)
	rv2 := capString(t, capObject(t, updated["metadata"], "metadata"), "resourceVersion")
	if rv2 == rv || rv2 == "" {
		t.Fatalf("update rv = %q, want bumped from %q", rv2, rv)
	}
	updatedSpec := capObject(t, updated["spec"], "spec")
	if capString(t, updatedSpec, "mode") != "manual" || len(capArray(t, updatedSpec["matchTags"], "spec.matchTags")) != 0 {
		t.Fatalf("updated spec = %v, want manual []", updatedSpec)
	}

	afterDoc := decodeCapJSON(t, env.do(t, http.MethodGet, env.capPath(env.nsA, "place-put", ""), nil))
	afterMeta := capObject(t, afterDoc["metadata"], "metadata")
	if got := capString(t, afterMeta, "resourceVersion"); got != beforeRV {
		t.Fatalf("placement PUT must not bump capability rv: %q → %q", beforeRV, got)
	}
	if got := capString(t, capObject(t, afterDoc["status"], "status"), "digest"); got != beforeDigest {
		t.Fatalf("placement PUT must not change capability digest: %q → %q", beforeDigest, got)
	}
}

func TestCapabilityPlacementStatusAuto(t *testing.T) {
	env := newCapTestEnv(t)
	ctx := context.Background()
	env.createCapabilityVersion(t, env.nsA, "place-status", 1, "#!/bin/sh\necho v1\n")
	env.createCapabilityVersion(t, env.nsA, "place-status", 2, "#!/bin/sh\necho v2\n")

	mk := func(name string, tags []string, declared, authorized []string) (*store.Node, string) {
		t.Helper()
		token, err := env.db.CreateNode(ctx, &store.Node{Name: name, DeclaredNamespaces: declared, Tags: tags})
		if err != nil {
			t.Fatalf("create node %s: %v", name, err)
		}
		node, err := env.db.GetNodeByName(ctx, name)
		if err != nil {
			t.Fatalf("get node %s: %v", name, err)
		}
		if len(authorized) > 0 {
			grantNodeNamespaces(t, env.db, node.ID, authorized...)
		}
		return node, token
	}
	mk("p-a-deployed", []string{"gpu", "zone-1"}, []string{"*"}, []string{"*"})
	mk("p-b-stale", []string{"gpu", "zone-1"}, []string{"*"}, []string{"*"})
	mk("p-c-pending", []string{"gpu", "zone-1"}, []string{"*"}, []string{"*"})
	mk("p-d-failed", []string{"gpu", "zone-1"}, []string{"*"}, []string{"*"})
	mk("p-e-missing", []string{"gpu", "zone-1"}, []string{"*"}, []string{"*"})
	mk("p-f-mismatch", []string{"gpu"}, []string{"*"}, []string{"*"})
	drain, _ := mk("p-g-draining", []string{"gpu", "zone-1"}, []string{"*"}, []string{"*"})
	if _, err := env.db.SetNodeDraining(ctx, drain.ID, true, "test"); err != nil {
		t.Fatalf("drain node: %v", err)
	}
	mk("p-h-undeclared", []string{"gpu", "zone-1"}, []string{env.slugB}, []string{env.slugB})
	mk("p-i-unauth", []string{"gpu", "zone-1"}, []string{"*"}, []string{env.slugB})
	onlineNode, onlineToken := mk("p-z-online", []string{"gpu", "zone-1"}, []string{"*"}, []string{"*"})

	env.deployVersion(t, env.nsA, "place-status", 1, "p-b-stale")
	env.markDeploymentApplied(t, env.nsA, "place-status", 1, "p-b-stale")
	env.deployVersion(t, env.nsA, "place-status", 2, "p-a-deployed", "p-c-pending", "p-d-failed")
	env.markDeploymentApplied(t, env.nsA, "place-status", 2, "p-a-deployed")
	env.markDeploymentResult(t, env.nsA, "place-status", 2, store.DeploymentFailed, "boom", "p-d-failed")

	hubSrv := newHubServer(t, env.deps.Hub)
	conn := hubSrv.dial(t)
	hello := &protocol.HelloFrame{Type: protocol.FrameHello, Name: onlineNode.Name, Token: onlineToken, Namespaces: []string{"*"}}
	data, err := protocol.Encode(hello)
	if err != nil {
		t.Fatalf("encode hello: %v", err)
	}
	wctx, wcancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer wcancel()
	if err := conn.Write(wctx, websocket.MessageText, data); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !env.deps.Hub.Online(onlineNode.ID) {
		if time.Now().After(deadline) {
			t.Fatal("node session not registered (Hub.Online=false)")
		}
		select {
		case <-time.After(10 * time.Millisecond):
		}
	}

	rec := env.do(t, http.MethodPut, env.capPath(env.nsA, "place-status", "placement"),
		placementBody("place-status", "auto", []string{"gpu", "zone-1"}))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT auto placement: status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.do(t, http.MethodGet, env.capPath(env.nsA, "place-status", "placement"), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET auto placement: status=%d body=%s", rec.Code, rec.Body.String())
	}
	status := capObject(t, decodeCapJSON(t, rec)["status"], "status")
	matched := capArray(t, status["matchedNodes"], "status.matchedNodes")
	wantMatched := []struct {
		name   string
		state  string
		online bool
	}{
		{"p-a-deployed", "deployed", false},
		{"p-b-stale", "stale", false},
		{"p-c-pending", "missing", false},
		{"p-d-failed", "missing", false},
		{"p-e-missing", "missing", false},
		{"p-z-online", "missing", true},
	}
	if len(matched) != len(wantMatched) {
		t.Fatalf("matchedNodes = %v, want %d entries", matched, len(wantMatched))
	}
	for i, want := range wantMatched {
		item := capObject(t, matched[i], "matchedNodes[]")
		if got := capString(t, item, "name"); got != want.name {
			t.Fatalf("matched[%d].name = %q, want %q", i, got, want.name)
		}
		if got := capString(t, item, "state"); got != want.state {
			t.Fatalf("matched[%d].state = %q, want %q", i, got, want.state)
		}
		if online, ok := item["online"].(bool); !ok || online != want.online {
			t.Fatalf("matched[%d].online = %v, want %t", i, item["online"], want.online)
		}
		tags := capArray(t, item["tags"], "matchedNodes[].tags")
		if len(tags) != 2 || tags[0] != "gpu" || tags[1] != "zone-1" {
			t.Fatalf("matched[%d].tags = %v", i, tags)
		}
	}
	excluded := capArray(t, status["excludedNodes"], "status.excludedNodes")
	wantExcluded := []struct {
		name    string
		reason  string
		missing []string
	}{
		{"p-f-mismatch", "tag_mismatch", []string{"zone-1"}},
		{"p-g-draining", protocol.DeployExcludedDraining, nil},
		{"p-h-undeclared", protocol.DeployExcludedNamespaceNotDeclared, nil},
		{"p-i-unauth", protocol.DeployExcludedNamespaceUnauthorized, nil},
	}
	if len(excluded) != len(wantExcluded) {
		t.Fatalf("excludedNodes = %v, want %d entries", excluded, len(wantExcluded))
	}
	for i, want := range wantExcluded {
		item := capObject(t, excluded[i], "excludedNodes[]")
		if got := capString(t, item, "name"); got != want.name {
			t.Fatalf("excluded[%d].name = %q, want %q", i, got, want.name)
		}
		if got := capString(t, item, "reason"); got != want.reason {
			t.Fatalf("excluded[%d].reason = %q, want %q", i, got, want.reason)
		}
		missing := capArray(t, item["missingTags"], "excludedNodes[].missingTags")
		if len(missing) != len(want.missing) {
			t.Fatalf("excluded[%d].missingTags = %v, want %v", i, missing, want.missing)
		}
		for j := range want.missing {
			if missing[j] != want.missing[j] {
				t.Fatalf("excluded[%d].missingTags = %v, want %v", i, missing, want.missing)
			}
		}
	}
}

func TestCapabilityDeployRejectedWhenPlacementAuto(t *testing.T) {
	env := newCapTestEnv(t)
	env.createCapability(t, env.nsA, "place-deploy", "#!/bin/sh\necho d\n")
	node := env.deployNode(t, "place-node", "", nil)
	path := env.capPath(env.nsA, "place-deploy", "placement")
	rec := env.do(t, http.MethodPut, path, placementBody("place-deploy", "auto", []string{"gpu"}))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT auto placement: status=%d body=%s", rec.Code, rec.Body.String())
	}
	rv := capString(t, capObject(t, decodeCapJSON(t, rec)["metadata"], "metadata"), "resourceVersion")

	for _, body := range []any{
		map[string]any{},
		map[string]any{"nodes": []string{"place-node"}},
		map[string]any{"version": 1, "nodes": []string{node.ID}},
	} {
		rec = env.do(t, http.MethodPost, env.capPath(env.nsA, "place-deploy", "deploy"), body)
		if rec.Code != http.StatusConflict {
			t.Fatalf("deploy under auto placement (body=%v): status=%d body=%s, want 409", body, rec.Code, rec.Body.String())
		}
		doc := decodeCapJSON(t, rec)
		if got := capString(t, doc, "reason"); got != reasonPlacementAuto {
			t.Fatalf("deploy under auto reason = %q, want %q", got, reasonPlacementAuto)
		}
		if !strings.Contains(capString(t, doc, "message"), "自动放置") {
			t.Fatalf("deploy under auto message = %q, want 自动放置 hint", capString(t, doc, "message"))
		}
	}
	rows, err := env.db.ListDeployments(context.Background(), env.nsA, store.DeploymentFilter{})
	if err != nil {
		t.Fatalf("list deployments: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("auto deploy 409 must not write deployments, got %d rows", len(rows))
	}

	manual := placementBody("place-deploy", "manual", nil)
	manual["metadata"].(map[string]any)["resourceVersion"] = rv
	rec = env.do(t, http.MethodPut, path, manual)
	if rec.Code != http.StatusOK {
		t.Fatalf("switch back to manual: status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.do(t, http.MethodPost, env.capPath(env.nsA, "place-deploy", "deploy"),
		map[string]any{"nodes": []string{"place-node"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("manual deploy after switch: status=%d body=%s", rec.Code, rec.Body.String())
	}
	rows, err = env.db.ListDeployments(context.Background(), env.nsA, store.DeploymentFilter{})
	if err != nil {
		t.Fatalf("list deployments: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("manual deploy rows = %d, want 1", len(rows))
	}
}
