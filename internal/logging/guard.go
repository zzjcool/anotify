package logging

import (
	"fmt"
	"log/slog"
	"runtime/debug"
)

// RunGuarded 在**自起**的 goroutine 上跑 fn：panic 折成一条带栈的 ERROR，进程继续（#948）。
//
// 只包 go 语句自己起的 goroutine。net/http 的入口已有它自己的 recover（会打自己的栈并
// 关掉那条连接），在 handler 里再包一层会遮住它。
func RunGuarded(log *slog.Logger, goroutine string, fn func()) {
	if log == nil {
		log = slog.Default()
	}
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		log.Error("background goroutine panicked",
			"event", "runtime.goroutine.panic",
			"goroutine", goroutine,
			"panic", fmt.Sprint(r),
			"stack", string(debug.Stack()),
		)
	}()
	fn()
}
