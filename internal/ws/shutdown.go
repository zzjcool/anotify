package ws

import (
	"context"
	"fmt"
	"sync"

	"github.com/coder/websocket"
)

type sessionGate struct {
	mu      sync.Mutex
	sealed  bool
	pending int
	done    chan struct{}
}

func (g *sessionGate) doneLocked() chan struct{} {
	if g.done == nil {
		g.done = make(chan struct{})
	}
	return g.done
}

func (g *sessionGate) closeIfIdleLocked() {
	if !g.sealed || g.pending > 0 {
		return
	}
	select {
	case <-g.doneLocked():
	default:
		close(g.doneLocked())
	}
}

func (g *sessionGate) enter() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.sealed {
		return false
	}
	g.pending++
	return true
}

func (g *sessionGate) exit() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.pending > 0 {
		g.pending--
	}
	g.closeIfIdleLocked()
}

func (g *sessionGate) seal() <-chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.sealed = true
	g.closeIfIdleLocked()
	return g.doneLocked()
}

func (g *sessionGate) isSealed() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.sealed
}

func (g *sessionGate) pendingCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.pending
}

// WaitSessions 封盘（此后不再接新的节点连接）、切断现存连接，并等每条会话的 ServeHTTP
// 返回：detach 的 MarkNodeOffline / MarkInstancesDead 是同步写在这个返回之前的，所以它
// 返回即「这批会话的库写已落」——db.Close() 因此不会再撞上它们（#948）。
//
// 生产收尾链是 Shutdown → WaitSessions → cancel → WaitInflight → WaitBackground → db.Close（cmd/server 的
// serve）；测试侧等价物是 internal/server 的 hubServer.settle。
//
// 封盘与 liveConns 快照必须在同一把 connsMu 里完成：Shutdown 放行被 hijack 的连接，所以
// 「已 Accept、还没登记」的连接是真实窗口，事后再快照就会漏掉它（它随后照样 hello/attach，
// 活过 db.Close，#948 review）。此后 trackConn 在 connsMu 内一律拒绝并 CloseNow。
//
// 封盘后 enter 一律被拒（升级请求直接 503）；切断用 CloseNow，因为 Close 会为每条连接等对端
// 回执（上限 5s），N 条串起来就不是停机时间了，而对端本来也要重连。
func (h *Hub) WaitSessions(ctx context.Context) error {
	h.connsMu.Lock()
	done := h.gate.seal()
	conns := make([]*websocket.Conn, 0, len(h.liveConns))
	for conn := range h.liveConns {
		conns = append(conns, conn)
	}
	h.connsMu.Unlock()
	for _, conn := range conns {
		_ = conn.CloseNow()
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("ws: %d 条节点会话在期限内没有退出: %w", h.gate.pendingCount(), ctx.Err())
	}
}

func (h *Hub) trackConn(conn *websocket.Conn) bool {
	h.connsMu.Lock()
	defer h.connsMu.Unlock()
	if h.gate.isSealed() {
		_ = conn.CloseNow()
		return false
	}
	h.liveConns[conn] = struct{}{}
	return true
}

func (h *Hub) untrackConn(conn *websocket.Conn) {
	h.connsMu.Lock()
	delete(h.liveConns, conn)
	h.connsMu.Unlock()
}
