package pkgspec

import (
	"fmt"
	"strings"
	"testing"
)

type testFailer interface {
	Helper()
	Fatalf(format string, args ...any)
}

type failRecorder struct{ msgs []string }

func (f *failRecorder) Helper() {}

func (f *failRecorder) Fatalf(format string, args ...any) {
	f.msgs = append(f.msgs, fmt.Sprintf(format, args...))
}

func (f *failRecorder) recorded() string { return strings.Join(f.msgs, "\n") }

func TestAssertCodeHelperSelfTestGreen(t *testing.T) {
	rec := &failRecorder{}
	assertCode(rec, errf(CodeInvalidPlaybook, "根布尔 values schema"), CodeInvalidPlaybook)
	if len(rec.msgs) != 0 {
		t.Fatalf("assertCode 绿侧：错误码相符时不该记录失败，实际 %q", rec.msgs)
	}
}

func TestAssertCodeHelperSelfTestNoError(t *testing.T) {
	rec := &failRecorder{}
	assertCode(rec, nil, CodeInvalidPlaybook)
	if len(rec.msgs) == 0 {
		t.Fatal("assertCode 红侧：没有错误时没有记录到失败（判据可能被改成了恒真）")
	}
	if got := rec.recorded(); !strings.Contains(got, "期望错误码") {
		t.Fatalf("assertCode 红侧：失败消息里没有 %q，实际 %q", "期望错误码", got)
	}
}

func TestAssertCodeHelperSelfTestCodeMismatch(t *testing.T) {
	rec := &failRecorder{}
	assertCode(rec, errf(CodeInvalidPlaybook, "根布尔 values schema"), CodeReleaseConflict)
	if len(rec.msgs) == 0 {
		t.Fatal("assertCode 红侧：错误码不符时没有记录到失败（判据可能被改成了恒真）")
	}
	if got := rec.recorded(); !strings.Contains(got, "错误码 = ") {
		t.Fatalf("assertCode 红侧：失败消息里没有 %q，实际 %q", "错误码 = ", got)
	}
}
