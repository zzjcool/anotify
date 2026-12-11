package mutfix

import "testing"

func TestBucketLower(t *testing.T) {
	if got := bucket(4); got != 1 {
		t.Fatalf("bucket(4) = %d，想 1", got)
	}
}
