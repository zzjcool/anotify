package storetest

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/store"
)

func TestGuardReportWithoutHitKeepsCode(t *testing.T) {
	g := NewGuard()
	g.out = &bytes.Buffer{}
	if got := g.Report(0, "hint"); got != 0 {
		t.Fatalf("无命中时 Report 应原样返回退出码，得到 %d", got)
	}
	if got := g.Report(7, "hint"); got != 7 {
		t.Fatalf("无命中时 Report 应原样返回退出码，得到 %d", got)
	}
}

func TestGuardReportWithHitIsRed(t *testing.T) {
	g := NewGuard()
	var out bytes.Buffer
	g.out = &out
	g.hit("CloseForTempDir: InUse=1 dir=/tmp/x（后台写者会在关库后看到 `database is closed`）")
	if got := g.Report(0, "本包期望：夹具先等会话退出"); got != 1 {
		t.Fatalf("有命中时 Report 必须把退出码改红，得到 %d", got)
	}
	for _, want := range []string{"[postclose-guard]", "InUse=1", "本包期望：夹具先等会话退出", "只有调用了 CloseForTempDir 的包才被断言"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("护栏报告缺少 %q：%s", want, out.String())
		}
	}
}

func TestGuardWrapSeesMessageAndAttrs(t *testing.T) {
	inner := &recordingHandler{}
	g := NewGuard()
	g.out = &bytes.Buffer{}
	logger := slog.New(g.Wrap(inner))

	logger.Info("plain", "note", "nothing to see")
	if n, _ := g.snapshot(); n != 0 {
		t.Fatalf("无关日志不该命中，得到 %d 条", n)
	}

	logger.Warn("boom", "error", errors.New("exec: sql: database is closed"))
	logger.Warn("grouped", slog.Group("err", slog.String("cause", "sql: database is closed")))
	logger.Warn("msg carries database is closed")

	n, samples := g.snapshot()
	if n != 3 {
		t.Fatalf("msg / error attr / group 里的三条都应命中，得到 %d 条（样例 %v）", n, samples)
	}
	if len(samples) != maxSamples {
		t.Fatalf("样例上限应为 %d，得到 %d", maxSamples, len(samples))
	}
	if len(inner.records) != 4 {
		t.Fatalf("记录必须原样转发给下层 handler，得到 %d 条", len(inner.records))
	}
}

func TestGuardWrapKeepsGuardingChildLoggers(t *testing.T) {
	inner := &recordingHandler{}
	g := NewGuard()
	g.out = &bytes.Buffer{}
	base := slog.New(g.Wrap(inner))

	base.With("stage", "cleanup").Warn("child", "error", errors.New("sql: database is closed"))
	base.WithGroup("cleanup").Warn("grouped child", "error", errors.New("sql: database is closed"))

	if n, samples := g.snapshot(); n != 2 {
		t.Fatalf("With/WithGroup 建出的子 logger 必须仍在护栏内，得到 %d 条（样例 %v）", n, samples)
	}
	if len(inner.records) != 2 {
		t.Fatalf("子 logger 的记录也必须原样转发，得到 %d 条", len(inner.records))
	}
}

func TestGuardWrapCannotSeePreboundAttrs(t *testing.T) {
	inner := &recordingHandler{}
	g := NewGuard()
	g.out = &bytes.Buffer{}
	slog.New(g.Wrap(inner)).With("error", errors.New("sql: database is closed")).Warn("x")

	if n, samples := g.snapshot(); n != 0 {
		t.Fatalf("已知盲区变了：With 预绑的 attrs 现在能被看到（%d 条，样例 %v）—— 同步包注释与 internal/store/AGENTS.md §5", n, samples)
	}
	if len(inner.records) != 1 {
		t.Fatalf("预绑 attrs 的记录也必须原样转发，得到 %d 条", len(inner.records))
	}
}

func TestGuardWrapRejectsDefaultHandler(t *testing.T) {
	g := NewGuard()
	g.out = &bytes.Buffer{}
	h := g.Wrap(slog.Default().Handler())

	n, samples := g.snapshot()
	if n != 1 {
		t.Fatalf("把当前默认 handler 当 inner 必须上报一次，得到 %d 条", n)
	}
	if !strings.Contains(samples[0], "#258") || !strings.Contains(samples[0], "叶子 handler") {
		t.Fatalf("上报必须写明叶子 handler 与 #258，得到 %q", samples[0])
	}
	if !h.Enabled(context.Background(), slog.LevelWarn) {
		t.Fatalf("拒绝默认 handler 后必须换成可用的叶子 handler，而不是留下不可用的包装")
	}
}

func TestCloseForTempDirCleanDBPasses(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "guard.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	g := NewGuard()
	g.out = &bytes.Buffer{}

	g.CloseForTempDir(t, db, dir)

	if n, samples := g.snapshot(); n != 0 {
		t.Fatalf("干净关库不该上报，得到 %d 条（%v）", n, samples)
	}
	if open := db.Stats().OpenConnections; open != 0 {
		t.Fatalf("关库后连接数应为 0，得到 %d", open)
	}
}

func TestPostCloseGuardHasSingleImplementation(t *testing.T) {
	root := filepath.Join("..", "..", "..", "internal")
	self := filepath.Join(root, "store", "storetest")
	duplicated := []string{
		"func recordHasDBClosed(",
		"func attrHasDBClosed(",
		"func formatRecord(r slog.Record) string",
		"guardHandler{g: g, inner:",
		"dbClosedMarker",
		"dbClosedGuard",
		"reportPostCloseRace(",
		"formatGuardRecord(",
		"closeDBForTempDir(",
	}
	var hits []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if filepath.Base(path) == "node_modules" || path == self {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, symbol := range duplicated {
			if strings.Contains(string(data), symbol) {
				hits = append(hits, path+": "+symbol)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("扫描 internal/ 失败: %v", err)
	}
	if len(hits) > 0 {
		t.Fatalf("护栏只允许有一份实现（本包）；其他包里出现了副本（#945）：\n%s", strings.Join(hits, "\n"))
	}
}

type recordingHandler struct {
	records []slog.Record
}

func (h *recordingHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *recordingHandler) Handle(_ context.Context, r slog.Record) error {
	h.records = append(h.records, r)
	return nil
}

func (h *recordingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }

func (h *recordingHandler) WithGroup(string) slog.Handler { return h }
