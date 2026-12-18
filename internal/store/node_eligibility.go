package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/zzjcool/anotify/internal/artifact"
	"github.com/zzjcool/anotify/internal/protocol"
)

type nodeFacts struct {
	nodes   []*Node
	configs map[string]nodeConfigSnapshot
}

type EligibilityQuery struct {
	Name    string
	Version int
	Spec    artifact.Spec
	Digest  string
}

type NodeEligibility struct {
	Eligible []*Node
	Reasons  map[string]string
}

func (d *DB) loadNodeFacts(ctx context.Context) (*nodeFacts, error) {

	nodes := []*Node{}
	rows, err := d.queryContext(ctx, `SELECT `+nodeColumns+` FROM nodes ORDER BY name, id`)
	if err != nil {
		return nil, fmt.Errorf("eligible nodes: list nodes: %w", err)
	}
	for rows.Next() {
		n, serr := scanNodeRow(rows)
		if serr != nil {
			rows.Close()
			return nil, serr
		}
		nodes = append(nodes, n)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("eligible nodes: iterate nodes: %w", err)
	}
	rows.Close()

	configs := map[string]nodeConfigSnapshot{}
	crows, err := d.queryContext(ctx,
		`SELECT node_id, namespaces, vars, local_vars, revision, applied_revision
		   FROM node_configs`)
	if err != nil {
		return nil, fmt.Errorf("eligible nodes: read node configs: %w", err)
	}
	for crows.Next() {
		var (
			nodeID, rawNamespaces, rawVars, rawLocalVars string
			revision, appliedRevision                    int64
		)
		if err := crows.Scan(&nodeID, &rawNamespaces, &rawVars, &rawLocalVars,
			&revision, &appliedRevision); err != nil {
			crows.Close()
			return nil, fmt.Errorf("eligible nodes: scan node config: %w", err)
		}
		snap := nodeConfigSnapshot{revision: revision, appliedRevision: appliedRevision}
		if snap.namespaces, err = decodeStringList(rawNamespaces); err != nil {
			crows.Close()
			return nil, fmt.Errorf("eligible nodes: %w", err)
		}
		if snap.vars, err = decodeStringMap(rawVars); err != nil {
			crows.Close()
			return nil, fmt.Errorf("eligible nodes: %w", err)
		}
		if snap.localVars, err = decodeStringMap(rawLocalVars); err != nil {
			crows.Close()
			return nil, fmt.Errorf("eligible nodes: %w", err)
		}
		configs[nodeID] = snap
	}
	if err := crows.Err(); err != nil {
		crows.Close()
		return nil, fmt.Errorf("eligible nodes: iterate node configs: %w", err)
	}
	crows.Close()

	return &nodeFacts{nodes: nodes, configs: configs}, nil
}

func (d *DB) deployedNodeIDs(ctx context.Context, namespaceID string, digests []string) (map[string]map[string]bool, error) {
	out := make(map[string]map[string]bool, len(digests))
	args := make([]any, 0, len(digests)+2)
	args = append(args, namespaceID)
	for _, digest := range digests {
		if _, seen := out[digest]; seen {
			continue
		}
		out[digest] = map[string]bool{}
		args = append(args, digest)
	}
	if len(args) == 1 {
		return out, nil
	}
	args = append(args, DeploymentApplied)
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(args)-2), ",")
	rows, err := d.queryContext(ctx,
		`SELECT `+deploymentDigestSQL+`, d.node_id FROM deployments d
		   JOIN capability_versions c ON c.id = d.capability_id
		  WHERE d.namespace_id = ? AND `+deploymentDigestSQL+` IN (`+placeholders+`) AND d.state = ?`,
		args...)
	if err != nil {
		return nil, fmt.Errorf("eligible nodes: read deployments: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var digest, nodeID string
		if err := rows.Scan(&digest, &nodeID); err != nil {
			return nil, fmt.Errorf("eligible nodes: scan deployment: %w", err)
		}
		if set := out[digest]; set != nil {
			set[nodeID] = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("eligible nodes: iterate deployments: %w", err)
	}
	return out, nil
}

func (f *nodeFacts) evaluate(namespaceName string, nsVars map[string]string, deployed map[string]bool,
	capName string, capVersion int, spec artifact.Spec) ([]*Node, map[string]string) {
	eligible := []*Node{}
	reasons := make(map[string]string, len(f.nodes))
	for _, n := range f.nodes {
		cfg, hasCfg := f.configs[n.ID]
		if !hasCfg {
			cfg = nodeConfigSnapshot{
				namespaces: []string{},
				vars:       map[string]string{},
				localVars:  map[string]string{},
			}
		}
		reason := nodeIneligibilityReason(n, cfg, nsVars, namespaceName, deployed[n.ID], capName, capVersion, spec)
		reasons[n.ID] = reason
		if reason == "" {
			eligible = append(eligible, n)
		}
	}
	return eligible, reasons
}

func (d *DB) EligibleNodesBatch(ctx context.Context, namespaceID string, queries []EligibilityQuery) ([]NodeEligibility, error) {
	if err := requireNamespace(namespaceID); err != nil {
		return nil, err
	}
	if len(queries) == 0 {
		return []NodeEligibility{}, nil
	}
	digests := make([]string, 0, len(queries))
	for _, q := range queries {
		if strings.TrimSpace(q.Digest) == "" {
			return nil, fmt.Errorf("eligible nodes batch: empty digest for %s@%d", q.Name, q.Version)
		}
		digests = append(digests, q.Digest)
	}

	namespaceName, err := d.namespaceSlug(ctx, namespaceID)
	if err != nil {
		return nil, fmt.Errorf("eligible nodes batch: %w", err)
	}
	nsVars, err := d.namespaceVarsQueried(ctx, namespaceID)
	if err != nil {
		return nil, fmt.Errorf("eligible nodes batch: %w", err)
	}
	facts, err := d.loadNodeFacts(ctx)
	if err != nil {
		return nil, err
	}
	deployed, err := d.deployedNodeIDs(ctx, namespaceID, digests)
	if err != nil {
		return nil, err
	}

	out := make([]NodeEligibility, len(queries))
	for i, q := range queries {
		eligible, reasons := facts.evaluate(namespaceName, nsVars, deployed[q.Digest], q.Name, q.Version, q.Spec)
		out[i] = NodeEligibility{Eligible: eligible, Reasons: reasons}
	}
	return out, nil
}

type nodeConfigSnapshot struct {
	namespaces      []string
	vars            map[string]string
	localVars       map[string]string
	revision        int64
	appliedRevision int64
}

func (d *DB) EligibleNodes(ctx context.Context, namespaceID string, spec artifact.Spec, digest string) ([]*Node, map[string]string, error) {
	if err := requireNamespace(namespaceID); err != nil {
		return nil, nil, err
	}
	if strings.TrimSpace(digest) == "" {
		return nil, nil, fmt.Errorf("eligible nodes: empty digest")
	}

	namespaceName, err := d.namespaceSlug(ctx, namespaceID)
	if err != nil {
		return nil, nil, fmt.Errorf("eligible nodes: %w", err)
	}

	capRow, err := getCapabilityIdentityByDigestOn(ctx, d, namespaceID, digest, CapabilityLive)
	if errors.Is(err, ErrNotFound) {
		return nil, nil, ErrNotFound
	}
	if err != nil {
		return nil, nil, fmt.Errorf("eligible nodes: read capability: %w", err)
	}
	capName, capVersion := capRow.Name, capRow.Version

	nsVars, err := d.namespaceVarsQueried(ctx, namespaceID)
	if err != nil {
		return nil, nil, fmt.Errorf("eligible nodes: %w", err)
	}

	return d.nodeEligibility(ctx, namespaceID, namespaceName, nsVars, capName, capVersion, spec, digest)
}

func (d *DB) EligibleNodesForTask(ctx context.Context, t *Task) ([]*Node, map[string]string, error) {
	if t == nil {
		return nil, nil, fmt.Errorf("eligible nodes for task: nil task")
	}
	if err := requireNamespace(t.NamespaceID); err != nil {
		return nil, nil, err
	}
	namespaceName, err := d.namespaceSlug(ctx, t.NamespaceID)
	if err != nil {
		return nil, nil, fmt.Errorf("eligible nodes for task %s: %w", t.ID, err)
	}
	capRow, err := getCapabilityByIDOn(ctx, d, t.NamespaceID, t.CapabilityID, CapabilityIncludingDeleted)
	if err != nil {
		return nil, nil, fmt.Errorf("eligible nodes for task %s: read capability: %w", t.ID, err)
	}
	capName, capVersion, spec := capRow.Name, capRow.Version, capRow.Spec
	digest := t.Digest
	if strings.TrimSpace(digest) == "" {
		return nil, map[string]string{}, nil
	}
	return d.nodeEligibility(ctx, t.NamespaceID, namespaceName, t.NamespaceVars, capName, capVersion, spec, digest)
}

func (d *DB) DeployCandidateNodes(ctx context.Context, namespaceID string) ([]*Node, error) {
	candidates, _, err := d.DeployCandidates(ctx, namespaceID)
	return candidates, err
}

func (d *DB) DeployCandidates(ctx context.Context, namespaceID string) ([]*Node, map[string]string, error) {
	if err := requireNamespace(namespaceID); err != nil {
		return nil, nil, err
	}
	namespaceName, err := d.namespaceSlug(ctx, namespaceID)
	if err != nil {
		return nil, nil, fmt.Errorf("deploy candidates: %w", err)
	}

	nodes := []*Node{}
	rows, err := d.queryContext(ctx, `SELECT `+nodeColumns+` FROM nodes ORDER BY name, id`)
	if err != nil {
		return nil, nil, fmt.Errorf("deploy candidates: list nodes: %w", err)
	}
	for rows.Next() {
		n, serr := scanNodeRow(rows)
		if serr != nil {
			rows.Close()
			return nil, nil, serr
		}
		nodes = append(nodes, n)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, nil, fmt.Errorf("deploy candidates: iterate nodes: %w", err)
	}
	rows.Close()

	authored := map[string][]string{}
	crows, err := d.queryContext(ctx, `SELECT node_id, namespaces FROM node_configs`)
	if err != nil {
		return nil, nil, fmt.Errorf("deploy candidates: read node configs: %w", err)
	}
	for crows.Next() {
		var nodeID, rawNamespaces string
		if err := crows.Scan(&nodeID, &rawNamespaces); err != nil {
			crows.Close()
			return nil, nil, fmt.Errorf("deploy candidates: scan node config: %w", err)
		}
		decoded, derr := decodeStringList(rawNamespaces)
		if derr != nil {
			crows.Close()
			return nil, nil, fmt.Errorf("deploy candidates: %w", derr)
		}
		authored[nodeID] = decoded
	}
	if err := crows.Err(); err != nil {
		crows.Close()
		return nil, nil, fmt.Errorf("deploy candidates: iterate node configs: %w", err)
	}
	crows.Close()

	out := []*Node{}
	excluded := map[string]string{}
	for _, n := range nodes {
		if n.Draining {
			excluded[n.ID] = protocol.DeployExcludedDraining
			continue
		}
		declared := normalizeNamespaceList(n.DeclaredNamespaces)
		if !namespacesAllow(declared, namespaceName) {
			excluded[n.ID] = protocol.DeployExcludedNamespaceNotDeclared
			continue
		}
		authorized, ok := authored[n.ID]
		if !ok {
			authorized = []string{}
		}
		if !namespacesAllow(normalizeNamespaceList(authorized), namespaceName) {
			excluded[n.ID] = protocol.DeployExcludedNamespaceUnauthorized
			continue
		}
		out = append(out, n)
	}
	return out, excluded, nil
}

func (d *DB) namespaceSlug(ctx context.Context, namespaceID string) (string, error) {
	var slug string
	err := d.QueryRowContext(ctx, `SELECT slug FROM namespaces WHERE id = ?`, namespaceID).Scan(&slug)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNamespaceNotFound
	}
	if err != nil {
		return "", fmt.Errorf("read namespace: %w", err)
	}
	return slug, nil
}

func (d *DB) namespaceVarsQueried(ctx context.Context, namespaceID string) (map[string]string, error) {
	out := map[string]string{}
	var raw string
	err := d.QueryRowContext(ctx,
		`SELECT vars FROM namespace_configs WHERE namespace_id = ?`, namespaceID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read namespace config: %w", err)
	}
	vars, derr := decodeStringMap(raw)
	if derr != nil {
		return nil, derr
	}
	return vars, nil
}

func (d *DB) nodeEligibility(ctx context.Context, namespaceID, namespaceName string, nsVars map[string]string,
	capName string, capVersion int, spec artifact.Spec, digest string) ([]*Node, map[string]string, error) {
	facts, err := d.loadNodeFacts(ctx)
	if err != nil {
		return nil, nil, err
	}
	deployed, err := d.deployedNodeIDs(ctx, namespaceID, []string{digest})
	if err != nil {
		return nil, nil, err
	}
	eligible, reasons := facts.evaluate(namespaceName, nsVars, deployed[digest], capName, capVersion, spec)
	return eligible, reasons, nil
}

func nodeIneligibilityReason(n *Node, cfg nodeConfigSnapshot, nsVars map[string]string,
	namespaceName string, deployed bool, capName string, capVersion int, spec artifact.Spec) string {
	if n.Status != NodeStatusOnline || n.Draining {
		return protocol.ConditionReasonNodeOffline
	}
	if !namespacesAllow(intersectNamespaces(cfg.namespaces, n.DeclaredNamespaces), namespaceName) {
		return protocol.ConditionReasonNamespaceUnauthorized
	}
	if cfg.appliedRevision != cfg.revision {
		return protocol.ConditionReasonConfigPending
	}
	if !deployed {
		return protocol.ConditionReasonNotDeployed
	}
	if commandMissing(n.DeclaredCapabilities, capName, capVersion, spec.Requires.Commands) {
		return protocol.ConditionReasonCommandMissing
	}
	for _, raw := range spec.Requires.Values {
		name, ok := varRefName(raw)
		if !ok {
			if strings.HasPrefix(strings.TrimSpace(raw), "vars.") {
				return protocol.ConditionReasonValueMissing
			}
			continue // 内置事实（status./metadata.）不参与匹配
		}
		_, localHit := cfg.localVars[name]
		_, nodeHit := cfg.vars[name]
		_, nsHit := nsVars[name]
		if !localHit && !nodeHit && !nsHit {
			return protocol.ConditionReasonValueMissing
		}
	}
	return ""
}

func commandMissing(declared []DeclaredCapability, capName string, capVersion int, required []string) bool {
	if len(required) == 0 {
		return false
	}
	found := make(map[string]bool, len(required))
	matched := false
	for i := range declared {
		if declared[i].Name != capName || declared[i].Version != capVersion {
			continue
		}
		matched = true
		for _, c := range declared[i].Commands {
			if c.Found {
				found[c.Name] = true
			}
		}
	}
	if !matched {
		return true
	}
	for _, want := range required {
		if !found[want] {
			return true
		}
	}
	return false
}

func NodeAvailabilityReason(reasons map[string]string) string {
	precedence := []string{
		protocol.ConditionReasonNamespaceUnauthorized,
		protocol.ConditionReasonConfigPending,
		protocol.ConditionReasonNotDeployed,
		protocol.ConditionReasonCommandMissing,
		protocol.ConditionReasonValueMissing,
		protocol.ConditionReasonNodeOffline,
	}
	sawEligible := false
	seenOnline := make(map[string]bool, len(precedence))
	offline := 0
	for _, reason := range reasons {
		if reason == "" {
			sawEligible = true
			continue
		}
		if reason == protocol.ConditionReasonNodeOffline {
			offline++
			continue
		}
		seenOnline[reason] = true
	}
	if sawEligible {
		return ""
	}
	if len(seenOnline) > 0 {
		for _, reason := range precedence {
			if seenOnline[reason] {
				return reason
			}
		}
		return protocol.ConditionReasonNoMatchingNode
	}
	if offline > 0 {
		return protocol.ConditionReasonNodeOffline
	}
	return protocol.ConditionReasonNoMatchingNode
}
