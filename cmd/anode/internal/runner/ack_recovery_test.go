package runner

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/zzjcool/anotify/cmd/anode/internal/resultstore"
	"github.com/zzjcool/anotify/internal/artifact"
	"github.com/zzjcool/anotify/internal/protocol"
)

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
	if err := h.results.MarkAckOwed(taskID, 1, true); err != nil {
		t.Fatalf("MarkAckOwed(%s): %v", taskID, err)
	}
	return rec
}

func isReapedAck(frame any, taskID string, attempt int, leaseID string, slot int) bool {
	ack, ok := frame.(*protocol.CancelAckFrame)
	return ok && ack.TaskID == taskID && ack.Attempt == attempt && ack.LeaseID == leaseID &&
		ack.Slot != nil && *ack.Slot == slot && ack.ProcessGroupReaped
}

func countCancelAcks(frames []any) int {
	n := 0
	for _, f := range frames {
		if _, ok := f.(*protocol.CancelAckFrame); ok {
			n++
		}
	}
	return n
}

func TestRecoverResendsPersistedAckWithoutOccupyingSlot(t *testing.T) {
	h := newHarness(t)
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

	if pending, err := h.results.PendingAckRecords(); err != nil || len(pending) != 0 {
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

func TestOfflineAckStaysUndeliveredAndGCProtectedUntilResent(t *testing.T) {
	h := newHarness(t)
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

func TestDrainAckPersistsDeliveryMark(t *testing.T) {
	h := newHarness(t)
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
	if pending, err := h.results.PendingAckRecords(); err != nil || len(pending) != 0 {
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

func TestNormalSuccessOwesNoAck(t *testing.T) {
	h := newHarness(t)
	a, digest := h.artifact(func(a *artifact.Artifact) {
		a.Spec.Run.Files["run.sh"] = "#!/bin/sh\necho ok\n"
		a.Spec.Lifecycle.ResultTTLSec = intPtr(30) // 非零 TTL：0 是「永不按时间删」，那样测不出 GC 回归
	})
	h.dispatch("t1", 1, a, digest)
	h.waitFrame(t, func(any) bool { return hasAccept(h.sender.snapshot(), "t1") }, 2*time.Second)
	h.grant("t1", 1, "lease-1", "token-1")
	res := h.waitFrame(t, func(f any) bool {
		r, ok := f.(*protocol.TaskResultFrame)
		return ok && r.TaskID == "t1" && r.Attempt == 1
	}, 5*time.Second).(*protocol.TaskResultFrame)
	if res.Phase != protocol.TaskPhaseSucceeded {
		t.Fatalf("脚本应成功：%+v", res)
	}

	pending, err := h.results.PendingAckRecords()
	if err != nil {
		t.Fatalf("PendingAckRecords: %v", err)
	}
	if len(pending) != 0 {
		t.Fatalf("正常成功不欠回执，却被当成待补发：%+v", pending)
	}

	before := countCancelAcks(h.sender.snapshot())
	if err := h.r.Recover(); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	h.r.SessionUp()
	if after := countCancelAcks(h.sender.snapshot()); after != before {
		t.Fatalf("重启后给已完成任务补发了 cancel.ack：%d → %d", before, after)
	}

	removed, errs := h.results.Collect(h.clk.Now().Add(1000*time.Hour), h.r.ActiveTasks())
	for _, err := range errs {
		t.Fatalf("Collect: %v", err)
	}
	if len(removed) == 0 {
		t.Fatal("正常完成的结果目录必须能按 TTL 回收（否则长跑节点无限涨盘）")
	}
}

func TestRecoverReapedLegacyRecordStaysUndeliveredOnDisk(t *testing.T) {
	h := newHarness(t)
	h.r.SetSender(nil) // 生产顺序：Recover 在 WS 首次连接之前
	const deadPGID = 999999
	if groupAlive(deadPGID) {
		t.Skipf("pid %d 竟然活着，换个死 pid 再来", deadPGID)
	}
	slot := 0
	if _, err := h.results.Begin(resultstore.Record{
		TaskID: "crash-legacy", Node: "node-a", Attempt: 1, Capability: "echo", Digest: "sha256:aa",
		TTL: 1, Phase: "running", Slot: &slot, LeaseID: "lease-legacy", PGID: deadPGID,
		CreatedAt: h.clk.Now().Add(-time.Hour), Manifest: []resultstore.Manifest{},
	}); err != nil {
		t.Fatalf("Begin: %v", err)
	}

	if err := h.r.Recover(); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	pending, err := h.results.PendingAckRecords()
	if err != nil {
		t.Fatalf("PendingAckRecords: %v", err)
	}
	if len(pending) != 1 || pending[0].TaskID != "crash-legacy" || pending[0].AckSent {
		t.Fatalf("还没发出去的回执必须留在盘上等下次补发：%+v", pending)
	}
	reopened := resultstore.New(h.results.Root, h.workRoot) // 下一个进程（重启）也看得见这条欠账
	if again, err := reopened.PendingAckRecords(); err != nil || len(again) != 1 {
		t.Fatalf("重启后必须还能读到这条欠账：%+v err=%v", again, err)
	}

	h.r.SessionUp() // 还没有发送器：发不出去，欠账仍在
	if still, err := h.results.PendingAckRecords(); err != nil || len(still) != 1 {
		t.Fatalf("没有发送器时不许把回执标成已送达：%+v err=%v", still, err)
	}

	h.r.SetSender(h.sender)
	h.r.SessionUp()
	h.waitFrame(t, func(f any) bool {
		return isReapedAck(f, "crash-legacy", 1, "lease-legacy", slot)
	}, 2*time.Second)
	if after, err := h.results.PendingAckRecords(); err != nil || len(after) != 0 {
		t.Fatalf("真正发出去之后才能清账：%+v err=%v", after, err)
	}
}

func persistedResultRecord(t *testing.T, h *harness, taskID, leaseID string, slot, ttl int, frame *protocol.TaskResultFrame) *resultstore.Attempt {
	t.Helper()
	rec, err := h.results.Begin(resultstore.Record{
		TaskID: taskID, Node: "node-a", Attempt: 1, Capability: "echo", Digest: "sha256:aa",
		TTL: ttl, Phase: "running", Slot: &slot, LeaseID: leaseID,
		CreatedAt: h.clk.Now(), Manifest: []resultstore.Manifest{},
	})
	if err != nil {
		t.Fatalf("Begin(%s): %v", taskID, err)
	}
	if err := rec.MarkReaped(true); err != nil {
		t.Fatalf("MarkReaped(%s): %v", taskID, err)
	}
	if err := rec.FinishResult(string(protocol.TaskPhaseSucceeded), nil, h.clk.Now(), frame); err != nil {
		t.Fatalf("FinishResult(%s): %v", taskID, err)
	}
	return rec
}

func succeededResult(taskID, leaseID string, h *harness) *protocol.TaskResultFrame {
	zero := 0
	return &protocol.TaskResultFrame{
		Type: protocol.FrameTaskResult, TaskID: taskID, Attempt: 1, Node: "node-a",
		LeaseID: leaseID, Phase: protocol.TaskPhaseSucceeded, ExitCode: &zero,
		Result:    protocol.TaskResult{Summary: "echo v1 执行成功（退出码 0）", Artifacts: []protocol.TaskArtifact{}},
		StartedAt: h.clk.Now(), FinishedAt: h.clk.Now().Add(2*time.Second + 7*time.Nanosecond),
	}
}

func frameJSON(t *testing.T, f *protocol.TaskResultFrame) string {
	t.Helper()
	raw, err := json.Marshal(f)
	if err != nil {
		t.Fatalf("marshal result frame: %v", err)
	}
	return string(raw)
}

// 已算出但没拿到 result.ack 的结果跨重启不能丢：恢复只补发事实，不占物理槽位、不重跑。
func TestRecoverReplaysPersistedResultWithoutHoldingSlot(t *testing.T) {
	h := newHarness(t)
	h.r.SetSender(nil) // 生产顺序：Recover 在第一次 WS 连接之前
	frame := succeededResult("done", "lease-done", h)
	rec := persistedResultRecord(t, h, "done", "lease-done", 0, 60, frame)

	if err := h.r.Recover(); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if len(h.sender.snapshot()) != 0 {
		t.Fatal("恢复装载不应直接发帧（等连接建立后由 SessionUp 补发）")
	}
	if h.r.pendingResultCount() != 1 {
		t.Fatalf("未确认的结果没有恢复到待发队列：%d", h.r.pendingResultCount())
	}
	if h.r.ActiveTasks()["done"] {
		t.Fatal("未确认的结果不是物理占用，不该占槽")
	}
	for _, inst := range h.r.Instances() {
		if inst.Busy != nil && *inst.Busy {
			t.Fatalf("恢复后不应申报 busy：%+v", inst)
		}
	}

	h.r.SetSender(h.sender)
	h.r.SessionUp()
	sent := findResult(h.sender.snapshot(), "done", 1)
	if sent == nil {
		t.Fatal("重连后没有补发已算出的结果")
	}
	if frameJSON(t, sent) != frameJSON(t, frame) {
		t.Fatalf("补发必须原样重放同一份事实：\nwant %s\ngot  %s", frameJSON(t, frame), frameJSON(t, sent))
	}
	h.waitUntil(t, "ack cleared the recovered fact", func() bool { return h.r.pendingResultCount() == 0 }, testWaitLimit)
	if pending, err := h.results.PendingResultAckRecords(); err != nil || len(pending) != 0 {
		t.Fatalf("确认之后盘上不再欠账：%v %d", err, len(pending))
	}

	removed, errs := h.results.Collect(h.clk.Now().Add(48*time.Hour), h.r.ActiveTasks())
	for _, err := range errs {
		t.Fatalf("Collect: %v", err)
	}
	if len(removed) != 1 || removed[0] != rec.Dir() {
		t.Fatalf("确认之后按 TTL 正常回收：%+v", removed)
	}
}

// 中枢静默不 ACK 时等待要有上界：到点释放槽位，但事实留在盘上等下一次补发。
func TestResultAckWaitReleasesSlotAndKeepsDurableFact(t *testing.T) {
	h := newHarness(t)
	h.sender.onResult = nil
	h.r.opts.ResultAckWait = 5 * time.Second
	a, digest := h.artifact(nil)
	h.dispatch("wait", 1, a, digest)
	h.grant("wait", 1, "lease-wait", "token-wait")
	h.waitUntil(t, "result awaiting ACK", func() bool { return h.r.pendingResultCount() == 1 }, testWaitLimit)
	if !h.r.ActiveTasks()["wait"] {
		t.Fatal("确认之前的结果仍持有槽位（失败要能被看见）")
	}

	h.clk.Advance(6 * time.Second)
	h.waitUntil(t, "bounded wait released the slot", func() bool { return !h.r.ActiveTasks()["wait"] }, testWaitLimit)
	if h.r.pendingResultCount() != 1 {
		t.Fatalf("释放槽位不能丢掉已算出的结果：%d", h.r.pendingResultCount())
	}
	pending, err := h.results.PendingResultAckRecords()
	if err != nil || len(pending) != 1 {
		t.Fatalf("盘上仍应欠这条结果：%v %d", err, len(pending))
	}

	before := len(h.sender.snapshot())
	h.sender.mu.Lock()
	h.sender.onResult = func(result *protocol.TaskResultFrame) {
		h.r.HandleResultAck(&protocol.ResultAckFrame{Type: protocol.FrameResultAck, TaskID: result.TaskID, Attempt: result.Attempt, Accepted: true})
	}
	h.sender.mu.Unlock()
	h.r.SessionUp()
	if findResult(h.sender.snapshot()[before:], "wait", 1) == nil {
		t.Fatal("重连后应补发挂着的结果")
	}
	h.waitUntil(t, "ack cleared the durable fact", func() bool {
		pending, err := h.results.PendingResultAckRecords()
		return err == nil && len(pending) == 0
	}, testWaitLimit)
}

// 补发不能无限循环：中枢一直不回 result.ack 时，有限次之后放弃这条事实。
func TestDetachedResultReplayIsBounded(t *testing.T) {
	h := newHarness(t)
	h.sender.onResult = nil
	frame := succeededResult("stale", "lease-stale", h)
	persistedResultRecord(t, h, "stale", "lease-stale", 0, 60, frame)
	if err := h.r.Recover(); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	for i := 0; i < resultReplayLimit; i++ {
		before := len(h.sender.snapshot())
		h.r.SessionUp()
		if findResult(h.sender.snapshot()[before:], "stale", 1) == nil {
			t.Fatalf("第 %d 次补发没有发出结果", i+1)
		}
	}
	before := len(h.sender.snapshot())
	h.r.SessionUp()
	if findResult(h.sender.snapshot()[before:], "stale", 1) != nil {
		t.Fatal("重发上限之后不应再发")
	}
	if h.r.pendingResultCount() != 0 {
		t.Fatalf("放弃的事实要从待发队列移除：%d", h.r.pendingResultCount())
	}
	if pending, err := h.results.PendingResultAckRecords(); err != nil || len(pending) != 0 {
		t.Fatalf("放弃的事实不该留在盘上欠账：%v %d", err, len(pending))
	}
}
