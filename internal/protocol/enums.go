package protocol

import (
	"fmt"
	"sort"
	"time"
)

// TaskPhase 是任务的相位（capability.md §8.3：小写，与 wire 一致）。
//
// 只有这六个值。没有 9 态、没有 "local"/"deployed" 之类：任务只有「在排队 / 在跑 /
// 终态」三种处境，终态再按原因分四类。
type TaskPhase string

const (
	TaskPhasePending   TaskPhase = "pending"
	TaskPhaseRunning   TaskPhase = "running"
	TaskPhaseSucceeded TaskPhase = "succeeded"
	TaskPhaseFailed    TaskPhase = "failed"
	TaskPhaseCancelled TaskPhase = "cancelled"
	TaskPhaseAbandoned TaskPhase = "abandoned"
)

var taskPhases = []string{
	string(TaskPhasePending), string(TaskPhaseRunning), string(TaskPhaseSucceeded),
	string(TaskPhaseFailed), string(TaskPhaseCancelled), string(TaskPhaseAbandoned),
}

// TaskPhases 返回全部相位（拷贝，调用方可安全修改）。
func TaskPhases() []string { return append([]string(nil), taskPhases...) }

// Valid 报告相位是否是封闭集合里的值。
func (p TaskPhase) Valid() bool { return containsString(taskPhases, string(p)) }

// Terminal 报告相位是否是终态（终态才起 taskTtlSec 计时）。
func (p TaskPhase) Terminal() bool {
	switch p {
	case TaskPhaseSucceeded, TaskPhaseFailed, TaskPhaseCancelled, TaskPhaseAbandoned:
		return true
	}
	return false
}

// WaitingReason 是 pending 的原因（capability.md §8.3）。
//
// 等待态不占槽位、不耗租约、不计 attempt，也不进 failed。
type WaitingReason string

const (
	// WaitingForSlot 节点槽位或能力并发预算吃满（capability.md §2.3）。
	WaitingForSlot WaitingReason = "waiting_for_slot"
	// WaitingRetryBackoff 失败后冷却再试（退避不占槽位、不耗租约）。
	WaitingRetryBackoff WaitingReason = "retry_backoff"
	// WaitingForConfig 机器级配置还没 applied（stale_config 回 pending，不计 attempt）。
	WaitingForConfig WaitingReason = "waiting_for_config"
	// WaitingNotDeployed / WaitingNoEligibleNode 是「派不出去」的真话（#722）：任务钉住的
	// digest 没有任何节点持有 applied 副本（含节点拒收） / 有节点但没有一台满足派发判据。
	WaitingNotDeployed    WaitingReason = "not_deployed"
	WaitingNoEligibleNode WaitingReason = "no_eligible_node"
	// WaitingForPredecessor 同业务并发键的前一条 trace 还没结束（#807 queue）。
	WaitingForPredecessor WaitingReason = "waiting_for_predecessor"
)

var waitingReasons = []string{
	string(WaitingForSlot), string(WaitingRetryBackoff), string(WaitingForConfig),
	string(WaitingNotDeployed), string(WaitingNoEligibleNode), string(WaitingForPredecessor),
}

// WaitingReasons 返回全部等待原因（拷贝，调用方可安全修改）。
func WaitingReasons() []string { return append([]string(nil), waitingReasons...) }

// Valid 报告等待原因是否在封闭集合里。
func (w WaitingReason) Valid() bool { return containsString(waitingReasons, string(w)) }

// WaitingReasonForNodes 把逐节点判据折叠成任务级等待原因（#722）：有一台缺内容就是缺内容
// （动作是点部署/升级节点），全都持有仍不可用才是 no_eligible_node；空表按没内容报。
func WaitingReasonForNodes(nodeReasons map[string]string) WaitingReason {
	for _, reason := range nodeReasons {
		if reason == ConditionReasonNotDeployed {
			return WaitingNotDeployed
		}
	}
	if len(nodeReasons) == 0 {
		return WaitingNotDeployed
	}
	return WaitingNoEligibleNode
}

// condition 四 type（capability.md §2.4）。读时派生，不落库。
const (
	ConditionImplemented        = "Implemented"
	ConditionNodesAvailable     = "NodesAvailable"
	ConditionDownstreamResolved = "DownstreamResolved"
	ConditionDeployed           = "Deployed"
)

// condition status 是字符串 "True" / "False"（不是 bool）。
const (
	ConditionStatusTrue  = "True"
	ConditionStatusFalse = "False"
)

const (
	ConditionReasonValid                 = "Valid"
	ConditionReasonInvalid               = "Invalid"
	ConditionReasonNoMatchingNode        = "NoMatchingNode"
	ConditionReasonCommandMissing        = "CommandMissing"
	ConditionReasonValueMissing          = "ValueMissing"
	ConditionReasonConfigPending         = "ConfigPending"
	ConditionReasonNodeOffline           = "NodeOffline"
	ConditionReasonNamespaceUnauthorized = "NamespaceUnauthorized"
	ConditionReasonNotFound              = "NotFound"
	ConditionReasonNotDeployed           = "NotDeployed"
	ConditionReasonStale                 = "Stale"
)

const (
	DeployExcludedDraining              = "draining"
	DeployExcludedNamespaceUnauthorized = "namespace_unauthorized"
	DeployExcludedNamespaceNotDeclared  = "namespace_not_declared"
)

// conditionReasons 是「哪个 type 允许哪些 reason」的表。
//
// 用表而不是散落的 if：新增 reason 必须同时改这张表（capability.md §2.4：
// 「新增要改表，不能随手造」），前端与 API 也能直接拿它做校验。
var conditionReasons = map[string][]string{
	ConditionImplemented:        {ConditionReasonValid, ConditionReasonInvalid},
	ConditionNodesAvailable:     {ConditionReasonValid, ConditionReasonNoMatchingNode, ConditionReasonCommandMissing, ConditionReasonValueMissing, ConditionReasonConfigPending, ConditionReasonNodeOffline, ConditionReasonNamespaceUnauthorized, ConditionReasonNotDeployed},
	ConditionDownstreamResolved: {ConditionReasonValid, ConditionReasonNotFound},
	ConditionDeployed:           {ConditionReasonValid, ConditionReasonNotDeployed, ConditionReasonStale},
}

// ConditionTypes 返回四个 condition type（排序后，调用方可安全修改）。
func ConditionTypes() []string {
	out := make([]string, 0, len(conditionReasons))
	for typ := range conditionReasons {
		out = append(out, typ)
	}
	sort.Strings(out)
	return out
}

// ConditionStatuses 返回 condition status 的封闭集合。
func ConditionStatuses() []string { return []string{ConditionStatusTrue, ConditionStatusFalse} }

// ConditionReasonsAll 返回全部 condition type 的 reason 并集（排序，调用方可安全修改）。
func ConditionReasonsAll() []string {
	seen := make(map[string]bool, len(conditionReasons))
	out := make([]string, 0, len(conditionReasons))
	for _, reasons := range conditionReasons {
		for _, reason := range reasons {
			if !seen[reason] {
				seen[reason] = true
				out = append(out, reason)
			}
		}
	}
	sort.Strings(out)
	return out
}

// IsConditionReason 报告 reason 是否是该 condition type 允许的值。
func IsConditionReason(conditionType, reason string) bool {
	for _, allowed := range conditionReasons[conditionType] {
		if allowed == reason {
			return true
		}
	}
	return false
}

// ConditionReasons 返回某个 type 允许的全部 reason（拷贝，调用方可安全修改）。
//
// NodesAvailable 含 NotDeployed：store 的逐节点判据第 4 条真的会返回它（没有节点
// 持有 applied 副本），汇总后直接进这个 condition，不登记就会把线上真实返回值判成非法。
func ConditionReasons(conditionType string) []string {
	src := conditionReasons[conditionType]
	out := make([]string, len(src))
	copy(out, src)
	return out
}

// 任务失败 / 调度 / 派发原因码（capability.md §6.2 封闭集合）。
//
// 它们是任务结果与事件的 reason，也是节点侧可判别的失败分类。**不是** HTTP
// Status 的 reason 词表（虽然字面复用）：响应形状与判定时机不同，不要混用。
const (
	// emit 被拒：本地网关预检或中枢权威检查；中枢拒绝时留一条同码的观察行（#636）。
	ReasonTargetNotDeclared = "target_not_declared"
	ReasonMissingTarget     = "missing_target"
	ReasonTokenInvalid      = "token_invalid"
	ReasonTaskNotRunning    = "task_not_running"
	ReasonEmitIDConflict    = "emit_id_conflict"
	// ReasonParamsTooLarge 是 emit 的 data 超过中枢 params 硬上限（413）：确定性拒绝、零写入；
	// 并进 emit_unreachable 会把「永远失败」报成「可能已派发」（#571）。
	ReasonParamsTooLarge = "params_too_large"
	// 结果未知（可能已派发）：只用于本地 emit 网关的 CLI 退出码 5，不是任务失败码。
	ReasonEmitUnreachable = "emit_unreachable"

	// 运行期：短暂基础设施失败（只有 idempotent: true 才允许自动重试）。
	ReasonLeaseExpired   = "lease_expired"
	ReasonInfraTransient = "infra_transient"

	// 运行期：可判定失败（默认终态，不自动重试）。
	ReasonMaxAttemptsExceeded = "max_attempts_exceeded"
	ReasonNoProgress          = "no_progress" // 管道、导出目录与进程组 CPU 连续无变化的提前终态（#700 / #772）。
	// ReasonTimeout 是 lifecycle.timeoutSec 到点（capability.md §2.3：failed，不自动重跑）。
	ReasonTimeout            = "timeout"
	ReasonScriptFailed       = "script_failed"
	ReasonFilesEscape        = "files_escape"
	ReasonWorkDirUnavailable = "workdir_unavailable"
	ReasonHomeUnavailable    = "home_unavailable"
	ReasonMissingRequirement = "missing_requirement"
	// ReasonArtifactExportInvalid 是 A2 导出目录问题（创建/注入/枚举非法：符号链接、
	// 非普通文件、越界、超限）。它是确定性配置/文件边界错误：failed 且不自动重试，
	// **不是** infra 事实（不进 IsRetryableInfra）。
	ReasonArtifactExportInvalid = "artifact_export_invalid"

	// 用户动作。
	ReasonCancelledByUser = "cancelled_by_user"
	ReasonAbandonedByUser = "abandoned_by_user"

	// 调度（task.accept 之前的拒绝）：不计 attempt、不授 lease。
	ReasonStaleConfig = "stale_config"
	// ReasonSlotUnavailable 是 accept 前的容量拒绝（A3）：本机没有真实空槽 /
	// 预算吃满 / 已有占用。不计 attempt、不授 lease，中枢回 pending(waiting_for_slot)。
	ReasonSlotUnavailable = "slot_unavailable"
	// ReasonDispatchUnreachable 是「连派 N 次都只回一条过期/不匹配的拒绝」的终态原因（#739）：
	// 派发不出去，任务不再重排（failed，attempt 仍为 0）。它不是执行失败（没有进程跑过，
	// 也没有 infra 事实），所以不归 abandoned。
	ReasonDispatchUnreachable = "dispatch_unreachable"
	// ReasonResumePreCheckFailed 是能力的 resume.preCheck 未满足（#862）：续跑那一轮在
	// exec 之前就被拦下，入口脚本从未执行，所以不计入能力自身的失败码语义。
	ReasonResumePreCheckFailed = "resume_precheck_failed"

	// 派发期观察原因（剪枝，不是任务失败）。
	ReasonDownstreamMissing = "downstream_missing"
	ReasonParamMissing      = "param_missing"
	ReasonParamSchema       = "param_schema"
	ReasonParamType         = "param_type"
	ReasonNoTarget          = "no_target"
	ReasonEventSchema       = "event_schema"
	// ReasonCapabilityDisabled 是「这条边指向的能力被停用了」（capability-lifecycle §4.4）。
	// **剪枝**不是失败：事件照收 200，只是不建任务——回 4xx 会让调用方以为该重试，
	// 而停用是下游不接（与 downstream_missing / param_missing 同类）。
	ReasonCapabilityDisabled = "capability_disabled"
	// ReasonNoMatch 是「target 声明了 match.types，本次事件 type 不在里面」（#513 A1）。
	ReasonNoMatch = "no_match"
	// ReasonConcurrencyActive 是同业务并发键已有在飞执行（#807 skip）：事件照收，
	// 这次不建任务，不是失败。
	ReasonConcurrencyActive = "concurrency_active"

	ReasonMaxHops = "max_hops"
	ReasonBudget  = "budget"

	// 决策通道（#522）：HTTP 结论码 + `source='route'` 观察行 type。
	ReasonOutcomeNotDeclared   = "outcome_not_declared"   // 结局名不在声明表（403 + 审计行）
	ReasonDecisionAlreadyTaken = "decision_already_taken" // 同 task 第二次决策（409）
	ReasonNoDecision           = "no_decision"            // router 成功但没提交决策
	ReasonRouterFailed         = "router_failed"          // router 失败/放弃：不执行结局
	ReasonOutcomeDropped       = "outcome_dropped"        // 选中空动作结局（drop: []）
	ReasonTaskFailed           = "task_failed"            // 没有结局表的任务终态失败观察行（payload 带 failureReason）。
	ReasonOutcomeError         = "outcome_error"          // 结局派发本身失败（#802）：payload 带 error，链已断不再是「全部成功」。
	// ReasonAutoResumed 是「外部故障后平台按能力的 resume 声明自动续了一轮」（#862）：
	// payload 带 taskId（失败任务）/ rerunTaskId（新建的续跑任务）/ resumeRoot（谱系根）/
	// round / maxRounds。它替代 onFailure，是续跑任务唯一的自动来源事实；
	// 它**不是剪枝**（任务真的建出来了），status.pruned / prunedCount 都不算它。
	ReasonAutoResumed = "auto_resumed"
)

// pruneReasons 是「事件已接收、下游没建 task」的观察原因（capability.md §8.3）。
//
// 它们进 status.observed.pruned[].reason 与事件，**不是** 4xx：
// no_target 只表示源的 targets 为空；emit 缺 to 是 missing_target（400）。
var pruneReasons = []string{
	ReasonNoTarget,
	ReasonEventSchema,
	ReasonParamSchema,
	ReasonParamType,
	ReasonParamMissing,
	ReasonCapabilityDisabled,
	ReasonNoMatch,
	ReasonConcurrencyActive,
	ReasonMaxHops,
	ReasonBudget,
}

// 决策通道观察行（#522）：不在 pruneReasons。
var routeObservationReasons = []string{
	ReasonNoDecision,
	ReasonRouterFailed,
	ReasonTaskFailed,
	ReasonOutcomeDropped,
	ReasonOutcomeNotDeclared,
	ReasonOutcomeError,
	ReasonAutoResumed,
}

func IsRouteObservationReason(reason string) bool {
	return containsString(routeObservationReasons, reason)
}

func RouteObservationReasons() []string {
	out := make([]string, len(routeObservationReasons))
	copy(out, routeObservationReasons)
	return out
}

// IsPruneReason 报告 reason 是不是剪枝观察原因。
func IsPruneReason(reason string) bool {
	return containsString(pruneReasons, reason)
}

// PruneReasons 返回全部剪枝观察原因（拷贝）。
func PruneReasons() []string {
	out := make([]string, len(pruneReasons))
	copy(out, pruneReasons)
	return out
}

// retryableInfraReasons 是「可进入 maxAttempts 预算重排」的短暂基础设施失败（#669）。
//
// 只有运行器结构化判定的事实进得来：脚本退出码（包括 anode emit 的 exit 5）不是
// infra 事实（capability.md §2.3）。
var retryableInfraReasons = []string{
	ReasonLeaseExpired,
	ReasonInfraTransient,
}

// IsRetryableInfra 报告一个失败原因是否属于可自动重试的短暂基础设施失败。
func IsRetryableInfra(reason string) bool {
	return containsString(retryableInfraReasons, reason)
}

var taskFailureReasons = []string{
	ReasonTimeout,
	ReasonNoProgress,
	ReasonScriptFailed,
	ReasonFilesEscape,
	ReasonWorkDirUnavailable,
	ReasonHomeUnavailable,
	ReasonMissingRequirement,
	ReasonArtifactExportInvalid,
	ReasonMaxAttemptsExceeded,
	ReasonLeaseExpired,
	ReasonInfraTransient,
	ReasonDownstreamMissing,
	ReasonCancelledByUser,
	ReasonAbandonedByUser,
	ReasonStaleConfig,
	ReasonSlotUnavailable,
	ReasonDispatchUnreachable,
	ReasonResumePreCheckFailed,
}

func IsTaskFailureReason(reason string) bool {
	return containsString(taskFailureReasons, reason)
}

func TaskFailureReasons() []string { return append([]string(nil), taskFailureReasons...) }

// TaskRejectReasons 是 task.reject 允许的 reason 集合（A3 扩为两项）。
//
// 只有 stale_config 与 slot_unavailable：缺命令/目录/导出错误是 lease.grant 之后
// 启动前的确定性失败，走 task.result（计 attempt）；未知 reason fail-closed。
var taskRejectReasons = []string{ReasonStaleConfig, ReasonSlotUnavailable}

// IsTaskRejectReason 报告 reason 是否是 task.reject 的合法理由。
// TaskRejectReasons 返回允许的 reject reason 快照（顺序固定）。
func TaskRejectReasons() []string { return append([]string(nil), taskRejectReasons...) }

func IsTaskRejectReason(reason string) bool {
	return containsString(taskRejectReasons, reason)
}

// CancelReason 是 task.cancel 的 reason（capability.md §8.5）。
//
// 三类：用户取消、用户放弃、基础设施放弃。节点对三者的动作一样（TERM → 5s →
// KILL 进程组），区别只在任务终态与谁该被通知。
type CancelReason string

const (
	CancelReasonUser            CancelReason = "cancelled_by_user"
	CancelReasonAbandonedByUser CancelReason = "abandoned_by_user"
	// CancelReasonInfra 是中枢侧的放弃（节点失联 / 租约丢失 / 重试顶替旧 attempt）。
	CancelReasonInfra CancelReason = "abandoned"
	// CancelReasonSuperseded 是同业务并发键的新一轮顶替了在飞执行（#807 cancel_in_progress）。
	CancelReasonSuperseded CancelReason = "superseded"
)

// cancelReasons 比 taskCancelReasons 多 superseded：它只落库、从不进 task.cancel 帧（#807）。
var cancelReasons = []string{
	string(CancelReasonUser), string(CancelReasonAbandonedByUser),
	string(CancelReasonInfra), string(CancelReasonSuperseded),
}

var taskCancelReasons = []string{
	string(CancelReasonUser), string(CancelReasonAbandonedByUser), string(CancelReasonInfra),
}

// TaskCancelReasons 返回 task.cancel 帧允许的取消原因（拷贝，调用方可安全修改）。
func TaskCancelReasons() []string { return append([]string(nil), taskCancelReasons...) }

// IsTaskCancelReason 报告 reason 是否属于 task.cancel 帧的封闭集合。
func IsTaskCancelReason(reason string) bool {
	return containsString(taskCancelReasons, reason)
}

// Valid 报告取消原因是否在封闭集合里。
func (c CancelReason) Valid() bool { return containsString(cancelReasons, string(c)) }

// 租约参数（capability.md §2.3「全目录一致」）：60s 下限 / 20s 续租 / 5s TERM 宽限。三个
// 数必须来自同一处，否则节点与中枢各算各的 deadline，症状是「任务莫名其妙被 KILL」。
const (
	// LeaseTTL 是租约时长的**协议下限**（历史默认值也是它）：中枢可用 ANOTIFY_LEASE_TTL
	// 调大，但不得短于它——隧道重建（502/TLS 重置）实测可达 40–90s，60s 的租约撞上这种
	// 抖动就整单作废（#661：10–37 分钟的 implement 一步被判死）。
	LeaseTTL = 60 * time.Second
	// DefaultLeaseTTL 是中枢未显式配置时授予的租约时长（180s = 9 个续租周期）。
	// 为什么不用下限 60s：中枢的判据是「最后一次续租 + TTL」，60s 只够 3 个续租周期，
	// 任何超过 60s 的断连都直接推终态；代价只是失联回收最多晚 120s。
	DefaultLeaseTTL = 180 * time.Second
	// LeaseRenewInterval 是节点续租间隔（默认租约的九分之一）。
	LeaseRenewInterval = 20 * time.Second
	// LeaseTermGrace 是 TERM 之后到 KILL 进程组的宽限期。
	LeaseTermGrace = 5 * time.Second
	// LeaseRenewRatio 是「租约时长至少几个续租间隔」：少于 3 个就没有抗抖动余量。
	LeaseRenewRatio = 3
)

// ValidateLeaseTTL 校验 (ttl, renew) 自洽：非法配置必须**启动即拒**，不能在运行期才表现
// 为「任务莫名其妙被判失联」。两条判据是不同的事故形态：低于协议下限（一次隧道重建就
// 够判死）与续租间隔相对太长（丢一两个 ACK 就到期）。
func ValidateLeaseTTL(ttl, renew time.Duration) error {
	if ttl <= 0 {
		return fmt.Errorf("租约时长必须为正数（当前 %v）", ttl)
	}
	if ttl < LeaseTTL {
		return fmt.Errorf("租约时长 %v 低于协议下限 %v", ttl, LeaseTTL)
	}
	if renew <= 0 {
		return fmt.Errorf("续租间隔必须为正数（当前 %v）", renew)
	}
	if min := time.Duration(LeaseRenewRatio) * renew; ttl < min {
		return fmt.Errorf("租约时长 %v 不能小于 %d×续租间隔（%v）：抖动余量不足",
			ttl, LeaseRenewRatio, min)
	}
	return nil
}

// 退避参数（D-I11，写常量集中一处）。
const (
	// RetryBackoffBase 是 attempt 之间的首次退避。
	RetryBackoffBase = 5 * time.Second
	// RetryBackoffMax 是 attempt 之间退避的上限。
	RetryBackoffMax = 5 * time.Minute
	// RetryBackoffFactor 是指数退避的倍数。
	RetryBackoffFactor = 2
	// StaleConfigBackoffBase 是 stale_config 回 pending 的首次退避。
	StaleConfigBackoffBase = 5 * time.Second
	// StaleConfigBackoffMax 是 stale_config 退避上限（不能热循环）。
	StaleConfigBackoffMax = 60 * time.Second
)

// Seconds 把时长换成整数秒（向上取整）：截断会把 <1s 的窗口算成 0，退避与租约都变成「立刻到期」（#966）。
func Seconds(d time.Duration) int64 {
	if d <= 0 {
		return 0
	}
	return int64((d + time.Second - 1) / time.Second)
}

// containsString 是小的封闭集合查找（列表都很短，线性扫比建 map 更直白）。
func containsString(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}
