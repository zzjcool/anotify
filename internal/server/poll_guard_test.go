package server

import (
	"testing"
	"time"
)

func TestPollGuardIndependentFlows(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	g := newPollGuard(defaultPollInterval)
	g.now = func() time.Time { return now }

	if ok, _ := g.allow(pollFlowCLI, "sid"); !ok {
		t.Fatal("首次 poll 应放行")
	}
	if ok, _ := g.allow(pollFlowPasskey, "sid"); !ok {
		t.Fatal("另一个流程的同名 session 不应被 CLI 的轮询限流（#947）")
	}
	ok, wait := g.allow(pollFlowCLI, "sid")
	if ok {
		t.Fatal("同流程 + 同 session 的过快 poll 应被拒")
	}
	if want := time.Duration(float64(defaultPollInterval) * 0.8); wait != want {
		t.Errorf("剩余等待=%v want %v", wait, want)
	}
	now = now.Add(defaultPollInterval)
	if ok, _ := g.allow(pollFlowCLI, "sid"); !ok {
		t.Fatal("间隔过后应重新放行")
	}
}

func TestPollGuardPerInstance(t *testing.T) {
	a := newPollGuard(defaultPollInterval)
	b := newPollGuard(defaultPollInterval)
	now := time.Unix(1_700_000_000, 0)
	a.now = func() time.Time { return now }
	b.now = func() time.Time { return now }

	if ok, _ := a.allow(pollFlowCLI, "sid"); !ok {
		t.Fatal("首次 poll 应放行")
	}
	if ok, _ := b.allow(pollFlowCLI, "sid"); !ok {
		t.Fatal("两个 app 实例的节流表必须互不共享（#947）")
	}
}

func TestPollGuardZeroIntervalDisablesThrottle(t *testing.T) {
	g := newPollGuard(0)
	for i := 0; i < 3; i++ {
		if ok, _ := g.allow(pollFlowPasskey, "sid"); !ok {
			t.Fatalf("interval=0 时第 %d 次 poll 不应被拒", i+1)
		}
	}
}
