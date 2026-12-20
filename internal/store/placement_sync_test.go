package store

import (
	"context"
	"fmt"
	"testing"
)

func placementSyncNode(t *testing.T, db *DB, name, slug string, tags, declared, auth []string) *Node {
	t.Helper()
	ctx := context.Background()
	n := &Node{Name: name, Tags: tags, DeclaredNamespaces: declared}
	if _, err := db.CreateNode(ctx, n); err != nil {
		t.Fatalf("create node %s: %v", name, err)
	}
	got, err := db.GetNodeByName(ctx, name)
	if err != nil {
		t.Fatalf("get node %s: %v", name, err)
	}
	cfg, err := db.GetNodeConfig(ctx, got.ID)
	if err != nil {
		t.Fatalf("get node config %s: %v", name, err)
	}
	cfg.Namespaces = auth
	if err := db.PutNodeConfig(ctx, cfg); err != nil {
		t.Fatalf("put node config %s: %v", name, err)
	}
	return got
}

func deploymentRowsByNodeCapability(t *testing.T, db *DB, nsID, name string) map[string][]*Deployment {
	t.Helper()
	rows, err := db.ListDeploymentsByCapabilityName(context.Background(), nsID, name)
	if err != nil {
		t.Fatalf("list deployments %s: %v", name, err)
	}
	out := map[string][]*Deployment{}
	for _, row := range rows {
		out[row.NodeID] = append(out[row.NodeID], row)
	}
	return out
}

func TestSyncAutoPlacementsDiffLifecycle(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	slug := "placement-sync"
	nsID := newTestExtraNS(t, db, slug)
	cap1 := v4Cap(t, db, nsID, "auto-cap", 1)
	if _, err := db.PutCapabilityPlacement(ctx, nsID, "auto-cap", CapabilityPlacementSpec{
		Mode: PlacementModeAuto, MatchTags: []string{"gpu", "zone-1"},
	}, "", "test"); err != nil {
		t.Fatalf("put auto placement: %v", err)
	}
	manualCap := v4Cap(t, db, nsID, "manual-cap", 1)

	nMatch := placementSyncNode(t, db, "sync-match", slug, []string{"gpu", "zone-1"}, []string{slug}, []string{slug})
	nOffline := placementSyncNode(t, db, "sync-offline", slug, []string{"gpu", "zone-1"}, []string{slug}, []string{slug})
	nMismatch := placementSyncNode(t, db, "sync-mismatch", slug, []string{"gpu"}, []string{slug}, []string{slug})
	nDrain := placementSyncNode(t, db, "sync-drain", slug, []string{"gpu", "zone-1"}, []string{slug}, []string{slug})
	if _, err := db.SetNodeDraining(ctx, nDrain.ID, true, "test"); err != nil {
		t.Fatalf("drain node: %v", err)
	}
	nUndeclared := placementSyncNode(t, db, "sync-undeclared", slug, []string{"gpu", "zone-1"}, []string{"other"}, []string{"*"})
	nUnauth := placementSyncNode(t, db, "sync-unauth", slug, []string{"gpu", "zone-1"}, []string{"*"}, []string{"other"})
	if _, err := db.CreateDeployments(ctx, nsID, manualCap.ID, manualCap.Digest, []string{nMatch.ID}); err != nil {
		t.Fatalf("manual deployment: %v", err)
	}

	res, err := db.SyncAutoPlacements(ctx, nsID, "auto-cap", false)
	if err != nil {
		t.Fatalf("sync auto placements: %v", err)
	}
	if len(res.Changes) != 1 {
		t.Fatalf("changes = %+v, want 1", res.Changes)
	}
	change := res.Changes[0]
	if change.Added != 2 || change.Removed != 0 || change.Retried != 0 || len(change.Push) != 2 {
		t.Fatalf("first sync change = %+v, want 2 added / 2 push", change)
	}
	rows := deploymentRowsByNodeCapability(t, db, nsID, "auto-cap")
	if len(rows) != 2 {
		t.Fatalf("deployments = %+v, want only match+offline", rows)
	}
	for _, node := range []*Node{nMatch, nOffline} {
		list := rows[node.ID]
		if len(list) != 1 || list[0].State != DeploymentPending || list[0].Digest != cap1.Digest || list[0].Version != 1 {
			t.Fatalf("deployment for %s = %+v, want pending v1", node.Name, list)
		}
	}
	for _, node := range []*Node{nMismatch, nDrain, nUndeclared, nUnauth} {
		if len(rows[node.ID]) != 0 {
			t.Fatalf("excluded node %s got deployments: %+v", node.Name, rows[node.ID])
		}
	}
	manualRows := deploymentRowsByNodeCapability(t, db, nsID, "manual-cap")
	if len(manualRows) != 1 || len(manualRows[nMatch.ID]) != 1 {
		t.Fatalf("manual placement deployments changed: %+v", manualRows)
	}

	before := deploymentRowsByNodeCapability(t, db, nsID, "auto-cap")
	res, err = db.SyncAutoPlacements(ctx, nsID, "auto-cap", false)
	if err != nil {
		t.Fatalf("second sync: %v", err)
	}
	if len(res.Changes) != 0 {
		t.Fatalf("idempotent sync changes = %+v, want none", res.Changes)
	}
	after := deploymentRowsByNodeCapability(t, db, nsID, "auto-cap")
	for nodeID, list := range before {
		if len(after[nodeID]) != len(list) {
			t.Fatalf("idempotent sync changed row count for %s: %d -> %d", nodeID, len(list), len(after[nodeID]))
		}
		for i := range list {
			if list[i].ID != after[nodeID][i].ID || list[i].UpdatedAt != after[nodeID][i].UpdatedAt {
				t.Fatalf("idempotent sync rewrote row: %+v -> %+v", list[i], after[nodeID][i])
			}
		}
	}

	rowMatch := rows[nMatch.ID][0]
	rowOffline := rows[nOffline.ID][0]
	if err := db.MarkDeployResult(ctx, nsID, rowMatch.ID, DeploymentFailed, "node_err"); err != nil {
		t.Fatalf("mark failed: %v", err)
	}
	res, err = db.SyncAutoPlacements(ctx, nsID, "auto-cap", false)
	if err != nil {
		t.Fatalf("sync over failed row: %v", err)
	}
	if len(res.Changes) != 0 {
		t.Fatalf("sync must not touch failed row: %+v", res.Changes)
	}
	got, err := db.GetDeployment(ctx, nsID, rowMatch.ID)
	if err != nil || got.State != DeploymentFailed || got.Reason != "node_err" {
		t.Fatalf("failed row overwritten: %+v err=%v", got, err)
	}
	if err := db.MarkDeployResult(ctx, nsID, rowOffline.ID, DeploymentApplied, ""); err != nil {
		t.Fatalf("mark applied: %v", err)
	}
	res, err = db.SyncAutoPlacements(ctx, nsID, "auto-cap", true)
	if err != nil {
		t.Fatalf("retry failed sync: %v", err)
	}
	if len(res.Changes) != 1 || res.Changes[0].Retried != 1 || res.Changes[0].Added != 0 || len(res.Changes[0].Push) != 1 {
		t.Fatalf("retry change = %+v, want only failed row reset", res.Changes)
	}
	got, err = db.GetDeployment(ctx, nsID, rowMatch.ID)
	if err != nil || got.State != DeploymentPending || got.Reason != "" {
		t.Fatalf("retry did not reset failed row: %+v err=%v", got, err)
	}
	got, err = db.GetDeployment(ctx, nsID, rowOffline.ID)
	if err != nil || got.State != DeploymentApplied {
		t.Fatalf("retry must not reset applied row: %+v err=%v", got, err)
	}

	cap2 := v4Cap(t, db, nsID, "auto-cap", 2)
	res, err = db.SyncAutoPlacements(ctx, nsID, "auto-cap", false)
	if err != nil {
		t.Fatalf("sync after new version: %v", err)
	}
	if len(res.Changes) != 1 || res.Changes[0].Added != 2 || res.Changes[0].Removed != 0 || res.Changes[0].Retried != 0 {
		t.Fatalf("new version change = %+v, want 2 added, old rows kept", res.Changes)
	}
	rows = deploymentRowsByNodeCapability(t, db, nsID, "auto-cap")
	for _, node := range []*Node{nMatch, nOffline} {
		if len(rows[node.ID]) != 2 {
			t.Fatalf("node %s should keep old and new version rows: %+v", node.Name, rows[node.ID])
		}
		versions := map[int]string{}
		for _, row := range rows[node.ID] {
			versions[row.Version] = row.Digest
		}
		if versions[1] != cap1.Digest || versions[2] != cap2.Digest {
			t.Fatalf("node %s version rows = %+v", node.Name, versions)
		}
	}

	freshNode, err := db.GetNodeByName(ctx, nMatch.Name)
	if err != nil {
		t.Fatalf("get match node: %v", err)
	}
	tags := []string{"gpu"}
	if _, err := db.UpdateNode(ctx, nMatch.Name, NodePatch{Tags: &tags}, ResourceVersion(freshNode.ID, freshNode.ResourceVersion)); err != nil {
		t.Fatalf("drop tag: %v", err)
	}
	res, err = db.SyncAutoPlacements(ctx, nsID, "auto-cap", false)
	if err != nil {
		t.Fatalf("sync after tag change: %v", err)
	}
	if len(res.Changes) != 1 || res.Changes[0].Removed != 2 || res.Changes[0].Added != 0 {
		t.Fatalf("tag removal change = %+v, want 2 removed (all versions)", res.Changes)
	}
	rows = deploymentRowsByNodeCapability(t, db, nsID, "auto-cap")
	if len(rows[nMatch.ID]) != 0 {
		t.Fatalf("non-matching node kept deployment rows: %+v", rows[nMatch.ID])
	}
	if len(rows[nOffline.ID]) != 2 {
		t.Fatalf("matching offline node rows = %+v, want 2", rows[nOffline.ID])
	}

	if _, err := db.SetNodeDraining(ctx, nOffline.ID, true, "test"); err != nil {
		t.Fatalf("drain offline node: %v", err)
	}
	res, err = db.SyncAutoPlacements(ctx, nsID, "auto-cap", false)
	if err != nil {
		t.Fatalf("sync after drain: %v", err)
	}
	if len(res.Changes) != 1 || res.Changes[0].Removed != 2 {
		t.Fatalf("drain change = %+v, want 2 removed", res.Changes)
	}
	if rows = deploymentRowsByNodeCapability(t, db, nsID, "auto-cap"); len(rows) != 0 {
		t.Fatalf("drained node rows remain: %+v", rows)
	}
	if _, err := db.SetNodeDraining(ctx, nOffline.ID, false, ""); err != nil {
		t.Fatalf("undrain node: %v", err)
	}
	res, err = db.SyncAutoPlacements(ctx, nsID, "auto-cap", false)
	if err != nil {
		t.Fatalf("sync after undrain: %v", err)
	}
	if len(res.Changes) != 1 || res.Changes[0].Added != 1 {
		t.Fatalf("undrain change = %+v, want 1 added (current digest)", res.Changes)
	}
}

func TestSyncAutoPlacementsEmptyTagsMatchesAllAuthorized(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	slug := "placement-all"
	nsID := newTestExtraNS(t, db, slug)
	v4Cap(t, db, nsID, "auto-all", 1)
	if _, err := db.PutCapabilityPlacement(ctx, nsID, "auto-all", CapabilityPlacementSpec{
		Mode: PlacementModeAuto, MatchTags: []string{},
	}, "", "test"); err != nil {
		t.Fatalf("put auto placement: %v", err)
	}
	n1 := placementSyncNode(t, db, "all-a", slug, nil, []string{slug}, []string{slug})
	n2 := placementSyncNode(t, db, "all-b", slug, []string{"gpu"}, []string{slug}, []string{slug})
	nDrain := placementSyncNode(t, db, "all-drain", slug, nil, []string{slug}, []string{slug})
	if _, err := db.SetNodeDraining(ctx, nDrain.ID, true, "test"); err != nil {
		t.Fatalf("drain: %v", err)
	}
	placementSyncNode(t, db, "all-unauth", slug, nil, []string{"*"}, []string{"other"})
	res, err := db.SyncAutoPlacements(ctx, "", "", false)
	if err != nil {
		t.Fatalf("sync all: %v", err)
	}
	if len(res.Changes) != 1 || res.Changes[0].Added != 2 {
		t.Fatalf("empty matchTags change = %+v, want 2 added", res.Changes)
	}
	rows := deploymentRowsByNodeCapability(t, db, nsID, "auto-all")
	if len(rows[n1.ID]) != 1 || len(rows[n2.ID]) != 1 || len(rows[nDrain.ID]) != 0 || len(rows) != 2 {
		t.Fatalf("empty matchTags rows = %+v", rows)
	}
}

func TestSyncAutoPlacementsRollsBackOnError(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	slug := "placement-rollback"
	nsID := newTestExtraNS(t, db, slug)
	v4Cap(t, db, nsID, "auto-rb", 1)
	if _, err := db.PutCapabilityPlacement(ctx, nsID, "auto-rb", CapabilityPlacementSpec{
		Mode: PlacementModeAuto, MatchTags: []string{},
	}, "", "test"); err != nil {
		t.Fatalf("put auto placement: %v", err)
	}
	n1 := placementSyncNode(t, db, "rb-a", slug, nil, []string{slug}, []string{slug})
	n2 := placementSyncNode(t, db, "rb-b", slug, nil, []string{slug}, []string{slug})
	if _, err := db.Exec(fmt.Sprintf(
		`CREATE TRIGGER placement_sync_fail BEFORE INSERT ON deployments WHEN NEW.node_id = '%s' BEGIN SELECT RAISE(ABORT, 'boom'); END`, n2.ID)); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	if _, err := db.SyncAutoPlacements(ctx, nsID, "auto-rb", false); err == nil {
		t.Fatal("sync should fail when deployment insert aborts")
	}
	rows := deploymentRowsByNodeCapability(t, db, nsID, "auto-rb")
	if len(rows) != 0 {
		t.Fatalf("failed sync left partial rows: %+v", rows)
	}
	if _, err := db.Exec(`DROP TRIGGER placement_sync_fail`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	if _, err := db.SyncAutoPlacements(ctx, nsID, "auto-rb", false); err != nil {
		t.Fatalf("sync after dropping trigger: %v", err)
	}
	rows = deploymentRowsByNodeCapability(t, db, nsID, "auto-rb")
	if len(rows[n1.ID]) != 1 || len(rows[n2.ID]) != 1 {
		t.Fatalf("sync after trigger drop rows = %+v", rows)
	}
}
