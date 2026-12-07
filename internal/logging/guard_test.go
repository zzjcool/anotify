package logging

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

// TestRunGuardedRecoversPanicAndLogsStack 钉住 #948 的 panic 隔离契约：自起 goroutine 里的
// panic 变成一条带 goroutine 名与栈的 ERROR，fn 之后的代码照常执行（进程存活）。
//
// 变异取证：把 recover 去掉，本用例以 panic 终止整包 —— 那正是「中枢一次 nil 解引用 =
// 全进程退出、日志里没有一条说是哪个 handler」的现场。
func TestRunGuardedRecoversPanicAndLogsStack(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	ran := false
	RunGuarded(log, "test.goroutine", func() {
		panic("boom-948")
	})
	RunGuarded(log, "test.goroutine", func() { ran = true })
	if !ran {
		t.Fatal("panic 之后的 goroutine（以及后续调用）必须照常跑")
	}

	out := buf.String()
	if !strings.Contains(out, `event=runtime.goroutine.panic`) {
		t.Fatalf("缺 event=runtime.goroutine.panic：%s", out)
	}
	if !strings.Contains(out, "goroutine=test.goroutine") {
		t.Fatalf("缺 goroutine 名（日志要能指认是谁 panic 的）：%s", out)
	}
	if !strings.Contains(out, "boom-948") || !strings.Contains(out, "stack=") {
		t.Fatalf("缺 panic 值或栈：%s", out)
	}
}

// TestRunGuardedDefaultsNilLogger 保证 nil logger 不过早炸：这层包装自己不该成为新的
// panic 源（slog.Default() 是既有约定）。
func TestRunGuardedDefaultsNilLogger(t *testing.T) {
	RunGuarded(nil, "test.nil_logger", func() { panic("boom-nil") })
}
