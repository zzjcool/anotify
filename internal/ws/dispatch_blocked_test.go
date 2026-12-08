package ws

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/route"
	"github.com/zzjcool/anotify/internal/store"
)

// 本文件是 #722 的派发侧用例：没有可用节点时状态必须说出原因，日志必须留一句可 grep 的事实。

type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func loggedHub(t *testing.T, e *env) (*Hub, *logBuffer) {
	t.Helper()
	buf := &logBuffer{}
	hub := NewHub(e.db, route.New(e.db),
		WithLogger(slog.New(slog.NewTextHandler(buf, nil))),
		WithClock(func() int64 { return e.clock() }),
	)
	return hub, buf
}

// TestDispatchNoCandidateRecordsWaitingReason 没有节点持有该 digest：状态不能留在 null。
func TestDispatchNoCandidateRecordsWaitingReason(t *testing.T) {
	e := newEnv(t)
	hub, logs := loggedHub(t, e)
	capability := e.pinnedCapability(t, "impl-722-missing", 1)
	task := e.pendingTask(t, capability)
	e.dial(t) // 节点在线，但没有任何部署事实 → 逐节点判据全是 NotDeployed

	if _, err := hub.DispatchOnce(context.Background(), 10); err != nil {
		t.Fatalf("DispatchOnce: %v", err)
	}
	got := e.task(t, task.ID)
	if got.WaitingReason != store.WaitingNotDeployed {
		t.Fatalf("waiting_reason = %q，want %q（一台节点都没这份内容，不能留在 null）",
			got.WaitingReason, store.WaitingNotDeployed)
	}
	if got.Phase != store.TaskPending || got.Attempt != 0 {
		t.Fatalf("等待态不该改相位/attempt：%+v", got)
	}
	text := logs.String()
	if !strings.Contains(text, "hub.dispatch.no_candidate") || !strings.Contains(text, "NotDeployed×1") {
		t.Fatalf("缺少可诊断的告警（event + 逐节点判据）：%s", text)
	}

	before := logs.String()
	if _, err := hub.DispatchOnce(context.Background(), 10); err != nil {
		t.Fatalf("第二轮 DispatchOnce: %v", err)
	}
	if after := logs.String(); after != before {
		t.Fatalf("同一原因被重复告警（会刷爆日志）：\n%s", after[len(before):])
	}
}

func TestDispatchNoCandidateCarriesNodeDeployError(t *testing.T) {
	e := newEnv(t)
	hub, logs := loggedHub(t, e)
	capability := e.pinnedCapability(t, "impl-722-rejected", 1)
	task := e.pendingTask(t, capability)
	e.dial(t)

	rows, err := e.db.CreateDeployments(context.Background(), e.ns.ID, capability.ID, capability.Digest,
		[]string{e.node.ID})
	if err != nil || len(rows) != 1 {
		t.Fatalf("建部署: %v (%d 行)", err, len(rows))
	}
	if err := e.db.MarkDeployResult(context.Background(), e.ns.ID, rows[0].ID,
		store.DeploymentFailed, `unknown_field: json: unknown field "concurrency"`); err != nil {
		t.Fatalf("置部署失败: %v", err)
	}

	if _, err := hub.DispatchOnce(context.Background(), 10); err != nil {
		t.Fatalf("DispatchOnce: %v", err)
	}
	if got := e.task(t, task.ID); got.WaitingReason != store.WaitingNotDeployed {
		t.Fatalf("waiting_reason = %q，want %q", got.WaitingReason, store.WaitingNotDeployed)
	}
	if text := logs.String(); !strings.Contains(text, "node_deploy_error") ||
		!strings.Contains(text, "unknown field") {
		t.Fatalf("告警里应带上节点拒收的原话：%s", text)
	}
}

func TestDispatchNoCandidateDistinguishesNoEligibleNode(t *testing.T) {
	e := newEnv(t)
	hub, _ := loggedHub(t, e)
	capability := e.pinnedCapability(t, "impl-722-offline", 1)
	e.deployApplied(t, capability)
	task := e.pendingTask(t, capability) // 不拨号：节点行是 offline

	if _, err := hub.DispatchOnce(context.Background(), 10); err != nil {
		t.Fatalf("DispatchOnce: %v", err)
	}
	if got := e.task(t, task.ID); got.WaitingReason != store.WaitingNoEligibleNode {
		t.Fatalf("waiting_reason = %q，want %q（内容已部署，缺的是可用节点）",
			got.WaitingReason, store.WaitingNoEligibleNode)
	}
}

func TestDispatchClearsWaitingReason(t *testing.T) {
	e := newEnv(t)
	capability := e.pinnedCapability(t, "impl-722-recovered", 1)
	task := e.pendingTask(t, capability)
	conn := e.dial(t)

	// 用 e.hub：派发要拿到会话（loggedHub 不接管连接）。
	if _, err := e.hub.DispatchOnce(context.Background(), 10); err != nil {
		t.Fatalf("第一轮 DispatchOnce: %v", err)
	}
	if got := e.task(t, task.ID); got.WaitingReason != store.WaitingNotDeployed {
		t.Fatalf("先要有等待原因：waiting_reason = %q", got.WaitingReason)
	}

	e.deployApplied(t, capability)
	if n, err := e.hub.DispatchOnce(context.Background(), 10); err != nil || n != 1 {
		t.Fatalf("第二轮 DispatchOnce = %d, %v（部署之后应派得出去）", n, err)
	}
	if frame := e.read(t, conn); frame == nil {
		t.Fatal("应收到 task.dispatch")
	} else if _, ok := frame.(*protocol.TaskDispatchFrame); !ok {
		t.Fatalf("应收到 task.dispatch，得到 %T", frame)
	}
	if got := e.task(t, task.ID); got.WaitingReason != "" {
		t.Fatalf("派出去之后 waiting_reason = %q，want 空（不能留着过期说法）", got.WaitingReason)
	}
}

func TestNoCandidateWarnDue(t *testing.T) {
	var n noCandidates
	if !n.warnDue("tsk_1", store.WaitingNotDeployed, 1000) {
		t.Fatal("首次必须告警")
	}
	if n.warnDue("tsk_1", store.WaitingNotDeployed, 1001) {
		t.Fatal("同一原因不该每轮重复告警")
	}
	if !n.warnDue("tsk_1", store.WaitingNoEligibleNode, 1002) {
		t.Fatal("原因变化必须立刻告警")
	}
	if n.warnDue("tsk_1", store.WaitingNoEligibleNode, 1002+noCandidateRewarnSec-1) {
		t.Fatal("重申间隔内不该重复")
	}
	if !n.warnDue("tsk_1", store.WaitingNoEligibleNode, 1002+noCandidateRewarnSec) {
		t.Fatal("过了重申间隔必须再告警（长期卡住不能变成沉默）")
	}
	n.byTask["tsk_stale"] = noCandidateMark{reason: "x", warnedAt: 0}
	n.forget("tsk_stale")
	if _, ok := n.byTask["tsk_stale"]; ok {
		t.Fatal("forget 之后不该还留着记录")
	}
}
