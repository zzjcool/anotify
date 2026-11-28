package auth

import (
	"errors"
	"sync"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"
)

// WebAuthn challenge 暂存表的容量与清扫口径（#618）。
const (
	// challengeTTL 是 WebAuthn challenge 的有效期。
	challengeTTL = 5 * time.Minute

	// maxChallenges 是 challenge 表的容量上限。
	//
	// 为什么必须有上限：**每个匿名** register/options / login/options 都会往表里放
	// 一条（key = reg:/login:/disc:...），而只有 takeChallenge 会删掉它 —— 没人取走的
	// 条目在旧实现里永不回收。按 issue #618 实测单条约 554B，1 万条约 5MB；
	// 超上限时淘汰**最早过期**（= 最早写入）的那一条，而不是整体清空：整体清空意味着
	// 一次灌满就能把正在进行的正常登录全部打掉（从「内存涨」变成「可用性故障」）。
	maxChallenges = 10000

	// challengeSweepInterval 是主动清扫的最小间隔。
	//
	// 旧实现只在 take 时检查过期，于是「没人取」= 「永不回收」。现在 store 时按间隔
	// 顺带扫一遍（O(n) 但每分钟最多一次）：5 分钟 TTL 的条目最多活到 6 分钟。
	challengeSweepInterval = time.Minute
)

// sessionEntry 暂存一次注册/登录的 challenge（内存实现，单进程够用）。
type sessionEntry struct {
	data      webauthn.SessionData
	expiresAt time.Time
}

// challengeStore 是进程内的一次性 challenge 表。
//
// 它同时是**匿名可写**的（任何人 POST 一次 register/options 就写一条），
// 所以容量、清扫、淘汰策略都是安全面的一部分，不只是性能优化。
type challengeStore struct {
	mu         sync.Mutex
	entries    map[string]*sessionEntry
	max        int
	ttl        time.Duration
	sweepEvery time.Duration
	lastSweep  time.Time
	now        func() time.Time // 测试注入
}

// newChallengeStore 构造一张上限为 max 条的表（max<=0 用默认上限）。
func newChallengeStore(max int) *challengeStore {
	if max <= 0 {
		max = maxChallenges
	}
	return &challengeStore{
		entries:    make(map[string]*sessionEntry, 64),
		max:        max,
		ttl:        challengeTTL,
		sweepEvery: challengeSweepInterval,
		now:        time.Now,
	}
}

// store 暂存（同 key 覆盖）一条 challenge，并在必要时清扫 / 淘汰。
func (c *challengeStore) store(key string, data webauthn.SessionData) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	c.sweepLocked(now)
	// 只有**新** key 才会让表变大；覆盖已存在的 key 不该淘汰别人（#618 review 第 3 条）。
	// 反例：表满时同一个人反复 register/options（同 key 覆盖）会白白踢掉另一条未过期的
	// challenge，把正在进行的一个 ceremony 打掉 —— 匿名可触发的 DoS。
	if _, exists := c.entries[key]; !exists && len(c.entries) >= c.max {
		c.evictOldestLocked(now)
	}
	c.entries[key] = &sessionEntry{data: data, expiresAt: now.Add(c.ttl)}
}

// take 取出并删除 challenge（一次性）。过期条目在这里也会被删掉。
//
// 两条错误文案保持原样：调用方（handler）会把它们回给前端，且它们不泄露
// 任何「用户存在性」信息 —— 只说明这次 ceremony 的 challenge 状态。
func (c *challengeStore) take(key string) (webauthn.SessionData, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		return webauthn.SessionData{}, errors.New("auth: challenge 不存在或已使用")
	}
	delete(c.entries, key)
	if c.now().After(e.expiresAt) {
		return webauthn.SessionData{}, errors.New("auth: challenge 已过期")
	}
	return e.data, nil
}

// drop 删除一条（不存在则无操作）。
func (c *challengeStore) drop(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, key)
}

// len 返回当前条目数（测试 / 诊断用）。
func (c *challengeStore) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// sweepLocked 按间隔清扫过期条目。调用方持锁。
func (c *challengeStore) sweepLocked(now time.Time) {
	if !c.lastSweep.IsZero() && now.Sub(c.lastSweep) < c.sweepEvery {
		return
	}
	c.lastSweep = now
	for k, e := range c.entries {
		if now.After(e.expiresAt) {
			delete(c.entries, k)
		}
	}
}

// evictOldestLocked 淘汰一条最早过期的条目（= 最早写入）。调用方持锁。
//
// 顺手清掉已过期的：表满时淘汰压力多数来自「刚灌进来的一批」，扫掉它们往往
// 就腾出位置了，不必动活着的正常 challenge。
func (c *challengeStore) evictOldestLocked(now time.Time) {
	var (
		oldestKey string
		oldest    time.Time
	)
	for k, e := range c.entries {
		if now.After(e.expiresAt) {
			delete(c.entries, k)
			continue
		}
		if oldestKey == "" || e.expiresAt.Before(oldest) {
			oldestKey, oldest = k, e.expiresAt
		}
	}
	if oldestKey != "" {
		delete(c.entries, oldestKey)
	}
}
