package ws

import (
	"context"
	"testing"

	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/store"
)

func TestStaleResultReapsItsOwnSupersededAttempt(t *testing.T) {
	e := newEnv(t)
	capability := e.pinnedCapability(t, "triage-stale-result", 1)
	conn := e.dialWithSlots(t, e.node.Name, e.token, 0)
	e.deployAppliedTo(t, capability, e.node.ID)
	ctx := context.Background()

	task := e.pendingTask(t, capability)
	leaseID, _ := e.directGrant(t, task)
	if _, err := e.db.Exec(`UPDATE tasks SET lease_until = ? WHERE id = ?`, e.clock()-1, task.ID); err != nil {
		t.Fatalf("让租约过期: %v", err)
	}
	if _, _, err := e.db.RecoverLostLeases(ctx, e.clock()); err != nil {
		t.Fatalf("recover 租约: %v", err)
	}
	if got := e.task(t, task.ID); got.Phase != store.TaskPending {
		t.Fatalf("重排后任务必是 pending：%+v", got)
	}

	e.send(t, conn, &protocol.TaskResultFrame{
		Type: protocol.FrameTaskResult, TaskID: task.ID, Attempt: 1, Node: e.node.Name,
		LeaseID: leaseID, Phase: protocol.TaskPhaseSucceeded,
		Result: protocol.TaskResult{Summary: "旧一代跑完了", Artifacts: []protocol.TaskArtifact{}},
	})
	nack := nackOf(t, e, conn)
	if nack.TaskID != task.ID || nack.Attempt != 1 || nack.Accepted || nack.Reason != protocol.LeaseRejectInvalid {
		t.Fatalf("被顶替的结果必须回否定回执（节点据此停止重发，#791），得到 %+v", nack)
	}
	e.handled(t, conn)

	stale, err := e.db.GetTaskAttempt(ctx, task.ID, 1)
	if err != nil {
		t.Fatalf("读旧 attempt: %v", err)
	}
	if stale.ReapedAt == nil || stale.ReclaimReason != store.ReclaimReasonSupersededResult {
		t.Fatalf("旧一代自己报回结果就是它已结束的事实（#798）：%+v", stale)
	}
	insts, err := e.db.ListInstances(ctx, e.node.ID)
	if err != nil {
		t.Fatalf("list instances: %v", err)
	}
	if len(insts) == 0 || insts[0].BusyTask != nil {
		t.Fatalf("回收后那一格必须真空出来：%+v", insts)
	}
}
