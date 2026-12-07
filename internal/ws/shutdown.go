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
	if g.sealed && g.pending == 0 {
		select {
		case <-g.done:
		default:
			close(g.done)
		}
	}
}

func (g *sessionGate) seal() <-chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.sealed = true
	if g.pending == 0 {
		select {
		case <-g.done:
		default:
			close(g.done)
		}
	}
	return g.done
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
// 生产收尾链是 Shutdown → WaitSessions → cancel → WaitBackground → db.Close（cmd/server 的
// serve）；测试侧等价物是 internal/server 的 hubServer.settle。
//
// 封盘后 enter 一律被拒（升级请求直接 503）；切断用 CloseNow，因为 Close 会为每条连接等对端
// 回执（上限 5s），N 条串起来就不是停机时间了，而对端本来也要重连。
func (h *Hub) WaitSessions(ctx context.Context) error {
	done := h.gate.seal()
	h.closeLiveConns()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("ws: %d 条节点会话在期限内没有退出: %w", h.gate.pendingCount(), ctx.Err())
	}
}

func (h *Hub) trackConn(conn *websocket.Conn) {
	h.connsMu.Lock()
	h.liveConns[conn] = struct{}{}
	h.connsMu.Unlock()
}

func (h *Hub) untrackConn(conn *websocket.Conn) {
	h.connsMu.Lock()
	delete(h.liveConns, conn)
	h.connsMu.Unlock()
}

func (h *Hub) closeLiveConns() {
	h.connsMu.Lock()
	conns := make([]*websocket.Conn, 0, len(h.liveConns))
	for conn := range h.liveConns {
		conns = append(conns, conn)
	}
	h.connsMu.Unlock()
	for _, conn := range conns {
		_ = conn.CloseNow()
	}
}
