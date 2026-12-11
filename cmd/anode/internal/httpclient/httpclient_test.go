package httpclient_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zzjcool/anotify/cmd/anode/internal/httpclient"
	"github.com/zzjcool/anotify/internal/backoff"
)

func fastRead() httpclient.Policy {
	p := httpclient.Read()
	p.Backoff = backoff.Options{Base: time.Millisecond, Max: 4 * time.Millisecond}
	return p
}

func TestDoRetriesTransientServerError(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			http.Error(w, "bad gateway", http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := httpclient.Do(nil, fastRead(), req)
	if err != nil {
		t.Fatalf("502 后重试应成功：%v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || hits.Load() != 2 {
		t.Fatalf("status=%d hits=%d，期望 200 / 2 次尝试", resp.StatusCode, hits.Load())
	}
}

func TestDoReturnsLastServerErrorAfterRetries(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "boom", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
	resp, err := httpclient.Do(nil, fastRead(), req)
	if err != nil {
		t.Fatalf("重试耗尽应把最后一次响应交给调用方：%v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || hits.Load() != int32(httpclient.ReadRetries)+1 {
		t.Fatalf("status=%d hits=%d，期望 503 / %d 次尝试", resp.StatusCode, hits.Load(), httpclient.ReadRetries+1)
	}
}

func TestWritePolicyDoesNotRetry(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	policy := httpclient.Write()
	policy.Backoff = backoff.Options{Base: time.Millisecond}
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPut, srv.URL, nil)
	resp, err := httpclient.Do(nil, policy, req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if hits.Load() != 1 {
		t.Fatalf("有副作用写重投了 %d 次，期望 1 次", hits.Load())
	}
}

func TestDoRedirectPolicy(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		_, _ = w.Write([]byte("ok"))
	}))
	defer target.Close()
	var sameOriginHits atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/same":
			sameOriginHits.Add(1)
			_, _ = w.Write([]byte("ok"))
		case "/cross":
			http.Redirect(w, r, target.URL, http.StatusFound)
		case "/userinfo":
			http.Redirect(w, r, strings.Replace(srv.URL, "://", "://node:tok@", 1)+"/same", http.StatusFound)
		default:
			http.Redirect(w, r, "/same", http.StatusFound)
		}
	}))
	defer srv.Close()

	sameOrigin := func() httpclient.Policy {
		p := fastRead()
		p.Redirect = httpclient.SameOriginRedirects
		return p
	}
	cases := []struct {
		name   string
		policy httpclient.Policy
		path   string
		status int
	}{
		{"reject-all", fastRead(), "/start", http.StatusFound},
		{"same-origin-followed", sameOrigin(), "/start", http.StatusOK},
		{"same-origin-userinfo-rejected", sameOrigin(), "/userinfo", http.StatusFound},
		{"cross-origin-rejected", sameOrigin(), "/cross", http.StatusFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			targetHits.Store(0)
			sameOriginHits.Store(0)
			req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+tc.path, nil)
			resp, err := httpclient.Do(nil, tc.policy, req)
			if err != nil {
				t.Fatalf("重定向应作为原响应返回：%v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.status {
				t.Fatalf("status = %d，期望 %d", resp.StatusCode, tc.status)
			}
			if targetHits.Load() != 0 {
				t.Fatalf("跨源目标收到 %d 次请求，期望 0", targetHits.Load())
			}
			wantSameOrigin := int32(0)
			if tc.status == http.StatusOK {
				wantSameOrigin = 1
			}
			if sameOriginHits.Load() != wantSameOrigin {
				t.Fatalf("同源目标收到 %d 次请求，期望 %d", sameOriginHits.Load(), wantSameOrigin)
			}
		})
	}
}

func TestDoSameOriginRedirectLimit(t *testing.T) {
	var deepest atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/hop"))
		if err != nil {
			t.Errorf("意外的路径 %q", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		deepest.Store(int32(i))
		if i >= 21 {
			_, _ = w.Write([]byte("ok"))
			return
		}
		http.Redirect(w, r, "/hop"+strconv.Itoa(i+1), http.StatusFound)
	}))
	defer srv.Close()

	cases := []struct {
		name  string
		limit int
		hops  int32
	}{
		{"MaxRedirects=1", 1, 1},
		{"default-limit", 0, int32(httpclient.MaxSameOriginRedirects)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deepest.Store(-1)
			policy := fastRead()
			policy.Redirect = httpclient.SameOriginRedirects
			policy.MaxRedirects = tc.limit
			req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/hop0", nil)
			resp, err := httpclient.Do(nil, policy, req)
			if err != nil {
				t.Fatalf("超出预算的那一跳应作为原响应返回：%v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusFound {
				t.Fatalf("status = %d，期望 %d", resp.StatusCode, http.StatusFound)
			}
			if got := deepest.Load(); got != tc.hops {
				t.Fatalf("最深请求到 /hop%d，期望 /hop%d（limit=%d）", got, tc.hops, tc.limit)
			}
		})
	}
}

func TestDoDoesNotRetryUnrewindableBody(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	body := io.NopCloser(strings.NewReader("payload"))
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPut, srv.URL, body)
	if req.GetBody != nil {
		t.Fatal("前提：该请求体不能由 GetBody 重建")
	}
	resp, err := httpclient.Do(nil, fastRead(), req)
	if resp != nil || err == nil {
		t.Fatalf("不可重建的请求体不该重投：resp=%v err=%v", resp, err)
	}
	if hits.Load() != 1 {
		t.Fatalf("请求次数 = %d，期望 1", hits.Load())
	}
}

func TestDoKeepsInjectedClientSettings(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	injected := srv.Client()
	injected.Timeout = 2 * time.Second
	hook := func(*http.Request, []*http.Request) error { return nil }
	hookPtr := reflect.ValueOf(hook).Pointer()
	injected.CheckRedirect = hook
	before := *injected

	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
	resp, err := httpclient.Do(injected, httpclient.Read(), req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if injected.Timeout != before.Timeout || injected.Transport != before.Transport || injected.CheckRedirect == nil {
		t.Fatalf("注入的 client 被改写：%+v", injected)
	}
	if reflect.ValueOf(injected.CheckRedirect).Pointer() != hookPtr {
		t.Fatalf("注入 client 的 CheckRedirect 被换成别的钩子：%p", injected.CheckRedirect)
	}
}

type closingBody struct {
	io.Reader
	closed *atomic.Bool
}

func (b closingBody) Close() error {
	b.closed.Store(true)
	return nil
}

type cancelAfterFirstRoundTrip struct {
	cancel context.CancelFunc
	calls  atomic.Int32
}

func (c *cancelAfterFirstRoundTrip) RoundTrip(req *http.Request) (*http.Response, error) {
	if c.calls.Add(1) == 1 {
		defer c.cancel()
	}
	return &http.Response{
		StatusCode: http.StatusServiceUnavailable,
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader("")),
		Request:    req,
	}, nil
}

func TestDoClosesRebuiltBodyWhenSleepAborted(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var closed atomic.Bool
	req, _ := http.NewRequestWithContext(ctx, http.MethodPut, "http://anode.invalid/upload", io.NopCloser(strings.NewReader("payload")))
	req.GetBody = func() (io.ReadCloser, error) {
		return closingBody{Reader: strings.NewReader("payload"), closed: &closed}, nil
	}
	policy := fastRead()
	policy.Backoff = backoff.Options{Base: 50 * time.Millisecond}
	client := &http.Client{Transport: &cancelAfterFirstRoundTrip{cancel: cancel}}
	resp, err := httpclient.Do(client, policy, req)
	if resp != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("ctx 取消后应停止重投并回传原因：resp=%v err=%v", resp, err)
	}
	if !closed.Load() {
		t.Fatal("已重建但没发出去的请求体没有关闭")
	}
}

func TestDoDoesNotRetryWhenZeroWaitSeesCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var closed atomic.Bool
	req, _ := http.NewRequestWithContext(ctx, http.MethodPut, "http://anode.invalid/upload", io.NopCloser(strings.NewReader("payload")))
	req.GetBody = func() (io.ReadCloser, error) {
		return closingBody{Reader: strings.NewReader("payload"), closed: &closed}, nil
	}
	policy := fastRead()
	policy.Backoff = backoff.Options{Table: []time.Duration{0}}
	rt := &cancelAfterFirstRoundTrip{cancel: cancel}
	resp, err := httpclient.Do(&http.Client{Transport: rt}, policy, req)
	if resp != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("零等待撞上已取消的 ctx 应回传原因而不重投：resp=%v err=%v", resp, err)
	}
	if got := rt.calls.Load(); got != 1 {
		t.Fatalf("请求次数 = %d，期望 1（零等待也不得在已取消的 ctx 上重投）", got)
	}
	if !closed.Load() {
		t.Fatal("已重建但没发出去的请求体没有关闭")
	}
}

func TestDoReportsRebuildCause(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "boom", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	rebuildErr := errors.New("body 已被消费，无法重建")
	var bodies atomic.Int32
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPut, srv.URL, io.NopCloser(strings.NewReader("payload")))
	req.GetBody = func() (io.ReadCloser, error) {
		if bodies.Add(1) > 1 {
			return nil, rebuildErr
		}
		return io.NopCloser(strings.NewReader("payload")), nil
	}
	resp, err := httpclient.Do(nil, fastRead(), req)
	if resp != nil || !errors.Is(err, rebuildErr) {
		t.Fatalf("重投失败应回传重建原因：resp=%v err=%v", resp, err)
	}
	if hits.Load() != 2 {
		t.Fatalf("请求次数 = %d，期望 2（第 3 次在重建请求体时就失败）", hits.Load())
	}
}
