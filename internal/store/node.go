package store

import (
	"errors"
	"fmt"
)

// 节点领域（v4，anode.md §0/§3.3、api-conventions §7.4）。节点是集群级对象：生效 ns =
// nodes.declared_namespaces（申报）∩ node_configs.namespaces（授权），只收紧不扩张；
// 执行资格（facts / declared_capabilities / appliedRevision + 配置 revision + 部署事实）
// 由 EligibleNodes 判。令牌不绑 ns。

// 节点状态（api-conventions §7.4 / anode.md §0）：只回答**连接态**；排空见 nodes.draining（#868）。
const (
	NodeStatusOnline  = "online"
	NodeStatusOffline = "offline"
)

// 节点默认硬顶（schema 默认值，api-conventions §7.4）。
const (
	DefaultMaxInstances   = 20
	DefaultMaxConcurrency = 8
)

// NodeNameMaxLen 是节点名的长度上限（1..63，与能力/ns 名同口径的字符集）。
const NodeNameMaxLen = 63

// Node 是 nodes 表的一行（一台机器）。 TokenHash 是 sha256(token)，明文只在创建时返回一次，所以它带 `json:"-"`，
// 任何 API 响应都不会泄漏哈希。Facts / DeclaredCapabilities / DeclaredNamespaces 都是 hello 上报的**事实快照**：中枢不据此推断，只据此匹配与展示。
type Node struct {
	ID   string   `json:"id"`
	Name string   `json:"name"`
	Tags []string `json:"tags"`
	// Status 是连接态 ∈ online / offline；人工排空是 Draining（与它正交，#868）。
	Status         string `json:"status"`
	Draining       bool   `json:"draining"`
	DrainedAt      *int64 `json:"drainedAt,omitempty"`
	DrainedBy      string `json:"drainedBy,omitempty"`
	TokenHash      string `json:"-"`
	MaxInstances   int    `json:"maxInstances"`
	MaxConcurrency int    `json:"maxConcurrency"`
	// AgentVersion / AgentCommit 是节点上跑的那个 anode 的版本信息（空串 = 未知）。 AgentVersion/AgentCommit 由 hello 自报（D-I13）；两者都是事实，不参与 digest。
	AgentVersion string `json:"agentVersion"`
	AgentCommit  string `json:"agentCommit"`
	// AgentUpgrade 是最近一次升级尝试的状态（零值 = 从未尝试）。
	AgentUpgrade AgentUpgrade `json:"agentUpgrade"`
	Supervisor   string       `json:"supervisor"`
	LastSeenAt   *int64       `json:"lastSeenAt"`
	CreatedAt    int64        `json:"createdAt"`
	// ResourceVersion 是节点对象的写并发令牌（配置另有 node_configs.resource_version）。
	ResourceVersion int64 `json:"resourceVersion"`
	// Facts 是 hello.facts（hostIP/hostname/os/arch/cpu/workRoot/homeDir）。
	Facts NodeFacts `json:"facts"`
	// DeclaredCapabilities 是 hello.capabilities[]：能力名 + 命令探测结果 + 持有版本。
	DeclaredCapabilities []DeclaredCapability `json:"declaredCapabilities"`
	// DeclaredNamespaces 是本机申报的 ns 列表（ns 名或 "*"）。
	DeclaredNamespaces []string `json:"declaredNamespaces"`
}

// 升级尝试的状态（nodes.agent_upgrade 的 status）。
const (
	// AgentUpgradeNone 表示从未尝试过升级（零值）。
	AgentUpgradeNone = ""
	// AgentUpgradeSent 表示 upgrade 帧已下发，等阶段帧或新版本 hello。
	AgentUpgradeSent = "sent"
	// AgentUpgradeOK 表示节点已换版本重连（版本列同步更新）。
	AgentUpgradeOK = "ok"
	// AgentUpgradeFailed 表示升级失败（版本列保持旧值）。
	AgentUpgradeFailed = "failed"
	// AgentUpgradeStuck 表示二进制已替换但没等到换版本重连（#863）；之后的 hello 仍可翻成 ok。
	AgentUpgradeStuck = "stuck"
)

// AgentUpgradePhase 是升级时间线上的一项（#863）：阶段 + 中枢时钟的完成时刻。
type AgentUpgradePhase struct {
	Phase string `json:"phase"`
	At    int64  `json:"at"`
}

// AgentUpgrade 是一次升级尝试的结果 + 时间线（#863）。Status 说成不成功，Phase 说走到哪一步。
type AgentUpgrade struct {
	// Status ∈ "" / sent / ok / failed / stuck；Error 是失败短码（封闭集合）。
	Status        string              `json:"status"`
	Phase         string              `json:"phase,omitempty"`
	FromVersion   string              `json:"fromVersion,omitempty"`
	TargetVersion string              `json:"targetVersion"`
	Phases        []AgentUpgradePhase `json:"phases,omitempty"`
	Error         string              `json:"error,omitempty"`
	Message       string              `json:"message,omitempty"`
	StartedAt     int64               `json:"startedAt,omitempty"`
	At            int64               `json:"at"`
}

// NodeInstance 是 node_instances 表的一行（并发槽位，由节点申报）。槽位是**机器级**的（一台机器上的并发预算跨 ns 共享），所以没有 namespace_id。
// 每槽最多一个能力进程（v4 不再有 per-slot concurrency 乘数：容量 = 真实 slot 记录，预算 = 机器级 limits）。
// BusyTask 是占用它的逻辑任务；BusyAttempt / BusyLeaseID 是具体那一代执行 （task_attempts 的 attempt 与它那次 grant 的 lease）：同一逻辑任务换 attempt
// 重试时可能同时占着旧 attempt 的槽，释放必须按这三列精确判定。
type NodeInstance struct {
	ID          string  `json:"id"`
	NodeID      string  `json:"nodeId"`
	Slot        int     `json:"slot"`
	BusyTask    *string `json:"busyTask"`
	BusyAttempt int     `json:"busyAttempt"`
	BusyLeaseID string  `json:"busyLeaseId"`
	Alive       bool    `json:"alive"`
	UpdatedAt   int64   `json:"updatedAt"`
}

// 节点注册 / 派发相关的哨兵错误。
var (
	// ErrTooManyInstances 申报实例数超过 nodes.max_instances 硬顶。
	ErrTooManyInstances = errors.New("too_many_instances")
	// ErrNoCapacity 节点没有任何可用实例槽位（原始绑定原语用；grant 路径用 ErrSlotUnavailable）。
	ErrNoCapacity = errors.New("no_capacity")
	// ErrSlotUnavailable 表示节点接受的 slot 此刻不可授权（未申报/已占/超出当前预算）。
	// 语义与 task.reject 的 `slot_unavailable` 同源：不执行、不授 lease、不计 attempt，
	// 任务回 pending + waiting_for_slot（有界退避）。绝不用 stale_config 伪装容量拒绝。
	ErrSlotUnavailable = errors.New("slot_unavailable")
	// ErrResourceLockBusy 是同节点在飞执行占着同名资源锁（#808 review r2-2）：
	// 与槽满同源（仍按 ErrSlotUnavailable 对外），但槽其实是空的 —— 选点侧的
	// slot-full 抑制不适用于它，否则「锁被占」会被记成「槽满转向」。
	ErrResourceLockBusy = fmt.Errorf("%w: 节点资源锁被占", ErrSlotUnavailable)
	// ErrNodeDraining 节点在排空（不再接新任务）。
	ErrNodeDraining = errors.New("node_draining")
	// ErrNodeExists 节点重名（集群内唯一，HTTP 409）。
	ErrNodeExists = errors.New("store: node name already exists")
)

// InstanceSpec 是节点申报的并发槽位（hello.instances[]，D-I13）。
//
// v4 每槽最多一个能力进程：没有 per-slot 乘数（wire 上的旧 concurrency 字段已移除），
// 容量只看真实 slot 记录与机器级 limits。
type InstanceSpec struct {
	Slot int `json:"slot"`
}

// SlotObservation 是当前连接对某个物理槽位「此刻在跑什么」的**明确事实**，也是槽位
// 回收的唯一可信输入（G2 从 T3 最终帧映射；store 内部形状不镜像 wire）：
// - Busy 三态：nil = 未断言（未知），true = 明确仍在跑，false = 明确无进程；
// - busy=true 带 taskId/attempt/leaseId（执行）或 assignmentId/proposedAttempt（reservation）；
// - busy=false 要带相符的历史 taskId/attempt/(leaseId)：无匹配引用的 idle 不能清旧 busy
// （rehello / 缺字段都不等于进程已死）。nil 数组 / 没提到的 slot 都**不表示空闲**。
// reservation 落账见 recordReservationOn；执行类 busy=true 不重绑（节点不能凭一句 busy
// 重新定义某次历史执行的绑定）。
type SlotObservation struct {
	Slot int
	// Busy 为 nil 表示这次没有为该 slot 给出明确事实（未知），不得用于回收。
	Busy *bool
	// TaskID / Attempt / LeaseID 是这个占用的执行标识。
	TaskID  string
	Attempt int
	LeaseID string
	// AssignmentID / ProposedAttempt 是尚未 grant 的 reservation 标识（无 lease）。
	AssignmentID    string
	ProposedAttempt int
	// ObservedAt 是节点采集这条事实的时刻（0 = 不设保护）。观察到之后才建立的
	// 绑定（updated_at 更晚）不能被旧快照误放。
	ObservedAt int64
}
