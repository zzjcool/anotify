package ws

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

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
	task, dispatch := e.dispatchOne(t, conn, capability)
	e.send(t, conn, &protocol.TaskAcceptFrame{
		Type: protocol.FrameTaskAccept, TaskID: task.ID, AssignmentID: dispatch.AssignmentID,
		ProposedAttempt: dispatch.ProposedAttempt, Node: "node-1", Slot: intPtr(0),
	})
	if _, ok := e.read(t, conn).(*protocol.LeaseGrantFrame); !ok {
		t.Fatal("应收到 lease.grant")
	}
	if got := e.task(t, task.ID).Phase; got != store.TaskRunning {
		t.Fatalf("grant 之后任务应 running，得到 %q", got)
	}

	// 重启：旧连接断开（中枢判 offline）→ 新进程重连，对 slot 0 只知道「空闲」。
	_ = conn.Close(websocket.StatusNormalClosure, "")
	if left, ok := e.settle.wait(sessionSettleLimit); !ok {
		t.Fatalf("关连接后仍有 %d 条会话没退出", left)
	}
	node, err := e.db.GetNode(context.Background(), e.node.ID)
	if err != nil {
		t.Fatalf("读节点: %v", err)
	}
	if node.Status != store.NodeStatusOffline {
		t.Fatalf("重连前节点必须已被判 offline（这是重启判据的输入），得到 %q", node.Status)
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
