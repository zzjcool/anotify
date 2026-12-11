package mutfix

import "testing"

func TestSplit(t *testing.T) {
	q, r := Split(9)
	if q != 4 || r != 1 {
		t.Fatalf("Split(9) = %d, %d，想 4, 1", q, r)
	}
}
