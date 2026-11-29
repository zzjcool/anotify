package runner

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/zzjcool/anotify/cmd/anode/internal/resultstore"
)

func TestRecoverReclaimsTerminalResidueAfterDeadline(t *testing.T) {
	h := newHarness(t)
	rec, err := h.results.Begin(resultstore.Record{
		TaskID: "residue", Node: "node-a", Attempt: 1, Capability: "echo",
		Digest: "sha256:aa", TTL: 0, Phase: "failed",
		Slot: intPtr(0), LeaseID: "lease-residue", CreatedAt: h.clk.Now(),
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

	select {
	case <-exited:
		t.Fatal("期限未到就把进程组杀了：running/residue 的宽限期没有生效")
	case <-time.After(500 * time.Millisecond):
	}
	if !groupAlive(pgid) {
		t.Fatal("期限未到前不该动进程组")
	}
	h.clk.Advance(recoveredResidueReclaimAfter + 5*time.Second)
	select {
	case <-exited:
	case <-time.After(20 * time.Second):
		t.Fatal("期限到了却没有回收残留在占槽的进程组（#750）")
	}
	h.waitUntil(t, "回收后释放槽位", func() bool { return !h.r.ActiveTasks()["residue"] }, 10*time.Second)
}

func TestRecoveredReclaimDeadlineSeparatesRunningFromResidue(t *testing.T) {
	running := resultstore.Record{Phase: "running"}
	terminal := resultstore.Record{Phase: "failed"}
	if got := recoveredReclaimDeadline(running); got != recoveredRunningReclaimAfter {
		t.Fatalf("running 记录的期限 = %v, want %v", got, recoveredRunningReclaimAfter)
	}
	if got := recoveredReclaimDeadline(terminal); got != recoveredResidueReclaimAfter {
		t.Fatalf("终态记录的期限 = %v, want %v", got, recoveredResidueReclaimAfter)
	}
	if recoveredRunningReclaimAfter <= recoveredResidueReclaimAfter {
		t.Fatal("running 的宽限必须严格长于终态残留，否则重启会杀掉可能还有价值的活")
	}
}

// TestRecoveredReclaimKillsGroupAfterLeaderExits 覆盖 #797 review 的分支：期限到了、leader
// 已退出、组里还有忽略 TERM 的子进程。组不空时 pgid 不复用，按 OwnsProcessGroup 判会永久漏槽。
func TestRecoveredReclaimKillsGroupAfterLeaderExits(t *testing.T) {
	h := newHarness(t)
	h.r.opts.TermGrace = 300 * time.Millisecond
	rec, err := h.results.Begin(resultstore.Record{
		TaskID: "orphan", Node: "node-a", Attempt: 1, Capability: "echo",
		Digest: "sha256:aa", TTL: 0, Phase: "failed",
		Slot: intPtr(0), LeaseID: "lease-orphan", CreatedAt: h.clk.Now(),
	})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	ready := filepath.Join(t.TempDir(), "ready")
	leader := exec.Command("sh", "-c", `trap "" TERM; sleep 60 & echo ok > "$1"; wait`, "sh", ready)
	leader.Env = []string{"PATH=/usr/bin:/bin"}
	leader.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := leader.Start(); err != nil {
		t.Fatalf("start leader: %v", err)
	}
	pgid := leader.Process.Pid
	t.Cleanup(func() { _ = syscall.Kill(-pgid, syscall.SIGKILL) })
	if err := rec.SetPGID(pgid); err != nil {
		t.Fatalf("SetPGID: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if !time.Now().Before(deadline) {
			t.Fatal("前置：子进程没有起来")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := syscall.Kill(pgid, syscall.SIGKILL); err != nil {
		t.Fatalf("kill leader: %v", err)
	}
	_, _ = leader.Process.Wait()
	if !groupAlive(pgid) {
		t.Fatal("前置：子进程应仍在组里占着这个 pgid")
	}
	loaded := rec.Record()
	if loaded.OwnsProcessGroup() {
		t.Fatal("前置：leader 已退出，不该再认领身份")
	}
	if !loaded.ReclaimableGroup() {
		t.Fatal("前置：组还活着且 pgid 未被复用，应判为可回收")
	}

	if err := h.r.Recover(); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	h.clk.Advance(recoveredResidueReclaimAfter + 5*time.Second)
	if !waitGroupGone(pgid, 20*time.Second, 20*time.Millisecond, nil) {
		t.Fatal("期限到了却没回收 leader 已退出的残留进程组（#750）：槽位会无声泄漏")
	}
	h.waitUntil(t, "回收后释放槽位", func() bool { return !h.r.ActiveTasks()["orphan"] }, 10*time.Second)
}
