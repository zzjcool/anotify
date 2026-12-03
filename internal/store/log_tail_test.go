package store

import (
	"context"
	"errors"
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
		Lines: []protocol.LogLine{lines[1]}, ByteSize: 2048, StoredAt: 1795721900,
	}); err != nil {
		t.Fatalf("overwrite log tail: %v", err)
	}
	got, err = db.GetTaskLogTail(ctx, task.ID, attempt)
	if err != nil {
		t.Fatalf("get log tail after overwrite: %v", err)
	}
	if len(got.Lines) != 1 || got.Lines[0] != lines[1] || got.Truncated {
		t.Fatalf("覆盖写没有替换旧快照：%+v", got)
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
