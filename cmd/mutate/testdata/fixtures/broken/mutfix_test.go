package mutfix

import "testing"

func TestBucketAlwaysRed(t *testing.T) {
	if got := bucket(4); got != 99 {
		t.Fatalf("这个夹具的基线必须永远是红的：got %d", got)
	}
}
