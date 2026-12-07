// Package httpclient 是 anode 出站 HTTP 的唯一装配点（#929）：超时、重定向、重试
// 三件事在这里一次决定，调用方只选「幂等读」或「有副作用写」。
package httpclient

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/zzjcool/anotify/cmd/anode/internal/backoff"
)

// 两档默认值的唯一出处：读重试 2 次，写 0 次（重试 = 重复副作用）。
const (
	ReadTimeout  = 30 * time.Second
	ReadRetries  = 2
	WriteTimeout = 30 * time.Second
	WriteRetries = 0

	MaxSameOriginRedirects = 10

	maxRetryBodyDrain = 4 << 10
)

// Redirect 是重定向策略。
type Redirect int

const (
	// RejectRedirects 拒绝一切重定向（http.ErrUseLastResponse：不跟跳转，原响应返回）。
	RejectRedirects Redirect = iota
	// SameOriginRedirects 允许同源跳转，最多 MaxRedirects 跳。
	SameOriginRedirects
)

// Policy 是一条出站 HTTP 口径；Redirect 零值 = RejectRedirects（凭证只属于配置的 endpoint），
// Timeout=0 表示不设整包超时（调用方自带看门狗），MaxRedirects≤0 取 MaxSameOriginRedirects。
type Policy struct {
	Timeout      time.Duration
	Retries      int
	Backoff      backoff.Options
	Redirect     Redirect
	MaxRedirects int
	Transport    http.RoundTripper
}

// Read 返回幂等读档：30s 超时、2 次重试、拒绝一切重定向。
func Read() Policy {
	return Policy{Timeout: ReadTimeout, Retries: ReadRetries, Backoff: backoff.Retry(), Redirect: RejectRedirects}
}

// Write 返回有副作用写档：30s 超时、不重试、拒绝一切重定向。
func Write() Policy {
	return Policy{Timeout: WriteTimeout, Retries: WriteRetries, Backoff: backoff.Retry(), Redirect: RejectRedirects}
}

// New 把策略落成 *http.Client；全仓只有这里构造 client 值（#929 的防回退扫描面）。
func New(p Policy) *http.Client {
	return &http.Client{Timeout: p.Timeout, Transport: p.Transport, CheckRedirect: rejectAll}
}

// Do 按策略发一次请求：Retries > 0 时对 5xx 和网络错误重投，其余响应与错误原样返回。
//
// 注入的 client 不被修改（只在这里的副本上设重定向钩子）；请求体必须能由 GetBody
// 重建，否则不重试。重试耗尽后的 5xx 仍返回响应，由调用方按原状态码分类。
func Do(client *http.Client, p Policy, req *http.Request) (*http.Response, error) {
	if client == nil {
		client = New(p)
	}
	base := *client
	base.CheckRedirect = p.redirectHook(req.URL)

	retries := max(p.Retries, 0)
	var lastErr error
	for attempt := 0; attempt <= retries; attempt++ {
		current := req
		if attempt > 0 {
			next, err := rebuild(req)
			if err != nil {
				return nil, lastErr
			}
			if err := sleep(req.Context(), p.Backoff.Wait(attempt-1)); err != nil {
				return nil, err
			}
			current = next
		}
		resp, err := base.Do(current)
		if err != nil {
			lastErr = err
			if attempt == retries || req.Context().Err() != nil {
				return nil, err
			}
			continue
		}
		if resp.StatusCode < 500 || attempt == retries {
			return resp, nil
		}
		lastErr = fmt.Errorf("httpclient: HTTP %d", resp.StatusCode)
		drain(resp)
	}
	return nil, lastErr
}

func rejectAll(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func (p Policy) redirectHook(origin *url.URL) func(*http.Request, []*http.Request) error {
	if p.Redirect != SameOriginRedirects || origin == nil {
		return rejectAll
	}
	limit := p.MaxRedirects
	if limit <= 0 {
		limit = MaxSameOriginRedirects
	}
	return func(next *http.Request, via []*http.Request) error {
		if next.URL.Scheme != origin.Scheme || next.URL.Host != origin.Host || next.URL.User != nil {
			return http.ErrUseLastResponse
		}
		if len(via) > limit {
			return http.ErrUseLastResponse
		}
		return nil
	}
}

func rebuild(req *http.Request) (*http.Request, error) {
	next := req.Clone(req.Context())
	if req.Body == nil {
		return next, nil
	}
	if req.GetBody == nil {
		return nil, fmt.Errorf("httpclient: 请求体不可重建，拒绝重试")
	}
	body, err := req.GetBody()
	if err != nil {
		return nil, fmt.Errorf("httpclient: 重建请求体: %w", err)
	}
	next.Body = body
	return next, nil
}

func drain(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxRetryBodyDrain))
	_ = resp.Body.Close()
}

func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
