package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/zzjcool/anotify/cmd/anode/internal/execenv"
	"github.com/zzjcool/anotify/cmd/anode/internal/resultstore"
	"github.com/zzjcool/anotify/cmd/anode/internal/upload"
	"github.com/zzjcool/anotify/internal/artifact"
	"github.com/zzjcool/anotify/internal/backoff"
	"github.com/zzjcool/anotify/internal/protocol"
)

// Attempt 是一次真实执行（一个 lease.grant 一份）。
type Attempt struct {
	r *Runner

	taskID  string
	attempt int
	leaseID string
	token   string

	decisionToken string
	assignmentID  string
	namespace     string
	ref           protocol.CapabilityRef
	art           *artifact.Artifact
	resume        bool
	params        []byte
	nsVars        map[string]string
	slot          int
	locks         []artifact.Lock

	startedAt  time.Time
	finishedAt time.Time

	mu           sync.Mutex
	leaseOK      bool // 租约授权（上传/结果仍可用）
	emitOpen     bool // emit 窗口（进程在跑）
	terminating  bool
	hubCancelled bool // 中枢请求取消（不是本地 drain）：结果从此不会被接受，欠账要撤
	termReason   string
	grace        time.Duration
	deadline     time.Time
	pgid         int
	proc         *exec.Cmd

	uploadCtx    context.Context
	cancelUpload context.CancelFunc

	cpuMu   sync.Mutex       // 保护 cpuSeen
	cpuSeen map[string]int64 // pid:starttime → 该进程见过的最大 CPU jiffies（#797）

	ackWake       chan struct{}
	activity      chan struct{}
	done          chan struct{}
	procDone      chan struct{}
	leaseDone     chan struct{}
	resultAck     chan struct{}
	resultAckOnce sync.Once

	stdoutR, stderrR *os.File
	copiesDone       chan struct{}
	groupReaped      bool
	groupMu          sync.Mutex
	// pipesClosed 是「回收路径自己关掉了读端」（受 mu 保护），把 intentional close 与真实复制错误（V4-10）分开。
	pipesClosed bool
	// reapWatchOnce 保证「终态未确认回收」的后台复核每个 attempt 只启动一次。
	reapWatchOnce sync.Once

	resolved  *execenv.Resolved
	workDir   string
	exportDir string
	record    *resultstore.Attempt
	exitCode  *int
	copyErr   error
	phase     protocol.TaskPhase
	errCode   string
	errMsg    string
	manifest  []resultstore.Manifest
	uploaded  []protocol.TaskArtifact
	uploadErr error
}

func newAttempt(r *Runner, res *reservation, grant *protocol.LeaseGrantFrame) *Attempt {
	uploadCtx, cancelUpload := context.WithCancel(context.Background())
	return &Attempt{
		uploadCtx:     uploadCtx,
		cancelUpload:  cancelUpload,
		r:             r,
		taskID:        res.taskID,
		attempt:       grant.Attempt,
		leaseID:       grant.LeaseID,
		token:         grant.AttemptToken,
		decisionToken: grant.DecisionToken,
		assignmentID:  res.assignmentID,
		namespace:     res.namespace,
		ref:           res.ref,
		art:           res.art,
		resume:        res.resume,
		params:        res.params,
		nsVars:        res.nsVars,
		slot:          res.slot,
		locks:         res.locks,
		// No process group exists before a successful spawn. Deterministic preparation
		// failures must release the slot, unlike an actually spawned unreaped group.
		groupReaped: true,
		leaseOK:     true,
		emitOpen:    true,
		deadline:    r.leaseDeadline(grant.ExpiresAt),
		ackWake:     make(chan struct{}, 1),
		activity:    make(chan struct{}, 1),
		done:        make(chan struct{}),
		procDone:    make(chan struct{}),
		leaseDone:   make(chan struct{}),
		resultAck:   make(chan struct{}),
		copiesDone:  make(chan struct{}),
	}
}

func (a *Attempt) noteAck(deadline time.Time) {
	a.mu.Lock()
	if !a.leaseOK {
		a.mu.Unlock()
		return
	}
	// A late ACK cannot revive authorization after the last-ACK deadline.
	if !a.deadline.IsZero() && !a.r.clk.Now().Before(a.deadline) {
		a.mu.Unlock()
		a.stop(protocol.ReasonLeaseExpired, a.r.opts.TermGrace)
		return
	}
	a.deadline = deadline
	a.mu.Unlock()
	select {
	case a.ackWake <- struct{}{}:
	default:
	}
}

func (a *Attempt) authorized() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.leaseOK && (a.deadline.IsZero() || a.r.clk.Now().Before(a.deadline))
}

// emitAllowed is only the authorization to accept a new script emit. Process
// termination closes it without revoking the lease used by timeout finalization.
func (a *Attempt) emitAllowed() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.emitOpen && !a.terminating && a.leaseOK && (a.deadline.IsZero() || a.r.clk.Now().Before(a.deadline))
}

func (a *Attempt) run() {
	defer close(a.done)
	defer a.r.finishAttempt(a)
	// Lease authorization spans preparation, execution and result submission,
	// not merely the process lifetime: only trusted result ACK/cancel/expiry
	// ends the authorization and permits the physically reaped slot to be freed.
	go func() { defer close(a.leaseDone); a.leaseLoop() }() // goroutine-owner: run(defer <-a.leaseDone)
	defer func() {
		a.mu.Lock()
		a.leaseOK = false
		a.emitOpen = false
		a.mu.Unlock()
		a.cancelUpload()
		<-a.leaseDone
	}()

	if err := a.prepare(); err != nil {
		a.fail(execenv.ReasonOf(err), err.Error())
		a.finalizeResult()
		a.waitResultAck()
		return
	}
	if err := a.spawn(); err != nil {
		a.fail(protocol.ReasonScriptFailed, err.Error())
		a.finalizeResult()
		a.waitResultAck()
		return
	}
	a.waitProcess()
	a.finalizeResult()
	a.waitResultAck()
}

// waitResultAck holds the slot through result.ack. Both exits settle through
// settleResultAck, which only discards the durable fact when the hub cancelled:
// a local lease expiry can follow a send that never reached the wire, so giving
// up there deletes the only copy (the replay bound is the place that gives up).
func (a *Attempt) waitResultAck() {
	a.r.mu.Lock()
	p := a.r.pending[resultKey(a.taskID, a.attempt)]
	waiting := p != nil && p.att == a && p.frame.LeaseID == a.leaseID
	a.r.mu.Unlock()
	if !waiting {
		return
	}
	timer := a.r.clk.NewTimer(a.r.opts.ResultAckWait)
	defer timer.Stop()
	select {
	case <-a.resultAck:
	case <-a.uploadCtx.Done():
		select {
		case <-a.resultAck:
			return
		default:
		}
		a.settleResultAck()
	case <-timer.C():
		a.settleResultAck()
	}
}

func (a *Attempt) settleResultAck() {
	a.mu.Lock()
	cancelledByHub := a.terminating && a.hubCancelled
	a.mu.Unlock()
	if cancelledByHub {
		a.fencePendingResult()
		return
	}
	// 失租约/停机时中枢可能从未收到它（断网时本地租约先到点）：摘掉执行绑定、保留盘上事实。
	a.r.detachPendingResult(a.taskID, a.attempt, a.leaseID)
	if !a.authorized() {
		a.r.sendCancelAck(&protocol.CancelAckFrame{Type: protocol.FrameCancelAck, TaskID: a.taskID, Attempt: a.attempt, LeaseID: a.leaseID, Slot: intPtr(a.slot), ProcessGroupReaped: a.groupReapedNow()})
	}
}

func (a *Attempt) fencePendingResult() {
	a.r.mu.Lock()
	key := resultKey(a.taskID, a.attempt)
	if p := a.r.pending[key]; p != nil && p.att == a && p.frame.LeaseID == a.leaseID {
		delete(a.r.pending, key)
	}
	a.r.mu.Unlock()
	if err := a.r.opts.Results.DiscardResultOwed(a.taskID, a.attempt, a.leaseID); err != nil {
		a.r.logf("runner: task=%s attempt=%d 撤销 result 欠账失败：%v", a.taskID, a.attempt, err)
	}
	a.r.sendCancelAck(&protocol.CancelAckFrame{Type: protocol.FrameCancelAck, TaskID: a.taskID, Attempt: a.attempt, LeaseID: a.leaseID, Slot: intPtr(a.slot), ProcessGroupReaped: a.groupReapedNow()})
}

func (a *Attempt) prepare() error {
	resolved, err := execenv.Resolve(a.r.envInput(a))
	if err != nil {
		return err
	}
	a.resolved = resolved

	// 启动前命令探测：缺命令是确定性失败（missing_requirement），不自动重试。
	for _, name := range a.art.Spec.Requires.Commands {
		if _, err := a.r.opts.Baseline.LookPath(name); err != nil {
			return &execenv.Error{Reason: protocol.ReasonMissingRequirement,
				Message: fmt.Sprintf("缺少命令 %q（PATH=%s）: %v", name, a.r.opts.Baseline.PATH(), err)}
		}
	}

	if err := a.resolveWorkDir(); err != nil {
		return err
	}

	rec, err := a.r.opts.Results.Begin(resultstore.Record{
		TaskID:        a.taskID,
		Namespace:     a.namespace,
		Node:          a.r.opts.NodeName,
		Attempt:       a.attempt,
		Capability:    a.art.Metadata.Name,
		Digest:        a.ref.Digest,
		TTL:           resultstore.TTLFor(a.art),
		Phase:         "running",
		SystemWorkDir: systemDirOf(a),
		UserWorkDir:   userDirOf(a),
		Slot:          &[]int{a.slot}[0],
		Locks:         a.locks,
		LeaseID:       a.leaseID,
		CreatedAt:     a.r.clk.Now(),
		Manifest:      []resultstore.Manifest{},
	})
	if err != nil {
		return &execenv.Error{Reason: protocol.ReasonWorkDirUnavailable, Message: err.Error()}
	}
	a.record = rec

	// A2：每 attempt 一个系统自有导出目录，spawn 前创建并注入 ANOTIFY_ARTIFACT_DIR（同名
	// workDir / 重试重叠的 attempt 不会互相收集文件）。
	exportDir, err := rec.NewExportDir()
	if err != nil {
		return &execenv.Error{Reason: protocol.ReasonArtifactExportInvalid, Message: err.Error()}
	}
	a.setExportDir(exportDir)
	a.resolved.SetBuiltin(protocol.EnvArtifactDir, exportDir)

	if err := execenv.Materialize(a.workDir, a.art.Spec.Run.Files, a.art.Spec.Run.Entrypoint); err != nil {
		return err
	}
	return a.runResumePreChecks()
}

// runResumePreChecks 执行能力声明的续跑前置条件（#862）：在节点、与 entrypoint 同一沙箱
// 同一 requires，因为中枢没有执行面；非零 = 整次 attempt 记 resume_precheck_failed。
func (a *Attempt) runResumePreChecks() error {
	if !a.resume || a.art == nil || a.art.Spec.Lifecycle.Resume == nil {
		return nil
	}
	checks := a.art.Spec.Lifecycle.Resume.PreCheck
	if len(checks) == 0 {
		return nil
	}
	for _, check := range checks {
		out, err := a.runResumePreCheck(check.Run)
		if err == nil {
			continue
		}
		return &execenv.Error{Reason: protocol.ReasonResumePreCheckFailed,
			Message: fmt.Sprintf("续跑前置条件不满足：%s（%v）%s", check.Name, err, strings.TrimSpace(out))}
	}
	return nil
}

var resumePreCheckTimeout = 60 * time.Second

const resumePreCheckOutputBytes = 512

func (a *Attempt) runResumePreCheck(run string) (string, error) {
	cmd := exec.Command("/bin/sh", "-c", run)
	cmd.Dir = a.workDir
	cmd.Env = a.resolved.Env()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	out := &lockedBuffer{}
	cmd.Stdout = &limitedWriter{w: out, left: resumePreCheckOutputBytes}
	cmd.Stderr = &limitedWriter{w: out, left: resumePreCheckOutputBytes}
	if err := cmd.Start(); err != nil {
		return "", err
	}
	if err := a.record.SetPreCheckPGID(cmd.Process.Pid); err != nil {
		a.r.logf("runner: task=%s attempt=%d 落盘预检进程组失败（崩溃窗口里无法认领）：%v", a.taskID, a.attempt, err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }() // goroutine-owner: runResumePreCheck(done / time.After)
	var runErr error
	select {
	case runErr = <-done:
	case <-time.After(resumePreCheckTimeout):
		// 与入口脚本同口径：超时杀整个进程组（#862），并确认它真的消失（#927）。
		terminateGroup(cmd.Process.Pid, terminatePlan{OnUnreaped: func() {
			a.r.logf("runner: task=%s attempt=%d 预检进程组 %d SIGKILL 后仍未确认消失",
				a.taskID, a.attempt, cmd.Process.Pid)
		}})
		<-done
		runErr = fmt.Errorf("超时（%s）", resumePreCheckTimeout)
	}
	if !groupAlive(cmd.Process.Pid) {
		if err := a.record.ClearPreCheckPGID(); err != nil {
			a.r.logf("runner: task=%s attempt=%d 清除预检进程组记录失败（重启只能按 unknown 处理）：%v", a.taskID, a.attempt, err)
		}
	}
	return out.String(), runErr
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type limitedWriter struct {
	w    io.Writer
	left int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if l.left > 0 {
		chunk := p
		if len(chunk) > l.left {
			chunk = chunk[:l.left]
		}
		n, err := l.w.Write(chunk)
		l.left -= n
		if err != nil {
			return n, err
		}
	}
	return len(p), nil
}

func systemDirOf(a *Attempt) string {
	if a.art.Spec.Run.WorkDir == "" {
		return a.workDir
	}
	return ""
}

func userDirOf(a *Attempt) string {
	if a.art.Spec.Run.WorkDir == "" {
		return ""
	}
	return a.workDir
}

// resolveWorkDir 决定本次执行目录：默认每 attempt 独立系统目录；用户 workDir 必须
// 模板展开后绝对/无 ../已存在/是目录/解软链，且不与系统 GC 根重叠。
func (a *Attempt) resolveWorkDir() error {
	root := a.r.opts.WorkRoot
	if strings.TrimSpace(root) == "" {
		return &execenv.Error{Reason: protocol.ReasonWorkDirUnavailable,
			Message: "节点缺少 workRoot（无法创建系统任务目录）"}
	}
	resultRoot := a.r.opts.Results.Root
	if a.art.Spec.Run.WorkDir == "" {
		dir := execenv.SystemWorkDir(root, a.taskID, a.attempt)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return &execenv.Error{Reason: protocol.ReasonWorkDirUnavailable,
				Message: fmt.Sprintf("创建系统任务目录 %s: %v", dir, err)}
		}
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return &execenv.Error{Reason: protocol.ReasonWorkDirUnavailable,
				Message: fmt.Sprintf("系统任务目录 %s 不是普通目录", dir)}
		}
		a.workDir = dir
		return nil
	}
	tmpl, err := execenv.ExpandWorkDir(a.art.Spec.Run.WorkDir, a.resolved)
	if err != nil {
		return err
	}
	if tmpl == "" {
		return &execenv.Error{Reason: protocol.ReasonWorkDirUnavailable,
			Message: "run.workDir 模板展开为空"}
	}
	dir, err := execenv.ValidateDir(tmpl, root, resultRoot)
	if err != nil {
		return err
	}
	a.workDir = dir
	return nil
}

// start 建立进程组并 exec 入口脚本；ETXTBSY 按 backoff.Spawn 的固定微秒表退避重试。
// 每次重试用新的 exec.Cmd（Start 失败的 Cmd 不可复用），管道/日志文件复用：
// 重试发生在写下任何字节之前，读端仍会干净地等到写端关闭。
func (a *Attempt) start(entry string, stdout, stderr *os.File) (*exec.Cmd, error) {
	schedule := backoff.Spawn()
	for retry := 0; ; retry++ {
		cmd := exec.Command(entry)
		cmd.Dir = a.workDir
		cmd.Env = a.resolved.Env()
		cmd.Stdout = stdout
		cmd.Stderr = stderr
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		err := cmd.Start()
		if err == nil {
			return cmd, nil
		}
		if !errors.Is(err, syscall.ETXTBSY) || retry >= len(schedule.Table) {
			return nil, err
		}
		delay := schedule.Delay(retry)
		a.r.logf("runner: task=%s attempt=%d 启动遇到 ETXTBSY（并发 fork 继承了脚本写句柄），%s 后重试：%v",
			a.taskID, a.attempt, delay, err)
		time.Sleep(delay) // backoff-exempt: exec 之前的 ETXTBSY 重试是微秒级表、无 ctx 可取消，且不阻塞派发循环
	}
}

func (a *Attempt) spawn() error {
	// os.Pipe 返回 (读端, 写端)：cmd 拿写端，父进程 Start 后关写端，collector 持
	// 读端读到 EOF。反接的话子进程往读端写会 EBADF 直接退出（exit 1、零输出）。
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("创建 stdout 管道: %w", err)
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		return fmt.Errorf("创建 stderr 管道: %w", err)
	}
	a.stdoutR, a.stderrR = stdoutR, stderrR

	stdoutLog, stderrLog, err := a.record.OpenLogs()
	if err != nil {
		_ = stdoutW.Close()
		_ = stderrW.Close()
		_ = stdoutR.Close()
		_ = stderrR.Close()
		return err
	}

	// 结构化日志记录索引：真实旁路档案（序号/采集时间/分行文字），与 raw 双流
	// 并行写入。打开失败只锁存状态（index.error / 缺失索引 → logs_unreadable），
	// 不阻止执行、不截断 raw、也不改变进程退出事实。
	recorder := a.record.OpenLogIndex(nil)
	if err := recorder.Err(); err != nil {
		a.r.logf("runner: 打开日志记录索引失败（raw 继续写，档案将不可结构化读取）：%v", err)
	}

	entry := execenv.EntrypointPath(a.workDir, a.art.Spec.Run.Entrypoint)
	cmd, err := a.start(entry, stdoutW, stderrW)
	if err != nil {
		_ = stdoutW.Close()
		_ = stderrW.Close()
		_ = stdoutR.Close()
		_ = stderrR.Close()
		_ = stdoutLog.Close()
		_ = stderrLog.Close()
		if cerr := recorder.Close(); cerr != nil {
			a.r.logf("runner: task=%s attempt=%d 关闭日志记录索引失败：%v", a.taskID, a.attempt, cerr)
		}
		return fmt.Errorf("启动 %s: %w", entry, err)
	}
	a.groupMu.Lock()
	a.groupReaped = false
	a.groupMu.Unlock()
	// 父进程关掉**写端**，否则读端永远等不到 EOF。写端必须在 Start 之后关；
	// ETXTBSY 重试复用同一条管道（重试期间没写过字节），不需要重建。
	_ = stdoutW.Close()
	_ = stderrW.Close()
	_ = stdoutLog.Close()
	_ = stderrLog.Close()

	a.mu.Lock()
	a.proc = cmd
	a.pgid = cmd.Process.Pid
	a.startedAt = a.r.clk.Now()
	terminating := a.terminating
	termGrace := a.grace
	if termGrace <= 0 {
		termGrace = a.r.termGrace()
	}
	a.mu.Unlock()
	if terminating {
		// grant 与 spawn 之间已经到了 cancel/timeout/lease 失效：立刻终止刚起来的进程组。
		go a.terminate(a.pgid, termGrace) // goroutine-owner: stop(terminate 自等进程组消失)
	}
	// 持久化 pgid：重启后靠它核查进程组是否真的回收（A3）。
	if err := a.record.SetPGID(cmd.Process.Pid); err != nil {
		a.r.logf("runner: 持久化 pgid 失败（重启只能按 unknown 处理）：%v", err)
	}

	var copies sync.WaitGroup
	copies.Add(2)
	go a.copyLog(a.stdoutR, a.record, resultstore.StdoutFileName, protocol.LogStreamStdout, recorder, &copies) // goroutine-owner: spawn(copies.Wait -> copiesDone)
	go a.copyLog(a.stderrR, a.record, resultstore.StderrFileName, protocol.LogStreamStderr, recorder, &copies) // goroutine-owner: spawn(copies.Wait -> copiesDone)
	go func() {                                                                                                // goroutine-owner: spawn(copiesDone)
		copies.Wait()
		if err := recorder.Close(); err != nil {
			a.r.logf("runner: 关闭日志记录索引失败：%v", err)
		}
		close(a.copiesDone)
	}()

	if timeout := a.art.Spec.Lifecycle.EffectiveTimeoutSec(); timeout > 0 {
		go a.timeoutLoop(time.Duration(timeout) * time.Second) // goroutine-owner: spawn(a.procDone 关闭后退出)
	}
	if idle := a.idleTimeout(); idle > 0 {
		go a.idleLoop(idle) // goroutine-owner: spawn(a.procDone 关闭后退出)
	}
	return nil
}

// copyLog 把一条流写进本机档案；滚动写入，不把全文留在内存。raw 先写、结构化 writer 再消费
// 同一批字节，后者对外永远成功：旁路索引故障既不提前结束 io.Copy（raw 完整），也不经 copyErr
// 改变终态/进程退出事实。
func (a *Attempt) copyLog(src *os.File, rec *resultstore.Attempt, name, stream string,
	recorder *resultstore.LogRecorder, wg *sync.WaitGroup) {
	defer wg.Done()
	defer src.Close()
	dst, err := rec.OpenLogFile(name)
	if err != nil {
		a.r.logf("runner: 打开日志 %s 失败：%v", name, err)
		if _, drainErr := io.Copy(io.Discard, src); drainErr != nil {
			a.r.logf("runner: 丢弃 %s 未落盘日志失败：%v", name, drainErr)
		}
		a.noteCopyErr(fmt.Errorf("打开 %s: %w", name, err))
		return
	}
	defer dst.Close()
	defer recorder.CloseStream(stream)
	sink := io.Writer(dst)
	if recorder != nil {
		sink = io.MultiWriter(dst, recorder.Writer(stream))
	}
	if _, err := io.Copy(sink, &activityReader{r: src, a: a}); err != nil {
		if a.pipesClosedIntentionally() && errors.Is(err, os.ErrClosed) {
			// 回收路径为了结束残余子孙持有的管道而主动关掉了读端：这是有意
			// 收尾（进程组已 SIGKILL），不是日志复制失败，不能污染 copyErr /
			// 把成功任务翻成 failed（V4-10）。
			return
		}
		a.r.logf("runner: 复制 %s 日志失败：%v", name, err)
		a.noteCopyErr(fmt.Errorf("复制 %s: %w", name, err))
	}
}

// closePipes 是回收路径的有意关闭：先置显式状态再关读端，让卡在 io.Copy 上的复制把
// read 的 os.ErrClosed 认成「自己关的」。
func (a *Attempt) closePipes() {
	a.mu.Lock()
	a.pipesClosed = true
	a.mu.Unlock()
	if a.stdoutR != nil {
		_ = a.stdoutR.Close()
	}
	if a.stderrR != nil {
		_ = a.stderrR.Close()
	}
}

func (a *Attempt) pipesClosedIntentionally() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.pipesClosed
}

// noteCopyErr 记录日志流复制的非预期错误（终态要反映，不静默吞）。
func (a *Attempt) noteCopyErr(err error) {
	a.mu.Lock()
	if a.copyErr == nil {
		a.copyErr = err
	}
	a.mu.Unlock()
}

// leaseLoop 每 RenewInterval 续租；deadline（最后一次 ACK + TTL）到点自行停止。
//
// 断线不会让它「立刻成功/无限运行」：renew 发不出去，但 deadline 仍在走，到点
// TERM → grace → KILL 整个进程组。
func (a *Attempt) leaseLoop() {
	renewAt := a.r.clk.Now().Add(a.r.opts.RenewInterval)
	for {
		a.mu.Lock()
		if !a.leaseOK {
			a.mu.Unlock()
			return
		}
		deadline := a.deadline
		a.mu.Unlock()

		next := renewAt
		if !deadline.IsZero() && deadline.Before(next) {
			next = deadline
		}
		// Keep the absolute wake target across registration/scheduling delays.
		timer := a.r.clk.NewTimerAt(next)
		select {
		case <-a.ackWake:
			timer.Stop()
		case <-a.uploadCtx.Done():
			timer.Stop()
			return
		case <-timer.C():
		}

		a.mu.Lock()
		now := a.r.clk.Now()
		if !a.leaseOK {
			a.mu.Unlock()
			return
		}
		expired := !a.deadline.IsZero() && !now.Before(a.deadline)
		a.mu.Unlock()
		if expired {
			a.r.logf("runner: task=%s attempt=%d 租约失联（最后一次 ACK + TTL 到点），TERM/KILL 进程组",
				a.taskID, a.attempt)
			a.stop(protocol.ReasonLeaseExpired, a.r.opts.TermGrace)
			return
		}
		if !now.Before(renewAt) {
			if err := a.r.send(&protocol.LeaseRenewFrame{
				Type: protocol.FrameLeaseRenew, TaskID: a.taskID,
				Attempt: a.attempt, LeaseID: a.leaseID,
			}); err != nil {
				a.r.logf("runner: lease.renew 发送失败（等 deadline 判失联）：%v", err)
			}
			renewAt = now.Add(a.r.opts.RenewInterval)
		}
	}
}

// timeoutLoop 是 lifecycle.timeoutSec：从真 spawn 起算，到点终止并报 timeout。
func (a *Attempt) timeoutLoop(d time.Duration) {
	timer := a.r.clk.NewTimer(d)
	select {
	case <-a.procDone:
		timer.Stop()
	case <-timer.C():
		a.r.logf("runner: task=%s attempt=%d 执行超时（%s），TERM/KILL 进程组",
			a.taskID, a.attempt, d)
		a.stop(protocol.ReasonTimeout, a.r.opts.TermGrace)
	}
}

func (a *Attempt) idleTimeout() time.Duration {
	sec := a.art.Spec.Lifecycle.EffectiveIdleTimeoutSec(int(protocol.Seconds(a.r.opts.IdleTimeout)))
	if sec <= 0 {
		return 0
	}
	return time.Duration(sec) * time.Second
}

func (a *Attempt) idleLoop(d time.Duration) {
	last := a.livenessFingerprint()
	for {
		timer := a.r.clk.NewTimer(d)
		select {
		case <-a.procDone:
			timer.Stop()
			return
		case <-a.activity:
			timer.Stop()
		case <-timer.C():
			if now := a.livenessFingerprint(); now != last {
				last = now
				continue
			}
			a.r.logf("runner: task=%s attempt=%d 无进展（日志、导出目录、workDir 与进程组 CPU 连续 %s 无变化），TERM/KILL 进程组",
				a.taskID, a.attempt, d)
			a.stop(protocol.ReasonNoProgress, a.r.opts.TermGrace)
			return
		}
	}
}

// livenessFingerprint = 日志/导出目录的字节 + workDir 采样 + 进程组累计 CPU：无输出不等于挂死（#772/#797）。
func (a *Attempt) livenessFingerprint() string {
	return fmt.Sprintf("exp=%s;work=%s;cpu=%d;", a.artifactActivity(), a.workActivity(), a.cpuActivity())
}

// cpuActivityStep 是 CPU 累计量的量化单位（jiffies，USER_HZ 约 100）。
const cpuActivityStep = 10

// cpuActivity 按 (pid, starttime) 记已见的最大累计 CPU，再每 cpuActivityStep 个 jiffy 一档：
// 对当前活进程求和会因子进程退出让总和下降、反而被判成「有进展」（#797）。
func (a *Attempt) cpuActivity() int64 {
	a.mu.Lock()
	pgid := a.pgid
	a.mu.Unlock()
	if pgid <= 0 {
		return 0
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0
	}
	a.cpuMu.Lock()
	defer a.cpuMu.Unlock()
	if a.cpuSeen == nil {
		a.cpuSeen = make(map[string]int64, len(entries))
	}
	for _, e := range entries {
		pid, cerr := strconv.Atoi(e.Name())
		if cerr != nil {
			continue
		}
		sample, ok := resultstore.ProcStat(pid)
		if !ok || sample.PGRP != pgid {
			continue
		}
		key := strconv.Itoa(pid) + ":" + strconv.FormatInt(sample.StartTime, 10)
		if sample.CPUTicks > a.cpuSeen[key] {
			a.cpuSeen[key] = sample.CPUTicks
		}
	}
	var cpu int64
	for _, v := range a.cpuSeen {
		cpu += v
	}
	return cpu / cpuActivityStep
}

const workActivityMaxEntries = 256 // workDir 采样上限：idle 每窗口跑一次，代价不能随 workDir 大小走

func (a *Attempt) workActivity() string {
	if a.workDir == "" {
		return ""
	}
	var b strings.Builder
	seen := 0
	if err := filepath.WalkDir(a.workDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return nil
		}
		fmt.Fprintf(&b, "%s:%d:%d;", path, info.Size(), info.ModTime().UnixNano())
		seen++
		if seen >= workActivityMaxEntries {
			return fs.SkipAll
		}
		return nil
	}); err != nil {
		a.r.logf("runner: task=%s attempt=%d 采样 workDir 失败：%v", a.taskID, a.attempt, err)
	}
	return b.String()
}

func (a *Attempt) artifactActivity() string { // 路径 + 大小 + mtime 指纹（不读内容）。
	dir := a.exportDirPath()
	if dir == "" {
		return ""
	}
	var b strings.Builder
	if err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return nil
		}
		fmt.Fprintf(&b, "%s:%d:%d;", path, info.Size(), info.ModTime().UnixNano())
		return nil
	}); err != nil {
		a.r.logf("runner: task=%s attempt=%d 采样导出目录 %s 失败：%v", a.taskID, a.attempt, dir, err)
	}
	return b.String()
}

type activityReader struct {
	r *os.File
	a *Attempt
}

func (ar *activityReader) Read(p []byte) (int, error) {
	n, err := ar.r.Read(p)
	if n > 0 {
		ar.a.noteActivity()
	}
	return n, err
}

func (a *Attempt) noteActivity() {
	select {
	case a.activity <- struct{}{}:
	default:
	}
}

// stop ends the process/emit window. A local lifecycle stop (timeout / no_progress) is not a
// revocation of the hub grant: export/upload/failed keep renewing until a trusted result ACK.
// Actual cancel/expiry always revoke, even if a previous local stop already stopped the process.
func (a *Attempt) stop(reason string, grace time.Duration) {
	revoke := !isLocalLifecycleStop(reason)
	a.mu.Lock()
	alreadyStopping := a.terminating
	a.terminating = true
	a.emitOpen = false
	if revoke {
		a.leaseOK = false
	}
	if !alreadyStopping || revoke {
		a.termReason = reason
		a.grace = grace
	}
	pgid := a.pgid
	a.mu.Unlock()
	if revoke {
		a.cancelUpload()
	}
	a.r.dropToken(a)
	if alreadyStopping {
		return
	}
	if pgid > 0 && !a.groupReapedNow() {
		go a.terminate(pgid, grace) // goroutine-owner: stop(terminate 自等进程组消失)
	}
}

// stopForCancel must also revoke a grant during timeout finalization.
func (a *Attempt) stopForCancel(reason protocol.CancelReason, grace time.Duration) {
	a.stop(string(reason), grace)
}

func (a *Attempt) waitProcess() {
	err := a.proc.Wait()
	a.r.logf("runner: task=%s attempt=%d 进程退出: err=%v", a.taskID, a.attempt, err)
	a.mu.Lock()
	a.finishedAt = a.r.clk.Now()
	a.emitOpen = false // 任务结束（I8）：迟到 emit 一律拒绝
	a.exitCode = exitCodeOf(err)
	a.mu.Unlock()
	a.r.dropToken(a)

	// leader 退出后，孙进程可能还持有管道：给一个 grace 收尾（注入时钟驱动），
	// 之后 KILL 整个组，再关读端，保证日志 copy 一定结束（不弱断言、不无限等待）。
	copyTimer := a.r.clk.NewTimer(a.r.opts.TermGrace)
	select {
	case <-a.copiesDone:
		copyTimer.Stop()
	case <-copyTimer.C():
		a.mu.Lock()
		pgid := a.pgid
		a.mu.Unlock()
		if pgid > 0 {
			if sigErr := signalGroup(pgid, syscall.SIGKILL); sigErr != nil && !errors.Is(sigErr, syscall.ESRCH) {
				a.r.logf("runner: task=%s attempt=%d 对进程组 %d 发 SIGKILL 失败：%v", a.taskID, a.attempt, pgid, sigErr)
			}
		}
		a.closePipes()
		<-a.copiesDone
	}
	close(a.procDone)

	// 槽位只在进程组真正回收后释放：残留子孙也一并收掉。
	a.mu.Lock()
	pgid := a.pgid
	a.mu.Unlock()
	if pgid > 0 && groupAlive(pgid) {
		a.terminate(pgid, a.r.termGrace())
	}
	a.setGroupReaped(pgid <= 0 || !groupAlive(pgid))
}

func (a *Attempt) finalizeResult() {
	a.mu.Lock()
	terminating := a.terminating
	termReason := a.termReason
	leaseOK := a.leaseOK
	exitCode := a.exitCode
	startedAt := a.startedAt
	finishedAt := a.finishedAt
	preCode := a.errCode
	preMsg := a.errMsg
	a.mu.Unlock()

	if terminating && isCancelReason(termReason) {
		// 取消走 cancel.ack，不再发 task.result（中枢已按取消推进）。
		a.setPhase(protocol.TaskPhaseCancelled, termReason, "")
		a.finishRecord(protocol.TaskPhaseCancelled, nil)
		return
	}

	phase := protocol.TaskPhaseSucceeded
	reasonCode := ""
	message := ""
	switch {
	case preCode != "":
		// 启动前失败（HOME/workDir/requirement/files_escape）：不上传任何东西。
		phase = protocol.TaskPhaseFailed
		reasonCode = preCode
		message = preMsg
	case terminating && termReason != "":
		phase = protocol.TaskPhaseFailed
		reasonCode = termReason
		message = fmt.Sprintf("%s（已终止）", termReason)
	case exitCode == nil:
		phase = protocol.TaskPhaseFailed
		reasonCode = protocol.ReasonScriptFailed
		message = "子进程被信号终止（没有退出码）"
	case *exitCode != 0:
		phase = protocol.TaskPhaseFailed
		reasonCode = protocol.ReasonScriptFailed
		message = fmt.Sprintf("脚本退出码 %d", *exitCode)
	}
	a.mu.Lock()
	copyErr := a.copyErr
	a.mu.Unlock()
	if copyErr != nil && phase == protocol.TaskPhaseSucceeded {
		// 日志流复制失败 = 档案不完整，不能诚实地报成功。
		phase = protocol.TaskPhaseFailed
		reasonCode = protocol.ReasonScriptFailed
		message = "日志流复制失败: " + copyErr.Error()
	}

	// Export/upload after process completion (including local timeout) uses the
	// still-live lease; cancel/expiry/preparation failure cannot authorize it.
	priorOutcome := reasonCode
	if preCode == "" && a.record != nil && leaseOK && a.authorized() {
		manifest, err := a.record.ExportDir(a.exportDirPath())
		if err != nil {
			// 枚举/复制失败（symlink、非普通文件、越界、超限）是可判定的确定性
			// 失败：明确 failed/artifact_export_invalid，不伪造成功空列表。
			phase = protocol.TaskPhaseFailed
			reasonCode = protocol.ReasonArtifactExportInvalid
			message = err.Error()
			a.uploadErr = err
		} else {
			a.manifest = manifest
			if !leaseOK || !a.authorized() {
				phase = protocol.TaskPhaseFailed
				reasonCode = protocol.ReasonLeaseExpired
				message = "租约在产物上传前失效"
			} else if uploadErr := a.uploadManifests(manifest); uploadErr != nil {
				phase = protocol.TaskPhaseFailed
				reasonCode = protocol.ReasonArtifactUploadFailed
				message = uploadErr.Error()
				// 终态原因按契约是 artifact_upload_failed，但任务本身的结局不能被盖住（#600）。
				if priorOutcome != "" {
					message = priorOutcome + "；" + message
				}
				a.uploadErr = uploadErr
			}
		}
	}

	a.setPhase(phase, reasonCode, message)
	// Cancellation/deadline can arrive during export or a blocked upload. Do not
	// publish a result assembled under the old snapshot of leaseOK/terminating.
	if !a.authorized() {
		a.mu.Lock()
		reason := a.termReason
		a.mu.Unlock()
		phase = protocol.TaskPhaseFailed
		if isCancelReason(reason) {
			phase = protocol.TaskPhaseCancelled
		}
		if reason == "" {
			reason = protocol.ReasonLeaseExpired
		}
		a.setPhase(phase, reason, "产物/结果阶段授权已停止")
		a.finishRecord(phase, nil)
		a.r.sendCancelAck(&protocol.CancelAckFrame{
			Type: protocol.FrameCancelAck, TaskID: a.taskID, Attempt: a.attempt,
			LeaseID: a.leaseID, Slot: intPtr(a.slot), ProcessGroupReaped: a.groupReapedNow(),
		})
		return
	}
	frame := a.resultFrame(phase, reasonCode, message, startedAt, finishedAt, exitCode)
	a.finishRecord(phase, frame)
	if frame != nil {
		a.r.sendResult(frame)
	}
}

func (a *Attempt) uploadManifests(manifest []resultstore.Manifest) error {
	if len(manifest) == 0 {
		return nil
	}
	if a.r.opts.Upload == nil {
		return errors.New("节点没有配置产物上传客户端")
	}
	for _, m := range manifest {
		if !a.authorized() {
			return context.Canceled
		}
		resp, err := a.r.opts.Upload.Upload(a.uploadCtx, upload.Request{
			TaskID:       a.taskID,
			Attempt:      a.attempt,
			LeaseID:      a.leaseID,
			AttemptToken: a.token,
			Path:         m.Path,
			SHA256:       m.SHA256,
			Size:         m.Size,
			LocalPath:    filepath.Join(a.record.Dir(), filepath.FromSlash(m.Path)),
		})
		if err != nil {
			return err
		}
		a.uploaded = append(a.uploaded, protocol.TaskArtifact{Path: resp.Path, SHA256: resp.SHA256})
	}
	return nil
}

func (a *Attempt) setPhase(phase protocol.TaskPhase, reason, message string) {
	a.mu.Lock()
	a.phase = phase
	a.errCode = reason
	a.errMsg = message
	a.mu.Unlock()
}

// finishRecord 写入终态、托管清单与待确认的 task.result（同一次写，重启后能原样补发）。
func (a *Attempt) finishRecord(phase protocol.TaskPhase, frame *protocol.TaskResultFrame) {
	if a.record == nil {
		return
	}
	a.mu.Lock()
	finishedAt := a.finishedAt
	a.mu.Unlock()
	a.record.SetReaped(a.groupReapedNow())
	if err := a.record.FinishResult(string(phase), a.manifest, finishedAt, frame); err != nil {
		a.r.logf("runner: 写 attempt meta 失败：%v", err)
	}
}

// resultFrame 组装 task.result（artifacts 永远是非 nil 数组）。
func (a *Attempt) resultFrame(phase protocol.TaskPhase, reason, message string,
	startedAt, finishedAt time.Time, exitCode *int) *protocol.TaskResultFrame {
	result := protocol.TaskResult{
		Artifacts: make([]protocol.TaskArtifact, 0, len(a.uploaded)),
	}
	result.Artifacts = append(result.Artifacts, a.uploaded...)
	switch phase {
	case protocol.TaskPhaseSucceeded:
		result.Summary = fmt.Sprintf("%s v%d 执行成功（退出码 0）",
			a.art.Metadata.Name, a.art.Metadata.Version)
	default:
		result.Summary = fmt.Sprintf("%s 执行失败：%s", a.art.Metadata.Name, reason)
		if message != "" {
			result.Summary += "（" + firstLine(message) + "）"
		}
		result.Error = &protocol.TaskResultError{Reason: reason, Message: message}
	}
	return &protocol.TaskResultFrame{
		Type:       protocol.FrameTaskResult,
		TaskID:     a.taskID,
		Attempt:    a.attempt,
		Node:       a.r.opts.NodeName,
		LeaseID:    a.leaseID,
		Phase:      phase,
		ExitCode:   exitCode,
		Result:     result,
		StartedAt:  startedAt,
		FinishedAt: finishedAt,
	}
}

// 只记录状态：终态上报统一走 finalizeResult，避免同一次 attempt 发两条 result。
func (a *Attempt) fail(reason, message string) {
	if reason == "" {
		reason = protocol.ReasonScriptFailed
	}
	now := a.r.clk.Now()
	a.mu.Lock()
	a.exitCode = nil
	a.emitOpen = false
	if a.finishedAt.IsZero() {
		a.finishedAt = now
	}
	if a.startedAt.IsZero() {
		a.startedAt = now
	}
	a.errCode = reason
	a.errMsg = message
	a.phase = protocol.TaskPhaseFailed
	a.mu.Unlock()
	a.r.dropToken(a)
}

func (a *Attempt) groupReapedNow() bool {
	a.groupMu.Lock()
	defer a.groupMu.Unlock()
	return a.groupReaped
}

func (a *Attempt) setGroupReaped(reaped bool) {
	a.groupMu.Lock()
	a.groupReaped = reaped
	a.groupMu.Unlock()
}

// pgidValue 返回持久化的进程组 id（0 = 还没 spawn）。
func (a *Attempt) pgidValue() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.pgid
}

func (a *Attempt) setExportDir(dir string) {
	a.mu.Lock()
	a.exportDir = dir
	a.mu.Unlock()
}

func (a *Attempt) exportDirPath() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.exportDir
}

func isCancelReason(reason string) bool {
	switch protocol.CancelReason(reason) {
	case protocol.CancelReasonUser, protocol.CancelReasonAbandonedByUser, protocol.CancelReasonInfra:
		return true
	}
	return false
}

func isLocalLifecycleStop(reason string) bool {
	return reason == protocol.ReasonTimeout || reason == protocol.ReasonNoProgress
}

// exitCodeOf 把 Wait 错误翻成退出码；被信号杀死返回 nil（wire 上省略）。
func exitCodeOf(err error) *int {
	if err == nil {
		zero := 0
		return &zero
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return nil
		}
		code := ee.ExitCode()
		if code < 0 {
			return nil
		}
		return &code
	}
	return nil
}

// reapConfirmWindow / reapConfirmInterval 是 SIGKILL 之后确认「进程组真的消失」
// 的**真实时间**有界窗口。SIGKILL 不可捕获，组内进程必然死亡；剩下的只是内核
// 回收僵尸的时间，所以这个确认不能吃注入时钟（V4-10）。
const (
	reapConfirmWindow   = 2 * time.Second
	reapConfirmInterval = 5 * time.Millisecond
)

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
