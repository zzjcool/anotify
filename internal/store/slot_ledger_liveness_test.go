package store

import (
	"context"
	"errors"
	"testing"
)

func TestPendingRetryEscapesOwnSupersededSlotDeadlock(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c := capWithLimits(t, db, nsID, "pending-self-deadlock", 2, 1)
	node := v4Node(t, db, "pending-self-deadlock-node", 1)
	task := v4Task(t, db, nsID, c, "tr_pending_self_deadlock", "")

	_, _, ghost := v4Grant(t, db, task.ID, node.ID, "asg-self-1")
	running := v4MustPhase(t, db, nsID, task.ID, TaskRunning)
	if _, _, err := db.RecoverLostLeases(ctx, *running.LeaseUntil+1); err != nil {
		t.Fatalf("recover 租约: %v", err)
	}
	v4MustPhase(t, db, nsID, task.ID, TaskPending)
	if busy := v4BusySlots(t, db, node.ID); busy != 1 {
		t.Fatalf("重排不回收旧槽：唯一那一格必须仍压着旧 attempt，得到 busy=%d", busy)
	}
	stale, err := db.GetTaskAttempt(ctx, task.ID, ghost)
	if err != nil {
		t.Fatalf("读旧 attempt: %v", err)
	}
	if stale.ReapedAt != nil || stale.Phase != AttemptPhaseRequeued {
		t.Fatalf("重排后的旧 attempt 应是 requeued 且未回收：%+v", stale)
	}

	if err := db.AssignTask(ctx, task.ID, node.ID, "asg-self-2", 1); err != nil {
		t.Fatalf("assign 第二次: %v", err)
	}
	lease2, _, _, gotAttempt, _, gerr := db.GrantLeaseAuthorized(ctx, v4Auth(t, db, node.ID),
		task.ID, "asg-self-2", 1, 0, Now())
	if gerr != nil {
		t.Fatalf("单槽节点上的重排不得被自己的旧 attempt 卡死（#798）: %v", gerr)
	}
	if gotAttempt != 2 || lease2 == "" {
		t.Fatalf("第二次执行应拿到 attempt 2 与新租约，得到 attempt=%d lease=%q", gotAttempt, lease2)
	}
	v4MustPhase(t, db, nsID, task.ID, TaskRunning)
	reaped, err := db.GetTaskAttempt(ctx, task.ID, ghost)
	if err != nil {
		t.Fatalf("二次读旧 attempt: %v", err)
	}
	if reaped.ReapedAt == nil || reaped.ReclaimReason != ReclaimReasonSlotAccept {
		t.Fatalf("旧 attempt 必须按节点 accept 这一格的事实补 reaped：%+v", reaped)
	}
}

func TestGrantDoesNotReapAnotherTasksSlotBinding(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c := capPerNode(t, db, nsID, "grant-foreign-slot", 2)
	node := v4Node(t, db, "grant-foreign-slot-node", 2)

	owner := v4Task(t, db, nsID, c, "tr_foreign_slot_owner", "")
	_, _, ownerAttempt := v4Grant(t, db, owner.ID, node.ID, "asg-foreign-owner")

	mine := v4Task(t, db, nsID, c, "tr_foreign_slot_mine", "")
	if err := db.AssignTask(ctx, mine.ID, node.ID, "asg-foreign-mine", 1); err != nil {
		t.Fatalf("assign mine: %v", err)
	}
	_, _, _, _, _, err := db.GrantLeaseAuthorized(ctx, v4Auth(t, db, node.ID),
		mine.ID, "asg-foreign-mine", 1, 0, Now())
	if !errors.Is(err, ErrSlotUnavailable) {
		t.Fatalf("节点报回来的那格属于别的任务，grant 必须 ErrSlotUnavailable，得到 %v", err)
	}
	kept, kerr := db.GetTaskAttempt(ctx, owner.ID, ownerAttempt)
	if kerr != nil {
		t.Fatalf("读占用者的 attempt: %v", kerr)
	}
	if kept.ReapedAt != nil {
		t.Fatalf("别人的绑定不得被这次 grant 回收：%+v", kept)
	}
	if busy := v4BusySlots(t, db, node.ID); busy != 1 {
		t.Fatalf("占用者的槽必须原样留着，得到 busy=%d", busy)
	}
}

func TestBudgetCountsPhysicalSlotsNotUnreapedRows(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c := capPerNode(t, db, nsID, "slot-dedupe", 4)
	node := v4Node(t, db, "slot-dedupe-node", 4)
	task := v4Task(t, db, nsID, c, "tr_slot_dedupe", "")

	_, _, first := v4Grant(t, db, task.ID, node.ID, "asg-dedupe-1")
	running1 := v4MustPhase(t, db, nsID, task.ID, TaskRunning)
	if _, _, err := db.RecoverLostLeases(ctx, *running1.LeaseUntil+1); err != nil {
		t.Fatalf("recover 第一次: %v", err)
	}
	_, _, second := v4Grant(t, db, task.ID, node.ID, "asg-dedupe-2")
	running2 := v4MustPhase(t, db, nsID, task.ID, TaskRunning)
	if _, _, err := db.RecoverLostLeases(ctx, *running2.LeaseUntil+1); err != nil {
		t.Fatalf("recover 第二次: %v", err)
	}

	var instanceID string
	if err := db.QueryRow(`SELECT id FROM node_instances WHERE node_id = ? AND slot = 0`, node.ID).
		Scan(&instanceID); err != nil {
		t.Fatalf("读 slot 0 实例: %v", err)
	}
	if _, err := db.Exec(`UPDATE task_attempts SET instance_id = ?, slot = 0
	                       WHERE task_id = ? AND attempt IN (?, ?)`, instanceID, task.ID, first, second); err != nil {
		t.Fatalf("造同槽两代未回收 attempt: %v", err)
	}

	next := v4Task(t, db, nsID, c, "tr_slot_dedupe_next", "")
	budgets, err := db.DispatchBudgets(ctx, next, []string{node.ID}, 0)
	if err != nil {
		t.Fatalf("dispatch budgets: %v", err)
	}
	got := budgets[node.ID]
	if got.TotalUsed != 1 || got.PinnedUsed != 1 {
		t.Fatalf("同一物理槽上的多行未回收 attempt 只能算一格（#798），得到 %+v", got)
	}
}
func TestReleaseSlotNeedsExactAttemptIdentity(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	node := v4Node(t, db, "release-exact-node", 1)
	instanceID, err := db.LeaseSlot(ctx, node.ID, "tsk_release_exact", 2, "lse_release_exact", 0)
	if err != nil {
		t.Fatalf("lease slot: %v", err)
	}
	if _, err := db.Exec(`UPDATE node_instances SET busy_attempt = 0 WHERE id = ?`, instanceID); err != nil {
		t.Fatalf("造没有 attempt 身份的遗留行: %v", err)
	}
	if err := db.ReleaseSlot(ctx, node.ID, instanceID, "tsk_release_exact", 2); err != nil {
		t.Fatalf("release slot: %v", err)
	}
	insts, err := db.ListInstances(ctx, node.ID)
	if err != nil {
		t.Fatalf("list instances: %v", err)
	}
	if insts[0].BusyTask == nil {
		t.Fatalf("attempt 对不上的释放不得清槽（#798）：%+v", insts[0])
	}
	if err := db.ReleaseSlot(ctx, node.ID, instanceID, "tsk_release_exact", 0); err != nil {
		t.Fatalf("release slot (不带 attempt): %v", err)
	}
	insts, err = db.ListInstances(ctx, node.ID)
	if err != nil {
		t.Fatalf("list instances: %v", err)
	}
	if insts[0].BusyTask != nil {
		t.Fatalf("不带 attempt 的释放仍按 (instance, task) 清槽：%+v", insts[0])
	}
}

func TestDispatchBudgetMemoInvalidateNodeRereadsReal(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c := capPerNode(t, db, nsID, "memo-invalidate", 4)
	node := v4Node(t, db, "memo-invalidate-node", 2)
	next := v4Task(t, db, nsID, c, "tr_memo_invalidate", "")
	memo := &DispatchBudgetMemo{}

	before, err := db.DispatchBudgetsMemoized(ctx, next, []string{node.ID}, 0, memo)
	if err != nil {
		t.Fatalf("dispatch budgets: %v", err)
	}
	if before[node.ID].TotalUsed != 0 {
		t.Fatalf("起点应没有真实占用：%+v", before[node.ID])
	}

	other := v4Task(t, db, nsID, c, "tr_memo_invalidate_other", "")
	v4Grant(t, db, other.ID, node.ID, "asg-memo-invalidate")
	cached, err := db.DispatchBudgetsMemoized(ctx, next, []string{node.ID}, 0, memo)
	if err != nil {
		t.Fatalf("dispatch budgets (cached): %v", err)
	}
	if cached[node.ID].TotalUsed != 0 {
		t.Fatalf("memo 在 invalidate 之前给出的就是旧计数（这条用例的前提）：%+v", cached[node.ID])
	}

	memo.InvalidateNode(node.ID)
	fresh, err := db.DispatchBudgetsMemoized(ctx, next, []string{node.ID}, 0, memo)
	if err != nil {
		t.Fatalf("dispatch budgets (fresh): %v", err)
	}
	if fresh[node.ID].TotalUsed != 1 {
		t.Fatalf("invalidate 之后必须重读真实占用（#798）：%+v", fresh[node.ID])
	}
}
