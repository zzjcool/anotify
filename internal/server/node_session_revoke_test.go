package server

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/zzjcool/anotify/internal/store"
)

func sessionClosedWithin(t *testing.T, conn *websocket.Conn, d time.Duration) { // 断言会话在 d 内被服务端关闭（读到错误而不是帧）
	t.Helper()
	if _, err := upgradeReadFrame(t, conn, d); err == nil {
		t.Fatal("作废后会话仍然活着：读回了一帧而不是断开（旧连接还能收下行帧）")
	}
}

func nodeOnline(t *testing.T, f *upgradeFixture) bool { // 读 GET /v1/nodes/{name} 的 status.online（页面上的「在线/离线」就是这个）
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

func TestRotateTokenClosesLiveSession(t *testing.T) { // 轮换身份令牌 = 旧凭证立刻失去一切访问（#619），真 hub + 真 WS 会话
	f := newUpgradeFixture(t, false)
	conn := f.connectNode(t, "v9.9.9+rotate")
	if !nodeOnline(t, f) {
		t.Fatal("已认证会话建立后 status.online 必须是 true")
	}

	rr := f.do(t, http.MethodPost, "/v1/nodes/"+f.node.Name+"/tokens", map[string]any{})
	if rr.Code != http.StatusOK {
		t.Fatalf("POST tokens = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}

	sessionClosedWithin(t, conn, time.Second) // POST /tokens 成功后 1s 内旧会话必须被关：只改库不断连接时旧连接照样收 task.dispatch（带 params/namespaceVars），只是 accept 时才发现
	if f.hub.Online(f.node.ID) {
		t.Fatal("轮换令牌后 hub 仍认为节点在线（会继续往旧会话投 task.dispatch）")
	}
	waitUntil(t, "轮换令牌后 status.online 变 false（页面会一直显示在线）", func() bool {
		return !nodeOnline(t, f)
	}, time.Second)
}

func TestDeleteNodeClosesLiveSession(t *testing.T) { // 删掉一台在线节点后，它的会话必须断开（#619）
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

	sessionClosedWithin(t, conn, time.Second) // DELETE 成功后 1s 内必须断开：不关时节点进程连接一直 ESTABLISHED、中枢没有 node disconnected，同名重登还会得到挂在已删除 nodeID 上的旧连接
	if f.hub.Online(f.node.ID) {
		t.Fatal("节点已删除但 hub 仍有它的会话（旧连接继续挂着已删除的 nodeID）")
	}
	if rr := f.do(t, http.MethodGet, "/v1/nodes/"+f.node.Name, nil); rr.Code != http.StatusNotFound {
		t.Fatalf("删除后 GET node = %d, want 404", rr.Code)
	}
}
