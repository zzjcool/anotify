package store

import (
	"context"
	"errors"
	"testing"

	"github.com/zzjcool/anotify/internal/protocol"
)

func pinnedEnv(t *testing.T) (*DB, string, *Node, *CapabilityVersion) {
	t.Helper()
	db := newTestDB(t)
	nsID, _ := newTestNS(t, db)
	c := capPerNode(t, db, nsID, "impl-739", 1)
	node := v4Node(t, db, "host-ws", 2)
	return db, nsID, node, c
}

func TestStaleAssignmentRejectBoundedToTerminalFailure(t *testing.T) {
	db, nsID, node, c := pinnedEnv(t)
	ctx := context.Background()
	auth := v4Auth(t, db, node.ID)
	now := Now()

	poison := v4Task(t, db, nsID, c, "tr_739_poison", "")
	v4Grant(t, db, poison.ID, node.ID, "asg_739_poison")

	task := v4Task(t, db, nsID, c, "tr_739_stuck", "")
	prop, err := db.ProposeTaskAssignment(ctx, AssignmentProposalInputs{
		TaskID: task.ID, NodeID: node.ID, ProposedAttempt: 1, Now: now,
	})
	if err != nil {
		t.Fatalf("提议候选: %v", err)
	}
	slot := 1
	if _, _, _, _, _, gerr := db.GrantLeaseAuthorized(ctx, auth, task.ID, prop.AssignmentID, 1, slot, now+1); !errors.Is(gerr, ErrSlotUnavailable) {
		t.Fatalf("同能力已满时 grant 必须被预算拒，得到 %v", gerr)
	}
	stuck := v4MustPhase(t, db, nsID, task.ID, TaskPending)
	if stuck.AssignmentID != "" || stuck.ProposedAttempt != 0 || stuck.WaitingReason != WaitingForSlot {
		t.Fatalf("预算拒绝应清候选并回 waiting_for_slot：%+v", stuck)
	}

	// 日志里 `当前候选 ""@#0` 的现场：拒绝到达时已对不上任何候选。
	for i := 1; i <= StaleRejectLimit; i++ {
		at := now + int64(i)*10
		rerr := db.RejectAssignmentAuthorized(ctx, auth, AssignmentRejectionInputs{
			TaskID: task.ID, NodeID: node.ID, AssignmentID: prop.AssignmentID,
			ProposedAttempt: 1, Reason: TaskRejectSlotUnavailable, Now: at,
		})
		if !errors.Is(rerr, ErrNoAssignment) {
			t.Fatalf("第 %d 条过期拒绝必须被丢（0 写），得到 %v", i, rerr)
		}
		streak, failed, rerr := db.RecordStaleAssignmentReject(ctx, task.ID, at+1)
		if rerr != nil {
			t.Fatalf("第 %d 次记账: %v", i, rerr)
		}
		if streak != i {
			t.Fatalf("第 %d 次的连续计数 = %d", i, streak)
		}
		if failed != (i == StaleRejectLimit) {
			t.Fatalf("第 %d 次 failed = %v（上限 %d）", i, failed, StaleRejectLimit)
		}
		if i < StaleRejectLimit {
			queued := v4MustPhase(t, db, nsID, task.ID, TaskPending)
			if queued.WaitingReason != WaitingForSlot || queued.DispatchStaleRejects != i {
				t.Fatalf("第 %d 次后应仍在排队：%+v", i, queued)
			}
		}
	}

	done, err := db.GetTask(ctx, nsID, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Phase != TaskFailed || done.Error != protocol.ReasonDispatchUnreachable {
		t.Fatalf("到上限应落 failed + dispatch_unreachable：%+v", done)
	}
	if !protocol.IsTaskFailureReason(done.Error) {
		t.Fatalf("%q 不在封闭失败码集合里", done.Error)
	}
	if done.Attempt != 0 || done.AssignmentID != "" || done.WaitingReason != "" || done.FinishedAt == nil {
		t.Fatalf("判死不改执行事实（attempt 仍 0）且必须清掉等待态：%+v", done)
	}
	dispatchable, err := db.ListDispatchableTasks(ctx, now+int64(StaleRejectLimit)*10+1000, 100)
	if err != nil {
		t.Fatalf("列派发候选: %v", err)
	}
	for _, cand := range dispatchable {
		if cand.ID == task.ID {
			t.Fatalf("判死的任务不得再进入派发候选：%s", cand.ID)
		}
	}
	if _, failed, rerr := db.RecordStaleAssignmentReject(ctx, task.ID, now+1000); rerr != nil || failed {
		t.Fatalf("终态后的记账必须是 no-op：failed=%v err=%v", failed, rerr)
	}
}

func TestValidSlotRejectResetsStreakAndStaysQueued(t *testing.T) {
	db, nsID, node, c := pinnedEnv(t)
	ctx := context.Background()
	auth := v4Auth(t, db, node.ID)
	now := Now()
	poison := v4Task(t, db, nsID, c, "tr_739_taken", "")
	v4Grant(t, db, poison.ID, node.ID, "asg_739_taken")
	task := v4Task(t, db, nsID, c, "tr_739_queueing", "")

	for round := 1; round <= StaleRejectLimit+2; round++ {
		at := now + int64(round)*20
		prop, err := db.ProposeTaskAssignment(ctx, AssignmentProposalInputs{
			TaskID: task.ID, NodeID: node.ID, ProposedAttempt: 1, Now: at,
		})
		if err != nil {
			t.Fatalf("第 %d 轮提议候选: %v", round, err)
		}
		if _, _, _, _, _, gerr := db.GrantLeaseAuthorized(ctx, auth, task.ID, prop.AssignmentID, 1, 1, at+1); !errors.Is(gerr, ErrSlotUnavailable) {
			t.Fatalf("第 %d 轮 grant 应被预算拒，得到 %v", round, gerr)
		}
		if _, _, rerr := db.RecordStaleAssignmentReject(ctx, task.ID, at+2); rerr != nil {
			t.Fatalf("第 %d 轮记账: %v", round, rerr)
		}
		prop, err = db.ProposeTaskAssignment(ctx, AssignmentProposalInputs{
			TaskID: task.ID, NodeID: node.ID, ProposedAttempt: 1, Now: at + 3,
		})
		if err != nil {
			t.Fatalf("第 %d 轮重新提议: %v", round, err)
		}
		if rerr := db.RejectAssignmentAuthorized(ctx, auth, AssignmentRejectionInputs{
			TaskID: task.ID, NodeID: node.ID, AssignmentID: prop.AssignmentID,
			ProposedAttempt: prop.ProposedAttempt, Reason: TaskRejectSlotUnavailable, Now: at + 4,
		}); rerr != nil {
			t.Fatalf("第 %d 轮的对得上候选的拒绝必须被接受，得到 %v", round, rerr)
		}
		got, err := db.GetTask(ctx, nsID, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Phase != TaskPending || got.WaitingReason != WaitingForSlot || got.DispatchStaleRejects != 0 {
			t.Fatalf("第 %d 轮：正常排队必须停 pending/waiting_for_slot 且连续计数清零，得到 %+v", round, got)
		}
	}
}
