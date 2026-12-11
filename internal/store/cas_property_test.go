package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"pgregory.net/rapid"
)

func casSystemConfig(ttl int64) *SystemConfig {
	return &SystemConfig{RetentionEventTTLSec: ttl, RetentionTaskTTLSec: ttl, RetentionResultTTLSec: ttl}
}

func TestSystemConfigCASModel(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		db, err := Open(":memory:")
		if err != nil {
			rt.Fatalf("open: %v", err)
		}
		defer db.Close()
		ctx := context.Background()
		start, err := db.GetSystemConfig(ctx)
		if err != nil {
			rt.Fatalf("get system config: %v", err)
		}
		writers := rapid.IntRange(1, 4).Draw(rt, "writers")
		belief := make([]int64, writers)
		for i := range belief {
			belief[i] = start.ResourceVersion
		}
		ops := rapid.SliceOfN(rapid.IntRange(0, writers-1), 1, 24).Draw(rt, "ops")
		current, successes := start.ResourceVersion, int64(0)
		lastTTL := start.RetentionEventTTLSec

		for step, w := range ops {
			ttl := rapid.Int64Range(0, 1000).Draw(rt, fmt.Sprintf("ttl-%d", step))
			before := current
			writeErr := db.PutSystemConfig(ctx, casSystemConfig(ttl), belief[w])
			after, err := db.GetSystemConfig(ctx)
			if err != nil {
				rt.Fatalf("step %d: get system config: %v", step, err)
			}
			if after.ResourceVersion < before {
				rt.Fatalf("step %d: 读到的 resourceVersion 回退了：%d -> %d", step, before, after.ResourceVersion)
			}
			if belief[w] != before {
				if !errors.Is(writeErr, ErrResourceVersionConflict) {
					rt.Fatalf("step %d: writer %d 带过期 rv %d（当前 %d）必须报冲突，得到 %v",
						step, w, belief[w], before, writeErr)
				}
				if after.ResourceVersion != before {
					rt.Fatalf("step %d: 失败的写推进了 resourceVersion：%d -> %d", step, before, after.ResourceVersion)
				}
				if after.RetentionEventTTLSec != lastTTL {
					rt.Fatalf("step %d: 失败的写改了配置值：%d -> %d（丢更新的反面）", step, lastTTL, after.RetentionEventTTLSec)
				}
				continue
			}
			if writeErr != nil {
				rt.Fatalf("step %d: writer %d 带当前 rv %d 的写失败了: %v", step, w, belief[w], writeErr)
			}
			if after.ResourceVersion != before+1 {
				rt.Fatalf("step %d: 成功的写让 rv %d -> %d，want %d", step, before, after.ResourceVersion, before+1)
			}
			if after.RetentionEventTTLSec != ttl {
				rt.Fatalf("step %d: 成功的写丢了更新：库里 %d, 期望 %d", step, after.RetentionEventTTLSec, ttl)
			}
			current = after.ResourceVersion
			belief[w] = current
			lastTTL = ttl
			successes++
		}

		final, err := db.GetSystemConfig(ctx)
		if err != nil {
			rt.Fatalf("final get: %v", err)
		}
		if final.ResourceVersion != start.ResourceVersion+successes {
			rt.Fatalf("最终 rv = %d, want %d（= 起始 %d + 成功写 %d 次）",
				final.ResourceVersion, start.ResourceVersion+successes, start.ResourceVersion, successes)
		}
		if final.RetentionEventTTLSec != lastTTL {
			rt.Fatalf("最终值 = %d, want %d（最后一次成功写的值）", final.RetentionEventTTLSec, lastTTL)
		}
	})
}

func TestSystemConfigCASConcurrentSingleWinner(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	start, err := db.GetSystemConfig(ctx)
	if err != nil {
		t.Fatalf("get system config: %v", err)
	}
	const writers = 8
	errs := make([]error, writers)
	begin := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-begin
			errs[i] = db.PutSystemConfig(ctx, casSystemConfig(int64(i+1)), start.ResourceVersion)
		}(i)
	}
	close(begin)
	wg.Wait()
	successes, conflicts := 0, 0
	for i, err := range errs {
		switch {
		case err == nil:
			successes++
		case errors.Is(err, ErrResourceVersionConflict):
			conflicts++
		default:
			t.Fatalf("writer %d 的错误既不是成功也不是冲突: %v", i, err)
		}
	}
	if successes != 1 || conflicts != writers-1 {
		t.Fatalf("同一 rv 的 %d 个并发写：成功 %d / 冲突 %d，want 成功 1 / 冲突 %d", writers, successes, conflicts, writers-1)
	}
	final, err := db.GetSystemConfig(ctx)
	if err != nil {
		t.Fatalf("final get: %v", err)
	}
	if final.ResourceVersion != start.ResourceVersion+1 {
		t.Fatalf("最终 rv = %d, want %d", final.ResourceVersion, start.ResourceVersion+1)
	}
	if final.RetentionEventTTLSec < 1 || final.RetentionEventTTLSec > writers {
		t.Fatalf("最终值 = %d，不是任何一个写者的值", final.RetentionEventTTLSec)
	}
}

func TestSystemConfigCASRejectsMissingAndStale(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	if err := db.PutSystemConfig(ctx, casSystemConfig(1), 0); !errors.Is(err, ErrResourceVersionRequired) {
		t.Fatalf("缺 rv 的写 = %v, want ErrResourceVersionRequired", err)
	}
	start, err := db.GetSystemConfig(ctx)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if err := db.PutSystemConfig(ctx, casSystemConfig(2), start.ResourceVersion+7); !errors.Is(err, ErrResourceVersionConflict) {
		t.Fatalf("未来 rv 的写 = %v, want ErrResourceVersionConflict", err)
	}
	if err := db.PutSystemConfig(ctx, casSystemConfig(2), start.ResourceVersion); err != nil {
		t.Fatalf("当前 rv 的写: %v", err)
	}
	if err := db.PutSystemConfig(ctx, casSystemConfig(3), start.ResourceVersion); !errors.Is(err, ErrResourceVersionConflict) {
		t.Fatalf("重放过期 rv 的写 = %v, want ErrResourceVersionConflict", err)
	}
	final, err := db.GetSystemConfig(ctx)
	if err != nil {
		t.Fatalf("final get: %v", err)
	}
	if final.RetentionEventTTLSec != 2 || final.ResourceVersion != start.ResourceVersion+1 {
		t.Fatalf("最终 = %+v, want 值 2 / rv %d", final, start.ResourceVersion+1)
	}
}

func TestResourceVersionRoundTripProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		uid := rapid.StringMatching(`[A-Za-z0-9_-]{1,24}`).Draw(rt, "uid")
		rev := rapid.Int64Range(1, 1<<40).Draw(rt, "rev")
		gotUID, gotRev, err := parseResourceVersion(ResourceVersion(uid, rev))
		if err != nil {
			rt.Fatalf("parse(ResourceVersion(%q, %d)) 报错: %v", uid, rev, err)
		}
		if gotUID != uid || gotRev != rev {
			rt.Fatalf("往返 = (%q, %d), want (%q, %d)", gotUID, gotRev, uid, rev)
		}
	})
}

func TestResourceVersionRejectsMalformedTokens(t *testing.T) {
	cases := map[string]string{
		"空串":        "",
		"少了前缀":      "uid:1",
		"错前缀":       "rv2:uid:1",
		"多了字段":      "rv1:uid:1:2",
		"rev 为零":    "rv1:uid:0",
		"rev 为负":    "rv1:uid:-1",
		"rev 前导零":   "rv1:uid:01",
		"rev 非数字":   "rv1:uid:1x",
		"uid 为空":    "rv1::1",
		"uid 含空白":   "rv1:u id:1",
		"uid 含 NUL": "rv1:u\x00id:1",
	}
	for name, token := range cases {
		t.Run(name, func(t *testing.T) {
			if _, _, err := parseResourceVersion(token); err == nil {
				t.Fatalf("坏令牌 %q 被接受了", token)
			}
		})
	}
}
