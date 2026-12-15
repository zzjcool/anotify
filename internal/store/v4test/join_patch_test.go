package v4test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/artifact"
	"github.com/zzjcool/anotify/internal/store"
)

// TestCapabilityJoinPatch 原地改 / 清除 spec.join（#812 review r1 阻断 2）。
//
// join 是路由事实：不产生新版本、不改 digest，写入期仍要满足 join.to ∈ next。
func TestCapabilityJoinPatch(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	nsID := newNS(t, db, "main")
	c := createCap(t, db, testCap(nsID, "fanout", 0, []string{"collect"}))
	before := *c

	join := &artifact.Join{Policy: "all_settled", To: "collect", Scope: "subtree"}
	updated, err := db.UpdateJoin(ctx, nsID, "fanout", c.Version, join, store.ResourceVersion(c.ID, c.ResourceVersion))
	if err != nil {
		t.Fatalf("UpdateJoin: %v", err)
	}
	if updated.Version != before.Version || updated.Digest != before.Digest {
		t.Fatalf("改 join 改了内容身份: before=%+v after=%+v", before, updated)
	}
	if updated.Spec.Join == nil || *updated.Spec.Join != *join {
		t.Fatalf("join 没有落库: %+v", updated.Spec.Join)
	}
	got, err := db.GetCapability(ctx, nsID, "fanout", 1)
	if err != nil {
		t.Fatalf("get capability: %v", err)
	}
	if got.Spec.Join == nil || got.Spec.Join.Policy != "all_settled" || got.Spec.Join.To != "collect" || got.Spec.Join.Scope != "subtree" {
		t.Fatalf("join 往返不一致: %+v", got.Spec.Join)
	}

	cleared, err := db.UpdateJoin(ctx, nsID, "fanout", 1, nil, store.ResourceVersion(got.ID, got.ResourceVersion))
	if err != nil {
		t.Fatalf("清除 join: %v", err)
	}
	if cleared.Spec.Join != nil {
		t.Fatalf("join 没有被清空: %+v", cleared.Spec.Join)
	}

	// to 不在 next 里 → capability_invalid（join_invalid），不落库。
	if _, err := db.UpdateJoin(ctx, nsID, "fanout", 1,
		&artifact.Join{Policy: "all_settled", To: "ghost"},
		store.ResourceVersion(cleared.ID, cleared.ResourceVersion)); !errors.Is(err, store.ErrCapabilityInvalid) {
		t.Fatalf("to 不在 next 里应被拒, got %v", err)
	}
}

// TestCapabilityCreateRejectsSilentJoinDrop 同版本 / 内容寻址的 create 都不会静默丢掉 join。
func TestCapabilityCreateRejectsSilentJoinDrop(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	nsID := newNS(t, db, "main")

	c := testCap(nsID, "fanout", 0, []string{"collect"})
	c.Spec.Join = &artifact.Join{Policy: "all_settled", To: "collect"}
	createCap(t, db, c)

	explicit := testCap(nsID, "fanout", c.Version, []string{"collect"})
	explicit.Spec.Join = &artifact.Join{Policy: "all_succeeded", To: "collect"}
	var routing *store.RoutingDiffersError
	if err := db.CreateCapability(ctx, explicit); !errors.As(err, &routing) {
		t.Fatalf("同版本异 join 应报 routing_differs, got %v", err)
	}
	if routing.JoinFrom == routing.JoinTo {
		t.Fatalf("错误里应带上新旧声明: %+v", routing)
	}

	addressed := testCap(nsID, "fanout", 0, []string{"collect"})
	addressed.Spec.Join = &artifact.Join{Policy: "first_succeeded", To: "collect"}
	if err := db.CreateCapability(ctx, addressed); !errors.Is(err, store.ErrRoutingDiffers) {
		t.Fatalf("内容寻址异 join 应报 routing_differs, got %v", err)
	}

	// 声明相同 → 仍按 foldKey 幂等复用（create 不新增行）。
	same := testCap(nsID, "fanout", 0, []string{"collect"})
	same.Spec.Join = &artifact.Join{Policy: "all_settled", To: "collect"}
	if err := db.CreateCapability(ctx, same); err != nil {
		t.Fatalf("同声明应复用: %v", err)
	}
	if same.Version != 1 || same.ID != c.ID {
		t.Fatalf("同声明复用换了行: %+v", same)
	}
	if n := countCapRows(t, db, nsID, "fanout"); n != 1 {
		t.Fatalf("复用不该长新行, rows=%d", n)
	}

	scoped := testCap(nsID, "fanout", 0, []string{"collect"})
	scoped.Spec.Join = &artifact.Join{Policy: "all_settled", To: "collect", Scope: "subtree"}
	if err := db.CreateCapability(ctx, scoped); !errors.Is(err, store.ErrRoutingDiffers) {
		t.Fatalf("仅 scope 不同应报 routing_differs, got %v", err)
	}
	kept, gerr := db.GetCapability(ctx, nsID, "fanout", 1)
	if gerr != nil {
		t.Fatalf("get capability: %v", gerr)
	}
	if kept.Spec.Join == nil || kept.Spec.Join.Scope != "" {
		t.Fatalf("被拒的 scope 写进了已存 join: %+v", kept.Spec.Join)
	}
}

// TestCapabilityPatchNextCannotSilentlyDropJoin next 去掉收敛目标时，必须显式给出 join 决定。
func TestCapabilityPatchNextCannotSilentlyDropJoin(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	nsID := newNS(t, db, "main")

	c := testCap(nsID, "fanout", 0, []string{"collect", "fix"})
	c.Spec.Join = &artifact.Join{Policy: "all_settled", To: "collect"}
	createCap(t, db, c)

	next := []string{"fix"}
	_, err := db.UpdateNext(ctx, nsID, "fanout", 1, next, store.ResourceVersion(c.ID, c.ResourceVersion))
	if err == nil {
		t.Fatal("next 去掉收敛目标却不给 join 决定，应报错而不是静默丢掉 join")
	}
	if !strings.Contains(err.Error(), `"join": null`) {
		t.Fatalf("错误应给出一步到位的写法，实际: %v", err)
	}
	unchanged, gerr := db.GetCapability(ctx, nsID, "fanout", 1)
	if gerr != nil {
		t.Fatalf("get capability: %v", gerr)
	}
	if len(unchanged.Spec.Next) != 2 || unchanged.Spec.Join == nil {
		t.Fatalf("被拒的 PATCH 写了半行: next=%v join=%+v", unchanged.Spec.Next, unchanged.Spec.Join)
	}

	joined, err := db.UpdateCapability(ctx, nsID, "fanout", 1,
		store.CapabilityPatch{Next: &next, Join: &store.JoinPatch{Value: nil}},
		store.ResourceVersion(unchanged.ID, unchanged.ResourceVersion))
	if err != nil {
		t.Fatalf("同一个 PATCH 里改 next + 清 join: %v", err)
	}
	if joined.Spec.Join != nil || len(joined.Spec.Next) != 1 || joined.Spec.Next[0] != "fix" {
		t.Fatalf("同请求内改 next + 清 join 没有生效: next=%v join=%+v", joined.Spec.Next, joined.Spec.Join)
	}
}
