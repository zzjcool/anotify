package store

import (
	"context"
	"reflect"
	"testing"
)

// 一页能力共用一次读，结果必须与逐能力 ObservedForCapability 逐字段相同（#962）：
// 包括「没有最近任务 = 零值」、每任务/每轨迹的上限截断与顺序。
func TestObservedForCapabilitiesMatchesSingle(t *testing.T) {
	ctx := context.Background()
	f := newObservedFixture(t)
	base := Now() - 600
	f.seedRecentTask(t, base)
	f.seedTask(t, NewTaskID(), "trc_other", base-100, TaskFailed)
	f.seedTask(t, NewTaskID(), "trc_other2", base-200, TaskSucceeded)
	for i := 0; i < ObservedEmitLimit+5; i++ {
		f.seedEmit(t, "next", `{"k":1}`, "", base+int64(i))
	}
	for i := 0; i < ObservedPruneLimit+5; i++ {
		f.seedPruneEvent(t, f.traceID, "no_target", "next", "", f.taskID, base+int64(i))
	}
	other := v4Cap(t, f.db, f.nsID, "observed-cap-2", 1)
	f.seedTask(t, NewTaskID(), "trc_second", base-300, TaskSucceeded)

	names := []string{f.capName, other.Name, "no-such-capability"}
	got, err := f.db.ObservedForCapabilities(ctx, f.nsID, names)
	if err != nil {
		t.Fatalf("ObservedForCapabilities: %v", err)
	}
	for _, name := range names {
		want, err := f.db.ObservedForCapability(ctx, f.nsID, name)
		if err != nil {
			t.Fatalf("ObservedForCapability(%s): %v", name, err)
		}
		if !reflect.DeepEqual(got[name], want) {
			t.Fatalf("%s 的批量 observed 与逐能力不一致：\nwant %+v\ngot  %+v", name, want, got[name])
		}
	}
}
