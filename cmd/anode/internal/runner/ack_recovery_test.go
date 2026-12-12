package runner

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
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

	h.waitUntil(t, "这条 attempt 的 result.ack 记账已落盘", func() bool {
		owed, err := h.results.PendingResultAckRecords()
		return err == nil && len(owed) == 0
	}, testWaitLimit)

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
	h.waitUntil(t, "ack mark reached the meta file", func() bool {
		pending, err := h.results.PendingResultAckRecords()
		return err == nil && len(pending) == 0
	}, testWaitLimit)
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
	// 7s 而不是 5s：TermGrace（copy 宽限）也是 5s，按剩余时间认领定时器时要它唯一。
	h.r.opts.ResultAckWait = 7 * time.Second
	a, digest := h.artifact(nil)
	h.dispatch("wait", 1, a, digest)
	h.grant("wait", 1, "lease-wait", "token-wait")
	h.waitUntil(t, "result awaiting ACK", func() bool { return h.r.pendingResultCount() == 1 }, testWaitLimit)
	if !h.r.ActiveTasks()["wait"] {
		t.Fatal("确认之前的结果仍持有槽位（失败要能被看见）")
	}

	// 定时器武装后才推进：不赌「attempt goroutine 已经跑到 select」的 2ms 窗口。
	h.waitTimerArmed(t, "result.ack 等待上界", 7*time.Second, testWaitLimit)
	h.clk.Advance(7 * time.Second)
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

func readMeta(t *testing.T, dir string) resultstore.Record {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, resultstore.MetaFileName))
	if err != nil {
		t.Fatalf("读 meta：%v", err)
	}
	var rec resultstore.Record
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatalf("解 meta：%v", err)
	}
	return rec
}

func reapedGroup(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("true")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动真实进程组：%v", err)
	}
	pgid := cmd.Process.Pid
	_ = cmd.Wait()
	return pgid
}

// 回收复核不会把已确认的结果复活：confirmReap 写 meta 走读-改-写，不拿 attempt 的旧快照
// 整体覆盖（旧写法把 resultAckSent 冲回 false，于是 SessionUp 重发中枢已经确认的事实）。
// 这条用 att.record（ack 之前的内存快照）+ 真实已回收的进程组复现那个覆盖窗口，断言读的是磁盘。
func TestConfirmReapKeepsAckedResultOffTheWire(t *testing.T) {
	h := newHarness(t)
	h.sender.onResult = nil
	frame := succeededResult("acked", "lease-acked", h)
	rec := persistedResultRecord(t, h, "acked", "lease-acked", 0, 60, frame)
	if err := h.r.Recover(); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if h.r.pendingResultCount() != 1 {
		t.Fatalf("恢复后应挂着一条待确认结果：%d", h.r.pendingResultCount())
	}
	h.r.HandleResultAck(&protocol.ResultAckFrame{
		Type: protocol.FrameResultAck, TaskID: "acked", Attempt: 1, Accepted: true,
	})
	if h.r.pendingResultCount() != 0 {
		t.Fatalf("result.ack 之后不该还挂着结果：%d", h.r.pendingResultCount())
	}
	h.waitUntil(t, "ack mark reached the meta file", func() bool {
		pending, err := h.results.PendingResultAckRecords()
		return err == nil && len(pending) == 0
	}, testWaitLimit)

	att := &Attempt{
		r: h.r, taskID: "acked", attempt: 1, leaseID: "lease-acked", slot: 0,
		record: rec, art: &artifact.Artifact{Metadata: artifact.Metadata{Name: "echo"}},
	}
	att.setGroupReaped(true)
	h.r.confirmReap(att, reapedGroup(t))

	meta := readMeta(t, rec.Dir())
	if !meta.ResultAckSent || meta.ResultFrame == nil || !meta.Reaped {
		t.Fatalf("回收复核不能冲掉已确认的 result 事实：%+v", meta)
	}
	if pending, err := h.results.PendingResultAckRecords(); err != nil || len(pending) != 0 {
		t.Fatalf("已确认的事实不该重新欠账：%v %d", err, len(pending))
	}
	before := len(h.sender.snapshot())
	h.r.SessionUp()
	if findResult(h.sender.snapshot()[before:], "acked", 1) != nil {
		t.Fatal("已确认的结果不能在重连后再发一次")
	}
}

// 租约到点不代表中枢收到过：断网时本地租约先到点，盘上这份结果可能从未发出。#794 的病状就是
// 在这里删掉唯一副本；现在只摘执行绑定并宣告回收，交付交给有界补发与中枢的裁定。
func TestResultAckWaitKeepsFactWhenLeaseIsGone(t *testing.T) {
	h := newHarness(t)
	h.sender.onResult = nil
	a, digest := h.artifact(nil)
	h.dispatch("late", 1, a, digest)
	h.grant("late", 1, "lease-late", "token-late")
	h.waitUntil(t, "result awaiting ACK", func() bool { return h.r.pendingResultCount() == 1 }, testWaitLimit)

	// 默认 ResultAckWait=180s，租约窗口 60s：先到的是租约。
	h.clk.Advance(protocol.LeaseTTL + time.Second)
	h.waitUntil(t, "lease gone released the slot", func() bool { return !h.r.ActiveTasks()["late"] }, testWaitLimit)
	if h.r.pendingResultCount() != 1 {
		t.Fatalf("失租约不能丢掉唯一一份已完成结果：%d", h.r.pendingResultCount())
	}
	h.r.mu.Lock()
	p := h.r.pending[resultKey("late", 1)]
	h.r.mu.Unlock()
	if p == nil || p.att != nil {
		t.Fatalf("失租约后事实应摘掉执行绑定、继续补发：%+v", p)
	}
	if pending, err := h.results.PendingResultAckRecords(); err != nil || len(pending) != 1 {
		t.Fatalf("盘上欠账不能跟着租约一起消失：%v %d", err, len(pending))
	}
	ack := findCancelAck(h.sender.snapshot(), "late", 1)
	if ack == nil || !ack.ProcessGroupReaped {
		t.Fatalf("失租约要在同一个出口宣告进程组已回收：%+v", ack)
	}
	before := len(h.sender.snapshot())
	h.r.SessionUp()
	if findResult(h.sender.snapshot()[before:], "late", 1) == nil {
		t.Fatal("重连后应补发这份从未送达的事实")
	}
}

// 定时器到点时授权可能已经没了：上界只决定节点不再等，不决定销毁事实（与租约撤销同判据）。
func TestSettleResultAckKeepsFactWhenTimerFindsAuthorizationGone(t *testing.T) {
	h := newHarness(t)
	frame := succeededResult("expired", "lease-expired", h)
	rec := persistedResultRecord(t, h, "expired", "lease-expired", 0, 60, frame)
	att := &Attempt{
		r: h.r, taskID: "expired", attempt: 1, leaseID: "lease-expired", slot: 0,
		record: rec, art: &artifact.Artifact{Metadata: artifact.Metadata{Name: "echo"}}, groupReaped: true,
	}
	att.leaseOK = true
	att.deadline = h.clk.Now() // leaseLoop 还没来得及 revoke，但授权已经到点
	h.r.mu.Lock()
	h.r.pending[resultKey(att.taskID, att.attempt)] = &pendingResult{frame: frame, att: att}
	h.r.mu.Unlock()

	att.settleResultAck()

	if h.r.pendingResultCount() != 1 {
		t.Fatalf("授权已到点也不能丢事实：%d", h.r.pendingResultCount())
	}
	if pending, err := h.results.PendingResultAckRecords(); err != nil || len(pending) != 1 {
		t.Fatalf("授权已到点仍要留着盘上欠账：%v %d", err, len(pending))
	}
	if ack := findCancelAck(h.sender.snapshot(), att.taskID, att.attempt); ack == nil || !ack.ProcessGroupReaped {
		t.Fatalf("撤销/失租约的出口都必须补 reaped cancel.ack：%+v", ack)
	}
}

// 中枢已请求取消的任务不会再接受它的结果：detach 的 pending 与盘上欠账都要撤掉。
func TestCancelDiscardsDetachedResult(t *testing.T) {
	h := newHarness(t)
	frame := succeededResult("killed", "lease-killed", h)
	persistedResultRecord(t, h, "killed", "lease-killed", 0, 60, frame)
	if err := h.r.Recover(); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if h.r.pendingResultCount() != 1 {
		t.Fatalf("恢复后应挂着一条待确认结果：%d", h.r.pendingResultCount())
	}

	h.r.HandleCancel(&protocol.TaskCancelFrame{
		Type: protocol.FrameTaskCancel, TaskID: "killed", Attempt: 1,
		LeaseID: "lease-killed", Slot: intPtr(0), Reason: protocol.CancelReasonUser,
	})

	if h.r.pendingResultCount() != 0 {
		t.Fatalf("取消之后不该再挂着结果：%d", h.r.pendingResultCount())
	}
	h.waitUntil(t, "cancel cleared the durable fact", func() bool {
		pending, err := h.results.PendingResultAckRecords()
		return err == nil && len(pending) == 0
	}, testWaitLimit)
	before := len(h.sender.snapshot())
	h.r.SessionUp()
	if findResult(h.sender.snapshot()[before:], "killed", 1) != nil {
		t.Fatal("中枢已取消的任务不能再拿结果去撞")
	}
}

// 补发上限跨重启累计：只在内存里数，进程重启就把「有界」变成每轮白送 4 次。
func TestResultReplayBoundSurvivesRestart(t *testing.T) {
	h := newHarness(t)
	h.sender.onResult = nil
	frame := succeededResult("bound", "lease-bound", h)
	rec := persistedResultRecord(t, h, "bound", "lease-bound", 0, 60, frame)
	if err := h.r.Recover(); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	assertReplay := func(r *Runner, round int) {
		t.Helper()
		before := len(h.sender.snapshot())
		r.SessionUp()
		if findResult(h.sender.snapshot()[before:], "bound", 1) == nil {
			t.Fatalf("第 %d 次补发没有发出结果", round)
		}
	}
	assertReplay(h.r, 1)
	assertReplay(h.r, 2)
	if got := readMeta(t, rec.Dir()).ResultReplays; got != 2 {
		t.Fatalf("补发次数要落盘：%d", got)
	}

	opts := h.r.opts
	opts.Results = resultstore.New(h.results.Root, h.workRoot)
	r, err := New(opts)
	if err != nil {
		t.Fatalf("restart New: %v", err)
	}
	r.SetSender(h.sender)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		r.Close(ctx)
	})
	if err := r.Recover(); err != nil {
		t.Fatalf("restart Recover: %v", err)
	}
	if r.pendingResultCount() != 1 {
		t.Fatalf("重启后应继续补发同一份事实：%d", r.pendingResultCount())
	}
	assertReplay(r, 3)
	assertReplay(r, 4)
	before := len(h.sender.snapshot())
	r.SessionUp()
	if findResult(h.sender.snapshot()[before:], "bound", 1) != nil {
		t.Fatal("跨重启累计的上限用尽之后不应再发")
	}
	if r.pendingResultCount() != 0 {
		t.Fatalf("放弃的事实要从待发队列移除：%d", r.pendingResultCount())
	}
	if pending, err := h.results.PendingResultAckRecords(); err != nil || len(pending) != 0 {
		t.Fatalf("放弃的事实不该留在盘上欠账：%v %d", err, len(pending))
	}
}

// 只有真正写到传输层的那次才算一次补发：写边界判据拒尽（快照已失效）不消耗额度。
func TestStaleReplaySnapshotDoesNotConsumeBudget(t *testing.T) {
	h := newHarness(t)
	h.sender.onResult = nil
	frame := succeededResult("stale-snap", "lease-stale-snap", h)
	rec := persistedResultRecord(t, h, "stale-snap", "lease-stale-snap", 0, 60, frame)
	if err := h.r.Recover(); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	key := resultKey("stale-snap", 1)
	h.r.mu.Lock()
	p := h.r.pending[key]
	h.r.sendGeneration++ // 另一次 SessionUp 已把这一轮快照变成旧的
	gen := h.r.sendGeneration
	h.r.mu.Unlock()
	if p == nil {
		t.Fatal("恢复后应挂着一条待发事实")
	}
	before := len(h.sender.snapshot())
	if err := h.r.sendResultFrame(p, gen-1); err != nil {
		t.Fatalf("失效快照不应报错：%v", err)
	}
	if findResult(h.sender.snapshot()[before:], "stale-snap", 1) != nil {
		t.Fatal("守卫拒尽的快照不该真的发出去")
	}
	h.r.mu.Lock()
	replays := p.replays
	h.r.mu.Unlock()
	if replays != 0 {
		t.Fatalf("没发出去的快照不能吃掉额度：%d", replays)
	}
	if got := readMeta(t, rec.Dir()).ResultReplays; got != 0 {
		t.Fatalf("没发出去的快照不能落盘计数：%d", got)
	}
}

// New 的默认化要有断言：新用例都在 New 之后直接改 opts，默认值本身没人看。
func TestRunnerDefaultsResultWaitAndReplayBounds(t *testing.T) {
	h := newHarness(t)
	if h.r.opts.ResultAckWait != protocol.DefaultLeaseTTL {
		t.Fatalf("ResultAckWait 默认值 = %v，want %v", h.r.opts.ResultAckWait, protocol.DefaultLeaseTTL)
	}
	if h.r.opts.ResultResendWindow != DefaultResultResendWindow {
		t.Fatalf("ResultResendWindow 默认值 = %v", h.r.opts.ResultResendWindow)
	}
	if h.r.opts.ResultReplayLimit != DefaultResultReplayLimit {
		t.Fatalf("ResultReplayLimit 默认值 = %d", h.r.opts.ResultReplayLimit)
	}

	opts := h.r.opts
	opts.ResultAckWait = 3 * time.Second
	opts.ResultResendWindow = time.Second
	opts.ResultReplayLimit = 2
	r, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if r.opts.ResultAckWait != 3*time.Second || r.opts.ResultResendWindow != time.Second || r.opts.ResultReplayLimit != 2 {
		t.Fatalf("显式值不能被默认化覆盖：%+v", r.opts)
	}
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

	for i := 0; i < DefaultResultReplayLimit; i++ {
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

// 送不出去的事实不能无限补发：过了送达期限（与 GC 同一条界），内存与盘上一起收掉。
func TestDetachedResultPastDeliveryDeadlineIsDropped(t *testing.T) {
	h := newHarness(t)
	frame := succeededResult("stale", "lease-stale", h)
	old := h.clk.Now().Add(-resultstore.DefaultResultOwedMaxAge - time.Second)
	frame.StartedAt, frame.FinishedAt = old, old
	persistedResultRecord(t, h, "stale", "lease-stale", 0, 60, frame)
	if err := h.r.Recover(); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if h.r.pendingResultCount() != 1 {
		t.Fatalf("恢复后应挂着一条待确认结果：%d", h.r.pendingResultCount())
	}
	h.r.SessionUp()
	if findResult(h.sender.snapshot(), "stale", 1) != nil {
		t.Fatal("过了送达期限不该再补发")
	}
	if h.r.pendingResultCount() != 0 {
		t.Fatalf("过期的事实要从待发队列移除：%d", h.r.pendingResultCount())
	}
	if pending, err := h.results.PendingResultAckRecords(); err != nil || len(pending) != 0 {
		t.Fatalf("过期的事实不该留在盘上欠账：%v %d", err, len(pending))
	}
}

// 取消的租约与 pending 不匹配时内存与盘上都不许动：判据只能一套，否则重启后事实消失。
func TestCancelWithOtherLeaseKeepsPendingAndDurableFact(t *testing.T) {
	h := newHarness(t)
	frame := succeededResult("kept", "lease-kept", h)
	persistedResultRecord(t, h, "kept", "lease-kept", 0, 60, frame)
	if err := h.r.Recover(); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	h.r.HandleCancel(&protocol.TaskCancelFrame{
		Type: protocol.FrameTaskCancel, TaskID: "kept", Attempt: 1,
		LeaseID: "lease-other", Slot: intPtr(0), Reason: protocol.CancelReasonUser,
	})
	if h.r.pendingResultCount() != 1 {
		t.Fatalf("别的租约不能撤掉内存里这份事实：%d", h.r.pendingResultCount())
	}
	if pending, err := h.results.PendingResultAckRecords(); err != nil || len(pending) != 1 {
		t.Fatalf("别的租约不能撤掉盘上这份事实：%v %d", err, len(pending))
	}
}

// 本机没有这条事实的痕迹时取消不写盘：WS 读循环不为无关的取消读一次 meta，盘上事实交给送达期限收尾。
func TestCancelWithoutLocalTraceSkipsMetaWrite(t *testing.T) {
	h := newHarness(t)
	frame := succeededResult("elsewhere", "lease-elsewhere", h)
	persistedResultRecord(t, h, "elsewhere", "lease-elsewhere", 0, 60, frame)
	h.r.HandleCancel(&protocol.TaskCancelFrame{
		Type: protocol.FrameTaskCancel, TaskID: "elsewhere", Attempt: 1,
		LeaseID: "lease-elsewhere", Slot: intPtr(0), Reason: protocol.CancelReasonUser,
	})
	if h.r.pendingResultCount() != 0 {
		t.Fatalf("内存里本来就没有这条事实：%d", h.r.pendingResultCount())
	}
	if pending, err := h.results.PendingResultAckRecords(); err != nil || len(pending) != 1 {
		t.Fatalf("没有内存痕迹时不该盲写盘：%v %d", err, len(pending))
	}
}

// 断网时算出的结果在本地租约到点后仍要留在盘上，重连即补发（#794 的原始症状是这里删掉了唯一副本）。
func TestOfflineResultSurvivesLeaseExpiryAndReplaysAfterReconnect(t *testing.T) {
	h := newHarness(t)
	h.r.SetSender(nil)
	a, digest := h.artifact(nil)
	h.dispatch("offline", 1, a, digest)
	h.grant("offline", 1, "lease-offline", "token-offline")
	h.waitUntil(t, "result awaiting ACK", func() bool { return h.r.pendingResultCount() == 1 }, testWaitLimit)
	h.clk.Advance(protocol.LeaseTTL + time.Second)
	h.waitUntil(t, "lease gone released the slot", func() bool { return !h.r.ActiveTasks()["offline"] }, testWaitLimit)
	if pending, err := h.results.PendingResultAckRecords(); err != nil || len(pending) != 1 {
		t.Fatalf("断网时算出的结果不能随租约到期一起消失：%v %d", err, len(pending))
	}
	h.r.SetSender(h.sender)
	h.r.SessionUp()
	if findResult(h.sender.snapshot(), "offline", 1) == nil {
		t.Fatal("重连后应补发断网期间算出的结果")
	}
	h.waitUntil(t, "ack cleared the durable fact", func() bool {
		pending, err := h.results.PendingResultAckRecords()
		return err == nil && len(pending) == 0
	}, testWaitLimit)
}

// drain 是计划内重启，不是中枢取消：已算出的结果必须留着，重启后照样补发。
func TestDrainKeepsComputedResultForRestart(t *testing.T) {
	h := newHarness(t)
	h.sender.onResult = nil
	a, digest := h.artifact(nil)
	h.dispatch("drained", 1, a, digest)
	h.grant("drained", 1, "lease-drained", "token-drained")
	h.waitUntil(t, "result awaiting ACK", func() bool { return h.r.pendingResultCount() == 1 }, testWaitLimit)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	h.r.Drain(ctx)
	if h.r.ActiveTasks()["drained"] {
		t.Fatal("drain 必须释放槽位")
	}
	if h.r.pendingResultCount() != 1 {
		t.Fatalf("drain 不能丢掉已算出的结果：%d", h.r.pendingResultCount())
	}
	if pending, err := h.results.PendingResultAckRecords(); err != nil || len(pending) != 1 {
		t.Fatalf("drain 之后盘上仍应欠这条结果：%v %d", err, len(pending))
	}
}
