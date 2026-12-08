package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/zzjcool/anotify/internal/protocol"
)

func NewNodeToken() (token, hash string, err error) {
	var b [24]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", "", fmt.Errorf("generate node token: %w", err)
	}
	token = "ant_node_" + base64.RawURLEncoding.EncodeToString(b[:])
	return token, HashNodeToken(token), nil
}

func HashNodeToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

var nodeNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

func ValidateNodeName(name string) string {
	if strings.TrimSpace(name) == "" {
		return "name 必填（节点名不能为空或全为空白字符）"
	}
	if len(name) > NodeNameMaxLen {
		return fmt.Sprintf("name 长度不能超过 %d 个字符（当前 %d 个）", NodeNameMaxLen, len(name))
	}
	if !nodeNamePattern.MatchString(name) {
		return fmt.Sprintf("name 「%s」不合法：只能包含小写字母、数字、点（.）、下划线（_）、"+
			"短横线（-），长度 1..%d，且必须以字母或数字开头", name, NodeNameMaxLen)
	}
	return ""
}

const nodeColumns = `id, name, tags, status, draining, drained_at, drained_by, token_hash,
	max_instances, max_concurrency, last_seen_at, created_at, agent_version, agent_commit, agent_upgrade,
	supervisor,
	facts, declared_capabilities, declared_namespaces,
	COALESCE((SELECT c.resource_version FROM node_configs c WHERE c.node_id = nodes.id), 1)`

func scanNodeRow(rows scanner) (*Node, error) {
	var (
		n                         Node
		tags, agentUpgrade, facts string
		declaredCaps, declaredNS  string
	)
	if err := rows.Scan(&n.ID, &n.Name, &tags, &n.Status, &n.Draining, &n.DrainedAt, &n.DrainedBy, &n.TokenHash,
		&n.MaxInstances, &n.MaxConcurrency, &n.LastSeenAt, &n.CreatedAt,
		&n.AgentVersion, &n.AgentCommit, &agentUpgrade, &n.Supervisor,
		&facts, &declaredCaps, &declaredNS, &n.ResourceVersion); err != nil {
		return nil, fmt.Errorf("scan node: %w", err)
	}
	if err := json.Unmarshal([]byte(tags), &n.Tags); err != nil {
		return nil, fmt.Errorf("decode node tags: %w", err)
	}
	if n.Tags == nil {
		n.Tags = []string{}
	}
	if agentUpgrade != "" && agentUpgrade != "{}" {
		if err := json.Unmarshal([]byte(agentUpgrade), &n.AgentUpgrade); err != nil {
			return nil, fmt.Errorf("decode node agent upgrade: %w", err)
		}
	}
	if strings.TrimSpace(facts) != "" && facts != "{}" {
		if err := json.Unmarshal([]byte(facts), &n.Facts); err != nil {
			return nil, fmt.Errorf("decode node facts: %w", err)
		}
	}
	if strings.TrimSpace(declaredCaps) != "" {
		if err := json.Unmarshal([]byte(declaredCaps), &n.DeclaredCapabilities); err != nil {
			return nil, fmt.Errorf("decode node declared capabilities: %w", err)
		}
	}
	if n.DeclaredCapabilities == nil {
		n.DeclaredCapabilities = []DeclaredCapability{}
	}
	for i := range n.DeclaredCapabilities {
		if n.DeclaredCapabilities[i].Commands == nil {
			n.DeclaredCapabilities[i].Commands = []protocol.HelloCommand{}
		}
	}
	namespaces, err := decodeStringList(declaredNS)
	if err != nil {
		return nil, fmt.Errorf("decode node declared namespaces: %w", err)
	}
	n.DeclaredNamespaces = namespaces
	return &n, nil
}

func (d *DB) CreateNode(ctx context.Context, n *Node) (token string, err error) {
	if n == nil {
		return "", fmt.Errorf("create node: nil")
	}
	if strings.TrimSpace(n.Name) == "" {
		return "", fmt.Errorf("create node: empty name")
	}
	if n.TokenHash == "" {
		token, n.TokenHash, err = NewNodeToken()
		if err != nil {
			return "", err
		}
	}
	if n.MaxInstances <= 0 {
		n.MaxInstances = DefaultMaxInstances
	}
	if n.MaxConcurrency <= 0 {
		n.MaxConcurrency = DefaultMaxConcurrency
	}
	if n.Status == "" {
		n.Status = NodeStatusOffline
	}
	if n.CreatedAt == 0 {
		n.CreatedAt = Now()
	}
	if n.ResourceVersion == 0 {
		n.ResourceVersion = 1
	}
	if n.Tags == nil {
		n.Tags = []string{}
	}
	if n.DeclaredCapabilities == nil {
		n.DeclaredCapabilities = []DeclaredCapability{}
	}
	if n.DeclaredNamespaces == nil {
		n.DeclaredNamespaces = []string{}
	}
	tagsJSON, err := json.Marshal(n.Tags)
	if err != nil {
		return "", fmt.Errorf("marshal node tags: %w", err)
	}
	factsJSON, err := json.Marshal(n.Facts)
	if err != nil {
		return "", fmt.Errorf("marshal node facts: %w", err)
	}
	capsJSON, err := json.Marshal(n.DeclaredCapabilities)
	if err != nil {
		return "", fmt.Errorf("marshal node declared capabilities: %w", err)
	}
	namespacesJSON, err := marshalStringList(n.DeclaredNamespaces)
	if err != nil {
		return "", err
	}
	if n.ID == "" {
		n.ID = NewNodeID()
	}
	upgradeJSON, err := json.Marshal(n.AgentUpgrade)
	if err != nil {
		return "", fmt.Errorf("marshal node agent upgrade: %w", err)
	}
	if _, err := d.ExecContext(ctx,
		`INSERT INTO nodes
		   (id, name, tags, status, draining, drained_at, drained_by, token_hash,
		    max_instances, max_concurrency, last_seen_at, created_at, agent_version, agent_commit, agent_upgrade,
		    supervisor, facts, declared_capabilities, declared_namespaces, resource_version)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		n.ID, n.Name, string(tagsJSON), n.Status, boolToInt(n.Draining), n.DrainedAt, n.DrainedBy, n.TokenHash,
		n.MaxInstances, n.MaxConcurrency, n.LastSeenAt, n.CreatedAt,
		n.AgentVersion, n.AgentCommit, string(upgradeJSON), n.Supervisor,
		string(factsJSON), string(capsJSON), namespacesJSON, n.ResourceVersion); err != nil {
		if isUniqueViolation(err) {
			return "", fmt.Errorf("%w: %q", ErrNodeExists, n.Name)
		}
		return "", fmt.Errorf("insert node: %w", err)
	}
	return token, nil
}

func (d *DB) GetNode(ctx context.Context, nodeID string) (*Node, error) {
	if nodeID == "" {
		return nil, ErrNotFound
	}
	rows, err := d.QueryContext(ctx,
		`SELECT `+nodeColumns+` FROM nodes WHERE id = ?`, nodeID)
	if err != nil {
		return nil, fmt.Errorf("get node: %w", err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("get node: %w", err)
		}
		return nil, ErrNotFound
	}
	return scanNodeRow(rows)
}

func (d *DB) NodeNames(ctx context.Context) (map[string]string, error) {
	rows, err := d.queryContext(ctx, `SELECT id, name FROM nodes`)
	if err != nil {
		return nil, fmt.Errorf("node names: %w", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, fmt.Errorf("node names: %w", err)
		}
		out[id] = name
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("node names: %w", err)
	}
	return out, nil
}

func (d *DB) GetNodeByName(ctx context.Context, name string) (*Node, error) {
	if strings.TrimSpace(name) == "" {
		return nil, ErrNotFound
	}
	rows, err := d.QueryContext(ctx,
		`SELECT `+nodeColumns+` FROM nodes WHERE name = ?`, strings.TrimSpace(name))
	if err != nil {
		return nil, fmt.Errorf("get node by name: %w", err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("get node by name: %w", err)
		}
		return nil, ErrNotFound
	}
	return scanNodeRow(rows)
}

func (d *DB) GetNodeByTokenHash(ctx context.Context, tokenHash string) (*Node, error) {
	if tokenHash == "" {
		return nil, ErrNotFound
	}
	rows, err := d.QueryContext(ctx,
		`SELECT `+nodeColumns+` FROM nodes WHERE token_hash = ?`, tokenHash)
	if err != nil {
		return nil, fmt.Errorf("get node by token hash: %w", err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("get node by token hash: %w", err)
		}
		return nil, ErrNotFound
	}
	return scanNodeRow(rows)
}

func (d *DB) ListNodes(ctx context.Context) ([]*Node, error) {
	rows, err := d.QueryContext(ctx,
		`SELECT `+nodeColumns+` FROM nodes ORDER BY name, id`)
	if err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	defer rows.Close()
	out := []*Node{}
	for rows.Next() {
		n, err := scanNodeRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func (d *DB) ListNodesPage(ctx context.Context, afterName, afterID string, limit int) ([]*Node, error) {
	query := `SELECT ` + nodeColumns + ` FROM nodes`
	args := []any{}
	if afterID != "" {
		query += ` WHERE (name > ? OR (name = ? AND id > ?))`
		args = append(args, afterName, afterName, afterID)
	}
	query += ` ORDER BY name, id LIMIT ?`
	args = append(args, normalizePageLimit(limit))
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list nodes page: %w", err)
	}
	defer rows.Close()
	out := []*Node{}
	for rows.Next() {
		n, err := scanNodeRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func (d *DB) UpdateNodeStatus(ctx context.Context, nodeID, status string) error {
	switch status {
	case NodeStatusOnline, NodeStatusOffline:
	default:
		return fmt.Errorf("update node status: invalid status %q（连接态只有 online/offline）", status)
	}
	res, err := d.ExecContext(ctx,
		`UPDATE nodes SET status = ?, last_seen_at = ?, resource_version = resource_version + 1
		  WHERE id = ?`, status, Now(), nodeID)
	if err != nil {
		return fmt.Errorf("update node status: %w", err)
	}
	return nodeRowsAffected(res, "update node status")
}

func (d *DB) SetNodeDraining(ctx context.Context, nodeID string, draining bool, actor string) (bool, error) {
	if nodeID == "" {
		return false, fmt.Errorf("set node draining: empty node_id")
	}
	var (
		res sql.Result
		err error
	)
	if draining {
		res, err = d.ExecContext(ctx,
			`UPDATE nodes SET draining = 1, drained_at = ?, drained_by = ?, resource_version = resource_version + 1
			  WHERE id = ? AND draining = 0`, Now(), strings.TrimSpace(actor), nodeID)
	} else {
		res, err = d.ExecContext(ctx,
			`UPDATE nodes SET draining = 0, drained_at = NULL, drained_by = '', resource_version = resource_version + 1
			  WHERE id = ? AND draining = 1`, nodeID)
	}
	if err != nil {
		return false, fmt.Errorf("set node draining: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("set node draining rows: %w", err)
	}
	if n > 0 {
		return true, nil
	}
	var one int
	err = d.QueryRowContext(ctx, `SELECT 1 FROM nodes WHERE id = ?`, nodeID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrNotFound
	}
	if err != nil {
		return false, fmt.Errorf("set node draining: read node: %w", err)
	}
	return false, nil
}

func nodeRowsAffected(res sql.Result, op string) error {
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("%s rows: %w", op, err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (d *DB) TouchNode(ctx context.Context, nodeID string, at int64) error {
	if at == 0 {
		at = Now()
	}
	res, err := d.ExecContext(ctx,
		`UPDATE nodes SET last_seen_at = ? WHERE id = ?`, at, nodeID)
	if err != nil {
		return fmt.Errorf("touch node: %w", err)
	}
	return nodeRowsAffected(res, "touch node")
}

func (d *DB) UpdateNodeAgentVersion(ctx context.Context, nodeID, version string) error {
	res, err := d.ExecContext(ctx,
		`UPDATE nodes SET agent_version = ?, resource_version = resource_version + 1
		  WHERE id = ?`, version, nodeID)
	if err != nil {
		return fmt.Errorf("update node agent version: %w", err)
	}
	return nodeRowsAffected(res, "update node agent version")
}

func (d *DB) RecordNodeFacts(ctx context.Context, nodeID string, facts NodeFacts) error {
	raw, err := json.Marshal(facts)
	if err != nil {
		return fmt.Errorf("encode node facts: %w", err)
	}
	res, err := d.ExecContext(ctx,
		`UPDATE nodes SET facts = ?, resource_version = resource_version + 1
		  WHERE id = ?`, string(raw), nodeID)
	if err != nil {
		return fmt.Errorf("record node facts: %w", err)
	}
	return nodeRowsAffected(res, "record node facts")
}

func (d *DB) RecordNodeSupervisor(ctx context.Context, nodeID, supervisor string) error {
	res, err := d.ExecContext(ctx,
		`UPDATE nodes SET supervisor = ? WHERE id = ?`, supervisor, nodeID)
	if err != nil {
		return fmt.Errorf("record node supervisor: %w", err)
	}
	return nodeRowsAffected(res, "record node supervisor")
}

func (d *DB) SetNodeTokenHash(ctx context.Context, nodeID, tokenHash string) error {
	if nodeID == "" || tokenHash == "" {
		return fmt.Errorf("set node token hash: empty node_id or hash")
	}
	res, err := d.ExecContext(ctx,
		`UPDATE nodes SET token_hash = ?, resource_version = resource_version + 1
		  WHERE id = ?`, tokenHash, nodeID)
	if err != nil {
		return fmt.Errorf("update node token hash: %w", err)
	}
	return nodeRowsAffected(res, "set node token hash")
}

func (d *DB) DeleteNode(ctx context.Context, nodeID string, expectedRV int64) error {
	if expectedRV <= 0 {
		return ErrResourceVersionRequired
	}
	return d.writeTx(ctx, "delete node", func(ex txExec) error {
		n, err := getNodeOn(ctx, ex, "id", nodeID)
		if err != nil {
			return err
		}
		if err := checkResourceRevision(expectedRV, n.ID, n.ResourceVersion); err != nil {
			return err
		}
		if err := deleteNodeOn(ctx, ex, n); err != nil {
			return err
		}
		return ex.commit()
	})
}
