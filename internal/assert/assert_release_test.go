//go:build !anotify_debug

package assert

import (
	"errors"
	"testing"
)

func TestReleaseBuildStripsAssertions(t *testing.T) {
	if Enabled {
		t.Fatal("release 构建下 Enabled 必须是 false（否则 assert 块会被编译进生产二进制）")
	}
	Assert(false, "test.release", "这条不变量在 release 构建下不该有执行者")
	Assert(false, "test.release", "带参数 %d", 1)
	Must(errors.New("release 构建不该 panic"), "test.release")
}
