package main

import (
	"context"
	"net"
	"net/http"
	"path/filepath"
	"strings"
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
// 所以不需要任何「等就绪」的 sleep。
func TestServeShutsDownInContractOrder(t *testing.T) {
	ctx, cancel, app := newServeTestApp(t)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()

	done := make(chan error, 1)
	go func() { done <- serve(ctx, cancel, app, ln) }()

	resp, err := (&http.Client{Timeout: 5 * time.Second}).Get("http://" + addr + "/health")
	if err != nil {
		t.Fatalf("请求 /health 失败（serve 没在服务）：%v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /health = %d，want 200", resp.StatusCode)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve 在 ctx 取消后返回 %v，want nil（ErrServerClosed 是正常收尾）", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ctx 取消后 serve 没有返回")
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

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ln.Close() // srv.Serve 立刻拿到 use of closed network connection

	done := make(chan error, 1)
	go func() { done <- serve(ctx, cancel, app, ln) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("入口已关闭时 serve 应返回错误（活的 ctx 下也不能把失败吞成正常收尾）")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve 没有返回：入口出错时它没有 cancel 后台循环")
	}

	var n int
	if err := app.DB.QueryRow(`SELECT 1`).Scan(&n); err == nil || !strings.Contains(err.Error(), "database is closed") {
		t.Fatalf("serve 返回后库仍可用（err=%v）：失败收尾没有关库", err)
	}
}
