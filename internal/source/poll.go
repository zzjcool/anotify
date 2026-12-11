package source

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"net"
	"net/http"
	"sync"
	"time"

	"log/slog"

	"github.com/zzjcool/anotify/internal/backoff"
	"github.com/zzjcool/anotify/internal/inflight"
	"github.com/zzjcool/anotify/internal/logging"
	"github.com/zzjcool/anotify/internal/sourcespec"
	"github.com/zzjcool/anotify/internal/store"
)

const (
	PollDefaultTick  = 5 * time.Second
	PollDefaultBatch = 100
	pollBackoffCap   = 30 * time.Minute
	pollNeverFire    = 366 * 24 * time.Hour
	pollLeaseMargin  = 60 * time.Second
	pollWarnedCap    = 1024

	pollInflightMax = 1024
)

// Poller 是唯一的轮询执行器（单实例、无 leader 选举），靠进程内 in-flight 集合保证不重叠。
// 四条不变量：① 游标只在整轮成功后前进（失败沿用旧游标，下一轮重抓同一批、靠 deliveryId 幂等去重）；
// ② 上一轮没结束的 tick 只记 skippedOverlaps，不排队不并发；③ 退避 min(间隔<<(failures-1), 30min) 叠 ±10% 抖动再裁到 30min，Retry-After 优先；
// ④ 每轮先抢 sources.poll_lease_until 的租约、轮内过半租期就续租，释放按抢到的 until 做 CAS
// （只清自己的锁）：双进程/误启双实例时只一家跑，抢不到的那家记 skipped_overlaps（#805）。
// 租约写失败时按「照旧跑」处理（返回空租约、收尾不碰锁）：那一刻只有进程内 in-flight 在兜，
// 不装作跨进程互斥还在。
type Poller struct {
	db       *store.DB
	services *Service
	log      *slog.Logger
	now      func() time.Time
	resolve  resolverFunc
	strict   *http.Client
	loopback *http.Client

	mu       sync.Mutex
	inflight *inflight.Table[string, struct{}]
	warned   map[string]struct{}

	configFallbacks configFallbackLog

	roundsMu sync.Mutex
	draining bool
	rounds   sync.WaitGroup
}

type pollLease struct {
	id        string
	until     int64
	ttl       time.Duration
	renewedAt time.Time
	lost      bool
}

type Option func(*Poller)

func WithClock(now func() time.Time) Option {
	return func(r *Poller) { r.now = now }
}

func NewPoller(db *store.DB, services *Service, log *slog.Logger, opts ...Option) *Poller {
	if log == nil {
		log = slog.Default()
	}
	r := &Poller{
		db:       db,
		services: services,
		log:      log,
		now:      time.Now,
		resolve:  defaultResolver,
		strict:   &http.Client{Transport: strictTransport(), CheckRedirect: sameHostRedirect},
		loopback: &http.Client{Transport: loopbackTransport(), CheckRedirect: sameHostRedirect},
		inflight: inflight.New[string, struct{}](
			inflight.WithName("source.poll"),
			inflight.WithMax(pollInflightMax),
			inflight.WithLogger(log),
		),
		warned: map[string]struct{}{},
	}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

func defaultResolver(ctx context.Context, host string) ([]net.IP, error) {
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	out := make([]net.IP, 0, len(addrs))
	for _, addr := range addrs {
		out = append(out, addr.AsSlice())
	}
	return out, nil
}

// Run 是轮次的所有者：ctx 取消后先 drainRounds 再返回（#948）。轮次尾部的租约释放走
// context.WithoutCancel，Run 一提前返回，WaitBackground 就放行 db.Close()，那笔写会撞上
// `sql: database is closed`，租约留在未来 ⇒ 重启后该源在 TimeoutMs+60s 内静默停更。
func (r *Poller) Run(ctx context.Context, tick time.Duration) error {
	if tick <= 0 {
		tick = PollDefaultTick
	}
	timer := time.NewTicker(tick)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			r.drainRounds()
			return nil
		case <-timer.C:
			if _, err := r.Sweep(ctx); err != nil {
				r.log.Warn("poll sweep failed", "err", err)
			}
		}
	}
}

func (r *Poller) drainRounds() {
	r.roundsMu.Lock()
	r.draining = true
	r.roundsMu.Unlock()
	r.rounds.Wait()
}

func (r *Poller) enterRound() bool {
	r.roundsMu.Lock()
	defer r.roundsMu.Unlock()
	if r.draining {
		return false
	}
	r.rounds.Add(1)
	return true
}

// Sweep 取到点的 poll 源逐个起 goroutine：tick 不被慢源卡住，卡住的下个 tick 记 skippedOverlaps。
func (r *Poller) Sweep(ctx context.Context) (int, error) {
	sources, err := r.db.ListDueSourcesOfKind(ctx, store.SourceKindPoll, r.now().Unix(), PollDefaultBatch)
	if err != nil {
		return 0, err
	}
	started := 0
	for _, src := range sources {
		if err := r.begin(src.ID); err != nil {
			if errors.Is(err, inflight.ErrFull) {
				continue
			}
			r.skip(ctx, src)
			continue
		}
		lease, ok := r.claim(ctx, src)
		if !ok {
			r.done(src.ID)
			r.skip(ctx, src)
			continue
		}
		if !r.enterRound() {
			r.done(src.ID)
			r.release(ctx, src, lease)
			continue
		}
		started++
		go r.runRound(ctx, src, lease) // goroutine-owner: Poller.Run(rounds WaitGroup)
	}
	return started, nil
}

func (r *Poller) runRound(ctx context.Context, src *store.Source, lease *pollLease) {
	defer r.rounds.Done()
	logging.RunGuarded(r.log, "poll.round", func() {
		defer r.done(src.ID)
		defer r.release(ctx, src, lease)
		r.round(ctx, src, lease)
	})
}

func (r *Poller) skip(ctx context.Context, src *store.Source) {
	if err := r.db.BumpSourceSkippedOverlaps(ctx, src.ID); err != nil {
		r.log.Warn("poll skip record failed", "source", src.Name, "err", err)
	}
}

func (r *Poller) claim(ctx context.Context, src *store.Source) (*pollLease, bool) {
	if r.db == nil {
		return nil, true
	}
	cfg := r.configOf(src)
	ttl := time.Duration(cfg.TimeoutMs)*time.Millisecond + pollLeaseMargin
	now := r.now()
	until := now.Add(ttl).Unix()
	ok, err := r.db.ClaimSourcePollLease(ctx, src.ID, now.Unix(), until)
	if err != nil {
		r.log.Warn("poll lease claim failed", "source", src.Name, "err", err)
		return nil, true
	}
	if !ok {
		return nil, false
	}
	return &pollLease{id: src.ID, until: until, ttl: ttl, renewedAt: now}, true
}

func (r *Poller) renewIfDue(ctx context.Context, src *store.Source, lease *pollLease) {
	if lease == nil || lease.lost || r.now().Sub(lease.renewedAt) < lease.ttl/2 {
		return
	}
	r.renew(ctx, src, lease)
}

func (r *Poller) renew(ctx context.Context, src *store.Source, lease *pollLease) {
	if lease == nil || lease.lost {
		return
	}
	next := r.now().Add(lease.ttl).Unix()
	ok, err := r.db.RenewSourcePollLease(ctx, lease.id, lease.until, next)
	if err != nil {
		r.log.Warn("poll lease renew failed", "source", src.Name, "err", err)
		return
	}
	if !ok {
		lease.lost = true
		r.log.Warn("poll lease lost", "source", src.Name, "until", lease.until)
		return
	}
	lease.until = next
	lease.renewedAt = r.now()
}

func (r *Poller) release(ctx context.Context, src *store.Source, lease *pollLease) {
	if r.db == nil || lease == nil || lease.lost {
		return
	}
	if _, err := r.db.ReleaseSourcePollLease(context.WithoutCancel(ctx), lease.id, lease.until); err != nil {
		r.log.Warn("poll lease release failed", "source", src.Name, "err", err)
	}
}

func (r *Poller) warnDelivery(src *store.Source, cfg sourcespec.Config, hashed, missing int, validated bool) {
	configured := cfg.Envelope != nil && cfg.Envelope.DeliveryID != nil
	msg := ""
	switch {
	case hashed > 0:
		msg = "poll 按 item 内容哈希去重：同页相同内容合并成一条，窗口 = events 保留期（#805）"
	case configured && missing > 0:
		msg = "poll 的 envelope.deliveryId 在这些 item 上取不到：它们不去重（#805）"
	case !configured && missing > 0 && !validated:
		msg = "poll 上游没有 ETag / Last-Modified 也没配 envelope.deliveryId：每轮会重复建事件与任务（可配 deliveryId 或 envelope.contentHash，#805）"
	default:
		return
	}
	r.mu.Lock()
	_, seen := r.warned[src.ID]
	if !seen {
		r.warned[src.ID] = struct{}{}
		if len(r.warned) > pollWarnedCap {
			r.warned = map[string]struct{}{src.ID: {}}
		}
	}
	r.mu.Unlock()
	if seen {
		return
	}
	r.log.Warn(msg, "source", src.Name, "namespace", src.NamespaceID)
}

func (r *Poller) begin(id string) error {
	return r.inflight.Acquire(id, struct{}{})
}

func (r *Poller) done(id string) {
	r.inflight.Release(id)
}

func (r *Poller) InflightStats() inflight.Stats {
	if r == nil {
		return inflight.Stats{}
	}
	return r.inflight.Stats()
}

// ErrPollInFlight 表示该源已有一轮在飞（调度器或另一次手动触发）：本轮未执行，也不排队。
var ErrPollInFlight = errors.New("source: 该源已有一轮在飞")

var ErrPollOverloaded = errors.New("source: 在飞表已满，本轮未启动")

// PollResult 是一轮拉取的可观测事实（「立即拉取一次」的 200 回执就投影它）。
type PollResult struct {
	NotModified    bool
	Items          int
	Created        int
	Duplicates     int
	DurationMs     int64
	Cursor         string
	CursorAdvanced bool
}

// PollOnce 同步跑一轮「立即拉取一次」：**同一把** in-flight 锁（在飞 → ErrPollInFlight，
// 不排队）+ **同一份** roundOnce（本轮失败 → error，游标不动）+ 同一张跨进程租约。
func (r *Poller) PollOnce(ctx context.Context, src *store.Source) (PollResult, error) {
	if src == nil {
		return PollResult{}, fmt.Errorf("source: 缺少源行")
	}
	if err := r.begin(src.ID); err != nil {
		if errors.Is(err, inflight.ErrFull) {
			return PollResult{}, ErrPollOverloaded
		}
		return PollResult{}, ErrPollInFlight
	}
	defer r.done(src.ID)
	lease, ok := r.claim(ctx, src)
	if !ok {
		return PollResult{}, ErrPollInFlight
	}
	defer r.release(ctx, src, lease)
	return r.roundOnce(ctx, src, true, lease)
}

func (r *Poller) round(ctx context.Context, src *store.Source, lease *pollLease) {
	if _, err := r.roundOnce(ctx, src, false, lease); err != nil {
		r.log.Warn("poll round failed", "source", src.Name, "namespace", src.NamespaceID, "err", err)
	}
}

// roundOnce 是一轮拉取的**唯一实现**（定时轮询与「立即拉取一次」都走这里）；manual 只改
// 一件事：不写 next_fire_at（排期不被手动触发重置，成功与失败都是）。
func (r *Poller) roundOnce(ctx context.Context, src *store.Source, manual bool, lease *pollLease) (PollResult, error) {
	started := r.now()
	cfg := r.configOf(src)
	out := store.PollOutcome{PolledAt: started.Unix(), Cursor: src.PollCursor, KeepNextFire: manual}
	res := PollResult{}
	fetched, err := r.fetch(ctx, src, cfg)
	res.NotModified = fetched.notModified
	if err == nil && !fetched.notModified {
		r.renew(ctx, src, lease)
		var items []any
		var hashed, missing int
		if items, err = r.items(cfg, fetched.doc); err == nil {
			res.Items = len(items)
			res.Created, res.Duplicates, hashed, missing, err = r.ingest(ctx, src, cfg, items, lease)
		}
		if err == nil {
			r.warnDelivery(src, cfg, hashed, missing, fetched.validated)
		}
	}
	if err != nil {
		out.Failures = src.ConsecutiveFailures + 1
		out.Error = err.Error()
		out.NextFire = r.failureNextFire(src, started, out.Failures, fetched.retryAfter)
		r.log.Warn("poll failed", "source", src.Name, "namespace", src.NamespaceID, "failures", out.Failures, "err", err)
	} else {
		out.Success = true
		out.Cursor = fetched.cursor
		out.NextFire = r.successNextFire(src, started)
		res.Cursor = fetched.cursor
		res.CursorAdvanced = fetched.cursor != src.PollCursor
	}
	res.DurationMs = r.now().Sub(started).Milliseconds()
	if err := r.db.MarkSourcePolled(ctx, src.ID, out); err != nil {
		r.log.Warn("poll status write failed", "source", src.Name, "err", err)
	}
	return res, err
}

func (r *Poller) successNextFire(src *store.Source, now time.Time) int64 {
	next, err := sourcespec.NextPollTime(src.Config, now)
	if err != nil || next.IsZero() {
		return now.Add(pollNeverFire).Unix()
	}
	return next.Unix()
}

func (r *Poller) failureNextFire(src *store.Source, now time.Time, failures int, retry time.Duration) int64 {
	if retry > 0 {
		return now.Add(capDelay(retry)).Unix()
	}
	curve := backoff.Options{Base: pollInterval(src, now), Max: pollBackoffCap, Factor: 2}
	delay := capDelay(curve.Delay(max(failures, 1) - 1)) // 30min 先作用于基数，否则失败次数继续翻倍后 ±10% 也拉不回封顶以内（抖动在封顶档全被裁掉）
	delay += time.Duration(int64(delay) * pollJitterPermille(src) / 1000)
	return now.Add(capDelay(delay)).Unix()
}

func capDelay(d time.Duration) time.Duration {
	if d <= 0 || d > pollBackoffCap {
		return pollBackoffCap
	}
	return d
}

func pollInterval(src *store.Source, now time.Time) time.Duration {
	next, err := sourcespec.NextPollTime(src.Config, now)
	if err != nil || !next.After(now) {
		return pollBackoffCap
	}
	after, err := sourcespec.NextPollTime(src.Config, next)
	if err != nil || !after.After(next) {
		return pollBackoffCap
	}
	return capDelay(after.Sub(next))
}

// pollJitterPermille：按「命名空间+源名」确定的 ±10%（-100..+100‰）；同源恒定 ⇒ 等比曲线的倍率不变（单调性不破），异源错开。
func pollJitterPermille(src *store.Source) int64 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(src.NamespaceID + "\x00" + src.Name))
	return int64(h.Sum32()%201) - 100
}

func (r *Poller) items(cfg sourcespec.Config, doc any) ([]any, error) {
	path := "."
	if cfg.Envelope != nil && cfg.Envelope.Items != "" {
		path = cfg.Envelope.Items
	}
	items, ok := sourcespec.LookupItems(doc, path)
	if !ok {
		return nil, pollErr(PollCodeBadResponse, "poll: 响应里的 %q 不是数组（envelope.items 写错，或该轮没有事件）", path)
	}
	if len(items) > cfg.MaxItems {
		return nil, pollErr(PollCodeBadResponse, "poll: item 数 %d 超过 maxItems %d（不截断，本轮失败）", len(items), cfg.MaxItems)
	}
	return items, nil
}

func (r *Poller) ingest(ctx context.Context, src *store.Source, cfg sourcespec.Config, items []any, lease *pollLease) (created, duplicates, hashed, missing int, err error) {
	for i, item := range items {
		r.renewIfDue(ctx, src, lease)
		in, key, err := inputFor(src, cfg, item)
		if err != nil {
			return created, duplicates, hashed, missing, pollErr(PollCodeBadResponse, "poll: 第 %d 条 item 不合法: %v", i, err)
		}
		switch key {
		case pollKeyHash:
			hashed++
		case pollKeyNone:
			missing++
		}
		receipt, err := r.services.Ingest(ctx, in)
		if err != nil {
			return created, duplicates, hashed, missing, pollWrap(PollCodeFailed, fmt.Errorf("poll: 第 %d 条 item 入站失败: %w", i, err))
		}
		if receipt != nil && receipt.Duplicate { // 去重口径以入库回执为准
			duplicates++
		} else {
			created++
		}
	}
	return created, duplicates, hashed, missing, nil
}
