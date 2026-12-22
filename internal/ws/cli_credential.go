package ws

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/zzjcool/anotify/internal/protocol"
)

type CLICredentialStatus struct {
	State           string
	Version         int64
	APIBaseURL      string
	Account         protocol.CLICredentialAccount
	Reason          string
	Acked           bool
	AckedVersion    int64
	AckedState      string
	PreviousVersion int64
	PreviousValid   bool
}

type CLICredentialController interface {
	PublishCLICredential(ctx context.Context, nodeID string, frame *protocol.CLICredentialFrame) error
	RotateCLICredential(ctx context.Context, nodeID string, frame *protocol.CLICredentialFrame) error
	RevokeCLICredential(ctx context.Context, nodeID, reason string) error
	CLICredentialStatus(nodeID string) (CLICredentialStatus, bool)
}

var _ CLICredentialController = (*Hub)(nil)

type cliCredentialRecord struct {
	frame           protocol.CLICredentialFrame
	acked           bool
	ackedVersion    int64
	ackedState      string
	previousVersion int64
	previousValid   bool
}

func (h *Hub) PublishCLICredential(ctx context.Context, nodeID string, frame *protocol.CLICredentialFrame) error {
	return h.applyActiveCLICredential(ctx, nodeID, frame, false)
}

func (h *Hub) RotateCLICredential(ctx context.Context, nodeID string, frame *protocol.CLICredentialFrame) error {
	return h.applyActiveCLICredential(ctx, nodeID, frame, true)
}

func (h *Hub) cliCredNodeLock(nodeID string) *sync.Mutex {
	h.cliCredMu.Lock()
	defer h.cliCredMu.Unlock()
	if h.cliCredLocks == nil {
		h.cliCredLocks = map[string]*sync.Mutex{}
	}
	mu := h.cliCredLocks[nodeID]
	if mu == nil {
		mu = &sync.Mutex{}
		h.cliCredLocks[nodeID] = mu
	}
	return mu
}

func (h *Hub) applyActiveCLICredential(ctx context.Context, nodeID string, frame *protocol.CLICredentialFrame, rotate bool) error {
	if nodeID == "" {
		return errors.New("ws: cli credential nodeID 为空")
	}
	if frame == nil {
		return errors.New("ws: cli credential 帧为空")
	}
	desired := *frame
	if desired.State != protocol.CLICredentialStateActive {
		return fmt.Errorf("ws: publish cli credential 只接受 active，得到 %q", desired.State)
	}
	if err := protocol.ValidateCLICredential(&desired); err != nil {
		return fmt.Errorf("ws: 非法 cli credential: %w", err)
	}

	nodeMu := h.cliCredNodeLock(nodeID)
	nodeMu.Lock()
	defer nodeMu.Unlock()

	h.cliCredMu.Lock()
	if h.cliCreds == nil {
		h.cliCreds = map[string]*cliCredentialRecord{}
	}
	rec := h.cliCreds[nodeID]
	needPush := true
	if rotate {
		if rec == nil || rec.frame.State != protocol.CLICredentialStateActive {
			h.cliCredMu.Unlock()
			return errors.New("ws: 节点没有可轮换的 active cli credential")
		}
		if desired.Version <= rec.frame.Version {
			h.cliCredMu.Unlock()
			return fmt.Errorf("ws: 轮换版本 %d 必须大于当前版本 %d", desired.Version, rec.frame.Version)
		}
		rec.previousVersion = rec.frame.Version
		rec.previousValid = true
		rec.frame = desired
		rec.acked = false
		rec.ackedVersion = 0
		rec.ackedState = ""
	} else if rec == nil {
		rec = &cliCredentialRecord{frame: desired}
		h.cliCreds[nodeID] = rec
	} else if rec.frame.State == protocol.CLICredentialStateActive {
		switch {
		case desired.Version < rec.frame.Version:
			h.cliCredMu.Unlock()
			return fmt.Errorf("ws: cli credential 版本 %d 低于当前版本 %d", desired.Version, rec.frame.Version)
		case desired.Version == rec.frame.Version:
			if desired.Credential != rec.frame.Credential || desired.APIBaseURL != rec.frame.APIBaseURL || desired.Account != rec.frame.Account {
				h.cliCredMu.Unlock()
				return fmt.Errorf("ws: cli credential 同版本 %d 的载荷不一致", desired.Version)
			}
			needPush = !rec.acked
		default:
			rec.previousVersion = rec.frame.Version
			rec.previousValid = true
			rec.frame = desired
			rec.acked = false
			rec.ackedVersion = 0
			rec.ackedState = ""
		}
	} else {
		if desired.Version <= rec.frame.Version {
			h.cliCredMu.Unlock()
			return fmt.Errorf("ws: 撤销后重新签发需要更高版本（%d 不大于 %d）", desired.Version, rec.frame.Version)
		}
		rec.frame = desired
		rec.previousVersion = 0
		rec.previousValid = false
		rec.acked = false
		rec.ackedVersion = 0
		rec.ackedState = ""
	}
	pushFrame := rec.frame
	h.cliCredMu.Unlock()

	if !needPush {
		return nil
	}
	return h.pushCLICredentialToNode(ctx, nodeID, &pushFrame)
}

func (h *Hub) RevokeCLICredential(ctx context.Context, nodeID, reason string) error {
	if nodeID == "" {
		return errors.New("ws: cli credential nodeID 为空")
	}
	if reason == "" {
		reason = protocol.CLICredentialRevokeRevoked
	}
	if !protocol.ValidCLICredentialRevokeReason(reason) {
		return fmt.Errorf("ws: 未知 cli credential 撤销原因 %q", reason)
	}

	nodeMu := h.cliCredNodeLock(nodeID)
	nodeMu.Lock()
	defer nodeMu.Unlock()

	h.cliCredMu.Lock()
	rec := h.cliCreds[nodeID]
	if rec == nil {
		h.cliCredMu.Unlock()
		return nil
	}
	revoked := protocol.CLICredentialFrame{
		Type: protocol.FrameCLICredential, State: protocol.CLICredentialStateRevoked,
		Version: rec.frame.Version, APIBaseURL: rec.frame.APIBaseURL,
		Account: rec.frame.Account, Reason: reason,
	}
	if err := protocol.ValidateCLICredential(&revoked); err != nil {
		h.cliCredMu.Unlock()
		return fmt.Errorf("ws: 构造撤销帧失败: %w", err)
	}
	rec.frame = revoked
	rec.previousVersion = 0
	rec.previousValid = false
	rec.acked = false
	rec.ackedVersion = 0
	rec.ackedState = ""
	desired := rec.frame
	h.cliCredMu.Unlock()

	return h.pushCLICredentialToNode(ctx, nodeID, &desired)
}

func (h *Hub) CLICredentialStatus(nodeID string) (CLICredentialStatus, bool) {
	h.cliCredMu.Lock()
	defer h.cliCredMu.Unlock()
	rec := h.cliCreds[nodeID]
	if rec == nil {
		return CLICredentialStatus{}, false
	}
	return CLICredentialStatus{
		State: rec.frame.State, Version: rec.frame.Version,
		APIBaseURL: rec.frame.APIBaseURL, Account: rec.frame.Account, Reason: rec.frame.Reason,
		Acked: rec.acked, AckedVersion: rec.ackedVersion, AckedState: rec.ackedState,
		PreviousVersion: rec.previousVersion, PreviousValid: rec.previousValid,
	}, true
}

func (h *Hub) pushCLICredentialToNode(ctx context.Context, nodeID string, frame *protocol.CLICredentialFrame) error {
	sess := h.session(nodeID)
	if sess == nil {
		return nil
	}
	return h.pushCLICredentialToSession(ctx, sess, frame)
}

func (h *Hub) pushCLICredentialToSession(ctx context.Context, sess *Session, frame *protocol.CLICredentialFrame) error {
	if sess == nil || frame == nil || !sess.supportsCLICredential() {
		return nil
	}
	copy := *frame
	if err := sess.Send(ctx, &copy); err != nil {
		h.detachSessionOnWriteFailure(sess, err)
		return fmt.Errorf("ws: 推送 cli.credential 到节点 %s 失败（version=%d state=%s）: %w",
			sess.nodeID, frame.Version, frame.State, err)
	}
	return nil
}

func (h *Hub) syncCLICredentialOnHello(ctx context.Context, sess *Session, newSession bool) error {
	if sess == nil {
		return nil
	}
	nodeMu := h.cliCredNodeLock(sess.nodeID)
	nodeMu.Lock()
	defer nodeMu.Unlock()

	h.cliCredMu.Lock()
	rec := h.cliCreds[sess.nodeID]
	if rec == nil {
		h.cliCredMu.Unlock()
		return nil
	}
	if newSession {
		rec.acked = false
		rec.ackedVersion = 0
		rec.ackedState = ""
	}
	needPush := newSession || !rec.acked || rec.ackedVersion != rec.frame.Version || rec.ackedState != rec.frame.State
	desired := rec.frame
	h.cliCredMu.Unlock()
	if !needPush {
		return nil
	}
	return h.pushCLICredentialToSession(ctx, sess, &desired)
}
