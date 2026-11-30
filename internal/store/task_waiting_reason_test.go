package store

import (
	"context"
	"testing"

	"github.com/zzjcool/anotify/internal/protocol"
)

// 本文件是 #722 的数据层用例：只在变化时写、只改 pending 且未取消的行、原因在封闭集合里。

func seedWaitingTask(t *testing.T) (*DB, *Task) {
	t.Helper()
	ctx := context.Background()
	db := newTestDB(t)
	nsID, _ := newTestNS(t, db)
	capRow := mkCap(nsID, "waiting-cap", 1, nil)
	if err := db.CreateCapability(ctx, withSpec(capRow)); err != nil {
		t.Fatalf("create capability: %v", err)
	}
	stored, err := db.GetCapability(ctx, nsID, "waiting-cap", 1)
	if err != nil {
		t.Fatalf("read capability: %v", err)
	}
	task := mkTask(nsID, "trace_waiting", stored)
	if err := db.CreateTasks(ctx, []*Task{task}); err != nil {
		t.Fatalf("create task: %v", err)
	}
	return db, task
}

func TestSetTaskWaitingReasonOnlyWritesOnChange(t *testing.T) {
	ctx := context.Background()
	db, task := seedWaitingTask(t)

	changed, err := db.SetTaskWaitingReason(ctx, task.ID, WaitingNotDeployed)
	if err != nil || !changed {
		t.Fatalf("首次写等待原因 = %v, %v（应真的落盘）", changed, err)
	}
	got, err := db.GetTask(ctx, task.NamespaceID, task.ID)
	if err != nil {
		t.Fatalf("read task: %v", err)
	}
	if got.WaitingReason != string(protocol.WaitingNotDeployed) {
		t.Fatalf("waiting_reason = %q，存进去什么就要读出来什么", got.WaitingReason)
	}

	changed, err = db.SetTaskWaitingReason(ctx, task.ID, WaitingNotDeployed)
	if err != nil || changed {
		t.Fatalf("重复写同一原因 = %v, %v（应判为未变化）", changed, err)
	}

	changed, err = db.SetTaskWaitingReason(ctx, task.ID, WaitingNoEligibleNode)
	if err != nil || !changed {
		t.Fatalf("换原因 = %v, %v（应真的落盘）", changed, err)
	}

	changed, err = db.SetTaskWaitingReason(ctx, task.ID, "")
	if err != nil || !changed {
		t.Fatalf("清空等待原因 = %v, %v", changed, err)
	}
	if got, err := db.GetTask(ctx, task.NamespaceID, task.ID); err != nil || got.WaitingReason != "" {
		t.Fatalf("清空后 waiting_reason = %q, %v", got.WaitingReason, err)
	}
}

func TestSetTaskWaitingReasonRejectsUnknownWord(t *testing.T) {
	db, task := seedWaitingTask(t)
	changed, err := db.SetTaskWaitingReason(context.Background(), task.ID, "just_kidding")
	if err == nil || changed {
		t.Fatalf("自造原因必须被拒：changed=%v err=%v", changed, err)
	}
}

// TestSetTaskWaitingReasonGuardsPendingOnly 终态与取消在飞的任务不得被改回 pending 的说法。
func TestSetTaskWaitingReasonGuardsPendingOnly(t *testing.T) {
	ctx := context.Background()
	db, task := seedWaitingTask(t)

	cancelled := mkTask(task.NamespaceID, "trace_waiting_cancelled", &CapabilityVersion{
		ID: task.CapabilityID, Name: task.Capability, Version: task.Version, Digest: task.Digest,
	})
	cancelled.CapabilityID, cancelled.Capability = task.CapabilityID, task.Capability
	cancelled.Version, cancelled.Digest = task.Version, task.Digest
	if err := db.CreateTasks(ctx, []*Task{cancelled}); err != nil {
		t.Fatalf("create second task: %v", err)
	}
	pushToPhase(t, db, cancelled.ID, TaskFailed)
	if changed, err := db.SetTaskWaitingReason(ctx, cancelled.ID, WaitingNotDeployed); err != nil || changed {
		t.Fatalf("终态任务被写了等待原因：changed=%v err=%v", changed, err)
	}

	mustExec(t, db, `UPDATE tasks SET cancel_requested_at=? WHERE id=?`, Now(), task.ID)
	if changed, err := db.SetTaskWaitingReason(ctx, task.ID, WaitingNotDeployed); err != nil || changed {
		t.Fatalf("取消在飞的任务被写了等待原因：changed=%v err=%v", changed, err)
	}
}
