package runner

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/zzjcool/anotify/internal/artifact"
	"github.com/zzjcool/anotify/internal/protocol"
)

// ResumePreCheckTimeout 是单条 resume.preCheck 脚本的墙钟上限（#862）：条件挂死会把
// 「自动续跑」变成永不结束的失败任务。
const ResumePreCheckTimeout = 30 * time.Second

const preCheckOutputTail = 512

// runResumePreChecks 在任务沙箱里求值 resume.preCheck：退出码 0 = 条件满足（#862）。
// 只能在节点做：与 run.entrypoint 同沙箱、同 requires，中枢不得 import os/exec。
func runResumePreChecks(ctx context.Context, dir string, env []string, checks []artifact.PreCheck,
	timeout time.Duration) []protocol.TaskPreCheck {
	if len(checks) == 0 {
		return nil
	}
	if timeout <= 0 {
		timeout = ResumePreCheckTimeout
	}
	out := make([]protocol.TaskPreCheck, 0, len(checks))
	for _, check := range checks {
		out = append(out, runResumePreCheck(ctx, dir, env, check, timeout))
	}
	return out
}

func runResumePreCheck(ctx context.Context, dir string, env []string, check artifact.PreCheck,
	timeout time.Duration) protocol.TaskPreCheck {
	report := protocol.TaskPreCheck{Name: check.Name}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var tail tailBuffer
	cmd := exec.CommandContext(cctx, "/bin/sh", "-c", check.Run)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdout = &tail
	cmd.Stderr = &tail
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	if err := cmd.Start(); err != nil {
		report.Detail = "启动失败: " + err.Error()
		return report
	}
	err := cmd.Wait()
	if state := cmd.ProcessState; state != nil {
		if code := state.ExitCode(); code >= 0 {
			report.ExitCode = &code
		}
	}
	report.OK = err == nil
	if err == nil {
		return report
	}
	detail := tail.String()
	switch {
	case errors.Is(cctx.Err(), context.DeadlineExceeded):
		report.Detail = fmt.Sprintf("超时（%s）", timeout)
	case report.ExitCode != nil:
		report.Detail = fmt.Sprintf("退出码 %d", *report.ExitCode)
	default:
		report.Detail = "被信号终止"
	}
	if detail != "" {
		report.Detail += ": " + detail
	}
	return report
}

type tailBuffer struct{ buf []byte }

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if len(t.buf) > preCheckOutputTail {
		t.buf = t.buf[len(t.buf)-preCheckOutputTail:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string { return strings.TrimSpace(string(t.buf)) }
