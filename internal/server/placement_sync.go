package server

import "context"

func syncPlacementAfterWrite(d *serverDeps, ctx context.Context, namespaceID, name, reason string) {
	if d == nil || d.Hub == nil {
		return
	}
	syncCtx, stop := compensationContext(ctx)
	defer stop()
	if err := d.Hub.TriggerPlacementSync(syncCtx, namespaceID, name, reason); err != nil {
		d.logger().Warn("placement sync after write failed",
			"event", "api.placement.sync_failed",
			"reason", reason,
			"namespace_id", namespaceID,
			"capability", name,
			"added", 0,
			"removed", 0,
			"pushed", 0,
			"failed", 0,
			"err", err)
	}
}
