package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

const (
	NodeCLIServiceAccountDefaultName          = "default"
	NodeCLIServiceAccountScopeConsoleRead     = "console:read"
	NodeCLIServiceAccountScopeConsoleWrite    = "console:write"
	NodeCLIServiceAccountCredentialPrefix     = "ant_sa_"
	NodeCLIServiceAccountCredentialOverlapSec = int64(60)
)

type NodeCLIServiceAccount struct {
	ID                          string   `json:"id"`
	NodeID                      string   `json:"nodeId"`
	NodeName                    string   `json:"nodeName"`
	Name                        string   `json:"name"`
	Enabled                     bool     `json:"enabled"`
	Scopes                      []string `json:"scopes"`
	Namespaces                  []string `json:"namespaces"`
	CredentialHash              string   `json:"-"`
	CredentialVersion           int64    `json:"credentialVersion"`
	CredentialIssued            bool     `json:"credentialIssued"`
	CredentialIssuedAt          int64    `json:"credentialIssuedAt"`
	CredentialRotatedAt         int64    `json:"credentialRotatedAt"`
	CredentialAckedVersion      int64    `json:"credentialAckedVersion"`
	PreviousCredentialHash      string   `json:"-"`
	PreviousCredentialExpiresAt int64    `json:"previousCredentialExpiresAt"`
	LastUsedAt                  *int64   `json:"lastUsedAt"`
	ResourceVersion             int64    `json:"resourceVersion"`
	CreatedAt                   int64    `json:"createdAt"`
	UpdatedAt                   int64    `json:"updatedAt"`
	UpdatedBy                   string   `json:"updatedBy"`
}

type NodeCLIServiceAccountSpec struct {
	Enabled    bool     `json:"enabled"`
	Scopes     []string `json:"scopes"`
	Namespaces []string `json:"namespaces"`
}

type nodeCLIServiceAccountAPI interface {
	GetNodeCLIServiceAccount(context.Context, string, string) (*NodeCLIServiceAccount, error)
	GetNodeCLIServiceAccountByCredentialHash(context.Context, string, int64) (*NodeCLIServiceAccount, error)
	PutNodeCLIServiceAccount(context.Context, string, string, NodeCLIServiceAccountSpec, string, string) (*NodeCLIServiceAccount, string, error)
	RotateNodeCLIServiceAccountCredential(context.Context, string, string, string, string) (*NodeCLIServiceAccount, string, error)
	AckNodeCLIServiceAccountCredential(context.Context, string, string, int64, int64) (*NodeCLIServiceAccount, error)
	TouchNodeCLIServiceAccountLastUsed(context.Context, string, int64, int64) (bool, error)
	SetNodeCLIServiceAccountInvalidator(func(string))
}

var _ nodeCLIServiceAccountAPI = (*DB)(nil)

const nodeCLIServiceAccountColumns = `a.id, a.node_id, n.name, a.name, a.enabled, a.scopes, a.namespaces,
	a.credential_hash, a.credential_version, a.credential_issued_at, a.credential_rotated_at,
	a.credential_acked_version, a.previous_credential_hash, a.previous_credential_expires_at,
	a.last_used_at, a.resource_version, a.created_at, a.updated_at, a.updated_by`

func NewNodeCLIServiceAccountID() string {
	return newID("nsa")
}

func HashNodeCLIServiceAccountCredential(credential string) string {
	sum := sha256.Sum256([]byte(credential))
	return hex.EncodeToString(sum[:])
}

func NewNodeCLIServiceAccountCredential() (string, string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", "", fmt.Errorf("generate node cli service account credential: %w", err)
	}
	credential := NodeCLIServiceAccountCredentialPrefix + base64.RawURLEncoding.EncodeToString(b[:])
	return credential, HashNodeCLIServiceAccountCredential(credential), nil
}

func scanNodeCLIServiceAccount(rows scanner) (*NodeCLIServiceAccount, error) {
	var (
		acc         NodeCLIServiceAccount
		enabled     int
		scopesRaw   string
		namesRaw    string
		lastUsedRaw sql.NullInt64
	)
	if err := rows.Scan(
		&acc.ID, &acc.NodeID, &acc.NodeName, &acc.Name, &enabled, &scopesRaw, &namesRaw,
		&acc.CredentialHash, &acc.CredentialVersion, &acc.CredentialIssuedAt, &acc.CredentialRotatedAt,
		&acc.CredentialAckedVersion, &acc.PreviousCredentialHash, &acc.PreviousCredentialExpiresAt,
		&lastUsedRaw, &acc.ResourceVersion, &acc.CreatedAt, &acc.UpdatedAt, &acc.UpdatedBy,
	); err != nil {
		return nil, fmt.Errorf("scan node cli service account: %w", err)
	}
	acc.Enabled = enabled != 0
	scopes, err := decodeStringList(scopesRaw)
	if err != nil {
		return nil, fmt.Errorf("decode node cli service account scopes: %w", err)
	}
	acc.Scopes = scopes
	namespaces, err := decodeStringList(namesRaw)
	if err != nil {
		return nil, fmt.Errorf("decode node cli service account namespaces: %w", err)
	}
	acc.Namespaces = namespaces
	if lastUsedRaw.Valid {
		v := lastUsedRaw.Int64
		acc.LastUsedAt = &v
	}
	acc.CredentialIssued = acc.CredentialHash != ""
	return &acc, nil
}

func normalizeNodeCLIServiceAccountName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return NodeCLIServiceAccountDefaultName, nil
	}
	if len(name) > NodeNameMaxLen || !nodeNamePattern.MatchString(name) {
		return "", fmt.Errorf("%w: service account name %q 不合法", ErrConfigInvalid, raw)
	}
	return name, nil
}

func normalizeNodeCLIServiceAccountScopes(in []string) ([]string, error) {
	out := make([]string, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, raw := range in {
		scope := strings.TrimSpace(raw)
		if scope != NodeCLIServiceAccountScopeConsoleRead && scope != NodeCLIServiceAccountScopeConsoleWrite {
			return nil, fmt.Errorf("%w: scope %q 不允许用于 node cli service account（只允许 console:read / console:write）", ErrConfigInvalid, raw)
		}
		if seen[scope] {
			continue
		}
		seen[scope] = true
		out = append(out, scope)
	}
	return out, nil
}

func normalizeNodeCLIServiceAccountNamespaces(ctx context.Context, ex queryExec, in []string) ([]string, error) {
	out := make([]string, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, raw := range in {
		name := strings.TrimSpace(raw)
		if name == "" || name == AllNamespaces {
			return nil, fmt.Errorf("%w: namespaces 元素 %q 不合法（不允许空串或通配 *）", ErrConfigInvalid, raw)
		}
		var one int
		err := ex.queryRowContext(ctx, `SELECT 1 FROM namespaces WHERE slug = ? OR id = ? LIMIT 1`, name, name).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: namespace %q 不存在", ErrConfigInvalid, raw)
		}
		if err != nil {
			return nil, fmt.Errorf("check node cli service account namespace %q: %w", name, err)
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out, nil
}

func getNodeCLIServiceAccountOn(ctx context.Context, ex queryExec, nodeID, name string) (*NodeCLIServiceAccount, error) {
	row := ex.queryRowContext(ctx,
		`SELECT `+nodeCLIServiceAccountColumns+`
		   FROM node_cli_service_accounts a
		   JOIN nodes n ON n.id = a.node_id
		  WHERE a.node_id = ? AND a.name = ?`,
		nodeID, name)
	acc, err := scanNodeCLIServiceAccount(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return acc, err
}

func (d *DB) GetNodeCLIServiceAccount(ctx context.Context, nodeID, accountName string) (*NodeCLIServiceAccount, error) {
	if strings.TrimSpace(nodeID) == "" {
		return nil, ErrNotFound
	}
	name, err := normalizeNodeCLIServiceAccountName(accountName)
	if err != nil {
		return nil, err
	}
	return getNodeCLIServiceAccountOn(ctx, d, nodeID, name)
}

func (d *DB) GetNodeCLIServiceAccountByCredentialHash(ctx context.Context, credentialHash string, now int64) (*NodeCLIServiceAccount, error) {
	credentialHash = strings.TrimSpace(credentialHash)
	if credentialHash == "" {
		return nil, ErrNotFound
	}
	if now <= 0 {
		now = d.now()
	}
	row := d.queryRowContext(ctx,
		`SELECT `+nodeCLIServiceAccountColumns+`
		   FROM node_cli_service_accounts a
		   JOIN nodes n ON n.id = a.node_id
		  WHERE a.enabled = 1
		    AND a.credential_hash <> ''
		    AND (a.credential_hash = ?
		         OR (a.previous_credential_hash = ?
		             AND (a.previous_credential_expires_at = 0 OR a.previous_credential_expires_at > ?)))
		  ORDER BY CASE WHEN a.credential_hash = ? THEN 0 ELSE 1 END, a.id
		  LIMIT 1`,
		credentialHash, credentialHash, now, credentialHash)
	acc, err := scanNodeCLIServiceAccount(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return acc, err
}

func (d *DB) PutNodeCLIServiceAccount(ctx context.Context, nodeID, accountName string, spec NodeCLIServiceAccountSpec, expectedVersion, actor string) (*NodeCLIServiceAccount, string, error) {
	if _, _, err := parseResourceVersion(expectedVersion); err != nil {
		return nil, "", err
	}
	name, err := normalizeNodeCLIServiceAccountName(accountName)
	if err != nil {
		return nil, "", err
	}
	scopes, err := normalizeNodeCLIServiceAccountScopes(spec.Scopes)
	if err != nil {
		return nil, "", err
	}
	var (
		updated    *NodeCLIServiceAccount
		credential string
	)
	if err := d.writeTx(ctx, "put node cli service account", func(ex txExec) error {
		if _, err := getNodeOn(ctx, ex, "id", nodeID); err != nil {
			return err
		}
		cur, err := getNodeCLIServiceAccountOn(ctx, ex, nodeID, name)
		if err != nil {
			return err
		}
		if err := checkResourceVersion(expectedVersion, cur.ID, cur.ResourceVersion); err != nil {
			return err
		}
		namespaces, err := normalizeNodeCLIServiceAccountNamespaces(ctx, ex, spec.Namespaces)
		if err != nil {
			return err
		}
		scopesJSON, err := marshalStringList(scopes)
		if err != nil {
			return err
		}
		namespacesJSON, err := marshalStringList(namespaces)
		if err != nil {
			return err
		}
		now := d.now()
		next := *cur
		next.Enabled = spec.Enabled
		next.Scopes = scopes
		next.Namespaces = namespaces
		next.UpdatedAt = now
		next.UpdatedBy = strings.TrimSpace(actor)
		if !spec.Enabled {
			next.CredentialHash = ""
			next.PreviousCredentialHash = ""
			next.PreviousCredentialExpiresAt = 0
			next.CredentialAckedVersion = 0
			next.CredentialIssued = false
		} else if cur.CredentialHash == "" {
			plaintext, hash, err := d.newNodeCLIServiceAccountCredential()
			if err != nil {
				return err
			}
			next.CredentialVersion = cur.CredentialVersion + 1
			if next.CredentialVersion < 1 {
				next.CredentialVersion = 1
			}
			next.CredentialHash = hash
			next.PreviousCredentialHash = ""
			next.PreviousCredentialExpiresAt = 0
			next.CredentialAckedVersion = 0
			next.CredentialRotatedAt = now
			if next.CredentialIssuedAt == 0 {
				next.CredentialIssuedAt = now
			}
			next.CredentialIssued = true
			credential = plaintext
		}
		next.ResourceVersion = cur.ResourceVersion + 1
		res, err := ex.execContext(ctx,
			`UPDATE node_cli_service_accounts
			    SET enabled = ?, scopes = ?, namespaces = ?, credential_hash = ?,
			        credential_version = ?, credential_issued_at = ?, credential_rotated_at = ?,
			        credential_acked_version = ?, previous_credential_hash = ?,
			        previous_credential_expires_at = ?, resource_version = ?,
			        updated_at = ?, updated_by = ?
			  WHERE id = ? AND node_id = ? AND name = ? AND resource_version = ?`,
			boolToInt(next.Enabled), scopesJSON, namespacesJSON, next.CredentialHash,
			next.CredentialVersion, next.CredentialIssuedAt, next.CredentialRotatedAt,
			next.CredentialAckedVersion, next.PreviousCredentialHash,
			next.PreviousCredentialExpiresAt, next.ResourceVersion,
			next.UpdatedAt, next.UpdatedBy,
			cur.ID, nodeID, name, cur.ResourceVersion)
		if err != nil {
			return fmt.Errorf("update node cli service account: %w", err)
		}
		if err := requireCASRow(res, cur.ID, cur.ResourceVersion); err != nil {
			return err
		}
		updated = &next
		return nil
	}); err != nil {
		return nil, "", err
	}
	d.notifyNodeCLIServiceAccountChanged(nodeID)
	return updated, credential, nil
}

func (d *DB) RotateNodeCLIServiceAccountCredential(ctx context.Context, nodeID, accountName, expectedVersion, actor string) (*NodeCLIServiceAccount, string, error) {
	if strings.TrimSpace(expectedVersion) != "" {
		if _, _, err := parseResourceVersion(expectedVersion); err != nil {
			return nil, "", err
		}
	}
	name, err := normalizeNodeCLIServiceAccountName(accountName)
	if err != nil {
		return nil, "", err
	}
	var (
		updated    *NodeCLIServiceAccount
		credential string
	)
	if err := d.writeTx(ctx, "rotate node cli service account credential", func(ex txExec) error {
		if _, err := getNodeOn(ctx, ex, "id", nodeID); err != nil {
			return err
		}
		cur, err := getNodeCLIServiceAccountOn(ctx, ex, nodeID, name)
		if err != nil {
			return err
		}
		if strings.TrimSpace(expectedVersion) != "" {
			if err := checkResourceVersion(expectedVersion, cur.ID, cur.ResourceVersion); err != nil {
				return err
			}
		}
		if !cur.Enabled || cur.CredentialHash == "" {
			return fmt.Errorf("%w: service account %q 未启用或未签发凭证，无法轮换", ErrConfigInvalid, name)
		}
		plaintext, hash, err := d.newNodeCLIServiceAccountCredential()
		if err != nil {
			return err
		}
		now := d.now()
		next := *cur
		previousHash := cur.PreviousCredentialHash
		previousExpires := cur.PreviousCredentialExpiresAt
		if previousHash != "" && previousExpires > 0 && now >= previousExpires {
			previousHash = ""
			previousExpires = 0
		}
		if previousHash == "" || cur.CredentialAckedVersion >= cur.CredentialVersion {
			previousHash = cur.CredentialHash
			previousExpires = 0
		} else {
			previousExpires = 0
		}
		next.CredentialHash = hash
		next.PreviousCredentialHash = previousHash
		next.PreviousCredentialExpiresAt = previousExpires
		next.CredentialVersion = cur.CredentialVersion + 1
		if next.CredentialVersion < 1 {
			next.CredentialVersion = 1
		}
		if next.CredentialIssuedAt == 0 {
			next.CredentialIssuedAt = now
		}
		next.CredentialRotatedAt = now
		next.CredentialIssued = true
		next.ResourceVersion = cur.ResourceVersion + 1
		next.UpdatedAt = now
		next.UpdatedBy = strings.TrimSpace(actor)
		res, err := ex.execContext(ctx,
			`UPDATE node_cli_service_accounts
			    SET credential_hash = ?, previous_credential_hash = ?,
			        previous_credential_expires_at = ?, credential_version = ?,
			        credential_issued_at = ?, credential_rotated_at = ?,
			        resource_version = ?, updated_at = ?, updated_by = ?
			  WHERE id = ? AND node_id = ? AND name = ? AND resource_version = ?`,
			next.CredentialHash, next.PreviousCredentialHash,
			next.PreviousCredentialExpiresAt, next.CredentialVersion,
			next.CredentialIssuedAt, next.CredentialRotatedAt,
			next.ResourceVersion, next.UpdatedAt, next.UpdatedBy,
			cur.ID, nodeID, name, cur.ResourceVersion)
		if err != nil {
			return fmt.Errorf("rotate node cli service account credential: %w", err)
		}
		if err := requireCASRow(res, cur.ID, cur.ResourceVersion); err != nil {
			return err
		}
		updated = &next
		credential = plaintext
		return nil
	}); err != nil {
		return nil, "", err
	}
	d.notifyNodeCLIServiceAccountChanged(nodeID)
	return updated, credential, nil
}

func (d *DB) AckNodeCLIServiceAccountCredential(ctx context.Context, nodeID, accountName string, version, at int64) (*NodeCLIServiceAccount, error) {
	name, err := normalizeNodeCLIServiceAccountName(accountName)
	if err != nil {
		return nil, err
	}
	if version <= 0 {
		return nil, fmt.Errorf("%w: credential version 必须为正", ErrConfigInvalid)
	}
	if at <= 0 {
		at = d.now()
	}
	var (
		updated *NodeCLIServiceAccount
		changed bool
	)
	if err := d.writeTx(ctx, "ack node cli service account credential", func(ex txExec) error {
		cur, err := getNodeCLIServiceAccountOn(ctx, ex, nodeID, name)
		if err != nil {
			return err
		}
		if version > cur.CredentialVersion {
			return fmt.Errorf("%w: ack version %d 大于当前版本 %d", ErrConfigInvalid, version, cur.CredentialVersion)
		}
		if version < cur.CredentialVersion {
			updated = cur
			return nil
		}
		if !cur.Enabled || cur.CredentialHash == "" {
			return fmt.Errorf("%w: service account %q 未启用或未签发凭证", ErrConfigInvalid, name)
		}
		next := *cur
		next.CredentialAckedVersion = version
		if next.PreviousCredentialHash != "" && next.PreviousCredentialExpiresAt == 0 {
			next.PreviousCredentialExpiresAt = at + NodeCLIServiceAccountCredentialOverlapSec
		}
		if next.CredentialAckedVersion != cur.CredentialAckedVersion || next.PreviousCredentialExpiresAt != cur.PreviousCredentialExpiresAt {
			if _, err := ex.execContext(ctx,
				`UPDATE node_cli_service_accounts
				    SET credential_acked_version = ?, previous_credential_expires_at = ?
				  WHERE id = ? AND credential_version = ? AND enabled = 1`,
				next.CredentialAckedVersion, next.PreviousCredentialExpiresAt, cur.ID, cur.CredentialVersion); err != nil {
				return fmt.Errorf("ack node cli service account credential: %w", err)
			}
			changed = true
		}
		updated = &next
		return nil
	}); err != nil {
		return nil, err
	}
	if changed {
		d.notifyNodeCLIServiceAccountChanged(nodeID)
	}
	return updated, nil
}

func (d *DB) TouchNodeCLIServiceAccountLastUsed(ctx context.Context, accountID string, at, minInterval int64) (bool, error) {
	if strings.TrimSpace(accountID) == "" {
		return false, nil
	}
	if at <= 0 {
		at = d.now()
	}
	var (
		res sql.Result
		err error
	)
	if minInterval > 0 {
		res, err = d.ExecContext(ctx,
			`UPDATE node_cli_service_accounts
			    SET last_used_at = ?
			  WHERE id = ? AND enabled = 1
			    AND (last_used_at IS NULL OR last_used_at <= ?)`,
			at, accountID, at-minInterval)
	} else {
		res, err = d.ExecContext(ctx,
			`UPDATE node_cli_service_accounts SET last_used_at = ? WHERE id = ? AND enabled = 1`,
			at, accountID)
	}
	if err != nil {
		return false, fmt.Errorf("touch node cli service account last used: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("touch node cli service account last used rows: %w", err)
	}
	return n > 0, nil
}

func (d *DB) SetNodeCLIServiceAccountCredentialIssuer(fn func() (string, string, error)) {
	if fn == nil {
		d.cliSAIssuer.Store(nil)
		return
	}
	d.cliSAIssuer.Store(&fn)
}

func (d *DB) newNodeCLIServiceAccountCredential() (string, string, error) {
	if p := d.cliSAIssuer.Load(); p != nil && *p != nil {
		return (*p)()
	}
	return NewNodeCLIServiceAccountCredential()
}

func (d *DB) SetNodeCLIServiceAccountInvalidator(fn func(nodeID string)) {
	if fn == nil {
		d.cliSAInvalidator.Store(nil)
		return
	}
	d.cliSAInvalidator.Store(&fn)
}

func (d *DB) notifyNodeCLIServiceAccountChanged(nodeID string) {
	if p := d.cliSAInvalidator.Load(); p != nil && *p != nil {
		(*p)(nodeID)
	}
}

func insertDefaultNodeCLIServiceAccountOn(ctx context.Context, ex queryExec, nodeID string, at int64) error {
	if _, err := ex.execContext(ctx,
		`INSERT INTO node_cli_service_accounts
		   (id, node_id, name, enabled, scopes, namespaces, credential_hash, credential_version,
		    credential_issued_at, credential_rotated_at, credential_acked_version,
		    previous_credential_hash, previous_credential_expires_at,
		    last_used_at, resource_version, created_at, updated_at, updated_by)
		 VALUES (?, ?, ?, 0, '[]', '[]', '', 0, 0, 0, 0, '', 0, NULL, 1, ?, ?, '')`,
		NewNodeCLIServiceAccountID(), nodeID, NodeCLIServiceAccountDefaultName, at, at); err != nil {
		return fmt.Errorf("insert default node cli service account: %w", err)
	}
	return nil
}
