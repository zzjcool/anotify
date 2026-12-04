package store

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/protocol"
)

// TestTaskLogTailRoundTrip 钉「存什么读什么」（#810）：尾段快照是节点档案消失后
// 页面唯一的事实来源，丢字段就等于给用户一份编造的最后几十行。
func TestTaskLogTailRoundTrip(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c := v4Cap(t, db, nsID, "log-tail", 1)
	node := v4Node(t, db, "log-tail-node", 1)
	task := v4Task(t, db, nsID, c, "tr_log_tail", "")
	_, _, attempt := v4Grant(t, db, task.ID, node.ID, "asg-"+task.ID)

	lines := []protocol.LogLine{
		{Sequence: 41, Stream: protocol.LogStreamStdout, Text: "make build", At: "2026-11-30T10:00:00.000000001Z"},
		{Sequence: 42, Stream: protocol.LogStreamStderr, Text: "error: boom", At: "2026-11-30T10:00:01.000000002Z"},
	}
	if err := db.SaveTaskLogTail(ctx, TaskLogTail{
		TaskID: task.ID, Attempt: attempt, NodeID: node.ID,
		Lines: lines, Truncated: true, ByteSize: 4096, StoredAt: 1795721842,
	}); err != nil {
		t.Fatalf("save log tail: %v", err)
	}
	got, err := db.GetTaskLogTail(ctx, task.ID, attempt)
	if err != nil {
		t.Fatalf("get log tail: %v", err)
	}
	if got.NodeID != node.ID || got.Attempt != attempt || got.TaskID != task.ID {
		t.Fatalf("身份字段往返丢了：%+v", got)
	}
	if !got.Truncated || got.ByteSize != 4096 || got.StoredAt != 1795721842 {
		t.Fatalf("快照事实往返丢了：%+v", got)
	}
	if len(got.Lines) != len(lines) {
		t.Fatalf("行数 = %d, want %d", len(got.Lines), len(lines))
	}
	for i := range lines {
		if got.Lines[i] != lines[i] {
			t.Fatalf("第 %d 行往返丢了：%+v != %+v", i, got.Lines[i], lines[i])
		}
	}

	if err := db.SaveTaskLogTail(ctx, TaskLogTail{
		TaskID: task.ID, Attempt: attempt, NodeID: node.ID,
		Lines:    []protocol.LogLine{lines[0], lines[1], {Sequence: 43, Stream: protocol.LogStreamStdout, Text: "ok", At: "2026-11-30T10:00:02Z"}},
		ByteSize: 6144, StoredAt: 1795721900,
	}); err != nil {
		t.Fatalf("overwrite log tail: %v", err)
	}
	got, err = db.GetTaskLogTail(ctx, task.ID, attempt)
	if err != nil {
		t.Fatalf("get log tail after overwrite: %v", err)
	}
	if len(got.Lines) != 3 || got.Lines[2].Text != "ok" || got.Truncated {
		t.Fatalf("覆盖写没有替换旧快照：%+v", got)
	}
}

// TestTaskLogTailRejectsNarrowerSnapshot 钉「窄读不盖完整快照」（#810 review）：
// 页面的 tailLines / sinceSeconds 只回一段窗口，用那几行覆盖 32 KiB 的完整尾段，
// 「节点掉线后还能看到最后几十行」就退化成几行，而 truncated 还在声称完整。
func TestTaskLogTailRejectsNarrowerSnapshot(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c := v4Cap(t, db, nsID, "log-tail-narrow", 1)
	node := v4Node(t, db, "log-tail-narrow-node", 1)
	task := v4Task(t, db, nsID, c, "tr_log_tail_narrow", "")
	_, _, attempt := v4Grant(t, db, task.ID, node.ID, "asg-"+task.ID)

	full := []protocol.LogLine{
		{Sequence: 1, Stream: protocol.LogStreamStdout, Text: "one", At: "2026-11-30T10:00:00Z"},
		{Sequence: 2, Stream: protocol.LogStreamStdout, Text: "two", At: "2026-11-30T10:00:01Z"},
		{Sequence: 3, Stream: protocol.LogStreamStdout, Text: "three", At: "2026-11-30T10:00:02Z"},
	}
	if err := db.SaveTaskLogTail(ctx, TaskLogTail{
		TaskID: task.ID, Attempt: attempt, NodeID: node.ID,
		Lines: full, ByteSize: 4096, StoredAt: 1795721842,
	}); err != nil {
		t.Fatalf("save full log tail: %v", err)
	}

	narrow := []protocol.LogLine{{Sequence: 3, Stream: protocol.LogStreamStdout, Text: "three", At: "2026-11-30T10:00:02Z"}}
	if err := db.SaveTaskLogTail(ctx, TaskLogTail{
		TaskID: task.ID, Attempt: attempt, NodeID: node.ID,
		Lines: narrow, ByteSize: 512, StoredAt: 1795721999,
	}); err != nil {
		t.Fatalf("save narrow log tail: %v", err)
	}
	got, err := db.GetTaskLogTail(ctx, task.ID, attempt)
	if err != nil {
		t.Fatalf("get log tail: %v", err)
	}
	if len(got.Lines) != len(full) || got.ByteSize != 4096 || got.StoredAt != 1795721842 {
		t.Fatalf("几行的窗口读覆盖了完整快照：%+v", got)
	}

	if err := db.SaveTaskLogTail(ctx, TaskLogTail{
		TaskID: task.ID, Attempt: attempt, NodeID: node.ID,
		Lines:    []protocol.LogLine{full[0], full[1], full[2], {Sequence: 4, Stream: protocol.LogStreamStderr, Text: "four", At: "2026-11-30T10:00:03Z"}},
		ByteSize: 5000, StoredAt: 1795722001,
	}); err != nil {
		t.Fatalf("save broader log tail: %v", err)
	}
	got, err = db.GetTaskLogTail(ctx, task.ID, attempt)
	if err != nil {
		t.Fatalf("get log tail after broader: %v", err)
	}
	if len(got.Lines) != 4 || got.StoredAt != 1795722001 {
		t.Fatalf("更完整的快照必须能覆盖：%+v", got)
	}
}

// TestTaskLogTailNarrowIsMeasuredInBytesOnly 钉「窄/宽」只有一个度量（#810 review 5）：
// 三行但字节更少的快照仍然比一行大快照窄——按字节拒绝，不把行数当第二个尺度。
func TestTaskLogTailNarrowIsMeasuredInBytesOnly(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c := v4Cap(t, db, nsID, "log-tail-unit", 1)
	node := v4Node(t, db, "log-tail-unit-node", 1)
	task := v4Task(t, db, nsID, c, "tr_log_tail_unit", "")
	_, _, attempt := v4Grant(t, db, task.ID, node.ID, "asg-"+task.ID)

	oneBig := []protocol.LogLine{{Sequence: 1, Stream: protocol.LogStreamStdout, Text: strings.Repeat("x", 24<<10), At: "2026-11-30T10:00:00Z"}}
	if err := db.SaveTaskLogTail(ctx, TaskLogTail{
		TaskID: task.ID, Attempt: attempt, NodeID: node.ID,
		Lines: oneBig, ByteSize: 24<<10 + 128, StoredAt: 1795721842,
	}); err != nil {
		t.Fatalf("save big log tail: %v", err)
	}

	threeSmall := []protocol.LogLine{
		{Sequence: 1, Stream: protocol.LogStreamStdout, Text: strings.Repeat("a", 800), At: "2026-11-30T10:00:00Z"},
		{Sequence: 2, Stream: protocol.LogStreamStdout, Text: strings.Repeat("b", 800), At: "2026-11-30T10:00:01Z"},
		{Sequence: 3, Stream: protocol.LogStreamStdout, Text: strings.Repeat("c", 800), At: "2026-11-30T10:00:02Z"},
	}
	if err := db.SaveTaskLogTail(ctx, TaskLogTail{
		TaskID: task.ID, Attempt: attempt, NodeID: node.ID,
		Lines: threeSmall, ByteSize: 3 * (800 + 128), StoredAt: 1795721999,
	}); err != nil {
		t.Fatalf("save narrow-by-bytes log tail: %v", err)
	}
	got, err := db.GetTaskLogTail(ctx, task.ID, attempt)
	if err != nil {
		t.Fatalf("get log tail: %v", err)
	}
	if len(got.Lines) != 1 || got.ByteSize != 24<<10+128 {
		t.Fatalf("字节更少的快照覆盖了更大的旧快照：%+v", got.ByteSize)
	}
}

// TestTaskLogTailKeepsStoredAtWhenContentUnchanged 钉 snapshotAt 的语义（#810 review）：
// 内容没变的重写不推进 StoredAt（否则每次打开终态任务都把「快照有多旧」清零）。
func TestTaskLogTailKeepsStoredAtWhenContentUnchanged(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c := v4Cap(t, db, nsID, "log-tail-clock", 1)
	node := v4Node(t, db, "log-tail-clock-node", 1)
	task := v4Task(t, db, nsID, c, "tr_log_tail_clock", "")
	_, _, attempt := v4Grant(t, db, task.ID, node.ID, "asg-"+task.ID)

	lines := []protocol.LogLine{{Sequence: 1, Stream: protocol.LogStreamStdout, Text: "same", At: "2026-11-30T10:00:00Z"}}
	save := func(at int64) {
		t.Helper()
		if err := db.SaveTaskLogTail(ctx, TaskLogTail{
			TaskID: task.ID, Attempt: attempt, NodeID: node.ID, Lines: lines, ByteSize: 128, StoredAt: at,
		}); err != nil {
			t.Fatalf("save log tail: %v", err)
		}
	}

	save(1795721842)
	save(1795721999) // 同一份内容：StoredAt 保持第一次的值
	got, err := db.GetTaskLogTail(ctx, task.ID, attempt)
	if err != nil {
		t.Fatalf("get log tail: %v", err)
	}
	if got.StoredAt != 1795721842 {
		t.Fatalf("内容未变时 StoredAt 漂移到 %d，want 1795721842", got.StoredAt)
	}

	lines = append(lines, protocol.LogLine{Sequence: 2, Stream: protocol.LogStreamStdout, Text: "new", At: "2026-11-30T10:00:01Z"})
	save(1795722000) // 内容变了：推进到这次写入时刻
	got, err = db.GetTaskLogTail(ctx, task.ID, attempt)
	if err != nil {
		t.Fatalf("get log tail: %v", err)
	}
	if got.StoredAt != 1795722000 {
		t.Fatalf("内容变化后 StoredAt = %d，want 1795722000", got.StoredAt)
	}
}

// TestTaskLogTailMissingAndCascade 钉两条「不编造」：没有快照是 ErrNotFound（不是空列表），
// 任务被保留期清掉后快照一起消失（不留孤儿）。
func TestTaskLogTailMissingAndCascade(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c := v4Cap(t, db, nsID, "log-tail-gone", 1)
	node := v4Node(t, db, "log-tail-gone-node", 1)
	task := v4Task(t, db, nsID, c, "tr_log_tail_gone", "")
	_, _, attempt := v4Grant(t, db, task.ID, node.ID, "asg-"+task.ID)

	if _, err := db.GetTaskLogTail(ctx, task.ID, attempt); !errors.Is(err, ErrNotFound) {
		t.Fatalf("没有快照必须回 ErrNotFound，实际 %v", err)
	}
	if err := db.SaveTaskLogTail(ctx, TaskLogTail{
		TaskID: task.ID, Attempt: attempt, NodeID: node.ID,
		Lines: []protocol.LogLine{{Sequence: 1, Stream: protocol.LogStreamStdout, Text: "x", At: "2026-11-30T10:00:00Z"}},
	}); err != nil {
		t.Fatalf("save log tail: %v", err)
	}
	if _, err := db.Exec(`DELETE FROM tasks WHERE id = ?`, task.ID); err != nil {
		t.Fatalf("delete task: %v", err)
	}
	if _, err := db.GetTaskLogTail(ctx, task.ID, attempt); !errors.Is(err, ErrNotFound) {
		t.Fatalf("任务删除后快照必须跟着消失，实际 %v", err)
	}
}
