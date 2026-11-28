package runner

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/zzjcool/anotify/cmd/anode/internal/resultstore"
	"github.com/zzjcool/anotify/internal/artifact"
	"github.com/zzjcool/anotify/internal/protocol"
)

// ensureAckWatermark 模拟「早就升级过」：水位先于被测记录存在，否则首个水位会把它封存。
func ensureAckWatermark(t *testing.T, h *harness) time.Time {
	t.Helper()
	watermark, err := h.results.EnsureAckWatermark(h.clk.Now())
	if err != nil {
		t.Fatalf("EnsureAckWatermark: %v", err)
	}
	return watermark
}

func beginReapedRecord(t *testing.T, h *harness, taskID, leaseID string, slot, ttl int) *resultstore.Attempt {
	t.Helper()
	rec, err := h.results.Begin(resultstore.Record{
		TaskID: taskID, Node: "node-a", Attempt: 1, Capability: "echo", Digest: "sha256:aa",
		TTL: ttl, Phase: "cancelled", Slot: &slot, LeaseID: leaseID,
		CreatedAt: h.clk.Now(), FinishedAt: h.clk.Now(),
		Manifest: []resultstore.Manifest{},
	})
	if err != nil {
		t.Fatalf("Begin(%s): %v", taskID, err)
	}
	if err := rec.MarkReaped(true); err != nil {
		t.Fatalf("MarkReaped(%s): %v", taskID, err)
	}
	return rec
}

func isReapedAck(frame any, taskID string, attempt int, leaseID string, slot int) bool {
	ack, ok := frame.(*protocol.CancelAckFrame)
	return ok && ack.TaskID == taskID && ack.Attempt == attempt && ack.LeaseID == leaseID &&
		ack.Slot != nil && *ack.Slot == slot && ack.ProcessGroupReaped
}

// #707：重启后补发未送达的 reaped 回执，且不把旧执行重新报成 busy。
func TestRecoverResendsPersistedAckWithoutOccupyingSlot(t *testing.T) {
	h := newHarness(t)
	watermark := ensureAckWatermark(t, h)
	rec := beginReapedRecord(t, h, "restart-ack", "lease-restart", 0, 60)

	if err := h.r.Recover(); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if frames := h.sender.snapshot(); len(frames) != 0 {
		t.Fatalf("恢复装载不应直接发帧：%+v", frames)
	}
	if active := h.r.ActiveTasks(); len(active) != 0 {
		t.Fatalf("补发事实不能登记成活动任务（会被 GC 与槽位账本当活在跑）：%+v", active)
	}
	for _, inst := range h.r.Instances() {
		if inst.Busy != nil && *inst.Busy {
			t.Fatalf("重启后不得把已回收的旧执行报成 busy：%+v", inst)
		}
	}

	h.r.SessionUp() // hello 之后补发同绑定的 reaped 回执
	ack := h.waitFrame(t, func(f any) bool {
		return isReapedAck(f, "restart-ack", 1, "lease-restart", 0)
	}, 2*time.Second).(*protocol.CancelAckFrame)
	if ack.Type != protocol.FrameCancelAck {
		t.Fatalf("补发帧类型不对：%+v", ack)
	}

	if pending, err := h.results.PendingAckRecords(watermark); err != nil || len(pending) != 0 {
		t.Fatalf("送达后不能再留在补发集：%+v err=%v", pending, err)
	}
	if _, errs := h.results.Collect(h.clk.Now().Add(48*time.Hour), h.r.ActiveTasks()); len(errs) != 0 {
		t.Fatalf("Collect: %v", errs)
	}
	if _, err := os.Stat(rec.Dir()); !os.IsNotExist(err) {
		t.Fatalf("过期且已送达的档案应已被 GC：%v", err)
	}

	before := len(h.sender.snapshot())
	h.r.SessionUp()
	if after := len(h.sender.snapshot()); after != before {
		t.Fatalf("已送达的回执被重复补发：%d → %d", before, after)
	}
}

// #707：中枢不可达时回执留在盘上（GC 不许删），恢复后重连补发并落送达标记。
func TestOfflineAckStaysUndeliveredAndGCProtectedUntilResent(t *testing.T) {
	h := newHarness(t)
	ensureAckWatermark(t, h)
	beginReapedRecord(t, h, "offline-ack", "lease-offline", 1, 1)

	h.sender.setOffline(true)
	if err := h.r.Recover(); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	h.r.SessionUp() // 离线：发不出去，事实留在内存表 + 盘上
	if len(h.sender.snapshot()) != 0 {
		t.Fatal("离线时不该有帧送达")
	}

	removed, errs := h.results.Collect(h.clk.Now().Add(2*time.Hour), h.r.ActiveTasks())
	for _, err := range errs {
		t.Fatalf("Collect: %v", err)
	}
	if len(removed) != 0 {
		t.Fatalf("回执未送达的记录不能被 GC：%+v", removed)
	}

	h.sender.setOffline(false)
	h.r.SessionUp()
	h.waitFrame(t, func(f any) bool {
		return isReapedAck(f, "offline-ack", 1, "lease-offline", 1)
	}, 2*time.Second)

	removed, errs = h.results.Collect(h.clk.Now().Add(2*time.Hour), h.r.ActiveTasks())
	for _, err := range errs {
		t.Fatalf("Collect: %v", err)
	}
	if len(removed) != 1 {
		t.Fatalf("送达后应按 TTL 正常回收：%+v", removed)
	}
}

// #707 现实路径：Drain 确认回收、socket 还活着时发出回执 → 送达标记必须落盘。
func TestDrainAckPersistsDeliveryMark(t *testing.T) {
	h := newHarness(t)
	watermark := ensureAckWatermark(t, h)
	const taskID, leaseID = "drain-ack", "lease-drain"
	slot := 0
	rec, err := h.results.Begin(resultstore.Record{
		TaskID: taskID, Node: "node-a", Attempt: 1, Capability: "echo", Digest: "sha256:aa",
		TTL: 1, Phase: "cancelled", Slot: &slot, LeaseID: leaseID,
		CreatedAt: h.clk.Now(), FinishedAt: h.clk.Now(), Manifest: []resultstore.Manifest{},
	})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	done := make(chan struct{})
	att := newAttempt(h.r, &reservation{
		taskID: taskID, assignmentID: "assignment-drain", namespace: "default", slot: slot,
		art: &artifact.Artifact{Metadata: artifact.Metadata{Name: "echo"}},
	}, &protocol.LeaseGrantFrame{Attempt: 1, LeaseID: leaseID, AttemptToken: "token-drain"})
	t.Cleanup(att.cancelUpload)
	att.record = rec         // 真实执行在 spawn 时挂上 attempt 档案，这里直接接同一份。
	att.setGroupReaped(true) // 进程组已确认回收：Drain 只读这个物理事实
	if err := rec.MarkReaped(true); err != nil {
		t.Fatalf("MarkReaped: %v", err)
	}
	close(done) // 真实路径由 run goroutine 的 defer 关闭
	att.done = done
	h.r.mu.Lock()
	entry := h.r.ensureSlotLocked(slot)
	entry.taskID, entry.attempt, entry.leaseID, entry.running = taskID, 1, leaseID, true
	h.r.running[taskID] = att
	h.r.tokens[att.token] = att
	h.r.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	h.r.Drain(ctx)
	h.r.finishAttempt(att) // 真实路径由 run goroutine 的 defer 收尾

	ack := h.waitFrame(t, func(f any) bool {
		return isReapedAck(f, taskID, 1, leaseID, slot)
	}, 2*time.Second).(*protocol.CancelAckFrame)
	if !ack.ProcessGroupReaped {
		t.Fatalf("Drain 必须上报已回收：%+v", ack)
	}
	if pending, err := h.results.PendingAckRecords(watermark); err != nil || len(pending) != 0 {
		t.Fatalf("Drain 已经发出去的回执不能留成待补发：%+v err=%v", pending, err)
	}
	removed, errs := h.results.Collect(h.clk.Now().Add(2*time.Hour), h.r.ActiveTasks())
	for _, err := range errs {
		t.Fatalf("Collect: %v", err)
	}
	if len(removed) != 1 {
		t.Fatalf("送达后应按 TTL 正常回收：%+v", removed)
	}
}
