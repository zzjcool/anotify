package inflight

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

func newLoggedTable[V any](t *testing.T, buf *bytes.Buffer, opts ...Option) *Table[string, V] {
	t.Helper()
	log := slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return New[string, V](append([]Option{WithName("test.table"), WithLogger(log)}, opts...)...)
}

func TestTableTryAcquireIsPerKeyAndReleasesOnSeam(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	tbl := newLoggedTable[struct{}](t, &buf)

	if !tbl.TryAcquire("a", struct{}{}) {
		t.Fatal("首次 TryAcquire 必须成功")
	}
	if tbl.TryAcquire("a", struct{}{}) {
		t.Fatal("同一 key 重复 TryAcquire 必须失败（单飞语义）")
	}
	if !tbl.TryAcquire("b", struct{}{}) {
		t.Fatal("不同 key 必须互不影响（per-key，不是全局一把锁）")
	}
	if !tbl.Release("a") || tbl.Release("a") {
		t.Fatal("Release 只在条目存在时返回 true（重复释放是 no-op）")
	}
	if !tbl.TryAcquire("a", struct{}{}) {
		t.Fatal("释放后的 key 必须可再次抢到")
	}
	if tbl.Len() != 2 {
		t.Fatalf("Len = %d, want 2", tbl.Len())
	}
}

func TestTableMaxRejectsWithCountedWarn(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	tbl := newLoggedTable[struct{}](t, &buf, WithMax(2))

	if !tbl.TryAcquire("a", struct{}{}) || !tbl.TryAcquire("b", struct{}{}) {
		t.Fatal("上限内的两条必须成功")
	}
	if tbl.TryAcquire("c", struct{}{}) {
		t.Fatal("超出上限必须拒绝")
	}
	if tbl.Put("c", struct{}{}) {
		t.Fatal("Put 在无淘汰策略的表上同样只能被上限拒绝")
	}
	out := buf.String()
	if !strings.Contains(out, "event=inflight.rejected") {
		t.Fatalf("上限拒绝必须打 WARN（event=inflight.rejected）：%s", out)
	}
	if !strings.Contains(out, "rejected_total=2") {
		t.Fatalf("WARN 必须带累计计数（第二次拒绝应为 rejected_total=2）：%s", out)
	}
	if !strings.Contains(out, "max=2") {
		t.Fatalf("WARN 必须带上限：%s", out)
	}
	if tbl.Len() != 2 {
		t.Fatalf("被拒绝的条目不得进表：Len = %d", tbl.Len())
	}
	tbl.Release("a")
	if !tbl.TryAcquire("c", struct{}{}) {
		t.Fatal("腾出位置后必须能再抢到")
	}
}

func TestTableTTLReclaimsAndWarns(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	tbl := newLoggedTable[struct{}](t, &buf, WithTTL(30*time.Second))
	now := time.Unix(1_700_000_000, 0)
	tbl.cfg.now = func() time.Time { return now }

	if !tbl.TryAcquire("a", struct{}{}) {
		t.Fatal("首次 TryAcquire 必须成功")
	}
	now = now.Add(29 * time.Second)
	if tbl.TryAcquire("a", struct{}{}) {
		t.Fatal("TTL 未到前必须仍算在飞")
	}
	now = now.Add(2 * time.Second)
	if !tbl.TryAcquire("a", struct{}{}) {
		t.Fatal("TTL 过期后必须能重新抢到（过期≠永久占用）")
	}
	out := buf.String()
	if !strings.Contains(out, "event=inflight.expired") {
		t.Fatalf("过期必须打 WARN（event=inflight.expired）：%s", out)
	}
	if !strings.Contains(out, "expired_total=1") {
		t.Fatalf("过期 WARN 必须带累计计数：%s", out)
	}

	now = now.Add(time.Minute)
	if _, ok := tbl.Take("a"); ok {
		t.Fatal("过期条目不得被 Take 交付（否则等待方会收到一个无主结果）")
	}
}

func TestTableEvictOldestKeepsFIFOOrder(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	tbl := newLoggedTable[string](t, &buf, WithMax(2), WithEvictOldest())

	tbl.Put("a", "v1")
	tbl.Put("b", "v2")
	tbl.Put("a", "v1b")

	key, value, ok := tbl.TakeOldest()
	if !ok || key != "a" || value != "v1b" {
		t.Fatalf("原地更新不得改变排队位置：got %s=%s ok=%t，want a=v1b", key, value, ok)
	}
	if key, _, _ := tbl.TakeOldest(); key != "b" {
		t.Fatalf("第二条应是 b，得到 %s", key)
	}

	tbl.Put("c", "v3")
	tbl.Put("d", "v4")
	tbl.Put("e", "v5")
	if _, value, ok := tbl.TakeOldest(); !ok || value != "v4" {
		t.Fatalf("满表时应挤掉最旧的 c：得到 %s ok=%t", value, ok)
	}
	out := buf.String()
	if !strings.Contains(out, "event=inflight.evicted") {
		t.Fatalf("挤掉最旧必须打 WARN（event=inflight.evicted）：%s", out)
	}
	if !strings.Contains(out, "evicted_total=1") {
		t.Fatalf("挤掉 WARN 必须带累计计数：%s", out)
	}
}

func TestTableTakeWhereIsSelectiveAndEmptiesMatched(t *testing.T) {
	t.Parallel()
	tbl := New[string, int](WithName("test.table"))
	tbl.Put("a", 1)
	tbl.Put("b", 2)
	tbl.Put("c", 3)

	got := tbl.TakeWhere(func(_ string, v int) bool { return v%2 == 1 })
	if len(got) != 2 || got["a"] != 1 || got["c"] != 3 {
		t.Fatalf("TakeWhere 应只交付奇数条目：%v", got)
	}
	if tbl.Len() != 1 {
		t.Fatalf("未命中的条目必须留在表里：Len = %d", tbl.Len())
	}
	if all := tbl.TakeWhere(nil); len(all) != 1 || all["b"] != 2 {
		t.Fatalf("nil 谓词 = 清空全表：%v", all)
	}
	if tbl.Len() != 0 {
		t.Fatalf("清空后 Len = %d", tbl.Len())
	}
}

func TestTableConcurrentAcquireKeepsSingleFlight(t *testing.T) {
	t.Parallel()
	tbl := New[string, int](WithName("test.table"), WithMax(64))
	var wg sync.WaitGroup
	var mu sync.Mutex
	winners := 0
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if tbl.TryAcquire("hot", i) {
				mu.Lock()
				winners++
				mu.Unlock()
				tbl.Release("hot")
			}
		}(i)
	}
	wg.Wait()
	if winners == 0 {
		t.Fatal("并发 TryAcquire 至少有一个赢家")
	}
	if tbl.Len() != 0 {
		t.Fatalf("全部释放后 Len = %d", tbl.Len())
	}
}

func TestAcquireDistinguishesExistsFromFull(t *testing.T) {
	t.Parallel()
	tbl := New[string, int](WithName("test.table"), WithMax(1))
	if err := tbl.Acquire("a", 1); err != nil {
		t.Fatalf("上限内的第一条必须抢得到: %v", err)
	}
	if err := tbl.Acquire("a", 2); !errors.Is(err, ErrExists) {
		t.Fatalf("同 key 重复 Acquire = %v，want ErrExists（单飞，不是过载）", err)
	}
	if err := tbl.Acquire("b", 2); !errors.Is(err, ErrFull) {
		t.Fatalf("表满时 Acquire = %v，want ErrFull（过载，不是该 key 已在飞）", err)
	}
	if tbl.TryAcquire("b", 2) {
		t.Fatal("TryAcquire 仍只在真抢到时返回 true")
	}
}

func TestTableTTLSweepReclaimsSlotsForUniqueKeys(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	tbl := newLoggedTable[struct{}](t, &buf, WithMax(2), WithTTL(30*time.Second))
	now := time.Unix(1_700_000_000, 0)
	tbl.cfg.now = func() time.Time { return now }

	if !tbl.TryAcquire("req-1", struct{}{}) || !tbl.TryAcquire("req-2", struct{}{}) {
		t.Fatal("上限内的两条必须成功")
	}
	now = now.Add(31 * time.Second)
	if !tbl.TryAcquire("req-3", struct{}{}) {
		t.Fatal("唯一 key 的过期条目必须在上限判定前被回收，否则槽位永久占用")
	}
	if tbl.Len() != 1 {
		t.Fatalf("过期条目必须被扫掉：Len = %d，want 1", tbl.Len())
	}
	out := buf.String()
	if !strings.Contains(out, "event=inflight.expired") || !strings.Contains(out, "removed=2") {
		t.Fatalf("按 TTL 回收必须打一条带数量的 WARN：%s", out)
	}
	if !strings.Contains(out, "expired_total=2") {
		t.Fatalf("回收 WARN 必须带累计计数：%s", out)
	}
}

func TestTableTakeOldestExpiresBeyondTTL(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	tbl := newLoggedTable[string](t, &buf, WithMax(2), WithTTL(30*time.Second), WithEvictOldest())
	now := time.Unix(1_700_000_000, 0)
	tbl.cfg.now = func() time.Time { return now }

	tbl.Put("a", "v1")
	now = now.Add(31 * time.Second)
	if key, value, ok := tbl.TakeOldest(); ok {
		t.Fatalf("过期条目不得被 TakeOldest 交付：got %s=%s", key, value)
	}
	if tbl.Len() != 0 {
		t.Fatalf("TakeOldest 遇到过期条目必须丢掉它：Len = %d", tbl.Len())
	}
	out := buf.String()
	if !strings.Contains(out, "event=inflight.expired") || !strings.Contains(out, "expired_total=1") {
		t.Fatalf("TakeOldest 的过期分支必须打带计数的 WARN：%s", out)
	}
}

func TestStatsCountsEveryDropReason(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	now := time.Unix(1_700_000_000, 0)
	tbl := newLoggedTable[struct{}](t, &buf, WithMax(2), WithEvictOldest(), WithTTL(30*time.Second))
	tbl.cfg.now = func() time.Time { return now }
	if got := tbl.Stats(); got.Name != "test.table" || got.Len != 0 || got.Rejected+got.Expired+got.Evicted != 0 {
		t.Fatalf("空表的 Stats 必须是零值（Name 取自 WithName）：%+v", got)
	}

	tbl.Put("a", struct{}{})
	tbl.Put("b", struct{}{})
	tbl.Put("c", struct{}{})
	if got := tbl.Stats(); got.Evicted != 1 || got.Len != 2 {
		t.Fatalf("挤掉最旧必须计入 Evicted：%+v", got)
	}
	now = now.Add(time.Minute)
	tbl.Put("d", struct{}{})
	if got := tbl.Stats(); got.Expired == 0 {
		t.Fatalf("超过 TTL 的条目必须计入 Expired：%+v", got)
	}

	full := newLoggedTable[struct{}](t, &buf, WithMax(1))
	full.Put("a", struct{}{})
	full.Put("b", struct{}{})
	if got := full.Stats(); got.Rejected != 1 {
		t.Fatalf("满表拒绝必须计入 Rejected：%+v", got)
	}
	var nilTable *Table[string, struct{}]
	if got := nilTable.Stats(); got.Name != "" || got.Len != 0 {
		t.Fatalf("nil 表的 Stats 必须零值而不是 panic：%+v", got)
	}
}
