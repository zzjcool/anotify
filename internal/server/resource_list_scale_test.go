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
	"strings"
	"sync/atomic"
	"testing"

	sqlite "modernc.org/sqlite"

	"github.com/zzjcool/anotify/internal/protocol"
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
	c      *listStmtCounters
	failOn string
}

func (d *listCountingDriver) Open(name string) (driver.Conn, error) {
	conn, err := (&sqlite.Driver{}).Open(name)
	if err != nil {
		return nil, err
	}
	return &listCountingConn{Conn: conn, c: d.c, failOn: d.failOn}, nil
}

type listCountingConn struct {
	driver.Conn
	c      *listStmtCounters
	failOn string
}

func (c *listCountingConn) failOnQuery(query string) error {
	if c.failOn != "" && strings.Contains(query, c.failOn) {
		return fmt.Errorf("语句数夹具：按需失败 %q", c.failOn)
	}
	return nil
}

func (c *listCountingConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if err := c.failOnQuery(query); err != nil {
		return nil, err
	}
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
	if err := c.failOnQuery(query); err != nil {
		return nil, err
	}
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
	return newCountingCapEnvFailing(tb, "")
}

func newCountingCapEnvFailing(tb testing.TB, failOn string) (*capTestEnv, *listStmtCounters) {
	tb.Helper()
	counters := &listStmtCounters{}
	name := fmt.Sprintf("sqlite-list-counting-%d", listCountingDriverSeq.Add(1))
	sql.Register(name, &listCountingDriver{c: counters, failOn: failOn})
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

func newCountingNodeEnv(t *testing.T) (*nodeTestEnv, *listStmtCounters) {
	t.Helper()
	counters := &listStmtCounters{}
	name := fmt.Sprintf("sqlite-list-counting-%d", listCountingDriverSeq.Add(1))
	sql.Register(name, &listCountingDriver{c: counters})
	db, err := store.OpenWithDriver(filepath.Join(t.TempDir(), "test.db"), name)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	env := newNodeTestEnvOnDB(t, db)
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

func TestCapabilityEmptyPageSkipsBatchFacts(t *testing.T) {
	env, counters := newCountingCapEnv(t)
	seedScaleNodes(t, env.db, 40)
	counters.reset()
	if items := fetchCapabilityList(t, env, 10); len(items) != 0 {
		t.Fatalf("空命名空间应回 0 行，实际 %d", len(items))
	}
	if got := counters.statements(); got > emptyCapabilityListStmtBudget {
		t.Fatalf("空页用了 %d 条语句，超过预算 %d（批量事实不该在零行时跑）", got, emptyCapabilityListStmtBudget)
	}
}

const emptyCapabilityListStmtBudget = 7

func TestCapabilityStatusNodeNamesDegrades(t *testing.T) {
	env, _ := newCountingCapEnvFailing(t, "SELECT id, name FROM nodes")
	nodes := seedScaleNodes(t, env.db, 1)
	env.createCapability(t, env.nsA, "names-degrade", "#!/bin/sh\necho names\n")
	env.deployVersion(t, env.nsA, "names-degrade", 1, nodes[0].Name)
	env.markDeploymentApplied(t, env.nsA, "names-degrade", 1, nodes[0].Name)

	rec := env.do(t, http.MethodGet, env.capPath(env.nsA, "", "")+"?limit=10", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("NodeNames 失败不该把能力列表变 500：status=%d body=%s", rec.Code, rec.Body.String())
	}
	items := capArray(t, decodeCapJSON(t, rec)["items"], "items")
	if len(items) != 1 {
		t.Fatalf("列表应回 1 行，实际 %d", len(items))
	}
	status := capObject(t, capObject(t, items[0], "items[0]")["status"], "status")
	nodesArr := capArray(t, status["nodes"], "status.nodes")
	if len(nodesArr) != 1 {
		t.Fatalf("status.nodes 应有 1 条，实际 %d", len(nodesArr))
	}
	if got := capString(t, capObject(t, nodesArr[0], "nodes[0]"), "name"); got != nodes[0].ID {
		t.Fatalf("NodeNames 读失败应降级成 nodeID：got %q want %q", got, nodes[0].ID)
	}
}

const capabilityListStmtBudget = 40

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

	now := store.Now()
	trace := "trc_eq_shared"
	tasks := map[string]string{}
	for _, name := range []string{"eq-a", "eq-b"} {
		var id, digest string
		if err := env.db.QueryRow(
			`SELECT id, digest FROM capability_versions WHERE namespace_id = ? AND name = ? AND version = 1`,
			env.nsA, name).Scan(&id, &digest); err != nil {
			t.Fatalf("read capability row %s: %v", name, err)
		}
		taskID := store.NewTaskID()
		tasks[name] = taskID
		observedEnvExec(t, env, `INSERT INTO tasks
			(id, namespace_id, trace_id, capability_id, capability, version, digest, params, phase, created_at)
			VALUES (?, ?, ?, ?, ?, 1, ?, '{}', ?, ?)`,
			taskID, env.nsA, trace, id, name, digest, store.TaskSucceeded, now-int64(len(tasks)))
	}
	observedEnvExec(t, env, `INSERT INTO emits (id, task_id, to_ref, data, result, created_at)
		VALUES (?, ?, 'eq-c', '{"k":1}', '', ?)`, store.NewEventID(), tasks["eq-a"], now+1)
	observedEnvExec(t, env, `INSERT INTO emits (id, task_id, to_ref, data, result, created_at)
		VALUES (?, ?, 'eq-c', '{}', '{"taskId":null,"pruned":{"reason":"no_target"}}', ?)`,
		store.NewEventID(), tasks["eq-a"], now+2)
	observedEnvExec(t, env, `INSERT INTO events
		(id, namespace_id, trace_id, source, type, payload, reason, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		store.NewEventID(), env.nsA, trace, store.EventPruneSource, protocol.ReasonNoTarget,
		`{"capability":"downstream-x","reason":"no_target","detail":"d","taskId":"`+tasks["eq-a"]+`"}`,
		store.EventReasonPruned, now+3)
	observedEnvExec(t, env, `INSERT INTO events
		(id, namespace_id, trace_id, source, type, payload, reason, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		store.NewEventID(), env.nsA, trace, store.EventPruneSource, protocol.ReasonParamMissing,
		`{"capability":"downstream-z","reason":"param_missing","detail":"d","taskId":"`+tasks["eq-a"]+`"}`,
		store.EventReasonPruned, now+4)
	observedEnvExec(t, env, `INSERT INTO events
		(id, namespace_id, trace_id, source, type, payload, reason, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		store.NewEventID(), env.nsA, trace, store.EventPruneSource, protocol.ReasonParamMissing,
		`{"capability":"downstream-y","reason":"param_missing","detail":"d","taskId":"`+tasks["eq-b"]+`"}`,
		store.EventReasonPruned, now+5)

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
		st, ok := batched.Status.(capabilityStatus)
		if !ok {
			t.Fatalf("%s@%d 的 status 类型不对: %T", row.Name, row.Version, batched.Status)
		}
		switch row.Name {
		case "eq-a":
			if len(st.Observed.Emits) != 2 || len(st.Observed.Pruned) != 2 {
				t.Fatalf("eq-a 的 observed 事实不完整（夹具里 2 条 emit / 2 条剪枝）：%+v", st.Observed)
			}
		case "eq-b":
			if len(st.Observed.Pruned) != 1 {
				t.Fatalf("eq-b 与 eq-a 共用 trace 时，自己的剪枝事实必须读得到：%+v", st.Observed)
			}
		}
	}
}

func BenchmarkCapabilityList500(b *testing.B) {
	env, counters := newCountingCapEnv(b)
	seedScaleNodes(b, env.db, 40)
	seedCapabilityPage(b, env, 500)
	api := newCapabilityAPI(env.deps)
	mux := http.NewServeMux()
	api.register(mux)
	counters.reset()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodGet, env.capPath(env.nsA, "", "")+"?limit=500", nil)
		req.AddCookie(env.cookie)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(counters.statements())/float64(b.N), "stmts/op")
	b.ReportMetric(float64(api.verdicts.misses.Load())/float64(b.N), "validates/op")
}

func TestCapabilityListValidateBudget(t *testing.T) {
	env := newCapTestEnv(t)
	seedCapabilityPage(t, env, 500)
	api := newCapabilityAPI(env.deps)
	mux := http.NewServeMux()
	api.register(mux)
	get := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(env.cookie)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status=%d body=%s", path, rec.Code, rec.Body.String())
		}
		return rec
	}

	get(env.capPath(env.nsA, "", "") + "?limit=500")
	cold := api.verdicts.misses.Load()
	if cold != 500 {
		t.Fatalf("首屏 500 行应对每个 digest 各校验一次，实际 %d 次", cold)
	}

	get(env.capPath(env.nsA, "", "") + "?limit=500")
	if warm := api.verdicts.misses.Load(); warm != cold {
		t.Fatalf("同一页第二次投影不该重跑校验：首屏 %d 次，复算后 %d 次", cold, warm)
	}

	get(env.capPath(env.nsA, "scale-cap-000", ""))
	if warm := api.verdicts.misses.Load(); warm != cold {
		t.Fatalf("详情与列表共用同一份结论：首屏 %d 次，详情后 %d 次", cold, warm)
	}
}

func TestNodeListStatementBudget(t *testing.T) {
	env, counters := newCountingNodeEnv(t)
	seedScaleNodes(t, env.db, 50)
	counters.reset()

	rr := env.do(http.MethodGet, "/v1/nodes?limit=50", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /v1/nodes: status=%d body=%s", rr.Code, rr.Body.String())
	}
	items := nodeSlice(t, decodeNodeDoc(t, rr), "items")
	if len(items) != 50 {
		t.Fatalf("列表应回 50 行，实际 %d", len(items))
	}
	if got := counters.statements(); got > nodeListStmtBudget {
		t.Fatalf("50 行节点列表用了 %d 条语句，超过预算 %d（逐台补是 3 条/台）", got, nodeListStmtBudget)
	}

	empty, emptyCounters := newCountingNodeEnv(t)
	emptyCounters.reset()
	if rr := empty.do(http.MethodGet, "/v1/nodes", nil); rr.Code != http.StatusOK {
		t.Fatalf("GET 空列表: status=%d body=%s", rr.Code, rr.Body.String())
	}
	if got := emptyCounters.statements(); got > nodeListStmtBudget {
		t.Fatalf("空节点列表用了 %d 条语句，超过预算 %d", got, nodeListStmtBudget)
	}
}

const nodeListStmtBudget = 8

func TestNodeListBatchedStatusMatchesDetail(t *testing.T) {
	env := newNodeTestEnv(t)
	ctx := context.Background()
	nodes := seedScaleNodes(t, env.db, 3)
	for i, node := range nodes {
		grantNodeNamespaces(t, env.db, node.ID, "default")
		if _, err := env.db.UpsertInstances(ctx, node.ID, []store.InstanceSpec{{Slot: 0}, {Slot: i + 1}}); err != nil {
			t.Fatalf("upsert instances %s: %v", node.Name, err)
		}
	}

	list := decodeNodeDoc(t, env.do(http.MethodGet, "/v1/nodes", nil))
	items := nodeSlice(t, list, "items")
	if len(items) != len(nodes) {
		t.Fatalf("列表应回 %d 行，实际 %d", len(nodes), len(items))
	}
	for _, item := range items {
		row, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("items[] 不是对象: %T", item)
		}
		name := nodeString(t, row, "metadata", "name")
		detail := decodeNodeDoc(t, env.do(http.MethodGet, "/v1/nodes/"+name, nil))
		want, err := json.Marshal(detail)
		if err != nil {
			t.Fatalf("marshal detail %s: %v", name, err)
		}
		got, err := json.Marshal(row)
		if err != nil {
			t.Fatalf("marshal list item %s: %v", name, err)
		}
		if string(want) != string(got) {
			t.Fatalf("%s 的列表信封与详情不一致：\nwant %s\ngot  %s", name, want, got)
		}
		if len(nodeSlice(t, row, "status", "instances")) == 0 {
			t.Fatalf("%s 的实例槽位不该为空（夹具里写了两条）", name)
		}
	}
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

const playbookListStmtBudget = 360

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
	b.ReportMetric(float64(counters.statements())/float64(b.N), "stmts/op")
}
