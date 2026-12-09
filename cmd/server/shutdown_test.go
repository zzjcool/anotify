package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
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
// HTTP 入口（监听地址不再可连），再 cancel → WaitBackground → db.Close，自身正常返回
// （http.ErrServerClosed 不算错），且返回后库确实已关、后台等待不会挂住。
//
// 夹具口径沿用 internal/server 的生产装配：临时 DB / 不存在的 agent 二进制 / 关 pprof，
// 周期类字段全部置 0，让后台只剩「靠 ctx 退出」的那几条循环 —— 收尾顺序才是被测面。
// listener 由测试自己创建，内核先接住连接：那次 /health 请求同时证明 serve 真的在服务，
// 所以不需要任何「等就绪」的 sleep。sigCtx 就是信号源：取消它等于收到 SIGTERM（与 app ctx 分开，#806 review）。
func TestServeShutsDownInContractOrder(t *testing.T) {
	ctx, cancel, app, _ := newServeTestApp(t)
	sigCtx, sigStop := context.WithCancel(context.Background())

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()

	done := make(chan error, 1)
	go func() { done <- serve(sigCtx, cancel, app, ln) }()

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

// TestServeStopsBackgroundWhenServeFails 覆盖入口自己出错的那条路：ctx 还没取消时 serve
// 也必须 cancel → WaitBackground → 关库，否则它就在「等一个永远不会结束的后台循环」上挂死。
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
	go func() { done <- serve(sigCtx, cancel, app, ln) }()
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
	go func() { done <- serve(sigCtx, cancel, app, ln) }()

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

// TestShutdownWaitsForHijackedSessions 钉住 #948 的收尾缺口：http.Server.Shutdown 不等被
// hijack 的节点 WS 连接，而会话的 detach（MarkNodeOffline / MarkInstancesDead）写在那些
// 连接自己的 handler goroutine 里。serve 必须在下一条之前等它们退完：
// Shutdown → WaitSessions → cancel → WaitBackground → db.Close。
//
// 判据是「库已关之后重开同一文件」：节点行必须已经 offline、槽位必须已经不是 alive。
// 变异取证：把 WaitSessions 从 serve 拿掉，节点行会停在 online（甚至只剩一半写），
// 而进程侧看起来一切正常 —— 重启后该节点再也派不出任务。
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
	go func() { done <- serve(sigCtx, cancel, app, ln) }()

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

func TestServeWaitsForInflightCompensationBeforeClosingDB(t *testing.T) {
	_, cancel, app, dbPath := newServeTestApp(t)
	prevTimeout := shutdownTimeout
	shutdownTimeout = 50 * time.Millisecond
	t.Cleanup(func() { shutdownTimeout = prevTimeout })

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
	go func() { done <- serve(sigCtx, cancel, app, ln) }()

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
