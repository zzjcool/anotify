package ws

import (
	"context"
	"testing"

	"github.com/zzjcool/anotify/internal/artifact"
	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/store"
)

func TestSlotSteerWindowExpires(t *testing.T) { // 30s 窗口直测：只靠 reject→换台的间接路径抓不到它。
	h := &Hub{}
	h.markSlotFull("node-1", "ns-1", "triage", 100)
	if !h.slotFullRecently("node-1", "ns-1", "triage", 100+slotSteerWindowSec-1) {
		t.Fatalf("窗口内（距离开记 < %ds，与 assignment_expires_at 同形）建议必须生效", slotSteerWindowSec)
	}
	if h.slotFullRecently("node-1", "ns-1", "triage", 100+slotSteerWindowSec) {
		t.Fatalf("%ds 到点建议必须失效（否则被拒过的机器长期排在后面）", slotSteerWindowSec)
	}
	if n := len(h.steer.until); n != 0 {
		t.Fatalf("过期建议应顺手回收，仍留着 %d 条", n)
	}
	h.markSlotFull("node-1", "ns-1", "triage", 200)
	if h.slotFullRecently("node-2", "ns-1", "triage", 200) ||
		h.slotFullRecently("node-1", "ns-2", "triage", 200) ||
		h.slotFullRecently("node-1", "ns-1", "other", 200) {
		t.Fatalf("建议必须按 node/ns/能力 精确匹配")
	}
}

func TestSlotSteerClearedByGrant(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	task := e.pendingTask(t, e.pinnedCapability(t, "triage-clear", 1))

	e.hub.noteSlotFull(ctx, e.node.ID, task.ID, e.clock())
	if !e.hub.slotFullRecently(e.node.ID, e.ns.ID, "triage-clear", e.clock()) {
		t.Fatalf("noteSlotFull 应记下 (node, ns, 能力) 建议")
	}
	e.hub.clearSlotFullSteer(ctx, e.node.ID, task.ID)
	if e.hub.slotFullRecently(e.node.ID, e.ns.ID, "triage-clear", e.clock()) {
		t.Fatalf("授出一次租约后建议必须清除")
	}
	e.hub.clearSlotFullSteer(ctx, e.node.ID, task.ID) // 没有建议时走内存快筛，不读库也不报错
	if n := len(e.hub.steer.until); n != 0 {
		t.Fatalf("清除后表里不该有残留，仍有 %d 条", n)
	}
}

// TestLockBusyGrantDoesNotSteerSlotFull pins 锁冲突与槽满同源、不同因（#808 review r2-2）：
// 被锁挡住时槽其实是空的，把它记成「槽满转向」会让选点把一台有空槽的机器排到后面。
func TestLockBusyGrantDoesNotSteerSlotFull(t *testing.T) {
	e := newEnv(t)
	perNode := 2
	locked := e.capability(t, "impl-lock-ws", "", false, nil, func(s *artifact.Spec) {
		s.Concurrency.MaxPerNode = &perNode
		s.Concurrency.Locks = []artifact.Lock{{Name: "repo:/srv/a", Mode: artifact.LockExclusive}}
	})
	conn := e.dialWithSlots(t, e.node.Name, e.token, 0, 1)
	twoSlotNode(t, e, conn)
	e.deployApplied(t, locked)
	occupySlot(t, e, locked) // slot 0 在跑并持有写锁

	blocked := e.pendingTask(t, locked)
	if n, err := e.hub.DispatchOnce(context.Background(), 10); err != nil || n != 1 {
		t.Fatalf("DispatchOnce = %d, %v", n, err)
	}
	dispatch := e.expectDispatch(t, conn, blocked.ID)
	e.send(t, conn, &protocol.TaskAcceptFrame{
		Type: protocol.FrameTaskAccept, TaskID: blocked.ID, AssignmentID: dispatch.AssignmentID,
		ProposedAttempt: dispatch.ProposedAttempt, Node: e.node.Name, Slot: intPtr(1),
	})
	e.handled(t, conn)

	got := e.task(t, blocked.ID)
	if got.Phase != store.TaskPending || got.WaitingReason != store.WaitingForSlot {
		t.Fatalf("被锁挡住必须回 pending + waiting_for_slot：%+v", got)
	}
	if e.hub.slotFullRecently(e.node.ID, e.ns.ID, "impl-lock-ws", e.clock()) {
		t.Fatal("锁被占不是槽满：不许把一次空槽上的锁冲突记成槽满转向")
	}
}
