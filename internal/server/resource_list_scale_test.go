package server

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strconv"
	"sync/atomic"
	"testing"

	sqlite "modernc.org/sqlite"

	"github.com/zzjcool/anotify/internal/store"
)

type listStmtCounters struct {
	connQueries atomic.Int64
	stmtQueries atomic.Int64
	execs       atomic.Int64
}

func (c *listStmtCounters) reset() {
	c.connQueries.Store(0)
	c.stmtQueries.Store(0)
	c.execs.Store(0)
}

func (c *listStmtCounters) statements() int64 {
	return c.connQueries.Load() + c.stmtQueries.Load() + c.execs.Load()
}

type listCountingDriver struct {
	c *listStmtCounters
}

func (d *listCountingDriver) Open(name string) (driver.Conn, error) {
	conn, err := (&sqlite.Driver{}).Open(name)
	if err != nil {
		return nil, err
	}
	return &listCountingConn{Conn: conn, c: d.c}, nil
}

type listCountingConn struct {
	driver.Conn
	c *listStmtCounters
}

func (c *listCountingConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	pc, ok := c.Conn.(driver.ConnPrepareContext)
	if !ok {
		return nil, fmt.Errorf("语句数夹具失效：底层驱动没有实现 driver.ConnPrepareContext")
	}
	st, err := pc.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	return &listCountingStmt{Stmt: st, c: c.c}, nil
}

func (c *listCountingConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.c.connQueries.Add(1)
	qc, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return nil, fmt.Errorf("语句数夹具失效：底层驱动没有实现 driver.QueryerContext")
	}
	return qc.QueryContext(ctx, query, args)
}

func (c *listCountingConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.c.execs.Add(1)
	ec, ok := c.Conn.(driver.ExecerContext)
	if !ok {
		return nil, fmt.Errorf("语句数夹具失效：底层驱动没有实现 driver.ExecerContext")
	}
	return ec.ExecContext(ctx, query, args)
}

type listCountingStmt struct {
	driver.Stmt
	c *listStmtCounters
}

func (s *listCountingStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	s.c.stmtQueries.Add(1)
	sc, ok := s.Stmt.(driver.StmtQueryContext)
	if !ok {
		return nil, fmt.Errorf("语句数夹具失效：底层语句没有实现 driver.StmtQueryContext")
	}
	return sc.QueryContext(ctx, args)
}

func (s *listCountingStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	s.c.execs.Add(1)
	sc, ok := s.Stmt.(driver.StmtExecContext)
	if !ok {
		return nil, fmt.Errorf("语句数夹具失效：底层语句没有实现 driver.StmtExecContext")
	}
	return sc.ExecContext(ctx, args)
}

var listCountingDriverSeq atomic.Int64

func newCountingCapEnv(tb testing.TB) (*capTestEnv, *listStmtCounters) {
	tb.Helper()
	counters := &listStmtCounters{}
	name := fmt.Sprintf("sqlite-list-counting-%d", listCountingDriverSeq.Add(1))
	sql.Register(name, &listCountingDriver{c: counters})
	db, err := store.OpenWithDriver(filepath.Join(tb.TempDir(), "test.db"), name)
	if err != nil {
		tb.Fatalf("open db: %v", err)
	}
	tb.Cleanup(func() { _ = db.Close() })
	env := newCapTestEnvOnDB(tb, db)
	counters.reset()
	return env, counters
}

func newCountingPlaybookEnv(tb testing.TB) (*playbookTestEnv, *listStmtCounters) {
	tb.Helper()
	counters := &listStmtCounters{}
	name := fmt.Sprintf("sqlite-list-counting-%d", listCountingDriverSeq.Add(1))
	sql.Register(name, &listCountingDriver{c: counters})
	db, err := store.OpenWithDriver(filepath.Join(tb.TempDir(), "test.db"), name)
	if err != nil {
		tb.Fatalf("open db: %v", err)
	}
	tb.Cleanup(func() { _ = db.Close() })
	env := newPlaybookTestEnvOnDB(tb, db)
	counters.reset()
	return env, counters
}

func seedScaleNodes(tb testing.TB, db *store.DB, count int) []*store.Node {
	tb.Helper()
	ctx := context.Background()
	out := make([]*store.Node, 0, count)
	for i := 0; i < count; i++ {
		name := fmt.Sprintf("scale-node-%03d", i)
		if _, err := db.CreateNode(ctx, &store.Node{Name: name, DeclaredNamespaces: []string{"*"}}); err != nil {
			tb.Fatalf("create node %q: %v", name, err)
		}
		node, err := db.GetNodeByName(ctx, name)
		if err != nil {
			tb.Fatalf("get node %q: %v", name, err)
		}
		cfg, err := db.GetNodeConfig(ctx, node.ID)
		if err != nil {
			tb.Fatalf("get node config: %v", err)
		}
		cfg.Namespaces = []string{"*"}
		if err := db.PutNodeConfig(ctx, cfg); err != nil {
			tb.Fatalf("put node config: %v", err)
		}
		out = append(out, node)
	}
	return out
}

func seedCapabilityPage(tb testing.TB, env *capTestEnv, rows int) []*store.CapabilityVersion {
	tb.Helper()
	ctx := context.Background()
	env.createCapability(tb, env.nsA, "scale-template", "#!/bin/sh\necho scale\n")
	template, err := env.db.GetCapabilityLatest(ctx, env.nsA, "scale-template")
	if err != nil {
		tb.Fatalf("read template: %v", err)
	}
	for i := 0; i < rows; i++ {
		spec := template.Spec
		spec.Next = nil
		if i%10 == 0 {
			spec.Next = []string{"scale-template"}
		}
		body, err := json.Marshal(spec)
		if err != nil {
			tb.Fatalf("marshal spec: %v", err)
		}
		digest := fmt.Sprintf("sha256:%064x", i+1)
		name := fmt.Sprintf("scale-cap-%03d", i/5)
		version := i%5 + 2
		if _, err := env.db.ExecContext(ctx,
			`INSERT INTO capability_versions
			   (id, namespace_id, name, display_name, version, spec, digest, fold_key, installed_from, resource_version, created_at)
			 VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
			store.NewCapabilityID(digest), env.nsA, name, "", version, string(body), digest,
			fmt.Sprintf("fk-%03d", i), "", 1, store.Now()); err != nil {
			tb.Fatalf("insert capability row %d: %v", i, err)
		}
	}
	rowsOut, err := env.db.ListCapabilitiesPage(ctx, env.nsA, "", 0, rows+10)
	if err != nil {
		tb.Fatalf("list capabilities page: %v", err)
	}
	return rowsOut
}

func fetchCapabilityList(tb testing.TB, env *capTestEnv, limit int) []map[string]any {
	tb.Helper()
	rec := env.do(tb, http.MethodGet,
		env.capPath(env.nsA, "", "")+"?limit="+strconv.Itoa(limit), nil)
	if rec.Code != http.StatusOK {
		tb.Fatalf("GET capabilities: status=%d body=%s", rec.Code, rec.Body.String())
	}
	doc := decodeCapJSON(tb, rec)
	items, _ := doc["items"].([]any)
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		out = append(out, capObject(tb, item, "items[]"))
	}
	return out
}

func TestCapabilityListStatementBudget(t *testing.T) {
	env, counters := newCountingCapEnv(t)
	seedScaleNodes(t, env.db, 40)
	seedCapabilityPage(t, env, 500)
	counters.reset()

	items := fetchCapabilityList(t, env, 500)
	if len(items) != 500 {
		t.Fatalf("列表应回 500 行，实际 %d", len(items))
	}
	if got := counters.statements(); got > capabilityListStmtBudget {
		t.Fatalf("500 行能力列表用了 %d 条语句，超过预算 %d（逐行补齐是 7500+）", got, capabilityListStmtBudget)
	}

	counters.reset()
	small := fetchCapabilityList(t, env, 10)
	if len(small) != 10 {
		t.Fatalf("小页应回 10 行，实际 %d", len(small))
	}
	if got := counters.statements(); got > capabilityListStmtBudget {
		t.Fatalf("10 行能力列表用了 %d 条语句，超过预算 %d", got, capabilityListStmtBudget)
	}
}

const capabilityListStmtBudget = 40

// 同一行的 status 走「整页预读」与「逐项现读」必须逐字节相同（#962）。
func TestCapabilityListBatchedStatusMatchesPerRow(t *testing.T) {
	env := newCapTestEnv(t)
	ctx := context.Background()
	nodes := seedScaleNodes(t, env.db, 3)
	env.createCapability(t, env.nsA, "eq-a", "#!/bin/sh\necho a\n")
	env.createCapability(t, env.nsA, "eq-b", "#!/bin/sh\necho b\n")
	env.createCapabilityVersion(t, env.nsA, "eq-b", 2, "#!/bin/sh\necho b2\n")
	env.createCapability(t, env.nsA, "eq-c", "#!/bin/sh\necho c\n")
	if rec := env.do(t, http.MethodPost, env.capPath(env.nsA, "eq-c", "disable"),
		map[string]any{"reason": "eq"}); rec.Code != http.StatusOK {
		t.Fatalf("disable eq-c: status=%d body=%s", rec.Code, rec.Body.String())
	}
	env.deployVersion(t, env.nsA, "eq-a", 1, nodes[0].Name)
	env.markDeploymentApplied(t, env.nsA, "eq-a", 1, nodes[0].Name)
	env.deployVersion(t, env.nsA, "eq-b", 1, nodes[1].Name)

	rows, err := env.db.ListCapabilities(ctx, env.nsA)
	if err != nil {
		t.Fatalf("list capabilities: %v", err)
	}
	api := newCapabilityAPI(env.deps)
	facts, err := api.pageFacts(ctx, env.nsA, rows)
	if err != nil {
		t.Fatalf("page facts: %v", err)
	}
	for _, row := range rows {
		perRow, err := api.envelope(ctx, row, false)
		if err != nil {
			t.Fatalf("per-row envelope %s@%d: %v", row.Name, row.Version, err)
		}
		batched, err := api.envelopeFor(ctx, facts, row, false)
		if err != nil {
			t.Fatalf("batched envelope %s@%d: %v", row.Name, row.Version, err)
		}
		want, _ := json.Marshal(perRow)
		got, _ := json.Marshal(batched)
		if !reflect.DeepEqual(want, got) {
			t.Fatalf("%s@%d 的批量 status 与逐行不一致：\nwant %s\ngot  %s", row.Name, row.Version, want, got)
		}
	}
}

func BenchmarkCapabilityList500(b *testing.B) {
	env, counters := newCountingCapEnv(b)
	seedScaleNodes(b, env.db, 40)
	seedCapabilityPage(b, env, 500)
	counters.reset()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodGet, env.capPath(env.nsA, "", "")+"?limit=500", nil)
		req.AddCookie(env.cookie)
		rec := httptest.NewRecorder()
		env.mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(counters.statements()), "stmts/op")
}

func pbScaleBundle(slug string, members int) map[string]string {
	files := map[string]string{}
	paths := make([]string, 0, members)
	for i := 0; i < members; i++ {
		path := fmt.Sprintf("capabilities/cap-%d.yaml", i)
		paths = append(paths, path)
		files[path] = pbTestCapabilityDoc(fmt.Sprintf("{{values.project}}-cap-%d", i), nil)
	}
	files["playbook.yaml"] = pbTestEntryDoc(slug, 3, paths, nil)
	return files
}

func seedPlaybookPage(tb testing.TB, env *playbookTestEnv, count, members int) {
	tb.Helper()
	for i := 0; i < count; i++ {
		slug := fmt.Sprintf("scale-pb-%02d", i)
		env.create(tb, slug, pbScaleBundle(slug, members))
		rec := env.do(tb, "POST", env.path("/"+slug+"/install"),
			map[string]any{"values": pbTestValues(fmt.Sprintf("p%02d", i))})
		if rec.Code != http.StatusOK {
			tb.Fatalf("install %s: status=%d body=%s", slug, rec.Code, rec.Body.String())
		}
	}
}

func TestPlaybookListStatementBudget(t *testing.T) {
	env, counters := newCountingPlaybookEnv(t)
	seedPlaybookPage(t, env, 50, 6)
	counters.reset()

	rec := env.do(t, http.MethodGet, env.path("?limit=50"), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET playbooks: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := counters.statements(); got > playbookListStmtBudget {
		t.Fatalf("50 包 × 6 成员的预案列表用了 %d 条语句，超过预算 %d（逐成员补齐是 4000+）", got, playbookListStmtBudget)
	}
}

const playbookListStmtBudget = 1300

func BenchmarkPlaybookList50(b *testing.B) {
	env, counters := newCountingPlaybookEnv(b)
	seedPlaybookPage(b, env, 50, 6)
	counters.reset()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodGet, env.path("?limit=50"), nil)
		req.AddCookie(env.cookie)
		rec := httptest.NewRecorder()
		env.mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(counters.statements()), "stmts/op")
}
