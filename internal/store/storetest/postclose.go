// Package storetest 是跨包复用的 store 测试底座：关库收尾断言与 postclose 护栏（#259 / #945）。
package storetest

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/store"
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

func (g *Guard) Hit(sample string) {
	g.count.Add(1)
	g.mu.Lock()
	if len(g.samples) < maxSamples {
		g.samples = append(g.samples, sample)
	}
	g.mu.Unlock()
}

func (g *Guard) Snapshot() (int64, []string) {
	g.mu.Lock()
	samples := append([]string(nil), g.samples...)
	g.mu.Unlock()
	return g.count.Load(), samples
}

func (g *Guard) Wrap(inner slog.Handler) slog.Handler {
	return guardHandler{g: g, inner: inner}
}

func (g *Guard) Report(code int, hint string) int {
	n, samples := g.Snapshot()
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
	fmt.Fprintf(out, "[postclose-guard] 收尾判据：关库前 InUse==0 · 关库后 OpenConnections==0 · 目录里无 *.db-wal|*.db-shm\n")
	fmt.Fprintf(out, "[postclose-guard] 本包期望：%s\n\n", hint)
	return 1
}

func (g *Guard) CloseForTempDir(t *testing.T, db *store.DB, dir string) {
	t.Helper()
	defer func() { _ = db.Close() }()

	if inUse := db.Stats().InUse; inUse != 0 {
		g.Hit(fmt.Sprintf("CloseForTempDir: InUse=%d dir=%s（后台写者会在关库后看到 `%s`）", inUse, dir, marker))
		t.Fatalf("收尾竞态：%d 条 DB 连接仍被 goroutine 持有（cleanup 必须等所有会话退出后再关库）", inUse)
	}

	if err := db.Close(); err != nil {
		t.Fatalf("收尾竞态：db.Close 失败（有 goroutine 在关库窗口里用库？）: %v", err)
	}

	if open := db.Stats().OpenConnections; open != 0 {
		g.Hit(fmt.Sprintf("CloseForTempDir: OpenConnections=%d dir=%s（Close 只关空闲连接）", open, dir))
		t.Fatalf("收尾竞态：db.Close 后仍有 %d 条连接未关（并发写者只会看到 `%s`）", open, marker)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读临时目录 %s: %v", dir, err)
	}
	for _, e := range entries {
		name := e.Name()
		if strings.HasSuffix(name, ".db-wal") || strings.HasSuffix(name, ".db-shm") {
			g.Hit(fmt.Sprintf("CloseForTempDir: 残留 WAL=%s dir=%s（有连接在 RemoveAll 期间重建文件，写者只会看到 `%s`）", name, dir, marker))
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
		h.g.Hit(formatRecord(r))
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
	fmt.Fprintf(&b, "%s %s %q", r.Time.Format(time.RFC3339Nano), r.Level, r.Message)
	r.Attrs(func(a slog.Attr) bool {
		fmt.Fprintf(&b, " %s=%v", a.Key, a.Value.Resolve())
		return true
	})
	return b.String()
}
