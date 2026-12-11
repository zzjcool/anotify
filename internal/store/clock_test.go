package store

import (
	"context"
	"testing"
	"time"
)

type fixedClock struct{ at int64 }

func (c fixedClock) Now() int64 { return c.at }

func TestInjectedClockDrivesStoreWrites(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	fixed := int64(1700000000)
	db.SetClock(fixedClock{at: fixed})
	if got := db.now(); got != fixed {
		t.Fatalf("注入 fake clock 后 d.now()=%d，期望 %d", got, fixed)
	}
	if got := db.Clock().Now(); got != fixed {
		t.Fatalf("Clock() 应返回注入的时钟，得到 %d，期望 %d", got, fixed)
	}

	node := &Node{Name: "clock-node"}
	if _, err := db.CreateNode(ctx, node); err != nil {
		t.Fatalf("create node: %v", err)
	}
	if node.CreatedAt != fixed {
		t.Fatalf("CreateNode 的 created_at=%d，期望 fake 时钟 %d", node.CreatedAt, fixed)
	}
	read, err := db.GetNode(ctx, node.ID)
	if err != nil {
		t.Fatalf("读回节点: %v", err)
	}
	if read.CreatedAt != fixed {
		t.Fatalf("读回的 created_at=%d，期望 %d（往返一致性）", read.CreatedAt, fixed)
	}

	db.SetClock(nil)
	if delta := db.now() - time.Now().Unix(); delta < -5 || delta > 5 {
		t.Fatalf("SetClock(nil) 后应回到真实时钟，偏差 %ds", delta)
	}
}
