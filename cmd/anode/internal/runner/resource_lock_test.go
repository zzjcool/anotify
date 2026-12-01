package runner

import (
	"encoding/json"
	"syscall"
	"testing"
	"time"

	"github.com/zzjcool/anotify/cmd/anode/internal/resultstore"
	"github.com/zzjcool/anotify/internal/artifact"
	"github.com/zzjcool/anotify/internal/protocol"
)

func lockHarnessArtifact(h *harness, name, lockName string, mode artifact.LockMode) (*artifact.Artifact, string) {
	return lockHarnessArtifactVars(h, name, lockName, mode, "vars.SOURCE_ROOT")
}

func lockHarnessArtifactVars(h *harness, name, lockName string, mode artifact.LockMode,
	requires ...string) (*artifact.Artifact, string) {
	return h.artifact(func(a *artifact.Artifact) {
		a.Metadata.Name = name
		a.Spec.Requires.Values = requires
		a.Spec.Concurrency.Locks = []artifact.Lock{{Name: lockName, Mode: mode}}
	})
}

// TestDispatchRejectsConflictingResourceLock pins 节点侧第二道闸：同名写锁只能有一个
// 持有者，即使槽位与能力预算都还有余量也不能 accept（#808）。
func TestDispatchRejectsConflictingResourceLock(t *testing.T) {
	h := newHarness(t)
	implement, digest := lockHarnessArtifact(h, "echo", "repo:$(vars.SOURCE_ROOT)", artifact.LockExclusive)
	h.dispatch("t1", 1, implement, digest)
	h.waitFrame(t, func(any) bool { return hasAccept(h.sender.snapshot(), "t1") }, 2*time.Second)

	review, reviewDigest := lockHarnessArtifact(h, "review", "repo:$(vars.SOURCE_ROOT)", artifact.LockExclusive)
	h.dispatch("t2", 1, review, reviewDigest)
	rej := h.waitFrame(t, func(f any) bool {
		r, ok := f.(*protocol.TaskRejectFrame)
		return ok && r.TaskID == "t2"
	}, 2*time.Second).(*protocol.TaskRejectFrame)
	if rej.Reason != protocol.ReasonSlotUnavailable {
		t.Fatalf("同名写锁被占时必须 reject slot_unavailable，实际 %q", rej.Reason)
	}
	if hasAccept(h.sender.snapshot(), "t2") {
		t.Fatal("锁冲突不能 accept（否则两次执行同时改同一个仓库）")
	}
}

// TestDispatchAllowsDistinctAndSharedResourceLocks pins 锁只在同名时互斥：不同资源、
// 以及两个读锁都能同时拿到槽位。
func TestDispatchAllowsDistinctAndSharedResourceLocks(t *testing.T) {
	h := newHarness(t)
	triage, digest := lockHarnessArtifact(h, "echo", "repo:$(vars.SOURCE_ROOT)", artifact.LockShared)
	h.dispatch("t1", 1, triage, digest)
	h.waitFrame(t, func(any) bool { return hasAccept(h.sender.snapshot(), "t1") }, 2*time.Second)

	review, reviewDigest := lockHarnessArtifact(h, "review", "repo:$(vars.SOURCE_ROOT)", artifact.LockShared)
	h.dispatch("t2", 1, review, reviewDigest)
	h.waitFrame(t, func(any) bool { return hasAccept(h.sender.snapshot(), "t2") }, 2*time.Second)
	if s1, s2 := findAcceptSlot(h.sender.snapshot(), "t1"), findAcceptSlot(h.sender.snapshot(), "t2"); s1 == nil || s2 == nil || *s1 == *s2 {
		t.Fatalf("两个读锁必须各拿一个真实槽位：t1=%v t2=%v", s1, s2)
	}

	h.mu.Lock()
	h.limits = protocol.Limits{Total: 3, PerCapability: map[string]int{"echo": 2}}
	h.mu.Unlock()
	other, otherDigest := lockHarnessArtifact(h, "fix", "repo:elsewhere", artifact.LockExclusive)
	h.dispatch("t3", 1, other, otherDigest)
	h.waitFrame(t, func(any) bool { return hasAccept(h.sender.snapshot(), "t3") }, 2*time.Second)
	if findAcceptSlot(h.sender.snapshot(), "t3") == nil {
		t.Fatal("不同资源名的写锁必须能同时拿槽位")
	}
}

// TestDispatchExpandsLockNamesPerFrameVars pins 节点侧按帧里的 ns 变量展开锁名（#808 review r1-4）：
// 不同 REPO_DIR 必须互不干扰；不展开的话两次不同仓库的执行会静默串行。
func TestDispatchExpandsLockNamesPerFrameVars(t *testing.T) {
	h := newHarness(t)
	h.mu.Lock()
	h.limits = protocol.Limits{Total: 3, PerCapability: map[string]int{"implement": 3}}
	h.mu.Unlock()

	implement, digest := lockHarnessArtifactVars(h, "implement", "repo:$(vars.REPO_DIR)",
		artifact.LockExclusive, "vars.REPO_DIR")
	h.dispatchVars("a1", 1, implement, digest, map[string]string{"REPO_DIR": "/srv/a"})
	h.waitFrame(t, func(any) bool { return hasAccept(h.sender.snapshot(), "a1") }, 2*time.Second)

	fix, fixDigest := lockHarnessArtifactVars(h, "fix", "repo:$(vars.REPO_DIR)",
		artifact.LockExclusive, "vars.REPO_DIR")
	h.dispatchVars("b1", 1, fix, fixDigest, map[string]string{"REPO_DIR": "/srv/b"})
	h.waitFrame(t, func(any) bool { return hasAccept(h.sender.snapshot(), "b1") }, 2*time.Second)
	if findAcceptSlot(h.sender.snapshot(), "b1") == nil {
		t.Fatal("两个不同 REPO_DIR 的写锁必须能同时拿槽位（展开成不同名字）")
	}

	h.dispatchVars("a2", 1, implement, digest, map[string]string{"REPO_DIR": "/srv/a"})
	rej := h.waitFrame(t, func(f any) bool {
		r, ok := f.(*protocol.TaskRejectFrame)
		return ok && r.TaskID == "a2"
	}, 2*time.Second).(*protocol.TaskRejectFrame)
	if rej.Reason != protocol.ReasonSlotUnavailable {
		t.Fatalf("同一个 REPO_DIR 的写锁必须 reject slot_unavailable，实际 %q", rej.Reason)
	}
}

// TestDispatchOmittedModeAndMissingVars pin 两道保守判据（#808 review r2-7b）：省略 mode = exclusive；
// 变量缺失时保留引用原文，于是「变量没配好」的两次执行用同一个字面名字互斥，而不是各自拿空名字放行。
func TestDispatchOmittedModeAndMissingVars(t *testing.T) {
	t.Run("省略 mode 是写锁", func(t *testing.T) {
		h := newHarness(t)
		first, digest := lockHarnessArtifact(h, "echo", "repo:/srv/src", "")
		h.dispatch("t1", 1, first, digest)
		h.waitFrame(t, func(any) bool { return hasAccept(h.sender.snapshot(), "t1") }, 2*time.Second)
		second, secondDigest := lockHarnessArtifact(h, "review", "repo:/srv/src", "")
		h.dispatch("t2", 1, second, secondDigest)
		rej := h.waitFrame(t, func(f any) bool {
			r, ok := f.(*protocol.TaskRejectFrame)
			return ok && r.TaskID == "t2"
		}, 2*time.Second).(*protocol.TaskRejectFrame)
		if rej.Reason != protocol.ReasonSlotUnavailable {
			t.Fatalf("省略 mode 必须按写锁互斥，实际 %q", rej.Reason)
		}
	})

	t.Run("变量缺失保留引用原文", func(t *testing.T) {
		h := newHarness(t)
		first, digest := lockHarnessArtifactVars(h, "echo", "repo:$(vars.NO_SUCH_VAR)",
			artifact.LockExclusive, "vars.NO_SUCH_VAR")
		h.dispatch("t1", 1, first, digest)
		h.waitFrame(t, func(any) bool { return hasAccept(h.sender.snapshot(), "t1") }, 2*time.Second)
		second, secondDigest := lockHarnessArtifactVars(h, "review", "repo:$(vars.NO_SUCH_VAR)",
			artifact.LockExclusive, "vars.NO_SUCH_VAR")
		h.dispatch("t2", 1, second, secondDigest)
		rej := h.waitFrame(t, func(f any) bool {
			r, ok := f.(*protocol.TaskRejectFrame)
			return ok && r.TaskID == "t2"
		}, 2*time.Second).(*protocol.TaskRejectFrame)
		if rej.Reason != protocol.ReasonSlotUnavailable {
			t.Fatalf("变量缺失时必须保留引用原文并互斥，实际 %q", rej.Reason)
		}
	})
}

// TestRecoverRestoresSlotResourceLocks pins 重启后的第二道闸（#808 review r1-6 / r2-3）：
// 孤儿 attempt 的进程组还活着时，槽位账本必须仍然占着它展开后的锁。
func TestRecoverRestoresSlotResourceLocks(t *testing.T) {
	h := newHarness(t)
	rec, err := h.results.Begin(resultstore.Record{
		TaskID: "orphan", Node: "node-a", Attempt: 1, Capability: "echo",
		Digest: "sha256:aa", TTL: 0, Phase: "running", Slot: intPtr(0),
		LeaseID: "lease-orphan", CreatedAt: h.clk.Now(),
		Locks: []artifact.Lock{{Name: "repo:/srv/a", Mode: artifact.LockExclusive}},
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

	conflicting, digest := lockHarnessArtifact(h, "review", "repo:/srv/a", artifact.LockExclusive)
	h.dispatch("t9", 1, conflicting, digest)
	rej := h.waitFrame(t, func(f any) bool {
		r, ok := f.(*protocol.TaskRejectFrame)
		return ok && r.TaskID == "t9"
	}, 2*time.Second).(*protocol.TaskRejectFrame)
	if rej.Reason != protocol.ReasonSlotUnavailable {
		t.Fatalf("恢复的孤儿执行必须仍然占着同名锁，实际 %q", rej.Reason)
	}
}

func TestDispatchParamAndNamespaceScopedLocks(t *testing.T) {
	h := newHarness(t)
	h.mu.Lock()
	h.limits = protocol.Limits{Total: 4, PerCapability: map[string]int{"implement": 4}}
	h.ns["ns-1"] = true
	h.ns["ns-2"] = true
	h.mu.Unlock()

	perNode := 4
	art, digest := h.artifact(func(a *artifact.Artifact) {
		a.Metadata.Name = "implement"
		a.Spec.Params = json.RawMessage(`{"type":"object","properties":{"area":{"type":"string"}}}`)
		a.Spec.Concurrency.MaxPerNode = &perNode
		a.Spec.Concurrency.Locks = []artifact.Lock{
			{Name: "area:$(params.area)", Mode: artifact.LockExclusive, Scope: artifact.LockScopeNamespace},
		}
	})
	send := func(taskID, ns, area string) {
		h.r.HandleDispatch(&protocol.TaskDispatchFrame{
			Type:                protocol.FrameTaskDispatch,
			TaskID:              taskID,
			AssignmentID:        "asg-" + taskID,
			ProposedAttempt:     1,
			Namespace:           ns,
			Capability:          protocol.CapabilityRef{Name: art.Metadata.Name, Version: art.Metadata.Version, Digest: digest},
			Params:              json.RawMessage(`{"area":"` + area + `"}`),
			ConfigRevision:      "rev-1",
			AssignmentExpiresAt: h.clk.Now().Add(30 * time.Second),
		})
	}

	send("t-ns1-web-1", "ns-1", "web")
	h.waitFrame(t, func(any) bool { return hasAccept(h.sender.snapshot(), "t-ns1-web-1") }, 2*time.Second)

	send("t-ns1-store", "ns-1", "store")
	h.waitFrame(t, func(any) bool { return hasAccept(h.sender.snapshot(), "t-ns1-store") }, 2*time.Second)

	send("t-ns2-web", "ns-2", "web")
	h.waitFrame(t, func(any) bool { return hasAccept(h.sender.snapshot(), "t-ns2-web") }, 2*time.Second)

	send("t-ns1-web-2", "ns-1", "web")
	rej := h.waitFrame(t, func(f any) bool {
		r, ok := f.(*protocol.TaskRejectFrame)
		return ok && r.TaskID == "t-ns1-web-2"
	}, 2*time.Second).(*protocol.TaskRejectFrame)
	if rej.Reason != protocol.ReasonSlotUnavailable {
		t.Fatalf("同 ns 同 area 写锁必须 reject slot_unavailable，实际 %q", rej.Reason)
	}
}
