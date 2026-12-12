// Package storetest 是跨包复用的 store 测试底座：关库收尾断言与 postclose 护栏（#259 / #945）；Wrap 的 inner 必须是叶子 handler —— 回指 slog.Default()/prev.Handler() 会经 log 包的 log→slog 桥绕回本包装、抢同一把不可重入的 log.Logger.mu 而永久死锁（#258），logger.With(...) 预绑的 attrs 进不了本包装（已知盲区）。
package storetest

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/zzjcool/anotify/internal/store"
	"github.com/zzjcool/anotify/internal/timefmt"
)

const (
	marker     = "database is closed"
	maxSamples = 2
)

type Guard struct {
	count atomic.Int64

	mu      sync.Mutex
	samples []string
	out     io.Writer
}

func NewGuard() *Guard { return &Guard{out: os.Stderr} }

func (g *Guard) hit(sample string) {
	g.count.Add(1)
	g.mu.Lock()
	if len(g.samples) < maxSamples {
		g.samples = append(g.samples, sample)
	}
	g.mu.Unlock()
}

func (g *Guard) snapshot() (int64, []string) {
	g.mu.Lock()
	samples := append([]string(nil), g.samples...)
	g.mu.Unlock()
	return g.count.Load(), samples
}

func (g *Guard) Wrap(inner slog.Handler) slog.Handler {
	if isDefaultHandler(inner) {
		g.hit("Wrap: inner 是当前 slog 默认 handler（#258）—— 它经 log→slog 桥绕回本包装并抢同一把不可重入的 log.Logger.mu ⇒ 任何一条日志永久死锁；改用叶子 handler：slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})")
		inner = slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})
	}
	return guardHandler{g: g, inner: inner}
}

func isDefaultHandler(h slog.Handler) bool {
	a, b := reflect.ValueOf(h), reflect.ValueOf(slog.Default().Handler())
	return a.Kind() == reflect.Pointer && b.Kind() == reflect.Pointer && a.Type() == b.Type() && a.Pointer() == b.Pointer()
}

func (g *Guard) Report(code int, hint string) int {
	n, samples := g.snapshot()
	if n == 0 {
		return code
	}
	out := g.out
	if out == nil {
		out = os.Stderr
	}
	fmt.Fprintf(out, "\n[postclose-guard] 捕获 %d 条证据（含 %q 的日志，或收尾判据命中）：关库之后仍有 DB 使用者（#259 竞态回归）\n", n, marker)
	for i, s := range samples {
		fmt.Fprintf(out, "[postclose-guard] 样例 %d: %s\n", i+1, s)
	}
	fmt.Fprintf(out, "[postclose-guard] 收尾判据（只有调用了 CloseForTempDir 的包才被断言）：关库前 InUse==0 · 关库后 OpenConnections==0 · 目录里无 *.db-wal|*.db-shm\n")
	fmt.Fprintf(out, "[postclose-guard] 本包期望：%s\n\n", hint)
	return 1
}

func (g *Guard) CloseForTempDir(t *testing.T, db *store.DB, dir string) {
	t.Helper()
	defer func() { _ = db.Close() }()

	if inUse := db.Stats().InUse; inUse != 0 {
		g.hit(fmt.Sprintf("CloseForTempDir: InUse=%d dir=%s（后台写者会在关库后看到 `%s`）", inUse, dir, marker))
		t.Fatalf("收尾竞态：%d 条 DB 连接仍被 goroutine 持有（cleanup 必须等所有会话退出后再关库）", inUse)
	}

	if err := db.Close(); err != nil {
		t.Fatalf("收尾竞态：db.Close 失败（有 goroutine 在关库窗口里用库？）: %v", err)
	}

	if open := db.Stats().OpenConnections; open != 0 {
		g.hit(fmt.Sprintf("CloseForTempDir: OpenConnections=%d dir=%s（Close 只关空闲连接）", open, dir))
		t.Fatalf("收尾竞态：db.Close 后仍有 %d 条连接未关（并发写者只会看到 `%s`）", open, marker)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读临时目录 %s: %v", dir, err)
	}
	for _, e := range entries {
		name := e.Name()
		if strings.HasSuffix(name, ".db-wal") || strings.HasSuffix(name, ".db-shm") {
			g.hit(fmt.Sprintf("CloseForTempDir: 残留 WAL=%s dir=%s（有连接在 RemoveAll 期间重建文件，写者只会看到 `%s`）", name, dir, marker))
			t.Fatalf("收尾竞态：db.Close 后仍残留 WAL 文件 %s（并发写者只会看到 `%s`）", name, marker)
		}
	}
}

type guardHandler struct {
	g     *Guard
	inner slog.Handler
}

func (h guardHandler) Enabled(ctx context.Context, l slog.Level) bool { return h.inner.Enabled(ctx, l) }

func (h guardHandler) Handle(ctx context.Context, r slog.Record) error {
	if recordHasDBClosed(r) {
		h.g.hit(formatRecord(r))
	}
	return h.inner.Handle(ctx, r)
}

func (h guardHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return guardHandler{g: h.g, inner: h.inner.WithAttrs(attrs)}
}

func (h guardHandler) WithGroup(name string) slog.Handler {
	return guardHandler{g: h.g, inner: h.inner.WithGroup(name)}
}

func recordHasDBClosed(r slog.Record) bool {
	if strings.Contains(r.Message, marker) {
		return true
	}
	found := false
	r.Attrs(func(a slog.Attr) bool {
		if attrHasDBClosed(a) {
			found = true
			return false
		}
		return true
	})
	return found
}

func attrHasDBClosed(a slog.Attr) bool {
	v := a.Value.Resolve()
	switch v.Kind() {
	case slog.KindString:
		return strings.Contains(v.String(), marker)
	case slog.KindAny:
		if err, ok := v.Any().(error); ok {
			return err != nil && strings.Contains(err.Error(), marker)
		}
		return strings.Contains(fmt.Sprint(v.Any()), marker)
	case slog.KindGroup:
		for _, ga := range v.Group() {
			if attrHasDBClosed(ga) {
				return true
			}
		}
	}
	return false
}

func formatRecord(r slog.Record) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s %q", timefmt.Nano(r.Time), r.Level, r.Message)
	r.Attrs(func(a slog.Attr) bool {
		fmt.Fprintf(&b, " %s=%v", a.Key, a.Value.Resolve())
		return true
	})
	return b.String()
}
