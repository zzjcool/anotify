package hub

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/zzjcool/anotify/cmd/anode/internal/clock"
	"github.com/zzjcool/anotify/internal/protocol"
)

func TestHeartbeatSlotsComeFromInjectedClock(t *testing.T) {
	const dummyURL = "ws://127.0.0.1:1"
	client, err := New(dummyURL, "node-secret", testNode(t, dummyURL, ""))
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now().UTC().Add(24 * time.Hour)
	fake := clock.NewFake(start)
	client.Clock = fake

	client.noteAwaitAck(&protocol.LeaseRenewFrame{Type: protocol.FrameLeaseRenew, TaskID: "t", Attempt: 1, LeaseID: "l"})
	if got := client.awaitRenew.Load(); got != start.UnixNano() {
		t.Fatalf("等待回执的时刻必须来自注入时钟：%d，期望 %d", got, start.UnixNano())
	}

	fake.Advance(time.Second)
	client.noteInbound(&protocol.ConfigChangedFrame{Type: protocol.FrameConfigChanged})
	if got := client.lastFrame.Load(); got != fake.Now().UnixNano() {
		t.Fatalf("最后收帧时刻必须来自注入时钟：%d，期望 %d", got, fake.Now().UnixNano())
	}
	if got := client.awaitRenew.Load(); got != start.UnixNano() {
		t.Fatalf("非配对帧不得清掉等待槽：%d", got)
	}

	client.noteInbound(&protocol.LeaseAckFrame{Type: protocol.FrameLeaseAck, TaskID: "t", Attempt: 1, LeaseID: "l"})
	if got := client.awaitRenew.Load(); got != 0 {
		t.Fatalf("配对的 lease.ack 必须清零等待槽：%d", got)
	}
}

func TestHeartbeatElapsedComesFromInjectedClock(t *testing.T) {
	readErr := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn := acceptWS(t, w, r)
		if conn == nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "done")
		_, _, err := conn.Read(context.Background())
		readErr <- err
	}))
	defer srv.Close()

	client, err := New(wsURL(srv.URL), "node-secret-token", testNode(t, wsURL(srv.URL), ""))
	if err != nil {
		t.Fatal(err)
	}
	dialCtx, dialCancel := context.WithTimeout(t.Context(), testTimeout)
	defer dialCancel()
	conn, _, err := websocket.Dial(dialCtx, wsURL(srv.URL), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.CloseNow()

	const timeout = 20 * time.Millisecond
	client.HeartbeatTimeout = timeout
	client.HeartbeatInterval = time.Millisecond
	start := time.Now().UTC().Add(-24 * time.Hour)
	fake := clock.NewFake(start)
	client.Clock = fake
	logCh := make(chan string, 4)
	client.Logf = func(format string, args ...any) {
		logCh <- fmt.Sprintf(format, args...)
	}

	client.noteInbound(&protocol.ConfigChangedFrame{Type: protocol.FrameConfigChanged})
	client.noteAwaitAck(&protocol.LeaseRenewFrame{Type: protocol.FrameLeaseRenew, TaskID: "t", Attempt: 1, LeaseID: "l"})

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		client.watchHeartbeat(ctx, conn)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(testTimeout):
			t.Error("watchHeartbeat 未退出")
		}
	})

	time.Sleep(5 * timeout)
	select {
	case <-done:
		t.Fatal("真实时间流逝不得判死：经过时间必须来自注入时钟")
	default:
	}

	fake.Advance(2 * timeout)
	select {
	case <-done:
	case <-time.After(testTimeout):
		t.Fatal("假时钟越过 HeartbeatTimeout 后必须主动断开")
	}
	select {
	case <-readErr:
	case <-time.After(testTimeout):
		t.Fatal("对端必须观察到 CloseNow")
	}

	var text string
	select {
	case text = <-logCh:
	case <-time.After(testTimeout):
		t.Fatal("断连必须留日志")
	}
	elapsed := (2 * timeout).Truncate(time.Millisecond).String()
	for _, want := range []string{"等回执已 " + elapsed, "最后收到帧于 " + elapsed + " 前"} {
		if !strings.Contains(text, want) {
			t.Fatalf("日志里的经过时间必须来自注入时钟，缺 %q：%s", want, text)
		}
	}
}
