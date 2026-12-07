// Package httpclient 是 anode 出站 HTTP 的唯一装配点（#929）：Read/Write 定两档预设置，Do 每轮套 Retries/Backoff/Redirect，Timeout/Transport 只由 New 落到 client。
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

const (
	ReadTimeout  = 30 * time.Second
	ReadRetries  = 2
	WriteTimeout = 30 * time.Second
	WriteRetries = 0

	MaxSameOriginRedirects = 10

	maxRetryBodyDrain = 4 << 10
)

type Redirect int

const (
	RejectRedirects Redirect = iota
	SameOriginRedirects
)

type Policy struct {
	Timeout      time.Duration
	Retries      int
	Backoff      backoff.Options
	Redirect     Redirect
	MaxRedirects int
	Transport    http.RoundTripper
}

func Read() Policy {
	return Policy{Timeout: ReadTimeout, Retries: ReadRetries, Backoff: backoff.Retry(), Redirect: RejectRedirects}
}

func Write() Policy {
	return Policy{Timeout: WriteTimeout, Retries: WriteRetries, Backoff: backoff.Retry(), Redirect: RejectRedirects}
}

func New(p Policy) *http.Client {
	return &http.Client{Timeout: p.Timeout, Transport: p.Transport, CheckRedirect: rejectAll}
}

func Do(client *http.Client, p Policy, req *http.Request) (*http.Response, error) {
	if client == nil {
		client = New(p)
	}
	base := *client
	base.CheckRedirect = p.redirectHook(req.URL)

	retries := max(p.Retries, 0)
	var lastErr error
	for attempt := 0; ; attempt++ {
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
