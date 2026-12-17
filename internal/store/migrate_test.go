package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/artifact"
)

// TestParseMigrations 校验 schema.sql 的分块序列：编号连续、无重复、名字非空。
//
// squash 之后从 `1 baseline` 重新起算：baseline 不动，新变更按 `2 ...` 往后追加。
// 这里钉住「块数 == 本代码认识的最高版本」（headVersion）——追加了块却忘了 +1 会让新建的库被 legacyVersionError 自己拒掉；反过来改了常量没加块则直接红。
func TestParseMigrations(t *testing.T) {
	set, err := parseMigrations(schemaSQL)
	if err != nil {
		t.Fatalf("parse schema.sql: %v", err)
	}
	if len(set) != headVersion {
		t.Fatalf("schema.sql 有 %d 块，headVersion = %d（追加块必须同步 +1）", len(set), headVersion)
	}
	if set[0].name != "baseline" {
		t.Fatalf("首块名字 = %q，期望 baseline", set[0].name)
	}
	if set[len(set)-1].version != headVersion {
		t.Fatalf("最高版本 = %d，headVersion = %d", set[len(set)-1].version, headVersion)
	}
	seen := map[int]bool{}
	for _, m := range set {
		if seen[m.version] {
			t.Fatalf("duplicate migration version %d", m.version)
		}
		seen[m.version] = true
		if m.name == "" {
			t.Fatalf("migration %d has empty name", m.version)
		}
	}
	if set[0].version != 1 {
		t.Fatalf("first migration version must be 1, got %d", set[0].version)
	}
}

// TestParseMigrationsRejectsGap 断言跳号的迁移序列会被拒绝—— 否则漏掉一个编号会导致「以为迁移过」。
func TestParseMigrationsRejectsGap(t *testing.T) {
	src := `
-- +migration 1 a
SELECT 1;
-- +migration 3 c
SELECT 3;
`
	if _, err := parseMigrations(src); err == nil {
		t.Fatal("expected error for gap in migration sequence, got nil")
	}
}

// TestSchemaVersionRecorded 断言迁移全部记账，且版本号 = schema.sql 里的最高编号。
func TestSchemaVersionRecorded(t *testing.T) {
	db := newTestDB(t)
	set, err := parseMigrations(schemaSQL)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	got, err := db.SchemaVersion()
	if err != nil {
		t.Fatalf("schema version: %v", err)
	}
	if want := set[len(set)-1].version; got != want {
		t.Fatalf("schema version = %d, want %d", got, want)
	}
	// 每条都已记账
	for _, m := range set {
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM schema_version WHERE version=?`, m.version).Scan(&n); err != nil {
			t.Fatalf("count version %d: %v", m.version, err)
		}
		if n != 1 {
			t.Errorf("migration %d recorded %d times, want 1", m.version, n)
		}
	}
}

// TestMigrationIdempotent 重复 Open 同一库：不应重复应用，也不应报错。
func TestMigrationIdempotent(t *testing.T) {
	db, path := newTestDBFile(t)
	before, err := db.SchemaVersion()
	if err != nil {
		t.Fatalf("version before: %v", err)
	}
	// 先灌一点数据（注册会建用户 + 默认命名空间 + 内置能力），再重开：
	// 有数据的库重开也必须整体跳过 baseline（不重复执行、不重复记账）。
	newTestNS(t, db)

	// 关掉再打开
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	db2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = db2.Close() })
	after, err := db2.SchemaVersion()
	if err != nil {
		t.Fatalf("version after: %v", err)
	}
	if before != after {
		t.Fatalf("schema version changed on reopen: %d → %d", before, after)
	}
	// 没有重复记账
	var dup int
	if err := db2.QueryRow(`SELECT count(*) - count(DISTINCT version) FROM schema_version`).Scan(&dup); err != nil {
		t.Fatalf("count duplicates: %v", err)
	}
	if dup != 0 {
		t.Fatalf("schema_version has %d duplicate rows", dup)
	}
}

// TestMigrationFailureRollsBack 注入一个写坏的迁移，断言：
// 1. Open 返回错误（不许吞错） 2. 该版本**未记账**
//  3. 该迁移里的建表**未生效**（事务回滚）
func TestMigrationFailureRollsBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), "broken.db")
	_, err := openWith(path, func(set *migrationSet) {
		// 追加一个必定失败的高编号迁移：前半段合法，后半段语法错误。
		*set = append(*set, migration{
			version: len(*set) + 1,
			name:    "broken",
			body: `CREATE TABLE half_done (id TEXT PRIMARY KEY);
			       CREATE TABLE ))) syntax error (((;`,
		})
	})
	if err == nil {
		t.Fatal("expected Open to fail on broken migration, got nil")
	}
	// 错误信息里要能看出是哪个迁移
	if !strings.Contains(err.Error(), "migration") {
		t.Fatalf("error should mention migration, got: %v", err)
	}

	// 用「不加坏迁移」的方式重开，检查上一个事务确实回滚了
	db, err := Open(path)
	if err != nil {
		t.Fatalf("reopen after failure: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if tableExists(t, db, "half_done") {
		t.Fatal("half_done table exists: failed migration was NOT rolled back")
	}
	if got := mustMaxVersion(t, db); got != len(mustParse(t, schemaSQL)) {
		t.Fatalf("schema version = %d, want %d", got, len(mustParse(t, schemaSQL)))
	}
}

// TestMigrationHookFailureRollsBack hook 里失败同样要回滚且不记账。
func TestMigrationHookFailureRollsBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hookfail.db")
	errSentinel := errors.New("hook boom")
	_, err := openWith(path, func(set *migrationSet) {})
	if err != nil {
		t.Fatalf("baseline open: %v", err)
	}
	// 直接对已建好的库跑一次「带坏 hook 的迁移」
	db, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	extra := migration{version: 999, name: "hookfail", body: `CREATE TABLE hook_half (id TEXT);`}
	if err := applyMigration(db.DB, extra, func(*sql.Tx) error { return errSentinel }); err == nil {
		t.Fatal("expected hook failure to propagate")
	}
	if tableExists(t, db, "hook_half") {
		t.Fatal("hook_half exists: hook failure was NOT rolled back")
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM schema_version WHERE version=999`).Scan(&n); err != nil {
		t.Fatalf("count 999: %v", err)
	}
	if n != 0 {
		t.Fatalf("failed migration recorded in schema_version (%d rows)", n)
	}
}

// TestMigrationNoSwallowedErrors 确认没有旧写法 `_, _ = db.Exec("ALTER TABLE ...")` 那种吞错残留。
//
// 只检查真正的代码行（跳过纯注释：注释里提到旧写法是说明，不是实现）。
func TestMigrationNoSwallowedErrors(t *testing.T) {
	check := func(name, src string) {
		for i, line := range strings.Split(src, "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "//") {
				continue
			}
			if strings.Contains(line, "_, _ = ") {
				t.Errorf("%s:%d swallowed error pattern: %s", name, i+1, trimmed)
			}
		}
	}
	check("schema.sql", schemaSQL)
	check("store.go", readSource(t, "store.go"))
	check("migrate.go", readSource(t, "migrate.go"))
}

// TestNoArgvOrKindInSchema 不变量 I1 / I3 的静态门禁（契约 A2 / A4）。
//
// I1：schema 里不得出现可执行概念（A2 的关键词）。
// I3：**推导量**不落库——capability / node / edge 都没有 kind 列（kind 由 outputs +
// 节点声明推导）。允许 kind 的只有两张表，且都不是推导量：sources.kind（cron / webhook / manual）是用户显式选择的**配置**，没有任何东西能推导出「这个源应该是
// 定时器还是 webhook」；cli_auth_sessions.kind（apikey / passkey）是**授权类型**， 与能力在链上的角色无关。
func TestNoArgvOrKindInSchema(t *testing.T) {
	lower := strings.ToLower(schemaSQL)
	for _, banned := range []string{"argv", "shell", "script"} {
		if strings.Contains(lower, banned) {
			t.Errorf("schema.sql contains banned token %q (invariant I1)", banned)
		}
	}

	kindAllowed := map[string]bool{"sources": true, "cli_auth_sessions": true}
	var curTable string
	for _, line := range strings.Split(schemaSQL, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "--") {
			continue // 注释里的说明不算列定义
		}
		if strings.HasPrefix(strings.ToUpper(trimmed), "CREATE TABLE") {
			curTable = tableNameInCreate(trimmed)
			continue
		}
		if strings.HasPrefix(trimmed, ")") || strings.HasPrefix(trimmed, ";") {
			curTable = ""
			continue
		}
		if !strings.HasPrefix(trimmed, "kind ") || kindAllowed[curTable] {
			continue
		}
		t.Errorf("table %q declares banned column kind (invariant I3): %q", curTable, trimmed)
	}
}

// tableNameInCreate 从 `CREATE TABLE [IF NOT EXISTS] name (` 里取出表名
// （跳过 IF / NOT / EXISTS，并去掉 RENAME 重建留下的引号）。
func tableNameInCreate(line string) string {
	fields := strings.Fields(line)
	for i, f := range fields {
		if !strings.EqualFold(f, "TABLE") {
			continue
		}
		j := i + 1
		for j < len(fields) && (strings.EqualFold(fields[j], "IF") ||
			strings.EqualFold(fields[j], "NOT") || strings.EqualFold(fields[j], "EXISTS")) {
			j++
		}
		if j >= len(fields) {
			return ""
		}
		return strings.Trim(strings.TrimSuffix(fields[j], "("), `"`)
	}
	return ""
}

func mustParse(t *testing.T, src string) migrationSet {
	t.Helper()
	set, err := parseMigrations(src)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return set
}

func mustMaxVersion(t *testing.T, db *DB) int {
	t.Helper()
	v, err := db.SchemaVersion()
	if err != nil {
		t.Fatalf("schema version: %v", err)
	}
	return v
}

// readSource 读取 store 包里的一个源文件（静态门禁用）。
func readSource(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(".", name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(b)
}

// TestMigrationPlaybookReleaseBackfill 是块 2（release 身份）的**存量回填**验收。
//
// 造一个「记账只有 1、回执表还没有 release 列」的 v4 库，再 Open：
//
//	· 块 2 被应用（不重建、不删数据）；
//	· 历史回执的 release 回填成 playbook_slug —— 回填成空串会让它们既归不了组，
//	  也对不上默认 release（= 包名），等于历史实例全部失联；
//	· 新索引落在 (namespace_id, playbook_id, release, created_at)；
//	· 重开幂等（不重复 ALTER、不重复记账）。
func TestMigrationPlaybookReleaseBackfill(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v1-installs.db")
	set, err := parseMigrations(schemaSQL)
	if err != nil {
		t.Fatalf("parse schema.sql: %v", err)
	}
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	raw.SetMaxOpenConns(1)
	if err := applyBaselineMigration(raw, set[0], nil); err != nil {
		t.Fatalf("apply baseline only: %v", err)
	}
	// 老库的形状：列里没有 release（这是块 1 的终态）。
	mustExec(t, raw, `INSERT INTO playbook_installs
		   (id, namespace_id, namespace_slug, playbook_id, playbook_slug,
		    "values", values_digest, receipt, source, created_at)
		 VALUES ('ins_old','ns_old','demo','pb_old','project-chain','{}','sha256:old',
		         '{"apiVersion":"anotify/v1","kind":"InstallReceipt"}','',1700000000)`)
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw: %v", err)
	}

	db, err := Open(path)
	if err != nil {
		t.Fatalf("open v1 db (块 2 应被应用): %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if v, err := db.SchemaVersion(); err != nil || v != headVersion {
		t.Fatalf("SchemaVersion = %d, %v; want %d", v, err, headVersion)
	}
	var release string
	if err := db.QueryRow(`SELECT release FROM playbook_installs WHERE id = 'ins_old'`).Scan(&release); err != nil {
		t.Fatalf("read backfilled release: %v", err)
	}
	if release != "project-chain" {
		t.Fatalf("存量回填 release = %q, want %q（= playbook_slug）", release, "project-chain")
	}
	got := indexColumnsOn(t, db, "playbook_installs", "idx_playbook_installs_release")
	if want := []string{"namespace_id", "playbook_id", "release", "created_at"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("索引列 = %v, want %v", got, want)
	}

	// 重开：块 2 不再重复应用（ALTER 会报 duplicate column），回填值不变。
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	db2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = db2.Close() })
	if v, err := db2.SchemaVersion(); err != nil || v != headVersion {
		t.Fatalf("重开后 SchemaVersion = %d, %v; want %d", v, err, headVersion)
	}
	if err := db2.QueryRow(`SELECT release FROM playbook_installs WHERE id = 'ins_old'`).Scan(&release); err != nil {
		t.Fatalf("重开后读 release: %v", err)
	}
	if release != "project-chain" {
		t.Fatalf("重开改了回填值: %q", release)
	}
}

// TestMigrationTaskBudgetBackfill 是预算回填块的存量回填验收（#800；块 19 引入，块 26 重述）。
//
// 旧版本建行只写默认 3/0，新代码改为建行即钉住 spec：不回填的话，升级瞬间那些还没被 propose 过的
// pending 行会按 3 次预算跑（spec 的 maxAttempts:1 正是「绝不重跑」的表达）；而 attempt>0 的行
// 预算已在 grant 时钉住，回填它们等于追溯改写正在执行的任务。
//
// 造库方式是「跑完整迁移再把 19 起的记账删掉」并把 27 起加过的列撤掉：块 19 是纯 DML（停在 18
// 的库与当时结构一样），但 27、29、31 加了列、32 加了列、33 重建了审计表 CHECK，不撤掉会被判成坏库。
func TestMigrationTaskBudgetBackfill(t *testing.T) {
	db, path := newTestDBFile(t)
	nsID, _ := newTestNS(t, db)
	one := 1
	c := v4CapWith(t, db, &CapabilityVersion{
		NamespaceID: nsID, Name: "legacy-budget", Version: 1,
		Spec: artifact.Spec{
			Params: json.RawMessage(`{}`),
			Run:    artifact.Run{Entrypoint: "run.sh", Files: map[string]string{"run.sh": "#!/bin/sh\nexit 0\n"}},
			Lifecycle: artifact.Lifecycle{
				Idempotent:  true,
				MaxAttempts: &one,
			},
		},
	})
	pending := v4Task(t, db, nsID, c, "tr_legacy_pending", "")
	executed := v4Task(t, db, nsID, c, "tr_legacy_executed", "")
	mustExec(t, db, `UPDATE tasks SET max_attempts = 3, idempotent = 0 WHERE id IN (?,?)`, pending.ID, executed.ID)
	mustExec(t, db, `UPDATE tasks SET attempt = 1 WHERE id = ?`, executed.ID)
	mustExec(t, db, `DELETE FROM schema_version WHERE version >= 19`)
	for _, idx := range []string{"idx_tasks_outcome_pending", "idx_tasks_concurrency_key", "idx_sessions_token_hash", "idx_tasks_rerun_of"} {
		mustExec(t, db, `DROP INDEX IF EXISTS `+idx)
	}
	revertSecretAudit(t, db)
	for _, col := range [][2]string{
		{"tasks", "outcome_dispatched_at"}, {"tasks", "outcome_dispatch_attempts"}, {"tasks", "concurrency_key"},
		{"sessions", "token_hash"}, {"sessions", "ip"}, {"sessions", "user_agent"}, {"sources", "poll_lease_until"},
		{"nodes", "supervisor"},
		{"cli_auth_sessions", "knock_nonce_hash"}, {"cli_auth_sessions", "requester_ip"}, {"cli_auth_sessions", "requester_ua"},
		{"nodes", "draining"}, {"nodes", "drained_at"}, {"nodes", "drained_by"},
		{"users", "bootstrap_only"},
		{"namespace_secrets", "allowed_hosts"},
		{"task_joins", "scope"},
	} {
		mustExec(t, db, `ALTER TABLE `+col[0]+` DROP COLUMN `+col[1])
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("open 缺回填块记账的库（块 26 应被应用）: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	if v, err := reopened.SchemaVersion(); err != nil || v != headVersion {
		t.Fatalf("SchemaVersion = %d, %v; want %d", v, err, headVersion)
	}
	if got := taskBudget(t, reopened, pending.ID); got != [2]int{1, 1} {
		t.Fatalf("在途 pending 行的预算没按钉住正文回填: %v, want [1 1]", got)
	}
	if got := taskBudget(t, reopened, executed.ID); got != [2]int{3, 0} {
		t.Fatalf("已执行过的行被追溯改写: %v, want [3 0]", got)
	}
}

func taskBudget(t *testing.T, db *DB, taskID string) [2]int {
	t.Helper()
	var got [2]int
	if err := db.QueryRow(`SELECT max_attempts, idempotent FROM tasks WHERE id = ?`, taskID).
		Scan(&got[0], &got[1]); err != nil {
		t.Fatalf("read task budget %s: %v", taskID, err)
	}
	return got
}

// TestMigrationInstallPinnedTable 是块 8（安装时快照）的**老库就地迁移**验收：记账只到 7 的 v4 库 Open 上块 8、老回执的 pinned 读出来是 `[]`、重开幂等。
func TestMigrationInstallPinnedTable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v7-installs.db")
	set, err := parseMigrations(schemaSQL)
	if err != nil {
		t.Fatalf("parse schema.sql: %v", err)
	}
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	raw.SetMaxOpenConns(1)
	if err := applyBaselineMigration(raw, set[0], nil); err != nil {
		t.Fatalf("apply baseline only: %v", err)
	}
	for _, m := range set {
		if m.version == baselineVersion || m.version >= headVersion {
			continue
		}
		if err := applyMigration(raw, m, nil); err != nil {
			t.Fatalf("apply migration %d: %v", m.version, err)
		}
	}
	mustExec(t, raw, `INSERT INTO playbook_installs
		   (id, namespace_id, namespace_slug, playbook_id, playbook_slug,
		    "values", values_digest, receipt, source, release, created_at)
		 VALUES ('ins_v7','ns_v7','demo','pb_v7','project-chain','{}','sha256:v7',
		         '{"apiVersion":"anotify/v1","kind":"InstallReceipt","playbook":{"name":"project-chain"},"install":{"id":"ins_v7","at":"2026-11-01T00:00:00Z","dryRun":false},"namespace":"demo","values":{},"valuesDigest":"sha256:v7","created":{"capabilities":[],"sources":[]},"skipped":{"capabilities":[],"sources":[]},"upgraded":[],"unapplied":[],"external":[],"pending":[],"notes":[]}',
		         '','project-chain',1700000000)`)
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw: %v", err)
	}

	db, err := Open(path)
	if err != nil {
		t.Fatalf("open v7 db (块 8 应被应用): %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if v, err := db.SchemaVersion(); err != nil || v != headVersion {
		t.Fatalf("SchemaVersion = %d, %v; want %d", v, err, headVersion)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='playbook_install_pinned'`).Scan(&n); err != nil {
		t.Fatalf("probe pinned table: %v", err)
	}
	if n != 1 {
		t.Fatalf("块 8 没建出 playbook_install_pinned（找到 %d 张）", n)
	}
	got, err := db.GetPlaybookInstall(context.Background(), "ns_v7", "project-chain", "ins_v7")
	if err != nil {
		t.Fatalf("读老回执: %v", err)
	}
	if got.Created.Pinned == nil || len(got.Created.Pinned) != 0 {
		t.Fatalf("老回执 created.pinned = %#v, want 非 nil 的空切片", got.Created.Pinned)
	}
	pins, err := db.PlaybookInstallPinned(context.Background(), "ns_v7", []string{"ins_v7"})
	if err != nil {
		t.Fatalf("读老回执的 pinned 行: %v", err)
	}
	if len(pins) != 0 {
		t.Fatalf("老回执不该有 pinned 行, got %#v", pins)
	}

	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	db2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = db2.Close() })
	if v, err := db2.SchemaVersion(); err != nil || v != headVersion {
		t.Fatalf("重开后 SchemaVersion = %d, %v; want %d", v, err, headVersion)
	}
	var rows int
	if err := db2.QueryRow(`SELECT count(*) FROM schema_version`).Scan(&rows); err != nil {
		t.Fatalf("count schema_version: %v", err)
	}
	if rows != headVersion {
		t.Fatalf("重开后 schema_version 行数 = %d, want %d", rows, headVersion)
	}
}

// TestMigrationNodeDrainingBackfill 是块 29 的存量回填验收（#868）。
//
// 旧库把排空寄存在 nodes.status='draining'；块 29 要把它搬进 draining，并把连接态落成
// offline（fail closed：迁移后还没有 hello 能证明这台机器在线）。旧库没有排空时刻/操作人，
// drained_at/drained_by 留空（不拿 last_seen_at 编造审计事实）。漏了回填，升级瞬间所有
// 排空节点会重新接单。
func TestMigrationNodeDrainingBackfill(t *testing.T) {
	db, path := newTestDBFile(t)
	ctx := context.Background()
	drained := &Node{Name: "v28-drained"}
	if _, err := db.CreateNode(ctx, drained); err != nil {
		t.Fatalf("create drained node: %v", err)
	}
	online := &Node{Name: "v28-online"}
	if _, err := db.CreateNode(ctx, online); err != nil {
		t.Fatalf("create online node: %v", err)
	}
	seenAt := Now() - 120
	mustExec(t, db, `UPDATE nodes SET status = 'draining', last_seen_at = ? WHERE id = ?`, seenAt, drained.ID)
	mustExec(t, db, `UPDATE nodes SET status = 'online', last_seen_at = ? WHERE id = ?`, seenAt, online.ID)
	for _, col := range []string{"draining", "drained_at", "drained_by", "supervisor"} {
		mustExec(t, db, `ALTER TABLE nodes DROP COLUMN `+col)
	}
	mustExec(t, db, `ALTER TABLE users DROP COLUMN bootstrap_only`)
	mustExec(t, db, `ALTER TABLE namespace_secrets DROP COLUMN allowed_hosts`)
	mustExec(t, db, `ALTER TABLE task_joins DROP COLUMN scope`)
	mustExec(t, db, `ALTER TABLE sessions DROP COLUMN ip`)
	mustExec(t, db, `ALTER TABLE sessions DROP COLUMN user_agent`)
	revertSecretAudit(t, db)
	mustExec(t, db, `DELETE FROM schema_version WHERE version >= 29`)
	if v, err := db.SchemaVersion(); err != nil || v != 28 {
		t.Fatalf("退回后的版本 = %d, %v; want 28", v, err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	db2, err := Open(path)
	if err != nil {
		t.Fatalf("open 记账停在 28 的库（块 29 应被应用）: %v", err)
	}
	t.Cleanup(func() { _ = db2.Close() })
	if v, err := db2.SchemaVersion(); err != nil || v != headVersion {
		t.Fatalf("存量库重开后的版本 = %d, %v; want %d", v, err, headVersion)
	}
	var (
		draining  int
		drainedAt sql.NullInt64
		drainedBy string
		status    string
	)
	if err := db2.QueryRow(`SELECT draining, drained_at, drained_by, status FROM nodes WHERE id = ?`, drained.ID).
		Scan(&draining, &drainedAt, &drainedBy, &status); err != nil {
		t.Fatalf("read backfilled row: %v", err)
	}
	if draining != 1 || drainedAt.Valid || drainedBy != "" || status != NodeStatusOffline {
		t.Fatalf("回填行 = draining %d / at %v / by %q / status %q, want 1 / NULL / \"\" / offline",
			draining, drainedAt, drainedBy, status)
	}
	if err := db2.QueryRow(`SELECT draining, drained_at, drained_by, status FROM nodes WHERE id = ?`, online.ID).
		Scan(&draining, &drainedAt, &drainedBy, &status); err != nil {
		t.Fatalf("read online row: %v", err)
	}
	if draining != 0 || drainedAt.Valid || drainedBy != "" || status != NodeStatusOnline {
		t.Fatalf("非排空行被迁移改写: draining %d / at %v / by %q / status %q", draining, drainedAt, drainedBy, status)
	}
}

func revertSecretAudit(t *testing.T, db *DB) {
	t.Helper()
	mustExec(t, db, `DROP TABLE namespace_secret_audit`)
	mustExec(t, db, `CREATE TABLE namespace_secret_audit (
		id TEXT PRIMARY KEY,
		namespace_id TEXT NOT NULL REFERENCES namespaces(id) ON DELETE CASCADE,
		name TEXT NOT NULL,
		action TEXT NOT NULL CHECK (action IN ('created', 'rotated', 'deleted')),
		actor_id TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL
	)`)
	mustExec(t, db, `CREATE INDEX idx_namespace_secret_audit_ns ON namespace_secret_audit(namespace_id, name, created_at)`)
}
