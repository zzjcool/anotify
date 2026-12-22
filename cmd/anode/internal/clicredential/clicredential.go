// Package clicredential persists the node CLI ServiceAccount credential delivered over the hub stream.
package clicredential

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"

	"github.com/zzjcool/anotify/cmd/anode/internal/atomicfile"
	"github.com/zzjcool/anotify/internal/protocol"
)

const DefaultFileName = "cli-credential.json"

type Credential struct {
	Version    int64                         `json:"version"`
	APIBaseURL string                        `json:"apiBaseUrl"`
	Credential string                        `json:"credential"`
	Account    protocol.CLICredentialAccount `json:"account"`
}

type Manager struct {
	mu             sync.Mutex
	path           string
	logf           func(format string, args ...any)
	active         Credential
	haveActive     bool
	revokedVersion int64
	haveRevoked    bool
}

func Open(path string, logf func(format string, args ...any)) *Manager {
	m := &Manager{path: path, logf: logf}
	cred, err := loadCredential(path)
	if err == nil {
		m.active = cred
		m.haveActive = true
		return m
	}
	if !errors.Is(err, os.ErrNotExist) {
		m.log("cli credential: 本地凭据不可用（%s）: %v", path, err)
	}
	return m
}

func (m *Manager) Path() string {
	return m.path
}

func (m *Manager) ActiveAPIBaseURL() (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.haveActive {
		return "", false
	}
	return m.active.APIBaseURL, true
}

func (m *Manager) Handle(frame *protocol.CLICredentialFrame) *protocol.CLICredentialAckFrame {
	if err := protocol.ValidateCLICredential(frame); err != nil {
		m.log("cli credential: 拒绝非法帧: %v", err)
		return nil
	}
	switch frame.State {
	case protocol.CLICredentialStateActive:
		return m.handleActive(frame)
	case protocol.CLICredentialStateRevoked:
		return m.handleRevoked(frame)
	default:
		return nil
	}
}

func (m *Manager) HandleAuthRejected() {
	m.mu.Lock()
	defer m.mu.Unlock()
	err := m.remove()
	m.active = Credential{}
	m.haveActive = false
	m.haveRevoked = false
	m.revokedVersion = 0
	if err != nil {
		m.log("cli credential: 身份被拒后清理本地凭据失败: %v", err)
	}
}

func (m *Manager) handleActive(frame *protocol.CLICredentialFrame) *protocol.CLICredentialAckFrame {
	m.mu.Lock()
	defer m.mu.Unlock()
	next := Credential{
		Version:    frame.Version,
		APIBaseURL: frame.APIBaseURL,
		Credential: frame.Credential,
		Account:    frame.Account,
	}
	if m.haveActive {
		switch {
		case next.Version < m.active.Version:
			return rejectCLICredential(frame, protocol.CLICredentialErrVersion)
		case next.Version == m.active.Version:
			if next.APIBaseURL != m.active.APIBaseURL || next.Credential != m.active.Credential || next.Account != m.active.Account {
				return rejectCLICredential(frame, protocol.CLICredentialErrVersion)
			}
		}
	} else if m.haveRevoked && next.Version <= m.revokedVersion {
		return rejectCLICredential(frame, protocol.CLICredentialErrVersion)
	}
	if err := m.save(next); err != nil {
		m.log("cli credential: 落盘失败: %v", err)
		return rejectCLICredential(frame, protocol.CLICredentialErrPersistFailed)
	}
	m.active = next
	m.haveActive = true
	m.haveRevoked = false
	m.revokedVersion = 0
	return acceptCLICredential(frame)
}

func (m *Manager) handleRevoked(frame *protocol.CLICredentialFrame) *protocol.CLICredentialAckFrame {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.haveActive {
		if frame.Version < m.active.Version {
			return rejectCLICredential(frame, protocol.CLICredentialErrVersion)
		}
	} else if m.haveRevoked && frame.Version < m.revokedVersion {
		return rejectCLICredential(frame, protocol.CLICredentialErrVersion)
	}
	err := m.remove()
	m.active = Credential{}
	m.haveActive = false
	if frame.Version > m.revokedVersion {
		m.revokedVersion = frame.Version
	}
	m.haveRevoked = true
	if err != nil {
		m.log("cli credential: 清理本地凭据失败: %v", err)
		return rejectCLICredential(frame, protocol.CLICredentialErrPersistFailed)
	}
	return acceptCLICredential(frame)
}

func (m *Manager) save(cred Credential) error {
	data, err := json.Marshal(cred)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return atomicfile.Write(m.path, data, 0o600, atomicfile.Options{DirSync: true})
}

func (m *Manager) remove() error {
	if err := os.Remove(m.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (m *Manager) log(format string, args ...any) {
	if m.logf != nil {
		m.logf(format, args...)
	}
}

func acceptCLICredential(frame *protocol.CLICredentialFrame) *protocol.CLICredentialAckFrame {
	return &protocol.CLICredentialAckFrame{
		Type:     protocol.FrameCLICredentialAck,
		Version:  frame.Version,
		State:    frame.State,
		Accepted: true,
	}
}

func rejectCLICredential(frame *protocol.CLICredentialFrame, code string) *protocol.CLICredentialAckFrame {
	return &protocol.CLICredentialAckFrame{
		Type:     protocol.FrameCLICredentialAck,
		Version:  frame.Version,
		State:    frame.State,
		Accepted: false,
		Error:    code,
	}
}

func loadCredential(path string) (Credential, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return Credential{}, err
	}
	if !info.Mode().IsRegular() {
		return Credential{}, errors.New("不是普通文件")
	}
	if info.Mode().Perm() != 0o600 {
		return Credential{}, fmt.Errorf("权限 %04o 不是 0600", info.Mode().Perm())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Credential{}, err
	}
	var cred Credential
	if err := json.Unmarshal(data, &cred); err != nil {
		return Credential{}, errors.New("解析失败")
	}
	if err := validateCredential(cred); err != nil {
		return Credential{}, err
	}
	return cred, nil
}

func validateCredential(cred Credential) error {
	return protocol.ValidateCLICredential(&protocol.CLICredentialFrame{
		Type:       protocol.FrameCLICredential,
		State:      protocol.CLICredentialStateActive,
		Version:    cred.Version,
		Credential: cred.Credential,
		APIBaseURL: cred.APIBaseURL,
		Account:    cred.Account,
	})
}
