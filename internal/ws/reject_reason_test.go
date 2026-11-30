package ws

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/coder/websocket"

	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/store"
)

// TestRejectReasonCoversFinalBusinessRejections 钉住 #791 的边界：确定性业务拒绝必须回显式
// 否定（final=true），可重试的内部错误必须保持静默（final=false）。namespace 撤销与产物清单
// 不符都是同一条帧重试也不会被接受的拒绝，漏掉任何一个都会让节点等回执到 40s 硬心跳。
func TestRejectReasonCoversFinalBusinessRejections(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		reason string
		final  bool
	}{
		{"lease mismatch", store.ErrLeaseMismatch, protocol.LeaseRejectAuthorization, true},
		{"attempt token", store.ErrAttemptTokenInvalid, protocol.LeaseRejectAuthorization, true},
		{"namespace missing", fmt.Errorf("授权: %w", store.ErrNamespaceRequired), protocol.LeaseRejectAuthorization, true},
		{"namespace denied", fmt.Errorf("授权: %w", store.ErrEmitNamespaceDenied), protocol.LeaseRejectAuthorization, true},
		{"task not running", store.ErrTaskNotRunning, protocol.LeaseRejectNotRunning, true},
		{"not found", store.ErrNotFound, protocol.LeaseRejectNotRunning, true},
		{"invalid transition", store.ErrInvalidTransition, protocol.LeaseRejectInvalid, true},
		{"artifact reference", fmt.Errorf("result: %w", store.ErrArtifactReference), protocol.LeaseRejectInvalid, true},
		{"artifact path", store.ErrArtifactPathInvalid, protocol.LeaseRejectInvalid, true},
		{"artifact hash", store.ErrArtifactHashMismatch, protocol.LeaseRejectInvalid, true},
		{"artifact too large", store.ErrArtifactTooLarge, protocol.LeaseRejectInvalid, true},
		{"artifact conflict", store.ErrArtifactConflict, protocol.LeaseRejectInvalid, true},
		{"transient internal", errors.New("disk I/O error"), "", false},
		{"transient wrapped", fmt.Errorf("begin: %w", store.ErrSourceNotFound), "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reason, final := rejectReason(tc.err)
			if final != tc.final || reason != tc.reason {
				t.Fatalf("rejectReason(%v) = (%q, %v)，want (%q, %v)",
					tc.err, reason, final, tc.reason, tc.final)
			}
		})
	}
}

func revokeNodeNamespace(t *testing.T, e *env) {
	t.Helper()
	if _, err := e.db.Exec(`UPDATE node_configs SET namespaces = ? WHERE node_id = ?`, `[]`, e.node.ID); err != nil {
		t.Fatalf("撤销节点命名空间授权: %v", err)
	}
}

// TestRenewNamespaceRevokedIsNacked 钉住 review MAJOR-1 的续租路径：node_configs 收紧后
// namespaceAllowedOn 的 ErrEmitNamespaceDenied 是确定性拒绝，必须回显式否定，且不延长租约。
func TestRenewNamespaceRevokedIsNacked(t *testing.T) {
	e, conn, task, grant := liveAttempt(t)
	before := e.task(t, task.ID)
	revokeNodeNamespace(t, e)

	e.send(t, conn, &protocol.LeaseRenewFrame{
		Type: protocol.FrameLeaseRenew, TaskID: task.ID, Attempt: grant.Attempt, LeaseID: grant.LeaseID,
	})
	ack, ok := e.read(t, conn).(*protocol.LeaseAckFrame)
	if !ok || !ack.Rejected() || ack.Reason != protocol.LeaseRejectAuthorization {
		t.Fatalf("命名空间授权被撤销的续租必须回 accepted=false + authorization_revoked，得到 %+v", ack)
	}
	if !ack.ExpiresAt.IsZero() {
		t.Fatalf("否定回执不得带新的到期时刻: %+v", ack)
	}
	e.handled(t, conn) // 屏障：只回了一条帧，且会话仍然可用
	after := e.task(t, task.ID)
	if ptrFacts(after.LeaseUntil) != ptrFacts(before.LeaseUntil) {
		t.Fatalf("被撤销的续租不得延长授权: before=%s after=%s",
			ptrFacts(before.LeaseUntil), ptrFacts(after.LeaseUntil))
	}
	if after.Phase != store.TaskRunning {
		t.Fatalf("拒绝续租不得改任务相位（收敛由节点上报）: %+v", after)
	}
}

// TestResultUnregisteredArtifactIsNacked 钉住产物清单这一类确定性拒绝：结果引用了没上传过的
// 产物时，同一条帧重试也不会被接受，必须回 invalid_request 的显式否定而不是静默沉底。
func TestResultUnregisteredArtifactIsNacked(t *testing.T) {
	e, conn, task, grant := liveAttempt(t)
	before := captureResultFacts(t, e, task.ID, grant.Attempt)

	frame := resultFrame(task.ID, grant.Attempt, e.node.Name, grant.LeaseID)
	frame.Result.Artifacts = []protocol.TaskArtifact{{Path: "out.txt", SHA256: strings.Repeat("a", 64)}}
	e.send(t, conn, frame)
	nack := nackOf(t, e, conn)
	if nack.Reason != protocol.LeaseRejectInvalid {
		t.Fatalf("未上传的产物引用必须回 invalid_request，得到 %+v", nack)
	}
	e.handled(t, conn)
	if after := captureResultFacts(t, e, task.ID, grant.Attempt); before != after {
		t.Fatalf("被拒的结果必须 0 写:\n before=%+v\n after =%+v", before, after)
	}
}

// TestResultNamespaceRevokedIsNacked 钉住 review MAJOR-1 的结果路径：同一类授权撤销
// 不能让 task.result 静默沉底；显式否定之外不得留下任何结果事实。
func TestResultNamespaceRevokedIsNacked(t *testing.T) {
	e, conn, task, grant := liveAttempt(t)
	before := captureResultFacts(t, e, task.ID, grant.Attempt)
	revokeNodeNamespace(t, e)

	e.send(t, conn, resultFrame(task.ID, grant.Attempt, e.node.Name, grant.LeaseID))
	nack := nackOf(t, e, conn)
	if nack.TaskID != task.ID || nack.Attempt != grant.Attempt || nack.Reason != protocol.LeaseRejectAuthorization {
		t.Fatalf("命名空间授权被撤销的 result 必须回 authorization_revoked 的否定回执: %+v", nack)
	}
	e.handled(t, conn)
	if after := captureResultFacts(t, e, task.ID, grant.Attempt); before != after {
		t.Fatalf("被撤销的结果必须 0 写:\n before=%+v\n after =%+v", before, after)
	}
}

// TestRenewRejectNackRequiresDeclaredFeature 钉住 review 第 2 轮的兼容方向：否定回执只发给
// 声明了 lease.ack.reject 的节点。旧节点不认 accepted，会把「授权已作废」读成一次续租成功
// （零值 expiresAt 退回 now + LeaseTTL），于是被撤销的授权被它自己续命（#791）。
func TestRenewRejectNackRequiresDeclaredFeature(t *testing.T) {
	renewFor := func(t *testing.T, features []string) (*env, *websocket.Conn, *store.Task, *protocol.LeaseGrantFrame) {
		t.Helper()
		return liveAttemptFor(t, features)
	}
	renew := func(t *testing.T, e *env, conn *websocket.Conn, task *store.Task, grant *protocol.LeaseGrantFrame) {
		t.Helper()
		e.send(t, conn, &protocol.LeaseRenewFrame{
			Type: protocol.FrameLeaseRenew, TaskID: task.ID, Attempt: grant.Attempt, LeaseID: grant.LeaseID,
		})
	}

	t.Run("legacy node stays silent and keeps the old contract", func(t *testing.T) {
		e, conn, task, grant := renewFor(t, nil)
		before := e.task(t, task.ID)
		revokeNodeNamespace(t, e)
		renew(t, e, conn, task, grant)
		e.handled(t, conn) // 有序屏障：回了任何帧就不是 welcome
		after := e.task(t, task.ID)
		if ptrFacts(after.LeaseUntil) != ptrFacts(before.LeaseUntil) {
			t.Fatalf("旧节点不得延长被撤销的授权: before=%s after=%s",
				ptrFacts(before.LeaseUntil), ptrFacts(after.LeaseUntil))
		}
		if after.Phase != store.TaskRunning {
			t.Fatalf("旧契约下拒绝续租不得改相位: %+v", after)
		}
	})

	t.Run("unknown feature names are ignored", func(t *testing.T) {
		e, conn, task, grant := renewFor(t, []string{"some.future.feature"})
		revokeNodeNamespace(t, e)
		renew(t, e, conn, task, grant)
		e.handled(t, conn)
	})

	t.Run("declaring node gets the explicit rejection", func(t *testing.T) {
		e, conn, task, grant := renewFor(t, []string{protocol.FeatureLeaseReject})
		revokeNodeNamespace(t, e)
		renew(t, e, conn, task, grant)
		ack, ok := e.read(t, conn).(*protocol.LeaseAckFrame)
		if !ok || !ack.Rejected() || ack.Reason != protocol.LeaseRejectAuthorization {
			t.Fatalf("声明了 lease.ack.reject 的节点必须收到显式否定，得到 %+v", ack)
		}
	})
}

// TestRenewTransientStoreErrorStaysSilent 是 rejectReason 表的**接线**测试（review 第 2 轮）：
// 可重试的内部错误必须真的不回帧，且会话仍然可用。只测纯函数表挡不住「把 !final 分支删掉」。
//
// 注入方式：把 lease_until 写成一个非整数文本，RenewLeaseAuthorized 的 Scan 报错 → 包装成
// 非 sentinel 的 "renew lease …: read: …"（可重试），而不是任何业务拒绝。还原后同一条续租
// 必须成功，才证明刚才的「没回帧」是静默而不是终局否定把授权丢掉了。
func TestRenewTransientStoreErrorStaysSilent(t *testing.T) {
	e, conn, task, grant := liveAttempt(t)
	before := e.task(t, task.ID)
	renew := &protocol.LeaseRenewFrame{
		Type: protocol.FrameLeaseRenew, TaskID: task.ID, Attempt: grant.Attempt, LeaseID: grant.LeaseID,
	}
	if _, err := e.db.Exec(`UPDATE tasks SET lease_until = 'poison' WHERE id = ?`, task.ID); err != nil {
		t.Fatalf("注入可重试的内部错误: %v", err)
	}
	e.send(t, conn, renew)
	e.handled(t, conn) // 屏障兼断言：此前那条被拒的续租不得回任何帧，连接也没断

	if _, err := e.db.Exec(`UPDATE tasks SET lease_until = ? WHERE id = ?`, *before.LeaseUntil, task.ID); err != nil {
		t.Fatalf("还原 lease_until: %v", err)
	}
	e.send(t, conn, renew)
	ack, ok := e.read(t, conn).(*protocol.LeaseAckFrame)
	if !ok || ack.Rejected() || ack.Accepted == nil || !*ack.Accepted {
		t.Fatalf("可重试错误过后同一条续租必须被接受（会话仍可用），得到 %+v", ack)
	}
	if ack.ExpiresAt.IsZero() {
		t.Fatalf("成功续租必须带新的到期时刻: %+v", ack)
	}
}
