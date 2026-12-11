package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/inflight"
	"github.com/zzjcool/anotify/internal/lease"
	"github.com/zzjcool/anotify/internal/ws"
)

type parsedMetric struct {
	Name   string
	Labels map[string]string
	Value  float64
}

func parseMetrics(t *testing.T, body string) map[string][]parsedMetric {
	t.Helper()
	out := map[string][]parsedMetric{}
	for _, line := range strings.Split(strings.TrimSuffix(body, "\n"), "\n") {
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			if !strings.HasPrefix(line, "# HELP ") && !strings.HasPrefix(line, "# TYPE ") {
				t.Fatalf("非法的元数据行：%q", line)
			}
			continue
		}
		space := strings.LastIndex(line, " ")
		if space <= 0 {
			t.Fatalf("样本行没有值：%q", line)
		}
		head, rawValue := line[:space], line[space+1:]
		value, err := strconv.ParseFloat(rawValue, 64)
		if err != nil {
			t.Fatalf("样本值不是数字（%q）：%v", line, err)
		}
		sample := parsedMetric{Labels: map[string]string{}, Value: value}
		if brace := strings.IndexByte(head, '{'); brace >= 0 {
			if !strings.HasSuffix(head, "}") {
				t.Fatalf("标签块没有闭合：%q", head)
			}
			sample.Name = head[:brace]
			for _, pair := range splitLabels(head[brace+1 : len(head)-1]) {
				eq := strings.IndexByte(pair, '=')
				if eq <= 0 {
					t.Fatalf("非法的标签 %q（行 %q）", pair, line)
				}
				raw := pair[eq+1:]
				if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
					t.Fatalf("标签值没有加引号：%q", pair)
				}
				sample.Labels[pair[:eq]] = strings.NewReplacer(`\"`, `"`, `\\`, `\`, `\n`, "\n").Replace(raw[1 : len(raw)-1])
			}
		} else {
			sample.Name = head
		}
		out[sample.Name] = append(out[sample.Name], sample)
	}
	return out
}

func splitLabels(body string) []string {
	if body == "" {
		return nil
	}
	var pairs []string
	depth := 0
	inQuote := false
	escaped := false
	start := 0
	for i := 0; i < len(body); i++ {
		switch c := body[i]; {
		case escaped:
			escaped = false
		case c == '\\' && inQuote:
			escaped = true
		case c == '"':
			inQuote = !inQuote
		case c == '{' && !inQuote:
			depth++
		case c == '}' && !inQuote:
			depth--
		case c == ',' && !inQuote && depth == 0:
			pairs = append(pairs, body[start:i])
			start = i + 1
		}
	}
	return append(pairs, body[start:])
}

func metricValue(t *testing.T, families map[string][]parsedMetric, name string, labels ...string) float64 {
	t.Helper()
	samples, ok := families[name]
	if !ok {
		names := make([]string, 0, len(families))
		for n := range families {
			names = append(names, n)
		}
		sort.Strings(names)
		t.Fatalf("缺少指标 %q（拿到的：%v）", name, names)
	}
	want := map[string]string{}
	for i := 0; i+1 < len(labels); i += 2 {
		want[labels[i]] = labels[i+1]
	}
	for _, sample := range samples {
		if len(sample.Labels) != len(want) {
			continue
		}
		match := true
		for key, wantValue := range want {
			if sample.Labels[key] != wantValue {
				match = false
				break
			}
		}
		if match {
			return sample.Value
		}
	}
	t.Fatalf("指标 %q 没有带标签 %v 的样本（实际：%+v）", name, want, samples)
	return 0
}

type fakeHubStats struct{ metrics ws.HubMetrics }

func (f fakeHubStats) Metrics() ws.HubMetrics { return f.metrics }

type fakeLeaseStats struct{ counters lease.Counters }

func (f fakeLeaseStats) Counters() lease.Counters { return f.counters }

type fakeInflightStats struct{ stats inflight.Stats }

func (f fakeInflightStats) Stats() inflight.Stats { return f.stats }

type fakePollStats struct{ stats inflight.Stats }

func (f fakePollStats) InflightStats() inflight.Stats { return f.stats }

func metricsDo(t *testing.T, app *App, remoteAddr string, header map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.RemoteAddr = remoteAddr
	for k, v := range header {
		req.Header.Set(k, v)
	}
	rr := httptest.NewRecorder()
	app.Handler.ServeHTTP(rr, req)
	return rr
}

func serverInflightTableNames(t *testing.T) []string {
	t.Helper()
	var names []string
	for _, dir := range []string{".", "../ws", "../source"} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("读目录 %s: %v", dir, err)
		}
		for _, entry := range entries {
			if !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
			if err != nil {
				t.Fatalf("读 %s/%s: %v", dir, entry.Name(), err)
			}
			for _, line := range strings.Split(string(raw), "\n") {
				trimmed := strings.TrimSpace(line)
				if !strings.HasPrefix(trimmed, "inflight.WithName(") {
					continue
				}
				open, closeIdx := strings.Index(trimmed, `"`), strings.LastIndex(trimmed, `"`)
				if open < 0 || closeIdx <= open {
					t.Fatalf("%s/%s 里的表名不是字符串字面量：%q", dir, entry.Name(), trimmed)
				}
				name, err := strconv.Unquote(trimmed[open : closeIdx+1])
				if err != nil {
					t.Fatalf("%s/%s 里的表名不是字符串字面量（%q）：%v", dir, entry.Name(), trimmed, err)
				}
				names = append(names, name)
			}
		}
	}
	sort.Strings(names)
	return names
}

func TestMetricsEndpointExposesEveryCoreSignal(t *testing.T) {
	app := newProductionAppForTest(t)
	rr := metricsDo(t, app, "127.0.0.1:50000", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /metrics = %d, want 200（body=%s）", rr.Code, rr.Body.String())
	}
	if got := rr.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/plain") || !strings.Contains(got, "version=0.0.4") {
		t.Fatalf("Content-Type = %q，want Prometheus 0.0.4 文本格式", got)
	}
	if got := rr.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q，want no-store（指标不许被缓存）", got)
	}

	families := parseMetrics(t, rr.Body.String())
	for _, name := range []string{
		"anotify_pending_oldest_age_seconds",
		"anotify_backpressure_rejected_total",
		"anotify_backpressure_rejecting",
		"anotify_ws_sessions",
		"anotify_lease_requeued_total",
		"anotify_lease_abandoned_total",
	} {
		if _, ok := families[name]; !ok {
			t.Fatalf("真实装配必须暴露 %q（实际：%v）", name, families)
		}
	}
	tables := serverInflightTableNames(t)
	if len(tables) < 4 {
		t.Fatalf("本进程至少 4 张具名在飞表，扫到 %v —— 判据面退化了", tables)
	}
	for _, table := range tables {
		for _, name := range []string{"anotify_inflight_rejected_total", "anotify_inflight_expired_total", "anotify_inflight_evicted_total"} {
			if got := metricValue(t, families, name, "table", table); got != 0 {
				t.Fatalf("刚启动的 %s{table=%q} = %v，want 0", name, table, got)
			}
		}
	}
	if got := metricValue(t, families, "anotify_ws_sessions"); got != 0 {
		t.Fatalf("没有节点连接时会话数 = %v，want 0", got)
	}
}

func TestMetricsRefusesNonLoopbackWithoutToken(t *testing.T) {
	app := newProductionAppWithConfig(t, func(cfg *Config) { cfg.MetricsToken = "s3cret" })
	if rr := metricsDo(t, app, "127.0.0.1:50000", nil); rr.Code != http.StatusOK {
		t.Fatalf("回环来源 = %d，want 200（本机 curl 不用 token）", rr.Code)
	}
	remote := metricsDo(t, app, "203.0.113.7:50000", nil)
	if remote.Code != http.StatusUnauthorized {
		t.Fatalf("跨机无 token = %d，want 401（正文含节点标识，不能匿名读）", remote.Code)
	}
	if got := remote.Header().Get("WWW-Authenticate"); !strings.HasPrefix(got, "Bearer ") {
		t.Fatalf("401 必须声明 Bearer 挑战，得到 %q", got)
	}
	if rr := metricsDo(t, app, "203.0.113.7:50000", map[string]string{"Authorization": "Bearer wrong"}); rr.Code != http.StatusUnauthorized {
		t.Fatalf("错 token = %d，want 401", rr.Code)
	}
	if rr := metricsDo(t, app, "203.0.113.7:50000", map[string]string{"Authorization": "Bearer s3cret"}); rr.Code != http.StatusOK {
		t.Fatalf("对 token = %d，want 200", rr.Code)
	}
}

func TestMetricsRefusesNonLoopbackWhenNoTokenIsConfigured(t *testing.T) {
	app := newProductionAppWithConfig(t, func(cfg *Config) { cfg.MetricsToken = "" })
	if rr := metricsDo(t, app, "203.0.113.7:50000", nil); rr.Code != http.StatusUnauthorized {
		t.Fatalf("默认配置（无 token）下跨机读取 = %d，want 401（只能绑回环）", rr.Code)
	}
	if rr := metricsDo(t, app, "[::1]:50000", nil); rr.Code != http.StatusOK {
		t.Fatalf("IPv6 回环 = %d，want 200", rr.Code)
	}
}

func TestMetricsIsRateLimited(t *testing.T) {
	app := newProductionAppForTest(t)
	last := metricsDo(t, app, "127.0.0.1:50000", nil)
	for i := 0; i < rlMetricsPerMin && last.Code == http.StatusOK; i++ {
		last = metricsDo(t, app, "127.0.0.1:50000", nil)
	}
	if last.Code != http.StatusTooManyRequests {
		t.Fatalf("超出匿名剪取额度 = %d，want 429（AGENTS.md §5：新增匿名端点必须限流）", last.Code)
	}
}

func TestMetricsCountersFollowTheUnderlyingBehaviour(t *testing.T) {
	clk := newTestClock()
	src := newFakeAgeSource(t)
	src.set(clk.now().Add(-300*time.Second).Unix(), nil)
	guard := guardWithClock(t, src, backpressureOptions{MaxAge: 120 * time.Second}, clk)
	if err := guard.sample(t.Context()); err != nil {
		t.Fatalf("sample: %v", err)
	}
	refused := httptest.NewRecorder()
	guard.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("超阈时不得放行新事件")
	})).ServeHTTP(refused, httptest.NewRequest(http.MethodPost, "/events", nil))
	if refused.Code != http.StatusServiceUnavailable {
		t.Fatalf("背压拒绝 = %d，want 503", refused.Code)
	}

	collector := &metricsCollector{
		bp: guard,
		hub: fakeHubStats{metrics: ws.HubMetrics{
			Sessions:     2,
			NoCandidate:  map[string]int64{"NotDeployed": 3},
			SessionTotal: map[string]int64{"nd_a": 5},
			Inflight: []inflight.Stats{
				{Name: "ws.logs", Rejected: 7},
				{Name: "ws.config_nudge", Expired: 9},
			},
		}},
		sweeper: fakeLeaseStats{counters: lease.Counters{Requeued: 4, Abandoned: 2}},
		tails:   fakeInflightStats{stats: inflight.Stats{Name: "server.log_tail", Evicted: 11}},
		poll:    fakePollStats{stats: inflight.Stats{Name: "source.poll", Rejected: 13}},
	}
	rr := httptest.NewRecorder()
	collector.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	families := parseMetrics(t, rr.Body.String())

	if got := metricValue(t, families, "anotify_pending_oldest_age_seconds"); got != 300 {
		t.Fatalf("积压年龄 gauge = %v，want 300", got)
	}
	if got := metricValue(t, families, "anotify_backpressure_rejected_total"); got != 1 {
		t.Fatalf("背压拒绝计数 = %v，want 1（每次 503 都要 +1）", got)
	}
	if got := metricValue(t, families, "anotify_backpressure_rejecting"); got != 1 {
		t.Fatalf("正在拒绝时 gauge = %v，want 1", got)
	}
	if got := metricValue(t, families, "anotify_dispatch_no_candidate_total", "reason", "NotDeployed"); got != 3 {
		t.Fatalf("no_candidate{reason=NotDeployed} = %v，want 3", got)
	}
	if got := metricValue(t, families, "anotify_ws_sessions"); got != 2 {
		t.Fatalf("会话 gauge = %v，want 2", got)
	}
	if got := metricValue(t, families, "anotify_ws_session_total", "node", "nd_a"); got != 5 {
		t.Fatalf("节点累计连接 = %v，want 5", got)
	}
	if got := metricValue(t, families, "anotify_lease_requeued_total"); got != 4 {
		t.Fatalf("租约重排计数 = %v，want 4", got)
	}
	if got := metricValue(t, families, "anotify_lease_abandoned_total"); got != 2 {
		t.Fatalf("租约放弃计数 = %v，want 2", got)
	}
	if got := metricValue(t, families, "anotify_inflight_rejected_total", "table", "ws.logs"); got != 7 {
		t.Fatalf("在飞表拒绝 = %v，want 7", got)
	}
	if got := metricValue(t, families, "anotify_inflight_expired_total", "table", "ws.config_nudge"); got != 9 {
		t.Fatalf("在飞表过期 = %v，want 9", got)
	}
	if got := metricValue(t, families, "anotify_inflight_evicted_total", "table", "server.log_tail"); got != 11 {
		t.Fatalf("在飞表挤出 = %v，want 11", got)
	}
	if got := metricValue(t, families, "anotify_inflight_rejected_total", "table", "source.poll"); got != 13 {
		t.Fatalf("source.poll 的在飞拒绝 = %v，want 13（第四张表不能漏）", got)
	}
}

func TestMetricsRenderIsDeterministicAndEscapesLabels(t *testing.T) {
	families := []metricsFamily{{
		Name: "anotify_ws_session_total", Help: "h", Type: "counter",
		Samples: []metricsSample{
			{Labels: []metricsLabel{{Name: "node", Value: `a"b\c`}}, Value: 2},
			{Labels: []metricsLabel{{Name: "node", Value: "plain"}}, Value: 1},
		},
	}}
	var first strings.Builder
	if err := renderMetrics(&first, families); err != nil {
		t.Fatalf("renderMetrics: %v", err)
	}
	want := "# HELP anotify_ws_session_total h\n" +
		"# TYPE anotify_ws_session_total counter\n" +
		"anotify_ws_session_total{node=\"a\\\"b\\\\c\"} 2\n" +
		"anotify_ws_session_total{node=\"plain\"} 1\n"
	if first.String() != want {
		t.Fatalf("渲染结果不对：\n got=%q\nwant=%q", first.String(), want)
	}
	if got := parseMetrics(t, first.String()); metricValue(t, got, "anotify_ws_session_total", "node", `a"b\c`) != 2 {
		t.Fatalf("转义后的标签必须能原样解析回来：%+v", got)
	}

	var nilCollector *metricsCollector
	if families := nilCollector.families(); families != nil {
		t.Fatalf("nil 收集器必须返回空而不是 panic：%+v", families)
	}
	rr := httptest.NewRecorder()
	nilCollector.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rr.Code != http.StatusOK || rr.Body.String() != "" {
		t.Fatalf("没有任何来源时必须是 200 + 空正文（不是 panic/500）：%d %q", rr.Code, rr.Body.String())
	}
}
