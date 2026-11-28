package store

import (
	"context"
	"testing"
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

	out, err := db.ReclaimLostExecutions(ctx, node.ID, true, []SlotObservation{idleOnly(slot, Now())}, Now())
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
	if back.NextAttemptAt == nil || *back.NextAttemptAt <= Now() {
		t.Fatalf("重排必须带退避（旧进程组收 TERM 的宽限），得到 nextAttemptAt=%v", back.NextAttemptAt)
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
