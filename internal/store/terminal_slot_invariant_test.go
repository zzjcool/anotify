package store

import (
	"context"
	"testing"
)

// reserveSlotFor 让节点回报「这一格预留给这条 pending 任务」（#926：预约也属于要收回的占用）。
func reserveSlotFor(t *testing.T, db *DB, node *Node, task *Task, assignmentID string) {
	t.Helper()
	ctx := context.Background()
	if err := db.AssignTask(ctx, task.ID, node.ID, assignmentID, 1); err != nil {
		t.Fatalf("派发候选: %v", err)
	}
	yes := true
	if _, err := db.ReclaimStaleSlots(ctx, node.ID, []SlotObservation{{
		Slot: 0, Busy: &yes, TaskID: task.ID, AssignmentID: assignmentID,
		ProposedAttempt: 1, ObservedAt: Now(),
	}}, Now()); err != nil {
		t.Fatalf("落预约: %v", err)
	}
	if busy := v4BusySlots(t, db, node.ID); busy != 1 {
		t.Fatalf("预约应占 1 个槽，得到 %d", busy)
	}
}

func assertNoTerminalTaskHoldsSlot(t *testing.T, db *DB, nsID string) {
	t.Helper()
	var n int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM node_instances ni JOIN tasks t ON t.id = ni.busy_task
		  WHERE t.namespace_id = ? AND t.phase IN ('succeeded','failed','cancelled','abandoned')`,
		nsID).Scan(&n); err != nil {
		t.Fatalf("统计终态占槽: %v", err)
	}
	if n != 0 {
		t.Fatalf("终态任务仍压着 %d 个物理槽（#926 不变式）", n)
	}
}

// TestTerminalEntriesReleaseSlot 是 #926 的不变式验收：取消 / 放弃 / 崩溃回收 / 正常终局
// 四条路径提交后，槽位必须已经在同一事务里还回去——不需要任何巡检补偿。
func TestTerminalEntriesReleaseSlot(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
		want string
		run  func(t *testing.T, db *DB, nsID string, node *Node, task *Task)
	}{
		{name: "cancel_pending", want: TaskCancelled, run: func(t *testing.T, db *DB, nsID string, node *Node, task *Task) {
			reserveSlotFor(t, db, node, task, "asg-cancel-pending")
			if err := db.RequestCancel(ctx, task.ID, "取消", Now()); err != nil {
				t.Fatalf("request cancel: %v", err)
			}
		}},
		{name: "cancel_running_after_reap_ack", want: TaskCancelled, run: func(t *testing.T, db *DB, nsID string, node *Node, task *Task) {
			_, _, attempt := v4Grant(t, db, task.ID, node.ID, "asg-cancel-ack")
			if err := db.RequestCancel(ctx, task.ID, "取消", Now()); err != nil {
				t.Fatalf("request cancel: %v", err)
			}
			in := v4ReapInput(t, db, node.ID, task.ID, attempt)
			in.Now = Now()
			if err := db.AckCancelAuthorized(ctx, v4Auth(t, db, node.ID), in, true); err != nil {
				t.Fatalf("ack cancel: %v", err)
			}
		}},
		{name: "abandon_pending", want: TaskAbandoned, run: func(t *testing.T, db *DB, nsID string, node *Node, task *Task) {
			reserveSlotFor(t, db, node, task, "asg-abandon-pending")
			if err := db.AbandonPendingTask(ctx, nsID, task.ID, ""); err != nil {
				t.Fatalf("abandon pending: %v", err)
			}
		}},
		{name: "abandon_running_after_reap_ack", want: TaskAbandoned, run: func(t *testing.T, db *DB, nsID string, node *Node, task *Task) {
			_, _, attempt := v4Grant(t, db, task.ID, node.ID, "asg-abandon-ack")
			if err := db.RequestAbandon(ctx, task.ID, "", Now()); err != nil {
				t.Fatalf("request abandon: %v", err)
			}
			in := v4ReapInput(t, db, node.ID, task.ID, attempt)
			in.Now = Now()
			if err := db.AckCancelAuthorized(ctx, v4Auth(t, db, node.ID), in, true); err != nil {
				t.Fatalf("ack abandon: %v", err)
			}
		}},
		{name: "lease_expired_budget_exhausted", want: TaskAbandoned, run: func(t *testing.T, db *DB, nsID string, node *Node, task *Task) {
			v4Grant(t, db, task.ID, node.ID, "asg-lease")
			running := v4MustPhase(t, db, nsID, task.ID, TaskRunning)
			if _, _, err := db.RecoverLostLeases(ctx, *running.LeaseUntil+1); err != nil {
				t.Fatalf("recover lease: %v", err)
			}
		}},
		{name: "result_succeeded", want: TaskSucceeded, run: func(t *testing.T, db *DB, nsID string, node *Node, task *Task) {
			lease, _, attempt := v4Grant(t, db, task.ID, node.ID, "asg-result-ok")
			if err := db.CompleteTaskAuthorized(ctx, v4Auth(t, db, node.ID), task.ID, attempt, lease,
				Now(), TaskResult{Phase: TaskSucceeded}); err != nil {
				t.Fatalf("complete: %v", err)
			}
		}},
		{name: "result_failed", want: TaskFailed, run: func(t *testing.T, db *DB, nsID string, node *Node, task *Task) {
			lease, _, attempt := v4Grant(t, db, task.ID, node.ID, "asg-result-fail")
			if err := db.CompleteTaskAuthorized(ctx, v4Auth(t, db, node.ID), task.ID, attempt, lease,
				Now(), TaskResult{Phase: TaskFailed}); err != nil {
				t.Fatalf("complete: %v", err)
			}
		}},
		{name: "dispatch_stale_reject_limit", want: TaskFailed, run: func(t *testing.T, db *DB, nsID string, node *Node, task *Task) {
			reserveSlotFor(t, db, node, task, "asg-stale")
			for i := 0; i < StaleRejectLimit; i++ {
				_, terminal, err := db.RecordStaleAssignmentReject(ctx, task.ID, Now())
				if err != nil {
					t.Fatalf("stale reject %d: %v", i, err)
				}
				if terminal != (i == StaleRejectLimit-1) {
					t.Fatalf("第 %d 次拒绝 terminal=%v", i+1, terminal)
				}
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := newTestDB(t)
			nsID, _ := newTestNS(t, db)
			c := capWithLimits(t, db, nsID, "terminal-"+tc.name, 1, 1)
			node := v4Node(t, db, "terminal-"+tc.name+"-node", 1)
			task := v4Task(t, db, nsID, c, "tr_terminal_"+tc.name, "")
			tc.run(t, db, nsID, node, task)
			got := v4MustPhase(t, db, nsID, task.ID, tc.want)
			if busy := v4BusySlots(t, db, node.ID); busy != 0 {
				t.Fatalf("终态后槽位必须已经还回去，仍占 %d 个", busy)
			}
			if got.AssignmentID != "" || got.ProposedAttempt != 0 || got.AssignmentExpiresAt != nil ||
				got.LeaseID != "" || got.LeaseUntil != nil || got.LeaseInstanceID != "" {
				t.Fatalf("终态行不得再持有派发/授权事实：%+v", got)
			}
			assertNoTerminalTaskHoldsSlot(t, db, nsID)
		})
	}
}

// TestCancelInFlightKeepsSlotUntilReapFact 钉住唯一例外（#660 #798）：已请求取消但还没有
// reaped 事实时，进程可能还在跑，终态不得释槽；cancel.ack 到了才收。
func TestCancelInFlightKeepsSlotUntilReapFact(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c := capWithLimits(t, db, nsID, "terminal-cancel-inflight", 1, 1)
	node := v4Node(t, db, "terminal-cancel-inflight-node", 1)
	task := v4Task(t, db, nsID, c, "tr_terminal_cancel_inflight", "")
	_, _, attempt := v4Grant(t, db, task.ID, node.ID, "asg-inflight")
	running := v4MustPhase(t, db, nsID, task.ID, TaskRunning)
	if err := db.RequestCancel(ctx, task.ID, "取消", Now()); err != nil {
		t.Fatalf("request cancel: %v", err)
	}
	if _, _, err := db.RecoverLostLeases(ctx, *running.LeaseUntil+1); err != nil {
		t.Fatalf("recover lease: %v", err)
	}
	v4MustPhase(t, db, nsID, task.ID, TaskCancelled)
	if busy := v4BusySlots(t, db, node.ID); busy != 1 {
		t.Fatalf("没有 reaped 事实时槽位必须留着（进程可能还在跑），得到 %d", busy)
	}

	in := v4ReapInput(t, db, node.ID, task.ID, attempt)
	in.Now = Now()
	if err := db.AckCancelAuthorized(ctx, v4Auth(t, db, node.ID), in, true); err != nil {
		t.Fatalf("ack cancel: %v", err)
	}
	if busy := v4BusySlots(t, db, node.ID); busy != 0 {
		t.Fatalf("reaped 事实到达后槽位必须收回，得到 %d", busy)
	}
	assertNoTerminalTaskHoldsSlot(t, db, nsID)
}

// TestCancelRequeuedTaskKeepsOldAttemptSlot 是 #926 与 #798 的边界：任务已重排（pending、
// attempt>0）时旧一代进程可能还在跑，取消终态只收回预约，旧绑定留给节点事实/巡检宽限。
func TestCancelRequeuedTaskKeepsOldAttemptSlot(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c := capWithLimits(t, db, nsID, "terminal-cancel-requeued", 2, 1)
	node := v4Node(t, db, "terminal-cancel-requeued-node", 1)
	task := v4Task(t, db, nsID, c, "tr_terminal_cancel_requeued", "")
	v4Grant(t, db, task.ID, node.ID, "asg-requeued")
	running := v4MustPhase(t, db, nsID, task.ID, TaskRunning)
	if _, _, err := db.RecoverLostLeases(ctx, *running.LeaseUntil+1); err != nil {
		t.Fatalf("recover lease: %v", err)
	}
	v4MustPhase(t, db, nsID, task.ID, TaskPending)
	if busy := v4BusySlots(t, db, node.ID); busy != 1 {
		t.Fatalf("重排不回收旧绑定，得到 busy=%d", busy)
	}

	if err := db.RequestCancel(ctx, task.ID, "取消", Now()); err != nil {
		t.Fatalf("request cancel: %v", err)
	}
	v4MustPhase(t, db, nsID, task.ID, TaskCancelled)
	if busy := v4BusySlots(t, db, node.ID); busy != 1 {
		t.Fatalf("旧一代可能还在跑，取消终态不得替它宣布已回收，得到 busy=%d", busy)
	}
	if _, err := db.ConvergeTerminalLedgers(ctx, Now()+terminalSlotGrace+1); err != nil {
		t.Fatalf("converge: %v", err)
	}
	if busy := v4BusySlots(t, db, node.ID); busy != 0 {
		t.Fatalf("宽限过后巡检必须收回那一格，得到 busy=%d", busy)
	}
	assertNoTerminalTaskHoldsSlot(t, db, nsID)
}
