// Package authn 只做一件事：从 Authorization 头取出 Bearer 令牌（#935）。
// scope、错误哨兵与 Key 校验一律在 internal/auth，别在这里造第二份。
package authn

import "strings"

// BearerToken 从 Authorization 头取 Bearer 令牌：scheme 大小写不敏感，
// 非「Bearer <token>」形态一律返回空串。**不**接受 ?access_token=：
// 令牌进 URL 会被访问日志与 Referer 带走。
func BearerToken(header string) string {
	parts := strings.Fields(header)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return ""
	}
	return parts[1]
}
