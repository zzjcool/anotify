package v4test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/store"
)

// 迁移机制的外部验收（v4：baseline + 按编号追加的增量块 + 旧库拒绝）；白盒部分在包内测试补。

// TestMigrationSchemaVersion 新建库应用 baseline + 全部增量块，每块记一行账。
func TestMigrationSchemaVersion(t *testing.T) {
	db := openTestDB(t)
	v, err := db.SchemaVersion()
	if err != nil {
		t.Fatalf("schema version: %v", err)
	}
	if v != 40 {
		t.Fatalf("v4 库版本 = %d, want 40", v)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM schema_version`).Scan(&n); err != nil {
		t.Fatalf("count schema_version: %v", err)
	}
	if n != 40 {
		t.Fatalf("schema_version 行数 = %d, want 40（每块只记账一次）", n)
	}
	var version int
	if err := db.QueryRow(`SELECT max(version) FROM schema_version`).Scan(&version); err != nil {
		t.Fatalf("read version: %v", err)
	}
	if version != 40 {
		t.Fatalf("记账最高版本 = %d, want 40", version)
	}
}

// TestMigrationIdempotent 重复 Open 同一库：不重复应用、不重复记账、结构不变。
func TestMigrationIdempotent(t *testing.T) {
	db, path := openTestDBWithPath(t)
	// 灌一点数据：有数据的库重开也必须整体跳过 baseline。
	newNS(t, db, "keep")
	snapshot := snapshotDatabase(t, path)
	before, err := db.SchemaVersion()
	if err != nil {
		t.Fatalf("version before: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	db2, err := store.Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db2.Close() }()
	after, err := db2.SchemaVersion()
	if err != nil {
		t.Fatalf("version after: %v", err)
	}
	if before != after {
		t.Fatalf("schema version changed on reopen: %d → %d", before, after)
	}
	var n int
	if err := db2.QueryRow(`SELECT count(*) FROM schema_version`).Scan(&n); err != nil {
		t.Fatalf("count after reopen: %v", err)
	}
	if n != 40 {
		t.Fatalf("重开后 schema_version 行数 = %d, want 40（每块一行，不重复记账）", n)
	}
	if after := snapshotDatabase(t, path); after != snapshot {
		t.Fatalf("重开改变了行值/DDL/marker:\n before %s\n after %s", snapshot, after)
	}
	// 数据还在（重开不是重建）。
	var nsCount int
	if err := db2.QueryRow(`SELECT count(*) FROM namespaces WHERE slug = 'keep'`).Scan(&nsCount); err != nil {
		t.Fatalf("probe namespaces: %v", err)
	}
	if nsCount != 1 {
		t.Fatalf("重开后命名空间行数 = %d, want 1", nsCount)
	}
}

// TestLegacyDatabaseRejectedVersion 旧库（schema_version 记着 v3 的 11）被明确拒绝。
func TestLegacyDatabaseRejectedVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy-version.db")
	raw := rawSQLite(t, path)
	if _, err := raw.Exec(`CREATE TABLE schema_version (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL)`); err != nil {
		t.Fatalf("create schema_version: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO schema_version (version, applied_at) VALUES (11, 1)`); err != nil {
		t.Fatalf("insert version: %v", err)
	}
	// 旧库里的业务表：拒绝必须发生在应用 baseline 之前，所以它不该被改。
	if _, err := raw.Exec(`CREATE TABLE legacy_keep (id TEXT PRIMARY KEY, value TEXT NOT NULL)`); err != nil {
		t.Fatalf("create legacy table: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO legacy_keep VALUES ('keep-id', 'keep-value')`); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw: %v", err)
	}

	before := snapshotDatabase(t, path)
	_, err := store.Open(path)
	if err == nil {
		t.Fatal("旧库应该被拒绝，实际 Open 成功")
	}
	msg := err.Error()
	if !strings.Contains(msg, "不支持旧库升级") || !strings.Contains(msg, "不会自动删除数据") {
		t.Fatalf("错误信息应说明「不支持旧库升级」且「不会自动删数据」: %v", err)
	}
	// 记账版本高于 headVersion 属于「不是 v4 新建的库」：具名错误，不是结构损坏。
	if !errors.Is(err, store.ErrUnsupportedFormat) {
		t.Fatalf("应返回 ErrUnsupportedFormat，实际: %v", err)
	}
	if errors.Is(err, store.ErrSchemaInvalid) {
		t.Fatalf("不该报 ErrSchemaInvalid（这个库从未声称自己是 v4 布局）: %v", err)
	}

	if after := snapshotDatabase(t, path); after != before {
		t.Fatalf("拒绝改变行值/DDL/marker:\nbefore %s\nafter %s", before, after)
	}
	// 数据没被程序删掉：旧表仍在，且没有被建出 v4 的表。
	raw2 := rawSQLite(t, path)
	defer func() { _ = raw2.Close() }()
	var n int
	if err := raw2.QueryRow(
		`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='legacy_keep'`).Scan(&n); err != nil {
		t.Fatalf("probe legacy table: %v", err)
	}
	if n != 1 {
		t.Fatal("旧库的业务表被删了（程序不许自动删数据）")
	}
	if err := raw2.QueryRow(
		`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='capability_versions'`).Scan(&n); err != nil {
		t.Fatalf("probe capability_versions: %v", err)
	}
	if n != 0 {
		t.Fatal("拒绝之前已经把 baseline 应用了（顺序错）")
	}
}

// TestLegacyDatabaseRejectedTables 没有 schema_version、但已有业务表的旧库同样被拒绝。
func TestLegacyDatabaseRejectedTables(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy-tables.db")
	raw := rawSQLite(t, path)
	if _, err := raw.Exec(`CREATE TABLE users (
		id TEXT PRIMARY KEY, username TEXT NOT NULL UNIQUE, display_name TEXT NOT NULL DEFAULT '',
		role TEXT NOT NULL DEFAULT 'member', disabled INTEGER NOT NULL DEFAULT 0,
		password_hash TEXT NOT NULL DEFAULT '', password_updated_at INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL)`); err != nil {
		t.Fatalf("create users: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw: %v", err)
	}

	_, err := store.Open(path)
	if err == nil {
		t.Fatal("旧库应该被拒绝，实际 Open 成功")
	}
	if !strings.Contains(err.Error(), "旧版业务表") || !strings.Contains(err.Error(), "users") {
		t.Fatalf("错误信息应点名旧库的业务表: %v", err)
	}
	if !errors.Is(err, store.ErrUnsupportedFormat) {
		t.Fatalf("应返回 ErrUnsupportedFormat，实际: %v", err)
	}

	// schema_version 是拒绝之后才该存在的东西：拒绝路径不能先建它。
	raw2 := rawSQLite(t, path)
	defer func() { _ = raw2.Close() }()
	var n int
	if err := raw2.QueryRow(
		`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='schema_version'`).Scan(&n); err != nil {
		t.Fatalf("probe schema_version: %v", err)
	}
	if n != 0 {
		t.Fatal("拒绝旧库之前就先建了 schema_version（会抹掉判据）")
	}
}

// TestSchemaSQLStaticDiscipline 不变量 I1 的静态门禁（契约 A2）：schema.sql 全文（含注释）
// 不得出现可执行命令类概念的那几个英文子串。
//
// 为什么在测试里再来一遍：Makefile 的 contract target 是最快的门，但它不在 `go test` 的门禁里；schema.sql 是唯一事实源。
func TestSchemaSQLStaticDiscipline(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "schema.sql"))
	if err != nil {
		t.Fatalf("read schema.sql: %v", err)
	}
	lower := strings.ToLower(string(src))
	for _, banned := range []string{"argv", "shell", "script"} {
		if strings.Contains(lower, banned) {
			t.Errorf("schema.sql 出现被禁子串 %q（不变量 I1）", banned)
		}
	}
	if !strings.Contains(string(src), "-- +migration 1 baseline") {
		t.Error("schema.sql 缺 `-- +migration 1 baseline` 分块头")
	}
}

// TestMigration13IndexesReachLibraryRecordedAt12 #628：记着 1..12 的库重开后拿到块 13 的三条索引。
func TestMigration13IndexesReachLibraryRecordedAt12(t *testing.T) {
	indexes := []string{
		"idx_tasks_capability_id",
		"idx_task_attempts_capability",
		"idx_task_artifact_manifests_capability",
	}
	hasIndex := func(db *store.DB, name string) bool {
		var n int
		if err := db.QueryRow(
			`SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = ?`, name).Scan(&n); err != nil {
			t.Fatalf("查索引 %s: %v", name, err)
		}
		return n > 0
	}

	db, path := openTestDBWithPath(t)
	for _, idx := range indexes {
		if !hasIndex(db, idx) {
			t.Fatalf("新库缺 %s（块 13 没建出来）", idx)
		}
	}
	// 退回「只应用了 1..12」的存量库：块 13 的产物就是这三条索引。
	for _, idx := range indexes {
		if _, err := db.Exec(`DROP INDEX ` + idx); err != nil {
			t.Fatalf("drop %s: %v", idx, err)
		}
	}
	for _, idx := range []string{
		"idx_task_artifact_objects_live", "idx_task_artifact_objects_purged",
		"idx_task_artifact_uploads_object", "idx_task_artifact_uploads_task",
	} {
		if _, err := db.Exec(`DROP INDEX ` + idx); err != nil {
			t.Fatalf("drop %s: %v", idx, err)
		}
	}
	if _, err := db.Exec(`ALTER TABLE tasks DROP COLUMN dispatch_stale_rejects`); err != nil {
		t.Fatalf("drop column dispatch_stale_rejects: %v", err)
	}
	if _, err := db.Exec(`DROP INDEX IF EXISTS idx_sessions_token_hash`); err != nil {
		t.Fatalf("drop idx_sessions_token_hash: %v", err)
	}
	if _, err := db.Exec(`ALTER TABLE sessions DROP COLUMN token_hash`); err != nil {
		t.Fatalf("drop column token_hash: %v", err)
	}
	for _, col := range []string{"ip", "user_agent"} {
		if _, err := db.Exec(`ALTER TABLE sessions DROP COLUMN ` + col); err != nil {
			t.Fatalf("drop column sessions.%s: %v", col, err)
		}
	}
	if _, err := db.Exec(`DROP INDEX IF EXISTS idx_tasks_rerun_of`); err != nil {
		t.Fatalf("drop idx_tasks_rerun_of: %v", err)
	}
	if _, err := db.Exec(`ALTER TABLE tasks DROP COLUMN rerun_of`); err != nil {
		t.Fatalf("drop column rerun_of: %v", err)
	}
	if _, err := db.Exec(`DROP INDEX idx_tasks_outcome_pending`); err != nil {
		t.Fatalf("drop idx_tasks_outcome_pending: %v", err)
	}
	if _, err := db.Exec(`ALTER TABLE tasks DROP COLUMN outcome_dispatch_attempts`); err != nil {
		t.Fatalf("drop column outcome_dispatch_attempts: %v", err)
	}
	if _, err := db.Exec(`ALTER TABLE tasks DROP COLUMN outcome_dispatched_at`); err != nil {
		t.Fatalf("drop column outcome_dispatched_at: %v", err)
	}
	if _, err := db.Exec(`DROP INDEX IF EXISTS idx_tasks_concurrency_key`); err != nil {
		t.Fatalf("drop idx_tasks_concurrency_key: %v", err)
	}
	if _, err := db.Exec(`ALTER TABLE tasks DROP COLUMN concurrency_key`); err != nil {
		t.Fatalf("drop column concurrency_key: %v", err)
	}
	if _, err := db.Exec(`ALTER TABLE sources DROP COLUMN poll_lease_until`); err != nil {
		t.Fatalf("drop column poll_lease_until: %v", err)
	}
	if _, err := db.Exec(`ALTER TABLE nodes DROP COLUMN supervisor`); err != nil {
		t.Fatalf("drop column nodes.supervisor: %v", err)
	}
	if _, err := db.Exec(`ALTER TABLE users DROP COLUMN bootstrap_only`); err != nil {
		t.Fatalf("drop column users.bootstrap_only: %v", err)
	}
	for _, col := range []string{"knock_nonce_hash", "requester_ip", "requester_ua"} {
		if _, err := db.Exec(`ALTER TABLE cli_auth_sessions DROP COLUMN ` + col); err != nil {
			t.Fatalf("drop column cli_auth_sessions.%s: %v", col, err)
		}
	}
	if _, err := db.Exec(`ALTER TABLE namespace_secrets DROP COLUMN allowed_hosts`); err != nil {
		t.Fatalf("drop column namespace_secrets.allowed_hosts: %v", err)
	}
	revertSecretAuditToV9(t, db)
	for _, col := range []string{"draining", "drained_at", "drained_by"} {
		if _, err := db.Exec(`ALTER TABLE nodes DROP COLUMN ` + col); err != nil {
			t.Fatalf("drop column nodes.%s: %v", col, err)
		}
	}
	if _, err := db.Exec(`ALTER TABLE task_joins DROP COLUMN scope`); err != nil {
		t.Fatalf("drop column task_joins.scope: %v", err)
	}
	if _, err := db.Exec(`DELETE FROM schema_version WHERE version >= 13`); err != nil {
		t.Fatalf("delete ledger 13..16: %v", err)
	}
	if v, err := db.SchemaVersion(); err != nil || v != 12 {
		t.Fatalf("退回后的版本 = %d, %v; want 12", v, err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	db2, err := store.Open(path)
	if err != nil {
		t.Fatalf("reopen 1..12 库: %v", err)
	}
	defer func() { _ = db2.Close() }()
	if v, err := db2.SchemaVersion(); err != nil || v != 40 {
		t.Fatalf("存量库重开后的版本 = %d, %v; want 40", v, err)
	}
	for _, idx := range indexes {
		if !hasIndex(db2, idx) {
			t.Errorf("存量库重开后缺 %s（索引只在 baseline 里，没进增量块？）", idx)
		}
	}
}
func revertSecretAuditToV9(t *testing.T, db *store.DB) {
	t.Helper()
	for _, stmt := range []string{
		`CREATE TABLE namespace_secret_audit_v9 (
			id TEXT PRIMARY KEY,
			namespace_id TEXT NOT NULL REFERENCES namespaces(id) ON DELETE CASCADE,
			name TEXT NOT NULL,
			action TEXT NOT NULL CHECK (action IN ('created', 'rotated', 'deleted')),
			actor_id TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL
		)`,
		`INSERT INTO namespace_secret_audit_v9 (id, namespace_id, name, action, actor_id, created_at)
		 SELECT id, namespace_id, name, action, actor_id, created_at FROM namespace_secret_audit`,
		`DROP TABLE namespace_secret_audit`,
		`ALTER TABLE namespace_secret_audit_v9 RENAME TO namespace_secret_audit`,
		`CREATE INDEX idx_namespace_secret_audit_ns ON namespace_secret_audit(namespace_id, name, created_at)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("退回审计表结构（%s）: %v", stmt, err)
		}
	}
}

func TestMigration38TaskJoinScopeBackfillsDirect(t *testing.T) {
	db, path := openTestDBWithPath(t)
	ns := newNS(t, db, "join-scope")
	c := createCap(t, db, testCap(ns, "fanout", 1, []string{"collect"}))
	parent := newTask(t, db, ns, c, "trace-join-scope", "")
	if _, err := db.Exec(`ALTER TABLE task_joins DROP COLUMN scope`); err != nil {
		t.Fatalf("drop task_joins.scope: %v", err)
	}
	for _, col := range []string{"ip", "user_agent"} {
		if _, err := db.Exec(`ALTER TABLE sessions DROP COLUMN ` + col); err != nil {
			t.Fatalf("drop column sessions.%s: %v", col, err)
		}
	}
	if _, err := db.Exec(
		`INSERT INTO task_joins (parent_task_id, namespace_id, trace_id, policy, to_ref, created_at)
		 VALUES (?, ?, ?, 'all_settled', 'collect', ?)`,
		parent.ID, ns, parent.TraceID, store.Now()); err != nil {
		t.Fatalf("造旧库扇入行: %v", err)
	}
	if _, err := db.Exec(`DELETE FROM schema_version WHERE version >= 38`); err != nil {
		t.Fatalf("退回记账到 37: %v", err)
	}
	if v, err := db.SchemaVersion(); err != nil || v != 37 {
		t.Fatalf("退回后的版本 = %d, %v; want 37", v, err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	reopened, err := store.Open(path)
	if err != nil {
		t.Fatalf("reopen 记账停在 37 的库: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	if v, err := reopened.SchemaVersion(); err != nil || v != 40 {
		t.Fatalf("迁移后版本 = %d, %v; want 40", v, err)
	}
	var scope string
	if err := reopened.QueryRow(`SELECT scope FROM task_joins WHERE parent_task_id = ?`, parent.ID).Scan(&scope); err != nil {
		t.Fatalf("读 scope: %v", err)
	}
	if scope != "direct" {
		t.Fatalf("旧扇入行回填 scope = %q, want direct", scope)
	}
}

func TestMigrationMaterializesWildcardForExistingNodes(t *testing.T) {
	db, path := openTestDBWithPath(t)
	legacy := newClusterNode(t, db, "legacy-node")
	tight := newClusterNode(t, db, "tight-node")
	putNodeCfg(t, db, tight.ID, []string{"team-a"}, nil, nil)

	if _, err := db.Exec(`DROP INDEX IF EXISTS idx_tasks_rerun_of`); err != nil {
		t.Fatalf("drop idx_tasks_rerun_of: %v", err)
	}
	if _, err := db.Exec(`ALTER TABLE tasks DROP COLUMN rerun_of`); err != nil {
		t.Fatalf("drop column rerun_of: %v", err)
	}
	if _, err := db.Exec(`DROP INDEX idx_tasks_outcome_pending`); err != nil {
		t.Fatalf("drop idx_tasks_outcome_pending: %v", err)
	}
	if _, err := db.Exec(`ALTER TABLE tasks DROP COLUMN outcome_dispatch_attempts`); err != nil {
		t.Fatalf("drop column outcome_dispatch_attempts: %v", err)
	}
	if _, err := db.Exec(`ALTER TABLE tasks DROP COLUMN outcome_dispatched_at`); err != nil {
		t.Fatalf("drop column outcome_dispatched_at: %v", err)
	}
	if _, err := db.Exec(`DROP INDEX IF EXISTS idx_tasks_concurrency_key`); err != nil {
		t.Fatalf("drop idx_tasks_concurrency_key: %v", err)
	}
	if _, err := db.Exec(`ALTER TABLE tasks DROP COLUMN concurrency_key`); err != nil {
		t.Fatalf("drop column concurrency_key: %v", err)
	}
	if _, err := db.Exec(`DROP INDEX IF EXISTS idx_sessions_token_hash`); err != nil {
		t.Fatalf("drop idx_sessions_token_hash: %v", err)
	}
	if _, err := db.Exec(`ALTER TABLE sessions DROP COLUMN token_hash`); err != nil {
		t.Fatalf("drop column token_hash: %v", err)
	}
	for _, col := range []string{"ip", "user_agent"} {
		if _, err := db.Exec(`ALTER TABLE sessions DROP COLUMN ` + col); err != nil {
			t.Fatalf("drop column sessions.%s: %v", col, err)
		}
	}
	if _, err := db.Exec(`ALTER TABLE sources DROP COLUMN poll_lease_until`); err != nil {
		t.Fatalf("drop column poll_lease_until: %v", err)
	}
	if _, err := db.Exec(`ALTER TABLE nodes DROP COLUMN supervisor`); err != nil {
		t.Fatalf("drop column nodes.supervisor: %v", err)
	}
	if _, err := db.Exec(`ALTER TABLE users DROP COLUMN bootstrap_only`); err != nil {
		t.Fatalf("drop column users.bootstrap_only: %v", err)
	}
	for _, col := range []string{"knock_nonce_hash", "requester_ip", "requester_ua"} {
		if _, err := db.Exec(`ALTER TABLE cli_auth_sessions DROP COLUMN ` + col); err != nil {
			t.Fatalf("drop column cli_auth_sessions.%s: %v", col, err)
		}
	}
	if _, err := db.Exec(`ALTER TABLE namespace_secrets DROP COLUMN allowed_hosts`); err != nil {
		t.Fatalf("drop column namespace_secrets.allowed_hosts: %v", err)
	}
	revertSecretAuditToV9(t, db)
	for _, col := range []string{"draining", "drained_at", "drained_by"} {
		if _, err := db.Exec(`ALTER TABLE nodes DROP COLUMN ` + col); err != nil {
			t.Fatalf("drop column nodes.%s: %v", col, err)
		}
	}
	if _, err := db.Exec(`ALTER TABLE task_joins DROP COLUMN scope`); err != nil {
		t.Fatalf("drop column task_joins.scope: %v", err)
	}
	if _, err := db.Exec(`DELETE FROM schema_version WHERE version >= 17`); err != nil {
		t.Fatalf("rollback ledger: %v", err)
	}
	if v, err := db.SchemaVersion(); err != nil || v != 16 {
		t.Fatalf("退回后的版本 = %d, %v; want 16", v, err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	db2, err := store.Open(path)
	if err != nil {
		t.Fatalf("reopen 1..16 库: %v", err)
	}
	defer func() { _ = db2.Close() }()
	if v, err := db2.SchemaVersion(); err != nil || v != 40 {
		t.Fatalf("存量库重开后的版本 = %d, %v; want 40", v, err)
	}
	backfilled, err := db2.GetNodeConfig(context.Background(), legacy.ID)
	if err != nil {
		t.Fatalf("get legacy node config: %v", err)
	}
	if !sameStrings(backfilled.Namespaces, []string{"*"}) {
		t.Fatalf("存量节点的回填授权 = %v, want [*]（升级不改变已在线节点的行为）", backfilled.Namespaces)
	}
	tightened, err := db2.GetNodeConfig(context.Background(), tight.ID)
	if err != nil {
		t.Fatalf("get tight node config: %v", err)
	}
	if !sameStrings(tightened.Namespaces, []string{"team-a"}) {
		t.Fatalf("已有配置被回填覆盖: %v, want [team-a]", tightened.Namespaces)
	}
}

// TestMigration32SecretAllowedHostsFailClosed #620：存量凭据升级后 allowed_hosts 是 []（不是 null、不是空串），值不变。
func TestMigration32SecretAllowedHostsFailClosed(t *testing.T) {
	ctx := context.Background()
	db, path := openTestDBWithPath(t)
	nsID := newNS(t, db, "creds")
	if _, err := db.Exec(
		`INSERT INTO namespace_secrets (namespace_id, name, value, created_at, updated_at) VALUES (?, 'gh-token', 'legacy-value', 1, 1)`,
		nsID); err != nil {
		t.Fatalf("造存量凭据: %v", err)
	}
	if _, err := db.Exec(
		`INSERT INTO namespace_secret_audit (id, namespace_id, name, action, actor_id, created_at) VALUES (?, ?, 'gh-token', 'created', 'usr_legacy', 1)`,
		store.NewNamespaceSecretAuditID(), nsID); err != nil {
		t.Fatalf("造存量审计行: %v", err)
	}
	revertSecretAuditToV9(t, db)
	for _, stmt := range []string{
		`ALTER TABLE namespace_secrets DROP COLUMN allowed_hosts`,
		`ALTER TABLE users DROP COLUMN bootstrap_only`,
		`ALTER TABLE task_joins DROP COLUMN scope`,
		`ALTER TABLE sessions DROP COLUMN ip`,
		`ALTER TABLE sessions DROP COLUMN user_agent`,
		`DELETE FROM schema_version WHERE version >= 32`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("退回记着 1..31 的存量库（%s）: %v", stmt, err)
		}
	}
	if v, err := db.SchemaVersion(); err != nil || v != 31 {
		t.Fatalf("退回后的版本 = %d, %v; want 31", v, err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	reopened, err := store.Open(path)
	if err != nil {
		t.Fatalf("reopen 存量库: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	if v, err := reopened.SchemaVersion(); err != nil || v != 40 {
		t.Fatalf("存量库迁移后的版本 = %d, %v; want 40", v, err)
	}
	var raw string
	if err := reopened.QueryRow(
		`SELECT allowed_hosts FROM namespace_secrets WHERE namespace_id = ? AND name = 'gh-token'`, nsID).Scan(&raw); err != nil {
		t.Fatalf("读 allowed_hosts: %v", err)
	}
	if raw != "[]" {
		t.Fatalf("存量凭据回填的 allowed_hosts = %q, want []", raw)
	}
	cred, err := reopened.GetNamespaceCredential(ctx, nsID, "gh-token")
	if err != nil {
		t.Fatalf("读凭据: %v", err)
	}
	if cred.Value != "legacy-value" {
		t.Fatalf("迁移改了存量值: %q", cred.Value)
	}
	if cred.AllowedHosts == nil || len(cred.AllowedHosts) != 0 {
		t.Fatalf("存量凭据迁移后必须 fail closed（[] 而不是 null）: %#v", cred.AllowedHosts)
	}
	audit, err := reopened.ListNamespaceSecretAudit(ctx, nsID, "gh-token", 0, 10)
	if err != nil {
		t.Fatalf("读审计: %v", err)
	}
	if len(audit) != 1 || audit[0].Action != store.NamespaceSecretCreated || audit[0].ActorID != "usr_legacy" {
		t.Fatalf("审计表重建不得丢存量行: %+v", audit)
	}
}
