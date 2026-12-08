package source

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/artifact"
	"github.com/zzjcool/anotify/internal/route"
	"github.com/zzjcool/anotify/internal/sourcespec"
	"github.com/zzjcool/anotify/internal/store"
)

type fixture struct {
	db   *store.DB
	ns   *store.Namespace
	svc  *Service
	now  time.Time
	runs *Poller
}

func withResolver(fn func(ctx context.Context, host string) ([]net.IP, error)) Option {
	return func(r *Poller) { r.resolve = fn }
}

func newFixture(t *testing.T, cfg string) *fixture {
	t.Helper()
	return newFixtureBefore(t, cfg, nil)
}

func newFixtureBefore(t *testing.T, cfg string, before func(*store.DB, *store.Namespace)) *fixture {
	t.Helper()
	sourcespec.SetPollAllowPrivateTargets(true)
	t.Cleanup(func() { sourcespec.SetPollAllowPrivateTargets(false) })
	db, err := store.Open(t.TempDir() + "/poll.db")
	if err != nil {
		t.Fatalf("打开测试库: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	ns, err := db.CreateNamespace(ctx, "default", "Default")
	if err != nil {
		t.Fatalf("建命名空间: %v", err)
	}
	if err := db.CreateCapability(ctx, &store.CapabilityVersion{
		NamespaceID: ns.ID, Name: "analyze", Version: 1,
		Spec: artifact.Spec{
			Params: json.RawMessage(`{"type":"object"}`),
			Run:    artifact.Run{Entrypoint: "run.sh", Files: map[string]string{"run.sh": "#!/bin/sh\nexit 0\n"}},
		},
	}); err != nil {
		t.Fatalf("建能力: %v", err)
	}
	if before != nil {
		before(db, ns)
	}
	if err := db.CreateSource(ctx, &store.Source{
		NamespaceID: ns.ID, Name: "poll-1", Kind: sourcespec.KindPoll,
		Config:  json.RawMessage(cfg),
		Targets: []sourcespec.Target{{Capability: "analyze"}},
		Enabled: true,
	}); err != nil {
		t.Fatalf("建 poll 源: %v", err)
	}
	svc := New(db, route.New(db))
	f := &fixture{db: db, ns: ns, svc: svc, now: time.Date(2026, 11, 22, 3, 0, 0, 0, time.UTC)}
	if next := f.source(t).NextFireAt; next != nil {
		f.now = time.Unix(*next, 0)
	}
	f.runs = NewPoller(db, svc, nil, WithClock(func() time.Time { return f.now }))
	return f
}

func (f *fixture) source(t *testing.T) *store.Source {
	t.Helper()
	src, err := f.db.GetSourceByName(context.Background(), f.ns.ID, "poll-1")
	if err != nil {
		t.Fatalf("回读源: %v", err)
	}
	return src
}

func (f *fixture) round(t *testing.T) {
	t.Helper()
	src := f.source(t)
	f.runs.round(context.Background(), src, nil)
}

func (f *fixture) counts(t *testing.T) (events, tasks int) {
	t.Helper()
	for table, dst := range map[string]*int{"events": &events, "tasks": &tasks} {
		if err := f.db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(dst); err != nil {
			t.Fatalf("统计 %s: %v", table, err)
		}
	}
	return events, tasks
}

func pollBody(ids ...string) string {
	items := make([]string, 0, len(ids))
	for _, id := range ids {
		items = append(items, fmt.Sprintf(`{"id":%q,"type":"advisory","title":"t-%s"}`, id, id))
	}
	return `[` + strings.Join(items, ",") + `]`
}

const pollEnvelopeCfg = `{"url":%q,"schedule":{"expr":"*/5 * * * *"},"allowInsecure":true,"maxItems":10,
	"envelope":{"items":".","type":{"pointer":"type"},"deliveryId":{"pointer":"id"},"payload":{"pointer":""}}}`

func TestPollRoundIngestsThenDedupes(t *testing.T) {
	var hits int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(pollBody("a", "b", "c")))
	}))
	defer server.Close()

	f := newFixture(t, fmt.Sprintf(pollEnvelopeCfg, server.URL))
	f.round(t)
	if events, tasks := f.counts(t); events != 3 || tasks != 3 {
		t.Fatalf("第一轮 events/tasks = %d/%d，want 3/3", events, tasks)
	}
	src := f.source(t)
	if src.ConsecutiveFailures != 0 || src.LastError != "" || src.LastPollAt == nil {
		t.Fatalf("成功后状态不对: %+v", src)
	}
	f.now = f.now.Add(5 * time.Minute)
	f.round(t)
	if events, tasks := f.counts(t); events != 3 || tasks != 3 {
		t.Fatalf("第二轮不建新任务：events/tasks = %d/%d，want 3/3（duplicate 3）", events, tasks)
	}
	if hits != 2 {
		t.Fatalf("第二轮应真的再抓一次（无 ETag → 无 304），hits=%d", hits)
	}
	if got := f.source(t).PollCursor; got != "" {
		t.Fatalf("响应没有 ETag / Last-Modified 时游标应保持为空，得到 %q", got)
	}
}

func TestPollCursorSurvivesRestartAndSends304(t *testing.T) {
	var seen []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Get("If-None-Match"))
		if r.Header.Get("If-None-Match") == `"v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		_, _ = w.Write([]byte(pollBody("a")))
	}))
	defer server.Close()
	f := newFixture(t, fmt.Sprintf(pollEnvelopeCfg, server.URL))
	f.round(t)
	if got := f.source(t).PollCursor; got != `"v1"` {
		t.Fatalf("成功后游标应前进到 ETag，得到 %q", got)
	}
	restarted := NewPoller(f.db, f.svc, nil, WithClock(func() time.Time { return f.now.Add(5 * time.Minute) }))
	f.runs = restarted
	restarted.round(context.Background(), f.source(t), nil)
	if len(seen) != 2 || seen[1] != `"v1"` {
		t.Fatalf("重启后的下一轮必须带上游标（If-None-Match），实际请求头 = %v", seen)
	}
	if events, tasks := f.counts(t); events != 1 || tasks != 1 {
		t.Fatalf("304 = 成功的空轮，不该新建事件/任务：%d/%d", events, tasks)
	}
	src := f.source(t)
	if src.ConsecutiveFailures != 0 || src.PollCursor != `"v1"` || src.LastPollAt == nil {
		t.Fatalf("304 必须算成功且游标不动: %+v", src)
	}
}

func TestPollFailureKeepsCursorAndBacksOff(t *testing.T) {
	var fail bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if fail {
			w.Header().Set("ETag", `"v2"`)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		_, _ = w.Write([]byte(pollBody("a")))
	}))
	defer server.Close()
	f := newFixture(t, fmt.Sprintf(pollEnvelopeCfg, server.URL))
	f.round(t)
	base := int64(5 * 60)
	fail = true

	f.now = f.now.Add(5 * time.Minute)
	f.round(t)
	src := f.source(t)
	if src.ConsecutiveFailures != 1 || src.PollCursor != `"v1"` || src.LastError == "" {
		t.Fatalf("失败必须留痕且不动游标: %+v", src)
	}
	if src.NextFireAt == nil {
		t.Fatal("失败后必须有 next_fire_at")
	}
	firstGap := *src.NextFireAt - f.now.Unix() // 抖动符号随命名空间 UUID 变 ⇒ 只钉 ±10% 区间（钉「≥ base」会按建库 UUID 半数概率红）
	if firstGap < base*9/10 || firstGap > base*11/10 {
		t.Fatalf("第一次失败后应等 base±10%%（%ds），实际 %ds（now=%d）", base, firstGap, f.now.Unix())
	}

	f.now = time.Unix(*f.source(t).NextFireAt, 0)
	f.round(t)
	src = f.source(t)
	if src.ConsecutiveFailures != 2 {
		t.Fatalf("第二次失败后 consecutiveFailures = %d，want 2", src.ConsecutiveFailures)
	}
	if gap := *src.NextFireAt - f.now.Unix(); gap < 2*firstGap-2 || gap > 2*firstGap+2 {
		t.Fatalf("第二次失败后应 ≈ base*2（%ds±2s，同一源抖动恒定只缩放不改倍率），实际 %ds", 2*firstGap, gap)
	}

	retry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer retry.Close()
	f2 := newFixture(t, fmt.Sprintf(pollEnvelopeCfg, retry.URL))
	f2.round(t)
	src2 := f2.source(t)
	if src2.ConsecutiveFailures != 1 {
		t.Fatalf("429 必须记失败: %+v", src2)
	}
	if gap := *src2.NextFireAt - f2.now.Unix(); gap != 7 {
		t.Fatalf("429 + Retry-After: 7 → 下一轮间隔 7s，实际 %ds", gap)
	}

	fail = false
	f.now = time.Unix(*f.source(t).NextFireAt, 0)
	f.round(t)
	src = f.source(t)
	if src.ConsecutiveFailures != 0 || src.LastError != "" {
		t.Fatalf("成功后失败计数与 lastError 必须清零: %+v", src)
	}
	if src.LastFiredAt == nil || *src.LastFiredAt != f.now.Unix() {
		t.Fatalf("last_fired_at 只在成功轮推进: %v", src.LastFiredAt)
	}
}

func TestPollOverlapSkippedNotQueued(t *testing.T) {
	release := make(chan struct{})
	var once sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		<-release
		_, _ = w.Write([]byte(pollBody("a")))
	}))
	defer server.Close()
	f := newFixture(t, fmt.Sprintf(pollEnvelopeCfg, server.URL))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = f.runs.Run(ctx, 20*time.Millisecond) }()

	if !waitFor(3*time.Second, func() bool { return f.source(t).SkippedOverlaps >= 1 }) {
		t.Fatalf("上一轮挂着时必须记 skippedOverlaps，实际 %d", f.source(t).SkippedOverlaps)
	}
	once.Do(func() { close(release) })
	if !waitFor(3*time.Second, func() bool { _, tasks := f.counts(t); return tasks == 1 }) {
		t.Fatal("放行后应建出 1 个任务")
	}
	cancel()
	if _, tasks := f.counts(t); tasks != 1 {
		t.Fatalf("跳过的 tick 不该排队重放：tasks=%d want 1", tasks)
	}
}

func TestPollRuntimeBlocksResolvedPrivateIP(t *testing.T) {
	strict := `{"url":%q,"schedule":{"expr":"*/5 * * * *"},
		"envelope":{"items":".","type":{"pointer":"type"},"deliveryId":{"pointer":"id"}}}`
	f := newFixture(t, fmt.Sprintf(strict, "https://rebind.example.test/feed"))
	f.runs = NewPoller(f.db, f.svc, nil,
		WithClock(func() time.Time { return f.now }),
		withResolver(func(context.Context, string) ([]net.IP, error) {
			return []net.IP{net.ParseIP("127.0.0.1")}, nil
		}))
	f.round(t)
	src := f.source(t)
	if src.ConsecutiveFailures != 1 || !strings.Contains(src.LastError, "解析到私网地址") {
		t.Fatalf("解析到私网地址必须在运行期拒: %+v", src)
	}
	if src.PollCursor != "" {
		t.Fatalf("失败不该有游标: %+v", src)
	}
}

func TestPollLimitsFailLoudly(t *testing.T) {
	big := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		padding := strings.Repeat("x", PollMaxBodyBytes+16)
		_, _ = w.Write([]byte(`[{"id":"a","type":"t","blob":"` + padding + `"}]`))
	}))
	defer big.Close()
	f := newFixture(t, fmt.Sprintf(pollEnvelopeCfg, big.URL))
	f.round(t)
	if src := f.source(t); !strings.Contains(src.LastError, "超过上限") {
		t.Fatalf("超 4 MiB 必须失败并留痕: %+v", src)
	}

	many := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(pollBody("a", "b", "c", "d")))
	}))
	defer many.Close()
	cfg := `{"url":%q,"schedule":{"expr":"*/5 * * * *"},"allowInsecure":true,"maxItems":3,
		"envelope":{"items":".","type":{"pointer":"type"},"deliveryId":{"pointer":"id"}}}`
	f2 := newFixture(t, fmt.Sprintf(cfg, many.URL))
	f2.round(t)
	if src := f2.source(t); !strings.Contains(src.LastError, "maxItems") {
		t.Fatalf("item 超 maxItems 必须失败并留痕: %+v", src)
	}
	if events, tasks := f2.counts(t); events != 0 || tasks != 0 {
		t.Fatalf("超限那一轮不该部分入库：events/tasks = %d/%d", events, tasks)
	}

	notArray := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"items":[]}}`))
	}))
	defer notArray.Close()
	f3 := newFixture(t, fmt.Sprintf(cfg, notArray.URL))
	f3.round(t)
	if src := f3.source(t); !strings.Contains(src.LastError, "不是数组") {
		t.Fatalf("items 取不到数组 = 该轮失败（不是 0 条）: %+v", src)
	}
}

func TestPollSecretRefResolvesCredential(t *testing.T) {
	var gotAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(pollBody("a")))
	}))
	defer server.Close()
	cfg := `{"url":%q,"schedule":{"expr":"*/5 * * * *"},"allowInsecure":true,
		"secretRef":{"name":"gh-token","header":"Authorization","prefix":"Bearer "},
		"secretAllowedHosts":["127.0.0.1"],
		"envelope":{"items":".","deliveryId":{"pointer":"id"}}}`
	f := newFixtureBefore(t, fmt.Sprintf(cfg, server.URL), func(db *store.DB, ns *store.Namespace) {
		if _, err := db.PutNamespaceSecret(context.Background(), ns.ID, "gh-token", "poll-fixture-token", []string{"127.0.0.1"}, ""); err != nil {
			t.Fatalf("建凭据: %v", err)
		}
	})
	src := f.source(t)
	if strings.Contains(string(src.Config), "poll-fixture-token") || !strings.Contains(string(src.Config), "gh-token") {
		t.Fatalf("config 只许有引用、不许有值: %s", src.Config)
	}
	f.round(t)
	if gotAuth != "Bearer poll-fixture-token" {
		t.Fatalf("运行期必须按 secretRef 注入头，实际 %q", gotAuth)
	}

	missing := `{"url":%q,"schedule":{"expr":"*/5 * * * *"},"allowInsecure":true,
		"secretRef":{"name":"nope","header":"Authorization"}}`
	f2 := newFixture(t, `{"url":"https://example.com/x","schedule":{"expr":"*/5 * * * *"}}`)
	err := f2.db.CreateSource(context.Background(), &store.Source{
		NamespaceID: f2.ns.ID, Name: "poll-missing", Kind: sourcespec.KindPoll,
		Config:  json.RawMessage(fmt.Sprintf(missing, server.URL)),
		Targets: []sourcespec.Target{{Capability: "analyze"}},
		Enabled: true,
	})
	if err == nil || !strings.Contains(err.Error(), "config.secretRef") {
		t.Fatalf("缺失凭据引用必须写入期 400（cause 带 config.secretRef）: %v", err)
	}
}

func TestPollFetch_HTTPSPrivateTarget_AlwaysBlocked(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(pollBody("a")))
	}))
	defer server.Close()

	f := newFixture(t, `{"url":"https://example.com/x","schedule":{"expr":"*/5 * * * *"}}`)
	for _, target := range []string{
		server.URL + "/items",
		"https://169.254.169.254/latest/meta-data",
		"https://10.0.0.5/items",
		"https://[fd00::1]/items",
	} {
		cfg := fmt.Sprintf(`{"url":%q,"schedule":{"expr":"*/5 * * * *"},"allowInsecure":true}`, target)
		src := &store.Source{NamespaceID: f.ns.ID, Name: "private-https", Config: json.RawMessage(cfg)}
		_, err := f.runs.fetch(context.Background(), src, sourcespec.ParseConfig(sourcespec.KindPoll, src.Config))
		if err == nil {
			t.Fatalf("%s 必须被拒（https 不走回环/私网逃生口）", target)
		}
		if code := PollErrorCodeOf(err); code != PollCodeDNSBlocked {
			t.Fatalf("%s 的分类 = %s，want %s（%v）", target, code, PollCodeDNSBlocked, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("被拒的 https 目标不该收到任何连接，实际 %d 次", hits.Load())
	}
}

// TestPollFetch_HTTPLoopbackBlockedWhenHatchClosed 是生产默认那层（#620）：逃生口关闭时，
// http 目标即使 allowInsecure，解析到回环（或直接写回环字面量）也必须 poll_dns_blocked，且目标一次连接都收不到。
func TestPollFetch_HTTPLoopbackBlockedWhenHatchClosed(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(pollBody("a")))
	}))
	defer server.Close()

	f := newFixture(t, `{"url":"https://example.com/x","schedule":{"expr":"*/5 * * * *"}}`)
	f.runs = NewPoller(f.db, f.svc, nil,
		withResolver(func(context.Context, string) ([]net.IP, error) {
			return []net.IP{net.ParseIP("127.0.0.1")}, nil
		}))
	sourcespec.SetPollAllowPrivateTargets(false)
	for _, target := range []string{server.URL + "/items", "http://rebind.example.test/items"} {
		cfg := fmt.Sprintf(`{"url":%q,"schedule":{"expr":"*/5 * * * *"},"allowInsecure":true}`, target)
		src := &store.Source{NamespaceID: f.ns.ID, Name: "loopback-http", Config: json.RawMessage(cfg)}
		_, err := f.runs.fetch(context.Background(), src, sourcespec.ParseConfig(sourcespec.KindPoll, src.Config))
		if code := PollErrorCodeOf(err); code != PollCodeDNSBlocked {
			t.Fatalf("%s 在逃生口关闭时必须 poll_dns_blocked，分类 = %s（%v）", target, code, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("被拒的回环目标不该收到任何连接，实际 %d 次", hits.Load())
	}
}

// TestPollFetch_ReadFailureIsNotBodyTooLarge 钉住 readLimited 的两种失败分开归类（#620）：
// 读到一半断开不是「超过 4 MiB」，必须是 poll_failed，否则 502 的分类在撒谎。
func TestPollFetch_ReadFailureIsNotBodyTooLarge(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "4096")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`[{"id":"a"`))
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			return
		}
		conn, _, err := hijacker.Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}))
	defer server.Close()

	f := newFixture(t, `{"url":"https://example.com/x","schedule":{"expr":"*/5 * * * *"}}`)
	cfg := fmt.Sprintf(`{"url":%q,"schedule":{"expr":"*/5 * * * *"},"allowInsecure":true}`, server.URL+"/items")
	src := &store.Source{NamespaceID: f.ns.ID, Name: "truncated", Config: json.RawMessage(cfg)}
	_, err := f.runs.fetch(context.Background(), src, sourcespec.ParseConfig(sourcespec.KindPoll, src.Config))
	if code := PollErrorCodeOf(err); code != PollCodeFailed {
		t.Fatalf("读到一半断开必须归 poll_failed，分类 = %s（%v）", code, err)
	}
}

// TestPollFetch_RedirectCannotChangeScheme 是 #620 review 的不变量：http 目标跟到 https 回环时，
// 不能靠 loopbackTransport 再建一条连接（那会绕过解析预检）。重定向在发出请求前就被拒，归 poll_failed。
func TestPollFetch_RedirectCannotChangeScheme(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "https://"+r.Host+"/tls", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	f := newFixture(t, `{"url":"https://example.com/x","schedule":{"expr":"*/5 * * * *"}}`)
	cfg := fmt.Sprintf(`{"url":%q,"schedule":{"expr":"*/5 * * * *"},"allowInsecure":true}`, server.URL+"/start")
	src := &store.Source{NamespaceID: f.ns.ID, Name: "scheme-redirect", Config: json.RawMessage(cfg)}
	_, err := f.runs.fetch(context.Background(), src, sourcespec.ParseConfig(sourcespec.KindPoll, src.Config))
	if code := PollErrorCodeOf(err); code != PollCodeFailed {
		t.Fatalf("http→https 重定向必须被拒且归 poll_failed，分类 = %s（%v）", code, err)
	}
	if !strings.Contains(err.Error(), "重定向被拒") {
		t.Fatalf("被拒的重定向必须留痕，得到 %v", err)
	}
}

// TestPollFetch_BodyTooLargeKeepsItsCode 是上一条的反面：真超过 4 MiB 仍然必须是 poll_body_too_large。
func TestPollFetch_BodyTooLargeKeepsItsCode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", PollMaxBodyBytes+1)))
	}))
	defer server.Close()

	f := newFixture(t, `{"url":"https://example.com/x","schedule":{"expr":"*/5 * * * *"}}`)
	cfg := fmt.Sprintf(`{"url":%q,"schedule":{"expr":"*/5 * * * *"},"allowInsecure":true}`, server.URL+"/items")
	src := &store.Source{NamespaceID: f.ns.ID, Name: "oversize", Config: json.RawMessage(cfg)}
	_, err := f.runs.fetch(context.Background(), src, sourcespec.ParseConfig(sourcespec.KindPoll, src.Config))
	if code := PollErrorCodeOf(err); code != PollCodeBodyTooLarge {
		t.Fatalf("超 4 MiB 必须归 poll_body_too_large，分类 = %s（%v）", code, err)
	}
}

func TestPollFetch_HTTPTargetNeedsAllowInsecure(t *testing.T) {
	f := newFixture(t, `{"url":"https://example.com/x","schedule":{"expr":"*/5 * * * *"}}`)
	cfg := `{"url":"http://127.0.0.1:9/feed","schedule":{"expr":"*/5 * * * *"}}`
	src := &store.Source{NamespaceID: f.ns.ID, Name: "plain-http", Config: json.RawMessage(cfg)}
	_, err := f.runs.fetch(context.Background(), src, sourcespec.ParseConfig(sourcespec.KindPoll, src.Config))
	if code := PollErrorCodeOf(err); code != PollCodeConfigInvalid {
		t.Fatalf("分类 = %s，want %s（%v）", code, PollCodeConfigInvalid, err)
	}
}

func TestPollFetch_SecretNotSentToUnlistedHost(t *testing.T) {
	var hits atomic.Int32
	var gotAuth atomic.Value
	gotAuth.Store("")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		gotAuth.Store(r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(pollBody("a")))
	}))
	defer server.Close()

	cfg := `{"url":%q,"schedule":{"expr":"*/5 * * * *"},"allowInsecure":true,
		"secretAllowedHosts":["api.github.com"],
		"secretRef":{"name":"gh-token","header":"Authorization","prefix":"Bearer "},
		"envelope":{"items":".","deliveryId":{"pointer":"id"}}}`
	f := newFixtureBefore(t, fmt.Sprintf(cfg, server.URL), func(db *store.DB, ns *store.Namespace) {
		if _, err := db.PutNamespaceSecret(context.Background(), ns.ID, "gh-token", "poll-fixture-token", []string{"127.0.0.1"}, ""); err != nil {
			t.Fatalf("建凭据: %v", err)
		}
	})
	_, err := f.runs.roundOnce(context.Background(), f.source(t), true, nil)
	if err == nil {
		t.Fatal("未列出的主机必须让这一轮失败")
	}
	if code := PollErrorCodeOf(err); code != PollCodeSecretHostBlocked {
		t.Fatalf("分类 = %s，want %s（%v）", code, PollCodeSecretHostBlocked, err)
	}
	if hits.Load() != 0 || gotAuth.Load().(string) != "" {
		t.Fatalf("凭据不该发往未列出的主机：hits=%d auth=%q", hits.Load(), gotAuth.Load())
	}
	src := f.source(t)
	if src.ConsecutiveFailures != 1 || !strings.Contains(src.LastError, "secretAllowedHosts") {
		t.Fatalf("失败必须落成事实（原文进 status.lastError）: %+v", src)
	}
}

// @guard internal/source/poll_test.go#TestPollFetch_SecretHostsAreIntersected
// TestPollFetch_SecretHostsAreIntersected 是 #620 review 的变异守卫：凭据的 allowedHosts 是天花板，
// 源把 config.secretAllowedHosts 写大没有用。判定改回「只看源」时，b.test 这一侧会放行 → 本用例红。
func TestPollFetch_SecretHostsAreIntersected(t *testing.T) {
	var hits atomic.Int32
	var gotAuth atomic.Value
	gotAuth.Store("")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		gotAuth.Store(r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(pollBody("a")))
	}))
	defer server.Close()
	addr := strings.TrimPrefix(server.URL, "http://")
	port := addr[strings.LastIndex(addr, ":"):]

	f := newFixtureBefore(t, `{"url":"https://example.com/x","schedule":{"expr":"*/5 * * * *"}}`,
		func(db *store.DB, ns *store.Namespace) {
			if _, err := db.PutNamespaceSecret(context.Background(), ns.ID, "gh-token", "tok-a", []string{"127.0.0.1"}, ""); err != nil {
				t.Fatalf("建凭据: %v", err)
			}
		})
	f.runs = NewPoller(f.db, f.svc, nil, withResolver(func(context.Context, string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("127.0.0.1")}, nil
	}))
	cfg := func(host string) string {
		return fmt.Sprintf(`{"url":"http://%s%s/items","schedule":{"expr":"*/5 * * * *"},"allowInsecure":true,
			"secretRef":{"name":"gh-token","header":"Authorization","prefix":"Bearer "},
			"secretAllowedHosts":["127.0.0.1","b.test"],
			"envelope":{"items":".","deliveryId":{"pointer":"id"}}}`, host, port)
	}

	wide := &store.Source{NamespaceID: f.ns.ID, Name: "wide", Config: json.RawMessage(cfg("b.test"))}
	_, err := f.runs.fetch(context.Background(), wide, sourcespec.ParseConfig(sourcespec.KindPoll, wide.Config))
	if code := PollErrorCodeOf(err); code != PollCodeSecretHostBlocked {
		t.Fatalf("凭据只授权 127.0.0.1 时 b.test 必须被拒（交集封顶），分类 = %s（%v）", code, err)
	}
	if hits.Load() != 0 {
		t.Fatalf("被拒的主机不该收到连接，实际 %d 次", hits.Load())
	}

	narrow := &store.Source{NamespaceID: f.ns.ID, Name: "narrow", Config: json.RawMessage(cfg("127.0.0.1"))}
	if _, err := f.runs.fetch(context.Background(), narrow, sourcespec.ParseConfig(sourcespec.KindPoll, narrow.Config)); err != nil {
		t.Fatalf("两边都授权的主机必须放行: %v", err)
	}
	if hits.Load() != 1 || gotAuth.Load().(string) != "Bearer tok-a" {
		t.Fatalf("命中的主机应收到一次带凭据的请求：hits=%d auth=%q", hits.Load(), gotAuth.Load())
	}
}

// TestPollFetch_SecretWithoutCredentialHostsNeverLeaves 钉住 fail closed（#620）：凭据没声明
// allowedHosts 时，源里的白名单写得再全也不出网。
func TestPollFetch_SecretWithoutCredentialHostsNeverLeaves(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(pollBody("a")))
	}))
	defer server.Close()
	addr := strings.TrimPrefix(server.URL, "http://")
	port := addr[strings.LastIndex(addr, ":"):]

	f := newFixtureBefore(t, `{"url":"https://example.com/x","schedule":{"expr":"*/5 * * * *"}}`,
		func(db *store.DB, ns *store.Namespace) {
			if _, err := db.PutNamespaceSecret(context.Background(), ns.ID, "gh-token", "tok-a", nil, ""); err != nil {
				t.Fatalf("建凭据: %v", err)
			}
		})
	f.runs = NewPoller(f.db, f.svc, nil, withResolver(func(context.Context, string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("127.0.0.1")}, nil
	}))
	cfg := fmt.Sprintf(`{"url":"http://a.test%s/items","schedule":{"expr":"*/5 * * * *"},"allowInsecure":true,
		"secretRef":{"name":"gh-token","header":"Authorization","prefix":"Bearer "},
		"secretAllowedHosts":["a.test"],
		"envelope":{"items":".","deliveryId":{"pointer":"id"}}}`, port)
	src := &store.Source{NamespaceID: f.ns.ID, Name: "no-hosts", Config: json.RawMessage(cfg)}
	_, err := f.runs.fetch(context.Background(), src, sourcespec.ParseConfig(sourcespec.KindPoll, src.Config))
	if code := PollErrorCodeOf(err); code != PollCodeSecretHostBlocked {
		t.Fatalf("凭据没声明 allowedHosts 时任何主机都拒，分类 = %s（%v）", code, err)
	}
	if hits.Load() != 0 {
		t.Fatalf("fail closed 的目标不该收到连接，实际 %d 次", hits.Load())
	}
}

func TestBlockPrivateDialGuardsActualIP(t *testing.T) {
	for _, address := range []string{"127.0.0.1:80", "169.254.169.254:80", "10.1.2.3:443", "[fd00::1]:443", "[::1]:443"} {
		if err := blockPrivateDial("tcp", address, nil); err == nil {
			t.Errorf("dial 到 %s 必须被拒（DNS rebinding 的第二道闸）", address)
		}
	}
	if err := blockPrivateDial("tcp", "93.184.216.34:443", nil); err != nil {
		t.Errorf("公网地址必须放行: %v", err)
	}
}

// TestAllowLoopbackDialHonorsHatch 是 allowLoopbackDial 的两态表驱动用例（#620）：
// 部署开关关闭时回环也必须拒（生产默认），打开时只多放回环，私网 / 链路本地照旧拒。
func TestAllowLoopbackDialHonorsHatch(t *testing.T) {
	cases := []struct {
		name    string
		address string
		hatch   bool
		wantErr bool
	}{
		{"关闭时拒回环", "127.0.0.1:80", false, true},
		{"关闭时拒 v6 回环", "[::1]:443", false, true},
		{"关闭时放行公网", "8.8.8.8:443", false, false},
		{"打开时放行回环", "127.0.0.1:80", true, false},
		{"打开时放行 v6 回环", "[::1]:443", true, false},
		{"打开时仍拒私网", "10.1.2.3:443", true, true},
		{"打开时仍拒链路本地", "169.254.169.254:80", true, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sourcespec.SetPollAllowPrivateTargets(c.hatch)
			t.Cleanup(func() { sourcespec.SetPollAllowPrivateTargets(false) })
			if err := allowLoopbackDial("tcp", c.address, nil); (err != nil) != c.wantErr {
				t.Fatalf("allowLoopbackDial(%q, hatch=%v) = %v, wantErr %v", c.address, c.hatch, err, c.wantErr)
			}
		})
	}
}

func TestSameHostRedirectPolicy(t *testing.T) {
	req := func(scheme, host string) *http.Request {
		return &http.Request{URL: &url.URL{Scheme: scheme, Host: host}}
	}
	if err := sameHostRedirect(req("https", "api.example.com"), []*http.Request{req("https", "api.example.com")}); err != nil {
		t.Fatalf("同主机同 scheme 的重定向应放行: %v", err)
	}
	if err := sameHostRedirect(req("https", "evil.example.com"), []*http.Request{req("https", "api.example.com")}); err == nil {
		t.Fatal("跨主机重定向必须拒绝")
	}
	if err := sameHostRedirect(req("https", "api.example.com"), []*http.Request{req("http", "api.example.com")}); err == nil {
		t.Fatal("换 scheme 的重定向必须拒绝（http 目标跟到 https 会绕过解析预检）")
	}
	four := []*http.Request{req("https", "a"), req("https", "a"), req("https", "a"), req("https", "a")}
	if err := sameHostRedirect(req("https", "a"), four); err == nil {
		t.Fatal("超过 3 跳必须拒绝")
	}
}

func waitFor(budget time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(budget)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		<-time.After(10 * time.Millisecond)
	}
	return cond()
}

func TestPollBackoffIsMonotonicRegardlessOfPhase(t *testing.T) {
	runs := NewPoller(nil, nil, nil)
	capGap := int64((30 * time.Minute).Seconds())
	const interval = int64(60) // * * * * * → 相邻两格之差
	cfg := json.RawMessage(`{"url":"https://example.test/feed","schedule":{"expr":"* * * * *"}}`)
	minute := time.Date(2026, 11, 22, 0, 13, 0, 0, time.UTC)
	sources := []string{"feed", "feed-00", "feed-01", "feed-07", "feed-19", "feed-31"} // 覆盖抖动为正/为负两档：只测 p=0 的曲线时，抖动写错（甚至整行删掉）也验不出来
	for _, name := range sources {
		src := &store.Source{NamespaceID: "ns-633", Name: name, Config: cfg}
		gaps := make(map[int][]int64, 2)
		for _, second := range []int{2, 58} {
			now := minute.Add(time.Duration(second) * time.Second)
			for failures := 1; failures <= 6; failures++ {
				gap := runs.failureNextFire(src, now, failures, 0) - now.Unix()
				base := interval << (failures - 1)
				if base > capGap {
					base = capGap // 抖动作用在封顶后的基数上，不是翻倍后的原始值
				}
				lo, hi := base-base/10, base+base/10
				if hi > capGap {
					hi = capGap
				}
				prev := gaps[second]
				gaps[second] = append(prev, gap)
				if gap < lo || gap > hi {
					t.Fatalf("%s @xx:xx:%02d 第 %d 次失败等了 %ds，want ∈ [%d,%d]（基数 %ds ±10%%，封顶 %ds）",
						name, second, failures, gap, lo, hi, base, capGap)
				}
				if failures > 1 {
					last := prev[failures-2]
					if gap < last {
						t.Fatalf("%s @xx:xx:%02d 的退避不单调：第 %d 次 %ds < 第 %d 次 %ds",
							name, second, failures, gap, failures-1, last)
					}
					if base < capGap && (gap < 2*last-2 || gap > 2*last+2) {
						t.Fatalf("%s @xx:xx:%02d 第 %d 次失败 %ds，want 上次（%ds）的 2 倍（抖动按源恒定只缩放不改倍率；落库取整到秒容忍 ±2s）",
							name, second, failures, gap, last)
					}
				}
			}
		}
		for i, gap := range gaps[2] {
			if gaps[58][i] != gap {
				t.Fatalf("%s 退避不该取决于失败发生在哪一秒：第 %d 次 %ds（:02）vs %ds（:58）",
					name, i+1, gap, gaps[58][i])
			}
		}
	}
}

func TestFailureNextFireJitterIsPerSourceSymmetricWithin10Percent(t *testing.T) {
	runs := NewPoller(nil, nil, nil)
	now := time.Date(2026, 11, 22, 0, 13, 30, 0, time.UTC)
	cfg := json.RawMessage(`{"url":"https://example.test/feed","schedule":{"expr":"*/5 * * * *"}}`)
	const base = int64(300) // */5 → 基数 300s
	var below, above int
	distinct := map[int64]string{}
	for i := 0; i < 40; i++ {
		src := &store.Source{NamespaceID: "ns-633", Name: fmt.Sprintf("feed-%02d", i), Config: cfg}
		gap := runs.failureNextFire(src, now, 1, 0) - now.Unix()
		if gap < base*9/10 || gap > base*11/10 {
			t.Fatalf("%s: 抖动越界：%ds，want ∈ [%d,%d]", src.Name, gap, base*9/10, base*11/10)
		}
		if again := runs.failureNextFire(src, now, 1, 0) - now.Unix(); again != gap {
			t.Fatalf("%s: 同源两次算出 %ds / %ds——抖动必须按源确定，否则排期与测试都在抖", src.Name, gap, again)
		}
		distinct[gap] = src.Name
		switch {
		case gap < base:
			below++
		case gap > base:
			above++
		}
	}
	if len(distinct) < 2 {
		t.Fatalf("40 个源算出同一个间隔（%v）：抖动没生效", distinct)
	}
	if below == 0 || above == 0 {
		t.Fatalf("抖动应关于基数对称（允许负偏差）：低于 base 的源 %d 个、高于的 %d 个", below, above)
	}
}

func TestFailureNextFireJitterSurvivesCap(t *testing.T) {
	runs := NewPoller(nil, nil, nil)
	now := time.Date(2026, 11, 22, 0, 13, 30, 0, time.UTC)
	cfg := json.RawMessage(`{"url":"https://example.test/feed","schedule":{"expr":"*/5 * * * *"}}`)
	capGap := int64((30 * time.Minute).Seconds())
	distinct := map[int64]string{}
	for i := 0; i < 40; i++ {
		src := &store.Source{NamespaceID: "ns-633", Name: fmt.Sprintf("feed-%02d", i), Config: cfg}
		gap := runs.failureNextFire(src, now, 12, 0) - now.Unix() // 300s × 2^11 ≫ 封顶
		if gap > capGap {
			t.Fatalf("%s: 30min 是硬上限，实际 %ds > %ds", src.Name, gap, capGap)
		}
		if gap < capGap*9/10 {
			t.Fatalf("%s: 封顶档的抖动越界：%ds < %ds", src.Name, gap, capGap*9/10)
		}
		distinct[gap] = src.Name
	}
	if len(distinct) < 2 {
		t.Fatalf("封顶档 %d 个源全等（%v）：抖动被第二次 capDelay 裁掉了", 40, distinct)
	}
}

func TestFailureNextFireRetryAfterSkipsJitter(t *testing.T) {
	runs := NewPoller(nil, nil, nil)
	now := time.Date(2026, 11, 22, 0, 13, 30, 0, time.UTC)
	cfg := json.RawMessage(`{"url":"https://example.test/feed","schedule":{"expr":"*/5 * * * *"}}`)
	for i := 0; i < 10; i++ {
		src := &store.Source{NamespaceID: "ns-633", Name: fmt.Sprintf("feed-%02d", i), Config: cfg}
		if gap := runs.failureNextFire(src, now, 3, 7*time.Second) - now.Unix(); gap != 7 {
			t.Fatalf("%s: Retry-After 是上游口径，不该叠抖动：%ds want 7s", src.Name, gap)
		}
	}
}

func TestPollLastModifiedCursorUsesIfModifiedSince(t *testing.T) {
	const modified = "Wed, 25 Nov 2026 00:00:00 GMT"
	var noneMatch, ifModifiedSince []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		noneMatch = append(noneMatch, r.Header.Get("If-None-Match"))
		ifModifiedSince = append(ifModifiedSince, r.Header.Get("If-Modified-Since"))
		if r.Header.Get("If-Modified-Since") == modified {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Last-Modified", modified)
		_, _ = w.Write([]byte(pollBody("a")))
	}))
	defer server.Close()

	f := newFixture(t, fmt.Sprintf(pollEnvelopeCfg, server.URL))
	f.round(t)
	if got := f.source(t).PollCursor; got != modified {
		t.Fatalf("没有 ETag 时游标应记 Last-Modified，得到 %q", got)
	}
	f.now = f.now.Add(5 * time.Minute)
	f.round(t)
	if len(ifModifiedSince) != 2 || ifModifiedSince[1] != modified {
		t.Fatalf("第二轮必须以 If-Modified-Since 发回游标，实际 %v", ifModifiedSince)
	}
	if noneMatch[1] != "" {
		t.Fatalf("Last-Modified 型游标不能进 If-None-Match（永远打不中），实际 %q", noneMatch[1])
	}
	if events, tasks := f.counts(t); events != 1 || tasks != 1 {
		t.Fatalf("304 = 成功的空轮，必须零入库：events/tasks = %d/%d", events, tasks)
	}
	src := f.source(t)
	if src.ConsecutiveFailures != 0 || src.PollCursor != modified || src.LastError != "" {
		t.Fatalf("304 必须算成功且游标不动: %+v", src)
	}
}

func TestSetConditionalPicksHeaderByCursorShape(t *testing.T) {
	cases := []struct{ cursor, wantHeader, wantValue string }{
		{`"v1"`, "If-None-Match", `"v1"`},
		{`W/"v1"`, "If-None-Match", `W/"v1"`},
		{"Sun, 06 Nov 1994 08:49:37 GMT", "If-Modified-Since", "Sun, 06 Nov 1994 08:49:37 GMT"},
		{"Sunday, 06-Nov-94 08:49:37 GMT", "If-Modified-Since", "Sunday, 06-Nov-94 08:49:37 GMT"},
		{"not-a-validator", "If-None-Match", "not-a-validator"},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodGet, "https://example.test/feed", nil)
		setConditional(req, tc.cursor)
		if got := req.Header.Get(tc.wantHeader); got != tc.wantValue {
			t.Fatalf("游标 %q：%s = %q，want %q", tc.cursor, tc.wantHeader, got, tc.wantValue)
		}
		other := "If-None-Match"
		if tc.wantHeader == "If-None-Match" {
			other = "If-Modified-Since"
		}
		if got := req.Header.Get(other); got != "" {
			t.Fatalf("游标 %q 不该同时发 %s = %q", tc.cursor, other, got)
		}
	}
	empty := httptest.NewRequest(http.MethodGet, "https://example.test/feed", nil)
	setConditional(empty, "")
	if empty.Header.Get("If-None-Match") != "" || empty.Header.Get("If-Modified-Since") != "" {
		t.Fatalf("空游标不该发条件请求头: %v", empty.Header)
	}
}

func TestPollContentHashDedupeRequiresOptIn(t *testing.T) {
	var hits int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		_, _ = w.Write([]byte(pollBody("a", "b", "c")))
	}))
	defer server.Close()
	f := newFixture(t, fmt.Sprintf(`{"url":%q,"schedule":{"expr":"*/5 * * * *"},"allowInsecure":true,"maxItems":10}`, server.URL))
	f.round(t)
	f.now = f.now.Add(5 * time.Minute)
	f.round(t)
	if events, tasks := f.counts(t); events != 6 || tasks != 6 {
		t.Fatalf("默认关闭时重抓必须照旧建事件/任务（不静默改变投递语义）：%d/%d", events, tasks)
	}
	if hits != 2 {
		t.Fatalf("两轮都该真的抓一次（无 ETag → 无 304），hits=%d", hits)
	}
}

func TestPollContentHashDedupesWithoutDeliveryID(t *testing.T) {
	var hits int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(pollBody("a", "b", "c")))
	}))
	defer server.Close()
	cfg := `{"url":%q,"schedule":{"expr":"*/5 * * * *"},"allowInsecure":true,"maxItems":10,
		"envelope":{"items":".","contentHash":true}}`
	f := newFixture(t, fmt.Sprintf(cfg, server.URL))
	f.round(t)
	if events, tasks := f.counts(t); events != 3 || tasks != 3 {
		t.Fatalf("第一轮 events/tasks = %d/%d，want 3/3", events, tasks)
	}
	f.now = f.now.Add(5 * time.Minute)
	f.round(t)
	if events, tasks := f.counts(t); events != 3 || tasks != 3 {
		t.Fatalf("开启 contentHash 后重抓必须去重，得到 %d/%d", events, tasks)
	}
	if hits != 2 {
		t.Fatalf("两轮都该真的抓一次（无 ETag → 无 304），hits=%d", hits)
	}
}

func TestPollContentHashMergesIdenticalItemsInOnePage(t *testing.T) {
	body := `[{"title":"same"},{"title":"same"}]`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()
	on := `{"url":%q,"schedule":{"expr":"*/5 * * * *"},"allowInsecure":true,"maxItems":10,"envelope":{"items":".","contentHash":true}}`
	f := newFixture(t, fmt.Sprintf(on, server.URL))
	f.round(t)
	if events, tasks := f.counts(t); events != 1 || tasks != 1 {
		t.Fatalf("contentHash 必须把同页相同内容合并成一条：%d/%d", events, tasks)
	}
	merged := newFixture(t, fmt.Sprintf(`{"url":%q,"schedule":{"expr":"*/5 * * * *"},"allowInsecure":true,"maxItems":10}`, server.URL))
	merged.round(t)
	if events, tasks := merged.counts(t); events != 2 || tasks != 2 {
		t.Fatalf("默认关闭时同页相同内容仍要各建一条：%d/%d", events, tasks)
	}
}

func TestPollFailedRoundReplaysOnlyUnfinishedItems(t *testing.T) {
	broken := true
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		second := `{"id":"b","payload":{"v":2}}`
		if broken {
			second = `{"id":"b"}`
		}
		_, _ = w.Write([]byte(`[{"id":"a","payload":{"v":1}},` + second + `]`))
	}))
	defer server.Close()
	cfg := `{"url":%q,"schedule":{"expr":"*/5 * * * *"},"allowInsecure":true,
		"envelope":{"items":".","payload":{"pointer":"payload"},"contentHash":true}}`
	f := newFixture(t, fmt.Sprintf(cfg, server.URL))
	f.round(t)
	if events, _ := f.counts(t); events != 1 {
		t.Fatalf("半轮失败：第一条已入库，events = %d，want 1", events)
	}
	if src := f.source(t); src.ConsecutiveFailures != 1 || src.PollCursor != "" {
		t.Fatalf("半轮失败必须记失败且不动游标：%+v", src)
	}
	broken = false
	f.now = time.Unix(*f.source(t).NextFireAt, 0)
	f.round(t)
	if events, tasks := f.counts(t); events != 2 || tasks != 2 {
		t.Fatalf("重放只能补建未完成的那条：events/tasks = %d/%d，want 2/2", events, tasks)
	}
}

func TestPollSweepClaimsCrossProcessLease(t *testing.T) {
	release := make(chan struct{})
	var once sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		<-release
		_, _ = w.Write([]byte(pollBody("a")))
	}))
	defer server.Close()
	f := newFixture(t, fmt.Sprintf(pollEnvelopeCfg, server.URL))
	if n, err := f.runs.Sweep(context.Background()); err != nil || n != 1 {
		t.Fatalf("本实例应抢到租约：started=%d err=%v", n, err)
	}
	other := NewPoller(f.db, f.svc, nil, WithClock(func() time.Time { return f.now }))
	if n, err := other.Sweep(context.Background()); err != nil || n != 0 {
		t.Fatalf("另一实例必须抢不到租约：started=%d err=%v", n, err)
	}
	if got := f.source(t).SkippedOverlaps; got != 1 {
		t.Fatalf("抢不到租约的那次 tick 应记 skippedOverlaps，得到 %d", got)
	}
	once.Do(func() { close(release) })
	if !waitFor(3*time.Second, func() bool {
		var held int
		if err := f.db.QueryRow(`SELECT COUNT(*) FROM sources WHERE poll_lease_until IS NOT NULL`).Scan(&held); err != nil {
			return false
		}
		return held == 0 && f.source(t).LastPollAt != nil
	}) {
		t.Fatal("一轮跑完必须写完轮询事实并放掉租约")
	}
}

func TestPollLeaseRenewExtendsAndStaleReleaseCannotClear(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(pollBody("a")))
	}))
	defer server.Close()
	f := newFixture(t, fmt.Sprintf(pollEnvelopeCfg, server.URL))
	ctx := context.Background()
	src := f.source(t)
	other := NewPoller(f.db, f.svc, nil, WithClock(func() time.Time { return f.now }))
	lease, ok := f.runs.claim(ctx, src)
	if !ok || lease == nil {
		t.Fatalf("首轮应抢到租约：%v %+v", ok, lease)
	}
	f.now = f.now.Add(30 * time.Second)
	if _, ok := other.claim(ctx, src); ok {
		t.Fatal("租约存活期内第二个实例不能抢到")
	}
	f.runs.renew(ctx, src, lease)
	if lease.lost {
		t.Fatal("持有者续租不该丢锁")
	}
	f.now = f.now.Add(10 * time.Minute)
	otherLease, ok := other.claim(ctx, src)
	if !ok || otherLease == nil {
		t.Fatal("租约过期后第二个实例应能合法抢到")
	}
	f.runs.release(ctx, src, lease)
	if held := pollLeaseUntil(t, f, src.ID); held != otherLease.until {
		t.Fatalf("旧持有者的 release 清掉了新租约：%d，want %d", held, otherLease.until)
	}
	other.release(ctx, src, otherLease)
	if held := pollLeaseUntil(t, f, src.ID); held != 0 {
		t.Fatalf("新持有者放租约后应为空，得到 %d", held)
	}
}

func TestPollClaimErrorRunsWithoutLease(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(pollBody("a")))
	}))
	defer server.Close()
	f := newFixture(t, fmt.Sprintf(pollEnvelopeCfg, server.URL))
	tmp, err := store.Open(t.TempDir() + "/closed.db")
	if err != nil {
		t.Fatalf("打开临时库：%v", err)
	}
	p := NewPoller(tmp, f.svc, nil, WithClock(func() time.Time { return f.now }))
	if err := tmp.Close(); err != nil {
		t.Fatalf("关库：%v", err)
	}
	lease, ok := p.claim(context.Background(), f.source(t))
	if !ok {
		t.Fatal("抢租约出错时应照旧跑（进程内 in-flight 仍是第一道闸）")
	}
	if lease != nil {
		t.Fatalf("抢租约出错时必须交出空租约（否则收尾会去清别人的锁）：%+v", lease)
	}
	p.release(context.Background(), f.source(t), lease)
}

func pollLeaseUntil(t *testing.T, f *fixture, id string) int64 {
	t.Helper()
	var held sql.NullInt64
	if err := f.db.QueryRow(`SELECT poll_lease_until FROM sources WHERE id = ?`, id).Scan(&held); err != nil {
		t.Fatalf("查租约列：%v", err)
	}
	if !held.Valid {
		return 0
	}
	return held.Int64
}

// TestPollWarnsWhenConfiguredDeliveryPointerMisses 是 #805 返工点：告警要看运行期事实
// （这几条 item 真的没有稳定 id），不能只看「配了 envelope.deliveryId」就沉默。
func TestPollWarnsWhenConfiguredDeliveryPointerMisses(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(pollBody("a")))
	}))
	defer server.Close()
	cfg := `{"url":%q,"schedule":{"expr":"*/5 * * * *"},"allowInsecure":true,"maxItems":10,
		"envelope":{"items":".","type":{"pointer":"type"},"deliveryId":{"pointer":"nope"},"payload":{"pointer":""}}}`
	f := newFixture(t, fmt.Sprintf(cfg, server.URL))
	var buf bytes.Buffer
	f.runs = NewPoller(f.db, f.svc, slog.New(slog.NewTextHandler(&buf, nil)), WithClock(func() time.Time { return f.now }))
	f.round(t)
	if !strings.Contains(buf.String(), "envelope.deliveryId 在这些 item 上取不到") {
		t.Fatalf("指针取不到时必须告警，日志：%s", buf.String())
	}
}

// TestPollWarnedMapIsBounded：每源一条告警的去重表不能无上限长（#805 返工点）。
func TestPollWarnedMapIsBounded(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(pollBody("a")))
	}))
	defer server.Close()
	f := newFixture(t, fmt.Sprintf(pollEnvelopeCfg, server.URL))
	r := f.runs
	r.mu.Lock()
	for i := 0; i < pollWarnedCap; i++ {
		r.warned[fmt.Sprintf("gone-%d", i)] = struct{}{}
	}
	r.mu.Unlock()
	src := f.source(t)
	r.warnDelivery(src, sourcespec.ParseConfig(sourcespec.KindPoll, src.Config), 1, 0, false)
	r.mu.Lock()
	n := len(r.warned)
	r.mu.Unlock()
	if n != 1 {
		t.Fatalf("到上限后应整体清空并只留当前源，得到 %d 条", n)
	}
}

// TestPollLeaseRenewIsTimeBased 是 #805 review 第 2 轮的返工点：续租按耗时判定，不按 item 条数
// （旧实现每 20 条续一次，20 条慢到超过租期就丢锁，第二个实例合法进来）。
func TestPollLeaseRenewIsTimeBased(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(pollBody("a")))
	}))
	defer server.Close()
	f := newFixture(t, fmt.Sprintf(pollEnvelopeCfg, server.URL))
	ctx := context.Background()
	src := f.source(t)
	lease, ok := f.runs.claim(ctx, src)
	if !ok || lease == nil {
		t.Fatalf("首轮应抢到租约：%v %+v", ok, lease)
	}
	base := lease.until
	f.now = f.now.Add(lease.ttl / 3)
	f.runs.renewIfDue(ctx, src, lease)
	if lease.until != base {
		t.Fatalf("不到半个租期不该续租：until %d → %d", base, lease.until)
	}
	f.now = f.now.Add(lease.ttl / 3)
	f.runs.renewIfDue(ctx, src, lease)
	extended := lease.until
	if extended <= base {
		t.Fatalf("过半租期必须续租：until 仍是 %d", extended)
	}
	lease.lost = true
	f.now = f.now.Add(10 * lease.ttl)
	f.runs.renewIfDue(ctx, src, lease)
	if lease.until != extended {
		t.Fatalf("丢锁后不再续租：until %d → %d", extended, lease.until)
	}
}

func TestPollErrorNilFieldsDoNotPanic(t *testing.T) {
	var nilErr *PollError
	if got := nilErr.Error(); got == "" {
		t.Fatal("nil *PollError 的 Error() 必须有兜底文案")
	}
	if nilErr.Unwrap() != nil {
		t.Fatal("nil *PollError 的 Unwrap() 必须是 nil")
	}
	if got := (&PollError{Code: PollCodeHTTPStatus}).Error(); got != string(PollCodeHTTPStatus) {
		t.Fatalf("没有 Err 时 Error() 用分类码兜底，得到 %q", got)
	}
}

func TestPollFetchCredentialLookupFailureIsPollFailed(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("取凭据失败时不该向上游发出请求")
	}))
	defer server.Close()
	cfg := fmt.Sprintf(`{"url":%q,"schedule":{"expr":"*/5 * * * *"},"allowInsecure":true,
		"secret":"tok","secretRef":{"name":"gone","header":"Authorization"}}`, server.URL)
	f := newFixture(t, cfg)
	if _, err := f.db.Exec(`DELETE FROM namespace_secrets WHERE namespace_id = ?`, f.ns.ID); err != nil {
		t.Fatalf("删掉凭据制造取用失败: %v", err)
	}
	src := f.source(t)
	_, err := f.runs.fetch(context.Background(), src, sourcespec.ParseConfig(sourcespec.KindPoll, src.Config))
	if code := PollErrorCodeOf(err); code != PollCodeFailed {
		t.Fatalf("取凭据失败是运行时故障，分类 = %s（want %s）：%v", code, PollCodeFailed, err)
	}
}

func TestPollAndHookBodyLimitAgree(t *testing.T) {
	if PollMaxBodyBytes != sourcespec.DefaultWebhookMaxBodyBytes {
		t.Fatalf("poll 上限 %d 与 webhook 上限 %d 脱钩了（应当是赋值关系，不是两份同值字面量）",
			PollMaxBodyBytes, sourcespec.DefaultWebhookMaxBodyBytes)
	}
}
