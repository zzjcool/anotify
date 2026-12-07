package store

// 可用性判定的批量读面（#962）：一次读齐节点事实 + 按 digest 一次取部署，判定核心仍是 nodeIneligibilityReason。

import (
	"context"
	"fmt"
	"strings"

	"github.com/zzjcool/anotify/internal/artifact"
)

// nodeFacts 是可用性判定的集群级输入：全部节点行 + 逐节点配置快照，可跨多个能力复用。
type nodeFacts struct {
	nodes   []*Node
	configs map[string]nodeConfigSnapshot
}

// EligibilityQuery 是批量判定里的一项：能力身份 + 正文 + digest（digest 必须非空，
// 没有产物的能力由调用方自行投影，与 EligibleNodes 对空 digest 报错同一条判据）。
type EligibilityQuery struct {
	Name    string
	Version int
	Spec    artifact.Spec
	Digest  string
}

// NodeEligibility 是一个能力的可用性判定结果，与 EligibleNodes 的两个返回值同形。
type NodeEligibility struct {
	Eligible []*Node
	Reasons  map[string]string
}

// loadNodeFacts 用两条语句读齐集群级节点事实。
func (d *DB) loadNodeFacts(ctx context.Context) (*nodeFacts, error) {
	// 只读路径**不**开事务：DSN 是 `_txlock=immediate`，读事务会先拿写锁，把并发派发
	// 串行化。每条查询各读最新快照，最坏情况只是某个 reason 用到另一秒的配置。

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

// deployedNodeIDs 一次查出「哪些节点持有这些 digest」（state=applied 才算持有）。
//
// digest 取能力行（deploymentDigestSQL）：deployments.digest 是建行时的副本（审计用），
// 对账、重推、回执校验都按能力行走——派发这里读副本就会与它们分叉（#797 review）。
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

// evaluate 在给定节点事实下逐节点算可用性（判定只有 nodeIneligibilityReason 一份）。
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

// EligibleNodesBatch 是 EligibleNodes 的批量版：一页能力共用同一次节点/配置/部署读，
// 语句数与能力条数无关（EligibleNodes 是每能力 N 条）。返回切片与 queries 一一对应。
func (d *DB) EligibleNodesBatch(ctx context.Context, namespaceID string, queries []EligibilityQuery) ([]NodeEligibility, error) {
	if len(queries) == 0 {
		return []NodeEligibility{}, nil
	}
	if namespaceID == "" || namespaceID == AllNamespaces {
		return nil, ErrNamespaceRequired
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
