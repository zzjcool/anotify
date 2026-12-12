//go:build !anotify_debug

// Package assert 是 debug-only 不变量断言层（#1174）：release 构建下两个入口都是空函数。
package assert

const Enabled = false

func Assert(cond bool, invariant, format string, args ...any) {
	_, _, _ = cond, invariant, format
	_ = args
}

func Must(err error, invariant string) {
	_, _ = err, invariant
}
