package ws

import (
	"context"
	"testing"

	"github.com/coder/websocket"

	"github.com/zzjcool/anotify/internal/store"
)

func TestDrainingSurvivesReconnect(t *testing.T) {
	e := newEnv(t)
	conn := e.dial(t) // hello → online
	ctx := context.Background()
	if _, err := e.db.SetNodeDraining(ctx, e.node.ID, true, "ops"); err != nil {
		t.Fatalf("drain: %v", err)
	}

	if err := conn.Close(websocket.StatusNormalClosure, "reconnect"); err != nil {
		t.Fatalf("close: %v", err)
	}
	if left, ok := e.settle.wait(sessionSettleLimit); !ok {
		t.Fatalf("关连接后仍有 %d 条会话没退出", left)
	}
	n, err := e.db.GetNode(ctx, e.node.ID)
	if err != nil {
		t.Fatalf("get node after disconnect: %v", err)
	}
	if !n.Draining || n.Status != store.NodeStatusOffline {
		t.Fatalf("断线只该改连接态: %+v", n)
	}

	e.reconnect(t, nil)
	n, err = e.db.GetNode(ctx, e.node.ID)
	if err != nil {
		t.Fatalf("get node after reconnect: %v", err)
	}
	if !n.Draining {
		t.Fatalf("重连把排空意图冲掉了（#868）: %+v", n)
	}
	if n.Status != store.NodeStatusOnline {
		t.Fatalf("重连后连接态 = %q，want online", n.Status)
	}

	if _, err := e.db.SetNodeDraining(ctx, e.node.ID, false, ""); err != nil {
		t.Fatalf("undrain: %v", err)
	}
	if n, _ := e.db.GetNode(ctx, e.node.ID); n.Draining || n.Status != store.NodeStatusOnline {
		t.Fatalf("undrain 只清意图、不改连接态: %+v", n)
	}
}
