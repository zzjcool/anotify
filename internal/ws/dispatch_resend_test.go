package ws

import (
	"context"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/store"
)

func TestDispatchDoesNotResendFreshProposal(t *testing.T) {
	e := newEnv(t)
	capability := e.capability(t, "dedupe", "", false, nil)
	conn := e.dial(t)
	e.deployApplied(t, capability)
	task := e.pendingTask(t, capability)

	if n, err := e.hub.DispatchOnce(context.Background(), 10); err != nil || n != 1 {
		t.Fatalf("首次 DispatchOnce = %d, %v", n, err)
	}
	first := e.expectDispatch(t, conn, task.ID)
	for round := 2; round <= 5; round++ {
		if n, err := e.hub.DispatchOnce(context.Background(), 10); err != nil || n != 0 {
			t.Fatalf("第 %d 次 sweep = %d, %v（同一未到期候选不得重发，#792 ①）", round, n, err)
		}
	}
	e.expectNoFrame(t, conn, 300*time.Millisecond)
	stored := e.task(t, task.ID)
	if stored.AssignmentID != first.AssignmentID || stored.ProposedAttempt != first.ProposedAttempt ||
		stored.Phase != store.TaskPending || stored.Attempt != 0 {
		t.Fatalf("抑制重发不得改动候选/执行事实：%+v", stored)
	}
}

func TestDispatchResendsAfterReconnect(t *testing.T) {
	e := newEnv(t)
	capability := e.capability(t, "dedupe-reconnect", "", false, nil)
	conn := e.dial(t)
	e.deployApplied(t, capability)
	task := e.pendingTask(t, capability)

	if n, err := e.hub.DispatchOnce(context.Background(), 10); err != nil || n != 1 {
		t.Fatalf("首次 DispatchOnce = %d, %v", n, err)
	}
	first := e.expectDispatch(t, conn, task.ID)

	_ = conn.Close(websocket.StatusNormalClosure, "")
	if left, ok := e.settle.wait(sessionSettleLimit); !ok {
		t.Fatalf("关连接后仍有 %d 条会话没退出", left)
	}
	again := e.reconnect(t, []protocol.HelloInstance{{Slot: intPtr(0)}})

	// 重连后补发要等这个节点重新「可派发」（会话注册与候选读取之间有一拍）：按扫描循环的做法重试，
	// 断言的是「最终补发一次」，不是「第一次调用就成功」。
	last := 0
	if !waitFor(t, 5*time.Second, func() bool {
		n, err := e.hub.DispatchOnce(context.Background(), 10)
		if err != nil {
			t.Fatalf("重连后派发扫描失败：%v", err)
		}
		last = n
		return n == 1
	}) {
		t.Fatalf("重连后 5s 内没有补发（最后一次 DispatchOnce = %d）", last)
	}
	second := e.expectDispatch(t, again, task.ID)
	if second.AssignmentID != first.AssignmentID || second.ProposedAttempt != first.ProposedAttempt ||
		!second.AssignmentExpiresAt.Equal(first.AssignmentExpiresAt) {
		t.Fatalf("补发必须复用同一未到期提案：first=%+v second=%+v", first, second)
	}
}
