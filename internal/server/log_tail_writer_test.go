package server

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/store"
)

func newTailWriterForTest(t *testing.T) (*logTailWriter, *bytes.Buffer) {
	t.Helper()
	db, err := store.Open(t.TempDir() + "/log-tail.db")
	if err != nil {
		t.Fatalf("打开测试库: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var buf bytes.Buffer
	return newLogTailWriter(db, slog.New(slog.NewTextHandler(&buf, nil))), &buf
}

func tailFor(attempt int) store.TaskLogTail {
	return store.TaskLogTail{
		TaskID: "task-tail", Attempt: attempt,
		Lines: []protocol.LogLine{{
			Sequence: 1, Stream: protocol.LogStreamStdout, Text: "hello", At: "2026-01-01T00:00:00Z",
		}},
	}
}

func TestLogTailWriterEvictsOldestWithCountedWarn(t *testing.T) {
	w, buf := newTailWriterForTest(t)
	for i := 1; i <= maxLogTailQueue+1; i++ {
		w.Submit(tailFor(i))
	}
	oldest, ok := w.next()
	if !ok {
		t.Fatal("满表挤掉一条之后仍有条目")
	}
	if oldest.Attempt != 2 {
		t.Fatalf("满了必须挤掉最旧的一条（attempt=1），得到 attempt=%d", oldest.Attempt)
	}
	out := buf.String()
	if !strings.Contains(out, "event=inflight.evicted") {
		t.Fatalf("挤掉最旧必须打 WARN（#952：静默丢行没有观测信号）：%s", out)
	}
	if !strings.Contains(out, "evicted_total=1") {
		t.Fatalf("WARN 必须带累计计数：%s", out)
	}
	if !strings.Contains(out, "max=256") {
		t.Fatalf("WARN 必须带上限：%s", out)
	}
}

func TestLogTailWriterReSubmitSameKeyKeepsSingleEntry(t *testing.T) {
	w, _ := newTailWriterForTest(t)
	first := tailFor(1)
	w.Submit(first)
	second := first
	second.ByteSize = 42
	w.Submit(second)
	if w.tails.Len() != 1 {
		t.Fatalf("同一 (task, attempt) 只应排队一条：Len = %d", w.tails.Len())
	}
	got, ok := w.next()
	if !ok || got.ByteSize != 42 {
		t.Fatalf("同键重提必须原地替换：%+v ok=%t", got, ok)
	}
	if _, ok := w.next(); ok {
		t.Fatal("只剩一条")
	}
}
