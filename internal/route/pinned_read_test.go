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

// TestPlanFromEmitFailsClosedWhenPinnedRowUnreadable 守住 #803 的拒绝面：钉住读法能读到软删的行，
// 但真的读不到时必须 fail closed 成 400 —— 把「读不到声明」当成「没有声明」就是静默放过一个越权触发。
// 造「读不到」用 FK 只钉全局 UID 这个口子：「任务钉着另一个命名空间的行」是这条读法唯一能造出来的现实形态。
func TestPlanFromEmitFailsClosedWhenPinnedRowUnreadable(t *testing.T) {
	db := testDB(t)
	ns := testNamespace(t, db)
	other, err := db.CreateNamespace(testCtx(), "other", "Other")
	if err != nil {
		t.Fatalf("建另一个命名空间: %v", err)
	}
	foreign := testCapability(t, db, other.ID, "issue-implement", 1, capOpts{Next: []string{"issue-record"}})
	task := testPendingTask(t, db, ns.ID, store.NewEventID(), foreign)

	if _, err := New(db).PlanFromEmit(testCtx(), task, "issue-record", json.RawMessage(`{}`)); !errors.Is(err, ErrNotDeclared) {
		t.Fatalf("钉住行读不到时必须 fail closed 成 ErrNotDeclared，得到 %v", err)
	}
}

// TestDispatchFailureSkipsFallbackWhenPinnedRowUnreadable 守住 #803 的兜底面：读不到钉住的行时
// 兜底静默跳过，失败事实仍要落账——把读不到当成可重试错误只会让 trace 卡在半路。
func TestDispatchFailureSkipsFallbackWhenPinnedRowUnreadable(t *testing.T) {
	f := newFailureFixture(t, &artifact.Fallback{
		To:     "issue-record",
		Params: map[string]any{"outcome": "abandoned", "findings": "父能力行不在了"},
	})
	task := f.seedFailed(t, protocol.ReasonTimeout)
	other, err := f.db.CreateNamespace(testCtx(), "other", "Other")
	if err != nil {
		t.Fatalf("建另一个命名空间: %v", err)
	}
	foreign := testCapability(t, f.db, other.ID, "issue-implement-other", 1, capOpts{})
	if _, err := f.db.Exec(`UPDATE tasks SET capability_id = ? WHERE id = ?`, foreign.ID, task.ID); err != nil {
		t.Fatalf("把任务指向另一个命名空间的行: %v", err)
	}

	if err := New(f.db).DispatchFailure(testCtx(), mustTask(t, f.db, task.ID)); err != nil {
		t.Fatalf("读不到钉住行时兜底必须静默跳过，得到 %v", err)
	}
	if tasks := traceTasks(t, f.db, f.ns.ID, task.TraceID); len(tasks) != 1 {
		t.Fatalf("跳过兜底不得建出下游任务，trace 任务数 %d", len(tasks))
	}
	if events := traceEventTypes(t, f.db, f.ns.ID, task.TraceID); events[protocol.ReasonTaskFailed] != 1 {
		t.Fatalf("兜底跳过不影响失败事实落账: %v", events)
	}
}
