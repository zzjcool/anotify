package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/artifact"
)

// TestRunResumePreChecksReportsFacts 钉住节点侧 preCheck 的求值口径（#862）：
// 退出码 0 = 满足，非零 = 不满足且带退出码，脚本跑在任务目录里。
func TestRunResumePreChecksReportsFacts(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "pr-state"), []byte("OPEN"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := runResumePreChecks(context.Background(), dir, os.Environ(), []artifact.PreCheck{
		{Name: "pr-still-open", Run: `test "$(cat pr-state)" = OPEN`},
		{Name: "branch-moved", Run: "echo stale; exit 3"},
	}, 5*time.Second)
	if len(got) != 2 {
		t.Fatalf("每条声明都要有一条事实，实际 %+v", got)
	}
	if got[0].Name != "pr-still-open" || !got[0].OK {
		t.Fatalf("满足的条件必须如实报 ok：%+v", got[0])
	}
	if got[1].Name != "branch-moved" || got[1].OK {
		t.Fatalf("非零退出必须报 not ok：%+v", got[1])
	}
	if got[1].ExitCode == nil || *got[1].ExitCode != 3 {
		t.Fatalf("要如实上报退出码：%+v", got[1])
	}
	if !strings.Contains(got[1].Detail, "stale") {
		t.Fatalf("detail 要带输出尾巴，实际 %q", got[1].Detail)
	}
}

// TestRunResumePreCheckTimeoutIsBounded 钉住超时：条件跑不完就是不满足，
// 不能把它变成一条永不结束的失败任务（#862）。
func TestRunResumePreCheckTimeoutIsBounded(t *testing.T) {
	start := time.Now()
	got := runResumePreChecks(context.Background(), t.TempDir(), os.Environ(), []artifact.PreCheck{
		{Name: "hangs", Run: "sleep 30"},
	}, 100*time.Millisecond)
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("超时必须及时收口，实际用了 %s", elapsed)
	}
	if len(got) != 1 || got[0].OK {
		t.Fatalf("超时必须报 not ok：%+v", got)
	}
	if !strings.Contains(got[0].Detail, "超时") {
		t.Fatalf("detail 要说明超时，实际 %q", got[0].Detail)
	}
}

func TestRunResumePreChecksEmptyIsNil(t *testing.T) {
	if got := runResumePreChecks(context.Background(), t.TempDir(), os.Environ(), nil, time.Second); got != nil {
		t.Fatalf("没声明 preCheck 时不该产出事实：%+v", got)
	}
}
