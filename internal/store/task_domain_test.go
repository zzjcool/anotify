package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/protocol"
)

var (
	taskDomainTrigger = regexp.MustCompile(`NEW\.(phase|waiting_reason)\s+NOT\s+IN\s*\(([^)]*)\)`)
	sqlStringLiteral  = regexp.MustCompile(`'([^']*)'`)
)

func schemaTaskDomains(t *testing.T) map[string][][]string {
	t.Helper()
	out := map[string][][]string{}
	for _, m := range taskDomainTrigger.FindAllStringSubmatch(schemaSQL, -1) {
		vals := []string{}
		for _, lit := range sqlStringLiteral.FindAllStringSubmatch(m[2], -1) {
			vals = append(vals, lit[1])
		}
		sort.Strings(vals)
		out[m[1]] = append(out[m[1]], vals)
	}
	return out
}

func TestSchemaTaskDomainsMatchProtocol(t *testing.T) {
	got := schemaTaskDomains(t)
	want := map[string][]string{
		"phase":          protocol.TaskPhases(),
		"waiting_reason": append(protocol.WaitingReasons(), ""),
	}
	for column, expected := range want {
		sort.Strings(expected)
		lists := got[column]
		if len(lists) != 2 {
			t.Fatalf("%s 的值域触发器 = %d 条，want 2（INSERT 与 UPDATE 各一条）", column, len(lists))
		}
		for _, list := range lists {
			if !reflect.DeepEqual(list, expected) {
				t.Fatalf("%s 的触发器值域 = %v，want %v（schema.sql 与 protocol 词表漂移）", column, list, expected)
			}
		}
	}
	if store, protocolPhases := TaskPhases(), protocol.TaskPhases(); !reflect.DeepEqual(store, protocolPhases) {
		t.Fatalf("store.TaskPhases() = %v，want %v", store, protocolPhases)
	}
}

func TestTaskDomainTriggersRejectIllegalWrites(t *testing.T) {
	db, task := seedDomainTask(t)
	for _, bad := range []string{"Succeeded", "done", "", "pending "} {
		_, err := db.Exec(`UPDATE tasks SET phase = ? WHERE id = ?`, bad, task.ID)
		if err == nil || !strings.Contains(err.Error(), "phase") {
			t.Fatalf("phase = %q 必须被 phase 值域触发器拒绝，得到 %v", bad, err)
		}
	}
	for _, bad := range []string{"just_kidding", "Waiting_For_Slot", "waiting_for_predecessor "} {
		_, err := db.Exec(`UPDATE tasks SET waiting_reason = ? WHERE id = ?`, bad, task.ID)
		if err == nil || !strings.Contains(err.Error(), "waiting_reason") {
			t.Fatalf("waiting_reason = %q 必须被 waiting_reason 值域触发器拒绝，得到 %v", bad, err)
		}
	}
	for _, good := range protocol.TaskPhases() {
		if _, err := db.Exec(`UPDATE tasks SET phase = ? WHERE id = ?`, good, task.ID); err != nil {
			t.Fatalf("phase = %q 必须被接受: %v", good, err)
		}
	}
	for _, good := range append(protocol.WaitingReasons(), "") {
		if _, err := db.Exec(`UPDATE tasks SET waiting_reason = ? WHERE id = ?`, good, task.ID); err != nil {
			t.Fatalf("waiting_reason = %q 必须被接受: %v", good, err)
		}
	}

	ctx := context.Background()
	conn, err := db.DB.Conn(ctx)
	if err != nil {
		t.Fatalf("take connection: %v", err)
	}
	defer func() { _ = conn.Close() }()
	for _, c := range []struct{ column, value string }{
		{"phase", "done"},
		{"waiting_reason", "just_kidding"},
	} {
		if _, err := conn.ExecContext(ctx, `DROP TABLE IF EXISTS temp.bad_task_row`); err != nil {
			t.Fatalf("drop temp row: %v", err)
		}
		if _, err := conn.ExecContext(ctx, `CREATE TEMP TABLE bad_task_row AS SELECT * FROM tasks WHERE id = ?`, task.ID); err != nil {
			t.Fatalf("copy task row: %v", err)
		}
		if _, err := conn.ExecContext(ctx, `UPDATE bad_task_row SET id = 'tsk_domain_bad', trace_id = 'tr_domain_bad', `+c.column+` = ?`, c.value); err != nil {
			t.Fatalf("poison temp row: %v", err)
		}
		_, err := conn.ExecContext(ctx, `INSERT INTO tasks SELECT * FROM bad_task_row`)
		if err == nil || !strings.Contains(err.Error(), c.column) {
			t.Fatalf("INSERT 的 %s = %q 必须被值域触发器拒绝，得到 %v", c.column, c.value, err)
		}
	}
}

func TestMigrationAddsTaskDomainTriggersInPlace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v-pre-domain.db")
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
	var n int
	if err := raw.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'trigger' AND name LIKE 'trg_tasks_domain_%'`).Scan(&n); err != nil {
		t.Fatalf("probe triggers before head: %v", err)
	}
	if n != 0 {
		t.Fatalf("块 %d 之前不该有值域触发器，找到 %d 条", headVersion, n)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw: %v", err)
	}

	db, err := Open(path)
	if err != nil {
		t.Fatalf("open 缺块 %d 记账的库（应就地应用）: %v", headVersion, err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if v, err := db.SchemaVersion(); err != nil || v != headVersion {
		t.Fatalf("SchemaVersion = %d, %v; want %d", v, err, headVersion)
	}
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'trigger' AND name LIKE 'trg_tasks_domain_%'`).Scan(&n); err != nil {
		t.Fatalf("probe triggers after open: %v", err)
	}
	if n != 4 {
		t.Fatalf("就地迁移后应有 4 条值域触发器，找到 %d 条", n)
	}
	_, task := seedDomainTaskOn(t, db)
	if _, err := db.Exec(`UPDATE tasks SET phase = 'done' WHERE id = ?`, task.ID); err == nil || !strings.Contains(err.Error(), "phase") {
		t.Fatalf("就地迁移后的库仍必须拒绝非法 phase，得到 %v", err)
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
	if err := db2.QueryRow(`SELECT count(*) FROM schema_version`).Scan(&n); err != nil {
		t.Fatalf("count schema_version: %v", err)
	}
	if n != headVersion {
		t.Fatalf("重开后 schema_version 行数 = %d, want %d（每块只记一次账）", n, headVersion)
	}
}

func seedDomainTask(t *testing.T) (*DB, *Task) {
	t.Helper()
	return seedDomainTaskOn(t, newTestDB(t))
}

func seedDomainTaskOn(t *testing.T, db *DB) (*DB, *Task) {
	t.Helper()
	nsID, _ := newTestNS(t, db)
	c := v4Cap(t, db, nsID, "domain-cap", 1)
	return db, v4Task(t, db, nsID, c, "tr_domain", "")
}
