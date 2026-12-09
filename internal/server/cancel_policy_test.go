package server

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/store"
)

func TestCompensationGraceFitsInflightGrace(t *testing.T) {
	if writeGrace > InflightGrace {
		t.Fatalf("writeGrace=%s 大于关停时等在飞请求的 InflightGrace=%s：补偿写会落在 db.Close() 之后（#976）",
			writeGrace, InflightGrace)
	}
}

func TestCompensationContextOutlivesCallerCancel(t *testing.T) {
	db, err := store.Open(t.TempDir() + "/compensation.db")
	if err != nil {
		t.Fatalf("打开测试库: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	parent, cancel := context.WithCancel(context.Background())
	cancel()
	if parent.Err() == nil {
		t.Fatal("前提不成立：父 ctx 没有被取消")
	}

	writeCtx, stop := compensationContext(parent)
	defer stop()

	if err := writeCtx.Err(); err != nil {
		t.Fatalf("补偿 ctx 必须去掉调用方的取消信号，得到 %v", err)
	}
	deadline, ok := writeCtx.Deadline()
	if !ok {
		t.Fatal("补偿 ctx 必须自带 deadline（WithoutCancel 本身不带，无界的写会落在 db.Close() 之后）")
	}
	if d := time.Until(deadline); d <= 0 || d > writeGrace {
		t.Fatalf("补偿写窗口 = %s，want ∈ (0, writeGrace=%s]", d, writeGrace)
	}
	if _, err := db.ExecContext(writeCtx, `CREATE TABLE compensation_probe (note TEXT)`); err != nil {
		t.Fatalf("父 ctx 已取消后补偿写仍必须落库: %v", err)
	}
}

func TestRememberLogTailKeepsNodeIDWhenRequestCanceled(t *testing.T) {
	env := newTaskResEnv(t)
	ctx := context.Background()

	node := &store.Node{
		Name: "log-tail-node", MaxInstances: 2, MaxConcurrency: 2,
		DeclaredNamespaces: []string{env.nsSlug},
	}
	if _, err := env.db.CreateNode(ctx, node); err != nil {
		t.Fatalf("建节点: %v", err)
	}
	taskID := env.insertTask(seededTask{})
	env.insertAttempt(taskID, 1, node.ID, node.Name)
	task, err := env.db.GetTask(ctx, env.ns, taskID)
	if err != nil {
		t.Fatalf("读任务: %v", err)
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	lines := []protocol.LogLine{{
		Sequence: 1, Stream: protocol.LogStreamStdout, Text: "boom", At: "2026-01-01T00:00:00Z",
	}}
	env.api.rememberLogTail(canceled, task, 1, lines, false)

	tail := env.waitLogTail(taskID, 1)
	if tail.NodeID != node.ID {
		t.Fatalf("快照的 node_id = %q，want %q：请求取消后这次补偿读没有活下来（#976）", tail.NodeID, node.ID)
	}
}

func TestArtifactCompensateAbortsTicketWhenRequestCanceled(t *testing.T) {
	e := newArtifactEnv(t)
	in := protocol.ArtifactUploadResponse{
		TaskID: e.task.ID, Attempt: e.attempt, Path: "comp/comp.txt",
		SHA256: artifactSHA([]byte("compensated")), Size: 11,
	}
	ticket, err := e.db.BeginArtifactUpload(e.ctx, e.storeAuth(), in)
	if err != nil {
		t.Fatalf("建 upload ticket: %v", err)
	}
	countTickets := func() int {
		t.Helper()
		var n int
		if err := e.db.QueryRow(`SELECT COUNT(*) FROM task_artifact_uploads WHERE object_id = ?`,
			ticket.ObjectID().String()).Scan(&n); err != nil {
			t.Fatalf("读 ticket 行: %v", err)
		}
		return n
	}
	if got := countTickets(); got != 1 {
		t.Fatalf("ticket 行 = %d，want 1（前提不成立）", got)
	}

	handler := newArtifactUploadHandler(e.db, e.spool, slog.New(slog.NewTextHandler(io.Discard, nil)))
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	handler.compensate(canceled, handler.logger(), uploadLogContext{taskID: e.task.ID},
		[]*store.ArtifactUpload{ticket}, "")

	if got := countTickets(); got != 0 {
		t.Fatalf("ticket 行 = %d，want 0：请求取消后补偿撤旧没有落库（#976）", got)
	}
}

func TestNotifyConfigChangedSurvivesRequestCancel(t *testing.T) {
	f := newNodeConfigNotifyFixture(t)
	_ = f.connect(t)

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	newNodeAPI(f.deps).notifyConfigChanged(canceled, f.node.ID)

	if strings.Contains(f.logs.String(), "api.nodes.config_notify_failed") {
		t.Fatalf("请求取消后 push config.changed 失败（补偿 ctx 没生效），日志：%s", f.logs.String())
	}
}
