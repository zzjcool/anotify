package ws

import (
	"context"
	"fmt"
	"testing"

	"github.com/coder/websocket"

	"github.com/zzjcool/anotify/internal/store"
)

func TestHubMetricsCountsNoCandidateBeyondWarnThrottle(t *testing.T) {
	e := newEnv(t)
	capability := e.pinnedCapability(t, "impl-1173-missing", 1)
	e.pendingTask(t, capability)
	e.dial(t)

	if _, err := e.hub.DispatchOnce(context.Background(), 10); err != nil {
		t.Fatalf("DispatchOnce: %v", err)
	}
	first := e.hub.Metrics()
	reason := string(store.WaitingNotDeployed)
	if first.NoCandidate[reason] == 0 {
		t.Fatalf("派不出去必须计入 no_candidate{reason=%s}：%+v", reason, first.NoCandidate)
	}
	for got := range first.NoCandidate {
		if got != reason {
			t.Fatalf("等待原因只能来自真实判据，多出 %q（全部：%+v）", got, first.NoCandidate)
		}
	}

	if _, err := e.hub.DispatchOnce(context.Background(), 10); err != nil {
		t.Fatalf("第二轮 DispatchOnce: %v", err)
	}
	second := e.hub.Metrics()
	if second.NoCandidate[reason] != first.NoCandidate[reason]+1 {
		t.Fatalf("计数必须按扫描累计（不受 600s 告警节流影响）：before=%d after=%d",
			first.NoCandidate[reason], second.NoCandidate[reason])
	}
}

func TestHubMetricsReportsSessionsAndInflightTables(t *testing.T) {
	e := newEnv(t)
	if got := e.hub.Metrics(); got.Sessions != 0 || got.SessionTotal[e.node.ID] != 0 {
		t.Fatalf("没有连接时会话数与累计必须为 0：%+v", got)
	}

	conn := e.dial(t)
	live := e.hub.Metrics()
	if live.Sessions != 1 {
		t.Fatalf("在线连接的会话数 = %d，want 1", live.Sessions)
	}
	if live.SessionTotal[e.node.ID] != 1 {
		t.Fatalf("按节点累计 = %+v，want %s → 1", live.SessionTotal, e.node.ID)
	}
	names := map[string]bool{}
	for _, stats := range live.Inflight {
		names[stats.Name] = true
		if stats.Len != 0 {
			t.Fatalf("刚起会话的在飞表必须是空的：%+v", stats)
		}
	}
	for _, want := range []string{"ws.logs", "ws.config_nudge"} {
		if !names[want] {
			t.Fatalf("在飞表快照缺 %q（拿到的：%v）", want, names)
		}
	}

	if err := conn.Close(websocket.StatusNormalClosure, "bye"); err != nil {
		t.Fatalf("关连接: %v", err)
	}
	if !waitFor(t, sessionSettleLimit, func() bool { return e.hub.Metrics().Sessions == 0 }) {
		t.Fatalf("会话退出后在线数没有归零：%+v", e.hub.Metrics())
	}
	after := e.hub.Metrics()
	if after.Sessions != 0 {
		t.Fatalf("会话退出后在线数必须归零，得到 %d", after.Sessions)
	}
	if after.SessionTotal[e.node.ID] != 1 {
		t.Fatalf("累计计数只增不减：%+v", after.SessionTotal)
	}
}

func TestHubMetricsNilHubIsSafe(t *testing.T) {
	var hub *Hub
	got := hub.Metrics()
	if got.Sessions != 0 || len(got.NoCandidate) != 0 || len(got.SessionTotal) != 0 {
		t.Fatalf("nil Hub 必须返回空快照而不是 panic：%+v", got)
	}
	hub.countNoCandidate("x")
	hub.countSession("y")
}

func TestHubMetricsLabelCardinalityIsBounded(t *testing.T) {
	e := newEnv(t)
	for i := 0; i < metricsLabelCardinalityMax+50; i++ {
		e.hub.countSession(fmt.Sprintf("nd_%d", i))
		e.hub.countNoCandidate(fmt.Sprintf("reason_%d", i))
	}
	got := e.hub.Metrics()
	if len(got.SessionTotal) > metricsLabelCardinalityMax {
		t.Fatalf("按节点累计的标签基数必须封顶 %d，得到 %d（被删节点的 node id 会永久留存）", metricsLabelCardinalityMax, len(got.SessionTotal))
	}
	if len(got.NoCandidate) > metricsLabelCardinalityMax {
		t.Fatalf("no_candidate 的标签基数必须封顶 %d，得到 %d", metricsLabelCardinalityMax, len(got.NoCandidate))
	}
	e.hub.countSession("nd_last")
	if last := e.hub.Metrics(); last.SessionTotal["nd_last"] != 1 {
		t.Fatalf("最新出现的节点不能被自己挤掉：%+v", last.SessionTotal["nd_last"])
	}
}
