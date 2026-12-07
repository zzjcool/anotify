package store

import (
	"context"
	"reflect"
	"testing"

	"github.com/zzjcool/anotify/internal/protocol"
)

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

func TestObservedForCapabilitiesSharedTrace(t *testing.T) {
	ctx := context.Background()
	f := newObservedFixture(t)
	base := Now() - 600
	f.seedRecentTask(t, base)
	other := v4Cap(t, f.db, f.nsID, "observed-cap-2", 1)
	otherTask := NewTaskID()
	mustExec(t, f.db, `INSERT INTO tasks
		(id, namespace_id, trace_id, capability_id, capability, version, digest, params, phase, created_at)
		VALUES (?, ?, ?, ?, ?, 1, 'sha256:seed', '{}', ?, ?)`,
		otherTask, f.nsID, f.traceID, other.ID, other.Name, TaskSucceeded, base-50)
	f.seedPruneEvent(t, f.traceID, protocol.ReasonNoTarget, "downstream-x", "d", f.taskID, base+1)
	f.seedPruneEvent(t, f.traceID, protocol.ReasonNoTarget, "downstream-y", "d", f.taskID, base+2)
	f.seedPruneEvent(t, f.traceID, protocol.ReasonParamMissing, "downstream-z", "d", otherTask, base+3)

	names := []string{f.capName, other.Name}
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
		if len(want.Pruned) == 0 {
			t.Fatalf("%s 的剪枝事实在夹具里就该非空", name)
		}
	}
}
