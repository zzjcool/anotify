package runner

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
	t.Cleanup(func() { signalGroup(pgid, syscall.SIGKILL); _, _ = cmd.Process.Wait() })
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
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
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
	leader := exec.Command("sh", "-c", `trap "" TERM; sleep 600 & echo ok > "$1"; wait`, "sh", ready)
	leader.Env = []string{"PATH=/usr/bin:/bin"}
	leader.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := leader.Start(); err != nil {
		t.Fatalf("start leader: %v", err)
	}
	pgid := leader.Process.Pid
	t.Cleanup(func() { signalGroup(pgid, syscall.SIGKILL) })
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
	id := loaded.GroupIdentity()
	if id.Owned() {
		t.Fatal("前置：leader 已退出，不该再认领身份")
	}
	if !id.Reclaimable() || id != resultstore.GroupReclaimable {
		t.Fatalf("前置：组还活着且 pgid 未被复用，应判为 GroupReclaimable，实际 %v", id)
	}

	if err := h.r.Recover(); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	h.clk.Advance(recoveredResidueReclaimAfter + 5*time.Second)
	if !waitGroupGone(pgid, 60*time.Second, 20*time.Millisecond, nil, nil) {
		t.Fatal("期限到了却没回收 leader 已退出的残留进程组（#750）：槽位会无声泄漏")
	}
	h.waitUntil(t, "回收后释放槽位", func() bool { return !h.r.ActiveTasks()["orphan"] }, 10*time.Second)
}

// TestRecoverReclaimsResumePreCheckGroup 覆盖 #927 的崩溃窗口：节点在 resume 预检期间被 SIGKILL，
// 预检组不在 rec.PGID 那条账上，只能靠落盘的 preCheckPgid 认领；不认它这个组永久占 CPU（#797）。
// 号已被别人占用（boot_id 不符）时必须不 kill。
func TestRecoverReclaimsResumePreCheckGroup(t *testing.T) {
	h := newHarness(t)
	h.r.opts.TermGrace = 100 * time.Millisecond
	begin := func(taskID string, rec resultstore.Record) *resultstore.Attempt {
		t.Helper()
		base := resultstore.Record{
			TaskID: taskID, Node: "node-a", Attempt: 1, Capability: "echo",
			Digest: "sha256:aa", TTL: 0, Phase: "running",
			Slot: intPtr(0), LeaseID: "lease-" + taskID, CreatedAt: h.clk.Now(),
		}
		base.PreCheckPGID = rec.PreCheckPGID
		base.PreCheckBootID = rec.PreCheckBootID
		base.PreCheckStart = rec.PreCheckStart
		out, err := h.results.Begin(base)
		if err != nil {
			t.Fatalf("Begin(%s): %v", taskID, err)
		}
		return out
	}

	cmd, err := startSleepGroup(t, 60)
	if err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	pgid := cmd.Process.Pid
	t.Cleanup(func() { signalGroup(pgid, syscall.SIGKILL) })
	// 僵尸仍算在进程组里（kill(-pgid, 0) 成功），生产里它们早被 init 收走：这里由 Wait 收掉。
	exited := make(chan struct{})
	go func() { _, _ = cmd.Process.Wait(); close(exited) }()
	start, ok := resultstore.ProcStartTime(pgid)
	if !ok {
		t.Fatalf("ProcStartTime(%d) 读不到", pgid)
	}
	begin("precheck", resultstore.Record{PreCheckPGID: pgid, PreCheckBootID: resultstore.BootID(), PreCheckStart: start})

	foreign, err := startSleepGroup(t, 60)
	if err != nil {
		t.Fatalf("start foreign sleep: %v", err)
	}
	foreignPgid := foreign.Process.Pid
	t.Cleanup(func() { signalGroup(foreignPgid, syscall.SIGKILL); _, _ = foreign.Process.Wait() })
	begin("precheck-foreign", resultstore.Record{PreCheckPGID: foreignPgid, PreCheckBootID: "00000000-0000-0000-0000-000000000000"})

	if err := h.r.Recover(); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	select {
	case <-exited:
	case <-time.After(10 * time.Second):
		t.Fatal("重启恢复必须回收落盘的 resume 预检进程组（#927）：否则它永久占 CPU 且无凭据可查（#797）")
	}
	if !waitGroupGone(pgid, 10*time.Second, 20*time.Millisecond, nil, nil) {
		t.Fatal("预检进程组必须整组消失，不能只收掉 leader（#797）")
	}
	if !groupAlive(foreignPgid) {
		t.Fatal("boot_id 不符 = 号已被别人占用，绝不能 kill（#797）")
	}
}
