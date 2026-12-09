package store

import (
	"context"
	"errors"
	"testing"
)

func TestNodeMaxInstances(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	small := &Node{Name: "small", MaxInstances: 2, Status: NodeStatusOnline}
	if _, err := db.CreateNode(ctx, small); err != nil {
		t.Fatalf("create node: %v", err)
	}
	if _, err := db.UpsertInstances(ctx, small.ID, []InstanceSpec{{Slot: 0}, {Slot: 1}, {Slot: 2}}); !errors.Is(err, ErrTooManyInstances) {
		t.Fatalf("超硬顶应 ErrTooManyInstances, got %v", err)
	}
	got, err := db.UpsertInstances(ctx, small.ID, []InstanceSpec{{Slot: 0}, {Slot: 1}})
	if err != nil {
		t.Fatalf("申报 2 个应通过: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("应有 2 个实例, got %d", len(got))
	}
	if _, err := db.UpsertInstances(ctx, small.ID, []InstanceSpec{{Slot: 0}, {Slot: 0}}); err == nil {
		t.Fatal("重复 slot 应被拒")
	}
	if _, err := db.UpsertInstances(ctx, small.ID, []InstanceSpec{{Slot: -1}}); err == nil {
		t.Fatal("负数 slot 应被拒")
	}
}

func TestNodeInstancesUpsertAndShrink(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	n, _ := mkNode(t, db, "scale")
	if err := db.UpdateNodeStatus(ctx, n.ID, NodeStatusOnline); err != nil {
		t.Fatalf("status: %v", err)
	}

	if _, err := db.UpsertInstances(ctx, n.ID, []InstanceSpec{{Slot: 0}, {Slot: 1}, {Slot: 2}}); err != nil {
		t.Fatalf("upsert 3: %v", err)
	}
	got, err := db.ListInstances(ctx, n.ID)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("应有 3 个槽, got %d", len(got))
	}
	for _, in := range got {
		if !in.Alive || in.BusyTask != nil {
			t.Fatalf("新申报的槽应 alive 且空闲: %+v", in)
		}
	}

	if _, err := db.UpsertInstances(ctx, n.ID, []InstanceSpec{{Slot: 0}}); err != nil {
		t.Fatalf("upsert 1: %v", err)
	}
	got, err = db.ListInstances(ctx, n.ID)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(got) != 1 || got[0].Slot != 0 || !got[0].Alive {
		t.Fatalf("缩容后应只剩 slot 0: %+v", got)
	}
}

func TestUpsertInstancesKeepsBusyTask(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	n, _ := mkNode(t, db, "busy-keep")
	if err := db.UpdateNodeStatus(ctx, n.ID, NodeStatusOnline); err != nil {
		t.Fatalf("status: %v", err)
	}
	if _, err := db.UpsertInstances(ctx, n.ID, []InstanceSpec{{Slot: 0}, {Slot: 1}}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if _, err := db.LeaseSlot(ctx, n.ID, "tsk_busy", 1, "lease_busy", 1); err != nil {
		t.Fatalf("lease slot 1: %v", err)
	}

	got, err := db.UpsertInstances(ctx, n.ID, []InstanceSpec{{Slot: 0}})
	if err != nil {
		t.Fatalf("upsert shrink: %v", err)
	}
	busy := 0
	for _, in := range got {
		if in.BusyTask != nil && *in.BusyTask == "tsk_busy" {
			busy++
		}
	}
	if busy != 1 {
		t.Fatalf("忙槽必须保留, got %+v", got)
	}
}

func TestLeaseInstanceAndRelease(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	n, _ := mkNode(t, db, "lease-node")
	if err := db.UpdateNodeStatus(ctx, n.ID, NodeStatusOnline); err != nil {
		t.Fatalf("status: %v", err)
	}
	if _, err := db.UpsertInstances(ctx, n.ID, []InstanceSpec{{Slot: 0}}); err != nil {
		t.Fatalf("upsert: %v", err)
	}

	instanceID, err := db.LeaseSlot(ctx, n.ID, "tsk_1", 1, "lease_1", 0)
	if err != nil {
		t.Fatalf("lease: %v", err)
	}
	if instanceID == "" {
		t.Fatal("lease 应返回 instance id")
	}
	if _, err := db.LeaseSlot(ctx, n.ID, "tsk_2", 1, "lease_2", 0); !errors.Is(err, ErrSlotUnavailable) {
		t.Fatalf("重复绑定应 ErrSlotUnavailable, got %v", err)
	}
	if _, err := db.LeaseSlot(ctx, n.ID, "tsk_3", 1, "lease_3", 9); !errors.Is(err, ErrSlotUnavailable) {
		t.Fatalf("未申报槽应 ErrSlotUnavailable, got %v", err)
	}

	if err := db.ReleaseSlot(ctx, n.ID, instanceID, "tsk_1", 2); err != nil {
		t.Fatalf("release wrong attempt: %v", err)
	}
	insts, err := db.ListInstances(ctx, n.ID)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if insts[0].BusyTask == nil || *insts[0].BusyTask != "tsk_1" {
		t.Fatalf("错 attempt 的释放不该清槽: %+v", insts[0])
	}

	if err := db.ReleaseSlot(ctx, n.ID, instanceID, "tsk_1", 1); err != nil {
		t.Fatalf("release: %v", err)
	}
	insts, err = db.ListInstances(ctx, n.ID)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if insts[0].BusyTask != nil {
		t.Fatalf("释放后槽应空闲: %+v", insts[0])
	}
	if _, err := db.LeaseSlot(ctx, n.ID, "tsk_9", 1, "lease_9", 0); err != nil {
		t.Fatalf("释放后再绑定: %v", err)
	}
}

func TestLeaseInstanceDeadSlotIgnored(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	n, _ := mkNode(t, db, "dead-slot")
	if err := db.UpdateNodeStatus(ctx, n.ID, NodeStatusOnline); err != nil {
		t.Fatalf("status: %v", err)
	}
	if _, err := db.UpsertInstances(ctx, n.ID, []InstanceSpec{{Slot: 0}}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if err := db.MarkInstancesDead(ctx, n.ID); err != nil {
		t.Fatalf("mark dead: %v", err)
	}
	if _, err := db.LeaseSlot(ctx, n.ID, "tsk_dead", 1, "lease_dead", 0); !errors.Is(err, ErrSlotUnavailable) {
		t.Fatalf("掉线的槽应 ErrSlotUnavailable, got %v", err)
	}
	if _, err := db.UpsertInstances(ctx, n.ID, []InstanceSpec{{Slot: 0}}); err != nil {
		t.Fatalf("upsert revive: %v", err)
	}
	if _, err := db.LeaseSlot(ctx, n.ID, "tsk_alive", 1, "lease_alive", 0); err != nil {
		t.Fatalf("恢复后应可绑定: %v", err)
	}
}

func TestFreeSlotsByNode(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	n, _ := mkNode(t, db, "free-slots")
	if err := db.UpdateNodeStatus(ctx, n.ID, NodeStatusOnline); err != nil {
		t.Fatalf("status: %v", err)
	}
	if _, err := db.UpsertInstances(ctx, n.ID, []InstanceSpec{{Slot: 0}, {Slot: 1}, {Slot: 2}}); err != nil {
		t.Fatalf("upsert: %v", err)
	}

	got, err := db.FreeSlotsByNode(ctx, []string{n.ID, "nd_missing"})
	if err != nil {
		t.Fatalf("free slots: %v", err)
	}
	if got[n.ID] != 3 {
		t.Fatalf("空闲槽 = %d, want 3", got[n.ID])
	}
	if free, ok := got["nd_missing"]; !ok || free != 0 {
		t.Fatalf("未知节点应给 0, got %v (ok=%v)", free, ok)
	}

	if _, err := db.LeaseSlot(ctx, n.ID, "tsk_f", 1, "lease_f", 0); err != nil {
		t.Fatalf("lease: %v", err)
	}
	if err := db.MarkInstancesDead(ctx, n.ID); err != nil {
		t.Fatalf("mark dead: %v", err)
	}
	got, err = db.FreeSlotsByNode(ctx, []string{n.ID})
	if err != nil {
		t.Fatalf("free slots: %v", err)
	}
	if got[n.ID] != 0 {
		t.Fatalf("掉线的槽不该算空闲, got %d", got[n.ID])
	}
}
