package runner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zzjcool/anotify/cmd/anode/internal/execenv"
	"github.com/zzjcool/anotify/internal/artifact"
	"github.com/zzjcool/anotify/internal/protocol"
)

// dispatchResume 与 dispatchVars 同形状，只多一个「这是自动续跑」的标记（#862）。
func (h *harness) dispatchResume(taskID string, attempt int, a *artifact.Artifact, digest string, resume bool) {
	h.r.HandleDispatch(&protocol.TaskDispatchFrame{
		Type:            protocol.FrameTaskDispatch,
		TaskID:          taskID,
		AssignmentID:    "assign-" + taskID,
		ProposedAttempt: attempt,
		Namespace:       "default",
		Capability: protocol.CapabilityRef{
			Name: a.Metadata.Name, Version: a.Metadata.Version, Digest: digest,
		},
		Params:                json.RawMessage(`{}`),
		NamespaceVars:         map[string]string{},
		NamespaceVarsRevision: "nsrev-1",
		ConfigRevision:        "rev-1",
		AssignmentExpiresAt:   h.clk.Now().Add(30 * time.Second),
		Resume:                resume,
	})
}

func (h *harness) result(t *testing.T, taskID string) *protocol.TaskResultFrame {
	t.Helper()
	return h.waitFrame(t, func(f any) bool {
		r, ok := f.(*protocol.TaskResultFrame)
		return ok && r.TaskID == taskID
	}, 5*time.Second).(*protocol.TaskResultFrame)
}

func resumeArtifact(t *testing.T, h *harness, preCheck string) (*artifact.Artifact, string) {
	t.Helper()
	return h.artifact(func(a *artifact.Artifact) {
		a.Spec.Run.Files["run.sh"] = "#!/bin/sh\necho ran > marker\n"
		a.Spec.Lifecycle.Resume = &artifact.Resume{
			When: []string{protocol.ReasonScriptFailed},
			Mode: artifact.ResumeModeRerun,
			PreCheck: []artifact.ResumeCheck{{
				Name: "pr-still-open", Run: preCheck,
			}},
		}
	})
}

// TestResumePreCheckBlocksBeforeEntrypoint 是验收 3 的执行一半：前置条件非零 → 入口脚本
// 从未执行，整次 attempt 记 resume_precheck_failed（消息带前置条件名）。
func TestResumePreCheckBlocksBeforeEntrypoint(t *testing.T) {
	h := newHarness(t)
	a, digest := resumeArtifact(t, h, "exit 3")

	h.dispatchResume("t1", 1, a, digest, true)
	h.waitFrame(t, func(any) bool { return hasAccept(h.sender.snapshot(), "t1") }, 2*time.Second)
	h.grant("t1", 1, "lease-1", "token-1")

	res := h.result(t, "t1")
	if res.Phase != protocol.TaskPhaseFailed || res.Result.Error == nil ||
		res.Result.Error.Reason != protocol.ReasonResumePreCheckFailed {
		t.Fatalf("前置条件非零必须 failed/resume_precheck_failed：%+v", res)
	}
	if !strings.Contains(res.Result.Error.Message, "pr-still-open") {
		t.Fatalf("失败消息必须带前置条件名（findings 要用）：%q", res.Result.Error.Message)
	}
	if res.Attempt != 1 {
		t.Fatalf("前置条件拦截发生在本 attempt 里（计 attempt），实际 %d", res.Attempt)
	}
	if _, err := os.Stat(filepath.Join(execenv.SystemWorkDir(h.workRoot, "t1", 1), "marker")); err == nil {
		t.Fatal("入口脚本不许执行：前置条件不满足时 marker 不该存在")
	}
}

// TestResumePreCheckOnlyRunsOnResumeDispatch：首次执行不跑前置条件（它守的是续跑是否还安全）。
func TestResumePreCheckOnlyRunsOnResumeDispatch(t *testing.T) {
	h := newHarness(t)
	a, digest := resumeArtifact(t, h, "exit 3")

	h.dispatchResume("t1", 1, a, digest, false)
	h.waitFrame(t, func(any) bool { return hasAccept(h.sender.snapshot(), "t1") }, 2*time.Second)
	h.grant("t1", 1, "lease-1", "token-1")

	res := h.result(t, "t1")
	if res.Phase != protocol.TaskPhaseSucceeded {
		t.Fatalf("非续跑派发不该跑 preCheck，实际 %+v", res)
	}
	if _, err := os.Stat(filepath.Join(execenv.SystemWorkDir(h.workRoot, "t1", 1), "marker")); err != nil {
		t.Fatalf("入口脚本必须执行：%v", err)
	}
}

// TestResumePreCheckPassesThenEntrypointRuns：前置条件为 0 = 可以续，执行照常。
func TestResumePreCheckPassesThenEntrypointRuns(t *testing.T) {
	h := newHarness(t)
	a, digest := resumeArtifact(t, h, "test ! -f blocked")

	h.dispatchResume("t1", 1, a, digest, true)
	h.waitFrame(t, func(any) bool { return hasAccept(h.sender.snapshot(), "t1") }, 2*time.Second)
	h.grant("t1", 1, "lease-1", "token-1")

	res := h.result(t, "t1")
	if res.Phase != protocol.TaskPhaseSucceeded {
		t.Fatalf("前置条件为 0 时续跑照常执行，实际 %+v", res)
	}
	if _, err := os.Stat(filepath.Join(execenv.SystemWorkDir(h.workRoot, "t1", 1), "marker")); err != nil {
		t.Fatalf("入口脚本必须执行：%v", err)
	}
}

// TestResumePreCheckBothStreamsNoRace：stdout/stderr 各有一个 copy goroutine 写同一 buffer，
// 必须串行化 —— 直接写 bytes.Buffer 在 `go test -race` 下是 DATA RACE。
func TestResumePreCheckBothStreamsNoRace(t *testing.T) {
	h := newHarness(t)
	a, digest := resumeArtifact(t, h, "i=0; while [ $i -lt 200 ]; do echo out-$i; echo err-$i >&2; i=$((i+1)); done; exit 3")

	h.dispatchResume("t1", 1, a, digest, true)
	h.waitFrame(t, func(any) bool { return hasAccept(h.sender.snapshot(), "t1") }, 2*time.Second)
	h.grant("t1", 1, "lease-1", "token-1")

	res := h.result(t, "t1")
	if res.Result.Error == nil || res.Result.Error.Reason != protocol.ReasonResumePreCheckFailed {
		t.Fatalf("前置条件非零必须 failed/resume_precheck_failed：%+v", res)
	}
	for _, want := range []string{"out-", "err-"} {
		if !strings.Contains(res.Result.Error.Message, want) {
			t.Fatalf("两个流的输出都要进失败消息（%q 缺失）：%q", want, res.Result.Error.Message)
		}
	}
}
