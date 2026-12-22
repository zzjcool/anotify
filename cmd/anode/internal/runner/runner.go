// Package runner 是节点上的真实执行运行器：dispatch → accept/reject → lease.grant → 真 shebang exec
// → renew/ack → result/ack / cancel。
//
// 硬不变量（capability.md §8.5 / @decision V4-D4 / SLOT-HANDOFF A3）：
//
//  1. **派发不是授权**：task.dispatch 只做校验 + 原子预留真实空闲槽，没有 token、不执行、不计
//     attempt；只有 lease.grant 才启动进程，grant 里的 attempt 是权威 attempt。
//  2. **只有两种 reject**：stale_config（机器级 revision 真不一致）与 slot_unavailable（无真实空槽/预算
//     吃满）；cache/ref/ns 不得伪装成 stale_config；不能 accept 的派发直接不回应（中枢按租约/重派处理），
//     启动前的确定性错误走 task.result failed。
//  3. **历史绑定栅栏**：lease.ack / cancel / result.ack 都按 (taskId, attempt, leaseId, slot) 精确匹配；
//     旧 attempt 的取消/ACK 不动当前进程、不清新槽。
//  4. **物理事实优先**：槽位账本记录真实占用；重启按持久记录 + pgid 核查，未确认 reaped 的保持
//     busy/unknown，不因内存为空/新 hello 就报 idle；缩预算不假释放存量占用。
package runner

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/zzjcool/anotify/cmd/anode/internal/clock"
	"github.com/zzjcool/anotify/cmd/anode/internal/execenv"
	"github.com/zzjcool/anotify/cmd/anode/internal/hostenv"
	"github.com/zzjcool/anotify/cmd/anode/internal/resultstore"
	"github.com/zzjcool/anotify/cmd/anode/internal/upload"
	"github.com/zzjcool/anotify/internal/artifact"
	"github.com/zzjcool/anotify/internal/protocol"
)

// Sender 是上行帧发送入口（hub.Client 实现；离线时返回 error，不阻塞）。
type Sender interface {
	Send(frame any) error
}

// GuardedSender is an independent result-only transport contract. It must
// evaluate the pure guard at its actual serialized write boundary, not before
// joining a private write queue. false/nil is a local stale-send rejection.
// Send remains available for hello/config/ops, never as a result fallback.
type GuardedSender interface {
	SendGuarded(ctx context.Context, frame any, guard func() bool) (sent bool, err error)
}

// Options 是运行器的装配参数（全部显式注入，便于测试）。
//
// ResultAckWait 是「结果已上报但仍没有 result.ack」的上界：到点释放物理槽位，事实按盘上
// 欠账继续补发（0 = protocol.DefaultLeaseTTL，即中枢默认租约窗口）。中枢静默拒收时没有这条
// 上界，槽位就被永久占死。
//
// 等 ACK 的两条出口（租约撤销 / 这条上界到点）走同一个判据：只有中枢取消（结果不会再被接受）
// 才连事实一起撤；其余情况都只摘执行绑定、保留盘上事实，交给有界补发与送达期限收尾。
// 三个窗口互不等价：节点放手（这条上界）、中枢租约、中枢的 attempt 绑定各自独立，中枢收不收
// 只由后两者决定（见 Recover）。
type Options struct {
	// NodeName 是本节点名（accept/reject/result 的 node 字段；grant.node 必须相等）。
	NodeName string
	// LocalVars 是 anode.yaml 的 vars（来源诊断 local）。
	LocalVars map[string]string
	// Passthrough 是 envPassthrough 名字白名单。
	Passthrough []string
	// Baseline 是启动环境快照（PATH / HOME / 凭证值）。
	Baseline hostenv.Baseline
	// Facts 是节点内置事实（status.*）。
	Facts protocol.NodeFacts
	// Applied 返回机器级生效值（revision / vars / limits / 是否可信）。
	Applied func() (revision string, vars map[string]string, limits protocol.Limits, present bool)
	// AllowsNamespace 是本机授权预检（申报 ∩ 授权）。
	AllowsNamespace func(namespace string) bool
	// LoadArtifact 按 digest 读缓存产物（已通过 digest/refs 校验）。
	LoadArtifact func(digest string) (*artifact.Artifact, error)
	// Results 是系统结果目录（日志 / 托管副本 / meta / GC）。
	Results *resultstore.Store
	// Upload 是产物上行客户端（nil = 不上传；测试可注入 fake）。
	Upload *upload.Client
	// EmitEndpoint 是注入任务的 ANOTIFY_EMIT_ENDPOINT；CLIURL / CLICredentialFile 是独立 CLI 契约变量（#1444，空 = 不注入）。
	EmitEndpoint      string
	CLIURL            string
	CLICredentialFile string
	// DecisionBase 是中枢 HTTP 根（ws:// → http://）：决策 URL 由它拼出。
	DecisionBase string
	// WorkRoot 是系统创建 attempt 目录的父目录（status.workRoot）。
	WorkRoot string
	// Clock 是时钟（默认真实时钟；测试注入假时钟推进 20/60/5）。
	Clock clock.Clock
	// Logf 是诊断日志（可选）。
	Logf func(format string, args ...any)

	// LeaseTTL / RenewInterval / TermGrace 默认取协议常量（生产不得缩小）。LeaseTTL 只是
	// **兜底**：正常路径的 deadline 来自中枢给的 expiresAt（见 leaseDeadline）。
	LeaseTTL      time.Duration
	RenewInterval time.Duration
	TermGrace     time.Duration
	IdleTimeout   time.Duration // 节点默认（anode.yaml idleTimeoutSec）；0 = 关闭。
	ResultAckWait time.Duration
	// ResultResendWindow 是一次 detached 补发在写边界上的超时（0 = DefaultResultResendWindow）。
	ResultResendWindow time.Duration
	// ResultReplayLimit 是一条事实的补发上限（0 = DefaultResultReplayLimit）。
	ResultReplayLimit int
}

// EmitBinding 是 emit 网关需要的「当前运行 attempt」视图。
type EmitBinding struct {
	TaskID       string
	Attempt      int
	LeaseID      string
	Token        string
	Next         []string
	EmitEndpoint string
}

// pendingResult 是已经算出的终态事实（重连只重发事实，绝不重执行）。
type pendingResult struct {
	frame   *protocol.TaskResultFrame // ownership transferred on creation; immutable thereafter
	att     *Attempt                  // unique verified execution, never inferred from current running on ACK
	replays int                       // detached resends, bounded because no lease can bound them
}

// slotEntry 是一条**物理槽位**记录（A3）。
type slotEntry struct {
	index        int
	namespace    string
	capability   string
	taskID       string
	assignmentID string
	proposed     int
	attempt      int
	leaseID      string
	running      bool
	reservedAt   time.Time
	expiresAt    time.Time
	reaped       bool // 历史回收事实（重启恢复的 unknown 记录 reaped=false）
	locks        []artifact.Lock
}

// slotRecord 是历史回收账本的一条（late cancel/ack 用）。
type slotRecord struct {
	taskID  string
	attempt int
	leaseID string
	slot    int
	reaped  bool
}

type reservation struct {
	taskID       string
	assignmentID string
	proposed     int
	namespace    string
	ref          protocol.CapabilityRef
	params       []byte
	nsVars       map[string]string
	nsRevision   string
	cfgRevision  string
	resume       bool
	art          *artifact.Artifact
	slot         int
	locks        []artifact.Lock
	created      time.Time
	expiresAt    time.Time
}

// Runner 是执行运行器（并发安全；帧处理不阻塞 WS 读循环）。
type Runner struct {
	opts  Options
	clk   clock.Clock
	cliMu sync.RWMutex

	mu             sync.Mutex
	sender         Sender
	sendGeneration uint64
	reservations   map[string]*reservation
	running        map[string]*Attempt
	tokens         map[string]*Attempt
	slots          []*slotEntry
	recovering     map[string]resultstore.Record
	recoveryStop   chan struct{}
	history        map[string]*slotRecord
	historyOrder   []string
	pending        map[string]*pendingResult
	pendingCxl     map[string]*protocol.CancelAckFrame
	draining       bool
	closed         bool
	terminating    bool
	lastDrainLog   time.Time
	wg             sync.WaitGroup
}

// maxHistory 是历史回收账本上限（late cancel/ack 的窗口，不是业务状态）。
const maxHistory = 1024

// DefaultResultResendWindow 是一次 detached 补发的写超时：滞留帧不能把整轮 SessionUp 卡死。
const DefaultResultResendWindow = 10 * time.Second

// DefaultResultReplayLimit 是一条事实的补发上限，按「进程内 + 落盘」双记账（Record.ResultReplays）：
// 中枢一直不 ack 时既不能无限重发，也不能每次重启白送一轮。只统计真正写到传输层的那次——
// 写边界判据拒绝（快照已失效）并不消耗额度。
const DefaultResultReplayLimit = 4

// reapWatchWindow / reapWatchInterval 是「终态仍未确认回收」时的后台复核参数。复核只确认内核事实（进程组真的消失）：确认后补发 reaped=true 的 cancel.ack
// 并按现有规则释放槽位；不重跑任务、不改 attempt、不续租。窗口有界，且
// 退出/关闭（recoveryStop）会提前结束，持久记录继续保护重启后的占用。
const (
	reapWatchWindow   = 30 * time.Second
	reapWatchInterval = 20 * time.Millisecond
)

// 恢复出来的历史进程组是终态后的残留，不是还在跑的任务（#750：一条 10 小时前的 pi 进程
// 仍占着 implement 的唯一槽）；两档期限只差在「工作是否可能还有价值」。
const (
	recoveredResidueReclaimAfter = 60 * time.Second
	recoveredRunningReclaimAfter = 10 * time.Minute
)

func New(opts Options) (*Runner, error) {
	if strings.TrimSpace(opts.NodeName) == "" {
		return nil, errors.New("runner: 缺少节点名")
	}
	if opts.Results == nil {
		return nil, errors.New("runner: 缺少结果目录")
	}
	if opts.Applied == nil || opts.AllowsNamespace == nil || opts.LoadArtifact == nil {
		return nil, errors.New("runner: 缺少配置/产物访问入口")
	}
	if opts.Clock == nil {
		opts.Clock = clock.Real{}
	}
	if opts.LeaseTTL <= 0 {
		opts.LeaseTTL = protocol.LeaseTTL
	}
	if opts.RenewInterval <= 0 {
		opts.RenewInterval = protocol.LeaseRenewInterval
	}
	if opts.TermGrace <= 0 {
		opts.TermGrace = protocol.LeaseTermGrace
	}
	if opts.ResultAckWait <= 0 {
		opts.ResultAckWait = protocol.DefaultLeaseTTL
	}
	if opts.ResultResendWindow <= 0 {
		opts.ResultResendWindow = DefaultResultResendWindow
	}
	if opts.ResultReplayLimit <= 0 {
		opts.ResultReplayLimit = DefaultResultReplayLimit
	}
	return &Runner{
		opts:         opts,
		clk:          opts.Clock,
		reservations: map[string]*reservation{},
		running:      map[string]*Attempt{},
		tokens:       map[string]*Attempt{},
		recovering:   map[string]resultstore.Record{},
		recoveryStop: make(chan struct{}),
		history:      map[string]*slotRecord{},
		pending:      map[string]*pendingResult{},
		pendingCxl:   map[string]*protocol.CancelAckFrame{},
	}, nil
}

func (r *Runner) SetCLICredential(url, file string) {
	r.cliMu.Lock()
	r.opts.CLIURL = url
	r.opts.CLICredentialFile = file
	r.cliMu.Unlock()
}

// SetSender 绑定上行发送器（装配顺序：先 New，再建 hub.Client，再绑定）。
func (r *Runner) SetSender(s Sender) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sender = s
	r.sendGeneration++
}

func (r *Runner) logf(format string, args ...any) {
	if r.opts.Logf != nil {
		r.opts.Logf(format, args...)
	}
}

// ActiveTasks 返回当前占用槽位/正在执行的 taskId 集合（GC 用：活动任务不删）。
func (r *Runner) ActiveTasks() map[string]bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]bool, len(r.running)+len(r.reservations))
	for id := range r.running {
		out[id] = true
	}
	for id := range r.reservations {
		out[id] = true
	}
	for _, slot := range r.slots {
		if slot != nil && slot.taskID != "" {
			out[slot.taskID] = true
		}
	}
	return out
}

// Draining 报告是否已进入 drain（升级 / 退出）。
func (r *Runner) Draining() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.draining
}

// MarkTerminating 标记进程已进入停服收尾（SIGTERM 已到）：此后的 CancelDrain 不再恢复接单。
//
// 不能用 closed 代替：closed 要等到 Close，而停服先跑 30s Drain + 5s 网关收尾，
// 那个窗口里还在退出的节点会被一次升级回滚重新开闸（#795 review）。
func (r *Runner) MarkTerminating() {
	r.mu.Lock()
	r.terminating = true
	r.mu.Unlock()
}

// CancelDrain 撤销 Drain 置上的 draining：升级没走完（下载/校验/替换失败、drain 未确认）时恢复接单。
//
// 已经在退出的节点不恢复：进程马上消失，恢复接单只会接一堆干不完的活。
func (r *Runner) CancelDrain(reason string) {
	r.mu.Lock()
	resumed := r.draining && !r.closed && !r.terminating
	if resumed {
		r.draining = false
	}
	r.mu.Unlock()
	if resumed {
		r.logf("runner: 恢复接单（draining=false）：%s", reason)
	}
}

func (r *Runner) logNotServing(kind, taskID string) {
	now := r.clk.Now()
	r.mu.Lock()
	quiet := !r.lastDrainLog.IsZero() && now.Sub(r.lastDrainLog) < time.Second
	r.lastDrainLog = now
	r.mu.Unlock()
	if quiet {
		return
	}
	r.logf("runner: 正在 draining/退出，忽略 %s（task=%s）：升级失败后长期如此说明节点没恢复接单", kind, taskID)
}

// Instances 返回真实物理槽位快照（hello / config.applied 用）：空槽 busy=false；reservation
// （未 grant）busy=true + task/assignment/proposed、**不伪造 leaseId**；运行/未确认回收
// busy=true + task/attempt/leaseId；缩预算后超出的存量占用照样报告，直到真正回收。
func (r *Runner) Instances() []protocol.HelloInstance {
	r.mu.Lock()
	defer r.mu.Unlock()
	total, _, present := r.budgetTotalLocked()
	n := 0
	if present {
		n = total
	}
	// 崩溃恢复的存量占用即使超出当前预算也要报（不能假装空闲）。
	for _, slot := range r.slots {
		if slot != nil && slot.taskID != "" && slot.index+1 > n {
			n = slot.index + 1
		}
	}
	if n == 0 {
		return nil
	}
	out := make([]protocol.HelloInstance, 0, n)
	for i := 0; i < n; i++ {
		idx := i
		inst := protocol.HelloInstance{Slot: &idx}
		var slot *slotEntry
		if i < len(r.slots) {
			slot = r.slots[i]
		}
		if slot == nil || slot.taskID == "" {
			no := false
			inst.Busy = &no
			out = append(out, inst)
			continue
		}
		yes := true
		inst.Busy = &yes
		inst.TaskID = slot.taskID
		if slot.running {
			inst.Attempt = slot.attempt
			inst.LeaseID = slot.leaseID
		} else {
			inst.AssignmentID = slot.assignmentID
			inst.ProposedAttempt = slot.proposed
		}
		out = append(out, inst)
	}
	return out
}

// Recover 从持久 attempt 记录恢复物理槽位账本（重启/崩溃后调用）。
//
// 未确认 reaped 的旧执行保持 busy/unknown：不能因为新进程内存为空就报 idle。pgid 还活着 → 占用该槽；pgid 已消失 → 记录为已回收（安全可释放）。
// 活着的孤儿执行同时恢复它持有的节点资源锁（Record.Locks）：重启不是「节点侧第二道闸失明」的窗口。
func (r *Runner) Recover() error {
	r.reportUnreadableMetas()
	records, err := r.opts.Results.UnreapedRecords()
	if err != nil {
		return err
	}
	for _, rec := range records {
		if rec.Slot == nil || *rec.Slot < 0 {
			continue
		}
		r.reclaimPreCheckResidue(rec)
		id := rec.GroupIdentity()
		if !groupAlive(rec.PGID) || id.Reused() {
			if groupAlive(rec.PGID) {
				r.logf("runner: 重启恢复：task=%s attempt=%d 的进程组 %d 已被别人占用（boot_id/starttime 不符，#797），按已回收处理，不 kill",
					rec.TaskID, rec.Attempt, rec.PGID)
			}
			r.recordRecoveredReap(rec)
			continue
		}
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			return nil
		}
		slot := r.ensureSlotLocked(*rec.Slot)
		slot.taskID = rec.TaskID
		slot.namespace = rec.Namespace
		slot.attempt = rec.Attempt
		slot.leaseID = rec.LeaseID
		slot.capability = rec.Capability
		slot.locks = rec.Locks
		slot.running = true
		slot.reaped = false
		slot.reservedAt = r.clk.Now()
		r.addHistoryLocked(&slotRecord{taskID: rec.TaskID, attempt: rec.Attempt, leaseID: rec.LeaseID, slot: *rec.Slot, reaped: false})
		key := resultKey(rec.TaskID, rec.Attempt)
		if _, live := r.recovering[key]; !live {
			r.recovering[key] = rec
			r.wg.Add(1)
			go r.watchRecovered(rec, r.clk.Now().Add(recoveredReclaimDeadline(rec))) // goroutine-owner: Recover(r.wg)
		}
		r.mu.Unlock()
		r.logf("runner: 重启恢复：task=%s attempt=%d slot=%d 的进程组 %d 仍活着，保持 busy", rec.TaskID, rec.Attempt, *rec.Slot, rec.PGID)
	}
	if err := r.recoverPendingAcks(); err != nil {
		r.logf("runner: 恢复待补发 cancel.ack 失败（下次启动再试）：%v", err)
	}
	if err := r.recoverPendingResults(); err != nil {
		r.logf("runner: 恢复待补发 task.result 失败（下次启动再试）：%v", err)
	}
	return nil
}

func (r *Runner) reportUnreadableMetas() {
	issues, err := r.opts.Results.UnreadableMetas()
	if err != nil {
		r.logf("runner: 重启恢复：扫描 meta 失败（按未知处理）：%v", err)
		return
	}
	if len(issues) == 0 {
		return
	}
	r.logf("runner: 重启恢复：%d 个 attempt 的 meta 读不懂，进程组不敢 kill、GC 也不会回收（需人工处理）", len(issues))
	for _, issue := range issues {
		r.logf("runner: 重启恢复：需人工处理 %v", issue)
	}
}

func (r *Runner) recoverPendingResults() error {
	records, err := r.opts.Results.PendingResultAckRecords()
	if err != nil {
		return err
	}
	for _, rec := range records {
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			return nil
		}
		key := resultKey(rec.TaskID, rec.Attempt)
		if _, ok := r.pending[key]; !ok {
			r.pending[key] = &pendingResult{frame: rec.ResultFrame, replays: rec.ResultReplays}
		}
		r.mu.Unlock()
		r.logf("runner: 重启恢复：task=%s attempt=%d 的 task.result 还没人确认，重连后重发（不占槽）", rec.TaskID, rec.Attempt)
	}
	return nil
}

func (r *Runner) recoverPendingAcks() error {
	records, err := r.opts.Results.PendingAckRecords()
	if err != nil {
		return err
	}
	for _, rec := range records {
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			return nil
		}
		r.pendingCxl[resultKey(rec.TaskID, rec.Attempt)] = &protocol.CancelAckFrame{
			Type: protocol.FrameCancelAck, TaskID: rec.TaskID, Attempt: rec.Attempt,
			LeaseID: rec.LeaseID, Slot: intPtr(*rec.Slot), ProcessGroupReaped: true,
		}
		r.addHistoryLocked(&slotRecord{taskID: rec.TaskID, attempt: rec.Attempt, leaseID: rec.LeaseID, slot: *rec.Slot, reaped: true})
		r.mu.Unlock()
		r.logf("runner: 重启恢复：task=%s attempt=%d slot=%d 的回执还没送达，重连后补发（不占槽）", rec.TaskID, rec.Attempt, *rec.Slot)
	}
	return nil
}

// Recovery never renews an old execution lease. It only observes physical death
// and reports the historical binding, even if the task was already terminal.
func (r *Runner) watchRecovered(rec resultstore.Record, deadline time.Time) {
	defer r.wg.Done()
	ticker := time.NewTicker(reapWatchInterval)
	defer ticker.Stop()
	reclaimed := false
	for {
		select {
		case <-r.recoveryStop:
			return
		case <-ticker.C:
			r.mu.Lock()
			_, live := r.recovering[resultKey(rec.TaskID, rec.Attempt)]
			r.mu.Unlock()
			if !live {
				return
			}
			id := rec.GroupIdentity()
			if !groupAlive(rec.PGID) || id.Reused() {
				r.reapRecovered(rec)
				return
			}
			if reclaimed || r.clk.Now().Before(deadline) {
				continue
			}
			reclaimed = true
			if !id.Owned() {
				r.logf("runner: 历史进程组 %d（task=%s attempt=%d slot=%d phase=%s）的 leader 已退出但组里还有成员，pgid 仍被该组占用，照 #750 强制回收",
					rec.PGID, rec.TaskID, rec.Attempt, slotOf(rec), rec.Phase)
			} else {
				r.logf("runner: 历史进程组 %d（task=%s attempt=%d slot=%d phase=%s）超过期限仍在，强制回收（#750）",
					rec.PGID, rec.TaskID, rec.Attempt, slotOf(rec), rec.Phase)
			}
			r.reclaimGroup(rec.PGID, id)
		}
	}
}

// reclaimPreCheckResidue 回收崩溃在 resume 预检窗口的进程组（#927）：它不在 rec.PGID 那条账上
// （task 进程还没 spawn），只能靠独立落盘的 preCheckPgid 认领；不认它这个组就永久占 CPU（#797）。
func (r *Runner) reclaimPreCheckResidue(rec resultstore.Record) {
	pgid := rec.PreCheckPGID
	if pgid <= 0 || !groupAlive(pgid) {
		return
	}
	id := rec.PreCheckIdentity()
	if !id.Reclaimable() {
		r.logf("runner: 重启恢复：task=%s attempt=%d 的预检进程组 %d 已被别人占用（boot_id/starttime 不符，#797），不 kill",
			rec.TaskID, rec.Attempt, pgid)
		return
	}
	r.logf("runner: 重启恢复：task=%s attempt=%d 的 resume 预检进程组 %d 仍在，强制回收（#927）",
		rec.TaskID, rec.Attempt, pgid)
	r.reclaimGroup(pgid, id)
}

// recoveredReclaimDeadline 按「工作是否可能还有价值」选期限。
func recoveredReclaimDeadline(rec resultstore.Record) time.Duration {
	if rec.Phase == "running" {
		return recoveredRunningReclaimAfter
	}
	return recoveredResidueReclaimAfter
}

func slotOf(rec resultstore.Record) int {
	if rec.Slot == nil {
		return -1
	}
	return *rec.Slot
}

// reclaimGroup 是 #750 对「重启后无从跟踪的孤儿」唯一的收割路径：恢复记录没有内存 Attempt。
// id 由调用方按同一批事实显式选出（reclaimPreCheckResidue / watchRecovered），这里只按它守门。
func (r *Runner) reclaimGroup(pgid int, id resultstore.GroupIdentity) {
	if pgid <= 0 || !id.Reclaimable() || !groupAlive(pgid) {
		return
	}
	r.wg.Add(1)
	go func() { // goroutine-owner: reclaimGroup(r.wg)
		defer r.wg.Done()
		terminateGroup(pgid, terminatePlan{
			Grace: r.termGrace(),
			Stop:  r.recoveryStop,
			OnUnreaped: func() {
				select {
				case <-r.recoveryStop:
				default:
					r.logf("runner: 历史进程组 %d SIGKILL 后仍未确认消失（#750），下次启动再查", pgid)
				}
			},
		})
	}()
}

func (r *Runner) reapRecovered(rec resultstore.Record) {
	key := resultKey(rec.TaskID, rec.Attempt)
	r.mu.Lock()
	_, live := r.recovering[key]
	if live {
		delete(r.recovering, key)
	}
	r.mu.Unlock()
	if !live {
		return
	}
	r.recordRecoveredReap(rec)
}

func (r *Runner) recordRecoveredReap(rec resultstore.Record) {
	if err := r.opts.Results.MarkReaped(rec.TaskID, rec.Attempt, true); err != nil {
		r.logf("runner: 持久化历史回收失败：%v", err)
	}
	r.mu.Lock()
	r.addHistoryLocked(&slotRecord{taskID: rec.TaskID, attempt: rec.Attempt, leaseID: rec.LeaseID, slot: *rec.Slot, reaped: true})
	slot := r.ensureSlotLocked(*rec.Slot)
	if slot.taskID == rec.TaskID && slot.attempt == rec.Attempt && slot.leaseID == rec.LeaseID && slot.running {
		r.releaseSlotLocked(*rec.Slot, rec.Capability)
	}
	r.mu.Unlock()
	r.sendCancelAck(&protocol.CancelAckFrame{Type: protocol.FrameCancelAck, TaskID: rec.TaskID, Attempt: rec.Attempt, LeaseID: rec.LeaseID, Slot: intPtr(*rec.Slot), ProcessGroupReaped: true})
}

// ActiveDigests 返回当前执行/已预留任务钉住的产物 digest（缓存 GC 的 keep 集）：
// 这些产物随后还要读，不能被当成「历史版本」回收（#797）。
//
// 只含内存账本里的 running + reservation。重启后 Recover 出来的执行只在槽位账本里
// （它们不再读产物），所以不进来；缓存 GC 要保护的是「还没开始读 / 正在读」的这两类。
func (r *Runner) ActiveDigests() map[string]bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]bool, len(r.running)+len(r.reservations))
	for _, att := range r.running {
		if att.ref.Digest != "" {
			out[att.ref.Digest] = true
		}
	}
	for _, res := range r.reservations {
		if res.ref.Digest != "" {
			out[res.ref.Digest] = true
		}
	}
	return out
}

// HandleDispatch 处理 task.dispatch：只做校验与真实槽位预留，不发 token、不执行。
func (r *Runner) HandleDispatch(f *protocol.TaskDispatchFrame) {
	if err := protocol.ValidateDispatch(f); err != nil {
		r.logf("runner: 忽略不合法的 task.dispatch：%v", err)
		return
	}
	r.mu.Lock()
	if r.draining || r.closed {
		r.mu.Unlock()
		r.logNotServing("task.dispatch", f.TaskID)
		return
	}
	r.pruneReservationsLocked()
	if res, ok := r.reservations[f.TaskID]; ok {
		if res.assignmentID == f.AssignmentID && res.proposed == f.ProposedAttempt {
			slot := res.slot
			r.mu.Unlock()
			r.sendAccept(f, slot)
			return
		}
		r.mu.Unlock()
		r.logf("runner: task=%s 已有不同 assignment 的预留（%s/%d），忽略 dispatch %s/%d",
			f.TaskID, res.assignmentID, res.proposed, f.AssignmentID, f.ProposedAttempt)
		return
	}
	if _, ok := r.running[f.TaskID]; ok {
		r.mu.Unlock()
		r.logf("runner: task=%s 已在执行，忽略重复 dispatch（不重复 accept）", f.TaskID)
		return
	}
	appliedRev, _, _, present := r.opts.Applied()
	stale := !present || appliedRev != f.ConfigRevision
	r.mu.Unlock()

	if stale {
		// 唯一合法的配置类拒绝：机器级配置还没 applied / revision 不一致。
		if err := r.send(&protocol.TaskRejectFrame{
			Type:            protocol.FrameTaskReject,
			TaskID:          f.TaskID,
			AssignmentID:    f.AssignmentID,
			ProposedAttempt: f.ProposedAttempt,
			Node:            r.opts.NodeName,
			Reason:          protocol.ReasonStaleConfig,
		}); err != nil {
			r.logf("runner: task=%s 发送 stale_config 拒绝失败（中枢会按超时重派）：%v", f.TaskID, err)
		}
		return
	}
	if !r.opts.AllowsNamespace(f.Namespace) {
		r.logf("runner: task=%s 的 ns %q 不在本机授权内，拒绝 accept（无合适的 reject 原因）",
			f.TaskID, f.Namespace)
		return
	}
	art, err := r.opts.LoadArtifact(f.Capability.Digest)
	if err != nil {
		r.logf("runner: task=%s 的产物 %s 不在缓存里，拒绝 accept：%v",
			f.TaskID, f.Capability.Digest, err)
		return
	}
	if art.Metadata.Name != f.Capability.Name ||
		(art.Metadata.Version != 0 && f.Capability.Version != 0 && art.Metadata.Version != f.Capability.Version) {
		r.logf("runner: task=%s 的 capability ref 与缓存产物不一致", f.TaskID)
		return
	}

	r.mu.Lock()
	if r.draining || r.closed {
		r.mu.Unlock()
		return
	}
	if res, ok := r.reservations[f.TaskID]; ok {
		slot := res.slot
		r.mu.Unlock()
		r.sendAccept(f, slot) // 并发下的幂等分支
		return
	}
	_, machineVars, _, _ := r.opts.Applied()
	locks := artifact.ResolveLocksForTask(art.Spec.Concurrency.EffectiveLocks(), machineVars, f.NamespaceVars, f.Params)
	slot, ok := r.acquireSlotLocked(f.TaskID, f.Namespace, f.AssignmentID, f.ProposedAttempt, f.AssignmentExpiresAt,
		art, locks)
	if !ok {
		r.mu.Unlock()
		// 没有真实空槽/预算吃满：正式 reject slot_unavailable（不计 attempt、不授 lease）。
		if err := r.send(&protocol.TaskRejectFrame{
			Type:            protocol.FrameTaskReject,
			TaskID:          f.TaskID,
			AssignmentID:    f.AssignmentID,
			ProposedAttempt: f.ProposedAttempt,
			Node:            r.opts.NodeName,
			Reason:          protocol.ReasonSlotUnavailable,
		}); err != nil {
			r.logf("runner: task=%s 发送 slot_unavailable 拒绝失败（中枢会按超时重派）：%v", f.TaskID, err)
		}
		return
	}
	r.reservations[f.TaskID] = &reservation{
		taskID:       f.TaskID,
		assignmentID: f.AssignmentID,
		proposed:     f.ProposedAttempt,
		namespace:    f.Namespace,
		ref:          f.Capability,
		params:       append([]byte(nil), f.Params...),
		nsVars:       cloneMap(f.NamespaceVars),
		nsRevision:   f.NamespaceVarsRevision,
		cfgRevision:  f.ConfigRevision,
		resume:       f.Resume,
		art:          art,
		slot:         slot,
		locks:        locks,
		created:      r.clk.Now(),
		expiresAt:    f.AssignmentExpiresAt,
	}
	r.mu.Unlock()
	// 不在持锁时发帧（send 自己也要拿锁；持锁发送会自锁）。
	r.sendAccept(f, slot)
}

func (r *Runner) sendAccept(f *protocol.TaskDispatchFrame, slot int) {
	if err := r.send(&protocol.TaskAcceptFrame{
		Type:            protocol.FrameTaskAccept,
		TaskID:          f.TaskID,
		AssignmentID:    f.AssignmentID,
		ProposedAttempt: f.ProposedAttempt,
		Node:            r.opts.NodeName,
		Slot:            &slot,
	}); err != nil {
		r.logf("runner: task=%s 发送 task.accept 失败（预留保留，等中枢重派）：%v", f.TaskID, err)
	}
}

// HandleLeaseGrant 处理 lease.grant：必须匹配 pending reservation 才启动进程。
func (r *Runner) HandleLeaseGrant(f *protocol.LeaseGrantFrame) {
	if err := protocol.ValidateGrant(f); err != nil {
		r.logf("runner: 忽略不合法的 lease.grant：%v", err)
		return
	}
	if f.Node != r.opts.NodeName {
		r.logf("runner: 忽略节点不符的 lease.grant（node=%q）", f.Node)
		return
	}
	r.mu.Lock()
	if r.draining || r.closed {
		r.mu.Unlock()
		r.logNotServing("lease.grant", f.TaskID)
		return
	}
	res, ok := r.reservations[f.TaskID]
	if !ok {
		r.mu.Unlock()
		r.logf("runner: grant 没有对应的 reserved dispatch（task=%s attempt=%d），不启动",
			f.TaskID, f.Attempt)
		return
	}
	if _, running := r.running[f.TaskID]; running {
		r.mu.Unlock()
		r.logf("runner: task=%s 已在执行，忽略重复 grant（不重复执行）", f.TaskID)
		return
	}
	slotOK := f.Slot != nil && *f.Slot == res.slot && f.AssignmentID == res.assignmentID &&
		f.Attempt == res.proposed
	expired := (!res.expiresAt.IsZero() && !r.clk.Now().Before(res.expiresAt)) || !r.clk.Now().Before(f.ExpiresAt)
	if !slotOK || expired {
		// Only an expired grant with this exact binding owns this reservation.
		// Wrong/old assignments, slots and attempts must not release a newer one.
		if slotOK && expired {
			delete(r.reservations, f.TaskID)
			r.releaseSlotLocked(res.slot, res.art.Metadata.Name)
		}
		r.mu.Unlock()
		r.logf("runner: grant 与 reservation 不匹配/已过期（task=%s attempt=%d slot=%v），不执行",
			f.TaskID, f.Attempt, f.Slot)
		// No execution was authorized locally. Reporting this grant as a result
		// would alias a later legal execution's task/attempt-only result ACK.
		return
	}
	delete(r.reservations, f.TaskID)
	slot := r.ensureSlotLocked(res.slot)
	slot.running = true
	slot.attempt = f.Attempt
	slot.leaseID = f.LeaseID
	slot.reaped = false
	att := newAttempt(r, res, f)
	r.running[f.TaskID] = att
	r.tokens[f.AttemptToken] = att
	r.mu.Unlock()

	r.wg.Add(1)
	go func() { // goroutine-owner: HandleLeaseGrant(r.wg)
		defer r.wg.Done()
		att.run()
	}()
}

// leaseDeadline 把 wire 上的绝对到期时刻翻成本地 deadline：用中枢给的 expiresAt 而不是本地
// 常量（中枢租约可配、默认 180s，节点按 60s 自算就会在中枢还认这次执行时 TERM/KILL 它，#661）。
// 时钟偏差保护：节点快几十秒时刚到的 ACK 可能看起来已过期，那种情况退回「now + 一个续租周期」。
func (r *Runner) leaseDeadline(expiresAt time.Time) time.Time {
	now := r.clk.Now()
	if expiresAt.IsZero() {
		return now.Add(r.opts.LeaseTTL)
	}
	if floor := now.Add(r.opts.RenewInterval); !expiresAt.After(floor) {
		return floor
	}
	return expiresAt
}

// HandleLeaseAck 更新本地 deadline（中枢给的 expiresAt）；旧 lease 的 ACK 不动新 attempt。
//
// accepted=false 是**显式否定**（#791）：授权已作废，立刻收敛本地执行（TERM → grace → KILL），
// 不再续租、不再重发——它描述业务结论，不是链路故障，所以绝不断连接。
func (r *Runner) HandleLeaseAck(f *protocol.LeaseAckFrame) {
	if f == nil || f.Type != protocol.FrameLeaseAck {
		return
	}
	r.mu.Lock()
	att := r.running[f.TaskID]
	r.mu.Unlock()
	if att == nil {
		return
	}
	if att.attempt != f.Attempt || att.leaseID != f.LeaseID {
		r.logf("runner: 忽略过期 lease.ack（task=%s attempt=%d lease=%s）",
			f.TaskID, f.Attempt, f.LeaseID)
		return
	}
	if f.Rejected() {
		r.logf("runner: task=%s attempt=%d 续租被中枢显式拒绝（%s），TERM/KILL 进程组",
			f.TaskID, f.Attempt, f.Reason)
		att.stop(protocol.ReasonLeaseExpired, r.opts.TermGrace)
		return
	}
	att.noteAck(r.leaseDeadline(f.ExpiresAt))
}

// HandleResultAck 匹配 pending 结果（事实已结束，不再重发；accepted 真假都算确认）并冲销盘上欠账。
func (r *Runner) HandleResultAck(f *protocol.ResultAckFrame) {
	if f == nil || f.Type != protocol.FrameResultAck {
		return
	}
	key := resultKey(f.TaskID, f.Attempt)
	r.mu.Lock()
	p, ok := r.pending[key]
	if ok {
		delete(r.pending, key)
		// ACK has task/attempt only on wire; bind it to the pending lease
		// before ending the current attempt, never to an unrelated old result.
		if att := r.running[f.TaskID]; att != nil && att == p.att && att.attempt == f.Attempt && att.leaseID == p.frame.LeaseID {
			att.mu.Lock()
			att.leaseOK = false
			att.emitOpen = false
			att.mu.Unlock()
			att.resultAckOnce.Do(func() { close(att.resultAck) })
			att.cancelUpload()
			// The WS reader can receive a new dispatch immediately after ACK.
			// Make cleanup visible synchronously, only with true physical reap.
			if att.groupReapedNow() {
				r.finishAttemptLocked(att)
			}
		}
	}
	r.mu.Unlock()
	if !ok {
		r.logf("runner: 收到未在等待中的 result.ack（task=%s attempt=%d）", f.TaskID, f.Attempt)
		return
	}
	r.asyncMeta(func() {
		if err := r.opts.Results.MarkResultAckSent(f.TaskID, f.Attempt, true); err != nil {
			r.logf("runner: task=%s attempt=%d 记录 result.ack 已确认失败：%v", f.TaskID, f.Attempt, err)
		}
	})
	if !f.Accepted {
		r.logf("runner: 中枢拒绝结果（%s）：task=%s attempt=%d（不再重发）",
			f.Reason, f.TaskID, f.Attempt)
	}
}

// HandleCancel 处理 task.cancel：按完整历史绑定定位，不误停同 task 新 attempt。
//
// 匹配顺序：当前执行（attempt+leaseId+slot 全等）→ 还没 grant 的 reservation → 历史回收账本
// → 本机无此绑定（reaped=false）；前一个命中就不再往后看。
//
// 中枢一旦请求取消就不再接受这条 attempt 的结果（CompleteTaskAuthorized 在 cancel_requested_at
// 非空时直接拒），所以收到取消就撤掉这条租约名下的 pending 与盘上欠账：留着它就等于每次
// SessionUp 都拿一份中枢不会收的事实去撞。进程与回执的收尾仍由 stop → settleResultAck 负责。
func (r *Runner) HandleCancel(f *protocol.TaskCancelFrame) {
	if err := protocol.ValidateCancel(f); err != nil {
		r.logf("runner: 忽略不合法的 task.cancel：%v", err)
		return
	}
	r.mu.Lock()
	att := r.running[f.TaskID]
	res := r.reservations[f.TaskID]
	hist := r.history[resultKey(f.TaskID, f.Attempt)]
	r.mu.Unlock()

	slotMatches := func(slot int) bool {
		return *f.Slot == slot
	}

	r.discardPendingResult(f.TaskID, f.Attempt, f.LeaseID)

	if att != nil {
		if att.attempt == f.Attempt && att.leaseID == f.LeaseID && slotMatches(att.slot) {
			grace := r.opts.TermGrace
			if f.GraceSec > 0 {
				grace = time.Duration(f.GraceSec) * time.Second
			}
			// Fence authorization synchronously; process reap/ACK remains async.
			att.mu.Lock()
			att.hubCancelled = true
			att.mu.Unlock()
			att.stopForCancel(f.Reason, grace)
			r.mu.Lock()
			if r.closed {
				r.mu.Unlock()
				return
			}
			r.wg.Add(1)
			r.mu.Unlock()
			go func() { // goroutine-owner: HandleCancel(r.wg)
				defer r.wg.Done()
				<-att.done
				r.sendCancelAck(&protocol.CancelAckFrame{
					Type: protocol.FrameCancelAck, TaskID: att.taskID, Attempt: att.attempt,
					LeaseID: att.leaseID, Slot: intPtr(att.slot),
					ProcessGroupReaped: att.groupReapedNow(),
				})
			}()
			return
		}
		// A different current execution must not hide a known historical reap.
		// Report only that exact old binding; never stop/free the current slot.
		reaped := hist != nil && hist.attempt == f.Attempt && hist.leaseID == f.LeaseID && slotMatches(hist.slot) && hist.reaped
		r.sendCancelAck(&protocol.CancelAckFrame{
			Type: protocol.FrameCancelAck, TaskID: f.TaskID, Attempt: f.Attempt,
			LeaseID: f.LeaseID, Slot: f.Slot, ProcessGroupReaped: reaped,
		})
		return
	}

	if res != nil && res.proposed == f.Attempt && slotMatches(res.slot) {
		r.mu.Lock()
		delete(r.reservations, f.TaskID)
		r.releaseSlotLocked(res.slot, res.art.Metadata.Name)
		r.mu.Unlock()
		r.sendCancelAck(&protocol.CancelAckFrame{
			Type: protocol.FrameCancelAck, TaskID: f.TaskID, Attempt: f.Attempt,
			LeaseID: f.LeaseID, Slot: intPtr(res.slot), ProcessGroupReaped: true,
		})
		return
	}

	if hist != nil && hist.attempt == f.Attempt && hist.leaseID == f.LeaseID && slotMatches(hist.slot) && hist.reaped {
		r.sendCancelAck(&protocol.CancelAckFrame{
			Type: protocol.FrameCancelAck, TaskID: f.TaskID, Attempt: f.Attempt,
			LeaseID: f.LeaseID, Slot: intPtr(hist.slot), ProcessGroupReaped: true,
		})
		return
	}

	r.sendCancelAck(&protocol.CancelAckFrame{
		Type: protocol.FrameCancelAck, TaskID: f.TaskID, Attempt: f.Attempt,
		LeaseID: f.LeaseID, Slot: f.Slot, ProcessGroupReaped: false,
	})
}

// SessionUp 在每次 WS 连接建立（hello 已发）后重发未确认的事实（结果/取消回执）。
//
// 只重发**已经算出的事实**：不重新执行、不重新计算 result。pending 里 att=nil 的那些是脱离
// 执行绑定的事实（重启从 meta 恢复、或等 result.ack 超时后摘下来的）：槽位已不在它们手里，
// 重发只按盘上欠账走，中枢对同事实重放是幂等的。
func (r *Runner) SessionUp() {
	r.mu.Lock()
	r.sendGeneration++
	generation := r.sendGeneration
	results := make([]*pendingResult, 0, len(r.pending))
	for _, p := range r.pending {
		results = append(results, p)
	}
	cancels := make([]*protocol.CancelAckFrame, 0, len(r.pendingCxl))
	for _, c := range r.pendingCxl {
		cancels = append(cancels, c)
	}
	r.mu.Unlock()
	sort.Slice(results, func(i, j int) bool {
		if results[i].frame.TaskID != results[j].frame.TaskID {
			return results[i].frame.TaskID < results[j].frame.TaskID
		}
		return results[i].frame.Attempt < results[j].frame.Attempt
	})
	for _, p := range results {
		if err := r.sendResultFrame(p, generation); err != nil {
			r.logf("runner: 重发 task.result 失败（保留待下次连接）：%v", err)
			return
		}
	}
	for _, c := range cancels {
		if err := r.send(c); err != nil {
			r.logf("runner: 重发 cancel.ack 失败（保留待下次连接）：%v", err)
			return
		}
		r.mu.Lock()
		delete(r.pendingCxl, resultKey(c.TaskID, c.Attempt))
		r.mu.Unlock()
		r.markAckSent(c)
	}
}

// LookupEmit 按令牌查「当前运行」的 attempt（emit 网关的本地预检）。
//
// token 一旦 attempt 终止/取消就移除：迟到的 emit 得 task_not_running（I8）。
func (r *Runner) LookupEmit(token string) (EmitBinding, bool) {
	if token == "" {
		return EmitBinding{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	att, ok := r.tokens[token]
	if !ok || !att.emitAllowed() {
		return EmitBinding{}, false
	}
	return EmitBinding{
		TaskID:       att.taskID,
		Attempt:      att.attempt,
		LeaseID:      att.leaseID,
		Token:        att.token,
		Next:         append([]string(nil), att.art.Spec.Next...),
		EmitEndpoint: r.opts.EmitEndpoint,
	}, true
}

// Drain 停止接受新派发，并尽力停止所有在跑 attempt（升级 / 退出用）。
func (r *Runner) Drain(ctx context.Context) {
	r.mu.Lock()
	r.draining = true
	running := make([]*Attempt, 0, len(r.running))
	for _, att := range r.running {
		running = append(running, att)
	}
	reservations := make([]*reservation, 0, len(r.reservations))
	for _, res := range r.reservations {
		reservations = append(reservations, res)
	}
	r.reservations = map[string]*reservation{}
	for _, res := range reservations {
		r.releaseSlotLocked(res.slot, res.art.Metadata.Name)
	}
	recovered := make([]resultstore.Record, 0, len(r.recovering))
	for _, rec := range r.recovering {
		recovered = append(recovered, rec)
	}
	r.mu.Unlock()
	for _, att := range running {
		att.stopForCancel(protocol.CancelReasonInfra, r.opts.TermGrace)
	}
	unreaped := make([]string, 0, len(running)+len(recovered))
	for _, att := range running {
		if !drainAttemptFinished(att, ctx) {
			unreaped = append(unreaped, fmt.Sprintf("%s#%d pgid=%d", att.taskID, att.attempt, att.pgidValue()))
			continue
		}
		// Upgrade/exit drain is also a historical physical reap event. Send it
		// synchronously before allowing binary replacement and restart.
		r.sendCancelAck(&protocol.CancelAckFrame{
			Type: protocol.FrameCancelAck, TaskID: att.taskID, Attempt: att.attempt,
			LeaseID: att.leaseID, Slot: intPtr(att.slot),
			ProcessGroupReaped: att.groupReapedNow(),
		})
	}
	if len(recovered) > 0 {
		stop, release := drainStopFromCtx(ctx)
		defer release()
		for _, rec := range recovered {
			id := rec.GroupIdentity()
			if !groupAlive(rec.PGID) || id.Reused() {
				if id.Reused() && groupAlive(rec.PGID) {
					r.logf("runner: drain：历史进程组 %d（task=%s attempt=%d）的号已被别人占用（boot_id/starttime 不符，#797），不 kill",
						rec.PGID, rec.TaskID, rec.Attempt)
				}
				r.reapRecovered(rec)
				continue
			}
			if !terminateGroup(rec.PGID, terminatePlan{Grace: r.termGrace(), Stop: stop}) {
				unreaped = append(unreaped, fmt.Sprintf("%s#%d pgid=%d", rec.TaskID, rec.Attempt, rec.PGID))
				continue
			}
			r.reapRecovered(rec)
		}
	}
	if len(unreaped) > 0 {
		r.logf("runner: drain 未完成：%d 个执行/残留进程组未确认退出（%s）", len(unreaped), strings.Join(unreaped, ", "))
	}
}

// drainAttemptFinished 在 ctx 与 done 同时 ready 时收尾优先，否则会随机漏发 processGroupReaped ack（#795 review）。
func drainAttemptFinished(att *Attempt, ctx context.Context) bool {
	select {
	case <-att.done:
		return true
	default:
	}
	select {
	case <-att.done:
		return true
	case <-ctx.Done():
	}
	select {
	case <-att.done:
		return true
	default:
		return false
	}
}

func drainStopFromCtx(ctx context.Context) (<-chan struct{}, func()) {
	stop := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(stop) }) }
	context.AfterFunc(ctx, release)
	return stop, release
}

// Close 等待所有 attempt 收尾（进程组回收）。
//
// 先关 recoveryStop 再等：历史残留观察者只在 recoveryStop 关闭时退出，进程组卡在
// 「SIGKILL 后仍未消失」时它们永不退出；反过来先等 wg，Close 就要烧满整个 ctx 才换到
// 同一结论。Drain 已经做过有界确认，确认不了的事实由持久记录（reaped=false + pgid）
// 交给下次启动核查，所以退出时不等观察者（#795 review）。
func (r *Runner) Close(ctx context.Context) {
	r.mu.Lock()
	r.closed = true
	select {
	case <-r.recoveryStop:
	default:
		close(r.recoveryStop)
	}
	r.mu.Unlock()
	done := make(chan struct{})
	go func() { r.wg.Wait(); close(done) }() // goroutine-owner: Close(r.wg.Wait)
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func (r *Runner) budgetLocked() (int, protocol.Limits) {
	total, limits, _ := r.budgetTotalLocked()
	return total, limits
}

// budgetTotalLocked 返回总槽数与「机器级配置是否可信」。
func (r *Runner) budgetTotalLocked() (int, protocol.Limits, bool) {
	_, _, limits, present := r.opts.Applied()
	if !present {
		return 0, limits, false
	}
	total := limits.Total
	if total <= 0 {
		total = protocol.DefaultLimitsTotal
	}
	if total < 0 {
		total = 0
	}
	return total, limits, true
}

// ensureSlotLocked 保证槽位记录存在（不缩容、不丢存量）。
func (r *Runner) ensureSlotLocked(index int) *slotEntry {
	for len(r.slots) <= index {
		r.slots = append(r.slots, &slotEntry{index: len(r.slots)})
	}
	if r.slots[index] == nil {
		r.slots[index] = &slotEntry{index: index}
	}
	return r.slots[index]
}

// acquireSlotLocked 原子预留一个真实空闲槽（只在当前预算范围内分配；节点资源锁被占与槽满同源）。
func (r *Runner) acquireSlotLocked(taskID, namespace, assignmentID string, proposed int, expiresAt time.Time,
	art *artifact.Artifact, locks []artifact.Lock) (int, bool) {
	total, limits := r.budgetLocked()
	name := art.Metadata.Name
	capLimit := -1
	if v, ok := limits.PerCapability[name]; ok && v > 0 {
		capLimit = v
	} else if v, ok := limits.PerCapability[protocol.LimitsWildcard]; ok && v > 0 {
		capLimit = v
	}
	if maxPerNode := art.Spec.Concurrency.EffectiveMaxPerNode(); maxPerNode > 0 {
		if capLimit < 0 || maxPerNode < capLimit {
			capLimit = maxPerNode
		}
	}
	// The complete physical ledger counts, including reaping/recovered and
	// pregrant slots outside a shrunken budget. Empty low slots are not credits.
	occupied, sameCapability := 0, 0
	for _, slot := range r.slots {
		if slot == nil || slot.taskID == "" {
			continue
		}
		occupied++
		if slot.capability == name {
			sameCapability++
		}
		if slotLocksConflict(slot.namespace, slot.locks, namespace, locks) {
			return -1, false
		}
	}
	if occupied >= total || (capLimit >= 0 && sameCapability >= capLimit) {
		return -1, false
	}
	for i := 0; i < total; i++ {
		slot := r.ensureSlotLocked(i)
		if slot.taskID != "" {
			continue
		}
		slot.taskID = taskID
		slot.namespace = namespace
		slot.capability = name
		slot.assignmentID = assignmentID
		slot.proposed = proposed
		slot.reservedAt = r.clk.Now()
		slot.expiresAt = expiresAt
		slot.reaped = false
		slot.locks = locks
		return i, true
	}
	return -1, false
}

func slotLocksConflict(heldNS string, held []artifact.Lock, wantNS string, want []artifact.Lock) bool {
	if len(held) == 0 || len(want) == 0 {
		return false
	}
	if heldNS == "" || wantNS == "" || heldNS == wantNS {
		return artifact.LocksConflict(held, want) != ""
	}
	return artifact.LocksConflict(nodeScopedLocks(held), nodeScopedLocks(want)) != ""
}

func nodeScopedLocks(locks []artifact.Lock) []artifact.Lock {
	var out []artifact.Lock
	for _, l := range locks {
		if l.EffectiveScope() == artifact.LockScopeNode {
			out = append(out, l)
		}
	}
	return out
}

func (r *Runner) releaseSlotLocked(slot int, _ string) {
	if slot < 0 || slot >= len(r.slots) || r.slots[slot] == nil {
		return
	}
	entry := r.slots[slot]
	entry.taskID = ""
	entry.namespace = ""
	entry.capability = ""
	entry.assignmentID = ""
	entry.proposed = 0
	entry.attempt = 0
	entry.leaseID = ""
	entry.locks = nil
	entry.running = false
	entry.expiresAt = time.Time{}
}

// addHistoryLocked 记录历史回收事实（有界 FIFO）。
func (r *Runner) addHistoryLocked(rec *slotRecord) {
	key := resultKey(rec.taskID, rec.attempt)
	if _, ok := r.history[key]; !ok {
		r.historyOrder = append(r.historyOrder, key)
		if len(r.historyOrder) > maxHistory {
			oldest := r.historyOrder[0]
			r.historyOrder = r.historyOrder[1:]
			delete(r.history, oldest)
		}
	}
	r.history[key] = rec
}

// pruneReservationsLocked 丢弃过期预留（中枢没收到 accept 就重派，不能永远占槽）。
func (r *Runner) pruneReservationsLocked() {
	now := r.clk.Now()
	for id, res := range r.reservations {
		expired := !res.expiresAt.IsZero() && !now.Before(res.expiresAt)
		if !expired {
			continue
		}
		delete(r.reservations, id)
		r.releaseSlotLocked(res.slot, res.art.Metadata.Name)
		r.logf("runner: 预留 task=%s 已过派发窗口，释放槽位 %d（从未启动）", id, res.slot)
	}
}

func (r *Runner) finishAttempt(att *Attempt) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.finishAttemptLocked(att)
}

func (r *Runner) finishAttemptLocked(att *Attempt) {
	if cur, ok := r.running[att.taskID]; ok && cur == att {
		delete(r.running, att.taskID)
	}
	if cur, ok := r.tokens[att.token]; ok && cur == att {
		delete(r.tokens, att.token)
	}
	reaped := att.groupReapedNow()
	r.addHistoryLocked(&slotRecord{
		taskID: att.taskID, attempt: att.attempt, leaseID: att.leaseID,
		slot: att.slot, reaped: reaped,
	})
	if reaped {
		if att.slot >= 0 && att.slot < len(r.slots) {
			slot := r.slots[att.slot]
			if slot != nil && slot.running && slot.taskID == att.taskID && slot.attempt == att.attempt && slot.leaseID == att.leaseID {
				r.releaseSlotLocked(att.slot, att.art.Metadata.Name)
			}
		}
	} else {
		r.logf("runner: task=%s attempt=%d 未确认进程组回收，保留物理槽位", att.taskID, att.attempt)
		r.watchReapLocked(att)
	}
}

// watchReapLocked 为「终态未确认回收」起一次有界后台复核（每个 attempt 一次）：确认不了
// 就继续占着槽位（不假释放），内核真的回收了才补 reaped=true 并释放槽位。
func (r *Runner) watchReapLocked(att *Attempt) {
	if r.closed {
		return
	}
	pgid := att.pgidValue()
	if pgid <= 0 {
		return
	}
	att.reapWatchOnce.Do(func() {
		r.wg.Add(1)
		go func() { // goroutine-owner: watchReapLocked(r.wg)
			defer r.wg.Done()
			if !waitGroupGone(pgid, reapWatchWindow, reapWatchInterval, r.recoveryStop, nil) {
				select {
				case <-r.recoveryStop:
					// 关闭/退出：持久记录（reaped=false + pgid）在重启核查时继续保护占用。
				default:
					r.logf("runner: task=%s attempt=%d 进程组 %d 在 %s 复核窗口内仍未确认回收，保持槽位占用",
						att.taskID, att.attempt, pgid, reapWatchWindow)
				}
				return
			}
			r.confirmReap(att, pgid)
		}()
	})
}

// confirmReap 是后台复核确认后的收尾：记录回收事实、补发 reaped=true 的
// cancel.ack，并按现有规则释放仍绑定该 attempt 的物理槽位与历史账本。
func (r *Runner) confirmReap(att *Attempt, pgid int) {
	if groupAlive(pgid) {
		return
	}
	att.setGroupReaped(true)
	if err := r.opts.Results.MarkReaped(att.taskID, att.attempt, true); err != nil {
		r.logf("runner: task=%s attempt=%d 补记回收事实失败：%v", att.taskID, att.attempt, err)
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	key := resultKey(att.taskID, att.attempt)
	if hist := r.history[key]; hist != nil && hist.taskID == att.taskID &&
		hist.attempt == att.attempt && hist.leaseID == att.leaseID {
		hist.reaped = true
		hist.slot = att.slot
	} else {
		r.addHistoryLocked(&slotRecord{taskID: att.taskID, attempt: att.attempt, leaseID: att.leaseID, slot: att.slot, reaped: true})
	}
	if att.slot >= 0 && att.slot < len(r.slots) {
		slot := r.slots[att.slot]
		// 只有该槽仍绑定这个 attempt 时才释放：后来的租约/执行不能被旧事实冲掉。
		if slot != nil && slot.running && slot.taskID == att.taskID &&
			slot.attempt == att.attempt && slot.leaseID == att.leaseID {
			capability := ""
			if att.art != nil {
				capability = att.art.Metadata.Name
			}
			r.releaseSlotLocked(att.slot, capability)
		}
	}
	r.mu.Unlock()
	r.logf("runner: task=%s attempt=%d 后台复核确认进程组 %d 已回收：补发 cancel.ack 并释放槽位 %d",
		att.taskID, att.attempt, pgid, att.slot)
	r.sendCancelAck(&protocol.CancelAckFrame{
		Type: protocol.FrameCancelAck, TaskID: att.taskID, Attempt: att.attempt,
		LeaseID: att.leaseID, Slot: intPtr(att.slot), ProcessGroupReaped: true,
	})
}

func (r *Runner) send(frame any) error {
	r.mu.Lock()
	s := r.sender
	r.mu.Unlock()
	if s == nil {
		return errors.New("runner: 未绑定上行发送器")
	}
	return s.Send(frame)
}

func (r *Runner) dropToken(att *Attempt) {
	r.mu.Lock()
	if cur, ok := r.tokens[att.token]; ok && cur == att {
		delete(r.tokens, att.token)
	}
	r.mu.Unlock()
}

// sendCancelAck 发送取消回执；离线时保留事实（重连只重发，不重新收进程）。
func (r *Runner) sendCancelAck(frame *protocol.CancelAckFrame) {
	r.markAckOwed(frame)
	if err := r.send(frame); err != nil {
		r.mu.Lock()
		r.pendingCxl[resultKey(frame.TaskID, frame.Attempt)] = frame
		r.mu.Unlock()
		r.logf("runner: cancel.ack 发送失败（保留待重连重发）：%v", err)
		return
	}
	r.markAckSent(frame)
}

// markAckOwed 在发送前置位（含离线尝试）：所以补发的真实保证是「至少尝试发过一次」，finishRecord 落 reaped 到 close(done) 之间被强杀则盘上不欠账（毫秒窗口）。
func (r *Runner) markAckOwed(frame *protocol.CancelAckFrame) {
	if frame == nil || !frame.ProcessGroupReaped {
		return // reaped=false 不是可补发的物理事实
	}
	if err := r.opts.Results.MarkAckOwed(frame.TaskID, frame.Attempt, true); err != nil {
		r.logf("runner: task=%s attempt=%d 记录 cancel.ack 欠账失败：%v", frame.TaskID, frame.Attempt, err)
	}
}

func (r *Runner) markAckSent(frame *protocol.CancelAckFrame) {
	if frame == nil || !frame.ProcessGroupReaped {
		return // reaped=false 不是可补发的物理事实
	}
	if err := r.opts.Results.MarkAckSent(frame.TaskID, frame.Attempt, true); err != nil {
		r.logf("runner: task=%s attempt=%d 记录 cancel.ack 已送达失败：%v", frame.TaskID, frame.Attempt, err)
	}
}

// sendResult records only a result of the unique verified execution. Invalid
// grants cannot create this sending/ACK domain or overwrite its binding.
func (r *Runner) sendResult(frame *protocol.TaskResultFrame) {
	if frame == nil {
		return
	}
	key := resultKey(frame.TaskID, frame.Attempt)
	r.mu.Lock()
	att := r.running[frame.TaskID]
	if att == nil || att.attempt != frame.Attempt || att.leaseID != frame.LeaseID || frame.Node != r.opts.NodeName {
		r.mu.Unlock()
		r.logf("runner: 忽略无唯一执行绑定的 task.result（task=%s attempt=%d）", frame.TaskID, frame.Attempt)
		return
	}
	p := r.pending[key]
	if p == nil || p.att == nil {
		p = &pendingResult{frame: frame, att: att}
		r.pending[key] = p
	} else if p.att != att {
		r.mu.Unlock()
		r.logf("runner: 不替换已有 task.result binding（task=%s attempt=%d）", frame.TaskID, frame.Attempt)
		return
	}
	generation := r.sendGeneration
	r.mu.Unlock()
	if err := r.sendResultFrame(p, generation); err != nil {
		r.logf("runner: task.result 发送失败（保留待重连重发）：%v", err)
	}
}

func (r *Runner) sendResultFrame(p *pendingResult, generation uint64) error {
	r.mu.Lock()
	s := r.sender
	r.mu.Unlock()
	guarded, ok := s.(GuardedSender)
	if !ok {
		return errors.New("runner: task.result 需要 GuardedSender（禁止旧 Send fallback）")
	}
	key := resultKey(p.frame.TaskID, p.frame.Attempt)
	if p.att == nil {
		if !r.claimResultReplay(p) {
			return nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), r.opts.ResultResendWindow)
		defer cancel()
		sent, err := guarded.SendGuarded(ctx, p.frame, func() bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			return !r.closed && generation == r.sendGeneration && r.pending[key] == p
		})
		if sent {
			r.noteResultReplay(p)
		}
		return err
	}
	// Use a conservative deadline captured before queuing: renewals may extend
	// authorization, but this write never outlives the earlier authorized window.
	att := p.att
	att.mu.Lock()
	remaining := att.deadline.Sub(r.clk.Now())
	att.mu.Unlock()
	ctx, cancel := context.WithTimeout(att.uploadCtx, remaining)
	defer cancel()
	sent, err := guarded.SendGuarded(ctx, p.frame, func() bool {
		// Lock order: runner -> attempt, same as result ACK. Release both before IO
		// so even a synchronous fake receiver can ACK without recursive deadlock.
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.closed || generation != r.sendGeneration || r.pending[resultKey(p.frame.TaskID, p.frame.Attempt)] != p || r.running[p.frame.TaskID] != att {
			return false
		}
		att.mu.Lock()
		defer att.mu.Unlock()
		return att.taskID == p.frame.TaskID && att.attempt == p.frame.Attempt && att.leaseID == p.frame.LeaseID &&
			att.leaseOK && att.uploadCtx.Err() == nil && ctx.Err() == nil && r.clk.Now().Before(att.deadline)
	})
	if err == nil && !sent {
		// Do not delete a replacement pending, reap a physical slot, or turn a stale
		// snapshot into an infrastructure/whole-task retry. Lifecycle owns cleanup.
		r.logf("runner: 丢弃失效 task.result 发送快照（task=%s attempt=%d）", p.frame.TaskID, p.frame.Attempt)
	}
	return err
}

func (r *Runner) pendingResultCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.pending)
}

func (r *Runner) claimResultReplay(p *pendingResult) bool {
	taskID, attempt := p.frame.TaskID, p.frame.Attempt
	key := resultKey(taskID, attempt)
	r.mu.Lock()
	if r.pending[key] != p {
		r.mu.Unlock()
		return false
	}
	if r.resultDeliveryExpired(p.frame) {
		delete(r.pending, key)
		r.mu.Unlock()
		if err := r.opts.Results.DiscardResultOwed(taskID, attempt, p.frame.LeaseID); err != nil {
			r.logf("runner: task=%s attempt=%d 撤销 result 欠账失败：%v", taskID, attempt, err)
		}
		r.logf("runner: task=%s attempt=%d 的 task.result 超过送达期限（%s），放弃这条事实",
			taskID, attempt, resultstore.DefaultResultOwedMaxAge)
		return false
	}
	if p.replays >= r.opts.ResultReplayLimit {
		delete(r.pending, key)
		replays := p.replays
		r.mu.Unlock()
		if err := r.opts.Results.DiscardResultOwed(taskID, attempt, p.frame.LeaseID); err != nil {
			r.logf("runner: task=%s attempt=%d 撤销 result 欠账失败：%v", taskID, attempt, err)
		}
		r.logf("runner: task=%s attempt=%d 的 task.result 补发 %d 次仍无 result.ack，放弃这条事实",
			taskID, attempt, replays)
		return false
	}
	r.mu.Unlock()
	return true
}

// resultDeliveryExpired 与 GC 用同一个送达期限：过了它再补发只会撞中枢的租约。
func (r *Runner) resultDeliveryExpired(frame *protocol.TaskResultFrame) bool {
	reference := frame.FinishedAt
	if reference.IsZero() {
		reference = frame.StartedAt
	}
	return !r.clk.Now().Before(reference.Add(resultstore.DefaultResultOwedMaxAge))
}

func (r *Runner) noteResultReplay(p *pendingResult) {
	taskID, attempt := p.frame.TaskID, p.frame.Attempt
	r.mu.Lock()
	p.replays++
	replays := p.replays
	still := r.pending[resultKey(taskID, attempt)] == p
	r.mu.Unlock()
	if !still {
		return
	}
	if err := r.opts.Results.MarkResultReplay(taskID, attempt, replays); err != nil {
		r.logf("runner: task=%s attempt=%d 记录 result 补发次数失败：%v", taskID, attempt, err)
	}
}

// discardPendingResult 撤销一条中枢不会再接受的 result 欠账。内存 pending 与盘上事实用同一条
// 租约判据，且本机没有这条事实就不落盘（WS 读循环不为无关的取消读一次 meta）。
func (r *Runner) discardPendingResult(taskID string, attempt int, leaseID string) {
	key := resultKey(taskID, attempt)
	r.mu.Lock()
	p := r.pending[key]
	if p == nil || p.frame.LeaseID != leaseID {
		r.mu.Unlock()
		return
	}
	delete(r.pending, key)
	r.mu.Unlock()
	r.asyncMeta(func() {
		if err := r.opts.Results.DiscardResultOwed(taskID, attempt, leaseID); err != nil {
			r.logf("runner: task=%s attempt=%d 撤销 result 欠账失败：%v", taskID, attempt, err)
		}
	})
}

// asyncMeta 把 meta 写入挪出 WS 读循环（慢磁盘不能推迟同一连接上的 lease.ack）；
// Close 会等它收尾，关闭之后到来的调用就地同步写完。
func (r *Runner) asyncMeta(fn func()) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		fn()
		return
	}
	r.wg.Add(1)
	r.mu.Unlock()
	go func() { // goroutine-owner: Runner.trackBackground(r.wg)
		defer r.wg.Done()
		fn()
	}()
}

func (r *Runner) detachPendingResult(taskID string, attempt int, leaseID string) {
	key := resultKey(taskID, attempt)
	r.mu.Lock()
	p := r.pending[key]
	if p == nil || p.att == nil || p.frame.LeaseID != leaseID {
		r.mu.Unlock()
		return
	}
	p.att = nil
	r.mu.Unlock()
	r.logf("runner: task=%s attempt=%d 在 %s 内没有 result.ack，释放物理槽位并按盘上欠账继续补发",
		taskID, attempt, r.opts.ResultAckWait)
}

func resultKey(taskID string, attempt int) string {
	return fmt.Sprintf("%s/%d", taskID, attempt)
}

func cloneMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return map[string]string{}
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func intPtr(v int) *int { return &v }

// decisionURL 拼出决策端点（指向中枢：结局白名单在库里，只有中枢能判定）。
func decisionURL(base, taskID, token string) string {
	if base == "" || taskID == "" || token == "" {
		return ""
	}
	return strings.TrimSuffix(base, "/") + protocol.DecisionPath(taskID)
}

// envInput 组装 attempt 的环境求值输入（快照：启动时取一次）。
func (r *Runner) envInput(att *Attempt) execenv.Input {
	_, vars, _, _ := r.opts.Applied()
	r.cliMu.RLock()
	cliURL, cliCredentialFile := r.opts.CLIURL, r.opts.CLICredentialFile
	r.cliMu.RUnlock()
	return execenv.Input{
		Artifact:      att.art,
		LocalVars:     r.opts.LocalVars,
		MachineVars:   cloneMap(vars),
		NamespaceVars: cloneMap(att.nsVars),
		Passthrough:   append([]string(nil), r.opts.Passthrough...),
		Baseline:      r.opts.Baseline,
		Facts:         r.opts.Facts,
		NodeName:      r.opts.NodeName,
		Params:        att.params,
		Endpoint:      r.opts.EmitEndpoint,
		TaskToken:     att.token,
		TaskID:        att.taskID,
		// 导出目录在 results.Begin 之后才创建（A2），prepare 里再补注入。
		ArtifactDir: att.exportDirPath(),
		// #522：只有 router 任务拿到凭据；execenv 以「两个都非空」为注入条件。
		DecisionToken:     att.decisionToken,
		DecisionURL:       decisionURL(r.opts.DecisionBase, att.taskID, att.decisionToken),
		CLIURL:            cliURL,
		CLICredentialFile: cliCredentialFile,
	}
}
