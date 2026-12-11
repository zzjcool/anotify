//go:build !anotify_debug

package store

import (
	"context"
	"testing"
)

func corruptSlotLease(t *testing.T, db *DB, instanceID string) {
	t.Helper()
	if err := db.writeTx(context.Background(), "corrupt slot", func(ex txExec) error {
		_, err := ex.execContext(context.Background(),
			`UPDATE node_instances SET busy_lease_id = '' WHERE id = ?`, instanceID)
		return err
	}); err != nil {
		t.Fatalf("破坏槽位账本: %v", err)
	}
}

func busyInstanceID(t *testing.T, db *DB, nodeID string) string {
	t.Helper()
	rows, err := db.ListInstances(context.Background(), nodeID)
	if err != nil {
		t.Fatalf("列实例: %v", err)
	}
	for _, inst := range rows {
		if inst.BusyTask != nil && *inst.BusyTask != "" {
			return inst.ID
		}
	}
	t.Fatalf("节点 %s 上没有占用中的槽位", nodeID)
	return ""
}

func TestInvariantsAreInertInRelease(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c := capPerNode(t, db, nsID, "release-invariants", 2)
	node := v4Node(t, db, "release-invariants-node", 2)
	task := v4Task(t, db, nsID, c, "tr_release_invariants", "")
	leaseID, _, attempt := v4Grant(t, db, task.ID, node.ID, "asg-release-invariants")
	instanceID := busyInstanceID(t, db, node.ID)

	corruptSlotLease(t, db, instanceID)
	assertSlotLedgerBoundOn(ctx, db, instanceID, task.ID, leaseID)
	assertTerminalConvergedOn(ctx, db, task.ID, &FinishReap{Attempt: attempt, InstanceID: instanceID})
	assertGrantNodeEligible(node.ID, NodeStatusOffline, true)
	rows, err := db.ListInstances(ctx, node.ID)
	var corrupt *NodeInstance
	if err == nil {
		for i := range rows {
			if rows[i].BusyTask != nil && *rows[i].BusyTask == task.ID {
				corrupt = rows[i]
			}
		}
	}
	if corrupt == nil || corrupt.BusyLeaseID != "" {
		t.Fatalf("release 构建下账本应保持被破坏的占用行: rows=%+v err=%v", rows, err)
	}
}
