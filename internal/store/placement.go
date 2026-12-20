package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/zzjcool/anotify/internal/protocol"
)

const (
	PlacementModeManual = "manual"
	PlacementModeAuto   = "auto"

	PlacementMatchTagsMax    = 16
	PlacementMatchTagMaxLen  = 32
	PlacementNodeTagMaxLen   = 32
	PlacementNodeTagMaxCount = 16

	PlacementNodeStateDeployed = "deployed"
	PlacementNodeStateStale    = "stale"
	PlacementNodeStatePending  = "pending"
	PlacementNodeStateFailed   = "failed"
	PlacementNodeStateMissing  = "missing"

	PlacementExcludedDraining              = protocol.DeployExcludedDraining
	PlacementExcludedNamespaceUnauthorized = protocol.DeployExcludedNamespaceUnauthorized
	PlacementExcludedNamespaceNotDeclared  = protocol.DeployExcludedNamespaceNotDeclared
	PlacementExcludedTagMismatch           = "tag_mismatch"
)

var placementTagPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

type CapabilityPlacement struct {
	ID              string
	NamespaceID     string
	Name            string
	Mode            string
	MatchTags       []string
	ResourceVersion int64
	UpdatedAt       int64
	UpdatedBy       string
}

type CapabilityPlacementSpec struct {
	Mode      string
	MatchTags []string
}

type PlacementMatchedNode struct {
	Name   string   `json:"name"`
	Online bool     `json:"online"`
	Tags   []string `json:"tags"`
	State  string   `json:"state"`
}

type PlacementExcludedNode struct {
	Name        string   `json:"name"`
	Reason      string   `json:"reason"`
	MissingTags []string `json:"missingTags"`
}

type CapabilityPlacementStatus struct {
	MatchedNodes  []PlacementMatchedNode  `json:"matchedNodes"`
	ExcludedNodes []PlacementExcludedNode `json:"excludedNodes"`
}

type capabilityPlacementAPI interface {
	GetCapabilityPlacement(context.Context, string, string) (*CapabilityPlacement, error)
	PutCapabilityPlacement(context.Context, string, string, CapabilityPlacementSpec, string, string) (*CapabilityPlacement, error)
	PlacementStatus(context.Context, string, string, CapabilityPlacementSpec) (*CapabilityPlacementStatus, error)
}

var _ capabilityPlacementAPI = (*DB)(nil)

func DefaultCapabilityPlacementSpec() CapabilityPlacementSpec {
	return CapabilityPlacementSpec{Mode: PlacementModeManual, MatchTags: []string{}}
}

func ValidateNodeTags(tags []string) error {
	if len(tags) > PlacementNodeTagMaxCount {
		return fmt.Errorf("%w: tags 最多 %d 个，实际 %d", ErrConfigInvalid, PlacementNodeTagMaxCount, len(tags))
	}
	seen := make(map[string]bool, len(tags))
	for i, raw := range tags {
		if strings.TrimSpace(raw) == "" {
			return fmt.Errorf("%w: tags[%d] 不能为空", ErrConfigInvalid, i)
		}
		if len(raw) > PlacementNodeTagMaxLen {
			return fmt.Errorf("%w: tags[%d] 长度不能超过 %d（实际 %d）", ErrConfigInvalid, i, PlacementNodeTagMaxLen, len(raw))
		}
		if !placementTagPattern.MatchString(raw) {
			return fmt.Errorf("%w: tags[%d] %q 不合法（需匹配 ^[a-z0-9][a-z0-9._-]*$）", ErrConfigInvalid, i, raw)
		}
		if seen[raw] {
			return fmt.Errorf("%w: tags[%d] 重复 %q", ErrConfigInvalid, i, raw)
		}
		seen[raw] = true
	}
	return nil
}

func normalizePlacementSpec(spec CapabilityPlacementSpec) (CapabilityPlacementSpec, error) {
	mode := strings.TrimSpace(spec.Mode)
	if mode != PlacementModeManual && mode != PlacementModeAuto {
		return CapabilityPlacementSpec{}, fmt.Errorf("%w: mode 必须是 manual 或 auto，实际 %q", ErrConfigInvalid, spec.Mode)
	}
	tags := make([]string, 0, len(spec.MatchTags))
	seen := make(map[string]bool, len(spec.MatchTags))
	for i, raw := range spec.MatchTags {
		tag := strings.TrimSpace(raw)
		if tag == "" {
			return CapabilityPlacementSpec{}, fmt.Errorf("%w: matchTags[%d] 不能为空", ErrConfigInvalid, i)
		}
		if len(tag) > PlacementMatchTagMaxLen {
			return CapabilityPlacementSpec{}, fmt.Errorf("%w: matchTags[%d] 长度不能超过 %d（实际 %d）", ErrConfigInvalid, i, PlacementMatchTagMaxLen, len(tag))
		}
		if !placementTagPattern.MatchString(tag) {
			return CapabilityPlacementSpec{}, fmt.Errorf("%w: matchTags[%d] %q 不合法（需匹配 ^[a-z0-9][a-z0-9._-]*$）", ErrConfigInvalid, i, raw)
		}
		if seen[tag] {
			continue
		}
		seen[tag] = true
		tags = append(tags, tag)
	}
	if len(tags) > PlacementMatchTagsMax {
		return CapabilityPlacementSpec{}, fmt.Errorf("%w: matchTags 最多 %d 个，实际 %d", ErrConfigInvalid, PlacementMatchTagsMax, len(tags))
	}
	if mode == PlacementModeManual && len(tags) > 0 {
		return CapabilityPlacementSpec{}, fmt.Errorf("%w: manual 模式不接受 matchTags（必须为空数组）", ErrConfigInvalid)
	}
	return CapabilityPlacementSpec{Mode: mode, MatchTags: tags}, nil
}

func (d *DB) GetCapabilityPlacement(ctx context.Context, namespaceID, name string) (*CapabilityPlacement, error) {
	if err := requireNamespace(namespaceID); err != nil {
		return nil, err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, ErrNotFound
	}
	if _, err := getCapabilityLatestOn(ctx, d, namespaceID, name); err != nil {
		return nil, err
	}
	p, err := getCapabilityPlacementOn(ctx, d, namespaceID, name)
	if err != nil {
		return nil, err
	}
	if p == nil {
		spec := DefaultCapabilityPlacementSpec()
		p = &CapabilityPlacement{
			NamespaceID: namespaceID,
			Name:        name,
			Mode:        spec.Mode,
			MatchTags:   spec.MatchTags,
		}
	}
	return p, nil
}

func getCapabilityPlacementOn(ctx context.Context, ex queryExec, namespaceID, name string) (*CapabilityPlacement, error) {
	var p CapabilityPlacement
	var rawTags string
	err := ex.queryRowContext(ctx,
		`SELECT id, namespace_id, name, mode, match_tags, resource_version, updated_at, updated_by
		   FROM capability_placements WHERE namespace_id = ? AND name = ?`,
		namespaceID, name).Scan(&p.ID, &p.NamespaceID, &p.Name, &p.Mode, &rawTags, &p.ResourceVersion, &p.UpdatedAt, &p.UpdatedBy)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read capability placement: %w", err)
	}
	tags := []string{}
	if strings.TrimSpace(rawTags) != "" {
		if err := json.Unmarshal([]byte(rawTags), &tags); err != nil {
			return nil, fmt.Errorf("decode capability placement match tags: %w", err)
		}
	}
	if tags == nil {
		tags = []string{}
	}
	p.MatchTags = tags
	return &p, nil
}

func (d *DB) PutCapabilityPlacement(ctx context.Context, namespaceID, name string, spec CapabilityPlacementSpec, expectedVersion, actor string) (*CapabilityPlacement, error) {
	if err := requireNamespace(namespaceID); err != nil {
		return nil, err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, ErrNotFound
	}
	norm, err := normalizePlacementSpec(spec)
	if err != nil {
		return nil, err
	}
	rawTags, err := json.Marshal(norm.MatchTags)
	if err != nil {
		return nil, fmt.Errorf("encode capability placement match tags: %w", err)
	}
	var retv0 *CapabilityPlacement
	if err := d.writeTx(ctx, "put capability placement", func(ex txExec) error {
		if _, err := getCapabilityLatestOn(ctx, ex, namespaceID, name); err != nil {
			return err
		}
		cur, err := getCapabilityPlacementOn(ctx, ex, namespaceID, name)
		if err != nil {
			return err
		}
		now := d.now()
		if cur == nil {
			if strings.TrimSpace(expectedVersion) != "" {
				if _, _, perr := parseResourceVersion(expectedVersion); perr != nil {
					return perr
				}
				return fmt.Errorf("%w: placement does not exist", ErrResourceVersionConflict)
			}
			p := &CapabilityPlacement{
				ID:              newID("cpl"),
				NamespaceID:     namespaceID,
				Name:            name,
				Mode:            norm.Mode,
				MatchTags:       norm.MatchTags,
				ResourceVersion: 1,
				UpdatedAt:       now,
				UpdatedBy:       actor,
			}
			if _, err := ex.execContext(ctx,
				`INSERT INTO capability_placements (id, namespace_id, name, mode, match_tags, resource_version, updated_at, updated_by)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
				p.ID, p.NamespaceID, p.Name, p.Mode, string(rawTags), p.ResourceVersion, p.UpdatedAt, p.UpdatedBy); err != nil {
				return fmt.Errorf("insert capability placement: %w", err)
			}
			retv0 = p
			return nil
		}
		if err := checkResourceVersion(expectedVersion, cur.ID, cur.ResourceVersion); err != nil {
			return err
		}
		next := *cur
		next.Mode = norm.Mode
		next.MatchTags = norm.MatchTags
		next.ResourceVersion = cur.ResourceVersion + 1
		next.UpdatedAt = now
		next.UpdatedBy = actor
		res, err := ex.execContext(ctx,
			`UPDATE capability_placements SET mode = ?, match_tags = ?, resource_version = ?, updated_at = ?, updated_by = ?
			   WHERE id = ? AND namespace_id = ? AND name = ? AND resource_version = ?`,
			next.Mode, string(rawTags), next.ResourceVersion, next.UpdatedAt, next.UpdatedBy,
			cur.ID, namespaceID, name, cur.ResourceVersion)
		if err != nil {
			return fmt.Errorf("update capability placement: %w", err)
		}
		if err := requireCASRow(res, cur.ID, cur.ResourceVersion); err != nil {
			return err
		}
		retv0 = &next
		return nil
	}); err != nil {
		return nil, err
	}
	return retv0, nil
}

func (d *DB) PlacementStatus(ctx context.Context, namespaceID, name string, spec CapabilityPlacementSpec) (*CapabilityPlacementStatus, error) {
	if err := requireNamespace(namespaceID); err != nil {
		return nil, err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, ErrNotFound
	}
	row, err := d.GetCapabilityLatest(ctx, namespaceID, name)
	if err != nil {
		return nil, err
	}
	norm, err := normalizePlacementSpec(spec)
	if err != nil {
		return nil, err
	}
	out := &CapabilityPlacementStatus{
		MatchedNodes:  []PlacementMatchedNode{},
		ExcludedNodes: []PlacementExcludedNode{},
	}
	if norm.Mode != PlacementModeAuto {
		return out, nil
	}
	candidates, excluded, err := d.DeployCandidates(ctx, namespaceID)
	if err != nil {
		return nil, err
	}
	allNodes, err := d.ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	deployments, err := d.ListDeploymentsByCapabilityName(ctx, namespaceID, name)
	if err != nil {
		return nil, err
	}
	states := placementNodeStates(deployments, row.Digest)
	ruleTags := make(map[string]bool, len(norm.MatchTags))
	for _, tag := range norm.MatchTags {
		ruleTags[tag] = true
	}
	type matchedEntry struct {
		node  *Node
		state string
	}
	type excludedEntry struct {
		node    *Node
		reason  string
		missing []string
	}
	matchedEntries := make([]matchedEntry, 0, len(candidates))
	excludedEntries := make([]excludedEntry, 0, len(excluded))
	for _, node := range candidates {
		if node == nil {
			continue
		}
		nodeTags := make(map[string]bool, len(node.Tags))
		for _, tag := range node.Tags {
			nodeTags[tag] = true
		}
		missing := make([]string, 0)
		for tag := range ruleTags {
			if !nodeTags[tag] {
				missing = append(missing, tag)
			}
		}
		if len(missing) > 0 {
			sort.Strings(missing)
			excludedEntries = append(excludedEntries, excludedEntry{
				node:    node,
				reason:  PlacementExcludedTagMismatch,
				missing: missing,
			})
			continue
		}
		state := states[node.ID]
		if state == "" {
			state = PlacementNodeStateMissing
		}
		matchedEntries = append(matchedEntries, matchedEntry{node: node, state: state})
	}
	for _, node := range allNodes {
		if node == nil {
			continue
		}
		if reason, ok := excluded[node.ID]; ok {
			excludedEntries = append(excludedEntries, excludedEntry{
				node:    node,
				reason:  reason,
				missing: []string{},
			})
		}
	}
	sort.SliceStable(matchedEntries, func(i, j int) bool {
		if matchedEntries[i].node.Name != matchedEntries[j].node.Name {
			return matchedEntries[i].node.Name < matchedEntries[j].node.Name
		}
		return matchedEntries[i].node.ID < matchedEntries[j].node.ID
	})
	sort.SliceStable(excludedEntries, func(i, j int) bool {
		if excludedEntries[i].node.Name != excludedEntries[j].node.Name {
			return excludedEntries[i].node.Name < excludedEntries[j].node.Name
		}
		return excludedEntries[i].node.ID < excludedEntries[j].node.ID
	})
	for _, entry := range matchedEntries {
		tags := []string{}
		if entry.node.Tags != nil {
			tags = append(tags, entry.node.Tags...)
		}
		out.MatchedNodes = append(out.MatchedNodes, PlacementMatchedNode{
			Name:   entry.node.Name,
			Online: entry.node.Status == NodeStatusOnline,
			Tags:   tags,
			State:  entry.state,
		})
	}
	for _, entry := range excludedEntries {
		missing := entry.missing
		if missing == nil {
			missing = []string{}
		}
		out.ExcludedNodes = append(out.ExcludedNodes, PlacementExcludedNode{
			Name:        entry.node.Name,
			Reason:      entry.reason,
			MissingTags: missing,
		})
	}
	return out, nil
}

func placementNodeStates(rows []*Deployment, digest string) map[string]string {
	const (
		rankMissing = iota
		rankFailed
		rankPending
		rankStale
		rankDeployed
	)
	out := make(map[string]string, len(rows))
	ranks := make(map[string]int, len(rows))
	for _, row := range rows {
		if row == nil || row.NodeID == "" {
			continue
		}
		state, rank := PlacementNodeStateMissing, rankMissing
		switch row.State {
		case DeploymentApplied:
			if row.Digest == digest {
				state, rank = PlacementNodeStateDeployed, rankDeployed
			} else {
				state, rank = PlacementNodeStateStale, rankStale
			}
		case DeploymentPending:
			state, rank = PlacementNodeStatePending, rankPending
		case DeploymentFailed:
			state, rank = PlacementNodeStateFailed, rankFailed
		}
		if current, seen := ranks[row.NodeID]; seen && current >= rank {
			continue
		}
		ranks[row.NodeID] = rank
		out[row.NodeID] = state
	}
	return out
}
