package ws

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/artifact"
	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/store"
)

func setNodeTags(t *testing.T, e *env, nodeID string, tags []string) {
	t.Helper()
	ctx := context.Background()
	node, err := e.db.GetNode(ctx, nodeID)
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	if _, err := e.db.UpdateNode(ctx, node.Name, store.NodePatch{Tags: &tags}, store.ResourceVersion(node.ID, node.ResourceVersion)); err != nil {
		t.Fatalf("update node tags: %v", err)
	}
}

func autoPlaceCapability(t *testing.T, e *env, name string, tags []string) *store.CapabilityVersion {
	t.Helper()
	capability := e.capability(t, name, "", false, nil)
	if _, err := e.db.PutCapabilityPlacement(context.Background(), e.ns.ID, name, store.CapabilityPlacementSpec{
		Mode: store.PlacementModeAuto, MatchTags: tags,
	}, "", "test"); err != nil {
		t.Fatalf("put auto placement: %v", err)
	}
	return capability
}

func TestPlacementSyncDeploysOfflineReplayAndDispatch(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	setNodeTags(t, e, e.node.ID, []string{"gpu"})
	capability := autoPlaceCapability(t, e, "place-sync", []string{"gpu"})

	if err := e.hub.SyncPlacements(ctx, e.ns.ID, capability.Name, "test"); err != nil {
		t.Fatalf("sync placements: %v", err)
	}
	rows := e.deployments(t)
	row := rows[capability.Digest]
	if row == nil || row.State != store.DeploymentPending {
		t.Fatalf("offline node deployment = %+v, want pending", rows)
	}

	conn := e.dial(t)
	frame := e.read(t, conn)
	deploy, ok := frame.(*protocol.CapabilityDeployFrame)
	if !ok {
		t.Fatalf("hello replay should send capability.deploy, got %T", frame)
	}
	if deploy.Namespace != e.ns.Slug || deploy.Name != capability.Name ||
		deploy.Version != capability.Version || deploy.Digest != capability.Digest ||
		deploy.RequestID != "dep_"+row.ID {
		t.Fatalf("deploy frame = %+v, row id %s", deploy.DeployRefs, row.ID)
	}
	e.send(t, conn, &protocol.CapabilityDeployedFrame{
		Type: protocol.FrameCapabilityDeployed, RequestID: deploy.RequestID,
		DeployRefs: deploy.DeployRefs, Status: protocol.DeployStatusApplied,
	})
	e.handled(t, conn)
	row, err := e.db.GetDeployment(ctx, e.ns.ID, row.ID)
	if err != nil || row.State != store.DeploymentApplied {
		t.Fatalf("deployment after ack = %+v err=%v", row, err)
	}

	oldTask := e.pendingTask(t, capability)
	if n, err := e.hub.DispatchOnce(ctx, 10); err != nil || n != 1 {
		t.Fatalf("DispatchOnce = %d, %v", n, err)
	}
	dispatch, ok := e.read(t, conn).(*protocol.TaskDispatchFrame)
	if !ok || dispatch.TaskID != oldTask.ID {
		t.Fatalf("dispatch frame = %+v, want task %s", dispatch, oldTask.ID)
	}

	specV2 := artifact.Spec{
		Params: json.RawMessage(`{"type":"object"}`),
		Run: artifact.Run{
			Entrypoint: "run.sh",
			Files:      map[string]string{"run.sh": "#!/bin/sh\necho v2\n"},
		},
	}
	v2 := &store.CapabilityVersion{NamespaceID: e.ns.ID, Name: capability.Name, Version: 2, Spec: specV2}
	if err := e.db.CreateCapability(ctx, v2); err != nil {
		t.Fatalf("create v2: %v", err)
	}
	if err := e.hub.SyncPlacements(ctx, e.ns.ID, capability.Name, "new_version"); err != nil {
		t.Fatalf("sync new version: %v", err)
	}
	rows = e.deployments(t)
	if rows[capability.Digest] == nil || rows[capability.Digest].State != store.DeploymentApplied {
		t.Fatalf("old version row must stay applied: %+v", rows[capability.Digest])
	}
	if rows[v2.Digest] == nil || rows[v2.Digest].State != store.DeploymentPending {
		t.Fatalf("new version row = %+v, want pending", rows[v2.Digest])
	}
	upgradeFrame, ok := e.read(t, conn).(*protocol.CapabilityDeployFrame)
	if !ok || upgradeFrame.Digest != v2.Digest || upgradeFrame.Version != 2 {
		t.Fatalf("new version deploy frame = %+v", upgradeFrame)
	}

	oldPending := e.pendingTask(t, capability)
	if n, err := e.hub.DispatchOnce(ctx, 10); err != nil || n != 1 {
		t.Fatalf("old version task dispatch = %d, %v", n, err)
	}
	dispatch2, ok := e.read(t, conn).(*protocol.TaskDispatchFrame)
	if !ok || dispatch2.TaskID != oldPending.ID || dispatch2.Capability.Digest != capability.Digest {
		t.Fatalf("old version dispatch frame = %+v", dispatch2)
	}
}

func TestPlacementSyncSkipsExcludedAndCleansOnTagDrop(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	setNodeTags(t, e, e.node.ID, []string{"gpu"})
	capability := autoPlaceCapability(t, e, "place-exclude", []string{"gpu"})

	mismatch := &store.Node{Name: "node-mismatch", MaxInstances: 2, MaxConcurrency: 1, DeclaredNamespaces: []string{"default"}, Tags: []string{"cpu"}}
	if _, err := e.db.CreateNode(ctx, mismatch); err != nil {
		t.Fatalf("create mismatch node: %v", err)
	}
	storedMismatch, err := e.db.GetNodeByName(ctx, "node-mismatch")
	if err != nil {
		t.Fatalf("get mismatch node: %v", err)
	}
	authorizeTestNode(t, e.db, storedMismatch.ID, "default")
	draining := &store.Node{Name: "node-drain", MaxInstances: 2, MaxConcurrency: 1, DeclaredNamespaces: []string{"default"}, Tags: []string{"gpu"}}
	if _, err := e.db.CreateNode(ctx, draining); err != nil {
		t.Fatalf("create drain node: %v", err)
	}
	storedDrain, err := e.db.GetNodeByName(ctx, "node-drain")
	if err != nil {
		t.Fatalf("get drain node: %v", err)
	}
	authorizeTestNode(t, e.db, storedDrain.ID, "default")
	if _, err := e.db.SetNodeDraining(ctx, storedDrain.ID, true, "test"); err != nil {
		t.Fatalf("drain node: %v", err)
	}
	unauth := &store.Node{Name: "node-unauth", MaxInstances: 2, MaxConcurrency: 1, DeclaredNamespaces: []string{"default"}, Tags: []string{"gpu"}}
	if _, err := e.db.CreateNode(ctx, unauth); err != nil {
		t.Fatalf("create unauth node: %v", err)
	}
	storedUnauth, err := e.db.GetNodeByName(ctx, "node-unauth")
	if err != nil {
		t.Fatalf("get unauth node: %v", err)
	}
	authorizeTestNode(t, e.db, storedUnauth.ID, "other")
	undeclared := &store.Node{Name: "node-undeclared", MaxInstances: 2, MaxConcurrency: 1, DeclaredNamespaces: []string{"other"}, Tags: []string{"gpu"}}
	if _, err := e.db.CreateNode(ctx, undeclared); err != nil {
		t.Fatalf("create undeclared node: %v", err)
	}
	storedUndeclared, err := e.db.GetNodeByName(ctx, "node-undeclared")
	if err != nil {
		t.Fatalf("get undeclared node: %v", err)
	}
	authorizeTestNode(t, e.db, storedUndeclared.ID, "*")

	conn := e.dial(t)
	if err := e.hub.SyncPlacements(ctx, e.ns.ID, capability.Name, "test"); err != nil {
		t.Fatalf("sync placements: %v", err)
	}
	frame := e.read(t, conn)
	deploy, ok := frame.(*protocol.CapabilityDeployFrame)
	if !ok {
		t.Fatalf("expected deploy frame, got %T", frame)
	}
	rows := e.deployments(t)
	if len(rows) != 1 || rows[capability.Digest] == nil {
		t.Fatalf("only matching node should deploy, rows=%+v", rows)
	}
	for _, id := range []string{storedMismatch.ID, storedDrain.ID, storedUnauth.ID, storedUndeclared.ID} {
		list, err := e.db.ListDeployments(ctx, e.ns.ID, store.DeploymentFilter{NodeID: id})
		if err != nil {
			t.Fatalf("list deployments: %v", err)
		}
		if len(list) != 0 {
			t.Fatalf("excluded node %s got deployments: %+v", id, list)
		}
	}
	e.send(t, conn, &protocol.CapabilityDeployedFrame{
		Type: protocol.FrameCapabilityDeployed, RequestID: deploy.RequestID,
		DeployRefs: deploy.DeployRefs, Status: protocol.DeployStatusApplied,
	})
	e.handled(t, conn)

	running := e.pendingTask(t, capability)
	e.directGrant(t, running)
	if got := e.task(t, running.ID); got.Phase != store.TaskRunning {
		t.Fatalf("task not running: %+v", got)
	}
	setNodeTags(t, e, e.node.ID, []string{})
	if err := e.hub.SyncPlacements(ctx, e.ns.ID, capability.Name, "tag_drop"); err != nil {
		t.Fatalf("sync after tag drop: %v", err)
	}
	if rows = e.deployments(t); len(rows) != 0 {
		t.Fatalf("deployment rows should be removed after tag drop: %+v", rows)
	}
	if got := e.task(t, running.ID); got.Phase != store.TaskRunning {
		t.Fatalf("running task must not be cancelled by placement sync: %+v", got)
	}
	blocked := e.pendingTask(t, capability)
	if n, err := e.hub.DispatchOnce(ctx, 10); err != nil || n != 0 {
		t.Fatalf("DispatchOnce after tag drop = %d, %v, want 0", n, err)
	}
	if got := e.task(t, blocked.ID); got.AssignmentID != "" {
		t.Fatalf("task after deployment removal must not be dispatched: %+v", got)
	}
}

func TestPlacementSyncHelloTriggersAndDoesNotReviveRemovedRow(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	setNodeTags(t, e, e.node.ID, []string{"gpu"})
	capability := e.capability(t, "place-hello", "", false, nil)
	if _, err := e.db.PutCapabilityPlacement(ctx, e.ns.ID, capability.Name, store.CapabilityPlacementSpec{
		Mode: store.PlacementModeAuto, MatchTags: []string{"gpu"},
	}, "", "test"); err != nil {
		t.Fatalf("put auto placement: %v", err)
	}
	conn := e.dial(t)
	frame := e.read(t, conn)
	deploy, ok := frame.(*protocol.CapabilityDeployFrame)
	if !ok || deploy.Name != capability.Name || deploy.Digest != capability.Digest {
		t.Fatalf("hello should trigger sync and replay deploy, got %+v", frame)
	}
	rows := e.deployments(t)
	row := rows[capability.Digest]
	if row == nil || row.State != store.DeploymentPending {
		t.Fatalf("hello-triggered deployment = %+v, want pending", rows)
	}

	setNodeTags(t, e, e.node.ID, []string{})
	if err := e.hub.SyncPlacements(ctx, e.ns.ID, capability.Name, "tag_drop"); err != nil {
		t.Fatalf("sync after tag drop: %v", err)
	}
	if rows = e.deployments(t); len(rows) != 0 {
		t.Fatalf("deployment rows should be removed: %+v", rows)
	}
	e.send(t, conn, &protocol.HelloFrame{
		Type: protocol.FrameHello, Name: e.node.Name, Token: e.token,
		Namespaces: []string{"default"},
		Instances:  []protocol.HelloInstance{{Slot: intPtr(0)}},
	})
	if _, ok := e.read(t, conn).(*protocol.WelcomeFrame); !ok {
		t.Fatal("rehello should return welcome")
	}
	if rows = e.deployments(t); len(rows) != 0 {
		t.Fatalf("rehello must not revive removed deployment: %+v", rows)
	}
	if _, _, err := e.readRaw(t, conn, 200*time.Millisecond); err == nil {
		t.Fatal("rehello must not push a deployment for a removed row")
	}
}

func TestPlacementSyncPeriodicAndExplicitRetry(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	setNodeTags(t, e, e.node.ID, []string{"gpu"})
	capability := autoPlaceCapability(t, e, "place-retry", []string{"gpu"})

	loopCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	e.hub.placementSyncEvery = 20 * time.Millisecond
	go func() {
		defer close(done)
		e.hub.RunDispatchLoop(loopCtx, 10*time.Millisecond)
	}()
	if !waitFor(t, 2*time.Second, func() bool {
		rows, err := e.db.ListDeployments(ctx, e.ns.ID, store.DeploymentFilter{NodeID: e.node.ID})
		return err == nil && len(rows) == 1
	}) {
		cancel()
		<-done
		t.Fatal("periodic placement sync did not create deployment")
	}
	cancel()
	<-done
	rows := e.deployments(t)
	row := rows[capability.Digest]
	if row == nil || row.State != store.DeploymentPending {
		t.Fatalf("periodic deployment = %+v", row)
	}

	conn := e.dial(t)
	if _, ok := e.read(t, conn).(*protocol.CapabilityDeployFrame); !ok {
		t.Fatal("hello should replay pending deployment")
	}
	if err := e.db.MarkDeployResult(ctx, e.ns.ID, row.ID, store.DeploymentFailed, "node_err"); err != nil {
		t.Fatalf("mark failed: %v", err)
	}
	beforeLogs := e.logs.String()
	if err := e.hub.SyncPlacements(ctx, e.ns.ID, capability.Name, "periodic"); err != nil {
		t.Fatalf("sync over failed row: %v", err)
	}
	if err := e.hub.SyncPlacements(ctx, e.ns.ID, capability.Name, "periodic"); err != nil {
		t.Fatalf("second sync over failed row: %v", err)
	}
	if after := e.logs.String(); after != beforeLogs {
		t.Fatalf("no-op sync must not log: %s", strings.TrimPrefix(after, beforeLogs))
	}
	if _, _, err := e.readRaw(t, conn, 200*time.Millisecond); err == nil {
		t.Fatal("periodic sync must not re-push failed deployment")
	}
	got, err := e.db.GetDeployment(ctx, e.ns.ID, row.ID)
	if err != nil || got.State != store.DeploymentFailed || got.Reason != "node_err" {
		t.Fatalf("failed row changed by periodic sync: %+v err=%v", got, err)
	}
	conn = e.dial(t)

	if err := e.hub.RetryPlacementSync(ctx, e.ns.ID, capability.Name, "explicit_sync"); err != nil {
		t.Fatalf("explicit retry: %v", err)
	}
	retryFrame, ok := e.read(t, conn).(*protocol.CapabilityDeployFrame)
	if !ok || retryFrame.RequestID != "dep_"+row.ID || retryFrame.Digest != capability.Digest {
		t.Fatalf("explicit retry deploy frame = %+v", retryFrame)
	}
	got, err = e.db.GetDeployment(ctx, e.ns.ID, row.ID)
	if err != nil || got.State != store.DeploymentPending || got.Reason != "" {
		t.Fatalf("explicit retry did not reset row: %+v err=%v", got, err)
	}
	beforeSecond := e.logs.String()
	if err := e.hub.RetryPlacementSync(ctx, e.ns.ID, capability.Name, "explicit_sync"); err != nil {
		t.Fatalf("second explicit retry: %v", err)
	}
	if after := e.logs.String(); after != beforeSecond {
		t.Fatalf("second explicit retry should be a no-op: %s", strings.TrimPrefix(after, beforeSecond))
	}
	if _, _, err := e.readRaw(t, conn, 200*time.Millisecond); err == nil {
		t.Fatal("second explicit retry must not re-push pending row")
	}
}
