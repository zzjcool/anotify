package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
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

func selftestRecorder(code int, body string) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	rr.Code = code
	_, _ = rr.Body.WriteString(body)
	return rr
}

func selftestStatusBody(kind, reason string) string {
	return fmt.Sprintf(`{"kind":%q,"reason":%q}`, kind, reason)
}

func TestTrReasonHelperSelfTestGreen(t *testing.T) {
	rec := &failRecorder{}
	doc := trReason(rec, selftestRecorder(http.StatusNotFound, selftestStatusBody(kindStatus, "not_found")), http.StatusNotFound, "not_found")
	if len(rec.msgs) != 0 {
		t.Fatalf("trReason 绿侧：合法输入下不该记录失败，实际 %q", rec.msgs)
	}
	if doc["reason"] != "not_found" {
		t.Fatalf("trReason 绿侧：返回的文档丢了 reason，实际 %v", doc)
	}
}

func TestTrReasonHelperSelfTestStatusMismatch(t *testing.T) {
	rec := &failRecorder{}
	trReason(rec, selftestRecorder(http.StatusInternalServerError, selftestStatusBody(kindStatus, "not_found")), http.StatusNotFound, "not_found")
	if len(rec.msgs) == 0 {
		t.Fatal("trReason 红侧：状态码不符时没有记录到失败（判据可能被改成了恒真）")
	}
	if got := rec.recorded(); !strings.Contains(got, "status = ") {
		t.Fatalf("trReason 红侧：失败消息里没有 %q，实际 %q", "status = ", got)
	}
}

func TestTrReasonHelperSelfTestKindMismatch(t *testing.T) {
	rec := &failRecorder{}
	trReason(rec, selftestRecorder(http.StatusNotFound, selftestStatusBody(kindNode, "not_found")), http.StatusNotFound, "not_found")
	if len(rec.msgs) == 0 {
		t.Fatal("trReason 红侧：kind 不是 Status 时没有记录到失败（判据可能被改成了恒真）")
	}
	if got := rec.recorded(); !strings.Contains(got, "kind = ") {
		t.Fatalf("trReason 红侧：失败消息里没有 %q，实际 %q", "kind = ", got)
	}
}

func TestTrReasonHelperSelfTestReasonMismatch(t *testing.T) {
	rec := &failRecorder{}
	trReason(rec, selftestRecorder(http.StatusNotFound, selftestStatusBody(kindStatus, "not_found")), http.StatusNotFound, "bad_request")
	if len(rec.msgs) == 0 {
		t.Fatal("trReason 红侧：reason 不匹配时没有记录到失败（判据可能被改成了恒真）")
	}
	if got := rec.recorded(); !strings.Contains(got, "reason = ") {
		t.Fatalf("trReason 红侧：失败消息里没有 %q，实际 %q", "reason = ", got)
	}
}

func TestNsrReasonHelperSelfTestGreen(t *testing.T) {
	rec := &failRecorder{}
	obj := nsrReason(rec, selftestRecorder(http.StatusNotFound, selftestStatusBody(kindStatus, "not_found")), http.StatusNotFound, "not_found")
	if len(rec.msgs) != 0 {
		t.Fatalf("nsrReason 绿侧：合法输入下不该记录失败，实际 %q", rec.msgs)
	}
	if obj["reason"] != "not_found" {
		t.Fatalf("nsrReason 绿侧：返回的对象丢了 reason，实际 %v", obj)
	}
}

func TestNsrReasonHelperSelfTestCodeMismatch(t *testing.T) {
	rec := &failRecorder{}
	nsrReason(rec, selftestRecorder(http.StatusInternalServerError, selftestStatusBody(kindStatus, "not_found")), http.StatusNotFound, "not_found")
	if len(rec.msgs) == 0 {
		t.Fatal("nsrReason 红侧：状态码不符时没有记录到失败（判据可能被改成了恒真）")
	}
	if got := rec.recorded(); !strings.Contains(got, "want 404") {
		t.Fatalf("nsrReason 红侧：失败消息里没有 %q，实际 %q", "want 404", got)
	}
}

func TestNsrReasonHelperSelfTestReasonMismatch(t *testing.T) {
	rec := &failRecorder{}
	nsrReason(rec, selftestRecorder(http.StatusNotFound, selftestStatusBody(kindStatus, "not_found")), http.StatusNotFound, "bad_request")
	if len(rec.msgs) == 0 {
		t.Fatal("nsrReason 红侧：reason 不匹配时没有记录到失败（判据可能被改成了恒真）")
	}
	if got := rec.recorded(); !strings.Contains(got, "Status.reason = ") {
		t.Fatalf("nsrReason 红侧：失败消息里没有 %q，实际 %q", "Status.reason = ", got)
	}
}

func TestNsrReasonHelperSelfTestKindMismatch(t *testing.T) {
	rec := &failRecorder{}
	nsrReason(rec, selftestRecorder(http.StatusNotFound, selftestStatusBody(kindNode, "not_found")), http.StatusNotFound, "not_found")
	if len(rec.msgs) == 0 {
		t.Fatal("nsrReason 红侧：kind 不是 Status 时没有记录到失败（判据可能被改成了恒真）")
	}
	if got := rec.recorded(); !strings.Contains(got, "Status.kind = ") {
		t.Fatalf("nsrReason 红侧：失败消息里没有 %q，实际 %q", "Status.kind = ", got)
	}
}

func TestRequireProblemHelperSelfTestGreen(t *testing.T) {
	rec := &failRecorder{}
	requireProblem(rec, "ref 指向不存在的 schema", []string{"node 引用的 capability 不存在", "其它错误"}, "capability 不存在")
	if len(rec.msgs) != 0 {
		t.Fatalf("requireProblem 绿侧：problems 里有目标子串时不该记录失败，实际 %q", rec.msgs)
	}
}

func TestRequireProblemHelperSelfTestMissing(t *testing.T) {
	for _, problems := range [][]string{nil, {"其它错误"}} {
		rec := &failRecorder{}
		requireProblem(rec, "ref 指向不存在的 schema", problems, "capability 不存在")
		if len(rec.msgs) == 0 {
			t.Fatalf("requireProblem 红侧：problems=%v 里没有目标子串却没有记录到失败（判据可能被改成了恒真）", problems)
		}
		if got := rec.recorded(); !strings.Contains(got, "没有被抓到") {
			t.Fatalf("requireProblem 红侧：失败消息里没有 %q，实际 %q", "没有被抓到", got)
		}
	}
}
