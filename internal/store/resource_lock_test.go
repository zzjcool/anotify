package store

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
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

func lockNodePlain(t *testing.T, db *DB, name string) *Node {
	t.Helper()
	node := v4Node(t, db, name, 4)
	putV4NodeCfg(t, db, node.ID, []string{"*"}, map[string]string{}, map[string]any{"total": 4})
	v4RecordApplied(t, db, node.ID)
	return node
}

func lockTask(t *testing.T, db *DB, nsID string, c *CapabilityVersion, traceID string) *Task {
	t.Helper()
	return v4Task(t, db, nsID, c, traceID, "")
}

func lockGrant(t *testing.T, db *DB, taskID, nodeID, assignmentID string) error {
	t.Helper()
	return lockGrantProposed(t, db, taskID, nodeID, assignmentID, 1)
}

func lockGrantProposed(t *testing.T, db *DB, taskID, nodeID, assignmentID string, proposed int) error {
	t.Helper()
	return lockGrantProposedAt(t, db, taskID, nodeID, assignmentID, proposed, Now())
}

func lockGrantProposedAt(t *testing.T, db *DB, taskID, nodeID, assignmentID string, proposed int, now int64) error {
	t.Helper()
	ctx := context.Background()
	if err := db.AssignTaskAt(ctx, taskID, nodeID, assignmentID, proposed, now); err != nil {
		t.Fatalf("assign task %s: %v", taskID, err)
	}
	_, _, _, _, _, err := db.GrantLeaseAuthorized(ctx, v4Auth(t, db, nodeID),
		taskID, assignmentID, proposed, v4FreeSlot(t, db, nodeID), now)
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
	grantNow := Now()
	err := lockGrantProposedAt(t, db, blocked.ID, node.ID, "asg_808_review", 1, grantNow)
	if !errors.Is(err, ErrSlotUnavailable) || !errors.Is(err, ErrResourceLockBusy) {
		t.Fatalf("同名写锁必须按 ErrSlotUnavailable + ErrResourceLockBusy 拒绝授权，实际 %v", err)
	}
	got := v4MustPhase(t, db, nsID, blocked.ID, TaskPending)
	if got.WaitingReason != WaitingForSlot || got.Attempt != 0 {
		t.Fatalf("被锁挡回的任务必须回 waiting_for_slot 且不消耗 attempt：%+v", got)
	}
	if got.NextAttemptAt == nil {
		t.Fatalf("锁冲突必须写退避时刻（grantNow+%ds），实际 nextAttemptAt=nil, grantNow=%d",
			LockUnavailableBackoffSec, grantNow)
	}
	if backoff := *got.NextAttemptAt - grantNow; backoff != LockUnavailableBackoffSec {
		t.Fatalf("锁冲突必须走锁那一档退避（%ds），实际 %ds（nextAttemptAt=%d, grantNow=%d）",
			LockUnavailableBackoffSec, backoff, *got.NextAttemptAt, grantNow)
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
	if !writerBudgets[node.ID].LocksBlocked {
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

// TestGrantExpandsLockNamesPerNamespaceOnSameNode pins 同一节点上两个不同仓库并行：
// 锁只在同名时互斥，而名字由 ns 变量展开 —— 展开不同就互斥不了，展开相同就必须互斥
// （#808 review r1-4/r1-5 / r2-7a；这是单机上「两个项目照旧并行」的那一半承诺）。
func TestGrantExpandsLockNamesPerNamespaceOnSameNode(t *testing.T) {
	db := newTestDB(t)
	nsID, _ := newTestNS(t, db)
	implement := lockCap(t, db, nsID, "implement-808", "repo:$(vars.REPO_DIR)", artifact.LockExclusive, 4)
	node := lockNodePlain(t, db, "lock-node")

	for _, repo := range []string{"/srv/a", "/srv/b"} {
		task := lockTask(t, db, nsID, implement, "tr_808_same_node_"+repo)
		lockTaskVars(t, db, task.ID, map[string]string{"REPO_DIR": repo})
		lockMustGrant(t, db, task.ID, node.ID, "asg_808_same_node_"+repo)
	}

	same := lockTask(t, db, nsID, implement, "tr_808_same_node_again")
	lockTaskVars(t, db, same.ID, map[string]string{"REPO_DIR": "/srv/a"})
	if err := lockGrant(t, db, same.ID, node.ID, "asg_808_same_node_again"); !errors.Is(err, ErrResourceLockBusy) {
		t.Fatalf("同一个 REPO_DIR 的写锁必须拒绝授权，实际 %v", err)
	}
}

func lockTaskVars(t *testing.T, db *DB, taskID string, vars map[string]string) {
	t.Helper()
	raw, err := json.Marshal(vars)
	if err != nil {
		t.Fatalf("编码 ns 变量: %v", err)
	}
	if _, err := db.ExecContext(context.Background(),
		`UPDATE tasks SET namespace_vars = ? WHERE id = ?`, string(raw), taskID); err != nil {
		t.Fatalf("写 ns 变量: %v", err)
	}
}

// TestGrantRetryNotBlockedByOwnRequeuedAttempt pins 两侧的 except 口径（#808 review r2-5）：
// 本任务上一代 attempt 还没 reap 又被重排时，不能挡住自己的重试 —— 否则声明了锁的能力
// 在第一次租约过期后就永远拿不到锁（每轮空转、无终态）。
func TestGrantRetryNotBlockedByOwnRequeuedAttempt(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	implement := lockCap(t, db, nsID, "implement-808", "repo:$(vars.REPO_DIR)", artifact.LockExclusive, 4)
	node := lockNode(t, db, "lock-node", "/srv/repo-a")

	task := lockTask(t, db, nsID, implement, "tr_808_retry")
	lockMustGrant(t, db, task.ID, node.ID, "asg_808_retry_1")
	if _, err := db.ExecContext(ctx,
		`UPDATE tasks SET phase = ?, lease_id = '', lease_until = NULL, attempt_token_hash = '',
		        assignment_id = '', proposed_attempt = 0, assignment_expires_at = NULL,
		        node_id = NULL, node_name = '', next_attempt_at = 0
		  WHERE id = ?`, TaskPending, task.ID); err != nil {
		t.Fatalf("模拟 requeue: %v", err)
	}
	var unreaped int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM task_attempts WHERE task_id = ? AND reaped_at IS NULL`, task.ID).
		Scan(&unreaped); err != nil || unreaped != 1 {
		t.Fatalf("重排后上一代 attempt 必须还在飞（reaped_at IS NULL），得到 %d err=%v", unreaped, err)
	}
	if err := lockGrantProposed(t, db, task.ID, node.ID, "asg_808_retry_2", 2); err != nil {
		t.Fatalf("同一任务的重试必须不被自己上一代 attempt 挡住，实际 %v", err)
	}
	budgets, err := db.DispatchBudgets(ctx, task, []string{node.ID}, Now())
	if err != nil {
		t.Fatalf("dispatch budgets: %v", err)
	}
	if budgets[node.ID].LocksBlocked {
		t.Fatalf("预算表也必须排除候选任务自己的重试残留：%+v", budgets[node.ID])
	}
}

// TestDeclaredLocksMatchNodeExpansion pins 两层判据的唯一桥（#808 review r2-7c）：同一份
// 能力正文 + 同一组变量，中枢展开的名字必须与节点侧 artifact.ResolveLocks 逐字相同。
func TestDeclaredLocksMatchNodeExpansion(t *testing.T) {
	pinned := &artifact.Spec{Concurrency: artifact.Concurrency{Locks: []artifact.Lock{
		{Name: "repo:$(vars.REPO_DIR)"},
		{Name: "issue:$(vars.ISSUE)", Mode: artifact.LockShared},
	}}}
	machineVars := map[string]string{"REPO_DIR": "/srv/a"}
	namespaceVars := map[string]string{"REPO_DIR": "/srv/ignored", "ISSUE": "42"}
	got := declaredLocks(pinned, machineVars, namespaceVars, nil)
	want := []artifact.Lock{
		{Name: "issue:42", Mode: artifact.LockShared},
		{Name: "repo:/srv/a", Mode: artifact.LockExclusive},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("中枢展开必须是机器级生效值优先、省略 mode 补 exclusive：%+v", got)
	}
	if node := artifact.ResolveLocks(pinned.Concurrency.EffectiveLocks(), machineVars, namespaceVars); !reflect.DeepEqual(got, node) {
		t.Fatalf("中枢与节点展开出了不同的名字：store=%+v node=%+v", got, node)
	}
}

func TestNamespaceScopedParamLockBlocksAcrossNodes(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsA, _ := newTestNS(t, db)
	nsB := newTestExtraNS(t, db, "other-ns")
	perNode := 4
	mkCap := func(nsID, name string) *CapabilityVersion {
		return v4CapWith(t, db, &CapabilityVersion{
			NamespaceID: nsID, Name: name, Version: 1,
			Spec: artifact.Spec{
				Params: json.RawMessage(`{"type":"object","properties":{"area":{"type":"string"}}}`),
				Concurrency: artifact.Concurrency{
					MaxPerNode: &perNode,
					Locks: []artifact.Lock{
						{Name: "area:$(params.area)", Mode: artifact.LockExclusive, Scope: artifact.LockScopeNamespace},
					},
				},
			},
		})
	}
	capA := mkCap(nsA, "implement-area")
	capB := mkCap(nsB, "implement-area")
	nodeA := lockNodePlain(t, db, "node-ns-a")
	nodeB := lockNodePlain(t, db, "node-ns-b")

	mkTask := func(nsID string, c *CapabilityVersion, trace, area string) *Task {
		task := lockTask(t, db, nsID, c, trace)
		raw, _ := json.Marshal(map[string]string{"area": area})
		if _, err := db.ExecContext(ctx, `UPDATE tasks SET params = ? WHERE id = ?`, string(raw), task.ID); err != nil {
			t.Fatalf("set params: %v", err)
		}
		task.Params = raw
		return task
	}

	tWebA := mkTask(nsA, capA, "tr_web_1", "web")
	lockMustGrant(t, db, tWebA.ID, nodeA.ID, "asg_web_1")

	tWebB := mkTask(nsA, capA, "tr_web_2", "web")
	if err := lockGrant(t, db, tWebB.ID, nodeB.ID, "asg_web_2"); !errors.Is(err, ErrResourceLockBusy) {
		t.Fatalf("同 ns 跨节点同 area 写锁必须互斥，实际 %v", err)
	}
	budgets, err := db.DispatchBudgets(ctx, tWebB, []string{nodeA.ID, nodeB.ID}, Now())
	if err != nil {
		t.Fatalf("dispatch budgets: %v", err)
	}
	if !budgets[nodeA.ID].LocksBlocked || !budgets[nodeB.ID].LocksBlocked {
		t.Fatalf("ns 级锁被占时全节点预算都应标 LocksBlocked：%+v", budgets)
	}

	tStore := mkTask(nsA, capA, "tr_store_1", "store")
	if err := lockGrant(t, db, tStore.ID, nodeB.ID, "asg_store_1"); err != nil {
		t.Fatalf("同 ns 不同 area 必须允许并发，实际 %v", err)
	}

	tOtherNS := mkTask(nsB, capB, "tr_other_ns_web", "web")
	if err := lockGrant(t, db, tOtherNS.ID, nodeB.ID, "asg_other_ns_web"); err != nil {
		t.Fatalf("不同 ns 的同名 namespace 锁必须互不阻塞，实际 %v", err)
	}
}
