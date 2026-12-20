package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

type PlacementSyncChange struct {
	NamespaceSlug string
	Capability    string
	Added         int
	Removed       int
	Retried       int
	Push          []*Deployment
}

type PlacementSyncResult struct {
	Changes []PlacementSyncChange
}

type placementSyncTarget struct {
	namespaceID   string
	namespaceSlug string
	name          string
	capabilityID  string
	version       int
	digest        string
	matchTags     []string
}

func (d *DB) SyncAutoPlacements(ctx context.Context, scopeNamespace, name string, retryFailed bool) (*PlacementSyncResult, error) {
	scopeNamespace = strings.TrimSpace(scopeNamespace)
	name = strings.TrimSpace(name)
	if scopeNamespace != "" {
		if err := requireNamespace(scopeNamespace); err != nil {
			return nil, err
		}
	}
	if name != "" && scopeNamespace == "" {
		return nil, fmt.Errorf("sync auto placements: namespace required for capability %q", name)
	}
	var retv0 *PlacementSyncResult
	if err := d.writeTx(ctx, "sync auto placements", func(ex txExec) error {
		targets, err := loadPlacementSyncTargetsOn(ctx, ex, scopeNamespace, name)
		if err != nil {
			return err
		}
		res := &PlacementSyncResult{Changes: []PlacementSyncChange{}}
		if len(targets) == 0 {
			retv0 = res
			return nil
		}
		nodes, authorized, err := loadPlacementSyncNodesOn(ctx, ex)
		if err != nil {
			return err
		}
		now := d.now()
		for _, target := range targets {
			expected := make([]*Node, 0, len(nodes))
			expectedSet := make(map[string]bool, len(nodes))
			for _, node := range nodes {
				if !placementSyncNodeMatches(node, authorized[node.ID], target.namespaceSlug, target.matchTags) {
					continue
				}
				expected = append(expected, node)
				expectedSet[node.ID] = true
			}
			rows, err := loadPlacementSyncDeploymentsOn(ctx, ex, target)
			if err != nil {
				return err
			}
			current := make(map[string]*Deployment, len(expected))
			removed := 0
			for _, row := range rows {
				if row.CapabilityID == target.capabilityID && row.Digest == target.digest {
					current[row.NodeID] = row
				}
				if !expectedSet[row.NodeID] {
					if _, err := ex.execContext(ctx, `DELETE FROM deployments WHERE id = ?`, row.ID); err != nil {
						return fmt.Errorf("sync placements: delete deployment %s: %w", row.ID, err)
					}
					removed++
				}
			}
			change := PlacementSyncChange{
				NamespaceSlug: target.namespaceSlug,
				Capability:    target.name,
				Removed:       removed,
				Push:          []*Deployment{},
			}
			for _, node := range expected {
				if row := current[node.ID]; row != nil {
					if retryFailed && row.State == DeploymentFailed {
						resExec, err := ex.execContext(ctx,
							`UPDATE deployments SET state = ?, reason = '', updated_at = ? WHERE id = ? AND state = ?`,
							DeploymentPending, now, row.ID, DeploymentFailed)
						if err != nil {
							return fmt.Errorf("sync placements: reset failed deployment %s: %w", row.ID, err)
						}
						if n, rerr := resExec.RowsAffected(); rerr != nil {
							return fmt.Errorf("sync placements: reset failed deployment %s rows: %w", row.ID, rerr)
						} else if n == 0 {
							continue
						}
						row.State = DeploymentPending
						row.Reason = ""
						row.UpdatedAt = now
						change.Retried++
						change.Push = append(change.Push, row)
					}
					continue
				}
				id := NewDeploymentID()
				resExec, err := ex.execContext(ctx,
					`INSERT INTO deployments (id, namespace_id, node_id, capability_id, digest, state, reason, created_at, updated_at)
					 VALUES (?,?,?,?,?,?,'',?,?)
					 ON CONFLICT(node_id, capability_id, digest) DO NOTHING`,
					id, target.namespaceID, node.ID, target.capabilityID, target.digest,
					DeploymentPending, now, now)
				if err != nil {
					return fmt.Errorf("sync placements: insert deployment for %s: %w", node.ID, err)
				}
				if n, rerr := resExec.RowsAffected(); rerr != nil {
					return fmt.Errorf("sync placements: insert deployment rows for %s: %w", node.ID, rerr)
				} else if n == 0 {
					continue
				}
				row := &Deployment{
					ID:           id,
					NamespaceID:  target.namespaceID,
					NodeID:       node.ID,
					CapabilityID: target.capabilityID,
					Capability:   target.name,
					Version:      target.version,
					Digest:       target.digest,
					State:        DeploymentPending,
					Reason:       "",
					CreatedAt:    now,
					UpdatedAt:    now,
				}
				change.Added++
				change.Push = append(change.Push, row)
			}
			if change.Added > 0 || change.Removed > 0 || change.Retried > 0 {
				res.Changes = append(res.Changes, change)
			}
		}
		retv0 = res
		return nil
	}); err != nil {
		return nil, err
	}
	return retv0, nil
}

func loadPlacementSyncTargetsOn(ctx context.Context, ex queryExec, namespaceID, name string) ([]placementSyncTarget, error) {
	query := `SELECT p.namespace_id, n.slug, p.name, p.match_tags
		FROM capability_placements p
		JOIN namespaces n ON n.id = p.namespace_id
	   WHERE p.mode = 'auto'`
	args := []any{}
	if namespaceID != "" {
		query += ` AND p.namespace_id = ?`
		args = append(args, namespaceID)
	}
	if name != "" {
		query += ` AND p.name = ?`
		args = append(args, name)
	}
	query += ` ORDER BY p.namespace_id, p.name, p.rowid`
	rows, err := ex.queryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("sync placements: list auto placements: %w", err)
	}
	placements := []placementSyncTarget{}
	for rows.Next() {
		var target placementSyncTarget
		var rawTags string
		if err := rows.Scan(&target.namespaceID, &target.namespaceSlug, &target.name, &rawTags); err != nil {
			rows.Close()
			return nil, fmt.Errorf("sync placements: scan auto placement: %w", err)
		}
		target.matchTags = []string{}
		if strings.TrimSpace(rawTags) != "" {
			if err := json.Unmarshal([]byte(rawTags), &target.matchTags); err != nil {
				rows.Close()
				return nil, fmt.Errorf("sync placements: decode match tags for %s: %w", target.name, err)
			}
		}
		if target.matchTags == nil {
			target.matchTags = []string{}
		}
		placements = append(placements, target)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("sync placements: iterate auto placements: %w", err)
	}
	rows.Close()
	out := make([]placementSyncTarget, 0, len(placements))
	for _, target := range placements {
		err := ex.queryRowContext(ctx,
			`SELECT id, version, digest FROM capability_versions
			  WHERE namespace_id = ? AND name = ? AND `+capabilityLivePredicate+`
			  ORDER BY version DESC LIMIT 1`,
			target.namespaceID, target.name).Scan(&target.capabilityID, &target.version, &target.digest)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("sync placements: latest capability for %s: %w", target.name, err)
		}
		out = append(out, target)
	}
	return out, nil
}

func loadPlacementSyncNodesOn(ctx context.Context, ex queryExec) ([]*Node, map[string][]string, error) {
	rows, err := ex.queryContext(ctx, `SELECT `+nodeColumns+` FROM nodes ORDER BY name, id`)
	if err != nil {
		return nil, nil, fmt.Errorf("sync placements: list nodes: %w", err)
	}
	nodes := []*Node{}
	for rows.Next() {
		node, serr := scanNodeRow(rows)
		if serr != nil {
			rows.Close()
			return nil, nil, serr
		}
		nodes = append(nodes, node)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, nil, fmt.Errorf("sync placements: iterate nodes: %w", err)
	}
	rows.Close()

	authorized := map[string][]string{}
	crows, err := ex.queryContext(ctx, `SELECT node_id, namespaces FROM node_configs`)
	if err != nil {
		return nil, nil, fmt.Errorf("sync placements: list node configs: %w", err)
	}
	defer crows.Close()
	for crows.Next() {
		var nodeID, rawNamespaces string
		if err := crows.Scan(&nodeID, &rawNamespaces); err != nil {
			return nil, nil, fmt.Errorf("sync placements: scan node config: %w", err)
		}
		decoded, derr := decodeStringList(rawNamespaces)
		if derr != nil {
			return nil, nil, fmt.Errorf("sync placements: %w", derr)
		}
		authorized[nodeID] = decoded
	}
	if err := crows.Err(); err != nil {
		return nil, nil, fmt.Errorf("sync placements: iterate node configs: %w", err)
	}
	return nodes, authorized, nil
}

func placementSyncNodeMatches(node *Node, authorized []string, namespaceSlug string, matchTags []string) bool {
	if node == nil || node.Draining {
		return false
	}
	if !namespacesAllow(normalizeNamespaceList(node.DeclaredNamespaces), namespaceSlug) {
		return false
	}
	if !namespacesAllow(normalizeNamespaceList(authorized), namespaceSlug) {
		return false
	}
	if len(matchTags) == 0 {
		return true
	}
	tags := make(map[string]bool, len(node.Tags))
	for _, tag := range node.Tags {
		tags[tag] = true
	}
	for _, want := range matchTags {
		if !tags[want] {
			return false
		}
	}
	return true
}

func loadPlacementSyncDeploymentsOn(ctx context.Context, ex queryExec, target placementSyncTarget) ([]*Deployment, error) {
	rows, err := ex.queryContext(ctx,
		`SELECT d.id, d.namespace_id, d.node_id, d.capability_id, `+deploymentDigestSQL+` AS digest,
		        d.state, d.reason, d.created_at, d.updated_at, c.name, c.version
		   FROM deployments d
		   JOIN capability_versions c ON c.id = d.capability_id
		  WHERE d.namespace_id = ? AND c.namespace_id = ? AND c.name = ?
		  ORDER BY d.node_id, d.id`,
		target.namespaceID, target.namespaceID, target.name)
	if err != nil {
		return nil, fmt.Errorf("sync placements: list deployments for %s: %w", target.name, err)
	}
	defer rows.Close()
	out := []*Deployment{}
	for rows.Next() {
		row, serr := scanDeploymentRow(rows)
		if serr != nil {
			return nil, serr
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sync placements: iterate deployments for %s: %w", target.name, err)
	}
	return out, nil
}
