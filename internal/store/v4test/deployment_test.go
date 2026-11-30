package v4test

import (
	"context"
	"errors"
	"testing"

	"github.com/zzjcool/anotify/internal/store"
)

// TestDeployCreatePending 验人工部署写 pending 行（多节点一次成型）。
func TestDeployCreatePending(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	ns := newNS(t, db, "deploy-create")
	c := createCap(t, db, testCap(ns, "analyze", 1, nil))
	nodeA := newNode(t, db, "node-a", 1)
	nodeB := newNode(t, db, "node-b", 1)

	deps, err := db.CreateDeployments(ctx, ns, c.ID, "", []string{nodeA.ID, nodeB.ID})
	if err != nil {
		t.Fatalf("create deployments: %v", err)
	}
	if len(deps) != 2 {
		t.Fatalf("应建 2 条部署，得到 %d", len(deps))
	}
	for _, dp := range deps {
		if dp.State != store.DeploymentPending {
			t.Fatalf("人工部署必须 pending，得到 %q", dp.State)
		}
		if dp.Digest != c.Digest {
			t.Fatalf("digest 应取能力行的：%q != %q", dp.Digest, c.Digest)
		}
	}
	// 重复部署是幂等 no-op（不该把状态打回灰，也不该多出行）。
	if err := db.MarkDeployResult(ctx, ns, deps[0].ID, store.DeploymentApplied, ""); err != nil {
		t.Fatalf("mark applied: %v", err)
	}
	if _, err := db.CreateDeployments(ctx, ns, c.ID, c.Digest, []string{nodeA.ID}); err != nil {
		t.Fatalf("re-deploy: %v", err)
	}
	still, err := db.GetDeployment(ctx, ns, deps[0].ID)
	if err != nil {
		t.Fatalf("get deployment: %v", err)
	}
	if still.State != store.DeploymentApplied {
		t.Fatalf("重复部署不该重置状态，得到 %q", still.State)
	}
	// 传别人的 digest 是自相矛盾的请求。
	if _, err := db.CreateDeployments(ctx, ns, c.ID, "sha256:deadbeef", []string{nodeA.ID}); !errors.Is(err, store.ErrArtifactNotFound) {
		t.Fatalf("异 digest 应 ErrArtifactNotFound，得到 %v", err)
	}
	// 空节点集合是 no-op。
	if deps, err := db.CreateDeployments(ctx, ns, c.ID, "", nil); err != nil || len(deps) != 0 {
		t.Fatalf("空节点集合应 no-op：%v %v", deps, err)
	}
	// 空列表必须是 []。
	empty, err := db.ListDeployments(ctx, ns, store.DeploymentFilter{NodeID: "nd_missing"})
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("空列表必须是 []：%v %v", empty, err)
	}
}

// TestDeployNewDigestSupersedes 验同一 (node, capability) 只保留一行（新期望取代旧行）。
func TestDeployNewDigestSupersedes(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	ns := newNS(t, db, "deploy-supersede")
	c := createCap(t, db, testCap(ns, "analyze", 1, nil))
	node := newNode(t, db, "node-a", 1)

	if _, err := db.CreateDeployments(ctx, ns, c.ID, "", []string{node.ID}); err != nil {
		t.Fatalf("create: %v", err)
	}
	// 能力内容变了（新版本 = 新 digest）。
	c2 := createCap(t, db, testCap(ns, "analyze", 2, nil))
	if c2.Digest == c.Digest {
		t.Fatalf("不同版本应有不同 digest（夹具前提）")
	}
	if _, err := db.CreateDeployments(ctx, ns, c2.ID, "", []string{node.ID}); err != nil {
		t.Fatalf("create v2: %v", err)
	}
	all, err := db.ListDeployments(ctx, ns, store.DeploymentFilter{NodeID: node.ID})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	// 两条能力（同能力不同版本是两行 capability_versions），各自一行部署；
	// 但 (node, capability_id) 唯一，所以这里恰好 2 行。
	if len(all) != 2 {
		t.Fatalf("每 (node, capability) 一行，得到 %d", len(all))
	}
}

// TestDeployDeliveryForNode 验补推形状：digest 与 spec 同源（都来自能力行）。
func TestDeployDeliveryForNode(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	ns := newNS(t, db, "deploy-delivery")
	c := createCap(t, db, testCap(ns, "analyze", 1, nil))
	node := newNode(t, db, "node-a", 1)
	if _, err := db.CreateDeployments(ctx, ns, c.ID, "", []string{node.ID}); err != nil {
		t.Fatalf("create: %v", err)
	}
	items, err := db.DeploymentsForNode(ctx, ns, node.ID)
	if err != nil {
		t.Fatalf("deliveries: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("应有一条补推，得到 %d", len(items))
	}
	if items[0].Digest != c.Digest || len(items[0].Spec) == 0 {
		t.Fatalf("补推的 digest/spec 都该来自能力行：%+v", items[0])
	}
	// 删除部署后不该再有补推。
	dep, err := db.GetDeploymentByNodeCapability(ctx, ns, node.ID, c.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if _, err := db.DeleteDeployment(ctx, ns, dep.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if items, err := db.DeploymentsForNode(ctx, ns, node.ID); err != nil || len(items) != 0 {
		t.Fatalf("删除后不该再补推：%v %v", items, err)
	}
}

// TestDeploymentDigestColumnIsAuditCopy 钉住 #797 review 的 digest 口径：deployments.digest
// 是建行那一刻的副本（审计用），对账（hello 持有集）与派发（EligibleNodes）都必须读能力行。
// 两列分叉时读副本会让同一行在「派发筛选」与「对账/重推」两处各说一套 —— 症状是永久重推。
func TestDeploymentDigestColumnIsAuditCopy(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	ns := newNS(t, db, "deploy-digest-source")
	c := createCap(t, db, testCap(ns, "analyze", 1, nil))
	node := newClusterNode(t, db, "node-digest")
	nodeOnline(t, db, node.ID)
	declareHello(t, db, node.ID, []string{"*"}, []store.DeclaredCapability{{
		Name: c.Name, Version: c.Version, Digest: c.Digest,
	}}, nil)
	authorizeNode(t, db, node.ID)
	deployApplied(t, db, ns, node.ID, c)

	if _, err := db.Exec(
		`UPDATE deployments SET digest = ? WHERE node_id = ? AND capability_id = ?`,
		"sha256:audit-only-copy", node.ID, c.ID); err != nil {
		t.Fatalf("制造两列分叉: %v", err)
	}

	eligible, reasons, err := db.EligibleNodes(ctx, ns, c.Spec, c.Digest)
	if err != nil {
		t.Fatalf("eligible nodes: %v", err)
	}
	found := false
	for _, got := range eligible {
		found = found || got.ID == node.ID
	}
	if !found {
		t.Fatalf("派发判据必须读能力行 digest（副本分叉不影响资格）：%v", reasons)
	}

	stats, err := db.ReconcileHeldDigestDeployments(ctx, node.ID, map[string]bool{c.Digest: true}, 0)
	if err != nil {
		t.Fatalf("reconcile held digests: %v", err)
	}
	if stats.Reset != 0 || stats.Promoted != 0 {
		t.Fatalf("自报持有能力行 digest 时不该改写：%+v", stats)
	}
	dep, err := db.GetDeploymentByNodeCapability(ctx, ns, node.ID, c.ID)
	if err != nil {
		t.Fatalf("get deployment: %v", err)
	}
	if dep.State != store.DeploymentApplied {
		t.Fatalf("对账读了审计副本 → 把仍持有的行打回了 %s（reason=%q）", dep.State, dep.Reason)
	}
}
