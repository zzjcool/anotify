package auth

import (
	"errors"
	"sync"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"
)

// WebAuthn challenge 暂存表的容量与清扫口径（#618）。
const (
	challengeTTL = 5 * time.Minute

	// maxChallenges 是上限：每个匿名 register/options / login/options 都写一条，而只有
	// takeChallenge 删得掉 —— 不设上限就是一张匿名可增长的内存表。超限淘汰「最早过期」
	// 的那条而不是整体清空，否则一次灌满就能把正在进行的登录全打掉。
	maxChallenges = 10000

	// challengeSweepInterval 是主动清扫间隔：store 时顺带扫过期项，最坏活到 TTL + 1min。
	challengeSweepInterval = time.Minute
)

// sessionEntry 暂存一次注册/登录的 challenge（内存实现，单进程够用）。
type sessionEntry struct {
	data      webauthn.SessionData
	expiresAt time.Time
}

// challengeStore 是进程内的一次性 challenge 表：匿名可写（POST 一次 register/options
// 就写一条），所以容量、清扫、淘汰策略都是安全面，不只是性能优化。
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
	// 只有新 key 才让表变大：覆盖已存在的 key 也淘汰的话，表满时同一 username 反复
	// register/options 就会踢掉别人的 challenge（#618 review 第 3 条，匿名可触发的 DoS）。
	if _, exists := c.entries[key]; !exists && len(c.entries) >= c.max {
		c.evictOldestLocked(now)
	}
	c.entries[key] = &sessionEntry{data: data, expiresAt: now.Add(c.ttl)}
}

// take 取出并删除 challenge（一次性）。两条错误文案保持原样：调用方会回给前端，
// 且只说明 ceremony 的 challenge 状态，不泄露用户存在性。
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

// evictOldestLocked 淘汰一条最早过期的条目（= 最早写入），顺手清掉已过期的：表满压力
// 多来自刚灌进来的一批，扫掉它们往往就腾出位置了。调用方持锁。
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
