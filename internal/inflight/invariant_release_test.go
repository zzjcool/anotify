//go:build !anotify_debug

package inflight

import "testing"

func TestBookkeepingInvariantIsInertInRelease(t *testing.T) {
	t.Parallel()
	table := New[int, string](WithName("release"), WithMax(1))
	table.TryAcquire(1, "a")
	table.TryAcquire(2, "b")
	if table.Len() != 1 {
		t.Fatalf("上限 1 的表不该持有 %d 条", table.Len())
	}
	table.items[2] = &entry[string]{value: "b"}
	table.assertBookkeepingLocked()
}
