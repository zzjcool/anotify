package ws

import (
	"context"
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/artifact"
	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/store"
)

func markResumeTask(t *testing.T, e *env, task *store.Task) {
	t.Helper()
	if _, err := e.db.Exec(`UPDATE tasks SET rerun_of = ? WHERE id = ?`, "tsk_original_failed", task.ID); err != nil {
		t.Fatalf("标记续跑任务: %v", err)
	}
}

func withResumePreCheck(spec *artifact.Spec) {
	spec.Lifecycle.Resume = &artifact.Resume{
		When: []string{protocol.ReasonScriptFailed},
		Mode: artifact.ResumeModeRerun,
		PreCheck: []artifact.ResumeCheck{{
			Name: "pr-still-open", Run: "gh pr view --json state",
		}},
	}
}

// TestDispatchCarriesResumeOnlyToResumeCapableNodes：声明了 preCheck 的续跑只发给声明 resume.precheck 的节点，非续跑任务恒为 false（#862）。
func TestDispatchCarriesResumeOnlyToResumeCapableNodes(t *testing.T) {
	ctx := context.Background()

	t.Run("未声明特性的节点收不到带 preCheck 的续跑", func(t *testing.T) {
		e := newEnv(t)
		capability := e.capability(t, "issue-fix", "", true, nil, withResumePreCheck)
		conn := e.dial(t)
		e.deployApplied(t, capability)
		task := e.pendingTask(t, capability)
		markResumeTask(t, e, task)

		if n, err := e.hub.DispatchOnce(ctx, 10); err != nil || n != 0 {
			t.Fatalf("DispatchOnce = %d, %v（旧节点不该收到续跑派发）", n, err)
		}
		if _, _, err := e.readRaw(t, conn, 200*time.Millisecond); err == nil {
			t.Fatal("未声明 resume.precheck 的节点收到了 task.dispatch")
		}
		if got := e.task(t, task.ID); got.WaitingReason != store.WaitingNoEligibleNode {
			t.Fatalf("等待原因 = %q，want %q", got.WaitingReason, store.WaitingNoEligibleNode)
		}
	})

	t.Run("没声明 preCheck 的重跑照样发给旧节点", func(t *testing.T) {
		e := newEnv(t)
		capability := e.capability(t, "issue-fix", "", true, nil)
		conn := e.dial(t)
		e.deployApplied(t, capability)
		task := e.pendingTask(t, capability)
		markResumeTask(t, e, task)

		if n, err := e.hub.DispatchOnce(ctx, 10); err != nil || n != 1 {
			t.Fatalf("DispatchOnce = %d, %v（没声明 preCheck 时旧节点没有要跳过的东西）", n, err)
		}
		frame, ok := e.read(t, conn).(*protocol.TaskDispatchFrame)
		if !ok || !frame.Resume || frame.TaskID != task.ID {
			t.Fatalf("重跑派发必须带 resume=true 且指向该任务，得到 %+v", frame)
		}
		if got := e.task(t, task.ID); got.WaitingReason != "" {
			t.Fatalf("派出去之后等待原因必须清掉，实际 %q", got.WaitingReason)
		}
	})

	t.Run("声明特性的节点收到 resume=true", func(t *testing.T) {
		e := newEnv(t)
		capability := e.capability(t, "issue-fix", "", true, nil, withResumePreCheck)
		conn := e.dialNodeWithFeatures(t, e.node.Name, e.token,
			[]string{protocol.FeatureLeaseReject, protocol.FeatureResumePreCheck})
		e.deployApplied(t, capability)
		resume := e.pendingTask(t, capability)
		markResumeTask(t, e, resume)

		if n, err := e.hub.DispatchOnce(ctx, 10); err != nil || n != 1 {
			t.Fatalf("DispatchOnce = %d, %v", n, err)
		}
		frame, ok := e.read(t, conn).(*protocol.TaskDispatchFrame)
		if !ok || !frame.Resume {
			t.Fatalf("续跑派发必须带 resume=true，得到 %+v", frame)
		}

		first := e.pendingTask(t, capability)
		if n, err := e.hub.DispatchOnce(ctx, 10); err != nil || n != 1 {
			t.Fatalf("DispatchOnce = %d, %v", n, err)
		}
		frame, ok = e.read(t, conn).(*protocol.TaskDispatchFrame)
		if !ok || frame.Resume {
			t.Fatalf("首次执行不得带 resume，得到 %+v", frame)
		}
		if frame.TaskID != first.ID {
			t.Fatalf("派发帧 taskId = %q，want %q", frame.TaskID, first.ID)
		}
	})
}
