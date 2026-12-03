package auth

import (
	"testing"
	"time"
)

// 一次性凭证表的安全不变量（#598⑤）：签发/消费、用完即焚、TTL、按用户绑定、表满淘汰。
// 时钟注入是这套用例的全部意义：TTL 与淘汰都是「时间过去之后」的行为，sleep 既慢又不稳。

type stepUpClock struct{ t time.Time }

func (c *stepUpClock) now() time.Time { return c.t }

func (c *stepUpClock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newStepUpTestStore() (*stepUpStore, *stepUpClock) {
	s := newStepUpStore()
	c := &stepUpClock{t: time.Unix(1700000000, 0)}
	s.now = c.now
	return s, c
}

func TestStepUpStore_MintConsumeOnce(t *testing.T) {
	s, _ := newStepUpTestStore()
	token, err := s.mint("u1")
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	if token == "" {
		t.Fatal("mint 返回空凭证")
	}
	if err := s.consume("u1", token); err != nil {
		t.Fatalf("首次 consume 应成功: %v", err)
	}
	if err := s.consume("u1", token); err == nil {
		t.Fatal("凭证必须用完即焚：第二次 consume 仍放行")
	}
}

func TestStepUpStore_TTLExpiry(t *testing.T) {
	s, c := newStepUpTestStore()
	token, err := s.mint("u1")
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	c.advance(stepUpTTL - time.Second)
	if err := s.consume("u1", token); err != nil {
		t.Fatalf("TTL 内应有效（剩 1 秒）: %v", err)
	}

	expired, err := s.mint("u1")
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	c.advance(stepUpTTL + time.Second)
	if err := s.consume("u1", expired); err == nil {
		t.Fatal("超过 5 分钟 TTL 的凭证仍被放行")
	}
}

func TestStepUpStore_BindsToUser(t *testing.T) {
	s, _ := newStepUpTestStore()
	token, err := s.mint("u1")
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	if err := s.consume("u2", token); err == nil {
		t.Fatal("别人的凭证在本用户名下也应被拒（按用户绑定）")
	}
	// 失败的那次已经作废：换回原主也不能再用，避免把 consume 当枚举 oracle。
	if err := s.consume("u1", token); err == nil {
		t.Fatal("用户不匹配的一次尝试后，凭证必须已作废")
	}
}

func TestStepUpStore_RejectsEmptyToken(t *testing.T) {
	s, _ := newStepUpTestStore()
	if err := s.consume("u1", ""); err == nil {
		t.Fatal("空凭证必须拒绝")
	}
}

func TestStepUpStore_PrunesExpiredOnMint(t *testing.T) {
	s, c := newStepUpTestStore()
	if _, err := s.mint("u1"); err != nil {
		t.Fatalf("mint: %v", err)
	}
	c.advance(stepUpTTL + time.Second)
	if _, err := s.mint("u1"); err != nil {
		t.Fatalf("mint: %v", err)
	}
	if n := len(s.entries); n != 1 {
		t.Fatalf("签发时应清掉过期条目: 表里 %d 条, want 1", n)
	}
}

func TestStepUpStore_EvictsOldestWhenFull(t *testing.T) {
	s, c := newStepUpTestStore()
	oldest, err := s.mint("u1")
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	for i := 1; i < maxStepUps; i++ {
		c.advance(time.Millisecond)
		if _, err := s.mint("u1"); err != nil {
			t.Fatalf("mint %d: %v", i, err)
		}
	}
	if n := len(s.entries); n != maxStepUps {
		t.Fatalf("表应有 %d 条, 实际 %d", maxStepUps, n)
	}
	c.advance(time.Millisecond)
	if _, err := s.mint("u1"); err != nil {
		t.Fatalf("表满后 mint 应淘汰最老的一条而不是报错: %v", err)
	}
	if n := len(s.entries); n != maxStepUps {
		t.Fatalf("淘汰后表应仍有 %d 条, 实际 %d", maxStepUps, n)
	}
	if err := s.consume("u1", oldest); err == nil {
		t.Fatal("表满时应淘汰过期最早的凭证")
	}
}
