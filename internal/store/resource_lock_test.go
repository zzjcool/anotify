package store

import (
	"context"
	"errors"
	"testing"

	"github.com/zzjcool/anotify/internal/artifact"
)

func lockCap(t *testing.T, db *DB, nsID, name, lockName string, mode artifact.LockMode, perNode int) *CapabilityVersion {
	t.Helper()
	return v4CapWith(t, db, &CapabilityVersion{
		NamespaceID: nsID, Name: name, Version: 1,
		Spec: artifact.Spec{
			Requires: artifact.Requires{Values: []string{"vars.REPO_DIR"}},
			Concurrency: artifact.Concurrency{
				MaxPerNode: &perNode,
				Locks:      []artifact.Lock{{Name: lockName, Mode: mode}},
			},
		},
	})
}

func lockNode(t *testing.T, db *DB, name, repoDir string) *Node {
	t.Helper()
	node := v4Node(t, db, name, 4)
	putV4NodeCfg(t, db, node.ID, []string{"*"}, map[string]string{"REPO_DIR": repoDir}, map[string]any{"total": 4})
	v4RecordApplied(t, db, node.ID)
	return node
}

func lockTask(t *testing.T, db *DB, nsID string, c *CapabilityVersion, traceID string) *Task {
	t.Helper()
	return v4Task(t, db, nsID, c, traceID, "")
}

func lockGrant(t *testing.T, db *DB, taskID, nodeID, assignmentID string) error {
	t.Helper()
	ctx := context.Background()
	if err := db.AssignTask(ctx, taskID, nodeID, assignmentID, 1); err != nil {
		t.Fatalf("assign task %s: %v", taskID, err)
	}
	_, _, _, _, _, err := db.GrantLeaseAuthorized(ctx, v4Auth(t, db, nodeID),
		taskID, assignmentID, 1, v4FreeSlot(t, db, nodeID), Now())
	return err
}

func lockMustGrant(t *testing.T, db *DB, taskID, nodeID, assignmentID string) {
	t.Helper()
	if err := lockGrant(t, db, taskID, nodeID, assignmentID); err != nil {
		t.Fatalf("grant lease %s: %v", taskID, err)
	}
}

// TestGrantRefusesConflictingResourceLock pins 跨能力互斥：同名写锁只能有一个持有者，
// 被挡住的那次回 pending + waiting_for_slot（不消耗 attempt、不伪造执行）。
func TestGrantRefusesConflictingResourceLock(t *testing.T) {
	db := newTestDB(t)
	nsID, _ := newTestNS(t, db)
	implement := lockCap(t, db, nsID, "implement-808", "repo:$(vars.REPO_DIR)", artifact.LockExclusive, 4)
	review := lockCap(t, db, nsID, "review-808", "repo:$(vars.REPO_DIR)", artifact.LockExclusive, 4)
	node := lockNode(t, db, "lock-node", "/srv/repo-a")

	running := lockTask(t, db, nsID, implement, "tr_808_implement")
	lockMustGrant(t, db, running.ID, node.ID, "asg_808_implement")

	blocked := lockTask(t, db, nsID, review, "tr_808_review")
	err := lockGrant(t, db, blocked.ID, node.ID, "asg_808_review")
	if !errors.Is(err, ErrSlotUnavailable) {
		t.Fatalf("同名写锁必须拒绝授权（ErrSlotUnavailable），实际 %v", err)
	}
	got := v4MustPhase(t, db, nsID, blocked.ID, TaskPending)
	if got.WaitingReason != WaitingForSlot || got.Attempt != 0 {
		t.Fatalf("被锁挡回的任务必须回 waiting_for_slot 且不消耗 attempt：%+v", got)
	}
}

// TestGrantAllowsSharedAndDistinctResourceLocks pins 读锁可并发、不同资源互不影响：
// 锁只在同名时互斥，同一台机器上不同仓库的项目照旧并行。
func TestGrantAllowsSharedAndDistinctResourceLocks(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	triage := lockCap(t, db, nsID, "triage-808", "repo:a", artifact.LockShared, 4)
	review := lockCap(t, db, nsID, "review-808", "repo:a", artifact.LockShared, 4)
	writer := lockCap(t, db, nsID, "writer-808", "repo:a", artifact.LockExclusive, 4)
	other := lockCap(t, db, nsID, "other-808", "repo:b", artifact.LockExclusive, 4)
	node := lockNode(t, db, "lock-node", "/srv/repo-a")
	elsewhere := lockNode(t, db, "lock-node-b", "/srv/repo-b")

	first := lockTask(t, db, nsID, triage, "tr_808_triage")
	lockMustGrant(t, db, first.ID, node.ID, "asg_808_triage")
	second := lockTask(t, db, nsID, review, "tr_808_review")
	lockMustGrant(t, db, second.ID, node.ID, "asg_808_review")
	offA := lockTask(t, db, nsID, other, "tr_808_other")
	lockMustGrant(t, db, offA.ID, elsewhere.ID, "asg_808_other")

	third := lockTask(t, db, nsID, writer, "tr_808_writer")
	if err := lockGrant(t, db, third.ID, node.ID, "asg_808_writer"); !errors.Is(err, ErrSlotUnavailable) {
		t.Fatalf("同名读锁持有者必须挡住新的写锁，实际 %v", err)
	}
	budgets, err := db.DispatchBudgets(ctx, lockTask(t, db, nsID, triage, "tr_808_plan_shared"),
		[]string{node.ID, elsewhere.ID}, Now())
	if err != nil {
		t.Fatalf("dispatch budgets: %v", err)
	}
	if budgets[node.ID].LocksBlocked {
		t.Fatalf("读锁与读锁必须可并发：%+v", budgets[node.ID])
	}
	if budgets[elsewhere.ID].LocksBlocked {
		t.Fatalf("不同资源名的写锁不该挡住读锁：%+v", budgets[elsewhere.ID])
	}
	writerBudgets, err := db.DispatchBudgets(ctx, lockTask(t, db, nsID, writer, "tr_808_plan_writer"),
		[]string{node.ID, elsewhere.ID}, Now())
	if err != nil {
		t.Fatalf("dispatch budgets: %v", err)
	}
	if !writerBudgets[node.ID].LocksBlocked || writerBudgets[node.ID].LockName != "repo:a" {
		t.Fatalf("读锁持有者占着同一份资源时写锁不可派：%+v", writerBudgets[node.ID])
	}
	if writerBudgets[elsewhere.ID].LocksBlocked {
		t.Fatalf("另一份资源上的写锁不该被判冲突：%+v", writerBudgets[elsewhere.ID])
	}
}

// TestDispatchBudgetsReportLockConflict pins 选点侧：锁冲突的节点在预算表上就不可再收，
// 与三层预算同源（AdmitsOne=false），不必等授权失败才发现。
func TestDispatchBudgetsReportLockConflict(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	fix := lockCap(t, db, nsID, "fix-808", "repo:$(vars.REPO_DIR)", artifact.LockExclusive, 4)
	node := lockNode(t, db, "lock-node", "/srv/repo-a")
	idle := lockNode(t, db, "lock-node-idle", "/srv/repo-z")

	running := lockTask(t, db, nsID, fix, "tr_808_running")
	lockMustGrant(t, db, running.ID, node.ID, "asg_808_running")

	next := lockTask(t, db, nsID, fix, "tr_808_next")
	budgets, err := db.DispatchBudgets(ctx, next, []string{node.ID, idle.ID}, Now())
	if err != nil {
		t.Fatalf("dispatch budgets: %v", err)
	}
	if !budgets[node.ID].LocksBlocked || budgets[node.ID].AdmitsOne() {
		t.Fatalf("写锁被占的节点必须不再收同一份资源：%+v", budgets[node.ID])
	}
	if budgets[idle.ID].LocksBlocked || !budgets[idle.ID].AdmitsOne() {
		t.Fatalf("另一份 REPO_DIR 的节点必须仍有余量：%+v", budgets[idle.ID])
	}
}
