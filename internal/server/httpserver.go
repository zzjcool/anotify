package server

import (
	"net/http"
	"time"
)

// 生产入口的 HTTP 超时（#615 第 5 步）。
//
// 为什么不再用 http.ListenAndServe：那个函数的 *Server 只有 Addr/Handler，四个超时
// 全是 0 —— 一条只发了半截请求头的连接（Slowloris）可以在没有任何账号的情况下无限期
// 占住一个文件描述符与一个 goroutine，且没有任何上限。节点侧早就设了
// ReadHeaderTimeout（cmd/anode/internal/app/app.go），中枢漏了这一项。
const (
	// ReadHeaderTimeout 挡的是「连上但不发完请求头」：10s 与节点侧同口径。
	// 这一项是 Slowloris 的主力，取值不需要迁就任何长请求（头本身很小）。
	serverReadHeaderTimeout = 10 * time.Second

	// ReadTimeout 是**整个请求**（头 + body）的绝对截止时间，从连接读到第一个字节
	// 算起。2 分钟的依据：最长的合法读 body 是 16 MiB 的产物上传
	// （protocol.MaxArtifactTransferBytes），而节点侧自己每次尝试只等 30s
	// （cmd/anode/internal/upload 的 RequestTimeout），2 分钟有 4 倍余量。
	serverReadTimeout = 2 * time.Minute

	// IdleTimeout 是 keep-alive 空闲上限。不设时它继承 ReadTimeout（Go 的语义），
	// 这里显式写出来，避免「改 ReadTimeout 顺手改了空闲行为」。
	serverIdleTimeout = 2 * time.Minute

	// MaxHeaderBytes 取 64 KiB（Go 默认 1 MiB 对控制面太宽）：本仓最大的合法头是
	// 产物上传的路径头（proto 里限长），远小于 64 KiB。
	serverMaxHeaderBytes = 64 << 10
)

// NewHTTPServer 构造生产入口的 *http.Server（cmd/server 唯一使用者）。
//
// 为什么**不**设 WriteTimeout：写超时是「整个响应写完」的截止时间，而产物下载
// （16 MiB 整段写，artifact_download.go 走 http.ServeContent）与节点二进制下载都是
// 大响应 —— 慢客户端上会在状态码已经是 200 之后被截断，表现为「文件少了一半」，
// 比报错更难查。要精确控制写预算应该在 handler 里用 ResponseController.SetWriteDeadline
// （middleware 的 Unwrap 链已就绪），而不是拿一个全局值去赌所有响应。
//
// WebSocket（/v1/node/stream）不受任何 Server 超时影响：net/http 在 Hijack 时会清空
// 连接的所有 deadline，WS 的写边界由 ws.Hub 的 writeTimeout 自己负责。这条不是
// 「为 WS 让路」，而是它本来就不在超时范围内。
func NewHTTPServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: serverReadHeaderTimeout,
		ReadTimeout:       serverReadTimeout,
		IdleTimeout:       serverIdleTimeout,
		MaxHeaderBytes:    serverMaxHeaderBytes,
	}
}
