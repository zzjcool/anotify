package resultstore

import (
	"os"
	"testing"
	"time"

	"github.com/zzjcool/anotify/cmd/anode/internal/clock"
	"github.com/zzjcool/anotify/internal/protocol"
)

func TestReadLogsSinceSecondsUsesStoreClockWhenQueryNowIsZero(t *testing.T) {
	start := time.Date(2026, 11, 10, 10, 0, 0, 0, time.UTC)
	b := newArchive(t, "since-clock", 1, steppingClock(start, time.Second))
	for _, text := range []string{"a\n", "b\n", "c\n"} {
		if _, err := b.rec2.Writer(protocol.LogStreamStdout).Write([]byte(text)); err != nil {
			t.Fatalf("写索引: %v", err)
		}
	}
	b.close()

	b.rec.store.Clock = clock.NewFake(start.Add(1500 * time.Millisecond))
	arch := readArchive(t, b.rec, LogQuery{SinceSeconds: 1})
	if arch.Partial || arch.Omitted {
		t.Fatalf("正常时间窗不应截断：%+v", arch)
	}
	if len(arch.Lines) != 2 || arch.Lines[0].Text != "b" || arch.Lines[1].Text != "c" {
		t.Fatalf("LogQuery.Now 为零时必须用 Store 的注入时钟算阈值（只留 start+0.5s 之后的 b/c），实得 %+v", arch.Lines)
	}
}

func TestStoreClockStampsMetaAndTTLBoundary(t *testing.T) {
	s := newStore(t)
	start := time.Now().UTC().Add(24 * time.Hour)
	fake := clock.NewFake(start)
	s.Clock = fake

	running, err := s.Begin(Record{TaskID: "running", Node: "node-a", Attempt: 1, Capability: "echo",
		Digest: "sha256:aa", TTL: 60, Phase: "running", Manifest: []Manifest{}})
	if err != nil {
		t.Fatalf("Begin(running): %v", err)
	}
	if got := running.Record().CreatedAt; !got.Equal(start) {
		t.Fatalf("CreatedAt 必须来自注入时钟：%s，期望 %s", got, start)
	}
	reaped, err := s.Begin(Record{TaskID: "reaped", Node: "node-a", Attempt: 1, Capability: "echo",
		Digest: "sha256:aa", TTL: 60, Phase: "running", Manifest: []Manifest{}})
	if err != nil {
		t.Fatalf("Begin(reaped): %v", err)
	}

	fake.Advance(10 * time.Minute)
	reapedAt := fake.Now()
	if err := s.MarkReaped("reaped", 1, true); err != nil {
		t.Fatalf("MarkReaped: %v", err)
	}
	rec, err := readMeta(reaped.Dir())
	if err != nil {
		t.Fatalf("readMeta: %v", err)
	}
	if rec.Phase != "failed" || !rec.Reaped {
		t.Fatalf("MarkReaped(true) 必须把 running 收成 failed/reaped：%+v", rec)
	}
	if !rec.FinishedAt.Equal(reapedAt) {
		t.Fatalf("FinishedAt 必须来自注入时钟：%s，期望 %s", rec.FinishedAt, reapedAt)
	}

	runningTTLEnd := start.Add(60 * time.Second)
	removed, errs := s.Collect(runningTTLEnd.Add(-time.Nanosecond), nil)
	if len(removed) != 0 || len(errs) != 0 {
		t.Fatalf("TTL 未到不得回收：removed=%v errs=%v", removed, errs)
	}
	if _, err := os.Stat(running.Dir()); err != nil {
		t.Fatalf("TTL 未到时 running 目录必须还在：%v", err)
	}

	removed, errs = s.Collect(runningTTLEnd, nil)
	if len(errs) != 0 {
		t.Fatalf("Collect 错误: %v", errs)
	}
	if len(removed) != 1 {
		t.Fatalf("恰好到达 TTL 的 running 档案必须被回收：removed=%v", removed)
	}
	if _, err := os.Stat(reaped.Dir()); err != nil {
		t.Fatalf("reaped 档案按 FinishedAt 计时，此刻必须还在：%v", err)
	}

	reapedTTLEnd := reapedAt.Add(60 * time.Second)
	removed, errs = s.Collect(reapedTTLEnd.Add(-time.Nanosecond), nil)
	if len(removed) != 0 || len(errs) != 0 {
		t.Fatalf("reaped 档案 TTL 未到不得回收：removed=%v errs=%v", removed, errs)
	}
	removed, errs = s.Collect(reapedTTLEnd, nil)
	if len(errs) != 0 {
		t.Fatalf("Collect 错误: %v", errs)
	}
	if len(removed) != 1 {
		t.Fatalf("reaped 档案恰好到达 TTL 时必须被回收：removed=%v", removed)
	}
	if _, err := os.Stat(reaped.Dir()); !os.IsNotExist(err) {
		t.Fatalf("reaped 目录应已删除：%v", err)
	}
}
