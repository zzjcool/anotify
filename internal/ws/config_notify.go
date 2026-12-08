package ws

// config_notify.go 是 `config.changed` 的中枢侧生产者（#569）：配置写库后必须主动叫节点
// 来 `config.get`，否则在线节点永远停在旧 revision（派发判定当 ConfigPending 排除）。

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/zzjcool/anotify/internal/logging"
	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/store"
)

const configNudgeInterval = 10 * time.Second

// NotifyConfigChanged 把「这台的默认值变了」推给它当前的会话：已对齐/离线都是 no-op。
func (h *Hub) NotifyConfigChanged(ctx context.Context, nodeID string) error {
	return h.pushConfigChanged(ctx, nodeID)
}

func (h *Hub) pushConfigChanged(ctx context.Context, nodeID string) error {
	if nodeID == "" {
		return nil
	}
	cfg, err := h.db.GetNodeConfig(ctx, nodeID)
	if errors.Is(err, store.ErrNotFound) {
		return nil // 节点已被删除：没有可应用的事实
	}
	if err != nil {
		return fmt.Errorf("notify config changed: read node config: %w", err)
	}
	if cfg.Revision == cfg.AppliedRevision {
		return nil // 没有待应用的变更（含「从来没有配置行」）
	}
	sess := h.session(nodeID)
	if sess == nil {
		return nil // 离线：下次 hello 会对齐
	}
	frame := &protocol.ConfigChangedFrame{
		Type:     protocol.FrameConfigChanged,
		Revision: strconv.FormatInt(cfg.Revision, 10),
	}
	if err := sess.Send(ctx, frame); err != nil {
		h.detachSessionOnWriteFailure(sess, err)
		return fmt.Errorf("notify config changed: node %s: %w", nodeID, err)
	}
	return nil
}

// nudgeStaleConfigs 起一轮兜底补推：异步 + per-node 节流，一条黑洞会话不占住派发 tick。
func (h *Hub) nudgeStaleConfigs(ctx context.Context) {
	for _, nodeID := range h.dueConfigNudges() {
		if !h.cfgNudges.TryAcquire(nodeID, struct{}{}) {
			continue
		}
		go logging.RunGuarded(h.log, "ws.config_nudge", func() {
			defer h.cfgNudges.Release(nodeID)
			if err := h.pushConfigChanged(ctx, nodeID); err != nil {
				h.log.Warn("config.changed nudge failed", "node_id", nodeID, "err", err)
			}
		})
	}
}

func (h *Hub) dueConfigNudges() []string {
	online := h.onlineNodeIDs()
	now := time.Now()
	h.cfgNudgeMu.Lock()
	defer h.cfgNudgeMu.Unlock()
	live := make(map[string]time.Time, len(online))
	due := make([]string, 0, len(online))
	for _, nodeID := range online {
		if at, seen := h.cfgNudgeAt[nodeID]; seen && now.Sub(at) < configNudgeInterval {
			live[nodeID] = at
			continue
		}
		live[nodeID] = now
		due = append(due, nodeID)
	}
	h.cfgNudgeAt = live
	return due
}

func (h *Hub) onlineNodeIDs() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	ids := make([]string, 0, len(h.sessions))
	for id := range h.sessions {
		ids = append(ids, id)
	}
	return ids
}
