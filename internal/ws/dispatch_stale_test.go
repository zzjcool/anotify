package ws

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/coder/websocket"

	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/store"
)

func twoSlotNode(t *testing.T, e *env, conn *websocket.Conn) {
	t.Helper()
	e.send(t, conn, &protocol.HelloFrame{
		Type: protocol.FrameHello, Name: e.node.Name, Token: e.token,
		Namespaces:  []string{"default"},
		LocalLimits: protocol.Limits{Total: 2},
		Instances:   []protocol.HelloInstance{{Slot: intPtr(0)}, {Slot: intPtr(1)}},
	})
	if _, ok := e.read(t, conn).(*protocol.WelcomeFrame); !ok {
		t.Fatal("hello 后应收到 welcome")
	}
}

func occupySlot(t *testing.T, e *env, capability *store.CapabilityVersion) *store.Task {
	t.Helper()
	taken := e.pendingTask(t, capability)
	e.grantOn(t, e.node, e.token, taken, "asg_739_taken")
	return taken
}

func TestStaleRejectLoopIsBoundedByDispatchLimit(t *testing.T) {
	e := newEnv(t)
	capability := e.pinnedCapability(t, "impl-739", 1)
	conn := e.dialWithSlots(t, e.node.Name, e.token, 0, 1)
	twoSlotNode(t, e, conn)
	e.deployApplied(t, capability)
	occupySlot(t, e, capability)

	task := e.pendingTask(t, capability)
	for round := 1; round <= store.StaleRejectLimit; round++ {
		if round > 1 {
			e.advanceClock(store.SlotUnavailableBackoff(0) + 1)
		}
		if n, err := e.hub.DispatchOnce(context.Background(), 10); err != nil || n != 1 {
			t.Fatalf("第 %d 轮 DispatchOnce = %d, %v", round, n, err)
		}
		dispatch := e.expectDispatch(t, conn, task.ID)
		// 节点接住 → grant 被 pinned 预算拒：候选被清、回 waiting_for_slot（现场）。
		e.send(t, conn, &protocol.TaskAcceptFrame{
			Type: protocol.FrameTaskAccept, TaskID: task.ID, AssignmentID: dispatch.AssignmentID,
			ProposedAttempt: dispatch.ProposedAttempt, Node: e.node.Name, Slot: intPtr(1),
		})
		e.handled(t, conn)
		mid := e.task(t, task.ID)
		if mid.Phase != store.TaskPending || mid.AssignmentID != "" || mid.WaitingReason != store.WaitingForSlot {
			t.Fatalf("第 %d 轮 grant 被拒后应清候选并回 waiting_for_slot：%+v", round, mid)
		}
		// 节点随后补的 slot_unavailable 已对不上任何候选——日志里 ""@#0 那条。
		e.send(t, conn, &protocol.TaskRejectFrame{
			Type: protocol.FrameTaskReject, TaskID: task.ID,
			AssignmentID: dispatch.AssignmentID, ProposedAttempt: dispatch.ProposedAttempt,
			Node: e.node.Name, Reason: store.TaskRejectSlotUnavailable,
		})
		e.handled(t, conn)
		got := e.task(t, task.ID)
		if got.DispatchStaleRejects != round {
			t.Fatalf("第 %d 轮连续计数 = %d，应逐轮 +1", round, got.DispatchStaleRejects)
		}
		if round < store.StaleRejectLimit && got.Phase != store.TaskPending {
			t.Fatalf("第 %d 轮不该判死：%+v", round, got)
		}
	}

	done := e.task(t, task.ID)
	if done.Phase != store.TaskFailed || done.Error != protocol.ReasonDispatchUnreachable {
		t.Fatalf("到上限必须落 failed + dispatch_unreachable：%+v", done)
	}
	if done.Attempt != 0 || done.FinishedAt == nil {
		t.Fatalf("从没执行过的任务 attempt 必须仍为 0：%+v", done)
	}
}

func TestValidSlotRejectsKeepTaskQueued(t *testing.T) {
	e := newEnv(t)
	capability := e.pinnedCapability(t, "impl-739-queue", 1)
	conn := e.dialWithSlots(t, e.node.Name, e.token, 0, 1)
	twoSlotNode(t, e, conn)
	e.deployApplied(t, capability)
	occupySlot(t, e, capability)

	task := e.pendingTask(t, capability)
	for round := 1; round <= store.StaleRejectLimit+2; round++ {
		if round > 1 {
			e.advanceClock(store.SlotUnavailableBackoff(0) + 1)
		}
		if n, err := e.hub.DispatchOnce(context.Background(), 10); err != nil || n != 1 {
			t.Fatalf("第 %d 轮 DispatchOnce = %d, %v", round, n, err)
		}
		dispatch := e.expectDispatch(t, conn, task.ID)
		e.send(t, conn, &protocol.TaskRejectFrame{
			Type: protocol.FrameTaskReject, TaskID: task.ID,
			AssignmentID: dispatch.AssignmentID, ProposedAttempt: dispatch.ProposedAttempt,
			Node: e.node.Name, Reason: store.TaskRejectSlotUnavailable,
		})
		e.handled(t, conn)
		got := e.task(t, task.ID)
		if got.Phase != store.TaskPending || got.WaitingReason != store.WaitingForSlot {
			t.Fatalf("第 %d 轮：正常排队必须停在 waiting_for_slot：%+v", round, got)
		}
		if got.DispatchStaleRejects != 0 {
			t.Fatalf("第 %d 轮：对得上候选的拒绝不能计入 #739 的连续数：%+v", round, got)
		}
	}
}

func TestStaleRejectFromUnrelatedNodeIsNotCounted(t *testing.T) {
	e := newEnv(t)
	capability := e.pinnedCapability(t, "impl-739-foreign", 1)
	_, otherToken := e.addNode(t, "node-2")
	conn := e.dialWithSlots(t, e.node.Name, e.token, 0)
	otherConn := e.dialWithSlots(t, "node-2", otherToken, 0)
	e.deployApplied(t, capability) // 只部署在 node-1：派发候选只有它。

	task := e.pendingTask(t, capability)
	if n, err := e.hub.DispatchOnce(context.Background(), 10); err != nil || n != 1 {
		t.Fatalf("DispatchOnce = %d, %v", n, err)
	}
	dispatch := e.expectDispatch(t, conn, task.ID)
	e.send(t, otherConn, &protocol.TaskRejectFrame{
		Type: protocol.FrameTaskReject, TaskID: task.ID,
		AssignmentID: "asg_forged", ProposedAttempt: 1,
		Node: "node-2", Reason: store.TaskRejectSlotUnavailable,
	})
	e.handled(t, otherConn)
	got := e.task(t, task.ID)
	if got.DispatchStaleRejects != 0 || got.Phase != store.TaskPending || got.AssignmentID != dispatch.AssignmentID {
		t.Fatalf("伪造/外来拒绝不得记账、更不得动当前候选：%+v", got)
	}
	e.send(t, conn, &protocol.TaskRejectFrame{
		Type: protocol.FrameTaskReject, TaskID: task.ID,
		AssignmentID: dispatch.AssignmentID, ProposedAttempt: dispatch.ProposedAttempt,
		Node: e.node.Name, Reason: store.TaskRejectSlotUnavailable,
	})
	e.handled(t, conn)
	accepted := e.task(t, task.ID)
	if accepted.WaitingReason != store.WaitingForSlot || accepted.AssignmentID != "" || accepted.DispatchStaleRejects != 0 {
		t.Fatalf("对得上候选的拒绝必须被接受（不计 #739 的账）：%+v", accepted)
	}
}

// #750 ②：迟到的拒绝在下一次派发之后才到，按 task 存单条会让它永远归因失败。
func TestStaleRejectStillCountedAfterNextDispatchOverwroteMark(t *testing.T) {
	e := newEnv(t)
	capability := e.pinnedCapability(t, "impl-750", 1)
	conn := e.dialWithSlots(t, e.node.Name, e.token, 0, 1)
	twoSlotNode(t, e, conn)
	e.deployApplied(t, capability)
	occupySlot(t, e, capability)

	task := e.pendingTask(t, capability)
	if n, err := e.hub.DispatchOnce(context.Background(), 10); err != nil || n != 1 {
		t.Fatalf("第 1 次 DispatchOnce = %d, %v", n, err)
	}
	first := e.expectDispatch(t, conn, task.ID)
	e.send(t, conn, &protocol.TaskAcceptFrame{
		Type: protocol.FrameTaskAccept, TaskID: task.ID, AssignmentID: first.AssignmentID,
		ProposedAttempt: first.ProposedAttempt, Node: e.node.Name, Slot: intPtr(1),
	})
	e.handled(t, conn)

	// 第二次派发：归因标记被新 assignment 覆盖（这就是现场的顺序）。
	e.advanceClock(store.SlotUnavailableBackoff(0) + 1)
	if n, err := e.hub.DispatchOnce(context.Background(), 10); err != nil || n != 1 {
		t.Fatalf("第 2 次 DispatchOnce = %d, %v", n, err)
	}
	second := e.expectDispatch(t, conn, task.ID)
	if second.AssignmentID == first.AssignmentID {
		t.Fatal("第二次派发必须是新的 assignment")
	}

	// 现在才补第一条候选的拒绝：必须仍能归因并计数。
	e.send(t, conn, &protocol.TaskRejectFrame{
		Type: protocol.FrameTaskReject, TaskID: task.ID,
		AssignmentID: first.AssignmentID, ProposedAttempt: first.ProposedAttempt,
		Node: e.node.Name, Reason: store.TaskRejectSlotUnavailable,
	})
	e.handled(t, conn)
	if got := e.task(t, task.ID); got.DispatchStaleRejects != 1 {
		t.Fatalf("迟到一条候选的拒绝后计数 = %d, want 1（按 task 存单条会让它永远归因失败）",
			got.DispatchStaleRejects)
	}
}

// #750 ③：中枢只知道自己拒收了一条拒绝，看不到节点为什么拒 —— 现场排查就卡在这里。
// warn 日志必须带 reason 与 proposed_attempt，否则「为什么拒」只能靠猜。
func TestRejectRefusedLogCarriesNodeReason(t *testing.T) {
	e := newEnv(t)
	capability := e.pinnedCapability(t, "impl-750c", 1)
	conn := e.dialWithSlots(t, e.node.Name, e.token, 0, 1)
	twoSlotNode(t, e, conn)
	e.deployApplied(t, capability)
	occupySlot(t, e, capability)

	task := e.pendingTask(t, capability)
	if n, err := e.hub.DispatchOnce(context.Background(), 10); err != nil || n != 1 {
		t.Fatalf("DispatchOnce = %d, %v", n, err)
	}
	dispatch := e.expectDispatch(t, conn, task.ID)
	e.send(t, conn, &protocol.TaskAcceptFrame{
		Type: protocol.FrameTaskAccept, TaskID: task.ID, AssignmentID: dispatch.AssignmentID,
		ProposedAttempt: dispatch.ProposedAttempt, Node: e.node.Name, Slot: intPtr(1),
	})
	e.handled(t, conn)

	e.send(t, conn, &protocol.TaskRejectFrame{
		Type: protocol.FrameTaskReject, TaskID: task.ID,
		AssignmentID: dispatch.AssignmentID, ProposedAttempt: dispatch.ProposedAttempt,
		Node: e.node.Name, Reason: store.TaskRejectSlotUnavailable,
	})
	e.handled(t, conn)

	logs := e.logs.String()
	if !strings.Contains(logs, "reason="+store.TaskRejectSlotUnavailable) {
		t.Fatalf("拒绝被拒的日志必须带节点给的 reason，实际日志：\n%s", logs)
	}
	if !strings.Contains(logs, "proposed_attempt="+strconv.Itoa(dispatch.ProposedAttempt)) {
		t.Fatalf("日志必须带 proposed_attempt（否则无法区分是哪一次派发），实际：\n%s", logs)
	}
}
