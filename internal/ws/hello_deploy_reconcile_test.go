package ws

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/store"
)

func (e *env) deployments(t *testing.T) map[string]*store.Deployment {
	t.Helper()
	rows, err := e.db.ListDeployments(context.Background(), e.ns.ID, store.DeploymentFilter{NodeID: e.node.ID})
	if err != nil {
		t.Fatalf("列部署: %v", err)
	}
	out := make(map[string]*store.Deployment, len(rows))
	for _, row := range rows {
		out[row.Digest] = row
	}
	return out
}

func dialHolding(t *testing.T, e *env, caps []protocol.HelloCapability) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	url := "ws" + strings.TrimPrefix(e.server.URL, "http") + "/v1/node/stream"
	conn, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		t.Fatalf("拨号节点: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "") })
	e.send(t, conn, &protocol.HelloFrame{
		Type: protocol.FrameHello, Name: e.node.Name, Token: e.token,
		Namespaces:   []string{"default"},
		Instances:    []protocol.HelloInstance{{Slot: intPtr(0)}},
		Capabilities: caps,
	})
	if _, ok := e.read(t, conn).(*protocol.WelcomeFrame); !ok {
		t.Fatal("hello 后应收到 welcome")
	}
	if !waitFor(t, time.Second, func() bool { return e.hub.Online(e.node.ID) }) {
		t.Fatal("节点未注册到 hub")
	}
	return conn
}

// TestHelloResetsDeploymentsTheNodeNoLongerHolds 节点 GC 掉产物后 hello 自报空持有集（#797）。
func TestHelloResetsDeploymentsTheNodeNoLongerHolds(t *testing.T) {
	e := newEnv(t)
	capability := e.capability(t, "analyze", "", false, nil)
	e.deployApplied(t, capability)

	conn := dialHolding(t, e, []protocol.HelloCapability{}) // 显式空数组 = 本机什么都没持有
	frame := e.read(t, conn)
	deploy, ok := frame.(*protocol.CapabilityDeployFrame)
	if !ok {
		t.Fatalf("打回 pending 的部署必须紧接着被重推，得到 %T", frame)
	}
	if deploy.Digest != capability.Digest || deploy.Name != capability.Name || deploy.Version != capability.Version {
		t.Fatalf("重推的 refs 与被回收的那份不符: %+v", deploy.DeployRefs)
	}
	row := e.deployments(t)[capability.Digest]
	if row == nil {
		t.Fatalf("部署行不该消失：%+v", e.deployments(t))
	}
	if row.State != store.DeploymentPending {
		t.Fatalf("节点已不再持有 → 行必须回到 pending（否则派发会继续选中它）：%s", row.State)
	}
	if !strings.Contains(row.Reason, capability.Digest) {
		t.Fatalf("reason 要写明是哪份 digest 丢了：%q", row.Reason)
	}
	if deploy.RequestID != "dep_"+row.ID {
		t.Fatalf("requestId 必须是这条部署意图的 id: %q（row=%s）", deploy.RequestID, row.ID)
	}
}

// TestHelloKeepsDeploymentsTheNodeStillHolds 节点自报持有同一份 digest → 留在 applied；
// e.handled 是有序屏障：若中间发了 deploy，它必然先于 welcome 到达（#797）。
func TestHelloKeepsDeploymentsTheNodeStillHolds(t *testing.T) {
	e := newEnv(t)
	capability := e.capability(t, "analyze", "", false, nil)
	e.deployApplied(t, capability)

	conn := dialHolding(t, e, []protocol.HelloCapability{{
		Name: capability.Name, Version: capability.Version, Digest: capability.Digest,
	}})
	e.handled(t, conn)
	row := e.deployments(t)[capability.Digest]
	if row == nil || row.State != store.DeploymentApplied {
		t.Fatalf("节点仍持有 → 行必须保持 applied：%+v", row)
	}
	if row.Reason != "" {
		t.Fatalf("仍持有的行不该带 reason：%q", row.Reason)
	}
}

// TestRehelloPromotesBackToApplied 节点持有、中枢还是 pending（回执丢在隧道里）→ 下一次
// hello 收敛回 applied，不再为同一份字节重下一次。
func TestRehelloPromotesBackToApplied(t *testing.T) {
	e := newEnv(t)
	capability := e.capability(t, "analyze", "", false, nil)
	e.deployApplied(t, capability)

	conn := dialHolding(t, e, []protocol.HelloCapability{}) // 先自报空持有集：applied → pending，并收到一次重推
	if _, ok := e.read(t, conn).(*protocol.CapabilityDeployFrame); !ok {
		t.Fatal("第一次 hello 应触发一次重推")
	}
	e.send(t, conn, &protocol.HelloFrame{
		Type: protocol.FrameHello, Name: e.node.Name, Token: e.token,
		Namespaces: []string{"default"},
		Capabilities: []protocol.HelloCapability{{
			Name: capability.Name, Version: capability.Version, Digest: capability.Digest,
		}},
	})
	e.handled(t, conn)
	row := e.deployments(t)[capability.Digest]
	if row == nil || row.State != store.DeploymentApplied {
		t.Fatalf("节点自报持有同一份 digest → 行必须收敛回 applied：%+v", row)
	}
}
