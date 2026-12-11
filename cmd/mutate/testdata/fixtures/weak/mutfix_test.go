package mutfix

import "testing"

func TestBucketLower(t *testing.T) {
	if got := Bucket(4); got != 1 {
		t.Fatalf("Bucket(4) = %d，想 1", got)
	}
}
