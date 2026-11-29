package store

import (
	"context"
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
	if err := db.ReleaseSourcePollLease(ctx, src.ID); err != nil {
		t.Fatalf("放租约：%v", err)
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
