package auth

import (
	"fmt"
	"testing"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"
)

// TestChallengeStore_BoundedAndSwept 匿名可写的 challenge 表必须有上限 + 主动清扫（#618）。
//
// 旧实现只有「被取走时」才检查过期：没人取的条目永不回收，而每个匿名
// register/options 都会写一条 —— 单 IP 就能把它撑成一张无界内存表。
func TestChallengeStore_BoundedAndSwept(t *testing.T) {
	const max = 100
	base := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)

	// 1) 灌满 N+1 条：总数必须 ≤ N（淘汰而不是无限增长）。
	cs := newChallengeStore(max)
	now := base
	cs.now = func() time.Time { return now }
	for i := 0; i < max+1; i++ {
		// 每次插入推进 1ns：真实时钟的 expiresAt 不会全相等，
		// 这里也保证「淘汰最早的」是可判定的。
		now = base.Add(time.Duration(i))
		cs.store(regKey(fmt.Sprintf("u%d", i)), webauthn.SessionData{})
	}
	if got := cs.len(); got > max {
		t.Fatalf("条目数 = %d，超过上限 %d（匿名可增长的内存表）", got, max)
	}
	// 淘汰顺序是「最早过期 = 最早写入」：最新一条必须还能取到。
	if _, err := cs.take(regKey(fmt.Sprintf("u%d", max))); err != nil {
		t.Errorf("最新一条被淘汰了（应淘汰最早的）: %v", err)
	}
	// 最早一条已被淘汰。
	if _, err := cs.take(regKey("u0")); err == nil {
		t.Errorf("最早的一条应已被淘汰")
	}

	// 2) 过期条目在下一次 store 时被清掉，而不是等被取走。
	cs2 := newChallengeStore(0)
	cs2.now = func() time.Time { return now }
	now = base
	for i := 0; i < 50; i++ {
		cs2.store(loginKey(fmt.Sprintf("e%d", i)), webauthn.SessionData{})
	}
	if got := cs2.len(); got != 50 {
		t.Fatalf("插入后条目数 = %d，期望 50", got)
	}
	// 把时钟推过 TTL + 清扫间隔，再写一条新的。
	now = base.Add(challengeTTL + challengeSweepInterval + time.Second)
	cs2.store(loginKey("fresh"), webauthn.SessionData{})
	if got := cs2.len(); got != 1 {
		t.Fatalf("过期清扫后条目数 = %d，期望 1（过期项应在下一次 store 时被清掉）", got)
	}
	if _, err := cs2.take(loginKey("fresh")); err != nil {
		t.Errorf("新的 challenge 不该被清扫带走: %v", err)
	}
}
