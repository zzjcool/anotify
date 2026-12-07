package api

import (
	"bytes"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
)

var (
	ErrBodyTooLarge         = errors.New("request body is too large")
	ErrUnsupportedMediaType = errors.New("request body must be application/json")
)

func ReadBody(r *http.Request, limit int64) ([]byte, error) {
	if r == nil || r.Body == nil {
		return nil, nil
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	_ = r.Body.Close()
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, ErrBodyTooLarge
	}
	return raw, nil
}

func ReadJSONBody(r *http.Request, limit int64) ([]byte, error) {
	if r != nil && r.ContentLength < 0 {
		raw, err := ReadBody(r, limit)
		if err != nil {
			return nil, err
		}
		if len(bytes.TrimSpace(raw)) > 0 && !isJSONMediaType(r.Header.Get("Content-Type")) {
			return nil, ErrUnsupportedMediaType
		}
		return raw, nil
	}
	if r == nil || r.ContentLength == 0 || isJSONMediaType(r.Header.Get("Content-Type")) {
		return ReadBody(r, limit)
	}
	return nil, ErrUnsupportedMediaType
}

func isJSONMediaType(ct string) bool {
	mt, _, err := mime.ParseMediaType(ct)
	return err == nil && strings.EqualFold(mt, "application/json")
}
