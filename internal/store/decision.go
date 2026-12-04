package store

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/sourcespec"
)

// router 的判决与结局派发（#522）。

// ErrResumeRoundsExhausted 表示事务内发现自动续跑轮数已用尽（#862）：调用方改按 onFailure 重规划。
// 规划期预读在事务外，轮数又是硬上限，所以真正的判定必须在写事务里（`_txlock=immediate`）。
var ErrResumeRoundsExhausted = errors.New("resume_rounds_exhausted")

var (
	ErrDecisionInvalid          = errors.New("invalid_decision")
	ErrDecisionNotRouter        = errors.New("not_a_router_task")
	ErrOutcomeNotDeclared       = errors.New(protocol.ReasonOutcomeNotDeclared)
	ErrDecisionAlreadyTaken     = errors.New(protocol.ReasonDecisionAlreadyTaken)
	ErrOutcomeAlreadyDispatched = errors.New("outcome_already_dispatched") // 终态后置动作已落过账（#802）：重放/补偿的第二跳是 no-op，不是错误
)

type Decision struct {
	Outcome string         `json:"outcome"`
	Params  map[string]any `json:"params,omitempty"`
	At      int64          `json:"at"`
}

func ParseDecision(raw json.RawMessage) *Decision {
	if len(raw) == 0 {
		return nil
	}
	var decision Decision
	if err := json.Unmarshal(raw, &decision); err != nil || decision.Outcome == "" {
		return nil
	}
	return &decision
}

func ParseOutcomes(raw json.RawMessage) map[string][]sourcespec.OutcomeAction {
	if len(raw) == 0 {
		return nil
	}
	var outcomes map[string][]sourcespec.OutcomeAction
	if err := json.Unmarshal(raw, &outcomes); err != nil {
		return nil
	}
	return outcomes
}

type DecisionInput struct {
	TaskID  string
	Token   string
	Outcome string
	Params  map[string]any
	Now     int64
}

type DecisionRecord struct {
	TaskID  string
	Outcome string
	Params  map[string]any
	Actions int
	At      int64
}

// RecordDecision 校验「凭据 ↔ 任务」、结局归属与幂等，然后落一次判决。
func (d *DB) RecordDecision(ctx context.Context, in DecisionInput) (*DecisionRecord, error) {
	if strings.TrimSpace(in.TaskID) == "" || strings.TrimSpace(in.Token) == "" ||
		strings.TrimSpace(in.Outcome) == "" {
		return nil, fmt.Errorf("%w: taskId / 凭据 / outcome 都不能为空", ErrDecisionInvalid)
	}
	if in.Now == 0 {
		in.Now = Now()
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("record decision %s: begin: %w", in.TaskID, err)
	}
	defer func() { _ = tx.Rollback() }()
	ex := txExec{tx: tx}

	var (
		namespaceID string
		traceID     string
		capability  string
		phase       string
		rawOutcomes string
		rawDecision string
		tokenHash   string
		expiresAt   sql.NullInt64
	)
	err = ex.queryRowContext(ctx,
		`SELECT namespace_id, trace_id, capability, phase, outcomes, decision,
		        decision_token_hash, decision_expires_at
		   FROM tasks WHERE id = ?`, in.TaskID).
		Scan(&namespaceID, &traceID, &capability, &phase, &rawOutcomes, &rawDecision, &tokenHash, &expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: task %s 不存在", ErrAttemptTokenInvalid, in.TaskID)
	}
	if err != nil {
		return nil, fmt.Errorf("record decision %s: read: %w", in.TaskID, err)
	}
	if tokenHash == "" || !constantTimeHexEqual(hashAttemptToken(in.Token), tokenHash) {
		return nil, fmt.Errorf("%w: task %s 的决策凭据不匹配", ErrAttemptTokenInvalid, in.TaskID)
	}
	if expiresAt.Valid && expiresAt.Int64 < in.Now {
		return nil, fmt.Errorf("%w: task %s 的决策凭据已过期", ErrAttemptTokenInvalid, in.TaskID)
	}
	outcomes := ParseOutcomes(json.RawMessage(rawOutcomes))
	if len(outcomes) == 0 {
		return nil, fmt.Errorf("%w: task %s 没有 outcomes 表", ErrDecisionNotRouter, in.TaskID)
	}
	if strings.TrimSpace(rawDecision) != "" {
		return nil, fmt.Errorf("%w: task %s 已经判决过", ErrDecisionAlreadyTaken, in.TaskID)
	}
	if IsTerminalPhase(phase) {
		return nil, fmt.Errorf("%w: task %s 已结束（%s）", ErrTaskNotRunning, in.TaskID, phase)
	}
	actions, declared := outcomes[in.Outcome]
	if !declared {
		payload, _ := json.Marshal(map[string]any{
			"taskId":     in.TaskID,
			"capability": capability,
			"outcome":    in.Outcome,
			"declared":   sortedOutcomeNames(outcomes),
		})
		if eerr := insertPruneFactEventOn(ctx, ex, &Event{
			NamespaceID: namespaceID,
			TraceID:     traceID,
			Type:        protocol.ReasonOutcomeNotDeclared,
			Payload:     payload,
			CreatedAt:   in.Now,
		}); eerr != nil {
			return nil, fmt.Errorf("record decision %s: audit: %w", in.TaskID, eerr)
		}
		if cerr := tx.Commit(); cerr != nil {
			return nil, fmt.Errorf("record decision %s: commit audit: %w", in.TaskID, cerr)
		}
		return nil, fmt.Errorf("%w: 结局 %q 不在 task %s 的声明表里（已声明：%v）",
			ErrOutcomeNotDeclared, in.Outcome, in.TaskID, sortedOutcomeNames(outcomes))
	}
	decision := Decision{Outcome: in.Outcome, Params: in.Params, At: in.Now}
	raw, err := json.Marshal(decision)
	if err != nil {
		return nil, fmt.Errorf("record decision %s: marshal: %w", in.TaskID, err)
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE tasks SET decision = ?, decision_at = ?
		  WHERE id = ? AND decision = ''`,
		string(raw), in.Now, in.TaskID)
	if err != nil {
		return nil, fmt.Errorf("record decision %s: write: %w", in.TaskID, err)
	}
	if n, aerr := res.RowsAffected(); aerr != nil {
		return nil, fmt.Errorf("record decision %s: rows: %w", in.TaskID, aerr)
	} else if n != 1 {
		return nil, fmt.Errorf("%w: task %s 已经判决过", ErrDecisionAlreadyTaken, in.TaskID)
	}
	if cerr := tx.Commit(); cerr != nil {
		return nil, fmt.Errorf("record decision %s: commit: %w", in.TaskID, cerr)
	}
	return &DecisionRecord{
		TaskID: in.TaskID, Outcome: in.Outcome, Params: in.Params,
		Actions: len(actions), At: in.Now,
	}, nil
}

// OutcomeDispatchInputs 是一次结局派发的全部动作：任务 / 未解析失败事实 / 剪枝观察 / 额外观察事件。
//
// Observations 与同一事务落库（只接剪枝/观察码）：扇入载荷装不下时用它落终态事实。
type OutcomeDispatchInputs struct {
	NamespaceID  string
	TraceID      string
	ParentTaskID string
	Now          int64
	Tasks        []*Task
	Failures     []DispatchFailureInputs
	Prunes       []PruneInputs
	Observations []Event
}

// CreateOutcomeDispatch 一次落账结局派发的全部行（子任务 / 失败任务 / 剪枝观察）。
//
// 同一父任务最多落一次（#802）：先在同一事务里抢占 tasks.outcome_dispatched_at，抢不到就回
// ErrOutcomeAlreadyDispatched，且一行不建 —— 重放与补偿巡检因此不会多出第二组子任务。
func (d *DB) CreateOutcomeDispatch(ctx context.Context, in OutcomeDispatchInputs) error {
	if err := prepareOutcomeDispatch(&in); err != nil {
		return err
	}
	if !in.hasActions() && in.ParentTaskID == "" { // 空动作结局（drop）不建行：留痕由调用方单独写
		return nil
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("outcome dispatch: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if in.ParentTaskID != "" {
		claimed, cerr := claimOutcomeDispatch(ctx, tx, in.ParentTaskID, in.Now)
		if cerr != nil {
			return cerr
		}
		if !claimed {
			return fmt.Errorf("%w: task %s", ErrOutcomeAlreadyDispatched, in.ParentTaskID)
		}
	}
	if err := d.createOutcomeDispatchTx(ctx, tx, in); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("outcome dispatch: commit: %w", err)
	}
	return nil
}

func claimOutcomeDispatch(ctx context.Context, tx *sql.Tx, taskID string, now int64) (bool, error) {
	res, err := tx.ExecContext(ctx,
		`UPDATE tasks SET outcome_dispatched_at = ?
		  WHERE id = ? AND outcome_dispatched_at IS NULL`, now, taskID)
	if err != nil {
		return false, fmt.Errorf("outcome dispatch: claim %s: %w", taskID, err)
	}
	n, aerr := res.RowsAffected()
	if aerr != nil {
		return false, fmt.Errorf("outcome dispatch: claim rows %s: %w", taskID, aerr)
	}
	return n == 1, nil
}

func (in OutcomeDispatchInputs) hasActions() bool {
	return len(in.Tasks) > 0 || len(in.Failures) > 0 || len(in.Prunes) > 0 || len(in.Observations) > 0
}

func prepareOutcomeDispatch(in *OutcomeDispatchInputs) error {
	if in.NamespaceID == "" || in.NamespaceID == AllNamespaces {
		return ErrNamespaceRequired
	}
	if in.Now == 0 {
		in.Now = Now()
	}
	for i, t := range in.Tasks {
		if t == nil {
			return fmt.Errorf("outcome dispatch: nil task at index %d", i)
		}
		if in.ParentTaskID != "" {
			if t.ParentTaskID == nil || *t.ParentTaskID == "" {
				parent := in.ParentTaskID
				t.ParentTaskID = &parent
			} else if *t.ParentTaskID != in.ParentTaskID {
				return fmt.Errorf("outcome dispatch: task %d parent %q != %q", i, *t.ParentTaskID, in.ParentTaskID)
			}
		}
		if t.NamespaceID != "" && t.NamespaceID != in.NamespaceID {
			return fmt.Errorf("outcome dispatch: task %d namespace %q != %q", i, t.NamespaceID, in.NamespaceID)
		}
		if t.TraceID != "" && t.TraceID != in.TraceID {
			return fmt.Errorf("outcome dispatch: task %d trace %q != %q", i, t.TraceID, in.TraceID)
		}
	}
	for i, p := range in.Prunes {
		if !protocol.IsPruneReason(p.Reason) {
			return fmt.Errorf("outcome dispatch: prune %d reason %q 不是剪枝码（downstream_missing 走失败 Task）", i, p.Reason)
		}
	}
	for i := range in.Observations {
		e := &in.Observations[i]
		if e.NamespaceID == "" {
			e.NamespaceID = in.NamespaceID
		}
		if e.TraceID == "" {
			e.TraceID = in.TraceID
		}
		if e.CreatedAt == 0 {
			e.CreatedAt = in.Now
		}
		if !protocol.IsPruneReason(e.Type) && e.Type != protocol.ReasonDownstreamMissing &&
			!protocol.IsRouteObservationReason(e.Type) {
			return fmt.Errorf("outcome dispatch: observation %d type %q 不是剪枝/观察码", i, e.Type)
		}
	}
	return nil
}

func (d *DB) createOutcomeDispatchTx(ctx context.Context, tx *sql.Tx, in OutcomeDispatchInputs) error {
	ex := txExec{tx: tx}
	if err := d.createTasksTx(ctx, tx, in.Tasks); err != nil {
		return err
	}
	for _, failure := range in.Failures {
		row, ferr := newDispatchFailureTask(in.NamespaceID, in.TraceID, nil, failure, in.Now)
		if ferr != nil {
			return ferr
		}
		if err := insertDispatchFailureTaskOn(ctx, ex, row, failure, in.Now); err != nil {
			return err
		}
	}
	for _, prune := range in.Prunes {
		payload, _ := json.Marshal(map[string]any{
			"capability": prune.Capability, "reason": prune.Reason, "detail": prune.Detail,
		})
		if err := insertPruneFactEventOn(ctx, ex, &Event{
			NamespaceID: in.NamespaceID, TraceID: in.TraceID,
			Type: prune.Reason, Payload: payload, CreatedAt: in.Now,
		}); err != nil {
			return err
		}
	}
	for i := range in.Observations {
		observation := in.Observations[i]
		if err := insertPruneFactEventOn(ctx, ex, &observation); err != nil {
			return err
		}
	}
	return nil
}

type FailureFact struct {
	TaskID         string
	Observation    Event
	Dispatch       OutcomeDispatchInputs
	MarkDispatched bool // 兜底计划已解析成功 = 后置动作这一次真的走完了；false 让补偿巡检重试
	Now            int64
	Resume         *ResumeLimit
}

// ResumeLimit 是一次自动续跑要占用的轮数额度（#862）。轮数按**续跑谱系**算（沿 rerun_of 只跨
// 自动续跑那几跳），不是按 trace：第二圈 review 是另一次触发，不该被第一圈吃掉预算；人工重跑
// （#880 起留在原 trace）是人发起的下一次决策，谱系在它那里断开，同样不占这份预算。非空时
// RecordFailureFact 在本事务里再数一次，用尽就整笔拒绝（调用方改按 onFailure 重规划）。
type ResumeLimit struct {
	RootTaskID string
	MaxRounds  int
}

// RecordFailureFact 在同一事务里先证「本任务还没有失败事实」：cancel.ack 无回执，重连即重放（#700）。
func (d *DB) RecordFailureFact(ctx context.Context, in FailureFact) (bool, error) {
	if in.TaskID == "" {
		return false, fmt.Errorf("failure fact: empty task id")
	}
	if in.Dispatch.hasActions() {
		if err := prepareOutcomeDispatch(&in.Dispatch); err != nil {
			return false, err
		}
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("failure fact: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	ex := txExec{tx: tx}
	done, err := outcomeDispatchDoneOn(ctx, ex, in.TaskID)
	if err != nil {
		return false, err
	}
	if done { // 事实与兜底都已落账：重放不该再写第二份，也不该再把标记盖一遍
		return false, nil
	}
	if in.Resume != nil {
		used, rerr := countResumeRoundsOn(ctx, ex, in.Observation.NamespaceID, in.Observation.TraceID, in.Resume.RootTaskID)
		if rerr != nil {
			return false, rerr
		}
		if used >= in.Resume.MaxRounds {
			return false, ErrResumeRoundsExhausted
		}
	}
	var seen int
	if err := ex.queryRowContext(ctx,
		`SELECT COUNT(*) FROM events WHERE namespace_id = ? AND trace_id = ? AND type IN (?, ?)
		   AND CASE WHEN json_valid(payload) THEN json_extract(payload, '$.taskId') END = ?`,
		in.Observation.NamespaceID, in.Observation.TraceID, protocol.ReasonTaskFailed,
		protocol.ReasonRouterFailed, in.TaskID).Scan(&seen); err != nil {
		return false, fmt.Errorf("failure fact: 查重: %w", err)
	}
	wrote := seen == 0
	if wrote {
		event := in.Observation
		if err := insertPruneFactEventOn(ctx, ex, &event); err != nil {
			return false, err
		}
	}
	if in.MarkDispatched {
		claimed, cerr := claimOutcomeDispatch(ctx, tx, in.TaskID, in.markAt())
		if cerr != nil {
			return false, cerr
		}
		if claimed && in.Dispatch.hasActions() {
			if derr := d.createOutcomeDispatchTx(ctx, tx, in.Dispatch); derr != nil {
				return false, derr
			}
		}
	}
	return wrote, commitFailureFact(tx)
}

// FallbackDispatched 报告任务是否由一次 onFailure 兜底派发创建（#801 收尾配额判据）。
func (d *DB) FallbackDispatched(ctx context.Context, namespaceID, traceID, taskID string) (bool, error) {
	if namespaceID == "" || traceID == "" || taskID == "" {
		return false, nil
	}
	var found int
	if err := d.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM events e,
		        json_each(CASE WHEN json_valid(e.payload) THEN e.payload ELSE '{}' END, '$.fallbackTasks') f
		  WHERE e.namespace_id = ? AND e.trace_id = ? AND e.type IN (?, ?) AND f.value = ?)`,
		namespaceID, traceID, protocol.ReasonTaskFailed, protocol.ReasonRouterFailed, taskID).Scan(&found); err != nil {
		return false, fmt.Errorf("failure fact: 兜底派发判据 %s: %w", taskID, err)
	}
	return found == 1, nil
}

// ResumeChainRoot 返回任务在**续跑谱系**上的根任务（#862 轮数口径）。
//
// 只跨「平台自动续跑建出来的那几跳」，判据是 `auto_resumed` 观察行的 payload.rerunTaskId——与
// CountResumeRounds 数的是同一批事实。人工重跑也是 rerun_of，但它是人发起的下一次决策，该从头
// 领一份额度（#880 起它留在原 trace 上，单看 trace 分不开这两类跳）。断链按「自己就是根」处理
// ——宁可少续，也不无限续。
func (d *DB) ResumeChainRoot(ctx context.Context, namespaceID, traceID, taskID string) (string, error) {
	if namespaceID == "" || namespaceID == AllNamespaces {
		return "", ErrNamespaceRequired
	}
	if traceID == "" || taskID == "" {
		return taskID, nil
	}
	var root string
	err := d.QueryRowContext(ctx,
		`WITH RECURSIVE chain(id, rerun_of, depth) AS (
		     SELECT id, COALESCE(rerun_of, ''), 0 FROM tasks
		      WHERE namespace_id = ? AND trace_id = ? AND id = ?
		     UNION ALL
		     SELECT t.id, COALESCE(t.rerun_of, ''), c.depth + 1 FROM tasks t
		       JOIN chain c ON t.id = c.rerun_of
		      WHERE t.namespace_id = ? AND t.trace_id = ?
		        AND EXISTS (SELECT 1 FROM events e
		                     WHERE e.namespace_id = ? AND e.trace_id = ? AND e.type = ? AND e.source = ?
		                       AND CASE WHEN json_valid(e.payload)
		                                THEN json_extract(e.payload, '$.rerunTaskId') END = c.id))
		 SELECT id FROM chain WHERE depth = (SELECT MAX(depth) FROM chain)`,
		namespaceID, traceID, taskID, namespaceID, traceID,
		namespaceID, traceID, protocol.ReasonAutoResumed, EventPruneSource).Scan(&root)
	if errors.Is(err, sql.ErrNoRows) {
		return taskID, nil
	}
	if err != nil {
		return "", fmt.Errorf("resume chain root %s: %w", taskID, err)
	}
	return root, nil
}

// CountResumeRounds 数一条续跑谱系上已经续过的轮数（#862）。
//
// 每续一轮落一条 `auto_resumed` 观察行（与新建任务同一事务），payload.resumeRoot 指向
// 谱系根任务；数它而不是数同 trace 的全部 `auto_resumed`，才不会让第一圈吃掉第二圈的预算。
func (d *DB) CountResumeRounds(ctx context.Context, namespaceID, traceID, rootTaskID string) (int, error) {
	if namespaceID == "" || namespaceID == AllNamespaces {
		return 0, ErrNamespaceRequired
	}
	if traceID == "" || rootTaskID == "" {
		return 0, nil
	}
	return countResumeRoundsOn(ctx, d, namespaceID, traceID, rootTaskID)
}

func countResumeRoundsOn(ctx context.Context, ex queryExec, namespaceID, traceID, rootTaskID string) (int, error) {
	var n int
	if err := ex.queryRowContext(ctx,
		`SELECT COUNT(*) FROM events
		  WHERE namespace_id = ? AND trace_id = ? AND type = ? AND source = ?
		    AND CASE WHEN json_valid(payload) THEN json_extract(payload, '$.resumeRoot') END = ?`,
		namespaceID, traceID, protocol.ReasonAutoResumed, EventPruneSource, rootTaskID).Scan(&n); err != nil {
		return 0, fmt.Errorf("resume rounds: 数 %s: %w", rootTaskID, err)
	}
	return n, nil
}

func outcomeDispatchDoneOn(ctx context.Context, ex queryExec, taskID string) (bool, error) {
	var at sql.NullInt64
	if err := ex.queryRowContext(ctx,
		`SELECT outcome_dispatched_at FROM tasks WHERE id = ?`, taskID).Scan(&at); err != nil {
		return false, fmt.Errorf("outcome dispatch: 读标记 %s: %w", taskID, err)
	}
	return at.Valid, nil
}

func (in FailureFact) markAt() int64 {
	if in.Now != 0 {
		return in.Now
	}
	return Now()
}

func commitFailureFact(tx *sql.Tx) error {
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failure fact: commit: %w", err)
	}
	return nil
}

// InsertRouteObservation 写一条 source=route 的决策通道观察行。
//
// 同一 (trace, 码, payload) 只留一行（#802）：补偿巡检会重跑同一条任务的留痕，重放不该把
// trace 刷成一片重复行；已经存在就是成功。
func (d *DB) InsertRouteObservation(ctx context.Context, namespaceID, traceID, reason string, payload map[string]any) error {
	if !protocol.IsRouteObservationReason(reason) {
		return fmt.Errorf("route observation: %q 不是决策通道观察码（允许：%v）",
			reason, protocol.RouteObservationReasons())
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("route observation: marshal: %w", err)
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("route observation: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	ex := txExec{tx: tx}
	var seen int
	if err := ex.queryRowContext(ctx,
		`SELECT COUNT(*) FROM events
		  WHERE namespace_id = ? AND trace_id = ? AND type = ? AND payload = ?`,
		namespaceID, traceID, reason, string(raw)).Scan(&seen); err != nil {
		return fmt.Errorf("route observation: 查重: %w", err)
	}
	if seen > 0 {
		return nil
	}
	if err := insertPruneFactEventOn(ctx, ex, &Event{
		NamespaceID: namespaceID, TraceID: traceID, Type: reason, Payload: raw, CreatedAt: Now(),
	}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("route observation: commit: %w", err)
	}
	return nil
}

// OutcomeDispatchMaxAttempts 是补偿巡检对单条任务的尝试上限（#802）。
const OutcomeDispatchMaxAttempts = 5

// OutcomeCompensation 是一次补偿尝试的落账结果。
type OutcomeCompensation struct {
	Dispatched bool // 标记已置：后置动作真的落账了（回调返回 nil 不算判据）
	GivenUp    bool // 次数到上限：已留 outcome_error 并置位，巡检不再重试
	Attempts   int  // 累计尝试次数
}

// RecordOutcomeCompensation 记一次补偿尝试的结果（#802）。
//
// 没补成就累计次数，到 maxAttempts 写一条 outcome_error 并置位：永不放弃的话，一条
// 永久失败的行会每轮占住批大小里的一个位置，新漏账排不进来（head-of-line）。
func (d *DB) RecordOutcomeCompensation(ctx context.Context, taskID, cause string, maxAttempts int) (OutcomeCompensation, error) {
	if taskID == "" {
		return OutcomeCompensation{}, fmt.Errorf("outcome compensation: empty task id")
	}
	if maxAttempts <= 0 {
		maxAttempts = OutcomeDispatchMaxAttempts
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return OutcomeCompensation{}, fmt.Errorf("outcome compensation: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	ex := txExec{tx: tx}
	done, err := outcomeDispatchDoneOn(ctx, ex, taskID)
	if err != nil {
		return OutcomeCompensation{}, err
	}
	if done {
		return OutcomeCompensation{Dispatched: true}, nil
	}
	if _, err := ex.execContext(ctx,
		`UPDATE tasks SET outcome_dispatch_attempts = outcome_dispatch_attempts + 1
		  WHERE id = ? AND outcome_dispatched_at IS NULL`, taskID); err != nil {
		return OutcomeCompensation{}, fmt.Errorf("outcome compensation: 计数 %s: %w", taskID, err)
	}
	var attempts int
	var namespaceID, traceID string
	if err := ex.queryRowContext(ctx,
		`SELECT outcome_dispatch_attempts, namespace_id, trace_id FROM tasks WHERE id = ?`,
		taskID).Scan(&attempts, &namespaceID, &traceID); err != nil {
		return OutcomeCompensation{}, fmt.Errorf("outcome compensation: 读计数 %s: %w", taskID, err)
	}
	rev := OutcomeCompensation{Attempts: attempts}
	if attempts >= maxAttempts {
		payload, _ := json.Marshal(map[string]any{
			"taskId": taskID, "attempts": attempts, "gaveUp": true, "error": cause,
		})
		now := Now()
		if err := insertPruneFactEventOn(ctx, ex, &Event{
			NamespaceID: namespaceID, TraceID: traceID, Type: protocol.ReasonOutcomeError,
			Payload: payload, CreatedAt: now,
		}); err != nil {
			return OutcomeCompensation{}, err
		}
		if err := markOutcomeDispatchedOn(ctx, ex, taskID, now, true); err != nil {
			return OutcomeCompensation{}, err
		}
		rev.GivenUp = true
	}
	if err := tx.Commit(); err != nil {
		return OutcomeCompensation{}, fmt.Errorf("outcome compensation: commit: %w", err)
	}
	return rev, nil
}

// MarkOutcomeDispatched 把任务标成「终态后置动作已落账」：已标过是 no-op，所以补偿重跑安全。
func (d *DB) MarkOutcomeDispatched(ctx context.Context, taskID string, now int64) error {
	return markOutcomeDispatchedOn(ctx, d, taskID, now, true)
}

func markOutcomeDispatchedOn(ctx context.Context, ex queryExec, taskID string, now int64, mark bool) error {
	if !mark || taskID == "" {
		return nil
	}
	if now == 0 {
		now = Now()
	}
	if _, err := ex.execContext(ctx,
		`UPDATE tasks SET outcome_dispatched_at = ?
		  WHERE id = ? AND outcome_dispatched_at IS NULL`, now, taskID); err != nil {
		return fmt.Errorf("outcome dispatch: mark %s: %w", taskID, err)
	}
	return nil
}

// PendingTerminalDispatches 是补偿巡检的工作集（#802）：已终态、后置动作还没落账的任务。
//
// 锚的是**服务端**终态时刻 COALESCE(result_accepted_at, finished_at)，不是 finished_at 本身：
// result 路径会把 finished_at 覆盖成节点时钟（还可能是零值 → NULL），拿它当锚点或判据，
// 崩溃恢复在节点时钟偏移下照样丢账。历史行由 migration 19 回填成已派发，所以工作集按
// 构造只有「真的漏了」的那几条，不需要再加时间窗。
func (d *DB) PendingTerminalDispatches(ctx context.Context, limit int) ([]*Task, error) {
	if limit <= 0 {
		return nil, nil
	}
	rows, err := d.queryContext(ctx, `SELECT `+taskColumns+` FROM tasks
		 WHERE outcome_dispatched_at IS NULL
		   AND COALESCE(result_accepted_at, finished_at) IS NOT NULL
		   AND ((phase = ? AND outcomes <> '') OR phase IN (?, ?, ?))
		 ORDER BY COALESCE(result_accepted_at, finished_at), id LIMIT ?`,
		TaskSucceeded, TaskFailed, TaskAbandoned, TaskCancelled, limit)
	if err != nil {
		return nil, fmt.Errorf("pending terminal dispatch: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]*Task, 0, limit)
	for rows.Next() {
		task, serr := scanTask(rows)
		if serr != nil {
			return nil, serr
		}
		out = append(out, task)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("pending terminal dispatch: rows: %w", err)
	}
	return out, nil
}

func sortedOutcomeNames(outcomes map[string][]sourcespec.OutcomeAction) []string {
	names := make([]string, 0, len(outcomes))
	for name := range outcomes {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func constantTimeHexEqual(got, want string) bool {
	if len(got) != len(want) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}
