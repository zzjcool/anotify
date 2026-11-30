package store

import (
	"context"
	"errors"
	"testing"
)

func TestReclaimSlotManuallyReapsAttemptAndFreesSlot(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c := onceCap(t, db, nsID, "reclaim-cap")
	node := v4Node(t, db, "n-reclaim", 2)
	task := v4Task(t, db, nsID, c, "tr_reclaim", "")
	_, attempt, _ := mustGrant(t, db, node.ID, task.ID, "asg-reclaim", Now())
	if busy := v4BusySlots(t, db, node.ID); busy != 1 {
		t.Fatalf("前置：grant 之后必须占 1 格，得到 %d", busy)
	}

	res, err := db.ReclaimSlotManually(ctx, node.ID, 0, Now()+1)
	if err != nil {
		t.Fatalf("manual reclaim: %v", err)
	}
	if !res.Reaped || !res.Released || res.AttemptMissing {
		t.Fatalf("回收结果 = %+v，want reaped+released", res)
	}
	if res.TaskID != task.ID || res.Attempt != attempt || res.Slot != 0 || res.NodeName != "n-reclaim" {
		t.Fatalf("回收事实 = %+v，want task %s attempt %d slot 0", res, task.ID, attempt)
	}
	att, err := db.GetTaskAttempt(ctx, task.ID, attempt)
	if err != nil {
		t.Fatalf("get attempt: %v", err)
	}
	if att.ReapedAt == nil || att.ReclaimReason != ReclaimReasonManual {
		t.Fatalf("attempt 的回收事实 = reaped_at %v reason %q，want reaped_at + %q",
			att.ReapedAt, att.ReclaimReason, ReclaimReasonManual)
	}
	if busy := v4BusySlots(t, db, node.ID); busy != 0 {
		t.Fatalf("回收后槽位仍被占用 busy=%d", busy)
	}
	running, err := db.GetTask(ctx, nsID, task.ID)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if running.Phase != TaskRunning {
		t.Fatalf("手工强释槽不得改任务相位：%q", running.Phase)
	}

	again, err := db.ReclaimSlotManually(ctx, node.ID, 0, Now()+2)
	if err != nil {
		t.Fatalf("重复回收必须幂等: %v", err)
	}
	if again.Released || again.Reaped {
		t.Fatalf("空槽的重复回收 = %+v，want 两个 false", again)
	}
}

func TestReclaimSlotManuallyNotFound(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	node := v4Node(t, db, "n-reclaim-miss", 1)

	if _, err := db.ReclaimSlotManually(ctx, "node_missing", 0, Now()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("节点不存在 = %v，want ErrNotFound", err)
	}
	if _, err := db.ReclaimSlotManually(ctx, node.ID, 7, Now()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("槽位不存在 = %v，want ErrNotFound", err)
	}
	if _, err := db.ReclaimSlotManually(ctx, node.ID, -1, Now()); err == nil {
		t.Fatal("负槽号必须被拒绝")
	}
}

func TestReclaimSlotManuallyClearsReservation(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	node := v4Node(t, db, "n-reclaim-resv", 1)
	if _, err := db.Exec(`UPDATE node_instances
	                         SET busy_task = ?, busy_attempt = ?, busy_assignment_id = ?,
	                             busy_expires_at = ?, updated_at = ?
	                       WHERE node_id = ? AND slot = 0`,
		"task_resv", 1, "asg_resv", Now()+30, Now(), node.ID); err != nil {
		t.Fatalf("造预约: %v", err)
	}
	res, err := db.ReclaimSlotManually(ctx, node.ID, 0, Now()+1)
	if err != nil {
		t.Fatalf("回收预约: %v", err)
	}
	if !res.Released || res.Reaped || res.TaskID != "task_resv" {
		t.Fatalf("预约回收结果 = %+v，want released 且不伪造 reaped", res)
	}
	if busy := v4BusySlots(t, db, node.ID); busy != 0 {
		t.Fatalf("预约清理后槽位仍被占用 busy=%d", busy)
	}
}
