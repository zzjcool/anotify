// Package upload 是节点 → 中枢的运行产物 HTTP 上行客户端（A1 唯一通道）。
//
// 只上传**系统托管副本**（resultstore 复制出来的那份），不读用户 workDir 任意路径；
// body 是原始字节流；凭证只走 header；同 path/hash/attempt 的传输失败可幂等重试
// （有界），但绝不因此重跑整个任务。
package upload

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/zzjcool/anotify/cmd/anode/internal/capability"
	"github.com/zzjcool/anotify/internal/protocol"
)

// RequestTimeout 是单次上传的**无进展**上限：连续这么久没有从托管副本读到字节才判超时（#796）。
// 计时只有「读到字节」这一个事件源 —— 响应头到达、响应体读取都不刷新它。文件尾部整段灌进
// socket 缓冲后（小文件是整包，大文件是最后几 MB，实测 loopback 上约 3 MB）再没有读事件，
// 于是这一阶段等价于「最后一次读副本 + RequestTimeout（+25%，看门狗每 1/4 周期查一次）」的
// 截止；它是旧的整包 30s 的超集（旧包超时从发请求算起），等响应头那一段另有 client 的
// ResponseHeaderTimeout。固定整包超时会让合法的 16 MiB 在慢链路上必败。
const RequestTimeout = 30 * time.Second

// DefaultRetries 是传输层重试的额外次数：共 7 次尝试，退避 1s→2s→4s→8s→16s→30s（±10% 抖动），
// 窗口约 61s，覆盖反向代理/隧道 5~30s 的瞬时 502/503/504/530；真正的上限是租约 uploadCtx（#796）。
const DefaultRetries = 6

// MinTransferRate 是单次尝试绝对上限推导用的最低上行速率（#796 第 2 轮 review 的边界项）：
// 对端每次只腾出一点接收窗口时读字节一直有进展、无进展看门狗永不触发，只有绝对上限能收尾。
// 16 MiB 在它上面需要约 256s。
const MinTransferRate = protocol.MinArtifactTransferRate

// TransferFloor 是单次尝试绝对上限的下限；上限 = max(TransferFloor, Size/MinTransferRate)。
// 它必须远大于旧整包的 RequestTimeout 窗口，否则慢链路上的合法大文件又会必败。
const TransferFloor = 2 * time.Minute

// maxResponseBytes 是响应体上限（响应只是五字段确认）。
const maxResponseBytes = 64 << 10

// Error 是一次上传的可判别失败。
type Error struct {
	// Code ∈ A1 错误码 / unauthorized / transport。
	Code    string
	Status  int
	Message string
}

func (e *Error) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("upload: %s (HTTP %d): %s", e.Code, e.Status, e.Message)
	}
	return fmt.Sprintf("upload: %s: %s", e.Code, e.Message)
}

// IsCode 报告错误码是否匹配。
func IsCode(err error, code string) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == code
}

// Client 是上传客户端。
//
// Retries / Backoff 决定传输失败的重试窗口（默认 1s 起翻倍、封顶 30s、±10% 抖动，约 61s）；
// StallTimeout 只覆盖 body 的「无进展」上限（0 取 RequestTimeout），**不**覆盖「等响应头」的预算：
// 那一段归 client 的 ResponseHeaderTimeout 管 —— 注入 client 时按它自己的设置，走默认 client 时
// 恒为 RequestTimeout（包级单例，与 StallTimeout 无关，把 StallTimeout 调大也拉不长它）。
// TransferTimeout 是单次尝试的绝对上限（0 = 按 max(TransferFloor, Size/MinTransferRate) 推导），
// 兜住「对端每次只腾一点窗口」的 trickle —— 那种对端让看门狗永不触发；它只限制一次尝试，
// 整条上传的最坏耗时仍是「尝试数 × 上限」，硬上限依旧是租约链。
// Logf 是可选诊断输出（每次重试一条 + 中止/最终放弃一条；只打非敏感字段，凭证绝不进日志）。
type Client struct {
	// BaseURL 是中枢 HTTP 根（ws:// → http://）。
	BaseURL string
	// NodeToken 是节点身份令牌（Authorization: Bearer）。
	NodeToken string
	// HTTP 是注入点（测试用 httptest，生产用「响应头 + 字节进展」计超时的默认 client）。
	HTTP *http.Client
	// Retries 是传输失败的重试次数（额外次数）。
	Retries int
	// Backoff 是两次重试之间的等待（默认 1s 起翻倍、封顶 30s、带 ±10% 抖动）。
	Backoff         func(attempt int) time.Duration
	Logf            func(format string, args ...any)
	StallTimeout    time.Duration
	TransferTimeout time.Duration
}

// NewClient 用节点配置的 server/token 构造（server 必须是 ws:// / wss://）。
func NewClient(serverURL, nodeToken string) (*Client, error) {
	base, err := capability.HTTPBaseURL(serverURL)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(nodeToken) == "" {
		return nil, errors.New("upload: 缺少节点身份令牌")
	}
	return &Client{BaseURL: base, NodeToken: nodeToken, Retries: DefaultRetries}, nil
}

// Request 是一次上传的输入（大小/hash 都来自安全复制后的实际副本）。
type Request struct {
	TaskID       string
	Attempt      int
	LeaseID      string
	AttemptToken string
	// Path 是托管逻辑路径（相对结果目录，不含宿主前缀）。
	Path string
	// SHA256 是文件字节摘要（64 位小写 hex）。
	SHA256 string
	// Size 是文件字节数。
	Size int64
	// LocalPath 是 resultstore 托管副本的绝对路径。
	LocalPath string
}

// Upload 上传一份托管副本；201/200 都算成功，响应必须与请求对齐。
func (c *Client) Upload(ctx context.Context, req Request) (*protocol.ArtifactUploadResponse, error) {
	if err := validate(req); err != nil {
		return nil, err
	}
	target, err := protocol.NodeArtifactUploadPath(req.TaskID, req.SHA256)
	if err != nil {
		return nil, &Error{Code: protocol.ArtifactErrPathInvalid, Message: err.Error()}
	}
	url := strings.TrimSuffix(c.BaseURL, "/") + target

	retries := c.Retries
	if retries < 0 {
		retries = 0
	}
	var lastErr error
	tries := 0
	for attempt := 0; attempt <= retries; attempt++ {
		if err := ctx.Err(); err != nil {
			c.logAbort(req, tries, err)
			return nil, err
		}
		tries++
		resp, retryable, err := c.once(ctx, url, req)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		if !retryable || attempt == retries {
			break
		}
		wait := c.backoff(attempt)
		c.logRetry(req, attempt, retries, wait, err)
		if err := sleepCtx(ctx, wait); err != nil {
			c.logAbort(req, tries, err)
			return nil, err
		}
	}
	c.logGiveUp(req, tries, lastErr)
	return nil, lastErr
}

func (c *Client) logRetry(req Request, attempt, retries int, wait time.Duration, err error) {
	if c.Logf == nil {
		return
	}
	var uploadErr *Error
	status := 0
	if errors.As(err, &uploadErr) {
		status = uploadErr.Status
	}
	c.Logf("upload: 等待重试 task=%s path=%s attempt=%d try=%d/%d status=%d backoff=%s",
		req.TaskID, req.Path, req.Attempt, attempt+1, retries+1, status, wait)
}

func (c *Client) logAbort(req Request, tries int, err error) {
	if c.Logf == nil {
		return
	}
	c.Logf("upload: 中止 task=%s path=%s attempt=%d tries=%d err=%s",
		req.TaskID, req.Path, req.Attempt, tries, err)
}

func (c *Client) logGiveUp(req Request, tries int, err error) {
	if c.Logf == nil {
		return
	}
	code, reason, status := "transport", "未分类失败", 0
	var uploadErr *Error
	if errors.As(err, &uploadErr) {
		code, reason, status = uploadErr.Code, uploadErr.Message, uploadErr.Status
	}
	c.Logf("upload: 放弃 task=%s path=%s attempt=%d tries=%d code=%s status=%d err=%s",
		req.TaskID, req.Path, req.Attempt, tries, code, status, reason)
}

func (c *Client) once(ctx context.Context, url string, req Request) (*protocol.ArtifactUploadResponse, bool, error) {
	requestCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	f, err := os.Open(req.LocalPath)
	if err != nil {
		return nil, false, &Error{Code: "transport", Message: fmt.Sprintf("打开托管副本: %v", err)}
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, false, &Error{Code: "transport", Message: fmt.Sprintf("stat 托管副本: %v", err)}
	}
	var lastProgress atomic.Int64
	lastProgress.Store(time.Now().UnixNano())
	if !info.Mode().IsRegular() {
		return nil, false, &Error{Code: protocol.ArtifactErrPathInvalid,
			Message: fmt.Sprintf("托管副本 %s 不是普通文件", req.LocalPath)}
	}
	if info.Size() != req.Size {
		return nil, false, &Error{Code: protocol.ArtifactErrHashMismatch,
			Message: fmt.Sprintf("托管副本大小 %d 与清单 %d 不一致", info.Size(), req.Size)}
	}

	stopStallWatch := watchStall(requestCtx, cancel, &lastProgress, c.stallTimeout())
	defer stopStallWatch()
	stopTransferLimit := time.AfterFunc(c.transferTimeout(req.Size), cancel)
	defer stopTransferLimit.Stop()

	httpReq, err := http.NewRequestWithContext(requestCtx, http.MethodPut, url, &progressReader{r: f, last: &lastProgress})
	if err != nil {
		return nil, false, &Error{Code: "transport", Message: err.Error()}
	}
	httpReq.ContentLength = req.Size
	httpReq.Header.Set("Content-Type", protocol.ArtifactTransferContentType)
	httpReq.Header.Set(protocol.EmitAuthHeader, protocol.EmitAuthScheme+" "+c.NodeToken)
	httpReq.Header.Set(protocol.ArtifactHeaderAttempt, fmt.Sprintf("%d", req.Attempt))
	httpReq.Header.Set(protocol.ArtifactHeaderLeaseID, req.LeaseID)
	httpReq.Header.Set(protocol.ArtifactHeaderTaskToken, req.AttemptToken)
	encodedPath, err := protocol.EncodeArtifactPathHeader(req.Path)
	if err != nil {
		return nil, false, &Error{Code: protocol.ArtifactErrPathInvalid, Message: err.Error()}
	}
	httpReq.Header.Set(protocol.ArtifactHeaderArtifactPath, encodedPath)

	client := c.HTTP
	if client == nil {
		client = defaultHTTP
	}
	// Node and attempt credentials belong only to the configured endpoint.
	// Copy the injected client: preserve transport/timeout/jar without mutating
	// its redirect policy, and reject even caller-permitted same-origin hops.
	requestClient := *client
	requestClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	resp, err := requestClient.Do(httpReq)
	if err != nil {
		// Do may echo an invalid Location before CheckRedirect runs. Never
		// attach that untrusted URL/error to a task failure.
		return nil, true, &Error{Code: "transport", Message: onceFailureMessage(ctx, requestCtx, err)}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, true, &Error{Code: "transport", Status: resp.StatusCode,
			Message: "读取响应失败: " + transportMessage(err)}
	}
	if len(body) > maxResponseBytes {
		return nil, false, &Error{Code: "transport", Status: resp.StatusCode,
			Message: "响应体超过 64 KiB（不静默截断）"}
	}

	switch resp.StatusCode {
	case protocol.ArtifactUploadStatusCreated, protocol.ArtifactUploadStatusOK:
		parsed, err := protocol.DecodeArtifactUploadResponse(body)
		if err != nil {
			return nil, false, &Error{Code: "transport", Status: resp.StatusCode, Message: "上传确认无效"}
		}
		if parsed.TaskID != req.TaskID || parsed.Attempt != req.Attempt ||
			parsed.Path != req.Path || parsed.SHA256 != req.SHA256 || parsed.Size != req.Size {
			return nil, false, &Error{Code: "transport", Status: resp.StatusCode,
				Message: "响应与请求不一致"}
		}
		return parsed, false, nil
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, false, &Error{Code: protocol.ArtifactErrUnauthorized, Status: resp.StatusCode,
			Message: "上传授权失败"}
	case http.StatusBadRequest, http.StatusConflict, http.StatusRequestEntityTooLarge:
		return nil, false, &Error{Code: errorCode(body), Status: resp.StatusCode, Message: "上传请求被拒绝"}
	default:
		// 5xx / 其它：传输层可重试（仍有授权时）。不回显响应正文。
		return nil, true, &Error{Code: "transport", Status: resp.StatusCode,
			Message: "上传 HTTP 请求失败"}
	}
}

func (c *Client) backoff(attempt int) time.Duration {
	if c.Backoff != nil {
		return c.Backoff(attempt)
	}
	step := time.Second << min(max(attempt, 0), 5)
	if step > 30*time.Second {
		step = 30 * time.Second
	}
	spread := int64(step / 5)
	if spread == 0 {
		return step
	}
	return step - time.Duration(spread/2) + time.Duration(rand.Int64N(spread))
}

func (c *Client) stallTimeout() time.Duration {
	if c.StallTimeout > 0 {
		return c.StallTimeout
	}
	return RequestTimeout
}

func (c *Client) transferTimeout(size int64) time.Duration {
	if c.TransferTimeout > 0 {
		return c.TransferTimeout
	}
	if bySize := time.Duration(size/MinTransferRate) * time.Second; bySize > TransferFloor {
		return bySize
	}
	return TransferFloor
}

type progressReader struct {
	r    io.Reader
	last *atomic.Int64
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		p.last.Store(time.Now().UnixNano())
	}
	return n, err
}

func watchStall(ctx context.Context, cancel context.CancelFunc, last *atomic.Int64, stall time.Duration) func() {
	interval := stall / 4
	if interval <= 0 {
		interval = stall
	}
	stop := make(chan struct{})
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				if time.Since(time.Unix(0, last.Load())) > stall {
					cancel()
					return
				}
			}
		}
	}()
	return func() { close(stop) }
}

func onceFailureMessage(parent, request context.Context, err error) string {
	if parent.Err() == nil && request.Err() != nil {
		return "HTTP request timeout"
	}
	return transportMessage(err)
}

var defaultHTTP = newDefaultHTTP()

func newDefaultHTTP() *http.Client {
	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return &http.Client{Timeout: RequestTimeout}
	}
	clone := transport.Clone()
	clone.ResponseHeaderTimeout = RequestTimeout
	return &http.Client{Transport: clone}
}

// transportMessage preserves timeout/cancellation diagnostics without echoing
// untrusted HTTP response values (including malformed redirect Locations).
func transportMessage(err error) string {
	var timeoutErr net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &timeoutErr) && timeoutErr.Timeout()):
		return "HTTP request timeout"
	case errors.Is(err, context.Canceled):
		return "HTTP request canceled"
	default:
		return "HTTP request failed"
	}
}

// errorCode 只接受固定 A1 错误枚举，不透传任意 error/message/reason/details。
func errorCode(body []byte) string {
	var payload struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &payload); err == nil {
		switch payload.Error {
		case protocol.ArtifactErrPathInvalid, protocol.ArtifactErrHashMismatch,
			protocol.ArtifactErrTooLarge, protocol.ArtifactErrConflict:
			return payload.Error
		}
	}
	return "transport"
}

func validate(req Request) error {
	if strings.TrimSpace(req.TaskID) == "" {
		return &Error{Code: protocol.ArtifactErrPathInvalid, Message: "taskId 为空"}
	}
	if req.Attempt < 1 {
		return &Error{Code: protocol.ArtifactErrPathInvalid, Message: "attempt 必须 ≥1"}
	}
	if strings.TrimSpace(req.LeaseID) == "" || strings.TrimSpace(req.AttemptToken) == "" {
		return &Error{Code: protocol.ArtifactErrUnauthorized, Message: "缺少 leaseId / attemptToken"}
	}
	if !protocol.ValidArtifactLogicalPath(req.Path) {
		return &Error{Code: protocol.ArtifactErrPathInvalid, Message: fmt.Sprintf("逻辑路径不合法: %q", req.Path)}
	}
	if !protocol.ValidArtifactSHA256(req.SHA256) {
		return &Error{Code: protocol.ArtifactErrHashMismatch, Message: fmt.Sprintf("sha256 不合法: %q", req.SHA256)}
	}
	if req.Size < 0 || req.Size > protocol.MaxArtifactTransferBytes {
		return &Error{Code: protocol.ArtifactErrTooLarge,
			Message: fmt.Sprintf("文件大小 %d 超出单文件上限 %d", req.Size, protocol.MaxArtifactTransferBytes)}
	}
	if !strings.HasPrefix(req.LocalPath, "/") {
		return &Error{Code: protocol.ArtifactErrPathInvalid, Message: "LocalPath 必须是绝对路径"}
	}
	return nil
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
