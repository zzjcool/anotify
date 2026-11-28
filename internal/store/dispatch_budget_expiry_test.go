package store

// dispatch_budget_expiry_test.go 钉住 #739 的根因：三层预算不能把「窗口已过」或「任务已终态」
// 的 lease-free reservation 算成占用——否则一次被预算拒掉的 grant 会永久钉住 pinned 预算。

import (
	"context"
	"testing"
)

func TestBudgetIgnoresStaleReservations(t *testing.T) {
	db := newTestDB(t)
	nsID, _ := newTestNS(t, db)
	c := capPerNode(t, db, nsID, "impl-739", 1)
	node := v4Node(t, db, "host-ws", 2)
	ctx := context.Background()
	now := Now()
	busy := true

	queued := v4Task(t, db, nsID, c, "tr_739_reserved", "")
	prop, err := db.ProposeTaskAssignment(ctx, AssignmentProposalInputs{
		TaskID: queued.ID, NodeID: node.ID, ProposedAttempt: 1, Now: now,
	})
	if err != nil {
		t.Fatalf("提议候选: %v", err)
	}
	// 节点接住了派发（reservation）但 grant 没发生：留下 lease-free 预约。
	if _, err := db.ReclaimStaleSlots(ctx, node.ID, []SlotObservation{{
		Slot: 0, Busy: &busy, TaskID: queued.ID,
		AssignmentID: prop.AssignmentID, ProposedAttempt: 1,
	}}, now); err != nil {
		t.Fatalf("落 reservation 事实: %v", err)
	}
	next := v4Task(t, db, nsID, c, "tr_739_next", "")
	live, err := db.DispatchBudgets(ctx, next, []string{node.ID}, now+1)
	if err != nil {
		t.Fatalf("预算: %v", err)
	}
	if live[node.ID].PinnedUsed == 0 || live[node.ID].AdmitsOne() {
		t.Fatalf("窗口内的 reservation 是真实占用，必须算进预算：%+v", live[node.ID])
	}
	expired, err := db.DispatchBudgets(ctx, next, []string{node.ID}, now+AssignmentWindowSec+60)
	if err != nil {
		t.Fatalf("预算（过期后）: %v", err)
	}
	if expired[node.ID].PinnedUsed != 0 || !expired[node.ID].AdmitsOne() {
		t.Fatalf("窗口过了的 reservation 不是占用（否则一次被拒的 grant 永久钉死预算）：%+v", expired[node.ID])
	}

	// 终态任务的预约同理：取消后它的残留不能继续占预算。
	if err := db.RequestCancel(ctx, queued.ID, "probe", now+2); err != nil {
		t.Fatalf("取消: %v", err)
	}
	cancelled, err := db.DispatchBudgets(ctx, next, []string{node.ID}, now+3)
	if err != nil {
		t.Fatalf("预算（取消后）: %v", err)
	}
	if cancelled[node.ID].PinnedUsed != 0 || !cancelled[node.ID].AdmitsOne() {
		t.Fatalf("终态任务的 reservation 不算占用（与 #660 的「终态任务不算」同一条）：%+v", cancelled[node.ID])
	}
}
