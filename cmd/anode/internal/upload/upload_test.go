package upload

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zzjcool/anotify/cmd/anode/internal/backoff"
	"github.com/zzjcool/anotify/cmd/anode/internal/httpclient"
	"github.com/zzjcool/anotify/internal/protocol"
)

type captured struct {
	method, path, token, attempt, lease, artifactPath, contentType string
	body                                                           []byte
}

func newServer(t *testing.T, handler func(n int, c captured, w http.ResponseWriter)) (*httptest.Server, *[]captured) {
	t.Helper()
	var mu int32
	var records []captured
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		c := captured{
			method: r.Method, path: r.URL.Path,
			token:        r.Header.Get("Authorization"),
			attempt:      r.Header.Get(protocol.ArtifactHeaderAttempt),
			lease:        r.Header.Get(protocol.ArtifactHeaderLeaseID),
			artifactPath: r.Header.Get(protocol.ArtifactHeaderArtifactPath),
			contentType:  r.Header.Get("Content-Type"),
			body:         body,
		}
		records = append(records, c)
		handler(int(atomic.AddInt32(&mu, 1)), c, w)
	}))
	t.Cleanup(srv.Close)
	return srv, &records
}

func writeCopy(t *testing.T, content string) (string, string, int64) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "f.bin")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(content))
	return p, hex.EncodeToString(sum[:]), int64(len(content))
}

func okResponse(c captured) (int, map[string]any) {
	sha := strings.TrimPrefix(c.path, "/v1/node/tasks/t1/artifacts/")
	path, _ := protocol.DecodeArtifactPathHeader(c.artifactPath)
	return http.StatusCreated, map[string]any{
		"taskId": "t1", "attempt": 1, "path": path, "sha256": sha, "size": len(c.body),
	}
}

func TestUploadRejectsAllCredentialRedirects(t *testing.T) {
	for _, status := range []int{301, 302, 303, 307, 308} {
		for _, route := range []string{"same_origin", "different_port", "different_host", "tls_to_http"} {
			for _, policy := range []string{"default", "permissive"} {
				t.Run(fmt.Sprintf("%d/%s/%s", status, route, policy), func(t *testing.T) {
					local, sha, size := writeCopy(t, "payload")
					var firstRequests, secondRequests, redirectCalls atomic.Int32
					var credentialsOK atomic.Bool
					secondHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						secondRequests.Add(1)
						w.WriteHeader(http.StatusCreated)
						_ = json.NewEncoder(w).Encode(protocol.ArtifactUploadResponse{TaskID: "t1", Attempt: 1, Path: "a", SHA256: sha, Size: size})
					})
					second := httptest.NewServer(secondHandler)
					t.Cleanup(second.Close)
					target := second.URL + "/redirected"
					if route == "different_host" {
						target = strings.Replace(target, "127.0.0.1", "localhost", 1)
					} else if route == "same_origin" {
						target = "/redirected"
					}
					firstHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.URL.Path == "/redirected" {
							secondHandler.ServeHTTP(w, r)
							return
						}
						firstRequests.Add(1)
						credentialsOK.Store(r.Method == http.MethodPut &&
							r.Header.Get(protocol.EmitAuthHeader) == "Bearer private-node-token" &&
							r.Header.Get(protocol.ArtifactHeaderTaskToken) == "private-attempt-token")
						_, _ = io.Copy(io.Discard, r.Body)
						w.Header().Set("Location", target)
						w.WriteHeader(status)
						_, _ = io.WriteString(w, "<html>raw-upload-body-marker private-node-token private-attempt-token</html>")
					})
					var first *httptest.Server
					if route == "tls_to_http" {
						first = httptest.NewTLSServer(firstHandler)
					} else {
						first = httptest.NewServer(firstHandler)
					}
					t.Cleanup(first.Close)
					caller := first.Client()
					caller.Timeout = 3 * time.Second
					caller.Jar, _ = cookiejar.New(nil)
					if policy == "permissive" {
						caller.CheckRedirect = func(*http.Request, []*http.Request) error { redirectCalls.Add(1); return nil }
					}
					original := *caller
					client := &Client{BaseURL: first.URL, NodeToken: "private-node-token", HTTP: caller, Retries: 0}
					_, err := client.Upload(context.Background(), Request{TaskID: "t1", Attempt: 1, LeaseID: "lease-1", AttemptToken: "private-attempt-token", Path: "a", SHA256: sha, Size: size, LocalPath: local})
					var uploadErr *Error
					if !errors.As(err, &uploadErr) || uploadErr.Status != status || uploadErr.Code != "transport" {
						t.Errorf("redirect must fail with original HTTP %d, got %v", status, err)
					}
					if secondRequests.Load() != 0 {
						t.Errorf("Location target received %d requests; must be zero", secondRequests.Load())
					}
					if firstRequests.Load() != 1 || !credentialsOK.Load() || redirectCalls.Load() != 0 {
						t.Error("initial credential PUT or enforced redirect policy violated")
					}
					if client.HTTP != caller || caller.Transport != original.Transport || caller.Timeout != original.Timeout || caller.Jar != original.Jar || reflect.ValueOf(caller.CheckRedirect).Pointer() != reflect.ValueOf(original.CheckRedirect).Pointer() {
						t.Error("injected client settings were mutated")
					}
					assertUploadErrorSafe(t, err, "private-node-token", "private-attempt-token", "raw-upload-body-marker", "<html>")
				})
			}
		}
	}
}

// Check both ordinary error propagation and the public error fields.
func assertUploadErrorSafe(t *testing.T, err error, forbidden ...string) {
	t.Helper()
	var uploadErr *Error
	if !errors.As(err, &uploadErr) {
		t.Fatalf("expected upload failure, got %v", err)
	}
	encoded, marshalErr := json.Marshal(uploadErr)
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	for _, text := range []string{err.Error(), fmt.Sprint(err), fmt.Errorf("task HTTP failure: %w", err).Error(), fmt.Sprintf("%#v", uploadErr), string(encoded)} {
		for _, secret := range forbidden {
			if strings.Contains(text, secret) {
				t.Errorf("HTTP error exposed untrusted response value %q", secret)
				return
			}
		}
	}
}

func TestUploadHTTPErrorDoesNotEchoBody(t *testing.T) {
	for _, status := range []int{400, 401, 403, 409, 413, 500} {
		for _, format := range []string{"html", "known_code", "unknown_code"} {
			t.Run(fmt.Sprintf("%d/%s", status, format), func(t *testing.T) {
				local, sha, size := writeCopy(t, "payload")
				body := "<html>raw-upload-body-marker private-node-token private-attempt-token</html>"
				if format != "html" {
					code := protocol.ArtifactErrConflict
					if format == "unknown_code" {
						code = "raw-upload-body-marker private-node-token private-attempt-token"
					}
					encoded, err := json.Marshal(map[string]string{"error": code, "message": body, "reason": body, "details": body})
					if err != nil {
						t.Fatal(err)
					}
					body = string(encoded)
				}
				var credentialsOK atomic.Bool
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					credentialsOK.Store(r.Header.Get(protocol.EmitAuthHeader) == "Bearer private-node-token" && r.Header.Get(protocol.ArtifactHeaderTaskToken) == "private-attempt-token")
					_, _ = io.Copy(io.Discard, r.Body)
					w.WriteHeader(status)
					_, _ = io.WriteString(w, body)
				}))
				defer srv.Close()
				client := &Client{BaseURL: srv.URL, NodeToken: "private-node-token", HTTP: srv.Client(), Retries: 0}
				resp, err := client.Upload(context.Background(), Request{TaskID: "t1", Attempt: 1, LeaseID: "lease-1", AttemptToken: "private-attempt-token", Path: "a", SHA256: sha, Size: size, LocalPath: local})
				var uploadErr *Error
				if resp != nil || !errors.As(err, &uploadErr) || uploadErr.Status != status || uploadErr.Message == "" {
					t.Fatalf("expected original HTTP %d failure, got response=%+v err=%v", status, resp, err)
				}
				wantCode := "transport"
				if status == 401 || status == 403 {
					wantCode = "unauthorized"
				} else if format == "known_code" && (status == 400 || status == 409 || status == 413) {
					wantCode = protocol.ArtifactErrConflict
				}
				if uploadErr.Code != wantCode || !credentialsOK.Load() {
					t.Errorf("expected closed code %q and initial credentials", wantCode)
				}
				assertUploadErrorSafe(t, err, "private-node-token", "private-attempt-token", "raw-upload-body-marker", "<html>")
			})
		}
	}
}

func TestUploadMalformedLocationDoesNotEchoCredentials(t *testing.T) {
	for _, policy := range []string{"default", "permissive"} {
		t.Run(policy, func(t *testing.T) {
			local, sha, size := writeCopy(t, "payload")
			var targetRequests, redirectCalls atomic.Int32
			target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { targetRequests.Add(1) }))
			defer target.Close()
			var credentialsOK atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				credentialsOK.Store(r.Header.Get(protocol.EmitAuthHeader) == "Bearer private-node-token" && r.Header.Get(protocol.ArtifactHeaderTaskToken) == "private-attempt-token")
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Location", target.URL+"/private-node-token/private-attempt-token/%zz")
				w.WriteHeader(http.StatusFound)
				_, _ = io.WriteString(w, "<html>raw-upload-body-marker</html>")
			}))
			defer srv.Close()
			caller := srv.Client()
			if policy == "permissive" {
				caller.CheckRedirect = func(*http.Request, []*http.Request) error { redirectCalls.Add(1); return nil }
			}
			original := *caller
			client := &Client{BaseURL: srv.URL, NodeToken: "private-node-token", HTTP: caller, Retries: 0}
			resp, err := client.Upload(context.Background(), Request{TaskID: "t1", Attempt: 1, LeaseID: "lease-1", AttemptToken: "private-attempt-token", Path: "a", SHA256: sha, Size: size, LocalPath: local})
			if resp != nil || !IsCode(err, "transport") || !credentialsOK.Load() || targetRequests.Load() != 0 || redirectCalls.Load() != 0 {
				t.Fatalf("malformed Location must fail without forwarding: %v", err)
			}
			if caller.Transport != original.Transport || caller.Timeout != original.Timeout || caller.Jar != original.Jar || reflect.ValueOf(caller.CheckRedirect).Pointer() != reflect.ValueOf(original.CheckRedirect).Pointer() {
				t.Error("injected client settings were mutated")
			}
			assertUploadErrorSafe(t, err, "private-node-token", "private-attempt-token", "raw-upload-body-marker", "%zz")
		})
	}
}

func TestUploadTransportFailureClassification(t *testing.T) {
	for _, kind := range []string{"timeout", "canceled", "failed"} {
		t.Run(kind, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			release := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				if kind == "canceled" {
					cancel()
				}
				<-release
			}))
			defer srv.Close()
			defer close(release)
			if kind == "failed" {
				srv.Close()
			}
			caller := srv.Client()
			caller.Timeout = 25 * time.Millisecond
			local, sha, size := writeCopy(t, "payload")
			client := &Client{BaseURL: srv.URL, NodeToken: "private-node-token", HTTP: caller, Retries: 0}
			resp, err := client.Upload(ctx, Request{TaskID: "t1", Attempt: 1, LeaseID: "lease-1", AttemptToken: "private-attempt-token", Path: "a", SHA256: sha, Size: size, LocalPath: local})
			var uploadErr *Error
			if resp != nil || !errors.As(err, &uploadErr) || uploadErr.Code != "transport" || uploadErr.Status != 0 || !strings.Contains(strings.ToLower(uploadErr.Message), kind) {
				t.Fatalf("expected classified %s transport failure, got %v", kind, err)
			}
			assertUploadErrorSafe(t, err, "private-node-token", "private-attempt-token")
		})
	}
}

func TestUploadErrorCodeClosedSet(t *testing.T) {
	for _, code := range []string{protocol.ArtifactErrPathInvalid, protocol.ArtifactErrHashMismatch, protocol.ArtifactErrTooLarge, protocol.ArtifactErrConflict, "private-node-token", "", "unknown"} {
		body, err := json.Marshal(map[string]string{"error": code, "message": "private-node-token"})
		if err != nil {
			t.Fatal(err)
		}
		want := code
		if code == "private-node-token" || code == "" || code == "unknown" {
			want = "transport"
		}
		if got := errorCode(body); got != want {
			t.Errorf("error code %q became %q, want %q", code, got, want)
		}
	}
	if got := errorCode([]byte("not JSON")); got != "transport" {
		t.Errorf("malformed error body became %q", got)
	}
}

func TestUploadConfirmationMismatchDoesNotEchoCredentials(t *testing.T) {
	const nodeToken = "distinct-node-token"
	const attemptToken = "distinct-attempt-token"
	const taskMarker = "raw-confirmation-task-marker"
	const pathMarker = "raw-confirmation-path-marker"
	for _, status := range []int{http.StatusOK, http.StatusCreated} {
		for _, field := range []string{"taskId_and_path", "taskId", "path", "attempt", "sha256", "size"} {
			t.Run(fmt.Sprintf("%d/%s", status, field), func(t *testing.T) {
				srv, records := newServer(t, func(_ int, c captured, w http.ResponseWriter) {
					_, body := okResponse(c)
					switch field {
					case "taskId_and_path":
						body["taskId"] = taskMarker + "-<html>-" + nodeToken
						body["path"] = pathMarker + "-<html>-" + attemptToken
					case "taskId":
						body["taskId"] = taskMarker + "-<html>-" + nodeToken
					case "path":
						body["path"] = pathMarker + "-<html>-" + attemptToken
					case "attempt":
						body["attempt"] = 2
					case "sha256":
						body["sha256"] = strings.Repeat("0", 64)
					case "size":
						body["size"] = len(c.body) + 1
					}
					w.WriteHeader(status)
					if err := json.NewEncoder(w).Encode(body); err != nil {
						t.Error(err)
					}
				})
				local, sha, size := writeCopy(t, "payload")
				client := &Client{BaseURL: srv.URL, NodeToken: nodeToken, HTTP: srv.Client(), Retries: 0}
				resp, err := client.Upload(context.Background(), Request{
					TaskID: "t1", Attempt: 1, LeaseID: "lease-1", AttemptToken: attemptToken,
					Path: "artifacts/out/report.md", SHA256: sha, Size: size, LocalPath: local,
				})
				var uploadErr *Error
				if resp != nil || !errors.As(err, &uploadErr) || uploadErr.Status != status || uploadErr.Code != "transport" || uploadErr.Message == "" {
					t.Fatalf("mismatched HTTP %d confirmation must fail, got response=%+v err=%v", status, resp, err)
				}
				if len(*records) != 1 || (*records)[0].token != "Bearer "+nodeToken || (*records)[0].attempt != "1" {
					t.Fatal("expected exactly one credential-bearing upload")
				}
				assertUploadErrorSafe(t, err, nodeToken, attemptToken, taskMarker, pathMarker, "<html>", sha, "artifacts/out/report.md")
			})
		}
	}
}

func TestUploadCreatedAndIdempotentOK(t *testing.T) {
	for _, status := range []int{201, 200} {
		srv, records := newServer(t, func(n int, c captured, w http.ResponseWriter) {
			code, body := okResponse(c)
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(body)
			_ = code
		})
		local, sha, size := writeCopy(t, "hello")
		client := &Client{BaseURL: srv.URL, NodeToken: "node-token", HTTP: srv.Client(), Retries: 0}
		resp, err := client.Upload(context.Background(), Request{
			TaskID: "t1", Attempt: 1, LeaseID: "lease-1", AttemptToken: "tok-1",
			Path: "artifacts/out/report.md", SHA256: sha, Size: size, LocalPath: local,
		})
		if err != nil {
			t.Fatalf("status %d: Upload: %v", status, err)
		}
		if resp.TaskID != "t1" || resp.Path != "artifacts/out/report.md" || resp.SHA256 != sha || resp.Size != size {
			t.Fatalf("响应四元组不对：%+v", resp)
		}
		c := (*records)[0]
		if c.method != http.MethodPut ||
			c.path != "/v1/node/tasks/t1/artifacts/"+sha ||
			c.token != "Bearer node-token" ||
			c.attempt != "1" || c.lease != "lease-1" ||
			c.artifactPath != "artifacts%2Fout%2Freport.md" ||
			c.contentType != protocol.ArtifactTransferContentType ||
			string(c.body) != "hello" {
			t.Fatalf("上传请求不对：%+v", c)
		}
	}
}

func TestUploadBackoffMatchesUnifiedSchedule(t *testing.T) {
	client := &Client{}
	schedule := backoff.Upload()
	for attempt := 0; attempt < 8; attempt++ {
		plain := schedule.Delay(attempt)
		width := time.Duration(float64(plain) * 2 * schedule.Jitter)
		got := client.backoff(attempt)
		if got < plain-width/2 || got > plain+width/2 {
			t.Fatalf("第 %d 次重试等待 = %s，不在 %s ± %s 内", attempt, got, plain, width/2)
		}
	}
	if custom := (&Client{Backoff: func(int) time.Duration { return 7 * time.Millisecond }}).backoff(3); custom != 7*time.Millisecond {
		t.Fatalf("注入的 Backoff 必须覆盖共享曲线，实际 %s", custom)
	}
}

func TestUploadConflictIsTerminal(t *testing.T) {
	srv, records := newServer(t, func(n int, c captured, w http.ResponseWriter) {
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": protocol.ArtifactErrConflict})
	})
	local, sha, size := writeCopy(t, "x")
	client := &Client{BaseURL: srv.URL, NodeToken: "t", HTTP: srv.Client(), Retries: 2}
	_, err := client.Upload(context.Background(), Request{
		TaskID: "t1", Attempt: 1, LeaseID: "l", AttemptToken: "tok",
		Path: "a", SHA256: sha, Size: size, LocalPath: local,
	})
	if !IsCode(err, protocol.ArtifactErrConflict) {
		t.Fatalf("409 必须是 artifact_conflict：%v", err)
	}
	if len(*records) != 1 {
		t.Fatalf("确定性 409 不能重试：%d 次", len(*records))
	}
}

func TestUploadRetriesTransient5xx(t *testing.T) {
	srv, records := newServer(t, func(n int, c captured, w http.ResponseWriter) {
		if n == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, body := okResponse(c)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(body)
	})
	local, sha, size := writeCopy(t, "retry")
	client := &Client{
		BaseURL: srv.URL, NodeToken: "t", HTTP: srv.Client(), Retries: 1,
		Backoff: func(int) time.Duration { return 0 },
	}
	if _, err := client.Upload(context.Background(), Request{
		TaskID: "t1", Attempt: 1, LeaseID: "l", AttemptToken: "tok",
		Path: "a", SHA256: sha, Size: size, LocalPath: local,
	}); err != nil {
		t.Fatalf("5xx 后应幂等重试成功：%v", err)
	}
	if len(*records) != 2 {
		t.Fatalf("应有 2 次请求：%d", len(*records))
	}
}

func TestUploadAuthFailureIsNotRetried(t *testing.T) {
	srv, records := newServer(t, func(n int, c captured, w http.ResponseWriter) {
		w.WriteHeader(http.StatusUnauthorized)
	})
	local, sha, size := writeCopy(t, "x")
	client := &Client{BaseURL: srv.URL, NodeToken: "t", HTTP: srv.Client(), Retries: 2}
	_, err := client.Upload(context.Background(), Request{
		TaskID: "t1", Attempt: 1, LeaseID: "l", AttemptToken: "tok",
		Path: "a", SHA256: sha, Size: size, LocalPath: local,
	})
	if !IsCode(err, "unauthorized") {
		t.Fatalf("401 应是 unauthorized：%v", err)
	}
	if len(*records) != 1 {
		t.Fatalf("401 不能重试：%d", len(*records))
	}
}

func TestUploadDefaultRetryWindowCoversTunnelOutage(t *testing.T) {
	if DefaultRetries < 5 {
		t.Fatalf("DefaultRetries = %d，至少 5 才能跨过 5~30s 的隧道抖动", DefaultRetries)
	}
	client := &Client{}
	steps := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second}
	nominal := time.Duration(0)
	for i := 0; i <= DefaultRetries; i++ {
		got := client.backoff(i)
		want := steps[min(i, len(steps)-1)]
		if got < want-want/10 || got > want+want/10 {
			t.Fatalf("backoff(%d) = %v，期望 %v ±10%%", i, got, want)
		}
		if i < DefaultRetries {
			nominal += want
		}
	}
	if nominal < 60*time.Second {
		t.Fatalf("总重试窗口 %v < 60s，扛不过 530/502 的 5~30s 抖动", nominal)
	}
}

func TestUploadStallWithoutProgressTimesOut(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer srv.Close()
	defer close(release)
	local, sha, size := writeCopy(t, "stall")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client := &Client{BaseURL: srv.URL, NodeToken: "t", HTTP: srv.Client(), Retries: 0,
		StallTimeout: 60 * time.Millisecond}
	_, err := client.Upload(ctx, Request{TaskID: "t1", Attempt: 1, LeaseID: "l", AttemptToken: "tok",
		Path: "a", SHA256: sha, Size: size, LocalPath: local})
	var uploadErr *Error
	if !errors.As(err, &uploadErr) || uploadErr.Code != "transport" || uploadErr.Status != 0 ||
		!strings.Contains(strings.ToLower(uploadErr.Message), "timeout") {
		t.Fatalf("无字节进展必须按超时失败：%v", err)
	}
	if ctx.Err() != nil {
		t.Fatal("是父 ctx 到期而非 stall 检测：整包超时不许再覆盖 body 传输")
	}
}

func TestStallWatchFollowsByteProgress(t *testing.T) {
	var last atomic.Int64
	last.Store(time.Now().UnixNano())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := watchStall(ctx, cancel, &last, 200*time.Millisecond)
	defer stop()
	for i := 0; i < 10; i++ {
		select {
		case <-time.After(20 * time.Millisecond):
			last.Store(time.Now().UnixNano())
		case <-ctx.Done():
			t.Fatal("字节仍在进展时不得取消上传")
		}
	}
	select {
	case <-ctx.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("进展停止后必须按 stall 上限取消")
	}
}

func TestProgressReaderRefreshesStallClock(t *testing.T) {
	var last atomic.Int64
	last.Store(1)
	pr := &progressReader{r: strings.NewReader("payload"), last: &last}
	buf := make([]byte, 4)
	if n, err := pr.Read(buf); n != 4 || err != nil {
		t.Fatalf("read = %d/%v", n, err)
	}
	if last.Load() == 1 {
		t.Fatal("读到字节必须刷新进展时间戳")
	}
}

func TestUploadAbortsRetryWhenLeaseCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls atomic.Int32
	srv, _ := newServer(t, func(_ int, _ captured, w http.ResponseWriter) {
		calls.Add(1)
		cancel()
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	var logs []string
	local, sha, size := writeCopy(t, "x")
	client := &Client{BaseURL: srv.URL, NodeToken: "private-node-token", HTTP: srv.Client(),
		Retries: DefaultRetries,
		Backoff: func(int) time.Duration { return 10 * time.Second },
		Logf:    func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }}
	_, err := client.Upload(ctx, Request{TaskID: "t1", Attempt: 1, LeaseID: "l", AttemptToken: "private-attempt-token",
		Path: "a", SHA256: sha, Size: size, LocalPath: local})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("租约取消必须立刻中止上传：%v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("取消后不得再发请求：%d", calls.Load())
	}
	if len(logs) != 2 || !strings.Contains(logs[0], "task=t1") || !strings.Contains(logs[0], "path=a") ||
		!strings.Contains(logs[0], "backoff=10s") || !strings.Contains(logs[0], "等待重试") {
		t.Fatalf("重试日志必须带 task/path/退避、且只声称「等待重试」：%q", logs)
	}
	if !strings.Contains(logs[1], "中止") || !strings.Contains(logs[1], "tries=1") ||
		!strings.Contains(logs[1], "context canceled") {
		t.Fatalf("取消必须补一条终态行（不能停在一句没发生的重试上）：%q", logs)
	}
	for _, text := range append(append([]string{}, logs...), err.Error()) {
		if strings.Contains(text, "private-node-token") || strings.Contains(text, "private-attempt-token") {
			t.Fatalf("重试日志/错误泄露凭证：%q", text)
		}
	}
}

func TestUploadRejectsInvalidInput(t *testing.T) {
	local, sha, size := writeCopy(t, "x")
	client := &Client{BaseURL: "http://127.0.0.1:1", NodeToken: "t", Retries: 0}
	cases := map[string]Request{
		"缺 lease":  {TaskID: "t1", Attempt: 1, AttemptToken: "tok", Path: "a", SHA256: sha, Size: size, LocalPath: local},
		"attempt0": {TaskID: "t1", Attempt: 0, LeaseID: "l", AttemptToken: "tok", Path: "a", SHA256: sha, Size: size, LocalPath: local},
		"路径逃逸":     {TaskID: "t1", Attempt: 1, LeaseID: "l", AttemptToken: "tok", Path: "../a", SHA256: sha, Size: size, LocalPath: local},
		"hash 大写":  {TaskID: "t1", Attempt: 1, LeaseID: "l", AttemptToken: "tok", Path: "a", SHA256: strings.ToUpper(sha), Size: size, LocalPath: local},
		"超上限":      {TaskID: "t1", Attempt: 1, LeaseID: "l", AttemptToken: "tok", Path: "a", SHA256: sha, Size: protocol.MaxArtifactTransferBytes + 1, LocalPath: local},
	}
	for name, req := range cases {
		if _, err := client.Upload(context.Background(), req); err == nil {
			t.Fatalf("%s 应被拒绝", name)
		}
	}
	// 本地副本大小与清单不一致：不能上传（传输前就拒绝）。
	req := Request{TaskID: "t1", Attempt: 1, LeaseID: "l", AttemptToken: "tok",
		Path: "a", SHA256: sha, Size: size + 1, LocalPath: local}
	if _, err := client.Upload(context.Background(), req); !IsCode(err, protocol.ArtifactErrHashMismatch) {
		t.Fatalf("大小/摘要不一致应拒绝：%v", err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func guardNoRequestDeadline(t *testing.T, next roundTripFunc) roundTripFunc {
	t.Helper()
	return func(r *http.Request) (*http.Response, error) {
		if deadline, ok := r.Context().Deadline(); ok {
			t.Errorf("单次上传的请求 ctx 不得有 deadline（整包 %v 超时是 #796 根因 2），实际截止还剩 %v",
				RequestTimeout, time.Until(deadline).Round(time.Millisecond))
		}
		return next(r)
	}
}

func TestDefaultHTTPHasNoWholeRequestTimeout(t *testing.T) {
	client := newDefaultHTTP()
	if client.Timeout != 0 {
		t.Fatalf("默认 client 不得有整包超时（#796 根因 2），实际 Timeout=%v", client.Timeout)
	}
	transport, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("默认 transport 必须是 *http.Transport，实际 %T", client.Transport)
	}
	if transport.ResponseHeaderTimeout != RequestTimeout {
		t.Fatalf("ResponseHeaderTimeout = %v，期望 %v", transport.ResponseHeaderTimeout, RequestTimeout)
	}
}

func TestDefaultHTTPFallbackKeepsRequestTimeout(t *testing.T) {
	original := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return original.RoundTrip(r)
	})
	t.Cleanup(func() { http.DefaultTransport = original })
	client := newDefaultHTTP()
	if client.Timeout != RequestTimeout {
		t.Fatalf("非 *http.Transport 的 fallback 必须保留 RequestTimeout，实际 Timeout=%v", client.Timeout)
	}
}

// HTTP 留空是生产装配（app.Assemble 只注入测试 client），这条接缝必须真的走 defaultHTTP。
func TestOnceUsesDefaultClientWhenInjectedClientAbsent(t *testing.T) {
	srv, _ := newServer(t, func(_ int, c captured, w http.ResponseWriter) {
		code, body := okResponse(c)
		w.WriteHeader(code)
		if err := json.NewEncoder(w).Encode(body); err != nil {
			t.Error(err)
		}
	})
	var used atomic.Int32
	original := defaultHTTP
	defaultHTTP = httpclient.New(httpclient.Policy{Redirect: httpclient.RejectRedirects, Transport: guardNoRequestDeadline(t, func(r *http.Request) (*http.Response, error) {
		used.Add(1)
		return http.DefaultTransport.RoundTrip(r)
	})})
	t.Cleanup(func() { defaultHTTP = original })
	local, sha, size := writeCopy(t, "payload")
	client := &Client{BaseURL: srv.URL, NodeToken: "t", Retries: 0}
	if _, err := client.Upload(context.Background(), Request{TaskID: "t1", Attempt: 1, LeaseID: "l",
		AttemptToken: "tok", Path: "a", SHA256: sha, Size: size, LocalPath: local}); err != nil {
		t.Fatalf("HTTP 为空时必须能上传：%v", err)
	}
	if used.Load() != 1 {
		t.Fatalf("HTTP 为空时必须用 defaultHTTP（生产 client），实际命中 %d 次", used.Load())
	}
}

// 请求体必须经 progressReader 读，否则「有进展就不超时」整条机制失效：对端慢慢消费 body、
// 传输总耗时远超 stall，仍必须成功。把 once 里的请求体换回裸 *os.File（不再刷新进展时间戳），
// 看门狗在 stall 到点就 cancel，本用例立刻红。
//
// 为什么用可控 RoundTripper 而不是真实网络：loopback 的发送/接收缓冲能吞下好几 MB，文件尾部
// 灌进内核后就没有读事件可刷新（那是 RequestTimeout 注释里写明的尾部截止），实测真实套接字
// 无法为「进展刷新」给出确定性断言。
func TestStallWatchTracksBodyReadsOnSlowPeer(t *testing.T) {
	const stall = 60 * time.Millisecond
	var chunks atomic.Int32
	transport := guardNoRequestDeadline(t, func(r *http.Request) (*http.Response, error) {
		sha := strings.TrimPrefix(r.URL.Path, "/v1/node/tasks/t1/artifacts/")
		path, _ := protocol.DecodeArtifactPathHeader(r.Header.Get(protocol.ArtifactHeaderArtifactPath))
		buf := make([]byte, 32<<10)
		var total int64
		for {
			n, err := r.Body.Read(buf)
			if n > 0 {
				total += int64(n)
				chunks.Add(1)
				select {
				case <-r.Context().Done():
					return nil, r.Context().Err()
				case <-time.After(stall / 3):
				}
			}
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, err
			}
		}
		encoded, err := json.Marshal(protocol.ArtifactUploadResponse{
			TaskID: "t1", Attempt: 1, Path: path, SHA256: sha, Size: total,
		})
		if err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: http.StatusCreated, Header: http.Header{},
			Body: io.NopCloser(strings.NewReader(string(encoded)))}, nil
	})

	local, sha, size := writeCopy(t, strings.Repeat("a", 512<<10))
	client := &Client{BaseURL: "http://upload.invalid", NodeToken: "t", Retries: 0,
		HTTP: httpclient.New(httpclient.Policy{Redirect: httpclient.RejectRedirects, Transport: transport}), StallTimeout: stall}
	start := time.Now()
	resp, err := client.Upload(context.Background(), Request{TaskID: "t1", Attempt: 1, LeaseID: "l",
		AttemptToken: "tok", Path: "a", SHA256: sha, Size: size, LocalPath: local})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("对端慢但在收字节时不得判超时（已读 %d 块）：%v", chunks.Load(), err)
	}
	if resp.Size != size || chunks.Load() < 8 {
		t.Fatalf("确认大小 %d / 读过 %d 块，期望 %d 字节分多块慢读", resp.Size, chunks.Load(), size)
	}
	if elapsed <= stall {
		t.Fatalf("耗时 %v 未超过 stall=%v，用例没覆盖「进展中不判超时」", elapsed, stall)
	}
}

// 生产 client（HTTP 留空 = app.Assemble 的装配）+ 慢读服务端：服务端每 64 KiB 停 8ms，整包 256ms
// 才收完，必须成功 —— 这条守的是生产 defaultHTTP 与慢链路之间那条接缝（#796 第 2 点），
// 以及响应头/确认解析仍然正常。机制层的「进展刷新」由上面的 TestStallWatchTracksBodyReadsOnSlowPeer
// 确定性守住。stall 取 2s（≈期望耗时的 7.8x）：loopback 可能把整包吞进内核缓冲，那种情况下
// 判死时刻退化成「最后一次读 + stall」，余量太薄就是高负载 CI 上的假红。
func TestSlowPeerWithDefaultClientCompletesUpload(t *testing.T) {
	const chunk = 64 << 10
	pause := 8 * time.Millisecond
	stall := 2 * time.Second
	var received atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sha := strings.TrimPrefix(r.URL.Path, "/v1/node/tasks/t1/artifacts/")
		path, _ := protocol.DecodeArtifactPathHeader(r.Header.Get(protocol.ArtifactHeaderArtifactPath))
		buf := make([]byte, chunk)
		var total int64
		for {
			n, err := r.Body.Read(buf)
			if n > 0 {
				total += int64(n)
				received.Store(total)
				<-time.After(pause)
			}
			if err != nil {
				break
			}
		}
		w.WriteHeader(http.StatusCreated)
		if encErr := json.NewEncoder(w).Encode(protocol.ArtifactUploadResponse{
			TaskID: "t1", Attempt: 1, Path: path, SHA256: sha, Size: total,
		}); encErr != nil {
			t.Error(encErr)
		}
	}))
	defer srv.Close()

	payload := make([]byte, 2<<20)
	for i := range payload {
		payload[i] = byte(i)
	}
	local := filepath.Join(t.TempDir(), "slow.bin")
	if err := os.WriteFile(local, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(payload)

	client := &Client{BaseURL: srv.URL, NodeToken: "t", Retries: 0, StallTimeout: stall}
	start := time.Now()
	resp, err := client.Upload(context.Background(), Request{TaskID: "t1", Attempt: 1, LeaseID: "l",
		AttemptToken: "tok", Path: "a", SHA256: hex.EncodeToString(sum[:]),
		Size: int64(len(payload)), LocalPath: local})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("慢但对端在收字节时不得判超时（服务端已收 %d 字节，耗时 %v）：%v", received.Load(), elapsed, err)
	}
	if resp.Size != int64(len(payload)) || received.Load() != int64(len(payload)) {
		t.Fatalf("确认大小 %d / 服务端收到 %d，期望 %d", resp.Size, received.Load(), len(payload))
	}
	if elapsed < 200*time.Millisecond {
		t.Fatalf("耗时 %v 太短，服务端慢读没有生效", elapsed)
	}
}

func TestUploadLogsFinalGiveUp(t *testing.T) {
	cases := []struct {
		name                string
		status, retries     int
		wantTries, wantLogs int
	}{
		{"重试用尽", http.StatusServiceUnavailable, 2, 3, 2},
		{"终态不重试", http.StatusConflict, 2, 1, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, records := newServer(t, func(_ int, _ captured, w http.ResponseWriter) {
				w.WriteHeader(tc.status)
			})
			var logs []string
			local, sha, size := writeCopy(t, "x")
			client := &Client{BaseURL: srv.URL, NodeToken: "private-node-token", HTTP: srv.Client(),
				Retries: tc.retries,
				Backoff: func(int) time.Duration { return time.Millisecond },
				Logf:    func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }}
			if _, err := client.Upload(context.Background(), Request{TaskID: "t1", Attempt: 1, LeaseID: "l",
				AttemptToken: "private-attempt-token", Path: "a", SHA256: sha, Size: size, LocalPath: local}); err == nil {
				t.Fatal("全部尝试失败必须报错")
			}
			if len(*records) != tc.wantTries {
				t.Fatalf("请求 %d 次，期望 %d 次", len(*records), tc.wantTries)
			}
			if len(logs) != tc.wantTries {
				t.Fatalf("日志 %d 条（%d 次重试 + 1 次放弃），实际 %q", len(logs), tc.wantTries-1, logs)
			}
			final := logs[len(logs)-1]
			for _, want := range []string{"放弃", "task=t1", "path=a",
				fmt.Sprintf("tries=%d", tc.wantTries), fmt.Sprintf("status=%d", tc.status)} {
				if !strings.Contains(final, want) {
					t.Fatalf("最终放弃日志缺 %q：%q", want, final)
				}
			}
			for _, line := range logs {
				if strings.Contains(line, "private-node-token") || strings.Contains(line, "private-attempt-token") {
					t.Fatalf("日志泄露凭证：%q", line)
				}
			}
		})
	}
}

// NewClient 是生产装配的唯一入口（app.Assemble 只覆盖 HTTP/Logf）：Retries 恒来自这里的默认值。
// 把它改成 2 就等于把 #796 的重试窗口从约 61s 退回 1.2s，而任何装配点都不会覆盖它。
func TestNewClientSeedsDefaultRetryBudget(t *testing.T) {
	client, err := NewClient("ws://127.0.0.1:8443/ws", "node-token")
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if client.Retries != DefaultRetries {
		t.Fatalf("NewClient.Retries = %d，期望 %d（#796 的重试窗口由它决定）", client.Retries, DefaultRetries)
	}
	if client.BaseURL != "http://127.0.0.1:8443" {
		t.Fatalf("BaseURL = %q，期望 ws→http 换算后的根", client.BaseURL)
	}
}

// 单次尝试的绝对上限：小文件取下限 TransferFloor，大文件按 MinTransferRate 推导，显式赋值优先。
func TestTransferTimeoutDerivedFromSize(t *testing.T) {
	client := &Client{}
	if got := client.transferTimeout(1 << 10); got != TransferFloor {
		t.Fatalf("小文件的绝对上限 = %v，期望下限 %v", got, TransferFloor)
	}
	size := protocol.MaxArtifactTransferBytes
	want := time.Duration(size/MinTransferRate) * time.Second
	if want <= TransferFloor {
		t.Fatalf("测试前提不成立：16 MiB 的按速率上限 %v 不大于下限 %v", want, TransferFloor)
	}
	if got := client.transferTimeout(size); got != want {
		t.Fatalf("16 MiB 的绝对上限 = %v，期望 %v", got, want)
	}
	if got := (&Client{TransferTimeout: 5 * time.Second}).transferTimeout(size); got != 5*time.Second {
		t.Fatalf("TransferTimeout 覆盖值没生效：%v", got)
	}
}

// 绝对上限：对端每次只腾一小段接收窗口，读字节一直有进展（无进展看门狗永不触发），
// 只有 TransferTimeout 能终止一次尝试。缺了它，1 KiB/2ms 级的 trickle 就能让一次上传
// 无限期占着槽位 —— leaseLoop 只要控制面健康就一直续租（#796 第 2 轮 review 的边界项）。
func TestUploadAttemptStopsAtAbsoluteCap(t *testing.T) {
	const limit = 150 * time.Millisecond
	var read atomic.Int64
	transport := guardNoRequestDeadline(t, func(r *http.Request) (*http.Response, error) {
		buf := make([]byte, 1<<10)
		for {
			n, err := r.Body.Read(buf)
			if n > 0 {
				read.Add(int64(n))
				select {
				case <-r.Context().Done():
					return nil, r.Context().Err()
				case <-time.After(2 * time.Millisecond):
				}
			}
			if err != nil {
				return nil, err
			}
		}
	})
	local, sha, size := writeCopy(t, strings.Repeat("a", 1<<20))
	client := &Client{BaseURL: "http://upload.invalid", NodeToken: "t", Retries: 0,
		HTTP: httpclient.New(httpclient.Policy{Redirect: httpclient.RejectRedirects, Transport: transport}), StallTimeout: time.Second,
		TransferTimeout: limit}
	start := time.Now()
	_, err := client.Upload(context.Background(), Request{TaskID: "t1", Attempt: 1, LeaseID: "l",
		AttemptToken: "tok", Path: "a", SHA256: sha, Size: size, LocalPath: local})
	elapsed := time.Since(start)
	var uploadErr *Error
	if !errors.As(err, &uploadErr) || uploadErr.Code != "transport" ||
		!strings.Contains(strings.ToLower(uploadErr.Message), "timeout") {
		t.Fatalf("超绝对上限必须按传输超时失败（已读 %d/%d 字节，耗时 %v）：%v", read.Load(), size, elapsed, err)
	}
	if elapsed < limit {
		t.Fatalf("耗时 %v 未到绝对上限 %v，判死的不是上限", elapsed, limit)
	}
	if read.Load() >= size {
		t.Fatalf("整包 %d 字节已读完，用例没有停在半途", size)
	}
}
