package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/zzjcool/anotify/internal/api"
)

const (
	writeBodyLimit = 8 << 20
	jsonBodyLimit  = 1 << 20
)

var errBodyTooLarge = errStatus(http.StatusRequestEntityTooLarge, reasonBadRequest, "request body is too large")

func readBody(r *http.Request, limit int64) ([]byte, error) {
	raw, err := api.ReadBody(r, limit)
	if err != nil {
		return nil, bodyReadError(err)
	}
	return raw, nil
}

func readJSONBody(r *http.Request, limit int64) ([]byte, error) {
	raw, err := api.ReadJSONBody(r, limit)
	if err != nil {
		return nil, bodyReadError(err)
	}
	return raw, nil
}

func bodyReadError(err error) error {
	switch {
	case errors.Is(err, api.ErrBodyTooLarge):
		return errBodyTooLarge
	case errors.Is(err, api.ErrUnsupportedMediaType):
		return errUnsupportedMediaType
	default:
		return errStatus(http.StatusBadRequest, reasonBadRequest, "cannot read request body")
	}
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
