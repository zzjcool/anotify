package ws

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/coder/websocket"

	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/route"
	"github.com/zzjcool/anotify/internal/store"
)

// 本文件是上行帧的业务处理：形状/方向/身份校验后交给 store 的 *Authorized 事务层。

func (h *Hub) handleConfigApplied(ctx context.Context, sess *Session, f *protocol.ConfigAppliedFrame) error {
	if strings.TrimSpace(f.Revision) == "" {
		return fmt.Errorf("%w: config.applied 缺 revision", errProtocolViolation)
	}
	revision, err := strconv.ParseInt(strings.TrimSpace(f.Revision), 10, 64)
	if err != nil || revision < 0 {
		return fmt.Errorf("%w: config.applied.revision 不是非负整数: %q", errProtocolViolation, f.Revision)
	}
	if err := h.db.RecordApplied(ctx, sess.nodeID, revision, f.Hash); err != nil {
		return err
	}
	return h.applyInstances(ctx, sess.nodeID, f.Instances, false)
}

// handleAccept 处理 task.accept：只有这里（节点接受 + 真实 slot）才可能授权执行。
//
// 顺序不可交换：形状（含 slot presence，0 合法）→ 会话身份（node 是登记名）→
// GrantLeaseAuthorized 事务（当前凭证/ns/assignment/proposed/slot/三层预算）。任一步失败都**不授执行权**：不发 grant；store 已把 stale_config/slot_unavailable
// 放回 pending + 有界退避，其它错误保持原状（assignment 窗口自然过期）。
func (h *Hub) handleAccept(ctx context.Context, sess *Session, f *protocol.TaskAcceptFrame) error {
	if err := protocol.ValidateAccept(f); err != nil {
		return fmt.Errorf("%w: %v", errProtocolViolation, err)
	}
	if f.Node != sess.nodeName {
		return fmt.Errorf("%w: accept.node %q 不是本会话节点 %q", errProtocolViolation, f.Node, sess.nodeName)
	}
	slot := *f.Slot
	leaseID, attemptToken, decisionToken, attempt, expiresAt, err := h.db.GrantLeaseAuthorized(
		ctx, sess.auth, f.TaskID, f.AssignmentID, f.ProposedAttempt, slot, h.Now())
	if err != nil {
		if errors.Is(err, store.ErrNodeIdentityMismatch) {
			h.log.Warn("grant rejected: node identity changed", "node_id", sess.nodeID, "task_id", f.TaskID)
			sess.close(websocket.StatusPolicyViolation, "node identity changed")
			return nil
		}
		h.log.Warn("grant rejected", "node_id", sess.nodeID, "task_id", f.TaskID,
			"slot", slot, "err", err)
		if errors.Is(err, store.ErrSlotUnavailable) && !errors.Is(err, store.ErrResourceLockBusy) {
			h.noteSlotFull(ctx, sess.nodeID, f.TaskID, h.Now())
		}
		if errors.Is(err, store.ErrMaxAttemptsExceeded) {
			h.dispatchTerminalOutcome(ctx, f.TaskID)
		}
		return nil
	}
	h.clearSlotFullSteer(ctx, sess.nodeID, f.TaskID)
	// DecisionToken 只对声明了 outcomes 的 router 任务非空（#522）；空串时 wire 上不出现。
	return sess.Send(ctx, &protocol.LeaseGrantFrame{
		Type:          protocol.FrameLeaseGrant,
		TaskID:        f.TaskID,
		Attempt:       attempt,
		Node:          sess.nodeName,
		LeaseID:       leaseID,
		AttemptToken:  attemptToken,
		DecisionToken: decisionToken,
		ExpiresAt:     timeUnix(expiresAt),
		AssignmentID:  f.AssignmentID,
		Slot:          &slot,
	})
}

// 授权判定全在 store.RejectAssignmentAuthorized 同一事务（当前 credential hash / namespace 仍可用 /
// 目标 Node + assignment + proposedAttempt 精确匹配 / 未过期）。会话层只做形状与 wire node 名校验。
func (h *Hub) handleReject(ctx context.Context, sess *Session, f *protocol.TaskRejectFrame) error {
	if !protocol.IsTaskRejectReason(f.Reason) {
		return fmt.Errorf("%w: 未知 reject reason %q", errProtocolViolation, f.Reason)
	}
	if f.TaskID == "" || f.AssignmentID == "" || f.ProposedAttempt < 1 {
		return fmt.Errorf("%w: task.reject 缺 task/assignment/proposed", errProtocolViolation)
	}
	if f.Node != sess.nodeName {
		return fmt.Errorf("%w: reject.node %q 不是本会话节点 %q", errProtocolViolation, f.Node, sess.nodeName)
	}
	err := h.db.RejectAssignmentAuthorized(ctx, sess.auth, store.AssignmentRejectionInputs{
		TaskID:          f.TaskID,
		NodeID:          sess.nodeID,
		AssignmentID:    f.AssignmentID,
		ProposedAttempt: f.ProposedAttempt,
		Reason:          f.Reason,
		Now:             h.Now(),
	})
	if err != nil {
		if errors.Is(err, store.ErrNodeIdentityMismatch) {
			// 令牌已轮换：这条会话的身份不再是当前事实，断开而不是继续服务。
			sess.close(websocket.StatusPolicyViolation, "node identity changed")
			return nil
		}
		// 错/旧/撤销/过期：0 写、不伤新提案；没有 ack 帧可回。
		now := h.Now()
		if errors.Is(err, store.ErrNoAssignment) &&
			h.takeDispatched(f.TaskID, sess.nodeID, f.AssignmentID, f.ProposedAttempt, now) {
			// 对得上本进程刚派出去的候选、到达时它已被清掉/换掉（#739）：记账并给循环上界。
			streak, failed, rerr := h.db.RecordStaleAssignmentReject(ctx, f.TaskID, now)
			switch {
			case rerr != nil:
				h.log.Warn("record stale reject failed", "task_id", f.TaskID, "err", rerr)
			case failed:
				h.log.Warn("dispatch unreachable", "task_id", f.TaskID, "node_id", sess.nodeID,
					"streak", streak, "assignment", f.AssignmentID)
				h.dispatchTerminalOutcome(ctx, f.TaskID)
			default:
				h.log.Info("stale reject counted", "task_id", f.TaskID, "node_id", sess.nodeID,
					"streak", streak)
			}
		}
		h.log.Warn("reject assignment refused", "node_id", sess.nodeID, "task_id", f.TaskID,
			"assignment", f.AssignmentID, "reason", f.Reason, "proposed_attempt", f.ProposedAttempt, "err", err)
		return nil
	}
	if f.Reason == store.TaskRejectSlotUnavailable {
		h.noteSlotFull(ctx, sess.nodeID, f.TaskID, h.Now())
	}
	return nil
}

// handleRenew 处理 lease.renew：围绕同一个中枢 leaseId 续租，回 lease.ack。
//
// 授权全在 RenewLeaseAuthorized 事务里判（当前凭证/ns/归属/attempt+lease/未取消/未过期），
// `expiry == now` 一律拒绝。拒绝时回显式否定（accepted=false + reason），节点据此收敛执行；
// 静默不回会让节点把业务拒绝当链路死亡、循环拆掉健康连接（#791）。
func (h *Hub) handleRenew(ctx context.Context, sess *Session, f *protocol.LeaseRenewFrame) error {
	if f.TaskID == "" || f.Attempt < 1 || f.LeaseID == "" {
		return fmt.Errorf("%w: lease.renew 缺 task/attempt/lease", errProtocolViolation)
	}
	expiresAt, err := h.db.RenewLeaseAuthorized(ctx, sess.auth, f.TaskID, f.Attempt, f.LeaseID, h.Now())
	if err != nil {
		if errors.Is(err, store.ErrNodeIdentityMismatch) {
			sess.close(websocket.StatusPolicyViolation, "node identity changed")
			return nil
		}
		reason, final := rejectReason(err)
		h.log.Warn("renew rejected", "node_id", sess.nodeID, "task_id", f.TaskID,
			"reason", reason, "final", final, "err", err)
		if !final {
			return nil
		}
		if !sess.supportsLeaseReject() {
			// 旧节点不认 accepted，会把零值 expiresAt 读成一次续租成功 ⇒ 对它保持旧契约（#791）。
			h.log.Warn("renew rejected: node does not declare lease reject feature, staying silent",
				"node_id", sess.nodeID, "task_id", f.TaskID, "reason", reason)
			return nil
		}
		accepted := false
		return sess.Send(ctx, &protocol.LeaseAckFrame{
			Type:     protocol.FrameLeaseAck,
			TaskID:   f.TaskID,
			Attempt:  f.Attempt,
			LeaseID:  f.LeaseID,
			Accepted: &accepted,
			Reason:   reason,
		})
	}
	accepted := true
	return sess.Send(ctx, &protocol.LeaseAckFrame{
		Type:      protocol.FrameLeaseAck,
		TaskID:    f.TaskID,
		Attempt:   f.Attempt,
		LeaseID:   f.LeaseID,
		ExpiresAt: timeUnix(expiresAt),
		Accepted:  &accepted,
	})
}

// rejectReason 把确定性业务拒绝翻成 wire 原因码；final=false = 可重试的内部错误（不回帧）。漏一个 sentinel 就会复活 #791。
func rejectReason(err error) (string, bool) {
	switch {
	case errors.Is(err, store.ErrLeaseMismatch),
		errors.Is(err, store.ErrAttemptTokenInvalid),
		errors.Is(err, store.ErrNamespaceRequired),
		errors.Is(err, store.ErrEmitNamespaceDenied):
		return protocol.LeaseRejectAuthorization, true
	case errors.Is(err, store.ErrTaskNotRunning), errors.Is(err, store.ErrNotFound):
		return protocol.LeaseRejectNotRunning, true
	case errors.Is(err, store.ErrInvalidTransition),
		errors.Is(err, store.ErrArtifactReference),
		errors.Is(err, store.ErrArtifactPathInvalid),
		errors.Is(err, store.ErrArtifactHashMismatch),
		errors.Is(err, store.ErrArtifactTooLarge),
		errors.Is(err, store.ErrArtifactConflict):
		return protocol.LeaseRejectInvalid, true
	}
	return "", false
}

// handleResult 处理 task.result：分类授权写入 + 及时 ACK。
//
// ACK 纪律（C3b + #791）：Recorded / Duplicate 回 accepted=true；确定不会被接受的拒绝
// （旧 attempt、过期租约、取消在飞、未知任务）回显式否定 accepted=false + reason，节点据此
// 停止重发；可重试的内部错误仍然不 ACK，节点据「没有回执」重试。
func (h *Hub) handleResult(ctx context.Context, sess *Session, f *protocol.TaskResultFrame) error {
	if f.TaskID == "" || f.Attempt < 1 || f.LeaseID == "" {
		return fmt.Errorf("%w: task.result 缺 task/attempt/lease", errProtocolViolation)
	}
	if f.Node != sess.nodeName {
		return fmt.Errorf("%w: result.node %q 不是本会话节点 %q", errProtocolViolation, f.Node, sess.nodeName)
	}
	phase := protocol.TaskPhase(f.Phase)
	if !phase.Valid() || !phase.Terminal() || phase == protocol.TaskPhaseCancelled {
		return fmt.Errorf("%w: result.phase %q 不是可接受终态", errProtocolViolation, f.Phase)
	}
	result := store.TaskResult{
		Phase:      string(phase),
		Summary:    f.Result.Summary,
		Artifacts:  f.Result.Artifacts,
		ExitCode:   f.ExitCode,
		StartedAt:  f.StartedAt,
		FinishedAt: f.FinishedAt,
	}
	if result.Artifacts == nil {
		result.Artifacts = []protocol.TaskArtifact{}
	}
	if f.Result.Error != nil {
		result.Reason = f.Result.Error.Reason
		result.Error = f.Result.Error.Message
		if result.Error == "" {
			result.Error = result.Reason
		}
	}
	disposition, err := h.db.CompleteTaskClassifiedAuthorized(
		ctx, sess.auth, f.TaskID, f.Attempt, f.LeaseID, h.Now(), result)
	if err != nil {
		if errors.Is(err, store.ErrNodeIdentityMismatch) {
			sess.close(websocket.StatusPolicyViolation, "node identity changed")
			return nil
		}
		if errors.Is(err, store.ErrLeaseMismatch) || errors.Is(err, store.ErrInvalidTransition) ||
			errors.Is(err, store.ErrTaskNotRunning) {
			reaped, rerr := h.db.ReapSupersededResultAuthorized(ctx, sess.auth,
				f.TaskID, f.Attempt, f.LeaseID, h.Now())
			if rerr != nil {
				h.log.Warn("superseded result reap failed", "node_id", sess.nodeID,
					"task_id", f.TaskID, "attempt", f.Attempt, "err", rerr)
			} else if reaped {
				// #798：旧一代自己报回结果，就是「这一代已经结束」的回收事实。
				// 下面仍回否定 ack：不回执节点会把它当成未确认而重放（#791）。
				h.log.Info("superseded attempt reaped by its own result",
					"task_id", f.TaskID, "attempt", f.Attempt)
			}
		}
		reason, final := rejectReason(err)
		h.log.Warn("result rejected", "node_id", sess.nodeID, "task_id", f.TaskID,
			"attempt", f.Attempt, "reason", reason, "final", final, "err", err)
		if !final {
			return nil
		}
		return sess.Send(ctx, &protocol.ResultAckFrame{
			Type: protocol.FrameResultAck, TaskID: f.TaskID, Attempt: f.Attempt,
			Accepted: false, Reason: reason,
		})
	}
	if disposition != store.TaskResultRecorded && disposition != store.TaskResultDuplicate {
		// 未知 disposition 可能是将来的「可重试」，翻成终局否定会静默丢弃本可接受的结果（#791）。
		h.log.Warn("result disposition not ackable", "task_id", f.TaskID, "disposition", disposition)
		return nil
	}
	// #522/#802：结局只在 Recorded 时派发（重放的幂等闸在 store 的 outcome_dispatched_at 抢占里）；派发失败由巡检补跑并留 outcome_error，不拖垮 ack。
	if disposition == store.TaskResultRecorded {
		h.dispatchTerminalOutcome(ctx, f.TaskID)
	}
	return sess.Send(ctx, &protocol.ResultAckFrame{
		Type:     protocol.FrameResultAck,
		TaskID:   f.TaskID,
		Attempt:  f.Attempt,
		Accepted: true,
	})
}

// dispatchTerminalOutcome：成功走结局表（#522），失败/放弃走兜底（#700）。
func (h *Hub) dispatchTerminalOutcome(ctx context.Context, taskID string) {
	task, err := h.db.GetTaskByID(ctx, taskID)
	if err != nil {
		h.log.Warn("terminal outcome: read task failed", "task_id", taskID, "err", err)
		return
	}
	if err := h.router.DispatchTerminal(ctx, task); err != nil {
		h.log.Warn("terminal outcome: dispatch failed", "task_id", taskID, "err", err)
	}
}

// handleCancelAck 处理 cancel.ack：**先** ValidateCancelAck（历史绑定 presence 是
// 使用整数 slot 的前置条件），再按当前认证身份 + 精确历史绑定 CAS 回收。
func (h *Hub) handleCancelAck(ctx context.Context, sess *Session, f *protocol.CancelAckFrame) error {
	if err := protocol.ValidateCancelAck(f); err != nil {
		return fmt.Errorf("%w: %v", errProtocolViolation, err)
	}
	input := store.ReapedInputs{
		TaskID:        f.TaskID,
		Attempt:       f.Attempt,
		NodeID:        sess.nodeID,
		NodeTokenHash: sess.tokenHash,
		LeaseID:       f.LeaseID,
		Slot:          *f.Slot,
		Now:           h.Now(),
		Reason:        store.ReclaimReasonCancelAck,
	}
	if err := h.db.AckCancelAuthorized(ctx, sess.auth, input, f.ProcessGroupReaped); err != nil {
		if errors.Is(err, store.ErrNodeIdentityMismatch) {
			sess.close(websocket.StatusPolicyViolation, "node identity changed")
			return nil
		}
		// 错 lease/slot/缺失历史绑定：fail closed（不清新槽、不改新相位）。
		h.log.Warn("cancel ack rejected", "node_id", sess.nodeID, "task_id", f.TaskID,
			"attempt", f.Attempt, "reaped", f.ProcessGroupReaped, "err", err)
		return nil
	}
	if task, err := h.db.GetTaskByID(ctx, f.TaskID); err == nil &&
		(task.Phase == store.TaskAbandoned || task.Phase == store.TaskCancelled) {
		h.dispatchTerminalOutcome(ctx, f.TaskID)
	}
	return nil
}

// handleDeployed 处理 capability.deployed：按 requestId + refs 四元组配回部署意图。
//
// 共享帧的形状/状态校验后，全部权威判定交给 store.MarkDeployResultAuthorized 的
// 同一事务（当前 credential hash / ns 仍可用 / intent 归属该 Node / requestId 与
// capability UID/name/version/digest 绑定 / 未 superseded）。未知 request/错 digest/
// 未知 ns/轮换 token 一律 0 写，不 Get-precheck 后裸 Mark。
func (h *Hub) handleDeployed(ctx context.Context, sess *Session, f *protocol.CapabilityDeployedFrame) error {
	if !f.Status.Valid() {
		return fmt.Errorf("%w: capability.deployed.status %q 不在封闭集合", errProtocolViolation, f.Status)
	}
	if f.Namespace == "" || f.Name == "" || f.Version <= 0 || f.Digest == "" {
		return fmt.Errorf("%w: capability.deployed 缺 refs", errProtocolViolation)
	}
	deploymentID, ok := strings.CutPrefix(f.RequestID, "dep_")
	if !ok || deploymentID == "" {
		h.log.Warn("deploy ack with foreign request id", "node_id", sess.nodeID, "request_id", f.RequestID)
		return nil
	}
	namespaceID, err := h.namespaceIDBySlug(ctx, f.Namespace)
	if err != nil {
		h.log.Warn("deploy ack for unknown namespace", "node_id", sess.nodeID, "namespace", f.Namespace)
		return nil
	}
	capability, err := h.db.GetCapability(ctx, namespaceID, f.Name, f.Version)
	if err != nil {
		h.log.Warn("deploy ack for unknown capability", "node_id", sess.nodeID,
			"namespace", f.Namespace, "name", f.Name, "version", f.Version, "err", err)
		return nil
	}
	state := store.DeploymentApplied
	reason := ""
	if f.Status == protocol.DeployStatusFailed {
		state = store.DeploymentFailed
		reason = f.Error
		h.log.Warn("capability deploy failed on node",
			"event", "hub.capability.deploy_failed",
			"node_id", sess.nodeID,
			"namespace", f.Namespace,
			"capability", f.Name,
			"version", f.Version,
			"digest", f.Digest,
			"deployment_id", deploymentID,
			"reason", reason,
		)
	}
	// 回执里的命令探测结果是**新事实**：部署落地后节点不会重连，不落账的话中枢会一直
	// 按旧的 hello 判 CommandMissing（能力部署成功却永远不可派发）。
	//
	// 顺序：先落部署事实（权威判定都在那一笔事务里），再合并申报；合并失败只告警 ——
	// 部署已经成立，下一次 hello 会整份对齐，不该让一条附属事实回滚主结果。
	mergeDeclared := state == store.DeploymentApplied

	err = h.db.MarkDeployResultAuthorized(ctx, sess.auth, store.DeploymentResultInputs{
		DeploymentID: deploymentID,
		RequestID:    f.RequestID,
		NamespaceID:  namespaceID,
		CapabilityID: capability.ID,
		Capability:   capability.Name,
		Version:      capability.Version,
		Digest:       f.Digest,
		State:        state,
		Reason:       reason,
		Now:          h.Now(),
	})
	if err != nil {
		if errors.Is(err, store.ErrNodeIdentityMismatch) {
			sess.close(websocket.StatusPolicyViolation, "node identity changed")
			return nil
		}
		h.log.Warn("deploy ack rejected", "node_id", sess.nodeID, "request_id", f.RequestID,
			"deployment", deploymentID, "err", err)
		return nil
	}
	if mergeDeclared {
		if err := h.db.MergeDeclaredCapability(ctx, sess.nodeID, store.DeclaredCapability{
			Name:     capability.Name,
			Version:  capability.Version,
			Digest:   capability.Digest,
			Commands: f.Commands,
		}); err != nil {
			h.log.Warn("deploy ack: merge declared capability failed", "node_id", sess.nodeID,
				"capability", capability.Name, "version", capability.Version, "err", err)
		}
	}
	return nil
}

// handleEmit 处理 task.emit：把节点转发的 HTTP emit 交给路由层，再按结论回 ack。
//
// 授权顺序在 route.Emit → store.EmitAuthorized：当前凭证/ns/current lease/token/
// 未过期/未取消 → 幂等（(taskId,id)）→ 写 emit 记录 + 子任务。requestId 只用于
// ack 配对；业务幂等只看显式 id。
func (h *Hub) handleEmit(ctx context.Context, sess *Session, f *protocol.TaskEmitFrame) error {
	if err := f.Validate(); err != nil {
		return fmt.Errorf("%w: %v", errProtocolViolation, err)
	}
	result, err := h.router.Emit(ctx, route.EmitInput{
		Auth: store.EmitAuth{
			TaskID:        f.TaskID,
			NodeID:        sess.nodeID,
			NodeTokenHash: sess.tokenHash,
			Attempt:       f.Attempt,
			LeaseID:       f.LeaseID,
			AttemptToken:  f.AttemptToken,
			Now:           h.Now(),
		},
		To:     f.To,
		EmitID: f.ID,
		Data:   f.Data,
	})
	if err != nil {
		var emitErr *route.EmitError
		if errors.As(err, &emitErr) {
			body := emitErr.Body()
			return sess.Send(ctx, &protocol.TaskEmitAckFrame{
				Type:       protocol.FrameTaskEmitAck,
				RequestID:  f.RequestID,
				TaskID:     f.TaskID,
				Attempt:    f.Attempt,
				HTTPStatus: emitErr.HTTPStatus(),
				Error:      &body,
			})
		}
		// 非可判别错误：不回结论（节点网关按 timeout 走「结果未知」CLI 5），
		// 不伪造一个业务错误码。
		h.log.Warn("emit failed unexpectedly", "node_id", sess.nodeID, "task_id", f.TaskID, "err", err)
		return nil
	}
	response := result.Response
	return sess.Send(ctx, &protocol.TaskEmitAckFrame{
		Type:       protocol.FrameTaskEmitAck,
		RequestID:  f.RequestID,
		TaskID:     f.TaskID,
		Attempt:    f.Attempt,
		HTTPStatus: protocol.EmitHTTPStatus(""),
		Response:   &response,
	})
}

// namespaceIDBySlug 把 wire 上的 ns 名解析成内部 id（找不到 → ErrNotFound）。
func (h *Hub) namespaceIDBySlug(ctx context.Context, slug string) (string, error) {
	namespaces, err := h.db.ListNamespaces(ctx)
	if err != nil {
		return "", err
	}
	for _, namespace := range namespaces {
		if namespace.Slug == slug {
			return namespace.ID, nil
		}
	}
	return "", store.ErrNotFound
}

// handleUpgradeAck 处理旧节点（v3 面）的 upgrade_ack。
//
// ok=true 不等于升级成功：旧节点在 Restart() 之前发这条 ack，进程有没有换过它证明不了。
// 所以只记 replaced、status 留在 sent 等 hello 确认；ok=false 才落 failed（写成功就是谎报）。
func (h *Hub) handleUpgradeAck(ctx context.Context, sess *Session, f *protocol.UpgradeAckFrame) error {
	if !f.OK {
		return h.db.FailAgentUpgrade(ctx, sess.nodeID, protocol.NormalizeUpgradeError(f.Error), h.Now())
	}
	if f.Version == "" {
		return fmt.Errorf("%w: upgrade_ack ok=true 但缺 version", errProtocolViolation)
	}
	recorded, err := h.db.RecordAgentUpgradeReplaced(ctx, sess.nodeID, h.Now())
	if err != nil {
		return err
	}
	if !recorded {
		h.log.Debug("legacy upgrade_ack ignored (no attempt in flight)", "node_id", sess.nodeID)
	}
	return nil
}

func (h *Hub) handleUpgradeStatus(ctx context.Context, sess *Session, f *protocol.UpgradeStatusFrame) error {
	if err := protocol.ValidateUpgradeStatus(f); err != nil {
		return fmt.Errorf("%w: %v", errProtocolViolation, err)
	}
	now := h.Now()
	if f.Error != "" {
		recorded, err := h.db.FailAgentUpgradePhase(ctx, sess.nodeID, f.Phase,
			protocol.NormalizeUpgradeError(f.Error), f.Message, now)
		if err != nil {
			return err
		}
		if !recorded {
			h.log.Debug("upgrade failure ignored (no attempt in flight)", "node_id", sess.nodeID,
				"phase", f.Phase, "reason", f.Error)
			return nil
		}
		h.log.Warn("node reported upgrade phase failure", "node_id", sess.nodeID, "phase", f.Phase,
			"reason", f.Error, "message", f.Message)
		return nil
	}
	recorded, err := h.db.RecordAgentUpgradePhase(ctx, sess.nodeID, f.Phase, f.TargetVersion, f.FromVersion, now)
	if err != nil {
		return err
	}
	if !recorded {
		h.log.Debug("upgrade phase ignored (no attempt in flight)", "node_id", sess.nodeID, "phase", f.Phase)
	}
	return nil
}

func (h *Hub) handleCLICredentialAck(ctx context.Context, sess *Session, f *protocol.CLICredentialAckFrame) error {
	if err := protocol.ValidateCLICredentialAck(f); err != nil {
		return fmt.Errorf("%w: %v", errProtocolViolation, err)
	}
	nodeMu := h.cliCredNodeLock(sess.nodeID)
	nodeMu.Lock()
	var acknowledged *protocol.CLICredentialAckFrame
	defer func() {
		nodeMu.Unlock()
		if acknowledged != nil && h.CLICredentialAckHook != nil {
			h.CLICredentialAckHook(ctx, sess.nodeID, acknowledged)
		}
	}()

	h.cliCredMu.Lock()
	rec := h.cliCreds[sess.nodeID]
	if rec == nil {
		h.cliCredMu.Unlock()
		h.log.Debug("cli credential ack ignored (no credential issued)", "node_id", sess.nodeID,
			"version", f.Version, "state", f.State)
		return nil
	}
	if f.Version != rec.frame.Version || f.State != rec.frame.State {
		desired := rec.frame
		h.cliCredMu.Unlock()
		h.log.Warn("cli credential ack mismatch; resending current", "node_id", sess.nodeID,
			"ack_version", f.Version, "ack_state", f.State,
			"current_version", desired.Version, "current_state", desired.State)
		return h.pushCLICredentialToSession(ctx, sess, &desired)
	}
	if !f.Accepted {
		rec.acked = false
		rec.ackedVersion = 0
		rec.ackedState = ""
		h.cliCredMu.Unlock()
		h.log.Warn("cli credential rejected by node", "node_id", sess.nodeID,
			"version", f.Version, "state", f.State, "reason", f.Error)
		return nil
	}
	rec.acked = true
	rec.ackedVersion = f.Version
	rec.ackedState = f.State
	if rec.frame.State == protocol.CLICredentialStateActive && rec.previousVersion != 0 {
		rec.previousVersion = 0
		rec.previousValid = false
	}
	copied := *f
	acknowledged = &copied
	h.cliCredMu.Unlock()
	h.log.Info("cli credential acknowledged", "node_id", sess.nodeID,
		"version", f.Version, "state", f.State)
	return nil
}

// RequestUpgrade 向在线节点下发一次二进制升级（帧里不带二进制，节点自己 HTTP 下载）。
//
// 先落 sent 事实再发帧：帧发失败时状态仍是「已尝试」，不会把一次已发生的下发
// 说成没发生。
func (h *Hub) RequestUpgrade(ctx context.Context, nodeID, targetVersion, sha256Hex, urlPath string) error {
	sess := h.session(nodeID)
	if sess == nil {
		return ErrNodeOffline
	}
	if err := h.db.MarkAgentUpgradeSent(ctx, nodeID, targetVersion, h.Now()); err != nil {
		return err
	}
	return sess.Send(ctx, &protocol.UpgradeFrame{
		Type: protocol.FrameUpgrade, TargetVersion: targetVersion,
		SHA256: sha256Hex, URLPath: urlPath,
	})
}
