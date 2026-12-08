package server

import (
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"strings"
)

const (
	writeBodyLimit = 8 << 20
	jsonBodyLimit  = 1 << 20
)

var errBodyTooLarge = errStatus(http.StatusRequestEntityTooLarge, reasonBadRequest, "request body is too large")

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

func readJSONBody(r *http.Request, limit int64) ([]byte, error) {
	if r != nil && r.ContentLength < 0 {
		raw, err := readBody(r, limit)
		if err != nil {
			return nil, err
		}
		if len(bytes.TrimSpace(raw)) > 0 && !isJSONMediaType(r.Header.Get("Content-Type")) {
			return nil, errUnsupportedMediaType
		}
		return raw, nil
	}
	if r == nil || r.ContentLength == 0 || isJSONMediaType(r.Header.Get("Content-Type")) {
		return readBody(r, limit)
	}
	return nil, errUnsupportedMediaType
}

func isJSONMediaType(ct string) bool {
	mt, _, err := mime.ParseMediaType(ct)
	return err == nil && strings.EqualFold(mt, "application/json")
}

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
