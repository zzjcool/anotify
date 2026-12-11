package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	var integrity readyCheck
	waitUntil(t, "readiness-integrity 后台循环跑完第一轮", func() bool {
		rr := appDo(t, app, http.MethodGet, "/readyz", nil)
		if rr.Code != http.StatusOK {
			return false
		}
		integrity = checkByName(t, readyBodyOf(t, rr), "integrity")
		return integrity.Detail != "pending"
	}, 10*time.Second)
	if !strings.Contains(integrity.Detail, "quick_check") {
		t.Fatalf("integrity 判据必须是缓存下来的 quick_check 结论（pending = 后台循环没跑）：%+v", integrity)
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

func TestReadyzOnProductionAppIsRateLimited(t *testing.T) {
	app := newProductionAppForTest(t)
	for i := 0; i <= rlReadyzPerMin; i++ {
		rr := appDo(t, app, http.MethodGet, "/readyz", nil)
		if rr.Code == http.StatusTooManyRequests {
			return
		}
		if rr.Code != http.StatusOK {
			t.Fatalf("第 %d 次探针 = %d，want 200 或 429（body=%s）", i+1, rr.Code, rr.Body.String())
		}
	}
	t.Fatalf("%d 次探针后仍未限流：/readyz 是匿名端点，必须带限流（AGENTS.md §5）", rlReadyzPerMin+1)
}

func TestReadyzFailsWhenDatabaseIsGone(t *testing.T) {
	db := openReadyTestDB(t)
	checker := newReadinessChecker(db, nil, nil, "boot-1", nil)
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
	if checker := newReadinessChecker(db, nil, nil, "boot-1", nil); !hasFailedCheck(t, httptestRecorder(checker), "spool") {
		t.Fatal("没有产物池时必须由 spool 检查判红（上传/下载本来就会 503）")
	}

	spool := newReadyTestSpool(t)
	checker := newReadinessChecker(db, spool, nil, "boot-1", nil)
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
	checker := newReadinessChecker(db, newReadyTestSpool(t), nil, "boot-1", nil)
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
	checker := newReadinessChecker(db, newReadyTestSpool(t), probe, "boot-1", nil)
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
	if state := probe.state(); !state.OK || !strings.Contains(state.Detail, "quick_check") {
		t.Fatalf("成功路径必须清掉上一次的失败原因并报出检查时刻：%+v", state)
	}

	probe.record("integrity_check: boom")
	if state := probe.state(); state.OK || !strings.Contains(state.Detail, "integrity_check: boom") {
		t.Fatalf("失败路径必须记住原因：%+v", state)
	}
	if err := probe.Check(context.Background()); err != nil {
		t.Fatalf("第二轮 Check: %v", err)
	}
	if state := probe.state(); !state.OK || strings.Contains(state.Detail, "boom") || !strings.Contains(state.Detail, "quick_check") {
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

func TestReadyzFailsWhenBootSchemaVersionUnreadable(t *testing.T) {
	db := openReadyTestDB(t)
	checker := newReadinessChecker(db, newReadyTestSpool(t), nil, "boot-1", nil)
	checker.schemaErr = errors.New("no such table: schema_migrations")
	rr := httptestRecorder(checker)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("启动时读不到 schema_version = %d，want 503（不是静默恒绿）", rr.Code)
	}
	check := checkByName(t, readyBodyOf(t, rr), "schema")
	if check.OK || !strings.Contains(check.Detail, "schema_migrations") {
		t.Fatalf("schema 检查必须报出启动期的错误：%+v", check)
	}
}

func TestReadyzRefusesProbesBeyondTheRateLimit(t *testing.T) {
	db := openReadyTestDB(t)
	checker := newReadinessChecker(db, newReadyTestSpool(t), nil, "boot-1", nil)
	checker.rl = newFixedWindow(2, time.Minute)
	for i := 0; i < 2; i++ {
		if rr := httptestRecorder(checker); rr.Code != http.StatusOK {
			t.Fatalf("第 %d 次探针 = %d，want 200", i+1, rr.Code)
		}
	}
	rr := httptestRecorder(checker)
	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("超出匿名探针额度 = %d，want 429（AGENTS.md §5 新增匿名端点必须限流）", rr.Code)
	}
	if got := rr.Header().Get("Retry-After"); got == "" {
		t.Fatal("429 必须带 Retry-After")
	}
}

func TestReadyzRefusesConcurrentProbesBeyondTheSlotCap(t *testing.T) {
	db := openReadyTestDB(t)
	checker := newReadinessChecker(db, newReadyTestSpool(t), nil, "boot-1", nil)
	checker.slotWait = 10 * time.Millisecond
	for i := 0; i < readyProbeMaxInFlight; i++ {
		if !checker.acquireSlot(t.Context()) {
			t.Fatalf("第 %d 个槽位必须拿到", i+1)
		}
	}
	rr := httptestRecorder(checker)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("并发探针满时 = %d，want 503（不许占连接池）", rr.Code)
	}
	if got := rr.Header().Get("Retry-After"); got == "" {
		t.Fatal("busy 响应必须带 Retry-After")
	}
	check := checkByName(t, readyBodyOf(t, rr), "probe")
	if check.OK || !strings.Contains(check.Detail, "并发探针") {
		t.Fatalf("busy 响应必须点名原因：%+v", check)
	}
	checker.releaseSlot()
	if rr := httptestRecorder(checker); rr.Code != http.StatusOK {
		t.Fatalf("释放槽位后 = %d，want 200（body=%s）", rr.Code, rr.Body.String())
	}
}

func TestIntegrityProbeRunRepeatsEveryRound(t *testing.T) {
	db := openReadyTestDB(t)
	probe := newIntegrityProbe(db, nil)
	probe.every = 2 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- probe.Run(ctx) }()

	waitUntil(t, "第一轮 quick_check 离开 pending", func() bool { return probe.state().Detail != "pending" }, 10*time.Second)
	first := probe.runs.Load()
	waitUntil(t, "ticker 触发下一轮 quick_check", func() bool { return probe.runs.Load() > first }, 10*time.Second)
	if state := probe.state(); !state.OK || !strings.Contains(state.Detail, "quick_check") {
		t.Fatalf("周期分支的成功轮必须刷新缓存判据（否则只跑启动那一轮）：%+v", state)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ctx 取消后 Run 必须正常返回，得到 %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run 在 ctx 取消后没有返回")
	}
}

func TestIntegrityProbeWarnsOnTimeoutAndKeepsTheVerdict(t *testing.T) {
	db := openReadyTestDB(t)
	var buf strings.Builder
	probe := newIntegrityProbe(db, slog.New(slog.NewTextHandler(&buf, nil)))
	probe.record("")
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()

	probe.checkAndLog(expired)

	if out := buf.String(); !strings.Contains(out, "server.ready.integrity_timeout") {
		t.Fatalf("超时必须留下一条 WARN（大库永远跑不完时不能一条日志都没有）：%s", out)
	}
	if state := probe.state(); !state.OK || state.Detail == "pending" {
		t.Fatalf("超时不是完整性证据，必须保留上一轮结论：%+v", state)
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
