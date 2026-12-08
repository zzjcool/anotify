package ws

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/zzjcool/anotify/internal/artifact"
	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/store"
)

// TestHelloReclaimsExecutionLostByNodeRestart 钉死 #675 的现场：节点重启后内存里的
// reservation 全丢，重启前的 grant 永远不会被执行，新进程在 hello 里只能把那些槽报成
// 「明确空闲、不带任何引用」。中枢必须当场重排（秒级），而不是等 180s 租约 TTL 判
// abandoned；同时槽账要收敛（#660），否则这台节点在 TTL 之前一直是 0 空闲槽。
func TestHelloReclaimsExecutionLostByNodeRestart(t *testing.T) {
	e := newEnv(t)
	capability := e.capability(t, "implement", "", false, nil)
	conn := e.dial(t)
	task, _, _ := e.grantOnSlot0(t, conn, capability)

	// 重启：旧连接断开（中枢判 offline）→ 新进程重连，对 slot 0 只知道「空闲」。
	_ = conn.Close(websocket.StatusNormalClosure, "")
	if left, ok := e.settle.wait(sessionSettleLimit); !ok {
		t.Fatalf("关连接后仍有 %d 条会话没退出", left)
	}
	e.reconnect(t, []protocol.HelloInstance{{Slot: intPtr(0), Busy: boolPtr(false)}})

	got := e.task(t, task.ID)
	if got.Phase != store.TaskPending {
		t.Fatalf("重启后的 hello 必须当场重排（#675），得到 phase=%q", got.Phase)
	}
	if got.WaitingReason != store.WaitingRetryBackoff || got.LeaseID != "" {
		t.Fatalf("重排必须带退避并吊销旧租约，得到 waiting=%q lease=%q",
			got.WaitingReason, got.LeaseID)
	}
	for _, inst := range e.instances(t) {
		if inst.Slot == 0 && inst.BusyTask != nil {
			t.Fatalf("槽账必须收敛（#660）：slot 0 仍绑着 %q", *inst.BusyTask)
		}
	}
	att, err := e.db.GetTaskAttempt(context.Background(), task.ID, 1)
	if err != nil {
		t.Fatalf("读 attempt: %v", err)
	}
	if att.ReapedAt == nil {
		t.Fatalf("必须补 reaped 事实（#660 的两本账）：%+v", att)
	}
}

// TestHelloSupersedingOnlineSessionStillReconciles：hello 早于旧会话 detach 也要对账。
func TestHelloSupersedingOnlineSessionStillReconciles(t *testing.T) {
	e := newEnv(t)
	capability := e.capability(t, "implement", "", false, nil)
	conn := e.dial(t)
	task, _, _ := e.grantOnSlot0(t, conn, capability)
	if node, err := e.db.GetNode(context.Background(), e.node.ID); err != nil || node.Status != store.NodeStatusOnline {
		t.Fatalf("前提：旧会话在线（hello 之前的状态位是 online），得到 %+v / %v", node, err)
	}

	// 不关旧连接：新连接直接顶上（supersede 窗口）。hello 仍把 slot 0 报成空闲。
	e.reconnect(t, []protocol.HelloInstance{{Slot: intPtr(0), Busy: boolPtr(false)}})
	_ = conn.CloseNow() // 旧会话已被顶掉：立刻断开，别让 close 握手拖满 5s 屏障
	if got := e.task(t, task.ID); got.Phase != store.TaskPending {
		t.Fatalf("新会话的 hello 必须对账（review r1 第 3 条的窗口），得到 phase=%q", got.Phase)
	}
}

// TestRehelloDoesNotReclaimLiveExecution：同一连接的 rehello 不证明旧进程已死。
func TestRehelloDoesNotReclaimLiveExecution(t *testing.T) {
	e := newEnv(t)
	capability := e.capability(t, "implement", "", false, nil)
	conn := e.dial(t)
	task, _, leaseID := e.grantOnSlot0(t, conn, capability)

	e.send(t, conn, &protocol.HelloFrame{
		Type: protocol.FrameHello, Name: e.node.Name, Token: e.token,
		Namespaces: []string{"default"},
		Instances:  []protocol.HelloInstance{{Slot: intPtr(0), Busy: boolPtr(false)}},
	})
	if _, ok := e.read(t, conn).(*protocol.WelcomeFrame); !ok {
		t.Fatal("rehello 应回 welcome")
	}
	got := e.task(t, task.ID)
	if got.Phase != store.TaskRunning || got.LeaseID != leaseID {
		t.Fatalf("rehello 不得回收执行，得到 phase=%q lease=%q（want running/%q）",
			got.Phase, got.LeaseID, leaseID)
	}
	if busy := e.instances(t); len(busy) != 1 || busy[0].BusyTask == nil {
		t.Fatalf("rehello 之后槽账不得变化：%+v", busy)
	}
}

// TestConfigAppliedDoesNotReclaimLiveExecution：config.applied 的实例快照不对账。
func TestConfigAppliedDoesNotReclaimLiveExecution(t *testing.T) {
	e := newEnv(t)
	capability := e.capability(t, "implement", "", false, nil)
	conn := e.dial(t)
	task, _, leaseID := e.grantOnSlot0(t, conn, capability)

	e.send(t, conn, &protocol.ConfigAppliedFrame{
		Type: protocol.FrameConfigApplied, Revision: "1", Hash: "h",
		Instances: []protocol.HelloInstance{{Slot: intPtr(0), Busy: boolPtr(false)}},
	})
	e.handled(t, conn) // 有序屏障：config.applied 的 handler 已返回
	got := e.task(t, task.ID)
	if got.Phase != store.TaskRunning || got.LeaseID != leaseID {
		t.Fatalf("config.applied 不得回收执行，得到 phase=%q lease=%q", got.Phase, got.LeaseID)
	}
}

// TestHelloAbandonedLostExecutionRunsFailureBackstop：abandoned 要补失败兜底。
func TestHelloAbandonedLostExecutionRunsFailureBackstop(t *testing.T) {
	e := newEnv(t)
	one := 1
	capability := e.capability(t, "once", "", false, nil,
		func(spec *artifact.Spec) { spec.Lifecycle.MaxAttempts = &one })
	conn := e.dial(t)
	task, _, _ := e.grantOnSlot0(t, conn, capability)

	_ = conn.Close(websocket.StatusNormalClosure, "")
	if left, ok := e.settle.wait(sessionSettleLimit); !ok {
		t.Fatalf("关连接后仍有 %d 条会话没退出", left)
	}
	e.reconnect(t, []protocol.HelloInstance{{Slot: intPtr(0), Busy: boolPtr(false)}})

	if got := e.task(t, task.ID); got.Phase != store.TaskAbandoned {
		t.Fatalf("预算用尽的丢失执行必须终局，得到 phase=%q", got.Phase)
	}
	if !waitFor(t, 2*time.Second, func() bool {
		var n int
		row := e.db.QueryRow(`SELECT COUNT(*) FROM events
			WHERE namespace_id = ? AND trace_id = ? AND type = ?
			  AND json_extract(payload, '$.taskId') = ?`,
			e.ns.ID, task.TraceID, protocol.ReasonTaskFailed, task.ID)
		return row.Scan(&n) == nil && n == 1
	}) {
		t.Fatalf("abandoned 必须补失败兜底（review r1 第 5 条第 4 点）")
	}
}

// TestHelloCancelledLostExecutionRunsFailureBackstop：取消意图已落库、节点重连把槽报成
// 明确空闲（那次执行没了）时，中枢必须当场落 cancelled 并补终态事实 —— hub.applyInstances
// 的 lost.Cancelled → dispatchTerminalOutcome 通路（#801 review r2）。
func TestHelloCancelledLostExecutionRunsFailureBackstop(t *testing.T) {
	e := newEnv(t)
	capability := e.capability(t, "implement", "", false, nil)
	conn := e.dial(t)
	task, _, _ := e.grantOnSlot0(t, conn, capability)

	if err := e.db.RequestCancel(context.Background(), task.ID, "", e.clock()); err != nil {
		t.Fatalf("请求取消: %v", err)
	}
	_ = conn.Close(websocket.StatusNormalClosure, "")
	if left, ok := e.settle.wait(sessionSettleLimit); !ok {
		t.Fatalf("关连接后仍有 %d 条会话没退出", left)
	}
	e.reconnect(t, []protocol.HelloInstance{{Slot: intPtr(0), Busy: boolPtr(false)}})

	if got := e.task(t, task.ID); got.Phase != store.TaskCancelled {
		t.Fatalf("取消意图 + 丢失执行必须终局为 cancelled，得到 phase=%q", got.Phase)
	}
	if !waitFor(t, 2*time.Second, func() bool {
		var n int
		row := e.db.QueryRow(`SELECT COUNT(*) FROM events
			WHERE namespace_id = ? AND trace_id = ? AND type = ?
			  AND json_extract(payload, '$.taskId') = ?`,
			e.ns.ID, task.TraceID, protocol.ReasonTaskFailed, task.ID)
		return row.Scan(&n) == nil && n == 1
	}) {
		t.Fatalf("cancelled 的丢失执行必须补一条终态事实（lost.Cancelled → 兜底）")
	}
}

// grantOnSlot0 走一轮真实派发 → accept → grant。
func (e *env) grantOnSlot0(t *testing.T, conn *websocket.Conn, capability *store.CapabilityVersion) (*store.Task, int, string) {
	t.Helper()
	task, dispatch := e.dispatchOne(t, conn, capability)
	e.send(t, conn, &protocol.TaskAcceptFrame{
		Type: protocol.FrameTaskAccept, TaskID: task.ID, AssignmentID: dispatch.AssignmentID,
		ProposedAttempt: dispatch.ProposedAttempt, Node: e.node.Name, Slot: intPtr(0),
	})
	grant, ok := e.read(t, conn).(*protocol.LeaseGrantFrame)
	if !ok {
		t.Fatal("应收到 lease.grant")
	}
	if got := e.task(t, task.ID).Phase; got != store.TaskRunning {
		t.Fatalf("grant 之后任务应 running，得到 %q", got)
	}
	return task, grant.Attempt, grant.LeaseID
}

// reconnect 用同一节点身份建一条新会话，hello 里直接带槽位事实。
func (e *env) reconnect(t *testing.T, instances []protocol.HelloInstance) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	url := "ws" + strings.TrimPrefix(e.server.URL, "http") + "/v1/node/stream"
	conn, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		t.Fatalf("重连节点: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "") })
	e.send(t, conn, &protocol.HelloFrame{
		Type: protocol.FrameHello, Name: e.node.Name, Token: e.token,
		Namespaces: []string{"default"}, Instances: instances,
	})
	if _, ok := e.read(t, conn).(*protocol.WelcomeFrame); !ok {
		t.Fatal("重连后的 hello 应收到 welcome")
	}
	return conn
}
