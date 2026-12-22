package clicredential

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/protocol"
)

const testSecret = "ant_sa_test_secret_8f3a2c"

func activeFrame(version int64, secret string) *protocol.CLICredentialFrame {
	return &protocol.CLICredentialFrame{
		Type:       protocol.FrameCLICredential,
		State:      protocol.CLICredentialStateActive,
		Version:    version,
		Credential: secret,
		APIBaseURL: "https://hub.example",
		Account: protocol.CLICredentialAccount{
			ID: "nsa_1", Name: "default", NodeID: "node_1", NodeName: "node-a",
		},
	}
}

func revokedFrame(version int64, reason string) *protocol.CLICredentialFrame {
	return &protocol.CLICredentialFrame{
		Type:       protocol.FrameCLICredential,
		State:      protocol.CLICredentialStateRevoked,
		Version:    version,
		APIBaseURL: "https://hub.example",
		Account: protocol.CLICredentialAccount{
			ID: "nsa_1", Name: "default", NodeID: "node_1", NodeName: "node-a",
		},
		Reason: reason,
	}
}

type logBuf struct {
	lines []string
}

func (l *logBuf) logf(format string, args ...any) {
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *logBuf) text() string { return strings.Join(l.lines, "\n") }

func readStored(t *testing.T, path string) Credential {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	var cred Credential
	if err := json.Unmarshal(data, &cred); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	return cred
}

func assertMode0600(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("credential file mode = %04o, want 0600", info.Mode().Perm())
	}
}

func assertNoAtomicResidual(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".atomic-") {
			t.Fatalf("leftover atomic temp file: %s", entry.Name())
		}
	}
}

func TestOpenMissingStartsInactiveWithoutLog(t *testing.T) {
	dir := t.TempDir()
	var logs logBuf
	m := Open(filepath.Join(dir, "cli-credential.json"), logs.logf)
	if m.haveActive {
		t.Fatal("missing file must start with no active credential")
	}
	if strings.TrimSpace(logs.text()) != "" {
		t.Fatalf("missing file is normal startup, got logs: %s", logs.text())
	}
}

func TestHandleActivePersists0600ReloadsAndRejectsConflicts(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cli-credential.json")
	var logs logBuf
	m := Open(path, logs.logf)

	ack := m.Handle(activeFrame(1, testSecret))
	if ack == nil || !ack.Accepted || ack.Version != 1 || ack.State != protocol.CLICredentialStateActive || ack.Error != "" {
		t.Fatalf("ack = %+v", ack)
	}
	if err := protocol.ValidateCLICredentialAck(ack); err != nil {
		t.Fatalf("ack invalid: %v", err)
	}
	if strings.Contains(logs.text(), testSecret) {
		t.Fatalf("logs leaked credential: %s", logs.text())
	}
	assertMode0600(t, path)
	assertNoAtomicResidual(t, dir)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if fields["apiBaseUrl"] != "https://hub.example" || fields["credential"] != testSecret || fields["version"].(float64) != 1 {
		t.Fatalf("stored fields = %v", fields)
	}
	account, ok := fields["account"].(map[string]any)
	if !ok || account["id"] != "nsa_1" || account["name"] != "default" || account["nodeId"] != "node_1" || account["nodeName"] != "node-a" {
		t.Fatalf("stored account = %v", fields["account"])
	}

	reloaded := Open(path, logs.logf)
	if !reloaded.haveActive || reloaded.active.Version != 1 || reloaded.active.Credential != testSecret ||
		reloaded.active.APIBaseURL != "https://hub.example" || reloaded.active.Account.NodeName != "node-a" {
		t.Fatalf("reloaded credential = %+v active=%v", reloaded.active, reloaded.haveActive)
	}

	if ack := reloaded.Handle(activeFrame(1, testSecret)); ack == nil || !ack.Accepted {
		t.Fatalf("same version same payload must be idempotent: %+v", ack)
	}
	if ack := reloaded.Handle(activeFrame(1, "ant_sa_other")); ack == nil || ack.Accepted || ack.Error != protocol.CLICredentialErrVersion {
		t.Fatalf("same version different secret ack = %+v", ack)
	}
	if got := readStored(t, path); got.Credential != testSecret || got.Version != 1 {
		t.Fatalf("conflicting same-version frame rewrote file: %+v", got)
	}
	if ack := reloaded.Handle(activeFrame(0, "ant_sa_zero")); ack != nil {
		t.Fatalf("invalid version must not be acknowledged: %+v", ack)
	}
	if got := readStored(t, path); got.Credential != testSecret || got.Version != 1 {
		t.Fatalf("invalid frame changed file: %+v", got)
	}

	const secret2 = "ant_sa_rotated_secret_44d1"
	if ack := reloaded.Handle(activeFrame(2, secret2)); ack == nil || !ack.Accepted || ack.Version != 2 {
		t.Fatalf("rotation ack = %+v", ack)
	}
	assertMode0600(t, path)
	assertNoAtomicResidual(t, dir)
	if got := readStored(t, path); got.Version != 2 || got.Credential != secret2 {
		t.Fatalf("rotated file = %+v", got)
	}
	if ack := reloaded.Handle(activeFrame(1, testSecret)); ack == nil || ack.Accepted || ack.Error != protocol.CLICredentialErrVersion {
		t.Fatalf("stale version ack = %+v", ack)
	}
	if got := readStored(t, path); got.Version != 2 || got.Credential != secret2 {
		t.Fatalf("stale frame rewrote file: %+v", got)
	}
	if strings.Contains(logs.text(), testSecret) || strings.Contains(logs.text(), secret2) {
		t.Fatalf("logs leaked credential: %s", logs.text())
	}
}

func TestHandleRevokedDeletesAndEnforcesVersionOrdering(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cli-credential.json")
	var logs logBuf
	m := Open(path, logs.logf)
	if ack := m.Handle(activeFrame(2, testSecret)); ack == nil || !ack.Accepted {
		t.Fatalf("active ack = %+v", ack)
	}
	if ack := m.Handle(revokedFrame(1, protocol.CLICredentialRevokeRevoked)); ack == nil || ack.Accepted || ack.Error != protocol.CLICredentialErrVersion {
		t.Fatalf("stale revoke ack = %+v", ack)
	}
	if got := readStored(t, path); got.Version != 2 || got.Credential != testSecret {
		t.Fatalf("stale revoke deleted credential: %+v", got)
	}
	ack := m.Handle(revokedFrame(2, protocol.CLICredentialRevokeDisabled))
	if ack == nil || !ack.Accepted || ack.Version != 2 || ack.State != protocol.CLICredentialStateRevoked {
		t.Fatalf("revoke ack = %+v", ack)
	}
	if err := protocol.ValidateCLICredentialAck(ack); err != nil {
		t.Fatalf("revoke ack invalid: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("revoked credential file must be removed: %v", err)
	}
	if ack := m.Handle(revokedFrame(2, protocol.CLICredentialRevokeDeleted)); ack == nil || !ack.Accepted {
		t.Fatalf("repeat revoke must be idempotent: %+v", ack)
	}
	if ack := m.Handle(activeFrame(2, testSecret)); ack == nil || ack.Accepted || ack.Error != protocol.CLICredentialErrVersion {
		t.Fatalf("active at revoked version must be rejected: %+v", ack)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("rejected active must not recreate file: %v", err)
	}
	const secret3 = "ant_sa_reissued_secret_7b2c"
	if ack := m.Handle(activeFrame(3, secret3)); ack == nil || !ack.Accepted {
		t.Fatalf("active after revoke with higher version ack = %+v", ack)
	}
	if got := readStored(t, path); got.Version != 3 || got.Credential != secret3 {
		t.Fatalf("reissued file = %+v", got)
	}
	if strings.Contains(logs.text(), testSecret) || strings.Contains(logs.text(), secret3) {
		t.Fatalf("logs leaked credential: %s", logs.text())
	}
}

func TestPersistFailureKeepsStateAndCanRetry(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "missing")
	path := filepath.Join(parent, "cli-credential.json")
	var logs logBuf
	m := Open(path, logs.logf)
	ack := m.Handle(activeFrame(1, testSecret))
	if ack == nil || ack.Accepted || ack.Error != protocol.CLICredentialErrPersistFailed {
		t.Fatalf("persist failure ack = %+v", ack)
	}
	if m.haveActive {
		t.Fatal("failed persist must not activate credential in memory")
	}
	if strings.Contains(logs.text(), testSecret) {
		t.Fatalf("logs leaked credential: %s", logs.text())
	}
	if err := os.MkdirAll(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	if ack := m.Handle(activeFrame(1, testSecret)); ack == nil || !ack.Accepted {
		t.Fatalf("retry after directory creation ack = %+v", ack)
	}
	assertMode0600(t, path)

	dirPath := t.TempDir()
	target := filepath.Join(dirPath, "cli-credential.json")
	m2 := Open(target, logs.logf)
	if ack := m2.Handle(activeFrame(1, testSecret)); ack == nil || !ack.Accepted {
		t.Fatalf("seed ack = %+v", ack)
	}
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "block"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	const secret2 = "ant_sa_rotation_fail_secret"
	if ack := m2.Handle(activeFrame(2, secret2)); ack == nil || ack.Accepted || ack.Error != protocol.CLICredentialErrPersistFailed {
		t.Fatalf("rotation persist failure ack = %+v", ack)
	}
	if !m2.haveActive || m2.active.Version != 1 || m2.active.Credential != testSecret {
		t.Fatalf("failed rotation mutated in-memory credential: %+v", m2.active)
	}
	assertNoAtomicResidual(t, dirPath)
	if err := os.RemoveAll(target); err != nil {
		t.Fatal(err)
	}
	if ack := m2.Handle(activeFrame(2, secret2)); ack == nil || !ack.Accepted {
		t.Fatalf("rotation retry ack = %+v", ack)
	}
	if got := readStored(t, target); got.Version != 2 || got.Credential != secret2 {
		t.Fatalf("rotated credential = %+v", got)
	}
}

func TestRevokeCleanupFailureReportsPersistFailedAndRetries(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cli-credential.json")
	var logs logBuf
	m := Open(path, logs.logf)
	if ack := m.Handle(activeFrame(1, testSecret)); ack == nil || !ack.Accepted {
		t.Fatalf("seed ack = %+v", ack)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "block"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	ack := m.Handle(revokedFrame(1, protocol.CLICredentialRevokeDisabled))
	if ack == nil || ack.Accepted || ack.Error != protocol.CLICredentialErrPersistFailed {
		t.Fatalf("cleanup failure ack = %+v", ack)
	}
	if m.haveActive {
		t.Fatal("failed revoke cleanup must still stop using the old credential")
	}
	if ack := m.Handle(activeFrame(1, testSecret)); ack == nil || ack.Accepted || ack.Error != protocol.CLICredentialErrVersion {
		t.Fatalf("old active after revoke failure ack = %+v", ack)
	}
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	if ack := m.Handle(revokedFrame(1, protocol.CLICredentialRevokeDisabled)); ack == nil || !ack.Accepted {
		t.Fatalf("revoke retry ack = %+v", ack)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("file must stay removed: %v", err)
	}
	if strings.Contains(logs.text(), testSecret) {
		t.Fatalf("logs leaked credential: %s", logs.text())
	}
}

func TestOpenRejectsCorruptInsecureAndNonRegularFilesFailSafe(t *testing.T) {
	validBody := `{"version":1,"apiBaseUrl":"https://hub.example","credential":"` + testSecret + `","account":{"id":"nsa_1","name":"default","nodeId":"node_1","nodeName":"node-a"}}` + "\n"
	cases := []struct {
		name       string
		setup      func(t *testing.T, dir string) string
		canRecover bool
	}{
		{"corrupt-json", func(t *testing.T, dir string) string {
			path := filepath.Join(dir, "cli-credential.json")
			if err := os.WriteFile(path, []byte(`{"credential":"`+testSecret), 0o600); err != nil {
				t.Fatal(err)
			}
			return path
		}, true},
		{"missing-fields", func(t *testing.T, dir string) string {
			path := filepath.Join(dir, "cli-credential.json")
			if err := os.WriteFile(path, []byte(`{"version":1,"credential":"`+testSecret+`"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			return path
		}, true},
		{"wide-mode", func(t *testing.T, dir string) string {
			path := filepath.Join(dir, "cli-credential.json")
			if err := os.WriteFile(path, []byte(validBody), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, 0o644); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0o644 {
				t.Fatalf("wide-mode fixture mode = %04o, want 0644", info.Mode().Perm())
			}
			return path
		}, true},
		{"symlink", func(t *testing.T, dir string) string {
			realPath := filepath.Join(dir, "real.json")
			if err := os.WriteFile(realPath, []byte(validBody), 0o600); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "cli-credential.json")
			if err := os.Symlink(realPath, path); err != nil {
				t.Fatal(err)
			}
			return path
		}, true},
		{"directory", func(t *testing.T, dir string) string {
			path := filepath.Join(dir, "cli-credential.json")
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
			return path
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := tc.setup(t, dir)
			var logs logBuf
			m := Open(path, logs.logf)
			if m.haveActive {
				t.Fatal("unusable credential file must not become active")
			}
			if !strings.Contains(logs.text(), "不可用") {
				t.Fatalf("expected warning for unusable file, got %q", logs.text())
			}
			if strings.Contains(logs.text(), testSecret) {
				t.Fatalf("logs leaked credential: %s", logs.text())
			}
			const fresh = "ant_sa_fresh_secret_c1d9"
			ack := m.Handle(activeFrame(1, fresh))
			if tc.canRecover {
				if ack == nil || !ack.Accepted {
					t.Fatalf("valid hub frame should recover unusable file: %+v", ack)
				}
				assertMode0600(t, path)
				if got := readStored(t, path); got.Credential != fresh || got.Version != 1 {
					t.Fatalf("recovered file = %+v", got)
				}
				return
			}
			if ack == nil || ack.Accepted || ack.Error != protocol.CLICredentialErrPersistFailed {
				t.Fatalf("unwritable credential path must fail persist: %+v", ack)
			}
			if m.haveActive {
				t.Fatal("failed persist must not activate credential")
			}
		})
	}
}

func TestHandleInvalidFramesNeverAckOrMutate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cli-credential.json")
	var logs logBuf
	m := Open(path, logs.logf)
	if ack := m.Handle(activeFrame(1, testSecret)); ack == nil || !ack.Accepted {
		t.Fatalf("seed ack = %+v", ack)
	}
	badSecret := "ant_sa_bad_secret_never_log"
	bad := []*protocol.CLICredentialFrame{
		nil,
		{Type: protocol.FrameCLICredentialAck, State: protocol.CLICredentialStateActive, Version: 2, Credential: badSecret, APIBaseURL: "https://hub.example", Account: activeFrame(2, badSecret).Account},
		{Type: protocol.FrameCLICredential, State: protocol.CLICredentialStateActive, Version: 2, APIBaseURL: "https://hub.example", Account: activeFrame(2, badSecret).Account},
		{Type: protocol.FrameCLICredential, State: "pending", Version: 2, Credential: badSecret, APIBaseURL: "https://hub.example", Account: activeFrame(2, badSecret).Account},
		{Type: protocol.FrameCLICredential, State: protocol.CLICredentialStateActive, Version: 2, Credential: badSecret, APIBaseURL: "https://hub.example", Reason: protocol.CLICredentialRevokeDisabled, Account: activeFrame(2, badSecret).Account},
		{Type: protocol.FrameCLICredential, State: protocol.CLICredentialStateRevoked, Version: 2, Credential: badSecret, APIBaseURL: "https://hub.example", Account: activeFrame(2, badSecret).Account, Reason: protocol.CLICredentialRevokeDisabled},
		{Type: protocol.FrameCLICredential, State: protocol.CLICredentialStateRevoked, Version: 2, APIBaseURL: "https://hub.example", Account: activeFrame(2, badSecret).Account, Reason: "bogus"},
	}
	for i, frame := range bad {
		if ack := m.Handle(frame); ack != nil {
			t.Fatalf("invalid frame %d must not be acknowledged: %+v", i, ack)
		}
	}
	if got := readStored(t, path); got.Version != 1 || got.Credential != testSecret {
		t.Fatalf("invalid frame changed file: %+v", got)
	}
	if strings.Contains(logs.text(), badSecret) || strings.Contains(logs.text(), testSecret) {
		t.Fatalf("logs leaked credential: %s", logs.text())
	}
}

func TestHandleAuthRejectedRemovesCredentialAndResetsState(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cli-credential.json")
	var logs logBuf
	m := Open(path, logs.logf)
	if ack := m.Handle(activeFrame(2, testSecret)); ack == nil || !ack.Accepted {
		t.Fatalf("seed ack = %+v", ack)
	}
	m.HandleAuthRejected()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("auth rejection must remove credential file: %v", err)
	}
	if m.haveActive || m.haveRevoked {
		t.Fatal("auth rejection must reset credential state")
	}
	const secret2 = "ant_sa_after_reauth"
	if ack := m.Handle(activeFrame(2, secret2)); ack == nil || !ack.Accepted {
		t.Fatalf("same version after identity rejection should be accepted again: %+v", ack)
	}
	corruptPath := filepath.Join(t.TempDir(), "cli-credential.json")
	if err := os.WriteFile(corruptPath, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	m2 := Open(corruptPath, logs.logf)
	m2.HandleAuthRejected()
	if _, err := os.Stat(corruptPath); !os.IsNotExist(err) {
		t.Fatalf("auth rejection must remove corrupt credential file: %v", err)
	}
	if strings.Contains(logs.text(), testSecret) || strings.Contains(logs.text(), secret2) {
		t.Fatalf("logs leaked credential: %s", logs.text())
	}
}
