package ws

import (
	"context"
	"testing"

	"github.com/zzjcool/anotify/internal/store"
)

func TestDispatchRotatesWindowPastStuckTasks(t *testing.T) {
	e := newEnv(t)
	stuck := e.capability(t, "stuck", "", false, nil)
	live := e.capability(t, "live", "", false, nil)
	conn := e.dial(t)
	e.deployApplied(t, live)
	oldest := e.pendingTask(t, stuck)
	second := e.pendingTask(t, stuck)
	fresh := e.pendingTask(t, live)
	for i, task := range []*store.Task{oldest, second, fresh} {
		if _, err := e.db.Exec(`UPDATE tasks SET created_at = ? WHERE id = ?`, int64(1000+i), task.ID); err != nil {
			t.Fatalf("钉住 created_at: %v", err)
		}
	}

	if n, err := e.hub.DispatchOnce(context.Background(), 2); err != nil || n != 0 {
		t.Fatalf("首窗两条都没有可落地的节点：DispatchOnce = %d, %v", n, err)
	}
	if n, err := e.hub.DispatchOnce(context.Background(), 2); err != nil || n != 1 {
		t.Fatalf("游标必须转到下一窗，第三条可执行任务不得被饿死（#792 ③）：DispatchOnce = %d, %v", n, err)
	}
	dispatch := e.expectDispatch(t, conn, fresh.ID)
	if dispatch.TaskID != fresh.ID {
		t.Fatalf("派出的应是窗口外的 %s，得到 %s", fresh.ID, dispatch.TaskID)
	}
	if got := e.task(t, oldest.ID); got.AssignmentID != "" || got.NodeID != nil {
		t.Fatalf("不可落地任务不该被写候选：%+v", got)
	}
}
