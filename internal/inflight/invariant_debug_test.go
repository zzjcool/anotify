//go:build anotify_debug

package inflight

import (
	"strings"
	"testing"
)

func TestBookkeepingInvariantPanicsInDebug(t *testing.T) {
	t.Parallel()
	table := New[int, string](WithName("debug"), WithMax(1))
	table.TryAcquire(1, "a")
	table.assertBookkeepingLocked()

	table.items[2] = &entry[string]{value: "b"}
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("超出上限的在飞表必须在不变量里 panic")
		}
		if msg, _ := r.(string); !strings.Contains(msg, InvariantBookkeeping) {
			t.Fatalf("panic 要带具名不变量 %q，实际：%v", InvariantBookkeeping, r)
		}
	}()
	table.assertBookkeepingLocked()
}
