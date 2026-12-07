package runner

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zzjcool/anotify/cmd/anode/internal/execenv"
	"github.com/zzjcool/anotify/cmd/anode/internal/resultstore"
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

func readPidFile(t *testing.T, path string) int {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读 pid 文件 %s: %v", path, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		t.Fatalf("pid 文件 %s 内容不是正整数: %q (%v)", path, raw, err)
	}
	return pid
}

// TestResumePreCheckTimeoutKillsProcessGroup：前置条件超时必须按进程组杀死（只看 shell 的话，
// 它起的子进程会被 init 收养继续跑），且整次 attempt 记 resume_precheck_failed。「超时」这条路
// 不能用 60s 常量测：用可注入的 resumePreCheckTimeout。
func TestResumePreCheckTimeoutKillsProcessGroup(t *testing.T) {
	old := resumePreCheckTimeout
	resumePreCheckTimeout = 150 * time.Millisecond
	t.Cleanup(func() { resumePreCheckTimeout = old })

	h := newHarness(t)
	a, digest := resumeArtifact(t, h, "echo $$ > parent.pid; sleep 30 & echo $! > child.pid; wait")

	h.dispatchResume("t1", 1, a, digest, true)
	h.waitFrame(t, func(any) bool { return hasAccept(h.sender.snapshot(), "t1") }, 2*time.Second)
	h.grant("t1", 1, "lease-1", "token-1")

	res := h.result(t, "t1")
	if res.Phase != protocol.TaskPhaseFailed || res.Result.Error == nil ||
		res.Result.Error.Reason != protocol.ReasonResumePreCheckFailed {
		t.Fatalf("前置条件超时必须 failed/resume_precheck_failed：%+v", res)
	}
	if !strings.Contains(res.Result.Error.Message, "超时") {
		t.Fatalf("失败消息要说明是超时：%q", res.Result.Error.Message)
	}
	dir := execenv.SystemWorkDir(h.workRoot, "t1", 1)
	if err := syscall.Kill(readPidFile(t, filepath.Join(dir, "parent.pid")), 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("超时后 shell 必须已被回收，kill(0) = %v", err)
	}
	child := readPidFile(t, filepath.Join(dir, "child.pid"))
	deadline := time.Now().Add(2 * time.Second)
	for {
		err := syscall.Kill(child, 0)
		if errors.Is(err, syscall.ESRCH) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("前置条件起的子进程（pid %d）也必须被进程组信号杀掉，kill(0) = %v", child, err)
		}
		<-time.After(10 * time.Millisecond)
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

// TestResumePreCheckGroupIsPersistedWhileRunning 钉住 #927 验收 3：预检进程组必须进 meta
// （它不在 rec.PGID 那条账上），否则崩溃在这个窗口后没有任何记录能认领孤儿组（#797）。
func TestResumePreCheckGroupIsPersistedWhileRunning(t *testing.T) {
	h := newHarness(t)
	a, digest := resumeArtifact(t, h, "sleep 0.5; exit 3")

	h.dispatchResume("t1", 1, a, digest, true)
	h.waitFrame(t, func(any) bool { return hasAccept(h.sender.snapshot(), "t1") }, 2*time.Second)
	h.grant("t1", 1, "lease-1", "token-1")

	var seen resultstore.Record
	deadline := time.Now().Add(3 * time.Second)
	for {
		recs, err := h.results.UnreapedRecords()
		if err != nil {
			t.Fatalf("UnreapedRecords: %v", err)
		}
		for _, rec := range recs {
			if rec.TaskID == "t1" && rec.PreCheckPGID > 0 {
				seen = rec
			}
		}
		if seen.PreCheckPGID > 0 {
			break
		}
		if !time.Now().Before(deadline) {
			t.Fatal("预检进程组没进 meta：崩溃后无凭据认领（#927）")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if id := seen.PreCheckIdentity(); !id.Reclaimable() {
		t.Fatalf("落盘的预检组身份必须可回收：%v %+v", id, seen)
	}

	h.result(t, "t1")
	deadline = time.Now().Add(3 * time.Second)
	for {
		recs, _ := h.results.UnreapedRecords()
		pending := false
		for _, rec := range recs {
			if rec.TaskID == "t1" && rec.PreCheckPGID != 0 {
				pending = true
			}
		}
		if !pending {
			return
		}
		if !time.Now().Before(deadline) {
			t.Fatal("预检结束后必须清掉预检组身份（否则回收会去追一个已经消失的号）")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
