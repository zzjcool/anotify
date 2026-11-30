package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestWriteCASErrorSeesJoinedAPIError 钉住 writeCASError 用 errors.As 的**动机**：CAS 链路的
// 错误可能被 errors.Join 包成 `Unwrap() []error`，手写的 type switch / 旧的 asAPIError
// 只看单链 Unwrap，会漏掉 join 里的 *apiError，把 409 降级成 500（#806 / #806 review）。
func TestWriteCASErrorSeesJoinedAPIError(t *testing.T) {
	joined := errors.Join(
		errors.New("store: 前置查询失败"),
		errStatus(http.StatusBadRequest, reasonResourceVersionConflict, "resourceVersion mismatch"),
	)
	rec := httptest.NewRecorder()
	if !writeCASError(rec, joined) {
		t.Fatal("errors.Join 里的 CAS apiError 没被识别：join 的错误链被漏掉")
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d, want 400（join 里的 CAS 错误必须按 400 出）", rec.Code)
	}
	var doc map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("响应体不是 JSON: %v (body=%s)", err, rec.Body.String())
	}
	if doc["kind"] != kindStatus {
		t.Fatalf("kind = %v, want %q（CAS 错误仍走 Status 信封）", doc["kind"], kindStatus)
	}
	if doc["reason"] != reasonResourceVersionConflict {
		t.Fatalf("reason = %v, want %q", doc["reason"], reasonResourceVersionConflict)
	}
}

// TestWriteCASErrorLeavesNonCASErrorsToCaller 是上一条的反面：join 里只有**非 CAS** 的
// apiError 时必须交回调用方（返回 false），而不是在这里悄悄吞成一个 CAS 响应；join 里完全
// 不带 apiError 的真实故障仍按 500 出（不能让一个真实故障静默变成 200/400）。（#806 review）
func TestWriteCASErrorLeavesNonCASErrorsToCaller(t *testing.T) {
	joined := errors.Join(
		errors.New("store: 写失败"),
		errStatus(http.StatusBadRequest, reasonBadRequest, "bad field"),
	)
	if writeCASError(httptest.NewRecorder(), joined) {
		t.Fatal("非 CAS 的 apiError 被 writeCASError 当成自己的错误处理了")
	}
	rec := httptest.NewRecorder()
	if !writeCASError(rec, errors.Join(errors.New("boom"), errors.New("also boom"))) {
		t.Fatal("不带 apiError 的错误应在这里写成 500")
	}
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d, want 500", rec.Code)
	}
}
