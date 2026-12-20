package server

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/zzjcool/anotify/internal/artifact"
	"github.com/zzjcool/anotify/internal/store"
)

func serverSetNodeTagsByID(t *testing.T, db *store.DB, nodeID string, tags []string) {
	t.Helper()
	ctx := context.Background()
	node, err := db.GetNode(ctx, nodeID)
	if err != nil {
		t.Fatalf("get node %s: %v", nodeID, err)
	}
	if _, err := db.UpdateNode(ctx, node.Name, store.NodePatch{Tags: &tags}, store.ResourceVersion(node.ID, node.ResourceVersion)); err != nil {
		t.Fatalf("set node tags %s: %v", node.Name, err)
	}
}

func serverDeploymentRowsByName(t *testing.T, db *store.DB, nsID, name string) []*store.Deployment {
	t.Helper()
	rows, err := db.ListDeploymentsByCapabilityName(context.Background(), nsID, name)
	if err != nil {
		t.Fatalf("list deployments for %s: %v", name, err)
	}
	return rows
}

func TestCapabilityPlacementSyncEndpoint(t *testing.T) {
	env := newCapTestEnv(t)
	env.createCapability(t, env.nsA, "place-sync", "#!/bin/sh\necho p\n")
	nodeA := env.deployNode(t, "sync-a", "", []string{"*"})
	nodeB := env.deployNode(t, "sync-b", "", []string{"*"})
	serverSetNodeTagsByID(t, env.db, nodeA.ID, []string{"gpu"})
	serverSetNodeTagsByID(t, env.db, nodeB.ID, []string{"gpu"})

	syncPath := env.capPath(env.nsA, "place-sync", "placement/sync")
	rec := env.do(t, http.MethodPost, syncPath, nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("manual sync status=%d body=%s, want 409", rec.Code, rec.Body.String())
	}
	if got := capString(t, decodeCapJSON(t, rec), "reason"); got != reasonPlacementManual {
		t.Fatalf("manual sync reason = %q, want %q", got, reasonPlacementManual)
	}
	rec = env.do(t, http.MethodPost, env.capPath(env.nsA, "nope", "placement/sync"), nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown capability sync status=%d body=%s, want 404", rec.Code, rec.Body.String())
	}
	rec = env.do(t, http.MethodPost, syncPath, map[string]any{"mode": "auto"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("sync with body status=%d body=%s, want 400", rec.Code, rec.Body.String())
	}
	rec = env.do(t, http.MethodPost, syncPath+"?x=1", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("sync with query status=%d body=%s, want 400", rec.Code, rec.Body.String())
	}

	rec = env.do(t, http.MethodPut, env.capPath(env.nsA, "place-sync", "placement"),
		placementBody("place-sync", "auto", []string{"gpu"}))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT auto placement status=%d body=%s", rec.Code, rec.Body.String())
	}
	placementRV := capString(t, capObject(t, decodeCapJSON(t, rec)["metadata"], "metadata"), "resourceVersion")
	rows := serverDeploymentRowsByName(t, env.db, env.nsA, "place-sync")
	if len(rows) != 2 {
		t.Fatalf("PUT auto placement sync rows = %d, want 2", len(rows))
	}
	for _, row := range rows {
		if row.State != store.DeploymentPending || row.Version != 1 {
			t.Fatalf("PUT auto placement row = %+v, want pending v1", row)
		}
	}

	env.markDeploymentResult(t, env.nsA, "place-sync", 1, store.DeploymentFailed, "boom", "sync-a")
	env.markDeploymentApplied(t, env.nsA, "place-sync", 1, "sync-b")
	if err := env.deps.Hub.SyncPlacements(context.Background(), env.nsA, "place-sync", "periodic"); err != nil {
		t.Fatalf("periodic sync: %v", err)
	}
	byNode := map[string]*store.Deployment{}
	for _, row := range serverDeploymentRowsByName(t, env.db, env.nsA, "place-sync") {
		byNode[row.NodeID] = row
	}
	if got := byNode[nodeA.ID]; got == nil || got.State != store.DeploymentFailed || got.Reason != "boom" {
		t.Fatalf("periodic sync must preserve failed row: %+v", got)
	}
	if got := byNode[nodeB.ID]; got == nil || got.State != store.DeploymentApplied {
		t.Fatalf("periodic sync changed applied row: %+v", got)
	}

	rec = env.do(t, http.MethodPost, syncPath, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("auto sync status=%d body=%s", rec.Code, rec.Body.String())
	}
	doc := decodeCapJSON(t, rec)
	if got := capString(t, doc, "kind"); got != kindCapabilityPlacement {
		t.Fatalf("sync response kind = %q", got)
	}
	if got := capString(t, capObject(t, doc["metadata"], "metadata"), "resourceVersion"); got != placementRV {
		t.Fatalf("sync changed placement resourceVersion: %s -> %s", placementRV, got)
	}
	byNode = map[string]*store.Deployment{}
	for _, row := range serverDeploymentRowsByName(t, env.db, env.nsA, "place-sync") {
		byNode[row.NodeID] = row
	}
	if got := byNode[nodeA.ID]; got == nil || got.State != store.DeploymentPending || got.Reason != "" {
		t.Fatalf("explicit sync did not reset failed row: %+v", got)
	}
	if got := byNode[nodeB.ID]; got == nil || got.State != store.DeploymentApplied {
		t.Fatalf("explicit sync reset applied row: %+v", got)
	}
	ids := map[string]string{}
	for _, row := range serverDeploymentRowsByName(t, env.db, env.nsA, "place-sync") {
		ids[row.NodeID] = row.ID
	}
	rec = env.do(t, http.MethodPost, syncPath, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("second auto sync status=%d body=%s", rec.Code, rec.Body.String())
	}
	rows = serverDeploymentRowsByName(t, env.db, env.nsA, "place-sync")
	if len(rows) != 2 {
		t.Fatalf("second sync rows = %d, want 2", len(rows))
	}
	for _, row := range rows {
		if ids[row.NodeID] != row.ID {
			t.Fatalf("second sync replaced row for %s: %s -> %s", row.NodeID, ids[row.NodeID], row.ID)
		}
	}
}

func TestCapabilityCreateTriggersPlacementSync(t *testing.T) {
	env := newCapTestEnv(t)
	node := env.deployNode(t, "create-node", "", []string{"*"})
	serverSetNodeTagsByID(t, env.db, node.ID, []string{"gpu"})
	env.createCapability(t, env.nsA, "cap-trigger", "#!/bin/sh\necho v1\n")
	rec := env.do(t, http.MethodPut, env.capPath(env.nsA, "cap-trigger", "placement"),
		placementBody("cap-trigger", "auto", []string{"gpu"}))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT auto placement status=%d body=%s", rec.Code, rec.Body.String())
	}
	rows := serverDeploymentRowsByName(t, env.db, env.nsA, "cap-trigger")
	if len(rows) != 1 || rows[0].Version != 1 {
		t.Fatalf("v1 deployment rows = %+v", rows)
	}
	env.createCapabilityVersion(t, env.nsA, "cap-trigger", 2, "#!/bin/sh\necho v2\n")
	rows = serverDeploymentRowsByName(t, env.db, env.nsA, "cap-trigger")
	if len(rows) != 2 {
		t.Fatalf("after v2 create rows = %+v, want v1 and v2", rows)
	}
	versions := map[int]string{}
	for _, row := range rows {
		versions[row.Version] = row.State
	}
	if versions[1] != store.DeploymentPending || versions[2] != store.DeploymentPending {
		t.Fatalf("version deployment states = %+v", versions)
	}
}

func TestPlacementSyncRemovalRevokesContentChannel(t *testing.T) {
	env := newNodeCapabilityEnv(t)
	ctx := context.Background()
	if rr := env.get(env.capSharedA.Digest, env.tokenAll); rr.Code != http.StatusOK {
		t.Fatalf("content before placement sync = %d body=%s, want 200", rr.Code, rr.Body.String())
	}
	if _, err := env.db.PutCapabilityPlacement(ctx, env.nsA.ID, "shared", store.CapabilityPlacementSpec{
		Mode: store.PlacementModeAuto, MatchTags: []string{"gpu"},
	}, "", "test"); err != nil {
		t.Fatalf("put auto placement: %v", err)
	}
	if _, err := env.db.SyncAutoPlacements(ctx, env.nsA.ID, "shared", false); err != nil {
		t.Fatalf("sync placements: %v", err)
	}
	rr := env.get(env.capSharedA.Digest, env.tokenAll)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("content after deployment removal = %d body=%s, want 403", rr.Code, rr.Body.String())
	}
	if got := capString(t, decodeCapJSON(t, rr), "reason"); got != reasonForbidden {
		t.Fatalf("content denial reason = %q, want %q", got, reasonForbidden)
	}
}

func TestNodeWritesTriggerPlacementSync(t *testing.T) {
	env := newNodeTestEnv(t)
	ctx := context.Background()
	capRow := &store.CapabilityVersion{
		NamespaceID: env.ns.ID,
		Name:        "node-auto",
		Spec: artifact.Spec{
			Params: json.RawMessage(`{"type":"object"}`),
			Run: artifact.Run{
				Entrypoint: "run.sh",
				Files:      map[string]string{"run.sh": "#!/bin/sh\necho ok\n"},
			},
		},
	}
	if err := env.db.CreateCapability(ctx, capRow); err != nil {
		t.Fatalf("create capability: %v", err)
	}
	if _, err := env.db.PutCapabilityPlacement(ctx, env.ns.ID, "node-auto", store.CapabilityPlacementSpec{
		Mode: store.PlacementModeAuto, MatchTags: []string{"gpu"},
	}, "", "test"); err != nil {
		t.Fatalf("put auto placement: %v", err)
	}
	env.createNode("node-sync", map[string]any{"tags": []string{"cpu"}, "namespaces": []string{"*"}})
	node, err := env.db.GetNodeByName(ctx, "node-sync")
	if err != nil {
		t.Fatalf("get created node: %v", err)
	}
	if err := env.db.RecordHello(ctx, node.ID, store.NodeFacts{}, nil, []string{"*"}, nil, nil, "", ""); err != nil {
		t.Fatalf("record hello: %v", err)
	}
	rows := func() []*store.Deployment {
		return serverDeploymentRowsByName(t, env.db, env.ns.ID, "node-auto")
	}
	if got := rows(); len(got) != 0 {
		t.Fatalf("initial deployments = %+v, want none", got)
	}
	rv := env.configRV("node-sync")
	rec := env.do(http.MethodPatch, "/v1/nodes/node-sync", map[string]any{
		"apiVersion": "anotify/v1",
		"kind":       "Node",
		"metadata":   map[string]any{"name": "node-sync", "resourceVersion": rv},
		"spec":       map[string]any{"tags": []string{"gpu"}},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH tags gpu status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := rows(); len(got) != 1 || got[0].State != store.DeploymentPending {
		t.Fatalf("after PATCH tags rows = %+v", got)
	}

	rv = env.configRV("node-sync")
	yamlDoc := "apiVersion: anotify/v1\nkind: Node\nmetadata:\n  name: node-sync\n  resourceVersion: " + rv + "\nspec:\n  tags:\n    - cpu\n"
	rec = env.do(http.MethodPut, "/v1/nodes/node-sync/yaml", map[string]any{"yaml": yamlDoc})
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT yaml tags cpu status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := rows(); len(got) != 0 {
		t.Fatalf("after YAML tag drop rows = %+v", got)
	}
	rv = env.configRV("node-sync")
	yamlDoc = "apiVersion: anotify/v1\nkind: Node\nmetadata:\n  name: node-sync\n  resourceVersion: " + rv + "\nspec:\n  tags:\n    - gpu\n"
	rec = env.do(http.MethodPut, "/v1/nodes/node-sync/yaml", map[string]any{"yaml": yamlDoc})
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT yaml tags gpu status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := rows(); len(got) != 1 {
		t.Fatalf("after YAML tag restore rows = %+v", got)
	}

	rv = env.configRV("node-sync")
	rec = env.do(http.MethodPut, "/v1/nodes/node-sync/config", map[string]any{
		"metadata":   map[string]any{"resourceVersion": rv},
		"namespaces": []string{"other"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT config unauthorized status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := rows(); len(got) != 0 {
		t.Fatalf("after config revoke rows = %+v", got)
	}
	rv = env.configRV("node-sync")
	rec = env.do(http.MethodPut, "/v1/nodes/node-sync/config", map[string]any{
		"metadata":   map[string]any{"resourceVersion": rv},
		"namespaces": []string{env.ns.Slug},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT config restore status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := rows(); len(got) != 1 {
		t.Fatalf("after config restore rows = %+v", got)
	}

	rv = env.configRV("node-sync")
	rec = env.do(http.MethodPost, "/v1/nodes/config/batch", map[string]any{
		"updates": []any{map[string]any{
			"name":       "node-sync",
			"metadata":   map[string]any{"resourceVersion": rv},
			"namespaces": []string{"other"},
		}},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("config batch revoke status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := rows(); len(got) != 0 {
		t.Fatalf("after batch revoke rows = %+v", got)
	}
	rv = env.configRV("node-sync")
	rec = env.do(http.MethodPost, "/v1/nodes/config/batch", map[string]any{
		"updates": []any{map[string]any{
			"name":       "node-sync",
			"metadata":   map[string]any{"resourceVersion": rv},
			"namespaces": []string{env.ns.Slug},
		}},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("config batch restore status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := rows(); len(got) != 1 {
		t.Fatalf("after batch restore rows = %+v", got)
	}

	rec = env.do(http.MethodPost, "/v1/nodes/node-sync/drain", map[string]any{})
	if rec.Code != http.StatusOK {
		t.Fatalf("drain status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := rows(); len(got) != 0 {
		t.Fatalf("after drain rows = %+v", got)
	}
	rec = env.do(http.MethodPost, "/v1/nodes/node-sync/undrain", map[string]any{})
	if rec.Code != http.StatusOK {
		t.Fatalf("undrain status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := rows(); len(got) != 1 {
		t.Fatalf("after undrain rows = %+v", got)
	}
}
