package store

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// ErrLastAdmin 是「至少保留一个**启用的**超级管理员」这条不变量的具名拒绝（#597）。
//
// 它只由 UpdateUserRoleGuarded / UpdateUserDisabledGuarded 返回，语义是
// 「这条写会把部署变成 0 个启用 admin」，调用方映射成 409。
var ErrLastAdmin = errors.New("store: 至少保留一个启用的超级管理员")

// ---------- Admin 查询（超管后台用） ----------

// UserCount 返回用户总数（用于「首用户判定」与仪表盘）。
func (d *DB) UserCount(ctx context.Context) (int64, error) {
	var n int64
	if err := d.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&n); err != nil {
		return 0, fmt.Errorf("user count: %w", err)
	}
	return n, nil
}

// AdminCount 返回 **admin 角色**用户数（**包含已禁用的**）。
//
// 它是展示/统计口径，**不能**拿来当「还有别的超管吗」的守卫依据（#597 的根因之一）：
//   - 它把已禁用的 admin 也算进去，而不变量是「至少一个**启用的** admin」——
//     {A 启用, B 启用, C 已禁用} 里 A、B 并发互禁时，C 会被误算成「还有别人」；
//   - 更根本的是「先读计数、再写」本身跨了两次池操作（池 = 8，store.go:38），
//     两次之间没有任何串行化。守卫必须与被守卫的写合成**同一条语句**，
//     见 UpdateUserRoleGuarded / UpdateUserDisabledGuarded。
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

// ListUsersWithStats 列出全部用户并附各用户的实体计数（管理后台用户页用）。
// 按 created_at ASC 排序（首注册用户排最前，便于识别超管来源），末键用 rowid 破平局：
// created_at 是秒级时间戳，同秒注册的两个用户若只按 created_at 排，谁在前由查询计划决定
// （orderby_tiebreak_test.go 里登记过这一条；1461f7e4 的 42.5% 随机红是同形状）。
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

// ListUsersWithStatsPage 是 ListUsersWithStats 的 keyset 分页版（#377）：同一排序
// (created_at ASC, rowid ASC)。`afterID == ""` 表示第一页。
//
// 原查询只按 created_at 排序：同一秒创建的两个用户在翻页时没有稳定位置
// （页边界可能重复或漏行），这里补破平局键。
//
// **破平局用 rowid 而不是 id**：id 是 `usr_` + crypto/rand，同一毫秒创建的两个用户
// 谁在前由随机低位决定 —— 既违背「首注册用户排最前」（admin 常常是第一行），也让
// 断言该语义的用例随机红（#377 复审实测 TestAdmin_ListUsers 42.5% 失败、基线 0/40）。
// rowid 是插入序，稳定且与「注册先后」同义。游标形状不变（仍是 created_at + id），
// 用 id 反查 rowid 只多一次唯一索引查找。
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

// SystemStats 是管理后台的系统级总览统计。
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

	return s, nil
}

// UpdateUserRole 是**不带守卫**的无条件写：直接改角色，不校验「是否最后一个 admin」。
// 返回受影响行数（0=不存在）。
//
// 只给开发工具（cmd/devseed）与测试用——它们本来就要能强制改角色。
// 任何面向用户的写路径（HTTP 后台）必须走 UpdateUserRoleGuarded（#597）。
func (d *DB) UpdateUserRole(ctx context.Context, id, role string) (int64, error) {
	res, err := d.ExecContext(ctx,
		`UPDATE users SET role = ? WHERE id = ?`, role, id)
	if err != nil {
		return 0, fmt.Errorf("update user role: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// UpdateUserDisabled 是 UpdateUserRole 的禁用版（无条件写，不校验最后一个 admin）。
// 返回受影响行数（0=不存在）。同样只给开发工具与测试用；
// 面向用户的写路径必须走 UpdateUserDisabledGuarded（#597）。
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

// lastAdminGuard 是「除目标（?）外还有 ≥1 个**启用的** admin」这一条件。
//
// 口径必须是「启用的」，不能沿用 AdminCount 的「全部 admin 角色」（含已禁用）：
// 不变量是「任何时刻 ≥1 个**启用的** admin」——已禁用的 admin 进不了后台，
// 把它算成「还有别的 admin」会让 {A 启用, B 启用, C 已禁用} 里 A、B 并发互禁
// 变成 0 个启用 admin（#597 场景 C）。
//
// 参数顺序：目标 id、RoleAdmin。`role <> ?` 是短路条件：目标是 member 时无需守卫
// （降权一个非 admin 不减少启用 admin 数）；目标已是 admin 时才去数「除它之外」。
const lastAdminGuard = `(role <> ? OR (SELECT COUNT(*) FROM users o ` +
	`WHERE o.id <> ? AND o.role = ? AND o.disabled = 0) >= 1)`

// UpdateUserRoleGuarded 改角色，并把「至少保留一个启用的 admin」守卫合进**同一条** UPDATE。
//
// 为什么必须是单语句（#597）：旧写法是 AdminCount() → UpdateUserRole() 两次池操作，
// 池放开到 8 之后两者之间没有任何串行化（store.go:38；同形状的历史事故见 identity.go 的
// RoleAuto）。两个 admin 并发互相降权时，两边都读到「库里还有 2 个 admin」，
// 两条 UPDATE 依次落库 → 0 个 admin，而产品内没有「恢复超管」的入口
// （只能停服手改 SQLite）。单条 UPDATE 在 SQLite 里是原子的（单写者 + 语句级），
// 后一个写者一定看到前一个的结果。
//
// 返回：nil = 已写入；ErrNotFound = 用户不存在；
// ErrLastAdmin = 这次降权会留下 0 个启用的 admin。提权不减少启用 admin 数，因此不加守卫。
func (d *DB) UpdateUserRoleGuarded(ctx context.Context, id, role string) error {
	query := `UPDATE users SET role = ? WHERE id = ?`
	args := []any{role, id}
	if role == RoleMember {
		query += ` AND ` + lastAdminGuard
		args = append(args, RoleAdmin, id, RoleAdmin)
	}
	return d.execGuardedWrite(ctx, "update user role guarded", query, args, id)
}

// UpdateUserDisabledGuarded 设置禁用状态，守卫语义与 UpdateUserRoleGuarded 相同：
// 禁用会留下 0 个**启用的** admin → ErrLastAdmin。启用不减少启用 admin 数，不加守卫。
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

// execGuardedWrite 执行一条带守卫的条件写，并把「0 行」区分成 404 / 409。
//
// 0 行只有两种原因：**用户不存在**，或**守卫命中**。这里的再读只用来决定回哪个状态码，
// 不参与不变量判定（不变量已经由刚才那条语句自己的原子性保证了），所以走连接池即可。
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
	if limit <= 0 || limit > 500 {
		limit = 50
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
