package route

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/zzjcool/anotify/internal/artifact"
	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/store"
)

// TestPlanFromEmitKeepsPinnedParentAfterSoftDelete 守住 #803：emit 校验的是**父任务钉住的那一行**
// 的 spec.next，卸载/删除带来的软删只该拦住新的触发解析，不该把已启动任务的 emit 打断成 400。
func TestPlanFromEmitKeepsPinnedParentAfterSoftDelete(t *testing.T) {
	db := testDB(t)
	ns := testNamespace(t, db)
	child := testCapability(t, db, ns.ID, "issue-record", 1, capOpts{})
	parent := testCapability(t, db, ns.ID, "issue-implement", 1, capOpts{Next: []string{"issue-record"}})
	task := testPendingTask(t, db, ns.ID, store.NewEventID(), parent)

	if err := db.DeleteCapability(testCtx(), ns.ID, parent.Name, store.ResourceVersion(parent.ID, parent.ResourceVersion)); err != nil {
		t.Fatalf("软删父能力: %v", err)
	}
	if _, err := db.GetCapabilityByID(testCtx(), ns.ID, parent.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("软删后新解析不得再看到父能力，得到 %v", err)
	}

	plan, err := New(db).PlanFromEmit(testCtx(), task, "issue-record", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("已启动任务的 emit 不得因父能力软删而 400：%v", err)
	}
	if len(plan.Targets) != 1 || plan.Targets[0].State != StateReady || plan.Targets[0].CapabilityID != child.ID {
		t.Fatalf("下游应照钉住的 next 解析成 ready: %+v", plan.Targets)
	}
}

// TestDispatchFailureFallbackSurvivesSoftDeletedParent 守住 #803 的另一半：onFailure 兜底读的是
// 失败任务钉住的能力行，父能力被软删不该让兜底静默消失（trace 断在半路、无人收尾）。
func TestDispatchFailureFallbackSurvivesSoftDeletedParent(t *testing.T) {
	f := newFailureFixture(t, &artifact.Fallback{
		To:     "issue-record",
		Params: map[string]any{"outcome": "abandoned", "findings": "父能力已卸载"},
	})
	task := f.seedFailed(t, protocol.ReasonTimeout)

	if err := f.db.DeleteCapability(testCtx(), f.ns.ID, f.impl.Name, store.ResourceVersion(f.impl.ID, f.impl.ResourceVersion)); err != nil {
		t.Fatalf("软删父能力: %v", err)
	}
	if err := New(f.db).DispatchFailure(testCtx(), task); err != nil {
		t.Fatalf("兜底不得因父能力软删而失败：%v", err)
	}

	tasks := traceTasks(t, f.db, f.ns.ID, task.TraceID)
	if len(tasks) != 2 {
		t.Fatalf("兜底必须仍建出一条下游任务，trace 任务数 %d", len(tasks))
	}
	for _, it := range tasks {
		if it.ID == task.ID {
			continue
		}
		if it.Capability != "issue-record" || it.ParentTaskID == nil || *it.ParentTaskID != task.ID {
			t.Fatalf("兜底下游形状不对：%+v", it)
		}
	}
}
