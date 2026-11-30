package store

// reconcile_test.go 覆盖 hello 对账的**唯一**实现（capability.md §2.4「中枢覆盖」语义）：
// 节点自报的持有集与部署行的能力 digest 比对，不再持有 → pending（紧随 hello 重推），
// 仍持有但中枢标 pending → applied。节点自报里多出来的 digest 不会变成部署意图。
//
// 按 capabilityId 对账的旧 ReconcileNode 已退役（#797 review）：它的输入形状（hello 带
// capabilityId）在 v4 wire 上不存在，且与这里的 digest 口径分叉；留着就是两份会接错的实现。

import (
	"context"
	"strings"
	"testing"
)

// TestReconcileHeldDigestsResetsAndPromotes 覆盖 #797 的部署闭环：不再持有 → pending，
// 自报持有 → applied，failed 不碰。
func TestReconcileHeldDigestsResetsAndPromotes(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	node := v4Node(t, db, "held-node", 0)

	held := v4Cap(t, db, nsID, "held", 1)     // 中枢 pending、节点自报持有 → 收敛 applied
	gone := v4Cap(t, db, nsID, "gone", 1)     // 中枢 applied、节点已回收 → 打回 pending
	broken := v4Cap(t, db, nsID, "broken", 1) // failed 是节点明确的结论，不能凭持有集改写

	create := func(c *CapabilityVersion) string {
		rows, err := db.CreateDeployments(ctx, nsID, c.ID, c.Digest, []string{node.ID})
		if err != nil {
			t.Fatalf("create deployment %s: %v", c.Name, err)
		}
		return rows[0].ID
	}
	heldID := create(held)
	goneID := create(gone)
	brokenID := create(broken)
	if err := db.MarkDeployResult(ctx, nsID, goneID, DeploymentApplied, ""); err != nil {
		t.Fatalf("mark gone applied: %v", err)
	}
	if err := db.MarkDeployResult(ctx, nsID, brokenID, DeploymentFailed, "fetch_failed"); err != nil {
		t.Fatalf("mark broken failed: %v", err)
	}

	if stats, err := db.ReconcileHeldDigestDeployments(ctx, node.ID, nil, Now()); err != nil ||
		stats.Promoted != 0 || stats.Reset != 0 {
		t.Fatalf("没有申报 inventory（nil）时一行都不许动：%+v %v", stats, err)
	}
	if row, err := db.GetDeployment(ctx, nsID, goneID); err != nil || row.State != DeploymentApplied {
		t.Fatalf("nil 持有集不能把 applied 打回 pending：%+v %v", row, err)
	}

	stats, err := db.ReconcileHeldDigestDeployments(ctx, node.ID, map[string]bool{held.Digest: true}, Now())
	if err != nil {
		t.Fatalf("reconcile held digests: %v", err)
	}
	if stats.Promoted != 1 || stats.Reset != 1 {
		t.Fatalf("对账统计 = %+v, want promoted=1 reset=1", stats)
	}
	for _, tc := range []struct {
		id, state, reasonHint string
	}{
		{heldID, DeploymentApplied, ""},
		{goneID, DeploymentPending, gone.Digest},
		{brokenID, DeploymentFailed, "fetch_failed"},
	} {
		got, err := db.GetDeployment(ctx, nsID, tc.id)
		if err != nil {
			t.Fatalf("get deployment: %v", err)
		}
		if got.State != tc.state {
			t.Fatalf("deployment %s 状态 = %q, want %q（reason=%q）", tc.id, got.State, tc.state, got.Reason)
		}
		if tc.reasonHint != "" && !strings.Contains(got.Reason, tc.reasonHint) {
			t.Fatalf("deployment %s reason = %q，必须写明 %q", tc.id, got.Reason, tc.reasonHint)
		}
	}
	again, err := db.ReconcileHeldDigestDeployments(ctx, node.ID, map[string]bool{held.Digest: true}, Now())
	if err != nil {
		t.Fatalf("第二次 reconcile: %v", err)
	}
	if again.Promoted != 0 || again.Reset != 0 {
		t.Fatalf("第二次对账应无改动：%+v", again)
	}
	if _, err := db.ReconcileHeldDigestDeployments(ctx, "", nil, Now()); err == nil {
		t.Fatal("空 nodeID 必须报错，不能对整张表动手")
	}
}
