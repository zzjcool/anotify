package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/zzjcool/anotify/cmd/anode/internal/capability"
	"github.com/zzjcool/anotify/cmd/anode/internal/config"
	"github.com/zzjcool/anotify/cmd/anode/internal/hub"
	"github.com/zzjcool/anotify/internal/artifact"
	"github.com/zzjcool/anotify/internal/protocol"
)

type appSyncLog struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *appSyncLog) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.b.WriteString(fmt.Sprintf(format, args...))
	l.b.WriteByte('\n')
}

func (l *appSyncLog) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func cliCredAcceptWS(w http.ResponseWriter, r *http.Request) *websocket.Conn {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return nil
	}
	return conn
}

func cliCredActive(version int64, secret string) *protocol.CLICredentialFrame {
	return &protocol.CLICredentialFrame{
		Type: protocol.FrameCLICredential, State: protocol.CLICredentialStateActive,
		Version: version, Credential: secret, APIBaseURL: "https://hub.example",
		Account: protocol.CLICredentialAccount{ID: "nsa_1", Name: "default", NodeID: "node_1", NodeName: "node-a"},
	}
}

func cliCredRevoked(version int64, reason string) *protocol.CLICredentialFrame {
	return &protocol.CLICredentialFrame{
		Type: protocol.FrameCLICredential, State: protocol.CLICredentialStateRevoked,
		Version: version, APIBaseURL: "https://hub.example", Reason: reason,
		Account: protocol.CLICredentialAccount{ID: "nsa_1", Name: "default", NodeID: "node_1", NodeName: "node-a"},
	}
}

func cliCredWelcome() *protocol.WelcomeFrame {
	return &protocol.WelcomeFrame{
		Type: protocol.FrameWelcome, ConfigRevision: "rev-1",
		NodeLimits: protocol.Limits{Total: 1}, Namespaces: []string{"*"},
	}
}

func readCLICredAck(ctx context.Context, conn *websocket.Conn) (*protocol.CLICredentialAckFrame, error) {
	for {
		frame, err := readFrame(ctx, conn)
		if err != nil {
			return nil, err
		}
		if ack, ok := frame.(*protocol.CLICredentialAckFrame); ok {
			return ack, nil
		}
	}
}

func readCLICredStored(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", path, err)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("Unmarshal(%s): %v", path, err)
	}
	return out
}

func assertCLICredFile(t *testing.T, path string, version int64, secret string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat(%s): %v", path, err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode(%s) = %04o, want 0600", path, info.Mode().Perm())
	}
	fields := readCLICredStored(t, path)
	if fields["credential"] != secret || fields["version"].(float64) != float64(version) || fields["apiBaseUrl"] != "https://hub.example" {
		t.Fatalf("stored credential = %v, want version=%d secret=%s", fields, version, secret)
	}
	account, ok := fields["account"].(map[string]any)
	if !ok || account["id"] != "nsa_1" || account["name"] != "default" || account["nodeId"] != "node_1" || account["nodeName"] != "node-a" {
		t.Fatalf("stored account = %v", fields["account"])
	}
}

func TestNodeCLICredentialLifecycleOverHub(t *testing.T) {
	const secret1 = "ant_sa_lifecycle_v1"
	const secret2 = "ant_sa_lifecycle_v2"
	const secret3 = "ant_sa_lifecycle_v3"
	hellos := make(chan protocol.HelloFrame, 4)
	acks := make(chan *protocol.CLICredentialAckFrame, 8)
	errCh := make(chan error, 8)
	proceed := make(chan struct{}, 8)
	var connCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != hub.StreamPath {
			http.NotFound(w, r)
			return
		}
		conn := cliCredAcceptWS(w, r)
		if conn == nil {
			return
		}
		defer conn.CloseNow()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		frame, err := readFrame(ctx, conn)
		if err != nil {
			return
		}
		hello, ok := frame.(*protocol.HelloFrame)
		if !ok {
			errCh <- fmt.Errorf("first frame = %T, want hello", frame)
			return
		}
		hellos <- *hello
		if err := writeFrame(ctx, conn, cliCredWelcome()); err != nil {
			errCh <- err
			return
		}
		idx := connCount.Add(1)
		readAck := func(version int64, state string, accepted bool, code string) bool {
			ack, err := readCLICredAck(ctx, conn)
			if err != nil {
				errCh <- err
				return false
			}
			acks <- ack
			if ack.Version != version || ack.State != state || ack.Accepted != accepted || ack.Error != code {
				errCh <- fmt.Errorf("ack = %+v, want version=%d state=%s accepted=%v code=%q", ack, version, state, accepted, code)
				return false
			}
			return true
		}
		send := func(f any) bool {
			if err := writeFrame(ctx, conn, f); err != nil {
				errCh <- err
				return false
			}
			return true
		}
		waitProceed := func() bool {
			select {
			case <-proceed:
				return true
			case <-ctx.Done():
				return false
			}
		}
		switch idx {
		case 1:
			if !send(cliCredActive(1, secret1)) || !readAck(1, protocol.CLICredentialStateActive, true, "") || !waitProceed() {
				return
			}
			if !send(cliCredActive(2, secret2)) || !readAck(2, protocol.CLICredentialStateActive, true, "") || !waitProceed() {
				return
			}
		case 2:
			if !send(cliCredActive(2, secret2)) || !readAck(2, protocol.CLICredentialStateActive, true, "") || !waitProceed() {
				return
			}
			if !send(cliCredRevoked(2, protocol.CLICredentialRevokeDisabled)) ||
				!readAck(2, protocol.CLICredentialStateRevoked, true, "") || !waitProceed() {
				return
			}
			if !send(cliCredActive(3, secret3)) || !readAck(3, protocol.CLICredentialStateActive, true, "") {
				return
			}
			for {
				if _, err := readFrame(ctx, conn); err != nil {
					return
				}
			}
		default:
			errCh <- fmt.Errorf("unexpected connection %d", idx)
		}
	}))
	t.Cleanup(srv.Close)

	cfg, err := config.Parse([]byte("name: node-a\nserver: " + wsURL(srv.URL) + "\ntoken: node-token\nnamespaces: [default]\n"))
	if err != nil {
		t.Fatalf("config.Parse: %v", err)
	}
	dataDir := t.TempDir()
	var logs appSyncLog
	nodeApp, err := Assemble(Options{Config: cfg, DataDir: dataDir, Version: "test", Commit: "c0ffee", Logf: logs.logf})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	t.Cleanup(func() {
		_ = nodeApp.listener.Close()
		_ = nodeApp.httpSrv.Close()
	})
	credPath := filepath.Join(dataDir, "cli-credential.json")
	ctx, cancel := context.WithCancel(t.Context())
	runDone := make(chan struct{})
	var runErr error
	go func() {
		runErr = nodeApp.Run(ctx)
		close(runDone)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-runDone:
		case <-time.After(testTimeout):
			t.Error("App.Run 未退出")
		}
	})

	expectHello := func() {
		t.Helper()
		select {
		case hello := <-hellos:
			if !protocol.HasProtocolFeature(hello.ProtocolFeatures, protocol.FeatureCLICredential) {
				t.Fatalf("hello 未声明 %q: %v", protocol.FeatureCLICredential, hello.ProtocolFeatures)
			}
		case err := <-errCh:
			t.Fatalf("hub error: %v", err)
		case <-time.After(testTimeout):
			t.Fatal("未收到 hello")
		}
	}
	expectAck := func(version int64, state string, accepted bool, code string) {
		t.Helper()
		select {
		case ack := <-acks:
			if ack.Version != version || ack.State != state || ack.Accepted != accepted || ack.Error != code {
				t.Fatalf("ack = %+v, want version=%d state=%s accepted=%v code=%q", ack, version, state, accepted, code)
			}
			if err := protocol.ValidateCLICredentialAck(ack); err != nil {
				t.Fatalf("ack invalid: %v", err)
			}
		case err := <-errCh:
			t.Fatalf("hub error: %v", err)
		case <-time.After(testTimeout):
			t.Fatalf("未收到 ack version=%d state=%s", version, state)
		}
	}

	expectHello()
	expectAck(1, protocol.CLICredentialStateActive, true, "")
	assertCLICredFile(t, credPath, 1, secret1)
	proceed <- struct{}{}
	expectAck(2, protocol.CLICredentialStateActive, true, "")
	assertCLICredFile(t, credPath, 2, secret2)
	proceed <- struct{}{}
	expectHello()
	expectAck(2, protocol.CLICredentialStateActive, true, "")
	assertCLICredFile(t, credPath, 2, secret2)
	proceed <- struct{}{}
	expectAck(2, protocol.CLICredentialStateRevoked, true, "")
	if _, err := os.Stat(credPath); !os.IsNotExist(err) {
		t.Fatalf("revoked credential file must be deleted: %v", err)
	}
	proceed <- struct{}{}
	expectAck(3, protocol.CLICredentialStateActive, true, "")
	assertCLICredFile(t, credPath, 3, secret3)
	select {
	case err := <-errCh:
		t.Fatalf("hub error: %v", err)
	default:
	}
	for _, secret := range []string{secret1, secret2, secret3} {
		if strings.Contains(logs.text(), secret) {
			t.Fatalf("logs leaked %q: %s", secret, logs.text())
		}
	}
	cancel()
	select {
	case <-runDone:
		if runErr != nil && !errors.Is(runErr, context.Canceled) {
			t.Fatalf("App.Run = %v", runErr)
		}
	case <-time.After(testTimeout):
		t.Fatal("App.Run 未退出")
	}
}

func TestNodeCLICredentialConfiguredPathLoadsAndRotates(t *testing.T) {
	const storedSecret = "ant_sa_existing_v1"
	const conflicting = "ant_sa_conflict_v1"
	const rotatedSecret = "ant_sa_rotated_v2"
	customPath := filepath.Join(t.TempDir(), "custom-credential.json")
	existing := map[string]any{
		"version":    1,
		"apiBaseUrl": "https://hub.example",
		"credential": storedSecret,
		"account": map[string]any{
			"id": "nsa_1", "name": "default", "nodeId": "node_1", "nodeName": "node-a",
		},
	}
	raw, err := json.Marshal(existing)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(customPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	acks := make(chan *protocol.CLICredentialAckFrame, 4)
	errCh := make(chan error, 4)
	proceed := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != hub.StreamPath {
			http.NotFound(w, r)
			return
		}
		conn := cliCredAcceptWS(w, r)
		if conn == nil {
			return
		}
		defer conn.CloseNow()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if _, err := readFrame(ctx, conn); err != nil {
			return
		}
		if err := writeFrame(ctx, conn, cliCredWelcome()); err != nil {
			errCh <- err
			return
		}
		if err := writeFrame(ctx, conn, cliCredActive(1, conflicting)); err != nil {
			errCh <- err
			return
		}
		ack, err := readCLICredAck(ctx, conn)
		if err != nil {
			errCh <- err
			return
		}
		acks <- ack
		select {
		case <-proceed:
		case <-ctx.Done():
			return
		}
		if err := writeFrame(ctx, conn, cliCredActive(2, rotatedSecret)); err != nil {
			errCh <- err
			return
		}
		ack, err = readCLICredAck(ctx, conn)
		if err != nil {
			errCh <- err
			return
		}
		acks <- ack
		for {
			if _, err := readFrame(ctx, conn); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)

	cfg, err := config.Parse([]byte("name: node-a\nserver: " + wsURL(srv.URL) + "\ntoken: node-token\nnamespaces: [default]\ncliCredentialFile: " + customPath + "\n"))
	if err != nil {
		t.Fatalf("config.Parse: %v", err)
	}
	dataDir := t.TempDir()
	var logs appSyncLog
	nodeApp, err := Assemble(Options{Config: cfg, DataDir: dataDir, Version: "test", Commit: "c0ffee", Logf: logs.logf})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	t.Cleanup(func() {
		_ = nodeApp.listener.Close()
		_ = nodeApp.httpSrv.Close()
	})
	ctx, cancel := context.WithCancel(t.Context())
	runDone := make(chan struct{})
	go func() {
		_ = nodeApp.Run(ctx)
		close(runDone)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-runDone:
		case <-time.After(testTimeout):
			t.Error("App.Run 未退出")
		}
	})

	select {
	case ack := <-acks:
		if ack.Version != 1 || ack.State != protocol.CLICredentialStateActive || ack.Accepted || ack.Error != protocol.CLICredentialErrVersion {
			t.Fatalf("conflicting version ack = %+v", ack)
		}
	case err := <-errCh:
		t.Fatalf("hub error: %v", err)
	case <-time.After(testTimeout):
		t.Fatal("未收到冲突 ack")
	}
	if fields := readCLICredStored(t, customPath); fields["credential"] != storedSecret || fields["version"].(float64) != 1 {
		t.Fatalf("conflicting frame overwrote loaded credential: %v", fields)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "cli-credential.json")); !os.IsNotExist(err) {
		t.Fatalf("configured path must not write default path: %v", err)
	}
	close(proceed)
	select {
	case ack := <-acks:
		if ack.Version != 2 || ack.State != protocol.CLICredentialStateActive || !ack.Accepted || ack.Error != "" {
			t.Fatalf("rotation ack = %+v", ack)
		}
	case err := <-errCh:
		t.Fatalf("hub error: %v", err)
	case <-time.After(testTimeout):
		t.Fatal("未收到轮换 ack")
	}
	assertCLICredFile(t, customPath, 2, rotatedSecret)
	if _, err := os.Stat(filepath.Join(dataDir, "cli-credential.json")); !os.IsNotExist(err) {
		t.Fatalf("rotation must not write default path: %v", err)
	}
	if strings.Contains(logs.text(), storedSecret) || strings.Contains(logs.text(), conflicting) || strings.Contains(logs.text(), rotatedSecret) {
		t.Fatalf("logs leaked credential: %s", logs.text())
	}
	cancel()
	select {
	case <-runDone:
	case <-time.After(testTimeout):
		t.Fatal("App.Run 未退出")
	}
}

func TestNodeCLICredentialClearedOnAuthRejectedAndKeptOffline(t *testing.T) {
	cfgFor := func(t *testing.T, server string) *config.Config {
		t.Helper()
		cfg, err := config.Parse([]byte("name: node-a\nserver: " + server + "\ntoken: bad-token\nnamespaces: [default]\n"))
		if err != nil {
			t.Fatalf("config.Parse: %v", err)
		}
		return cfg
	}
	writeCredential := func(t *testing.T, path string) {
		t.Helper()
		data := []byte(`{"version":1,"apiBaseUrl":"https://hub.example","credential":"ant_sa_auth_secret","account":{"id":"nsa_1","name":"default","nodeId":"node_1","nodeName":"node-a"}}` + "\n")
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("auth-rejected", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		}))
		t.Cleanup(srv.Close)
		dataDir := t.TempDir()
		credPath := filepath.Join(dataDir, "cli-credential.json")
		writeCredential(t, credPath)
		var logs appSyncLog
		nodeApp, err := Assemble(Options{Config: cfgFor(t, wsURL(srv.URL)), DataDir: dataDir, Version: "test", Commit: "c0ffee", Logf: logs.logf})
		if err != nil {
			t.Fatalf("Assemble: %v", err)
		}
		t.Cleanup(func() {
			_ = nodeApp.listener.Close()
			_ = nodeApp.httpSrv.Close()
		})
		ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
		defer cancel()
		err = nodeApp.Run(ctx)
		if !errors.Is(err, hub.ErrAuthRejected) {
			t.Fatalf("App.Run = %v, want ErrAuthRejected", err)
		}
		if _, err := os.Stat(credPath); !os.IsNotExist(err) {
			t.Fatalf("auth rejection must clear credential file: %v", err)
		}
		if strings.Contains(logs.text(), "ant_sa_auth_secret") {
			t.Fatalf("logs leaked credential: %s", logs.text())
		}
	})
	t.Run("welcome-close-1008", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn := cliCredAcceptWS(w, r)
			if conn == nil {
				return
			}
			defer conn.CloseNow()
			ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
			defer cancel()
			if _, err := readFrame(ctx, conn); err != nil {
				return
			}
			_ = conn.Close(websocket.StatusPolicyViolation, "rejected")
		}))
		t.Cleanup(srv.Close)
		dataDir := t.TempDir()
		credPath := filepath.Join(dataDir, "cli-credential.json")
		writeCredential(t, credPath)
		var logs appSyncLog
		nodeApp, err := Assemble(Options{Config: cfgFor(t, wsURL(srv.URL)), DataDir: dataDir, Version: "test", Commit: "c0ffee", Logf: logs.logf})
		if err != nil {
			t.Fatalf("Assemble: %v", err)
		}
		t.Cleanup(func() {
			_ = nodeApp.listener.Close()
			_ = nodeApp.httpSrv.Close()
		})
		ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
		defer cancel()
		err = nodeApp.Run(ctx)
		if !errors.Is(err, hub.ErrAuthRejected) {
			t.Fatalf("App.Run = %v, want ErrAuthRejected", err)
		}
		if _, err := os.Stat(credPath); !os.IsNotExist(err) {
			t.Fatalf("pre-welcome close 1008 must clear credential file: %v", err)
		}
		if strings.Contains(logs.text(), "ant_sa_auth_secret") {
			t.Fatalf("logs leaked credential: %s", logs.text())
		}
	})
	t.Run("offline-retained", func(t *testing.T) {
		dataDir := t.TempDir()
		credPath := filepath.Join(dataDir, "cli-credential.json")
		writeCredential(t, credPath)
		var logs appSyncLog
		nodeApp, err := Assemble(Options{Config: cfgFor(t, "ws://127.0.0.1:1"), DataDir: dataDir, Version: "test", Commit: "c0ffee", Logf: logs.logf})
		if err != nil {
			t.Fatalf("Assemble: %v", err)
		}
		t.Cleanup(func() {
			_ = nodeApp.listener.Close()
			_ = nodeApp.httpSrv.Close()
		})
		ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
		defer cancel()
		if err := nodeApp.Run(ctx); err != nil && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
			t.Fatalf("App.Run = %v", err)
		}
		fields := readCLICredStored(t, credPath)
		if fields["credential"] != "ant_sa_auth_secret" || fields["version"].(float64) != 1 {
			t.Fatalf("offline must retain credential: %v", fields)
		}
		if strings.Contains(logs.text(), "ant_sa_auth_secret") {
			t.Fatalf("logs leaked credential: %s", logs.text())
		}
	})
}

func TestNodeCLICredentialInjectsTaskEnvOverHub(t *testing.T) {
	const secret = "ant_sa_" + "env_fixture"
	const taskScript = `#!/bin/sh
printf '%s|%s\n' "${ANOTIFY_CLI_URL-__unset__}" "${ANOTIFY_CLI_CREDENTIAL_FILE-__unset__}"
`
	a := &artifact.Artifact{
		APIVersion: "anotify/v1",
		Kind:       "Capability",
		Metadata:   artifact.Metadata{Name: "echo", Version: 1},
		Spec: artifact.Spec{
			Params: json.RawMessage(`{}`),
			Next:   []string{},
			Run: artifact.Run{
				Entrypoint: "run.sh",
				Files:      map[string]string{"run.sh": taskScript},
			},
			Lifecycle:   artifact.Lifecycle{ResultTTLSec: intPtr(0)},
			Concurrency: artifact.Concurrency{MaxPerNode: intPtr(1)},
		},
	}
	if err := artifact.Validate(a); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	digest, err := artifact.Digest(a)
	if err != nil {
		t.Fatalf("Digest: %v", err)
	}
	dataDir := t.TempDir()
	cache := capability.NewCache(filepath.Join(dataDir, "capabilities"))
	if _, err := cache.Store(a, digest); err != nil {
		t.Fatalf("cache.Store: %v", err)
	}

	conns := make(chan *websocket.Conn, 2)
	handlerDone := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != hub.StreamPath {
			http.NotFound(w, r)
			return
		}
		conn := cliCredAcceptWS(w, r)
		if conn == nil {
			return
		}
		conns <- conn
		<-handlerDone
		_ = conn.Close(websocket.StatusNormalClosure, "done")
	}))
	t.Cleanup(func() {
		close(handlerDone)
		srv.Close()
	})
	cfg, err := config.Parse([]byte("name: node-a\nserver: " + wsURL(srv.URL) + "\ntoken: node-token\nnamespaces: [default]\n"))
	if err != nil {
		t.Fatalf("config.Parse: %v", err)
	}
	var logs appSyncLog
	nodeApp, err := Assemble(Options{Config: cfg, DataDir: dataDir, Version: "test", Commit: "c0ffee", Logf: logs.logf})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	t.Cleanup(func() {
		_ = nodeApp.listener.Close()
		_ = nodeApp.httpSrv.Close()
	})
	ctx, cancel := context.WithCancel(t.Context())
	runDone := make(chan struct{})
	go func() {
		_ = nodeApp.Run(ctx)
		close(runDone)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-runDone:
		case <-time.After(testTimeout):
			t.Error("App.Run 未退出")
		}
	})

	var conn *websocket.Conn
	select {
	case conn = <-conns:
	case <-time.After(testTimeout):
		t.Fatal("节点没有连上来")
	}
	frameCtx, stopFrames := context.WithTimeout(t.Context(), testTimeout)
	defer stopFrames()
	readUntil := func(pred func(any) bool) any {
		t.Helper()
		for {
			frame, err := readFrame(frameCtx, conn)
			if err != nil {
				t.Fatalf("readFrame: %v", err)
			}
			if pred(frame) {
				return frame
			}
		}
	}
	readUntil(func(f any) bool { _, ok := f.(*protocol.HelloFrame); return ok })
	if err := writeFrame(frameCtx, conn, &protocol.WelcomeFrame{
		Type: protocol.FrameWelcome, ConfigRevision: "rev-1",
		NodeLimits: protocol.Limits{Total: 1}, Namespaces: []string{"default"},
	}); err != nil {
		t.Fatalf("write welcome: %v", err)
	}
	readUntil(func(f any) bool {
		applied, ok := f.(*protocol.ConfigAppliedFrame)
		return ok && applied.Revision == "rev-1"
	})
	if err := writeFrame(frameCtx, conn, cliCredActive(1, secret)); err != nil {
		t.Fatalf("write active: %v", err)
	}
	ack := readUntil(func(f any) bool { _, ok := f.(*protocol.CLICredentialAckFrame); return ok }).(*protocol.CLICredentialAckFrame)
	if !ack.Accepted || ack.Version != 1 || ack.State != protocol.CLICredentialStateActive {
		t.Fatalf("active ack = %+v", ack)
	}

	runTask := func(taskID string) string {
		t.Helper()
		if err := writeFrame(frameCtx, conn, &protocol.TaskDispatchFrame{
			Type: protocol.FrameTaskDispatch, TaskID: taskID, AssignmentID: "asg-" + taskID,
			ProposedAttempt: 1, Namespace: "default",
			Capability:     protocol.CapabilityRef{Name: a.Metadata.Name, Version: a.Metadata.Version, Digest: digest},
			Params:         json.RawMessage(`{}`),
			ConfigRevision: "rev-1", AssignmentExpiresAt: time.Now().Add(30 * time.Second),
		}); err != nil {
			t.Fatalf("write dispatch: %v", err)
		}
		accept := readUntil(func(f any) bool {
			x, ok := f.(*protocol.TaskAcceptFrame)
			return ok && x.TaskID == taskID
		}).(*protocol.TaskAcceptFrame)
		if err := writeFrame(frameCtx, conn, &protocol.LeaseGrantFrame{
			Type: protocol.FrameLeaseGrant, TaskID: taskID, Attempt: 1, Node: "node-a",
			LeaseID: "lease-" + taskID, AttemptToken: "tok-" + taskID,
			ExpiresAt:    time.Now().Add(protocol.LeaseTTL),
			AssignmentID: "asg-" + taskID, Slot: accept.Slot,
		}); err != nil {
			t.Fatalf("write grant: %v", err)
		}
		res := readUntil(func(f any) bool {
			x, ok := f.(*protocol.TaskResultFrame)
			return ok && x.TaskID == taskID
		}).(*protocol.TaskResultFrame)
		if res.Phase != protocol.TaskPhaseSucceeded {
			t.Fatalf("task %s result = %+v", taskID, res)
		}
		if err := writeFrame(frameCtx, conn, &protocol.ResultAckFrame{
			Type: protocol.FrameResultAck, TaskID: taskID, Attempt: 1, Accepted: true,
		}); err != nil {
			t.Fatalf("write result ack: %v", err)
		}
		if err := writeFrame(frameCtx, conn, &protocol.LogsRequestFrame{
			Type: protocol.FrameLogsRequest, TaskID: taskID, RequestID: "lr-" + taskID, Attempt: 1,
		}); err != nil {
			t.Fatalf("write logs request: %v", err)
		}
		logsResp := readUntil(func(f any) bool {
			x, ok := f.(*protocol.LogsResponseFrame)
			return ok && x.RequestID == "lr-"+taskID
		}).(*protocol.LogsResponseFrame)
		if logsResp.Error != "" {
			t.Fatalf("logs response for %s = %+v", taskID, logsResp)
		}
		return strings.TrimSpace(logsResp.Stdout)
	}

	credPath := filepath.Join(dataDir, "cli-credential.json")
	if got, want := runTask("t1"), "https://hub.example|"+credPath; got != want {
		t.Fatalf("task env = %q, want %q", got, want)
	}
	if err := writeFrame(frameCtx, conn, cliCredRevoked(2, protocol.CLICredentialRevokeDisabled)); err != nil {
		t.Fatalf("write revoked: %v", err)
	}
	revokedAck := readUntil(func(f any) bool { _, ok := f.(*protocol.CLICredentialAckFrame); return ok }).(*protocol.CLICredentialAckFrame)
	if !revokedAck.Accepted || revokedAck.Version != 2 || revokedAck.State != protocol.CLICredentialStateRevoked {
		t.Fatalf("revoked ack = %+v", revokedAck)
	}
	if got, want := runTask("t2"), "__unset__|__unset__"; got != want {
		t.Fatalf("task env after revoke = %q, want %q", got, want)
	}
	if strings.Contains(logs.text(), secret) {
		t.Fatalf("logs leaked credential: %s", logs.text())
	}
	cancel()
	select {
	case <-runDone:
	case <-time.After(testTimeout):
		t.Fatal("App.Run 未退出")
	}
}
