package route

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/store"
)

// 能力 emit（capability.md §4.1 / §8.5、V4-D4）。
// 授权/幂等的顺序与理由只有一份（store.EmitAuthorized 的事务步骤），这里不复述；
// requestId 只属于 RPC 关联，业务幂等域是 (逻辑 task, 显式 id)。本文件不发明第二份
// wire DTO：回执/错误直接复用 protocol.EmitResponse / EmitError。

// EmitError 是 emit 通道的可判别拒绝（reason 取 capability.md §6.2 封闭词表）。
// 它同时带 HTTP 状态与 CLI 退出码（protocol 的同一份映射），让 WS 回包与 G3 的
// HTTP 网关不可能各算一套。
type EmitError struct {
	Reason string
	Err    error
}

func (e *EmitError) Error() string {
	if e == nil {
		return "emit error"
	}
	if e.Err != nil {
		return fmt.Sprintf("emit: %s: %v", e.Reason, e.Err)
	}
	return "emit: " + e.Reason
}

// Unwrap 让 errors.Is/As 能穿透到 store 哨兵。
func (e *EmitError) Unwrap() error { return e.Err }

// HTTPStatus 是本地 emit 网关应回的状态码（200/400/401/409/500）。
func (e *EmitError) HTTPStatus() int { return protocol.EmitHTTPStatus(e.Reason) }

// ExitCode 是 CLI 退出码（0/2/3/4/5/6）。
func (e *EmitError) ExitCode() int { return protocol.EmitExitCode(e.Reason) }

// Body 是本地 emit 网关的错误体（{error,message}，不是公共 API 的 Status）。
func (e *EmitError) Body() protocol.EmitError {
	msg := ""
	if e.Err != nil {
		msg = e.Err.Error()
	}
	return protocol.EmitError{Error: e.Reason, Message: msg}
}

// EmitInput 是一次 emit 的调用事实。
type EmitInput struct {
	// Auth 是认证身份 + 当前执行三件套（由 WS 会话从连接凭证构造，绝不来自请求体）。
	Auth store.EmitAuth
	// To 是目标引用（必须在父任务钉住版本的 next 里）。
	To string
	// EmitID 是可选显式幂等键（业务域：同一逻辑 task 内）。
	EmitID string
	// Data 是请求体（下游 params 的同名直取来源）。
	Data json.RawMessage
}

// EmitResult 是一次 emit 的结论。
type EmitResult struct {
	// Response 是回给节点的回执（含剪枝形状 taskId:null + pruned）。
	Response protocol.EmitResponse
	// Duplicate 表示这是同 id 同请求的幂等回放（没有新建任务）。
	Duplicate bool
}

// Emit 执行一次能力 emit：入站形状校验 → 解析 next → 参数对齐 → 授权事务落库
// （emit 记录 + 子任务）；携带非法 UTF-8 的 data 按 param_type 确定性拒绝（#799）。
func (r *Router) Emit(ctx context.Context, in EmitInput) (EmitResult, error) {
	if in.Auth.TaskID == "" {
		return EmitResult{}, &EmitError{Reason: protocol.ReasonTokenInvalid}
	}
	if in.To == "" {
		return EmitResult{}, &EmitError{Reason: protocol.ReasonMissingTarget}
	}
	if err := protocol.ValidateEmitDataUTF8(in.Data); err != nil {
		return EmitResult{}, &EmitError{Reason: protocol.ReasonParamType, Err: err}
	}
	// 令牌 → 父任务（身份来自令牌，不来自通道）：只用于读出父能力版本来做 next 校验；授权判定仍在 EmitAuthorized 事务里。
	parent, err := r.db.VerifyAttemptToken(ctx, in.Auth.TaskID, in.Auth.AttemptToken)
	if err != nil {
		return EmitResult{}, mapEmitStoreError(err)
	}
	plan, err := r.PlanFromEmit(ctx, parent, in.To, in.Data)
	if err != nil {
		if errors.Is(err, ErrNotDeclared) {
			return EmitResult{}, r.rejectEmit(ctx, in, parent, err)
		}
		return EmitResult{}, err
	}
	tasks := plan.Tasks(parent.ID)
	failures := plan.FailureInputs()
	if len(failures) > 1 {
		// 单目标 emit 计划只可能有一条失败事实。真出现多条时不能挑第一条伪造完整
		// 回执（那会给出一个与其余失败事实不对应的 taskId）：交给父裁决，不扩数组协议。
		return EmitResult{}, fmt.Errorf("emit: 计划有 %d 条未解析失败目标，E1 只支持单目标回执（不挑第一条）", len(failures))
	}
	// 回执的 eventId 是本次 emit 接受事实（emits 行）的稳定 id：rec.ID 是写入的权威 id，
	// 预生成它并同时用于回执与落库，同 id 回放返回的也是同一份 body（不会重算）。
	record := &store.EmitRecord{
		ID:        store.NewEventID(),
		TaskID:    parent.ID,
		ToRef:     in.To,
		Data:      emitData(in.Data),
		CreatedAt: r.Now(),
	}
	if in.EmitID != "" {
		emitID := in.EmitID
		record.EmitID = &emitID
	}
	if plan.Join != nil {
		record.PlannedJoin = &store.EmitJoinFact{Policy: plan.Join.Policy, ToRef: plan.Join.ToRef, Scope: plan.Join.Scope}
	}
	response := protocol.EmitResponse{To: in.To}
	switch {
	case len(tasks) > 0:
		taskID := tasks[0].ID
		response.TaskID = &taskID
		response.To = tasks[0].Capability
		response.Version = tasks[0].Version
	case len(plan.Pruned) > 0:
		// 剪枝回执：eventId 是真实持久事实的 id，不是编造的。
		prune := plan.Pruned[0]
		response.Pruned = &protocol.EmitPruned{Reason: prune.Reason, Detail: prune.Detail}
		response.EventID = record.ID
		if len(plan.Targets) > 0 {
			response.Version = plan.Targets[0].Version
			if plan.Targets[0].Capability != "" {
				response.To = plan.Targets[0].Capability
			}
		}
	case len(failures) > 0:
		// StateMissing：真实事实是 failed Task + 错误事件（与 emit 行同事务写入），不是
		// 剪枝回执。回执里的 taskId 就是本次事务马上要建的失败 Task（同一 ID 先给回执、
		// 再由 store 落库），所以 anode CLI 不会把这条真失败当成 result unknown。
		failureTaskID := store.NewTaskID()
		failures[0].TaskID = failureTaskID
		response.TaskID = &failureTaskID
		response.EventID = record.ID
		response.To = plan.Targets[0].Ref
		response.Version = plan.Targets[0].Version
	}
	// 计划事实只进 store 的同事务参数（非 wire）：不提前 recordPrune、不吞错误。
	for _, prune := range plan.Pruned {
		record.PlannedPrunes = append(record.PlannedPrunes, store.EmitPruneFact{
			Capability: prune.Capability, Reason: prune.Reason, Detail: prune.Detail,
		})
	}
	for _, failure := range failures {
		record.PlannedFailures = append(record.PlannedFailures, store.EmitFailureFact{
			Capability: failure.Capability, Version: failure.Version,
			Reason: failure.Reason, Detail: failure.Detail, TaskID: failure.TaskID,
		})
	}
	body, err := json.Marshal(response)
	if err != nil {
		return EmitResult{}, fmt.Errorf("emit: 编码回执: %w", err)
	}
	record.Result = body
	stored, first, err := r.db.EmitAuthorized(ctx, in.Auth, record, tasks)
	if err != nil {
		return EmitResult{}, mapEmitStoreError(err)
	}
	var out protocol.EmitResponse
	if err := json.Unmarshal(stored, &out); err != nil {
		return EmitResult{}, fmt.Errorf("emit: 解码已存回执: %w", err)
	}
	return EmitResult{Response: out, Duplicate: !first}, nil
}

// rejectEmit 把「目标不在 next 里」的拒绝写成授权事务内的事实（#636）：emits 一行（emit_id 恒空，
// 不进幂等域）+ source='route' 观察事件一行；result 与接受路径同形（taskId:null + pruned），任务详情的
// emissions 卡片因此无需新字段就能显示「B 不在 next」；走 EmitAuthorized：事实只能由有执行权的调用方留下。
func (r *Router) rejectEmit(ctx context.Context, in EmitInput, parent *store.Task, cause error) error {
	rejection := &EmitError{Reason: protocol.ReasonTargetNotDeclared, Err: cause}
	detail := cause.Error()
	record := &store.EmitRecord{
		ID:        store.NewEventID(),
		TaskID:    parent.ID,
		ToRef:     in.To,
		Data:      emitData(in.Data),
		CreatedAt: r.Now(),
		PlannedRejection: &store.EmitRejectionFact{
			To: in.To, Capability: refName(in.To),
			Reason: protocol.ReasonTargetNotDeclared, Detail: detail,
		},
	}
	body, err := json.Marshal(protocol.EmitResponse{
		To: in.To, EventID: record.ID,
		Pruned: &protocol.EmitPruned{Reason: protocol.ReasonTargetNotDeclared, Detail: detail},
	})
	if err != nil {
		// 固定结构 + 字符串，编码不可能失败；真失败时宁可只回拒绝，也不编造字节。
		return rejection
	}
	record.Result = body
	if _, _, err := r.db.EmitAuthorized(ctx, in.Auth, record, nil); err != nil {
		return mapEmitStoreError(err)
	}
	return rejection
}

// emitData 归一化落库的请求体字节：空 / 坏 JSON 一律存 `{}`（UTF-8 已在 Emit 入口拒绝，#799）。
func emitData(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 || !json.Valid(raw) {
		return json.RawMessage(`{}`)
	}
	return raw
}

// mapEmitStoreError 把 store 的授权/幂等哨兵翻成 emit 的封闭原因码。身份不符与 ns
// 未授权都回 token_invalid（401）——对调用方是同一类回答，也不泄漏存在性；未识别的
// 错误保持 generic（500），绝不静默当成成功。
func mapEmitStoreError(err error) error {
	if err == nil {
		return nil
	}
	var emitErr *EmitError
	if errors.As(err, &emitErr) {
		return emitErr
	}
	switch {
	case errors.Is(err, store.ErrEmitIDConflict):
		return &EmitError{Reason: protocol.ReasonEmitIDConflict, Err: err}
	case errors.Is(err, store.ErrTaskNotRunning):
		return &EmitError{Reason: protocol.ReasonTaskNotRunning, Err: err}
	case errors.Is(err, store.ErrAttemptTokenInvalid):
		return &EmitError{Reason: protocol.ReasonTokenInvalid, Err: err}
	case errors.Is(err, store.ErrLeaseMismatch):
		return &EmitError{Reason: protocol.ReasonTaskNotRunning, Err: err}
	case errors.Is(err, store.ErrNodeIdentityMismatch), errors.Is(err, store.ErrEmitNamespaceDenied):
		return &EmitError{Reason: protocol.ReasonTokenInvalid, Err: err}
	case errors.Is(err, store.ErrNotFound):
		return &EmitError{Reason: protocol.ReasonTokenInvalid, Err: err}
	case errors.Is(err, store.ErrInvalidTransition):
		return &EmitError{Reason: protocol.ReasonTaskNotRunning, Err: err}
	case errors.Is(err, store.ErrParamsTooLarge): // 确定性拒绝：漏在表外只能不回 ack 等超时（#571）
		return &EmitError{Reason: protocol.ReasonParamsTooLarge, Err: err}
	}
	return err
}
