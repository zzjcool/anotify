package main

import (
	"context"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/server"
)

func newServeTestApp(t *testing.T) (context.Context, context.CancelFunc, *server.App) {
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
	return ctx, cancel, app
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
	ctx, cancel, app := newServeTestApp(t)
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
	ctx, cancel, app := newServeTestApp(t)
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
	appCtx, cancel, app := newServeTestApp(t)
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
