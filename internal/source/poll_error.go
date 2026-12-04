package source

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
)

// PollErrorCode 是一轮拉取失败时**唯一**回给调用方的分类码（#620）。
//
// 以前 `POST …/sources/{name}/poll` 把 err.Error() 原样塞进 502 的 message：文本里有目标地址与
// 连接层细节（对端端口开闭、是不是 TLS），等于一个内网端口/协议探针。原文只进 slog 与
// status.lastError（有写权限的人才看得到源状态）。
type PollErrorCode string

const (
	PollCodeDNSBlocked        PollErrorCode = "poll_dns_blocked"
	PollCodeConnectFailed     PollErrorCode = "poll_connect_failed"
	PollCodeTLSFailed         PollErrorCode = "poll_tls_failed"
	PollCodeHTTPStatus        PollErrorCode = "poll_http_status"
	PollCodeBodyTooLarge      PollErrorCode = "poll_body_too_large"
	PollCodeNotJSON           PollErrorCode = "poll_not_json"
	PollCodeBadResponse       PollErrorCode = "poll_bad_response"
	PollCodeSecretHostBlocked PollErrorCode = "poll_secret_host_blocked"
	PollCodeConfigInvalid     PollErrorCode = "poll_config_invalid"
	PollCodeFailed            PollErrorCode = "poll_failed"
)

// PollError 把「给调用方的分类」与「给日志的原文」放在同一个错误上。
type PollError struct {
	Code PollErrorCode
	Err  error
}

func (e *PollError) Error() string {
	if e == nil {
		return "poll failed"
	}
	if e.Err == nil {
		return string(e.Code)
	}
	return e.Err.Error()
}

func (e *PollError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func pollErr(code PollErrorCode, format string, args ...any) error {
	return &PollError{Code: code, Err: fmt.Errorf(format, args...)}
}

func pollWrap(code PollErrorCode, err error) error {
	if err == nil {
		return nil
	}
	return &PollError{Code: code, Err: err}
}

// PollErrorCodeOf 取分类码；没分类的失败（入库、DB 写）统一 poll_failed。
func PollErrorCodeOf(err error) PollErrorCode {
	var target *PollError
	if errors.As(err, &target) {
		return target.Code
	}
	return PollCodeFailed
}

func classifyDialError(err error) PollErrorCode {
	if errors.Is(err, errRedirectBlocked) {
		return PollCodeFailed
	}
	if errors.Is(err, http.ErrSchemeMismatch) {
		return PollCodeTLSFailed
	}
	var record tls.RecordHeaderError
	if errors.As(err, &record) {
		return PollCodeTLSFailed
	}
	var cert *tls.CertificateVerificationError
	if errors.As(err, &cert) {
		return PollCodeTLSFailed
	}
	var hostname x509.HostnameError
	if errors.As(err, &hostname) {
		return PollCodeTLSFailed
	}
	var authority x509.UnknownAuthorityError
	if errors.As(err, &authority) {
		return PollCodeTLSFailed
	}
	return PollCodeConnectFailed
}
