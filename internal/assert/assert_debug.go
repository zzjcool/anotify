//go:build anotify_debug

package assert

import (
	"fmt"
	"runtime/debug"
)

const Enabled = true

func Assert(cond bool, invariant, format string, args ...any) {
	if cond {
		return
	}
	panic(fmt.Sprintf("assert: invariant %q violated: %s\n%s",
		invariant, fmt.Sprintf(format, args...), debug.Stack()))
}

func Must(err error, invariant string) {
	if err == nil {
		return
	}
	panic(fmt.Sprintf("assert: invariant %q violated: %v\n%s", invariant, err, debug.Stack()))
}
