package server

// 请求体「读 + 上限 + 媒体类型 + 严格解码」的唯一实现（#919）：改造前有 8 份形状相同的
// 解码函数，「太大」在三处给了三个答案（截断后回 400 invalid_json / 413 / 400 中文文案）。

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
)

const (
	// writeBodyLimit 是资源写请求的请求体上限（8 MiB）。
	writeBodyLimit = 8 << 20
	// jsonBodyLimit 是动作体 / 凭据体 / 配置体的上限（1 MiB）。
	jsonBodyLimit = 1 << 20
)

var errBodyTooLarge = errStatus(http.StatusRequestEntityTooLarge, reasonBadRequest, "request body is too large")

// readBody 读完整请求体；超过 limit 字节回 413，而不是「截断后当坏 JSON」。
//
// 不用 http.MaxBytesReader：它超限时自己写一次 413 头，之后 handler 再写 Status 体
// 就成了「413 头 + 400 体」，而 statusWriter 只认第一次 WriteHeader（middleware.go，#919）。
func readBody(r *http.Request, limit int64) ([]byte, error) {
	if r == nil || r.Body == nil {
		return nil, nil
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	_ = r.Body.Close()
	if err != nil {
		return nil, errStatus(http.StatusBadRequest, reasonBadRequest, "cannot read request body")
	}
	if int64(len(raw)) > limit {
		return nil, errBodyTooLarge
	}
	return raw, nil
}

// readJSONBody 是 JSON 写入口的读法：先过 Content-Type 判据（415），再按上限读。
func readJSONBody(r *http.Request, limit int64) ([]byte, error) {
	if err := requireJSONMediaType(r); err != nil {
		return nil, err
	}
	return readBody(r, limit)
}

// requireJSONMediaType 是 415 的唯一判据（#615）：没有 body 就豁免（可选 body 的端点不能
// 因为缺 Content-Type 被判成 415）。
func requireJSONMediaType(r *http.Request) error {
	if r == nil || r.ContentLength == 0 {
		return nil
	}
	if isJSONMediaType(r.Header.Get("Content-Type")) {
		return nil
	}
	return errUnsupportedMediaType
}

// bodyJSONPreset 是各端点解码的差异：optional = 空体 / null 合法，useNumber = 数字逐字透传（#644）。
type bodyJSONPreset struct {
	optional  bool
	useNumber bool
}

func decodeJSONBody(raw []byte, dst any, preset bodyJSONPreset) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		if preset.optional {
			return nil
		}
		return errStatus(http.StatusBadRequest, reasonBadRequest, errEmptyBody.Error())
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	if preset.useNumber {
		dec.UseNumber()
	}
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return strictJSONError(err, trimmed, dst, "")
	}
	return nil
}
