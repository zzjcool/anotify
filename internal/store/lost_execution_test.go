package store

import (
	"context"
	"errors"
	"testing"

	"github.com/zzjcool/anotify/internal/artifact"
	"github.com/zzjcool/anotify/internal/protocol"
)

// idleOnly 是重启后的节点唯一能给出的槽位事实：明确空闲、不带任何引用（#675）。
func idleOnly(slot int, now int64) SlotObservation {
	no := false
	return SlotObservation{Slot: slot, Busy: &no, ObservedAt: now}
}

// busySlot 返回节点当前被占用的那个槽位号。
func busySlot(t *testing.T, db *DB, nodeID string) int {
	t.Helper()
	insts, err := db.ListInstances(context.Background(), nodeID)
	if err != nil {
		t.Fatalf("列槽位: %v", err)
	}
	for _, in := range insts {
		if in.BusyTask != nil {
			return in.Slot
		}
	}
	t.Fatalf("节点 %s 没有占用中的槽位", nodeID)
	return -1
}

// TestReclaimLostExecutionsRequeuesAndFreesSlot 是 #675 的主路径：节点重启后在 hello 里
// 把旧执行的槽报成「明确空闲」，任务必须秒级重排（不是等 180s 租约 TTL），且两本账
// 同时收敛（#660：pending 任务不进终态收敛，槽留着就是永久满负荷）。
func TestReclaimLostExecutionsRequeuesAndFreesSlot(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c := v4CapWith(t, db, &CapabilityVersion{NamespaceID: nsID, Name: "lost-exec", Version: 1})
	node := v4Node(t, db, "lost-node", 1)
	task := v4Task(t, db, nsID, c, "tr_lost_exec", "")
	leaseID, _, attempt := v4Grant(t, db, task.ID, node.ID, "asg-lost")
	running := v4MustPhase(t, db, nsID, task.ID, TaskRunning)
	slot := busySlot(t, db, node.ID)

	now := Now()
	out, err := db.ReclaimLostExecutions(ctx, node.ID, true, []SlotObservation{idleOnly(slot, now)}, now)
	if err != nil {
		t.Fatalf("对账丢失执行: %v", err)
	}
	if out.Executions != 1 || out.Reservations != 0 {
		t.Fatalf("应恰好回收 1 条执行、0 条预约，得到 %+v", out)
	}
	if len(out.Requeued) != 1 || out.Requeued[0] != task.ID {
		t.Fatalf("任务应被立即重排，得到 requeued=%v", out.Requeued)
	}
	if len(out.Abandoned) != 0 {
		t.Fatalf("预算还有余时不该终局，得到 %v", out.Abandoned)
	}

	back := v4MustPhase(t, db, nsID, task.ID, TaskPending)
	if back.WaitingReason != WaitingRetryBackoff {
		t.Fatalf("重排必须落 retry_backoff，得到 %q", back.WaitingReason)
	}
	if back.NextAttemptAt == nil {
		t.Fatalf("重排必须带 nextAttemptAt（#966）")
	}
	if want := now + RetryBackoff(attempt) + protocol.Seconds(protocol.LeaseTermGrace); *back.NextAttemptAt != want {
		t.Fatalf("重排退避必须精确等于 now+RetryBackoff(%d)+LeaseTermGrace = %d（#966：少了宽限就是同一副作用跑两遍），得到 %d",
			attempt, want, *back.NextAttemptAt)
	}
	if back.LeaseID != "" || back.LeaseUntil != nil || back.AttemptTokenHash != "" {
		t.Fatalf("旧租约必须吊销（否则旧结果的栅栏不成立）：lease=%q until=%v token=%q",
			back.LeaseID, back.LeaseUntil, back.AttemptTokenHash)
	}
	if back.Attempt != running.Attempt {
		t.Fatalf("重排不消耗也不回退 attempt：%d → %d", running.Attempt, back.Attempt)
	}
	if busy := v4BusySlots(t, db, node.ID); busy != 0 {
		t.Fatalf("槽账必须收敛（#660）：仍有 %d 个槽被占", busy)
	}

	att, err := db.GetTaskAttempt(ctx, task.ID, attempt)
	if err != nil {
		t.Fatalf("读 attempt: %v", err)
	}
	if att.ReapedAt == nil {
		t.Fatalf("节点已证明该执行不在，重排分支也必须写 reaped（#660）：%+v", att)
	}
	if att.ReclaimReason != ReclaimReasonLostExecution {
		t.Fatalf("回收事实必须记录来源 %q，得到 %q", ReclaimReasonLostExecution, att.ReclaimReason)
	}
	if att.LeaseID != leaseID {
		t.Fatalf("历史 attempt 的授权事实要被保留：lease=%q want %q", att.LeaseID, leaseID)
	}

	again, err := db.ReclaimLostExecutions(ctx, node.ID, true, []SlotObservation{idleOnly(slot, Now())}, Now())
	if err != nil {
		t.Fatalf("重复对账: %v", err)
	}
	if again.Executions != 0 || again.Reservations != 0 {
		t.Fatalf("重复对账必须幂等（槽已空闲），得到 %+v", again)
	}
}

// TestReclaimLostExecutionsAbandonsAtBudget：重试预算用尽时走与租约巡检同一套终局。
func TestReclaimLostExecutionsAbandonsAtBudget(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c := onceCap(t, db, nsID, "lost-once")
	node := v4Node(t, db, "lost-once-node", 1)
	task := v4Task(t, db, nsID, c, "tr_lost_once", "")
	_, _, attempt := v4Grant(t, db, task.ID, node.ID, "asg-lost-once")
	slot := busySlot(t, db, node.ID)

	out, err := db.ReclaimLostExecutions(ctx, node.ID, true, []SlotObservation{idleOnly(slot, Now())}, Now())
	if err != nil {
		t.Fatalf("对账丢失执行: %v", err)
	}
	if len(out.Abandoned) != 1 || out.Abandoned[0] != task.ID {
		t.Fatalf("预算用尽必须终局（%v），得到 %+v", TaskAbandoned, out)
	}
	v4MustPhase(t, db, nsID, task.ID, TaskAbandoned)
	if busy := v4BusySlots(t, db, node.ID); busy != 0 {
		t.Fatalf("终局必须同时清槽账（#660）：仍有 %d 个槽被占", busy)
	}
	att, err := db.GetTaskAttempt(ctx, task.ID, attempt)
	if err != nil {
		t.Fatalf("读 attempt: %v", err)
	}
	if att.ReapedAt == nil || att.ReclaimReason != ReclaimReasonLeaseAbandon {
		t.Fatalf("终局沿用巡检口径（reaped + %q），得到 %+v", ReclaimReasonLeaseAbandon, att)
	}
}

// TestReclaimLostExecutionsIgnoresUnknownBusyAndReferenced：只有「断开后重连」+「明确
// 空闲且不带引用」才动手——未知（nil）、明确仍在跑、带历史引用的 idle、以及同一连接上的
// rehello 都不能被这条路径回收。
func TestReclaimLostExecutionsIgnoresUnknownBusyAndReferenced(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c := v4CapWith(t, db, &CapabilityVersion{NamespaceID: nsID, Name: "lost-keep", Version: 1})
	node := v4Node(t, db, "lost-keep-node", 1)
	task := v4Task(t, db, nsID, c, "tr_lost_keep", "")
	leaseID, _, attempt := v4Grant(t, db, task.ID, node.ID, "asg-keep")
	slot := busySlot(t, db, node.ID)

	yes := true
	no := false
	cases := []struct {
		name        string
		reconnected bool
		obs         SlotObservation
	}{
		{"未断言（Busy=nil）", true, SlotObservation{Slot: slot, ObservedAt: Now()}},
		{"明确仍在跑", true, SlotObservation{Slot: slot, Busy: &yes, TaskID: task.ID, Attempt: attempt, LeaseID: leaseID, ObservedAt: Now()}},
		{"带历史引用的 idle（精确匹配归 ReclaimStaleSlots）", true, SlotObservation{Slot: slot, Busy: &no, TaskID: task.ID, Attempt: attempt, LeaseID: leaseID, ObservedAt: Now()}},
		{"同一连接上的 rehello", false, idleOnly(slot, Now())},
	}
	for _, tc := range cases {
		out, err := db.ReclaimLostExecutions(ctx, node.ID, tc.reconnected, []SlotObservation{tc.obs}, Now())
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if out.Executions != 0 || out.Reservations != 0 {
			t.Fatalf("%s 不该被这条路径回收，得到 %+v", tc.name, out)
		}
		v4MustPhase(t, db, nsID, task.ID, TaskRunning)
		if busy := v4BusySlots(t, db, node.ID); busy != 1 {
			t.Fatalf("%s 之后槽账不得变化，得到 %d", tc.name, busy)
		}
	}
}

// TestReclaimLostExecutionsClearsLostReservation：没 grant 的预约同样只在节点内存里，
// 重启后必须清掉（否则那格一直算忙），但绝不伪造 attempt 事实。
func TestReclaimLostExecutionsClearsLostReservation(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c := v4CapWith(t, db, &CapabilityVersion{NamespaceID: nsID, Name: "lost-res", Version: 1})
	node := v4Node(t, db, "lost-res-node", 1)
	task := v4Task(t, db, nsID, c, "tr_lost_res", "")
	if err := db.AssignTask(ctx, task.ID, node.ID, "asg-res", 1); err != nil {
		t.Fatalf("派发候选: %v", err)
	}
	yes := true
	if _, err := db.ReclaimStaleSlots(ctx, node.ID, []SlotObservation{{
		Slot: 0, Busy: &yes, TaskID: task.ID, AssignmentID: "asg-res", ProposedAttempt: 1, ObservedAt: Now(),
	}}, Now()); err != nil {
		t.Fatalf("落预约: %v", err)
	}
	if busy := v4BusySlots(t, db, node.ID); busy != 1 {
		t.Fatalf("预约应占 1 个槽，得到 %d", busy)
	}

	out, err := db.ReclaimLostExecutions(ctx, node.ID, true, []SlotObservation{idleOnly(0, Now())}, Now())
	if err != nil {
		t.Fatalf("对账丢失预约: %v", err)
	}
	if out.Reservations != 1 || out.Executions != 0 {
		t.Fatalf("应恰好清 1 条预约、不碰执行，得到 %+v", out)
	}
	if busy := v4BusySlots(t, db, node.ID); busy != 0 {
		t.Fatalf("失效预约必须清槽，仍有 %d 个占用", busy)
	}
	v4MustPhase(t, db, nsID, task.ID, TaskPending)
	if _, err := db.GetTaskAttempt(ctx, task.ID, 1); err == nil {
		t.Fatalf("预约不是执行：不得凭空造 attempt 事实")
	}
}

// TestReclaimLostExecutionsSettlesRequeuedTaskSlot 覆盖现场那个形态：任务已被巡检重排
// 成 pending，但物理槽还绑着旧 attempt（巡检不敢假设进程已死）。节点明确说空闲之后，
// 这条悬挂的槽账必须收敛，且不再动相位。
func TestReclaimLostExecutionsSettlesRequeuedTaskSlot(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c := v4CapWith(t, db, &CapabilityVersion{NamespaceID: nsID, Name: "lost-hang", Version: 1})
	node := v4Node(t, db, "lost-hang-node", 1)
	task := v4Task(t, db, nsID, c, "tr_lost_hang", "")
	_, _, attempt := v4Grant(t, db, task.ID, node.ID, "asg-hang")
	running := v4MustPhase(t, db, nsID, task.ID, TaskRunning)
	slot := busySlot(t, db, node.ID)
	if _, _, err := db.RecoverLostLeases(ctx, *running.LeaseUntil+1); err != nil {
		t.Fatalf("租约巡检: %v", err)
	}
	if busy := v4BusySlots(t, db, node.ID); busy != 1 {
		t.Fatalf("巡检只重排、不释槽（前提），得到 %d", busy)
	}

	out, err := db.ReclaimLostExecutions(ctx, node.ID, true, []SlotObservation{idleOnly(slot, Now())}, Now())
	if err != nil {
		t.Fatalf("对账悬挂槽: %v", err)
	}
	if out.Executions != 1 || len(out.Requeued) != 0 || len(out.Abandoned) != 0 {
		t.Fatalf("只该收敛槽位与回收事实，不该再动相位，得到 %+v", out)
	}
	v4MustPhase(t, db, nsID, task.ID, TaskPending)
	if busy := v4BusySlots(t, db, node.ID); busy != 0 {
		t.Fatalf("悬挂槽必须收敛（#660），仍有 %d 个占用", busy)
	}
	att, err := db.GetTaskAttempt(ctx, task.ID, attempt)
	if err != nil {
		t.Fatalf("读 attempt: %v", err)
	}
	if att.ReapedAt == nil || att.ReclaimReason != ReclaimReasonLostExecution {
		t.Fatalf("必须补 reaped 事实（%q），得到 %+v", ReclaimReasonLostExecution, att)
	}
}

// staleLiveGrant 造出「旧 attempt 的槽还绑着、任务已在别处跑 attempt 2」的形态。
func staleLiveGrant(t *testing.T, db *DB, nodeA, nodeB *Node, task *Task) (oldSlot int, lease2 string) {
	t.Helper()
	ctx := context.Background()
	if _, _, att1 := v4Grant(t, db, task.ID, nodeA.ID, "asg-old"); att1 != 1 {
		t.Fatalf("first attempt = %d", att1)
	}
	oldSlot = busySlot(t, db, nodeA.ID)
	running := v4MustPhase(t, db, task.NamespaceID, task.ID, TaskRunning)
	if _, _, err := db.RecoverLostLeases(ctx, *running.LeaseUntil+1); err != nil {
		t.Fatalf("租约巡检: %v", err)
	}
	v4MustPhase(t, db, task.NamespaceID, task.ID, TaskPending)
	lease2, _, att2 := v4Grant(t, db, task.ID, nodeB.ID, "asg-new")
	if att2 != 2 {
		t.Fatalf("second attempt = %d", att2)
	}
	v4MustPhase(t, db, task.NamespaceID, task.ID, TaskRunning)
	return oldSlot, lease2
}

// TestReclaimLostExecutionsIgnoresStaleBindingOfLiveAttempt：旧绑定不得重排活着的执行。
func TestReclaimLostExecutionsIgnoresStaleBindingOfLiveAttempt(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	two := 2
	spec := v4Spec("", nil, "")
	spec.Concurrency = artifact.Concurrency{MaxPerNode: &two}
	c := v4CapWith(t, db, &CapabilityVersion{NamespaceID: nsID, Name: "stale-same", Version: 1, Spec: spec})
	node := v4Node(t, db, "stale-same-node", 2)
	task := v4Task(t, db, nsID, c, "tr_stale_same", "")
	oldSlot, lease2 := staleLiveGrant(t, db, node, node, task)

	yes := true
	out, err := db.ReclaimLostExecutions(ctx, node.ID, true, []SlotObservation{
		idleOnly(oldSlot, Now()),
		{Slot: 1, Busy: &yes, TaskID: task.ID, Attempt: 2, LeaseID: lease2, ObservedAt: Now()},
	}, Now())
	if err != nil {
		t.Fatalf("对账: %v", err)
	}
	got := v4MustPhase(t, db, nsID, task.ID, TaskRunning)
	if got.Attempt != 2 || got.LeaseID != lease2 {
		t.Fatalf("活着的 attempt 2 被改坏：attempt=%d lease=%q（want 2/%q）", got.Attempt, got.LeaseID, lease2)
	}
	if len(out.Requeued) != 0 || len(out.Abandoned) != 0 || out.Executions != 1 {
		t.Fatalf("只该收敛旧槽与 reaped，得到 %+v", out)
	}
	if busy := v4BusySlots(t, db, node.ID); busy != 1 {
		t.Fatalf("旧槽必须收敛、新槽保持占用，得到 busy=%d", busy)
	}
	att, err := db.GetTaskAttempt(ctx, task.ID, 1)
	if err != nil || att.ReapedAt == nil || att.ReclaimReason != ReclaimReasonLostExecution {
		t.Fatalf("旧 attempt 要补 reaped 事实，得到 %+v / %v", att, err)
	}
}

// TestReclaimLostExecutionsIgnoresStaleBindingOnOtherNode：A 掉线→任务重排到 B→A 回来。
func TestReclaimLostExecutionsIgnoresStaleBindingOnOtherNode(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c := v4CapWith(t, db, &CapabilityVersion{NamespaceID: nsID, Name: "stale-cross", Version: 1})
	nodeA := v4Node(t, db, "stale-a", 1)
	nodeB := v4Node(t, db, "stale-b", 1)
	task := v4Task(t, db, nsID, c, "tr_stale_cross", "")
	oldSlot, lease2 := staleLiveGrant(t, db, nodeA, nodeB, task)

	out, err := db.ReclaimLostExecutions(ctx, nodeA.ID, true, []SlotObservation{idleOnly(oldSlot, Now())}, Now())
	if err != nil {
		t.Fatalf("对账: %v", err)
	}
	got := v4MustPhase(t, db, nsID, task.ID, TaskRunning)
	if got.NodeID == nil || *got.NodeID != nodeB.ID || got.LeaseID != lease2 {
		t.Fatalf("节点 B 上正在跑的执行被改坏：node=%v lease=%q（want %s/%q）", got.NodeID, got.LeaseID, nodeB.ID, lease2)
	}
	if len(out.Requeued) != 0 || out.Executions != 1 || v4BusySlots(t, db, nodeA.ID) != 0 {
		t.Fatalf("A 的悬挂槽只该收敛，得到 %+v / busyA=%d", out, v4BusySlots(t, db, nodeA.ID))
	}
	if busy := v4BusySlots(t, db, nodeB.ID); busy != 1 {
		t.Fatalf("B 的执行不得被动，得到 busyB=%d", busy)
	}
}

// TestReclaimLostExecutionsSettlesSlotWhenTaskRowGone：任务行已删（级联带走 attempt 行）。
func TestReclaimLostExecutionsSettlesSlotWhenTaskRowGone(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c := v4CapWith(t, db, &CapabilityVersion{NamespaceID: nsID, Name: "no-task", Version: 1})
	node := v4Node(t, db, "no-task-node", 1)
	task := v4Task(t, db, nsID, c, "tr_no_task", "")
	_, _, attempt := v4Grant(t, db, task.ID, node.ID, "asg-no-task")
	if _, err := db.Exec(`DELETE FROM tasks WHERE id = ?`, task.ID); err != nil {
		t.Fatalf("删任务行: %v", err)
	}

	out, err := db.ReclaimLostExecutions(ctx, node.ID, true, []SlotObservation{idleOnly(0, Now())}, Now())
	if err != nil {
		t.Fatalf("对账: %v", err)
	}
	if out.Executions != 0 || out.Released != 1 || len(out.Requeued) != 0 || len(out.Abandoned) != 0 {
		t.Fatalf("任务行缺失只该释槽、不写 reaped，得到 %+v", out)
	}
	if busy := v4BusySlots(t, db, node.ID); busy != 0 {
		t.Fatalf("槽必须释放，得到 busy=%d", busy)
	}
	if _, err := db.GetTaskAttempt(ctx, task.ID, attempt); !errors.Is(err, ErrNotFound) {
		t.Fatalf("级联应带走 attempt 行，得到 %v", err)
	}
}

// TestReclaimLostExecutionsReleasesSlotWithoutAttemptFact：没事实可写时只释槽，不谎报回收。
func TestReclaimLostExecutionsReleasesSlotWithoutAttemptFact(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c := v4CapWith(t, db, &CapabilityVersion{NamespaceID: nsID, Name: "no-attempt", Version: 1})
	node := v4Node(t, db, "no-attempt-node", 1)
	task := v4Task(t, db, nsID, c, "tr_no_attempt", "")
	_, _, attempt := v4Grant(t, db, task.ID, node.ID, "asg-no-attempt")
	if _, err := db.Exec(`DELETE FROM task_attempts WHERE task_id = ? AND attempt = ?`, task.ID, attempt); err != nil {
		t.Fatalf("删 attempt 行: %v", err)
	}

	out, err := db.ReclaimLostExecutions(ctx, node.ID, true, []SlotObservation{idleOnly(0, Now())}, Now())
	if err != nil {
		t.Fatalf("对账: %v", err)
	}
	if out.Executions != 0 || out.Released != 1 || v4BusySlots(t, db, node.ID) != 0 {
		t.Fatalf("应只释槽、不计已回收，得到 %+v / busy=%d", out, v4BusySlots(t, db, node.ID))
	}
	v4MustPhase(t, db, nsID, task.ID, TaskRunning)
}

// TestReclaimLostExecutionsCancelledInFlight：取消在飞的丢失执行终局为 cancelled。
func TestReclaimLostExecutionsCancelledInFlight(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c := v4CapWith(t, db, &CapabilityVersion{NamespaceID: nsID, Name: "lost-cancel", Version: 1})
	node := v4Node(t, db, "lost-cancel-node", 1)
	task := v4Task(t, db, nsID, c, "tr_lost_cancel", "")
	_, _, attempt := v4Grant(t, db, task.ID, node.ID, "asg-lost-cancel")
	if err := db.RequestCancel(ctx, task.ID, "用户取消", Now()); err != nil {
		t.Fatalf("记录取消意图: %v", err)
	}

	out, err := db.ReclaimLostExecutions(ctx, node.ID, true, []SlotObservation{idleOnly(0, Now())}, Now())
	if err != nil {
		t.Fatalf("对账: %v", err)
	}
	if len(out.Requeued) != 0 || len(out.Abandoned) != 0 || out.Executions != 1 {
		t.Fatalf("取消的丢失执行只该终局，得到 %+v", out)
	}
	if len(out.Cancelled) != 1 || out.Cancelled[0] != task.ID {
		t.Fatalf("取消终局要进 Cancelled 名单（调用方据此补终态事实），得到 %+v", out)
	}
	got := v4MustPhase(t, db, nsID, task.ID, TaskCancelled)
	if got.Error != "用户取消" {
		t.Fatalf("原因码保留用户原因，得到 %q", got.Error)
	}
	att, aerr := db.GetTaskAttempt(ctx, task.ID, attempt)
	if aerr != nil {
		t.Fatalf("读 attempt: %v", aerr)
	}
	if att.Phase != TaskCancelled || att.ReapedAt == nil || att.ReclaimReason != ReclaimReasonLostExecution {
		t.Fatalf("attempt 事实应为「用户取消 + 节点证明 reaped」，得到 %+v", att)
	}
}

// TestReclaimLostExecutionsConflictsOnMismatchedBinding：对不上的绑定整条跳过。
func TestReclaimLostExecutionsConflictsOnMismatchedBinding(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c := v4CapWith(t, db, &CapabilityVersion{NamespaceID: nsID, Name: "lost-conflict", Version: 1})
	node := v4Node(t, db, "lost-conflict-node", 1)
	task := v4Task(t, db, nsID, c, "tr_lost_conflict", "")
	_, _, attempt := v4Grant(t, db, task.ID, node.ID, "asg-lost-conflict")
	if _, err := db.Exec(`UPDATE node_instances SET busy_lease_id = 'lse_bogus'
		WHERE node_id = ? AND busy_task = ?`, node.ID, task.ID); err != nil {
		t.Fatalf("篡改槽绑定: %v", err)
	}

	out, err := db.ReclaimLostExecutions(ctx, node.ID, true, []SlotObservation{idleOnly(0, Now())}, Now())
	if err != nil {
		t.Fatalf("对账: %v", err)
	}
	if len(out.Conflicts) != 1 || out.Executions != 0 || out.Released != 0 {
		t.Fatalf("对不上的绑定必须整条跳过，得到 %+v", out)
	}
	if v4BusySlots(t, db, node.ID) != 1 {
		t.Fatalf("对不上的绑定不得释槽")
	}
	att, aerr := db.GetTaskAttempt(ctx, task.ID, attempt)
	if aerr != nil || att.ReapedAt != nil {
		t.Fatalf("没有证明就不许写 reaped，得到 %+v / %v", att, aerr)
	}
}

// TestReclaimLostExecutionsRejectsUnknownNode：节点行不存在要报 ErrNotFound，不能静默。
func TestReclaimLostExecutionsRejectsUnknownNode(t *testing.T) {
	db := newTestDB(t)
	if _, err := db.ReclaimLostExecutions(context.Background(), "nod_missing", true,
		[]SlotObservation{idleOnly(0, Now())}, Now()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("未知节点必须 ErrNotFound，得到 %v", err)
	}
}

// TestReclaimLostExecutionsIgnoresStaleObservation：采样早于绑定建立的 idle 不得回收。
func TestReclaimLostExecutionsIgnoresStaleObservation(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c := v4CapWith(t, db, &CapabilityVersion{NamespaceID: nsID, Name: "lost-stale", Version: 1})
	node := v4Node(t, db, "lost-stale-node", 1)
	task := v4Task(t, db, nsID, c, "tr_lost_stale", "")
	v4Grant(t, db, task.ID, node.ID, "asg-lost-stale")
	now := Now()
	if _, err := db.Exec(`UPDATE node_instances SET updated_at = ?
		WHERE node_id = ?`, now+10, node.ID); err != nil {
		t.Fatalf("推后绑定时刻: %v", err)
	}
	out, err := db.ReclaimLostExecutions(ctx, node.ID, true, []SlotObservation{idleOnly(0, now)}, now)
	if err != nil {
		t.Fatalf("对账: %v", err)
	}
	if out.Executions != 0 || v4BusySlots(t, db, node.ID) != 1 {
		t.Fatalf("旧快照不得回收它没看见的绑定，得到 %+v", out)
	}
}
