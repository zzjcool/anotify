package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/zzjcool/anotify/internal/artifact"
	"github.com/zzjcool/anotify/internal/protocol"
)

// 本文件是**认证执行入口**的唯一归属（G1-6C3 / C3a）。
//
// 为什么认证必须在写事务里：旧的公开 GrantLease / RenewLease / CompleteTask 只带 caller 自报的
// nodeID、没有节点凭证，「上层先校验 session 再调 store」的 TOCTOU 里令牌轮换/ns 撤销/任务重派
// 都会让旧 session 把授权写进去。现在每个入口都要 NodeAuthorization（当前 NodeSession 的
// nodeId + token sha256），并在**同一个 BEGIN IMMEDIATE 事务**里重读 token_hash、归属、ns 交集
// 与任务当前执行事实；公开的无认证入口全部退休（不是兼容层），旧签名没有 bypass。

// NodeAuthorization 是一次执行授权请求的**认证身份**。
//
// 它必须由认证层从当前 NodeSession 构造：NodeID 是会话绑定的 nodes.id，NodeTokenHash 是该节点令牌的
// sha256（明文只在发放时存在一次，永不进 store）；禁止从请求体里取 caller 自报的 nodeId 拼一个。
type NodeAuthorization struct {
	NodeID        string
	NodeTokenHash string
}

// validate 校验认证身份形状（空身份一律 fail closed）。
func (a NodeAuthorization) validate() error {
	if a.NodeID == "" || a.NodeTokenHash == "" {
		return fmt.Errorf("%w: 执行授权必须来自已认证的节点会话（nodeId + tokenHash）", ErrNodeIdentityMismatch)
	}
	return nil
}

// authorizeNodeOn 在同一事务/句柄上校验「这还是不是那台机器」。
//
// 返回 nodes.declared_namespaces 原串，供同事务的 namespace 交集判定复用；
// token_hash 比较针对**当前库里的事实**：令牌轮换后旧 session 立刻失效。
func authorizeNodeOn(ctx context.Context, ex queryExec, auth NodeAuthorization) (string, error) {
	if err := auth.validate(); err != nil {
		return "", err
	}
	var (
		tokenHash     string
		rawDeclaredNS string
	)
	err := ex.queryRowContext(ctx,
		`SELECT token_hash, declared_namespaces FROM nodes WHERE id = ?`, auth.NodeID).
		Scan(&tokenHash, &rawDeclaredNS)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("%w: node %s 不存在", ErrNodeIdentityMismatch, auth.NodeID)
	}
	if err != nil {
		return "", fmt.Errorf("执行授权: 读节点身份: %w", err)
	}
	if tokenHash == "" || tokenHash != auth.NodeTokenHash {
		return "", fmt.Errorf("%w: node %s 的令牌与提交者不一致", ErrNodeIdentityMismatch, auth.NodeID)
	}
	return rawDeclaredNS, nil
}

// namespaceAllowedOn 校验节点对任务所属 namespace 的授权（声明 ∩ 授权）。
//
// 缺失 node_configs 行时默认授权 []（默认拒绝，与 AuthorizedNamespaces 同口径），
// 节点自己申报的 ns 交集仍然必须覆盖目标 ns。
func namespaceAllowedOn(ctx context.Context, ex queryExec, nodeID, rawDeclaredNS, namespaceID string) error {
	authorized := []string{}
	var rawAuthorized string
	qerr := ex.queryRowContext(ctx,
		`SELECT namespaces FROM node_configs WHERE node_id = ?`, nodeID).Scan(&rawAuthorized)
	if qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
		return fmt.Errorf("执行授权: 读节点配置: %w", qerr)
	}
	if qerr == nil {
		decoded, derr := decodeStringList(rawAuthorized)
		if derr != nil {
			return fmt.Errorf("执行授权: %w", derr)
		}
		authorized = decoded
	}
	declared, derr := decodeStringList(rawDeclaredNS)
	if derr != nil {
		return fmt.Errorf("执行授权: %w", derr)
	}
	var namespaceName string
	if serr := ex.queryRowContext(ctx,
		`SELECT slug FROM namespaces WHERE id = ?`, namespaceID).Scan(&namespaceName); serr != nil {
		if errors.Is(serr, sql.ErrNoRows) {
			return fmt.Errorf("%w: 任务所属命名空间 %s 不存在", ErrNamespaceRequired, namespaceID)
		}
		return fmt.Errorf("执行授权: 读命名空间: %w", serr)
	}
	if !namespacesAllow(intersectNamespaces(authorized, declared), namespaceName) {
		return fmt.Errorf("%w: 节点 %s 未获授权访问命名空间 %s",
			ErrEmitNamespaceDenied, nodeID, namespaceName)
	}
	return nil
}

// maxPerNodeOn 读任务**钉住的能力版本**里的 concurrency.maxPerNode（跨版本预算是
// pinned 值：执行中的 attempt 不因能力后来改了 concurrency 而改变自己的预算口径）。
//
// 能力行已被删掉（孤儿任务）时给默认值 1，避免把「找不到能力」当成「无限预算」。
func maxPerNodeOn(ctx context.Context, ex queryExec, capabilityID string) (int, error) {
	spec, err := pinnedSpecOn(ctx, ex, capabilityID)
	if err != nil {
		return 0, err
	}
	return spec.Concurrency.EffectiveMaxPerNode(), nil
}

type budgetUsage struct {
	total      int
	capability int
	pinned     int
}

// budgetLayers 是本次要统计的层：没配的层既不查也不判（授权在 BEGIN IMMEDIATE 里，少 2~4 条 SQL）。
type budgetLayers struct {
	total      bool
	capability bool
	pinned     bool
}

// budgetShape 是这台机器对这个能力的预算形状：grant 与 DispatchBudgets 都从这一份派生「哪几层要统计、每层上限多少」。
type budgetShape struct {
	totalLimit  int
	capLimit    int
	capLimited  bool
	pinnedLimit int
}

func budgetShapeFor(limits protocol.Limits, capability string, maxPerNode int) budgetShape {
	total := limits.Total
	if total <= 0 {
		total = protocol.DefaultLimitsTotal
	}
	capLimit, capLimited := limits.PerCapability[capability]
	if !capLimited {
		capLimit, capLimited = limits.PerCapability[NamespaceWildcard]
	}
	return budgetShape{totalLimit: total, capLimit: capLimit, capLimited: capLimited, pinnedLimit: maxPerNode}
}

func (s budgetShape) layers() budgetLayers {
	return budgetLayers{total: s.totalLimit > 0, capability: s.capLimited, pinned: s.pinnedLimit > 0}
}

type budgetExclusion struct {
	slot            int
	taskID          string
	assignmentID    string
	proposedAttempt int
}

// budgetBusyOn 是三层执行预算**唯一**的占用口径（授权与选点共用）：未回收的真实执行（已终态任务不算 #660）+ 未过窗口、任务未终态的真实 busy 预约（#739）；纯中枢侧 assignment 只进选点的软占用层。
func budgetBusyOn(ctx context.Context, ex queryExec, nodeID, namespaceID, capability string,
	excl *budgetExclusion, want budgetLayers, now int64) (budgetUsage, error) {
	// 未回收执行：按**物理槽**去重计占用（同槽多行 = 一条执行，不是多格）；已终态的任务不算（#660 #798）。
	termIn, termArgs := terminalPhaseIn()
	countUnreaped := func(where string, args ...any) (int, error) {
		var n int
		q := `SELECT COUNT(DISTINCT CASE
		               WHEN a.instance_id <> '' THEN a.instance_id
		               WHEN a.slot >= 0 THEN 'slot:' || a.task_id || ':' || a.slot
		               ELSE 'attempt:' || a.task_id || ':' || a.attempt END)
		        FROM task_attempts a JOIN tasks t ON t.id = a.task_id
		       WHERE a.node_id = ? AND a.reaped_at IS NULL AND t.phase NOT IN (` + termIn + `)` + where
		base := append([]any{nodeID}, termArgs...)
		if err := ex.queryRowContext(ctx, q, append(base, args...)...).Scan(&n); err != nil {
			return 0, fmt.Errorf("执行预算: 统计未回收执行: %w", err)
		}
		return n, nil
	}
	// 真实 busy reservation：节点已接受并落进槽账本的候选。窗口过了的预约不是占用（节点自己的
	// 预约同一截止时刻已撤、bindSlotOn 也按可替换处理），终态任务的同理（#739）。
	countReserved := func(where string, args ...any) (int, error) {
		var n int
		q := `SELECT COUNT(*) FROM node_instances i JOIN tasks t ON t.id = i.busy_task
		       WHERE i.node_id = ? AND i.busy_task IS NOT NULL AND i.busy_lease_id = ''
		         AND t.phase NOT IN (` + termIn + `)
		         AND (i.busy_expires_at <= 0 OR i.busy_expires_at > ?)`
		base := append([]any{nodeID}, termArgs...)
		base = append(base, now)
		if excl != nil {
			q += ` AND NOT (i.slot = ? AND i.busy_task = ? AND i.busy_attempt = ?
		                AND i.busy_assignment_id = ?)`
			base = append(base, excl.slot, excl.taskID, excl.proposedAttempt, excl.assignmentID)
		}
		if err := ex.queryRowContext(ctx, q+where, append(base, args...)...).Scan(&n); err != nil {
			return 0, fmt.Errorf("执行预算: 统计 busy reservation: %w", err)
		}
		return n, nil
	}
	busyOn := func(where string, args ...any) (int, error) {
		unreaped, err := countUnreaped(where, args...)
		if err != nil {
			return 0, err
		}
		reserved, err := countReserved(where, args...)
		if err != nil {
			return 0, err
		}
		return unreaped + reserved, nil
	}

	// 两张查询都只追加固定参数后的 where，同一个片段可以两处共用。
	var out budgetUsage
	var err error
	if want.total {
		if out.total, err = busyOn(""); err != nil {
			return budgetUsage{}, err
		}
	}
	if want.capability {
		if out.capability, err = busyOn(` AND t.capability = ?`, capability); err != nil {
			return budgetUsage{}, err
		}
	}
	if want.pinned {
		if out.pinned, err = busyOn(` AND t.namespace_id = ? AND t.capability = ?`, namespaceID, capability); err != nil {
			return budgetUsage{}, err
		}
	}
	return out, nil
}

// pendingProposalsOn 数某节点上「已提议、节点还没报事实」的同能力候选（软占用，只给选点用；当前任务自己的排除在外）。
func pendingProposalsOn(ctx context.Context, ex queryExec, nodeID, namespaceID, capability string,
	excludeTaskID string, now int64, want budgetLayers) (budgetUsage, error) {
	count := func(where string, args ...any) (int, error) {
		q := `SELECT COUNT(*) FROM tasks
		       WHERE node_id = ? AND phase = ? AND cancel_requested_at IS NULL
		         AND assignment_id <> '' AND assignment_expires_at > ? AND id <> ?` + where
		base := []any{nodeID, TaskPending, now, excludeTaskID}
		var n int
		if err := ex.queryRowContext(ctx, q, append(base, args...)...).Scan(&n); err != nil {
			return 0, fmt.Errorf("执行预算: 统计在飞候选: %w", err)
		}
		return n, nil
	}
	var out budgetUsage
	var err error
	if want.total {
		if out.total, err = count(""); err != nil {
			return budgetUsage{}, err
		}
	}
	if want.capability {
		if out.capability, err = count(` AND capability = ?`, capability); err != nil {
			return budgetUsage{}, err
		}
	}
	if want.pinned {
		if out.pinned, err = count(` AND namespace_id = ? AND capability = ?`, namespaceID, capability); err != nil {
			return budgetUsage{}, err
		}
	}
	return out, nil
}

// DispatchNodeBudget 是「还能不能再收一个该能力的任务」的事实：三层 Used 含在飞候选（选点保守、授权不）。
type DispatchNodeBudget struct {
	NodeID string

	// 机器总量（limits.total，local ⊕ node，缺省 DefaultLimitsTotal）。
	TotalUsed  int
	TotalLimit int

	// 按能力名（perCapability / "*"）；CapabilityLimited=false 表示这类预算没配。
	CapabilityUsed    int
	CapabilityLimit   int
	CapabilityLimited bool

	// pinned maxPerNode（同 ns + 同能力名）；PinnedLimit<=0 表示不限。
	PinnedUsed  int
	PinnedLimit int

	LocksBlocked bool
}

// AdmitsOne 报告这台节点这一轮是否还有余量再收一个该能力的候选（三层都还有余量，
// 且该能力的节点资源锁没被同节点在飞执行占着：LocksBlocked 为真时不可再收）。
func (b DispatchNodeBudget) AdmitsOne() bool {
	if b.TotalLimit > 0 && b.TotalUsed+1 > b.TotalLimit {
		return false
	}
	if b.CapabilityLimited && b.CapabilityUsed+1 > b.CapabilityLimit {
		return false
	}
	if b.PinnedLimit > 0 && b.PinnedUsed+1 > b.PinnedLimit {
		return false
	}
	if b.LocksBlocked {
		return false
	}
	return true
}

// OverBy 是超出预算的量（三层之和；有余量 = 0）：全满时按它排先后，四单才不会全堆一台（#681）。
func (b DispatchNodeBudget) OverBy() int {
	over := 0
	if b.TotalLimit > 0 && b.TotalUsed+1 > b.TotalLimit {
		over += b.TotalUsed + 1 - b.TotalLimit
	}
	if b.CapabilityLimited && b.CapabilityUsed+1 > b.CapabilityLimit {
		over += b.CapabilityUsed + 1 - b.CapabilityLimit
	}
	if b.PinnedLimit > 0 && b.PinnedUsed+1 > b.PinnedLimit {
		over += b.PinnedUsed + 1 - b.PinnedLimit
	}
	return over
}

// DispatchBudgets 给派发路径逐节点的预算余量（#681）：grantBudgetOn 的同一份口径 + 在飞候选的软占用；读失败由调用方退让。
func (d *DB) DispatchBudgets(ctx context.Context, t *Task, nodeIDs []string,
	now int64) (map[string]DispatchNodeBudget, error) {
	return d.DispatchBudgetsMemoized(ctx, t, nodeIDs, now, nil)
}

// DispatchBudgetMemo 复用一次 sweep 内**不变**的读：能力 maxPerNode（按 capabilityID）、机器快照与 real
// 占用层（按 node + ns + 能力 + 层集）；在飞候选随本轮派发变化，每次都重算。零值可用；**不得跨 sweep
// 复用**（快照与 real 占用都已变），调用方每轮新建一个。
type DispatchBudgetMemo struct {
	maxPerNode map[string]int
	snapshots  map[string]*machineConfigSnapshot
	real       map[dispatchRealKey]budgetUsage
	locks      map[string][]heldLock
	nsLocks    map[string][]heldLock
	lockSpecs  map[string][]artifact.Lock
}

type dispatchRealKey struct {
	nodeID      string
	namespaceID string
	capability  string
	layers      budgetLayers
}

func (m *DispatchBudgetMemo) pinnedLimitOn(ctx context.Context, ex queryExec, capabilityID string) (int, error) {
	if m.maxPerNode == nil {
		m.maxPerNode = map[string]int{}
	}
	if limit, ok := m.maxPerNode[capabilityID]; ok {
		return limit, nil
	}
	limit, err := maxPerNodeOn(ctx, ex, capabilityID)
	if err != nil {
		return 0, err
	}
	m.maxPerNode[capabilityID] = limit
	return limit, nil
}

func (m *DispatchBudgetMemo) snapshotOn(ctx context.Context, ex queryExec, nodeID string) (*machineConfigSnapshot, error) {
	if m.snapshots == nil {
		m.snapshots = map[string]*machineConfigSnapshot{}
	}
	if snap, ok := m.snapshots[nodeID]; ok {
		return snap, nil
	}
	snap, err := loadMachineSnapshotOn(ctx, ex, nodeID)
	if err != nil {
		return nil, err
	}
	m.snapshots[nodeID] = snap
	return snap, nil
}

func (m *DispatchBudgetMemo) realOn(ctx context.Context, ex queryExec, nodeID, namespaceID, capability string,
	want budgetLayers, now int64) (budgetUsage, error) {
	key := dispatchRealKey{nodeID: nodeID, namespaceID: namespaceID, capability: capability, layers: want}
	if m.real == nil {
		m.real = map[dispatchRealKey]budgetUsage{}
	}
	if used, ok := m.real[key]; ok {
		return used, nil
	}
	used, err := budgetBusyOn(ctx, ex, nodeID, namespaceID, capability, nil, want, now)
	if err != nil {
		return budgetUsage{}, err
	}
	m.real[key] = used
	return used, nil
}

func (m *DispatchBudgetMemo) pinnedLocksOn(ctx context.Context, ex queryExec,
	capabilityID string) ([]artifact.Lock, error) {
	if m.lockSpecs == nil {
		m.lockSpecs = map[string][]artifact.Lock{}
	}
	if locks, ok := m.lockSpecs[capabilityID]; ok {
		return locks, nil
	}
	spec, err := pinnedSpecOn(ctx, ex, capabilityID)
	if err != nil {
		return nil, err
	}
	locks := spec.Concurrency.EffectiveLocks()
	m.lockSpecs[capabilityID] = locks
	return locks, nil
}

// InvalidateNode 失效某节点的真实占用与锁快照（sweep 内向该节点派发后调用，#798）。
func (m *DispatchBudgetMemo) InvalidateNode(nodeID string) {
	if m == nil || nodeID == "" {
		return
	}
	for k := range m.real {
		if k.nodeID == nodeID {
			delete(m.real, k)
		}
	}
	delete(m.locks, nodeID)
	m.nsLocks = nil
}

func (m *DispatchBudgetMemo) heldLocksOn(ctx context.Context, ex queryExec, nodeID string) ([]heldLock, error) {
	if m.locks == nil {
		m.locks = map[string][]heldLock{}
	}
	if held, ok := m.locks[nodeID]; ok {
		return held, nil
	}
	held, err := nodeHeldLocksOn(ctx, ex, nodeID)
	if err != nil {
		return nil, err
	}
	m.locks[nodeID] = held
	return held, nil
}

func (m *DispatchBudgetMemo) nsHeldLocksOn(ctx context.Context, ex queryExec, namespaceID string) ([]heldLock, error) {
	if m.nsLocks == nil {
		m.nsLocks = map[string][]heldLock{}
	}
	if held, ok := m.nsLocks[namespaceID]; ok {
		return held, nil
	}
	held, err := namespaceHeldLocksOn(ctx, ex, namespaceID)
	if err != nil {
		return nil, err
	}
	m.nsLocks[namespaceID] = held
	return held, nil
}

// DispatchBudgetsMemoized 同 DispatchBudgets，但共享 memo（nil = 不共享）。
func (d *DB) DispatchBudgetsMemoized(ctx context.Context, t *Task, nodeIDs []string, now int64,
	memo *DispatchBudgetMemo) (map[string]DispatchNodeBudget, error) {
	out := make(map[string]DispatchNodeBudget, len(nodeIDs))
	if t == nil || len(nodeIDs) == 0 {
		return out, nil
	}
	if err := requireNamespace(t.NamespaceID); err != nil {
		return nil, fmt.Errorf("dispatch budgets: %w", err)
	}
	if now == 0 {
		now = Now()
	}
	if memo == nil {
		memo = &DispatchBudgetMemo{}
	}
	maxPerNode, err := memo.pinnedLimitOn(ctx, d, t.CapabilityID)
	if err != nil {
		return nil, fmt.Errorf("dispatch budgets: %w", err)
	}
	for _, nodeID := range nodeIDs {
		if nodeID == "" {
			continue
		}
		if _, seen := out[nodeID]; seen {
			continue
		}
		snap, serr := memo.snapshotOn(ctx, d, nodeID)
		if serr != nil {
			return nil, fmt.Errorf("dispatch budgets: %w", serr)
		}
		limits, lerr := TypedMachineLimits(snap.limits)
		if lerr != nil {
			return nil, fmt.Errorf("dispatch budgets: node %s: %w", nodeID, lerr)
		}
		shape := budgetShapeFor(limits, t.Capability, maxPerNode)
		real, uerr := memo.realOn(ctx, d, nodeID, t.NamespaceID, t.Capability, shape.layers(), now)
		if uerr != nil {
			return nil, fmt.Errorf("dispatch budgets: %w", uerr)
		}
		inflight, perr := pendingProposalsOn(ctx, d, nodeID, t.NamespaceID, t.Capability, t.ID, now, shape.layers())
		if perr != nil {
			return nil, fmt.Errorf("dispatch budgets: %w", perr)
		}
		declared, lerr := memo.pinnedLocksOn(ctx, d, t.CapabilityID)
		if lerr != nil {
			return nil, fmt.Errorf("dispatch budgets: %w", lerr)
		}
		blocked := false
		if len(declared) > 0 {
			want := artifact.ResolveLocksForTask(declared, snap.vars, t.NamespaceVars, t.Params)
			if nodeWant := filterLocksByScope(want, artifact.LockScopeNode); len(nodeWant) > 0 {
				held, herr := memo.heldLocksOn(ctx, d, nodeID)
				if herr != nil {
					return nil, fmt.Errorf("dispatch budgets: %w", herr)
				}
				if locksBlockedByHolders(held, t.ID, nodeWant) != "" {
					blocked = true
				}
			}
			if !blocked && t.NamespaceID != "" {
				if nsWant := filterLocksByScope(want, artifact.LockScopeNamespace); len(nsWant) > 0 {
					held, herr := memo.nsHeldLocksOn(ctx, d, t.NamespaceID)
					if herr != nil {
						return nil, fmt.Errorf("dispatch budgets: %w", herr)
					}
					if locksBlockedByHolders(held, t.ID, nsWant) != "" {
						blocked = true
					}
				}
			}
		}
		out[nodeID] = DispatchNodeBudget{
			NodeID:            nodeID,
			TotalUsed:         real.total + inflight.total,
			TotalLimit:        shape.totalLimit,
			CapabilityUsed:    real.capability + inflight.capability,
			CapabilityLimit:   shape.capLimit,
			CapabilityLimited: shape.capLimited,
			PinnedUsed:        real.pinned + inflight.pinned,
			PinnedLimit:       shape.pinnedLimit,
			LocksBlocked:      blocked,
		}
	}
	return out, nil
}

// grantBudgetOn 在同一授权事务里执行三层独立的预算（G1-6C3 / D6）：机器总量（limits.total，跨 ns、
// 跨能力）、按能力名（跨 ns 同名，无单列则 "*"）、pinned maxPerNode（同 ns + 同能力名）。占用口径见
// budgetBusyOn（本次自己的同槽预约只排除一次）；拒绝只返回 ErrSlotUnavailable，调用方放回 waiting_for_slot。
func grantBudgetOn(ctx context.Context, ex queryExec, nodeID, taskID, assignmentID string,
	proposedAttempt, slot int, namespaceID, capability string,
	maxPerNode int, limits protocol.Limits, now int64) error {
	shape := budgetShapeFor(limits, capability, maxPerNode)
	used, err := budgetBusyOn(ctx, ex, nodeID, namespaceID, capability, &budgetExclusion{
		slot: slot, taskID: taskID, assignmentID: assignmentID, proposedAttempt: proposedAttempt,
	}, shape.layers(), now)
	if err != nil {
		return err
	}
	if used.total+1 > shape.totalLimit {
		return fmt.Errorf("%w: node %s 机器总量预算已满（%d/%d）",
			ErrSlotUnavailable, nodeID, used.total, shape.totalLimit)
	}
	if shape.capLimited && used.capability+1 > shape.capLimit {
		return fmt.Errorf("%w: node %s 的能力预算 %q 已满（%d/%d）",
			ErrSlotUnavailable, nodeID, capability, used.capability, shape.capLimit)
	}
	if shape.pinnedLimit > 0 && used.pinned+1 > shape.pinnedLimit {
		return fmt.Errorf("%w: node %s 的 pinned per-node 预算 %s/%s 已满（%d/%d）",
			ErrSlotUnavailable, nodeID, namespaceID, capability, used.pinned, shape.pinnedLimit)
	}
	return nil
}

// GrantLeaseAuthorized 授予一次执行租约（**每次执行唯一授权入口**）：认证/授权/预算/绑定/快照都在
// **同一个 BEGIN IMMEDIATE 事务**里完成，没有「先校验再无条件写」的窗口。顺序：节点身份 → 候选三项
// 精确匹配（assignmentId + node + proposedAttempt，stale 只被拒）→ ns 交集 → attempt 预算（超了直接
// 终态）→ 机器配置 applied 事实 → 三层执行预算（grantBudgetOn）→ 节点资源锁闸 → 绑定节点回报的真实
// slot → 落 attempt 机器快照 + 写授权事实。任何失败都不消耗 attempt、不占槽、不伪造 lease；容量拒绝回
// pending + waiting_for_slot；decisionToken 只对声明了 outcomes 的 router 任务非空（#522）。
//
// 锁闸判断的是任务**钉住**的那一版能力正文（不是当前能力行的最新版）：正文里没声明锁的执行不占锁；
// 钉住的那一行已被删也一样（没声明就没有锁，不按「无限占用」处理）。
func (d *DB) GrantLeaseAuthorized(ctx context.Context, auth NodeAuthorization,
	taskID, assignmentID string, proposedAttempt, slot int, now int64) (
	leaseID, attemptToken, decisionToken string, attempt int, expiresAt int64, err error) {
	if taskID == "" {
		return "", "", "", 0, 0, fmt.Errorf("grant lease: taskID required")
	}
	if err := auth.validate(); err != nil {
		return "", "", "", 0, 0, err
	}
	if proposedAttempt <= 0 {
		return "", "", "", 0, 0, fmt.Errorf("%w: grant 必须带候选的 proposedAttempt", ErrNoAssignment)
	}
	if slot < 0 {
		// presence 缺失：没有真实 slot 的 grant 一律不授权（不猜另一个槽）。
		return "", "", "", 0, 0, fmt.Errorf("%w: grant 必须带节点 accept 回报的 slot", ErrSlotUnavailable)
	}
	if now == 0 {
		now = Now()
	}
	// 授权事实先算好（leaseID 要写进 attempt 快照与槽位绑定；token 明文只返回一次）。
	leaseID = newID("lse")
	attemptToken = NewTaskToken()
	tokenHash := hashAttemptToken(attemptToken)
	expiresAt = d.leaseUntil(now)

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return "", "", "", 0, 0, fmt.Errorf("grant lease %s: begin: %w", taskID, err)
	}
	defer func() { _ = tx.Rollback() }()
	ex := txExec{tx: tx}

	// ① 当前节点身份（令牌轮换后旧 session 立刻失效）。
	rawDeclared, err := authorizeNodeOn(ctx, ex, auth)
	if err != nil {
		return "", "", "", 0, 0, err
	}

	// 事务内重读任务（BEGIN IMMEDIATE 下读—写原子），并把 lifecycle 钉在同一事务里。
	var (
		phase                 string
		rowOutcomes           string
		rowAssign             string
		rowAssignExpires      sql.NullInt64
		rowNode               sql.NullString
		rowProposedAttempt    int
		rowAttempt            int
		maxAttempts           int
		capabilityID          sql.NullString
		capability            string
		namespaceID           string
		cancelReq             sql.NullInt64
		namespaceVarsRevision int64
		rowNamespaceVars      string
		rowParams             string
	)
	err = tx.QueryRowContext(ctx,
		`SELECT phase, assignment_id, assignment_expires_at, node_id, proposed_attempt,
		        attempt, max_attempts, capability_id, capability, namespace_id,
		        cancel_requested_at, namespace_vars_revision, namespace_vars, params, outcomes
		   FROM tasks WHERE id = ?`, taskID).
		Scan(&phase, &rowAssign, &rowAssignExpires, &rowNode, &rowProposedAttempt,
			&rowAttempt, &maxAttempts, &capabilityID, &capability, &namespaceID,
			&cancelReq, &namespaceVarsRevision, &rowNamespaceVars, &rowParams, &rowOutcomes)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", "", 0, 0, ErrNotFound
	}
	if err != nil {
		return "", "", "", 0, 0, fmt.Errorf("grant lease %s: read: %w", taskID, err)
	}
	if phase != TaskPending {
		return "", "", "", 0, 0, fmt.Errorf("%w: task %s is %s", ErrInvalidTransition, taskID, phase)
	}
	// 未解析派发失败行（capability_id IS NULL）不是可执行任务：即使有人把它改回 pending
	// 也不能拿到租约（表上的形状 CHECK 会先拒绝这种回写，这里是同一语义的入口护栏）。
	if !capabilityID.Valid || capabilityID.String == "" {
		return "", "", "", 0, 0, fmt.Errorf("%w: task %s 没有解析出的能力行，不能再授执行权", ErrInvalidTransition, taskID)
	}
	if cancelReq.Valid {
		// 取消已经发出：永不再授新执行权（即使它又变回了 pending）。
		return "", "", "", 0, 0, fmt.Errorf("%w: task %s 已请求取消，不再授权", ErrInvalidTransition, taskID)
	}

	// 节点存在/状态必须在授予事务内重查（身份已在 ① 校验过）。
	var (
		nodeName     string
		nodeStat     string
		nodeDraining bool
	)
	if qerr := tx.QueryRowContext(ctx, `SELECT name, status, draining FROM nodes WHERE id = ?`, auth.NodeID).
		Scan(&nodeName, &nodeStat, &nodeDraining); qerr != nil {
		if errors.Is(qerr, sql.ErrNoRows) {
			return "", "", "", 0, 0, fmt.Errorf("%w: node %s", ErrNotFound, auth.NodeID)
		}
		return "", "", "", 0, 0, fmt.Errorf("grant lease %s: read node: %w", taskID, qerr)
	}
	if nodeStat != NodeStatusOnline || nodeDraining {
		return "", "", "", 0, 0, fmt.Errorf("%w: node %s 不接新任务（online=%t draining=%t）",
			ErrInvalidTransition, auth.NodeID, nodeStat == NodeStatusOnline, nodeDraining)
	}

	// ② 候选身份必须精确匹配（assignment + node + proposedAttempt）。
	// 旧/空/错 proposed 的 grant 绝不能清掉新候选，也不能耗尽预算推进终态。
	if rowAssign == "" || rowAssign != assignmentID || !rowNode.Valid || rowNode.String != auth.NodeID {
		return "", "", "", 0, 0, fmt.Errorf("%w: task %s 的 assignment %q 不匹配当前候选 %q（node %s）",
			ErrNoAssignment, taskID, assignmentID, rowAssign, auth.NodeID)
	}
	if rowProposedAttempt != proposedAttempt {
		return "", "", "", 0, 0, fmt.Errorf("%w: task %s 的 proposedAttempt %d != %d",
			ErrNoAssignment, taskID, proposedAttempt, rowProposedAttempt)
	}
	if !rowAssignExpires.Valid || rowAssignExpires.Int64 <= now {
		if _, uerr := tx.ExecContext(ctx,
			`UPDATE tasks SET assignment_id = '', proposed_attempt = 0, assignment_expires_at = NULL,
			        node_id = NULL, node_name = ''
			  WHERE id = ? AND phase = ? AND assignment_id = ? AND node_id = ? AND proposed_attempt = ?`,
			taskID, TaskPending, assignmentID, auth.NodeID, proposedAttempt); uerr != nil {
			return "", "", "", 0, 0, fmt.Errorf("grant lease %s: clear expired assignment: %w", taskID, uerr)
		}
		if cerr := tx.Commit(); cerr != nil {
			return "", "", "", 0, 0, fmt.Errorf("grant lease %s: commit expired assignment: %w", taskID, cerr)
		}
		return "", "", "", 0, 0, fmt.Errorf("%w: task %s 的 assignment %q 已过期", ErrNoAssignment, taskID, assignmentID)
	}
	// ③ namespace 交集在授予事务内重查（assign 之后撤销授权必须生效）。
	if err := namespaceAllowedOn(ctx, ex, auth.NodeID, rawDeclared, namespaceID); err != nil {
		return "", "", "", 0, 0, err
	}

	nextAttempt := rowAttempt + 1
	// 行上预算 <=0（存量/外部改写的形状）按默认值放行**并写回行**，否则同一行会「grant 放行 1/3、回收按 0 判死」（#800）。
	if maxAttempts <= 0 {
		maxAttempts = artifact.DefaultMaxAttempts
	}

	if nextAttempt > maxAttempts {
		// 预算用尽：不再授租约，直接终态。错误码是调度层的 max_attempts_exceeded，
		// 所以相位取 abandoned（不是能力自己的失败）。这条路径还没占过槽。
		if _, uerr := tx.ExecContext(ctx,
			`UPDATE tasks SET assignment_id = '', proposed_attempt = 0, assignment_expires_at = NULL,
			        node_id = NULL, node_name = '',
			        max_attempts = CASE WHEN max_attempts <= 0 THEN ? ELSE max_attempts END
			  WHERE id = ?`, maxAttempts, taskID); uerr != nil {
			return "", "", "", 0, 0, fmt.Errorf("grant lease %s: clear assignment: %w", taskID, uerr)
		}
		if ok, ferr := d.finishTxGuarded(ctx, tx, taskID, TaskPending, TaskAbandoned, "", nil, now); ferr != nil {
			return "", "", "", 0, 0, ferr
		} else if !ok {
			return "", "", "", 0, 0, fmt.Errorf("%w: task %s changed phase concurrently", ErrInvalidTransition, taskID)
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE tasks SET error = ? WHERE id = ?`, protocol.ReasonMaxAttemptsExceeded, taskID); err != nil {
			return "", "", "", 0, 0, fmt.Errorf("grant lease %s: write reason: %w", taskID, err)
		}
		if err := tx.Commit(); err != nil {
			return "", "", "", 0, 0, fmt.Errorf("grant lease %s: commit terminal: %w", taskID, err)
		}
		return "", "", "", 0, 0, fmt.Errorf("%w: task %s used %d/%d attempts",
			ErrMaxAttemptsExceeded, taskID, rowAttempt, maxAttempts)
	}

	// 校验节点机器配置已 apply（同事务，另一处读机器值的地方不存在）。
	snap, serr := loadMachineSnapshotOn(ctx, ex, auth.NodeID)
	if serr != nil {
		return "", "", "", 0, 0, fmt.Errorf("grant lease %s: %w", taskID, serr)
	}
	if snap.needsAppliedFact() && !snap.appliedMatches() {
		// 配置尚未生效：这不是执行失败（不计 attempt、不占槽）。语义与 task.reject 的
		// stale_config 同源（assign 与 grant 之间配置又变了的竞态），任务回 pending
		// + waiting_for_config 并退避，不发热循环。
		if _, uerr := tx.ExecContext(ctx,
			`UPDATE tasks
			    SET assignment_id = '', proposed_attempt = 0, assignment_expires_at = NULL,
			        node_id = NULL, node_name = '',
			        waiting_reason = ?, next_attempt_at = ?
			  WHERE id = ? AND phase = ? AND cancel_requested_at IS NULL`,
			WaitingForConfig, now+StaleConfigBackoff(rowAttempt), taskID, TaskPending); uerr != nil {
			return "", "", "", 0, 0, fmt.Errorf("grant lease %s: write waiting config: %w", taskID, uerr)
		}
		if cerr := tx.Commit(); cerr != nil {
			return "", "", "", 0, 0, fmt.Errorf("grant lease %s: commit waiting config: %w", taskID, cerr)
		}
		return "", "", "", 0, 0, fmt.Errorf("%w: 节点 %s 的机器配置尚未 apply（revision %d, applied %d, hash %q != %q）",
			ErrConfigNotApplied, auth.NodeID, snap.revision, snap.appliedRevision, snap.appliedHash, snap.hash)
	}

	// 节点 accept 这一格本身就是「旧一代不在这格上」的事实（#798），先收敛再算预算。
	if rerr := replaceSupersededSlotOn(ctx, ex, auth.NodeID, slot, taskID, nextAttempt, now); rerr != nil {
		return "", "", "", 0, 0, fmt.Errorf("grant lease %s: %w", taskID, rerr)
	}

	// ⑤ 三层执行预算（同事务内统计 + 拒绝；缩小预算不假释放存量 busy）。
	typedLimits, terr := TypedMachineLimits(snap.limits)
	if terr != nil {
		return "", "", "", 0, 0, fmt.Errorf("grant lease %s: %w", taskID, terr)
	}
	pinnedSpec, merr := pinnedSpecOn(ctx, ex, capabilityID.String)
	if merr != nil {
		return "", "", "", 0, 0, fmt.Errorf("grant lease %s: %w", taskID, merr)
	}
	if berr := grantBudgetOn(ctx, ex, auth.NodeID, taskID, assignmentID, proposedAttempt, slot,
		namespaceID, capability, pinnedSpec.Concurrency.EffectiveMaxPerNode(), typedLimits, now); berr != nil {
		if _, uerr := tx.ExecContext(ctx,
			`UPDATE tasks
			    SET assignment_id = '', proposed_attempt = 0, assignment_expires_at = NULL,
			        node_id = NULL, node_name = '', waiting_reason = ?, next_attempt_at = ?
			  WHERE id = ? AND phase = ? AND cancel_requested_at IS NULL`,
			WaitingForSlot, now+SlotUnavailableBackoff(rowAttempt), taskID, TaskPending); uerr != nil {
			return "", "", "", 0, 0, fmt.Errorf("grant lease %s: write waiting slot: %w", taskID, uerr)
		}
		if cerr := tx.Commit(); cerr != nil {
			return "", "", "", 0, 0, fmt.Errorf("grant lease %s: commit waiting slot: %w", taskID, cerr)
		}
		return "", "", "", 0, 0, berr
	}
	namespaceVars, nverr := decodeStringMap(rowNamespaceVars)
	if nverr != nil {
		return "", "", "", 0, 0, fmt.Errorf("grant lease %s: %w", taskID, nverr)
	}
	wantLocks := declaredLocks(pinnedSpec, snap.vars, namespaceVars, json.RawMessage(rowParams))
	lockName, berr := locksBlockedOn(ctx, ex, auth.NodeID, namespaceID, taskID, wantLocks)
	if berr != nil {
		return "", "", "", 0, 0, fmt.Errorf("grant lease %s: %w", taskID, berr)
	}
	if lockName != "" {
		if _, uerr := tx.ExecContext(ctx,
			`UPDATE tasks
			    SET assignment_id = '', proposed_attempt = 0, assignment_expires_at = NULL,
			        node_id = NULL, node_name = '', waiting_reason = ?, next_attempt_at = ?
			  WHERE id = ? AND phase = ? AND cancel_requested_at IS NULL`,
			WaitingForSlot, now+LockUnavailableBackoff, taskID, TaskPending); uerr != nil {
			return "", "", "", 0, 0, fmt.Errorf("grant lease %s: write waiting slot: %w", taskID, uerr)
		}
		if cerr := tx.Commit(); cerr != nil {
			return "", "", "", 0, 0, fmt.Errorf("grant lease %s: commit waiting slot: %w", taskID, cerr)
		}
		return "", "", "", 0, 0, fmt.Errorf("%w: node %s 的资源锁 %q 已被在飞执行持有",
			ErrResourceLockBusy, auth.NodeID, lockName)
	}
	// slot 上限仍按机器总量判定（真实槽位编号必须落在当前预算内）。
	effectiveTotal := typedLimits.Total
	if effectiveTotal <= 0 {
		effectiveTotal = protocol.DefaultLimitsTotal
	}
	if slot >= effectiveTotal {
		if _, uerr := tx.ExecContext(ctx,
			`UPDATE tasks
			    SET assignment_id = '', proposed_attempt = 0, assignment_expires_at = NULL,
			        node_id = NULL, node_name = '', waiting_reason = ?, next_attempt_at = ?
			  WHERE id = ? AND phase = ? AND cancel_requested_at IS NULL`,
			WaitingForSlot, now+SlotUnavailableBackoff(rowAttempt), taskID, TaskPending); uerr != nil {
			return "", "", "", 0, 0, fmt.Errorf("grant lease %s: write waiting slot: %w", taskID, uerr)
		}
		if cerr := tx.Commit(); cerr != nil {
			return "", "", "", 0, 0, fmt.Errorf("grant lease %s: commit waiting slot: %w", taskID, cerr)
		}
		return "", "", "", 0, 0, fmt.Errorf("%w: node %s slot %d 超出预算（slot=%d/%d）",
			ErrSlotUnavailable, auth.NodeID, slot, slot, effectiveTotal)
	}

	// 把节点 accept 的真实 slot 绑到这次执行（CAS：该 slot 的旧占用未回收则失败）。
	instanceID, lerr := bindSlotOn(ctx, ex, auth.NodeID, slot, taskID, nextAttempt, leaseID,
		assignmentID, proposedAttempt, now)
	if errors.Is(lerr, ErrSlotUnavailable) {
		// 与 task.reject 的 slot_unavailable 同源：不执行、不授 lease、不计 attempt，
		// 任务回 pending + waiting_for_slot，带有界退避（不热循环）。
		if _, uerr := tx.ExecContext(ctx,
			`UPDATE tasks
			    SET assignment_id = '', proposed_attempt = 0, assignment_expires_at = NULL,
			        node_id = NULL, node_name = '', waiting_reason = ?, next_attempt_at = ?
			  WHERE id = ? AND phase = ? AND cancel_requested_at IS NULL`,
			WaitingForSlot, now+SlotUnavailableBackoff(rowAttempt), taskID, TaskPending); uerr != nil {
			return "", "", "", 0, 0, fmt.Errorf("grant lease %s: write waiting slot: %w", taskID, uerr)
		}
		if cerr := tx.Commit(); cerr != nil {
			return "", "", "", 0, 0, fmt.Errorf("grant lease %s: commit waiting slot: %w", taskID, cerr)
		}
		return "", "", "", 0, 0, lerr
	}
	if lerr != nil {
		return "", "", "", 0, 0, fmt.Errorf("grant lease %s: %w", taskID, lerr)
	}

	// 决策凭据（#522）：只有声明了结局表的任务才铸。
	decisionHash := ""
	decisionExpiresAt := sql.NullInt64{}
	if strings.TrimSpace(rowOutcomes) != "" {
		decisionToken = NewTaskToken()
		decisionHash = hashAttemptToken(decisionToken)
		decisionExpiresAt = sql.NullInt64{Int64: now + int64(protocol.DecisionTokenTTL.Seconds()), Valid: true}
	}

	// attempt 快照与任务当前授权事实**同一事务**落盘：两者要么同时存在，要么都不存在。
	if err := insertTaskAttemptOn(ctx, ex, &TaskAttempt{
		CapabilityID:          capabilityID.String,
		TaskID:                taskID,
		Attempt:               nextAttempt,
		NodeID:                auth.NodeID,
		NodeName:              nodeName,
		InstanceID:            instanceID,
		Slot:                  slot,
		LeaseID:               leaseID,
		AttemptTokenHash:      tokenHash,
		ConfigRevision:        snap.revision,
		ConfigHash:            snap.hash,
		MachineVars:           snap.vars,
		MachineVarSources:     snap.varSources,
		MachineLimits:         snap.limits,
		NamespaceVarsRevision: namespaceVarsRevision,
		Phase:                 AttemptPhaseRunning,
		StartedAt:             &now,
	}); err != nil {
		return "", "", "", 0, 0, fmt.Errorf("grant lease %s: %w", taskID, err)
	}

	res, err := tx.ExecContext(ctx,
		`UPDATE tasks
		    SET phase = ?, attempt = ?, assignment_id = '', proposed_attempt = 0,
		        assignment_expires_at = NULL,
		        max_attempts = CASE WHEN max_attempts <= 0 THEN ? ELSE max_attempts END,
		        node_id = ?, node_name = ?, config_revision = ?,
		        lease_id = ?, lease_until = ?, lease_instance_id = ?, attempt_token_hash = ?,
		        decision_token_hash = ?, decision_expires_at = ?,
		        waiting_reason = '', next_attempt_at = NULL, dispatch_stale_rejects = 0,
		        started_at = COALESCE(started_at, ?)
		  WHERE id = ? AND phase = ? AND cancel_requested_at IS NULL`,
		TaskRunning, nextAttempt, maxAttempts, auth.NodeID, nodeName, snap.revision,
		leaseID, expiresAt, instanceID, tokenHash, decisionHash, decisionExpiresAt, now, taskID, TaskPending)
	if err != nil {
		return "", "", "", 0, 0, fmt.Errorf("grant lease %s: write: %w", taskID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", "", "", 0, 0, fmt.Errorf("%w: task %s changed phase concurrently", ErrInvalidTransition, taskID)
	}
	if err := tx.Commit(); err != nil {
		return "", "", "", 0, 0, fmt.Errorf("grant lease %s: commit: %w", taskID, err)
	}
	return leaseID, attemptToken, decisionToken, nextAttempt, expiresAt, nil
}

// RenewLeaseAuthorized 续租（**当前认证身份** + 当前执行事实）。
//
// 同事务判据：nodes.token_hash == auth.NodeTokenHash、任务归 auth.NodeID、ns 交集仍成立、
// phase=running、attempt/lease 相等、**没有取消在飞**、租约未过期（now >= lease_until 一律
// 拒绝——`expiry==now` 不得复活授权）。全部通过才把租约推到 now+生效 TTL（DB.LeaseTTL，默认
// 180s）；任何一项对不上都是 ErrLeaseMismatch，写入零行。wire 的 lease.renew 没有 attemptToken
// 字段：当前认证节点 + attempt + lease 就是它的授权凭据（不发明新字段）。
func (d *DB) RenewLeaseAuthorized(ctx context.Context, auth NodeAuthorization,
	taskID string, attempt int, leaseID string, now int64) (int64, error) {
	if taskID == "" || leaseID == "" {
		return 0, fmt.Errorf("renew lease: taskID/leaseID required")
	}
	if err := auth.validate(); err != nil {
		return 0, err
	}
	if now == 0 {
		now = Now()
	}
	expiresAt := d.leaseUntil(now)

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("renew lease %s: begin: %w", taskID, err)
	}
	defer func() { _ = tx.Rollback() }()
	ex := txExec{tx: tx}

	rawDeclared, err := authorizeNodeOn(ctx, ex, auth)
	if err != nil {
		return 0, err
	}

	var (
		namespaceID  string
		phase        string
		nodeID       sql.NullString
		rowAttempt   int
		rowLease     string
		leaseUntil   sql.NullInt64
		cancelReq    sql.NullInt64
		cancelReason sql.NullString
	)
	err = tx.QueryRowContext(ctx,
		`SELECT namespace_id, phase, node_id, attempt, lease_id, lease_until,
		        cancel_requested_at, cancel_reason
		   FROM tasks WHERE id = ?`, taskID).
		Scan(&namespaceID, &phase, &nodeID, &rowAttempt, &rowLease, &leaseUntil,
			&cancelReq, &cancelReason)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("%w: task %s", ErrLeaseMismatch, taskID)
	}
	if err != nil {
		return 0, fmt.Errorf("renew lease %s: read: %w", taskID, err)
	}
	if phase != TaskRunning {
		return 0, fmt.Errorf("%w: task %s is %s", ErrLeaseMismatch, taskID, phase)
	}
	if !nodeID.Valid || nodeID.String != auth.NodeID {
		return 0, fmt.Errorf("%w: task %s 归节点 %v，不是 %s",
			ErrLeaseMismatch, taskID, nodeID.String, auth.NodeID)
	}
	if rowAttempt != attempt || rowLease != leaseID {
		return 0, fmt.Errorf("%w: task %s attempt/lease 已变（have %d/%s, want %d/%s）",
			ErrLeaseMismatch, taskID, rowAttempt, rowLease, attempt, leaseID)
	}
	if cancelReq.Valid {
		return 0, fmt.Errorf("%w: task %s 已请求取消（%s），执行授权已收回",
			ErrLeaseMismatch, taskID, cancelReason.String)
	}
	if !leaseUntil.Valid || leaseUntil.Int64 <= now {
		// expiry==now 也拒：已经到点的授权不得被一次续租复活。
		return 0, fmt.Errorf("%w: task %s 的租约已过期", ErrLeaseMismatch, taskID)
	}
	if err := namespaceAllowedOn(ctx, ex, auth.NodeID, rawDeclared, namespaceID); err != nil {
		return 0, err
	}

	// 决策凭据的 TTL 跟着租约走（router 可能跑得比 10 分钟久）；已判决的不再续。
	decisionExpiresAt := now + int64(protocol.DecisionTokenTTL.Seconds())
	res, err := tx.ExecContext(ctx,
		`UPDATE tasks SET lease_until = ?,
		        decision_expires_at = CASE
		          WHEN decision_token_hash <> '' AND decision = '' THEN ?
		          ELSE decision_expires_at END
		  WHERE id = ? AND phase = ? AND attempt = ? AND lease_id = ? AND node_id = ?
		    AND cancel_requested_at IS NULL AND lease_until > ?`,
		expiresAt, decisionExpiresAt, taskID, TaskRunning, attempt, leaseID, auth.NodeID, now)
	if err != nil {
		return 0, fmt.Errorf("renew lease %s: %w", taskID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return 0, fmt.Errorf("%w: task %s attempt %d lease %s", ErrLeaseMismatch, taskID, attempt, leaseID)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("renew lease %s: commit: %w", taskID, err)
	}
	return expiresAt, nil
}

// TaskResultDisposition distinguishes a newly committed fact from a read-only ACK.
type TaskResultDisposition string

const (
	TaskResultRecorded  TaskResultDisposition = "recorded"
	TaskResultDuplicate TaskResultDisposition = "duplicate"
)

// CompleteTaskAuthorized 写入一次执行结果（**当前认证身份** + 当前执行事实）。
//
// 五条授权事实全部在同**一**个事务里校验：当前节点凭证、任务归该节点、ns 交集、当前 attempt/lease、
// phase=running、未取消、**租约未过期**。取消在飞时一律拒（ErrTaskNotRunning）：结局由 cancel.ack 裁定。
// 过期租约的 result 必须拒：那一代执行已经失去授权（巡检随时会重派），接受它会与下一次尝试争着写
// 同一行终态，旧执行不得复活。
//
// task.result 没有明文 attemptToken：认证 NodeSession 的实际凭证 + 当前 lease
// 绑定就是该通道的授权依据，不从库里的 token hash 制造 caller 凭证。
// Upload / Emit 已传的 attemptToken 仍按各自通道严格校验，Renew 不变。
// 正常结束 = 子进程已退出：给当前 attempt 落 reaped 事实并只释放它自己绑定的槽。
func (d *DB) CompleteTaskAuthorized(ctx context.Context, auth NodeAuthorization,
	taskID string, attempt int, leaseID string, now int64, result TaskResult) error {
	_, err := d.CompleteTaskClassifiedAuthorized(ctx, auth, taskID, attempt, leaseID, now, result)
	return err
}

// CompleteTaskClassifiedAuthorized is G2's explicit ACK classification. A
// duplicate authenticates the current credential/ns and exact current binding and retained
// task/attempt/node/lease/result evidence, and performs no DML or new-slot mutation.
func (d *DB) CompleteTaskClassifiedAuthorized(ctx context.Context, auth NodeAuthorization,
	taskID string, attempt int, leaseID string, now int64, result TaskResult) (TaskResultDisposition, error) {
	duplicate := false
	if err := d.completeTaskAuthorized(ctx, auth, taskID, attempt, leaseID, now, result, &duplicate); err != nil {
		return "", err
	}
	if duplicate {
		return TaskResultDuplicate, nil
	}
	return TaskResultRecorded, nil
}

func (d *DB) completeTaskAuthorized(ctx context.Context, auth NodeAuthorization,
	taskID string, attempt int, leaseID string, now int64, result TaskResult, duplicate *bool) error {
	if !IsTerminalPhase(result.Phase) || result.Phase == TaskCancelled {
		return fmt.Errorf("%w: result phase must be succeeded|failed|abandoned, got %q",
			ErrInvalidTransition, result.Phase)
	}
	if taskID == "" || leaseID == "" || attempt <= 0 {
		return fmt.Errorf("%w: result 必须带 task/attempt/lease", ErrLeaseMismatch)
	}
	// Node timestamps are process evidence, never the authorization/TTL clock.
	// Only basic order is checked when both facts exist; before-spawn is legal.
	result.StartedAt = result.StartedAt.UTC()
	result.FinishedAt = result.FinishedAt.UTC()
	if !result.StartedAt.IsZero() && !result.FinishedAt.IsZero() && result.StartedAt.After(result.FinishedAt) {
		return fmt.Errorf("%w: result start is after finish", ErrInvalidTransition)
	}
	if err := auth.validate(); err != nil {
		return err
	}
	if now == 0 {
		now = Now()
	}

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("complete task %s: begin: %w", taskID, err)
	}
	defer func() { _ = tx.Rollback() }()
	ex := txExec{tx: tx}

	rawDeclared, err := authorizeNodeOn(ctx, ex, auth)
	if err != nil {
		return err
	}

	var (
		namespaceID     string
		phase           string
		rowAttempt      int
		rowLease        string
		nodeID          sql.NullString
		cancelReq       sql.NullInt64
		rowCancelReason sql.NullString
		leaseUntil      sql.NullInt64
		instanceID      string
		rowResultJSON   string
		acceptedAt      sql.NullInt64
	)
	err = tx.QueryRowContext(ctx,
		`SELECT namespace_id, phase, attempt, lease_id, node_id,
		        cancel_requested_at, cancel_reason, lease_until, lease_instance_id,
		        result_json, result_accepted_at
		   FROM tasks WHERE id = ?`, taskID).
		Scan(&namespaceID, &phase, &rowAttempt, &rowLease, &nodeID,
			&cancelReq, &rowCancelReason, &leaseUntil, &instanceID, &rowResultJSON, &acceptedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("complete task %s: read: %w", taskID, err)
	}
	// Current identity/ns precede both fresh result and historical idempotence.
	if err := namespaceAllowedOn(ctx, ex, auth.NodeID, rawDeclared, namespaceID); err != nil {
		return err
	}
	historical, err := getTaskAttemptOn(ctx, ex, taskID, attempt)
	if errors.Is(err, ErrNotFound) {
		return fmt.Errorf("%w: result attempt %s/%d has no retained binding", ErrLeaseMismatch, taskID, attempt)
	}
	if err != nil {
		return err
	}
	if historical.NodeID != auth.NodeID || historical.LeaseID != leaseID {
		return ErrLeaseMismatch
	}
	if len(historical.ResultJSON) > 0 {
		// Parent C3b clarification: retained history is evidence, not authority to
		// ACK an old attempt once a new current binding exists. Terminal writes clear
		// tasks.lease_id; its immutable CURRENT attempt row retains the exact lease.
		if rowAttempt != attempt || !nodeID.Valid || nodeID.String != auth.NodeID ||
			(rowLease != "" && rowLease != leaseID) || !IsTerminalPhase(phase) || phase != result.Phase {
			return ErrLeaseMismatch
		}
		canonical, err := canonicalManifest(result.Artifacts)
		if err != nil {
			return err
		}
		result.Artifacts = canonical
		encoded, err := json.Marshal(result)
		if err != nil {
			return err
		}
		if string(encoded) != string(historical.ResultJSON) || rowResultJSON != string(encoded) ||
			!acceptedAt.Valid || historical.ResultAcceptedAt == nil || acceptedAt.Int64 != *historical.ResultAcceptedAt {
			return fmt.Errorf("%w: complete retained result differs or is missing", ErrInvalidTransition)
		}
		// Retained typed result references must still exist as exact recorded refs.
		// Phase/history JSON alone is not evidence after manifest facts were GCed.
		var resultRefs int
		if err := ex.queryRowContext(ctx, `SELECT COUNT(*) FROM task_artifact_manifests WHERE task_id=? AND attempt=? AND result_ref=1`, taskID, attempt).Scan(&resultRefs); err != nil {
			return err
		}
		if resultRefs != len(result.Artifacts) {
			return ErrArtifactReference
		}
		for _, ref := range result.Artifacts {
			var n int
			if err := ex.queryRowContext(ctx, `SELECT COUNT(*) FROM task_artifact_manifests WHERE task_id=? AND attempt=? AND path=? AND sha256=? AND result_ref=1`, taskID, attempt, ref.Path, ref.SHA256).Scan(&n); err != nil {
				return err
			}
			if n != 1 {
				return ErrArtifactReference
			}
		}
		*duplicate = true
		// Rollback of this read-only transaction deliberately performs zero DML.
		return nil
	}
	if IsTerminalPhase(phase) {
		return fmt.Errorf("%w: task %s already %s", ErrInvalidTransition, taskID, phase)
	}
	if phase != TaskRunning {
		return fmt.Errorf("%w: task %s is %s", ErrInvalidTransition, taskID, phase)
	}
	if !nodeID.Valid || nodeID.String != auth.NodeID {
		return fmt.Errorf("%w: task %s 归节点 %v，不是 %s",
			ErrLeaseMismatch, taskID, nodeID.String, auth.NodeID)
	}
	if rowAttempt != attempt || rowLease != leaseID {
		return fmt.Errorf("%w: task %s attempt/lease mismatch (have %d/%s, want %d/%s)",
			ErrLeaseMismatch, taskID, rowAttempt, rowLease, attempt, leaseID)
	}
	if cancelReq.Valid {
		return fmt.Errorf("%w: task %s 已请求取消（%s），结果由 cancel.ack 裁定",
			ErrTaskNotRunning, taskID, rowCancelReason.String)
	}
	if !leaseUntil.Valid || leaseUntil.Int64 <= now {
		return fmt.Errorf("%w: task %s 的租约已过期（结果不再被接受）", ErrLeaseMismatch, taskID)
	}

	result, err = validateResultManifestOn(ctx, ex, taskID, attempt, result)
	if err != nil {
		return err
	}
	resultJSON, err := json.Marshal(result)
	if err != nil {
		return err
	}
	artifactsJSON, err := json.Marshal(result.Artifacts)
	if err != nil {
		return err
	}
	startedAt, finishedAt := resultTimeSeconds(result.StartedAt), resultTimeSeconds(result.FinishedAt)
	// started_at 只挡零值：节点上报的非零时刻（含时钟漂移/未来）仍优先，这里不保证「永远保留中枢值」（#800）。
	if _, err := tx.ExecContext(ctx, `UPDATE task_attempts SET artifacts=?,result_json=?,started_at=COALESCE(?,started_at),finished_at=?,result_accepted_at=COALESCE(result_accepted_at,?) WHERE task_id=? AND attempt=?`, string(artifactsJSON), string(resultJSON), startedAt, finishedAt, now, taskID, attempt); err != nil {
		return fmt.Errorf("record attempt result: %w", err)
	}
	for _, a := range result.Artifacts {
		if _, err := tx.ExecContext(ctx, `UPDATE task_artifact_manifests SET result_ref=1 WHERE task_id=? AND attempt=? AND path=? AND sha256=?`, taskID, attempt, a.Path, a.SHA256); err != nil {
			return fmt.Errorf("record result ref: %w", err)
		}
	}
	ok, err := d.finishTxGuarded(ctx, tx, taskID, TaskRunning, result.Phase, result.Summary, result.Artifacts, now)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: task %s changed phase concurrently", ErrInvalidTransition, taskID)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE tasks SET reported = 1, error = ?, result_json = ?, started_at = COALESCE(?,started_at), finished_at = ?, result_accepted_at = COALESCE(result_accepted_at, ?) WHERE id = ?`, normalizeTaskError(result), string(resultJSON), startedAt, finishedAt, now, taskID); err != nil {
		return fmt.Errorf("complete task %s: write result: %w", taskID, err)
	}

	// 正常 result 到达 = 子进程已退出：给**当前** attempt 落 reaped 事实，并只释放它
	// 自己绑定的那个槽。旧 attempt 的槽属于另一条绑定（另一个槽/另一个进程），不动。
	if _, aerr := finishAttemptOn(ctx, ex, taskID, attempt, result.Phase,
		normalizeTaskError(result), now, ReclaimReasonResult, true); aerr != nil && !errors.Is(aerr, ErrNotFound) {
		return fmt.Errorf("complete task %s: %w", taskID, aerr)
	}
	if _, rerr := releaseSlotBindingOn(ctx, ex, auth.NodeID, instanceID, taskID, attempt, now); rerr != nil {
		return fmt.Errorf("complete task %s: %w", taskID, rerr)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("complete task %s: commit: %w", taskID, err)
	}
	return nil
}

// AckCancelAuthorized 处理 `cancel.ack`：**当前认证身份 + 精确历史绑定**（取代只带
// task/attempt/reaped、无法证明「哪一次执行的哪个物理槽」的旧 AckCancel）。语义两种：
//   - **当前 attempt + 取消在飞**：reaped=true 在同一事务里原子终结（按取消原因落
//     cancelled/abandoned）并回收它自己绑定的槽；false 只表示「收到了」，什么都不动。
//   - **其余一切**（历史 attempt / 已重排 / 终态 / 节点主动停掉的 running，#567）：
//     旧授权不必仍 active，但身份 + 历史 node/task/attempt/lease/slot 必须全相符；
//     只写回收事实并释放它自己那一格，**不**碰相位/token/新 attempt/旧 result/emit。
//
// 绑定不符（错 lease/slot/instance/节点）一律 fail closed（ErrLeaseMismatch /
// ErrNodeIdentityMismatch），不 no-op 假成功。幂等是逐字节的：reaped_at IS NULL CAS，
// 重复 ACK 不重写回收事实，也不重写历史行的 phase/error/finished_at。
func (d *DB) AckCancelAuthorized(ctx context.Context, auth NodeAuthorization,
	in ReapedInputs, processGroupReaped bool) error {
	if in.TaskID == "" || in.Attempt <= 0 {
		return fmt.Errorf("ack cancel: taskID/attempt required")
	}
	if err := auth.validate(); err != nil {
		return err
	}
	if in.NodeID != "" && in.NodeID != auth.NodeID {
		return fmt.Errorf("%w: ack 的历史节点 %s 不是当前认证节点 %s",
			ErrNodeIdentityMismatch, in.NodeID, auth.NodeID)
	}
	if in.NodeTokenHash != "" && in.NodeTokenHash != auth.NodeTokenHash {
		return fmt.Errorf("%w: ack 的历史令牌摘要与当前认证身份不一致", ErrNodeIdentityMismatch)
	}
	if in.LeaseID == "" || in.Slot < 0 {
		return fmt.Errorf("%w: ack 必须带该 attempt 的历史 leaseId 与 slot", ErrLeaseMismatch)
	}
	now := in.Now
	if now == 0 {
		now = Now()
	}

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("ack cancel %s: begin: %w", in.TaskID, err)
	}
	defer func() { _ = tx.Rollback() }()
	ex := txExec{tx: tx}

	if _, err := authorizeNodeOn(ctx, ex, auth); err != nil {
		return err
	}

	// 历史绑定的精确核对（node/lease/slot/instance）：缺一样都不能证明回收对象。
	row, err := getTaskAttemptOn(ctx, ex, in.TaskID, in.Attempt)
	if errors.Is(err, ErrNotFound) {
		return fmt.Errorf("%w: attempt %s/%d 不存在", ErrLeaseMismatch, in.TaskID, in.Attempt)
	}
	if err != nil {
		return err
	}
	if row.NodeID != auth.NodeID {
		return fmt.Errorf("%w: attempt %s/%d 跑在节点 %s，不是 %s",
			ErrLeaseMismatch, in.TaskID, in.Attempt, row.NodeID, auth.NodeID)
	}
	if row.LeaseID != in.LeaseID {
		return fmt.Errorf("%w: attempt %s/%d 的 lease %s != %s",
			ErrLeaseMismatch, in.TaskID, in.Attempt, row.LeaseID, in.LeaseID)
	}
	if row.Slot != in.Slot {
		return fmt.Errorf("%w: attempt %s/%d 的 slot %d != %d",
			ErrLeaseMismatch, in.TaskID, in.Attempt, row.Slot, in.Slot)
	}
	if in.InstanceID != "" && row.InstanceID != in.InstanceID {
		return fmt.Errorf("%w: attempt %s/%d 的实例 %s != %s",
			ErrLeaseMismatch, in.TaskID, in.Attempt, row.InstanceID, in.InstanceID)
	}

	var (
		phase        string
		rowAttempt   int
		cancelReason sql.NullString
		cancelReq    sql.NullInt64
		stopIntent   string
	)
	err = tx.QueryRowContext(ctx,
		`SELECT phase, attempt, cancel_reason, cancel_requested_at, stop_intent FROM tasks WHERE id = ?`, in.TaskID).
		Scan(&phase, &rowAttempt, &cancelReason, &cancelReq, &stopIntent)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("ack cancel %s: read: %w", in.TaskID, err)
	}

	currentAttempt := rowAttempt == in.Attempt
	if currentAttempt && phase == TaskRunning && cancelReq.Valid {
		if !processGroupReaped {
			return nil // 收到了但还没回收完：等可信回收事实（槽/相位/租约都不动）。
		}
		reason := cancelReason.String
		if reason == "" {
			reason = protocol.ReasonAbandonedByUser
		}
		finalPhase := cancelPhase(stopIntent, reason)
		ok, ferr := d.finishTxGuarded(ctx, tx, in.TaskID, TaskRunning, finalPhase, "", nil, now)
		if ferr != nil {
			return ferr
		}
		if !ok {
			return fmt.Errorf("%w: task %s changed phase concurrently", ErrInvalidTransition, in.TaskID)
		}
		if _, werr := tx.ExecContext(ctx,
			`UPDATE tasks SET error = ? WHERE id = ?`, reason, in.TaskID); werr != nil {
			return fmt.Errorf("ack cancel %s: write reason: %w", in.TaskID, werr)
		}
		if rerr := reapAttemptForTaskTx(ctx, tx, in.TaskID, in.Attempt, finalPhase, reason,
			row.NodeID, row.InstanceID, now, ReclaimReasonCancelAck); rerr != nil {
			return fmt.Errorf("ack cancel %s: %w", in.TaskID, rerr)
		}
		if cerr := tx.Commit(); cerr != nil {
			return fmt.Errorf("ack cancel %s: commit: %w", in.TaskID, cerr)
		}
		return nil
	}

	// 其余分支只处理「回收事实」：终态/已重排/历史 attempt/节点主动停掉的 running 都不改相位（#567）。
	if !processGroupReaped {
		// 明确的「还没回收」：保持一切现状（槽位/相位/租约都不动）。
		return nil
	}
	// 历史/已重排/已终结/节点主动停掉：只按**精确历史绑定**写 reaped 事实并释放它自己的槽。
	// 不能用 finishAttemptOn：它会把历史行的失败事实（phase/error/finished_at）重写成空 error；
	// reapAttemptOn 的 `reaped_at IS NULL` CAS 保证重复 ACK 一行都不改。
	if _, rerr := reapAttemptOn(ctx, ex, in.TaskID, in.Attempt, row.NodeID, row.LeaseID,
		row.InstanceID, now, ReclaimReasonCancelAck); rerr != nil {
		return fmt.Errorf("ack cancel %s: %w", in.TaskID, rerr)
	}
	if cerr := tx.Commit(); cerr != nil {
		return fmt.Errorf("ack cancel %s: commit: %w", in.TaskID, cerr)
	}
	return nil
}
