package server

// 凭证作废（轮换令牌 / 删除节点）必须**立刻**关掉现有节点会话（#619）。
//
// 覆盖的契约点：
//   - POST /v1/nodes/{name}/tokens 成功后 1s 内旧会话被关闭，GET /v1/nodes/{name} 的
//     status.online 变 false（页面不再显示「在线」）；
//   - DELETE /v1/nodes/{name} 成功后 1s 内会话被关闭（节点进程的 TCP 不会一直挂着）；
//   - 两条路径都走**真** hub + 真 WebSocket 会话（hub_fixture_test.go 的收尾屏障）：
//     撤销不彻底的症状是「会话还活着」，只在真会话上才看得见。

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/zzjcool/anotify/internal/store"
)

// sessionClosedWithin 断言会话在 d 内被服务端关闭（读到错误而不是帧）。
func sessionClosedWithin(t *testing.T, conn *websocket.Conn, d time.Duration) {
	t.Helper()
	if _, err := upgradeReadFrame(t, conn, d); err == nil {
		t.Fatal("作废后会话仍然活着：读回了一帧而不是断开（旧连接还能收下行帧）")
	}
}

// nodeOnline 读 GET /v1/nodes/{name} 的 status.online（页面上的「在线/离线」就是这个）。
func nodeOnline(t *testing.T, f *upgradeFixture) bool {
	t.Helper()
	rr := f.do(t, http.MethodGet, "/v1/nodes/"+f.node.Name, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET node = %d (body=%s)", rr.Code, rr.Body.String())
	}
	online, ok := nodeObject(t, decodeNodeDoc(t, rr), "status")["online"].(bool)
	if !ok {
		t.Fatal("status.online 必须是 boolean")
	}
	return online
}

// TestRotateTokenClosesLiveSession：轮换身份令牌 = 旧凭证立刻失去一切访问。
//
// 「旧会话也失去新授权」这句话必须字面成立：只改库不断连接时，旧连接照样收
// task.dispatch（带 params / namespaceVars），只是 accept 时才被发现。
func TestRotateTokenClosesLiveSession(t *testing.T) {
	f := newUpgradeFixture(t, false)
	conn := f.connectNode(t, "v9.9.9+rotate")
	if !nodeOnline(t, f) {
		t.Fatal("已认证会话建立后 status.online 必须是 true")
	}

	rr := f.do(t, http.MethodPost, "/v1/nodes/"+f.node.Name+"/tokens", map[string]any{})
	if rr.Code != http.StatusOK {
		t.Fatalf("POST tokens = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}

	sessionClosedWithin(t, conn, time.Second)
	if f.hub.Online(f.node.ID) {
		t.Fatal("轮换令牌后 hub 仍认为节点在线（会继续往旧会话投 task.dispatch）")
	}
	if waitForSeconds(func() bool { return !nodeOnline(t, f) }, time.Second) == false {
		t.Fatal("轮换令牌后 status.online 仍为 true（页面会一直显示在线）")
	}
}

// TestDeleteNodeClosesLiveSession：删掉一台在线节点后，它的会话必须断开。
//
// 不关会话时节点进程的连接一直是 ESTABLISHED、中枢日志没有 node disconnected，
// 而且同名重登会得到一台「离线」的新行 + 一条挂在已删除 nodeID 上的旧连接。
func TestDeleteNodeClosesLiveSession(t *testing.T) {
	f := newUpgradeFixture(t, false)
	conn := f.connectNode(t, "v9.9.9+delete")

	stored, err := f.db.GetNodeByName(context.Background(), f.node.Name)
	if err != nil {
		t.Fatalf("回读节点: %v", err)
	}
	path := "/v1/nodes/" + f.node.Name + "?resourceVersion=" +
		store.ResourceVersion(stored.ID, stored.ResourceVersion)
	rr := f.do(t, http.MethodDelete, path, nil)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("DELETE node = %d, want 204 (body=%s)", rr.Code, rr.Body.String())
	}

	sessionClosedWithin(t, conn, time.Second)
	if f.hub.Online(f.node.ID) {
		t.Fatal("节点已删除但 hub 仍有它的会话（旧连接继续挂着已删除的 nodeID）")
	}
	if rr := f.do(t, http.MethodGet, "/v1/nodes/"+f.node.Name, nil); rr.Code != http.StatusNotFound {
		t.Fatalf("删除后 GET node = %d, want 404", rr.Code)
	}
}

// waitForSeconds 轮询一个条件直到 d 到期（「最终必须成立」的异步断言）。
func waitForSeconds(cond func() bool, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		if cond() {
			return true
		}
		if time.Now().After(deadline) {
			return cond()
		}
		time.Sleep(10 * time.Millisecond)
	}
}
