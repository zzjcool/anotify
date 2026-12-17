package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// ErrNotFound 表示记录不存在。
var ErrNotFound = errors.New("store: record not found")

// ErrLastAuthMethod：这次写会抹掉账号的最后一种登录方式（passkeys 与 users.password_hash 至少留一边，#609）。
var ErrLastCredential = errors.New("store: 账号至少保留一种登录方式")

// Role: admin | member；Disabled: 超管禁用某用户（禁止登录）。
const (
	RoleAdmin  = "admin"
	RoleMember = "member"
)

type User struct {
	ID          string `json:"id"`
	Username    string `json:"username"`
	DisplayName string `json:"displayName"`
	Role        string `json:"role"`
	Disabled    bool   `json:"disabled"`
	CreatedAt   int64  `json:"createdAt"`
}

// Passkey 是 passkeys 表的一行（public_key 为原始字节）。
type Passkey struct {
	ID             string        `json:"id"`
	UserID         string        `json:"userId"`
	PublicKey      []byte        `json:"-"`
	SignCount      int64         `json:"signCount"`
	Name           string        `json:"name"`
	Transports     []string      `json:"transports"`
	BackupEligible bool          `json:"backupEligible"`
	CreatedAt      int64         `json:"createdAt"`
	LastUsedAt     sql.NullInt64 `json:"-"`
}

// Session 是 sessions 表的一行。
//
// #589 把「可公开的会话标识」与「凭据」拆开了：
//   - ID 是**可公开**的不透明标识（sess_…）：列表接口、吊销路径、访问日志都允许出现；
//   - TokenHash 是 Cookie 令牌的 sha256 十六进制，只用于「按令牌查行」，不落任何 JSON/日志；
//   - Token 是令牌原文，只在签发那一刻存在（Create 填它 → SetCookie 写它），从不落库、不序列化。
//
// 所以列表接口把整行投出去也只有公开字段，不可能带出一条可直接使用的登录凭证。
type Session struct {
	ID         string `json:"id"`
	TokenHash  string `json:"-"`
	Token      string `json:"-"`
	UserID     string `json:"userId"`
	DeviceName string `json:"deviceName"` // 登录设备名（UA 推断）
	IP         string `json:"ip"`
	UserAgent  string `json:"userAgent"`
	CreatedAt  int64  `json:"createdAt"`
	ExpiresAt  int64  `json:"expiresAt"`
	LastSeen   int64  `json:"lastSeen"`
}

// APIKey 是 api_keys 表的一行（不含明文）。
type APIKey struct {
	ID         string
	UserID     string
	Name       string
	KeyHash    string `json:"-"`
	Prefix     string
	Scopes     []string
	Enabled    bool
	CreatedAt  int64
	LastUsedAt sql.NullInt64
}

// ---------- User ----------

// CreateUser 插入一个用户。
func (d *DB) CreateUser(u *User) error {
	role := u.Role
	if role == "" {
		role = RoleMember
	}
	disabled := 0
	if u.Disabled {
		disabled = 1
	}
	_, err := d.Exec(
		`INSERT INTO users (id, username, display_name, role, disabled, created_at) VALUES (?,?,?,?,?,?)`,
		u.ID, u.Username, u.DisplayName, role, disabled, u.CreatedAt,
	)
	if err != nil {
		return fmt.Errorf("create user: %w", err)
	}
	return nil
}

// GetUserByUsername 按用户名查用户。
func (d *DB) GetUserByUsername(username string) (*User, error) {
	var u User
	var disabled int
	err := d.QueryRow(
		`SELECT id, username, display_name, role, disabled, created_at FROM users WHERE username = ?`, username,
	).Scan(&u.ID, &u.Username, &u.DisplayName, &u.Role, &disabled, &u.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get user by username: %w", err)
	}
	u.Disabled = disabled != 0
	return &u, nil
}

// GetUserByID 按 ID 查用户。
func (d *DB) GetUserByID(id string) (*User, error) {
	var u User
	var disabled int
	err := d.QueryRow(
		`SELECT id, username, display_name, role, disabled, created_at FROM users WHERE id = ?`, id,
	).Scan(&u.ID, &u.Username, &u.DisplayName, &u.Role, &disabled, &u.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get user by id: %w", err)
	}
	u.Disabled = disabled != 0
	return &u, nil
}

// UserBootstrapOnly 回答「这个账号的首个登录凭据是不是零因子自举（仅凭会话与恢复码登录）」。
// 置位的账号不可用它的密码/Passkey 过身份复核（#890）。
func (d *DB) UserBootstrapOnly(userID string) (bool, error) {
	var on int
	err := d.QueryRow(`SELECT bootstrap_only FROM users WHERE id = ?`, userID).Scan(&on)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrNotFound
	}
	if err != nil {
		return false, fmt.Errorf("get user bootstrap_only: %w", err)
	}
	return on != 0, nil
}

// SetUserBootstrapOnly 置/清标记。0 行受影响（用户不存在）→ ErrNotFound。
func (d *DB) SetUserBootstrapOnly(userID string, on bool) error {
	res, err := d.Exec(`UPDATE users SET bootstrap_only = ? WHERE id = ?`, boolToInt(on), userID)
	if err != nil {
		return fmt.Errorf("set user bootstrap_only: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// UserPassword 是 users 表的密码列（迁移 8：第二套登录模型，与 Passkey 并存）。
// 哈希挂上去就是一次真实泄露。空串 Hash = 未设置密码；UpdatedAt = 最近一次设置/修改的 unix 秒。
type UserPassword struct {
	Hash      string `json:"-"`
	UpdatedAt int64
}

// GetUserPassword 读密码列。用户不存在 → ErrNotFound。
func (d *DB) GetUserPassword(userID string) (*UserPassword, error) {
	var p UserPassword
	err := d.QueryRow(
		`SELECT password_hash, password_updated_at FROM users WHERE id = ?`, userID,
	).Scan(&p.Hash, &p.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get user password: %w", err)
	}
	return &p, nil
}

// SetUserPassword 写 hash + updatedAt（设置与修改同一个入口）。 0 行受影响（用户不存在）→ ErrNotFound；上层据此回「用户不存在」。
func (d *DB) SetUserPassword(userID, hash string, updatedAt int64) error {
	res, err := d.Exec(
		`UPDATE users SET password_hash = ?, password_updated_at = ? WHERE id = ?`,
		hash, updatedAt, userID,
	)
	if err != nil {
		return fmt.Errorf("set user password: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ClearUserPassword 清空密码（hash 置空、updated_at 归零）。对不存在的用户无副作用
// （幂等：重复移除不报错，符合「移除密码」的产品语义）。
//
// 不带护栏：只做单条 UPDATE，产品路径请用 ClearUserPasswordGuarded。
func (d *DB) ClearUserPassword(userID string) error {
	_, err := d.Exec(
		`UPDATE users SET password_hash = '', password_updated_at = 0 WHERE id = ?`, userID,
	)
	if err != nil {
		return fmt.Errorf("clear user password: %w", err)
	}
	return nil
}

// hasPasswordTx 在事务内读「这个账号有没有password」；必须走 tx，池上的读是另一个快照（txexec.go）。
func hasPasswordTx(ctx context.Context, ex queryExec, userID string) (bool, error) {
	var hash string
	err := ex.queryRowContext(ctx, `SELECT password_hash FROM users WHERE id = ?`, userID).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrNotFound
	}
	if err != nil {
		return false, fmt.Errorf("read user password: %w", err)
	}
	return hash != "", nil
}

// ClearUserPasswordGuarded 在**一个**写事务里完成「至少还有一个 Passkey → 清空password」（#609 A 的镜像路径）。
// 用户不存在 → 幂等成功；没有 Passkey → ErrLastAuthMethod，且一行都不改。
func (d *DB) ClearUserPasswordGuarded(ctx context.Context, userID string) error {
	return d.writeTx(ctx, "clear user password", func(ex txExec) error {
		var err error
		var exists int
		err = ex.queryRowContext(ctx, `SELECT 1 FROM users WHERE id = ?`, userID).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			return nil // 幂等：用户都没了，没什么可清（也不该报「最后一种登录方式」）
		}
		if err != nil {
			return fmt.Errorf("clear user password: %w", err)
		}
		var passkeys int
		if err := ex.queryRowContext(ctx,
			`SELECT COUNT(*) FROM passkeys WHERE user_id = ?`, userID).Scan(&passkeys); err != nil {
			return fmt.Errorf("clear user password: %w", err)
		}
		if passkeys == 0 {
			return ErrLastCredential
		}
		if _, err := ex.execContext(ctx,
			`UPDATE users SET password_hash = '', password_updated_at = 0 WHERE id = ?`, userID); err != nil {
			return fmt.Errorf("clear user password: %w", err)
		}
		return nil
	})
}

// ---------- Passkey ----------

// CreatePasskey 插入一个 Passkey 凭证。
func (d *DB) CreatePasskey(p *Passkey) error {
	tr, err := json.Marshal(p.Transports)
	if err != nil {
		return fmt.Errorf("marshal transports: %w", err)
	}
	be := 0
	if p.BackupEligible {
		be = 1
	}
	_, err = d.Exec(
		`INSERT INTO passkeys (id, user_id, public_key, sign_count, name, transports, backup_eligible, created_at, last_used_at)
		 VALUES (?,?,?,?,?,?,?,?,?)`,
		p.ID, p.UserID, p.PublicKey, p.SignCount, p.Name, string(tr), be, p.CreatedAt, nullableInt64(p.LastUsedAt),
	)
	if err != nil {
		return fmt.Errorf("create passkey: %w", err)
	}
	return nil
}

// ListPasskeysByUser 列出某用户的所有凭证。
func (d *DB) ListPasskeysByUser(userID string) ([]*Passkey, error) {
	rows, err := d.Query(
		`SELECT id, user_id, public_key, sign_count, name, transports, backup_eligible, created_at, last_used_at
		 FROM passkeys WHERE user_id = ? ORDER BY created_at ASC, id ASC`, userID,
	)
	if err != nil {
		return nil, fmt.Errorf("list passkeys: %w", err)
	}
	defer rows.Close()
	var out []*Passkey
	for rows.Next() {
		var p Passkey
		var tr string
		var be int
		if err := rows.Scan(&p.ID, &p.UserID, &p.PublicKey, &p.SignCount, &p.Name, &tr, &be, &p.CreatedAt, &p.LastUsedAt); err != nil {
			return nil, fmt.Errorf("scan passkey: %w", err)
		}
		if err := json.Unmarshal([]byte(tr), &p.Transports); err != nil {
			p.Transports = []string{}
		}
		p.BackupEligible = be != 0
		out = append(out, &p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// 空列表返回空切片而非 nil，避免前端误判「未连接」进 demo 模式（AGENTS.md 第 3 节）。
	if out == nil {
		out = []*Passkey{}
	}
	return out, nil
}

// GetPasskeyByID 按 credential id 查凭证。
func (d *DB) GetPasskeyByID(id string) (*Passkey, error) {
	var p Passkey
	var tr string
	var be int
	err := d.QueryRow(
		`SELECT id, user_id, public_key, sign_count, name, transports, backup_eligible, created_at, last_used_at
		 FROM passkeys WHERE id = ?`, id,
	).Scan(&p.ID, &p.UserID, &p.PublicKey, &p.SignCount, &p.Name, &tr, &be, &p.CreatedAt, &p.LastUsedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get passkey: %w", err)
	}
	if err := json.Unmarshal([]byte(tr), &p.Transports); err != nil {
		p.Transports = []string{}
	}
	p.BackupEligible = be != 0
	return &p, nil
}

// RenamePasskey 重命名凭证（仅改 name，不动 sign_count/transports/backup 等）。 不存在的凭证返回 ErrNotFound，由上层转 404。
func (d *DB) RenamePasskey(id string, name string) error {
	res, err := d.Exec(`UPDATE passkeys SET name = ? WHERE id = ?`, name, id)
	if err != nil {
		return fmt.Errorf("rename passkey: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeletePasskey 删除一个凭证。
// 不存在的凭证返回 ErrNotFound，由上层转 404（也可由上层幂等忽略）。
//
// 不带护栏：只做单条 DELETE，产品路径请用 DeletePasskeyGuarded。
func (d *DB) DeletePasskey(id string) error {
	res, err := d.Exec(`DELETE FROM passkeys WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete passkey: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeletePasskeyGuarded 在**一个**写事务里完成「归属校验 → 最后一种登录方式校验 → 删除」（#609 A）。
// 拆成上位机的读 + DeletePasskey 时，两个并发 DELETE 各自都看到「还剩别的」→ 都放行。
// 不属于该用户的凭证 → ErrNotFound；最后一个凭证且未设password（或读不出来）→ ErrLastAuthMethod，一行不删。
func (d *DB) DeletePasskeyGuarded(ctx context.Context, passkeyID, userID string) error {
	return d.writeTx(ctx, "delete passkey", func(ex txExec) error {
		var err error
		var owner string
		err = ex.queryRowContext(ctx, `SELECT user_id FROM passkeys WHERE id = ?`, passkeyID).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("delete passkey: %w", err)
		}
		if owner != userID {
			return ErrNotFound
		}
		var others int
		if err := ex.queryRowContext(ctx,
			`SELECT COUNT(*) FROM passkeys WHERE user_id = ? AND id <> ?`, userID, passkeyID).Scan(&others); err != nil {
			return fmt.Errorf("delete passkey: %w", err)
		}
		if others == 0 {
			hasPw, err := hasPasswordTx(ctx, ex, userID)
			if err != nil {
				return err
			}
			if !hasPw {
				return ErrLastCredential
			}
		}
		if _, err := ex.execContext(ctx, `DELETE FROM passkeys WHERE id = ?`, passkeyID); err != nil {
			return fmt.Errorf("delete passkey: %w", err)
		}
		return nil
	})
}

// UpdatePasskeySignCount 更新签名计数与最近使用时间（防重放）。
func (d *DB) UpdatePasskeySignCount(id string, signCount int64, lastUsedAt int64) error {
	_, err := d.Exec(
		`UPDATE passkeys SET sign_count = ?, last_used_at = ? WHERE id = ?`,
		signCount, lastUsedAt, id,
	)
	if err != nil {
		return fmt.Errorf("update passkey sign count: %w", err)
	}
	return nil
}

// ---------- Session ----------

// CreateSession 插入一个会话。
//
// 写入的是 TokenHash（服务端只保存哈希），明文沿用 Session.Token 留在调用方手里。
func (d *DB) CreateSession(s *Session) error {
	_, err := d.Exec(
		`INSERT INTO sessions (id, user_id, token_hash, device_name, ip, user_agent, created_at, expires_at, last_seen) VALUES (?,?,?,?,?,?,?,?,?)`,
		s.ID, s.UserID, s.TokenHash, s.DeviceName, s.IP, s.UserAgent, s.CreatedAt, s.ExpiresAt, s.LastSeen,
	)
	if err != nil {
		return fmt.Errorf("create session: %w", err)
	}
	return nil
}

// GetSessionByTokenHash 按令牌哈希查会话——鉴权热路径**唯一**的会话读入口。
//
// 查哈希而不是令牌原文：库里根本没有原文（#589），于是「读库/读备份」拿不到可用凭据，
// 也不存在「拿 Cookie 值当主键去查」那条会让列表 id 变成凭据的路径。
// 走语句缓存（#242），理由同 GetSession。
func (d *DB) GetSessionByTokenHash(ctx context.Context, tokenHash string) (*Session, error) {
	var s Session
	err := d.cachedQueryRowContext(ctx,
		`SELECT id, user_id, token_hash, device_name, ip, user_agent, created_at, expires_at, last_seen FROM sessions WHERE token_hash = ?`, tokenHash,
	).Scan(&s.ID, &s.UserID, &s.TokenHash, &s.DeviceName, &s.IP, &s.UserAgent, &s.CreatedAt, &s.ExpiresAt, &s.LastSeen)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get session by token hash: %w", err)
	}
	return &s, nil
}

// GetSession 按公开 id 查会话。
//
// 公开 id **不是**凭据：它出现在列表接口/吊销路径/日志里。鉴权必须走
// GetSessionByTokenHash（拿着 Cookie 原文算哈希），别用本函数去认定「已登录」。
//
// 走语句缓存（#242）：SQL 文本恒定，复用一个 *sql.Stmt 就不必每次重新 `newStmt`
// （见 stmt.go 的实测结论：v1.34.5 上 parse 本身仍会发生，收益要等驱动升到 ≥v1.45.0）。
func (d *DB) GetSession(ctx context.Context, id string) (*Session, error) {
	var s Session
	err := d.cachedQueryRowContext(ctx,
		`SELECT id, user_id, device_name, ip, user_agent, created_at, expires_at, last_seen FROM sessions WHERE id = ?`, id,
	).Scan(&s.ID, &s.UserID, &s.DeviceName, &s.IP, &s.UserAgent, &s.CreatedAt, &s.ExpiresAt, &s.LastSeen)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get session: %w", err)
	}
	return &s, nil
}

// TouchSession 刷新 last_seen（可选，用于活跃统计）。
func (d *DB) TouchSession(id string, lastSeen int64) error {
	_, err := d.Exec(`UPDATE sessions SET last_seen = ? WHERE id = ?`, lastSeen, id)
	if err != nil {
		return fmt.Errorf("touch session: %w", err)
	}
	return nil
}

// TouchSessionByTokenHash 按令牌哈希刷新 last_seen（鉴权热路径的节流写）。
//
// 用哈希做条件而不是公开 id：节流器手里只有 Cookie 原文（它的缓存 key 就是哈希），
// 这样不必为了写个活跃时间先把整行读回来。
func (d *DB) TouchSessionByTokenHash(tokenHash string, lastSeen int64) error {
	_, err := d.Exec(`UPDATE sessions SET last_seen = ? WHERE token_hash = ?`, lastSeen, tokenHash)
	if err != nil {
		return fmt.Errorf("touch session by token hash: %w", err)
	}
	return nil
}

// DeleteSession 按公开 id 吊销一个会话（管理/踢人路径）。
func (d *DB) DeleteSession(id string) error {
	_, err := d.Exec(`DELETE FROM sessions WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete session: %w", err)
	}
	return nil
}

// DeleteSessionByTokenHash 按令牌哈希吊销会话（登出路径：手上只有 Cookie 原文）。
func (d *DB) DeleteSessionByTokenHash(tokenHash string) error {
	_, err := d.Exec(`DELETE FROM sessions WHERE token_hash = ?`, tokenHash)
	if err != nil {
		return fmt.Errorf("delete session by token hash: %w", err)
	}
	return nil
}

func (d *DB) DeleteExpiredSessions(ctx context.Context, now int64, limit int) (int64, error) {
	if limit <= 0 {
		return 0, nil
	}
	res, err := d.ExecContext(ctx,
		`DELETE FROM sessions WHERE id IN (`+deleteExpiredSessionsCandidateSQL()+`)`, now, limit)
	if err != nil {
		return 0, fmt.Errorf("delete expired sessions: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("delete expired sessions rows affected: %w", err)
	}
	return n, nil
}

func deleteExpiredSessionsCandidateSQL() string {
	return `SELECT id FROM sessions WHERE expires_at <= ? ORDER BY expires_at, rowid LIMIT ?`
}

// ListSessionsByUser 列出某用户的所有会话。
func (d *DB) ListSessionsByUser(ctx context.Context, userID string) ([]*Session, error) {
	rows, err := d.cachedQueryContext(ctx,
		`SELECT id, user_id, token_hash, device_name, ip, user_agent, created_at, expires_at, last_seen FROM sessions WHERE user_id = ? ORDER BY created_at DESC, rowid DESC`, userID,
	)
	if err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	defer rows.Close()
	var out []*Session
	for rows.Next() {
		var s Session
		if err := rows.Scan(&s.ID, &s.UserID, &s.TokenHash, &s.DeviceName, &s.IP, &s.UserAgent, &s.CreatedAt, &s.ExpiresAt, &s.LastSeen); err != nil {
			return nil, fmt.Errorf("scan session: %w", err)
		}
		out = append(out, &s)
	}
	return out, rows.Err()
}

// ListAPIKeysByUserPage 是 ListAPIKeysByUser 的 keyset 分页版（#377）：同一排序 (created_at DESC, id DESC)。`afterID == ""` 表示第一页。
func (d *DB) ListAPIKeysByUserPage(ctx context.Context, userID string, afterAt int64, afterID string, limit int) ([]*APIKey, error) {
	query := `SELECT id, user_id, name, key_hash, prefix, scopes, enabled, created_at, last_used_at
		 FROM api_keys WHERE user_id = ?`
	args := []any{userID}
	if afterID != "" {
		query += ` AND (created_at < ? OR (created_at = ? AND id < ?))`
		args = append(args, afterAt, afterAt, afterID)
	}
	query += ` ORDER BY created_at DESC, id DESC LIMIT ?`
	args = append(args, normalizePageLimit(limit))
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list api keys page: %w", err)
	}
	defer rows.Close()
	out := []*APIKey{}
	for rows.Next() {
		var k APIKey
		var sc string
		var enabled int
		if err := rows.Scan(&k.ID, &k.UserID, &k.Name, &k.KeyHash, &k.Prefix, &sc, &enabled, &k.CreatedAt, &k.LastUsedAt); err != nil {
			return nil, fmt.Errorf("scan api key: %w", err)
		}
		k.Enabled = enabled == 1
		if err := json.Unmarshal([]byte(sc), &k.Scopes); err != nil {
			k.Scopes = []string{}
		}
		out = append(out, &k)
	}
	return out, rows.Err()
}

type SessionPageRow struct {
	Session
	RowID int64 // 只做 keyset 破平局键（#587：会话 id 是 Cookie 原文，不能进游标）
	Rank  int
}

type SessionPageOptions struct {
	CurrentTokenHash string `json:"-"`
	AfterRank        int
}

// ListSessionsByUserPage 是会话列表的 keyset 分页版（#377）：当前会话（CurrentTokenHash 命中）置顶，
// 其余按 (created_at DESC, rowid DESC)，**只含未过期会话**（与 admin.ListAllSessions 同一口径
// `expires_at > now`）。
//
// 为什么过滤放在 SQL 而不是让前端按 expiresAt 自己判：分页之后「本页恰好全过期」
// 会让客户端拿不到任何可用行却还有 continue，前端得写「跳过整页再拉」的循环；
// 而且过期行本来就不该出现在「我的登录会话」里。afterRowID/afterRank 来自上一页末行（0/1 = 首页）。
func (d *DB) ListSessionsByUserPage(ctx context.Context, userID string, afterAt int64, afterRowID int64, limit int, opts ...SessionPageOptions) ([]SessionPageRow, error) {
	currentTokenHash := ""
	afterRank := 1
	if len(opts) > 0 {
		currentTokenHash = opts[0].CurrentTokenHash
		afterRank = opts[0].AfterRank
	}
	query := `SELECT rowid, id, user_id, token_hash, device_name, ip, user_agent, created_at, expires_at, last_seen,
		 CASE WHEN token_hash = ? AND ? <> '' THEN 0 ELSE 1 END AS session_rank
		 FROM sessions WHERE user_id = ? AND expires_at > strftime('%s','now')`
	args := []any{currentTokenHash, currentTokenHash, userID}
	if afterRowID != 0 {
		query += ` AND ((CASE WHEN token_hash = ? AND ? <> '' THEN 0 ELSE 1 END) > ?
		 OR ((CASE WHEN token_hash = ? AND ? <> '' THEN 0 ELSE 1 END) = ? AND (created_at < ? OR (created_at = ? AND rowid < ?))))`
		args = append(args, currentTokenHash, currentTokenHash, afterRank, currentTokenHash, currentTokenHash, afterRank, afterAt, afterAt, afterRowID)
	}
	query += ` ORDER BY session_rank ASC, created_at DESC, rowid DESC LIMIT ?`
	args = append(args, normalizePageLimit(limit))
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list sessions page: %w", err)
	}
	defer rows.Close()
	out := []SessionPageRow{}
	for rows.Next() {
		var s SessionPageRow
		if err := rows.Scan(&s.RowID, &s.ID, &s.UserID, &s.TokenHash, &s.DeviceName, &s.IP, &s.UserAgent, &s.CreatedAt, &s.ExpiresAt, &s.LastSeen, &s.Rank); err != nil {
			return nil, fmt.Errorf("scan session: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (d *DB) DeleteSessionsByUserExceptTokenHash(ctx context.Context, userID, keepTokenHash string) (int64, error) {
	res, err := d.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ? AND token_hash <> ?`, userID, keepTokenHash)
	if err != nil {
		return 0, fmt.Errorf("delete other sessions: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("delete other sessions rows affected: %w", err)
	}
	return n, nil
}

// ListPasskeysByUserPage 是 ListPasskeysByUser 的 keyset 分页版（#377）：同一排序 (created_at ASC, id ASC)。`afterID == ""` 表示第一页。
func (d *DB) ListPasskeysByUserPage(ctx context.Context, userID string, afterAt int64, afterID string, limit int) ([]*Passkey, error) {
	query := `SELECT id, user_id, public_key, sign_count, name, transports, backup_eligible, created_at, last_used_at
		 FROM passkeys WHERE user_id = ?`
	args := []any{userID}
	if afterID != "" {
		query += ` AND (created_at > ? OR (created_at = ? AND id > ?))`
		args = append(args, afterAt, afterAt, afterID)
	}
	query += ` ORDER BY created_at ASC, id ASC LIMIT ?`
	args = append(args, normalizePageLimit(limit))
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list passkeys page: %w", err)
	}
	defer rows.Close()
	out := []*Passkey{}
	for rows.Next() {
		var p Passkey
		var tr string
		var be int
		if err := rows.Scan(&p.ID, &p.UserID, &p.PublicKey, &p.SignCount, &p.Name, &tr, &be, &p.CreatedAt, &p.LastUsedAt); err != nil {
			return nil, fmt.Errorf("scan passkey: %w", err)
		}
		if err := json.Unmarshal([]byte(tr), &p.Transports); err != nil {
			p.Transports = []string{}
		}
		p.BackupEligible = be != 0
		out = append(out, &p)
	}
	return out, rows.Err()
}

// ---------- API Key ----------

// CreateAPIKey 插入一个 API Key（仅存哈希）。
func (d *DB) CreateAPIKey(k *APIKey) error {
	sc, err := json.Marshal(k.Scopes)
	if err != nil {
		return fmt.Errorf("marshal scopes: %w", err)
	}
	enabled := 0
	if k.Enabled {
		enabled = 1
	}
	_, err = d.Exec(
		`INSERT INTO api_keys (id, user_id, name, key_hash, prefix, scopes, enabled, created_at, last_used_at)
		 VALUES (?,?,?,?,?,?,?,?,?)`,
		k.ID, k.UserID, k.Name, k.KeyHash, k.Prefix, string(sc), enabled, k.CreatedAt, nullableInt64(k.LastUsedAt),
	)
	if err != nil {
		return fmt.Errorf("create api key: %w", err)
	}
	return nil
}

// GetAPIKeyByPrefix 按前缀查 Key（用于校验时定位记录）。
func (d *DB) GetAPIKeyByPrefix(prefix string) (*APIKey, error) {
	var k APIKey
	var sc string
	var enabled int
	err := d.QueryRow(
		`SELECT id, user_id, name, key_hash, prefix, scopes, enabled, created_at, last_used_at
		 FROM api_keys WHERE prefix = ?`, prefix,
	).Scan(&k.ID, &k.UserID, &k.Name, &k.KeyHash, &k.Prefix, &sc, &enabled, &k.CreatedAt, &k.LastUsedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get api key by prefix: %w", err)
	}
	k.Enabled = enabled == 1
	if err := json.Unmarshal([]byte(sc), &k.Scopes); err != nil {
		k.Scopes = []string{}
	}
	return &k, nil
}

// TouchAPIKey 更新最近使用时间。
func (d *DB) TouchAPIKey(id string, lastUsedAt int64) error {
	_, err := d.Exec(`UPDATE api_keys SET last_used_at = ? WHERE id = ?`, lastUsedAt, id)
	if err != nil {
		return fmt.Errorf("touch api key: %w", err)
	}
	return nil
}

// ListAPIKeysByUser 列出某用户的所有 Key（不含哈希字段对外，但此处返回完整记录供内部使用）。
func (d *DB) ListAPIKeysByUser(userID string) ([]*APIKey, error) {
	rows, err := d.Query(
		`SELECT id, user_id, name, key_hash, prefix, scopes, enabled, created_at, last_used_at
		 FROM api_keys WHERE user_id = ? ORDER BY created_at DESC, id DESC`, userID,
	)
	if err != nil {
		return nil, fmt.Errorf("list api keys: %w", err)
	}
	defer rows.Close()
	var out []*APIKey
	for rows.Next() {
		var k APIKey
		var sc string
		var enabled int
		if err := rows.Scan(&k.ID, &k.UserID, &k.Name, &k.KeyHash, &k.Prefix, &sc, &enabled, &k.CreatedAt, &k.LastUsedAt); err != nil {
			return nil, fmt.Errorf("scan api key: %w", err)
		}
		k.Enabled = enabled == 1
		if err := json.Unmarshal([]byte(sc), &k.Scopes); err != nil {
			k.Scopes = []string{}
		}
		out = append(out, &k)
	}
	return out, rows.Err()
}

// RevokeAPIKeyForUser 停用 userID 名下的一条 Key（enabled=0）。
//
// 归属判断**写在 WHERE 里**，不是「先读后写」：单条 UPDATE 是原子的，没有
// 「查的时候还是我的、写的时候已经变了」的 TOCTOU 窗口；`RowsAffected` 同时回答
// 「这个 id 存在吗」和「它是这个人的吗」，两者都不成立都返 false，由 handler 统一
// 回 404（**不区分** 403/404，避免把状态码差异做成「这个 id 存在吗」的探针）。
//
// 不带 userID 的旧入口已删除：它的存在本身就是 #608 的根因——「调用方会先判归属」
// 的假设从来没有人落实过。
func (d *DB) RevokeAPIKeyForUser(userID, id string) (bool, error) {
	res, err := d.Exec(`UPDATE api_keys SET enabled = 0 WHERE id = ? AND user_id = ?`, id, userID)
	if err != nil {
		return false, fmt.Errorf("revoke api key: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("revoke api key rows: %w", err)
	}
	return n == 1, nil
}

// nullableInt64 把 sql.NullInt64 转为可存 NULL 的 driver 值。
func nullableInt64(v sql.NullInt64) any {
	if v.Valid {
		return v.Int64
	}
	return nil
}

// ---------- Recovery Code ----------

// RecoveryCode 是 recovery_codes 表的一行（不含明文）。
type RecoveryCode struct {
	ID        string
	UserID    string
	CodeHash  string `json:"-"`
	Prefix    string
	CreatedAt int64
	UsedAt    sql.NullInt64
}

// CreateRecoveryCodes 一次事务插入整批恢复码：要么全部进库，要么一个都没有（不留「明文已下发、库里没行」的半批）。
func (d *DB) CreateRecoveryCodes(ctx context.Context, codes []*RecoveryCode) error {
	return d.writeTx(ctx, "create recovery codes", func(ex txExec) error {
		for _, c := range codes {
			if _, err := ex.execContext(ctx,
				`INSERT INTO recovery_codes (id, user_id, code_hash, prefix, created_at, used_at)
			 VALUES (?,?,?,?,?,?)`,
				c.ID, c.UserID, c.CodeHash, c.Prefix, c.CreatedAt, nullableInt64(c.UsedAt),
			); err != nil {
				return fmt.Errorf("create recovery code: %w", err)
			}
		}
		return nil
	})
}

// ReplaceUnusedRecoveryCodes 在**一个**写事务里「作废该用户全部未用旧码 + 插入新一批」（#609 B）。
// 拆成 Delete + Create 时，双击的请求各自 DELETE 再各自 INSERT → 两批码同时有效，用户只看得到其中一批。
// 返回作废的旧码数量。用户不存在 → ErrNotFound（且不插入任何行）。
func (d *DB) ReplaceUnusedRecoveryCodes(ctx context.Context, userID string, codes []*RecoveryCode) (int64, error) {
	var retv0 int64
	if err := d.writeTx(ctx, "replace recovery codes", func(ex txExec) error {
		var err error
		var exists int
		err = ex.queryRowContext(ctx, `SELECT 1 FROM users WHERE id = ?`, userID).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("replace recovery codes: %w", err)
		}
		res, err := ex.execContext(ctx,
			`DELETE FROM recovery_codes WHERE user_id = ? AND used_at IS NULL`, userID)
		if err != nil {
			return fmt.Errorf("replace recovery codes: %w", err)
		}
		deleted, _ := res.RowsAffected()
		for _, c := range codes {
			if _, err := ex.execContext(ctx,
				`INSERT INTO recovery_codes (id, user_id, code_hash, prefix, created_at, used_at)
			 VALUES (?,?,?,?,?,?)`,
				c.ID, c.UserID, c.CodeHash, c.Prefix, c.CreatedAt, nullableInt64(c.UsedAt),
			); err != nil {
				return fmt.Errorf("replace recovery codes: %w", err)
			}
		}
		retv0 = deleted
		return nil
	}); err != nil {
		return 0, err
	}
	return retv0, nil
}

// ListUnusedRecoveryCodesByUser 列出某用户未使用的恢复码。
func (d *DB) ListUnusedRecoveryCodesByUser(userID string) ([]*RecoveryCode, error) {
	rows, err := d.Query(
		`SELECT id, user_id, code_hash, prefix, created_at, used_at
		 FROM recovery_codes WHERE user_id = ? AND used_at IS NULL ORDER BY created_at ASC, id ASC`, userID,
	)
	if err != nil {
		return nil, fmt.Errorf("list unused recovery codes: %w", err)
	}
	defer rows.Close()
	var out []*RecoveryCode
	for rows.Next() {
		var c RecoveryCode
		if err := rows.Scan(&c.ID, &c.UserID, &c.CodeHash, &c.Prefix, &c.CreatedAt, &c.UsedAt); err != nil {
			return nil, fmt.Errorf("scan recovery code: %w", err)
		}
		out = append(out, &c)
	}
	if out == nil {
		out = []*RecoveryCode{}
	}
	return out, rows.Err()
}

// ListUnusedRecoveryCodesByPrefix 按前缀列出未使用的恢复码（跨用户；校验时再比对哈希）。
func (d *DB) ListUnusedRecoveryCodesByPrefix(prefix string) ([]*RecoveryCode, error) {
	rows, err := d.Query(
		`SELECT id, user_id, code_hash, prefix, created_at, used_at
		 FROM recovery_codes WHERE prefix = ? AND used_at IS NULL`, prefix,
	)
	if err != nil {
		return nil, fmt.Errorf("list recovery codes by prefix: %w", err)
	}
	defer rows.Close()
	var out []*RecoveryCode
	for rows.Next() {
		var c RecoveryCode
		if err := rows.Scan(&c.ID, &c.UserID, &c.CodeHash, &c.Prefix, &c.CreatedAt, &c.UsedAt); err != nil {
			return nil, fmt.Errorf("scan recovery code: %w", err)
		}
		out = append(out, &c)
	}
	if out == nil {
		out = []*RecoveryCode{}
	}
	return out, rows.Err()
}

// MarkRecoveryCodeUsed 将恢复码标记为已使用（一次性兑换）。 仅当 used_at IS NULL 时更新；返回是否实际作废了一条。
func (d *DB) MarkRecoveryCodeUsed(id string, usedAt int64) (bool, error) {
	res, err := d.Exec(
		`UPDATE recovery_codes SET used_at = ? WHERE id = ? AND used_at IS NULL`,
		usedAt, id,
	)
	if err != nil {
		return false, fmt.Errorf("mark recovery code used: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// CountUnusedRecoveryCodes 返回某用户未使用恢复码数量。
func (d *DB) CountUnusedRecoveryCodes(userID string) (int, error) {
	var n int
	err := d.QueryRow(
		`SELECT COUNT(*) FROM recovery_codes WHERE user_id = ? AND used_at IS NULL`, userID,
	).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count unused recovery codes: %w", err)
	}
	return n, nil
}
