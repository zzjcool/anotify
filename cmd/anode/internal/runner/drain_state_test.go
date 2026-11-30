package runner

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/zzjcool/anotify/cmd/anode/internal/resultstore"
	"github.com/zzjcool/anotify/internal/artifact"
	"github.com/zzjcool/anotify/internal/protocol"
)

func TestCancelDrainResumesDispatch(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	h.r.Drain(ctx)
	if !h.r.Draining() {
		t.Fatal("Drain 之后必须处于 draining")
	}
	h.r.CancelDrain("升级替换失败")

	if h.r.Draining() {
		t.Fatal("CancelDrain 之后必须恢复接单，否则节点「假在线真罢工」（#795）")
	}
	a, digest := h.artifact(nil)
	h.dispatch("after-cancel", 1, a, digest)
	if slot, _ := h.acceptFor("after-cancel", 1); slot == nil {
		t.Fatal("恢复接单后 dispatch 必须重新预留真实槽位（#795）")
	}
}

func TestCancelDrainKeepsClosedNodeDraining(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	h.r.Drain(ctx)
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer closeCancel()
	h.r.Close(closeCtx)
	h.r.CancelDrain("退出中不该恢复")

	if !h.r.Draining() {
		t.Fatal("正在退出的节点不能恢复接单：进程马上消失，接了也是白接")
	}
}

func TestDrainReportsUnreapedRunningAttempt(t *testing.T) {
	h := newHarness(t)
	var mu sync.Mutex
	var logs []string
	h.r.opts.Logf = func(format string, args ...any) {
		mu.Lock()
		logs = append(logs, fmt.Sprintf(format, args...))
		mu.Unlock()
	}

	const taskID, leaseID = "stuck", "lease-stuck"
	att := newAttempt(h.r, &reservation{
		taskID: taskID, assignmentID: "assign-stuck", namespace: "default", slot: 0,
		art: &artifact.Artifact{Metadata: artifact.Metadata{Name: "echo"}},
	}, &protocol.LeaseGrantFrame{Attempt: 1, LeaseID: leaseID, AttemptToken: "token-stuck"})
	t.Cleanup(att.cancelUpload)
	att.done = make(chan struct{})
	h.r.mu.Lock()
	entry := h.r.ensureSlotLocked(0)
	entry.taskID, entry.attempt, entry.leaseID, entry.running = taskID, 1, leaseID, true
	h.r.running[taskID] = att
	h.r.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	h.r.Drain(ctx)

	mu.Lock()
	joined := strings.Join(logs, "\n")
	mu.Unlock()
	if !strings.Contains(joined, "drain 未完成") || !strings.Contains(joined, taskID+"#1") {
		t.Fatalf("drain 超时必须显式列出未退出的 (task, attempt, pgid)，实际日志：\n%s", joined)
	}
	close(att.done)
}

func TestDrainReapsRecoveredGroupOnShutdown(t *testing.T) {
	h := newHarness(t)
	const taskID, leaseID = "rec-drain", "lease-rec-drain"
	rec, err := h.results.Begin(resultstore.Record{
		TaskID: taskID, Node: "node-a", Attempt: 1, Capability: "echo", Digest: "sha256:aa",
		TTL: 0, Phase: "failed", Slot: intPtr(0), LeaseID: leaseID, CreatedAt: h.clk.Now(),
	})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	cmd, err := startSleepGroup(t, 60)
	if err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	pgid := cmd.Process.Pid
	t.Cleanup(func() { _ = syscall.Kill(-pgid, syscall.SIGKILL); _, _ = cmd.Process.Wait() })
	if err := rec.SetPGID(pgid); err != nil {
		t.Fatalf("SetPGID: %v", err)
	}
	if err := h.r.Recover(); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	exited := make(chan struct{})
	go func() { _, _ = cmd.Process.Wait(); close(exited) }()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	h.r.Drain(ctx)

	select {
	case <-exited:
	case <-time.After(15 * time.Second):
		t.Fatal("停服 Drain 必须回收 recovering 里的残留进程组（#795），不能留给 systemd SIGKILL")
	}
	if groupAlive(pgid) {
		t.Fatalf("Drain 返回时进程组 %d 必须真的消失", pgid)
	}
	h.waitFrame(t, func(f any) bool { return isReapedAck(f, taskID, 1, leaseID, 0) }, 5*time.Second)
	h.waitUntil(t, "回收后释放槽位", func() bool { return !h.r.ActiveTasks()[taskID] }, 10*time.Second)
}

func addDrainRunningAttempt(t *testing.T, h *harness, taskID string, slot int, finished bool) *Attempt {
	t.Helper()
	leaseID := "lease-" + taskID
	att := newAttempt(h.r, &reservation{
		taskID: taskID, assignmentID: "assign-" + taskID, namespace: "default", slot: slot,
		art: &artifact.Artifact{Metadata: artifact.Metadata{Name: "echo"}},
	}, &protocol.LeaseGrantFrame{Attempt: 1, LeaseID: leaseID, AttemptToken: "token-" + taskID})
	t.Cleanup(att.cancelUpload)
	att.done = make(chan struct{})
	h.r.mu.Lock()
	entry := h.r.ensureSlotLocked(slot)
	entry.taskID, entry.attempt, entry.leaseID, entry.running = taskID, 1, leaseID, true
	h.r.running[taskID] = att
	h.r.mu.Unlock()
	if finished {
		close(att.done)
	}
	return att
}

// ctx 已到期时 done 与 ctx.Done 同时 ready，select 会随机选；已收尾的 attempt 不能
// 被列成未回收，也不能漏发它的 processGroupReaped ack（#795 review）。
func TestDrainExpiredCtxKeepsFinishedAttemptsReaped(t *testing.T) {
	const rounds = 40
	for round := 0; round < rounds; round++ {
		h := newHarness(t)
		var mu sync.Mutex
		var logs []string
		h.r.opts.Logf = func(format string, args ...any) {
			mu.Lock()
			logs = append(logs, fmt.Sprintf(format, args...))
			mu.Unlock()
		}

		for i := 0; i < 3; i++ {
			addDrainRunningAttempt(t, h, fmt.Sprintf("done-%d", i), i, true)
		}
		stuck := addDrainRunningAttempt(t, h, "stuck", 3, false)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		h.r.Drain(ctx)
		close(stuck.done) // 让 harness 的收尾 Drain 不再等它，否则每轮白等 2s

		mu.Lock()
		joined := strings.Join(logs, "\n")
		mu.Unlock()
		for i := 0; i < 3; i++ {
			taskID := fmt.Sprintf("done-%d", i)
			leaseID := "lease-" + taskID
			if strings.Contains(joined, taskID+"#1") {
				t.Fatalf("轮 %d：已收尾的 %s 被谎报成未回收：\n%s", round, taskID, joined)
			}
			if h.sender.find(func(f any) bool { return isReapedAck(f, taskID, 1, leaseID, i) }) == nil {
				t.Fatalf("轮 %d：已收尾的 %s 必须发出 processGroupReaped ack（否则中枢槽位不释放）", round, taskID)
			}
		}
		if !strings.Contains(joined, "stuck#1") {
			t.Fatalf("轮 %d：真正卡住的 attempt 必须被列出：\n%s", round, joined)
		}
	}
}

// Close 不能为「SIGKILL 后仍未消失」的历史组空等：观察者只在 recoveryStop 关闭时退出，
// 先等 wg 再关会让停服白烧满 closeCtx，而那 10s 不产生任何新结论（#795 review）。
func TestCloseDoesNotWaitForLingeringRecoveredGroup(t *testing.T) {
	h := newHarness(t)
	const taskID, leaseID = "rec-close", "lease-rec-close"
	rec, err := h.results.Begin(resultstore.Record{
		TaskID: taskID, Node: "node-a", Attempt: 1, Capability: "echo", Digest: "sha256:aa",
		TTL: 0, Phase: "failed", Slot: intPtr(0), LeaseID: leaseID, CreatedAt: h.clk.Now(),
	})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	cmd, err := startSleepGroup(t, 60)
	if err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	pgid := cmd.Process.Pid
	t.Cleanup(func() { _ = syscall.Kill(-pgid, syscall.SIGKILL); _, _ = cmd.Process.Wait() })
	if err := rec.SetPGID(pgid); err != nil {
		t.Fatalf("SetPGID: %v", err)
	}
	if err := h.r.Recover(); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if !groupAlive(pgid) {
		t.Fatalf("前提：残留进程组 %d 应当还活着", pgid)
	}

	closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer closeCancel()
	start := time.Now()
	h.r.Close(closeCtx)
	elapsed := time.Since(start)

	if elapsed > 500*time.Millisecond {
		t.Fatalf("Close 不该等历史残留观察者（#795 review）：耗时 %s，closeCtx 预算 2s", elapsed)
	}
	if !h.r.ActiveTasks()[taskID] {
		t.Fatalf("未确认回收的 %s 不能假释放槽位：重启前它仍占着物理槽位", taskID)
	}
}

// Drain 已判定「SIGKILL 后仍未消失」的 recovered 组不能谎报 reaped：这里用已退出但未 reap 的
// 僵尸进程组做替身（SIGKILL 对它无效），断言日志列出 (task,attempt,pgid)、没有 reaped ack、
// 槽位仍被占用（#795 review）。
func TestDrainReportsUnreapedRecoveredGroup(t *testing.T) {
	h := newHarness(t)
	var mu sync.Mutex
	var logs []string
	h.r.opts.Logf = func(format string, args ...any) {
		mu.Lock()
		logs = append(logs, fmt.Sprintf(format, args...))
		mu.Unlock()
	}

	const taskID, leaseID = "rec-stuck", "lease-rec-stuck"
	rec, err := h.results.Begin(resultstore.Record{
		TaskID: taskID, Node: "node-a", Attempt: 1, Capability: "echo", Digest: "sha256:aa",
		TTL: 0, Phase: "running", Slot: intPtr(0), LeaseID: leaseID, CreatedAt: h.clk.Now(),
	})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	cmd, err := startSleepGroup(t, 0)
	if err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	pgid := cmd.Process.Pid
	t.Cleanup(func() { _, _ = cmd.Process.Wait() })
	if err := rec.SetPGID(pgid); err != nil {
		t.Fatalf("SetPGID: %v", err)
	}
	if err := h.r.Recover(); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if !groupAlive(pgid) {
		t.Fatalf("前提：未 reap 的僵尸进程组 %d 应当仍存活", pgid)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	h.r.Drain(ctx)

	mu.Lock()
	joined := strings.Join(logs, "\n")
	mu.Unlock()
	want := fmt.Sprintf("%s#1 pgid=%d", taskID, pgid)
	if !strings.Contains(joined, "drain 未完成") || !strings.Contains(joined, want) {
		t.Fatalf("drain 未确认必须列出 (task,attempt,pgid)=%s，实际日志：\n%s", want, joined)
	}
	for _, f := range h.sender.snapshot() {
		if ack, ok := f.(*protocol.CancelAckFrame); ok && ack.TaskID == taskID && ack.ProcessGroupReaped {
			t.Fatalf("未确认回收的进程组不能上报 reaped=true（中枢会提前释放物理槽位）：%+v", ack)
		}
	}
	if !h.r.ActiveTasks()[taskID] {
		t.Fatalf("未确认回收的 %s 必须继续占着物理槽位", taskID)
	}
}

func TestCancelDrainKeepsTerminatingNodeDraining(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	h.r.MarkTerminating()
	h.r.Drain(ctx)
	h.r.CancelDrain("停服收尾窗口里不该恢复")

	if !h.r.Draining() {
		t.Fatal("已进入停服收尾的节点不能恢复接单：closed 要等 Close，窗口最长 35s（#795 review）")
	}
}
