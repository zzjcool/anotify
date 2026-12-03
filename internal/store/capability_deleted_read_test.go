package store

// capability_deleted_read_test.go 是 #845 的 store 侧判据：
//
//	历史 trace 要能拿到「只剩软删行」的能力 displayName（否则那一跳只能塌成
//	「能力已删除」），而可见性入口（GetCapability / ListCapabilities）必须继续
//	当作它不存在 —— 删除语义不变。

import (
	"context"
	"errors"
	"testing"
)

func TestListDeletedCapabilitiesByIDs(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)

	live := mkCap(nsID, "live", 1, nil)
	live.DisplayName = "还在"
	if err := db.CreateCapability(ctx, live); err != nil {
		t.Fatalf("create live capability: %v", err)
	}
	gone := mkCap(nsID, "gone", 1, nil)
	gone.DisplayName = "走掉了"
	if err := db.CreateCapability(ctx, gone); err != nil {
		t.Fatalf("create capability to delete: %v", err)
	}
	if err := db.DeleteCapability(ctx, nsID, "gone", ResourceVersion(gone.ID, gone.ResourceVersion)); err != nil {
		t.Fatalf("delete capability: %v", err)
	}

	// 空 ids：返回 [] 而不是拼出 `IN ()` 的坏 SQL。
	if got, err := db.ListDeletedCapabilitiesByIDs(ctx, nsID, nil); err != nil || len(got) != 0 {
		t.Fatalf("空 ids = %v, %v；want [] 且不报错", got, err)
	}
	// `*` 不是可读命名空间（与其余 store 读法同一条收口）。
	if _, err := db.ListDeletedCapabilitiesByIDs(ctx, AllNamespaces, []string{gone.ID}); !errors.Is(err, ErrNamespaceRequired) {
		t.Fatalf("AllNamespaces 应 ErrNamespaceRequired, got %v", err)
	}

	rows, err := db.ListDeletedCapabilitiesByIDs(ctx, nsID, []string{live.ID, gone.ID})
	if err != nil {
		t.Fatalf("list deleted capabilities: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("软删行读到 %d 条, want 1（活行不得出现在这条读法里）", len(rows))
	}
	// 往返一致性：显示名是这条读法唯一多出来的事实，存什么读什么。
	if rows[0].Name != "gone" || rows[0].Version != 1 || rows[0].DisplayName != "走掉了" {
		t.Fatalf("软删行 = %+v, want name gone version 1 displayName 走掉了", rows[0])
	}

	// 可见性入口不受影响：详情读不到，列表里也没有。
	if _, err := db.GetCapability(ctx, nsID, "gone", 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("软删后 GetCapability 应 ErrNotFound, got %v", err)
	}
	list, err := db.ListCapabilities(ctx, nsID)
	if err != nil {
		t.Fatalf("list capabilities: %v", err)
	}
	for _, c := range list {
		if c.Name == "gone" {
			t.Fatalf("软删能力出现在能力列表里: %+v", c)
		}
	}

	// 物理回收之后这条读法也读不到 —— 历史图据此退回「能力已删除」是正确行为。
	if _, err := db.PurgeDeletedCapabilities(ctx, 100); err != nil {
		t.Fatalf("purge deleted capabilities: %v", err)
	}
	rows, err = db.ListDeletedCapabilitiesByIDs(ctx, nsID, []string{gone.ID})
	if err != nil {
		t.Fatalf("list after purge: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("物理回收后仍读到 %d 条软删行: %+v", len(rows), rows)
	}
}
