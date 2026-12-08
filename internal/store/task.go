package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/zzjcool/anotify/internal/artifact"
	"github.com/zzjcool/anotify/internal/protocol"
)

// 任务相位（capability.md §8.3：小写，与 wire 一致）。六个值就是全部：任务只有「在排队 / 在跑 / 终态」三种处境，终态再按原因分四类。 没有 v3 的 9 态（assigned/acked/lease_expired 是**派发过程的步骤**，不是相位：它们要么还在 pending（等槽 / 退避 / 等配置），要么已经 running（授了租约）。
const (
	TaskPending   = string(protocol.TaskPhasePending)
	TaskRunning   = string(protocol.TaskPhaseRunning)
	TaskSucceeded = string(protocol.TaskPhaseSucceeded)
	TaskFailed    = string(protocol.TaskPhaseFailed)
	// TaskCancelled 是「用户取消了，且进程组已回收」。
	TaskCancelled = string(protocol.TaskPhaseCancelled)
	// TaskAbandoned 是「不再尝试了」：用户放弃、基础设施原因、尝试次数用尽。
	TaskAbandoned = string(protocol.TaskPhaseAbandoned)
)

// 停止意图（tasks.stop_intent）：**内部列**，不进任何公共 DTO。它是 cancel / abandon 的**唯一判据**：running 任务的终态相位由它决定，不从 cancel_reason 的字符串字面（人话还是封闭码）反推。空串 = 没有停止意图。
const (
	StopIntentCancel  = "cancel"
	StopIntentAbandon = "abandon"
)

// TaskPhases 返回全部相位（封闭集合，供校验与统计复用）。
func TaskPhases() []string {
	return []string{TaskPending, TaskRunning, TaskSucceeded, TaskFailed, TaskCancelled, TaskAbandoned}
}

func IsTaskPhase(phase string) bool {
	for _, p := range TaskPhases() {
		if p == phase {
			return true
		}
	}
	return false
}

// IsTerminalPhase 报告相位是否终态（终态才起 taskTtlSec 计时、才被保留期清理）。
func IsTerminalPhase(phase string) bool {
	return protocol.TaskPhase(phase).Terminal()
}

// 等待原因（capability.md §8.3）。等待态不占槽位、不耗租约、不计 attempt，也不进 failed。
const (
	WaitingForSlot        = string(protocol.WaitingForSlot)
	WaitingRetryBackoff   = string(protocol.WaitingRetryBackoff)
	WaitingForConfig      = string(protocol.WaitingForConfig)
	WaitingNotDeployed    = string(protocol.WaitingNotDeployed)
	WaitingNoEligibleNode = string(protocol.WaitingNoEligibleNode)
	WaitingForPredecessor = string(protocol.WaitingForPredecessor)
)

var (
	// ErrInvalidTransition 表示状态机拒绝该迁移（或该行已不在期望相位）。
	ErrInvalidTransition = errors.New("invalid_transition")
	// ErrLeaseMismatch 表示 attempt / lease_id 与库里的权威事实不一致。它覆盖三种同源的事故：旧 attempt 令牌、过期的租约、被重派后拿旧租约回报。 一律报错、不"尽力而为"——静默接受会让两次执行都写进同一行。
	ErrLeaseMismatch = errors.New("lease_mismatch")
	// ErrAttemptTokenInvalid 表示尝试令牌对不上（emit / task.result 的权威校验）。
	ErrAttemptTokenInvalid = errors.New("attempt_token_invalid")
	// ErrTaskNotRunning 表示任务已不在 running（emit 的 409 task_not_running）。
	ErrTaskNotRunning = errors.New("task_not_running")
	// ErrMaxAttemptsExceeded 表示 grant 时发现尝试预算已用尽（任务转终态）。
	ErrMaxAttemptsExceeded = errors.New("max_attempts_exceeded")
	// ErrNoAssignment 表示任务没有待 grant 的派发候选（assignment_id 对不上）。
	ErrNoAssignment = errors.New("no_assignment")
)

// MaxTaskParamsBytes 是单条任务 params 的硬上限（120 KiB = 122880 字节）。这是**传输层**限制：节点把整份 params 塞进子进程环境变量，而 Linux 对单个
// env/argv 串的硬上限是 MAX_ARG_STRLEN = 131072，超过 execve 直接 E2BIG。留 ~8KiB 余量给前缀与其它 argv 后取 120KiB。
const MaxTaskParamsBytes = 120 << 10

// ErrParamsTooLarge 是 params 超限的哨兵（errors.Is 可用）。
var ErrParamsTooLarge = errors.New("params_too_large")

// ParamsTooLargeError 带「谁的、多大、上限多少」，让入口都能诊断。
type ParamsTooLargeError struct {
	TaskID string
	Size   int
	Limit  int
}

func (e *ParamsTooLargeError) Error() string {
	id := e.TaskID
	if id == "" {
		id = "<new>"
	}
	return fmt.Sprintf("params too large: task %s carries %d bytes, limit is %d bytes "+
		"(nodes receive params through an env var; shrink the payload or pass a file reference)", id, e.Size, e.Limit)
}

// Unwrap 让 errors.Is(err, ErrParamsTooLarge) 成立。
func (e *ParamsTooLargeError) Unwrap() error { return ErrParamsTooLarge }

// CheckTaskParamsSize 校验一条任务的 params 体积（空 = 放过）。
func CheckTaskParamsSize(taskID string, params json.RawMessage) error {
	if len(params) == 0 {
		return nil
	}
	if len(params) > MaxTaskParamsBytes {
		return &ParamsTooLargeError{TaskID: taskID, Size: len(params), Limit: MaxTaskParamsBytes}
	}
	return nil
}

// Task 是 tasks 表的一行：**一个逻辑 task 一行**。路由不在这张表上：出口的唯一载体是 emit 记录（`emits`）。任务行只记
// 「执行这件事怎么样了」，以及**执行授权的全部事实**（attempt / lease / token hash）。
type Task struct {
	ID           string          `json:"id"`
	NamespaceID  string          `json:"namespaceId"`
	TraceID      string          `json:"traceId"`
	ParentTaskID *string         `json:"parentTaskId"`
	CapabilityID string          `json:"capabilityId"`
	Capability   string          `json:"capability"`
	Version      int             `json:"version"`
	Digest       string          `json:"digest"`
	Params       json.RawMessage `json:"params"`
	Phase        string          `json:"phase"`
	NodeID       *string         `json:"nodeId"`
	NodeName     string          `json:"nodeName"`
	// ConfigRevision 是派发时节点配置的生效版本（诊断用）。
	ConfigRevision int64 `json:"configRevision"`
	// Attempt 是**已授予的租约数**（只在 grant 生效时 +1）。
	Attempt int `json:"attempt"`
	// MaxAttempts 是总尝试预算（**建行时**从 spec.lifecycle 钉住，默认 3；之后只读）。
	MaxAttempts int `json:"maxAttempts"`
	// AssignmentID / ProposedAttempt 是「这次候选派给谁」的事实：assign 只是记候选，
	// 不授执行权；grant 必须带着同一个 assignment_id 来换租约。
	AssignmentID    string `json:"assignmentId"`
	ProposedAttempt int    `json:"proposedAttempt"`
	// DispatchStaleRejects 是「派了但回来的是过期/不匹配的拒绝」的连续次数（#739，与 Attempt 无关）。
	DispatchStaleRejects int `json:"-"`
	// AssignmentExpiresAt 是这次候选的**统一有界窗口**（与节点 reservation 同一截止时刻）。
	// 窗口失效后不得再据它 grant；新派发写新 assignment + 新窗口。
	AssignmentExpiresAt *int64 `json:"assignmentExpiresAt"`
	// Idempotent 是建行时钉住的幂等声明（只做事实记录与对外投影，不回读能力）。
	//
	// 它**不再**决定租约失联是否重试（#661）：重试预算由 maxAttempts 表达，声明
	// 不可重跑的能力应当写 maxAttempts: 1，而不是靠这个标记去否决预算。
	Idempotent bool `json:"idempotent"`
	// NamespaceVars 是**任务被接受时**钉住的命名空间默认输入快照（D2）。
	//
	// 它是内部执行输入：不进任何公共 DTO（`json:"-"`），避免 ns env 值随任务列表/
	// 详情泄漏；需要值的地方只通过 TaskInputs 按名字点名取。
	NamespaceVars map[string]string `json:"-"`
	// NamespaceVarsRevision 是上面那份快照对应的 namespaceVarsRevision（D2 的两个
	// 配置版本之一）：诊断可以回显**版本号**，值本身不回显。
	NamespaceVarsRevision int64 `json:"namespaceVarsRevision"`
	// LeaseID / LeaseUntil 是执行授权；AttemptTokenHash 只存 sha256，明文只在 grant 时返回一次。
	LeaseID    string `json:"leaseId"`
	LeaseUntil *int64 `json:"leaseUntil"`
	// LeaseInstanceID 是这次 attempt 绑定的物理槽位（node_instances.id，内部事实）。
	// 释放槽位必须按它精确释放：同一逻辑任务换 attempt 重试时可能同时占着旧 attempt
	// 的槽（旧进程未回收），按 task_id 一把清会把别人的槽也放了。
	LeaseInstanceID  string `json:"-"`
	AttemptTokenHash string `json:"-"`
	// WaitingReason 只有 pending 有意义；NextAttemptAt 是退避后的最早可派时刻（nil = 立刻）。
	WaitingReason string `json:"waitingReason"`
	NextAttemptAt *int64 `json:"nextAttemptAt"`
	// CancelReason / CancelRequestedAt 记录停止事实（running 时要等 cancel.ack 回收进程组）；
	// CancelReason 是**人话原因**或默认封闭码，意图只看 StopIntent。
	CancelReason      string `json:"cancelReason"`
	CancelRequestedAt *int64 `json:"cancelRequestedAt"`
	// StopIntent 是落库的停止**意图**（StopIntentCancel / StopIntentAbandon，空 = 无）。
	// 内部执行事实：`json:"-"` 保证它不进任何公共 DTO——orphan 视图
	// （store.OrphanPendingTask）内嵌 store.Task 后直接扁平序列化，加了会污染 v3 冻结形状。
	StopIntent string                  `json:"-"`
	Reported   bool                    `json:"reported"`
	Summary    string                  `json:"summary"`
	Artifacts  []protocol.TaskArtifact `json:"artifacts"`
	Error      string                  `json:"error"`
	ExitCode   *int                    `json:"exitCode"`
	// ResultJSON 保留节点原始事实；下面两列只是投影，不作为相等/保留期的依据。
	ResultJSON       json.RawMessage `json:"-"`
	ResultAcceptedAt *int64          `json:"-"`
	// 结局表快照与判决事实（空 = 不是 router / 还没判决）。
	Outcomes          json.RawMessage `json:"-"`
	Decision          json.RawMessage `json:"-"`
	DecisionAt        *int64          `json:"-"`
	DecisionTokenHash string          `json:"-"`
	DecisionExpiresAt *int64          `json:"-"`
	CreatedAt         int64           `json:"createdAt"`
	StartedAt         *int64          `json:"startedAt"`
	FinishedAt        *int64          `json:"finishedAt"`
	RerunOf           string          `json:"-"` // 「谁的重跑」（#605，不是 parent_task_id）
	ConcurrencyKey    string          `json:"-"`
	ConcurrencyPolicy string          `json:"-"`
}

// taskColumns 是统一的列顺序，scanTask 依赖它。
const taskColumns = `id, namespace_id, trace_id, parent_task_id, capability_id, capability,
	version, digest, params, phase, node_id, node_name, config_revision,
	attempt, max_attempts, assignment_id, proposed_attempt, assignment_expires_at, idempotent,
	lease_id, lease_until, lease_instance_id, attempt_token_hash, waiting_reason, next_attempt_at,
	cancel_reason, cancel_requested_at, stop_intent, reported, summary, artifacts, error,
	created_at, started_at, finished_at, namespace_vars, namespace_vars_revision, result_json, result_accepted_at,
	outcomes, decision, decision_at, decision_token_hash, decision_expires_at,
	dispatch_stale_rejects, rerun_of, concurrency_key`

// scanTask 从一行结果解析 Task（三处 JSON 列在这里一次解完）。
func scanTask(rows *sql.Rows) (*Task, error) {
	var (
		t          Task
		params     string
		artifacts  string
		nsVars     string
		rawResult  string
		capability sql.NullString
		idempotent int
		reported   int
		outcomes   string
		decision   string
	)
	if err := rows.Scan(
		&t.ID, &t.NamespaceID, &t.TraceID, &t.ParentTaskID, &capability, &t.Capability,
		&t.Version, &t.Digest, &params, &t.Phase, &t.NodeID, &t.NodeName, &t.ConfigRevision,
		&t.Attempt, &t.MaxAttempts, &t.AssignmentID, &t.ProposedAttempt, &t.AssignmentExpiresAt, &idempotent,
		&t.LeaseID, &t.LeaseUntil, &t.LeaseInstanceID, &t.AttemptTokenHash, &t.WaitingReason, &t.NextAttemptAt,
		&t.CancelReason, &t.CancelRequestedAt, &t.StopIntent, &reported, &t.Summary, &artifacts, &t.Error,
		&t.CreatedAt, &t.StartedAt, &t.FinishedAt, &nsVars, &t.NamespaceVarsRevision, &rawResult, &t.ResultAcceptedAt,
		&outcomes, &decision, &t.DecisionAt, &t.DecisionTokenHash, &t.DecisionExpiresAt,
		&t.DispatchStaleRejects, &t.RerunOf, &t.ConcurrencyKey,
	); err != nil {
		return nil, fmt.Errorf("scan task: %w", err)
	}
	// NULL capability_id 只属于「未解析派发失败」：内部用空串表示没有解析事实，
	// 不把 NULL 泄漏成扫描错误，也不把空串回写成 NULL（普通建行入口会拒绝空串）。
	t.CapabilityID = capability.String
	t.ResultJSON = json.RawMessage(rawResult)
	if rawResult != "" {
		var result TaskResult
		if err := json.Unmarshal(t.ResultJSON, &result); err != nil {
			return nil, fmt.Errorf("decode task result: %w", err)
		}
		t.ExitCode = result.ExitCode
	}
	t.Idempotent = idempotent != 0
	t.Reported = reported != 0
	t.Params = json.RawMessage(params)
	if len(t.Params) == 0 {
		t.Params = json.RawMessage("{}")
	}
	t.NamespaceVars = map[string]string{}
	if trimmed := strings.TrimSpace(nsVars); trimmed != "" && trimmed != "null" {
		if err := json.Unmarshal([]byte(trimmed), &t.NamespaceVars); err != nil {
			return nil, fmt.Errorf("decode task namespace vars: %w", err)
		}
		if t.NamespaceVars == nil {
			t.NamespaceVars = map[string]string{}
		}
	}
	if outcomes != "" {
		t.Outcomes = json.RawMessage(outcomes)
	}
	if decision != "" {
		t.Decision = json.RawMessage(decision)
	}
	t.Artifacts = []protocol.TaskArtifact{}
	if err := json.Unmarshal([]byte(artifacts), &t.Artifacts); err != nil {
		return nil, fmt.Errorf("decode task artifacts: %w", err)
	}
	if t.Artifacts == nil {
		t.Artifacts = []protocol.TaskArtifact{}
	}
	return &t, nil
}

// CreateTasks 在单个事务内批量建任务：扇出必须原子（要么全成要么全不成）。
// 空入参是 no-op（不是错误）：扇出的每条边都可能被剪枝，最后一条不剩是正常情况。
func (d *DB) CreateTasks(ctx context.Context, ts []*Task) error {
	if len(ts) == 0 {
		return nil
	}
	return d.writeTx(ctx, "create tasks", func(ex txExec) error {
		if err := d.createTasksTx(ctx, ex.tx, ts); err != nil {
			return err
		}
		return nil
	})
}

// createTasksTx 是 CreateTasks 的事务内版本（emit/终态写入与建行共用一个 tx）。
func (d *DB) createTasksTx(ctx context.Context, tx *sql.Tx, ts []*Task) error {
	if len(ts) == 0 {
		return nil
	}
	// 同一次扇出里同 ns 的任务共一份快照（同一事务里读，不可能两样）。
	nsCache := map[string]namespaceInputs{}
	lcCache := map[string]artifact.Lifecycle{}
	for i, t := range ts {
		if t == nil {
			return fmt.Errorf("create tasks: nil task at index %d", i)
		}
		if t.TraceID == "" || t.CapabilityID == "" || t.Capability == "" {
			return fmt.Errorf("create tasks: task %d missing trace/capability", i)
		}
		if t.ParentTaskID != nil && *t.ParentTaskID != "" {
			if err := inheritParentNamespaceTx(ctx, tx, t); err != nil {
				return fmt.Errorf("create tasks: task %d: %w", i, err)
			}
		}
		if err := requireNamespace(t.NamespaceID); err != nil {
			return fmt.Errorf("create tasks: task %d: %w", i, err)
		}
		if t.ID == "" {
			t.ID = NewTaskID()
		}
		if t.Phase == "" {
			t.Phase = TaskPending
		}
		if t.Phase != TaskPending {
			// 建任务只能落在 pending：其它相位必须经 grant / 终态入口推进。
			return fmt.Errorf("create tasks: task %d must start as pending, got %q", i, t.Phase)
		}
		// 建行即钉版（#800）：budget/幂等声明只在这一步从该版本 spec 取一次，之后改正文不追溯在途任务。
		lc, ok := lcCache[t.CapabilityID]
		if !ok {
			loaded, lerr := lifecycleOn(ctx, txExec{tx: tx}, t.CapabilityID)
			if lerr != nil {
				return fmt.Errorf("create tasks: task %d: %w", i, lerr)
			}
			lc = loaded
			lcCache[t.CapabilityID] = lc
		}
		t.Idempotent = lc.Idempotent
		t.MaxAttempts = lc.EffectiveMaxAttempts()
		if t.CreatedAt == 0 {
			t.CreatedAt = Now()
		}
		if t.Params == nil {
			t.Params = json.RawMessage("{}")
		}
		if err := CheckTaskParamsSize(t.ID, t.Params); err != nil {
			return fmt.Errorf("create tasks: task %d: %w", i, err)
		}
		// 未解析派发失败只能由失败 fact 路径创建，普通建行拿不到 UID 一律拒绝。
		if t.CapabilityID == "" {
			return fmt.Errorf("create tasks: task %d: 未解析任务必须经失败事实入口创建（capability_id 为空）", i)
		}
		if t.Digest == "" || t.Version <= 0 {
			return fmt.Errorf("create tasks: task %d: 已解析任务必须钉住真实 version/digest（version=%d digest=%q）",
				i, t.Version, t.Digest)
		}
		// D2：**接受即为任务输入钉版**。ns 默认值属于任务输入，不是层叠配置：
		// 它必须留下可复现载体，否则排队期间改一次 ns 配置，已接受的任务就换了一
		// 套输入（重试前/后不一致）。机器层（local > node）不在这里钉：它按
		// attempt 的节点重新解析。
		pin, ok := nsCache[t.NamespaceID]
		if !ok {
			loaded, perr := loadNamespaceInputsOn(ctx, txExec{tx: tx}, t.NamespaceID)
			if perr != nil {
				return fmt.Errorf("create tasks: task %d: %w", i, perr)
			}
			pin = loaded
			nsCache[t.NamespaceID] = pin
		}
		t.NamespaceVars = pin.vars
		t.NamespaceVarsRevision = pin.revision
		nsVarsJSON, err := marshalStringMap(pin.vars)
		if err != nil {
			return fmt.Errorf("create tasks: task %d: %w", i, err)
		}
		if len(t.Artifacts) > 0 {
			return fmt.Errorf("create task result: %w", ErrArtifactReference)
		}
		if t.Artifacts == nil {
			t.Artifacts = []protocol.TaskArtifact{}
		}
		artifactsJSON, err := json.Marshal(t.Artifacts)
		if err != nil {
			return fmt.Errorf("marshal task artifacts: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO tasks
			   (id, namespace_id, trace_id, parent_task_id, capability_id, capability,
			    version, digest, params, phase, max_attempts, idempotent, created_at, artifacts,
			    namespace_vars, namespace_vars_revision, outcomes, rerun_of, concurrency_key,
			    waiting_reason, next_attempt_at)
			 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			t.ID, t.NamespaceID, t.TraceID, t.ParentTaskID, t.CapabilityID, t.Capability,
			t.Version, t.Digest, string(t.Params), t.Phase, t.MaxAttempts, boolToInt(t.Idempotent),
			t.CreatedAt, string(artifactsJSON), nsVarsJSON, pin.revision, string(t.Outcomes), t.RerunOf,
			t.ConcurrencyKey, t.WaitingReason, t.NextAttemptAt,
		); err != nil {
			return fmt.Errorf("insert task %d (%s): %w", i, t.Capability, err)
		}
	}
	return nil
}

// namespaceInputs 是任务接受时钉住的第三层输入（ns 默认值）。
//
// revision 就是 config.md 的 namespaceVarsRevision：它只说明「这组 ns 默认是哪一版」，
// 与任务行上的 configRevision（机器 applied 版本）是两件事（C18：不能压成一个）。
type namespaceInputs struct {
	vars     map[string]string
	revision int64
}

// loadNamespaceInputsOn 在同一事务/句柄上读某个 ns 的默认值与版本。
// 没有配置行 = 空默认 + revision 0（与 GetNamespaceConfig 的「空默认」同口径）。
func loadNamespaceInputsOn(ctx context.Context, ex queryExec, namespaceID string) (namespaceInputs, error) {
	out := namespaceInputs{vars: map[string]string{}}
	var raw string
	err := ex.queryRowContext(ctx,
		`SELECT vars, revision FROM namespace_configs WHERE namespace_id = ?`, namespaceID).
		Scan(&raw, &out.revision)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, fmt.Errorf("read namespace inputs: %w", err)
	}
	vars, derr := decodeStringMap(raw)
	if derr != nil {
		return out, fmt.Errorf("read namespace inputs: %w", derr)
	}
	out.vars = vars
	return out, nil
}

// TaskInputs 解析一条任务在**当前 attempt** 里实际可用的输入值（名字 → 值 + 来源层）。
//
// 两层判据（D2）：
// - namespace 只读任务接受时钉住的快照（NamespaceVars）与它的 revision：
// 后续 namespace 配置更新不会改动已接受任务，重试/换节点也一样；
// - local / node 只读该 attempt 在 grant 时钉住的机器快照（task_attempts）：
// 本次 attempt 运行期间配置更新 / hello 重报本机值都不会改动它（同一 attempt 不漂），
// 换 attempt（换节点或重新授权）时新 attempt 自己重新解析机器层。
//
// 只返回 names 点名的键（不把整份 ns 快照灌进 run.env、也不隐式给全部键）；
// 两层都没有的名字不出现在结果里（缺失 = 该 env 键不出现，不是空串）。
//
// 没有当前 attempt 快照（任务还没 grant / 快照行缺失）→ ErrNoAttemptSnapshot。
// **绝不**回退去读当前 node_configs：那会把排队期间的配置变更算进一次还没开始
// （或早已结束）的执行，事后无法复现。G2 应在 grant 之后取输入。
func (d *DB) TaskInputs(ctx context.Context, taskID string, names []string) (map[string]EffectiveVar, error) {
	if taskID == "" {
		return nil, fmt.Errorf("task inputs: empty task_id")
	}
	t, err := d.getTaskByID(ctx, taskID)
	if err != nil {
		return nil, err
	}
	return d.taskInputsOn(ctx, d, t, names)
}

// taskInputsOn 是 TaskInputs 的句柄版（内部/测试复用）。
func (d *DB) taskInputsOn(ctx context.Context, ex queryExec, t *Task, names []string) (map[string]EffectiveVar, error) {
	out := make(map[string]EffectiveVar, len(names))
	if len(names) == 0 {
		return out, nil
	}
	if t.Attempt <= 0 {
		return nil, fmt.Errorf("%w: task %s 尚未 grant（没有可用的机器输入快照）", ErrNoAttemptSnapshot, t.ID)
	}
	snap, err := getTaskAttemptOn(ctx, ex, t.ID, t.Attempt)
	if errors.Is(err, ErrNotFound) {
		return nil, fmt.Errorf("%w: task %s attempt %d", ErrNoAttemptSnapshot, t.ID, t.Attempt)
	}
	if err != nil {
		return nil, err
	}
	for _, raw := range names {
		name, ok := varRefName(raw)
		if !ok {
			continue
		}
		if v, hit := snap.MachineVars[name]; hit {
			source := snap.MachineVarSources[name]
			if source == "" {
				source = VarSourceNode
			}
			out[name] = EffectiveVar{Value: v, Source: source}
			continue
		}
		if v, hit := t.NamespaceVars[name]; hit {
			out[name] = EffectiveVar{Value: v, Source: VarSourceNamespace}
		}
	}
	return out, nil
}

// inheritParentNamespaceTx 实现 I11④：子任务的 namespace_id 必须与父任务一致。
//
// 两档：没给（空）→ 继承；给了但与父不同 → *CrossNamespaceError（不静默修正）。
// 父任务行不存在时既不报错也不改（那种引用指向的对象不存在，不是「另一个命名空间」）。
func inheritParentNamespaceTx(ctx context.Context, tx *sql.Tx, t *Task) error {
	var parentNS string
	err := tx.QueryRowContext(ctx,
		`SELECT namespace_id FROM tasks WHERE id = ?`, *t.ParentTaskID).Scan(&parentNS)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read parent namespace: %w", err)
	}
	if t.NamespaceID == "" {
		t.NamespaceID = parentNS
		return nil
	}
	if t.NamespaceID != parentNS {
		return &CrossNamespaceError{What: "tasks.parent_task_id", Want: parentNS, Got: t.NamespaceID}
	}
	return nil
}

func (d *DB) GetTask(ctx context.Context, namespaceID, id string) (*Task, error) {
	if err := requireNamespace(namespaceID); err != nil {
		return nil, err
	}
	rows, err := d.cachedQueryContext(ctx,
		`SELECT `+taskColumns+` FROM tasks WHERE namespace_id = ? AND id = ?`, namespaceID, id)
	if err != nil {
		return nil, fmt.Errorf("get task: %w", err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("get task: %w", err)
		}
		return nil, ErrNotFound
	}
	return scanTask(rows)
}

// TaskFilter 是任务列表的过滤条件（零值 = 不过滤）。
//
// Limit 的语义与 api-conventions §7.6 一致：<=0 用默认 50，>500 夹到 500。
type TaskFilter struct {
	Phase      string
	TraceID    string
	NodeID     string
	Capability string
	Limit      int
	Offset     int
}

// ListTasks 列出命名空间内的任务（最新在前）；空列表返回 []。
func (d *DB) ListTasks(ctx context.Context, namespaceID string, f TaskFilter) ([]*Task, error) {
	if err := requireNamespace(namespaceID); err != nil {
		return nil, err
	}
	limit := f.Limit
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	if f.Offset < 0 {
		f.Offset = 0
	}
	q := `SELECT ` + taskColumns + ` FROM tasks WHERE namespace_id = ?`
	args := []any{namespaceID}
	if f.Phase != "" {
		q += ` AND phase = ?`
		args = append(args, f.Phase)
	}
	if f.TraceID != "" {
		q += ` AND trace_id = ?`
		args = append(args, f.TraceID)
	}
	if f.NodeID != "" {
		q += ` AND node_id = ?`
		args = append(args, f.NodeID)
	}
	if f.Capability != "" {
		q += ` AND capability = ?`
		args = append(args, f.Capability)
	}
	q += ` ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?`
	args = append(args, limit, f.Offset)

	rows, err := d.cachedQueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list tasks: %w", err)
	}
	defer rows.Close()
	out := []*Task{}
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ListTasksByTrace 按 trace 列出全部任务（**建行顺序**，供 trace 视图按时间线展示）。
func (d *DB) ListTasksByTrace(ctx context.Context, namespaceID, traceID string) ([]*Task, error) {
	if err := requireNamespace(namespaceID); err != nil {
		return nil, err
	}
	if traceID == "" {
		return nil, fmt.Errorf("list tasks by trace: empty trace_id")
	}
	rows, err := d.cachedQueryContext(ctx,
		`SELECT `+taskColumns+` FROM tasks
		  WHERE namespace_id = ? AND trace_id = ?
		  ORDER BY created_at, id`, namespaceID, traceID)
	if err != nil {
		return nil, fmt.Errorf("list tasks by trace: %w", err)
	}
	defer rows.Close()
	out := []*Task{}
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// CountTasksByTrace 数某 trace 的任务行（trace 列表的「多少步」）。
func (d *DB) CountTasksByTrace(ctx context.Context, namespaceID, traceID string) (int, error) {
	if err := requireNamespace(namespaceID); err != nil {
		return 0, err
	}
	var n int
	if err := d.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM tasks WHERE namespace_id = ? AND trace_id = ?`,
		namespaceID, traceID).Scan(&n); err != nil {
		return 0, fmt.Errorf("count tasks by trace: %w", err)
	}
	return n, nil
}

const maxAncestorDepth = 64 // 递归上限：parent_task_id / rerun_of 被写坏成环时不许打穿（rerun_of 那条链的上限已写进 api/resource.yaml 的 status.attemptIndex）

// AncestorDepth 返回任务深度（含自身：根 = 1；查不到 = 0）：派发预算用它算 hop。
func (d *DB) AncestorDepth(ctx context.Context, namespaceID, taskID string) (int, error) {
	if err := requireNamespace(namespaceID); err != nil {
		return 0, err
	}
	if taskID == "" {
		return 0, nil
	}
	var depth int
	if err := d.queryRowContext(ctx,
		`WITH RECURSIVE ancestors(id, parent_task_id, depth) AS (
		     SELECT id, parent_task_id, 1 FROM tasks WHERE namespace_id = ? AND id = ?
		     UNION ALL
		     SELECT t.id, t.parent_task_id, a.depth + 1
		       FROM tasks t JOIN ancestors a ON t.id = a.parent_task_id
		      WHERE t.namespace_id = ? AND a.depth < ?)
		 SELECT COALESCE(MAX(depth), 0) FROM ancestors`,
		namespaceID, taskID, namespaceID, maxAncestorDepth).Scan(&depth); err != nil {
		return 0, fmt.Errorf("ancestor depth: %w", err)
	}
	return depth, nil
}

// ListDispatchableTasks 取出「此刻可以派发」的 pending 任务（跨命名空间，调度器用）。
//
// 判据：phase=pending 且 (next_attempt_at IS NULL OR next_attempt_at <= now)，
// 且**没有取消在飞**（cancel_requested_at IS NULL）：已请求取消的任务永不再进派发候选。
// 退避中的与等待配置的任务不会被捞出来——它们的 next_attempt_at 在未来。
func (d *DB) ListDispatchableTasks(ctx context.Context, now int64, limit int) ([]*Task, error) {
	return d.ListDispatchableTasksAfter(ctx, now, limit, 0, "")
}

// ListDispatchableTasksAfter 是带游标的同一判据（#792 ③：派发扫描的队头阻塞）。
//
// 只要「最老的 limit 条」时，前 100 条里任何一条长期落不了地（节点满槽 / 未部署 /
// 静默拒绝）就会把第 101 条以后可立即执行的新任务永久饿死。调用方拿上一批最后一条的
// (createdAt, id) 作游标翻页、到底后回到起点，保证每个仍可派发的任务都在有限轮内被扫到。
// 排序键不变（created_at, id），游标是同一个元组的严格后继，不会漏也不会重。
func (d *DB) ListDispatchableTasksAfter(ctx context.Context, now int64, limit int, afterCreatedAt int64, afterID string) ([]*Task, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := d.cachedQueryContext(ctx,
		`SELECT `+taskColumns+` FROM tasks
		  WHERE phase = ? AND (next_attempt_at IS NULL OR next_attempt_at <= ?)
		    AND cancel_requested_at IS NULL
		    AND waiting_reason <> ? AND (created_at, id) > (?, ?)
		  ORDER BY created_at, id
		  LIMIT ?`, TaskPending, now, WaitingForPredecessor, afterCreatedAt, afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("list dispatchable tasks: %w", err)
	}
	defer rows.Close()
	out := []*Task{}
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// SetTaskWaitingReason 记录 pending 的等待原因，返回是否真的落盘（调用方据此定告警节奏）。
// 「没变就不写」是硬要求：派发扫描每 250ms 一轮，稳定态必须写 0 行（#722）；判据写在同一句
// UPDATE 里（只有 pending 且未请求取消才改），reason 传 "" 即清空。
func (d *DB) SetTaskWaitingReason(ctx context.Context, taskID, reason string) (bool, error) {
	if taskID == "" {
		return false, fmt.Errorf("set waiting reason: taskID required")
	}
	if reason != "" && !protocol.WaitingReason(reason).Valid() {
		return false, fmt.Errorf("set waiting reason: %q 不在封闭集合", reason)
	}
	res, err := d.execContext(ctx,
		`UPDATE tasks SET waiting_reason = ?
		  WHERE id = ? AND phase = ? AND cancel_requested_at IS NULL
		    AND waiting_reason <> ?`,
		reason, taskID, TaskPending, reason)
	if err != nil {
		return false, fmt.Errorf("set waiting reason %s: %w", taskID, err)
	}
	n, rerr := res.RowsAffected()
	if rerr != nil {
		return false, fmt.Errorf("set waiting reason %s: rows: %w", taskID, rerr)
	}
	return n > 0, nil
}

// AssignTask 记录**派发候选**：这次想派给哪个节点。
//
// 它**不授执行权**：phase 仍是 pending、没有 lease、没有 attempt token。
// 真正授权发生在 GrantLease（节点 accept 之后）——这样「派了但节点没接」
// 不会消耗尝试预算，也不会让一条 pending 任务凭空显示成 running。
//
// assignmentID 是这次候选的身份（中枢生成，随 task.assign 帧下发）；节点 grant 时
// 必须带回同一个值，否则视为旧派发（ErrNoAssignment）。
//
// 两条硬条件写在**同一条 UPDATE** 里（不先读后写）：
// - cancel_requested_at IS NULL：已请求取消的任务永不再被选点；
// - 目标节点必须仍 online 且未排空（EXISTS 子查询）：draining/offline 的节点不接新任务。
//
// 前面的节点状态读只用于给出准确错误，真正的判定在 UPDATE 的 WHERE 里（原子）。
//
// assignment 带**统一有界窗口**（AssignmentWindowSec）：它节点侧 pending reservation 同一截止
// 时刻（task.dispatch.assignmentExpiresAt），窗口失效后 grant 不得再用；窗口内重复 assign 幂等。
func (d *DB) AssignTask(ctx context.Context, taskID, nodeID, assignmentID string, proposedAttempt int) error {
	return d.AssignTaskAt(ctx, taskID, nodeID, assignmentID, proposedAttempt, Now())
}

// AssignTaskAt 是 AssignTask 的显式时钟版（测试/帧时刻可注入）。
func (d *DB) AssignTaskAt(ctx context.Context, taskID, nodeID, assignmentID string, proposedAttempt int, now int64) error {
	if taskID == "" || nodeID == "" || assignmentID == "" {
		return fmt.Errorf("assign task: taskID/nodeID/assignmentID required")
	}
	if now == 0 {
		now = Now()
	}
	// 槽位已在此前抢过；节点不存在 / 非 online / 排空中 → 不该选它（EligibleNodes 的硬条件）。
	var (
		nodeStatus   string
		nodeDraining bool
	)
	nerr := d.QueryRowContext(ctx, `SELECT status, draining FROM nodes WHERE id = ?`, nodeID).
		Scan(&nodeStatus, &nodeDraining)
	if errors.Is(nerr, sql.ErrNoRows) {
		return fmt.Errorf("%w: node %s", ErrNotFound, nodeID)
	}
	if nerr != nil {
		return fmt.Errorf("assign task %s: read node: %w", taskID, nerr)
	}
	if nodeStatus != NodeStatusOnline || nodeDraining {
		return fmt.Errorf("%w: node %s 不接新任务（online=%t draining=%t）",
			ErrInvalidTransition, nodeID, nodeStatus == NodeStatusOnline, nodeDraining)
	}

	cur, cerr := d.getTaskByID(ctx, taskID)
	if cerr != nil {
		return fmt.Errorf("assign task %s: %w", taskID, cerr)
	}
	// 同一身份只可重放有效窗口，过期不得刷新。UPDATE 也排除同一
	// assignment_id，防止并发写入后把同一 reservation 的 deadline 重开。
	if cur.AssignmentID == assignmentID {
		if cur.Phase == TaskPending && cur.CancelRequestedAt == nil &&
			cur.NodeID != nil && *cur.NodeID == nodeID &&
			cur.AssignmentExpiresAt != nil && *cur.AssignmentExpiresAt > now {
			return nil
		}
		return fmt.Errorf("%w: task %s 的 assignment %q 不可刷新", ErrNoAssignment, taskID, assignmentID)
	}

	expiresAt := now + AssignmentWindowSec
	res, err := d.ExecContext(ctx,
		`UPDATE tasks SET assignment_id = ?, node_id = ?, proposed_attempt = ?,
		        assignment_expires_at = ?
		  WHERE id = ? AND phase = ? AND cancel_requested_at IS NULL
		    AND assignment_id <> ?
		    AND EXISTS (SELECT 1 FROM nodes WHERE id = ? AND status = ? AND draining = 0)`,
		assignmentID, nodeID, proposedAttempt, expiresAt,
		taskID, TaskPending, assignmentID, nodeID, NodeStatusOnline)
	if err != nil {
		return fmt.Errorf("assign task %s: %w", taskID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("assign task %s rows: %w", taskID, err)
	}
	if n == 0 {
		return fmt.Errorf("%w: task %s is not dispatchable（pending 且未取消才可派）", ErrInvalidTransition, taskID)
	}
	return nil
}

// TaskRejectSlotUnavailable 是 task.reject.reason 的第二个合法值（A3 正式扩码）。
//
// T3 会把 `stale_config | slot_unavailable` 写进共享封闭集合；在 T3 的 delta 到货前
// store 本地先接受它，因为「容量不可用」不能拿 stale_config 伪装（父裁决）。
const TaskRejectSlotUnavailable = "slot_unavailable"

// RejectAssignment 处理节点的 `task.reject`：合法理由只有两个：
//
// - `stale_config`：机器级配置还没 apply 完 → 回 pending + waiting_for_config + 退避；
// - `slot_unavailable`：本机没有真实空槽 / 预算已满 / 已有占用 → 回 waiting_for_slot + 退避。
//
// 两条路径都**不计 attempt、不占槽、不改 node 归属**：它们不是执行失败（否则一次配置
// 延迟或一次容量抖动就能把任务打成 abandoned）。未知理由一律 fail-closed。
func (d *DB) RejectAssignment(ctx context.Context, taskID, assignmentID, reason string, now int64) error {
	if !protocol.IsTaskRejectReason(reason) && reason != TaskRejectSlotUnavailable {
		return fmt.Errorf("%w: task.reject 只允许 stale_config | slot_unavailable，得到 %q", ErrInvalidTransition, reason)
	}
	if taskID == "" || assignmentID == "" {
		return fmt.Errorf("%w: reject 必须带 taskID/assignmentID", ErrNoAssignment)
	}
	if now == 0 {
		now = Now()
	}
	return d.writeTx(ctx, "reject assignment "+taskID, func(ex txExec) error {
		var err error
		var (
			phase     string
			rowAssign string
			attempt   int
		)
		err = ex.queryRowContext(ctx,
			`SELECT phase, assignment_id, attempt FROM tasks WHERE id = ?`, taskID).
			Scan(&phase, &rowAssign, &attempt)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("reject assignment %s: %w", taskID, err)
		}
		if phase != TaskPending {
			return fmt.Errorf("%w: task %s is %s", ErrInvalidTransition, taskID, phase)
		}
		if rowAssign != assignmentID {
			return fmt.Errorf("%w: task %s assignment %s != %s", ErrNoAssignment, taskID, rowAssign, assignmentID)
		}
		waiting, delay := WaitingForConfig, StaleConfigBackoff(attempt)
		if reason == TaskRejectSlotUnavailable {
			waiting, delay = WaitingForSlot, SlotUnavailableBackoff(attempt)
		}
		res, err := ex.execContext(ctx,
			`UPDATE tasks
		    SET assignment_id = '', proposed_attempt = 0, assignment_expires_at = NULL,
		        node_id = NULL, node_name = '', waiting_reason = ?, next_attempt_at = ?
		  WHERE id = ? AND phase = ? AND assignment_id = ? AND cancel_requested_at IS NULL`,
			waiting, now+delay, taskID, TaskPending, assignmentID)
		if err != nil {
			return fmt.Errorf("reject assignment %s: %w", taskID, err)
		}
		if n, err := res.RowsAffected(); err != nil {
			return fmt.Errorf("reject assignment %s rows: %w", taskID, err)
		} else if n == 0 {
			return fmt.Errorf("%w: task %s 不再接受候选拒绝", ErrNoAssignment, taskID)
		}
		return nil
	})
}

// TaskResult 是一次执行的结果（task.result 帧的领域形态）。
//
// Reason 是封闭集合里的失败/结束原因码（protocol.Reason*）；成功时可为空。
// 进程组是否回收**不在这里**：那是 cancel.ack 的 processGroupReaped 字段
// （契约 D-I8：取消等 reap 才释放槽位），结果的到达本身就意味着这次执行结束了。
type TaskResult struct {
	Phase      string                  `json:"phase"`
	Reason     string                  `json:"reason"`
	Summary    string                  `json:"summary"`
	Artifacts  []protocol.TaskArtifact `json:"artifacts"`
	Error      string                  `json:"error"`
	ExitCode   *int                    `json:"exitCode"`
	StartedAt  time.Time               `json:"startedAt"`
	FinishedAt time.Time               `json:"finishedAt"`
}

// resultTimeSeconds is only a nullable projection of reported process facts.
// No start/finish is invented for before-spawn failures.
func resultTimeSeconds(t time.Time) *int64 {
	if t.IsZero() {
		return nil
	}
	v := t.Unix()
	return &v
}

// MarshalJSON keeps the typed empty-list contract on result callers too.
func (r TaskResult) MarshalJSON() ([]byte, error) {
	type plain TaskResult
	r.StartedAt = r.StartedAt.UTC()
	r.FinishedAt = r.FinishedAt.UTC()
	if r.Artifacts == nil {
		r.Artifacts = []protocol.TaskArtifact{}
	}
	return json.Marshal(plain(r))
}

// normalizeTaskError 决定 error 列写什么：失败/放弃必须有原因（不变量：失败一定有说明）。
func normalizeTaskError(result TaskResult) string {
	msg := result.Error
	if msg == "" {
		msg = result.Reason
	}
	if msg == "" && (result.Phase == TaskFailed || result.Phase == TaskAbandoned) {
		msg = result.Summary
	}
	if msg == "" && (result.Phase == TaskFailed || result.Phase == TaskAbandoned) {
		msg = result.Phase
	}
	return msg
}

// RequestCancel 记录一次**用户取消**意图（取消与 grant 的**唯一线性化点**）。
//
// - pending：没有执行者，直接终态（cancelled），不需要等 ack；
// - running：只落 cancel_reason + cancel_requested_at + stop_intent，等节点 cancel.ack
// 带回 processGroupReaped=true 才置终态并释放槽位（进程可能还在跑）。
//
// 读与写必须在**同一个事务**里（DSN `_txlock=immediate`，写锁在事务起点拿下）：
// 先读后写的两步之间如果被 grant 插进来，就会把一条**正在跑**的任务无条件改成已取消，
// 而节点上的进程还在用着那个槽位。现在两种赢法都是对的：
// - 取消先赢（pending → 终态）：随后的 grant 看到终态/取消标记，直接拒；
// - grant 先赢（pending → running）：取消走 running 分支，只记意图，等 reap。
//
// 重复取消是幂等的（返回 nil，保留第一次的原因）：网关重试/两个管理员同时点
// 不该变成 409。已终态 → ErrInvalidTransition（调用方翻 409）。
//
// 相位由**意图**决定（取消 → cancelled），不由 reason 字面决定：reason 是契约里的
// 人话原因（TaskActionRequest.reason「人话原因（可选；写进 cancel_requested 事实）」），
// 拿它当封闭码用会把 `{"reason":"e2e 运行中取消"}` 误判成放弃（#336）。
func (d *DB) RequestCancel(ctx context.Context, taskID, reason string, now int64) error {
	return d.requestStop(ctx, taskID, reason, TaskCancelled, StopIntentCancel, now)
}

// RequestAbandon 记录一次**用户放弃**意图（`POST …/tasks/{taskId}/abandon`）。
//
// 与 RequestCancel 共用同一套状态机/线性化点，唯一区别是 pending 直接落终态时的
// 相位：放弃是 abandoned（契约：abandon 动作的终态是 abandoned_by_user）。
//
// 为什么必须由调用方给意图、而不是从 reason 反推：reason 是人话，
// `{"reason":"give up"}` 与 `{"reason":"e2e 运行中取消"}` 在字面上没有任何区别，
// 只有端点知道用户在点「取消」还是「放弃」。
func (d *DB) RequestAbandon(ctx context.Context, taskID, reason string, now int64) error {
	return d.requestStop(ctx, taskID, reason, TaskAbandoned, StopIntentAbandon, now)
}

// requestStop 是 cancel / abandon 的共同实现。finalPhase 是 **pending** 任务直接落
// 终态时的相位；running 任务只记意图（stop_intent + cancel_reason + cancel_requested_at），
// 终态由 cancel.ack / 租约回收按落库的 stop_intent 裁定（见 cancelPhase）。
func (d *DB) requestStop(ctx context.Context, taskID, reason, finalPhase, stopIntent string, now int64) error {
	if reason == "" {
		reason = defaultStopReason(finalPhase)
	}
	if now == 0 {
		now = Now()
	}
	return d.writeTx(ctx, "request cancel "+taskID, func(ex txExec) error {
		var err error
		var (
			phase     string
			cancelReq sql.NullInt64
		)
		err = ex.queryRowContext(ctx,
			`SELECT phase, cancel_requested_at FROM tasks WHERE id = ?`, taskID).
			Scan(&phase, &cancelReq)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("request cancel %s: read: %w", taskID, err)
		}
		if IsTerminalPhase(phase) {
			return fmt.Errorf("%w: task %s already %s", ErrInvalidTransition, taskID, phase)
		}

		if err := applyStopOn(ctx, ex, taskID, phase, cancelReq.Valid, reason, finalPhase, stopIntent, now); err != nil {
			return err
		}
		return nil
	})
}

func applyStopOn(ctx context.Context, ex queryExec, taskID, phase string, cancelRequested bool, reason, finalPhase, stopIntent string, now int64) error {
	switch phase {
	case TaskPending:
		res, uerr := ex.execContext(ctx,
			`UPDATE tasks SET phase = ?, finished_at = ?, summary = '', artifacts = '[]',
			        lease_until = NULL, lease_id = '', waiting_reason = '', next_attempt_at = NULL,
			        assignment_id = '', proposed_attempt = 0, assignment_expires_at = NULL,
			        cancel_reason = ?, cancel_requested_at = ?, stop_intent = ?, error = ?
			  WHERE id = ? AND phase = ? AND cancel_requested_at IS NULL`,
			finalPhase, now, reason, now, stopIntent, reason, taskID, TaskPending)
		if uerr != nil {
			return fmt.Errorf("request cancel %s: write: %w", taskID, uerr)
		}
		if n, rerr := res.RowsAffected(); rerr != nil {
			return fmt.Errorf("request cancel %s: rows: %w", taskID, rerr)
		} else if n == 0 {
			return fmt.Errorf("%w: task %s 已不在可取消状态", ErrInvalidTransition, taskID)
		}
	case TaskRunning:
		if cancelRequested {
			return nil
		}
		res, uerr := ex.execContext(ctx,
			`UPDATE tasks SET cancel_reason = ?, cancel_requested_at = ?, stop_intent = ?
			  WHERE id = ? AND phase = ? AND cancel_requested_at IS NULL`,
			reason, now, stopIntent, taskID, TaskRunning)
		if uerr != nil {
			return fmt.Errorf("request cancel %s: write: %w", taskID, uerr)
		}
		if n, rerr := res.RowsAffected(); rerr != nil {
			return fmt.Errorf("request cancel %s: rows: %w", taskID, rerr)
		} else if n == 0 {
			return fmt.Errorf("%w: task %s 已不在可取消状态", ErrInvalidTransition, taskID)
		}
	default:
		return fmt.Errorf("%w: task %s is %s", ErrInvalidTransition, taskID, phase)
	}
	return nil
}

// defaultStopReason 是没给原因时写进 cancel_reason 的默认码（按意图取，不按相位猜）。
func defaultStopReason(finalPhase string) string {
	if finalPhase == TaskAbandoned {
		return protocol.ReasonAbandonedByUser
	}
	return protocol.ReasonCancelledByUser
}

// cancelPhase 把**已落库的停止意图**翻成终态相位（cancel.ack / 租约回收路径）。
//
// 判据是 stop_intent 列（cancel / abandon），**不是** reason 的字符串字面：
// - 用户取消（stop_intent=cancel）恒为 cancelled——reason 是契约里的人话，
// `{"reason":"e2e 运行中取消"}` 曾被 literal 比较误判成 abandoned（#336 的真 bug）；
// - 用户放弃（stop_intent=abandon）恒为 abandoned，与 reason 是不是默认码无关
// （#348 文档化的边界：running + /abandon + 人话 reason 曾经落 cancelled，已修）。
//
// stop_intent 为空/未知只可能来自未带该列的存量行（v4 新库不会出现）：那时按
// reason 的封闭码兜底，保持旧行为且不 panic。
func cancelPhase(stopIntent, reason string) string {
	switch stopIntent {
	case StopIntentAbandon:
		return TaskAbandoned
	case StopIntentCancel:
		return TaskCancelled
	}
	switch reason {
	case protocol.ReasonAbandonedByUser, string(protocol.CancelReasonInfra):
		return TaskAbandoned
	}
	return TaskCancelled
}

// RecoverLostLeases 回收**真正失联**的 running 任务（调度巡检的唯一入口）。
//
// 两类候选人：租约到点的 running 任务，以及**所在节点已 offline** 的 running 任务。
// `draining` **不是**失联：drain 是「不再接新任务、把存量跑完」，在跑的照常续租。
//
// 决策分三条，判据只用任务行上钉住的事实（不回读能力，避免「能力改过一次就换了语义」）：
//
//	有停止意图            → 终局（cancelPhase(stop_intent, reason)），**绝不 retry**
//	attempt < maxAttempts → 回 pending + retry_backoff + 退避（会重跑）
//	否则                  → abandoned（infra 原因：重试预算用尽）
//
// 租约失联**不看 idempotent**（#661）：maxAttempts 才是运维声明的重试预算，而幂等声明
// 曾被当成「失联一律不重试」——于是 10–37 分钟的 implement 一步被一次 ≥TTL 的隧道抖动
// 整单作废。声明「绝不重跑」的正确写法是 maxAttempts: 1（那时这里仍然直接终态）。
// 「同一次执行跑两遍」由 attempt 栅栏挡住：重排不动 attempt、新 grant 换新 token 并覆盖
// 哈希，旧进程的 emit/result 一律被拒；旧进程组最迟在它自己的 deadline+TERM 宽限内被
// KILL，而重排的退避不小于 RetryBackoff(attempt)+LeaseTermGrace，新 attempt 不会与它同时跑。
//
// 物理槽位的默认规则是**不在这里释放**：租约过期只吊销授权，不证明进程组已回收；
// 节点 offline 也只说明连接断了。物理槽必须由可信事实回收：`cancel.ack` 的
// reaped=true、ReapTaskAttempt / ReclaimStaleSlots 的明确实例事实。唯一例外是
// abandon 终局（#660）：不会再有入口为它补 reaped，两本账留下就是永久满负荷。
//
// 返回 (重排条数, 直接终态条数)。
func (d *DB) RecoverLostLeases(ctx context.Context, now int64) (int, int, error) {
	requeued, abandoned, err := d.RecoverLostLeasesTracking(ctx, now)
	return requeued, len(abandoned), err
}

func (d *DB) RecoverLostLeasesTracking(ctx context.Context, now int64) (int, []*Task, error) {
	if now == 0 {
		now = Now()
	}
	// 节点离线不单独构成失联（#849）：lease_until 就是容忍度，离线即回收会让巡检撞上重连间隙。
	rows, err := d.QueryContext(ctx,
		`SELECT `+taskColumns+` FROM tasks
		  WHERE phase = ? AND lease_until IS NOT NULL AND lease_until <= ?`,
		TaskRunning, now)
	if err != nil {
		return 0, nil, fmt.Errorf("recover lost leases: %w", err)
	}
	lost := []*Task{}
	for rows.Next() {
		t, serr := scanTask(rows)
		if serr != nil {
			rows.Close()
			return 0, nil, serr
		}
		lost = append(lost, t)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, nil, fmt.Errorf("recover lost leases: iterate: %w", err)
	}
	rows.Close()

	requeued := 0
	abandoned := []*Task{}
	for _, t := range lost {
		rq, err := d.recoverOne(ctx, t, now)
		if err != nil {
			return requeued, abandoned, err
		}
		if rq {
			requeued++
		} else {
			abandoned = append(abandoned, t)
		}
	}
	return requeued, abandoned, nil
}

// recoverOne 处理一条过期租约（一个事务）。
//
// CAS 双守卫 `phase='running' AND attempt=?`：判断与写入之间任务可能刚被续租/取消/
// 重派，那种情况下这一行都不动。槽位处理见 RecoverLostLeases。
func (d *DB) recoverOne(ctx context.Context, t *Task, now int64) (requeued bool, err error) {
	var retv0 bool
	if err := d.writeTx(ctx, "recover lease "+t.ID, func(ex txExec) error {
		requeued, err = d.recoverOneTx(ctx, ex.tx, t, now)
		if err != nil {
			return err
		}
		retv0 = requeued
		return nil
	}); err != nil {
		return false, err
	}
	return retv0, nil
}

// recoverOneTx 是 recoverOne 的事务内核心：槽位事实与相位决策必须同事务，否则中间
// 窗口会出现「任务已 pending、槽还绑着旧 attempt」，而终态收敛只看终态。
func (d *DB) recoverOneTx(ctx context.Context, tx *sql.Tx, t *Task, now int64) (requeued bool, err error) {
	var (
		phase        string
		attempt      int
		cancelReq    sql.NullInt64
		cancelReason sql.NullString
		stopIntent   string
		instanceID   string
		nodeID       sql.NullString
	)
	err = tx.QueryRowContext(ctx,
		`SELECT phase, attempt, cancel_requested_at, cancel_reason, stop_intent, lease_instance_id, node_id FROM tasks WHERE id = ?`, t.ID).
		Scan(&phase, &attempt, &cancelReq, &cancelReason, &stopIntent, &instanceID, &nodeID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("recover lease %s: read: %w", t.ID, err)
	}
	if phase != TaskRunning || attempt != t.Attempt {
		return false, nil // 并发下已经被别人处理过
	}

	// 候选集会包含「节点行不在了 / 已 offline」的 running 任务（它们不会再有结果）；
	// 但这只决定任务相位，**不**用来释放物理槽位。
	switch {
	case cancelReq.Valid:
		// 已请求取消：授权回收 = 直接终局，**绝不重排/重试**。
		// 原因码保留用户的取消原因（不是 lease_expired）：用户看到的是「我取消了」。
		reason := cancelReason.String
		if reason == "" {
			reason = protocol.ReasonAbandonedByUser
		}
		finalPhase := cancelPhase(stopIntent, reason)
		ok, ferr := d.finishTxGuarded(ctx, tx, t.ID, TaskRunning, finalPhase, "", nil, now)
		if ferr != nil {
			return false, ferr
		}
		if !ok {
			return false, nil
		}
		if _, werr := tx.ExecContext(ctx,
			`UPDATE tasks SET error = ? WHERE id = ?`, reason, t.ID); werr != nil {
			return false, fmt.Errorf("recover lease %s: write reason: %w", t.ID, werr)
		}
		if _, aerr := finishAttemptOn(ctx, txExec{tx: tx}, t.ID, attempt, finalPhase, reason,
			now, "", false); aerr != nil {
			return false, fmt.Errorf("recover lease %s: %w", t.ID, aerr)
		}
		// 槽位不释放：reaped 还没被确认，物理槽必须保持占用（等节点事实）。
	case t.Attempt < t.MaxAttempts:
		if _, uerr := tx.ExecContext(ctx,
			`UPDATE tasks SET phase = ?, waiting_reason = ?, next_attempt_at = ?,
			        node_id = NULL, node_name = '', lease_id = '', lease_until = NULL,
			        lease_instance_id = '', attempt_token_hash = '',
			        decision = '', decision_at = NULL, decision_token_hash = '', decision_expires_at = NULL,
			        assignment_id = '', proposed_attempt = 0, assignment_expires_at = NULL
			  WHERE id = ? AND phase = ? AND attempt = ? AND cancel_requested_at IS NULL`,
			TaskPending, WaitingRetryBackoff, now+LostLeaseRequeueBackoff(t.Attempt),
			t.ID, TaskRunning, t.Attempt); uerr != nil {
			return false, fmt.Errorf("recover lease %s: requeue: %w", t.ID, uerr)
		}
		// attempt 事实保留（旧进程可能还在跑）：只标 requeued，reaped 仍为 NULL。
		if _, aerr := finishAttemptOn(ctx, txExec{tx: tx}, t.ID, attempt, AttemptPhaseRequeued, "",
			now, "", false); aerr != nil {
			return false, fmt.Errorf("recover lease %s: %w", t.ID, aerr)
		}
		requeued = true
	default:
		// 走到这里只有一个原因：预算用尽（attempt >= maxAttempts）。maxAttempts<=0 的
		// 存量行仍归到 lease_expired：那是病因，不能谎报「预算用尽」。
		reason := protocol.ReasonLeaseExpired
		if t.MaxAttempts > 0 && t.Attempt >= t.MaxAttempts {
			reason = protocol.ReasonMaxAttemptsExceeded
		}
		ok, ferr := d.finishTxGuarded(ctx, tx, t.ID, TaskRunning, TaskAbandoned, "", nil, now)
		if ferr != nil {
			return false, ferr
		}
		if !ok {
			return false, nil
		}
		if _, uerr := tx.ExecContext(ctx,
			`UPDATE tasks SET error = ? WHERE id = ?`, reason, t.ID); uerr != nil {
			return false, fmt.Errorf("recover lease %s: write reason: %w", t.ID, uerr)
		}
		// 终局：不会再有可信 reaped 事实，同事务把两本账都收敛掉——执行账写 reaped，
		// 槽账按 (busy_task, busy_attempt) 精确释放自己那一格（#660：留任一处即永久满负荷）。
		if _, aerr := finishAttemptOn(ctx, txExec{tx: tx}, t.ID, attempt, TaskAbandoned, reason,
			now, ReclaimReasonLeaseAbandon, true); aerr != nil && !errors.Is(aerr, ErrNotFound) {
			return false, fmt.Errorf("recover lease %s: %w", t.ID, aerr)
		}
		// attempt 行缺失时上面不释槽：用任务行钉住的实例再精确清一次（幂等）。
		if _, rerr := releaseSlotBindingOn(ctx, txExec{tx: tx}, nodeID.String, instanceID, t.ID, attempt, now); rerr != nil {
			return false, fmt.Errorf("recover lease %s: %w", t.ID, rerr)
		}
	}
	return requeued, nil
}

// VerifyAttemptToken 用明文令牌换任务（emit / task.result 的权威校验）。
//
// 判据四条，缺一不可：库里 sha256 与传入一致、相位是 running、**没有取消在飞**、
// **租约尚未过期**。旧 attempt 的令牌必然对不上：每次 grant 都会换一个随机令牌并
// 覆盖哈希，于是「上一代执行的进程在重派后继续 emit」会被稳定拒掉。
//
// 过期租约返回 ErrLeaseMismatch（与 emit 接受事务里的同一条判据同口径）：
// 这个函数被声明为 task.result 的权威校验，不能声称「令牌对就算授权」却漏掉到期。
// 真正不可绕过的版本仍是 EmitAuthorized / CompleteTaskAt：它们在同一个事务里
// 重做全部判定，本函数只是快速失败与诊断。
//
// 取消一发起就**立刻收回令牌**（返回 ErrTaskNotRunning → 网关 409 task_not_running）：
// 被要求停下的执行体不该还能 emit 出新任务、也不该还能写终态——它的结局由
// cancel.ack（processGroupReaped）裁定。
func (d *DB) VerifyAttemptToken(ctx context.Context, taskID, token string) (*Task, error) {
	if taskID == "" || token == "" {
		return nil, fmt.Errorf("%w: taskID/token required", ErrAttemptTokenInvalid)
	}
	t, err := d.getTaskByID(ctx, taskID)
	if errors.Is(err, ErrNotFound) {
		return nil, fmt.Errorf("%w: task %s not found", ErrAttemptTokenInvalid, taskID)
	}
	if err != nil {
		return nil, err
	}
	if t.AttemptTokenHash == "" || hashAttemptToken(token) != t.AttemptTokenHash {
		return nil, fmt.Errorf("%w: token does not match task %s", ErrAttemptTokenInvalid, taskID)
	}
	if t.Phase != TaskRunning {
		return nil, fmt.Errorf("%w: task %s is %s (reason %s)",
			ErrTaskNotRunning, taskID, t.Phase, protocol.ReasonTaskNotRunning)
	}
	if t.CancelRequestedAt != nil {
		return nil, fmt.Errorf("%w: task %s 已请求取消（%s），执行授权已收回",
			ErrTaskNotRunning, taskID, t.CancelReason)
	}
	if t.LeaseUntil == nil || *t.LeaseUntil <= Now() {
		return nil, fmt.Errorf("%w: task %s 的租约已过期", ErrLeaseMismatch, taskID)
	}
	return t, nil
}

// 为什么终态**保留** attempt_token_hash：它是「最后一次发出的令牌」的记录，
// 让 VerifyAttemptToken 能把「令牌是错的」（401 token_invalid）与「令牌对、但任务
// 已经结束」（409 task_not_running）分开——这对节点侧排障是决定性的区别。
// 下一次 grant 会覆盖它，租约回收（回 pending）会清掉它（那一代执行已作废）。

// hashAttemptToken 是尝试令牌的唯一摘要口径（sha256 hex）。
func hashAttemptToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// reapAttemptForTaskTx 收束「tasks 上的当前 attempt」的物理事实：写 attempt 级
// 诊断/reaped 事实，并只清它自己绑定的那个槽（instance + task + attempt 三重核对）。
// 按 task_id 一把清会把旧进程还在用的槽放给下一个任务；快照行缺失时退回按任务行
// 绑定的实例释放，不把物理槽永久钉死。
func reapAttemptForTaskTx(ctx context.Context, tx *sql.Tx, taskID string, attempt int, phase, errMsg string,
	nodeID, instanceID string, now int64, reason string) error {
	ex := txExec{tx: tx}
	// 已 reaped 的 attempt 整行幂等：重复 ACK/回收不再写 phase/error/finished_at/reaped_at，
	// 也不重复清槽（第一次回收已经把它清过）。
	row, rerr := getTaskAttemptOn(ctx, ex, taskID, attempt)
	if rerr != nil && !errors.Is(rerr, ErrNotFound) {
		return rerr
	}
	if rerr == nil && row.ReapedAt != nil {
		return nil
	}
	if _, err := finishAttemptOn(ctx, ex, taskID, attempt, phase, errMsg, now, reason, true); err != nil &&
		!errors.Is(err, ErrNotFound) {
		return err
	}
	if _, err := releaseSlotBindingOn(ctx, ex, nodeID, instanceID, taskID, attempt, now); err != nil {
		return err
	}
	return nil
}

// finishTxGuarded 是「进入终态」的唯一 SQL 点：相位 + finished_at + summary/artifacts，
// 清掉执行授权事实（终态行不该再持有租约证据），并以 fromPhase 为 CAS 守卫
// （fromPhase 空 = 不守）。
//
// 传 tx 而不是直接用连接池：所有调用点都已经在事务里，走池既看不到本事务的写，
// 又平白多占一条连接（SQLite 单写，会直接把自己锁死）。
//
// 返回 false 表示该行已不在 fromPhase（并发下被别人推进过），调用方必须放弃本次写。
func (d *DB) finishTxGuarded(ctx context.Context, tx *sql.Tx, taskID, fromPhase, phase, summary string,
	artifacts []protocol.TaskArtifact, now int64) (bool, error) {
	if !IsTerminalPhase(phase) {
		return false, fmt.Errorf("%w: finish requires terminal phase, got %q", ErrInvalidTransition, phase)
	}
	if artifacts == nil {
		var err error
		artifacts, err = uploadedManifestOn(ctx, txExec{tx: tx}, taskID, 0)
		if err != nil {
			return false, err
		}
	}
	artifactsJSON, err := json.Marshal(artifacts)
	if err != nil {
		return false, fmt.Errorf("finish task %s: marshal artifacts: %w", taskID, err)
	}
	q := `UPDATE tasks SET phase = ?, finished_at = ?, summary = ?, artifacts = ?,
		        lease_until = NULL, lease_id = '', waiting_reason = '', next_attempt_at = NULL
		  WHERE id = ?`
	args := []any{phase, now, summary, string(artifactsJSON), taskID}
	if fromPhase != "" {
		q += ` AND phase = ?`
		args = append(args, fromPhase)
	}
	res, err := tx.ExecContext(ctx, q, args...)
	if err != nil {
		return false, fmt.Errorf("finish task %s: %w", taskID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("finish task %s: rows: %w", taskID, err)
	}
	if n > 0 {
		if werr := releaseQueuedSuccessorOn(ctx, txExec{tx: tx}, taskID); werr != nil {
			return false, werr
		}
	}
	// reason 的落点是 error 列（由调用方按语义写）：相位已经表达了终态类别，
	// 具体原因（script_failed / cancelled_by_user / …）必须留在 error 里才可判别。
	return n > 0, nil
}

// GetTaskByID 是不带命名空间的读（决策端点与结局执行只有 taskId）；上层的作用域读
// 必须继续走 GetTask。
func (d *DB) GetTaskByID(ctx context.Context, taskID string) (*Task, error) {
	return d.getTaskByID(ctx, taskID)
}

// getTaskByID 是不带命名空间的读（内部路径用：taskID 全局唯一）。
func (d *DB) getTaskByID(ctx context.Context, taskID string) (*Task, error) {
	return getTaskByIDOn(ctx, d, taskID)
}

// getTaskByIDOn 是同一份读的事务内版本（决策要与回收事实看同一个快照）。
func getTaskByIDOn(ctx context.Context, ex queryExec, taskID string) (*Task, error) {
	rows, err := ex.queryContext(ctx, `SELECT `+taskColumns+` FROM tasks WHERE id = ?`, taskID)
	if err != nil {
		return nil, fmt.Errorf("get task %s: %w", taskID, err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("get task %s: %w", taskID, err)
		}
		return nil, ErrNotFound
	}
	return scanTask(rows)
}

// lifecycleOn 在事务内读能力 spec 的 lifecycle（建行时钉住幂等/预算用）。
func lifecycleOn(ctx context.Context, ex queryExec, capabilityID string) (artifact.Lifecycle, error) {
	var specJSON string
	err := ex.queryRowContext(ctx, `SELECT spec FROM capability_versions WHERE id = ?`, capabilityID).Scan(&specJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return artifact.Lifecycle{}, nil
	}
	if err != nil {
		return artifact.Lifecycle{}, fmt.Errorf("read capability lifecycle: %w", err)
	}
	var spec artifact.Spec
	if trimmed := strings.TrimSpace(specJSON); trimmed != "" {
		if err := json.Unmarshal([]byte(trimmed), &spec); err != nil {
			return artifact.Lifecycle{}, fmt.Errorf("decode capability spec: %w", err)
		}
	}
	return spec.Lifecycle, nil
}

// RetryBackoff 返回第 attempt 次失败之后的退避秒数（D-I11：5s 起、×2、上限 5m）。
//
// attempt 是**已授予的**尝试次数：attempt=1 表示第一次刚失败 → 退避 5s。
func RetryBackoff(attempt int) int64 {
	return backoffSeconds(attempt, protocol.RetryBackoffBase.Seconds(),
		protocol.RetryBackoffMax.Seconds(), protocol.RetryBackoffFactor)
}

// LostLeaseRequeueBackoff 是失联重排到 pending 的退避秒数（RetryBackoff + LeaseTermGrace）：少加宽限就是「同一次副作用跑两遍」——旧进程组还在宽限期里，新 attempt 已经开跑（#661 / #966）。
func LostLeaseRequeueBackoff(attempt int) int64 {
	return RetryBackoff(attempt) + protocol.Seconds(protocol.LeaseTermGrace)
}

// StaleConfigBackoff 返回 stale_config 回 pending 的退避秒数（5s 起、上限 60s）。
func StaleConfigBackoff(attempt int) int64 {
	return backoffSeconds(attempt, protocol.StaleConfigBackoffBase.Seconds(),
		protocol.StaleConfigBackoffMax.Seconds(), protocol.RetryBackoffFactor)
}

// SlotUnavailableBackoff 返回 slot_unavailable 回 pending 的退避秒数（5s 起、上限 60s）。
//
// 容量抖动不该热循环，但也不该把任务拖到下个租约周期：与 stale_config 同一量级。
func SlotUnavailableBackoff(attempt int) int64 {
	return backoffSeconds(attempt, protocol.StaleConfigBackoffBase.Seconds(),
		protocol.StaleConfigBackoffMax.Seconds(), protocol.RetryBackoffFactor)
}

// LockUnavailableBackoffSec 是「同名资源锁被同节点在飞执行占着」回 pending 的退避**秒数**。
//
// 固定一档、不跟 attempt 涨：锁冲突不消耗 attempt（值恒为 0），而持有期由另一次执行的
// 时长决定。用 SlotUnavailableBackoff 的话永远是 5s 一档，单机单仓库上就是每 5s 一轮
// accept→grant 拒绝（#808 review r2-2）。
const LockUnavailableBackoffSec int64 = 15

// AssignmentWindowSec 是派发候选（assignment）的统一有界窗口（初值 30s）。
//
// 它同时是节点侧 pending reservation 的截止时刻（task.dispatch.assignmentExpiresAt）：
// 两侧用同一个值判「这次派发还有效吗」，不各自猜起点。T3 冻结共享常量后以它为唯一源。
const AssignmentWindowSec int64 = 30

// backoffSeconds 是两档退避的共用形状：base × factor^(n-1)，封顶 max。
func backoffSeconds(n int, base, max float64, factor int) int64 {
	if n < 1 {
		n = 1
	}
	sec := base
	for i := 1; i < n; i++ {
		sec *= float64(factor)
		if sec >= max {
			return int64(max)
		}
	}
	if sec > max {
		return int64(max)
	}
	return int64(sec)
}

// ---------- 聚合读（背压 / 统计用） ----------

// CountTasksByPhase 返回命名空间内各相位的任务数（缺失的相位不出现在结果里）。
func (d *DB) CountTasksByPhase(ctx context.Context, namespaceID, traceID string) (map[string]int, error) {
	if err := requireNamespace(namespaceID); err != nil {
		return nil, err
	}
	q := `SELECT phase, COUNT(*) FROM tasks WHERE namespace_id = ?`
	args := []any{namespaceID}
	if traceID != "" {
		q += ` AND trace_id = ?`
		args = append(args, traceID)
	}
	q += ` GROUP BY phase`
	rows, err := d.cachedQueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("count tasks by phase: %w", err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var phase string
		var n int
		if err := rows.Scan(&phase, &n); err != nil {
			return nil, fmt.Errorf("scan phase count: %w", err)
		}
		out[phase] = n
	}
	return out, rows.Err()
}

func (d *DB) CountTasksByPhaseByNamespace(ctx context.Context, namespaceIDs []string) (map[string]map[string]int, error) {
	if err := requireNamespaces(namespaceIDs); err != nil {
		return nil, err
	}
	out := make(map[string]map[string]int, len(namespaceIDs))
	if len(namespaceIDs) == 0 {
		return out, nil
	}
	rows, err := d.cachedQueryContext(ctx,
		`SELECT namespace_id, phase, COUNT(*) FROM tasks
		  WHERE namespace_id IN (`+placeholdersFor(len(namespaceIDs))+`)
		  GROUP BY namespace_id, phase`, anyArgs(namespaceIDs)...)
	if err != nil {
		return nil, fmt.Errorf("count tasks by phase by namespace: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var nsID, phase string
		var n int
		if err := rows.Scan(&nsID, &phase, &n); err != nil {
			return nil, fmt.Errorf("count tasks by phase by namespace: %w", err)
		}
		perNS := out[nsID]
		if perNS == nil {
			perNS = map[string]int{}
			out[nsID] = perNS
		}
		perNS[phase] = n
	}
	return out, rows.Err()
}

// CountOpenTasks 数「还没结束」的任务（pending + running），按命名空间。
func (d *DB) CountOpenTasks(ctx context.Context, namespaceID string) (int, error) {
	return d.CountOpenTasksSince(ctx, namespaceID, 0)
}

// CountOpenTasksSince 数 since 之后创建的未结束任务（背压判定）。
func (d *DB) CountOpenTasksSince(ctx context.Context, namespaceID string, since int64) (int, error) {
	if err := requireNamespace(namespaceID); err != nil {
		return 0, err
	}
	var n int
	if err := d.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM tasks
		  WHERE namespace_id = ? AND phase IN (?,?) AND created_at >= ?`,
		namespaceID, TaskPending, TaskRunning, since).Scan(&n); err != nil {
		return 0, fmt.Errorf("count open tasks: %w", err)
	}
	return n, nil
}

// OldestPendingCreatedAt 返回最早一条 pending 的创建时刻（0 = 没有 pending）。
func (d *DB) OldestPendingCreatedAt(ctx context.Context) (int64, error) {
	var oldest sql.NullInt64
	if err := d.QueryRowContext(ctx,
		`SELECT MIN(created_at) FROM tasks WHERE phase = ?`, TaskPending).Scan(&oldest); err != nil {
		return 0, fmt.Errorf("oldest pending: %w", err)
	}
	if !oldest.Valid {
		return 0, nil
	}
	return oldest.Int64, nil
}
