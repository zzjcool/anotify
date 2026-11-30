package runner

import (
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/artifact"
	"github.com/zzjcool/anotify/internal/protocol"
)

func lockHarnessArtifact(h *harness, name, lockName string, mode artifact.LockMode) (*artifact.Artifact, string) {
	return h.artifact(func(a *artifact.Artifact) {
		a.Metadata.Name = name
		a.Spec.Requires.Values = []string{"vars.SOURCE_ROOT"}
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
