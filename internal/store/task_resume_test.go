package store

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/zzjcool/anotify/internal/protocol"
)

// TestTaskResultPreChecksRoundTrip 钉住 #862 的往返：节点上报的 preCheck 事实
// 存在 result_json 里，读回来必须一模一样（中枢据此判定能不能自动续跑）。
func TestTaskResultPreChecksRoundTrip(t *testing.T) {
	ctx := context.Background()
	db, _ := newTestDBFile(t)
	ns, _ := newTestNS(t, db)
	capID := seedRerunCapability(t, db, ns, "pr-check", 1, "sha256:precheck-v1")
	task := &Task{
		NamespaceID: ns, TraceID: NewEventID(), CapabilityID: capID,
		Capability: "pr-check", Version: 1, Digest: "sha256:precheck-v1",
		Params: json.RawMessage(`{"repo":"acme/api"}`), Phase: TaskPending,
	}
	if err := db.CreateTasks(ctx, []*Task{task}); err != nil {
		t.Fatalf("create task: %v", err)
	}
	code := 1
	result := TaskResult{
		Phase: TaskFailed, Reason: protocol.ReasonScriptFailed, Error: "脚本退出码 1",
		PreChecks: []protocol.TaskPreCheck{
			{Name: "pr-still-open", OK: false, ExitCode: &code, Detail: "退出码 1: CLOSED"},
			{Name: "branch-clean", OK: true},
		},
	}
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE tasks SET phase = ?, error = ?, result_json = ? WHERE id = ?`,
		TaskFailed, "脚本退出码 1", string(raw), task.ID); err != nil {
		t.Fatalf("write result: %v", err)
	}
	got, err := db.GetTask(ctx, ns, task.ID)
	if err != nil {
		t.Fatalf("read task: %v", err)
	}
	var decoded TaskResult
	if err := json.Unmarshal(got.ResultJSON, &decoded); err != nil {
		t.Fatalf("result_json 解不出来: %v", err)
	}
	if len(decoded.PreChecks) != 2 || decoded.PreChecks[0].Name != "pr-still-open" ||
		decoded.PreChecks[0].OK || decoded.PreChecks[0].ExitCode == nil ||
		*decoded.PreChecks[0].ExitCode != 1 || decoded.PreChecks[1].Name != "branch-clean" ||
		!decoded.PreChecks[1].OK {
		t.Fatalf("preChecks 没有往返：%+v", decoded.PreChecks)
	}
}

// TestRerunDepthCountsTheChain 钉住自动续跑的次数判据（#862）：深度只数
// rerun_of 链，不受同 trace 其它任务、也不受人手动 rerun 的新 trace 影响。
func TestRerunDepthCountsTheChain(t *testing.T) {
	ctx := context.Background()
	db, _ := newTestDBFile(t)
	ns, _ := newTestNS(t, db)
	capID := seedRerunCapability(t, db, ns, "pr-check", 1, "sha256:depth-v1")

	newTask := func(traceID, rerunOf string) *Task {
		t.Helper()
		task := &Task{
			NamespaceID: ns, TraceID: traceID, CapabilityID: capID,
			Capability: "pr-check", Version: 1, Digest: "sha256:depth-v1",
			Params: json.RawMessage(`{}`), Phase: TaskPending, RerunOf: rerunOf,
		}
		if err := db.CreateTasks(ctx, []*Task{task}); err != nil {
			t.Fatalf("create task: %v", err)
		}
		return task
	}
	trace := NewEventID()
	root := newTask(trace, "")
	if depth, err := db.RerunDepth(ctx, ns, root.ID); err != nil || depth != 0 {
		t.Fatalf("原任务深度必须是 0，实际 %d（%v）", depth, err)
	}
	first := newTask(trace, root.ID)
	second := newTask(trace, first.ID)
	if depth, err := db.RerunDepth(ctx, ns, second.ID); err != nil || depth != 2 {
		t.Fatalf("第二次续跑深度必须是 2，实际 %d（%v）", depth, err)
	}
	// 同 trace 的兄弟任务不参与计数。
	newTask(trace, root.ID)
	if depth, err := db.RerunDepth(ctx, ns, second.ID); err != nil || depth != 2 {
		t.Fatalf("兄弟任务不该改变深度，实际 %d（%v）", depth, err)
	}
}
