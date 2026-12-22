package hub

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/zzjcool/anotify/internal/protocol"
)

type syncLogBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *syncLogBuf) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.b.WriteString(strings.TrimSpace(fmt.Sprintf(format, args...)))
	l.b.WriteByte('\n')
}

func (l *syncLogBuf) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

type cliCredTestHandler struct {
	Handler
	frames       chan *protocol.CLICredentialFrame
	authRejected atomic.Int32
}

func (h *cliCredTestHandler) HandleCLICredential(f *protocol.CLICredentialFrame) *protocol.CLICredentialAckFrame {
	h.frames <- f
	return &protocol.CLICredentialAckFrame{
		Type: protocol.FrameCLICredentialAck, Version: f.Version, State: f.State, Accepted: true,
	}
}

func (h *cliCredTestHandler) HandleAuthRejected() { h.authRejected.Add(1) }

func TestCLICredentialDispatchAcksAfterWelcomeOnly(t *testing.T) {
	helloCh := make(chan protocol.HelloFrame, 1)
	ackCh := make(chan *protocol.CLICredentialAckFrame, 1)
	const preSecret = "ant_sa_pre_welcome_secret"
	const postSecret = "ant_sa_post_welcome_secret"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != StreamPath {
			http.NotFound(w, r)
			return
		}
		conn := acceptWS(t, w, r)
		if conn == nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "done")
		ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
		defer cancel()
		frame, err := readFrame(ctx, conn)
		if err != nil {
			return
		}
		hello, ok := frame.(*protocol.HelloFrame)
		if !ok {
			return
		}
		helloCh <- *hello
		pre := &protocol.CLICredentialFrame{
			Type: protocol.FrameCLICredential, State: protocol.CLICredentialStateActive,
			Version: 1, Credential: preSecret, APIBaseURL: "https://hub.example",
			Account: protocol.CLICredentialAccount{ID: "nsa_1", Name: "default", NodeID: "node_1", NodeName: "node-a"},
		}
		if err := writeFrame(ctx, conn, pre); err != nil {
			return
		}
		if err := writeFrame(ctx, conn, welcome("rev-1", nil, protocol.Limits{Total: 1}, []string{"*"})); err != nil {
			return
		}
		post := &protocol.CLICredentialFrame{
			Type: protocol.FrameCLICredential, State: protocol.CLICredentialStateActive,
			Version: 2, Credential: postSecret, APIBaseURL: "https://hub.example",
			Account: protocol.CLICredentialAccount{ID: "nsa_1", Name: "default", NodeID: "node_1", NodeName: "node-a"},
		}
		if err := writeFrame(ctx, conn, post); err != nil {
			return
		}
		for {
			f, err := readFrame(ctx, conn)
			if err != nil {
				return
			}
			if ack, ok := f.(*protocol.CLICredentialAckFrame); ok {
				ackCh <- ack
				break
			}
		}
		for {
			if _, err := readFrame(ctx, conn); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	n := testNode(t, wsURL(srv.URL), "")
	h := &cliCredTestHandler{Handler: n, frames: make(chan *protocol.CLICredentialFrame, 4)}
	client, err := New(wsURL(srv.URL), "node-secret-token", h)
	if err != nil {
		t.Fatal(err)
	}
	logs := &syncLogBuf{}
	client.Logf = logs.logf
	client.Sleep = func(ctx context.Context, d time.Duration) error { return ctx.Err() }
	ctx, cancel := context.WithCancel(t.Context())
	runCh := make(chan error, 1)
	go func() { runCh <- client.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-runCh:
		case <-time.After(testTimeout):
			t.Error("Run 未退出")
		}
	})

	select {
	case hello := <-helloCh:
		if !protocol.HasProtocolFeature(hello.ProtocolFeatures, protocol.FeatureCLICredential) {
			t.Fatalf("hello 未声明 %q: %v", protocol.FeatureCLICredential, hello.ProtocolFeatures)
		}
	case <-time.After(testTimeout):
		t.Fatal("未收到 hello")
	}
	select {
	case ack := <-ackCh:
		if ack.Version != 2 || ack.State != protocol.CLICredentialStateActive || !ack.Accepted || ack.Error != "" {
			t.Fatalf("ack = %+v", ack)
		}
		if err := protocol.ValidateCLICredentialAck(ack); err != nil {
			t.Fatalf("ack invalid: %v", err)
		}
	case <-time.After(testTimeout):
		t.Fatal("未收到 cli.credential.ack")
	}
	select {
	case frame := <-h.frames:
		if frame.Version != 2 || frame.Credential != postSecret {
			t.Fatalf("handler frame = %+v", frame)
		}
	case <-time.After(testTimeout):
		t.Fatal("handler 未收到 welcome 之后的 cli.credential")
	}
	select {
	case frame := <-h.frames:
		t.Fatalf("welcome 之前的凭据帧不应交给 handler: %+v", frame)
	default:
	}
	if strings.Contains(logs.text(), preSecret) || strings.Contains(logs.text(), postSecret) {
		t.Fatalf("logs leaked credential: %s", logs.text())
	}
}

func TestTerminalAuthRejectionCallsHandler(t *testing.T) {
	t.Run("dial-401", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		}))
		defer srv.Close()
		h := &cliCredTestHandler{Handler: testNode(t, wsURL(srv.URL), ""), frames: make(chan *protocol.CLICredentialFrame, 1)}
		client, err := New(wsURL(srv.URL), "bad-token", h)
		if err != nil {
			t.Fatal(err)
		}
		client.Sleep = func(ctx context.Context, d time.Duration) error { return ctx.Err() }
		ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
		defer cancel()
		if err := client.Run(ctx); !errors.Is(err, ErrAuthRejected) {
			t.Fatalf("Run = %v, want ErrAuthRejected", err)
		}
		if h.authRejected.Load() != 1 {
			t.Fatalf("auth rejection hook calls = %d, want 1", h.authRejected.Load())
		}
	})
	t.Run("pre-welcome-1008", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn := acceptWS(t, w, r)
			if conn == nil {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
			defer cancel()
			_, _, _ = conn.Read(ctx)
			_ = conn.Close(websocket.StatusPolicyViolation, "rejected")
		}))
		defer srv.Close()
		h := &cliCredTestHandler{Handler: testNode(t, wsURL(srv.URL), ""), frames: make(chan *protocol.CLICredentialFrame, 1)}
		client, err := New(wsURL(srv.URL), "bad-token", h)
		if err != nil {
			t.Fatal(err)
		}
		client.Sleep = func(ctx context.Context, d time.Duration) error { return ctx.Err() }
		ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
		defer cancel()
		if err := client.Run(ctx); !errors.Is(err, ErrAuthRejected) {
			t.Fatalf("Run = %v, want ErrAuthRejected", err)
		}
		if h.authRejected.Load() != 1 {
			t.Fatalf("auth rejection hook calls = %d, want 1", h.authRejected.Load())
		}
	})
	t.Run("transient-close-does-not-clear", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn := acceptWS(t, w, r)
			if conn == nil {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
			defer cancel()
			_, _, _ = conn.Read(ctx)
			_ = conn.Close(websocket.StatusTryAgainLater, "retry")
		}))
		defer srv.Close()
		h := &cliCredTestHandler{Handler: testNode(t, wsURL(srv.URL), ""), frames: make(chan *protocol.CLICredentialFrame, 1)}
		client, err := New(wsURL(srv.URL), "node-secret-token", h)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		client.Sleep = func(context.Context, time.Duration) error {
			cancel()
			return context.Canceled
		}
		if err := client.Run(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("Run = %v, want context.Canceled", err)
		}
		if h.authRejected.Load() != 0 {
			t.Fatalf("transient close must not trigger auth rejection hook: %d", h.authRejected.Load())
		}
	})
}
