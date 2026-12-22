package protocol

import (
	"errors"
	"fmt"
	"strings"
)

const (
	FrameCLICredential    = "cli.credential"
	FrameCLICredentialAck = "cli.credential.ack"
	FeatureCLICredential  = "cli.credential"
)

const (
	CLICredentialStateActive  = "active"
	CLICredentialStateRevoked = "revoked"
)

const (
	CLICredentialRevokeDisabled = "disabled"
	CLICredentialRevokeDeleted  = "deleted"
	CLICredentialRevokeRotated  = "rotated"
	CLICredentialRevokeRevoked  = "revoked"
)

const (
	CLICredentialErrPersistFailed = "persist_failed"
	CLICredentialErrVersion       = "version_mismatch"
	CLICredentialErrUnsupported   = "unsupported"
)

const CLICredentialErrorMax = 128

type CLICredentialAccount struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	NodeID   string `json:"nodeId"`
	NodeName string `json:"nodeName"`
}

type CLICredentialFrame struct {
	Type       string               `json:"type"`
	State      string               `json:"state"`
	Version    int64                `json:"version"`
	Credential string               `json:"credential,omitempty"`
	APIBaseURL string               `json:"apiBaseUrl,omitempty"`
	Account    CLICredentialAccount `json:"account"`
	Reason     string               `json:"reason,omitempty"`
}

type CLICredentialAckFrame struct {
	Type     string `json:"type"`
	Version  int64  `json:"version"`
	State    string `json:"state"`
	Accepted bool   `json:"accepted"`
	Error    string `json:"error,omitempty"`
}

func ValidCLICredentialState(state string) bool {
	return state == CLICredentialStateActive || state == CLICredentialStateRevoked
}

func ValidCLICredentialRevokeReason(reason string) bool {
	switch reason {
	case CLICredentialRevokeDisabled, CLICredentialRevokeDeleted,
		CLICredentialRevokeRotated, CLICredentialRevokeRevoked:
		return true
	}
	return false
}

func ValidateCLICredential(f *CLICredentialFrame) error {
	if f == nil {
		return errors.New("protocol: cli.credential 为空")
	}
	if f.Type != FrameCLICredential {
		return fmt.Errorf("protocol: 帧类型 %q 不是 %s", f.Type, FrameCLICredential)
	}
	if !ValidCLICredentialState(f.State) {
		return fmt.Errorf("protocol: cli.credential.state=%q 不在封闭集合内", f.State)
	}
	if f.Version < 1 {
		return fmt.Errorf("protocol: cli.credential.version=%d 必须 ≥ 1", f.Version)
	}
	if strings.TrimSpace(f.Account.ID) == "" || strings.TrimSpace(f.Account.Name) == "" ||
		strings.TrimSpace(f.Account.NodeID) == "" || strings.TrimSpace(f.Account.NodeName) == "" {
		return errors.New("protocol: cli.credential.account 缺 id/name/nodeId/nodeName")
	}
	switch f.State {
	case CLICredentialStateActive:
		if strings.TrimSpace(f.Credential) == "" {
			return errors.New("protocol: cli.credential state=active 缺 credential")
		}
		if strings.TrimSpace(f.APIBaseURL) == "" {
			return errors.New("protocol: cli.credential state=active 缺 apiBaseUrl")
		}
		if f.Reason != "" {
			return errors.New("protocol: cli.credential state=active 不能带 reason")
		}
	case CLICredentialStateRevoked:
		if f.Credential != "" {
			return errors.New("protocol: cli.credential state=revoked 不能带 credential")
		}
		if !ValidCLICredentialRevokeReason(f.Reason) {
			return fmt.Errorf("protocol: cli.credential.state=revoked reason=%q 不在封闭集合内", f.Reason)
		}
	}
	return nil
}

func ValidateCLICredentialAck(f *CLICredentialAckFrame) error {
	if f == nil {
		return errors.New("protocol: cli.credential.ack 为空")
	}
	if f.Type != FrameCLICredentialAck {
		return fmt.Errorf("protocol: 帧类型 %q 不是 %s", f.Type, FrameCLICredentialAck)
	}
	if f.Version < 1 {
		return fmt.Errorf("protocol: cli.credential.ack.version=%d 必须 ≥ 1", f.Version)
	}
	if !ValidCLICredentialState(f.State) {
		return fmt.Errorf("protocol: cli.credential.ack.state=%q 不在封闭集合内", f.State)
	}
	if len(f.Error) > CLICredentialErrorMax {
		return fmt.Errorf("protocol: cli.credential.ack.error 超过 %d 字节", CLICredentialErrorMax)
	}
	if f.Accepted && f.Error != "" {
		return errors.New("protocol: cli.credential.ack accepted=true 不能带 error")
	}
	if !f.Accepted {
		switch f.Error {
		case CLICredentialErrPersistFailed, CLICredentialErrVersion, CLICredentialErrUnsupported:
		default:
			return fmt.Errorf("protocol: cli.credential.ack 拒绝时 error=%q 不在封闭集合内", f.Error)
		}
	}
	return nil
}
