//go:build anotify_debug

package assert

import (
	"errors"
	"strings"
	"testing"
)

func panics(t *testing.T, fn func()) (message string) {
	t.Helper()
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("debug 构建下违反不变量必须 panic")
		}
		message = toString(r)
	}()
	fn()
	return ""
}

func toString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	if e, ok := v.(error); ok {
		return e.Error()
	}
	return "non-string panic"
}

func TestDebugBuildPanicsWithNamedInvariant(t *testing.T) {
	if !Enabled {
		t.Fatal("`-tags anotify_debug` 下 Enabled 必须是 true")
	}
	message := panics(t, func() { Assert(false, "test.named", "槽位占用但没有租约") })
	for _, want := range []string{"test.named", "槽位占用但没有租约", "goroutine", "assert_debug_test.go"} {
		if !strings.Contains(message, want) {
			t.Fatalf("panic 消息要带 %q（具名不变量 + 详情 + 栈），实际：\n%s", want, message)
		}
	}
}

func TestDebugBuildAssertPassesAndMustPanics(t *testing.T) {
	Assert(true, "test.pass", "成立时不该 panic")
	Assert(1 == 1, "test.pass", "")
	Must(nil, "test.pass")
	message := panics(t, func() { Must(errors.New("派发前节点不是 online"), "dispatch.grant") })
	if !strings.Contains(message, "dispatch.grant") || !strings.Contains(message, "派发前节点不是 online") {
		t.Fatalf("Must 的 panic 消息要带不变量名与错误原文，实际：\n%s", message)
	}
}
