package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/resultspool"
	"github.com/zzjcool/anotify/internal/store"
)

func readyBodyOf(t *testing.T, rr *httptest.ResponseRecorder) readyBody {
	t.Helper()
	var body readyBody
	raw := rr.Body.Bytes()
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("/readyz body 不是 JSON（%s）: %v", raw, err)
	}
	return body
}

func httptestRecorder(c *readinessChecker) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	c.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	return rr
}

func checkByName(t *testing.T, body readyBody, name string) readyCheck {
	t.Helper()
	for _, check := range body.Checks {
		if check.Check == name {
			return check
		}
	}
	t.Fatalf("/readyz 缺 %q 这一项（实际：%+v）", name, body.Checks)
	return readyCheck{}
}

func TestReadyzOnProductionAppReportsEveryCheck(t *testing.T) {
	app := newProductionAppForTest(t)
	rr := appDo(t, app, http.MethodGet, "/readyz", nil)
	body := readyBodyOf(t, rr)
	if rr.Code != http.StatusOK || !body.OK {
		t.Fatalf("GET /readyz = %d body=%+v，want 200 + ok", rr.Code, body)
	}
	for _, name := range []string{"db", "schema", "spool", "integrity"} {
		if check := checkByName(t, body, name); !check.OK {
			t.Fatalf("%s 检查必须是 ok：%+v", name, check)
		}
	}
	if !strings.Contains(checkByName(t, body, "schema").Detail, "schema_version=") {
		t.Fatalf("schema 检查要报出真实版本，得到 %+v", checkByName(t, body, "schema"))
	}

	var health map[string]any
	healthBody := appDo(t, app, http.MethodGet, "/health", nil)
	if err := json.Unmarshal(healthBody.Body.Bytes(), &health); err != nil {
		t.Fatalf("/health body: %v", err)
	}
	if body.Boot == "" || body.Boot != health["boot"] {
		t.Fatalf("/readyz boot=%q 必须与 /health boot=%v 一致（两边判的是同一个进程）", body.Boot, health["boot"])
	}
	if body.Checks == nil {
		t.Fatal("checks 必须是 []，不能是 null")
	}
}

func TestReadyzFailsWhenDatabaseIsGone(t *testing.T) {
	db := openReadyTestDB(t)
	checker := newReadinessChecker(db, nil, nil, "boot-1")
	spool := newReadyTestSpool(t)
	checker.spool = spool
	if err := db.Close(); err != nil {
		t.Fatalf("关库: %v", err)
	}

	rr := httptestRecorder(checker)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("库不可用 = %d，want 503", rr.Code)
	}
	body := readyBodyOf(t, rr)
	if body.OK {
		t.Fatal("库不可用时 ok 必须为 false")
	}
	if check := checkByName(t, body, "db"); check.OK || check.Detail == "" {
		t.Fatalf("db 检查必须失败并带原因：%+v", check)
	}
}

func TestReadyzFailsWhenSpoolUnavailableOrUnwritable(t *testing.T) {
	db := openReadyTestDB(t)
	if checker := newReadinessChecker(db, nil, nil, "boot-1"); !hasFailedCheck(t, httptestRecorder(checker), "spool") {
		t.Fatal("没有产物池时必须由 spool 检查判红（上传/下载本来就会 503）")
	}

	spool := newReadyTestSpool(t)
	checker := newReadinessChecker(db, spool, nil, "boot-1")
	if rr := httptestRecorder(checker); rr.Code != http.StatusOK {
		t.Fatalf("健康池 = %d，want 200（body=%s）", rr.Code, rr.Body.String())
	}
	if err := os.RemoveAll(filepath.Join(spool.Root(), "tmp")); err != nil {
		t.Fatalf("删临时目录: %v", err)
	}
	rr := httptestRecorder(checker)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("池不可写 = %d，want 503", rr.Code)
	}
	check := checkByName(t, readyBodyOf(t, rr), "spool")
	if check.OK || !strings.Contains(check.Detail, "resultspool") {
		t.Fatalf("spool 检查必须带具名原因：%+v", check)
	}
}

func TestReadyzFailsWhenSchemaVersionRegresses(t *testing.T) {
	db := openReadyTestDB(t)
	checker := newReadinessChecker(db, newReadyTestSpool(t), nil, "boot-1")
	checker.schema = checker.schema + 1
	rr := httptestRecorder(checker)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("库版本回退 = %d，want 503", rr.Code)
	}
	check := checkByName(t, readyBodyOf(t, rr), "schema")
	if check.OK || !strings.Contains(check.Detail, "低于") {
		t.Fatalf("schema 检查必须说明版本回退：%+v", check)
	}
}

func TestReadyzFailsWhenIntegrityCheckFails(t *testing.T) {
	db := openReadyTestDB(t)
	probe := newIntegrityProbe(db, nil)
	if err := probe.Check(context.Background()); err != nil {
		t.Fatalf("干净库的完整性检查必须通过: %v", err)
	}
	checker := newReadinessChecker(db, newReadyTestSpool(t), probe, "boot-1")
	if rr := httptestRecorder(checker); rr.Code != http.StatusOK {
		t.Fatalf("完整性 ok 时 = %d，want 200（body=%s）", rr.Code, rr.Body.String())
	}

	if err := db.Close(); err != nil {
		t.Fatalf("关库: %v", err)
	}
	if err := probe.Check(context.Background()); err == nil {
		t.Fatal("库关掉后完整性检查必须报错")
	}
	rr := httptestRecorder(checker)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("完整性失败 = %d，want 503", rr.Code)
	}
	check := checkByName(t, readyBodyOf(t, rr), "integrity")
	if check.OK || check.Detail == "" {
		t.Fatalf("integrity 检查必须带失败原因：%+v", check)
	}
}

func TestIntegrityProbeClearsBothVerdicts(t *testing.T) {
	db := openReadyTestDB(t)
	probe := newIntegrityProbe(db, nil)
	if state := probe.state(); !state.OK || state.Detail != "pending" {
		t.Fatalf("还没跑过检查时必须放行（不拿「不知道」当故障）：%+v", state)
	}
	if err := probe.Check(context.Background()); err != nil {
		t.Fatalf("Check: %v", err)
	}
	if state := probe.state(); !state.OK || state.Detail != "" {
		t.Fatalf("成功路径必须清掉上一次的失败原因：%+v", state)
	}

	probe.record("integrity_check: boom")
	if state := probe.state(); state.OK || state.Detail != "integrity_check: boom" {
		t.Fatalf("失败路径必须记住原因：%+v", state)
	}
	if err := probe.Check(context.Background()); err != nil {
		t.Fatalf("第二轮 Check: %v", err)
	}
	if state := probe.state(); !state.OK || state.Detail != "" {
		t.Fatalf("恢复后必须清掉失败原因（否则永远红）：%+v", state)
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	fresh := newIntegrityProbe(db, nil)
	_ = fresh.Check(canceled)
	if state := fresh.state(); state.Detail != "pending" {
		t.Fatalf("关停取消不是完整性证据，必须保留 pending：%+v", state)
	}
}

func TestIntegrityProbeRunStopsOnCancel(t *testing.T) {
	db := openReadyTestDB(t)
	probe := newIntegrityProbe(db, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- probe.Run(ctx) }()
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run 在 ctx 取消时必须正常返回，得到 %v", err)
	}
	var nilProbe *integrityProbe
	if err := nilProbe.Run(ctx); err != nil {
		t.Fatalf("nil 探针必须是 no-op：%v", err)
	}
	if state := nilProbe.state(); !state.OK {
		t.Fatalf("nil 探针必须放行：%+v", state)
	}
}

func hasFailedCheck(t *testing.T, rr *httptest.ResponseRecorder, name string) bool {
	t.Helper()
	body := readyBodyOf(t, rr)
	if rr.Code != http.StatusServiceUnavailable || body.OK {
		t.Fatalf("期望 503 + ok=false，得到 %d %+v", rr.Code, body)
	}
	check := checkByName(t, body, name)
	return !check.OK && check.Detail != ""
}

func openReadyTestDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "ready.db"))
	if err != nil {
		t.Fatalf("开库: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func newReadyTestSpool(t *testing.T) *resultspool.Store {
	t.Helper()
	spool, err := resultspool.New(filepath.Join(t.TempDir(), "artifacts"))
	if err != nil {
		t.Fatalf("建产物池: %v", err)
	}
	return spool
}
