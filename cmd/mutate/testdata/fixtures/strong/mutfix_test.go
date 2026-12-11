package mutfix

import "testing"

func TestBucket(t *testing.T) {
	seen = 0
	if got := bucket(4); got != 1 {
		t.Fatalf("bucket(4) = %d，想 1", got)
	}
	if got := bucket(5); got != 2 {
		t.Fatalf("bucket(5) = %d，想 2", got)
	}
	if seen == 0 {
		t.Fatalf("record 的副作用没有发生：seen = %d", seen)
	}
}
