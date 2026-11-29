package store

import (
	"context"
	"errors"
	"testing"
)

func TestPendingRetryEscapesOwnSupersededSlotDeadlock(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c := capWithLimits(t, db, nsID, "pending-self-deadlock", 2, 1)
	node := v4Node(t, db, "pending-self-deadlock-node", 1)
	task := v4Task(t, db, nsID, c, "tr_pending_self_deadlock", "")

	_, _, ghost := v4Grant(t, db, task.ID, node.ID, "asg-self-1")
	running := v4MustPhase(t, db, nsID, task.ID, TaskRunning)
	if _, _, err := db.RecoverLostLeases(ctx, *running.LeaseUntil+1); err != nil {
		t.Fatalf("recover 租约: %v", err)
	}
	v4MustPhase(t, db, nsID, task.ID, TaskPending)
	if busy := v4BusySlots(t, db, node.ID); busy != 1 {
		t.Fatalf("重排不回收旧槽：唯一那一格必须仍压着旧 attempt，得到 busy=%d", busy)
	}
	stale, err := db.GetTaskAttempt(ctx, task.ID, ghost)
	if err != nil {
		t.Fatalf("读旧 attempt: %v", err)
	}
	if stale.ReapedAt != nil || stale.Phase != AttemptPhaseRequeued {
		t.Fatalf("重排后的旧 attempt 应是 requeued 且未回收：%+v", stale)
	}

	if err := db.AssignTask(ctx, task.ID, node.ID, "asg-self-2", 1); err != nil {
		t.Fatalf("assign 第二次: %v", err)
	}
	lease2, _, _, gotAttempt, _, gerr := db.GrantLeaseAuthorized(ctx, v4Auth(t, db, node.ID),
		task.ID, "asg-self-2", 1, 0, Now())
	if gerr != nil {
		t.Fatalf("单槽节点上的重排不得被自己的旧 attempt 卡死（#798）: %v", gerr)
	}
	if gotAttempt != 2 || lease2 == "" {
		t.Fatalf("第二次执行应拿到 attempt 2 与新租约，得到 attempt=%d lease=%q", gotAttempt, lease2)
	}
	v4MustPhase(t, db, nsID, task.ID, TaskRunning)
	reaped, err := db.GetTaskAttempt(ctx, task.ID, ghost)
	if err != nil {
		t.Fatalf("二次读旧 attempt: %v", err)
	}
	if reaped.ReapedAt == nil || reaped.ReclaimReason != ReclaimReasonSlotAccept {
		t.Fatalf("旧 attempt 必须按节点 accept 这一格的事实补 reaped：%+v", reaped)
	}
}

func TestGrantDoesNotReapAnotherTasksSlotBinding(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c := capPerNode(t, db, nsID, "grant-foreign-slot", 2)
	node := v4Node(t, db, "grant-foreign-slot-node", 2)

	owner := v4Task(t, db, nsID, c, "tr_foreign_slot_owner", "")
	_, _, ownerAttempt := v4Grant(t, db, owner.ID, node.ID, "asg-foreign-owner")

	mine := v4Task(t, db, nsID, c, "tr_foreign_slot_mine", "")
	if err := db.AssignTask(ctx, mine.ID, node.ID, "asg-foreign-mine", 1); err != nil {
		t.Fatalf("assign mine: %v", err)
	}
	_, _, _, _, _, err := db.GrantLeaseAuthorized(ctx, v4Auth(t, db, node.ID),
		mine.ID, "asg-foreign-mine", 1, 0, Now())
	if !errors.Is(err, ErrSlotUnavailable) {
		t.Fatalf("节点报回来的那格属于别的任务，grant 必须 ErrSlotUnavailable，得到 %v", err)
	}
	kept, kerr := db.GetTaskAttempt(ctx, owner.ID, ownerAttempt)
	if kerr != nil {
		t.Fatalf("读占用者的 attempt: %v", kerr)
	}
	if kept.ReapedAt != nil {
		t.Fatalf("别人的绑定不得被这次 grant 回收：%+v", kept)
	}
	if busy := v4BusySlots(t, db, node.ID); busy != 1 {
		t.Fatalf("占用者的槽必须原样留着，得到 busy=%d", busy)
	}
}

func TestBudgetCountsPhysicalSlotsNotUnreapedRows(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c := capPerNode(t, db, nsID, "slot-dedupe", 4)
	node := v4Node(t, db, "slot-dedupe-node", 4)
	task := v4Task(t, db, nsID, c, "tr_slot_dedupe", "")

	_, _, first := v4Grant(t, db, task.ID, node.ID, "asg-dedupe-1")
	running1 := v4MustPhase(t, db, nsID, task.ID, TaskRunning)
	if _, _, err := db.RecoverLostLeases(ctx, *running1.LeaseUntil+1); err != nil {
		t.Fatalf("recover 第一次: %v", err)
	}
	_, _, second := v4Grant(t, db, task.ID, node.ID, "asg-dedupe-2")
	running2 := v4MustPhase(t, db, nsID, task.ID, TaskRunning)
	if _, _, err := db.RecoverLostLeases(ctx, *running2.LeaseUntil+1); err != nil {
		t.Fatalf("recover 第二次: %v", err)
	}

	var instanceID string
	if err := db.QueryRow(`SELECT id FROM node_instances WHERE node_id = ? AND slot = 0`, node.ID).
		Scan(&instanceID); err != nil {
		t.Fatalf("读 slot 0 实例: %v", err)
	}
	if _, err := db.Exec(`UPDATE task_attempts SET instance_id = ?, slot = 0
	                       WHERE task_id = ? AND attempt IN (?, ?)`, instanceID, task.ID, first, second); err != nil {
		t.Fatalf("造同槽两代未回收 attempt: %v", err)
	}

	next := v4Task(t, db, nsID, c, "tr_slot_dedupe_next", "")
	budgets, err := db.DispatchBudgets(ctx, next, []string{node.ID}, 0)
	if err != nil {
		t.Fatalf("dispatch budgets: %v", err)
	}
	got := budgets[node.ID]
	if got.TotalUsed != 1 || got.PinnedUsed != 1 {
		t.Fatalf("同一物理槽上的多行未回收 attempt 只能算一格（#798），得到 %+v", got)
	}
}
func TestReleaseSlotNeedsExactAttemptIdentity(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	node := v4Node(t, db, "release-exact-node", 1)
	instanceID, err := db.LeaseSlot(ctx, node.ID, "tsk_release_exact", 2, "lse_release_exact", 0)
	if err != nil {
		t.Fatalf("lease slot: %v", err)
	}
	if _, err := db.Exec(`UPDATE node_instances SET busy_attempt = 0 WHERE id = ?`, instanceID); err != nil {
		t.Fatalf("造没有 attempt 身份的遗留行: %v", err)
	}
	if err := db.ReleaseSlot(ctx, node.ID, instanceID, "tsk_release_exact", 2); err != nil {
		t.Fatalf("release slot: %v", err)
	}
	insts, err := db.ListInstances(ctx, node.ID)
	if err != nil {
		t.Fatalf("list instances: %v", err)
	}
	if insts[0].BusyTask == nil {
		t.Fatalf("attempt 对不上的释放不得清槽（#798）：%+v", insts[0])
	}
	if err := db.ReleaseSlot(ctx, node.ID, instanceID, "tsk_release_exact", 0); err != nil {
		t.Fatalf("release slot (不带 attempt): %v", err)
	}
	insts, err = db.ListInstances(ctx, node.ID)
	if err != nil {
		t.Fatalf("list instances: %v", err)
	}
	if insts[0].BusyTask != nil {
		t.Fatalf("不带 attempt 的释放仍按 (instance, task) 清槽：%+v", insts[0])
	}
}

func TestDispatchBudgetMemoInvalidateNodeRereadsReal(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c := capPerNode(t, db, nsID, "memo-invalidate", 4)
	node := v4Node(t, db, "memo-invalidate-node", 2)
	next := v4Task(t, db, nsID, c, "tr_memo_invalidate", "")
	memo := &DispatchBudgetMemo{}

	before, err := db.DispatchBudgetsMemoized(ctx, next, []string{node.ID}, 0, memo)
	if err != nil {
		t.Fatalf("dispatch budgets: %v", err)
	}
	if before[node.ID].TotalUsed != 0 {
		t.Fatalf("起点应没有真实占用：%+v", before[node.ID])
	}

	other := v4Task(t, db, nsID, c, "tr_memo_invalidate_other", "")
	v4Grant(t, db, other.ID, node.ID, "asg-memo-invalidate")
	cached, err := db.DispatchBudgetsMemoized(ctx, next, []string{node.ID}, 0, memo)
	if err != nil {
		t.Fatalf("dispatch budgets (cached): %v", err)
	}
	if cached[node.ID].TotalUsed != 0 {
		t.Fatalf("memo 在 invalidate 之前给出的就是旧计数（这条用例的前提）：%+v", cached[node.ID])
	}

	memo.InvalidateNode(node.ID)
	fresh, err := db.DispatchBudgetsMemoized(ctx, next, []string{node.ID}, 0, memo)
	if err != nil {
		t.Fatalf("dispatch budgets (fresh): %v", err)
	}
	if fresh[node.ID].TotalUsed != 1 {
		t.Fatalf("invalidate 之后必须重读真实占用（#798）：%+v", fresh[node.ID])
	}
}

func TestSupersededAttemptOnAnotherSlotNeedsItsOwnEvidence(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c := capWithLimits(t, db, nsID, "pending-cross-slot", 2, 1)
	node := v4Node(t, db, "pending-cross-slot-node", 2)
	task := v4Task(t, db, nsID, c, "tr_pending_cross_slot", "")

	lease1, _, ghost := v4Grant(t, db, task.ID, node.ID, "asg-cross-1")
	running := v4MustPhase(t, db, nsID, task.ID, TaskRunning)
	if _, _, err := db.RecoverLostLeases(ctx, *running.LeaseUntil+1); err != nil {
		t.Fatalf("recover 租约: %v", err)
	}
	v4MustPhase(t, db, nsID, task.ID, TaskPending)

	if err := db.AssignTask(ctx, task.ID, node.ID, "asg-cross-2", 1); err != nil {
		t.Fatalf("assign 第二次: %v", err)
	}
	_, _, _, _, _, gerr := db.GrantLeaseAuthorized(ctx, v4Auth(t, db, node.ID),
		task.ID, "asg-cross-2", 1, 1, Now())
	if !errors.Is(gerr, ErrSlotUnavailable) {
		t.Fatalf("幽灵在别的格上时，accept 只能证明它拿到的那一格（#798）：必须 ErrSlotUnavailable，得到 %v", gerr)
	}
	kept, kerr := db.GetTaskAttempt(ctx, task.ID, ghost)
	if kerr != nil {
		t.Fatalf("读旧 attempt: %v", kerr)
	}
	if kept.ReapedAt != nil {
		t.Fatalf("没有那条执行自己的事实，不得替节点宣布它已回收：%+v", kept)
	}

	if _, err := db.ReapSupersededResultAuthorized(ctx, v4Auth(t, db, node.ID),
		task.ID, ghost, lease1, Now()); err != nil {
		t.Fatalf("旧 attempt 报回结果: %v", err)
	}
	reaped, rerr := db.GetTaskAttempt(ctx, task.ID, ghost)
	if rerr != nil {
		t.Fatalf("二次读旧 attempt: %v", rerr)
	}
	if reaped.ReapedAt == nil || reaped.ReclaimReason != ReclaimReasonSupersededResult {
		t.Fatalf("旧 attempt 自己报回结果就是它已结束的事实（#798）：%+v", reaped)
	}
	if busy := v4BusySlots(t, db, node.ID); busy != 0 {
		t.Fatalf("回收后该格必须真空出来，得到 busy=%d", busy)
	}
	if err := db.AssignTask(ctx, task.ID, node.ID, "asg-cross-3", 1); err != nil {
		t.Fatalf("assign 第三次: %v", err)
	}
	if _, _, _, attempt, _, err := db.GrantLeaseAuthorized(ctx, v4Auth(t, db, node.ID),
		task.ID, "asg-cross-3", 1, 1, Now()); err != nil || attempt != 2 {
		t.Fatalf("证据到位后同一单必须能授权: attempt=%d err=%v", attempt, err)
	}
}

func TestSupersededResultReapsOnlyTheSupersededBinding(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(t *testing.T, db *DB, taskID, leaseID string) (string, int, string)
		reason  string
		wantOK  bool
		wantBus int
	}{
		{
			name: "当前 attempt 的结果不走这条通道",
			mutate: func(t *testing.T, db *DB, taskID, leaseID string) (string, int, string) {
				t.Helper()
				return taskID, 1, leaseID
			},
			reason:  "当前 attempt 的租约过期仍可能是活进程，归 cancel / 租约路径裁定",
			wantBus: 1,
		},
		{
			name: "lease 对不上：不是那条执行报的",
			mutate: func(t *testing.T, db *DB, taskID, leaseID string) (string, int, string) {
				t.Helper()
				return taskID, 1, leaseID + "-forged"
			},
			reason:  "必须证明是哪一次执行的哪个绑定",
			wantBus: 1,
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			db := newTestDB(t)
			ctx := context.Background()
			nsID, _ := newTestNS(t, db)
			c := capWithLimits(t, db, nsID, "superseded-result", 2, 4)
			node := v4Node(t, db, "superseded-result-node", 2)
			task := v4Task(t, db, nsID, c, "tr_superseded_result", "")

			lease1, _, ghost := v4Grant(t, db, task.ID, node.ID, "asg-result-1")
			if tc.name == "lease 对不上：不是那条执行报的" {
				running := v4MustPhase(t, db, nsID, task.ID, TaskRunning)
				if _, _, err := db.RecoverLostLeases(ctx, *running.LeaseUntil+1); err != nil {
					t.Fatalf("recover 租约: %v", err)
				}
			}
			taskID, attempt, lease := tc.mutate(t, db, task.ID, lease1)
			reaped, err := db.ReapSupersededResultAuthorized(ctx, v4Auth(t, db, node.ID),
				taskID, attempt, lease, Now())
			if err != nil {
				t.Fatalf("%s: %v", tc.reason, err)
			}
			if reaped {
				t.Fatalf("%s（不该回收）：%v", tc.reason, reaped)
			}
			if busy := v4BusySlots(t, db, node.ID); busy != tc.wantBus {
				t.Fatalf("%s：占用必须原样留着，得到 busy=%d", tc.reason, busy)
			}
			got, gerr := db.GetTaskAttempt(ctx, task.ID, ghost)
			if gerr != nil {
				t.Fatalf("读旧 attempt: %v", gerr)
			}
			if got.ReapedAt != nil {
				t.Fatalf("%s：不得写 reaped：%+v", tc.reason, got)
			}
		})
	}
}

func TestGrantNeedsSupersededAttemptEvidenceToFreeSlot(t *testing.T) {
	type probe struct {
		name   string
		mutate func(t *testing.T, db *DB, nodeID, taskID string)
		ok     bool
		busy   int
	}
	cases := []probe{
		{
			name: "attempt 已 reaped 而槽仍绑着：补释槽",
			mutate: func(t *testing.T, db *DB, nodeID, taskID string) {
				t.Helper()
				if _, err := db.Exec(`UPDATE task_attempts SET reaped_at = ?, reclaim_reason = ?
				                       WHERE task_id = ? AND attempt = 1`, Now(), ReclaimReasonResult, taskID); err != nil {
					t.Fatalf("造已回收事实: %v", err)
				}
			},
			ok:   true,
			busy: 1,
		},
		{
			name: "attempt 仍是 running：没有换代证据",
			mutate: func(t *testing.T, db *DB, nodeID, taskID string) {
				t.Helper()
				if _, err := db.Exec(`UPDATE task_attempts SET phase = ? WHERE task_id = ? AND attempt = 1`,
					AttemptPhaseRunning, taskID); err != nil {
					t.Fatalf("改 attempt 相位: %v", err)
				}
			},
			busy: 1,
		},
		{
			name: "槽上绑的是更新的 attempt：不是本轮的旧一代",
			mutate: func(t *testing.T, db *DB, nodeID, taskID string) {
				t.Helper()
				if _, err := db.Exec(`UPDATE node_instances SET busy_attempt = 7
				                       WHERE node_id = ? AND slot = 0`, nodeID); err != nil {
					t.Fatalf("改槽绑定: %v", err)
				}
			},
			busy: 1,
		},
		{
			name: "绑定没有对应的 attempt 行：不能替它宣布已回收",
			mutate: func(t *testing.T, db *DB, nodeID, taskID string) {
				t.Helper()
				if _, err := db.Exec(`DELETE FROM task_attempts WHERE task_id = ? AND attempt = 1`, taskID); err != nil {
					t.Fatalf("删 attempt 行: %v", err)
				}
			},
			busy: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := newTestDB(t)
			ctx := context.Background()
			nsID, _ := newTestNS(t, db)
			c := capWithLimits(t, db, nsID, "superseded-evidence", 2, 4)
			node := v4Node(t, db, "superseded-evidence-node", 2)
			task := v4Task(t, db, nsID, c, "tr_superseded_evidence", "")

			v4Grant(t, db, task.ID, node.ID, "asg-evidence-1")
			running := v4MustPhase(t, db, nsID, task.ID, TaskRunning)
			if _, _, err := db.RecoverLostLeases(ctx, *running.LeaseUntil+1); err != nil {
				t.Fatalf("recover 租约: %v", err)
			}
			tc.mutate(t, db, node.ID, task.ID)

			if err := db.AssignTask(ctx, task.ID, node.ID, "asg-evidence-2", 1); err != nil {
				t.Fatalf("assign 第二次: %v", err)
			}
			_, _, _, _, _, err := db.GrantLeaseAuthorized(ctx, v4Auth(t, db, node.ID),
				task.ID, "asg-evidence-2", 1, 0, Now())
			if tc.ok && err != nil {
				t.Fatalf("已回收的绑定必须补释槽后照常授权: %v", err)
			}
			if !tc.ok && !errors.Is(err, ErrSlotUnavailable) {
				t.Fatalf("没有换代证据只能 ErrSlotUnavailable，得到 %v", err)
			}
			if busy := v4BusySlots(t, db, node.ID); busy != tc.busy {
				t.Fatalf("占用必须留在唯一那一格（busy=%d, want %d）", busy, tc.busy)
			}
		})
	}
}

func TestBudgetKeepsUnidentifiedSlotsOfDifferentTasksApart(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c := capPerNode(t, db, nsID, "slot-unknown-instance", 4)
	node := v4Node(t, db, "slot-unknown-instance-node", 4)

	tasks := []*Task{
		v4Task(t, db, nsID, c, "tr_unknown_instance_a", ""),
		v4Task(t, db, nsID, c, "tr_unknown_instance_b", ""),
	}
	for i, task := range tasks {
		v4Grant(t, db, task.ID, node.ID, "asg-unknown-"+task.ID)
		running := v4MustPhase(t, db, nsID, task.ID, TaskRunning)
		if _, _, err := db.RecoverLostLeases(ctx, *running.LeaseUntil+1); err != nil {
			t.Fatalf("recover 第 %d 个任务: %v", i+1, err)
		}
	}
	if _, err := db.Exec(`UPDATE task_attempts SET instance_id = '', slot = 0
	                       WHERE task_id IN (?, ?) AND attempt = 1`, tasks[0].ID, tasks[1].ID); err != nil {
		t.Fatalf("造两任务同格的匿名 attempt: %v", err)
	}

	next := v4Task(t, db, nsID, c, "tr_unknown_instance_next", "")
	budgets, err := db.DispatchBudgets(ctx, next, []string{node.ID}, 0)
	if err != nil {
		t.Fatalf("dispatch budgets: %v", err)
	}
	if got := budgets[node.ID]; got.TotalUsed != 2 {
		t.Fatalf("没有 instance 身份时不能把不同任务的同号槽并成一格（#798）: %+v", got)
	}
}
