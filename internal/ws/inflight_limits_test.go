package ws

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/protocol"
)

func TestNudgeGateIsPerNode(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	conn, _ := e.dialCaptureWelcome(t)
	revision := bumpNodeConfig(t, e, map[string]string{"FOO": "bar"})

	if !e.hub.cfgNudges.TryAcquire("node_elsewhere", struct{}{}) {
		t.Fatal("夹具：占住另一个节点的在飞闸门")
	}
	defer e.hub.cfgNudges.Release("node_elsewhere")

	e.hub.nudgeStaleConfigs(ctx)
	frame, _, err := e.readRaw(t, conn, time.Second)
	if err != nil {
		t.Fatalf("另一个节点在飞不该挡住本节点的补推（#952：全局 TryLock 换成 per-node）：%v", err)
	}
	changed, ok := frame.(*protocol.ConfigChangedFrame)
	if !ok {
		t.Fatalf("补推的第一帧应是 config.changed，得到 %T", frame)
	}
	if changed.Revision != fmt.Sprint(revision) {
		t.Fatalf("补推的 revision = %q, want %d", changed.Revision, revision)
	}
}

func TestHubLogsTableIsBounded(t *testing.T) {
	e := newEnv(t)
	for i := 0; i < MaxPendingLogRequests; i++ {
		key := fmt.Sprintf("lreq_fill_%d", i)
		if !e.hub.logs.TryAcquire(key, &logRequest{nodeID: e.node.ID, ch: make(chan logResponse, 1)}) {
			t.Fatalf("第 %d 条在 %d 上限内必须抢得到", i, MaxPendingLogRequests)
		}
	}
	if e.hub.logs.TryAcquire("lreq_over", &logRequest{ch: make(chan logResponse, 1)}) {
		t.Fatal("h.logs 必须有上限（#952）：超限必须当场拒绝，而不是靠 15s timer 慢慢收敛")
	}
	out := e.logs.String()
	if !strings.Contains(out, "event=inflight.rejected") || !strings.Contains(out, fmt.Sprintf("max=%d", MaxPendingLogRequests)) {
		t.Fatalf("超限必须打带上限的 WARN：%s", out)
	}
	e.hub.logs.TakeWhere(nil)
	if e.hub.logs.Len() != 0 {
		t.Fatalf("清空后 Len = %d", e.hub.logs.Len())
	}
}

func TestRequestLogsRejectsWhenInFlightTableFull(t *testing.T) {
	e := newEnv(t)
	capability := e.capability(t, "analyze", "", false, nil)
	conn := e.dial(t)
	task := e.pendingTask(t, capability)
	_, _ = e.directGrant(t, task)

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	results := make(chan error, MaxPendingLogRequests)
	for i := 0; i < MaxPendingLogRequests; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := e.hub.RequestLogs(ctx, e.ns.ID, task.ID, 1, false, 0, 0, 0, 5*time.Second)
			results <- err
		}()
		if _, ok := e.read(t, conn).(*protocol.LogsRequestFrame); !ok {
			t.Fatalf("第 %d 条在飞请求应真的发到节点", i)
		}
	}
	if _, err := e.hub.RequestLogs(ctx, e.ns.ID, task.ID, 1, false, 0, 0, 0, time.Second); !errors.Is(err, ErrLogsBusy) {
		t.Fatalf("在飞表满时 RequestLogs = %v，want ErrLogsBusy（不是超时/关联错）", err)
	}
	cancel()
	wg.Wait()
	for i := 0; i < MaxPendingLogRequests; i++ {
		if err := <-results; err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("第 %d 条占位请求应只以取消失败: %v", i, err)
		}
	}
	if e.hub.logs.Len() != 0 {
		t.Fatalf("全部结束后在飞表应清空：%d", e.hub.logs.Len())
	}
}
