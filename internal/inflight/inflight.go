// Package inflight 是进程内在飞表的唯一实现：TryAcquire/Release + 可选上限与 TTL（#952）。
package inflight

import (
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/zzjcool/anotify/internal/assert"
)

const InvariantBookkeeping = "inflight.bookkeeping"

var (
	ErrExists = errors.New("inflight: 同一 key 已在飞")
	ErrFull   = errors.New("inflight: 在飞表已满")
)

const (
	eventRejected = "inflight.rejected"
	eventExpired  = "inflight.expired"
	eventEvicted  = "inflight.evicted"
)

type settings struct {
	name        string
	max         int
	ttl         time.Duration
	evictOldest bool
	now         func() time.Time
	log         *slog.Logger
}

type Option func(*settings)

func WithName(name string) Option { return func(s *settings) { s.name = name } }

func WithMax(n int) Option { return func(s *settings) { s.max = n } }

func WithTTL(d time.Duration) Option { return func(s *settings) { s.ttl = d } }

func WithEvictOldest() Option { return func(s *settings) { s.evictOldest = true } }

func WithLogger(log *slog.Logger) Option {
	return func(s *settings) {
		if log != nil {
			s.log = log
		}
	}
}

type entry[V any] struct {
	value V
	at    time.Time
}

type Table[K comparable, V any] struct {
	mu      sync.Mutex
	cfg     settings
	items   map[K]*entry[V]
	order   []K
	dropped int
	expired int
	evicted int
}

func New[K comparable, V any](opts ...Option) *Table[K, V] {
	cfg := settings{now: time.Now, log: slog.Default()}
	for _, opt := range opts {
		opt(&cfg)
	}
	return &Table[K, V]{cfg: cfg, items: make(map[K]*entry[V])}
}

func (t *Table[K, V]) TryAcquire(key K, value V) bool {
	return t.Acquire(key, value) == nil
}

func (t *Table[K, V]) Acquire(key K, value V) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.expireLocked(key)
	if _, exists := t.items[key]; exists {
		return ErrExists
	}
	if !t.reserveLocked(key) {
		return ErrFull
	}
	t.insertLocked(key, value)
	t.assertBookkeepingLocked()
	return nil
}

func (t *Table[K, V]) Put(key K, value V) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if e, exists := t.items[key]; exists {
		e.value = value
		e.at = t.cfg.now()
		return true
	}
	if !t.reserveLocked(key) {
		return false
	}
	t.insertLocked(key, value)
	t.assertBookkeepingLocked()
	return true
}

func (t *Table[K, V]) Release(key K) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, exists := t.items[key]; !exists {
		return false
	}
	delete(t.items, key)
	return true
}

func (t *Table[K, V]) Take(key K) (V, bool) {
	var zero V
	t.mu.Lock()
	defer t.mu.Unlock()
	t.expireLocked(key)
	e, exists := t.items[key]
	if !exists {
		return zero, false
	}
	delete(t.items, key)
	return e.value, true
}

func (t *Table[K, V]) TakeOldest() (K, V, bool) {
	var zeroK K
	var zeroV V
	t.mu.Lock()
	defer t.mu.Unlock()
	for len(t.order) > 0 {
		key := t.order[0]
		t.order = t.order[1:]
		e, exists := t.items[key]
		if !exists {
			continue
		}
		if t.cfg.ttl > 0 && t.cfg.now().Sub(e.at) >= t.cfg.ttl {
			delete(t.items, key)
			t.expired++
			t.warnLocked(eventExpired, "in-flight 条目超过 TTL，丢弃", key, "ttl", t.cfg.ttl.String(), "expired_total", t.expired)
			continue
		}
		delete(t.items, key)
		return key, e.value, true
	}
	return zeroK, zeroV, false
}

func (t *Table[K, V]) TakeWhere(match func(K, V) bool) map[K]V {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make(map[K]V, len(t.items))
	for key, e := range t.items {
		if match != nil && !match(key, e.value) {
			continue
		}
		out[key] = e.value
		delete(t.items, key)
	}
	return out
}

func (t *Table[K, V]) Len() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.items)
}

type Stats struct {
	Name     string
	Len      int
	Rejected int
	Expired  int
	Evicted  int
}

func (t *Table[K, V]) Stats() Stats {
	if t == nil {
		return Stats{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return Stats{
		Name:     t.cfg.name,
		Len:      len(t.items),
		Rejected: t.dropped,
		Expired:  t.expired,
		Evicted:  t.evicted,
	}
}

func (t *Table[K, V]) reserveLocked(key K) bool {
	if t.cfg.max <= 0 || len(t.items) < t.cfg.max {
		return true
	}
	t.sweepExpiredLocked()
	if len(t.items) < t.cfg.max {
		return true
	}
	if !t.cfg.evictOldest {
		t.dropped++
		t.warnLocked(eventRejected, "在飞表已满，拒绝新条目", key, "max", t.cfg.max, "rejected_total", t.dropped)
		return false
	}
	t.evictOldestLocked()
	return true
}

func (t *Table[K, V]) evictOldestLocked() {
	for len(t.order) > 0 {
		oldest := t.order[0]
		t.order = t.order[1:]
		if _, exists := t.items[oldest]; !exists {
			continue
		}
		delete(t.items, oldest)
		t.evicted++
		t.warnLocked(eventEvicted, "在飞表已满，挤掉最旧的一条", oldest, "max", t.cfg.max, "evicted_total", t.evicted)
		return
	}
}

func (t *Table[K, V]) assertBookkeepingLocked() {
	if !assert.Enabled {
		return
	}
	assert.Assert(t.cfg.max <= 0 || len(t.items) <= t.cfg.max, InvariantBookkeeping,
		"在飞表 %q 持有 %d 条，超过上限 %d", t.cfg.name, len(t.items), t.cfg.max)
	for key, e := range t.items {
		assert.Assert(e != nil, InvariantBookkeeping, "在飞表 %q 的 key %v 没有条目", t.cfg.name, key)
	}
}

func (t *Table[K, V]) insertLocked(key K, value V) {
	if t.cfg.evictOldest {
		t.order = append(t.order, key)
	}
	t.items[key] = &entry[V]{value: value, at: t.cfg.now()}
}

func (t *Table[K, V]) sweepExpiredLocked() {
	if t.cfg.ttl <= 0 {
		return
	}
	now := t.cfg.now()
	removed := 0
	for key, e := range t.items {
		if now.Sub(e.at) < t.cfg.ttl {
			continue
		}
		delete(t.items, key)
		t.expired++
		removed++
	}
	if removed > 0 {
		t.cfg.log.Warn("在飞表按 TTL 回收过期条目",
			"event", eventExpired, "table", t.cfg.name, "removed", removed,
			"ttl", t.cfg.ttl.String(), "expired_total", t.expired)
	}
}

func (t *Table[K, V]) expireLocked(key K) {
	if t.cfg.ttl <= 0 {
		return
	}
	e, exists := t.items[key]
	if !exists || t.cfg.now().Sub(e.at) < t.cfg.ttl {
		return
	}
	delete(t.items, key)
	t.expired++
	t.warnLocked(eventExpired, "在飞条目超过 TTL，按已结束处理", key, "ttl", t.cfg.ttl.String(), "expired_total", t.expired)
}

func (t *Table[K, V]) warnLocked(event, msg string, key K, args ...any) {
	base := []any{"event", event, "table", t.cfg.name, "key", key}
	t.cfg.log.Warn(msg, append(base, args...)...)
}
