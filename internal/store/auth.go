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

// ErrLastAuthMethod 表示这次写会抹掉账号的**最后一种**登录方式
// （既没有别的 Passkey，也没有password）。
//
// 它是「跨表不变量」的守卫结果：passkeys 与 users.password_hash 必须至少有一边非空。
// 检测只有在写事务内做才有意义——池是 8 条连接，先查后写的两个请求互相看不见（#609）。
var ErrLastAuthMethod = errors.New("store: 账号至少保留一种登录方式")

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
type Session struct {
	ID         string `json:"id"`
	UserID     string `json:"userId"`
	DeviceName string `json:"deviceName"` // 登录设备名（UA 推断）
	CreatedAt  int64  `json:"createdAt"`
	ExpiresAt  int64  `json:"expiresAt"`
	LastSeen   int64  `json:"lastSeen"`
}

// APIKey 是 api_keys 表的一行（不含明文）。
type APIKey struct {
	ID         string
	UserID     string
	Name       string
	KeyHash    string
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

// ---------- User Password ----------

// UserPassword 是 users 表的密码列（迁移 8：第二套登录模型，与 Passkey 并存）。
//
// 为什么单独一个类型、而不是给 User 加字段：/v1/auth/me 与 admin 用户列表都会直接
// 序列化 User，密码哈希一旦挂上去就是一次真实泄露。哈希只走这条专用通道，
// 只在认证服务内部读一次、用完即弃。
//
// 空串 Hash = 未设置密码（纯 Passkey 账号）；UpdatedAt = 最近一次设置/修改的 unix 秒，
// 0 表示从未设置。
type UserPassword struct {
	Hash      string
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

// SetUserPassword 写 hash + updatedAt（设置与修改同一个入口）。
// 0 行受影响（用户不存在）→ ErrNotFound；上层据此回「用户不存在」。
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
// **不带护栏**：调用方必须先自己确认账号还留着别的登录方式，而且那个确认必须与本次清空
// 在同一个事务里 —— 否则就是 check-then-act。产品路径请用 ClearUserPasswordGuarded。
func (d *DB) ClearUserPassword(userID string) error {
	_, err := d.Exec(
		`UPDATE users SET password_hash = '', password_updated_at = 0 WHERE id = ?`, userID,
	)
	if err != nil {
		return fmt.Errorf("clear user password: %w", err)
	}
	return nil
}

// hasPasswordTx 在事务内读「这个账号有没有password」（非空 hash）。
//
// 必须走 tx（queryExec）：事务外的读落在池里另一条连接、另一个快照上，
// 「检查时成立、提交后不成立」的窗口就是 #609 的根因。用户不存在 → ErrNotFound。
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

// ClearUserPasswordGuarded 在**一个**写事务里完成「至少还有一个 Passkey → 清空password」。
//
// 守卫与清空必须是同一个 BEGIN IMMEDIATE 事务：拆成上位机的
// ListPasskeysByUser + ClearUserPassword 时，并发的「删最后一个 Passkey」与「移除password」
// 各自看到对方**变更前**的状态，双双放行 → 账号 0 Passkey + 0 password（#609 A 的镜像路径）。
//
// 用户不存在 → 幂等成功（与 ClearUserPassword 同语义，无副作用）。
// 没有 Passkey → ErrLastAuthMethod，且一行都不改。
func (d *DB) ClearUserPasswordGuarded(userID string) error {
	ctx := context.Background()
	tx, err := d.BeginTx(ctx, nil) // DSN `_txlock=immediate`：写锁在事务起点就拿到
	if err != nil {
		return fmt.Errorf("clear user password: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var exists int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM users WHERE id = ?`, userID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // 幂等：用户都没了，没什么可清（也不该报「最后一种登录方式」）
	}
	if err != nil {
		return fmt.Errorf("clear user password: %w", err)
	}
	var passkeys int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM passkeys WHERE user_id = ?`, userID).Scan(&passkeys); err != nil {
		return fmt.Errorf("clear user password: %w", err)
	}
	if passkeys == 0 {
		return ErrLastAuthMethod
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE users SET password_hash = '', password_updated_at = 0 WHERE id = ?`, userID); err != nil {
		return fmt.Errorf("clear user password: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("clear user password: %w", err)
	}
	return nil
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
		 FROM passkeys WHERE user_id = ? ORDER BY created_at ASC`, userID,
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

// RenamePasskey 重命名凭证（仅改 name，不动 sign_count/transports/backup 等）。
// 不存在的凭证返回 ErrNotFound，由上层转 404。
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
// **不带护栏**：删最后一个凭证前必须确认还有password，而那个确认
// 只有与本次删除同处一个写事务才有效。产品路径请用 DeletePasskeyGuarded。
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

// DeletePasskeyGuarded 在**一个**写事务里完成「归属校验 → 最后一种登录方式校验 → 删除」。
//
// 为什么不能拆成上位机的 GetPasskey/ListPasskeys/PasswordStatus + DeletePasskey：那些读
// 走的是池里另一条连接（池 8），两个并发 DELETE 各自看到「还有 2 个」→ 都 200 →
// 账号 0 Passkey + 0 password（#609 A）。事务化（BEGIN IMMEDIATE）后两个删除串行化，
// 后一个读得到前一个已提交的结果，于是它看到 `others == 0` 再查password。
//
// 不属于该用户的凭证一律 ErrNotFound（调用方转 404，不泄露凭证存在性）。
// 是最后一个凭证且未设置password → ErrLastAuthMethod，一行都不删。
// 读password失败同样拒绝（fail-closed：宁可拒删，不可把账号锁死）。
func (d *DB) DeletePasskeyGuarded(passkeyID, userID string) error {
	ctx := context.Background()
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("delete passkey: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var owner string
	err = tx.QueryRowContext(ctx, `SELECT user_id FROM passkeys WHERE id = ?`, passkeyID).Scan(&owner)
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
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM passkeys WHERE user_id = ? AND id <> ?`, userID, passkeyID).Scan(&others); err != nil {
		return fmt.Errorf("delete passkey: %w", err)
	}
	if others == 0 {
		hasPw, err := hasPasswordTx(ctx, txExec{tx}, userID)
		if err != nil {
			return err
		}
		if !hasPw {
			return ErrLastAuthMethod
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM passkeys WHERE id = ?`, passkeyID); err != nil {
		return fmt.Errorf("delete passkey: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("delete passkey: %w", err)
	}
	return nil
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
func (d *DB) CreateSession(s *Session) error {
	_, err := d.Exec(
		`INSERT INTO sessions (id, user_id, device_name, created_at, expires_at, last_seen) VALUES (?,?,?,?,?,?)`,
		s.ID, s.UserID, s.DeviceName, s.CreatedAt, s.ExpiresAt, s.LastSeen,
	)
	if err != nil {
		return fmt.Errorf("create session: %w", err)
	}
	return nil
}

// GetSession 按 ID 查会话。
//
// 走语句缓存（#242）：这是每个已登录请求都要打的点，SQL 文本恒定，
// 复用一个 *sql.Stmt 就不必每次重新 `newStmt`（见 stmt.go 的实测结论：
// v1.34.5 上 parse 本身仍会发生，收益要等驱动升到 ≥v1.45.0）。
// 本函数没有 ctx 参数（public 签名不动），用 Background。
func (d *DB) GetSession(id string) (*Session, error) {
	var s Session
	err := d.cachedQueryRowContext(context.Background(),
		`SELECT id, user_id, device_name, created_at, expires_at, last_seen FROM sessions WHERE id = ?`, id,
	).Scan(&s.ID, &s.UserID, &s.DeviceName, &s.CreatedAt, &s.ExpiresAt, &s.LastSeen)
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

// DeleteSession 吊销一个会话。
func (d *DB) DeleteSession(id string) error {
	_, err := d.Exec(`DELETE FROM sessions WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete session: %w", err)
	}
	return nil
}

// ListSessionsByUser 列出某用户的所有会话。
func (d *DB) ListSessionsByUser(userID string) ([]*Session, error) {
	rows, err := d.cachedQueryContext(context.Background(),
		`SELECT id, user_id, device_name, created_at, expires_at, last_seen FROM sessions WHERE user_id = ? ORDER BY created_at DESC`, userID,
	)
	if err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	defer rows.Close()
	var out []*Session
	for rows.Next() {
		var s Session
		if err := rows.Scan(&s.ID, &s.UserID, &s.DeviceName, &s.CreatedAt, &s.ExpiresAt, &s.LastSeen); err != nil {
			return nil, fmt.Errorf("scan session: %w", err)
		}
		out = append(out, &s)
	}
	return out, rows.Err()
}

// ListAPIKeysByUserPage 是 ListAPIKeysByUser 的 keyset 分页版（#377）：同一排序
// (created_at DESC, id DESC)。`afterID == ""` 表示第一页。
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

// ListSessionsByUserPage 是会话列表的 keyset 分页版（#377）：排序
// (created_at DESC, id DESC)，**只含未过期会话**（与 admin.ListAllSessions 同一口径
// `expires_at > now`）。
//
// 为什么过滤放在 SQL 而不是让前端按 expiresAt 自己判：分页之后「本页恰好全过期」
// 会让客户端拿不到任何可用行却还有 continue，前端得写「跳过整页再拉」的循环；
// 而且过期行本来就不该出现在「我的登录会话」里。
func (d *DB) ListSessionsByUserPage(ctx context.Context, userID string, afterAt int64, afterID string, limit int) ([]*Session, error) {
	query := `SELECT id, user_id, device_name, created_at, expires_at, last_seen
		 FROM sessions WHERE user_id = ? AND expires_at > strftime('%s','now')`
	args := []any{userID}
	if afterID != "" {
		query += ` AND (created_at < ? OR (created_at = ? AND id < ?))`
		args = append(args, afterAt, afterAt, afterID)
	}
	query += ` ORDER BY created_at DESC, id DESC LIMIT ?`
	args = append(args, normalizePageLimit(limit))
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list sessions page: %w", err)
	}
	defer rows.Close()
	out := []*Session{}
	for rows.Next() {
		var s Session
		if err := rows.Scan(&s.ID, &s.UserID, &s.DeviceName, &s.CreatedAt, &s.ExpiresAt, &s.LastSeen); err != nil {
			return nil, fmt.Errorf("scan session: %w", err)
		}
		out = append(out, &s)
	}
	return out, rows.Err()
}

// ListPasskeysByUserPage 是 ListPasskeysByUser 的 keyset 分页版（#377）：同一排序
// (created_at ASC, id ASC)。`afterID == ""` 表示第一页。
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
		 FROM api_keys WHERE user_id = ? ORDER BY created_at DESC`, userID,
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

// RevokeAPIKey 停用一个 Key（enabled=0）。
func (d *DB) RevokeAPIKey(id string) error {
	_, err := d.Exec(`UPDATE api_keys SET enabled = 0 WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("revoke api key: %w", err)
	}
	return nil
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
	CodeHash  string
	Prefix    string
	CreatedAt int64
	UsedAt    sql.NullInt64
}

// CreateRecoveryCode 插入一条恢复码（仅存哈希）。
func (d *DB) CreateRecoveryCode(c *RecoveryCode) error {
	_, err := d.Exec(
		`INSERT INTO recovery_codes (id, user_id, code_hash, prefix, created_at, used_at)
		 VALUES (?,?,?,?,?,?)`,
		c.ID, c.UserID, c.CodeHash, c.Prefix, c.CreatedAt, nullableInt64(c.UsedAt),
	)
	if err != nil {
		return fmt.Errorf("create recovery code: %w", err)
	}
	return nil
}

// CreateRecoveryCodes 一次事务插入整批恢复码：要么全部进库，要么一个都没有。
//
// 逐条 CreateRecoveryCode 的写法在中途失败时会留下「不足一批、但明文已经下发给用户」
// 的半批（#609 B 的收尾）：用户手里有码、库里没有对应行。
func (d *DB) CreateRecoveryCodes(codes []*RecoveryCode) error {
	ctx := context.Background()
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("create recovery codes: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, c := range codes {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO recovery_codes (id, user_id, code_hash, prefix, created_at, used_at)
			 VALUES (?,?,?,?,?,?)`,
			c.ID, c.UserID, c.CodeHash, c.Prefix, c.CreatedAt, nullableInt64(c.UsedAt),
		); err != nil {
			return fmt.Errorf("create recovery code: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("create recovery codes: %w", err)
	}
	return nil
}

// ReplaceUnusedRecoveryCodes 在**一个**写事务里「作废该用户全部未用旧码 + 插入新一批」。
//
// 这是「重新生成恢复码」的唯一正确形状：拆成 DeleteUnusedRecoveryCodesByUser + CreateRecoveryCodes
// 时，双击 / 两个标签页的两个请求各自 DELETE 再各自 INSERT（每个码要先跑一次 argon2id，
// 几十 ms 的窗口必然错开）→ **16 个码同时有效**，而用户只看得到其中一批（#609 B）。
// BEGIN IMMEDIATE 串行化后，后一个事务的 DELETE 把前一批一起作废，最终只剩最后一批。
//
// 返回作废的旧码数量。用户不存在 → ErrNotFound（且不插入任何行）。
func (d *DB) ReplaceUnusedRecoveryCodes(userID string, codes []*RecoveryCode) (int64, error) {
	ctx := context.Background()
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("replace recovery codes: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var exists int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM users WHERE id = ?`, userID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("replace recovery codes: %w", err)
	}
	res, err := tx.ExecContext(ctx,
		`DELETE FROM recovery_codes WHERE user_id = ? AND used_at IS NULL`, userID)
	if err != nil {
		return 0, fmt.Errorf("replace recovery codes: %w", err)
	}
	deleted, _ := res.RowsAffected()
	for _, c := range codes {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO recovery_codes (id, user_id, code_hash, prefix, created_at, used_at)
			 VALUES (?,?,?,?,?,?)`,
			c.ID, c.UserID, c.CodeHash, c.Prefix, c.CreatedAt, nullableInt64(c.UsedAt),
		); err != nil {
			return 0, fmt.Errorf("replace recovery codes: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("replace recovery codes: %w", err)
	}
	return deleted, nil
}

// ListUnusedRecoveryCodesByUser 列出某用户未使用的恢复码。
func (d *DB) ListUnusedRecoveryCodesByUser(userID string) ([]*RecoveryCode, error) {
	rows, err := d.Query(
		`SELECT id, user_id, code_hash, prefix, created_at, used_at
		 FROM recovery_codes WHERE user_id = ? AND used_at IS NULL ORDER BY created_at ASC`, userID,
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

// MarkRecoveryCodeUsed 将恢复码标记为已使用（一次性兑换）。
// 仅当 used_at IS NULL 时更新；返回是否实际作废了一条。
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

// DeleteUnusedRecoveryCodesByUser 删除某用户全部未使用的恢复码（重新生成前作废旧集合）。
func (d *DB) DeleteUnusedRecoveryCodesByUser(userID string) (int64, error) {
	res, err := d.Exec(`DELETE FROM recovery_codes WHERE user_id = ? AND used_at IS NULL`, userID)
	if err != nil {
		return 0, fmt.Errorf("delete unused recovery codes: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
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
