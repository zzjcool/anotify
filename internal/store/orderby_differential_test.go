package store

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
)

type orderLayout struct {
	fixture      func(t *testing.T, db *DB) func(t *testing.T, i int)
	read         func(t *testing.T, db *DB) []string
	want         []string
	wantByLayout func(reverse bool) []string
	inserts      int
}

func (c orderLayout) insertCount() int {
	if c.inserts > 0 {
		return c.inserts
	}
	return len(c.want)
}

func orderLayoutIDs(prefix string, n int, desc bool) []string {
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		idx := i
		if desc {
			idx = n - 1 - i
		}
		out = append(out, fmt.Sprintf("%s-%02d", prefix, idx))
	}
	return out
}

func orderLayoutSequences(t *testing.T, c orderLayout, n int) (fwd, rev []string) {
	t.Helper()
	build := func(reverse bool) []string {
		db := newTestDB(t)
		insert := c.fixture(t, db)
		for k := 0; k < n; k++ {
			i := k
			if reverse {
				i = n - 1 - k
			}
			insert(t, i)
		}
		return c.read(t, db)
	}
	return build(false), build(true)
}

func orderLayoutProblem(fwd, rev []string) string {
	if pageTestEqualStrings(fwd, rev) {
		return ""
	}
	return fmt.Sprintf("同一份逻辑数据换一个插入序后顺序变了：正序=%v 反序=%v", fwd, rev)
}

func orderLayoutCase(name string, c orderLayout) func(*testing.T) {
	return func(t *testing.T) {
		fwd, rev := orderLayoutSequences(t, c, c.insertCount())
		if c.wantByLayout != nil {
			if !pageTestEqualStrings(fwd, c.wantByLayout(false)) {
				t.Fatalf("%s 正序插入的顺序 = %v, want %v", name, fwd, c.wantByLayout(false))
			}
			if !pageTestEqualStrings(rev, c.wantByLayout(true)) {
				t.Fatalf("%s 反序插入的顺序 = %v, want %v", name, rev, c.wantByLayout(true))
			}
			return
		}
		if problem := orderLayoutProblem(fwd, rev); problem != "" {
			t.Fatalf("%s 的 ORDER BY 不是全序（并列行跟物理插入序走）—— %s", name, problem)
		}
		if !pageTestEqualStrings(fwd, c.want) {
			t.Fatalf("%s 的顺序 = %v, want %v", name, fwd, c.want)
		}
	}
}

func orderLayoutUser(t *testing.T, db *DB) string {
	t.Helper()
	const userID = "usr-diff"
	if _, err := db.Exec(`INSERT INTO users (id, username, created_at) VALUES (?,?,?)`, userID, "diff-user", 1000); err != nil {
		t.Fatalf("seed diff user: %v", err)
	}
	return userID
}

func orderLayoutExec(t *testing.T, db *DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("seed %q: %v", query, err)
	}
}

const (
	orderLayoutRows          = 8
	orderLayoutTopUsersRows  = 12
	orderLayoutTopUsersLimit = 10
)

func orderLayoutEventsCase() orderLayout {
	return orderLayout{
		fixture: func(t *testing.T, db *DB) func(t *testing.T, i int) {
			nsID := newTestExtraNS(t, db, "diff-events")
			return func(t *testing.T, i int) {
				orderLayoutExec(t, db,
					`INSERT INTO events (id, namespace_id, trace_id, source, type, created_at) VALUES (?,?,?,?,?,?)`,
					fmt.Sprintf("evt-%02d", i), nsID, "tr-diff", "src-diff", "diff.event", 1000)
			}
		},
		read: func(t *testing.T, db *DB) []string {
			rows, err := db.ListGlobalEvents(context.Background(), 500)
			if err != nil {
				t.Fatalf("list global events: %v", err)
			}
			return pageTestIDs(rows, func(r *AdminGlobalEvent) string { return r.ID })
		},
		want: orderLayoutIDs("evt", orderLayoutRows, true),
	}
}

func orderLayoutAllSessionsCase() orderLayout {
	return orderLayout{
		fixture: func(t *testing.T, db *DB) func(t *testing.T, i int) {
			userID := orderLayoutUser(t, db)
			return func(t *testing.T, i int) {
				orderLayoutExec(t, db,
					`INSERT INTO sessions (id, user_id, device_name, created_at, expires_at, last_seen) VALUES (?,?,?,?,?,?)`,
					fmt.Sprintf("ses-%02d", i), userID, "diff", 500, Now()+3600, 7777)
			}
		},
		read: func(t *testing.T, db *DB) []string {
			rows, err := db.ListAllSessions(context.Background())
			if err != nil {
				t.Fatalf("list all sessions: %v", err)
			}
			return pageTestIDs(rows, func(r *AdminSessionRow) string { return r.ID })
		},
		want: orderLayoutIDs("ses", orderLayoutRows, true),
	}
}

func orderLayoutUserSessionsCase() orderLayout {
	return orderLayout{
		fixture: func(t *testing.T, db *DB) func(t *testing.T, i int) {
			userID := orderLayoutUser(t, db)
			return func(t *testing.T, i int) {
				orderLayoutExec(t, db,
					`INSERT INTO sessions (id, user_id, device_name, created_at, expires_at, last_seen) VALUES (?,?,?,?,?,?)`,
					fmt.Sprintf("ses-%02d", i), userID, "diff", 1000, Now()+3600, int64(i))
			}
		},
		read: func(t *testing.T, db *DB) []string {
			rows, err := db.ListSessionsByUser(context.Background(), "usr-diff")
			if err != nil {
				t.Fatalf("list sessions by user: %v", err)
			}
			return pageTestIDs(rows, func(r *Session) string { return r.ID })
		},
		want: orderLayoutIDs("ses", orderLayoutRows, true),
		wantByLayout: func(reverse bool) []string {
			return orderLayoutIDs("ses", orderLayoutRows, !reverse)
		},
	}
}

func orderLayoutAPIKeysCase() orderLayout {
	return orderLayout{
		fixture: func(t *testing.T, db *DB) func(t *testing.T, i int) {
			userID := orderLayoutUser(t, db)
			return func(t *testing.T, i int) {
				orderLayoutExec(t, db,
					`INSERT INTO api_keys (id, user_id, name, key_hash, prefix, created_at) VALUES (?,?,?,?,?,?)`,
					fmt.Sprintf("key-%02d", i), userID, "diff", "hash", "prefix", 1000)
			}
		},
		read: func(t *testing.T, db *DB) []string {
			rows, err := db.ListAPIKeysByUser("usr-diff")
			if err != nil {
				t.Fatalf("list api keys by user: %v", err)
			}
			return pageTestIDs(rows, func(r *APIKey) string { return r.ID })
		},
		want: orderLayoutIDs("key", orderLayoutRows, true),
	}
}

func orderLayoutPasskeysCase() orderLayout {
	return orderLayout{
		fixture: func(t *testing.T, db *DB) func(t *testing.T, i int) {
			userID := orderLayoutUser(t, db)
			return func(t *testing.T, i int) {
				orderLayoutExec(t, db,
					`INSERT INTO passkeys (id, user_id, public_key, created_at) VALUES (?,?,x'00',?)`,
					fmt.Sprintf("pk-%02d", i), userID, 1000)
			}
		},
		read: func(t *testing.T, db *DB) []string {
			rows, err := db.ListPasskeysByUser("usr-diff")
			if err != nil {
				t.Fatalf("list passkeys by user: %v", err)
			}
			return pageTestIDs(rows, func(r *Passkey) string { return r.ID })
		},
		want: orderLayoutIDs("pk", orderLayoutRows, false),
	}
}

func orderLayoutRecoveryCodesCase() orderLayout {
	return orderLayout{
		fixture: func(t *testing.T, db *DB) func(t *testing.T, i int) {
			userID := orderLayoutUser(t, db)
			return func(t *testing.T, i int) {
				orderLayoutExec(t, db,
					`INSERT INTO recovery_codes (id, user_id, code_hash, prefix, created_at) VALUES (?,?,?,?,?)`,
					fmt.Sprintf("rc-%02d", i), userID, "hash", "prefix", 1000)
			}
		},
		read: func(t *testing.T, db *DB) []string {
			rows, err := db.ListUnusedRecoveryCodesByUser("usr-diff")
			if err != nil {
				t.Fatalf("list recovery codes by user: %v", err)
			}
			return pageTestIDs(rows, func(r *RecoveryCode) string { return r.ID })
		},
		want: orderLayoutIDs("rc", orderLayoutRows, false),
	}
}

func orderLayoutTopUsersCase() orderLayout {
	return orderLayout{
		fixture: func(t *testing.T, db *DB) func(t *testing.T, i int) {
			return func(t *testing.T, i int) {
				orderLayoutExec(t, db,
					`INSERT INTO users (id, username, created_at) VALUES (?,?,?)`,
					fmt.Sprintf("usr-%02d", i), fmt.Sprintf("diff-%02d", i), 1000)
			}
		},
		read: func(t *testing.T, db *DB) []string {
			stats, err := db.SystemStats(context.Background(), Now()-86400)
			if err != nil {
				t.Fatalf("system stats: %v", err)
			}
			return pageTestIDs(stats.TopUsers, func(r UserMetric) string { return r.UserID })
		},
		want:    orderLayoutIDs("usr", orderLayoutTopUsersLimit, false),
		inserts: orderLayoutTopUsersRows,
		wantByLayout: func(reverse bool) []string {
			return orderLayoutIDs("usr", orderLayoutTopUsersRows, reverse)[:orderLayoutTopUsersLimit]
		},
	}
}

func orderByClauseFromSource(t *testing.T, file, needle string) string {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("读 %s 失败: %v", file, err)
	}
	pattern := regexp.MustCompile(`ORDER BY ([A-Za-z0-9_., ]+)` + "`")
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.Contains(line, needle) {
			continue
		}
		clause := pattern.FindStringSubmatch(line)
		if clause == nil {
			t.Fatalf("%s 里 %q 的 ORDER BY 子句解析不出（换行或写法变了）: %q", file, needle, line)
		}
		return strings.TrimSpace(clause[1])
	}
	t.Fatalf("%s 里找不到包含 %q 的子句", file, needle)
	return ""
}

func orderLayoutDeploymentsCase() orderLayout {
	return orderLayout{
		fixture: func(t *testing.T, db *DB) func(t *testing.T, i int) {
			nsID := newTestExtraNS(t, db, "diff-deploy")
			node := v4Node(t, db, "diff-node", 0)
			cap := v4Cap(t, db, nsID, "diff-cap", 1)
			return func(t *testing.T, i int) {
				orderLayoutExec(t, db,
					`INSERT INTO deployments (id, namespace_id, node_id, capability_id, digest, state, reason, created_at, updated_at)
					 VALUES (?,?,?,?,?,?,?,?,?)`,
					fmt.Sprintf("dep-%02d", i), nsID, node.ID, cap.ID, fmt.Sprintf("digest-%02d", i), DeploymentPending, "", 1000, 1000)
			}
		},
		read: func(t *testing.T, db *DB) []string {
			nsID := ""
			if err := db.QueryRowContext(context.Background(), `SELECT namespace_id FROM deployments LIMIT 1`).Scan(&nsID); err != nil {
				t.Fatalf("取测试命名空间: %v", err)
			}
			capID := ""
			if err := db.QueryRowContext(context.Background(), `SELECT capability_id FROM deployments LIMIT 1`).Scan(&capID); err != nil {
				t.Fatalf("取测试能力: %v", err)
			}
			clause := orderByClauseFromSource(t, "deployment.go", "WHERE d.namespace_id = ? AND d.capability_id = ? ORDER BY")
			rows, err := db.QueryContext(context.Background(),
				deploymentSelect+` WHERE d.namespace_id = ? AND d.capability_id = ? ORDER BY `+clause, nsID, capID)
			if err != nil {
				t.Fatalf("read deployments with production clause %q: %v", clause, err)
			}
			defer rows.Close()
			var out []string
			for rows.Next() {
				dp, err := scanDeploymentRow(rows)
				if err != nil {
					t.Fatalf("scan deployment: %v", err)
				}
				out = append(out, dp.ID)
			}
			if err := rows.Err(); err != nil {
				t.Fatalf("deployment rows: %v", err)
			}
			return out
		},
		want: orderLayoutIDs("dep", orderLayoutRows, false),
	}
}

func TestOrderByLayoutDifferential(t *testing.T) {
	cases := []struct {
		name string
		body orderLayout
	}{
		{"admin-global-events", orderLayoutEventsCase()},
		{"admin-all-sessions", orderLayoutAllSessionsCase()},
		{"admin-top-users", orderLayoutTopUsersCase()},
		{"auth-sessions-by-user", orderLayoutUserSessionsCase()},
		{"auth-api-keys-by-user", orderLayoutAPIKeysCase()},
		{"auth-passkeys-by-user", orderLayoutPasskeysCase()},
		{"auth-recovery-codes-by-user", orderLayoutRecoveryCodesCase()},
		{"deployment-by-node", orderLayoutDeploymentsCase()},
	}
	for _, c := range cases {
		t.Run(c.name, orderLayoutCase(c.name, c.body))
	}
}

func TestOrderByLayoutDifferentialSelfProof(t *testing.T) {
	t.Run("events 去掉破平局键必须被判红", func(t *testing.T) {
		fixed := orderLayoutEventsCase()
		base := fixed
		base.read = func(t *testing.T, db *DB) []string {
			rows, err := db.QueryContext(context.Background(), `SELECT id FROM events ORDER BY created_at DESC`)
			if err != nil {
				t.Fatalf("base query: %v", err)
			}
			defer rows.Close()
			var out []string
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					t.Fatalf("scan base id: %v", err)
				}
				out = append(out, id)
			}
			return out
		}
		fwd, rev := orderLayoutSequences(t, base, fixed.insertCount())
		if orderLayoutProblem(fwd, rev) == "" {
			t.Fatalf("判据对这个形状失明：%v 与 %v 相同也算「全序」", fwd, rev)
		}
	})

	t.Run("deployments 只按 node_id 排序必须被判红", func(t *testing.T) {
		fixed := orderLayoutDeploymentsCase()
		base := fixed
		base.read = func(t *testing.T, db *DB) []string {
			nsID, capID := "", ""
			if err := db.QueryRowContext(context.Background(), `SELECT namespace_id FROM deployments LIMIT 1`).Scan(&nsID); err != nil {
				t.Fatalf("ns: %v", err)
			}
			if err := db.QueryRowContext(context.Background(), `SELECT capability_id FROM deployments LIMIT 1`).Scan(&capID); err != nil {
				t.Fatalf("cap: %v", err)
			}
			rows, err := db.QueryContext(context.Background(),
				deploymentSelect+` WHERE d.namespace_id = ? AND d.capability_id = ? ORDER BY d.node_id`, nsID, capID)
			if err != nil {
				t.Fatalf("base query: %v", err)
			}
			defer rows.Close()
			var out []string
			for rows.Next() {
				dp, err := scanDeploymentRow(rows)
				if err != nil {
					t.Fatalf("scan: %v", err)
				}
				out = append(out, dp.ID)
			}
			return out
		}
		fwd, rev := orderLayoutSequences(t, base, fixed.insertCount())
		if orderLayoutProblem(fwd, rev) == "" {
			t.Fatalf("判据对这个形状失明：%v 与 %v 相同也算「全序」", fwd, rev)
		}
	})
}

func TestOrderByKnownGapBudgetIsZero(t *testing.T) {
	if orderByKnownGapBudget != 0 {
		t.Fatalf("orderByKnownGapBudget = %d, want 0（#1171 后 8 条子句都已补唯一末键，预算只许降）", orderByKnownGapBudget)
	}
	if len(orderByKnownGaps) != 0 {
		t.Fatalf("orderByKnownGaps 还留着 %d 条登记，want 0：修好一条就要删登记（过期登记会被门禁判红）", len(orderByKnownGaps))
	}
}
