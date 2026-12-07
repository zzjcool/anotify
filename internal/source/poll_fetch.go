package source

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/zzjcool/anotify/internal/sourcespec"
	"github.com/zzjcool/anotify/internal/store"
)

// PollMaxBodyBytes 与 webhook 入站同口径：超限 = 本轮失败，不截断（#532 语义 6）。
//
// 赋给 webhook 的常量而不是再写一个 4<<20：两份同值字面量会让「调大接口上限」只生效一半（#919）。
const PollMaxBodyBytes = sourcespec.DefaultWebhookMaxBodyBytes

type resolverFunc func(ctx context.Context, host string) ([]net.IP, error)

func strictTransport() *http.Transport {
	return transportWith(blockPrivateDial)
}

func loopbackTransport() *http.Transport {
	return transportWith(allowLoopbackDial)
}

func transportWith(control func(network, address string, c syscall.RawConn) error) *http.Transport {
	dialer := &net.Dialer{Timeout: 10 * time.Second, Control: control}
	return &http.Transport{
		Proxy:             nil,
		DialContext:       dialer.DialContext,
		ForceAttemptHTTP2: true,
		TLSClientConfig:   &tls.Config{MinVersion: tls.VersionTLS12},
		MaxIdleConns:      4,
	}
}

// blockPrivateDial 是 DNS rebinding 的第二道闸：判实际 dial 的 IP（第一道在写入期，第三道是解析预检）。
func blockPrivateDial(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("poll: dial 地址无法解析 %q: %w", address, err)
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return fmt.Errorf("poll: 无法识别 dial 地址 %q", address)
	}
	if kind := sourcespec.BlockedIPKind(ip); kind != "" {
		return fmt.Errorf("解析到私网地址: %s（%s）", host, kind)
	}
	return nil
}

func allowLoopbackDial(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("poll: dial 地址无法解析 %q: %w", address, err)
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return fmt.Errorf("poll: 无法识别 dial 地址 %q", address)
	}
	if ip.IsLoopback() && sourcespec.PollPrivateTargetsAllowed() {
		return nil
	}
	if kind := sourcespec.BlockedIPKind(ip); kind != "" {
		return fmt.Errorf("解析到私网地址: %s（%s）", host, kind)
	}
	return nil
}

var errRedirectBlocked = errors.New("poll: 重定向被拒")

func sameHostRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 3 {
		return fmt.Errorf("%w：超过 3 跳", errRedirectBlocked)
	}
	// 换 scheme 也拒（#620）：http 目标走回环 transport，跟到 https 就绕过了 checkResolvedHost。
	if len(via) > 0 && (!strings.EqualFold(req.URL.Host, via[0].URL.Host) || !strings.EqualFold(req.URL.Scheme, via[0].URL.Scheme)) {
		return fmt.Errorf("%w：不跟随跨主机或换 scheme 的重定向（%s → %s）", errRedirectBlocked, via[0].URL, req.URL)
	}
	return nil
}

func (r *Poller) checkResolvedHost(ctx context.Context, host string, allowLoopback bool) error {
	if host == "" {
		return pollErr(PollCodeConfigInvalid, "poll: url 没有 host")
	}
	if ip := net.ParseIP(host); ip != nil {
		if kind := sourcespec.TargetBlockReason(ip, allowLoopback); kind != "" {
			return pollErr(PollCodeDNSBlocked, "poll: 解析到私网地址: %s（%s）", host, kind)
		}
		return nil
	}
	ips, err := r.resolve(ctx, host)
	if err != nil {
		return pollErr(PollCodeDNSBlocked, "poll: 解析 %s 失败: %v", host, err)
	}
	for _, ip := range ips {
		if kind := sourcespec.TargetBlockReason(ip, allowLoopback); kind != "" {
			return pollErr(PollCodeDNSBlocked, "poll: 解析到私网地址: %s → %s（%s）", host, ip, kind)
		}
	}
	return nil
}

func (r *Poller) clientFor(cfg sourcespec.Config, target *url.URL) (*http.Client, bool, error) {
	switch strings.ToLower(target.Scheme) {
	case "https":
		return r.strict, false, nil
	case "http":
		if !cfg.AllowInsecure {
			return nil, false, pollErr(PollCodeConfigInvalid,
				"poll: http 目标需要 allowInsecure: true（https 才免此项）")
		}
		return r.loopback, sourcespec.PollPrivateTargetsAllowed(), nil
	default:
		return nil, false, pollErr(PollCodeConfigInvalid,
			"poll: 只支持 http / https，得到 scheme %q", target.Scheme)
	}
}

type fetchResult struct {
	cursor      string
	notModified bool
	validated   bool
	doc         any
	retryAfter  time.Duration
}

func (r *Poller) fetch(ctx context.Context, src *store.Source, cfg sourcespec.Config) (fetchResult, error) {
	target, err := url.Parse(cfg.URL)
	if err != nil {
		return fetchResult{}, pollErr(PollCodeConfigInvalid, "poll: url 无法解析: %v", err)
	}
	client, allowLoopback, err := r.clientFor(cfg, target)
	if err != nil {
		return fetchResult{}, err
	}
	if err := r.checkResolvedHost(ctx, target.Hostname(), allowLoopback); err != nil {
		return fetchResult{}, err
	}
	reqCtx, cancel := context.WithTimeout(ctx, time.Duration(cfg.TimeoutMs)*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, cfg.URL, nil)
	if err != nil {
		return fetchResult{}, pollErr(PollCodeConfigInvalid, "poll: 构造请求失败: %v", err)
	}
	req.Header.Set("Accept", "application/json")
	for key, value := range cfg.Headers {
		req.Header.Set(key, value)
	}
	setConditional(req, src.PollCursor)
	if cfg.SecretRef != nil {
		cred, err := r.db.GetNamespaceCredential(ctx, src.NamespaceID, cfg.SecretRef.Name)
		if err != nil {
			return fetchResult{}, pollErr(PollCodeFailed, "poll: 取凭据 %q 失败: %v", cfg.SecretRef.Name, err)
		}
		if !sourcespec.SecretHostAllowed(cred.AllowedHosts, cfg.SecretAllowedHosts, target.Hostname()) {
			return fetchResult{}, pollErr(PollCodeSecretHostBlocked,
				"poll: 凭据 %q 不允许发往主机 %q（凭据 allowedHosts 与 config.secretAllowedHosts 都要含该主机；#620）",
				cfg.SecretRef.Name, target.Hostname())
		}
		req.Header.Set(cfg.SecretRef.Header, cfg.SecretRef.Prefix+cred.Value)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fetchResult{}, pollErr(classifyDialError(err), "poll: 请求失败: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotModified {
		return fetchResult{notModified: true, cursor: src.PollCursor}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return fetchResult{retryAfter: retryAfterOf(resp)}, pollWrap(PollCodeHTTPStatus, statusError(resp))
	}
	body, err := readLimited(resp.Body)
	if err != nil {
		code := PollCodeFailed
		if errors.Is(err, errPollBodyTooLarge) {
			code = PollCodeBodyTooLarge
		}
		return fetchResult{}, pollWrap(code, err)
	}
	doc, err := decodeJSON(body)
	if err != nil {
		return fetchResult{}, pollErr(PollCodeNotJSON, "poll: 响应不是 JSON: %v", err)
	}
	cursor := src.PollCursor
	validated := false
	if tag := strings.TrimSpace(resp.Header.Get("ETag")); tag != "" {
		cursor, validated = tag, true
	} else if modified := strings.TrimSpace(resp.Header.Get("Last-Modified")); modified != "" {
		cursor, validated = modified, true
	}
	return fetchResult{cursor: cursor, validated: validated, doc: doc}, nil
}

// setConditional：ETag 型游标发 If-None-Match，Last-Modified 型（HTTP-date）必须发 If-Modified-Since，否则永远打不中（RFC 9110 §13.1.2，#633）。
func setConditional(req *http.Request, cursor string) {
	if cursor == "" {
		return
	}
	if _, err := http.ParseTime(cursor); err == nil {
		req.Header.Set("If-Modified-Since", cursor)
		return
	}
	req.Header.Set("If-None-Match", cursor)
}

func retryAfterOf(resp *http.Response) time.Duration {
	delay, _ := retryAfter(resp.Header.Get("Retry-After"), time.Now())
	return delay
}

func statusError(resp *http.Response) error {
	if resp.StatusCode == http.StatusTooManyRequests {
		if header := resp.Header.Get("Retry-After"); strings.TrimSpace(header) != "" {
			return fmt.Errorf("poll: HTTP 429（Retry-After: %s）", strings.TrimSpace(header))
		}
	}
	return fmt.Errorf("poll: HTTP %d", resp.StatusCode)
}

func retryAfter(header string, now time.Time) (time.Duration, bool) {
	text := strings.TrimSpace(header)
	if text == "" {
		return 0, false
	}
	if seconds, err := strconv.ParseInt(text, 10, 64); err == nil {
		if seconds < 0 {
			return 0, false
		}
		return time.Duration(seconds) * time.Second, true
	}
	at, err := http.ParseTime(text)
	if err != nil {
		return 0, false
	}
	delay := at.Sub(now)
	if delay < 0 {
		delay = 0
	}
	return delay, true
}

var errPollBodyTooLarge = errors.New("poll: 响应体超过上限")

func readLimited(body io.Reader) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(body, PollMaxBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("poll: 读响应失败: %w", err)
	}
	if len(raw) > PollMaxBodyBytes {
		return nil, fmt.Errorf("%w %d 字节（不截断，本轮失败）", errPollBodyTooLarge, PollMaxBodyBytes)
	}
	return raw, nil
}

func decodeJSON(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	return doc, nil
}
