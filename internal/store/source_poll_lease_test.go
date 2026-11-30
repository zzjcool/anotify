package store

import (
	"context"
	"database/sql"
	"testing"
)

func TestSourcePollLeaseClaimsExpiresAndReleases(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	sourceFixtureCap(t, db, nsID, "demo.lease")

	src := pollSrc(nsID, "poll-lease", `{"url":"https://example.com/feed","schedule":{"expr":"*/5 * * * *"}}`, "demo.lease")
	if err := db.CreateSource(ctx, src); err != nil {
		t.Fatalf("建 poll 源: %v", err)
	}

	claimed, err := db.ClaimSourcePollLease(ctx, src.ID, 1000, 1070)
	if err != nil || !claimed {
		t.Fatalf("首次抢租约应成功：%v/%v", claimed, err)
	}
	if claimed, err := db.ClaimSourcePollLease(ctx, src.ID, 1001, 1071); err != nil || claimed {
		t.Fatalf("租约存活期内别人抢不到：%v/%v", claimed, err)
	}
	if claimed, err := db.ClaimSourcePollLease(ctx, src.ID, 1070, 1140); err != nil || !claimed {
		t.Fatalf("到期后应可重新抢到（进程崩在轮内也靠这一条自愈）：%v/%v", claimed, err)
	}
	if released, err := db.ReleaseSourcePollLease(ctx, src.ID, 1140); err != nil || !released {
		t.Fatalf("持有者按自己的 until 放租约应成功：%v/%v", released, err)
	}
	var held int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sources WHERE poll_lease_until IS NOT NULL`).Scan(&held); err != nil {
		t.Fatalf("查租约列：%v", err)
	}
	if held != 0 {
		t.Fatalf("放租约后不该还有持租行，得到 %d", held)
	}
	if claimed, err := db.ClaimSourcePollLease(ctx, src.ID, 2000, 2070); err != nil || !claimed {
		t.Fatalf("放掉后应能立刻再抢：%v/%v", claimed, err)
	}

	got, err := db.GetSource(ctx, nsID, src.ID)
	if err != nil {
		t.Fatalf("回读源：%v", err)
	}
	if got.NextFireAt == nil {
		t.Fatal("租约不该动 next_fire_at")
	}
	if got.LastPollAt != nil || got.ConsecutiveFailures != 0 || got.PollCursor != "" {
		t.Fatalf("租约不该写轮询事实：%+v", got)
	}

	disabled := pollSrc(nsID, "poll-disabled", `{"url":"https://example.com/feed","schedule":{"expr":"*/5 * * * *"}}`, "demo.lease")
	disabled.Enabled = false
	if err := db.CreateSource(ctx, disabled); err != nil {
		t.Fatalf("建停用的 poll 源: %v", err)
	}
	if claimed, err := db.ClaimSourcePollLease(ctx, disabled.ID, 1000, 1070); err != nil || claimed {
		t.Fatalf("停用的源不该被抢到：%v/%v", claimed, err)
	}
}

// TestSourcePollLeaseStaleHolderCannotClearNewLease 是 #805 返工点：租约过期后新持有者合法持租，
// 旧持有者收尾时的 release 必须按 until 做 CAS（不能清掉别人的活租约）。
func TestSourcePollLeaseStaleHolderCannotClearNewLease(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	sourceFixtureCap(t, db, nsID, "demo.stale")
	src := pollSrc(nsID, "poll-stale", `{"url":"https://example.com/feed","schedule":{"expr":"*/5 * * * *"}}`, "demo.stale")
	if err := db.CreateSource(ctx, src); err != nil {
		t.Fatalf("建 poll 源: %v", err)
	}

	if claimed, err := db.ClaimSourcePollLease(ctx, src.ID, 1000, 1070); err != nil || !claimed {
		t.Fatalf("旧持有者抢租约：%v/%v", claimed, err)
	}
	if claimed, err := db.ClaimSourcePollLease(ctx, src.ID, 1070, 1140); err != nil || !claimed {
		t.Fatalf("过期后新持有者应能抢到：%v/%v", claimed, err)
	}
	if released, err := db.ReleaseSourcePollLease(ctx, src.ID, 1070); err != nil || released {
		t.Fatalf("旧持有者的 release 必须失败（它的 until 已不是列上的值）：%v/%v", released, err)
	}
	held := leaseOf(t, db, src.ID)
	if held != 1140 {
		t.Fatalf("新持有者的租约被旧持有者清掉了：poll_lease_until = %d，want 1140", held)
	}
	if claimed, err := db.ClaimSourcePollLease(ctx, src.ID, 1071, 1200); err != nil || claimed {
		t.Fatalf("新持有者还在持有，别人不能抢到：%v/%v", claimed, err)
	}
	if released, err := db.ReleaseSourcePollLease(ctx, src.ID, 1140); err != nil || !released {
		t.Fatalf("新持有者释放自己的租约：%v/%v", released, err)
	}
	if held := leaseOf(t, db, src.ID); held != 0 {
		t.Fatalf("新持有者放租约后应为空，得到 %d", held)
	}
}

// TestSourcePollLeaseRenewIsOwnershipGuarded 钉住续租的归属校验：只有当前 until 的持有者能续，
// 续租成功把到期时刻推进（慢轮靠它挡住第二个实例），拿着旧 until 续不进去。
func TestSourcePollLeaseRenewIsOwnershipGuarded(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	sourceFixtureCap(t, db, nsID, "demo.renew")
	src := pollSrc(nsID, "poll-renew", `{"url":"https://example.com/feed","schedule":{"expr":"*/5 * * * *"}}`, "demo.renew")
	if err := db.CreateSource(ctx, src); err != nil {
		t.Fatalf("建 poll 源: %v", err)
	}

	if claimed, err := db.ClaimSourcePollLease(ctx, src.ID, 1000, 1070); err != nil || !claimed {
		t.Fatalf("抢租约：%v/%v", claimed, err)
	}
	if renewed, err := db.RenewSourcePollLease(ctx, src.ID, 1070, 1400); err != nil || !renewed {
		t.Fatalf("持有者续租应成功：%v/%v", renewed, err)
	}
	if held := leaseOf(t, db, src.ID); held != 1400 {
		t.Fatalf("续租后 until = %d，want 1400", held)
	}
	if claimed, err := db.ClaimSourcePollLease(ctx, src.ID, 1100, 1400); err != nil || claimed {
		t.Fatalf("续租后原到期时刻不该还能被抢到：%v/%v", claimed, err)
	}
	if renewed, err := db.RenewSourcePollLease(ctx, src.ID, 1070, 1500); err != nil || renewed {
		t.Fatalf("拿着旧 until 续租必须失败：%v/%v", renewed, err)
	}
	if held := leaseOf(t, db, src.ID); held != 1400 {
		t.Fatalf("失败的续租不该改写到期时刻：%d", held)
	}
}

func leaseOf(t *testing.T, db *DB, id string) int64 {
	t.Helper()
	var held sql.NullInt64
	if err := db.QueryRow(`SELECT poll_lease_until FROM sources WHERE id = ?`, id).Scan(&held); err != nil {
		t.Fatalf("查租约列：%v", err)
	}
	if !held.Valid {
		return 0
	}
	return held.Int64
}
