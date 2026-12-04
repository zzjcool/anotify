package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/zzjcool/anotify/internal/sourcespec"
)

// 命名空间凭据（#532/#554）：值只写不读（不进 config/回显/日志/审计），写入口 = poll 的 config.secret 与 PUT …/secrets/{name}。
var ErrNamespaceSecretNotFound = errors.New("store: 命名空间凭据不存在")

func (d *DB) UpsertNamespaceSecret(ctx context.Context, namespaceID, name, value string) error {
	return upsertNamespaceSecretOn(ctx, d, namespaceID, name, value)
}

func upsertNamespaceSecretOn(ctx context.Context, ex queryExec, namespaceID, name, value string) error {
	if namespaceID == "" || namespaceID == AllNamespaces {
		return ErrNamespaceRequired
	}
	if name == "" || value == "" {
		return fmt.Errorf("upsert namespace secret: name/value 不能为空")
	}
	now := Now()
	if _, err := ex.execContext(ctx,
		`INSERT INTO namespace_secrets (namespace_id, name, value, created_at, updated_at)
		 VALUES (?,?,?,?,?)
		 ON CONFLICT(namespace_id, name) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		namespaceID, name, value, now, now); err != nil {
		return fmt.Errorf("upsert namespace secret: %w", err)
	}
	return nil
}

func (d *DB) GetNamespaceSecret(ctx context.Context, namespaceID, name string) (string, error) {
	return getNamespaceSecretOn(ctx, d, namespaceID, name)
}

func getNamespaceSecretOn(ctx context.Context, ex queryExec, namespaceID, name string) (string, error) {
	cred, err := getNamespaceCredentialOn(ctx, ex, namespaceID, name)
	if err != nil {
		return "", err
	}
	return cred.Value, nil
}

// NamespaceCredential 是运行期取用凭据的完整事实：值 + 允许发往的主机集合。
type NamespaceCredential struct {
	Name         string
	Value        string
	AllowedHosts []string
}

// GetNamespaceCredential 返回运行期取用凭据所需的全部事实（值与授权主机集合）。
func (d *DB) GetNamespaceCredential(ctx context.Context, namespaceID, name string) (*NamespaceCredential, error) {
	return getNamespaceCredentialOn(ctx, d, namespaceID, name)
}

func getNamespaceCredentialOn(ctx context.Context, ex queryExec, namespaceID, name string) (*NamespaceCredential, error) {
	cred := &NamespaceCredential{Name: name}
	var hosts string
	err := ex.queryRowContext(ctx,
		`SELECT value, allowed_hosts FROM namespace_secrets WHERE namespace_id = ? AND name = ?`,
		namespaceID, name).Scan(&cred.Value, &hosts)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: %q", ErrNamespaceSecretNotFound, name)
	}
	if err != nil {
		return nil, fmt.Errorf("get namespace secret: %w", err)
	}
	cred.AllowedHosts = decodeSecretHosts(hosts)
	return cred, nil
}

func decodeSecretHosts(raw string) []string {
	var hosts []string
	if err := json.Unmarshal([]byte(raw), &hosts); err != nil || hosts == nil {
		return []string{}
	}
	return hosts
}

func putNamespaceSecretOn(ctx context.Context, ex queryExec, namespaceID, name, value string, allowedHosts []string) error {
	raw, err := json.Marshal(allowedHosts)
	if err != nil {
		return fmt.Errorf("put namespace secret: encode allowed hosts: %w", err)
	}
	now := Now()
	_, err = ex.execContext(ctx,
		`INSERT INTO namespace_secrets (namespace_id, name, value, allowed_hosts, created_at, updated_at)
		 VALUES (?,?,?,?,?,?)
		 ON CONFLICT(namespace_id, name) DO UPDATE SET
		     value = excluded.value,
		     allowed_hosts = excluded.allowed_hosts,
		     updated_at = excluded.updated_at`,
		namespaceID, name, value, string(raw), now, now)
	if err != nil {
		return fmt.Errorf("put namespace secret: %w", err)
	}
	return nil
}

// pollSecretOf 必须在归一化之前取：NormalizeConfig 的输出不含 secret（它不属于落库的 config）。
func pollSecretOf(kind string, raw json.RawMessage) string {
	if kind != SourceKindPoll || len(raw) == 0 {
		return ""
	}
	var fields struct {
		Secret string `json:"secret"`
	}
	if err := json.Unmarshal(raw, &fields); err != nil {
		return ""
	}
	return fields.Secret
}

func resolveSourceSecretOn(ctx context.Context, ex queryExec, namespaceID, kind string, cfg json.RawMessage, secret string) error {
	if kind != SourceKindPoll {
		return nil
	}
	ref := sourcespec.ParseConfig(kind, cfg).SecretRef
	if ref == nil {
		if secret != "" {
			return &sourcespec.CausesError{Causes: []sourcespec.Cause{{
				Field:   "config.secret",
				Reason:  sourcespec.CauseReasonValueInvalid,
				Message: "写了 secret 就必须同时写 secretRef（凭据要有名字才能被引用）",
			}}}
		}
		return nil
	}
	if secret != "" {
		return upsertNamespaceSecretOn(ctx, ex, namespaceID, ref.Name, secret)
	}
	if _, err := getNamespaceSecretOn(ctx, ex, namespaceID, ref.Name); err != nil {
		if errors.Is(err, ErrNamespaceSecretNotFound) {
			return &sourcespec.CausesError{Causes: []sourcespec.Cause{{
				Field:   "config.secretRef",
				Reason:  sourcespec.CauseReasonValueInvalid,
				Message: fmt.Sprintf("命名空间凭据 %q 不存在（首次引用时同时给 config.secret）", ref.Name),
			}}}
		}
		return err
	}
	return nil
}

type NamespaceSecretFact struct {
	NamespaceID  string
	Name         string
	CreatedAt    int64
	UpdatedAt    int64
	UsedBy       []string
	AllowedHosts []string
}

const (
	NamespaceSecretCreated             = "created"
	NamespaceSecretRotated             = "rotated"
	NamespaceSecretAllowedHostsChanged = "allowed_hosts_changed"
	NamespaceSecretDeleted             = "deleted"
)

func sameSecretHosts(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

type NamespaceSecretAuditEntry struct {
	ID          string
	NamespaceID string
	Name        string
	Action      string
	ActorID     string
	CreatedAt   int64
}

type NamespaceSecretInUseError struct {
	Name    string
	Sources []string
}

func (e *NamespaceSecretInUseError) Error() string {
	return fmt.Sprintf("命名空间凭据 %q 还被 %d 个源引用（%s），先改那些源的 secretRef",
		e.Name, len(e.Sources), strings.Join(e.Sources, ", "))
}

func (d *DB) ListNamespaceSecrets(ctx context.Context, namespaceID string) ([]NamespaceSecretFact, error) {
	if namespaceID == "" || namespaceID == AllNamespaces {
		return nil, ErrNamespaceRequired
	}
	usage, err := secretUsageOn(ctx, d, namespaceID)
	if err != nil {
		return nil, err
	}
	rows, err := d.queryContext(ctx,
		`SELECT name, allowed_hosts, created_at, updated_at FROM namespace_secrets WHERE namespace_id = ? ORDER BY name`,
		namespaceID)
	if err != nil {
		return nil, fmt.Errorf("list namespace secrets: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []NamespaceSecretFact{}
	for rows.Next() {
		f := NamespaceSecretFact{NamespaceID: namespaceID}
		var hosts string
		if err := rows.Scan(&f.Name, &hosts, &f.CreatedAt, &f.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan namespace secret: %w", err)
		}
		f.AllowedHosts = decodeSecretHosts(hosts)
		f.UsedBy = usedByOf(usage, f.Name)
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list namespace secrets: %w", err)
	}
	return out, nil
}

func (d *DB) GetNamespaceSecretMeta(ctx context.Context, namespaceID, name string) (*NamespaceSecretFact, error) {
	return getNamespaceSecretMetaOn(ctx, d, namespaceID, name)
}

func getNamespaceSecretMetaOn(ctx context.Context, ex queryExec, namespaceID, name string) (*NamespaceSecretFact, error) {
	if namespaceID == "" || namespaceID == AllNamespaces {
		return nil, ErrNamespaceRequired
	}
	f := &NamespaceSecretFact{NamespaceID: namespaceID, Name: name}
	var hosts string
	err := ex.queryRowContext(ctx,
		`SELECT allowed_hosts, created_at, updated_at FROM namespace_secrets WHERE namespace_id = ? AND name = ?`,
		namespaceID, name).Scan(&hosts, &f.CreatedAt, &f.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: %q", ErrNamespaceSecretNotFound, name)
	}
	if err != nil {
		return nil, fmt.Errorf("get namespace secret meta: %w", err)
	}
	f.AllowedHosts = decodeSecretHosts(hosts)
	usage, err := secretUsageOn(ctx, ex, namespaceID)
	if err != nil {
		return nil, err
	}
	f.UsedBy = usedByOf(usage, name)
	return f, nil
}

func secretUsageOn(ctx context.Context, ex queryExec, namespaceID string) (map[string][]string, error) {
	rows, err := ex.queryContext(ctx, `SELECT name, kind, config FROM sources WHERE namespace_id = ?`, namespaceID)
	if err != nil {
		return nil, fmt.Errorf("secret usage: %w", err)
	}
	defer func() { _ = rows.Close() }()
	usage := map[string][]string{}
	for rows.Next() {
		var srcName, kind, cfg string
		if err := rows.Scan(&srcName, &kind, &cfg); err != nil {
			return nil, fmt.Errorf("secret usage: %w", err)
		}
		ref := sourcespec.ParseConfig(kind, json.RawMessage(cfg)).SecretRef
		if ref == nil || ref.Name == "" {
			continue
		}
		usage[ref.Name] = append(usage[ref.Name], srcName)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("secret usage: %w", err)
	}
	for _, names := range usage {
		sort.Strings(names)
	}
	return usage, nil
}

func usedByOf(usage map[string][]string, name string) []string {
	if names := usage[name]; len(names) > 0 {
		return names
	}
	return []string{}
}

// PutNamespaceSecret 写凭据值，并在 allowedHosts 非 nil 时整体替换凭据的授权主机集合
// （nil = 本次不声明，保留原集合；新建时为空 = fail closed）。allowedHosts 是判据，
// 只有这个入口能声明（#620）：源里的 config.secretAllowedHosts 只能收窄。
func (d *DB) PutNamespaceSecret(ctx context.Context, namespaceID, name, value string, allowedHosts []string, actorID string) (bool, error) {
	if namespaceID == "" || namespaceID == AllNamespaces {
		return false, ErrNamespaceRequired
	}
	if err := sourcespec.ValidateSecretName(name); err != nil {
		return false, fmt.Errorf("put namespace secret: %w", err)
	}
	if value == "" {
		return false, fmt.Errorf("put namespace secret: value 不能为空")
	}
	var hosts []string
	if allowedHosts != nil {
		norm, err := sourcespec.NormalizeSecretHosts(allowedHosts)
		if err != nil {
			return false, fmt.Errorf("put namespace secret: allowedHosts: %w", err)
		}
		hosts = norm
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("put namespace secret: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	ex := txExec{tx: tx}

	var current string
	err = ex.queryRowContext(ctx,
		`SELECT allowed_hosts FROM namespace_secrets WHERE namespace_id = ? AND name = ?`, namespaceID, name).Scan(&current)
	created := errors.Is(err, sql.ErrNoRows)
	if err != nil && !created {
		return false, fmt.Errorf("put namespace secret: probe: %w", err)
	}
	if hosts == nil {
		if err := upsertNamespaceSecretOn(ctx, ex, namespaceID, name, value); err != nil {
			return false, err
		}
	} else if err := putNamespaceSecretOn(ctx, ex, namespaceID, name, value, hosts); err != nil {
		return false, err
	}
	if created {
		if err := appendNamespaceSecretAuditOn(ctx, ex, namespaceID, name, NamespaceSecretCreated, actorID); err != nil {
			return false, err
		}
	} else {
		if err := appendNamespaceSecretAuditOn(ctx, ex, namespaceID, name, NamespaceSecretRotated, actorID); err != nil {
			return false, err
		}
		if hosts != nil && !sameSecretHosts(decodeSecretHosts(current), hosts) {
			if err := appendNamespaceSecretAuditOn(ctx, ex, namespaceID, name, NamespaceSecretAllowedHostsChanged, actorID); err != nil {
				return false, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("put namespace secret: commit: %w", err)
	}
	return created, nil
}

func (d *DB) DeleteNamespaceSecret(ctx context.Context, namespaceID, name, actorID string) error {
	if namespaceID == "" || namespaceID == AllNamespaces {
		return ErrNamespaceRequired
	}
	if err := sourcespec.ValidateSecretName(name); err != nil {
		return fmt.Errorf("delete namespace secret: %w", err)
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("delete namespace secret: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	ex := txExec{tx: tx}

	var probe int
	err = ex.queryRowContext(ctx,
		`SELECT 1 FROM namespace_secrets WHERE namespace_id = ? AND name = ?`, namespaceID, name).Scan(&probe)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: %q", ErrNamespaceSecretNotFound, name)
	}
	if err != nil {
		return fmt.Errorf("delete namespace secret: probe: %w", err)
	}
	usage, err := secretUsageOn(ctx, ex, namespaceID)
	if err != nil {
		return err
	}
	if names := usage[name]; len(names) > 0 {
		return &NamespaceSecretInUseError{Name: name, Sources: names}
	}
	if _, err := ex.execContext(ctx,
		`DELETE FROM namespace_secrets WHERE namespace_id = ? AND name = ?`, namespaceID, name); err != nil {
		return fmt.Errorf("delete namespace secret: %w", err)
	}
	if err := appendNamespaceSecretAuditOn(ctx, ex, namespaceID, name, NamespaceSecretDeleted, actorID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("delete namespace secret: commit: %w", err)
	}
	return nil
}

func appendNamespaceSecretAuditOn(ctx context.Context, ex queryExec, namespaceID, name, action, actorID string) error {
	switch action {
	case NamespaceSecretCreated, NamespaceSecretRotated, NamespaceSecretAllowedHostsChanged, NamespaceSecretDeleted:
	default:
		return fmt.Errorf("namespace secret audit: action %q 不在闭集内", action)
	}
	if _, err := ex.execContext(ctx,
		`INSERT INTO namespace_secret_audit (id, namespace_id, name, action, actor_id, created_at)
		 VALUES (?,?,?,?,?,?)`,
		NewNamespaceSecretAuditID(), namespaceID, name, action, actorID, Now()); err != nil {
		return fmt.Errorf("namespace secret audit: %w", err)
	}
	return nil
}

func (d *DB) ListNamespaceSecretAudit(ctx context.Context, namespaceID, name string, beforeAt int64, limit int) ([]NamespaceSecretAuditEntry, error) {
	if namespaceID == "" || namespaceID == AllNamespaces {
		return nil, ErrNamespaceRequired
	}
	if limit <= 0 {
		limit = AuditDefaultLimit
	}
	if limit > AuditMaxLimit {
		limit = AuditMaxLimit
	}
	q := `SELECT id, name, action, actor_id, created_at FROM namespace_secret_audit WHERE namespace_id = ?`
	args := []any{namespaceID}
	if name != "" {
		q += ` AND name = ?`
		args = append(args, name)
	}
	if beforeAt != 0 {
		q += ` AND created_at < ?`
		args = append(args, beforeAt)
	}
	q += ` ORDER BY created_at DESC, rowid DESC LIMIT ?`
	args = append(args, limit)
	rows, err := d.queryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list namespace secret audit: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []NamespaceSecretAuditEntry{}
	for rows.Next() {
		e := NamespaceSecretAuditEntry{NamespaceID: namespaceID}
		if err := rows.Scan(&e.ID, &e.Name, &e.Action, &e.ActorID, &e.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan namespace secret audit: %w", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list namespace secret audit: %w", err)
	}
	return out, nil
}
