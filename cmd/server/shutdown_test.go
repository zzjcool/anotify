package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/server"
	"github.com/zzjcool/anotify/internal/store"
)

func newServeTestApp(t *testing.T) (context.Context, context.CancelFunc, *server.App, string) {
	t.Helper()
	dir := t.TempDir()
	cfg := server.FromEnv()
	cfg.DBPath = filepath.Join(dir, "app.db")
	cfg.AgentBin = filepath.Join(dir, "no-agent-binary")
	cfg.ArtifactSpoolDir = filepath.Join(dir, "artifacts")
	cfg.ArtifactGCIntervalSec = 0
	cfg.CapabilityGCIntervalSec = 0
	cfg.PendingMaxAgeSec = 0
	cfg.LeaseTTL = 0
	cfg.RPDisplay = "Anotify Test"
	cfg.RPID = "localhost"
	cfg.RPOrigin = "http://localhost"
	cfg.Pprof = false

	ctx, cancel := context.WithCancel(context.Background())
	app := server.NewApp(ctx, cfg)
	t.Cleanup(func() {
		cancel()
		app.WaitBackground()
		app.DB.Close()
	})
	return ctx, cancel, app, cfg.DBPath
}

// TestServeShutsDownInContractOrder 钉住生产入口的优雅停机（#806）：ctx 取消后 serve 先关
// HTTP 入口（监听地址不再可连），再 cancel → WaitInflight → WaitBackground → db.Close，自身正常返回
// （http.ErrServerClosed 不算错），且返回后库确实已关、后台等待不会挂住。
// 夹具沿用生产装配（周期类字段全 0，后台只剩靠 ctx 退出的循环），listener 由测试自建：
// /health 通过即证明 serve 在服务，不需要「等就绪」的 sleep。sigCtx 就是信号源（与 app ctx 分开）。
func TestServeShutsDownInContractOrder(t *testing.T) {
	ctx, cancel, app, _ := newServeTestApp(t)
	sigCtx, sigStop := context.WithCancel(context.Background())

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()

	done := make(chan error, 1)
	go func() { done <- serve(sigCtx, cancel, app, ln, shutdownTimeout) }()

	resp, err := (&http.Client{Timeout: 5 * time.Second}).Get("http://" + addr + "/health")
	if err != nil {
		t.Fatalf("请求 /health 失败（serve 没在服务）：%v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /health = %d，want 200", resp.StatusCode)
	}

	sigStop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve 在收到信号后返回 %v，want nil（ErrServerClosed 是正常收尾）", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("收到信号后 serve 没有返回")
	}

	if ctx.Err() == nil {
		t.Fatal("serve 返回后后台 ctx 仍未取消：后台循环不会被收尾")
	}

	if c, dialErr := net.DialTimeout("tcp", addr, time.Second); dialErr == nil {
		c.Close()
		t.Fatal("serve 返回后仍能连上监听地址：HTTP 入口没有先关")
	}

	var n int
	if err := app.DB.QueryRow(`SELECT 1`).Scan(&n); err == nil || !strings.Contains(err.Error(), "database is closed") {
		t.Fatalf("serve 返回后库仍可用（err=%v）：收尾没有关库", err)
	}

	waited := make(chan struct{})
	go func() {
		app.WaitBackground()
		close(waited)
	}()
	select {
	case <-waited:
	case <-time.After(2 * time.Second):
		t.Fatal("serve 返回后 WaitBackground 仍挂住：后台循环没有退出")
	}
}

// TestServeStopsBackgroundWhenServeFails：入口自己出错时也必须 cancel → WaitBackground → 关库。
func TestServeStopsBackgroundWhenServeFails(t *testing.T) {
	ctx, cancel, app, _ := newServeTestApp(t)
	sigCtx, sigCancel := context.WithCancel(context.Background())
	defer sigCancel()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ln.Close() // srv.Serve 立刻拿到 use of closed network connection

	done := make(chan error, 1)
	go func() { done <- serve(sigCtx, cancel, app, ln, shutdownTimeout) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("入口已关闭时 serve 应返回错误（活的 ctx 下也不能把失败吞成正常收尾）")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve 没有返回：入口出错时它没有 cancel 后台循环")
	}

	if ctx.Err() == nil {
		t.Fatal("serve 返回后后台 ctx 仍未取消：入口出错那条路漏了 cancel")
	}

	var n int
	if err := app.DB.QueryRow(`SELECT 1`).Scan(&n); err == nil || !strings.Contains(err.Error(), "database is closed") {
		t.Fatalf("serve 返回后库仍可用（err=%v）：失败收尾没有关库", err)
	}
}

// TestServeKeepsAppContextAliveUntilShutdown 钉住「cancel 在 Shutdown 之后」（#806 review）：
// 在途请求还挂着、Shutdown 尚未返回时，后台 ctx 必须仍然活着；只有入口收尾完成才 cancel。
// 变异取证：把 cancel() 提到 srv.Shutdown 之前，本用例会在「Shutdown 期间后台 ctx 已取消」处红。
func TestServeKeepsAppContextAliveUntilShutdown(t *testing.T) {
	appCtx, cancel, app, _ := newServeTestApp(t)
	sigCtx, sigStop := context.WithCancel(context.Background())

	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	app.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(entered) })
		<-release
		w.WriteHeader(http.StatusOK)
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()

	done := make(chan error, 1)
	go func() { done <- serve(sigCtx, cancel, app, ln, shutdownTimeout) }()

	reqDone := make(chan struct{})
	go func() {
		defer close(reqDone)
		resp, err := (&http.Client{Timeout: 5 * time.Second}).Get("http://" + addr + "/slow")
		if err == nil {
			resp.Body.Close()
		}
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("请求没有进入 handler：serve 没在服务")
	}

	sigStop()

	deadline := time.Now().Add(5 * time.Second)
	for {
		c, dialErr := net.DialTimeout("tcp", addr, 50*time.Millisecond)
		if dialErr != nil {
			break
		}
		c.Close()
		if time.Now().After(deadline) {
			t.Fatal("Shutdown 没有关闭监听地址")
		}
		time.Sleep(10 * time.Millisecond)
	}

	if err := appCtx.Err(); err != nil {
		t.Fatalf("Shutdown 期间后台 ctx 已被取消（%v）：cancel 早于入口收尾", err)
	}

	close(release)
	<-reqDone
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve 返回 %v，want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve 没有返回")
	}

	if appCtx.Err() == nil {
		t.Fatal("serve 返回后后台 ctx 仍未取消：后台循环不会被收尾")
	}
}

// TestShutdownWaitsForHijackedSessions 钉住 #948 的收尾缺口：http.Server.Shutdown 不等被 hijack 的
// 节点 WS 连接，而会话的 detach（MarkNodeOffline / MarkInstancesDead）写在那些连接自己的 handler
// goroutine 里，所以 serve 的 WaitSessions 必须先于 db.Close（Shutdown → WaitSessions → cancel →
// WaitInflight → WaitBackground → db.Close）。判据是「库已关之后重开同一文件」。
// 变异取证：拿掉 WaitSessions，节点行会停在 online（甚至只剩一半写），而进程侧一切正常。
func TestShutdownWaitsForHijackedSessions(t *testing.T) {
	_, cancel, app, dbPath := newServeTestApp(t)
	sigCtx, sigStop := context.WithCancel(context.Background())
	defer sigStop()

	slot := 0
	node := &store.Node{
		Name: "shutdown-node", MaxInstances: 4, MaxConcurrency: 2,
		DeclaredNamespaces: []string{"*"},
	}
	token, err := app.DB.CreateNode(context.Background(), node)
	if err != nil {
		t.Fatalf("建节点: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()

	done := make(chan error, 1)
	go func() { done <- serve(sigCtx, cancel, app, ln, shutdownTimeout) }()

	dialCtx, dialCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer dialCancel()
	conn, _, err := websocket.Dial(dialCtx, "ws://"+addr+"/v1/node/stream", nil)
	if err != nil {
		t.Fatalf("拨号节点通道: %v", err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })

	data, err := protocol.Encode(&protocol.HelloFrame{
		Type: protocol.FrameHello, Name: node.Name, Token: token,
		Namespaces: []string{"*"},
		Instances:  []protocol.HelloInstance{{Slot: &slot}},
	})
	if err != nil {
		t.Fatalf("编码 hello: %v", err)
	}
	if err := conn.Write(dialCtx, websocket.MessageText, data); err != nil {
		t.Fatalf("写 hello: %v", err)
	}
	readCtx, readCancel := context.WithTimeout(context.Background(), 5*time.Second)
	_, raw, err := conn.Read(readCtx)
	readCancel()
	if err != nil {
		t.Fatalf("没有收到 welcome: %v", err)
	}
	if frame, derr := protocol.Decode(raw); derr != nil {
		t.Fatalf("解码首帧: %v", derr)
	} else if _, ok := frame.(*protocol.WelcomeFrame); !ok {
		t.Fatalf("hello 之后应收到 welcome，得到 %T", frame)
	}

	sigStop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve 返回 %v，want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("收到信号后 serve 没有返回：WaitSessions 没把会话收干净")
	}

	reopenCtx, reopenCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer reopenCancel()
	reopened, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("重开库: %v", err)
	}
	defer reopened.Close()

	got, err := reopened.GetNodeByName(reopenCtx, node.Name)
	if err != nil {
		t.Fatalf("回读节点: %v", err)
	}
	if got.Status != store.NodeStatusOffline {
		t.Fatalf("serve 返回（库已关）后节点状态 = %q，want offline：detach 的写没有落在 db.Close() 之前", got.Status)
	}
	instances, err := reopened.ListInstances(reopenCtx, got.ID)
	if err != nil {
		t.Fatalf("回读槽位: %v", err)
	}
	if len(instances) == 0 {
		t.Fatal("hello 申报的槽位没有落库：本用例没有测到 MarkInstancesDead")
	}
	for _, inst := range instances {
		if inst.Alive {
			t.Fatalf("serve 返回（库已关）后槽位 %d 仍 alive：MarkInstancesDead 没落库", inst.Slot)
		}
	}

	cutCtx, cutCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cutCancel()
	if _, _, err := conn.Read(cutCtx); err == nil {
		t.Fatal("serve 返回后节点连接仍可读：WaitSessions 没有切断它")
	} else if errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("读回的是超时而不是被切断：WaitSessions 没有关这条连接")
	}
}

type shutdownLogCatcher struct {
	mu   sync.Mutex
	seen []map[string]any
	ch   chan struct{}
}

func newShutdownLogCatcher() *shutdownLogCatcher {
	return &shutdownLogCatcher{ch: make(chan struct{}, 64)}
}

func (c *shutdownLogCatcher) Enabled(context.Context, slog.Level) bool { return true }

func (c *shutdownLogCatcher) Handle(_ context.Context, r slog.Record) error {
	m := map[string]any{"msg": r.Message}
	r.Attrs(func(a slog.Attr) bool {
		m[a.Key] = a.Value.Any()
		return true
	})
	c.mu.Lock()
	c.seen = append(c.seen, m)
	c.mu.Unlock()
	select {
	case c.ch <- struct{}{}:
	default:
	}
	return nil
}

func (c *shutdownLogCatcher) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *shutdownLogCatcher) WithGroup(string) slog.Handler      { return c }

func (c *shutdownLogCatcher) waitEvent(t *testing.T, event string, timeout time.Duration) map[string]any {
	t.Helper()
	deadline := time.After(timeout)
	for {
		c.mu.Lock()
		for _, m := range c.seen {
			if m["event"] == event {
				c.mu.Unlock()
				return m
			}
		}
		c.mu.Unlock()
		select {
		case <-c.ch:
		case <-deadline:
			t.Fatalf("没等到 event=%s 的日志", event)
			return nil
		}
	}
}

// TestServeWaitsForInflightCompensationBeforeClosingDB 钉住 #976 的第二段：Shutdown 超时后仍在跑的
// handler 还握着一笔补偿写，serve 必须先等它退完再关库。变异取证：删掉 serve 的 WaitInflight，这里
// 「serve 先返回」立刻命中 —— 别让补偿写去抢：serve 会先过 WaitSessions + WaitBackground 再关库。
func TestServeWaitsForInflightCompensationBeforeClosingDB(t *testing.T) {
	_, cancel, app, dbPath := newServeTestApp(t)

	prevLogger := slog.Default()
	catcher := newShutdownLogCatcher()
	slog.SetDefault(slog.New(catcher))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	if _, err := app.DB.Exec(`CREATE TABLE shutdown_probe (note TEXT)`); err != nil {
		t.Fatalf("建探针表: %v", err)
	}

	started := make(chan struct{})
	release := make(chan struct{})
	writeErr := make(chan error, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		ctx, stop := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Second)
		defer stop()
		_, err := app.DB.ExecContext(ctx, `INSERT INTO shutdown_probe (note) VALUES ('compensated')`)
		writeErr <- err
		w.WriteHeader(http.StatusNoContent)
	})
	app.Handler = app.WrapHandler(mux)

	sigCtx, sigStop := context.WithCancel(context.Background())
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	done := make(chan error, 1)
	go func() { done <- serve(sigCtx, cancel, app, ln, 50*time.Millisecond) }()

	requestDone := make(chan struct{})
	go func() {
		defer close(requestDone)
		resp, reqErr := (&http.Client{Timeout: 10 * time.Second}).Get("http://" + addr + "/slow")
		if reqErr == nil {
			resp.Body.Close()
		}
	}()
	<-started
	sigStop()

	catcher.waitEvent(t, "server.shutdown.timeout", 5*time.Second)
	select {
	case err := <-done:
		t.Fatalf("serve 在在飞请求退完之前就返回了（%v）：补偿写会被 db.Close() 截断", err)
	case <-time.After(300 * time.Millisecond):
	}
	close(release)

	select {
	case err := <-writeErr:
		if err != nil {
			t.Fatalf("补偿写失败: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("补偿写没有执行")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve 返回 %v，want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve 没有返回")
	}
	<-requestDone

	if ids := app.InflightRequestIDs(); len(ids) != 0 {
		t.Fatalf("serve 返回后仍有在飞请求: %v", ids)
	}

	reopened, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("重开库: %v", err)
	}
	defer reopened.Close()
	var n int
	if err := reopened.QueryRow(`SELECT COUNT(*) FROM shutdown_probe WHERE note = 'compensated'`).Scan(&n); err != nil {
		t.Fatalf("读探针行: %v", err)
	}
	if n != 1 {
		t.Fatalf("补偿写没有在 db.Close() 之前落库: n=%d", n)
	}
}

// TestServeLogsInflightPendingWithRequestIDs 覆盖 server.shutdown.inflight_pending 的 count 与 request id。
func TestServeLogsInflightPendingWithRequestIDs(t *testing.T) {
	_, cancel, app, _ := newServeTestApp(t)

	prevLogger := slog.Default()
	catcher := newShutdownLogCatcher()
	slog.SetDefault(slog.New(catcher))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	started := make(chan struct{})
	release := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/stuck", func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		w.WriteHeader(http.StatusNoContent)
	})
	app.Handler = app.WrapHandler(mux)

	sigCtx, sigStop := context.WithCancel(context.Background())
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	done := make(chan error, 1)
	go func() { done <- serve(sigCtx, cancel, app, ln, 50*time.Millisecond) }()

	requestDone := make(chan struct{})
	go func() {
		defer close(requestDone)
		resp, reqErr := (&http.Client{Timeout: 10 * time.Second}).Get("http://" + addr + "/stuck")
		if reqErr == nil {
			resp.Body.Close()
		}
	}()
	<-started
	sigStop()

	event := catcher.waitEvent(t, "server.shutdown.inflight_pending", 15*time.Second)
	if got, _ := event["count"].(int64); got != 1 {
		t.Fatalf("inflight_pending.count = %v，want 1（日志：%v）", event["count"], event)
	}
	ids, _ := event["request_ids"].([]string)
	if len(ids) != 1 || ids[0] == "" {
		t.Fatalf("inflight_pending 必须带非空 request id，得到 %v（日志：%v）", event["request_ids"], event)
	}

	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve 返回 %v，want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve 没有返回")
	}
	<-requestDone
}

// TestServeLogsDBInUseWithHeldConnection 覆盖 server.shutdown.db_in_use 的 in_use。
func TestServeLogsDBInUseWithHeldConnection(t *testing.T) {
	_, cancel, app, _ := newServeTestApp(t)

	prevLogger := slog.Default()
	catcher := newShutdownLogCatcher()
	slog.SetDefault(slog.New(catcher))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	held, err := app.DB.Conn(context.Background())
	if err != nil {
		t.Fatalf("借一条连接: %v", err)
	}
	t.Cleanup(func() { _ = held.Close() })

	sigCtx, sigStop := context.WithCancel(context.Background())
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- serve(sigCtx, cancel, app, ln, shutdownTimeout) }()

	sigStop()
	event := catcher.waitEvent(t, "server.shutdown.db_in_use", 10*time.Second)
	if got, _ := event["in_use"].(int64); got < 1 {
		t.Fatalf("db_in_use.in_use = %v，want ≥ 1（日志：%v）", event["in_use"], event)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve 返回 %v，want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve 没有返回：关库被借出的连接挂住了")
	}
}

func TestServeLocalSocketAndTCPLifecycle(t *testing.T) {
	_, cancel, app, _ := newServeTestApp(t)
	sigCtx, sigStop := context.WithCancel(context.Background())
	defer sigStop()

	tcpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp: %v", err)
	}
	tcpAddr := tcpLn.Addr().String()
	sockPath := filepath.Join(t.TempDir(), "nested", "anotify.sock")
	localLn, err := server.ListenLocalSocket(sockPath)
	if err != nil {
		t.Fatalf("ListenLocalSocket: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- serve(sigCtx, cancel, app, tcpLn, shutdownTimeout, localLn) }()

	localClient := &http.Client{
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sockPath)
		}},
		Timeout: 5 * time.Second,
	}
	t.Cleanup(localClient.CloseIdleConnections)
	doLocal := func(path string) (int, string, error) {
		req, rerr := http.NewRequest(http.MethodGet, "http://unix"+path, nil)
		if rerr != nil {
			return 0, "", rerr
		}
		resp, rerr := localClient.Do(req)
		if rerr != nil {
			return 0, "", rerr
		}
		defer resp.Body.Close()
		body, rerr := io.ReadAll(resp.Body)
		if rerr != nil {
			return 0, "", rerr
		}
		return resp.StatusCode, string(body), nil
	}

	wantID := fmt.Sprintf("local:%d", os.Geteuid())
	code, body, lerr := doLocal("/v1/auth/me")
	if lerr != nil || code != http.StatusOK || !strings.Contains(body, `"id":"`+wantID+`"`) {
		t.Fatalf("local /v1/auth/me = %d %s err=%v", code, body, lerr)
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Get("http://" + tcpAddr + "/v1/auth/me")
	if err != nil {
		t.Fatalf("tcp /v1/auth/me: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("tcp /v1/auth/me = %d, want 401", resp.StatusCode)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 16)
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			code, body, lerr := doLocal("/health")
			if lerr != nil {
				errCh <- lerr
				return
			}
			if code != http.StatusOK {
				errCh <- fmt.Errorf("local health = %d %s", code, body)
			}
		}()
		go func() {
			defer wg.Done()
			r, gerr := (&http.Client{Timeout: 5 * time.Second}).Get("http://" + tcpAddr + "/health")
			if gerr != nil {
				errCh <- gerr
				return
			}
			r.Body.Close()
			if r.StatusCode != http.StatusOK {
				errCh <- fmt.Errorf("tcp health = %d", r.StatusCode)
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for reqErr := range errCh {
		if reqErr != nil {
			t.Fatalf("concurrent request: %v", reqErr)
		}
	}

	sigStop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve 返回 %v, want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve 没有返回")
	}
	if _, err := os.Lstat(sockPath); !os.IsNotExist(err) {
		t.Fatalf("socket must be removed after shutdown, lstat err=%v", err)
	}
	if c, dialErr := net.DialTimeout("tcp", tcpAddr, time.Second); dialErr == nil {
		c.Close()
		t.Fatal("tcp listener still accept after shutdown")
	}
}
