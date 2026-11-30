package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// testNSSeq 给 newTestNS 造出的小命名空间发递增 slug（同一个库里必须唯一）。
var testNSSeq atomic.Int64

// newTestDBFile 打开一个**文件**后备的测试库并返回路径。
//
// 与 auth_test.go 里 :memory: 的 newTestDB 的区别：这里的库可以关掉再打开，
// 迁移测试（老库升级 / 失败回滚后重开）需要同一份数据。
func newTestDBFile(t *testing.T) (db *DB, path string) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "test.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, path
}

// newTestNS 造一个用户 + 一个它自己的命名空间，返回 (命名空间 id, userID)。
// 为什么用它：#205 之后「组织」没了，命名空间是唯一隔离维度，多数用例只关心"这一套资源"。
// #621 起注册只建一个 `default`（其余返回 nil），所以非首个注册在这里显式 CreateNamespace：
// 一次调用 = 一套独立资源，与注册次数解耦。
func newTestNS(t *testing.T, db *DB) (namespaceID, userID string) {
	t.Helper()
	ctx := context.Background()
	u := &User{ID: NewUserID(), Username: "u-" + NewUserID(), DisplayName: "测试用户", CreatedAt: Now()}
	ns, err := db.RegisterUser(ctx, u)
	if err != nil {
		t.Fatalf("register user: %v", err)
	}
	if ns == nil {
		ns, err = db.CreateNamespace(ctx, fmt.Sprintf("t-%d", testNSSeq.Add(1)), "测试命名空间")
		if err != nil {
			t.Fatalf("create test namespace: %v", err)
		}
	}
	return ns.ID, u.ID
}

// newTestExtraNS 在**同一个部署**里再建一个命名空间（不建用户），
// 用于断言"两个命名空间的数据互不影响"。
func newTestExtraNS(t *testing.T, db *DB, slug string) (namespaceID string) {
	t.Helper()
	ns, err := db.CreateNamespace(context.Background(), slug, slug)
	if err != nil {
		t.Fatalf("create extra namespace %q: %v", slug, err)
	}
	return ns.ID
}

// tableExists 判断表是否存在（迁移断言用）。
func tableExists(t *testing.T, db *DB, name string) bool {
	t.Helper()
	var n int
	if err := db.QueryRow(
		`SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?`, name).Scan(&n); err != nil {
		t.Fatalf("probe table %s: %v", name, err)
	}
	return n > 0
}

// columnNames 返回表的列名集合。
func columnNames(t *testing.T, db *DB, table string) map[string]bool {
	t.Helper()
	rows, err := db.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		t.Fatalf("probe columns of %s: %v", table, err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan column: %v", err)
		}
		out[name] = true
	}
	return out
}

// mustExec 执行 SQL，失败即 Fatal。
func mustExec(t *testing.T, db interface {
	Exec(string, ...any) (sql.Result, error)
}, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatalf("exec %q: %v", q, err)
	}
}

// ---------- schema 形状 / 查询计划 helper（baseline 结构门禁与计划门禁用）----------

// indexColumnsOn 返回 table 上名为 index 的索引的列序（按 seqno 升序）；索引不存在即 Fatal。
//
// 按表名参数化（同一个索引名可能在不同表上都被断言），读不到唯一一条就 Fatal。
// 纯测试侧 helper，不改生产代码。
func indexColumnsOn(t *testing.T, db *DB, table, index string) []string {
	t.Helper()
	if n := countIndexRows(t, db, table, index); n != 1 {
		t.Fatalf("表 %s 上名为 %s 的索引有 %d 条, want 1", table, index, n)
	}
	rows, err := db.Query(`SELECT name FROM pragma_index_info(?) ORDER BY seqno`, index)
	if err != nil {
		t.Fatalf("read columns of index %s: %v", index, err)
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan column of index %s: %v", index, err)
		}
		cols = append(cols, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate columns of index %s: %v", index, err)
	}
	return cols
}

// countIndexRows 数 sqlite_master 里「某表上某名字的索引」有几条（幂等断言用）。
func countIndexRows(t *testing.T, db *DB, table, index string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(
		`SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = ? AND tbl_name = ?`,
		index, table).Scan(&n); err != nil {
		t.Fatalf("count index %s on %s: %v", index, table, err)
	}
	return n
}

// explainQueryPlan 跑 `EXPLAIN QUERY PLAN <query>`，把每行的 detail 列按行返回。
//
// 不写死列数：modernc 驱动目前返回 (id, parent, notused, detail)，但那属于驱动细节，
// 这里按 rows.Columns() 动态取值再拼成一行字符串，只在断言与日志里用。
func explainQueryPlan(t *testing.T, db *DB, query string, args ...any) []string {
	t.Helper()
	rows, err := db.Query(`EXPLAIN QUERY PLAN `+query, args...)
	if err != nil {
		t.Fatalf("explain query plan: %v", err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatalf("columns of explain result: %v", err)
	}
	var out []string
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatalf("scan explain row: %v", err)
		}
		parts := make([]string, len(vals))
		for i, v := range vals {
			if b, ok := v.([]byte); ok {
				parts[i] = string(b)
				continue
			}
			parts[i] = fmt.Sprint(v)
		}
		out = append(out, strings.Join(parts, "|"))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate explain rows: %v", err)
	}
	if len(out) == 0 {
		t.Fatal("EXPLAIN QUERY PLAN 没有任何输出")
	}
	return out
}
