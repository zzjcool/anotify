package server

import (
	"net/http"
	"testing"
	"time"
)

// TestServerTimeouts 钉住 #615 第 5 步：生产入口的 http.Server 必须有超时。
//
// 为什么用配置断言而不是「发半截请求头等 10 秒」：后者是 10s 级慢测，且只能证明
// 「这次生效」；配置断言直接对着**用于生产的那个构造函数**，漂了就红。
func TestServerTimeouts(t *testing.T) {
	srv := NewHTTPServer("127.0.0.1:0", http.NotFoundHandler())
	if srv.ReadHeaderTimeout <= 0 {
		t.Fatalf("ReadHeaderTimeout = %v，必须 > 0（否则 Slowloris 可无限占连接）", srv.ReadHeaderTimeout)
	}
	if srv.ReadHeaderTimeout != serverReadHeaderTimeout {
		t.Fatalf("ReadHeaderTimeout = %v want %v（与节点侧同口径 10s）", srv.ReadHeaderTimeout, serverReadHeaderTimeout)
	}
	if srv.ReadTimeout <= 0 {
		t.Fatalf("ReadTimeout = %v，必须 > 0", srv.ReadTimeout)
	}
	if srv.IdleTimeout <= 0 {
		t.Fatalf("IdleTimeout = %v，必须显式 > 0（为 0 时会继承 ReadTimeout，改一处等于改两处）", srv.IdleTimeout)
	}
	if srv.MaxHeaderBytes != serverMaxHeaderBytes {
		t.Fatalf("MaxHeaderBytes = %d want %d", srv.MaxHeaderBytes, serverMaxHeaderBytes)
	}
	// WriteTimeout 必须保持 0：产物下载（16 MiB）与节点二进制下载是大响应，
	// 全局写超时会在慢客户端上把 200 的 body 截断一半 —— 比报错更难查。
	if srv.WriteTimeout != 0 {
		t.Fatalf("WriteTimeout = %v，必须保持 0（长下载会被截断，见 NewHTTPServer 注释）", srv.WriteTimeout)
	}
	if srv.ReadTimeout <= srv.ReadHeaderTimeout {
		t.Fatalf("ReadTimeout(%v) 必须宽于 ReadHeaderTimeout(%v)", srv.ReadTimeout, srv.ReadHeaderTimeout)
	}
	// 2 分钟对 16 MiB 上传 = 至少 ~140 KB/s 的余量（节点侧自己 30s 就放弃）。
	if srv.ReadTimeout < 2*time.Minute {
		t.Fatalf("ReadTimeout = %v，小于产物上传的 4 倍余量（节点侧单次尝试 30s）", srv.ReadTimeout)
	}
}
