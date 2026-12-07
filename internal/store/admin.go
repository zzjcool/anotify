package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ErrLastAdmin 是「至少保留一个启用的超级管理员」的具名拒绝（#597），调用方映射成 409。
var ErrLastAdmin = errors.New("store: 至少保留一个启用的超级管理员")

func (d *DB) UserCount(ctx context.Context) (int64, error) {
	var n int64
	if err := d.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&n); err != nil {
		return 0, fmt.Errorf("user count: %w", err)
	}
	return n, nil
}

// AdminCount 返回 admin 角色用户数（**含已禁用的**）。这是展示口径，不能当条件写判据：
// 它既把已禁用的算成「还有别的 admin」，又跨了两次池操作（池 = 8），并发下失效（#597）。
func (d *DB) AdminCount(ctx context.Context) (int64, error) {
	var n int64
	if err := d.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM users WHERE role = ?`, RoleAdmin).Scan(&n); err != nil {
		return 0, fmt.Errorf("admin count: %w", err)
	}
	return n, nil
}

// UserWithStats 是管理后台用户列表的一行：用户基础信息 + 该用户的实体计数。
//
// #205：`MessageCount`（该用户所属组织的事件数）随组织层一起删除 ——
// 现在「用户 → 事件」没有任何对应关系（事件属于命名空间），硬留只能造假数。
type UserWithStats struct {
	User
	KeyCount     int64 `json:"keyCount"`
	SessionCount int64 `json:"sessionCount"`
}

// ListUsersWithStats 列出全部用户并附实体计数，created_at ASC + rowid 破平局（orderby_tiebreak_test.go）。
func (d *DB) ListUsersWithStats(ctx context.Context) ([]*UserWithStats, error) {
	rows, err := d.QueryContext(ctx,
		`SELECT u.id, u.username, u.display_name, u.role, u.disabled, u.created_at,
		        (SELECT COUNT(*) FROM api_keys  k WHERE k.user_id = u.id),
		        (SELECT COUNT(*) FROM sessions  s WHERE s.user_id = u.id)
		 FROM users u
		 ORDER BY u.created_at ASC, u.rowid ASC`)
	if err != nil {
		return nil, fmt.Errorf("list users with stats: %w", err)
	}
	defer rows.Close()
	var out []*UserWithStats
	for rows.Next() {
		var u UserWithStats
		var disabled int
		if err := rows.Scan(&u.ID, &u.Username, &u.DisplayName, &u.Role, &disabled, &u.CreatedAt,
			&u.KeyCount, &u.SessionCount); err != nil {
			return nil, fmt.Errorf("scan user with stats: %w", err)
		}
		u.Disabled = disabled != 0
		out = append(out, &u)
	}
	return out, rows.Err()
}

// UserWithStatsByID 按 id 取单个用户并附实体计数（管理后台单用户详情）。
//
// 计数口径必须和 ListUsersWithStats 逐字一致：同一份投影、同两条子查询。
// 不存在返回 ErrNotFound。
func (d *DB) UserWithStatsByID(ctx context.Context, id string) (*UserWithStats, error) {
	var u UserWithStats
	var disabled int
	err := d.cachedQueryRowContext(ctx,
		`SELECT u.id, u.username, u.display_name, u.role, u.disabled, u.created_at,
		        (SELECT COUNT(*) FROM api_keys  k WHERE k.user_id = u.id),
		        (SELECT COUNT(*) FROM sessions  s WHERE s.user_id = u.id)
		 FROM users u
		 WHERE u.id = ?`, id).
		Scan(&u.ID, &u.Username, &u.DisplayName, &u.Role, &disabled, &u.CreatedAt,
			&u.KeyCount, &u.SessionCount)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get user with stats: %w", err)
	}
	u.Disabled = disabled != 0
	return &u, nil
}

// ListUsersWithStatsPage 是 ListUsersWithStats 的 keyset 分页版（#377）：同一排序，
// afterID == "" 表示第一页；破平局用 rowid（id 是随机串，同一毫秒创建的两个用户排序不稳定）。
func (d *DB) ListUsersWithStatsPage(ctx context.Context, afterAt int64, afterID string, limit int) ([]*UserWithStats, error) {
	query := `SELECT u.id, u.username, u.display_name, u.role, u.disabled, u.created_at,
	        (SELECT COUNT(*) FROM api_keys  k WHERE k.user_id = u.id),
	        (SELECT COUNT(*) FROM sessions  s WHERE s.user_id = u.id)
	 FROM users u`
	args := []any{}
	if afterID != "" {
		query += ` WHERE (u.created_at > ? OR (u.created_at = ? AND u.rowid > (SELECT rowid FROM users u2 WHERE u2.id = ?)))`
		args = append(args, afterAt, afterAt, afterID)
	}
	query += ` ORDER BY u.created_at ASC, u.rowid ASC LIMIT ?`
	args = append(args, normalizePageLimit(limit))
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list users with stats page: %w", err)
	}
	defer rows.Close()
	out := []*UserWithStats{}
	for rows.Next() {
		var u UserWithStats
		var disabled int
		if err := rows.Scan(&u.ID, &u.Username, &u.DisplayName, &u.Role, &disabled, &u.CreatedAt,
			&u.KeyCount, &u.SessionCount); err != nil {
			return nil, fmt.Errorf("scan user with stats: %w", err)
		}
		u.Disabled = disabled != 0
		out = append(out, &u)
	}
	return out, rows.Err()
}

type SystemStats struct {
	UserCount      int64        `json:"userCount"`      // 用户总数
	AdminCount     int64        `json:"adminCount"`     // 超管数
	MessageCount   int64        `json:"messageCount"`   // 消息总数
	TodayMessages  int64        `json:"todayMessages"`  // 今日消息数
	KeyCount       int64        `json:"keyCount"`       // API Key 总数
	SessionCount   int64        `json:"sessionCount"`   // 活跃会话数
	SucceededTasks int64        `json:"succeededTasks"` // 终态任务里 succeeded 的数量
	FinishedTasks  int64        `json:"finishedTasks"`  // 终态任务数（succeeded|failed|cancelled|abandoned）
	Daily          []DayCount   `json:"daily"`          // 近 N 天每天全站消息数
	TopUsers       []UserMetric `json:"topUsers"`       // 最近活跃 Top N 用户（见 ListTopUsers）
	DB             DBFileStats  `json:"db"`             // 库文件与页/freelist 占用（FileStats）
}

// UserMetric 是 TopN 用户指标（仪表盘 Top 活跃用户）。
//
// #205：`MessageCount`（按 org_members 算的事件数）随组织层删除；活跃度改用
// 会话的最近活跃时间（`sessions.last_seen` 的最大值）——这是现在唯一存在的
// per-user 活动事实，且不会因为「没有组织」而失去定义。
type UserMetric struct {
	UserID      string `json:"userId"`
	Username    string `json:"username"`
	DisplayName string `json:"displayName"`
	// LastSeenAt 是该用户最近一次会话活跃时刻（unixepoch 秒；0 = 从没登录过）。
	LastSeenAt int64 `json:"lastSeenAt"`
}

// SystemStats 计算全站总览统计。sinceSec 为热力图起始（unixepoch 秒）。
func (d *DB) SystemStats(ctx context.Context, sinceSec int64) (*SystemStats, error) {
	s := &SystemStats{Daily: []DayCount{}, TopUsers: []UserMetric{}}

	queries := []struct {
		dst  *int64
		sql  string
		args []any
		name string
	}{
		{&s.UserCount, `SELECT COUNT(*) FROM users`, nil, "user count"},
		{&s.AdminCount, `SELECT COUNT(*) FROM users WHERE role = ?`, []any{RoleAdmin}, "admin count"},
		// #205：过去 7 天有活动的用户数曾经靠 org_members JOIN events 算，
		// 组织层删除后「用户 → 事件」没有对应关系，这个口径不再可计算，字段一并删除。
		// MessageCount 字段名保留（前端/接口契约不变），语义已是"事件数"。
		// 改名会让管理后台 API 变成破坏性变更，收益不足。
		// 事件数排除人工试跑（origin='test'）：口径与 MessageStats 一致（L-D6）。
		{&s.MessageCount, `SELECT COUNT(*) FROM events WHERE origin <> 'test'`, nil, "event count"},
		{&s.TodayMessages,
			`SELECT COUNT(*) FROM events WHERE origin <> 'test' AND created_at >= ?`,
			[]any{startOfLocalDayUnix(time.Now())}, "today events"},
		{&s.KeyCount, `SELECT COUNT(*) FROM api_keys`, nil, "key count"},
		{&s.SessionCount, `SELECT COUNT(*) FROM sessions WHERE expires_at > strftime('%s','now')`, nil, "session count"},
	}
	for _, q := range queries {
		if err := d.QueryRowContext(ctx, q.sql, q.args...).Scan(q.dst); err != nil {
			return nil, fmt.Errorf("system stats %s: %w", q.name, err)
		}
	}

	// 任务完成统计（口径见 #80）：
	//
	//	SucceededTasks = 成功任务数（phase=succeeded）
	//	FinishedTasks  = 已结束任务数（四个终态相位）
	//
	// 以前查 deliveries 表统计"推送送达"，但那张表随旧消息模型一起删除了。
	// 现在的语义是"任务办成了没有"——推送只是其中一种任务结果。
	if err := d.QueryRowContext(ctx,
		`SELECT
		   COALESCE(SUM(CASE WHEN phase = ? THEN 1 ELSE 0 END),0),
		   COUNT(*)
		 FROM tasks
		 WHERE phase IN (?,?,?,?)`,
		TaskSucceeded, TaskSucceeded, TaskFailed, TaskCancelled, TaskAbandoned).
		Scan(&s.SucceededTasks, &s.FinishedTasks); err != nil {
		return nil, fmt.Errorf("system stats task outcomes: %w", err)
	}

	// 近 N 天每天全站事件数
	rows, err := d.QueryContext(ctx,
		`SELECT strftime('%Y-%m-%d', created_at, 'unixepoch') AS day, COUNT(*)
		 FROM events
		 WHERE origin <> 'test' AND created_at >= ?
		 GROUP BY day ORDER BY day`, sinceSec)
	if err != nil {
		return nil, fmt.Errorf("system stats daily: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var dc DayCount
		if err := rows.Scan(&dc.Day, &dc.Count); err != nil {
			return nil, fmt.Errorf("system stats daily scan: %w", err)
		}
		s.Daily = append(s.Daily, dc)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("system stats daily rows: %w", err)
	}

	// Top 10 活跃用户：按「最近一次会话活跃」降序（#205 之后不再有 per-org 事件计数）
	trows, err := d.QueryContext(ctx,
		`SELECT u.id, u.username, u.display_name,
		        COALESCE((SELECT MAX(s.last_seen) FROM sessions s WHERE s.user_id = u.id), 0)
		 FROM users u
		 ORDER BY COALESCE((SELECT MAX(s2.last_seen) FROM sessions s2 WHERE s2.user_id = u.id), 0) DESC,
		          u.created_at ASC
		 LIMIT 10`)
	if err != nil {
		return nil, fmt.Errorf("system stats top users: %w", err)
	}
	defer trows.Close()
	for trows.Next() {
		var u UserMetric
		if err := trows.Scan(&u.UserID, &u.Username, &u.DisplayName, &u.LastSeenAt); err != nil {
			return nil, fmt.Errorf("system stats top users scan: %w", err)
		}
		s.TopUsers = append(s.TopUsers, u)
	}
	if err := trows.Err(); err != nil {
		return nil, fmt.Errorf("system stats top users rows: %w", err)
	}

	if s.DB, err = d.FileStats(ctx); err != nil {
		return nil, err
	}

	return s, nil
}

// UpdateUserRole 是无条件写（0=不存在），只给 devseed 与测试；HTTP 后台必须走 Guarded 版。
func (d *DB) UpdateUserRole(ctx context.Context, id, role string) (int64, error) {
	res, err := d.ExecContext(ctx,
		`UPDATE users SET role = ? WHERE id = ?`, role, id)
	if err != nil {
		return 0, fmt.Errorf("update user role: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// UpdateUserDisabled 同 UpdateUserRole，HTTP 后台必须走 UpdateUserDisabledGuarded。
func (d *DB) UpdateUserDisabled(ctx context.Context, id string, disabled bool) (int64, error) {
	v := 0
	if disabled {
		v = 1
	}
	res, err := d.ExecContext(ctx,
		`UPDATE users SET disabled = ? WHERE id = ?`, v, id)
	if err != nil {
		return 0, fmt.Errorf("update user disabled: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// lastAdminGuard：「除目标外还有 ≥1 个启用的 admin」。口径必须是启用的（已禁用的进不了后台），
// `role <> ?` 短路目标是 member 的情况。参数顺序：目标 id、RoleAdmin。
const lastAdminGuard = `(role <> ? OR (SELECT COUNT(*) FROM users o ` +
	`WHERE o.id <> ? AND o.role = ? AND o.disabled = 0) >= 1)`

// UpdateUserRoleGuarded 改角色，并把「至少保留一个启用的 admin」合进**同一条** UPDATE：
// 旧写法 AdminCount() → UpdateUserRole() 跳两次池操作，两个 admin 并发互降时两边都读到
// 旧计数、两条 UPDATE 都落库 → 0 个 admin（#597）。单语句在 SQLite 里是原子的，后一个
// 写者一定看到前一个的结果；提权不减少启用 admin 数，所以不加这个条件。
func (d *DB) UpdateUserRoleGuarded(ctx context.Context, id, role string) error {
	query := `UPDATE users SET role = ? WHERE id = ?`
	args := []any{role, id}
	if role == RoleMember {
		query += ` AND ` + lastAdminGuard
		args = append(args, RoleAdmin, id, RoleAdmin)
	}
	return d.execGuardedWrite(ctx, "update user role guarded", query, args, id)
}

// UpdateUserDisabledGuarded 同 UpdateUserRoleGuarded：禁用会留下 0 个启用 admin → ErrLastAdmin。
func (d *DB) UpdateUserDisabledGuarded(ctx context.Context, id string, disabled bool) error {
	v := 0
	if disabled {
		v = 1
	}
	query := `UPDATE users SET disabled = ? WHERE id = ?`
	args := []any{v, id}
	if disabled {
		query += ` AND ` + lastAdminGuard
		args = append(args, RoleAdmin, id, RoleAdmin)
	}
	return d.execGuardedWrite(ctx, "update user disabled guarded", query, args, id)
}

// execGuardedWrite 把「0 行」区分成 ErrNotFound / ErrLastAdmin；再读只决定状态码，不参与判定。
func (d *DB) execGuardedWrite(ctx context.Context, op, query string, args []any, id string) error {
	res, err := d.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	if _, err := d.GetUserByID(id); err != nil {
		if errors.Is(err, ErrNotFound) {
			return ErrNotFound
		}
		return fmt.Errorf("%s: re-read target: %w", op, err)
	}
	return ErrLastAdmin
}

// AdminGlobalMessages 是管理后台全局消息流的一行（跨用户）。
// AdminGlobalEvent 是全站事件流的一行（跨命名空间 —— #205 之后没有组织这一层）。
//
// 替代旧 AdminGlobalMessage：事件中心里"发生了什么"是 events，
// 不再是"给某人推过的消息"。
type AdminGlobalEvent struct {
	ID          string `json:"id"`
	NamespaceID string `json:"namespaceId"`
	Source      string `json:"source"`
	Type        string `json:"type"`
	TraceID     string `json:"traceId"`
	DeliveryID  string `json:"deliveryId"`
	CreatedAt   int64  `json:"createdAt"`
}

// ListGlobalEvents 列出全站最近事件（跨命名空间，按 created_at DESC）。limit 上限 500。
func (d *DB) ListGlobalEvents(ctx context.Context, limit int) ([]*AdminGlobalEvent, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	rows, err := d.QueryContext(ctx,
		`SELECT id, namespace_id, source, type, trace_id, COALESCE(delivery_id, ''), created_at
		 FROM events
		 ORDER BY created_at DESC
		 LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("list global events: %w", err)
	}
	defer rows.Close()
	out := []*AdminGlobalEvent{} // 不变量 I9：空列表是 [] 不是 null
	for rows.Next() {
		var e AdminGlobalEvent
		if err := rows.Scan(&e.ID, &e.NamespaceID, &e.Source, &e.Type, &e.TraceID, &e.DeliveryID, &e.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan global event: %w", err)
		}
		out = append(out, &e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate global events: %w", err)
	}
	return out, nil
}

// AdminSessionRow 是管理后台活跃会话总览的一行。
//
// ID 是**可公开**的会话标识（#589）：不再是 Cookie 值，管理员拿到它也冒充不了用户。
// token_hash 刻意不在这里出现 —— 管理接口没有理由读凭据派生值。
type AdminSessionRow struct {
	ID         string `json:"id"`
	UserID     string `json:"userId"`
	Username   string `json:"username"`
	DeviceName string `json:"deviceName"`
	CreatedAt  int64  `json:"createdAt"`
	ExpiresAt  int64  `json:"expiresAt"`
	LastSeen   int64  `json:"lastSeen"`
}

// ListAllSessions 列出全站活跃会话（expires_at > now），按 last_seen DESC。
func (d *DB) ListAllSessions(ctx context.Context) ([]*AdminSessionRow, error) {
	rows, err := d.QueryContext(ctx,
		`SELECT s.id, s.user_id, u.username, s.device_name, s.created_at, s.expires_at, s.last_seen
		 FROM sessions s
		 LEFT JOIN users u ON u.id = s.user_id
		 WHERE s.expires_at > strftime('%s','now')
		 ORDER BY s.last_seen DESC
		 LIMIT 500`)
	if err != nil {
		return nil, fmt.Errorf("list all sessions: %w", err)
	}
	defer rows.Close()
	var out []*AdminSessionRow
	for rows.Next() {
		var s AdminSessionRow
		if err := rows.Scan(&s.ID, &s.UserID, &s.Username, &s.DeviceName, &s.CreatedAt, &s.ExpiresAt, &s.LastSeen); err != nil {
			return nil, fmt.Errorf("scan admin session: %w", err)
		}
		out = append(out, &s)
	}
	return out, rows.Err()
}
