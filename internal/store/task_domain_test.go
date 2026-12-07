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
	taskDomainTrigger = regexp.MustCompile(
		`CREATE TRIGGER IF NOT EXISTS trg_tasks_domain_(phase|waiting_reason)_(insert|update)\s+` +
			`BEFORE (INSERT|UPDATE OF (?:phase|waiting_reason)) ON tasks\s+` +
			`WHEN NEW\.(?:phase|waiting_reason) IS NULL OR NEW\.(phase|waiting_reason) NOT IN \(([^)]*)\)`)
	sqlStringLiteral = regexp.MustCompile(`'([^']*)'`)
)

func schemaTaskDomains(t *testing.T) map[string]map[string][]string {
	t.Helper()
	out := map[string]map[string][]string{}
	for _, m := range taskDomainTrigger.FindAllStringSubmatch(schemaSQL, -1) {
		column, nameEvent, event, newColumn, list := m[1], m[2], m[3], m[4], m[5]
		wantEvent := "INSERT"
		if nameEvent == "update" {
			wantEvent = "UPDATE OF " + column
		}
		if event != wantEvent || newColumn != column {
			t.Fatalf("触发器 %s_%s 声明为 %q + NEW.%s，want %q + NEW.%s（事件与名字/列不一致）",
				column, nameEvent, event, newColumn, wantEvent, column)
		}
		values := []string{}
		for _, lit := range sqlStringLiteral.FindAllStringSubmatch(list, -1) {
			values = append(values, lit[1])
		}
		sort.Strings(values)
		if out[column] == nil {
			out[column] = map[string][]string{}
		}
		if _, dup := out[column][event]; dup {
			t.Fatalf("%s 的 %s 触发器不止一条", column, event)
		}
		out[column][event] = values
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
		triggers := got[column]
		if len(triggers) != 2 {
			t.Fatalf("%s 的值域触发器 = %d 条，want 2（INSERT 与 UPDATE OF %s 各一条）", column, len(triggers), column)
		}
		for _, event := range []string{"INSERT", "UPDATE OF " + column} {
			values, ok := triggers[event]
			if !ok {
				t.Fatalf("%s 缺 %s 触发器（已有 %d 条）", column, event, len(triggers))
			}
			if !reflect.DeepEqual(values, expected) {
				t.Fatalf("%s 的 %s 触发器值域 = %v，want %v（schema.sql 与 protocol 词表漂移）", column, event, values, expected)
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
		requireDomainReject(t, err, "phase", bad)
	}
	for _, bad := range []string{"just_kidding", "Waiting_For_Slot", "waiting_for_predecessor "} {
		_, err := db.Exec(`UPDATE tasks SET waiting_reason = ? WHERE id = ?`, bad, task.ID)
		requireDomainReject(t, err, "waiting_reason", bad)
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
	defer func() {
		_, _ = conn.ExecContext(ctx, `DROP TABLE IF EXISTS temp.bad_task_row`)
		_ = conn.Close()
	}()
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
		requireDomainReject(t, err, c.column, c.value)
	}
}

func requireDomainReject(t *testing.T, err error, column, value string) {
	t.Helper()
	msg := "tasks." + column + " 不在封闭值域内"
	if err == nil || !strings.Contains(err.Error(), msg) {
		t.Fatalf("%s = %q 必须被值域触发器以 %q 拒绝，得到 %v", column, value, msg, err)
	}
}

const taskDomainBlock = 36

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
	t.Cleanup(func() { _ = raw.Close() })
	if err := applyBaselineMigration(raw, set[0], nil); err != nil {
		t.Fatalf("apply baseline only: %v", err)
	}
	for _, m := range set {
		if m.version == baselineVersion || m.version >= taskDomainBlock {
			continue
		}
		if err := applyMigration(raw, m, nil); err != nil {
			t.Fatalf("apply migration %d: %v", m.version, err)
		}
	}
	mustExec(t, raw, `INSERT INTO tasks
		   (id, namespace_id, trace_id, capability_id, capability, version, digest, phase, summary, created_at)
		 VALUES ('tsk_domain_dirty', 'ns_domain_dirty', 'tr_domain_dirty', 'capv_domain_dirty',
		         'domain-cap', 1, 'sha256:domain-dirty', 'done', 'kept', 1795721842)`)
	var n int
	if err := raw.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'trigger' AND name LIKE 'trg_tasks_domain_%'`).Scan(&n); err != nil {
		t.Fatalf("probe triggers before head: %v", err)
	}
	if n != 0 {
		t.Fatalf("块 %d 之前不该有值域触发器，找到 %d 条", taskDomainBlock, n)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw: %v", err)
	}

	db, err := Open(path)
	if err != nil {
		t.Fatalf("open 缺块 %d 记账的库（应就地应用）: %v", taskDomainBlock, err)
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
	var (
		phase   string
		summary string
		created int64
	)
	if err := db.QueryRow(`SELECT phase, summary, created_at FROM tasks WHERE id = 'tsk_domain_dirty'`).
		Scan(&phase, &summary, &created); err != nil {
		t.Fatalf("就地迁移后读不到存量脏行: %v", err)
	}
	if phase != "done" || summary != "kept" || created != 1795721842 {
		t.Fatalf("存量脏行被就地迁移改写了：phase=%q summary=%q created_at=%d", phase, summary, created)
	}
	if _, err := db.Exec(`UPDATE tasks SET summary = 'kept-2' WHERE id = 'tsk_domain_dirty'`); err != nil {
		t.Fatalf("存量脏行的非 phase 列更新必须照常放行: %v", err)
	}
	if _, err := db.Exec(`UPDATE tasks SET phase = 'pending' WHERE id = 'tsk_domain_dirty'`); err != nil {
		t.Fatalf("把存量脏行的 phase 修复为合法值必须可行: %v", err)
	}
	if err := db.QueryRow(`SELECT phase FROM tasks WHERE id = 'tsk_domain_dirty'`).Scan(&phase); err != nil || phase != "pending" {
		t.Fatalf("修复后 phase = %q, %v; want pending", phase, err)
	}
	_, task := seedDomainTaskOn(t, db)
	_, err = db.Exec(`UPDATE tasks SET phase = 'done' WHERE id = ?`, task.ID)
	requireDomainReject(t, err, "phase", "done")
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
