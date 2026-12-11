// Anotify 服务端单二进制入口。
//
// 路径分离：
//
//	/v1/*     动态 API（no-store），含 /v1/auth/*、/v1/keys、/v1/namespaces/*、/v1/node/stream
//	/*        静态资源（CDN 缓存分级：哈希文件 immutable，入口短缓存+ETag）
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
	"os/signal"
	"syscall"
	"time"

	"github.com/zzjcool/anotify/internal/logging"
	"github.com/zzjcool/anotify/internal/server"
	"github.com/zzjcool/anotify/internal/sourcespec"
	"github.com/zzjcool/anotify/internal/version"
)

const shutdownTimeout = 20 * time.Second

func usage(w io.Writer) {
	fmt.Fprintln(w, "Usage: anotify")
	fmt.Fprintln(w, "  anotify            起服务（配置全部来自环境变量，见 README「环境变量」）")
	fmt.Fprintln(w, "  anotify --version  打印版本：anotify <version>+<commit> (<builtAt>)")
	fmt.Fprintln(w, "  anotify -h         本帮助")
	fmt.Fprintln(w, "  anotify db|spool <sub>  离线运维：备份自检、缩容、孤儿字节（见 docs/backup-restore.md）")
}

func versionLine() string {
	built := version.BuiltAt
	if built == "" {
		built = "unknown"
	}
	return fmt.Sprintf("anotify %s (%s)", version.String(), built)
}

// newAppContext 不能以信号 ctx 为父：SIGTERM 须先 Shutdown 再 cancel 后台循环（#806）。
func newAppContext() (context.Context, context.CancelFunc) {
	return context.WithCancel(context.Background())
}

func startPprof(cfg server.Config) (io.Closer, string) {
	if !cfg.Pprof {
		return nil, ""
	}
	ln, err := net.Listen("tcp", cfg.PprofAddr)
	if err != nil {
		slog.Error("pprof 监听失败（业务服务继续运行）",
			"event", "server.pprof.listen_failed",
			"component", "pprof",
			"addr", cfg.PprofAddr,
			"error", err.Error(),
		)
		return nil, ""
	}
	srv := &http.Server{Handler: server.NewPprofMux(), ReadHeaderTimeout: 10 * time.Second}
	go func() { // goroutine-owner: startPprof(ln 关闭 / ctx)
		if serr := srv.Serve(ln); serr != nil && !errors.Is(serr, http.ErrServerClosed) {
			slog.Error("pprof 监听退出（业务服务继续运行）",
				"event", "server.pprof.serve_failed",
				"addr", ln.Addr().String(),
				"error", serr.Error(),
			)
		}
	}()
	slog.Warn("pprof 已开启（性能评估用，独立监听）",
		"event", "server.pprof.enabled",
		"addr", ln.Addr().String(),
	)
	return srv, ln.Addr().String()
}

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "--version", "-version":
			fmt.Println(versionLine())
			return
		case "-h", "--help", "help":
			usage(os.Stdout)
			return
		case "db", "spool":
			os.Exit(runMaintenance(os.Stdout, os.Stderr, os.Args[1:]))
		}
	}

	cfg := server.FromEnv()

	logging.Init(cfg.LogLevel, cfg.LogFormat)

	if err := cfg.Validate(); err != nil {
		slog.Error("配置非法，拒绝启动",
			"event", "config.invalid",
			"error", err.Error(),
		)
		os.Exit(1)
	}

	// poll 源的回环逃生口（#620）：判据在 sourcespec，写入期与运行期共用同一份，
	// 所以必须在装配任何源之前落定。
	sourcespec.SetPollAllowPrivateTargets(cfg.PollAllowPrivate)
	if cfg.PollAllowPrivate {
		slog.Warn("poll 源的回环逃生口已开启（只放开 http + 127.0.0.0/8 / ::1；https 与其它私网段仍然拒）",
			"event", "server.poll.allow_private",
			"note", "ANOTIFY_POLL_ALLOW_PRIVATE 只给测试部署用：开着它，任何登录用户都能让中枢去请求它自己监听的端口",
		)
	}

	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := newAppContext()
	defer cancel()

	if closer, _ := startPprof(cfg); closer != nil {
		defer closer.Close()
	}

	ln, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		slog.Error("server listen failed",
			"event", "server.fatal",
			"error", err.Error(),
		)
		os.Exit(1)
	}

	app := server.NewApp(ctx, cfg)

	slog.Info("server started",
		"event", "server.start",
		"addr", ln.Addr().String(),
		"static_dir", cfg.StaticDir,
		"cdn_prefix", cfg.CDNPrefix,
		"log_level", cfg.LogLevel,
		"log_format", cfg.LogFormat,
		"version", version.String(),
	)
	if err := serve(sigCtx, cancel, app, ln, shutdownTimeout); err != nil {
		slog.Error("server stopped on error",
			"event", "server.fatal",
			"error", err.Error(),
		)
		os.Exit(1)
	}
}

// serve 按契约收尾（#259 / #340 / #948 / #976）：Shutdown → WaitSessions → cancel → WaitInflight → WaitBackground → db.Close。
func serve(sigCtx context.Context, cancel context.CancelFunc, app *server.App, ln net.Listener, shutdownBudget time.Duration) error {
	srv := server.NewHTTPServer(ln.Addr().String(), app.Handler)
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }() // goroutine-owner: serve(serveErr select)

	var runErr error
	select {
	case err := <-serveErr:
		if !errors.Is(err, http.ErrServerClosed) {
			runErr = err
		}
	case <-sigCtx.Done():
	}

	slog.Info("server stopping",
		"event", "server.shutdown.begin",
		"addr", srv.Addr,
	)
	deadline := time.Now().Add(shutdownBudget)
	shutdownCtx, shutdownCancel := context.WithDeadline(context.Background(), deadline)
	shutdownErr := srv.Shutdown(shutdownCtx)
	shutdownCancel()
	if shutdownErr != nil {
		slog.Warn("in-flight requests still running after shutdown timeout; closing anyway",
			"event", "server.shutdown.timeout",
			"addr", srv.Addr,
			"error", shutdownErr.Error(),
		)
	}

	// Shutdown 关的是入口，被 hijack 的节点 WS 会话它不等（httptest/生产都一样），
	// 而 detach 的 MarkNodeOffline / MarkInstancesDead 是写在会话 goroutine 里的（#948）。
	// 与 Shutdown 共用一个 deadline：两段各给满 shutdownTimeout 会把停机预算翻倍，
	// k8s 的 terminationGracePeriodSeconds 会先 SIGKILL（#948 review）。
	sessionsCtx, sessionsCancel := context.WithDeadline(context.Background(), deadline)
	if waitErr := app.WaitSessions(sessionsCtx); waitErr != nil {
		slog.Warn("node sessions still running after shutdown timeout; closing anyway",
			"event", "server.shutdown.sessions_pending",
			"addr", srv.Addr,
			"error", waitErr.Error(),
		)
	}
	sessionsCancel()

	cancel()
	if left := app.WaitInflight(server.InflightGrace); len(left) > 0 {
		slog.Warn("in-flight requests still running after grace; closing anyway",
			"event", "server.shutdown.inflight_pending",
			"addr", srv.Addr,
			"count", len(left),
			"request_ids", left,
		)
	}
	app.WaitBackground()
	if inUse := app.DB.Stats().InUse; inUse > 0 {
		slog.Warn("database connections still in use; closing anyway",
			"event", "server.shutdown.db_in_use",
			"addr", srv.Addr,
			"in_use", inUse,
			"request_ids", app.InflightRequestIDs(),
		)
	}
	if closeErr := app.DB.Close(); closeErr != nil {
		slog.Warn("database close failed",
			"event", "server.shutdown.db_close_failed",
			"error", closeErr.Error(),
		)
	}
	slog.Info("server stopped",
		"event", "server.shutdown.done",
		"addr", srv.Addr,
	)
	return runErr
}
