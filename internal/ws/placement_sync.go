package ws

import (
	"context"
	"time"

	"github.com/zzjcool/anotify/internal/protocol"
)

const defaultPlacementSyncInterval = 5 * time.Second

func (h *Hub) SyncPlacements(ctx context.Context, namespaceID, name, reason string) error {
	return h.syncPlacementScope(ctx, namespaceID, name, reason, false, "", true)
}

func (h *Hub) TriggerPlacementSync(ctx context.Context, namespaceID, name, reason string) error {
	return h.syncPlacementScope(ctx, namespaceID, name, reason, false, "", false)
}

func (h *Hub) RetryPlacementSync(ctx context.Context, namespaceID, name, reason string) error {
	return h.syncPlacementScope(ctx, namespaceID, name, reason, true, "", true)
}

func (h *Hub) syncPlacementScope(ctx context.Context, namespaceID, name, reason string, retryFailed bool, skipNodeID string, logError bool) error {
	result, err := h.db.SyncAutoPlacements(ctx, namespaceID, name, retryFailed)
	if err != nil {
		if logError {
			h.log.Warn("placement sync failed",
				"event", "ws.placement.sync_failed",
				"reason", reason,
				"namespace_id", namespaceID,
				"capability", name,
				"added", 0,
				"removed", 0,
				"pushed", 0,
				"failed", 0,
				"err", err)
		}
		return err
	}
	for _, change := range result.Changes {
		pushed, failed := 0, 0
		for _, dep := range change.Push {
			if dep == nil {
				continue
			}
			if skipNodeID != "" && dep.NodeID == skipNodeID {
				continue
			}
			sess := h.session(dep.NodeID)
			if sess == nil {
				continue
			}
			frame := &protocol.CapabilityDeployFrame{
				Type:      protocol.FrameCapabilityDeploy,
				RequestID: deployRequestID(dep.ID),
				DeployRefs: protocol.DeployRefs{
					Namespace: change.NamespaceSlug,
					Name:      dep.Capability,
					Version:   dep.Version,
					Digest:    dep.Digest,
				},
			}
			if err := sess.Send(ctx, frame); err != nil {
				h.detachSessionOnWriteFailure(sess, err)
				failed++
				h.log.Warn("placement deploy push failed",
					"event", "ws.placement.push_failed",
					"reason", reason,
					"namespace", change.NamespaceSlug,
					"capability", change.Capability,
					"node_id", dep.NodeID,
					"deployment_id", dep.ID,
					"added", change.Added,
					"removed", change.Removed,
					"pushed", pushed,
					"failed", failed,
					"err", err)
				continue
			}
			pushed++
		}
		if change.Added > 0 || change.Removed > 0 || change.Retried > 0 || failed > 0 {
			h.log.Info("placement deployments synced",
				"event", "ws.placement.synced",
				"reason", reason,
				"namespace", change.NamespaceSlug,
				"capability", change.Capability,
				"added", change.Added,
				"removed", change.Removed,
				"retried", change.Retried,
				"pushed", pushed,
				"failed", failed)
		}
	}
	return nil
}
