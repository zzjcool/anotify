// Package authn 是服务端取 Bearer 令牌的入口：实现只有一份，在 internal/protocol
// （节点侧也要用同一份，A5 不许节点 import 中枢包）。scope、错误哨兵与 Key 校验
// 一律在 internal/auth，别在这里造第二份。
package authn

import "github.com/zzjcool/anotify/internal/protocol"

// BearerToken 从 Authorization 头取 Bearer 令牌。
func BearerToken(header string) string {
	return protocol.BearerToken(header)
}
