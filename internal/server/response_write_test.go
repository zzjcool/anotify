package server

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type failingResponseWriter struct {
	header http.Header
	code   int
}

func (w *failingResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = http.Header{}
	}
	return w.header
}

func (w *failingResponseWriter) Write([]byte) (int, error) { return 0, errors.New("client gone") }

func (w *failingResponseWriter) WriteHeader(code int) { w.code = code }

func captureDefaultLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func TestWriteRawBodyWarnsWhenClientWriteFails(t *testing.T) {
	buf := captureDefaultLog(t)
	w := &failingResponseWriter{}
	w.Header().Set(requestIDHeader, "req-write-fail")

	writeRawBody(w, []byte("payload"))

	logs := buf.String()
	if !strings.Contains(logs, "server.response_write_failed") {
		t.Fatalf("响应体写失败必须留下 event=server.response_write_failed 的 WARN，实际日志：%q", logs)
	}
	if !strings.Contains(logs, "req-write-fail") {
		t.Fatalf("WARN 必须带 request_id，实际日志：%q", logs)
	}
}

func TestWriteJSONWarnsWhenEncodeFails(t *testing.T) {
	buf := captureDefaultLog(t)
	w := &failingResponseWriter{}

	writeJSON(w, http.StatusOK, make(chan int))

	logs := buf.String()
	if !strings.Contains(logs, "server.response_write_failed") {
		t.Fatalf("JSON 编码失败必须留下 event=server.response_write_failed 的 WARN，实际日志：%q", logs)
	}
	if w.code != http.StatusOK {
		t.Fatalf("status = %d, 期望 %d（编码失败不改已写出的状态码）", w.code, http.StatusOK)
	}
}

func TestWriteRawBodyDoesNotLogOnSuccess(t *testing.T) {
	buf := captureDefaultLog(t)
	rr := httptest.NewRecorder()

	writeRawBody(rr, []byte("ok"))

	if buf.Len() != 0 {
		t.Fatalf("写成功不该产生日志，实际：%q", buf.String())
	}
	if got := rr.Body.String(); got != "ok" {
		t.Fatalf("body = %q, 期望 %q", got, "ok")
	}
}
