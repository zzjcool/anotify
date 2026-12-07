package ws

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/zzjcool/anotify/internal/store"
)

// TestWaitSessionsWaitsForDetachedWrites 钉住 #948 的收尾判据：WaitSessions 返回 ⇒ 会话
// detach 的两笔写（MarkNodeOffline / MarkInstancesDead）已经落库。
//
// 观测手段是另一条连接持 SQLite 写锁（WAL 下读者照常读）：写被挡住时 WaitSessions 必须
// 继续等。没有这条等待，生产侧 db.Close() 会与它们并发 —— 更糟的分支是「offline 成功、
// instances dead 失败」：重启后节点行 offline、node_instances 仍 alive=1 busy，该节点
// 派不出任何任务直到租约巡检兜底。
func TestWaitSessionsWaitsForDetachedWrites(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.dial(t)

	before, err := e.db.GetNodeByName(ctx, e.node.Name)
	if err != nil {
		t.Fatalf("回读节点: %v", err)
	}
	if before.Status != store.NodeStatusOnline {
		t.Fatalf("hello 之后节点状态 = %q，want online", before.Status)
	}
	if n := len(e.instances(t)); n != 1 {
		t.Fatalf("hello 申报槽位后应有 1 行 node_instances，实际 %d 行", n)
	}

	hold, err := e.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("持写锁: %v", err)
	}
	t.Cleanup(func() { _ = hold.Rollback() })
	waitDone := make(chan error, 1)
	go func() { waitDone <- e.hub.WaitSessions(ctx) }()

	if !waitFor(t, 2*time.Second, func() bool { return !e.hub.Online(before.ID) }) {
		t.Fatal("WaitSessions 没有摘掉会话（detach 没开始）")
	}
	during, err := e.db.GetNodeByName(ctx, e.node.Name)
	if err != nil {
		t.Fatalf("回读节点: %v", err)
	}
	if during.Status != store.NodeStatusOnline {
		t.Fatalf("写锁还持着，节点行已经变 offline：detach 的写没被挡住，本用例没测到「等写」")
	}
	select {
	case err := <-waitDone:
		t.Fatalf("detach 的库写还没落，WaitSessions 就返回了（err=%v）", err)
	default:
	}

	if err := hold.Rollback(); err != nil {
		t.Fatalf("放写锁: %v", err)
	}
	select {
	case err := <-waitDone:
		if err != nil {
			t.Fatalf("WaitSessions 返回 %v，want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("放掉写锁后 WaitSessions 没有返回")
	}

	after, err := e.db.GetNodeByName(ctx, e.node.Name)
	if err != nil {
		t.Fatalf("回读节点: %v", err)
	}
	if after.Status != store.NodeStatusOffline {
		t.Fatalf("WaitSessions 返回后节点状态 = %q，want offline", after.Status)
	}
	for _, inst := range e.instances(t) {
		if inst.Alive {
			t.Fatalf("WaitSessions 返回后槽位 %d 仍 alive：MarkInstancesDead 没落库", inst.Slot)
		}
	}
}

// TestWaitSessionsSealsAndCutsHandshakeConnections 钉住封盘的两条边界：
//
//  1. 只升级、还没 hello 的连接也要被切断。Shutdown 不等被 hijack 的连接，不切的话
//     WaitSessions 得等满 helloTimeout（默认 10s）才有上界；
//  2. 封盘之后不再接新会话（503）—— 「等计数归零」因此有确定上界（与 internal/server 的
//     hubServer.settle 同一规格）。
//
// 这条用例的 helloTimeout 单独拉长到 1 分钟：夹具默认 2s，那时服务端会自己掐掉握手超时的
// 连接，「切断」与「等超时」会给出同一个绿灯（两次都是 < 3s 读取失败，#948 review）。
func TestWaitSessionsSealsAndCutsHandshakeConnections(t *testing.T) {
	e := newEnvWith(t, WithHelloTimeout(time.Minute))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	raw := e.dialRaw(t)
	waitDone := make(chan error, 1)
	go func() { waitDone <- e.hub.WaitSessions(ctx) }()

	readCtx, readCancel := context.WithTimeout(ctx, 3*time.Second)
	defer readCancel()
	if _, _, err := raw.Read(readCtx); err == nil {
		t.Fatal("WaitSessions 没有切断握手期的连接")
	} else if errors.Is(err, context.DeadlineExceeded) || websocket.CloseStatus(err) != -1 {
		t.Fatalf("握手期的连接不是被切断的（err=%v）：服务端是在握手超时或正常关闭里自己收的", err)
	}
	select {
	case err := <-waitDone:
		if err != nil {
			t.Fatalf("WaitSessions 返回 %v，want nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("连接切断后 WaitSessions 没有返回")
	}

	dialCtx, dialCancel := context.WithTimeout(ctx, 3*time.Second)
	defer dialCancel()
	url := "ws" + strings.TrimPrefix(e.server.URL, "http") + "/v1/node/stream"
	conn, resp, err := websocket.Dial(dialCtx, url, nil)
	if err == nil {
		_ = conn.CloseNow()
		t.Fatal("封盘后仍接进了新的节点会话")
	}
	if resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("封盘后的升级响应 = %v，want 503", resp)
	}
}

// TestTrackConnAfterSealClosesConnection 钉住封盘与登记之间的 TOCTOU（#948 review）：
// Shutdown 已经放行了被 hijack 的连接，所以「已 Accept、还没进 liveConns」是真实窗口 ——
// 封盘时的一次快照看不到它，它随后照样 hello/attach，活过 db.Close。
func TestTrackConnAfterSealClosesConnection(t *testing.T) {
	accepted := make(chan *websocket.Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		accepted <- conn
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("拨号: %v", err)
	}
	defer func() { _ = client.CloseNow() }()

	var serverConn *websocket.Conn
	select {
	case serverConn = <-accepted:
	case <-ctx.Done():
		t.Fatal("服务端没有接下这条连接")
	}

	hub := NewHub(nil, nil)
	if err := hub.WaitSessions(ctx); err != nil {
		t.Fatalf("没有在飞会话时 WaitSessions 返回 %v，want nil", err)
	}
	if hub.trackConn(serverConn) {
		t.Fatal("封盘之后 trackConn 仍登记了连接：它不在 WaitSessions 的快照里，会活过 db.Close()")
	}

	readCtx, readCancel := context.WithTimeout(ctx, 2*time.Second)
	defer readCancel()
	if _, _, err := client.Read(readCtx); err == nil {
		t.Fatal("封盘之后被拒的连接仍可读：trackConn 没有关它")
	} else if errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("读回的是超时：trackConn 没有 CloseNow 这条连接")
	}
}

// TestSessionGateZeroValueSeals：零值 gate 也要能封盘（同包的 &Hub{} 字面量就是这么用的），
// 且 done 只在最后一条在飞会话退出时关闭。
func TestSessionGateZeroValueSeals(t *testing.T) {
	var g sessionGate
	if !g.enter() {
		t.Fatal("封盘前 enter 应成功")
	}
	done := g.seal()
	select {
	case <-done:
		t.Fatal("还有在飞会话时 done 就关了：WaitSessions 会提前返回")
	default:
	}
	g.exit()
	select {
	case <-done:
	default:
		t.Fatal("最后一条会话退出后 done 没有关闭：WaitSessions 会多等一个期限")
	}
	if g.enter() {
		t.Fatal("封盘之后 enter 仍被接受")
	}
}
