package store

import "testing"

func TestBackoffExportsKeepTheSecondLadder(t *testing.T) {
	cases := []struct {
		name string
		fn   func(int) int64
		want []int64
	}{
		{"RetryBackoff", RetryBackoff, []int64{5, 5, 10, 20, 40, 80, 160, 300, 300}},
		{"StaleConfigBackoff", StaleConfigBackoff, []int64{5, 5, 10, 20, 40, 60, 60, 60}},
		{"SlotUnavailableBackoff", SlotUnavailableBackoff, []int64{5, 5, 10, 20, 40, 60, 60, 60}},
	}
	for _, tc := range cases {
		for attempt, want := range tc.want {
			if got := tc.fn(attempt); got != want {
				t.Fatalf("%s(%d) = %d，期望 %d（共享退避换成 Duration 曲线后秒级数值必须逐条不变）", tc.name, attempt, got, want)
			}
		}
	}
	if got, want := LostLeaseRequeueBackoff(2), int64(15); got != want {
		t.Fatalf("LostLeaseRequeueBackoff(2) = %d，期望 %d（RetryBackoff(2)=10 + LeaseTermGrace=5）", got, want)
	}
	if LockUnavailableBackoffSec != 15 {
		t.Fatalf("LockUnavailableBackoffSec = %d，期望 15", LockUnavailableBackoffSec)
	}
}
