//go:build anotify_debug

package store

import (
	"context"
	"strings"
	"testing"
)

func requireInvariantPanic(t *testing.T, want string, fn func()) {
	t.Helper()
	defer func() {
		r := recover()
		if r == nil {
			t.Fatalf("debug 构建下违反 %q 必须 panic", want)
		}
		if msg, _ := r.(string); !strings.Contains(msg, want) {
			t.Fatalf("panic 要带具名不变量 %q，实际：%v", want, r)
		}
	}()
	fn()
}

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

func TestSlotLedgerInvariantPanicsInDebug(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c := capPerNode(t, db, nsID, "debug-slot", 2)
	node := v4Node(t, db, "debug-slot-node", 2)
	task := v4Task(t, db, nsID, c, "tr_debug_slot", "")
	leaseID, _, _ := v4Grant(t, db, task.ID, node.ID, "asg-debug-slot")
	instanceID := busyInstanceID(t, db, node.ID)

	assertSlotLedgerBoundOn(ctx, db, instanceID, task.ID, leaseID)
	corruptSlotLease(t, db, instanceID)
	requireInvariantPanic(t, InvariantSlotLedger, func() {
		assertSlotLedgerBoundOn(ctx, db, instanceID, task.ID, leaseID)
	})
}

func TestTerminalConvergedInvariantPanicsInDebug(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c := capPerNode(t, db, nsID, "debug-terminal", 2)
	node := v4Node(t, db, "debug-terminal-node", 2)
	task := v4Task(t, db, nsID, c, "tr_debug_terminal", "")
	_, _, attempt := v4Grant(t, db, task.ID, node.ID, "asg-debug-terminal")
	instanceID := busyInstanceID(t, db, node.ID)

	requireInvariantPanic(t, InvariantTerminalConverged, func() {
		assertTerminalConvergedOn(ctx, db, task.ID, &FinishReap{Attempt: attempt, InstanceID: instanceID})
	})
	if err := db.writeTx(ctx, "converge", func(ex txExec) error {
		if _, err := ex.execContext(ctx,
			`UPDATE task_attempts SET reaped_at = 1 WHERE task_id = ? AND attempt = ?`, task.ID, attempt); err != nil {
			return err
		}
		_, err := ex.execContext(ctx,
			`UPDATE node_instances SET busy_task = NULL, busy_attempt = 0, busy_lease_id = '' WHERE id = ?`, instanceID)
		return err
	}); err != nil {
		t.Fatalf("收敛两本账: task=%s err=%v", task.ID, err)
	}
	assertTerminalConvergedOn(ctx, db, task.ID, &FinishReap{Attempt: attempt, InstanceID: instanceID})
}

func TestGrantEligibleInvariantPanicsInDebug(t *testing.T) {
	assertGrantNodeEligible("n1", NodeStatusOnline, false)
	requireInvariantPanic(t, InvariantGrantEligible, func() {
		assertGrantNodeEligible("n1", NodeStatusOnline, true)
	})
	requireInvariantPanic(t, InvariantGrantEligible, func() {
		assertGrantNodeEligible("n1", NodeStatusOffline, false)
	})
}
