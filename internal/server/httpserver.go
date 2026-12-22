package server

import (
	"net/http"
	"time"
)

const (
	serverReadHeaderTimeout = 10 * time.Second
	// serverReadTimeout 覆盖整个请求（含 body）。产物上传按 64 KiB/s 的最低链路承诺 16 MiB
	// 可传（cmd/anode/internal/upload.MinTransferRate，约 256s）；这里若更短，慢链路上合法的
	// 大文件会在服务端先被切断，还被报成 artifact_hash_mismatch（#600 实测 75 KB/s 链路）。
	serverReadTimeout    = 6 * time.Minute
	serverIdleTimeout    = 2 * time.Minute
	serverMaxHeaderBytes = 64 << 10
)

// NewHTTPServer 构造生产入口 *http.Server；不设 WriteTimeout，避免截断大响应下载（#615）。
func NewHTTPServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: serverReadHeaderTimeout,
		ReadTimeout:       serverReadTimeout,
		IdleTimeout:       serverIdleTimeout,
		MaxHeaderBytes:    serverMaxHeaderBytes,
		ConnContext:       localPeerConnContext,
	}
}
